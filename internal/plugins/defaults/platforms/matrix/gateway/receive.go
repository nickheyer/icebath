package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	matrixconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hands a message people wrote to the host: the account's own, the notices of other bots and the rooms' history are left out. One its
// writer changed is handed over as it stands now, under the id of the message it replaces. A change of a message written by
// someone else is no change of it. A message the account is called on in, or one of a thread it takes part in, is marked read
func (a *account) arrived(ctx context.Context, evt *event.Event) {
	content, ok := evt.Content.Parsed.(*event.MessageEventContent)
	if !ok {
		return
	}
	self := a.client.UserID
	// What the account wrote in a thread, from here or from another app of it, is how it takes part there
	if evt.Sender == self {
		if root := content.RelatesTo.GetThreadParent(); root != "" {
			a.took(root, true)
		}
		return
	}
	if a.history(ctx, evt) || a.ignored(evt.Sender) || bridged(evt.Sender) {
		return
	}
	// Notices are what bots send, read only where the profile has them read, as from a bot
	notice := content.MsgType == event.MsgNotice
	if notice && !a.link.Config.GetBool(matrixconfig.ProcessNotices) {
		return
	}
	relates := content.RelatesTo
	shown, edited := evt.ID, false
	if original := relates.GetReplaceID(); original != "" {
		if content.NewContent == nil {
			return
		}
		first := a.find(ctx, evt.RoomID, original)
		if first != nil && first.Sender != evt.Sender {
			return
		}
		// What the message hangs under is the original's, which the change itself does not say
		relates = relation(first)
		shown, edited, content = original, true, content.NewContent
	}
	place := a.place(ctx, evt.RoomID)
	place.Thread = string(relates.GetThreadParent())
	from := gateway.Person{ID: string(evt.Sender), Name: a.named(ctx, evt.RoomID, evt.Sender), Aliases: []string{evt.Sender.Localpart()},
		Bot: notice}
	out := gateway.Message{ID: string(shown), Chat: place, From: from, Time: time.UnixMilli(evt.Timestamp), Edited: edited}
	// The lines a reply quotes the message it answers with are no part of what the user wrote, in the HTML or in the plain text alone
	content.RemoveReplyFallback()
	if relates.GetReplyTo() != "" {
		content.Body = event.TrimReplyFallbackText(content.Body)
	}
	// A sticker is a picture of its own kind of event
	sticker := evt.Type == event.EventSticker
	if sticker {
		content.MsgType = event.MsgImage
	}
	carries := content.MsgType == event.MsgImage || content.MsgType == event.MsgAudio || content.MsgType == event.MsgVideo ||
		content.MsgType == event.MsgFile
	// A message of a file names the file in its text unless it carries a caption beside the name. What a sticker says is how it looks,
	// which the picture already shows
	captioned := carries && !sticker && content.FileName != "" && content.Body != content.FileName
	called := content.Mentions.Has(self)
	text := ""
	if !carries || captioned {
		var named bool
		text, named = a.words(ctx, evt.RoomID, content)
		called = called || named
	}
	switch content.MsgType {
	case event.MsgLocation:
		at := strings.TrimPrefix(strings.SplitN(content.GeoURI, ";", 2)[0], "geo:")
		if at == "" {
			return
		}
		out.Text = fmt.Sprintf("[The user shared %s at %s: https://maps.google.com/?q=%s]", strs.Filled(strings.TrimSpace(content.Body),
			"a place"), at, url.QueryEscape(at))
	case event.MsgText, event.MsgNotice:
		out.Text = a.banged(text)
	case event.MsgEmote:
		// What someone does rather than says reads as Matrix shows it, after their name
		if text != "" {
			out.Text = "* " + from.Name + " " + text
		}
	case event.MsgImage, event.MsgAudio, event.MsgVideo, event.MsgFile:
		file := gateway.File{Kind: gateway.Document, Name: strs.Filled(content.FileName, content.Body),
			ID: string(evt.RoomID) + " " + string(evt.ID)}
		switch content.MsgType {
		case event.MsgImage:
			file.Kind = gateway.Image
		case event.MsgAudio:
			file.Kind = gateway.Audio
			if content.MSC3245Voice != nil {
				file.Kind = gateway.Voice
			}
		case event.MsgVideo:
			file.Kind = gateway.Video
		}
		if content.Info != nil {
			file.MIME, file.Size, file.Seconds = content.Info.MimeType, int64(content.Info.Size), float64(content.Info.Duration)/1000
		}
		switch {
		case sticker:
			file.Kind, file.Name = gateway.Sticker, "sticker"
		case captioned:
			out.Text, file.Caption = text, text
		}
		a.keep(file.ID, content)
		out.Files = []gateway.File{file}
	default:
		return
	}
	out.Mentioned = place.Kind == gateway.Direct || called
	if place.Thread != "" && place.Kind != gateway.Direct {
		out.Joined = a.engaged(ctx, evt.RoomID, id.EventID(place.Thread))
	}
	// A message that answers one of the account's own calls on it as a name does
	if reply := relates.GetNonFallbackReplyTo(); reply != "" {
		out.Reply = a.quote(ctx, evt.RoomID, reply)
		out.Mentioned = out.Mentioned || out.Reply.Own
	}
	// A talk that begins in a direct chat with a message that names the account goes on in a thread under that message, where the profile
	// has such talks threaded, as a thread of Matrix hangs under the message it starts with. A command is answered where it was written
	if place.Kind == gateway.Direct && place.Thread == "" && called && !strings.HasPrefix(out.Text, "/") &&
		a.link.Config.GetString(matrixconfig.DirectThreads) == matrixconfig.ThreadsNamed {
		out.Chat.Thread = string(shown)
	}
	// A message with nothing to read is no message, but for a call of the account alone, which takes up a voice message its writer left
	// lately without calling the account
	if out.Text == "" && len(out.Files) == 0 && (!called || edited) {
		return
	}
	if out.Mentioned || out.Joined {
		a.read(evt.RoomID, evt.ID)
	}
	// Who wrote it is called on by a reply to it, and a mark set on it is of the thread it was written in
	a.mu.Lock()
	a.origins.put(shown, origin{sender: evt.Sender, thread: out.Chat.Thread})
	a.mu.Unlock()
	a.link.Receive(out)
}

// Hands the host a mark a person set on a message, which answers a prompt of the agent where the mark is one of its answers. The marks of
// the account itself, of the people the profile does not read and those of the rooms' history are left out
func (a *account) reacted(ctx context.Context, evt *event.Event) {
	content, ok := evt.Content.Parsed.(*event.ReactionEventContent)
	if !ok {
		return
	}
	target, emoji := content.RelatesTo.GetAnnotationID(), content.RelatesTo.GetAnnotationKey()
	if target == "" || emoji == "" || evt.Sender == a.client.UserID || a.history(ctx, evt) || a.ignored(evt.Sender) ||
		bridged(evt.Sender) {
		return
	}
	// A mark handed over already, such as one the sync brings again, is not handed over twice
	a.mu.Lock()
	_, seen := a.reactions.get(evt.ID)
	a.mu.Unlock()
	if seen {
		return
	}
	place := a.place(ctx, evt.RoomID)
	place.Thread = a.from(ctx, evt.RoomID, target).thread
	mark := gateway.Message{Chat: place, From: gateway.Person{ID: string(evt.Sender), Name: a.named(ctx, evt.RoomID, evt.Sender),
		Aliases: []string{evt.Sender.Localpart()}}, Reaction: &gateway.Reaction{Message: string(target), Emoji: emoji},
		Time: time.UnixMilli(evt.Timestamp)}
	// Taking the mark back is redacting the event that set it, which then says what it took off
	a.mu.Lock()
	a.reactions.put(evt.ID, mark)
	a.mu.Unlock()
	a.link.Receive(mark)
}

// Takes the commands a user may run in the chats, so one written after an exclamation mark is read as the command it names, as the
// apps of Matrix keep the slash for commands of their own
func (a *account) Menu(_ context.Context, commands []gateway.Command) error {
	known := map[string]bool{}
	for _, command := range commands {
		for _, name := range append([]string{command.Name}, command.Aliases...) {
			if name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/")); name != "" {
				known[name] = true
			}
		}
	}
	a.mu.Lock()
	a.commands = known
	a.mu.Unlock()
	return nil
}

// banged turns text that starts with an exclamation mark and a known chat command into that slash command. Underscores in the command
// name count as dashes when only the dashed name is a known command. Other text is returned unchanged
func (a *account) banged(text string) string {
	if !strings.HasPrefix(text, "!") {
		return text
	}
	end := strings.IndexFunc(text, unicode.IsSpace)
	if end < 0 {
		end = len(text)
	}
	word := strings.ToLower(text[1:end])
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, name := range []string{word, strings.ReplaceAll(word, "_", "-")} {
		if name != "" && a.commands[name] {
			return "/" + name + text[end:]
		}
	}
	return text
}

// What a message says as Markdown, its HTML read where it has some, and whether it calls the account: by m.mentions, a link to it, its
// id, or a name it goes by, written as a word of its own anywhere. The account's id and its @name are cut out wherever they stand, as
// they say whom the message is for, and so is a name that opens the message before a colon or a comma. A message that calls the account
// and says nothing more, once every name of the account is cut from it, is a call alone and reads as no words at all, which is how the
// host knows it takes up a voice message its writer left without calling the account
func (a *account) words(ctx context.Context, room id.RoomID, content *event.MessageEventContent) (string, bool) {
	self := a.client.UserID
	text, called := content.Body, content.Mentions.Has(self)
	if content.Format == event.FormatHTML && strings.TrimSpace(content.FormattedBody) != "" {
		read, mentions := format.HTMLToMarkdownFull(a.reader, content.FormattedBody)
		text, called = read, called || mentions.Has(self)
	}
	names := []string{string(self), "@" + self.Localpart(), self.Localpart(), a.name, a.named(ctx, room, self)}
	for _, name := range names {
		called = called || len(spots(content.Body, name)) > 0
	}
	for _, name := range names[:2] {
		text = cut(text, name)
	}
	text = strings.TrimSpace(text)
	for _, name := range names[2:] {
		if rest, ok := opens(text, name); ok {
			text = rest
			break
		}
	}
	rest := text
	for _, name := range names {
		rest = cut(rest, name)
	}
	if called && !strings.ContainsFunc(rest, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return "", true
	}
	return strings.TrimSpace(text), called
}

// What reads the HTML of a message as Markdown: links keep their addresses, a link to a user reads as their name and their id, and
// one to the account as its @name, which is then cut as a name that calls it
func (a *account) reading() *format.HTMLParser {
	reader := *format.MarkdownHTMLParser
	self := a.client.UserID
	reader.PillConverter = func(shown, mxid, message string, ctx format.Context) string {
		if message != "" || !strings.HasPrefix(mxid, "@") {
			return format.DefaultPillConverter(shown, mxid, message, ctx)
		}
		ctx.Mentions().Add(id.UserID(mxid))
		switch {
		case id.UserID(mxid) == self:
			return "@" + self.Localpart()
		case shown == "" || shown == mxid:
			return mxid
		}
		return shown + " (" + mxid + ")"
	}
	return &reader
}

// Where the name stands in the text as a word of its own, in any case: with no letter or digit right before or after it, and not as the
// start of an id of Matrix, which a colon and a word follow
func spots(text, name string) [][]int {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	var found [][]int
	for _, at := range regexp.MustCompile("(?i)"+regexp.QuoteMeta(name)).FindAllStringIndex(text, -1) {
		before, _ := utf8.DecodeLastRuneInString(text[:at[0]])
		rest := text[at[1]:]
		after, size := utf8.DecodeRuneInString(rest)
		next, _ := utf8.DecodeRuneInString(rest[size:])
		if at[0] > 0 && wordy(before) || rest != "" && (wordy(after) || after == ':' && wordy(next)) {
			continue
		}
		found = append(found, at)
	}
	return found
}

// Whether the character belongs to a word, as a letter, a digit or an underscore does
func wordy(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// The text without the name wherever it stands as a word of its own. At the start of the text the colon or the comma after it goes too,
// and elsewhere the space before it
func cut(text, name string) string {
	found := spots(text, name)
	for i := len(found) - 1; i >= 0; i-- {
		start, end := found[i][0], found[i][1]
		switch {
		case strings.TrimSpace(text[:start]) == "":
			start, end = 0, len(text)-len(strings.TrimLeft(text[end:], ":, "))
		case text[start-1] == ' ':
			start--
		}
		text = text[:start] + text[end:]
	}
	return text
}

// The text after the name it opens with and the colon or comma that follows the name, false where it opens otherwise
func opens(text, name string) (string, bool) {
	if name == "" || len(text) < len(name) || !strings.EqualFold(text[:len(name)], name) {
		return "", false
	}
	rest := text[len(name):]
	if rest != "" && rest[0] != ':' && rest[0] != ',' {
		return "", false
	}
	return strings.TrimLeft(rest, ":, "), true
}

// An event of a room as the homeserver hands it out, its content read and decrypted where the room is encrypted. nil when the
// homeserver hands out none
func (a *account) find(ctx context.Context, room id.RoomID, message id.EventID) *event.Event {
	asking, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	found, err := a.client.GetEvent(asking, room, message)
	if err != nil || found == nil {
		return nil
	}
	if found.RoomID == "" {
		found.RoomID = room
	}
	if found.Content.ParseRaw(found.Type) != nil || found.Type != event.EventEncrypted {
		return found
	}
	if decrypted, err := a.keys.Decrypt(asking, found); err == nil {
		return decrypted
	}
	return found
}

// What an event hangs under, the thread it was written in and the message it answers, read beside its content, which an encrypted room
// leaves readable too. nil for none
func relation(evt *event.Event) *event.RelatesTo {
	if evt == nil {
		return nil
	}
	var held struct {
		Relates *event.RelatesTo `json:"m.relates_to"`
	}
	if json.Unmarshal(evt.Content.VeryRaw, &held) != nil {
		return nil
	}
	return held.Relates
}

// The message a reply answers as far as the homeserver hands it out, decrypted where the room is encrypted: who wrote it and what it
// says. It is the account's own when it remembers sending it or the homeserver says it wrote it
func (a *account) quote(ctx context.Context, room id.RoomID, reply id.EventID) *gateway.Quote {
	quote := &gateway.Quote{ID: string(reply), Own: a.ours(reply)}
	first := a.find(ctx, room, reply)
	if first == nil {
		return quote
	}
	quote.Own = quote.Own || first.Sender == a.client.UserID
	quote.From = gateway.Person{ID: string(first.Sender), Name: a.named(ctx, room, first.Sender), Bot: quote.Own}
	if content, ok := first.Content.Parsed.(*event.MessageEventContent); ok {
		quote.Text = said(content)
	}
	return quote
}

// What a message says as a quote holds it: its text without the lines it quotes itself, and for a file its caption, or what kind of file
// it is with its name
func said(content *event.MessageEventContent) string {
	content.RemoveReplyFallback()
	body := strings.TrimSpace(event.TrimReplyFallbackText(content.Body))
	what := ""
	switch content.MsgType {
	case event.MsgImage:
		what = "an image"
	case event.MsgAudio:
		what = "a recording"
		if content.MSC3245Voice != nil {
			what = "a voice message"
		}
	case event.MsgVideo:
		what = "a video"
	case event.MsgFile:
		what = "a file"
	default:
		return body
	}
	if content.FileName != "" && body != content.FileName {
		return body
	}
	if name := strs.Filled(content.FileName, body); name != "" {
		return "[" + what + ": " + name + "]"
	}
	return "[" + what + "]"
}

// Tells the host that a message was taken out of a room, by whoever wrote it or by someone who looks after the room, or that a mark a
// person set was taken off, as Matrix takes either back by redacting the event. What the account takes back itself, and a message of
// its own someone took out, is no user's withdrawal
func (a *account) redacted(ctx context.Context, evt *event.Event) {
	gone := evt.Redacts
	if gone == "" {
		gone = evt.Content.AsRedaction().Redacts
	}
	if gone == "" || evt.Sender == a.client.UserID || a.history(ctx, evt) {
		return
	}
	a.mu.Lock()
	mark, marked := a.reactions.get(gone)
	a.reactions.drop(gone)
	a.mu.Unlock()
	if marked {
		removed := *mark.Reaction
		removed.Removed = true
		mark.Reaction, mark.Time = &removed, time.UnixMilli(evt.Timestamp)
		a.link.Receive(mark)
		return
	}
	if a.ours(gone) || a.ignored(evt.Sender) {
		return
	}
	if first := a.find(ctx, evt.RoomID, gone); first != nil && first.Sender == a.client.UserID {
		return
	}
	a.link.Receive(gateway.Message{ID: string(gone), Chat: a.place(ctx, evt.RoomID), Withdrawn: true})
}

// Marks the message read, as one the account takes up, in the background
func (a *account) read(room id.RoomID, message id.EventID) {
	a.background(func(ctx context.Context) {
		marking, cancel := context.WithTimeout(ctx, callLimit)
		defer cancel()
		if err := a.client.SetReadMarkers(marking, room, &mautrix.ReqSetReadMarkers{Read: message, FullyRead: message}); err != nil {
			a.link.Log().Debug().Stringer("room", room).Err(err).Msg("A message could not be marked read")
		}
	})
}

// Whether the profile has the messages of the user never read, their id matching a pattern it names. A pattern that is no regular
// expression is said in the log and matches nobody
func (a *account) ignored(sender id.UserID) bool {
	for _, pattern := range a.link.Config.GetStringSlice(matrixconfig.IgnorePatterns) {
		if pattern = strings.TrimSpace(pattern); pattern == "" {
			continue
		}
		matcher, err := regexp.Compile(pattern)
		if err != nil {
			a.link.Log().Warn().Str("pattern", pattern).Err(err).Msg("A Matrix ignored-sender pattern is not a valid regular expression")
			continue
		}
		if matcher.MatchString(string(sender)) {
			return true
		}
	}
	return false
}

// Whether an account is one a homeserver or a bridge runs for itself, whose name starts with an underscore or is missing, and which
// no person writes as
func bridged(sender id.UserID) bool {
	name := sender.Localpart()
	return name == "" || strings.HasPrefix(name, "_")
}

// Keeps the id of an event the account sent
func (a *account) wrote(posted id.EventID) {
	a.mu.Lock()
	a.own.put(posted, true)
	a.mu.Unlock()
}

// Whether the account sent the event, as far as it remembers
func (a *account) ours(posted id.EventID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	own, _ := a.own.get(posted)
	return own
}

// Remembers the message a file came in for a while, long enough for the host to fetch the file
func (a *account) keep(id string, content *event.MessageEventContent) {
	a.mu.Lock()
	a.files[id] = content
	a.mu.Unlock()
	time.AfterFunc(30*time.Minute, func() {
		a.mu.Lock()
		delete(a.files, id)
		a.mu.Unlock()
	})
}

// Reads the bytes of a file a user sent, decrypted when the room is
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	a.mu.Lock()
	content := a.files[file.ID]
	a.mu.Unlock()
	if content == nil {
		return nil, errors.New("The message the file came in is no longer known.")
	}
	address := content.URL
	if content.File != nil {
		address = content.File.URL
	}
	uri, err := address.Parse()
	if err != nil || !uri.IsValid() {
		return nil, gateway.Refuse(errors.New("The file message has no homeserver file reference."))
	}
	// A file of a room that is not encrypted comes as the homeserver sends it. An encrypted one is read whole, as its bytes can be
	// trusted only once all of them matched what the sender wrote down
	if content.File == nil {
		response, err := a.client.Download(ctx, uri)
		if err != nil {
			return nil, err
		}
		return response.Body, nil
	}
	data, err := a.client.DownloadBytes(ctx, uri)
	if err != nil {
		return nil, err
	}
	if err := content.File.DecryptInPlace(data); err != nil {
		return nil, fmt.Errorf("The file could not be decrypted: %w", err)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
