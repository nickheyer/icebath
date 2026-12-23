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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	photonconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// fake is a test double for the Photon sidecar HTTP API and event stream.
type fake struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []call
	lines  chan string
	// refuse maps endpoint paths to error JSON payloads.
	refuse map[string]string
	// Expected sidecar auth token (any non-empty if unset) and observed request tokens.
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

// standIn stubs sidecar launches with a fake server and reports launched project credentials.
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
		t.Errorf("launched with project credentials %v", with)
	}

	// Inbound message with attachment: direct chat uses phone number and saves attachment bytes.
	program.lines <- line(t, told("m1", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "group", "items": []any{
		map[string]any{"content": map[string]any{"type": "text", "text": "look at this \uFFFC"}},
		map[string]any{"content": map[string]any{"type": "attachment", "name": "../cat.png", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("png bytes"))}},
		map[string]any{"content": map[string]any{"type": "voice", "name": "memo.caf", "mimeType": "audio/x-caf", "size": 99999999}}}}))
	got := heard.Next(t)
	if got.ID != "m1" || got.Chat.ID != "+15551234567" || got.Chat.Kind != gateway.Direct || got.From.ID != "+15551234567" || !got.Mentioned ||
		got.Text != "look at this\n[Photon voice received: memo.caf (audio/x-caf)]" || got.Time.Unix() != 1700000000 {
		t.Errorf("unexpected inbound message %+v, text %q", got, got.Text)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].Name != "cat.png" {
		t.Fatalf("unexpected inbound files: %+v", got.Files)
	}
	if data, _ := os.ReadFile(got.Files[0].Path); string(data) != "png bytes" || !strings.HasPrefix(got.Files[0].Path, link.Folder()) {
		t.Errorf("unexpected saved file path %s or contents %q", got.Files[0].Path, data)
	}
	// Ignore standalone object-replacement placeholders, read receipts, and link preview attachments.
	program.lines <- line(t, told("m2", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "text", "text": "￼"}))
	program.lines <- line(t, told("m3", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "read", "targetMessageId": "x"}))
	program.lines <- line(t, told("m4", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "richlink", "url": "https://example.com/a",
		"title": "A page", "summary": "A page"}))
	if link := heard.Next(t); link.ID != "m4" || link.Text != "A page\nhttps://example.com/a" {
		t.Errorf("unexpected rich link message: %+v", link)
	}
	program.lines <- line(t, told("m5", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "attachment",
		"name": "preview.pluginPayloadAttachment", "data": "eA=="}))

	// Send formatted text, link-stripped text, rich link cards, and polls; poll selections map back to button data.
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
		t.Errorf("unexpected /send payloads: %v", sends)
	}
	if cards := program.made("/send-richlink"); len(cards) != 1 || cards[0]["url"] != "https://example.com/card" {
		t.Errorf("unexpected /send-richlink payloads: %v", cards)
	}
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "Run it?", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"}, {Label: "No", Data: "ap:1:deny"}},
		{{Label: "Docs", URL: "https://example.com/docs"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if polls := program.made("/send-poll"); len(polls) != 1 || polls[0]["title"] != "Run it?\n\nDocs: https://example.com/docs" ||
		len(polls[0]["options"].([]any)) != 2 {
		t.Errorf("unexpected /send-poll payloads: %v", polls)
	}
	program.lines <- line(t, told("m6", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "poll_option", "title": "Yes", "selected": true}))
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" {
		t.Errorf("unexpected poll selection press: %+v", press)
	}
	// Replies to outbound messages are marked Own; inbound reactions forward as Reaction events.
	program.lines <- line(t, told("m7", "group-guid", "group", "+15557654321", map[string]any{"type": "reply", "targetMessageId": sent.ID(),
		"targetText": "Run it?", "content": map[string]any{"type": "text", "text": "what does it run"}}))
	if answer := heard.Next(t); answer.Chat.Kind != gateway.Group || !answer.Mentioned || answer.Reply == nil || !answer.Reply.Own || answer.Reply.Text != "Run it?" ||
		answer.Text != "what does it run" {
		t.Errorf("unexpected reply message %+v, reply %+v", answer, answer.Reply)
	}
	program.lines <- line(t, told("m8", "group-guid", "group", "+15557654321", map[string]any{"type": "reaction", "emoji": "❤️", "targetMessageId": "someone-elses"}))
	program.lines <- line(t, told("m9", "group-guid", "group", "+15557654321", map[string]any{"type": "reaction", "emoji": "👍", "targetMessageId": sent.ID()}))
	if mark := heard.Next(t); mark.Reaction == nil || mark.Reaction.Message != "someone-elses" || mark.Reaction.Emoji != "❤️" {
		t.Errorf("unexpected reaction event: %+v", mark)
	}
	if mark := heard.Next(t); mark.Reaction == nil || mark.Reaction.Message != sent.ID() || mark.Reaction.Emoji != "👍" || mark.Text != "" {
		t.Errorf("unexpected reaction event: %+v", mark)
	}

	// Outbound attachments include path, kind, and caption.
	note := filepath.Join(t.TempDir(), "memo.m4a")
	os.WriteFile(note, []byte("audio"), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Voice, Path: note, Caption: "listen"}}}); err != nil {
		t.Fatal(err)
	}
	if files := program.made("/send-attachment"); len(files) != 1 || files[0]["path"] != note || files[0]["kind"] != "voice" || files[0]["caption"] != "listen" {
		t.Errorf("unexpected /send-attachment payloads: %v", files)
	}
	b.Typing(ctx, got.Chat)
	b.Typing(ctx, got.Chat)
	if typing := program.made("/typing"); len(typing) != 1 || typing[0]["state"] != "start" {
		t.Errorf("unexpected /typing payloads: %v", typing)
	}
	// React and Unreact refuse chats without a prior message ID.
	if err := b.React(ctx, gateway.Chat{ID: "a chat nobody wrote in"}, "", "👀"); err == nil {
		t.Error("expected React to fail when no message ID exists")
	} else if _, refused := err.(*gateway.Refusal); !refused {
		t.Errorf("expected Refusal from React, got %v", err)
	}
	if err := b.Unreact(ctx, gateway.Chat{ID: "a chat nobody wrote in"}, "", "👀"); err == nil {
		t.Error("expected Unreact to fail when no message ID exists")
	}
	if err := b.React(ctx, got.Chat, "", "👀"); err != nil {
		t.Fatal(err)
	}
	if err := b.Unreact(ctx, got.Chat, "", "👀"); err != nil {
		t.Fatal(err)
	}
	if marks, gone := program.made("/react"), program.made("/unreact"); len(marks) != 1 || marks[0]["messageId"] != "m6" || len(gone) != 1 || gone[0]["reactionId"] != "r1" {
		t.Errorf("unexpected reaction calls: react=%v unreact=%v", marks, gone)
	}
	// Permanent sidecar errors return Refusal; transient errors remain retryable.
	program.mu.Lock()
	program.refuse["/send"] = `{"ok":false,"error":"internal sidecar error","error_class":"target_not_allowed","retryable":false}`
	program.mu.Unlock()
	if _, err := b.Send(ctx, gateway.Chat{ID: "+15550000000"}, gateway.Outgoing{Text: "hello stranger"}); err == nil {
		t.Error("expected Refusal for target_not_allowed")
	} else if _, refused := err.(*gateway.Refusal); !refused || !strings.Contains(err.Error(), "text the line first") {
		t.Errorf("expected target_not_allowed Refusal, got %v", err)
	}
	program.mu.Lock()
	program.refuse["/send"] = `{"ok":false,"error":"internal sidecar error","error_class":"upstream_transient","retryable":true}`
	program.mu.Unlock()
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "again"}); err == nil {
		t.Error("expected error for upstream_transient")
	} else if _, refused := err.(*gateway.Refusal); refused {
		t.Errorf("expected retryable error, got Refusal: %v", err)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("unexpected message received: %+v", stray)
	default:
	}
}

// TestPhotonRefusesRedirects verifies sidecar requests reject HTTP redirects and retain the sidecar token.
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
	// Serve /STATUS/TARGET and reply with redirects to away or /again.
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
			// Mark the fake sidecar closed so read issues one /inbound request and exits.
			program := &running{base: home.URL + prefix, token: token, done: make(chan struct{})}
			close(program.done)
			err := b.call(ctx, program, "/send", map[string]any{"spaceId": "+15551234567", "text": "hello"}, nil)
			if failed, ok := errors.AsType[*refusal](err); !ok || failed.status != status {
				t.Errorf("%d to %s: call error = %v, want *refusal with status", status, target, err)
			}
			if got := b.probe(ctx, program); got != "unsure" {
				t.Errorf("%d to %s: probe = %q, want unsure", status, target, got)
			}
			b.read(ctx, program)
			want := []string{"home POST " + prefix + "/send " + token, "home POST " + prefix + "/probe " + token,
				"home GET " + prefix + "/inbound " + token}
			if got := take(); !slices.Equal(got, want) {
				t.Errorf("%d to %s: requests = %q, want %q", status, target, got, want)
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
			// Return the valid token in set-auth-token; body access_token is rejected by the dashboard.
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
		t.Errorf("unexpected user prompt: %q", first)
	}
	select {
	case with := <-started:
		if with != [2]string{"spec1", "MADE-SECRET"} {
			t.Errorf("launched with project credentials %v", with)
		}
	case <-time.After(20 * time.Second):
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("sidecar was not launched after sign-in; requests=%q", asked)
	}
	var kept project
	raw, _ := os.ReadFile(filepath.Join(link.Folder(), "project.json"))
	if json.Unmarshal(raw, &kept) != nil || kept != (project{ID: "spec1", Secret: "MADE-SECRET", Dashboard: "dash1", Line: "+15559990000"}) {
		t.Errorf("unexpected saved project.json: %s", raw)
	}
	// User phone is enrolled and prompt tells user which line to text.
	for deadline := time.After(10 * time.Second); ; {
		select {
		case said := <-heard.Told:
			if said == "" {
				continue
			}
			if !strings.Contains(said, "text +15559990000 once from +15551234567") {
				t.Errorf("unexpected user prompt: %q", said)
			}
		case <-deadline:
			t.Fatal("timed out waiting for line opt-in prompt")
		}
		break
	}
	mu.Lock()
	defer mu.Unlock()
	if len(users) != 1 || users[0]["phoneNumber"] != "+15551234567" || users[0]["type"] != "shared" {
		t.Errorf("unexpected enrolled user payload: %v", users)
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
		t.Fatalf("unexpected sidecar package.json %q, %v", manifest, err)
	}
	for _, name := range []string{"index.mjs", "send-format.mjs", "stream-staleness.mjs", "patch-spectrum-mixed-attachments.mjs", "package-lock.json"} {
		if info, err := os.Stat(filepath.Join(b.dir(), name)); err != nil || info.Size() == 0 {
			t.Errorf("missing extracted sidecar file %s: %v", name, err)
		}
	}
	// Re-unpacking overwrites changed sidecar files without removing node_modules.
	installed := filepath.Join(b.dir(), "node_modules", "spectrum-ts", "marker")
	os.MkdirAll(filepath.Dir(installed), 0o700)
	os.WriteFile(installed, []byte("x"), 0o600)
	os.WriteFile(filepath.Join(b.dir(), "index.mjs"), []byte("changed"), 0o600)
	if err := b.unpack(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(installed); err != nil {
		t.Error("re-unpacking removed installed node_modules")
	}
	if source, _ := os.ReadFile(filepath.Join(b.dir(), "index.mjs")); string(source) == "changed" {
		t.Error("changed sidecar file was not restored by unpack")
	}
	if key := chatKey("any;-;+15551234567"); key != "+15551234567" || chatKey("group;+;abc") != "group;+;abc" {
		t.Errorf("unexpected direct chat key %q", key)
	}
	if text, format := (&bridge{markdown: true}).worded("**hi** there"); text != "**hi** there" || format != "markdown" {
		t.Errorf("worded(markdown=true) = (%q, %q)", text, format)
	}
	if text, format := (&bridge{}).worded("**hi** there"); text != "hi there" || format != "text" {
		t.Errorf("worded(markdown=false) = (%q, %q)", text, format)
	}
}

// TestPhotonStarts launches a mock Node script, verifies env/token passing, restart on exit 75, and shutdown.
func TestPhotonStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock Node script requires POSIX shell")
	}
	program := &fake{lines: make(chan string, 16), refuse: map[string]string{}}
	program.server = httptest.NewServer(program)
	defer program.server.Close()
	port := strconv.Itoa(program.server.Listener.Addr().(*net.TCPAddr).Port)
	dir := t.TempDir()
	seen, script := filepath.Join(dir, "seen"), filepath.Join(dir, "node")
	// First run exits with degradedExit (75); second run stays alive until stdin closes.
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
	// Pre-create spectrum-ts directory so npm install is skipped.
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
			t.Fatalf("sidecar did not restart after exit 75; starts=%q", starts())
		}
	}
	// Verify inbound and outbound traffic through the restarted sidecar.
	program.lines <- line(t, told("m1", "any;-;+15551234567", "dm", "+15551234567", map[string]any{"type": "text", "text": "hello"}))
	if got := heard.Next(t); got.Text != "hello" {
		t.Errorf("unexpected inbound message: %+v", got)
	}
	var sent error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, sent = conn.Send(context.Background(), gateway.Chat{ID: "+15551234567"}, gateway.Outgoing{Text: "hi"}); sent == nil {
			break
		}
	}
	if sent != nil {
		t.Errorf("Send failed after sidecar restart: %v", sent)
	}
	conn.Close()
	select {
	case <-conn.(*bridge).done:
	default:
		t.Error("sidecar did not stop after Close")
	}
	first, second := strings.Fields(starts()[0]), strings.Fields(starts()[1])
	if len(first) != 6 || first[0] != "PROJECT" || first[1] != "SECRET" || len(first[2]) < 32 || first[3] != "0" || first[4] != "1" || first[5] != "false" {
		t.Errorf("unexpected first launch env: %q", first)
	}
	if len(second) != 6 || second[2] == first[2] {
		t.Errorf("restarted sidecar reused first launch token: %q", second)
	}
	program.mu.Lock()
	defer program.mu.Unlock()
	for _, carried := range program.tokens {
		if carried != first[2] && carried != second[2] {
			t.Errorf("unexpected sidecar token %q", carried)
		}
	}
	if patched, _ := os.ReadFile(seen + ".patched"); !strings.Contains(string(patched), "patch-spectrum-mixed-attachments.mjs") {
		t.Errorf("patch script was not executed: %q", patched)
	}
	if len(program.calls) == 0 || program.calls[len(program.calls)-1].path != "/shutdown" {
		t.Errorf("missing /shutdown call on Close; last calls=%+v", program.calls[max(0, len(program.calls)-3):])
	}
}

// TestPhotonRefusalsAndPatterns verifies which sidecar errors are permanent, and the chat ID, link and phone number patterns.
func TestPhotonRefusalsAndPatterns(t *testing.T) {
	for _, c := range []struct {
		failed        *refusal
		refused, gone bool
	}{
		{&refusal{said: "x", class: "auth_or_config"}, true, false},
		{&refusal{said: "x", class: "auth_or_config", later: true}, false, false},
		{&refusal{said: "x", class: "target_not_allowed"}, true, true},
		{&refusal{said: "x", class: "rate_limited"}, false, false},
		{&refusal{said: "x", class: "rate_limited", status: http.StatusBadRequest}, true, false},
	} {
		held, ok := errors.AsType[*gateway.Refusal](settled(c.failed))
		if ok != c.refused || ok && held.Gone != c.gone {
			t.Errorf("settled(%+v) refused %t, gone %t, want %t, %t", *c.failed, ok, ok && held.Gone, c.refused, c.gone)
		}
	}
	if found := directChat().FindStringSubmatch("any;-;+15551234567"); len(found) != 2 || found[1] != "+15551234567" {
		t.Errorf("direct chat number = %q", found)
	}
	if !onlyLink().MatchString("https://example.com/a") || onlyLink().MatchString("see https://example.com/a") {
		t.Error("onlyLink must match a message that is only a link")
	}
	if got := linked().FindString("Visit HTTP://example.com/a) now"); got != "HTTP://example.com/a" {
		t.Errorf("linked found %q", got)
	}
	for number, want := range map[string]bool{"+15551234567": true, "+05551234567": false, "15551234567": false, "+1555": false} {
		if got := phone().MatchString(number); got != want {
			t.Errorf("phone matches %q = %t, want %t", number, got, want)
		}
	}
}
