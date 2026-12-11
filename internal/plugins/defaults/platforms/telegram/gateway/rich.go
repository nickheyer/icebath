package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// richLimit caps rich message length; richKept bounds stored rich messages for reply context lookup.
const (
	richLimit = 32768
	richKept  = 1000
)

const richHint = "Telegram renders rich Markdown in replies, so use it for clarity: pipe tables, task lists, headings, nested quotes, " +
	"collapsible blocks (<details>), footnotes, and LaTeX math ($$...$$). Prefer tables or task lists over manual bullets for comparisons " +
	"or checklists."

// Patterns identifying Markdown features that require Telegram rich messages rather than HTML.
var (
	tableRule = regexp.MustCompile(`^[ \t]*\|?[ \t]*:?-+:?[ \t]*(?:\|[ \t]*:?-+:?[ \t]*)+\|?[ \t]*$`)
	taskItem  = regexp.MustCompile(`(?m)^\s*[-*]\s+\[[ xX]\]\s+`)
	foldTag   = regexp.MustCompile(`(?m)^<details\b|^</details>|^<summary\b|^</summary>`)
	folded    = regexp.MustCompile(`(?is)<details\b[^>]*>.*?</details>`)
	formula   = regexp.MustCompile(`(?is)\$\$.*?\$\$|\\\[.*?\\\]|\\\(.*?\\\)|` +
		`\\(?:sum|frac|alpha|beta|gamma|delta|theta|lambda|mu|pi|sigma|int|prod|sqrt|lim|infty|begin\{(?:equation|align|matrix|cases)\})`)
	cjk = regexp.MustCompile(`[\x{3040}-\x{30ff}\x{3400}-\x{4dbf}\x{4e00}-\x{9fff}\x{ac00}-\x{d7af}\x{f900}-\x{faff}\x{20000}-\x{323af}]`)
)

// needsRich reports whether markdown contains elements that standard Telegram HTML cannot render.
func needsRich(markdown string) bool {
	for line := range strings.SplitSeq(markdown, "\n") {
		if tableRule.MatchString(line) {
			return true
		}
	}
	return taskItem.MatchString(markdown) || foldTag.MatchString(markdown) || strings.Contains(markdown, "$$")
}

// richShape reports whether content passes the shape checks every rich message and rich part shares: it is not blank, holds no formula
// inside a <details> block (which crashes Telegram Desktop), and holds no CJK text unless Rich CJK text is on (some apps garble it).
func (b *bot) richShape(content string) bool {
	if strings.TrimSpace(content) == "" {
		return false
	}
	for _, block := range folded.FindAllString(content, -1) {
		if formula.MatchString(block) {
			return false
		}
	}
	return b.link.Config.GetBool(telegramconfig.RichCJK) || !cjk.MatchString(content)
}

// rich reports whether markdown should go out through rich messages: they are on and available, the reply holds constructs HTML cannot
// render, and it passes the shape checks. Size is checked separately, since an oversized reply goes out in rich parts.
func (b *bot) rich(markdown string) bool {
	return b.link.Config.GetBool(telegramconfig.Rich) && !b.plain.Load() && needsRich(markdown) && b.richShape(markdown)
}

// privateTopic reports whether place is a topic of a private chat with the bot.
func privateTopic(place gateway.Chat) bool {
	return place.Kind == gateway.Direct && place.Thread != "" && !marked(place.Thread)
}

// unknownMethod reports whether err indicates the Bot API server does not implement the requested method.
func unknownMethod(err error) bool {
	refused, ok := errors.AsType[*failure](err)
	if !ok {
		return false
	}
	said := strings.ToLower(refused.Description)
	return refused.Code == http.StatusNotFound || strings.Contains(said, "no such method") ||
		strings.Contains(said, "method") && (strings.Contains(said, "not found") || strings.Contains(said, "does not exist"))
}

// Rich takes over delivery of a whole reply before the host splits it: a reply past the message cap goes out as a document, a reply that
// needs rich rendering goes out as one rich message or several rich parts, and a split reply drops its reply anchor when Quote long
// replies is off. It returns handled=false when the host should deliver standard HTML chunks.
func (b *bot) Rich(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	sent, ok, tried := b.filed(ctx, place, into, markdown, out, b.count)
	if ok {
		return sent, true, nil
	}
	if b.rich(markdown) {
		var sent gateway.Sent
		var done bool
		var err error
		if fits(markdown) {
			sent, done, err = b.richOne(ctx, place, into, markdown, out)
		} else if parts, ok := b.fittingParts(markdown); ok && slicesAll(parts, b.richShape) {
			sent, done, err = b.richParts(ctx, place, into, markdown, parts, out)
		}
		if done {
			return sent, true, err
		}
		if err != nil {
			b.link.Log().Debug().Err(err).Msg("Rich reply was refused; sending formatted text instead")
		}
		// The refused reply goes out as HTML chunks, which can pass the message cap its rich parts stayed under. A reply whose upload
		// already failed is not uploaded again.
		if !tried {
			if sent, ok, _ := b.filed(ctx, place, into, markdown, out, htmlCount); ok {
				return sent, true, nil
			}
		}
	}
	if into == "" && out.Reply != "" && !b.link.Config.GetBool(telegramconfig.AnchorSplit) && !privateTopic(place) && len(chunks(markdown)) > 1 {
		sent, err := b.unanchored(ctx, place, markdown, out)
		return sent, true, err
	}
	return gateway.Sent{}, false, nil
}

// richOne sends or edits a reply as one rich message. It returns handled=false when the caller should fall back to standard HTML. In a
// private-chat topic, where Telegram refuses to turn a streamed plain message into a rich one, a refused edit posts the rich reply fresh
// and deletes the streamed message.
func (b *bot) richOne(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	var m message
	params, method, posted := b.addressed(place, out), "sendRichMessage", any(&m)
	if into != "" {
		number, err := strconv.ParseInt(into, 10, 64)
		if err != nil {
			return gateway.Sent{}, false, nil
		}
		// Skip decoding the editMessageText response since the message ID is already known.
		params, method, posted = map[string]any{"chat_id": b.target(place.ID), "message_id": number}, "editMessageText", nil
		if connection, ok := business(place.Thread); ok {
			params["business_connection_id"] = connection
		}
	}
	params["rich_message"] = richPayload(mentionedMarkdown(markdown, out.Mentions))
	params["link_preview_options"] = map[string]any{"is_disabled": !b.link.Config.GetBool(telegramconfig.Previews)}
	err := b.paced(ctx, place.ID, func() error { return b.call(ctx, method, params, posted) })
	_, hushed := errors.AsType[*hush](err)
	switch refused, ok := errors.AsType[*failure](err); {
	case ok && strings.Contains(strings.ToLower(refused.Description), "message is not modified"):
		err = nil
	case unknownMethod(err):
		b.plain.Store(true)
		return gateway.Sent{}, false, nil
	case ok && refused.Code == http.StatusBadRequest && refused.Migrated == 0 && !refused.final() && into != "" && privateTopic(place):
		return b.fresh(ctx, place, into, markdown, out)
	case ok && refused.Code == http.StatusBadRequest && refused.Migrated == 0 && !refused.final():
		// Fall back to standard HTML if Telegram rejects the rich_message payload.
		b.link.Log().Debug().Err(err).Msg("Telegram rejected rich message formatting; falling back to HTML")
		return gateway.Sent{}, false, nil
	case ok && refused.Code < http.StatusInternalServerError, hushed:
		return gateway.Sent{}, false, settled(err)
	}
	if err != nil {
		return gateway.Sent{}, true, err
	}
	id := into
	if m.ID != 0 {
		id = strconv.FormatInt(m.ID, 10)
	}
	b.riches.keep(place.ID, id, markdown)
	if id == "" {
		return gateway.Sent{}, true, nil
	}
	return gateway.Sent{IDs: []string{id}}, true, nil
}

// fresh posts a rich reply as a new message in a private-chat topic and deletes the streamed message into it replaces, keeping the
// streamed message when the fresh post is refused so the host falls back to HTML edits.
func (b *bot) fresh(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	out.Reply = ""
	sent, done, err := b.richOne(ctx, place, "", markdown, out)
	if !done || err != nil || len(sent.IDs) == 0 {
		return sent, done, err
	}
	if err := b.Delete(ctx, place, into); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to delete the streamed message a rich reply replaced")
	}
	return sent, true, nil
}

// DraftRich streams an in-progress reply as a formatted rich message draft when enabled and supported.
func (b *bot) DraftRich(ctx context.Context, place gateway.Chat, markdown string) bool {
	if !b.link.Config.GetBool(telegramconfig.RichDrafts) || b.plainDrafts.Load() || !b.rich(markdown) || !fits(markdown) || marked(place.Thread) {
		return false
	}
	params := map[string]any{"chat_id": b.target(place.ID), "draft_id": draftOf(place), "rich_message": richPayload(markdown),
		"can_stop": true}
	if thread, err := strconv.ParseInt(place.Thread, 10, 64); err == nil && thread > 1 {
		params["message_thread_id"] = thread
	}
	err := b.call(ctx, "sendRichMessageDraft", params, nil)
	if unknownMethod(err) {
		b.plainDrafts.Store(true)
	}
	return err == nil
}

// draftOf derives a deterministic non-zero draft ID for a chat and thread.
func draftOf(place gateway.Chat) int64 {
	number := fnv.New32a()
	number.Write([]byte(place.ID + "\x00" + place.Thread))
	return int64(number.Sum32()>>1) + 1
}

// saying records the Markdown text and timestamp of a posted rich message.
type saying struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
}

// sayings persists recent outgoing rich message texts on disk for reply quote lookup across restarts.
type sayings struct {
	mu   sync.Mutex
	path string
	Said map[string]saying `json:"said"`
	// version counts changes under mu; writing serializes file writes, and written is the newest version on disk, so a slow write never
	// replaces a newer one.
	version int64
	writing sync.Mutex
	written int64
}

// recall loads persisted rich message texts from path.
func recall(path string) *sayings {
	s := &sayings{path: path, Said: map[string]saying{}}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, s)
	}
	if s.Said == nil {
		s.Said = map[string]saying{}
	}
	return s
}

// keep stores markdown for chat:id, pruning the oldest entries beyond richKept, and writes the store outside the lock lookups take.
func (s *sayings) keep(chat, id, markdown string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	s.Said[chat+":"+id] = saying{Text: markdown, At: time.Now().Unix()}
	if over := len(s.Said) - richKept; over > 0 {
		keys := slices.SortedFunc(maps.Keys(s.Said), func(x, y string) int { return cmp.Compare(s.Said[x].At, s.Said[y].At) })
		for _, key := range keys[:over] {
			delete(s.Said, key)
		}
	}
	s.version++
	version := s.version
	data, err := json.Marshal(s)
	s.mu.Unlock()
	if err != nil {
		return
	}
	s.writing.Lock()
	defer s.writing.Unlock()
	if version > s.written {
		fsx.Write(s.path, data, 0o600)
		s.written = version
	}
}

// of returns the saved Markdown text for chat:id, or empty if not found.
func (s *sayings) of(chat, id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Said[chat+":"+id].Text
}
