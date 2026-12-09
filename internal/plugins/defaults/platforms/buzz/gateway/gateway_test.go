package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	buzzconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

const (
	botKey = "0000000000000000000000000000000000000000000000000000000000000003"
	botPub = "f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9"
	ada    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bob    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestBuzzKeys(t *testing.T) {
	// The signatures the standard itself works out
	for _, vector := range [][5]string{
		{"0000000000000000000000000000000000000000000000000000000000000003", "F9308A019258C31049344F85F89D5229B531C845836F99B08601F113BCE036F9",
			"0000000000000000000000000000000000000000000000000000000000000000", "0000000000000000000000000000000000000000000000000000000000000000",
			"E907831F80848D1069A5371B402410364BDF1C5F8307B0084C55F1CE2DCA821525F66A4A85EA8B71E482A74F382D2CE5EBEEE8FDB2172F477DF4900D310536C0"},
		{"B7E151628AED2A6ABF7158809CF4F3C762E7160F38B4DA56A784D9045190CFEF", "DFF1D77F2A671C5F36183726DB2341BE58FEAE1DA2DECED843240F7B502BA659",
			"0000000000000000000000000000000000000000000000000000000000000001", "243F6A8885A308D313198A2E03707344A4093822299F31D0082EFA98EC4E6C89",
			"6896BD60EEAE296DB48A229FF71DFE071BDE413E6D43F917DC8DCF8C78DE33418906D11AC976ABCCB20B091292BFF4EA897EFCB639EA871CFA95F6DE339E4B0A"},
	} {
		public, err := publicKey(vector[0])
		if err != nil || !strings.EqualFold(public, vector[1]) {
			t.Errorf("the public key for %s is %s, %v", vector[0], public, err)
		}
		aux, _ := hex.DecodeString(vector[2])
		message, _ := hex.DecodeString(vector[3])
		signature, err := sign(message, vector[0], aux)
		if err != nil || !strings.EqualFold(hex.EncodeToString(signature), vector[4]) {
			t.Errorf("the signature of %s is %x, %v", vector[0], signature, err)
		}
	}
	// A key written as an nsec is the key it holds, in either case and never in both
	want := "67dea2ed018072d675f5415ecfaed7d2597555e202d85b3d65ea4e58d2d92ffa"
	for _, written := range []string{"nsec1vl029mgpspedva04g90vltkh6fvh240zqtv9k0t9af8935ke9laqsnlfe5", "  NSEC1VL029MGPSPEDVA04G90VLTKH6FVH240ZQTV9K0T9AF8935KE9LAQSNLFE5 ",
		want, "67de a2ed018072d675f5415ecfaed7d2597555e202d85b3d65ea4e58d2d92ffa"} {
		key, err := secret(written)
		if err != nil || hex.EncodeToString(wide(key)) != want {
			t.Errorf("the key %q reads as %v, %v", written, key, err)
		}
	}
	for _, wrong := range []string{"nsec1VL029mgpspedva04g90vltkh6fvh240zqtv9k0t9af8935ke9laqsnlfe5", "nsec1vl029mgpspedva04g90vltkh6fvh240zqtv9k0t9af8935ke9laqsnlfe6",
		"npub1vl029mgpspedva04g90vltkh6fvh240zqtv9k0t9af8935ke9laqsnlfe5", "abcd", strings.Repeat("0", 64)} {
		if _, err := secret(wrong); err == nil {
			t.Errorf("%q was taken for a private key", wrong)
		}
	}
	if written := npub(botPub); person(written) != botPub || person(strings.ToUpper(botPub)) != botPub || person("nobody") != "" {
		t.Errorf("the public key is written %q and read back as %q", written, person(written))
	}
	// The answer to a relay's challenge names the relay and the challenge, and its id is the hash of what it says
	event, err := answerChallenge(botKey, "CHALLENGE", "wss://relay.example.com", `["auth","owner","x","y"]`, time.Unix(1700000000, 0), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	id := sha256.Sum256([]byte(`[0,"` + botPub + `",1700000000,22242,[["relay","wss://relay.example.com"],["challenge","CHALLENGE"],["auth","owner","x","y"]],""]`))
	if event.ID != hex.EncodeToString(id[:]) || event.Pubkey != botPub || event.Kind != 22242 || len(event.Sig) != 128 {
		t.Errorf("the answer to the challenge reads %+v", event)
	}
	if _, err := answerChallenge(botKey, "C", "wss://r", `["auth","only three"]`, time.Now(), nil); err == nil {
		t.Error("an owner's leave of the wrong shape was taken")
	}
}

// A buzz program of the test's own: it answers each command the way the program does, and keeps what it was run with
type fake struct {
	mu     sync.Mutex
	ran    []string
	inputs []string
	queued map[string][]map[string]any
	// Names after an at sign the program refuses once, as the community knows nobody of that name
	unknown string
}

func (f *fake) run(_ *account, _ context.Context, args []string, input *string) (ran, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	f.ran = append(f.ran, line)
	if input != nil {
		f.inputs = append(f.inputs, *input)
	}
	list := func(rows ...map[string]any) (ran, error) {
		data, _ := json.Marshal(rows)
		return ran{out: string(data)}, nil
	}
	switch {
	case line == "users get":
		return list(map[string]any{"pubkey": botPub, "display_name": "Ice"})
	case line == "users get --pubkey "+ada:
		return list(map[string]any{"pubkey": ada, "display_name": "Ada"})
	case line == "users get --pubkey "+bob:
		return list(map[string]any{"pubkey": bob, "display_name": "Bob Stone"})
	case line == "channels list":
		return list(map[string]any{"channel_id": "c1", "name": "general", "description": "Everything"}, map[string]any{"channel_id": "d1", "name": "DM", "description": ""})
	case line == "dms list":
		return list(map[string]any{"dm_id": "d1"})
	case line == "channels members --channel c1":
		return list(map[string]any{"pubkey": ada}, map[string]any{"pubkey": bob})
	case line == "channels get --channel c1":
		return ran{out: `{"channel_id":"c1","name":"general"}`}, nil
	case strings.HasPrefix(line, "messages get --channel "):
		channel := args[3]
		events := f.queued[channel]
		delete(f.queued, channel)
		return list(events...)
	case strings.HasPrefix(line, "messages send "):
		if f.unknown != "" && input != nil && strings.Contains(*input, "@"+f.unknown) {
			return ran{code: 1, err: `{"error":"invalid","message":"mention '@` + f.unknown + `' does not match a current channel member"}`}, nil
		}
		return ran{out: `{"accepted":true,"event_id":"sent` + string(rune('0'+len(f.inputs))) + `"}`}, nil
	case strings.HasPrefix(line, "media get -o "):
		return ran{}, os.WriteFile(args[3], []byte("relay bytes"), 0o600)
	case strings.HasPrefix(line, "reactions remove"):
		return ran{code: 1, err: "no such command"}, nil
	}
	return ran{out: "{}"}, nil
}

func (f *fake) queue(channel string, events ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued[channel] = append(f.queued[channel], events...)
}

func (f *fake) lines(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, line := range f.ran {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

func event(id, from, content string, at int64, tags ...[]any) map[string]any {
	rows := make([]any, len(tags))
	for i, tag := range tags {
		rows[i] = tag
	}
	return map[string]any{"id": id, "pubkey": from, "kind": chatKind, "content": content, "created_at": at, "tags": rows}
}

// An account connected through the fake program, with what the test hears of it
func connected(t *testing.T, program *fake, values map[string]any) (*account, *gatewaytest.Heard) {
	t.Helper()
	before, ran := locate, invoke
	locate, invoke = func(*account, string) string { return "buzz" }, program.run
	t.Cleanup(func() { locate, invoke = before, ran })
	cfg := gatewaytest.Config(t, buzzconfig.Register, values)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn.(*account), heard
}

func TestBuzz(t *testing.T) {
	files := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "attached bytes") }))
	defer files.Close()
	program := &fake{queued: map[string][]map[string]any{"c1": {event("old1", botPub, "what the account said before", 100)}}}
	a, heard := connected(t, program, map[string]any{buzzconfig.RelayURL: "https://relay.example.com", buzzconfig.PrivateKey: botKey,
		buzzconfig.Transport: buzzconfig.TransportPoll, buzzconfig.PollInterval: time.Second, buzzconfig.AttachmentHosts: []string{files.URL},
		buzzconfig.ReactionOnly: []string{npub(bob)}})
	if who := a.Identity(); who.ID != botPub || who.Name != "Ice" || who.Aliases[0] != npub(botPub) {
		t.Errorf("the account says it is %+v", who)
	}
	chats, _ := a.Chats(context.Background())
	if len(chats) != 2 || chats[0].ID != "c1" || chats[0].Kind != gateway.Group || chats[0].Title != "general" || chats[1].ID != "d1" || chats[1].Kind != gateway.Direct {
		t.Errorf("the account hears in %+v", chats)
	}
	// What was written before the account connected counts as heard. A message that answers the account's own and carries files is
	// handed on with them, the name that calls the account gone from its words
	digest := sha256.Sum256([]byte("attached bytes"))
	relayFile := "https://relay.example.com/media/" + strings.Repeat("c", 64) + ".png"
	program.queue("c1", event("old1", botPub, "what the account said before", 100),
		event("m1", ada, "@Ice look at ![the chart]("+relayFile+") and this", 200, []any{"e", "old1", "", "reply"}, []any{"p", botPub},
			[]any{"imeta", "url " + files.URL + "/notes.txt", "x " + hex.EncodeToString(digest[:]), "size 14", "filename ../notes.txt", "m text/plain"},
			[]any{"imeta", "url http://elsewhere.example.com/x", "x " + hex.EncodeToString(digest[:]), "size 14"}),
		event("m2", ada, "nothing for the account", 201),
		event("m3", bob, "@Ice are you there", 202, []any{"p", botPub}))
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "c1" || got.Chat.Kind != gateway.Group || got.Chat.Thread != "old1" || got.From.ID != ada || got.From.Name != "Ada" ||
		!got.Mentioned || got.Text != "look at the chart and this\n[1 Buzz attachment(s) rejected as malformed or over limits.]" || got.Time.Unix() != 200 {
		t.Errorf("the message came as %+v, text %q", got, got.Text)
	}
	if got.Reply == nil || got.Reply.ID != "old1" || !got.Reply.Own || got.Reply.Text != "what the account said before" {
		t.Errorf("what the message answers came as %+v", got.Reply)
	}
	if len(got.Files) != 2 || got.Files[0].Name != "notes.txt" || got.Files[0].Size != 14 || got.Files[1].Kind != gateway.Image {
		t.Fatalf("the message's files came as %+v", got.Files)
	}
	// The link's own client does not trust the test's server, so the file of another host is read through the account alone when it
	// is the relay's. The relay's file is fetched by the program and checked against what the message said
	a.mu.Lock()
	relayDigest := sha256.Sum256([]byte("relay bytes"))
	a.digests[relayFile] = hex.EncodeToString(relayDigest[:])
	a.mu.Unlock()
	body, err := a.Fetch(context.Background(), got.Files[1])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "relay bytes" {
		t.Errorf("the relay's file came as %q", data)
	}
	body.Close()
	a.mu.Lock()
	a.digests[relayFile] = strings.Repeat("0", 64)
	a.mu.Unlock()
	if _, err := a.Fetch(context.Background(), got.Files[1]); err == nil {
		t.Error("a file that is not the one the message named was taken")
	}
	// A message that names nobody is still handed on, for the host to keep. Someone who gets a mark and no answer gets the mark
	if unaddressed := heard.Next(t); unaddressed.ID != "m2" || unaddressed.Mentioned {
		t.Errorf("the message that names nobody came as %+v", unaddressed)
	}
	for deadline := time.Now().Add(5 * time.Second); len(program.lines("reactions add --event m3")) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("someone who gets a mark and no answer got none")
		}
	}
	// A chat the relay lists like a channel is the chat with one person it is once a message there is written to the account
	program.queue("d1", event("dm1", ada, "just between us", 300, []any{"p", botPub}))
	if direct := heard.Next(t); direct.ID != "dm1" || direct.Chat.Kind != gateway.Direct || direct.Chat.Title != "Ada" || !direct.Mentioned || direct.Chat.Thread != "" {
		t.Errorf("the direct message came as %+v", direct)
	}

	// An answer goes into the thread of the message answered and calls the people it names, by one name each
	ctx := context.Background()
	sent, err := a.Send(ctx, got.Chat, gateway.Outgoing{Text: "thanks @Ada and @bob stone, not @Adam", Reply: "m1"})
	if err != nil || sent.ID() == "" {
		t.Fatalf("Send = %+v, %v", sent, err)
	}
	sends := program.lines("messages send ")
	if len(sends) != 1 || sends[0] != "messages send --channel c1 --content - --reply-to old1 --mention "+bob+" --mention "+ada {
		t.Errorf("the answer went as %q", sends)
	}
	// A name the community knows nobody of goes as plain words
	program.mu.Lock()
	program.unknown = "channel"
	program.mu.Unlock()
	if _, err := a.Send(ctx, gateway.Chat{ID: "c1"}, gateway.Outgoing{Text: "hello @channel"}); err != nil {
		t.Fatal(err)
	}
	program.mu.Lock()
	last := program.inputs[len(program.inputs)-1]
	program.unknown = ""
	program.mu.Unlock()
	if last != "hello @"+unbound+"channel" {
		t.Errorf("a name nobody has went as %q", last)
	}
	note := filepath.Join(t.TempDir(), "note.txt")
	os.WriteFile(note, []byte("seeds"), 0o600)
	if _, err := a.Send(ctx, gateway.Chat{ID: "d1"}, gateway.Outgoing{Files: []gateway.File{{Path: note, Caption: "the note"}}}); err != nil {
		t.Fatal(err)
	}
	if sends = program.lines("messages send --channel d1"); len(sends) != 1 || sends[0] != "messages send --channel d1 --file "+note+" --content -" {
		t.Errorf("the file went as %q", sends)
	}
	if err := a.Edit(ctx, got.Chat, "sent1", gateway.Outgoing{Text: "thanks, all"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete(ctx, got.Chat, "sent1"); err != nil {
		t.Fatal(err)
	}
	if err := a.React(ctx, got.Chat, "m1", "👍"); err != nil {
		t.Fatal(err)
	}
	// A program that can't take a mark off says so, so nothing is told a mark is gone that still stands
	if err := a.Unreact(ctx, got.Chat, "m1", "👍"); err == nil {
		t.Error("a mark the program can't take off is said to be off")
	}
	for _, want := range []string{"messages edit --event sent1 --content=thanks, all", "messages delete --event sent1", "reactions add --event m1 --emoji 👍"} {
		if len(program.lines(want)) != 1 {
			t.Errorf("the program was never run with %q", want)
		}
	}
	if chat, err := a.Describe(ctx, "c1"); err != nil || chat.Title != "general" {
		t.Errorf("Describe = %+v, %v", chat, err)
	}
	// Where each channel was left off is kept, and the next round asks from there
	a.keep()
	var kept marks
	raw, _ := os.ReadFile(a.cursors())
	if json.Unmarshal(raw, &kept) != nil || kept.Channels["c1"].Last != 202 || !kept.Channels["d1"].Direct || kept.Channels["d1"].Last != 300 {
		t.Errorf("where the channels were left off is kept as %s", raw)
	}
	for deadline := time.Now().Add(5 * time.Second); len(program.lines("messages get --channel c1 --limit 50 --since 202")) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the relay was never asked from where the channel was left off: %q", program.lines("messages get --channel c1"))
		}
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("a message nobody wrote came: %+v", stray)
	default:
	}
}

func TestBuzzSocket(t *testing.T) {
	upgrader := websocket.Upgrader{}
	asked := make(chan []any, 8)
	push := make(chan []any, 8)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.WriteJSON([]any{"AUTH", "CHALLENGE"})
		var signIn []json.RawMessage
		if conn.ReadJSON(&signIn) != nil || len(signIn) != 2 {
			return
		}
		var event authEvent
		json.Unmarshal(signIn[1], &event)
		conn.WriteJSON([]any{"OK", event.ID, event.Pubkey == botPub && event.Kind == 22242 && event.Tags[1][1] == "CHALLENGE", ""})
		go func() {
			for frame := range push {
				conn.WriteJSON(frame)
			}
		}()
		for {
			var frame []any
			if conn.ReadJSON(&frame) != nil {
				return
			}
			asked <- frame
		}
	}))
	defer relay.Close()
	program := &fake{queued: map[string][]map[string]any{}}
	_, heard := connected(t, program, map[string]any{buzzconfig.RelayURL: relay.URL, buzzconfig.PrivateKey: botKey,
		buzzconfig.Transport: buzzconfig.TransportSocket, buzzconfig.PollInterval: time.Second})
	names := map[string]string{}
	for range 3 {
		select {
		case frame := <-asked:
			filter := frame[2].(map[string]any)
			if tagged, ok := filter["#h"].([]any); ok {
				names[tagged[0].(string)] = frame[1].(string)
			} else if filter["#p"].([]any)[0] != botPub {
				t.Errorf("the account asked for word of channels as %v", frame)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the account asked the relay for %v", names)
		}
	}
	if names["c1"] == "" || names["d1"] == "" {
		t.Fatalf("the account asked for its channels as %v", names)
	}
	push <- []any{"EVENT", names["c1"], event("w1", ada, "hello over the socket, "+npub(botPub), 500)}
	if got := heard.Next(t); got.ID != "w1" || !got.Mentioned || got.Chat.ID != "c1" {
		t.Errorf("the message came as %+v", got)
	}
	// A channel the relay will not tell of is heard in no more, and nothing asked by asking the program reaches the host
	push <- []any{"CLOSED", names["d1"], "restricted: not a channel member"}
	push <- []any{"EVENT", names["c1"], event("w2", ada, "still here", 501)}
	if got := heard.Next(t); got.ID != "w2" {
		t.Errorf("the message after a closed channel came as %+v", got)
	}
	if polled := program.lines("messages get --channel c1 --limit 50 --since"); len(polled) != 0 {
		t.Errorf("the relay was asked by the program while the connection stood: %q", polled)
	}
	close(push)
}

// The buzz program is run with the relay and the key of the account although no command of the profile gets a variable of Buzz's own,
// and with the owner's approval only where the account has one
func TestBuzzProgramGetsWhatCommandsGoWithout(t *testing.T) {
	t.Setenv("BUZZ_RELAY_URL", "wss://relay.example")
	t.Setenv("BUZZ_PRIVATE_KEY", botKey)
	t.Setenv("BUZZ_AUTH_TAG", "an approval of the environment")
	var commands *terminal.Terminal
	cfg := gatewaytest.Config(t, func(cfg *config.Config) {
		buzzconfig.Register(cfg)
		commands = terminal.New(cfg, hooks.New(cfg))
	}, nil)
	t.Cleanup(func() { commands.Close() })
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, commands) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	bare := commands.ChildEnv(cfg, nil)
	for _, name := range []string{"BUZZ_RELAY_URL", "BUZZ_PRIVATE_KEY", "BUZZ_AUTH_TAG"} {
		if value, ok := bare[name]; ok {
			t.Errorf("a command of the profile has %s=%q", name, value)
		}
	}
	a := &account{link: link, terminal: commands, relay: "wss://relay.example", key: botKey}
	env := a.environ()
	if env["BUZZ_RELAY_URL"] != "wss://relay.example" || env["BUZZ_PRIVATE_KEY"] != botKey {
		t.Errorf("the buzz program has the relay %q and the key %q", env["BUZZ_RELAY_URL"], env["BUZZ_PRIVATE_KEY"])
	}
	if value, ok := env["BUZZ_AUTH_TAG"]; ok {
		t.Errorf("the buzz program of an account without an approval has BUZZ_AUTH_TAG=%q", value)
	}
	a.approval = `["auth","owner","conditions","signature"]`
	if got := a.environ()["BUZZ_AUTH_TAG"]; got != a.approval {
		t.Errorf("the buzz program has the approval %q, want %q", got, a.approval)
	}
}
