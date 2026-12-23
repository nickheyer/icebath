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

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// arrived handles incoming m.room.message and m.sticker events, filtering history, self-messages, and ignored users.
func (a *account) arrived(ctx context.Context, evt *event.Event) {
	content, ok := evt.Content.Parsed.(*event.MessageEventContent)
	if !ok {
		return
	}
	self := a.client.UserID
	// Record thread participation even when the message was sent from another client.
	if evt.Sender == self {
		if root := content.RelatesTo.GetThreadParent(); root != "" {
			a.took(root, true)
		}
		return
	}
	if a.history(ctx, evt) || a.ignored(evt.Sender) || bridged(evt.Sender) {
		return
	}
	// Only process m.notice events when ProcessNotices is enabled.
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
		// Preserve the original event's thread/reply relation because m.replace omits it.
		relates = relation(first)
		shown, edited, content = original, true, content.NewContent
	}
	place := a.place(ctx, evt.RoomID)
	place.Thread = string(relates.GetThreadParent())
	from := gateway.Person{ID: string(evt.Sender), Name: a.named(ctx, evt.RoomID, evt.Sender), Aliases: []string{evt.Sender.Localpart()},
		Bot: notice}
	out := gateway.Message{ID: string(shown), Chat: place, From: from, Time: time.UnixMilli(evt.Timestamp), Edited: edited}
	// Strip Matrix reply fallback prefixes from both HTML and plain text.
	content.RemoveReplyFallback()
	if relates.GetReplyTo() != "" {
		content.Body = event.TrimReplyFallbackText(content.Body)
	}
	// Treat m.sticker events like image messages.
	sticker := evt.Type == event.EventSticker
	if sticker {
		content.MsgType = event.MsgImage
	}
	carries := content.MsgType == event.MsgImage || content.MsgType == event.MsgAudio || content.MsgType == event.MsgVideo ||
		content.MsgType == event.MsgFile
	// When body text differs from the attachment filename, include it as a caption.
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
			"a location"), at, url.QueryEscape(at))
	case event.MsgText, event.MsgNotice:
		out.Text = a.banged(text)
	case event.MsgEmote:
		// Format m.emote as an IRC-style action line.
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
	// Replies to one of our own messages count as a direct mention.
	if reply := relates.GetNonFallbackReplyTo(); reply != "" {
		out.Reply = a.quote(ctx, evt.RoomID, reply)
		out.Mentioned = out.Mentioned || out.Reply.Own
	}
	// Start a DM thread under the triggering message when DirectThreads is set to "named".
	if place.Kind == gateway.Direct && place.Thread == "" && called && !strings.HasPrefix(out.Text, "/") &&
		a.link.Config.GetString(matrixconfig.DirectThreads) == matrixconfig.ThreadsNamed {
		out.Chat.Thread = string(shown)
	}
	// Allow bare mention-only messages so the gateway can associate them with a preceding voice note.
	if out.Text == "" && len(out.Files) == 0 && (!called || edited) {
		return
	}
	if out.Mentioned || out.Joined {
		a.read(evt.RoomID, evt.ID)
	}
	// Track sender and thread for future reply mentions and reactions.
	a.mu.Lock()
	a.origins.put(shown, origin{sender: evt.Sender, thread: out.Chat.Thread})
	a.mu.Unlock()
	a.link.Receive(out)
}

// reacted forwards an incoming m.reaction event to the gateway link.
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
	// Reactions on an open picker choose from it instead of reaching the chat.
	if a.picked(ctx, evt.Sender, target, emoji) {
		return
	}
	// Deduplicate reactions re-delivered by sync.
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
	// Save reaction by event ID so later redactions can emit Removed=true.
	a.mu.Lock()
	a.reactions.put(evt.ID, mark)
	a.mu.Unlock()
	a.link.Receive(mark)
}

// Menu registers slash command names and aliases so !command syntax maps to /command in Matrix rooms.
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
// name count as dashes when only the dashed name is a known command. Other text is returned unchanged.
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

// words extracts Markdown text, detects bot mentions, and strips bot @mentions from the message.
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

// reading builds an HTMLParser that converts user pills into Markdown text and tracks bot mentions.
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

// spots finds word-bounded, case-insensitive occurrences of name that are not prefixes of a Matrix ID.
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

// wordy reports whether r is a letter, digit, or underscore.
func wordy(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// cut removes all standalone occurrences of name from text along with adjacent delimiters.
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

// opens strips a leading "<name>:" or "<name>," prefix from text.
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

// find fetches and decrypts a room event by ID, returning nil if unavailable.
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

// relation extracts the m.relates_to field from raw event JSON (accessible even on encrypted events).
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

// quote builds a gateway.Quote from the replied-to event.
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

// said formats a quoted message's body or attachment placeholder.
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

// redacted forwards message withdrawals and reaction removals to the gateway link.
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

// read updates the room's read and fully-read markers in the background.
func (a *account) read(room id.RoomID, message id.EventID) {
	a.background(func(ctx context.Context) {
		marking, cancel := context.WithTimeout(ctx, callLimit)
		defer cancel()
		if err := a.client.SetReadMarkers(marking, room, &mautrix.ReqSetReadMarkers{Read: message, FullyRead: message}); err != nil {
			a.link.Log().Debug().Stringer("room", room).Err(err).Msg("Failed to update read marker")
		}
	})
}

// ignored reports whether sender matches any configured IgnorePatterns regex.
func (a *account) ignored(sender id.UserID) bool {
	for _, pattern := range a.link.Config.GetStringSlice(matrixconfig.IgnorePatterns) {
		if pattern = strings.TrimSpace(pattern); pattern == "" {
			continue
		}
		matcher, err := regexp.Compile(pattern)
		if err != nil {
			a.link.Log().Warn().Str("pattern", pattern).Err(err).Msg("Invalid Matrix ignored-sender regular expression")
			continue
		}
		if matcher.MatchString(string(sender)) {
			return true
		}
	}
	return false
}

// bridged reports whether sender is a server or bridge bot account.
func bridged(sender id.UserID) bool {
	name := sender.Localpart()
	return name == "" || strings.HasPrefix(name, "_")
}

// wrote records an outgoing event ID sent by this account.
func (a *account) wrote(posted id.EventID) {
	a.mu.Lock()
	a.own.put(posted, true)
	a.mu.Unlock()
}

// ours reports whether posted was sent by this account.
func (a *account) ours(posted id.EventID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	own, _ := a.own.get(posted)
	return own
}

// keep retains incoming file metadata temporarily so Fetch can download it.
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

// Fetch downloads and decrypts an incoming attachment from the Matrix media repository.
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	a.mu.Lock()
	content := a.files[file.ID]
	a.mu.Unlock()
	if content == nil {
		return nil, errors.New("Attachment metadata has expired from cache.")
	}
	address := content.URL
	if content.File != nil {
		address = content.File.URL
	}
	uri, err := address.Parse()
	if err != nil || !uri.IsValid() {
		return nil, gateway.Refuse(errors.New("File message is missing a valid mxc:// URI."))
	}
	// Stream unencrypted downloads directly, and buffer encrypted downloads in memory to verify integrity before decrypting.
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
		return nil, fmt.Errorf("Failed to decrypt attachment: %w", err)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
