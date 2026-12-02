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
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	whatsappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Mark before what the owner of an account kept for the agent typed on its phone, so the agent tells it from what the person wrote
const ownerMark = "[The owner of the account wrote this] "

// Words for the file a message answered holds, by its kind, where it says nothing itself
var sentKinds = map[string]string{gateway.Image: "sent an image", gateway.Video: "sent a video", gateway.Animation: "sent a GIF",
	gateway.Audio: "sent an audio file", gateway.Voice: "sent a voice message", gateway.Document: "sent a document",
	gateway.Sticker: "sent a sticker"}

// Hands a message to the host. On an account of the agent's own what anyone else writes is taken, with what its owner types on its
// phone where the profile asks for that, and on the person's own account what they write in the chat with themselves. What the device
// sent itself never comes back
func (d *device) arrived(e *events.Message) {
	info, m := e.Info, unwrapped(e.Message)
	if m == nil || info.Chat.Server == types.BroadcastServer || info.Chat.Server == types.NewsletterServer {
		return
	}
	d.mu.Lock()
	echo := d.messages[info.ID] != nil && d.messages[info.ID].posted
	d.mu.Unlock()
	owner := d.owned(info)
	if echo || !owner && !d.answered(info) {
		return
	}
	// Who wrote the message, which names it with its own id, and the person it is handed under
	writer := info.Sender.ToNonAD()
	sender, alternate := writer, info.SenderAlt.ToNonAD()
	if owner {
		// What the owner types goes to the session of the person they write to, whose chat it is
		sender, alternate = info.Chat.ToNonAD(), info.RecipientAlt.ToNonAD()
	}
	// A person WhatsApp names by an id of its own is known by their phone number where WhatsApp told it, with the message or before, so
	// the rules and the chats of the profile find them by the number they know
	number := d.number(sender, alternate)
	name := info.PushName
	if owner {
		name = ""
	}
	from := person(sender, number, name)
	place := gateway.Chat{ID: info.Chat.ToNonAD().String(), Kind: gateway.Direct, Title: from.Name}
	if info.IsGroup {
		place.Kind, place.Title = gateway.Group, ""
	} else if info.Chat.Server == types.HiddenUserServer && number.User != "" && info.Chat.User == sender.User {
		place.ID = number.String()
	}
	// The owner's words reach the agent only in a chat with someone the profile lets in, and nothing of the owner but their words does
	if owner && (!d.link.Lets(place, from) || m.GetPollUpdateMessage() != nil || m.GetReactionMessage() != nil ||
		m.GetEncReactionMessage() != nil) {
		return
	}
	if m.GetPollUpdateMessage() != nil {
		d.voted(e, place, from)
		return
	}
	if m.GetReactionMessage() != nil || m.GetEncReactionMessage() != nil {
		d.reacted(e, place, from)
		return
	}
	id, key, edited := messageID(info.ID, writer), info.ID, false
	// Word of a message sent earlier names that message: one taken back is gone, and one its writer changed comes as it stands now
	// under the id it had
	if change := m.GetProtocolMessage(); change != nil {
		target := types.MessageID(change.GetKey().GetID())
		switch change.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			if target == "" {
				return
			}
			// In a group someone who looks after it may take out what another member wrote, who is then named beside the message
			author := writer
			if named, err := types.ParseJID(change.GetKey().GetParticipant()); err == nil && !named.IsEmpty() {
				author = named.ToNonAD()
			}
			d.link.Receive(gateway.Message{ID: d.known(target, author), Chat: place, From: from, Withdrawn: true})
			return
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			if target == "" || change.GetEditedMessage() == nil {
				return
			}
			m, id, key, edited = unwrapped(change.GetEditedMessage()), d.known(target, writer), target, true
		default:
			return
		}
	}
	out := gateway.Message{ID: id, Chat: place, From: from, Text: said(m), Time: info.Timestamp, Mentioned: place.Kind == gateway.Direct,
		Edited: edited}
	if file := fileOf(m, id); file != nil {
		out.Files = append(out.Files, *file)
	}
	about := contextOf(m)
	for _, called := range about.GetMentionedJID() {
		if jid, err := types.ParseJID(called); err == nil && d.mine(jid) {
			out.Mentioned = true
		}
	}
	// The account's number written in the text names it as well, as WhatsApp writes a mention of it, and is no part of what is asked
	names := d.names()
	for _, name := range names {
		out.Mentioned = out.Mentioned || writes(out.Text, name)
	}
	// In the chat with themselves, a message under the heading of answers is one of the agent's that came back, not the person's
	if above := heading(d.link.Config); above != "" && strings.HasPrefix(strings.TrimSpace(out.Text), above) {
		return
	}
	out.Text = uncalled(out.Text, names)
	if about.GetQuotedMessage() != nil && about.GetStanzaID() != "" {
		quote, file := d.quoted(info, about)
		out.Reply, out.Mentioned = quote, out.Mentioned || quote.Own
		if file != nil {
			out.Files = append(out.Files, *file)
		}
	}
	if strings.TrimSpace(out.Text) == "" && len(out.Files) == 0 {
		return
	}
	if owner {
		out.Text = ownerMark + out.Text
	}
	d.mu.Lock()
	kept := d.store(key, info, m)
	// What the person wrote is marked as read once an answer is written in the chat, where the profile asks for that
	if !edited && !info.IsFromMe && d.link.Config.GetBool(whatsappconfig.ReadReceipts) {
		unread := append(d.unread[place.ID], kept)
		d.unread[place.ID] = unread[max(0, len(unread)-unreadKept):]
	}
	d.mu.Unlock()
	d.link.Receive(out)
}

// Remembers a message that arrived under its own id, the lock held. A message changed after it was remembered keeps where it came from,
// and the file it carried where the change carries none
func (d *device) store(id types.MessageID, info types.MessageInfo, m *waE2E.Message) *held {
	kept := &held{info: info, message: m}
	if old := d.messages[id]; old != nil {
		kept.info, kept.posted, kept.choices, kept.votes, kept.marks = old.info, old.posted, old.choices, old.votes, old.marks
		if part, _ := media(m); part == nil {
			if earlier, _ := media(old.message); earlier != nil {
				kept.message = old.message
			}
		}
	}
	kept.info.ID = id
	d.keep(id, kept)
	return kept
}

// The message inside the wrappings WhatsApp may put around one, such as around a message that disappears, one that is seen once or one
// hidden until it is tapped
func unwrapped(m *waE2E.Message) *waE2E.Message {
	m = (&events.Message{RawMessage: m}).UnwrapRaw().Message
	if hidden := m.GetSpoilerMessage().GetMessage(); hidden != nil {
		m = hidden
	}
	return m
}

// A person as the host knows them: by their phone number where it is known, else by the id WhatsApp gave them, with every other id they
// go by among their aliases
func person(sender, number types.JID, name string) gateway.Person {
	from := gateway.Person{ID: strs.Filled(number.User, sender.User), Name: strs.Filled(name, number.User, sender.User),
		Aliases: []string{sender.String()}}
	if number.User != "" {
		from.Aliases = append(from.Aliases, "+"+number.User, number.User)
	}
	if number.User != "" && number != sender {
		from.Aliases = append(from.Aliases, number.String())
	}
	return from
}

// What a message says as the agent reads it: its text or the caption of its file, a line for what holds no text of its own, such as a
// place, a contact or a poll, and for what a business sent, its text with the choices it offers; empty for a message that says nothing
func said(m *waE2E.Message) string {
	switch {
	case m.GetConversation() != "":
		return m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetText()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetCaption()
	case m.GetInstantImageMessage() != nil:
		return m.GetInstantImageMessage().GetCaption()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetCaption()
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage().GetCaption()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetCaption()
	case m.GetLocationMessage() != nil:
		where := m.GetLocationMessage()
		return located(where.GetName(), where.GetAddress(), where.GetDegreesLatitude(), where.GetDegreesLongitude())
	case m.GetLiveLocationMessage() != nil:
		where := m.GetLiveLocationMessage()
		return located("where they are now", where.GetCaption(), where.GetDegreesLatitude(), where.GetDegreesLongitude())
	case m.GetContactMessage() != nil:
		return contact(m.GetContactMessage().GetDisplayName(), m.GetContactMessage().GetVcard())
	case m.GetContactsArrayMessage() != nil:
		var lines []string
		for _, card := range m.GetContactsArrayMessage().GetContacts() {
			lines = append(lines, contact(card.GetDisplayName(), card.GetVcard()))
		}
		return strings.Join(lines, "\n")
	case pollOf(m) != nil:
		return polled(pollOf(m))
	case m.GetButtonsMessage() != nil:
		return buttoned(m.GetButtonsMessage())
	case m.GetTemplateMessage() != nil:
		return templated(m.GetTemplateMessage())
	case m.GetListMessage() != nil:
		return listed(m.GetListMessage())
	case m.GetInteractiveMessage() != nil:
		return interactive(m.GetInteractiveMessage())
	// A choice a person picked under what a business sent says what they picked
	case m.GetButtonsResponseMessage() != nil:
		return strs.Filled(m.GetButtonsResponseMessage().GetSelectedDisplayText(), m.GetButtonsResponseMessage().GetSelectedButtonID())
	case m.GetListResponseMessage() != nil:
		picked := m.GetListResponseMessage()
		return strs.Filled(picked.GetTitle(), picked.GetSingleSelectReply().GetSelectedRowID())
	case m.GetTemplateButtonReplyMessage() != nil:
		return strs.Filled(m.GetTemplateButtonReplyMessage().GetSelectedDisplayText(), m.GetTemplateButtonReplyMessage().GetSelectedID())
	case m.GetInteractiveResponseMessage() != nil:
		return m.GetInteractiveResponseMessage().GetBody().GetText()
	}
	return ""
}

// The poll a message starts, of whichever version of polls WhatsApp sent, nil for none
func pollOf(m *waE2E.Message) *waE2E.PollCreationMessage {
	for _, poll := range []*waE2E.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6()} {
		if poll != nil {
			return poll
		}
	}
	if inner := m.GetPollCreationMessageV4().GetMessage(); inner != nil {
		return pollOf(inner)
	}
	return nil
}

// A poll a person started, as a line the agent reads with its question and its choices
func polled(poll *waE2E.PollCreationMessage) string {
	var choices []string
	for _, option := range poll.GetOptions() {
		if name := strings.TrimSpace(option.GetOptionName()); name != "" {
			choices = append(choices, name)
		}
	}
	line := fmt.Sprintf("[The person started the poll %q", strs.Filled(poll.GetName(), "with no question"))
	if len(choices) > 0 {
		line += " with the choices " + strs.And(choices)
	}
	if most := int(poll.GetSelectableOptionsCount()); most > 1 {
		line += fmt.Sprintf(", up to %d of them picked", most)
	}
	return line + "]"
}

// What a business sent with choices under it, as the agent reads it: its lines that say something, then the choices it offers
func offered(lines []string, choices []string) string {
	var kept []string
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	if len(choices) > 0 {
		kept = append(kept, "[The message offers the choices "+strs.And(choices)+"]")
	}
	return strings.Join(kept, "\n")
}

// A choice of a business's message as the agent reads it: its words, with the address it opens or the number it calls
func choice(label, opens string) string {
	label, opens = strings.TrimSpace(label), strings.TrimSpace(opens)
	if opens == "" || opens == label {
		return label
	}
	return strs.Filled(label, opens) + " (" + opens + ")"
}

// What a business sent with buttons under it
func buttoned(message *waE2E.ButtonsMessage) string {
	var choices []string
	for _, button := range message.GetButtons() {
		if label := button.GetButtonText().GetDisplayText(); strings.TrimSpace(label) != "" {
			choices = append(choices, strings.TrimSpace(label))
		}
	}
	return offered([]string{message.GetText(), message.GetContentText(), message.GetFooterText()}, choices)
}

// What a business sent from one of its templates, with the buttons under it
func templated(message *waE2E.TemplateMessage) string {
	if hydrated := message.GetHydratedTemplate(); hydrated != nil {
		var choices []string
		for _, button := range hydrated.GetHydratedButtons() {
			switch {
			case button.GetQuickReplyButton() != nil:
				choices = append(choices, choice(button.GetQuickReplyButton().GetDisplayText(), ""))
			case button.GetUrlButton() != nil:
				choices = append(choices, choice(button.GetUrlButton().GetDisplayText(), button.GetUrlButton().GetURL()))
			case button.GetCallButton() != nil:
				choices = append(choices, choice(button.GetCallButton().GetDisplayText(), button.GetCallButton().GetPhoneNumber()))
			}
		}
		return offered([]string{hydrated.GetHydratedTitleText(), hydrated.GetHydratedContentText(), hydrated.GetHydratedFooterText()},
			slices.DeleteFunc(choices, func(choice string) bool { return choice == "" }))
	}
	return interactive(message.GetInteractiveMessageTemplate())
}

// What a business sent with a list of choices that opens under it
func listed(message *waE2E.ListMessage) string {
	var choices []string
	for _, section := range message.GetSections() {
		for _, row := range section.GetRows() {
			label := strings.TrimSpace(row.GetTitle())
			if described := strings.TrimSpace(row.GetDescription()); described != "" {
				label = strs.Filled(label, described)
				if label != described {
					label += ", " + described
				}
			}
			if label != "" {
				choices = append(choices, label)
			}
		}
	}
	return offered([]string{message.GetTitle(), message.GetDescription(), message.GetFooterText()}, choices)
}

// What a business sent with the buttons of its newer messages under it, each button saying what it shows and what it opens in its own
// words
func interactive(message *waE2E.InteractiveMessage) string {
	var choices []string
	for _, button := range message.GetNativeFlowMessage().GetButtons() {
		var params struct {
			Text   string `json:"display_text"`
			URL    string `json:"url"`
			Number string `json:"phone_number"`
		}
		if json.Unmarshal([]byte(button.GetButtonParamsJSON()), &params) != nil {
			continue
		}
		if label := choice(params.Text, strs.Filled(params.URL, params.Number)); label != "" {
			choices = append(choices, label)
		}
	}
	head := message.GetHeader()
	return offered([]string{head.GetTitle(), head.GetSubtitle(), message.GetBody().GetText(), message.GetFooter().GetText()}, choices)
}

// The part of a message that holds its file, with the kind of file it is, nil for a message that carries none: what a person sent, or
// the image, video or document at the head of what a business sent
func media(m *waE2E.Message) (whatsmeow.DownloadableMessage, string) {
	switch {
	case m.GetImageMessage() != nil:
		return m.GetImageMessage(), gateway.Image
	case m.GetInstantImageMessage() != nil:
		return m.GetInstantImageMessage(), gateway.Image
	case m.GetStickerMessage() != nil:
		return m.GetStickerMessage(), gateway.Sticker
	case m.GetVideoMessage() != nil && m.GetVideoMessage().GetGifPlayback():
		return m.GetVideoMessage(), gateway.Animation
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage(), gateway.Video
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage(), gateway.Video
	case m.GetAudioMessage() != nil && m.GetAudioMessage().GetPTT():
		return m.GetAudioMessage(), gateway.Voice
	case m.GetAudioMessage() != nil:
		return m.GetAudioMessage(), gateway.Audio
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage(), gateway.KindOf(m.GetDocumentMessage().GetFileName())
	}
	hydrated, buttons, head := m.GetTemplateMessage().GetHydratedTemplate(), m.GetButtonsMessage(), m.GetInteractiveMessage().GetHeader()
	if head == nil {
		head = m.GetTemplateMessage().GetInteractiveMessageTemplate().GetHeader()
	}
	for _, image := range []*waE2E.ImageMessage{buttons.GetImageMessage(), hydrated.GetImageMessage(), head.GetImageMessage()} {
		if image != nil {
			return image, gateway.Image
		}
	}
	for _, video := range []*waE2E.VideoMessage{buttons.GetVideoMessage(), hydrated.GetVideoMessage(), head.GetVideoMessage()} {
		if video != nil {
			return video, gateway.Video
		}
	}
	documents := []*waE2E.DocumentMessage{buttons.GetDocumentMessage(), hydrated.GetDocumentMessage(), head.GetDocumentMessage()}
	for _, document := range documents {
		if document != nil {
			return document, gateway.KindOf(document.GetFileName())
		}
	}
	return nil, ""
}

// The file a message carries as the host takes it, by the id the host fetches its bytes with; nil for a message that carries none
func fileOf(m *waE2E.Message, id string) *gateway.File {
	part, kind := media(m)
	if part == nil {
		return nil
	}
	file := &gateway.File{Kind: kind, ID: id}
	switch carried := part.(type) {
	case *waE2E.ImageMessage:
		file.Name, file.MIME, file.Size = "image.jpg", carried.GetMimetype(), int64(carried.GetFileLength())
		file.Caption = carried.GetCaption()
	case *waE2E.VideoMessage:
		file.Name, file.MIME, file.Size = "video.mp4", carried.GetMimetype(), int64(carried.GetFileLength())
		file.Seconds, file.Caption = float64(carried.GetSeconds()), carried.GetCaption()
		if kind == gateway.Animation {
			file.Name = "animation.mp4"
		}
	case *waE2E.AudioMessage:
		file.Name, file.MIME, file.Size = "audio.ogg", carried.GetMimetype(), int64(carried.GetFileLength())
		file.Seconds = float64(carried.GetSeconds())
	case *waE2E.DocumentMessage:
		file.Name, file.MIME = strs.Filled(carried.GetFileName(), carried.GetTitle(), "document"), carried.GetMimetype()
		file.Size, file.Caption = int64(carried.GetFileLength()), carried.GetCaption()
	case *waE2E.StickerMessage:
		file.Name, file.MIME, file.Size = "sticker.webp", carried.GetMimetype(), int64(carried.GetFileLength())
	}
	return file
}

// What a message says of its place in the chat, whatever kind of message it is: whom it names and the message it answers; nil for none
func contextOf(m *waE2E.Message) *waE2E.ContextInfo {
	if m == nil {
		return nil
	}
	var found *waE2E.ContextInfo
	m.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.Kind() != protoreflect.MessageKind || field.IsList() || field.IsMap() {
			return true
		}
		part := value.Message()
		if about := contextField(part); about != nil {
			found, _ = part.Get(about).Message().Interface().(*waE2E.ContextInfo)
		}
		return found == nil
	})
	return found
}

// The field of a part of a message that tells whom the part names and what it answers, nil for a part that tells neither
func contextField(part protoreflect.Message) protoreflect.FieldDescriptor {
	about := part.Descriptor().Fields().ByName("contextInfo")
	if about == nil || about.Kind() != protoreflect.MessageKind || !part.Has(about) {
		return nil
	}
	return about
}

// Whether the text holds the number, not as part of a longer one, as a person writes a number to call whoever has it
func writes(text, number string) bool {
	return number != "" && regexp.MustCompile(`(^|\D)`+regexp.QuoteMeta(number)+`(\D|$)`).MatchString(text)
}

// The text without the at signs and the numbers that call the account, each with the commas, colons and dashes and the space after it;
// the text as it is when nothing else remains
func uncalled(text string, names []string) string {
	cut := text
	for _, name := range names {
		cut = regexp.MustCompile(`@`+regexp.QuoteMeta(name)+`\b[,:\-]*\s*`).ReplaceAllString(cut, "")
	}
	if cut = strings.TrimSpace(cut); cut != "" {
		return cut
	}
	return text
}

// The message one answers, as far as WhatsApp sent it along: who wrote it, what it says or what kind of file it holds, and whether the
// agent wrote it; with the file it holds, which the device keeps for the host to fetch, nil for none
func (d *device) quoted(info types.MessageInfo, about *waE2E.ContextInfo) (*gateway.Quote, *gateway.File) {
	stanza := types.MessageID(about.GetStanzaID())
	author, _ := types.ParseJID(about.GetParticipant())
	author = author.ToNonAD()
	message := unwrapped(about.GetQuotedMessage())
	d.mu.Lock()
	kept := d.messages[stanza]
	var remembered *waE2E.Message
	if kept != nil {
		remembered = kept.message
	}
	d.mu.Unlock()
	name := ""
	if kept != nil {
		author, name = kept.info.Sender.ToNonAD(), kept.info.PushName
		// The message as it arrived or was sent holds what is needed to fetch its file, which the copy in the answer may lack
		if part, _ := media(remembered); part != nil {
			message = remembered
		}
	}
	// On the person's own account their notes are the account's as much as the agent's answers, so only what the device sent, or what
	// stands under the heading of answers, is the agent's
	own := kept != nil && kept.posted
	if !own && d.mine(author) {
		above := heading(d.link.Config)
		own = d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf || above != "" &&
			strings.HasPrefix(strings.TrimSpace(said(message)), above)
	}
	// The message is known by the id the host was handed it with, the account's own by the id of the device's messages
	quote := &gateway.Quote{ID: messageID(stanza, author), Text: quotedText(message), Own: own}
	if kept == nil && d.mine(author) {
		quote.ID = messageID(stanza, d.self())
	}
	if !author.IsEmpty() {
		quote.From = person(author, d.number(author, types.EmptyJID), name)
	}
	file := fileOf(message, quote.ID)
	if file == nil {
		return quote, nil
	}
	// The file is fetched from the copy in the answer where the device holds nothing of the message itself, such as one it only saw
	// marked with an emoji. A message of another chat, as a person answers in private what was said in a group, is that chat's
	chat := info.Chat
	if remote, err := types.ParseJID(about.GetRemoteJID()); err == nil && !remote.IsEmpty() {
		chat = remote.ToNonAD()
	}
	if remembered == nil {
		d.mu.Lock()
		if kept != nil {
			kept.message = message
		} else {
			d.keep(stanza, &held{info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: author,
				IsFromMe: d.mine(author), IsGroup: chat.Server == types.GroupServer}, ID: stanza}, message: message})
		}
		d.mu.Unlock()
	}
	return quote, file
}

// What a message one answers says as the agent reads it: what it says, else the name of the document it holds, else what kind of file
// it holds; empty for none of these
func quotedText(m *waE2E.Message) string {
	if text := said(m); text != "" {
		return text
	}
	if name := strings.TrimSpace(m.GetDocumentMessage().GetFileName()); name != "" {
		return "sent the document " + name
	}
	_, kind := media(m)
	return sentKinds[kind]
}

// A place a person shared, as a line the agent reads with a link to the map
func located(name, address string, latitude, longitude float64) string {
	at := fmt.Sprintf("%g, %g", latitude, longitude)
	place := strings.Trim(strings.Join([]string{strings.TrimSpace(name), strings.TrimSpace(address)}, ", "), ", ")
	return fmt.Sprintf("[The person shared %s at %s: https://maps.google.com/?q=%s]", strs.Filled(place, "a place"), at,
		url.QueryEscape(at))
}

// A contact card a person shared, as a line the agent reads with the name and the numbers the card holds
func contact(name, card string) string {
	var numbers []string
	for _, line := range strings.Split(strings.ReplaceAll(card, "\r\n", "\n"), "\n") {
		field, value, ok := strings.Cut(line, ":")
		if ok && strings.HasPrefix(strings.ToUpper(field), "TEL") && strings.TrimSpace(value) != "" {
			numbers = append(numbers, strings.TrimSpace(value))
		}
		if ok && name == "" && strings.EqualFold(field, "FN") {
			name = strings.TrimSpace(value)
		}
	}
	shared := "[The person shared the contact " + strs.Filled(strings.TrimSpace(name), "without a name")
	if len(numbers) > 0 {
		shared += ", " + strs.And(numbers)
	}
	return shared + "]"
}

// The phone number of a person: the id itself when it is one, the other id WhatsApp sent with it when that is, else the number the
// device's store has kept for WhatsApp's own id; empty when none is known
func (d *device) number(sender, alternate types.JID) types.JID {
	for _, jid := range []types.JID{sender, alternate} {
		if jid.Server == types.DefaultUserServer && jid.User != "" {
			return jid
		}
	}
	if sender.Server != types.HiddenUserServer {
		return types.JID{}
	}
	found, err := d.client.Store.LIDs.GetPNForLID(d.link.Context(), sender)
	if err != nil || found.User == "" {
		return types.JID{}
	}
	return found.ToNonAD()
}

// Whether a message is one the profile answers: on an account of the agent's own, what anyone else wrote, and on the person's own
// account, only what they wrote in the chat with themselves
func (d *device) answered(info types.MessageInfo) bool {
	if d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf {
		return !info.IsFromMe
	}
	return info.IsFromMe && !info.IsGroup && d.mine(info.Chat)
}

// Whether a message is one the owner of an account kept for the agent typed on its phone, in a chat with one person, that the profile
// hands the agent
func (d *device) owned(info types.MessageInfo) bool {
	return info.IsFromMe && !info.IsGroup && !d.mine(info.Chat) &&
		(info.Chat.Server == types.DefaultUserServer || info.Chat.Server == types.HiddenUserServer) &&
		d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf && d.link.Config.GetBool(whatsappconfig.Owner)
}

// Hands a vote in a poll the device posted to the host as the press of the choice voted for. WhatsApp may send a vote again, which is
// taken once, and a vote taken back lets the same choice be voted for again
func (d *device) voted(e *events.Message, place gateway.Chat, from gateway.Person) {
	poll := types.MessageID(e.Message.GetPollUpdateMessage().GetPollCreationMessageKey().GetID())
	d.mu.Lock()
	kept := d.messages[poll]
	d.mu.Unlock()
	if kept == nil || kept.choices == nil {
		return
	}
	vote, err := d.client.DecryptPollVote(d.link.Context(), e)
	if err != nil {
		d.link.Log().Warn().Err(err).Msg("A vote in a poll could not be read")
		return
	}
	voter, picked := e.Info.Sender.ToNonAD().String(), ""
	for _, option := range vote.GetSelectedOptions() {
		if _, ok := kept.choices[string(option)]; ok {
			picked = string(option)
			break
		}
	}
	d.mu.Lock()
	if kept.votes == nil {
		kept.votes = map[string]string{}
	}
	again := picked != "" && kept.votes[voter] == picked
	kept.votes[voter] = picked
	d.mu.Unlock()
	if picked == "" || again {
		return
	}
	d.link.Receive(gateway.Message{ID: messageID(e.Info.ID, e.Info.Sender), Chat: place, From: from,
		Press: &gateway.Press{Data: kept.choices[picked], Message: messageID(poll, kept.info.Sender)}})
}

// Hands the host an emoji a person set on a message, or took off it. WhatsApp keeps one emoji of a person on a message, so a new one
// takes the place of the one before, which the host hears was taken off, and it tells of one taken off without naming it, which the
// device remembers
func (d *device) reacted(e *events.Message, place gateway.Chat, from gateway.Person) {
	reaction := e.Message.GetReactionMessage()
	if reaction == nil {
		decrypted, err := d.client.DecryptReaction(d.link.Context(), e)
		if err != nil {
			d.link.Log().Warn().Err(err).Msg("A reaction could not be read")
			return
		}
		reaction = decrypted
	}
	key := reaction.GetKey()
	target := types.MessageID(key.GetID())
	if target == "" {
		return
	}
	// The message marked was written by whoever marked it where the key says so, else by whom the key names in a group, and by the
	// account in a chat of two
	writer := e.Info.Sender.ToNonAD()
	if !key.GetFromMe() {
		writer = d.self()
		if named, err := types.ParseJID(key.GetParticipant()); err == nil && !named.IsEmpty() {
			writer = named.ToNonAD()
		}
	}
	id, emoji := d.known(target, writer), reaction.GetText()
	d.mu.Lock()
	kept := d.messages[target]
	if kept == nil {
		kept = &held{info: types.MessageInfo{MessageSource: types.MessageSource{Chat: e.Info.Chat, Sender: writer, IsFromMe: d.mine(writer),
			IsGroup: e.Info.IsGroup}, ID: target}}
		d.keep(target, kept)
	}
	if kept.marks == nil {
		kept.marks = map[string]string{}
	}
	before := kept.marks[from.ID]
	kept.marks[from.ID] = emoji
	d.mu.Unlock()
	if before == emoji {
		return
	}
	if before != "" {
		d.link.Receive(gateway.Message{Chat: place, From: from, Reaction: &gateway.Reaction{Message: id, Emoji: before, Removed: true}})
	}
	if emoji != "" {
		d.link.Receive(gateway.Message{Chat: place, From: from, Reaction: &gateway.Reaction{Message: id, Emoji: emoji}})
	}
}

// Reads the bytes of a file a person sent. WhatsApp keeps a file a while only, so one it no longer holds is asked of the phone it came
// from, which uploads it again
func (d *device) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	id, _ := parseID(file.ID)
	d.mu.Lock()
	kept := d.messages[id]
	var message *waE2E.Message
	if kept != nil {
		message = kept.message
	}
	d.mu.Unlock()
	part, _ := media(message)
	if part == nil {
		return nil, errors.New("The message the file came in is no longer known.")
	}
	data, err := d.client.Download(ctx, part)
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		data, err = d.reupload(ctx, kept.info, part)
	}
	if err != nil {
		return nil, fmt.Errorf("WhatsApp would not hand the file out: %w", err)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// The bytes of a file WhatsApp no longer holds, which the phone the message came from is asked to upload again
func (d *device) reupload(ctx context.Context, info types.MessageInfo, part whatsmeow.DownloadableMessage) ([]byte, error) {
	answer := make(chan *events.MediaRetry, 1)
	d.mu.Lock()
	d.retries[info.ID] = append(d.retries[info.ID], answer)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		waiting := slices.DeleteFunc(d.retries[info.ID], func(other chan *events.MediaRetry) bool { return other == answer })
		if len(waiting) > 0 {
			d.retries[info.ID] = waiting
		} else {
			delete(d.retries, info.ID)
		}
		d.mu.Unlock()
	}()
	if err := d.client.SendMediaRetryReceipt(ctx, &info, part.GetMediaKey()); err != nil {
		return nil, err
	}
	var retry *events.MediaRetry
	select {
	case retry = <-answer:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(retryLimit):
		return nil, errors.New("the phone it came from did not upload it again in time")
	}
	notice, err := whatsmeow.DecryptMediaRetryNotification(retry, part.GetMediaKey())
	if err != nil {
		return nil, err
	}
	if result := notice.GetResult(); result != waMmsRetry.MediaRetryNotification_SUCCESS {
		why := map[waMmsRetry.MediaRetryNotification_ResultType]string{waMmsRetry.MediaRetryNotification_NOT_FOUND: "no longer has it",
			waMmsRetry.MediaRetryNotification_DECRYPTION_ERROR: "could not decrypt it"}[result]
		return nil, fmt.Errorf("the phone it came from %s", strs.Filled(why, "could not upload it again"))
	}
	return d.client.DownloadMediaWithPath(ctx, notice.GetDirectPath(), part.GetFileEncSHA256(), part.GetFileSHA256(), part.GetMediaKey(),
		whatsmeow.GetMediaType(part), "", false)
}

// Hands the phone's answer about a file it was asked to upload again to whatever waits for it
func (d *device) retried(e *events.MediaRetry) {
	d.mu.Lock()
	waiting := d.retries[e.MessageID]
	delete(d.retries, e.MessageID)
	d.mu.Unlock()
	for _, answer := range waiting {
		select {
		case answer <- e:
		default:
		}
	}
}
