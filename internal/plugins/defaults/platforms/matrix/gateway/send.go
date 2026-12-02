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
	"time"
	"unicode/utf8"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	matrixconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Points of the line a player of Matrix draws for a voice message, and the loudest a point is
const (
	wavePoints = 30
	waveTop    = 1024
)

// A mark the homeserver refuses as the account set the same one on the message already
var duplicate = mautrix.RespError{ErrCode: "M_DUPLICATE_ANNOTATION"}

var (
	// An id of Matrix written in a reply, such as @name:example.org, which calls on its person
	userID = regexp.MustCompile(`@[0-9A-Za-z._=/+-]+:[0-9A-Za-z.-]+(?::\d+)?`)
	// What ids and math are not looked for in: blocks of code, code within a line, and links
	spared = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`|\\[[^\\]]+\\]\\([^)]+\\)")
	// Math written between two dollar signs on each side, and between one on each side
	blockMath  = regexp.MustCompile(`\$\$([^\n$]+?)\$\$`)
	inlineMath = regexp.MustCompile(`\$([^\n$]+?)\$`)
)

// Posts the message: its text formatted, then each file uploaded, encrypted first in a room that is, the first of them answering the
// message named. What is posted in a thread is the account's part in it
func (a *account) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	room := id.RoomID(place.ID)
	post := func(content *event.MessageEventContent) error {
		ctx, cancel := context.WithTimeout(ctx, callLimit)
		defer cancel()
		posted, err := a.client.SendMessageEvent(ctx, room, event.EventMessage, content)
		if err != nil {
			return settled(err)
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

// A message of text as Matrix takes it: the Markdown as plain text and as HTML, tied to the thread of the chat and the message it
// answers, calling on whom it names by their ids and as the host found them named. Lines of the work on a reply call on nobody, whatever
// they name, and a message that makes no sound goes as a notice, which Matrix rings no phone for. Past the most an event holds, the
// HTML is left out and the text goes plain
func (a *account) text(ctx context.Context, place gateway.Chat, out gateway.Outgoing) *event.MessageEventContent {
	users, everyone, linked := calls(out.Text, out.Mentions)
	called := &event.Mentions{}
	if out.Role != gateway.Progress {
		called = a.mentions(ctx, place, users, everyone, out.Reply)
	}
	prepared, set := maths(linked)
	formatted := strings.ReplaceAll(markup.Render(prepared, htmlDialect), "\n", "<br>")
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

// Whom a message calls on, which is said even when it is nobody so no name written in it calls on anyone: the people whose ids it writes
// and the one who wrote the message it answers, and everyone in the room where it writes @room and the profile lets replies do so. The
// account never calls on itself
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

// Who wrote a message of the room and the thread it was written in: as remembered of one the host was handed or the account posted, as
// the homeserver tells of any other; nothing when it does not hand the message out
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

// The ids of Matrix a reply writes outside code and links and the people the host found it names there, each a person it calls on;
// whether it writes @room there; and the reply with each such id or name a link to its person, which the apps of Matrix show as a pill
func calls(markdown string, named []gateway.Mention) ([]id.UserID, bool, string) {
	var users []id.UserID
	everyone := false
	var out strings.Builder
	// Words of the text that call a person, the longest of those that start in one place taken
	type call struct {
		start, end int
		user       id.UserID
	}
	link := func(text string) {
		for _, at := range spots(text, "@room") {
			after, _ := utf8.DecodeRuneInString(text[at[1]:])
			if text[at[0]:at[1]] == "@room" && (at[0] == 0 || text[at[0]-1] != '/') && after != ':' && after != '-' {
				everyone = true
			}
		}
		var found []call
		for _, at := range userID.FindAllStringIndex(text, -1) {
			start, end := at[0], at[1]
			// An id ends before the marks of the sentence it runs into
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
	for _, at := range spared.FindAllStringIndex(markdown, -1) {
		link(markdown[last:at[0]])
		out.WriteString(markdown[at[0]:at[1]])
		last = at[1]
	}
	link(markdown[last:])
	return users, everyone, out.String()
}

// The Markdown with each piece of math written between dollar signs outside code put aside, as Element sets math the HTML marks for it:
// two signs on each side of math set on its own, one on each side of math within a line. A dollar sign after a letter, a digit, a
// backslash or another dollar sign opens none, nor does a pair whose closing sign a letter or a digit follows, or whose math starts or
// ends with a space, as prices are written so. What is put aside is the HTML of each, in order, each in the text as a private mark with
// its number
func maths(markdown string) (string, []string) {
	var set []string
	aside := func(tag, tex string) string {
		escaped := html.EscapeString(strings.TrimSpace(tex))
		set = append(set, "<"+tag+` data-mx-maths="`+escaped+`"><code>`+escaped+"</code></"+tag+">")
		return "\U0000E000" + strconv.Itoa(len(set)-1) + "\U0000E001"
	}
	lines := strings.Split(markdown, "\n")
	fence := ""
	for i, line := range lines {
		// A block of code is left as it is, from the fence that opens it to the one that closes it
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
		// So is code within the line, between backticks
		parts := strings.Split(line, "`")
		for j := 0; j < len(parts); j += 2 {
			parts[j] = blockMath.ReplaceAllStringFunc(parts[j], func(found string) string {
				return aside("div", found[2:len(found)-2])
			})
			var kept strings.Builder
			last := 0
			for _, at := range inlineMath.FindAllStringSubmatchIndex(parts[j], -1) {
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

// Ties a message to the thread of the chat and to the message it answers. In a thread, a message that answers none answers the thread's
// last one only for apps that show no threads, while one that answers a message answers it in earnest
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

// Markdown as the HTML Matrix shows, whose blocks of code keep their line ends
var htmlDialect = func() markup.Dialect {
	d := markup.HTML
	d.Heading = func(level int, text string) string {
		return fmt.Sprintf("<h%d>%s</h%d>", min(level, 6), text, min(level, 6))
	}
	d.Strike = func(inner string) string { return "<del>" + inner + "</del>" }
	d.Spoiler = func(inner string) string { return "<span data-mx-spoiler>" + inner + "</span>" }
	// A line of small type, as the thinking above an answer is shown in the subtext style
	d.Small = func(text string) string { return "<sub>" + text + "</sub>" }
	d.Pre = func(language, code string) string {
		// The line ends of code are kept apart from those that become breaks
		code = strings.ReplaceAll(strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(code), "\n", "&#10;")
		if language != "" {
			return `<pre><code class="language-` + language + `">` + code + "</code></pre>"
		}
		return "<pre><code>" + code + "</code></pre>"
	}
	return d
}()

// Uploads a file and gives the message that carries it. In an encrypted room the bytes are encrypted before they leave this computer. A
// file larger than the homeserver takes is refused before anything is sent. A recording says how long it lasts, and a voice message is
// drawn as the line of how loud it is
func (a *account) upload(ctx context.Context, room id.RoomID, file gateway.File) (*event.MessageEventContent, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	most := a.largest(ctx)
	if most > 0 && file.Size > most {
		return nil, gateway.Refuse(fmt.Errorf("%s is larger than the %s the homeserver takes.", name, strs.Size(float64(most))))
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
		return nil, gateway.Refuse(fmt.Errorf("%s is larger than the %s the homeserver takes.", name, strs.Size(float64(most))))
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

// How long a recording of Opus in Ogg lasts and the line a player draws of how loud it is, a point to each stretch of it, read from the
// sizes of its packets, as Opus spends its bytes where there is something to hear. Nothing for what is no Opus in Ogg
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
			// A segment under the most a segment holds ends its packet
			if lace < 255 {
				start := body + int(lace) - held
				switch packets {
				case 0:
					// The first packet says the sound is Opus, and how much of its start is not to be played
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
		// A page that ends no packet says so with a position of all ones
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
	// A recording of nothing at all draws a flat line
	wave := make([]int, points)
	for i, level := range levels {
		if most > 0 {
			wave[i] = int(math.Round(level / most * waveTop))
		}
	}
	return length, wave
}

// Largest file the homeserver takes, asked once; none when it does not say or could not be asked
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
		// The homeserver sets no limit, which is kept so it is not asked again
		most = -1
	}
	a.mu.Lock()
	a.most = most
	a.mu.Unlock()
	return max(most, 0)
}

// Wraps a refusal no later try mends, a room the account is not in or may not write in, so the host gives the message up
func settled(err error) error {
	if errors.Is(err, mautrix.MForbidden) || errors.Is(err, mautrix.MNotFound) {
		return gateway.Refuse(fmt.Errorf("Matrix refused it: %w", err))
	}
	return err
}

// Changes the text of a message the account posted, which on Matrix is an event of its own that takes the message's place. Who the
// change calls on that the message did not call on already is called on now, and nobody else again. A change the homeserver turns away
// for coming too often waits until the wait it asked for is over, as the next change says all this one would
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
			return &gateway.Later{Err: fmt.Errorf("Matrix asked for the message to be changed less often: %w", err),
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

// Takes back a message the account posted, and every change it made of it, which are events of their own, so nothing of what the
// message showed is left: the message at once, its changes in the background, as there may be many and the homeserver takes them back
// at its own pace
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
				a.link.Log().Debug().Stringer("room", room).Err(err).Msg("A change of a message taken back could not be taken back too")
			}
		}
	})
	return nil
}

// The events by which the account changed a message of its own, as it remembers them and as the homeserver keeps them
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
			a.link.Log().Debug().Stringer("room", room).Err(err).Msg("The changes of a message could not be read")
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

// Shows that the account is writing for a few seconds, and that it stopped once the context that has it shown ends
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

// Stops showing that the account is writing in the room, where nothing had it shown again since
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
		a.link.Log().Debug().Stringer("room", room).Err(err).Msg("Matrix was not told that the account stopped writing")
	}
}

// Marks a message with the emoji, such as a keycap a person answers a question with. A mark the account set already, such as before
// icebath last started, is the mark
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

// Takes the account's mark off a message, which on Matrix is taking back the event that set it. A mark set before icebath last started
// is found among the marks the homeserver keeps on the message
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

// The event by which the account marked the message with the emoji, among the marks the homeserver keeps on the message, those of an
// encrypted room decrypted; empty when it set no such mark
func (a *account) mark(ctx context.Context, room id.RoomID, target id.EventID, emoji string) id.EventID {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	from := ""
	for range 10 {
		found, err := a.client.GetRelations(asking, room, target, &mautrix.ReqGetRelations{RelationType: event.RelAnnotation, From: from,
			Limit: 100})
		if err != nil {
			a.link.Log().Debug().Stringer("room", room).Err(err).Msg("The marks of a message could not be read")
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

// The emoji without the mark that asks for its coloured form, which apps set or leave off as they like, so a mark is the same either way
func uncoloured(emoji string) string {
	return strings.ReplaceAll(emoji, "\U0000FE0F", "")
}

// A thread of Matrix hangs under a message, so starting one under a message is answering there. One that hangs under no message of a
// person, such as one for a session handed over, starts under a message of the account that names it
func (a *account) Thread(ctx context.Context, place gateway.Chat, under, name string) (gateway.Chat, error) {
	place.Thread = ""
	if under == "" {
		posted, err := a.Send(ctx, place, gateway.Outgoing{Text: strs.Filled(name, "A session handed over")})
		if err != nil {
			return gateway.Chat{}, err
		}
		if under = posted.ID(); under == "" {
			return gateway.Chat{}, errors.New("The homeserver gave the message that starts the thread no id.")
		}
	}
	a.took(id.EventID(under), true)
	place.Thread = under
	return place, nil
}

// Whether a talk that begins in a direct chat outside a thread goes on in a thread made for it, where the profile has every such talk do
// so. Those that begin with a message that names the account are threaded as they arrive, where the profile has those alone threaded
func (a *account) ThreadsDirect(gateway.Chat) bool {
	return a.link.Config.GetString(matrixconfig.DirectThreads) == matrixconfig.ThreadsAlways
}
