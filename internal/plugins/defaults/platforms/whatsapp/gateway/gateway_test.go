package gateway

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	whatsappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
)

// A device linked to the account of a number, which never connects to WhatsApp
func linked(t *testing.T, values map[string]any) (*device, *gatewaytest.Heard) {
	t.Helper()
	values[whatsappconfig.PhoneNumber] = "+1 (555) 000-1111"
	cfg := gatewaytest.Config(t, whatsappconfig.Register, values)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("a profile with a number is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "whatsapp.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	container := sqlstore.NewWithDB(db, "sqlite", waLog.Noop)
	if err := container.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	keys := container.NewDevice()
	keys.ID = &types.JID{User: "15550001111", Server: types.DefaultUserServer, Device: 7}
	return newDevice(link, whatsmeow.NewClient(keys, waLog.Noop), db, nil), heard
}

func info(chat, sender types.JID, id string, mine bool) types.MessageInfo {
	return types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: mine, IsGroup: chat.Server == types.GroupServer},
		ID: types.MessageID(id), PushName: "Ada", Timestamp: time.Unix(1700000000, 0)}
}

func TestWhatsAppArrivals(t *testing.T) {
	d, heard := linked(t, map[string]any{})
	ada := types.NewJID("15552223333", types.DefaultUserServer)
	account := types.NewJID("15550001111", types.DefaultUserServer)
	group := types.NewJID("120363000000000000", types.GroupServer)

	// What the account's other devices send is no message to the agent
	d.arrived(&events.Message{Info: info(ada, account, "MINE", true), Message: &waE2E.Message{Conversation: proto.String("from my phone")}})
	d.arrived(&events.Message{Info: info(ada, ada, "M1", false), Message: &waE2E.Message{Conversation: proto.String("hello")}})
	first := heard.Next(t)
	if first.ID != "M1|15552223333@s.whatsapp.net" || first.Chat.ID != "15552223333@s.whatsapp.net" || first.Chat.Kind != gateway.Direct ||
		first.Text != "hello" || !first.Mentioned || first.From.ID != "15552223333" || first.From.Name != "Ada" {
		t.Errorf("the direct message came as %+v", first)
	}
	known := false
	for _, alias := range first.From.Aliases {
		known = known || alias == "+15552223333"
	}
	if !known {
		t.Errorf("the sender is known as %v, want the number with its plus among them", first.From.Aliases)
	}

	d.arrived(&events.Message{Info: info(group, ada, "M2", false), Message: &waE2E.Message{Conversation: proto.String("nobody called")}})
	if quiet := heard.Next(t); quiet.Chat.Kind != gateway.Group || quiet.Mentioned {
		t.Errorf("a message of a group that calls nobody came as %+v", quiet)
	}
	d.arrived(&events.Message{Info: info(group, ada, "M3", false), Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("@15550001111 what now"), ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"15550001111@s.whatsapp.net"},
			StanzaID: proto.String("OLD"), Participant: proto.String("15550001111@s.whatsapp.net"),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("earlier answer")}}}}})
	called := heard.Next(t)
	if called.Text != "what now" || !called.Mentioned || called.Reply == nil || !called.Reply.Own || called.Reply.Text != "earlier answer" ||
		called.Reply.ID != "OLD|15550001111@s.whatsapp.net" {
		t.Errorf("a message that calls the account came as %+v with reply %+v", called, called.Reply)
	}

	d.arrived(&events.Message{Info: info(ada, ada, "M4", false), Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("look"), Mimetype: proto.String("image/jpeg"), FileLength: proto.Uint64(12)}}})
	picture := heard.Next(t)
	if picture.Text != "look" || len(picture.Files) != 1 || picture.Files[0].Kind != gateway.Image || picture.Files[0].Size != 12 {
		t.Fatalf("a picture came as %+v", picture)
	}
	id, _ := parseID(picture.Files[0].ID)
	d.mu.Lock()
	kept := d.messages[id]
	d.mu.Unlock()
	if kept == nil || kept.message.GetImageMessage().GetCaption() != "look" {
		t.Error("the message a picture came in is not kept for fetching it")
	}
	d.arrived(&events.Message{Info: info(ada, ada, "M5", false), Message: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT: proto.Bool(true), Seconds: proto.Uint32(4)}}})
	if voice := heard.Next(t); len(voice.Files) != 1 || voice.Files[0].Kind != gateway.Voice || voice.Files[0].Seconds != 4 {
		t.Errorf("a voice message came as %+v", voice.Files)
	}

	// A vote in a poll the device posted comes as the press of the choice, and a message the device sent itself never comes back
	d.mu.Lock()
	d.messages["ECHO"] = &held{posted: true}
	d.mu.Unlock()
	d.arrived(&events.Message{Info: info(ada, ada, "ECHO", false), Message: &waE2E.Message{Conversation: proto.String("my own")}})
	select {
	case message := <-heard.Messages:
		t.Errorf("a message the device sent came back as %+v", message)
	case <-time.After(100 * time.Millisecond):
	}
}

// A message its writer changed comes as it stands now under the id it had, and one taken back as one that is gone: by its writer,
// or in a group by someone who looks after it
func TestWhatsAppChangedAndRevoked(t *testing.T) {
	d, heard := linked(t, map[string]any{})
	ada, bob := types.NewJID("15552223333", types.DefaultUserServer), types.NewJID("15557654321", types.DefaultUserServer)
	group := types.NewJID("120363000000000000", types.GroupServer)
	d.arrived(&events.Message{Info: info(ada, ada, "E1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M1")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("hello, reworded")}}}})
	if changed := heard.Next(t); changed.ID != "M1|"+ada.String() || !changed.Edited || changed.Text != "hello, reworded" || changed.Chat.ID != ada.String() {
		t.Errorf("the changed message came as %+v", changed)
	}
	d.arrived(&events.Message{Info: info(ada, ada, "R1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M1")}}}})
	if gone := heard.Next(t); gone.ID != "M1|"+ada.String() || !gone.Withdrawn || gone.Chat.ID != ada.String() || gone.Text != "" {
		t.Errorf("the message taken back came as %+v", gone)
	}
	d.arrived(&events.Message{Info: info(group, ada, "R2", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M7"), Participant: proto.String(bob.String())}}}})
	if gone := heard.Next(t); gone.ID != "M7|"+bob.String() || !gone.Withdrawn || gone.Chat.ID != group.String() || gone.Chat.Kind != gateway.Group {
		t.Errorf("the message taken out of the group came as %+v", gone)
	}
	// Word of anything else about a message is no message
	d.arrived(&events.Message{Info: info(ada, ada, "P1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}}})
	select {
	case stray := <-heard.Messages:
		t.Errorf("word about a chat came as a message: %+v", stray)
	default:
	}
}

func TestWhatsAppSelfChat(t *testing.T) {
	d, heard := linked(t, map[string]any{whatsappconfig.Mode: whatsappconfig.ModeSelf})
	ada := types.NewJID("15552223333", types.DefaultUserServer)
	account := types.NewJID("15550001111", types.DefaultUserServer)
	// Only what the person writes to themselves is answered: not what others write, and not what the person writes to others
	d.arrived(&events.Message{Info: info(ada, ada, "M1", false), Message: &waE2E.Message{Conversation: proto.String("from someone else")}})
	d.arrived(&events.Message{Info: info(ada, account, "M2", true), Message: &waE2E.Message{Conversation: proto.String("to someone else")}})
	d.arrived(&events.Message{Info: info(account, account, "M3", true), Message: &waE2E.Message{Conversation: proto.String("note to self")}})
	if got := heard.Next(t); got.ID != "M3|15550001111@s.whatsapp.net" || got.Text != "note to self" || got.Chat.Kind != gateway.Direct {
		t.Errorf("the note to self came as %+v", got)
	}
	select {
	case message := <-heard.Messages:
		t.Errorf("a message outside the chat with oneself came as %+v", message)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWhatsAppTargets(t *testing.T) {
	d, _ := linked(t, map[string]any{})
	for id, want := range map[string]string{"15552223333@s.whatsapp.net": "15552223333@s.whatsapp.net", "+1 555 222 3333": "15552223333@s.whatsapp.net",
		"120363000000000000@g.us": "120363000000000000@g.us"} {
		if jid, err := target(gateway.Chat{ID: id}); err != nil || jid.String() != want {
			t.Errorf("target(%q) = %v, %v, want %s", id, jid, err, want)
		}
	}
	if _, err := target(gateway.Chat{ID: "nobody"}); err == nil {
		t.Error("a chat that is neither a number nor an id of WhatsApp's was taken")
	}
	if id, sender := parseID(messageID("ABC", types.JID{User: "15552223333", Server: types.DefaultUserServer, Device: 3})); id != "ABC" ||
		sender.String() != "15552223333@s.whatsapp.net" {
		t.Errorf("a message's id reads back as %s from %s", id, sender)
	}
	if context := d.quoting("ABC|15552223333@s.whatsapp.net", nil); context.GetStanzaID() != "ABC" || context.GetParticipant() != "15552223333@s.whatsapp.net" {
		t.Errorf("an answer quotes %v", context)
	}
	if d.quoting("", nil) != nil {
		t.Error("an answer to nothing quotes something")
	}
	// A device that is not connected sends nothing and says it is offline, so the host keeps the message for when it is
	if _, err := d.Send(context.Background(), gateway.Chat{ID: "15552223333@s.whatsapp.net"}, gateway.Outgoing{Text: "hi"}); !errors.Is(err, gateway.ErrOffline) {
		t.Errorf("sending while offline gave %v", err)
	}
	if got := d.Identity(); got.ID != "15550001111" || !got.Bot {
		t.Errorf("the device says it is %+v", got)
	}
}
