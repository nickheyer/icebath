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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters a rich message holds, how many of the rich messages the bot posted are remembered for when one is answered, and most
// of what one said that is kept
const (
	richLimit = 32768
	richKept  = 1000
	richHeld  = 2000
)

const richHint = "Telegram lays out rich Markdown in your replies, so use it where it makes an answer clearer: real tables with pipes, " +
	"task lists, headings, nested quotes, blocks that fold, footnotes and formulas between dollar signs. Prefer a table or a task list " +
	"to bullets made by hand for anything that compares or lists."

// What in a reply Telegram's HTML has no way to show, which only a rich message lays out
var (
	tableRule = regexp.MustCompile(`^[ \t]*\|?[ \t]*:?-+:?[ \t]*(?:\|[ \t]*:?-+:?[ \t]*)+\|?[ \t]*$`)
	taskItem  = regexp.MustCompile(`(?m)^\s*[-*]\s+\[[ xX]\]\s+`)
	foldTag   = regexp.MustCompile(`(?m)^<details\b|^</details>|^<summary\b|^</summary>`)
	folded    = regexp.MustCompile(`(?is)<details\b[^>]*>.*?</details>`)
	formula   = regexp.MustCompile(`(?is)\$\$.*?\$\$|\\\[.*?\\\]|\\\(.*?\\\)|` +
		`\\(?:sum|frac|alpha|beta|gamma|delta|theta|lambda|mu|pi|sigma|int|prod|sqrt|lim|infty|begin\{(?:equation|align|matrix|cases)\})`)
	cjk = regexp.MustCompile(`[\x{3040}-\x{30ff}\x{3400}-\x{4dbf}\x{4e00}-\x{9fff}\x{ac00}-\x{d7af}\x{f900}-\x{faff}\x{20000}-\x{323af}]`)
)

// Whether the reply holds what only a rich message lays out: a table, a task list, a block that folds or a formula set apart
func needsRich(markdown string) bool {
	for line := range strings.SplitSeq(markdown, "\n") {
		if tableRule.MatchString(line) {
			return true
		}
	}
	return taskItem.MatchString(markdown) || foldTag.MatchString(markdown) || strings.Contains(markdown, "$$")
}

// Whether the bot sends the reply as a rich message: the profile asks for that, the Bot API takes them, the reply holds what needs one
// and fits one, and nothing in it is known to show wrong in Telegram's apps, which a formula inside a block that folds does and, unless
// the profile says otherwise, Chinese, Japanese and Korean text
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

// The Markdown with each single line break made one Telegram keeps, which reads a line break alone as a space. Blocks of code and
// tables are left as they are, their lines being what they are made of
func breaks(markdown string) string {
	if !strings.Contains(markdown, "\n") {
		return markdown
	}
	lines := strings.Split(markdown, "\n")
	// Which lines are part of a block of code or a table
	kept := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		switch {
		case strings.Contains(lines[i], "```"):
			kept[i] = true
			// A fence that opens and closes on one line is no block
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

// Whether the failure says the Bot API knows no such method, as one of a server that is older than rich messages does
func unknownMethod(err error) bool {
	refused, ok := errors.AsType[*failure](err)
	if !ok {
		return false
	}
	said := strings.ToLower(refused.Description)
	return refused.Code == http.StatusNotFound || strings.Contains(said, "no such method") ||
		strings.Contains(said, "method") && (strings.Contains(said, "not found") || strings.Contains(said, "does not exist"))
}

// Posts a reply as a rich message in the chat's turn, or puts it in the place of the message that showed it being written. A reply that
// needs none, and one Telegram can't read as a rich message, is left to go as HTML. A Bot API that knows no rich messages is asked for no
// more of them. One Telegram refused otherwise, or was not asked for, was not posted, so it goes the usual way at once. One Telegram did
// not answer, or failed on, may stand in the chat, so the host posts it whole later rather than twice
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
		// The message changed is known already, so what Telegram answers a change with is not read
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
		// Telegram could not read the reply as a rich message, so it goes the way every other does
		b.link.Log().Debug().Err(err).Msg("Telegram took a reply as no rich message")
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

// Shows the draft of a reply laid out as the rich message it becomes, where the profile asks for that. Any failure leaves the draft to
// be shown the plain way, and a Bot API that knows no such drafts is asked for no more of them. A chat of a business account has no
// drafts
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

// The number the drafts of a chat carry, one for all of them so Telegram changes the draft smoothly, and never zero
func draftOf(place gateway.Chat) int64 {
	number := fnv.New32a()
	number.Write([]byte(place.ID + "\x00" + place.Thread))
	return int64(number.Sum32()>>1) + 1
}

// What one rich message the bot posted said, and when it was posted as seconds since 1970
type saying struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
}

// What the rich messages the bot posted said, kept in the profile's folder so a message answered after a restart is still known, by the
// chat and the number of each
type sayings struct {
	mu   sync.Mutex
	path string
	Said map[string]saying `json:"said"`
}

// Reads what the bot kept of its rich messages from its folder, nothing when it kept nothing yet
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

// Keeps what a rich message the bot posted said, the oldest giving way
func (s *sayings) keep(chat, id, markdown string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Said[chat+":"+id] = saying{Text: strs.Clip(markdown, richHeld), At: time.Now().Unix()}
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

// What the rich message of the bot said, empty when the bot kept nothing of it
func (s *sayings) of(chat, id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Said[chat+":"+id].Text
}
