package gateway

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	whatsappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The keys of a device whose folder has a name holding ?, # or an escape are kept in whatsapp.db in that folder, with the tables of
// WhatsApp's library made there, and SQLite makes no file cut short at the first of those characters
func TestTheKeysAreKeptInAFolderOfAnyName(t *testing.T) {
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	folder := filepath.Join(parent, name)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	db, _, err := keyStore(t.Context(), folder, waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	path := filepath.Join(folder, "whatsapp.db")
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	own, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	var tables int
	err = own.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'whatsmeow_device'`).Scan(&tables)
	if err != nil || tables != 1 {
		t.Fatalf("the keys at %s hold %d tables of devices, %v; want the one WhatsApp's library makes", path, tables, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}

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
	db, container, err := keyStore(context.Background(), t.TempDir(), waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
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
	// Only what the user writes to themselves is answered: not what others write, and not what the user writes to others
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

// Web version pins a build of three numbers of ASCII digits separated by dots, each at most the largest number one part of WhatsApp's
// sign-in carries. Empty text pins none, and any other text is refused with what to do, on write too
func TestWebVersionTakesThreeNumbers(t *testing.T) {
	for _, text := range []string{"", "  \t"} {
		if build, pinned, err := whatsappconfig.Version(text); err != nil || pinned || build != [3]uint32{} {
			t.Errorf("Version(%q) = %v, %t, %v; want no pin", text, build, pinned, err)
		}
	}
	for text, want := range map[string][3]uint32{
		"2.3000.1023456789":   {2, 3000, 1023456789},
		" 2.3000.1023456789 ": {2, 3000, 1023456789},
		"2.3000.4294967295":   {2, 3000, math.MaxUint32},
		"02.3000.07":          {2, 3000, 7},
	} {
		if build, pinned, err := whatsappconfig.Version(text); err != nil || !pinned || build != want {
			t.Errorf("Version(%q) = %v, %t, %v; want the build %v", text, build, pinned, err, want)
		}
	}
	// Two parts, four, a letter, a word, a part above what one part carries, empty parts, signs, a space inside, and digits that are not
	// ASCII: 2.3000.123 in Arabic-Indic digits
	arabic := string([]rune{0x0662, '.', 0x0663, 0x0660, 0x0660, 0x0660, '.', 0x0661, 0x0662, 0x0663})
	for _, text := range []string{"2.3000", "2.3000.1.4", "2.3000.x", "latest", "2.3000.4294967296", "2.3000.99999999999999999999",
		"2..1", ".3000.1", "2.3000.", "+2.3000.1", "2.3000.-1", "2.3000.1 2", arabic} {
		want := "Web version takes three numbers separated by dots, such as 2.3000.1023456789, and " + strings.TrimSpace(text) +
			" is not that. Clear it to use the current build."
		if build, pinned, err := whatsappconfig.Version(text); err == nil || err.Error() != want || pinned || build != [3]uint32{} {
			t.Errorf("Version(%q) = %v, %t, %v; want the refusal %q", text, build, pinned, err, want)
		}
	}

	// A write of text that is no build is refused and keeps nothing, while a build and empty text are kept. A reference to a variable is
	// judged by what the variable gives, and one to a variable that is not set reads as no pin
	cfg := gatewaytest.Config(t, whatsappconfig.Register, map[string]any{})
	if err := cfg.Change(whatsappconfig.WebVersion, "2.3000"); err == nil || !strings.Contains(err.Error(), "and 2.3000 is not that") {
		t.Errorf("writing two numbers gave %v, want the refusal", err)
	}
	if got := cfg.GetString(whatsappconfig.WebVersion); got != "" {
		t.Errorf("the refused build was kept as %q", got)
	}
	if err := cfg.Change(whatsappconfig.WebVersion, "2.3000.1023456789"); err != nil {
		t.Fatalf("writing a build gave %v", err)
	}
	if got := cfg.GetString(whatsappconfig.WebVersion); got != "2.3000.1023456789" {
		t.Errorf("the build reads back as %q", got)
	}
	if err := cfg.Change(whatsappconfig.WebVersion, ""); err != nil {
		t.Errorf("clearing the build gave %v", err)
	}
	if build, pinned, err := whatsappconfig.Version(cfg.GetString(whatsappconfig.WebVersion)); err != nil || pinned {
		t.Errorf("the cleared build reads as %v, %t, %v", build, pinned, err)
	}
	reference := "${ICEBATH_TEST_WHATSAPP_BUILD}"
	if err := cfg.Change(whatsappconfig.WebVersion, reference); err != nil {
		t.Errorf("a reference to a variable that is not set gave %v", err)
	}
	t.Setenv("ICEBATH_TEST_WHATSAPP_BUILD", "latest")
	if err := cfg.Change(whatsappconfig.WebVersion, reference); err == nil || !strings.Contains(err.Error(), "and latest is not that") {
		t.Errorf("a reference to a variable that gives no build gave %v, want the refusal", err)
	}
	t.Setenv("ICEBATH_TEST_WHATSAPP_BUILD", "2.3000.5")
	if err := cfg.Change(whatsappconfig.WebVersion, reference); err != nil {
		t.Errorf("a reference to a variable that gives a build gave %v", err)
	}
	build, pinned, err := whatsappconfig.Version(cfg.GetString(whatsappconfig.WebVersion))
	if err != nil || !pinned || build != [3]uint32{2, 3000, 5} {
		t.Errorf("the build the variable gives reads as %v, %t, %v", build, pinned, err)
	}
}

// A device whose profile pins a build presents it as the version of its app and, while it registers as a new device, as the hash of the
// build WhatsApp checks. The build is the device's own: another device presents the build it was given, and the build WhatsApp's library
// keeps for the whole process stays as it was
func TestAPinnedDevicePresentsItsBuild(t *testing.T) {
	library := store.GetWAVersion()
	d, _ := linked(t, map[string]any{whatsappconfig.WebVersion: " 2.3000.1023456789 "})
	build, pinned, err := whatsappconfig.Version(d.link.Config.GetString(whatsappconfig.WebVersion))
	if err != nil || !pinned {
		t.Fatalf("the pin reads as %v, %t, %v", build, pinned, err)
	}
	d.present(store.WAVersionContainer(build), pinned)
	other, _ := linked(t, map[string]any{})
	other.present(store.WAVersionContainer{2, 3000, 5}, false)

	signing := d.client.GetClientPayload()
	if app := signing.GetUserAgent().GetAppVersion(); app.GetPrimary() != 2 || app.GetSecondary() != 3000 ||
		app.GetTertiary() != 1023456789 {
		t.Errorf("the linked device says it is the app %d.%d.%d, want the pinned build", app.GetPrimary(), app.GetSecondary(),
			app.GetTertiary())
	}
	if signing.GetDevicePairingData() != nil || signing.GetUsername() != 15550001111 {
		t.Errorf("the linked device signs in as %d with registration data %v", signing.GetUsername(), signing.GetDevicePairingData())
	}
	if app := other.client.GetClientPayload().GetUserAgent().GetAppVersion(); app.GetPrimary() != 2 || app.GetSecondary() != 3000 ||
		app.GetTertiary() != 5 {
		t.Errorf("another device says it is the app %d.%d.%d, want the build it was given", app.GetPrimary(), app.GetSecondary(),
			app.GetTertiary())
	}

	// While it registers as a new device, the build goes with the hash WhatsApp checks of it
	d.client.Store.ID = nil
	registering := d.client.GetClientPayload()
	hash := md5.Sum([]byte("2.3000.1023456789"))
	if got := registering.GetDevicePairingData().GetBuildHash(); !bytes.Equal(got, hash[:]) {
		t.Errorf("the registering device sends the build hash %x, want %x", got, hash)
	}
	if app := registering.GetUserAgent().GetAppVersion(); app.GetPrimary() != 2 || app.GetSecondary() != 3000 ||
		app.GetTertiary() != 1023456789 {
		t.Errorf("the registering device says it is the app %d.%d.%d, want the pinned build", app.GetPrimary(), app.GetSecondary(),
			app.GetTertiary())
	}
	if kept := store.BaseClientPayload.GetUserAgent().GetAppVersion(); store.GetWAVersion() != library ||
		kept.GetPrimary() != library[0] || kept.GetSecondary() != library[1] || kept.GetTertiary() != library[2] {
		t.Errorf("the build WhatsApp's library keeps for the process became %v", store.GetWAVersion())
	}
}

// WhatsApp's refusal of the build a device presents says what to change: the build pinned in Web version, or else the build looked up,
// which is looked up again with the next try. A device waiting for WhatsApp to offer it a way to link hears of the refusal at once
func TestARefusedBuildSaysWhatToChange(t *testing.T) {
	pinned, _ := linked(t, map[string]any{})
	pinned.present(store.WAVersionContainer{2, 3000, 7}, true)
	pinned.event(&events.ClientOutdated{})
	if err := <-pinned.ready; err == nil ||
		err.Error() != "WhatsApp no longer takes the build 2.3000.7 set in Web version. Clear it or set a newer one." {
		t.Errorf("a refused pin says %v", err)
	}
	looked, _ := linked(t, map[string]any{})
	looked.present(store.WAVersionContainer{2, 3000, 8}, false)
	looked.event(&events.ClientOutdated{})
	want := "WhatsApp no longer takes the build 2.3000.8. The newest build is looked up again with the next try. If WhatsApp keeps " +
		"refusing it, update icebath or set a newer build in Web version."
	if err := <-looked.ready; err == nil || err.Error() != want {
		t.Errorf("a refused build that was looked up says %v, want %q", err, want)
	}

	linking, _ := linked(t, map[string]any{})
	linking.client.Store.ID = nil
	linking.present(store.WAVersionContainer{2, 3000, 9}, true)
	linking.event(&events.ClientOutdated{})
	err := linking.pair(t.Context())
	if err == nil || err.Error() != "WhatsApp no longer takes the build 2.3000.9 set in Web version. Clear it or set a newer one." {
		t.Errorf("a device waiting to be linked heard of the refused pin as %v", err)
	}

	// A device not linked yet that loses the connection before WhatsApp offered it a way to link connects again on its own, so it gives
	// nothing up. One that told its code was waiting for the code, which the host hears of
	waiting, heard := linked(t, map[string]any{})
	waiting.client.Store.ID = nil
	waiting.event(&events.Disconnected{})
	select {
	case err := <-waiting.ready:
		t.Errorf("a device not offered a way to link yet gave up on a lost connection: %v", err)
	default:
	}
	waiting.up.Store(true)
	waiting.event(&events.Disconnected{})
	if err := <-heard.Lost; err == nil || !strings.HasPrefix(err.Error(), "The code that links WhatsApp was not typed in time.") {
		t.Errorf("a device that told its code heard of the lost connection as %v", err)
	}
}

// A device whose profile pins no build presents the newest build a lookup found. A later lookup that finds an older build or none keeps
// it, and before any lookup found one the device presents the build WhatsApp's library knows
func TestTheNewestBuildFoundIsKept(t *testing.T) {
	var looked builds
	if got := looked.learn(nil); got != store.GetWAVersion() {
		t.Errorf("with no build found the device presents %v, want the library's %v", got, store.GetWAVersion())
	}
	found := store.WAVersionContainer{2, 3000, 20}
	if got := looked.learn(&found); got != found {
		t.Errorf("a build found gives %v, want %v", got, found)
	}
	if got := looked.learn(nil); got != found {
		t.Errorf("a failed lookup gives %v, want the build found before, %v", got, found)
	}
	older := store.WAVersionContainer{2, 3000, 10}
	if got := looked.learn(&older); got != found {
		t.Errorf("an older build found gives %v, want the newer one found before, %v", got, found)
	}
	newer := store.WAVersionContainer{2, 3001, 1}
	if got := looked.learn(&newer); got != newer {
		t.Errorf("a newer build found gives %v, want %v", got, newer)
	}
}
