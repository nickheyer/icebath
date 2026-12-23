package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// Long replies: a reply that needs more than splitMost messages goes out whole as one .md document instead, and each document stays
// well inside the 50 MB sendDocument cap.
const (
	splitMost     = 8
	replyFileMost = 45 << 20
	replyFiled    = "📎 Long reply: the full text is attached."
)

// Rich-part delivery: a block separator joins parts back into the original text, and resumed deliveries are kept for resumeKept.
const (
	blockSeparator = "\n\n"
	resumeKept     = 30 * time.Minute
	resumesMost    = 64
)

// Patterns for <details> blocks and table rows inside a rich reply.
var (
	detailsOpen  = lazyRegexp(`(?i)<details\b`)
	detailsClose = lazyRegexp(`(?i)</details\s*>`)
	summaryEnd   = lazyRegexp(`(?i)</summary\s*>`)
	tableRow     = lazyRegexp(`^\s*\|`)
)

// Block kinds of a rich reply split.
const (
	blockFence = iota + 1
	blockDetails
	blockTable
	blockText
)

// block is one Markdown block of a rich reply: a fence, a <details> element, a table, or a paragraph.
type block struct {
	kind  int
	lines []string
}

// runes returns the number of characters in s, the unit of the rich message cap.
func runes(s string) int { return utf8.RuneCountInString(s) }

// startsTable reports whether lines[at] opens a table: a pipe row, or a header row whose next line is the separator.
func startsTable(lines []string, at int) bool {
	return tableRow().MatchString(lines[at]) || strings.Contains(lines[at], "|") && at+1 < len(lines) && tableRule().MatchString(lines[at+1])
}

// startsDetails reports whether line opens a <details> element.
func startsDetails(line string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimLeft(line, " \t")), "<details")
}

// splitBlocks returns lines as fences, <details> elements (nested ones kept whole), tables, and paragraphs.
func splitBlocks(lines []string) []block {
	var blocks []block
	opens, closes, row := detailsOpen(), detailsClose(), tableRow()
	for at := 0; at < len(lines); {
		line := lines[at]
		if strings.TrimSpace(line) == "" {
			at++
			continue
		}
		if marker := fenceOpener(line); marker != "" {
			kept := []string{line}
			for at++; at < len(lines); {
				kept = append(kept, lines[at])
				closed := closesFence(lines[at], marker)
				at++
				if closed {
					break
				}
			}
			blocks = append(blocks, block{blockFence, kept})
			continue
		}
		if startsDetails(line) {
			var kept []string
			depth := 0
			for at < len(lines) {
				kept = append(kept, lines[at])
				depth += len(opens.FindAllStringIndex(lines[at], -1)) - len(closes.FindAllStringIndex(lines[at], -1))
				at++
				if depth <= 0 {
					break
				}
			}
			blocks = append(blocks, block{blockDetails, kept})
			continue
		}
		if startsTable(lines, at) {
			piped := row.MatchString(line)
			var kept []string
			for at < len(lines) && strings.TrimSpace(lines[at]) != "" && (row.MatchString(lines[at]) || !piped && strings.Contains(lines[at], "|")) {
				kept = append(kept, lines[at])
				at++
			}
			blocks = append(blocks, block{blockTable, kept})
			continue
		}
		kept := []string{line}
		for at++; at < len(lines) && strings.TrimSpace(lines[at]) != "" && fenceOpener(lines[at]) == "" && !startsDetails(lines[at]) &&
			!startsTable(lines, at); at++ {
			kept = append(kept, lines[at])
		}
		blocks = append(blocks, block{blockText, kept})
	}
	return blocks
}

// greedyLines groups lines into runs whose joined length is at most budget, cutting a line wider than budget by characters.
func greedyLines(lines []string, budget int, logged func(width int)) [][]string {
	budget = max(budget, 1)
	var groups [][]string
	var current []string
	size := 0
	for _, line := range lines {
		width := runes(line)
		if width > budget {
			if len(current) > 0 {
				groups = append(groups, current)
			}
			current, size = nil, 0
			cut := []rune(line)
			for start := 0; start < len(cut); start += budget {
				groups = append(groups, []string{string(cut[start:min(start+budget, len(cut))])})
			}
			logged(width)
			continue
		}
		if len(current) > 0 && size+1+width > budget {
			groups = append(groups, current)
			current, size = nil, 0
		}
		if len(current) > 0 {
			size++
		}
		current = append(current, line)
		size += width
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

// fitFence splits a fenced block, closing each part's fence and reopening it with its language tag.
func fitFence(lines []string, limit int, logged func(int)) []string {
	marker := strings.TrimSpace(fenceOpener(lines[0]))
	if marker == "" {
		marker = "```"
	}
	opener := strings.TrimRight(lines[0], " \t\r\n")
	closed := len(lines) > 1 && closesFence(lines[len(lines)-1], marker)
	body, closer := lines[1:], ""
	if closed {
		body, closer = lines[1:len(lines)-1], "\n"+marker
	}
	budget := limit - runes(opener) - runes(closer) - 2
	if budget < 1 {
		whole := []rune(strings.Join(lines, "\n"))
		return []string{string(whole[:min(limit, len(whole))])}
	}
	var out []string
	for _, group := range greedyLines(body, budget, logged) {
		out = append(out, opener+"\n"+strings.Join(group, "\n")+closer)
	}
	return out
}

// fitTable splits a table, repeating its header rows so every continuation part still renders.
func fitTable(lines []string, limit int, logged func(int)) []string {
	header := lines[:1]
	if len(lines) > 2 {
		header = lines[:2]
	}
	budget := limit - runes(strings.Join(header, "\n")) - 1
	rows := lines[len(header):]
	var out []string
	if budget < 1 || len(rows) == 0 {
		for _, group := range greedyLines(lines, limit, logged) {
			out = append(out, strings.Join(group, "\n"))
		}
		return out
	}
	for _, group := range greedyLines(rows, budget, logged) {
		out = append(out, strings.Join(append(append([]string{}, header...), group...), "\n"))
	}
	return out
}

// fitDetails splits a <details> element so every part closes it and the next reopens it with its <summary>, splitting the body
// recursively. It returns false when the element has no recognizable head or closing tag, or the head leaves no room.
func fitDetails(lines []string, limit int, logged func(int)) ([]string, bool) {
	text := strings.Join(lines, "\n")
	headEnd := summaryEnd().FindStringIndex(text)
	tail := strings.TrimRight(text, " \t\r\n")
	if headEnd == nil || !strings.HasSuffix(strings.ToLower(tail), "</details>") {
		return nil, false
	}
	head := text[:headEnd[1]]
	body := strings.Trim(text[headEnd[1]:len(tail)-len("</details>")], "\n")
	if detailsOpen().MatchString(head[1:]) {
		return nil, false
	}
	budget := limit - runes(head) - runes("\n\n\n\n</details>")
	if budget < 64 || strings.TrimSpace(body) == "" {
		return nil, false
	}
	var out []string
	for _, part := range splitParts(body, budget, logged) {
		out = append(out, head+"\n\n"+part+"\n\n</details>")
	}
	return out, true
}

// fitBlock returns a block as texts of at most limit characters, keeping its structure where possible.
func fitBlock(b block, limit int, logged func(int)) []string {
	text := strings.Join(b.lines, "\n")
	if runes(text) <= limit {
		return []string{text}
	}
	switch b.kind {
	case blockFence:
		return fitFence(b.lines, limit, logged)
	case blockTable:
		return fitTable(b.lines, limit, logged)
	case blockDetails:
		if fitted, ok := fitDetails(b.lines, limit, logged); ok {
			return fitted
		}
	}
	var out []string
	for _, group := range greedyLines(b.lines, limit, logged) {
		out = append(out, strings.Join(group, "\n"))
	}
	return out
}

// splitParts returns content as consecutive parts of at most limit characters split on block boundaries. Parts join back into content
// with a blank line whenever no block exceeds limit itself; a block that does is split with its fence reopened or its table header
// repeated. Content within limit comes back as the single original string.
func splitParts(content string, limit int, logged func(int)) []string {
	if limit <= 0 || runes(content) <= limit {
		return []string{content}
	}
	var pieces []string
	for _, b := range splitBlocks(strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")) {
		pieces = append(pieces, fitBlock(b, limit, logged)...)
	}
	var parts, current []string
	size := 0
	for _, piece := range pieces {
		added := runes(piece)
		if len(current) > 0 {
			added += len(blockSeparator)
		}
		if len(current) > 0 && size+added > limit {
			parts = append(parts, strings.Join(current, blockSeparator))
			current, size, added = nil, 0, runes(piece)
		}
		current = append(current, piece)
		size += added
	}
	if len(current) > 0 {
		parts = append(parts, strings.Join(current, blockSeparator))
	}
	return parts
}

// detailsBalanced reports whether text opens as many <details> elements as it closes.
func detailsBalanced(text string) bool {
	return len(detailsOpen().FindAllStringIndex(text, -1)) == len(detailsClose().FindAllStringIndex(text, -1))
}

// fits reports whether the markdown sent for content fits one rich message.
func fits(content string) bool {
	markdown, _ := richMarkdown(content)
	return runes(markdown) <= richLimit
}

// fittingParts returns the parts whose sent markdown fits the rich cap. Normalization grows a part a little, so a split whose parts
// overflow is redone with a smaller budget. It returns false when even the smallest budget overflows, one part already fits, or a part
// would cut a <details> element it cannot close and reopen.
func (b *bot) fittingParts(content string) ([]string, bool) {
	logged := func(width int) {
		b.link.Log().Warn().Int("width", width).Int("cap", richLimit).Msg("A line of a long rich reply exceeds the rich message cap and was cut")
	}
	var parts []string
	found := false
	for _, budget := range []int{richLimit, richLimit * 7 / 8, richLimit * 3 / 4} {
		parts = splitParts(content, budget, logged)
		if !slicesAll(parts, fits) {
			continue
		}
		found = true
		break
	}
	if !found || len(parts) <= 1 || detailsBalanced(content) && !slicesAll(parts, detailsBalanced) {
		return nil, false
	}
	return parts, true
}

// slicesAll reports whether every element of list satisfies keep.
func slicesAll(list []string, keep func(string) bool) bool {
	for _, each := range list {
		if !keep(each) {
			return false
		}
	}
	return true
}

// resumed records the parts of a reply already delivered, so a retried delivery sends only the rest.
type resumed struct {
	ids  []string
	done int
	at   time.Time
}

// resumeKey identifies a reply delivery to a chat by its target, edited message, and text.
func resumeKey(place gateway.Chat, into, markdown string) string {
	sum := fnv.New64a()
	sum.Write([]byte(markdown))
	return place.ID + "\x00" + place.Thread + "\x00" + into + "\x00" + strconv.FormatUint(sum.Sum64(), 16)
}

// resumeFrom returns the parts of a reply delivered by an earlier attempt.
func (b *bot) resumeFrom(key string) resumed {
	b.mu.Lock()
	defer b.mu.Unlock()
	kept, ok := b.resumes[key]
	if !ok || time.Since(kept.at) > resumeKept {
		delete(b.resumes, key)
		return resumed{}
	}
	return *kept
}

// resumeAt records the parts delivered so far, or forgets the delivery when done is negative.
func (b *bot) resumeAt(key string, ids []string, done int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if done < 0 {
		delete(b.resumes, key)
		return
	}
	for each, kept := range b.resumes {
		if time.Since(kept.at) > resumeKept || len(b.resumes) >= resumesMost && each != key {
			delete(b.resumes, each)
		}
	}
	b.resumes[key] = &resumed{ids: append([]string{}, ids...), done: done, at: time.Now()}
}

// telegramHTML returns the HTML dialect with pipe tables as row groups, since Telegram cannot show tables.
var telegramHTML = sync.OnceValue(func() markup.Dialect {
	d := markup.HTML
	d.TableRows = true
	return d
})

// render converts Markdown to the HTML Telegram messages carry, mapping LaTeX macros in prose to Unicode first.
func render(markdown string) string {
	return markup.Render(latexPlain(markdown), telegramHTML())
}

// chunks splits markdown into rendered message texts within the message limit, numbering them when there is more than one.
func chunks(markdown string) []string {
	parts := gateway.Split(markdown, messageLimit, render, markup.UTF16)
	if len(parts) < 2 {
		return parts
	}
	widest := fmt.Sprintf("\n(%d/%d)", 10*len(parts), 10*len(parts))
	parts = gateway.Split(markdown, max(messageLimit-markup.UTF16(render(widest)), 1), render, markup.UTF16)
	for i, part := range parts {
		place := fmt.Sprintf("(%d/%d)", i+1, len(parts))
		if strings.HasSuffix(part, "</pre>") || strings.HasSuffix(part, "</code>") {
			parts[i] = part + "\n" + place
		} else {
			parts[i] = part + " " + place
		}
	}
	return parts
}

// count returns how many messages the reply would take: its rich parts when it goes out rich, else its HTML chunks.
func (b *bot) count(markdown string) int {
	if b.rich(markdown) {
		if fits(markdown) {
			return 1
		}
		if parts, ok := b.fittingParts(markdown); ok && slicesAll(parts, b.richShape) {
			return len(parts)
		}
	}
	return len(chunks(markdown))
}

// anchored reports whether a reply taking parts messages keeps its reply anchor: a split reply drops it when Quote long replies is off,
// because some Telegram apps hide the first part of an anchored split reply, while private-chat topics keep it.
func (b *bot) anchored(place gateway.Chat, parts int) bool {
	return parts <= 1 || b.link.Config.GetBool(telegramconfig.AnchorSplit) || privateTopic(place)
}

// htmlCount returns how many HTML chunks a reply takes.
func htmlCount(markdown string) int { return len(chunks(markdown)) }

// overCap reports whether a reply taking count messages, after landed messages already posted for it, is past the per-reply message
// cap. Escaping, UTF-16 units, and line-break splits grow a text at most eightfold, so a text this short always fits and is never
// measured.
func overCap(markdown string, landed int, count func(string) int) bool {
	return runes(markdown)*8 > (splitMost-landed)*messageLimit && landed+count(markdown) > splitMost
}

// replyFiles cuts text into UTF-8 parts of at most most bytes, at a line break in the back half of a part and never inside a character.
func replyFiles(text string, most int) [][]byte {
	data := []byte(text)
	var parts [][]byte
	for len(data) > most {
		cut := strings.LastIndexByte(string(data[:most]), '\n') + 1
		if cut < most/2 {
			cut = most
			for cut > 0 && data[cut]&0xC0 == 0x80 {
				cut--
			}
		}
		parts = append(parts, data[:cut])
		data = data[cut:]
	}
	if len(data) > 0 || len(parts) == 0 {
		parts = append(parts, data)
	}
	return parts
}

// fileReply uploads markdown whole as reply-<id>.md documents (numbered past replyFileMost), the notice caption on the first unless
// captioned is false. It returns the documents' message IDs, or false when an upload failed and the reply should go out as messages.
func (b *bot) fileReply(ctx context.Context, place gateway.Chat, markdown, reply string, out gateway.Outgoing, captioned bool) ([]string, bool) {
	folder, err := os.MkdirTemp(b.scratch(), "telegram-reply-")
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("Long reply could not be staged as a file; sending it as messages")
		return nil, false
	}
	defer os.RemoveAll(folder)
	stem := make([]byte, 4)
	rand.Read(stem)
	parts := replyFiles(markdown, replyFileMost)
	var ids []string
	for i, part := range parts {
		name := "reply-" + hex.EncodeToString(stem) + ".md"
		if len(parts) > 1 {
			name = fmt.Sprintf("reply-%s-%d.md", hex.EncodeToString(stem), i+1)
		}
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, part, 0o600); err != nil {
			b.link.Log().Warn().Err(err).Msg("Long reply could not be staged as a file; sending it as messages")
			return nil, false
		}
		file := gateway.File{Kind: gateway.Document, Name: name, MIME: "text/markdown", Size: int64(len(part)), Path: path}
		posting := gateway.Outgoing{Silent: out.Silent}
		caption := ""
		if i == 0 {
			posting.Reply = reply
			if captioned {
				caption = replyFiled
			}
		}
		var m *message
		err := b.paced(ctx, place.ID, func() error {
			var err error
			m, err = b.file(ctx, place, posting, file, caption)
			return err
		})
		if err != nil || m == nil || m.ID == 0 {
			b.link.Log().Warn().Err(err).Str("file", name).Msg("Long reply file was not confirmed delivered; sending it as messages")
			return nil, false
		}
		ids = append(ids, strconv.FormatInt(m.ID, 10))
	}
	return ids, true
}

// filed hands a reply that count says is past the message cap off as a document. For a streamed reply (into set) the documents reply to
// the streamed message, which then shows the notice, so every message the host tracks stays valid. tried reports whether an upload was
// attempted, so a caller that recounts never uploads the same reply twice.
func (b *bot) filed(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing,
	count func(string) int) (sent gateway.Sent, ok, tried bool) {
	if !overCap(markdown, 0, count) {
		return gateway.Sent{}, false, false
	}
	if into == "" {
		ids, ok := b.fileReply(ctx, place, markdown, out.Reply, out, true)
		if !ok {
			return gateway.Sent{}, false, true
		}
		return gateway.Sent{IDs: ids}, true, true
	}
	ids, ok := b.fileReply(ctx, place, markdown, into, out, false)
	if !ok {
		return gateway.Sent{}, false, true
	}
	if err := b.Edit(ctx, place, into, gateway.Outgoing{Text: replyFiled}); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to mark the streamed reply as sent in a file")
	}
	return gateway.Sent{IDs: append([]string{into}, ids...)}, true, true
}

// handOff uploads a whole reply as a document when the rich parts already landed for it plus the HTML chunks its unsent rest takes pass
// the message cap, then deletes the landed parts once the upload is confirmed. It returns false when the rest should go out as chunks.
func (b *bot) handOff(ctx context.Context, place gateway.Chat, markdown, rest string, landed []string, out gateway.Outgoing) (gateway.Sent, bool) {
	if !overCap(markdown, len(landed), func(string) int { return htmlCount(rest) }) {
		return gateway.Sent{}, false
	}
	ids, ok := b.fileReply(ctx, place, markdown, "", out, true)
	if !ok {
		return gateway.Sent{}, false
	}
	for _, id := range landed {
		if err := b.Delete(ctx, place, id); err != nil {
			b.link.Log().Warn().Err(err).Str("message", id).Msg("Long reply was sent as a file but an earlier part could not be deleted")
		}
	}
	return gateway.Sent{IDs: ids}, true
}

// withdraw deletes the continuation parts a streamed reply's rich final posted after the message it edited, when the final failed for
// now: the host withdraws the streamed message and delivers the whole reply again later, so a kept part would show twice.
func (b *bot) withdraw(ctx context.Context, place gateway.Chat, into string, posted []string) {
	for _, id := range posted {
		if id == into {
			continue
		}
		if err := b.Delete(ctx, place, id); err != nil {
			b.link.Log().Warn().Err(err).Str("message", id).Msg("Failed to withdraw a part of a rich reply that will be sent again")
		}
	}
}

// unanchored delivers a split reply as HTML chunks without its reply anchor, resuming after the chunks an earlier attempt delivered.
func (b *bot) unanchored(ctx context.Context, place gateway.Chat, markdown string, out gateway.Outgoing) (gateway.Sent, error) {
	key := resumeKey(place, "", markdown)
	kept := b.resumeFrom(key)
	sent := gateway.Sent{IDs: kept.ids}
	for i, part := range chunks(markdown) {
		if i < kept.done {
			continue
		}
		posted, err := b.Send(ctx, place, gateway.Outgoing{Text: part, Silent: out.Silent, Role: out.Role, Mentions: out.Mentions,
			Private: out.Private, To: out.To})
		if err != nil {
			b.resumeAt(key, sent.IDs, i)
			return sent, err
		}
		sent.IDs = append(sent.IDs, posted.IDs...)
	}
	b.resumeAt(key, nil, -1)
	return sent, nil
}

// richParts delivers an oversized rich reply as several rich messages, or edits the first part into the streamed message into and sends
// the rest after it. A part refused for good after earlier parts landed sends the rest as HTML chunks; a transient failure leaves the
// landed parts recorded so the host's retry sends only the rest. It returns done=false when nothing was delivered and standard delivery
// should own the reply.
func (b *bot) richParts(ctx context.Context, place gateway.Chat, into, markdown string, parts []string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	key := resumeKey(place, into, markdown)
	kept := b.resumeFrom(key)
	sent := gateway.Sent{IDs: kept.ids}
	reply := out.Reply
	if !b.anchored(place, len(parts)) {
		reply = ""
	}
	for i, part := range parts {
		if i < kept.done {
			continue
		}
		var posted gateway.Sent
		var done bool
		var err error
		switch {
		case i == 0 && into != "":
			posted, done, err = b.richOne(ctx, place, into, part, out)
		case i == 0:
			posting := out
			posting.Reply = reply
			posted, done, err = b.richOne(ctx, place, "", part, posting)
		default:
			posting := out
			posting.Reply = ""
			if into != "" && len(sent.IDs) > 0 {
				posting.Reply = sent.IDs[len(sent.IDs)-1]
			}
			posted, done, err = b.richOne(ctx, place, "", part, posting)
		}
		switch {
		case !done && len(sent.IDs) == 0:
			b.resumeAt(key, nil, -1)
			return gateway.Sent{}, false, err
		case !done:
			b.link.Log().Warn().Int("landed", len(sent.IDs)).Msg("Telegram refused a part of a long rich reply; sending the rest as formatted text")
			rest := strings.Join(parts[i:], blockSeparator)
			plain := gateway.Outgoing{Silent: out.Silent, Role: out.Role, Mentions: out.Mentions, Private: out.Private, To: out.To}
			// The landed parts and the chunks of the rest can pass the message cap the rich parts stayed under: the whole reply then goes
			// out as one file instead.
			if into == "" {
				if filed, ok := b.handOff(ctx, place, markdown, rest, sent.IDs, plain); ok {
					b.resumeAt(key, nil, -1)
					return filed, true, nil
				}
			}
			landed := slices.Clone(sent.IDs)
			tail, failed := b.unanchored(ctx, place, rest, plain)
			sent.IDs = append(sent.IDs, tail.IDs...)
			if failed != nil {
				if into != "" {
					b.withdraw(ctx, place, into, sent.IDs)
					b.resumeAt(key, nil, -1)
					b.resumeAt(resumeKey(place, "", rest), nil, -1)
					return gateway.Sent{IDs: []string{into}}, true, failed
				}
				// A retry sends part i again, whose own chunk delivery resumes after the chunks already in the chat.
				b.resumeAt(key, landed, i)
				return sent, true, failed
			}
			b.resumeAt(key, nil, -1)
			return sent, true, nil
		case err != nil:
			switch {
			case into != "":
				b.withdraw(ctx, place, into, sent.IDs)
				b.resumeAt(key, nil, -1)
				return gateway.Sent{IDs: []string{into}}, true, err
			case len(sent.IDs) == 0:
				b.resumeAt(key, nil, -1)
			default:
				b.resumeAt(key, sent.IDs, i)
			}
			return sent, true, err
		}
		sent.IDs = append(sent.IDs, posted.IDs...)
	}
	b.resumeAt(key, nil, -1)
	b.link.Log().Info().Int("parts", len(parts)).Msg("Delivered a long rich reply in parts")
	return sent, true, nil
}
