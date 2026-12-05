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
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	whatsappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A phone number written after an at sign, which calls whoever has it, where what goes before the sign is no part of a word, as it is in
// an address of mail
var atNumber = regexp.MustCompile(`(^|[^\p{L}\p{N}_@])@(\d{6,15})\b`)

// Media types of sound WhatsApp plays in the chat, other sound going as a document
var playedSound = []string{"audio/aac", "audio/mp4", "audio/mpeg", "audio/amr", "audio/ogg", "audio/opus"}

// The chat a message goes to
func target(place gateway.Chat) (types.JID, error) {
	jid, err := types.ParseJID(place.ID)
	if err != nil || jid.User == "" {
		// A chat named by a phone number alone is that user's
		if number := digits(place.ID); number != "" && !strings.Contains(place.ID, "@") {
			return types.NewJID(number, types.DefaultUserServer), nil
		}
		return types.JID{}, gateway.Refuse(fmt.Errorf("%q is not a WhatsApp chat.", place.ID))
	}
	return jid, nil
}

// Sends one message and remembers it as the device's own: what it says, for an answer that quotes it, and for a poll what the digest of
// each choice sends back. Messages go one at a time, each the gap the profile asks for after the one before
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
	// The message is known as the device's own before WhatsApp has it, so nothing of it that comes back, such as a vote, is missed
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

// A failure to send as the host takes it: refused for good where no later try mends it, such as a number that is not on WhatsApp or a
// group the account left, offline where the connection is gone, and otherwise one a later try may mend
func failed(err error) error {
	_, dropped := errors.AsType[*whatsmeow.DisconnectedError](err)
	switch {
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		return gateway.Refuse(errors.New("That number is not on WhatsApp, so nothing was sent to it."))
	case errors.Is(err, whatsmeow.ErrNoPermissionInGroup):
		return gateway.Refuse(errors.New("Only the group's admins can write in it, so nothing was posted there."))
	case errors.Is(err, whatsmeow.ErrNotInGroup), errors.Is(err, whatsmeow.ErrGroupNotFound):
		return gateway.Refuse(errors.New("The account is not in that group, so nothing was posted there."))
	case errors.Is(err, whatsmeow.ErrUnknownServer), errors.Is(err, whatsmeow.ErrRecipientADJID),
		errors.Is(err, whatsmeow.ErrBroadcastListUnsupported):
		return gateway.Refuse(fmt.Errorf("WhatsApp does not accept messages in that chat: %w.", err))
	case dropped, errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return gateway.ErrOffline
	}
	return fmt.Errorf("WhatsApp did not take the message: %w", err)
}

// What ties a message to the message it answers and to the people it calls: the answered message as the device knows it, so the quote
// shows what it said, and the ids of the people the text calls. nil for a message that does neither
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

// A message as an answer quotes it: without what it answered itself and without the secrets of its own, which a quote carries nothing of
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

// The text as WhatsApp shows it, with the ids of the people it calls: each person the host knows it calls written as an at sign and
// their number, as WhatsApp writes a mention, and any number written after an at sign. Under the heading of answers where the profile
// has one
func (d *device) written(text string, mentions []gateway.Mention) (string, []string) {
	text = clean(text)
	var called []string
	// The longest words first, so a mention of Ann Lee is not taken for one of Ann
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
	for _, found := range atNumber.FindAllStringSubmatch(text, -1) {
		if !slices.ContainsFunc(called, func(id string) bool { return strings.HasPrefix(id, found[2]+"@") }) {
			called = append(called, types.NewJID(found[2], types.DefaultUserServer).String())
		}
	}
	if above := heading(d.link.Config); above != "" && strings.TrimSpace(text) != "" {
		text = above + "\n" + text
	}
	return text, called
}

// The text with the words that call someone written as an at sign and the id given, wherever they stand on their own rather than run on
// into a longer word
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

// Whether the character goes on a word, so a name right before an at sign, or a letter right after the words that call someone, runs on
// into that word
func wordy(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// The id a user is called by in a message: their phone number where it is known, otherwise the id WhatsApp gave them. Empty for someone of
// no id WhatsApp knows
func reachable(who gateway.Person) types.JID {
	var lid types.JID
	for _, alias := range who.Aliases {
		jid, err := types.ParseJID(alias)
		switch {
		case err != nil || !strings.Contains(alias, "@") || jid.User == "":
			// A handle or a number written alone is looked at below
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

// A poll to post: the labels of its choices, and what the digest of each sends back once it is voted for
type ballot struct {
	labels  []string
	choices map[string]string
}

// The choices under a message as WhatsApp shows them, as it has no buttons for a linked device: those that send something back go in
// polls of at most mostChoices each, shared as evenly as they go so that no poll is left with one choice, which WhatsApp does not show.
// A lone choice is written under the text as a numbered line, answered by its number or its words, and one that opens an address as a
// line with the address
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

// ballotOf makes one poll with the choices, each label unique within the poll, because WhatsApp tells a vote by the label's digest. A label
// can't be split, so one over WhatsApp's 100 character poll option limit is cut at the limit with "...".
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

// Posts the message: its text under the heading the profile gives answers, then its choices as polls, then each file by its kind with
// the text as the caption of the first where it fits. What ties it to the message it answers and to the people it calls goes with what is
// posted first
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

// Uploads a file, encrypted as WhatsApp keeps files, and gives the message that carries it with its caption and with what ties it to the
// message it answers and to the people the caption calls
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
		// Sound WhatsApp does not play in the chat goes as a document
		if kind = sound(kind, name); slices.ContainsFunc(playedSound, func(played string) bool { return strings.HasPrefix(kind, played) }) {
			media = whatsmeow.MediaAudio
		}
	case gateway.Video, gateway.Animation:
		media = whatsmeow.MediaVideo
		// WhatsApp plays an MP4, so anything else, such as a GIF, is made into one first. A moving picture that can't be goes as a still
		// image, and a video as a document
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
		return nil, fmt.Errorf("WhatsApp would not take %s: %w", name, err)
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
		// WhatsApp plays only Opus in an Ogg file as a voice message, and wants it named so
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

// The media type of sound as WhatsApp names it, for the names other programs give the same kinds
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

// The moving picture or the video in data as an MP4 that WhatsApp plays, made by the ffmpeg of the computer, without sound for a moving
// picture. false where the computer has no ffmpeg or it made none
func (d *device) mp4(ctx context.Context, data []byte, name string, quiet bool) ([]byte, bool) {
	if d.speech == nil {
		return nil, false
	}
	job := d.speech.Job(d.link.Config)
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		d.link.Log().Warn().Str("file", name).Msg("ffmpeg is needed to make a video that WhatsApp plays, and it is not installed")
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
	// Both sides of the picture even, and its colours in the one form every phone plays
	argv := []string{ffmpeg, "-v", "error", "-y", "-i", in, "-movflags", "+faststart", "-pix_fmt", "yuv420p", "-vf",
		"scale=trunc(iw/2)*2:trunc(ih/2)*2"}
	if quiet {
		argv = append(argv, "-an")
	}
	if captured, err := speech.Run(ctx, append(argv, "-f", "mp4", out), convertLimit, job.Environ(nil)); err != nil {
		d.link.Log().Warn().Str("file", name).Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("ffmpeg could not make a video that WhatsApp plays")
		return nil, false
	}
	made, err := os.ReadFile(out)
	return made, err == nil && len(made) > 0
}

// Changes the text of a message the device sent, under the heading it was posted under, with the people it calls and still answering the
// message it answered. WhatsApp shows a change only within a while of the message being sent, so an older message is left as it is,
// which has the host post the reply again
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
		return fmt.Errorf("WhatsApp shows a message edit only within %s of sending, so the message was not changed.",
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
	// An answer that quotes the message shows what it says now
	if kept != nil {
		d.mu.Lock()
		kept.message = content
		d.mu.Unlock()
	}
	return nil
}

// Takes back a message the device sent
func (d *device) Delete(ctx context.Context, place gateway.Chat, message string) error {
	to, err := target(place)
	if err != nil {
		return err
	}
	id, _ := parseID(message)
	_, err = d.post(ctx, to, d.client.BuildRevoke(to, types.EmptyJID, id), nil)
	return err
}

// Shows that an answer is being written. Where the profile asks for it, what the chat brought since the last answer is marked as read
// first, and the voice messages among it as played, the agent having heard them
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

// Marks the messages as read, those of each writer together as WhatsApp asks, and the voice messages among them as played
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
			d.link.Log().Warn().Str("chat", at.chat.String()).Err(err).Msg("Messages could not be marked as read")
		}
	}
	for at, ids := range played {
		if err := d.client.MarkRead(ctx, ids, time.Now(), at.chat, at.sender, types.ReceiptTypePlayed); err != nil {
			d.link.Log().Warn().Str("chat", at.chat.String()).Err(err).Msg("Voice messages could not be marked as played")
		}
	}
}

// Marks a message with the emoji, in place of any mark the device set on it before
func (d *device) React(ctx context.Context, place gateway.Chat, message, emoji string) error {
	to, err := target(place)
	if err != nil {
		return err
	}
	id, sender := parseID(message)
	_, err = d.post(ctx, to, d.client.BuildReaction(to, sender, id, emoji), nil)
	return err
}

// Takes the device's mark off a message
func (d *device) Unreact(ctx context.Context, place gateway.Chat, message, _ string) error {
	return d.React(ctx, place, message, "")
}
