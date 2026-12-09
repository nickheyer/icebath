package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	photonconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// fake is a test program that replaces the program that talks to Photon. It answers each icebath call, keeps the calls, and streams the
// lines that the test queues
type fake struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []call
	lines  chan string
	// refuse maps each path that the program refuses to the answer body it sends
	refuse map[string]string
	// The token calls have to carry, any when empty, and the ones they carried
	token  string
	tokens []string
}

type call struct {
	path string
	body map[string]any
}

func (f *fake) made(path string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, one := range f.calls {
		if one.path == path {
			out = append(out, one.body)
		}
	}
	return out
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	carried := r.Header.Get(tokenHeader)
	if carried == "" || f.token != "" && carried != f.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	f.tokens = append(f.tokens, carried)
	f.mu.Unlock()
	if r.URL.Path == "/inbound" {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "\n")
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case line := <-f.lines:
				io.WriteString(w, line+"\n")
				w.(http.Flusher).Flush()
			}
		}
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.calls = append(f.calls, call{r.URL.Path, body})
	count := len(f.calls)
	refused := f.refuse[r.URL.Path]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case refused != "":
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, refused)
	case r.URL.Path == "/healthz":
		io.WriteString(w, `{"ok":true,"stream":{"ok":true,"state":"healthy"}}`)
	case r.URL.Path == "/react":
		io.WriteString(w, `{"ok":true,"reactionId":"r1"}`)
	default:
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "messageId": "out" + string(rune('0'+count%10))})
	}
}

// standIn replaces the program with the fake at every launch, and returns the fake and a channel with each launch's project and secret
func standIn(t *testing.T) (*fake, chan [2]string) {
	t.Helper()
	program := &fake{lines: make(chan string, 16), refuse: map[string]string{}, token: "TOKEN"}
	program.server = httptest.NewServer(program)
	t.Cleanup(program.server.Close)
	started := make(chan [2]string, 4)
	before := launch
	launch = func(b *bridge, _ context.Context) (*running, error) {
		started <- [2]string{b.project, b.secret}
		return &running{base: program.server.URL, token: "TOKEN", done: make(chan struct{})}, nil
	}
	t.Cleanup(func() { launch = before })
	return program, started
}

func line(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func told(id, space, kind, sender string, content map[string]any) map[string]any {
	return map[string]any{"messageId": id, "space": map[string]any{"id": space, "type": kind}, "sender": map[string]any{"id": sender}, "content": content,
		"timestamp": "2023-11-14T22:13:20.000Z"}
}

func TestPhoton(t *testing.T) {
	program, started := standIn(t)
	cfg := gatewaytest.Config(t, photonconfig.Register, map[string]any{photonconfig.ProjectID: "PROJECT", photonconfig.ProjectSecret: "SECRET"})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil) })
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bridge)
	if with := <-started; with != [2]string{"PROJECT", "SECRET"} {
		t.Errorf("the program was started for %v", with)
	}

	// A message with a file: the chat with one person is known by the phone number, and the file is kept with its bytes
	program.lines <- line(t, told("m1", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "group", "items": []any{
		map[string]any{"content": map[string]any{"type": "text", "text": "look at this \uFFFC"}},
		map[string]any{"content": map[string]any{"type": "attachment", "name": "../cat.png", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("png bytes"))}},
		map[string]any{"content": map[string]any{"type": "voice", "name": "memo.caf", "mimeType": "audio/x-caf", "size": 99999999}}}}))
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "+15551234567" || got.Chat.Kind != gateway.Direct || got.From.ID != "+15551234567" || !got.Mentioned ||
		got.Text != "look at this\n[Photon voice received: memo.caf (audio/x-caf)]" || got.Time.Unix() != 1700000000 {
		t.Errorf("the message came as %+v, text %q", got, got.Text)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].Name != "cat.png" {
		t.Fatalf("the message's files came as %+v", got.Files)
	}
	if data, _ := os.ReadFile(got.Files[0].Path); string(data) != "png bytes" || !strings.HasPrefix(got.Files[0].Path, link.Folder()) {
		t.Errorf("the file is kept at %s holding %q", got.Files[0].Path, data)
	}
	// The object replacement character that iMessage writes while a file is on its way is not a message, and neither is a read receipt or
	// the pictures that iMessage shows after a link
	program.lines <- line(t, told("m2", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "text", "text": "￼"}))
	program.lines <- line(t, told("m3", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "read", "targetMessageId": "x"}))
	program.lines <- line(t, told("m4", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "richlink", "url": "https://example.com/a",
		"title": "A page", "summary": "A page"}))
	if link := heard.Next(t); link.ID != "m4" || link.Text != "A page\nhttps://example.com/a" {
		t.Errorf("the link came as %+v", link)
	}
	program.lines <- line(t, told("m5", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "attachment",
		"name": "preview.pluginPayloadAttachment", "data": "eA=="}))

	// Text keeps its formatting unless it has a link, a bare link goes as the card iMessage shows, and choices go as a poll. A picked
	// poll option comes back as the choice it stands for
	ctx := context.Background()
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "**done**"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "**see** https://example.com/x for more"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "https://example.com/card"}); err != nil {
		t.Fatal(err)
	}
	sends := program.made("/send")
	if len(sends) != 2 || sends[0]["text"] != "**done**" || sends[0]["format"] != "markdown" || sends[0]["spaceId"] != "+15551234567" ||
		sends[1]["text"] != "see https://example.com/x for more" || sends[1]["format"] != "text" {
		t.Errorf("the texts went as %v", sends)
	}
	if cards := program.made("/send-richlink"); len(cards) != 1 || cards[0]["url"] != "https://example.com/card" {
		t.Errorf("the link went as %v", cards)
	}
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "Run it?", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"}, {Label: "No", Data: "ap:1:deny"}},
		{{Label: "Docs", URL: "https://example.com/docs"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if polls := program.made("/send-poll"); len(polls) != 1 || polls[0]["title"] != "Run it?\n\nDocs: https://example.com/docs" ||
		len(polls[0]["options"].([]any)) != 2 {
		t.Errorf("the choices went as %v", polls)
	}
	program.lines <- line(t, told("m6", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "poll_option", "title": "Yes", "selected": true}))
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" {
		t.Errorf("the choice picked came as %+v", press)
	}
	// An answer to something icebath wrote is known as being on its own, and the marks people set arrive as marks
	program.lines <- line(t, told("m7", "group-guid", "group", "+15557654321", map[string]any{"type": "reply", "targetMessageId": sent.ID(),
		"targetText": "Run it?", "content": map[string]any{"type": "text", "text": "what does it run"}}))
	if answer := heard.Next(t); answer.Chat.Kind != gateway.Group || !answer.Mentioned || answer.Reply == nil || !answer.Reply.Own || answer.Reply.Text != "Run it?" ||
		answer.Text != "what does it run" {
		t.Errorf("the answer came as %+v, %+v", answer, answer.Reply)
	}
	program.lines <- line(t, told("m8", "group-guid", "group", "+15557654321", map[string]any{"type": "reaction", "emoji": "❤️", "targetMessageId": "someone-elses"}))
	program.lines <- line(t, told("m9", "group-guid", "group", "+15557654321", map[string]any{"type": "reaction", "emoji": "👍", "targetMessageId": sent.ID()}))
	if mark := heard.Next(t); mark.Reaction == nil || mark.Reaction.Message != "someone-elses" || mark.Reaction.Emoji != "❤️" {
		t.Errorf("the mark came as %+v", mark)
	}
	if mark := heard.Next(t); mark.Reaction == nil || mark.Reaction.Message != sent.ID() || mark.Reaction.Emoji != "👍" || mark.Text != "" {
		t.Errorf("the mark came as %+v", mark)
	}

	// Files go by their paths with their kind and caption, and a voice note keeps the voice kind
	note := filepath.Join(t.TempDir(), "memo.m4a")
	os.WriteFile(note, []byte("audio"), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Voice, Path: note, Caption: "listen"}}}); err != nil {
		t.Fatal(err)
	}
	if files := program.made("/send-attachment"); len(files) != 1 || files[0]["path"] != note || files[0]["kind"] != "voice" || files[0]["caption"] != "listen" {
		t.Errorf("the voice message went as %v", files)
	}
	b.Typing(ctx, got.Chat)
	b.Typing(ctx, got.Chat)
	if typing := program.made("/typing"); len(typing) != 1 || typing[0]["state"] != "start" {
		t.Errorf("writing was shown as %v", typing)
	}
	// A chat without messages has no message to mark, and React and Unreact return an error instead of skipping the mark
	if err := b.React(ctx, gateway.Chat{ID: "a chat nobody wrote in"}, "", "👀"); err == nil {
		t.Error("a mark on no message was taken")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("a mark on no message gave %v", err)
	}
	if err := b.Unreact(ctx, gateway.Chat{ID: "a chat nobody wrote in"}, "", "👀"); err == nil {
		t.Error("a mark was said to be off no message")
	}
	if err := b.React(ctx, got.Chat, "", "👀"); err != nil {
		t.Fatal(err)
	}
	if err := b.Unreact(ctx, got.Chat, "", "👀"); err != nil {
		t.Fatal(err)
	}
	if marks, gone := program.made("/react"), program.made("/unreact"); len(marks) != 1 || marks[0]["messageId"] != "m6" || len(gone) != 1 || gone[0]["reactionId"] != "r1" {
		t.Errorf("the marks went as %v and %v", marks, gone)
	}
	// A send that Photon will never accept fails for good, and a send that may work later stays open for the host to try again
	program.mu.Lock()
	program.refuse["/send"] = `{"ok":false,"error":"internal sidecar error","error_class":"target_not_allowed","retryable":false}`
	program.mu.Unlock()
	if _, err := b.Send(ctx, gateway.Chat{ID: "+15550000000"}, gateway.Outgoing{Text: "hello stranger"}); err == nil {
		t.Error("a message Photon would not take was sent")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "text the line first") {
		t.Errorf("a message to someone new gave %v", err)
	}
	program.mu.Lock()
	program.refuse["/send"] = `{"ok":false,"error":"internal sidecar error","error_class":"upstream_transient","retryable":true}`
	program.mu.Unlock()
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "again"}); err == nil {
		t.Error("a message Photon could not take now was sent")
	} else if _, refused := err.(*gateway.Refusal); refused {
		t.Errorf("a failure that may pass was given up on: %v", err)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("a message nobody wrote came: %+v", stray)
	default:
	}
}

// TestPhotonRefusesRedirects checks the client for program calls with two loopback servers on two ports. Each call, each probe and each
// inbound stream read reaches the program address with the program token. A redirect from the program address, to the other port or
// back to the program address, comes back to the caller as the answer, and the redirect target never gets a request
func TestPhotonRefusesRedirects(t *testing.T) {
	standIn(t)
	cfg := gatewaytest.Config(t, photonconfig.Register, map[string]any{photonconfig.ProjectID: "PROJECT", photonconfig.ProjectSecret: "SECRET"})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := conn.(*bridge)
	var mu sync.Mutex
	var heard []string
	note := func(server string, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		heard = append(heard, server+" "+r.Method+" "+r.URL.Path+" "+r.Header.Get(tokenHeader))
	}
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		taken := heard
		heard = nil
		return taken
	}
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { note("away", r) }))
	t.Cleanup(away.Close)
	// The program address is /STATUS/TARGET on this server, and every call under it answers STATUS with a redirect to the other port or
	// to /again on this server
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		note("home", r)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) < 3 {
			return
		}
		status, err := strconv.Atoi(parts[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		to := "/again"
		if parts[1] == "away" {
			to = away.URL + "/stolen"
		}
		w.Header().Set("Location", to)
		w.WriteHeader(status)
	}))
	t.Cleanup(home.Close)
	ctx := context.Background()
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		for _, target := range []string{"away", "home"} {
			prefix := "/" + strconv.Itoa(status) + "/" + target
			token := "TOKEN-" + strconv.Itoa(status) + "-" + target
			// The program counts as ended, so the inbound stream reader makes one request and returns
			program := &running{base: home.URL + prefix, token: token, done: make(chan struct{})}
			close(program.done)
			err := b.call(ctx, program, "/send", map[string]any{"spaceId": "+15551234567", "text": "hello"}, nil)
			if failed, ok := errors.AsType[*refusal](err); !ok || failed.status != status {
				t.Errorf("%d to %s: the call ended with %v, want the redirect as the answer", status, target, err)
			}
			if got := b.probe(ctx, program); got != "unsure" {
				t.Errorf("%d to %s: the probe found Photon %s, want unsure", status, target, got)
			}
			b.read(ctx, program)
			want := []string{"home POST " + prefix + "/send " + token, "home POST " + prefix + "/probe " + token,
				"home GET " + prefix + "/inbound " + token}
			if got := take(); !slices.Equal(got, want) {
				t.Errorf("%d to %s: the servers got %q, want %q", status, target, got, want)
			}
		}
	}
}

func TestPhotonSignIn(t *testing.T) {
	_, started := standIn(t)
	var mu sync.Mutex
	polls, asked := 0, []string{}
	var lines, users []map[string]any
	photon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		authorized := r.Header.Get("Authorization") == "Bearer DASHBOARD"
		switch path := r.URL.Path; {
		case path == "/api/auth/device/code":
			io.WriteString(w, `{"device_code":"DEVICE","user_code":"ABCD-1234","verification_uri":"https://app.photon.codes/device","interval":1,"expires_in":60}`)
		case path == "/api/auth/device/token":
			if polls++; polls < 2 {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"authorization_pending"}`)
				return
			}
			// The token comes in a header, and the answer body carries another token that the dashboard refuses
			w.Header().Set("set-auth-token", "DASHBOARD")
			io.WriteString(w, `{"access_token":"NOT-THIS-ONE"}`)
		case !authorized && strings.HasPrefix(path, "/api/"):
			w.WriteHeader(http.StatusUnauthorized)
		case path == "/api/auth/get-session":
			io.WriteString(w, `{"user":{"id":"u1"}}`)
		case path == "/api/projects/" || path == "/api/projects" && r.Method == http.MethodGet:
			io.WriteString(w, `{"data":[{"id":"other","name":"Something else"}]}`)
		case path == "/api/projects":
			io.WriteString(w, `{"succeed":true,"data":{"id":"dash1","spectrumProjectId":"spec1","name":"Icebath Agent"}}`)
		case path == "/api/projects/dash1/regenerate-secret":
			io.WriteString(w, `{"projectSecret":"MADE-SECRET"}`)
		case path == "/api/projects/dash1/lines" && r.Method == http.MethodPost:
			lines = append(lines, map[string]any{"platform": "iMessage", "phoneNumber": "+15559990000"})
			io.WriteString(w, `{}`)
		case path == "/api/projects/dash1/lines":
			json.NewEncoder(w).Encode(lines)
		case path == "/projects/spec1/users/":
			if user, secret, ok := r.BasicAuth(); !ok || user != "spec1" || secret != "MADE-SECRET" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodPost {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				body["assignedPhoneNumber"], body["meta"] = "+15559990000", map[string]any{"opt_in": false}
				users = append(users, body)
				json.NewEncoder(w).Encode(map[string]any{"user": body})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"users": users})
		default:
			http.NotFound(w, r)
		}
	}))
	defer photon.Close()
	cfg := gatewaytest.Config(t, photonconfig.Register, map[string]any{photonconfig.DashboardHost: photon.URL, photonconfig.SpectrumHost: photon.URL,
		photonconfig.Phone: "+15551234567"})
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil) })
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if first := <-heard.Told; !strings.Contains(first, "https://app.photon.codes/device") || !strings.Contains(first, "ABCD-1234") {
		t.Errorf("the user saw %q", first)
	}
	select {
	case with := <-started:
		if with != [2]string{"spec1", "MADE-SECRET"} {
			t.Errorf("the program was started for %v", with)
		}
	case <-time.After(20 * time.Second):
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("the program was never started after the sign-in. Photon got the requests %q", asked)
	}
	var kept project
	raw, _ := os.ReadFile(filepath.Join(link.Folder(), "project.json"))
	if json.Unmarshal(raw, &kept) != nil || kept != (project{ID: "spec1", Secret: "MADE-SECRET", Dashboard: "dash1", Line: "+15559990000"}) {
		t.Errorf("the project is kept as %s", raw)
	}
	// The project gets the user's number, and icebath shows the user which line to text first
	for deadline := time.After(10 * time.Second); ; {
		select {
		case said := <-heard.Told:
			if said == "" {
				continue
			}
			if !strings.Contains(said, "text +15559990000 once from +15551234567") {
				t.Errorf("the user saw %q", said)
			}
		case <-deadline:
			t.Fatal("icebath never showed the user which line to text")
		}
		break
	}
	mu.Lock()
	defer mu.Unlock()
	if len(users) != 1 || users[0]["phoneNumber"] != "+15551234567" || users[0]["type"] != "shared" {
		t.Errorf("the number was named to the project as %v", users)
	}
}

func TestPhotonProgram(t *testing.T) {
	cfg := gatewaytest.Config(t, photonconfig.Register, nil)
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, nil) })
	link, _ := gatewaytest.Link(t, cfg, platform)
	b := &bridge{link: link}
	if err := b.unpack(); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(b.dir(), "package.json"))
	if err != nil || !strings.Contains(string(manifest), `"spectrum-ts"`) {
		t.Fatalf("the program's manifest is %q, %v", manifest, err)
	}
	for _, name := range []string{"index.mjs", "send-format.mjs", "stream-staleness.mjs", "patch-spectrum-mixed-attachments.mjs", "package-lock.json"} {
		if info, err := os.Stat(filepath.Join(b.dir(), name)); err != nil || info.Size() == 0 {
			t.Errorf("the program lacks %s: %v", name, err)
		}
	}
	// The packages installed beside the program stay when the program is written again
	installed := filepath.Join(b.dir(), "node_modules", "spectrum-ts", "marker")
	os.MkdirAll(filepath.Dir(installed), 0o700)
	os.WriteFile(installed, []byte("x"), 0o600)
	os.WriteFile(filepath.Join(b.dir(), "index.mjs"), []byte("changed"), 0o600)
	if err := b.unpack(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(installed); err != nil {
		t.Error("writing the program again took what was installed beside it")
	}
	if source, _ := os.ReadFile(filepath.Join(b.dir(), "index.mjs")); string(source) == "changed" {
		t.Error("a changed program file kept its old content")
	}
	if key := chatKey("any;-;+15551234567"); key != "+15551234567" || chatKey("group;+;abc") != "group;+;abc" {
		t.Errorf("a chat with one person is kept under %q", key)
	}
	if text, format := (&bridge{markdown: true}).worded("**hi** there"); text != "**hi** there" || format != "markdown" {
		t.Errorf("formatted text goes as %q in %s", text, format)
	}
	if text, format := (&bridge{}).worded("**hi** there"); text != "hi there" || format != "text" {
		t.Errorf("text without formatting goes as %q in %s", text, format)
	}
}

// TestPhotonStarts really starts the program, with a test script in place of Node. The script gets the project and its own token,
// reports the port it listens on, starts again after it exits with the code for a broken Photon connection, and ends with the
// connection
func TestPhotonStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for Node is a shell script")
	}
	program := &fake{lines: make(chan string, 16), refuse: map[string]string{}}
	program.server = httptest.NewServer(program)
	defer program.server.Close()
	port := strconv.Itoa(program.server.Listener.Addr().(*net.TCPAddr).Port)
	dir := t.TempDir()
	seen, script := filepath.Join(dir, "seen"), filepath.Join(dir, "node")
	// The first program exits with the code for a broken Photon connection. The next program stays until its input ends
	source := "#!/bin/sh\ncase \"$1\" in *index.mjs) ;; *) echo \"$1\" >> '" + seen + ".patched'; exit 0 ;; esac\n" +
		"echo \"$PHOTON_PROJECT_ID $PHOTON_PROJECT_SECRET $PHOTON_SIDECAR_TOKEN $PHOTON_SIDECAR_PORT $PHOTON_SIDECAR_WATCH_STDIN $PHOTON_READ_RECEIPTS\" >> '" + seen + "'\n" +
		"echo 'photon-sidecar: listening on 127.0.0.1:" + port + "' >&2\n" +
		"if [ \"$(wc -l < '" + seen + "')\" -eq 1 ]\nthen sleep 1\nexit 75\nfi\ncat > /dev/null\n"
	if err := os.WriteFile(script, []byte(source), 0o700); err != nil {
		t.Fatal(err)
	}
	var commands *terminal.Terminal
	cfg := gatewaytest.Config(t, func(cfg *config.Config) {
		photonconfig.Register(cfg)
		commands = terminal.New(cfg, hooks.New(cfg))
	}, map[string]any{photonconfig.ProjectID: "PROJECT", photonconfig.ProjectSecret: "SECRET", photonconfig.Node: script,
		photonconfig.ReadReceipts: false})
	t.Cleanup(func() { commands.Close() })
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil, commands) })
	link, heard := gatewaytest.Link(t, cfg, platform)
	// The packages the program needs sit beside it already, so the test fetches nothing
	if err := os.MkdirAll(filepath.Join(link.Folder(), "sidecar", "node_modules", "spectrum-ts"), 0o700); err != nil {
		t.Fatal(err)
	}
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	starts := func() []string {
		raw, _ := os.ReadFile(seen)
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	for deadline := time.Now().Add(20 * time.Second); len(starts()) < 2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			conn.Close()
			t.Fatalf("the program was not started again after it ended. Its starts were %q", starts())
		}
	}
	// The bridge reads each arriving message from the program that runs now
	program.lines <- line(t, told("m1", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "text", "text": "hello"}))
	if got := heard.Next(t); got.Text != "hello" {
		t.Errorf("the message came as %+v", got)
	}
	var sent error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, sent = conn.Send(context.Background(), gateway.Chat{ID: "+15551234567"}, gateway.Outgoing{Text: "hi"}); sent == nil {
			break
		}
	}
	if sent != nil {
		t.Errorf("nothing could be sent through the program that was started again: %v", sent)
	}
	conn.Close()
	select {
	case <-conn.(*bridge).done:
	default:
		t.Error("the program still ran after the connection was closed")
	}
	first, second := strings.Fields(starts()[0]), strings.Fields(starts()[1])
	if len(first) != 6 || first[0] != "PROJECT" || first[1] != "SECRET" || len(first[2]) < 32 || first[3] != "0" || first[4] != "1" || first[5] != "false" {
		t.Errorf("the program was started with %q", first)
	}
	if len(second) != 6 || second[2] == first[2] {
		t.Errorf("the restarted program got the token from the first start: %q", second)
	}
	program.mu.Lock()
	defer program.mu.Unlock()
	for _, carried := range program.tokens {
		if carried != first[2] && carried != second[2] {
			t.Errorf("a call came with the token %q, and icebath never gave a program that token", carried)
		}
	}
	if patched, _ := os.ReadFile(seen + ".patched"); !strings.Contains(string(patched), "patch-spectrum-mixed-attachments.mjs") {
		t.Errorf("Photon's library was not patched before the program started: %q", patched)
	}
	if len(program.calls) == 0 || program.calls[len(program.calls)-1].path != "/shutdown" {
		t.Errorf("icebath never asked the program to shut down. Its last calls were %+v", program.calls[max(0, len(program.calls)-3):])
	}
}
