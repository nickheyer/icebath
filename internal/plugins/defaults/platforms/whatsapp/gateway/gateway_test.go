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

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	whatsappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Verify WhatsApp device keys open cleanly when the directory name contains ?, #, or URL escapes.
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
		t.Fatalf("whatsapp.db at %s has %d whatsmeow_device tables (%v), want 1", path, tables, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite truncated directory path at #")
	}
}

// linked creates a paired test device backed by a temporary keystore without connecting to WhatsApp.
func linked(t *testing.T, values map[string]any) (*device, *gatewaytest.Heard) {
	t.Helper()
	values[whatsappconfig.PhoneNumber] = "+1 (555) 000-1111"
	cfg := gatewaytest.Config(t, whatsappconfig.Register, values)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	if !platform.Ready(cfg) {
		t.Fatal("profile with phone number is not ready")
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

	// Ignore messages sent from the account's other devices in bot mode.
	d.arrived(&events.Message{Info: info(ada, account, "MINE", true), Message: &waE2E.Message{Conversation: proto.String("from my phone")}})
	d.arrived(&events.Message{Info: info(ada, ada, "M1", false), Message: &waE2E.Message{Conversation: proto.String("hello")}})
	first := heard.Next(t)
	if first.ID != "M1|15552223333@s.whatsapp.net" || first.Chat.ID != "15552223333@s.whatsapp.net" || first.Chat.Kind != gateway.Direct ||
		first.Text != "hello" || !first.Mentioned || first.From.ID != "15552223333" || first.From.Name != "Ada" {
		t.Errorf("direct message = %+v", first)
	}
	known := false
	for _, alias := range first.From.Aliases {
		known = known || alias == "+15552223333"
	}
	if !known {
		t.Errorf("sender aliases = %v, want +15552223333 included", first.From.Aliases)
	}

	d.arrived(&events.Message{Info: info(group, ada, "M2", false), Message: &waE2E.Message{Conversation: proto.String("nobody called")}})
	if quiet := heard.Next(t); quiet.Chat.Kind != gateway.Group || quiet.Mentioned {
		t.Errorf("unmentioned group message = %+v", quiet)
	}
	d.arrived(&events.Message{Info: info(group, ada, "M3", false), Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("@15550001111 what now"), ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"15550001111@s.whatsapp.net"},
			StanzaID: proto.String("OLD"), Participant: proto.String("15550001111@s.whatsapp.net"),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("earlier answer")}}}}})
	called := heard.Next(t)
	if called.Text != "what now" || !called.Mentioned || called.Reply == nil || !called.Reply.Own || called.Reply.Text != "earlier answer" ||
		called.Reply.ID != "OLD|15550001111@s.whatsapp.net" {
		t.Errorf("mentioned group message = %+v, reply = %+v", called, called.Reply)
	}

	d.arrived(&events.Message{Info: info(ada, ada, "M4", false), Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("look"), Mimetype: proto.String("image/jpeg"), FileLength: proto.Uint64(12)}}})
	picture := heard.Next(t)
	if picture.Text != "look" || len(picture.Files) != 1 || picture.Files[0].Kind != gateway.Image || picture.Files[0].Size != 12 {
		t.Fatalf("image message = %+v", picture)
	}
	id, _ := parseID(picture.Files[0].ID)
	d.mu.Lock()
	kept := d.messages[id]
	d.mu.Unlock()
	if kept == nil || kept.message.GetImageMessage().GetCaption() != "look" {
		t.Error("image message was not cached for fetching")
	}
	d.arrived(&events.Message{Info: info(ada, ada, "M5", false), Message: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT: proto.Bool(true), Seconds: proto.Uint32(4)}}})
	if voice := heard.Next(t); len(voice.Files) != 1 || voice.Files[0].Kind != gateway.Voice || voice.Files[0].Seconds != 4 {
		t.Errorf("voice message files = %+v", voice.Files)
	}

	// Ignore echoed messages previously sent by this device.
	d.mu.Lock()
	d.messages["ECHO"] = &held{posted: true}
	d.mu.Unlock()
	d.arrived(&events.Message{Info: info(ada, ada, "ECHO", false), Message: &waE2E.Message{Conversation: proto.String("my own")}})
	select {
	case message := <-heard.Messages:
		t.Errorf("echoed message was not ignored: %+v", message)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWhatsAppChangedAndRevoked(t *testing.T) {
	d, heard := linked(t, map[string]any{})
	ada, bob := types.NewJID("15552223333", types.DefaultUserServer), types.NewJID("15557654321", types.DefaultUserServer)
	group := types.NewJID("120363000000000000", types.GroupServer)
	d.arrived(&events.Message{Info: info(ada, ada, "E1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M1")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("hello, reworded")}}}})
	if changed := heard.Next(t); changed.ID != "M1|"+ada.String() || !changed.Edited || changed.Text != "hello, reworded" || changed.Chat.ID != ada.String() {
		t.Errorf("edited message = %+v", changed)
	}
	d.arrived(&events.Message{Info: info(ada, ada, "R1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M1")}}}})
	if gone := heard.Next(t); gone.ID != "M1|"+ada.String() || !gone.Withdrawn || gone.Chat.ID != ada.String() || gone.Text != "" {
		t.Errorf("revoked message = %+v", gone)
	}
	d.arrived(&events.Message{Info: info(group, ada, "R2", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M7"), Participant: proto.String(bob.String())}}}})
	if gone := heard.Next(t); gone.ID != "M7|"+bob.String() || !gone.Withdrawn || gone.Chat.ID != group.String() || gone.Chat.Kind != gateway.Group {
		t.Errorf("group revoked message = %+v", gone)
	}
	// Ignore unrelated protocol messages such as ephemeral settings.
	d.arrived(&events.Message{Info: info(ada, ada, "P1", false), Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}}})
	select {
	case stray := <-heard.Messages:
		t.Errorf("unexpected protocol message delivered: %+v", stray)
	default:
	}
}

func TestWhatsAppSelfChat(t *testing.T) {
	d, heard := linked(t, map[string]any{whatsappconfig.Mode: whatsappconfig.ModeSelf})
	ada := types.NewJID("15552223333", types.DefaultUserServer)
	account := types.NewJID("15550001111", types.DefaultUserServer)
	// Self-chat mode accepts only messages sent to the account's own self-chat.
	d.arrived(&events.Message{Info: info(ada, ada, "M1", false), Message: &waE2E.Message{Conversation: proto.String("from someone else")}})
	d.arrived(&events.Message{Info: info(ada, account, "M2", true), Message: &waE2E.Message{Conversation: proto.String("to someone else")}})
	d.arrived(&events.Message{Info: info(account, account, "M3", true), Message: &waE2E.Message{Conversation: proto.String("note to self")}})
	if got := heard.Next(t); got.ID != "M3|15550001111@s.whatsapp.net" || got.Text != "note to self" || got.Chat.Kind != gateway.Direct {
		t.Errorf("self-chat message = %+v", got)
	}
	select {
	case message := <-heard.Messages:
		t.Errorf("unexpected non-self-chat message: %+v", message)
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
		t.Error("target accepted invalid chat ID")
	}
	if id, sender := parseID(messageID("ABC", types.JID{User: "15552223333", Server: types.DefaultUserServer, Device: 3})); id != "ABC" ||
		sender.String() != "15552223333@s.whatsapp.net" {
		t.Errorf("parseID returned %s from %s", id, sender)
	}
	if context := d.quoting("ABC|15552223333@s.whatsapp.net", nil); context.GetStanzaID() != "ABC" || context.GetParticipant() != "15552223333@s.whatsapp.net" {
		t.Errorf("quoting context = %v", context)
	}
	if d.quoting("", nil) != nil {
		t.Error("quoting empty reply ID returned non-nil context")
	}
	// Sending while offline returns ErrOffline so the host queues the message.
	if _, err := d.Send(context.Background(), gateway.Chat{ID: "15552223333@s.whatsapp.net"}, gateway.Outgoing{Text: "hi"}); !errors.Is(err, gateway.ErrOffline) {
		t.Errorf("offline Send err = %v, want ErrOffline", err)
	}
	if got := d.Identity(); got.ID != "15550001111" || !got.Bot {
		t.Errorf("Identity() = %+v", got)
	}
}

// Verify Web version parsing and config guard validation.
func TestWebVersionTakesThreeNumbers(t *testing.T) {
	for _, text := range []string{"", "  \t"} {
		if build, pinned, err := whatsappconfig.Version(text); err != nil || pinned || build != [3]uint32{} {
			t.Errorf("Version(%q) = %v, %t, %v; want unpinned", text, build, pinned, err)
		}
	}
	for text, want := range map[string][3]uint32{
		"2.3000.1023456789":   {2, 3000, 1023456789},
		" 2.3000.1023456789 ": {2, 3000, 1023456789},
		"2.3000.4294967295":   {2, 3000, math.MaxUint32},
		"02.3000.07":          {2, 3000, 7},
	} {
		if build, pinned, err := whatsappconfig.Version(text); err != nil || !pinned || build != want {
			t.Errorf("Version(%q) = %v, %t, %v; want %v", text, build, pinned, err, want)
		}
	}
	// Reject wrong segment counts, non-digits, overflows, empty parts, signs, internal spaces, and non-ASCII digits (Arabic-Indic 2.3000.123).
	arabic := string([]rune{0x0662, '.', 0x0663, 0x0660, 0x0660, 0x0660, '.', 0x0661, 0x0662, 0x0663})
	for _, text := range []string{"2.3000", "2.3000.1.4", "2.3000.x", "latest", "2.3000.4294967296", "2.3000.99999999999999999999",
		"2..1", ".3000.1", "2.3000.", "+2.3000.1", "2.3000.-1", "2.3000.1 2", arabic} {
		want := "Web version must be three dot-separated numbers such as 2.3000.1023456789, not " + strings.TrimSpace(text) +
			". Clear it to use the current build."
		if build, pinned, err := whatsappconfig.Version(text); err == nil || err.Error() != want || pinned || build != [3]uint32{} {
			t.Errorf("Version(%q) = %v, %t, %v; want %q", text, build, pinned, err, want)
		}
	}

	// Reject invalid builds on config write and expand variable references.
	cfg := gatewaytest.Config(t, whatsappconfig.Register, map[string]any{})
	if err := cfg.Change(whatsappconfig.WebVersion, "2.3000"); err == nil || !strings.Contains(err.Error(), "not 2.3000") {
		t.Errorf("Change with two segments gave %v, want error", err)
	}
	if got := cfg.GetString(whatsappconfig.WebVersion); got != "" {
		t.Errorf("rejected build was persisted as %q", got)
	}
	if err := cfg.Change(whatsappconfig.WebVersion, "2.3000.1023456789"); err != nil {
		t.Fatalf("Change with valid build failed: %v", err)
	}
	if got := cfg.GetString(whatsappconfig.WebVersion); got != "2.3000.1023456789" {
		t.Errorf("WebVersion = %q, want 2.3000.1023456789", got)
	}
	if err := cfg.Change(whatsappconfig.WebVersion, ""); err != nil {
		t.Errorf("clearing WebVersion failed: %v", err)
	}
	if build, pinned, err := whatsappconfig.Version(cfg.GetString(whatsappconfig.WebVersion)); err != nil || pinned {
		t.Errorf("cleared WebVersion = %v, %t, %v", build, pinned, err)
	}
	reference := "${ICEBATH_TEST_WHATSAPP_BUILD}"
	if err := cfg.Change(whatsappconfig.WebVersion, reference); err != nil {
		t.Errorf("unset env reference failed: %v", err)
	}
	t.Setenv("ICEBATH_TEST_WHATSAPP_BUILD", "latest")
	if err := cfg.Change(whatsappconfig.WebVersion, reference); err == nil || !strings.Contains(err.Error(), "not latest") {
		t.Errorf("invalid env reference gave %v, want error", err)
	}
	t.Setenv("ICEBATH_TEST_WHATSAPP_BUILD", "2.3000.5")
	if err := cfg.Change(whatsappconfig.WebVersion, reference); err != nil {
		t.Errorf("valid env reference failed: %v", err)
	}
	build, pinned, err := whatsappconfig.Version(cfg.GetString(whatsappconfig.WebVersion))
	if err != nil || !pinned || build != [3]uint32{2, 3000, 5} {
		t.Errorf("expanded env reference = %v, %t, %v", build, pinned, err)
	}
}

// Verify per-device pinned build payloads and build hash without mutating global whatsmeow state.
func TestAPinnedDevicePresentsItsBuild(t *testing.T) {
	library := store.GetWAVersion()
	d, _ := linked(t, map[string]any{whatsappconfig.WebVersion: " 2.3000.1023456789 "})
	build, pinned, err := whatsappconfig.Version(d.link.Config.GetString(whatsappconfig.WebVersion))
	if err != nil || !pinned {
		t.Fatalf("Version = %v, %t, %v", build, pinned, err)
	}
	d.present(store.WAVersionContainer(build), pinned)
	other, _ := linked(t, map[string]any{})
	other.present(store.WAVersionContainer{2, 3000, 5}, false)

	signing := d.client.GetClientPayload()
	if app := signing.GetUserAgent().GetAppVersion(); app.GetPrimary() != 2 || app.GetSecondary() != 3000 ||
		app.GetTertiary() != 1023456789 {
		t.Errorf("app version = %d.%d.%d, want pinned build", app.GetPrimary(), app.GetSecondary(),
			app.GetTertiary())
	}
	if signing.GetDevicePairingData() != nil || signing.GetUsername() != 15550001111 {
		t.Errorf("linked payload username = %d, pairing = %v", signing.GetUsername(), signing.GetDevicePairingData())
	}
	if app := other.client.GetClientPayload().GetUserAgent().GetAppVersion(); app.GetPrimary() != 2 || app.GetSecondary() != 3000 ||
		app.GetTertiary() != 5 {
		t.Errorf("other device app version = %d.%d.%d, want 2.3000.5", app.GetPrimary(), app.GetSecondary(),
			app.GetTertiary())
	}

	// Unlinked devices include the build hash in pairing data.
	d.client.Store.ID = nil
	registering := d.client.GetClientPayload()
	hash := md5.Sum([]byte("2.3000.1023456789"))
	if got := registering.GetDevicePairingData().GetBuildHash(); !bytes.Equal(got, hash[:]) {
		t.Errorf("build hash = %x, want %x", got, hash)
	}
	if app := registering.GetUserAgent().GetAppVersion(); app.GetPrimary() != 2 || app.GetSecondary() != 3000 ||
		app.GetTertiary() != 1023456789 {
		t.Errorf("registering app version = %d.%d.%d, want pinned build", app.GetPrimary(), app.GetSecondary(),
			app.GetTertiary())
	}
	if kept := store.BaseClientPayload.GetUserAgent().GetAppVersion(); store.GetWAVersion() != library ||
		kept.GetPrimary() != library[0] || kept.GetSecondary() != library[1] || kept.GetTertiary() != library[2] {
		t.Errorf("global whatsmeow version mutated to %v", store.GetWAVersion())
	}
}

// Verify outdated client errors and unlinked disconnect handling.
func TestARefusedBuildSaysWhatToChange(t *testing.T) {
	pinned, _ := linked(t, map[string]any{})
	pinned.present(store.WAVersionContainer{2, 3000, 7}, true)
	pinned.event(&events.ClientOutdated{})
	if err := <-pinned.ready; err == nil ||
		err.Error() != "WhatsApp rejected the pinned build 2.3000.7 in Web version. Clear it or set a newer one." {
		t.Errorf("pinned ClientOutdated err = %v", err)
	}
	looked, _ := linked(t, map[string]any{})
	looked.present(store.WAVersionContainer{2, 3000, 8}, false)
	looked.event(&events.ClientOutdated{})
	want := "WhatsApp rejected the build 2.3000.8. The next connection will fetch the latest build. If this persists, update icebath " +
		"or set a newer build in Web version."
	if err := <-looked.ready; err == nil || err.Error() != want {
		t.Errorf("unpinned ClientOutdated err = %v, want %q", err, want)
	}

	linking, _ := linked(t, map[string]any{})
	linking.client.Store.ID = nil
	linking.present(store.WAVersionContainer{2, 3000, 9}, true)
	linking.event(&events.ClientOutdated{})
	err := linking.pair(t.Context())
	if err == nil || err.Error() != "WhatsApp rejected the pinned build 2.3000.9 in Web version. Clear it or set a newer one." {
		t.Errorf("pairing ClientOutdated err = %v", err)
	}

	// Disconnect before pairing code is shown lets whatsmeow reconnect; disconnect after reports code expiration.
	waiting, heard := linked(t, map[string]any{})
	waiting.client.Store.ID = nil
	waiting.event(&events.Disconnected{})
	select {
	case err := <-waiting.ready:
		t.Errorf("unexpected ready error before pairing started: %v", err)
	default:
	}
	waiting.up.Store(true)
	waiting.event(&events.Disconnected{})
	if err := <-heard.Lost; err == nil || !strings.HasPrefix(err.Error(), "The WhatsApp linking code expired before it was entered.") {
		t.Errorf("expired pairing err = %v", err)
	}
}

// Verify builds.learn retains the highest discovered version and falls back to whatsmeow's default.
func TestTheNewestBuildFoundIsKept(t *testing.T) {
	var looked builds
	if got := looked.learn(nil); got != store.GetWAVersion() {
		t.Errorf("initial learn(nil) = %v, want %v", got, store.GetWAVersion())
	}
	found := store.WAVersionContainer{2, 3000, 20}
	if got := looked.learn(&found); got != found {
		t.Errorf("learn(%v) = %v", found, got)
	}
	if got := looked.learn(nil); got != found {
		t.Errorf("learn(nil) after discovery = %v, want %v", got, found)
	}
	older := store.WAVersionContainer{2, 3000, 10}
	if got := looked.learn(&older); got != found {
		t.Errorf("learn(%v) = %v, want %v", older, got, found)
	}
	newer := store.WAVersionContainer{2, 3001, 1}
	if got := looked.learn(&newer); got != newer {
		t.Errorf("learn(%v) = %v", newer, got)
	}
}

func TestWhatsAppReadyWaitsForConnectedAfterPairSuccess(t *testing.T) {
	d, heard := linked(t, map[string]any{})
	d.client.Store.ID = nil
	d.up.Store(true)

	// Connected before PairSuccess does not mark an unlinked device ready.
	d.event(&events.Connected{})
	select {
	case <-d.Ready():
		t.Fatal("Ready closed before PairSuccess")
	default:
	}

	d.event(&events.PairSuccess{ID: types.NewJID("15550001111", types.DefaultUserServer)})
	select {
	case <-d.Ready():
		t.Fatal("Ready closed on PairSuccess before Connected")
	default:
	}
	if told := <-heard.Told; told != "" {
		t.Errorf("Tell after PairSuccess = %q, want empty", told)
	}

	d.event(&events.Connected{})
	select {
	case <-d.Ready():
	default:
		t.Fatal("Ready did not close on Connected after PairSuccess")
	}

	// Failure events report Link.Lost before closing Ready.
	failing, failHeard := linked(t, map[string]any{})
	failing.client.Store.ID = nil
	failing.up.Store(true)
	failing.event(&events.PairError{Error: errors.New("disk full")})
	select {
	case <-failing.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("Ready did not close after PairError")
	}
	select {
	case err := <-failHeard.Lost:
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Errorf("PairError Lost = %v", err)
		}
	default:
		t.Fatal("Ready closed before Link.Lost ran on PairError")
	}
}

// TestNumbersBansAndQuotes verifies written @phone mentions, temporary ban reasons, and quoted media descriptions.
func TestNumbersBansAndQuotes(t *testing.T) {
	d, _ := linked(t, map[string]any{})
	text := "ping @15552223333, mail a@15550000000.com or @12345"
	if got, called := d.written(text, nil); got != text || len(called) != 1 || called[0] != "15552223333@s.whatsapp.net" {
		t.Errorf("written(%q) = %q, %q, want the text unchanged and one mention of 15552223333", text, got, called)
	}
	if err := banned(&events.TemporaryBan{Code: events.TempBanBlockedByUsers}); err == nil ||
		err.Error() != "WhatsApp temporarily banned the account because too many users blocked it." {
		t.Errorf("banned(blocked by users) = %v", err)
	}
	if err := banned(&events.TemporaryBan{Code: events.TempBanReason(999)}); err == nil || !strings.Contains(err.Error(), "temporary ban code 999") {
		t.Errorf("banned(999) = %v", err)
	}
	for want, m := range map[string]*waE2E.Message{
		"sent an image":         {ImageMessage: &waE2E.ImageMessage{}},
		"sent a sticker":        {StickerMessage: &waE2E.StickerMessage{}},
		"sent a voice message":  {AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true)}},
		"sent a GIF":            {VideoMessage: &waE2E.VideoMessage{GifPlayback: proto.Bool(true)}},
		"sent the document a.b": {DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("a.b")}},
	} {
		if got := quotedText(m); got != want {
			t.Errorf("quotedText = %q, want %q", got, want)
		}
	}
}
