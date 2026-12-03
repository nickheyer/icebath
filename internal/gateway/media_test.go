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

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	mediacacheconfig "github.com/nickheyer/icebath/v2/internal/mediacache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// The start of a picture, with filler after it
func picture(size int) []byte {
	out := bytes.Repeat([]byte{9}, size)
	copy(out, "\x89PNG\r\n\x1a\n")
	return out
}

// A connection that reads the files only the account can, by their ids
type vault struct {
	wire
	files map[string][]byte
}

func (v *vault) Fetch(_ context.Context, file File) (io.ReadCloser, error) {
	data, ok := v.files[file.ID]
	if !ok {
		return nil, errors.New("the app has no such file")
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
	// A file whose address leads into a private network, as that of the test's server does, is left out, until the profile lets such
	// addresses be read
	if kept, problems := g.take(g.ctx, link, []File{{Kind: Image, Name: "cat.png", URL: server.URL + "/cat.png?key=secret"}}); len(kept) != 0 ||
		len(problems) != 1 || problems[0] != "cat.png was left out: The address of the file leads into a private network. Turn on Private in "+
		"/settings web to have such files read." {
		t.Fatalf("a file of a private network was kept as %+v, %q", kept, problems)
	}
	link.Config = cfg.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	// Each file lands in the cache of what its bytes are, whatever it was sent as, and one that holds something else than was promised
	// is left out with a line saying so, as is one the app can't be asked for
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
		t.Fatalf("kept %+v, left out %q", kept, problems)
	}
	for i, want := range []struct{ kind, dir, mime string }{{Image, "images", "image/png"}, {Image, "images", "image/png"},
		{Video, "videos", "video/webm"}, {Document, "documents", "text/markdown"}, {Audio, "audio", "audio/mpeg"}} {
		if got := kept[i]; got.Kind != want.kind || filepath.Dir(got.Path) != cache(want.dir) || got.MIME != want.mime || got.Size == 0 {
			t.Errorf("file %d was kept as %+v", i, got)
		}
	}
	if kept[1].Name != "scan.dat" || kept[3].Name != "notes.md" || !strings.HasSuffix(kept[3].Path, "_notes.md") || !strings.HasSuffix(kept[4].Path, ".mp3") {
		t.Errorf("the files are called %q, %q and %q", kept[1].Name, kept[3].Path, kept[4].Path)
	}
	if problems[0] != "gone.jpg was left out: What arrived for it is no image." || problems[1] != "lost.ogg was left out: The app has no such file." ||
		problems[2] != "missing.txt was left out: The address of the file answered 404 Not Found." {
		t.Errorf("left out as %q", problems)
	}
	// The agent is told where each file is kept, a file by the name its sender gave it, and a small file of text with what it says
	told := wording(Message{Chat: Chat{Kind: Direct}, Text: "look"}, kept, problems, nil, func(path string) string { return "/box" + path }, true)
	for _, want := range []string{"look\n\n[The person sent an image, kept at /box" + kept[0].Path + "]",
		"[The person sent a video, kept at /box" + kept[2].Path + "]",
		"[The person sent the file notes.md, kept at /box" + kept[3].Path + ", which says what follows] for monday\n# Plan\n- ship",
		"[The person sent an audio file, kept at /box" + kept[4].Path + "]", "\n\n[gone.jpg was left out: What arrived for it is no image.]"} {
		if !strings.Contains(told, want) {
			t.Errorf("the agent was not told %q in %q", want, told)
		}
	}
	// What is kept beside the message answered, such as what else was said in the chat, names the file and leaves its words out
	if beside := worth(Message{}, kept[3:4], nil, nil, nil); beside != "[The person sent the file notes.md, kept at "+kept[3].Path+"] for monday" {
		t.Errorf("beside the message the file reads %q", beside)
	}
	// A file the connection kept in its own folder is moved into the cache, one kept elsewhere is copied where the guards let it be read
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
		t.Fatalf("kept %+v, left out %q", kept, problems)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("a file moved into the cache is still where the connection kept it: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(own)); !os.IsNotExist(err) {
		t.Errorf("the folder made for the file is still there: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("a file kept elsewhere went: %v", err)
	}
	// A file past the largest a file may be is left out, and so is one that takes the files of the message past that together
	if err := cfg.Set(gatewayconfig.MaxInbound, 1024); err != nil {
		t.Fatal(err)
	}
	conn.files["big"], conn.files["a"], conn.files["b"] = picture(2000), picture(700), picture(701)
	kept, problems = g.take(g.ctx, link, []File{{Kind: Image, Name: "told.png", Size: 5000, ID: "big"}, {Kind: Image, Name: "big.png", ID: "big"},
		{Kind: Image, Name: "a.png", ID: "a"}, {Kind: Image, Name: "b.png", ID: "b"}, {Kind: Image, Name: "c.png", ID: "a"}})
	if len(kept) != 1 || kept[0].Name != "a.png" || len(problems) != 4 {
		t.Fatalf("kept %+v, left out %q", kept, problems)
	}
	for i, want := range []string{"told.png was left out: it is 5 KB, more than the 1 KB a chat app's file may be.",
		"big.png was left out: it is more than the 1 KB a chat app's file may be.",
		"b.png was left out: the files of one message may be 1 KB together.", "c.png was left out: the files of one message may be 1 KB together."} {
		if problems[i] != want {
			t.Errorf("problem %d reads %q, want %q", i, problems[i], want)
		}
	}
	// The kind an app gave a file is kept where the bytes fit it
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
	// A file nothing touched for a day goes, unless the profile keeps files longer or for good
	stale()
	if removed := tidied(cfg); removed != 1 {
		t.Fatalf("%d files went", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("a file a day old was kept: %v", err)
	}
	for _, kept := range []time.Duration{72 * time.Hour, 0} {
		if err := cfg.Set(mediacacheconfig.Retention, kept); err != nil {
			t.Fatal(err)
		}
		stale()
		if removed := tidied(cfg); removed != 0 {
			t.Fatalf("%d files went from a profile that keeps them for %s", removed, kept)
		}
	}
}

func TestFilesThatAreSlowToArrive(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	link.Config = cfg.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	idle, wait := fetchIdle, fetchWait
	// A read may stay a second without a byte: forty times the spacing of the slow file's pieces, so no goroutine left waiting for a core
	// crosses it while those pieces arrive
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
			// The start of the file arrives, and then nothing more does
			w.Header().Set("Content-Length", "4000")
			w.Write(picture(600))
			w.(http.Flusher).Flush()
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		case r.URL.Path == "/slow.png":
			// A file that keeps arriving is waited for, however long it takes as a whole: one and a half times the idle limit, in pieces a
			// fortieth of it apart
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
		t.Fatalf("kept %+v, left out %q", kept, problems)
	}
	for _, one := range kept {
		if one.Size != 600 || one.Kind != Image {
			t.Errorf("%s was kept as %+v", one.Name, one)
		}
	}
	// What is told of a file that never came names no key its address carried
	want := []string{"broken.png was left out: The address of the file answered 502 Bad Gateway.",
		"gone.png was left out: The address of the file answered 410 Gone.", "dead.png was left out: Nothing of it arrived for a while."}
	if !slices.Equal(problems, want) {
		t.Errorf("left out as %q, want %q", problems, want)
	}
	mu.Lock()
	defer mu.Unlock()
	// A read that may pass is made three times at most, and one that will not pass is made once
	for path, times := range map[string]int{"/busy.png": 3, "/limited.png": 2, "/broken.png": 3, "/gone.png": 1, "/stuck.png": 2, "/dead.png": 3,
		"/slow.png": 1} {
		if asked[path] != times {
			t.Errorf("%s was asked for %d times, not %d", path, asked[path], times)
		}
	}
	if len(agents) != 1 || !agents[provider.UserAgent("icebath")] {
		t.Errorf("the reads said they were %v", agents)
	}
	// Nothing half read is left in the cache
	entries, _ := os.ReadDir(filepath.Join(cfg.ProfileDir("default"), "cache", "images"))
	if len(entries) != 1 {
		t.Errorf("the cache holds %d files for the one picture", len(entries))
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
	// A server the app was set up with is the app's own, on the port the setting names where it names one
	for address, own := range map[string]bool{server.URL + "/files/1.png": true, other.URL + "/files/1.png": false, "https://files.lan/a.png": true,
		"http://files.lan:9000/a.png": true, "https://cdn.lan:8443/a.png": true, "https://cdn.lan/a.png": false, "https://MATRIX.lan/_matrix/media/1": true,
		"https://secret.lan/a.png": false, "http://localhost/a.png": false, "http://elsewhere.lan/a.png": false, "files.lan": false, "": false} {
		if got := link.own(address); got != own {
			t.Errorf("own(%q) = %v", address, got)
		}
	}
	// A file of the app's own server is read though the server is of a private network, and one of any other such server is not
	body, _, err := link.Open(t.Context(), File{URL: server.URL + "/files/1.png"})
	if err != nil {
		t.Fatalf("a file of the app's own server gave %v", err)
	}
	body.Close()
	for _, address := range []string{other.URL + "/files/1.png", "http://169.254.169.254/latest/meta-data", "file:///etc/passwd", "http://[::1]:1/x"} {
		_, _, err := link.Open(t.Context(), File{URL: address})
		if refused, ok := errors.AsType[*Refusal](err); !ok || refused.Error() != privateAddress {
			t.Errorf("%s gave %v", address, err)
		}
	}
}

// A place commands run in that is no part of this computer: its files live under a folder of the test's own
type boxes struct {
	root string
	// Folder of this computer the place shares with it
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
	// The agent is told of a kept file by the path its commands see it at, and of any other by the path it has here
	if got := g.shown(cfg)(cached); got != "/root/.icebath/cache/images/img_1.png" {
		t.Errorf("a kept file is shown at %q", got)
	}
	if got := g.shown(base)(cached); got != cached {
		t.Errorf("where commands run here a kept file is shown at %q", got)
	}
	// With no sandbox running for the session, a file of the caches is still found, and nothing else is
	text := g.fetched(g.ctx, cfg, "", "Here: MEDIA:/root/.icebath/cache/images/img_1.png and MEDIA:/home/agent/out/chart.png")
	if text != "Here: MEDIA:\""+cached+"\" and\n\n/home/agent/out/chart.png was not sent: the sandbox it is in is not running for this chat." {
		t.Fatalf("without a sandbox the reply reads %q", text)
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
	// A file of the sandbox is read out of it into the cache of what it holds, by its whole path, by its place in the home of the
	// sandbox, and with the punctuation of the sentence around it dropped
	text = g.fetched(g.ctx, cfg, session, "Chart: MEDIA:/home/agent/out/chart.png, report: MEDIA:\"~/out/report final.pdf\" and https: MEDIA:https://example.com/a.png")
	_, files := g.media(cfg, text)
	if len(files) != 3 || filepath.Dir(files[0].Path) != filepath.Join(profile, "cache", "images") || files[0].Kind != Image ||
		filepath.Dir(files[1].Path) != filepath.Join(profile, "cache", "documents") || files[1].Name != "report_final.pdf" || files[2].URL == "" {
		t.Fatalf("the reply reads %q and names %+v", text, files)
	}
	if data, err := os.ReadFile(files[0].Path); err != nil || !bytes.Equal(data, picture(90)) {
		t.Errorf("the chart holds %d bytes, %v", len(data), err)
	}
	// A file of the folder the sandbox shares with this computer is sent from where it is here
	plot := put(shared, "plots/plot.png", picture(70))
	if text := g.fetched(g.ctx, cfg, session, "MEDIA:/workspace/plots/plot.png"); text != "MEDIA:\""+plot+"\"" {
		t.Errorf("a file of the shared folder reads %q", text)
	}
	// What a system or a home keeps for itself is never read out, nor is what a link leads there, what the sandbox was handed of the
	// profile, a path that is not whole, or a file that is not there
	for named, why := range map[string]string{"/etc/passwd": "files kept there are not sent to chats.", "~/.ssh/id_ed25519": "files kept there are not sent to chats.",
		"/home/agent/out/users.txt": "files kept there are not sent to chats.", "/root/.icebath/auth.json": "files kept there are not sent to chats.",
		"out/chart.png": "a file is named for a chat by its whole path.", "/home/agent/out/none.png": "there is no such file.",
		"/root/.icebath/cache/images/none.png": "there is no such file."} {
		if got := g.fetched(g.ctx, cfg, session, "MEDIA:"+named); got != named+" was not sent: "+why {
			t.Errorf("%s gave %q", named, got)
		}
	}
	// A reply still being written says nothing of the files it names, as they are had only once it is whole
	if shown := g.draft(cfg, "Chart: MEDIA:/home/agent/out/chart.png\n\n\n[[audio_as_voice]]\nDone."); shown != "Chart: \n\nDone." {
		t.Errorf("a reply being written reads %q", shown)
	}
	if shown := g.draft(base, "Chart: MEDIA:/home/agent/out/chart.png"); !strings.Contains(shown, "there is no such file") {
		t.Errorf("where commands run here a missing file reads %q", shown)
	}
	// What a feature of the agent's writes into a chat names files as the agent's commands see them too
	if err := base.Set(terminalconfig.Backend, "box"); err != nil {
		t.Fatal(err)
	}
	said := &carrier{}
	link.conn = said
	if _, err := g.Say(g.ctx, "default", "testapp", Chat{ID: "u1", Kind: Direct}, "Kept: MEDIA:/root/.icebath/cache/images/img_1.png"); err != nil {
		t.Fatal(err)
	}
	if got := said.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "image img_1.png  64 ") || !slices.Equal(said.posted, []string{"u1 Kept:", "u1 "}) {
		t.Errorf("a feature of the agent's sent %q after %q", got, said.posted)
	}
	// One a session wrote names the files of the sandbox the session's commands run in as well
	if _, err := g.SayFrom(g.ctx, "default", "testapp", Chat{ID: "u1", Kind: Direct}, session, "MEDIA:/home/agent/out/chart.png"); err != nil {
		t.Fatal(err)
	}
	if got := said.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "image img_") || !strings.Contains(got[0], ".png  90 ") {
		t.Errorf("a session's tool sent %q", got)
	}
	if err := base.Set(terminalconfig.Backend, "local"); err != nil {
		t.Fatal(err)
	}
	// Where commands run on this computer a reply is left as it is
	if same := g.fetched(g.ctx, base, session, "MEDIA:/home/agent/out/chart.png"); same != "MEDIA:/home/agent/out/chart.png" {
		t.Errorf("a reply of this computer became %q", same)
	}
	// Folders nothing is sent from, whatever the home of the sandbox is
	for _, c := range []struct {
		path, home, profile string
		denied              bool
	}{{"/root/out.png", "/root", "/root/.icebath", false}, {"/root/out.png", "/home/agent", "", true}, {"/root/.icebath/x", "/root", "/root/.icebath", true},
		{"/workspace/a.png", "", "", false}, {"/srv/app/.aws/credentials", "", "", true}, {"/home/agent/.config/x", "/home/agent", "", true},
		{"/home/agent/config/x", "/home/agent", "", false}, {"relative.png", "/home/agent", "", true}, {"/var/lib/x", "/home/agent", "", true},
		{"/var/lib/app/home/out.png", "/var/lib/app/home", "", false}, {"/proc/self/environ", "/root", "", true}} {
		if got := terminal.Withheld(c.path, c.home, c.profile); got != c.denied {
			t.Errorf("terminal.Withheld(%q, %q, %q) = %v", c.path, c.home, c.profile, got)
		}
	}
}
