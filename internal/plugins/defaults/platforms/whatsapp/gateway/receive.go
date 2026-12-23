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
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	whatsappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prefix added to owner phone messages forwarded to the agent in bot mode.
const ownerMark = "[Sent by account owner] "

// sentKinds returns the map from media kinds to descriptions for quoted media attachments that have no text or filename.
var sentKinds = sync.OnceValue(func() map[string]string {
	return map[string]string{gateway.Image: "sent an image", gateway.Video: "sent a video", gateway.Animation: "sent a GIF",
		gateway.Audio: "sent an audio file", gateway.Voice: "sent a voice message", gateway.Document: "sent a document",
		gateway.Sticker: "sent a sticker"}
})

// arrived processes an incoming WhatsApp message event, skipping echoes, broadcasts, and disallowed modes.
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
	// Resolve the message author and routing sender.
	writer := info.Sender.ToNonAD()
	sender, alternate := writer, info.SenderAlt.ToNonAD()
	if owner {
		// Route owner messages from the phone to the recipient's direct chat session.
		sender, alternate = info.Chat.ToNonAD(), info.RecipientAlt.ToNonAD()
	}
	// Resolve WhatsApp LIDs to phone numbers when available so access rules and chat lookup match.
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
	// Forward owner phone messages only in allowed direct chats (excluding polls and reactions).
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
	// Handle message revocations and edits by updating or withdrawing the original message ID.
	if change := m.GetProtocolMessage(); change != nil {
		target := types.MessageID(change.GetKey().GetID())
		switch change.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			if target == "" {
				return
			}
			// Group admins may revoke another member's message; Participant identifies the author.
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
	// Plain phone-number mentions in text also count as mentioning the account and are stripped from the prompt.
	names := d.names()
	for _, name := range names {
		out.Mentioned = out.Mentioned || writes(out.Text, name)
	}
	// Ignore self-chat messages prefixed with the agent reply heading so bot replies do not loop.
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
	// Queue unread incoming messages to be marked read/played when typing begins.
	if !edited && !info.IsFromMe && d.link.Config.GetBool(whatsappconfig.ReadReceipts) {
		unread := append(d.unread[place.ID], kept)
		d.unread[place.ID] = unread[max(0, len(unread)-unreadKept):]
	}
	d.mu.Unlock()
	d.link.Receive(out)
}

// store caches an incoming message by ID, preserving sender metadata and media on edits without media. Caller must hold d.mu.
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

// unwrapped extracts the inner message from ephemeral, view-once, or spoiler wrappers.
func unwrapped(m *waE2E.Message) *waE2E.Message {
	m = (&events.Message{RawMessage: m}).UnwrapRaw().Message
	if hidden := m.GetSpoilerMessage().GetMessage(); hidden != nil {
		m = hidden
	}
	return m
}

// person builds a gateway.Person using the phone number as ID when known, falling back to the WhatsApp JID.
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

// said extracts readable text from a WhatsApp message, including captions, locations, contacts, polls, and interactive payloads.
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
	// Interactive replies from business messages carry the selected option text or ID.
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

// pollOf returns the poll creation message from any supported WhatsApp poll version.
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

// polled formats a poll creation message into a readable summary for the agent.
func polled(poll *waE2E.PollCreationMessage) string {
	var choices []string
	for _, option := range poll.GetOptions() {
		if name := strings.TrimSpace(option.GetOptionName()); name != "" {
			choices = append(choices, name)
		}
	}
	line := fmt.Sprintf("[Poll %q", strs.Filled(poll.GetName(), "untitled"))
	if len(choices) > 0 {
		line += " with options " + strs.And(choices)
	}
	if most := int(poll.GetSelectableOptionsCount()); most > 1 {
		line += fmt.Sprintf(", select up to %d", most)
	}
	return line + "]"
}

// offered joins non-empty message lines with an optional summary of interactive choices.
func offered(lines []string, choices []string) string {
	var kept []string
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	if len(choices) > 0 {
		kept = append(kept, "[Options: "+strs.And(choices)+"]")
	}
	return strings.Join(kept, "\n")
}

// choice formats an interactive button label together with its target URL or phone number.
func choice(label, opens string) string {
	label, opens = strings.TrimSpace(label), strings.TrimSpace(opens)
	if opens == "" || opens == label {
		return label
	}
	return strs.Filled(label, opens) + " (" + opens + ")"
}

// buttoned formats a legacy WhatsApp ButtonsMessage into text and options.
func buttoned(message *waE2E.ButtonsMessage) string {
	var choices []string
	for _, button := range message.GetButtons() {
		if label := button.GetButtonText().GetDisplayText(); strings.TrimSpace(label) != "" {
			choices = append(choices, strings.TrimSpace(label))
		}
	}
	return offered([]string{message.GetText(), message.GetContentText(), message.GetFooterText()}, choices)
}

// templated formats a WhatsApp TemplateMessage into text and action buttons.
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

// listed formats a WhatsApp ListMessage into text and selectable rows.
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

// interactive formats a WhatsApp InteractiveMessage into text and native flow buttons.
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

// media extracts the downloadable attachment and gateway media kind from a message or interactive header.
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

// fileOf builds a gateway.File descriptor from a message's downloadable media attachment.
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

// contextOf returns the first ContextInfo found on a message, containing mentions and quote metadata.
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

// contextField returns the contextInfo field descriptor on a message part if present.
func contextField(part protoreflect.Message) protoreflect.FieldDescriptor {
	about := part.Descriptor().Fields().ByName("contextInfo")
	if about == nil || about.Kind() != protoreflect.MessageKind || !part.Has(about) {
		return nil
	}
	return about
}

// writes reports whether text contains number as a standalone digit sequence.
func writes(text, number string) bool {
	return number != "" && regexp.MustCompile(`(^|\D)`+regexp.QuoteMeta(number)+`(\D|$)`).MatchString(text)
}

// uncalled strips @mention tokens matching names from text unless nothing else remains.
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

// quoted resolves the quoted message metadata and optional media attachment from ContextInfo, caching media if not already cached.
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
		// Prefer the cached original message for media fetching, since quoted copies often lack download metadata.
		if part, _ := media(remembered); part != nil {
			message = remembered
		}
	}
	// In self-chat mode, distinguish agent replies (prefixed by heading) from the user's own notes.
	own := kept != nil && kept.posted
	if !own && d.mine(author) {
		above := heading(d.link.Config)
		own = d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf || above != "" &&
			strings.HasPrefix(strings.TrimSpace(said(message)), above)
	}
	// Match the message ID format used when delivering messages to the host.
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
	// Cache the embedded quoted message for media downloads when the original message is not cached (for example, cross-chat replies).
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

// quotedText returns readable text, document filename, or media type description for a quoted message.
func quotedText(m *waE2E.Message) string {
	if text := said(m); text != "" {
		return text
	}
	if name := strings.TrimSpace(m.GetDocumentMessage().GetFileName()); name != "" {
		return "sent the document " + name
	}
	_, kind := media(m)
	return sentKinds()[kind]
}

// located formats a shared location with coordinates and a Google Maps link.
func located(name, address string, latitude, longitude float64) string {
	at := fmt.Sprintf("%g, %g", latitude, longitude)
	place := strings.Trim(strings.Join([]string{strings.TrimSpace(name), strings.TrimSpace(address)}, ", "), ", ")
	return fmt.Sprintf("[Shared %s at %s: https://maps.google.com/?q=%s]", strs.Filled(place, "location"), at,
		url.QueryEscape(at))
}

// contact formats a shared vCard into a readable summary with name and phone numbers.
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
	shared := "[Shared contact " + strs.Filled(strings.TrimSpace(name), "(unnamed)")
	if len(numbers) > 0 {
		shared += ", " + strs.And(numbers)
	}
	return shared + "]"
}

// number resolves the phone JID for a WhatsApp user, looking up LID mappings if needed.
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

// answered reports whether an incoming message should be processed under the configured mode.
func (d *device) answered(info types.MessageInfo) bool {
	if d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf {
		return !info.IsFromMe
	}
	return info.IsFromMe && !info.IsGroup && d.mine(info.Chat)
}

// owned reports whether an outgoing message from the linked phone should be forwarded to the agent.
func (d *device) owned(info types.MessageInfo) bool {
	return info.IsFromMe && !info.IsGroup && !d.mine(info.Chat) &&
		(info.Chat.Server == types.DefaultUserServer || info.Chat.Server == types.HiddenUserServer) &&
		d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf && d.link.Config.GetBool(whatsappconfig.Owner)
}

// voted decrypts a poll vote update and delivers a deduplicated button press to the host.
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
		d.link.Log().Warn().Err(err).Msg("Failed to decrypt poll vote")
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

// reacted handles incoming reactions, emitting removal events when a previous reaction is replaced or cleared.
func (d *device) reacted(e *events.Message, place gateway.Chat, from gateway.Person) {
	reaction := e.Message.GetReactionMessage()
	if reaction == nil {
		decrypted, err := d.client.DecryptReaction(d.link.Context(), e)
		if err != nil {
			d.link.Log().Warn().Err(err).Msg("Failed to decrypt reaction")
			return
		}
		reaction = decrypted
	}
	key := reaction.GetKey()
	target := types.MessageID(key.GetID())
	if target == "" {
		return
	}
	// Identify the target message author from key metadata.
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

// Fetch downloads a media attachment from a cached message, requesting a phone re-upload if expired (404/410).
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
		return nil, errors.New("The source message for this file is no longer cached.")
	}
	data, err := d.client.Download(ctx, part)
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		data, err = d.reupload(ctx, kept.info, part)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to download WhatsApp file: %w", err)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// reupload asks the sender's phone to re-upload expired media and downloads it once received.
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
		return nil, errors.New("the sender's phone did not re-upload the file in time")
	}
	notice, err := whatsmeow.DecryptMediaRetryNotification(retry, part.GetMediaKey())
	if err != nil {
		return nil, err
	}
	if result := notice.GetResult(); result != waMmsRetry.MediaRetryNotification_SUCCESS {
		why := map[waMmsRetry.MediaRetryNotification_ResultType]string{waMmsRetry.MediaRetryNotification_NOT_FOUND: "no longer has the file",
			waMmsRetry.MediaRetryNotification_DECRYPTION_ERROR: "could not decrypt the file"}[result]
		return nil, fmt.Errorf("the sender's phone %s", strs.Filled(why, "could not re-upload the file"))
	}
	return d.client.DownloadMediaWithPath(ctx, notice.GetDirectPath(), part.GetFileEncSHA256(), part.GetFileSHA256(), part.GetMediaKey(),
		whatsmeow.GetMediaType(part), "", false)
}

// retried delivers a media retry response to any callers waiting on the message ID.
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
