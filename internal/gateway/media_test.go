package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	mediacacheconfig "github.com/lotekrelay/icebath/v2/internal/mediacache/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// picture builds a synthetic PNG byte slice of size bytes.
func picture(size int) []byte {
	out := bytes.Repeat([]byte{9}, size)
	copy(out, "\x89PNG\r\n\x1a\n")
	return out
}

// vault is a mock Fetcher connection serving in-memory files by ID.
type vault struct {
	wire
	files map[string][]byte
}

func (v *vault) Fetch(_ context.Context, file File) (io.ReadCloser, error) {
	data, ok := v.files[file.ID]
	if !ok {
		return nil, errors.New("the app does not have that file")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func TestFilesPeopleSendAreKept(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	conn := &vault{files: map[string][]byte{"f1": picture(700), "f2": append([]byte("\x1a\x45\xdf\xa3"), "....webm"...)}}
	link.conn = conn
	served := map[string][]byte{"/cat.png": picture(400), "/gone.jpg": []byte("<html><body>Sign in to see this</body></html>"),
		"/notes.md": []byte("# Plan\n- ship\n"), "/song.mp3": append([]byte("ID3\x04"), bytes.Repeat([]byte{1}, 60)...)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := served[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	}))
	defer server.Close()
	cache := func(name string) string { return filepath.Join(cfg.ProfileDir("default"), "cache", name) }
	// Reject private-network file URLs (including local test servers) unless PrivateURLs is enabled.
	if kept, problems := g.take(g.ctx, link, []File{{Kind: Image, Name: "cat.png", URL: server.URL + "/cat.png?key=secret"}}); len(kept) != 0 ||
		len(problems) != 1 || problems[0] != "cat.png was skipped: The file URL is on a private network. Turn on Private in /settings web "+
		"to allow that." {
		t.Fatalf("private network file unexpectedly kept: %+v, %q", kept, problems)
	}
	link.Config = cfg.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	// Store valid files under their detected media kind and reject mismatched or missing files.
	kept, problems := g.take(g.ctx, link, []File{
		{Kind: Image, URL: server.URL + "/cat.png"},
		{Kind: Document, Name: "scan.dat", ID: "f1"},
		{Kind: Sticker, ID: "f2"},
		{Kind: Image, Name: "gone.jpg", URL: server.URL + "/gone.jpg"},
		{Kind: Document, Name: "notes.md", URL: server.URL + "/notes.md", Caption: "for monday"},
		{Kind: Document, Name: "song.mp3", MIME: "audio/mpeg", URL: server.URL + "/song.mp3"},
		{Kind: Voice, Name: "lost.ogg", ID: "nowhere"},
		{Kind: Document, Name: "missing.txt", URL: server.URL + "/missing.txt"},
	})
	if len(kept) != 5 || len(problems) != 3 {
		t.Fatalf("kept %+v, skipped %q", kept, problems)
	}
	for i, want := range []struct{ kind, dir, mime string }{{Image, "images", "image/png"}, {Image, "images", "image/png"},
		{Video, "videos", "video/webm"}, {Document, "documents", "text/markdown"}, {Audio, "audio", "audio/mpeg"}} {
		if got := kept[i]; got.Kind != want.kind || filepath.Dir(got.Path) != cache(want.dir) || got.MIME != want.mime || got.Size == 0 {
			t.Errorf("file %d kept as %+v", i, got)
		}
	}
	if kept[1].Name != "scan.dat" || kept[3].Name != "notes.md" || !strings.HasSuffix(kept[3].Path, "_notes.md") || !strings.HasSuffix(kept[4].Path, ".mp3") {
		t.Errorf("unexpected file names/paths: %q, %q, %q", kept[1].Name, kept[3].Path, kept[4].Path)
	}
	if problems[0] != "gone.jpg was skipped: Received content is not a valid image." || problems[1] != "lost.ogg was skipped: The app does not have that file." ||
		problems[2] != "missing.txt was skipped: The file URL returned 404 Not Found." {
		t.Errorf("unexpected problems: %q", problems)
	}
	// Verify wording includes cache paths, sender filenames, and small text file contents.
	told := wording(Message{Chat: Chat{Kind: Direct}, Text: "look"}, kept, problems, nil, func(path string) string { return "/box" + path }, true)
	for _, want := range []string{"look\n\n[The user sent an image, kept at /box" + kept[0].Path + "]",
		"kept at /box" + kept[2].Path + ". Its content is not inlined here. If the request involves what the video contains",
		"[The user sent the file notes.md, kept at /box" + kept[3].Path + ", which says what follows] for monday\n# Plan\n- ship",
		"kept at /box" + kept[4].Path + ". Its content is not inlined here. If the request involves what the audio contains", "\n\n[gone.jpg was skipped: Received content is not a valid image.]"} {
		if !strings.Contains(told, want) {
			t.Errorf("missing expected substring %q in %q", want, told)
		}
	}
	// Context summaries omit inline text file contents.
	if beside := worth(Message{}, kept[3:4], nil, nil, nil); beside != "[The user sent the file notes.md, kept at "+kept[3].Path+"] for monday" {
		t.Errorf("worth returned %q", beside)
	}
	// Files inside the link folder move into the cache, while external files are copied if allowed by file guards.
	own := filepath.Join(link.Folder(), "incoming", "abc", "photo.png")
	foreign := filepath.Join(t.TempDir(), "theirs.png")
	for _, path := range []string{own, foreign} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, picture(len(path)+100), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	kept, problems = g.take(g.ctx, link, []File{{Kind: Image, Name: "photo.png", Path: own}, {Kind: Image, Name: "theirs.png", Path: foreign},
		{Kind: Image, Name: "nothing.png", Path: filepath.Join(link.Folder(), "nothing.png")}})
	if len(kept) != 2 || len(problems) != 1 || filepath.Dir(kept[0].Path) != cache("images") || filepath.Dir(kept[1].Path) != cache("images") {
		t.Fatalf("kept %+v, skipped %q", kept, problems)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("source file in link folder still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(own)); !os.IsNotExist(err) {
		t.Errorf("empty parent directory in link folder still exists: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("external source file unexpectedly deleted: %v", err)
	}
	// Enforce per-file and per-message size limits.
	if err := cfg.Set(gatewayconfig.MaxInbound, 1024); err != nil {
		t.Fatal(err)
	}
	conn.files["big"], conn.files["a"], conn.files["b"] = picture(2000), picture(700), picture(701)
	kept, problems = g.take(g.ctx, link, []File{{Kind: Image, Name: "told.png", Size: 5000, ID: "big"}, {Kind: Image, Name: "big.png", ID: "big"},
		{Kind: Image, Name: "a.png", ID: "a"}, {Kind: Image, Name: "b.png", ID: "b"}, {Kind: Image, Name: "c.png", ID: "a"}})
	if len(kept) != 1 || kept[0].Name != "a.png" || len(problems) != 4 {
		t.Fatalf("kept %+v, skipped %q", kept, problems)
	}
	for i, want := range []string{"told.png was skipped: it is 5 KB, over the 1 KB limit for chat app files.",
		"big.png was skipped: it is over the 1 KB limit for chat app files.",
		"b.png was skipped: one message's files are limited to 1 KB in total.", "c.png was skipped: one message's files are limited to 1 KB in total."} {
		if problems[i] != want {
			t.Errorf("problem[%d] = %q, want %q", i, problems[i], want)
		}
	}
	// Preserve finer platform media kinds (voice, sticker, animation) when content detection matches.
	for _, c := range []struct{ app, bytes, want string }{{Voice, "audio", Voice}, {Sticker, "image", Sticker}, {Animation, "video", Animation},
		{Animation, "image", Animation}, {Sticker, "video", Video}, {Voice, "document", Document}, {Document, "image", Image}, {Image, "audio", Audio}} {
		if got := settled(c.app, c.bytes); got != c.want {
			t.Errorf("settled(%s, %s) = %s, want %s", c.app, c.bytes, got, c.want)
		}
	}
}

func TestFilesPeopleSentAreLetGo(t *testing.T) {
	_, _, _, _, cfg := routed(t)
	old := filepath.Join(cfg.ProfileDir("default"), "cache", "images", "img_old.png")
	stale := func() {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(old, picture(64), 0o600); err != nil {
			t.Fatal(err)
		}
		then := time.Now().Add(-25 * time.Hour)
		if err := os.Chtimes(old, then, then); err != nil {
			t.Fatal(err)
		}
	}
	// Delete files older than Retention unless Retention is increased or set to 0 (keep forever).
	stale()
	if removed := tidied(cfg); removed != 1 {
		t.Fatalf("removed %d files, want 1", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired file was not deleted: %v", err)
	}
	for _, kept := range []time.Duration{72 * time.Hour, 0} {
		if err := cfg.Set(mediacacheconfig.Retention, kept); err != nil {
			t.Fatal(err)
		}
		stale()
		if removed := tidied(cfg); removed != 0 {
			t.Fatalf("removed %d files with retention %s, want 0", removed, kept)
		}
	}
}

func TestFilesThatAreSlowToArrive(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	link.Config = cfg.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	idle, wait := fetchIdle, fetchWait
	// Use a 1s idle timeout (40x chunk interval) so scheduler jitter does not cause false timeouts.
	fetchIdle, fetchWait = time.Second, time.Millisecond
	t.Cleanup(func() { fetchIdle, fetchWait = idle, wait })
	var mu sync.Mutex
	asked := map[string]int{}
	agents := map[string]bool{}
	hang := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path]++
		n := asked[r.URL.Path]
		agents[r.Header.Get("User-Agent")] = true
		mu.Unlock()
		switch {
		case r.URL.Path == "/busy.png" && n < 3:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/limited.png" && n < 2:
			w.WriteHeader(http.StatusTooManyRequests)
		case r.URL.Path == "/broken.png":
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/gone.png":
			w.WriteHeader(http.StatusGone)
		case r.URL.Path == "/stuck.png" && n < 2, r.URL.Path == "/dead.png":
			// Send partial headers and body, then stall.
			w.Header().Set("Content-Length", "4000")
			w.Write(picture(600))
			w.(http.Flusher).Flush()
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		case r.URL.Path == "/slow.png":
			// Drip chunks below the idle timeout for 1.5x its duration to verify active streams succeed.
			for i := 0; i < 60; i++ {
				w.Write(picture(600)[i*10 : (i+1)*10])
				w.(http.Flusher).Flush()
				time.Sleep(25 * time.Millisecond)
			}
		default:
			w.Write(picture(600))
		}
	}))
	defer server.Close()
	defer close(hang)
	file := func(name string) File {
		return File{Kind: Image, Name: name, URL: server.URL + "/" + name + "?sig=secret"}
	}
	kept, problems := g.take(g.ctx, link, []File{file("busy.png"), file("limited.png"), file("broken.png"), file("gone.png"), file("stuck.png"),
		file("dead.png"), file("slow.png")})
	if len(kept) != 4 || kept[0].Name != "busy.png" || kept[1].Name != "limited.png" || kept[2].Name != "stuck.png" || kept[3].Name != "slow.png" {
		t.Fatalf("kept %+v, skipped %q", kept, problems)
	}
	for _, one := range kept {
		if one.Size != 600 || one.Kind != Image {
			t.Errorf("%s kept as %+v", one.Name, one)
		}
	}
	// Error messages strip URL query secrets.
	want := []string{"broken.png was skipped: The file URL returned 502 Bad Gateway.",
		"gone.png was skipped: The file URL returned 410 Gone.", "dead.png was skipped: The download stalled."}
	if !slices.Equal(problems, want) {
		t.Errorf("problems = %q, want %q", problems, want)
	}
	mu.Lock()
	defer mu.Unlock()
	// Retry transient failures up to 3 times total, and fail fast on permanent HTTP errors.
	for path, times := range map[string]int{"/busy.png": 3, "/limited.png": 2, "/broken.png": 3, "/gone.png": 1, "/stuck.png": 2, "/dead.png": 3,
		"/slow.png": 1} {
		if asked[path] != times {
			t.Errorf("%s requested %d times, want %d", path, asked[path], times)
		}
	}
	if len(agents) != 1 || !agents[provider.UserAgent("icebath")] {
		t.Errorf("unexpected User-Agent headers: %v", agents)
	}
	// Failed downloads leave no partial files in the cache.
	entries, _ := os.ReadDir(filepath.Join(cfg.ProfileDir("default"), "cache", "images"))
	if len(entries) != 1 {
		t.Errorf("cache contains %d files, want 1", len(entries))
	}
}

func TestAddressesFilesAreReadFrom(t *testing.T) {
	for _, c := range []struct{ value, host, port string }{{"https://Chat.Example.org/api/v4", "chat.example.org", "443"},
		{"http://10.0.0.5:8065", "10.0.0.5", "8065"}, {"wss://relay.example.org", "relay.example.org", "443"}, {"ws://box.lan/socket", "box.lan", "80"},
		{"matrix.example.org", "matrix.example.org", ""}, {"mail.lan:993", "mail.lan", "993"}, {"192.168.1.9", "192.168.1.9", ""},
		{"[fd00::1]:8080", "fd00::1", "8080"}, {"http://[fd00::1]/x", "fd00::1", "80"}, {"example.org.", "example.org", ""},
		{"sk-secret", "", ""}, {"nickname", "", ""}, {"two words.example", "", ""}, {"user@example.org", "", ""}, {"a/b.c", "", ""}, {"", "", ""},
		{"tcp://queue.lan:1883", "queue.lan", "1883"}, {"smtp://mail.lan", "mail.lan", ""}} {
		if host, port := hostPort(c.value); host != c.host || port != c.port {
			t.Errorf("hostPort(%q) = %q, %q, want %q, %q", c.value, host, port, c.host, c.port)
		}
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(picture(64)) }))
	defer server.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(picture(64)) }))
	defer other.Close()
	cfg := config.New(dir)
	platform := Platform{Name: "ownapp", Title: "Own App"}
	key := gatewayconfig.Platform(platform.Name)
	gatewayconfig.Register(cfg)
	cfg.Register(config.Sections{{Key: key, Parent: gatewayconfig.Key, Title: platform.Title, Settings: []config.Setting{
		{Key: key + ".server_url", Title: "Server", About: "Where the server is.", Default: server.URL + "/api"},
		{Key: key + ".file_hosts", Title: "File hosts", About: "Where files are.", Default: []string{"files.lan", "cdn.lan:8443"}},
		{Key: key + ".homeserver", Title: "Home", About: "Where the home is.", Default: "matrix.lan"},
		{Key: key + ".token", Title: "Token", About: "The key.", Default: "secret.lan", Secret: true},
		{Key: key + ".name", Title: "Name", About: "The name.", Default: "localhost"}}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	link := Detached(t.Context(), cfg, platform, func(Message) {}, func(error) {}, func(string) {})
	// Configured platform server URLs count as own servers on matching ports.
	for address, own := range map[string]bool{server.URL + "/files/1.png": true, other.URL + "/files/1.png": false, "https://files.lan/a.png": true,
		"http://files.lan:9000/a.png": true, "https://cdn.lan:8443/a.png": true, "https://cdn.lan/a.png": false, "https://MATRIX.lan/_matrix/media/1": true,
		"https://secret.lan/a.png": false, "http://localhost/a.png": false, "http://elsewhere.lan/a.png": false, "files.lan": false, "": false} {
		if got := link.own(address); got != own {
			t.Errorf("own(%q) = %v", address, got)
		}
	}
	// Own private-network URLs succeed while other private-network URLs are blocked.
	body, _, err := link.Open(t.Context(), File{URL: server.URL + "/files/1.png"})
	if err != nil {
		t.Fatalf("own server download failed: %v", err)
	}
	body.Close()
	for _, address := range []string{other.URL + "/files/1.png", "http://169.254.169.254/latest/meta-data", "file:///etc/passwd", "http://[::1]:1/x"} {
		_, _, err := link.Open(t.Context(), File{URL: address})
		if refused, ok := errors.AsType[*Refusal](err); !ok || refused.Error() != privateAddress {
			t.Errorf("%s gave %v", address, err)
		}
	}
}

// boxes is a mock sandbox terminal backend rooted at root with mounted directory shared.
type boxes struct {
	root string
	// Host directory mounted into the sandbox.
	shared string
}

func (b boxes) Backends() []terminal.Backend {
	return []terminal.Backend{{Name: "box", Title: "Box", Container: true, Home: "/root/.icebath",
		Create: func(_ context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return &box{root: b.root, shared: b.shared}, nil
		}}}
}

type box struct {
	root   string
	shared string
}

func (b *box) Execute(context.Context, string, terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{}, nil
}
func (b *box) Cleanup(bool) error        { return nil }
func (b *box) Backend() string           { return "box" }
func (b *box) Cwd() string               { return "/workspace" }
func (b *box) SetCwd(string)             {}
func (b *box) TempDir() string           { return "/tmp" }
func (b *box) Mount() (string, string)   { return b.shared, "/workspace" }
func (b *box) SandboxHome() string       { return "/home/agent" }
func (b *box) Persistent() bool          { return false }
func (b *box) SessionScoped() bool       { return true }
func (b *box) HostFiles() bool           { return false }
func (b *box) inside(path string) string { return filepath.Join(b.root, filepath.FromSlash(path)) }

func (b *box) FetchRealpath(_ context.Context, remote string) string {
	real, err := filepath.EvalSymlinks(b.inside(remote))
	if err != nil {
		return ""
	}
	if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return "/" + filepath.ToSlash(strings.TrimPrefix(real, b.root+string(filepath.Separator)))
}

func (b *box) FetchFile(_ context.Context, remote, local string, limit int) error {
	data, err := os.ReadFile(b.inside(remote))
	if err != nil {
		return &terminal.FetchError{Reason: "the file could not be read"}
	}
	if len(data) > limit {
		return &terminal.FetchError{Reason: "the file is past the delivery limit"}
	}
	return os.WriteFile(local, data, 0o600)
}

func TestFilesOfASandboxAreSentToChats(t *testing.T) {
	g, link, _, _, base := routed(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shared := t.TempDir()
	g.terminal = terminal.New(base, hooks.New(base))
	g.terminal.Register(boxes{root: root, shared: shared})
	t.Cleanup(func() { g.terminal.Close() })
	cfg := base.With(&config.Layer{Values: map[string]any{terminalconfig.Backend: "box"}})
	put := func(dir, name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	profile := base.ProfileDir("default")
	cached := put(profile, "cache/images/img_1.png", picture(64))
	put(root, "home/agent/out/chart.png", picture(90))
	put(root, "home/agent/out/report final.pdf", append([]byte("%PDF-1.7"), bytes.Repeat([]byte{2}, 50)...))
	put(root, "home/agent/.ssh/id_ed25519", []byte("key"))
	put(root, "etc/passwd", []byte("root:x:0:0"))
	put(root, "root/.icebath/auth.json", []byte("{}"))
	if err := os.Symlink(filepath.Join(root, "etc", "passwd"), filepath.Join(root, "home", "agent", "out", "users.txt")); err != nil {
		t.Fatal(err)
	}
	// Shown maps cached files to sandbox paths locally and leaves host paths unchanged.
	if got := g.shown(cfg)(cached); got != "/root/.icebath/cache/images/img_1.png" {
		t.Errorf("sandboxed cache path = %q", got)
	}
	if got := g.shown(base)(cached); got != cached {
		t.Errorf("local cache path = %q", got)
	}
	// Without an active sandbox, cached files still resolve while sandbox-only paths fail.
	text := g.fetched(g.ctx, cfg, "", "Here: MEDIA:/root/.icebath/cache/images/img_1.png and MEDIA:/home/agent/out/chart.png")
	if text != "Here: MEDIA:\""+cached+"\" and\n\n/home/agent/out/chart.png was not sent: the sandbox it is in is not running for this chat." {
		t.Fatalf("without sandbox, reply = %q", text)
	}
	session := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "hello"))
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := store.Get(g.ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := g.terminal.Acquire(g.ctx, cfg, session, kept.GetDirectory())
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	// Sandbox files (absolute, tilde-expanded, and HTTP URLs) resolve and copy into the media cache.
	text = g.fetched(g.ctx, cfg, session, "Chart: MEDIA:/home/agent/out/chart.png, report: MEDIA:\"~/out/report final.pdf\" and https: MEDIA:https://example.com/a.png")
	_, files := g.media(cfg, text)
	if len(files) != 3 || filepath.Dir(files[0].Path) != filepath.Join(profile, "cache", "images") || files[0].Kind != Image ||
		filepath.Dir(files[1].Path) != filepath.Join(profile, "cache", "documents") || files[1].Name != "report_final.pdf" || files[2].URL == "" {
		t.Fatalf("resolved reply = %q, files = %+v", text, files)
	}
	if data, err := os.ReadFile(files[0].Path); err != nil || !bytes.Equal(data, picture(90)) {
		t.Errorf("chart bytes len=%d, err=%v", len(data), err)
	}
	// Files inside the shared mount resolve directly to their host paths.
	plot := put(shared, "plots/plot.png", picture(70))
	if text := g.fetched(g.ctx, cfg, session, "MEDIA:/workspace/plots/plot.png"); text != "MEDIA:\""+plot+"\"" {
		t.Errorf("shared mount file = %q", text)
	}
	// Block system directories, home key folders, symlinks to blocked paths, profile secrets, relative paths, and missing files.
	for named, why := range map[string]string{"/etc/passwd": "files kept there are not sent to chats.", "~/.ssh/id_ed25519": "files kept there are not sent to chats.",
		"/home/agent/out/users.txt": "files kept there are not sent to chats.", "/root/.icebath/auth.json": "files kept there are not sent to chats.",
		"out/chart.png": "files sent to a chat need an absolute path.", "/home/agent/out/none.png": "there is no such file.",
		"/root/.icebath/cache/images/none.png": "there is no such file."} {
		if got := g.fetched(g.ctx, cfg, session, "MEDIA:"+named); got != named+" was not sent: "+why {
			t.Errorf("%s gave %q", named, got)
		}
	}
	// Draft previews strip MEDIA: tags without fetching sandbox files.
	if shown := g.draft(cfg, "Chart: MEDIA:/home/agent/out/chart.png\n\n\n[[audio_as_voice]]\nDone."); shown != "Chart: \n\nDone." {
		t.Errorf("sandbox draft = %q", shown)
	}
	if shown := g.draft(base, "Chart: MEDIA:/home/agent/out/chart.png"); !strings.Contains(shown, "there is no such file") {
		t.Errorf("local missing-file draft = %q", shown)
	}
	// Gateway.Say and Gateway.SayFrom resolve sandbox paths for media directives.
	if err := base.Set(terminalconfig.Backend, "box"); err != nil {
		t.Fatal(err)
	}
	said := &carrier{}
	link.conn = said
	if _, err := g.Say(g.ctx, "default", "testapp", Chat{ID: "u1", Kind: Direct}, "Kept: MEDIA:/root/.icebath/cache/images/img_1.png"); err != nil {
		t.Fatal(err)
	}
	if got := said.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "image img_1.png  64 ") || !slices.Equal(said.posted, []string{"u1 Kept:", "u1 "}) {
		t.Errorf("Say sent %q after %q", got, said.posted)
	}
	// SayFrom also resolves session-specific sandbox paths.
	if _, err := g.SayFrom(g.ctx, "default", "testapp", Chat{ID: "u1", Kind: Direct}, session, "MEDIA:/home/agent/out/chart.png"); err != nil {
		t.Fatal(err)
	}
	if got := said.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "image img_") || !strings.Contains(got[0], ".png  90 ") {
		t.Errorf("SayFrom sent %q", got)
	}
	if err := base.Set(terminalconfig.Backend, "local"); err != nil {
		t.Fatal(err)
	}
	// Local terminal mode leaves paths untouched.
	if same := g.fetched(g.ctx, base, session, "MEDIA:/home/agent/out/chart.png"); same != "MEDIA:/home/agent/out/chart.png" {
		t.Errorf("local mode rewrote reply to %q", same)
	}
	// Verify terminal.Withheld rules across sandbox home and profile paths.
	for _, c := range []struct {
		path, home, profile string
		denied              bool
	}{{"/root/out.png", "/root", "/root/.icebath", false}, {"/root/out.png", "/home/agent", "", true}, {"/root/.icebath/x", "/root", "/root/.icebath", true},
		{"/workspace/a.png", "", "", false}, {"/srv/app/.aws/credentials", "", "", true}, {"/home/agent/.config/x", "/home/agent", "", true},
		{"/home/agent/config/x", "/home/agent", "", false}, {"relative.png", "/home/agent", "", true}, {"/var/lib/x", "/home/agent", "", true},
		{"/var/lib/app/home/out.png", "/var/lib/app/home", "", false}, {"/proc/self/environ", "/root", "", true}} {
		if got := terminal.Withheld(config.Secrets{}, c.path, c.home, c.profile); got != c.denied {
			t.Errorf("terminal.Withheld(%q, %q, %q) = %v", c.path, c.home, c.profile, got)
		}
	}
}
