package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	whatsappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// atNumber matches @phone_number mentions not preceded by word or email characters.
var atNumber = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(^|[^\p{L}\p{N}_@])@(\d{6,15})\b`) })

// MIME types that WhatsApp renders inline as audio messages; others go as documents.
var playedSound = []string{"audio/aac", "audio/mp4", "audio/mpeg", "audio/amr", "audio/ogg", "audio/opus"}

// target resolves a chat ID or raw phone number to a WhatsApp JID.
func target(place gateway.Chat) (types.JID, error) {
	jid, err := types.ParseJID(place.ID)
	if err != nil || jid.User == "" {
		// Treat a bare phone number as a user JID.
		if number := digits(place.ID); number != "" && !strings.Contains(place.ID, "@") {
			return types.NewJID(number, types.DefaultUserServer), nil
		}
		return types.JID{}, gateway.Refuse(fmt.Errorf("%q is not a valid WhatsApp chat.", place.ID))
	}
	return jid, nil
}

// post sends one message, caches it as sent by this device, and applies the configured send delay.
func (d *device) post(ctx context.Context, to types.JID, message *waE2E.Message, choices map[string]string) (string, error) {
	if !d.client.IsLoggedIn() {
		return "", gateway.ErrOffline
	}
	id, account := d.client.GenerateMessageID(), d.self()
	kept := &held{info: types.MessageInfo{MessageSource: types.MessageSource{Chat: to, Sender: account, IsFromMe: true,
		IsGroup: to.Server == types.GroupServer}, ID: id, Timestamp: time.Now()}, message: message, posted: true, choices: choices}
	if choices != nil {
		kept.votes = map[string]string{}
	}
	// Record message before sending so immediate callbacks (such as poll votes) recognize it.
	d.mu.Lock()
	d.keep(id, kept)
	d.mu.Unlock()
	d.pace.Lock()
	defer d.pace.Unlock()
	if wait := time.Until(d.last.Add(d.link.Config.GetDuration(whatsappconfig.SendGap))); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			d.mu.Lock()
			d.forget(id)
			d.mu.Unlock()
			return "", ctx.Err()
		}
	}
	sending, cancel := context.WithTimeout(ctx, d.link.Config.GetDuration(whatsappconfig.SendTimeout))
	defer cancel()
	_, err := d.client.SendMessage(sending, to, message, whatsmeow.SendRequestExtra{ID: id, CheckPermissions: true})
	d.last = time.Now()
	if err != nil {
		d.mu.Lock()
		d.forget(id)
		d.mu.Unlock()
		return "", failed(err)
	}
	return messageID(id, account), nil
}

// failed classifies send errors into permanent refusals (marked gone when the chat itself is lost for good: an unregistered number, a
// group the account left or may not post in), offline errors, or retryable errors.
func failed(err error) error {
	_, dropped := errors.AsType[*whatsmeow.DisconnectedError](err)
	switch {
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		return gateway.RefuseGone(errors.New("That number is not registered on WhatsApp."))
	case errors.Is(err, whatsmeow.ErrNoPermissionInGroup):
		return gateway.RefuseGone(errors.New("Only group admins can send messages in that group."))
	case errors.Is(err, whatsmeow.ErrNotInGroup), errors.Is(err, whatsmeow.ErrGroupNotFound):
		return gateway.RefuseGone(errors.New("The account is not a member of that group."))
	case errors.Is(err, whatsmeow.ErrUnknownServer), errors.Is(err, whatsmeow.ErrRecipientADJID),
		errors.Is(err, whatsmeow.ErrBroadcastListUnsupported):
		return gateway.Refuse(fmt.Errorf("WhatsApp rejected messages to that chat: %w.", err))
	case dropped, errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return gateway.ErrOffline
	}
	return fmt.Errorf("failed to send WhatsApp message: %w", err)
}

// quoting builds ContextInfo for reply quotes and mentioned JIDs.
func (d *device) quoting(reply string, called []string) *waE2E.ContextInfo {
	var about *waE2E.ContextInfo
	if len(called) > 0 {
		about = &waE2E.ContextInfo{MentionedJID: called}
	}
	id, author := parseID(reply)
	if id == "" || author.IsEmpty() {
		return about
	}
	if about == nil {
		about = &waE2E.ContextInfo{}
	}
	about.StanzaID, about.Participant = proto.String(string(id)), proto.String(author.String())
	about.QuotedMessage = &waE2E.Message{Conversation: proto.String("")}
	d.mu.Lock()
	if kept := d.messages[id]; kept != nil && kept.message != nil {
		about.QuotedMessage = quotable(kept.message)
	}
	d.mu.Unlock()
	return about
}

// quotable clones a message and strips nested quote context and top-level message secrets before embedding it in a quote.
func quotable(m *waE2E.Message) *waE2E.Message {
	quoted := proto.Clone(m).(*waE2E.Message)
	quoted.MessageContextInfo = nil
	var parts []protoreflect.Message
	quoted.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.Kind() == protoreflect.MessageKind && !field.IsList() && !field.IsMap() {
			parts = append(parts, value.Message())
		}
		return true
	})
	for _, part := range parts {
		if about := contextField(part); about != nil {
			part.Clear(about)
		}
	}
	return quoted
}

// written formats outgoing text with WhatsApp mention JIDs and the optional self-chat reply heading.
func (d *device) written(text string, mentions []gateway.Mention) (string, []string) {
	text = clean(text)
	var called []string
	// Replace longest mention strings first so partial names do not match prematurely.
	mentions = slices.Clone(mentions)
	slices.SortStableFunc(mentions, func(a, b gateway.Mention) int { return len(b.Text) - len(a.Text) })
	for _, mention := range mentions {
		jid := reachable(mention.Person)
		if jid.IsEmpty() || mention.Text == "" {
			continue
		}
		text = calling(text, mention.Text, jid.User)
		if !slices.Contains(called, jid.String()) {
			called = append(called, jid.String())
		}
	}
	for _, found := range atNumber().FindAllStringSubmatch(text, -1) {
		if !slices.ContainsFunc(called, func(id string) bool { return strings.HasPrefix(id, found[2]+"@") }) {
			called = append(called, types.NewJID(found[2], types.DefaultUserServer).String())
		}
	}
	if above := heading(d.link.Config); above != "" && strings.TrimSpace(text) != "" {
		text = above + "\n" + text
	}
	return text, called
}

// calling replaces standalone occurrences of targetText with @id.
func calling(text, words, id string) string {
	var out strings.Builder
	for from := 0; ; {
		at := strings.Index(text[from:], words)
		if at < 0 {
			out.WriteString(text[from:])
			return out.String()
		}
		at += from
		end := at + len(words)
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		after, _ := utf8.DecodeRuneInString(text[end:])
		out.WriteString(text[from:at])
		if at > 0 && wordy(before) || end < len(text) && wordy(after) {
			out.WriteString(words)
		} else {
			out.WriteString("@" + id)
		}
		from = end
	}
}

// wordy reports whether r is a word character (letter, digit, or underscore).
func wordy(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// reachable resolves a Person's phone JID or LID from their aliases or ID.
func reachable(who gateway.Person) types.JID {
	var lid types.JID
	for _, alias := range who.Aliases {
		jid, err := types.ParseJID(alias)
		switch {
		case err != nil || !strings.Contains(alias, "@") || jid.User == "":
			// Raw handles or bare phone numbers are checked below.
		case jid.Server == types.DefaultUserServer:
			return jid.ToNonAD()
		case jid.Server == types.HiddenUserServer && lid.IsEmpty():
			lid = jid.ToNonAD()
		}
	}
	if !lid.IsEmpty() {
		return lid
	}
	if number := digits(who.ID); number != "" && number == strings.TrimPrefix(who.ID, "+") {
		return types.NewJID(number, types.DefaultUserServer)
	}
	return types.EmptyJID
}

// ballot holds poll option labels and SHA-256 option digests mapped to button callback data.
type ballot struct {
	labels  []string
	choices map[string]string
}

// ballots converts reply buttons into evenly balanced WhatsApp polls (since linked devices lack native buttons) and URL/single-button text lines.
func ballots(rows [][]gateway.Button) ([]ballot, []string) {
	var pressed []gateway.Button
	var lines []string
	for _, row := range rows {
		for _, button := range row {
			label := strings.TrimSpace(clean(button.Label))
			switch {
			case button.URL != "" && label != "":
				lines = append(lines, label+": "+button.URL)
			case button.URL != "":
				lines = append(lines, button.URL)
			case button.Data != "":
				pressed = append(pressed, button)
			}
		}
	}
	if len(pressed) == 1 {
		return nil, append(lines, strings.TrimSpace("1. "+clean(pressed[0].Label)))
	}
	var polls []ballot
	count := (len(pressed) + mostChoices - 1) / mostChoices
	for i := range count {
		polls = append(polls, ballotOf(pressed[i*len(pressed)/count:(i+1)*len(pressed)/count]))
	}
	return polls, lines
}

// ballotOf builds one poll with unique labels truncated to the 100-character option limit using "...".
func ballotOf(buttons []gateway.Button) ballot {
	poll := ballot{choices: map[string]string{}}
	for i, button := range buttons {
		base := strs.Filled(clean(button.Label), fmt.Sprintf("Choice %d", i+1))
		label := strs.Fit(base, labelLimit, "...")
		for n := 2; slices.Contains(poll.labels, label); n++ {
			suffix := fmt.Sprintf(" (%d)", n)
			label = strs.Fit(base, labelLimit-utf8.RuneCountInString(suffix), "...") + suffix
		}
		digest := sha256.Sum256([]byte(label))
		poll.choices[string(digest[:])] = button.Data
		poll.labels = append(poll.labels, label)
	}
	return poll
}

// Send delivers text, polls, and attachments, attaching text as the first media caption when possible.
func (d *device) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	to, err := target(place)
	if err != nil {
		return gateway.Sent{}, err
	}
	if !d.client.IsLoggedIn() {
		return gateway.Sent{}, gateway.ErrOffline
	}
	var sent gateway.Sent
	add := func(id string, err error) error {
		if err == nil {
			sent.IDs = append(sent.IDs, id)
		}
		return err
	}
	polls, lines := ballots(out.Buttons)
	body := out.Text
	if len(lines) > 0 {
		body = strings.TrimSpace(body + "\n\n" + strings.Join(lines, "\n"))
	}
	text, called := d.written(body, out.Mentions)
	about := d.quoting(out.Reply, called)
	captioned := len(out.Files) > 0 && text != "" && len([]rune(text)) <= captionLimit && out.Files[0].Kind != gateway.Voice &&
		out.Files[0].Kind != gateway.Audio && out.Files[0].Kind != gateway.Sticker
	if text != "" && !captioned {
		message := &waE2E.Message{Conversation: proto.String(text)}
		if about != nil {
			message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text), ContextInfo: about}}
		}
		if err := add(d.post(ctx, to, message, nil)); err != nil {
			return sent, err
		}
		about = nil
	}
	for i, poll := range polls {
		question := "Your answer"
		if i > 0 {
			question = "More answers"
		}
		message := d.client.BuildPollCreation(question, poll.labels, 1)
		message.PollCreationMessage.ContextInfo, about = about, nil
		if err := add(d.post(ctx, to, message, poll.choices)); err != nil {
			return sent, err
		}
	}
	for i, file := range out.Files {
		caption := ""
		if captioned && i == 0 {
			caption = text
		}
		message, err := d.upload(ctx, file, caption, about)
		if err != nil {
			return sent, err
		}
		if err := add(d.post(ctx, to, message, nil)); err != nil {
			return sent, err
		}
		about = nil
	}
	return sent, nil
}

// upload encrypts and uploads a media file to WhatsApp and returns the corresponding message payload.
func (d *device) upload(ctx context.Context, file gateway.File, caption string, about *waE2E.ContextInfo) (*waE2E.Message, error) {
	body, _, err := d.link.Open(ctx, file)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(body)
	body.Close()
	if err != nil {
		return nil, err
	}
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	kind := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), http.DetectContentType(data))
	media := whatsmeow.MediaDocument
	switch file.Kind {
	case gateway.Image, gateway.Sticker:
		media = whatsmeow.MediaImage
	case gateway.Audio, gateway.Voice:
		// Unsupported audio formats fall back to document messages.
		if kind = sound(kind, name); slices.ContainsFunc(playedSound, func(played string) bool { return strings.HasPrefix(kind, played) }) {
			media = whatsmeow.MediaAudio
		}
	case gateway.Video, gateway.Animation:
		media = whatsmeow.MediaVideo
		// Convert non-MP4/3GP videos and GIFs to MP4 via ffmpeg; fall back to image or document on failure.
		if !strings.HasPrefix(kind, "video/mp4") && !strings.HasPrefix(kind, "video/3gpp") {
			if made, ok := d.mp4(ctx, data, name, file.Kind == gateway.Animation); ok {
				data, kind = made, "video/mp4"
			} else if file.Kind == gateway.Animation && strings.HasPrefix(kind, "image/") {
				media = whatsmeow.MediaImage
			} else {
				media = whatsmeow.MediaDocument
			}
		}
	}
	uploading, cancel := context.WithTimeout(ctx, d.link.Config.GetDuration(whatsappconfig.SendTimeout))
	defer cancel()
	up, err := d.client.Upload(uploading, data, media)
	if err != nil {
		return nil, fmt.Errorf("failed to upload %s to WhatsApp: %w", name, err)
	}
	var text *string
	if caption != "" {
		text = proto.String(caption)
	}
	switch media {
	case whatsmeow.MediaImage:
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: &kind, Caption: text,
			ContextInfo: about}}, nil
	case whatsmeow.MediaAudio:
		// WhatsApp requires Opus-in-Ogg MIME type for voice notes.
		voice := file.Kind == gateway.Voice && strings.HasPrefix(kind, "audio/ogg")
		if voice {
			kind = "audio/ogg; codecs=opus"
		}
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: &kind, PTT: &voice,
			ContextInfo: about}}, nil
	case whatsmeow.MediaVideo:
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: &kind, Caption: text,
			GifPlayback: proto.Bool(file.Kind == gateway.Animation), ContextInfo: about}}, nil
	}
	return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
		FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: &kind, FileName: &name,
		Title: &name, Caption: text, ContextInfo: about}}, nil
}

// sound normalizes common audio MIME variants to WhatsApp-supported types.
func sound(kind, name string) string {
	switch {
	case strings.HasPrefix(kind, "audio/x-m4a"), strings.HasPrefix(kind, "audio/m4a"), strings.EqualFold(filepath.Ext(name), ".m4a"):
		return "audio/mp4"
	case strings.HasPrefix(kind, "audio/mp3"), strings.HasPrefix(kind, "audio/x-mp3"):
		return "audio/mpeg"
	case strings.HasPrefix(kind, "audio/x-aac"):
		return "audio/aac"
	}
	return kind
}

// mp4 converts video or animation bytes to WhatsApp-compatible MP4 using ffmpeg, stripping audio when quiet is true.
func (d *device) mp4(ctx context.Context, data []byte, name string, quiet bool) ([]byte, bool) {
	if d.speech == nil {
		return nil, false
	}
	job := d.speech.Job(d.link.Config)
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		d.link.Log().Warn().Str("file", name).Msg("ffmpeg is required to convert video for WhatsApp, but it is not installed")
		return nil, false
	}
	dir, err := os.MkdirTemp(job.Scratch(), "icebath-whatsapp-")
	if err != nil {
		return nil, false
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in"+strings.ToLower(filepath.Ext(name))), filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, false
	}
	// Ensure even dimensions and yuv420p pixel format for mobile playback.
	argv := []string{ffmpeg, "-v", "error", "-y", "-i", in, "-movflags", "+faststart", "-pix_fmt", "yuv420p", "-vf",
		"scale=trunc(iw/2)*2:trunc(ih/2)*2"}
	if quiet {
		argv = append(argv, "-an")
	}
	if captured, err := speech.Run(ctx, append(argv, "-f", "mp4", out), convertLimit, job.Environ(nil)); err != nil {
		d.link.Log().Warn().Str("file", name).Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("ffmpeg failed to convert video for WhatsApp")
		return nil, false
	}
	made, err := os.ReadFile(out)
	return made, err == nil && len(made) > 0
}

// Edit updates a previously sent message within WhatsApp's edit window, preserving mentions and reply context.
func (d *device) Edit(ctx context.Context, place gateway.Chat, message string, out gateway.Outgoing) error {
	to, err := target(place)
	if err != nil {
		return err
	}
	id, _ := parseID(message)
	d.mu.Lock()
	kept := d.messages[id]
	var before *waE2E.Message
	if kept != nil {
		before = kept.message
	}
	d.mu.Unlock()
	if kept != nil && time.Since(kept.info.Timestamp) > whatsmeow.EditWindow-editMargin {
		return fmt.Errorf("WhatsApp allows editing messages only within %s of sending.",
			strs.Span(whatsmeow.EditWindow))
	}
	text, called := d.written(out.Text, out.Mentions)
	about := &waE2E.ContextInfo{MentionedJID: called}
	if answered := contextOf(before); answered.GetStanzaID() != "" {
		about.StanzaID, about.Participant, about.QuotedMessage = answered.StanzaID, answered.Participant, answered.QuotedMessage
	}
	content := &waE2E.Message{Conversation: proto.String(text)}
	if len(called) > 0 || about.StanzaID != nil {
		content = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text), ContextInfo: about}}
	}
	if _, err := d.post(ctx, to, d.client.BuildEdit(to, id, content), nil); err != nil {
		return err
	}
	// Update cached message so future quotes reflect the edited text.
	if kept != nil {
		d.mu.Lock()
		kept.message = content
		d.mu.Unlock()
	}
	return nil
}

// Delete revokes a previously sent message.
func (d *device) Delete(ctx context.Context, place gateway.Chat, message string) error {
	to, err := target(place)
	if err != nil {
		return err
	}
	id, _ := parseID(message)
	_, err = d.post(ctx, to, d.client.BuildRevoke(to, types.EmptyJID, id), nil)
	return err
}

// Typing sends composing presence and marks queued incoming messages as read/played when enabled.
func (d *device) Typing(ctx context.Context, place gateway.Chat) error {
	to, err := target(place)
	if err != nil || !d.client.IsLoggedIn() {
		return err
	}
	d.mu.Lock()
	unread := d.unread[place.ID]
	delete(d.unread, place.ID)
	d.mu.Unlock()
	if d.link.Config.GetBool(whatsappconfig.ReadReceipts) {
		d.read(ctx, unread)
	}
	return d.client.SendChatPresence(ctx, to, types.ChatPresenceComposing, types.ChatPresenceMediaText)
}

// read marks messages as read and voice notes as played, grouped by chat and sender.
func (d *device) read(ctx context.Context, messages []*held) {
	type writer struct{ chat, sender types.JID }
	read, played := map[writer][]types.MessageID{}, map[writer][]types.MessageID{}
	for _, message := range messages {
		at := writer{message.info.Chat, message.info.Sender}
		read[at] = append(read[at], message.info.ID)
		if message.message.GetAudioMessage().GetPTT() {
			played[at] = append(played[at], message.info.ID)
		}
	}
	for at, ids := range read {
		if err := d.client.MarkRead(ctx, ids, time.Now(), at.chat, at.sender); err != nil {
			d.link.Log().Warn().Str("chat", at.chat.String()).Err(err).Msg("Failed to mark messages as read")
		}
	}
	for at, ids := range played {
		if err := d.client.MarkRead(ctx, ids, time.Now(), at.chat, at.sender, types.ReceiptTypePlayed); err != nil {
			d.link.Log().Warn().Str("chat", at.chat.String()).Err(err).Msg("Failed to mark voice messages as played")
		}
	}
}

// React sets an emoji reaction on a message, replacing any prior reaction.
func (d *device) React(ctx context.Context, place gateway.Chat, message, emoji string) error {
	to, err := target(place)
	if err != nil {
		return err
	}
	id, sender := parseID(message)
	_, err = d.post(ctx, to, d.client.BuildReaction(to, sender, id, emoji), nil)
	return err
}

// Unreact clears this device's reaction from a message.
func (d *device) Unreact(ctx context.Context, place gateway.Chat, message, _ string) error {
	return d.React(ctx, place, message, "")
}

// Confidential reports that a direct chat here reaches only the person in it (a chat with one contact; groups arrive as group chats), so /login may post a sign-in link and code
// there.
func (d *device) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
