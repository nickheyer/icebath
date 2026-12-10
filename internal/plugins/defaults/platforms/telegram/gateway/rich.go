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
	"unicode/utf8"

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

// rich reports whether markdown should be sent as a Telegram rich message, skipping formulas inside
// <details> blocks and CJK text (unless RichCJK is enabled) due to client rendering bugs.
func (b *bot) rich(markdown string) bool {
	cfg := b.link.Config
	if !cfg.GetBool(telegramconfig.Rich) || b.plain.Load() || strings.TrimSpace(markdown) == "" || !needsRich(markdown) ||
		utf8.RuneCountInString(markdown) > richLimit {
		return false
	}
	for _, block := range folded.FindAllString(markdown, -1) {
		if formula.MatchString(block) {
			return false
		}
	}
	return cfg.GetBool(telegramconfig.RichCJK) || !cjk.MatchString(markdown)
}

// breaks appends trailing two-space hard line breaks between adjacent non-empty lines outside code fences and tables.
func breaks(markdown string) string {
	if !strings.Contains(markdown, "\n") {
		return markdown
	}
	lines := strings.Split(markdown, "\n")
	// Track lines inside fenced code blocks or Markdown tables.
	kept := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		switch {
		case strings.Contains(lines[i], "```"):
			kept[i] = true
			// Ignore single-line inline ```...``` spans.
			if strings.Count(lines[i], "```") > 1 {
				continue
			}
			for i++; i < len(lines); i++ {
				kept[i] = true
				if strings.Contains(lines[i], "```") {
					break
				}
			}
		case strings.Contains(lines[i], "|") && i+1 < len(lines) && tableRule.MatchString(lines[i+1]):
			kept[i] = true
			for i+1 < len(lines) && strings.Contains(lines[i+1], "|") {
				i++
				kept[i] = true
			}
		}
	}
	var out strings.Builder
	for i, line := range lines {
		out.WriteString(line)
		if i == len(lines)-1 {
			break
		}
		if line != "" && lines[i+1] != "" && !(kept[i] && kept[i+1]) {
			out.WriteString("  ")
		}
		out.WriteString("\n")
	}
	return out.String()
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

// Rich sends or edits a reply as a Telegram rich message when supported and beneficial.
// Returns handled=false when the caller should fall back to standard HTML delivery.
func (b *bot) Rich(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if !b.rich(markdown) {
		return gateway.Sent{}, false, nil
	}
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
	params["rich_message"] = map[string]any{"markdown": breaks(mentionedMarkdown(markdown, out.Mentions))}
	params["link_preview_options"] = map[string]any{"is_disabled": !b.link.Config.GetBool(telegramconfig.Previews)}
	err := b.paced(ctx, place.ID, func() error { return b.call(ctx, method, params, posted) })
	_, hushed := errors.AsType[*hush](err)
	switch refused, ok := errors.AsType[*failure](err); {
	case ok && strings.Contains(strings.ToLower(refused.Description), "message is not modified"):
		err = nil
	case unknownMethod(err):
		b.plain.Store(true)
		return gateway.Sent{}, false, nil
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

// DraftRich streams an in-progress reply as a formatted rich message draft when enabled and supported.
func (b *bot) DraftRich(ctx context.Context, place gateway.Chat, markdown string) bool {
	if !b.link.Config.GetBool(telegramconfig.RichDrafts) || b.plainDrafts.Load() || !b.rich(markdown) || marked(place.Thread) {
		return false
	}
	params := map[string]any{"chat_id": b.target(place.ID), "draft_id": draftOf(place), "rich_message": map[string]any{"markdown": breaks(markdown)},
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

// keep stores markdown for chat:id, pruning the oldest entries beyond richKept.
func (s *sayings) keep(chat, id, markdown string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Said[chat+":"+id] = saying{Text: markdown, At: time.Now().Unix()}
	if over := len(s.Said) - richKept; over > 0 {
		keys := slices.SortedFunc(maps.Keys(s.Said), func(x, y string) int { return cmp.Compare(s.Said[x].At, s.Said[y].At) })
		for _, key := range keys[:over] {
			delete(s.Said, key)
		}
	}
	if data, err := json.Marshal(s); err == nil {
		fsx.Write(s.path, data, 0o600)
	}
}

// of returns the saved Markdown text for chat:id, or empty if not found.
func (s *sayings) of(chat, id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Said[chat+":"+id].Text
}
