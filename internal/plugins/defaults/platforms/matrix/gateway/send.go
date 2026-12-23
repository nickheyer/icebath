package gateway

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Voice message waveform sample count and peak amplitude.
const (
	wavePoints = 30
	waveTop    = 1024
)

// Duplicate reaction error returned when this account already reacted with the same emoji.
var duplicate = mautrix.RespError{ErrCode: "M_DUPLICATE_ANNOTATION"}

var (
	// Matrix user ID pattern (@user:server) for mention linking.
	userID = lazyRegexp(`@[0-9A-Za-z._=/+-]+:[0-9A-Za-z.-]+(?::\d+)?`)
	// Fenced code blocks, inline code spans, and Markdown links skipped by mention/math parsing.
	spared = lazyRegexp("(?s)```.*?```|`[^`\n]+`|\\[[^\\]]+\\]\\([^)]+\\)")
	// Block ($$...$$) and inline ($...$) LaTeX math patterns.
	blockMath  = lazyRegexp(`\$\$([^\n$]+?)\$\$`)
	inlineMath = lazyRegexp(`\$([^\n$]+?)\$`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Send posts formatted text and encrypted/unencrypted file attachments to a Matrix room.
func (a *account) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	room := id.RoomID(place.ID)
	post := func(content *event.MessageEventContent) error {
		ctx, cancel := context.WithTimeout(ctx, callLimit)
		defer cancel()
		posted, err := a.client.SendMessageEvent(ctx, room, event.EventMessage, content)
		if err != nil {
			return settledSend(err)
		}
		sent.IDs = append(sent.IDs, string(posted.EventID))
		a.wrote(posted.EventID)
		a.mu.Lock()
		a.origins.put(posted.EventID, origin{sender: a.client.UserID, thread: place.Thread})
		if content.Mentions != nil {
			a.called.put(posted.EventID, *content.Mentions)
		}
		a.mu.Unlock()
		return nil
	}
	reply := out.Reply
	if out.Text != "" {
		if err := post(a.text(ctx, place, out)); err != nil {
			return sent, err
		}
		reply = ""
	}
	for _, file := range out.Files {
		content, err := a.upload(ctx, room, file)
		if err != nil {
			return sent, err
		}
		content.Mentions = a.mentions(ctx, place, nil, false, reply)
		a.related(content, place, reply)
		if err := post(content); err != nil {
			return sent, err
		}
		reply = ""
	}
	if place.Thread != "" && len(sent.IDs) > 0 {
		a.took(id.EventID(place.Thread), true)
	}
	return sent, nil
}

// text builds a Matrix MessageEventContent with plain and HTML bodies, mentions, and relations.
// HTML formatting is omitted if the serialized payload exceeds contentLimit.
func (a *account) text(ctx context.Context, place gateway.Chat, out gateway.Outgoing) *event.MessageEventContent {
	users, everyone, linked := calls(out.Text, out.Mentions)
	called := &event.Mentions{}
	if out.Role != gateway.Progress {
		called = a.mentions(ctx, place, users, everyone, out.Reply)
	}
	prepared, set := maths(linked)
	formatted := strings.ReplaceAll(markup.Render(prepared, htmlDialect()), "\n", "<br>")
	for i, shown := range set {
		formatted = strings.ReplaceAll(formatted, "\U0000E000"+strconv.Itoa(i)+"\U0000E001", shown)
	}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: markup.Render(out.Text, markup.Plain), Format: event.FormatHTML,
		FormattedBody: formatted, Mentions: called}
	if out.Silent {
		content.MsgType = event.MsgNotice
	}
	a.related(content, place, out.Reply)
	if encoded, err := json.Marshal(content); err == nil && len(encoded) > contentLimit {
		content.Format, content.FormattedBody = "", ""
	}
	return content
}

// mentions builds m.mentions for explicitly mentioned users, replied-to senders, and optional @room.
func (a *account) mentions(ctx context.Context, place gateway.Chat, users []id.UserID, everyone bool, reply string) *event.Mentions {
	called := &event.Mentions{Room: everyone && a.link.Config.GetBool(matrixconfig.RoomMentions)}
	if reply != "" {
		called.Add(a.from(ctx, id.RoomID(place.ID), id.EventID(reply)).sender)
	}
	for _, user := range users {
		called.Add(user)
	}
	called.UserIDs = slices.DeleteFunc(called.UserIDs, func(user id.UserID) bool { return user == a.client.UserID })
	return called
}

// from resolves the sender and thread root for a room event from cache or the homeserver.
func (a *account) from(ctx context.Context, room id.RoomID, message id.EventID) origin {
	a.mu.Lock()
	known, ok := a.origins.get(message)
	a.mu.Unlock()
	if ok {
		return known
	}
	first := a.find(ctx, room, message)
	if first == nil {
		return origin{}
	}
	return origin{sender: first.Sender, thread: string(relation(first).GetThreadParent())}
}

// calls extracts mentioned user IDs and @room flags outside code/links and converts mentions to matrix.to links.
func calls(markdown string, named []gateway.Mention) ([]id.UserID, bool, string) {
	var users []id.UserID
	everyone := false
	var out strings.Builder
	// Matched mention spans, resolved longest-first at each offset.
	type call struct {
		start, end int
		user       id.UserID
	}
	ids := userID()
	link := func(text string) {
		for _, at := range spots(text, "@room") {
			after, _ := utf8.DecodeRuneInString(text[at[1]:])
			if text[at[0]:at[1]] == "@room" && (at[0] == 0 || text[at[0]-1] != '/') && after != ':' && after != '-' {
				everyone = true
			}
		}
		var found []call
		for _, at := range ids.FindAllStringIndex(text, -1) {
			start, end := at[0], at[1]
			// Trim trailing sentence punctuation from matched Matrix IDs.
			for end > start && strings.ContainsRune(".-", rune(text[end-1])) {
				end--
			}
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			user := id.UserID(text[start:end])
			if _, _, err := user.Parse(); err == nil && (start == 0 || !wordy(before) && before != '/') {
				found = append(found, call{start: start, end: end, user: user})
			}
		}
		for _, mention := range named {
			user := id.UserID(mention.Person.ID)
			if _, _, err := user.Parse(); err != nil {
				continue
			}
			for _, at := range spots(text, mention.Text) {
				found = append(found, call{start: at[0], end: at[1], user: user})
			}
		}
		slices.SortFunc(found, func(x, y call) int { return cmp.Or(x.start-y.start, (y.end-y.start)-(x.end-x.start)) })
		last := 0
		for _, each := range found {
			if each.start < last {
				continue
			}
			if !slices.Contains(users, each.user) {
				users = append(users, each.user)
			}
			shown := strings.NewReplacer("[", `\[`, "]", `\]`).Replace(text[each.start:each.end])
			out.WriteString(text[last:each.start])
			out.WriteString("[" + shown + "](https://matrix.to/#/" + string(each.user) + ")")
			last = each.end
		}
		out.WriteString(text[last:])
	}
	last := 0
	for _, at := range spared().FindAllStringIndex(markdown, -1) {
		link(markdown[last:at[0]])
		out.WriteString(markdown[at[0]:at[1]])
		last = at[1]
	}
	link(markdown[last:])
	return users, everyone, out.String()
}

// maths replaces LaTeX math spans outside code with private placeholders and returns their Matrix HTML tags.
func maths(markdown string) (string, []string) {
	var set []string
	aside := func(tag, tex string) string {
		escaped := html.EscapeString(strings.TrimSpace(tex))
		set = append(set, "<"+tag+` data-mx-maths="`+escaped+`"><code>`+escaped+"</code></"+tag+">")
		return "\U0000E000" + strconv.Itoa(len(set)-1) + "\U0000E001"
	}
	lines := strings.Split(markdown, "\n")
	fence := ""
	block, inline := blockMath(), inlineMath()
	for i, line := range lines {
		// Skip fenced code blocks.
		if trimmed := strings.TrimLeft(line, " "); strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marks := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
			switch {
			case fence == "":
				fence = marks
			case marks[0] == fence[0] && len(marks) >= len(fence) && strings.TrimSpace(trimmed[len(marks):]) == "":
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		// Skip inline code spans between backticks.
		parts := strings.Split(line, "`")
		for j := 0; j < len(parts); j += 2 {
			parts[j] = block.ReplaceAllStringFunc(parts[j], func(found string) string {
				return aside("div", found[2:len(found)-2])
			})
			var kept strings.Builder
			last := 0
			for _, at := range inline.FindAllStringSubmatchIndex(parts[j], -1) {
				text, tex := parts[j], parts[j][at[2]:at[3]]
				before, _ := utf8.DecodeLastRuneInString(text[:at[0]])
				after, _ := utf8.DecodeRuneInString(text[at[1]:])
				if at[0] > 0 && (wordy(before) || before == '\\' || before == '$') || at[1] < len(text) && wordy(after) ||
					strings.TrimSpace(tex) != tex {
					continue
				}
				kept.WriteString(text[last:at[0]])
				kept.WriteString(aside("span", tex))
				last = at[1]
			}
			kept.WriteString(parts[j][last:])
			parts[j] = kept.String()
		}
		lines[i] = strings.Join(parts, "`")
	}
	return strings.Join(lines, "\n"), set
}

// related attaches thread and reply relations to content.
func (a *account) related(content *event.MessageEventContent, place gateway.Chat, reply string) {
	switch {
	case place.Thread != "" && reply != "":
		content.RelatesTo = (&event.RelatesTo{}).SetThread(id.EventID(place.Thread), "").SetReplyTo(id.EventID(reply))
	case place.Thread != "":
		content.RelatesTo = (&event.RelatesTo{}).SetThread(id.EventID(place.Thread), id.EventID(place.Thread))
	case reply != "":
		content.RelatesTo = (&event.RelatesTo{}).SetReplyTo(id.EventID(reply))
	}
}

// Returns the Matrix HTML dialect, which preserves newlines inside <pre> blocks.
var htmlDialect = sync.OnceValue(func() markup.Dialect {
	d := markup.HTML
	d.Heading = func(level int, text string) string {
		return fmt.Sprintf("<h%d>%s</h%d>", min(level, 6), text, min(level, 6))
	}
	d.Strike = func(inner string) string { return "<del>" + inner + "</del>" }
	d.Spoiler = func(inner string) string { return "<span data-mx-spoiler>" + inner + "</span>" }
	// Render small lines (such as reasoning summaries) as subscript text.
	d.Small = func(text string) string { return "<sub>" + text + "</sub>" }
	d.Pre = func(language, code string) string {
		// Encode newlines as &#10; before global newline-to-<br> replacement.
		code = strings.ReplaceAll(strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(code), "\n", "&#10;")
		if language != "" {
			return `<pre><code class="language-` + language + `">` + code + "</code></pre>"
		}
		return "<pre><code>" + code + "</code></pre>"
	}
	return d
})

// upload encrypts (in encrypted rooms) and uploads an attachment to the Matrix media repository.
func (a *account) upload(ctx context.Context, room id.RoomID, file gateway.File) (*event.MessageEventContent, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	most := a.largest(ctx)
	if most > 0 && file.Size > most {
		return nil, gateway.Refuse(fmt.Errorf("%s exceeds the homeserver's %s upload limit.", name, strs.Size(float64(most))))
	}
	body, _, err := a.link.Open(ctx, file)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(body)
	body.Close()
	if err != nil {
		return nil, err
	}
	if most > 0 && int64(len(data)) > most {
		return nil, gateway.Refuse(fmt.Errorf("%s exceeds the homeserver's %s upload limit.", name, strs.Size(float64(most))))
	}
	kind := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), http.DetectContentType(data))
	content := &event.MessageEventContent{MsgType: event.MsgFile, Body: name, FileName: name,
		Info: &event.FileInfo{MimeType: kind, Size: len(data)}}
	lasts := time.Duration(file.Seconds * float64(time.Second))
	switch file.Kind {
	case gateway.Image, gateway.Sticker, gateway.Animation:
		content.MsgType = event.MsgImage
	case gateway.Audio:
		content.MsgType, content.Info.Duration = event.MsgAudio, int(lasts.Milliseconds())
	case gateway.Voice:
		content.MsgType, content.MSC3245Voice = event.MsgAudio, &event.MSC3245Voice{}
		length, wave := opus(data)
		if length <= 0 {
			length = lasts
		}
		content.Info.Duration = int(length.Milliseconds())
		content.MSC1767Audio = &event.MSC1767Audio{Duration: content.Info.Duration, Waveform: wave}
	case gateway.Video:
		content.MsgType, content.Info.Duration = event.MsgVideo, int(lasts.Milliseconds())
	}
	encrypted, err := a.client.StateStore.IsEncrypted(ctx, room)
	if err != nil {
		return nil, settled(err)
	}
	sentAs := kind
	if encrypted {
		sealed := attachment.NewEncryptedFile()
		sealed.EncryptInPlace(data)
		content.File, sentAs = &event.EncryptedFileInfo{EncryptedFile: *sealed}, "application/octet-stream"
	}
	uploaded, err := a.client.UploadBytes(ctx, data, sentAs)
	if err != nil {
		return nil, settled(err)
	}
	if encrypted {
		content.File.URL = uploaded.ContentURI.CUString()
	} else {
		content.URL = uploaded.ContentURI.CUString()
	}
	return content, nil
}

// opus extracts duration and a normalized amplitude waveform from an Ogg/Opus byte stream.
func opus(data []byte) (time.Duration, []int) {
	var sizes []int
	var last uint64
	skip, held, packets := 0, 0, 0
	for at := 0; at+27 <= len(data); {
		if string(data[at:at+4]) != "OggS" {
			return 0, nil
		}
		granule := binary.LittleEndian.Uint64(data[at+6 : at+14])
		segments := int(data[at+26])
		if at+27+segments > len(data) {
			break
		}
		body := at + 27 + segments
		for _, lace := range data[at+27 : at+27+segments] {
			held += int(lace)
			if body+int(lace) > len(data) {
				return 0, nil
			}
			// Segments shorter than 255 bytes terminate a lacing packet.
			if lace < 255 {
				start := body + int(lace) - held
				switch packets {
				case 0:
					// OpusHead header packet specifies pre-skip samples at bytes 10..12.
					if start < 0 || held < 19 || string(data[start:start+8]) != "OpusHead" {
						return 0, nil
					}
					skip = int(binary.LittleEndian.Uint16(data[start+10 : start+12]))
				case 1:
				default:
					sizes = append(sizes, held)
				}
				packets++
				held = 0
			}
			body += int(lace)
		}
		// A page with no completed packets uses MaxUint64 as its granule position.
		if granule != math.MaxUint64 {
			last = granule
		}
		at = body
	}
	if packets < 2 || len(sizes) == 0 || last <= uint64(skip) {
		return 0, nil
	}
	length := time.Duration(float64(last-uint64(skip)) / 48000 * float64(time.Second))
	points := min(wavePoints, len(sizes))
	levels := make([]float64, points)
	most := 0.0
	for i := range levels {
		from := i * len(sizes) / points
		to := max((i+1)*len(sizes)/points, from+1)
		sum := 0
		for _, size := range sizes[from:to] {
			sum += size
		}
		levels[i] = float64(sum) / float64(to-from)
		most = max(most, levels[i])
	}
	// Leave waveform zeroed when audio is completely silent.
	wave := make([]int, points)
	for i, level := range levels {
		if most > 0 {
			wave[i] = int(math.Round(level / most * waveTop))
		}
	}
	return length, wave
}

// largest fetches and caches the homeserver's max upload size (0 if unknown or unlimited).
func (a *account) largest(ctx context.Context) int64 {
	a.mu.Lock()
	most := a.most
	a.mu.Unlock()
	if most != 0 {
		return max(most, 0)
	}
	asking, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	found, err := a.client.GetMediaConfig(asking)
	if err != nil {
		return 0
	}
	most = found.UploadSize
	if most <= 0 {
		// Sentinel -1 indicates no server-configured limit so we do not re-query.
		most = -1
	}
	a.mu.Lock()
	a.most = most
	a.mu.Unlock()
	return max(most, 0)
}

// settled marks permanent permission/not-found errors as non-retryable.
func settled(err error) error {
	if errors.Is(err, mautrix.MForbidden) || errors.Is(err, mautrix.MNotFound) {
		return gateway.Refuse(fmt.Errorf("Matrix rejected the request: %w", err))
	}
	return err
}

// settledSend is settled for a message posted to a room: the homeserver forbidding it (the bot left, was removed or banned) or not
// knowing the room proves the bot lost the room for good, so scheduled deliveries stop trying it until it is reached again.
func settledSend(err error) error {
	if errors.Is(err, mautrix.MForbidden) || errors.Is(err, mautrix.MNotFound) {
		return gateway.RefuseGone(fmt.Errorf("Matrix rejected the request: %w", err))
	}
	return err
}

// Edit posts an m.replace edit event, notifying only newly added mentions.
func (a *account) Edit(ctx context.Context, place gateway.Chat, target string, out gateway.Outgoing) error {
	message := id.EventID(target)
	out.Reply = ""
	content := a.text(ctx, gateway.Chat{ID: place.ID}, out)
	whole := *content.Mentions
	content.SetEdit(message)
	a.mu.Lock()
	before, _ := a.called.get(message)
	a.mu.Unlock()
	before.UserIDs = slices.Clone(before.UserIDs)
	for _, user := range whole.UserIDs {
		if !before.Has(user) {
			content.Mentions.Add(user)
		}
	}
	content.Mentions.Room = whole.Room && !before.Room
	posted, err := a.client.SendMessageEvent(ctx, id.RoomID(place.ID), event.EventMessage, content)
	if err != nil {
		if wait := later(err); wait > 0 {
			return &gateway.Later{Err: fmt.Errorf("Rate-limited while editing message: %w", err),
				Until: time.Now().Add(wait)}
		}
		return settled(err)
	}
	for _, user := range whole.UserIDs {
		before.Add(user)
	}
	before.Room = before.Room || whole.Room
	a.mu.Lock()
	a.called.put(message, before)
	changes, _ := a.edits.get(message)
	a.edits.put(message, append(slices.Clone(changes), posted.EventID))
	a.mu.Unlock()
	return nil
}

// Delete redacts the target event and asynchronously redacts its associated edit events.
func (a *account) Delete(ctx context.Context, place gateway.Chat, target string) error {
	room, message := id.RoomID(place.ID), id.EventID(target)
	changes := a.changes(ctx, room, message)
	if _, err := a.client.RedactEvent(ctx, room, message); err != nil {
		return settled(err)
	}
	a.mu.Lock()
	a.edits.drop(message)
	a.mu.Unlock()
	if len(changes) == 0 {
		return nil
	}
	a.background(func(ctx context.Context) {
		for _, change := range changes {
			if _, err := a.client.RedactEvent(ctx, room, change); err != nil {
				if ctx.Err() != nil {
					return
				}
				a.link.Log().Debug().Stringer("room", room).Err(err).Msg("Failed to redact edit event for deleted message")
			}
		}
	})
	return nil
}

// changes returns edit event IDs for message from local cache and the homeserver.
func (a *account) changes(ctx context.Context, room id.RoomID, message id.EventID) []id.EventID {
	a.mu.Lock()
	known, _ := a.edits.get(message)
	a.mu.Unlock()
	found := slices.Clone(known)
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	from := ""
	for range 10 {
		page, err := a.client.GetRelations(asking, room, message, &mautrix.ReqGetRelations{RelationType: event.RelReplace, From: from,
			Limit: 100})
		if err != nil {
			a.link.Log().Debug().Stringer("room", room).Err(err).Msg("Failed to query message edit history")
			break
		}
		for _, change := range page.Chunk {
			if change != nil && change.Sender == a.client.UserID && !slices.Contains(found, change.ID) {
				found = append(found, change.ID)
			}
		}
		if page.NextBatch == "" {
			break
		}
		from = page.NextBatch
	}
	return found
}

// Typing sends a Matrix typing notification and clears it when ctx cancels.
func (a *account) Typing(ctx context.Context, place gateway.Chat) error {
	room := id.RoomID(place.ID)
	if _, err := a.client.UserTyping(ctx, room, true, typingFor); err != nil {
		return err
	}
	ends := ctx.Done()
	if ends == nil {
		return nil
	}
	a.mu.Lock()
	known := a.typing[room] == ends
	a.typing[room] = ends
	a.mu.Unlock()
	if !known {
		context.AfterFunc(ctx, func() { a.quiet(room, ends) })
	}
	return nil
}

// quiet clears the typing indicator if no newer Typing call replaced ended.
func (a *account) quiet(room id.RoomID, ended <-chan struct{}) {
	a.mu.Lock()
	last := a.typing[room] == ended
	if last {
		delete(a.typing, room)
	}
	a.mu.Unlock()
	if !last || a.running.Err() != nil {
		return
	}
	stopping, cancel := context.WithTimeout(a.running, 10*time.Second)
	defer cancel()
	if _, err := a.client.UserTyping(stopping, room, false, 0); err != nil {
		a.link.Log().Debug().Stringer("room", room).Err(err).Msg("Failed to clear typing indicator")
	}
}

// React sends an m.reaction event for target and caches its event ID for Unreact.
func (a *account) React(ctx context.Context, place gateway.Chat, target, emoji string) error {
	room, key := id.RoomID(place.ID), target+" "+uncoloured(emoji)
	a.mu.Lock()
	_, set := a.marks.get(key)
	a.mu.Unlock()
	if set {
		return nil
	}
	posted, err := a.client.SendReaction(ctx, room, id.EventID(target), emoji)
	mark := id.EventID("")
	switch {
	case errors.Is(err, duplicate):
		if mark = a.mark(ctx, room, id.EventID(target), emoji); mark == "" {
			return nil
		}
	case err != nil:
		return settled(err)
	default:
		mark = posted.EventID
	}
	a.mu.Lock()
	a.marks.put(key, mark)
	a.mu.Unlock()
	return nil
}

// Unreact redacts this account's reaction event on target.
func (a *account) Unreact(ctx context.Context, place gateway.Chat, target, emoji string) error {
	room, key := id.RoomID(place.ID), target+" "+uncoloured(emoji)
	a.mu.Lock()
	mark, _ := a.marks.get(key)
	a.marks.drop(key)
	a.mu.Unlock()
	if mark == "" {
		if mark = a.mark(ctx, room, id.EventID(target), emoji); mark == "" {
			return nil
		}
	}
	_, err := a.client.RedactEvent(ctx, room, mark)
	return settled(err)
}

// mark finds the reaction event ID placed by this account for emoji on target.
func (a *account) mark(ctx context.Context, room id.RoomID, target id.EventID, emoji string) id.EventID {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	from := ""
	for range 10 {
		found, err := a.client.GetRelations(asking, room, target, &mautrix.ReqGetRelations{RelationType: event.RelAnnotation, From: from,
			Limit: 100})
		if err != nil {
			a.link.Log().Debug().Stringer("room", room).Err(err).Msg("Failed to query message reactions")
			return ""
		}
		for _, mark := range found.Chunk {
			if mark == nil || mark.Sender != a.client.UserID {
				continue
			}
			if mark.RoomID == "" {
				mark.RoomID = room
			}
			if mark.Type == event.EventEncrypted && mark.Content.ParseRaw(mark.Type) == nil {
				if decrypted, err := a.keys.Decrypt(asking, mark); err == nil {
					mark = decrypted
				}
			}
			if uncoloured(relation(mark).GetAnnotationKey()) == uncoloured(emoji) {
				return mark.ID
			}
		}
		if found.NextBatch == "" {
			return ""
		}
		from = found.NextBatch
	}
	return ""
}

// uncoloured strips variation selector-16 (U+FE0F) so emoji comparisons match across clients.
func uncoloured(emoji string) string {
	return strings.ReplaceAll(emoji, "\U0000FE0F", "")
}

// Thread starts or attaches to a Matrix thread under the given event ID, posting a root message if under is empty.
func (a *account) Thread(ctx context.Context, place gateway.Chat, under, name string) (gateway.Chat, error) {
	place.Thread = ""
	if under == "" {
		posted, err := a.Send(ctx, place, gateway.Outgoing{Text: strs.Filled(name, "Transferred session")})
		if err != nil {
			return gateway.Chat{}, err
		}
		if under = posted.ID(); under == "" {
			return gateway.Chat{}, errors.New("Homeserver did not return an event ID for the new thread root.")
		}
	}
	a.took(id.EventID(under), true)
	place.Thread = under
	return place, nil
}

// ThreadsDirect reports whether new direct messages always start a Matrix thread.
func (a *account) ThreadsDirect(gateway.Chat) bool {
	return a.link.Config.GetString(matrixconfig.DirectThreads) == matrixconfig.ThreadsAlways
}

// Confidential reports that a direct chat here reaches only the person in it, so /login may post a sign-in link and code there. A
// room marked direct in m.direct can hold more people, so it counts only while the bot and one other person are its only joined or
// invited members, and not when the count cannot be read.
func (a *account) Confidential(chat gateway.Chat) bool {
	if chat.Kind != gateway.Direct || chat.ID == "" {
		return false
	}
	return a.about(a.running, id.RoomID(chat.ID)).people == 2
}
