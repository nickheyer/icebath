package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// answering configures the fake Bot API server's next getFile file_path response.
func (f *fake) answering(t *testing.T, path string) {
	t.Helper()
	result, err := json.Marshal(map[string]string{"file_path": path})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.results == nil {
		f.results = map[string]string{}
	}
	f.results["getFile"] = string(result)
}

// fetchAll downloads a test file via Fetch and returns its contents.
func fetchAll(conn gateway.Connection) (string, error) {
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), gateway.File{ID: "big", Size: 99})
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	return string(data), err
}

// Verify local Bot API disk reads are restricted to files inside the bot token directory.
func TestFetchReadsOnlyTheTokenFolder(t *testing.T) {
	api := &fake{t: t}
	conn, _, _ := set(t, api, nil)
	root := t.TempDir()
	sep := string(filepath.Separator)
	kept := filepath.Join(root, "TOKEN", "photos", "file_1.jpg")
	secret := filepath.Join(root, "secret.txt")
	for _, path := range []string{kept, secret} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("disk bytes in "+filepath.Base(path)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	climbing := root + sep + "TOKEN" + sep + ".." + sep + "secret.txt"
	folder := filepath.Join(root, "TOKEN", "photos")
	for path, want := range map[string]string{
		kept:     "disk bytes in file_1.jpg",
		secret:   "bytes of " + secret,
		climbing: "bytes of " + climbing,
		folder:   "bytes of " + folder,
	} {
		api.answering(t, path)
		if got, err := fetchAll(conn); err != nil || got != want {
			t.Errorf("%s: Fetch = %q, %v; want %q", path, got, err, want)
		}
	}
}

// Verify unparseable file paths and unreachable file servers fail without leaking the bot token.
func TestFetchFailuresHideTheToken(t *testing.T) {
	api := &fake{t: t}
	conn, _, _ := set(t, api, nil)
	// URL parse errors quote the full request URL.
	api.answering(t, "photos/%zz.jpg")
	if _, err := fetchAll(conn); err == nil || strings.Contains(err.Error(), "TOKEN") {
		t.Errorf("invalid file path error leaked token or succeeded: %v", err)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	address := closed.URL
	closed.Close()
	conn, _, _ = set(t, &fake{t: t}, map[string]any{telegramconfig.FileURL: address + "/file/bot"})
	_, err := fetchAll(conn)
	if err == nil || strings.Contains(err.Error(), "TOKEN") {
		t.Errorf("unreachable file server error leaked token or succeeded: %v", err)
	}
	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Errorf("error lost *url.Error: %#v", err)
	}
}

// Verify onDisk read and close errors scrub the bot token from file paths.
func TestOnDiskHidesTheToken(t *testing.T) {
	const token = "123456-disk-SECRET"
	path := filepath.Join(t.TempDir(), token, "photos", "file_1.jpg")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("disk bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	opened, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	body := onDisk{file: opened, token: token}
	if data, err := io.ReadAll(body); err != nil || string(data) != "disk bytes" {
		t.Fatalf("read = %q, %v", data, err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	_, read := body.Read(make([]byte, 8))
	for name, err := range map[string]error{"read": read, "close": body.Close()} {
		if err == nil || strings.Contains(err.Error(), "disk-SECRET") {
			t.Errorf("%s after close leaked secret or succeeded: %v", name, err)
		}
	}
}

// Verify served accepts only absolute paths under the token directory with no traversal segments.
func TestServed(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	under := func(parts ...string) string { return root + sep + strings.Join(parts, sep) }
	for _, c := range []struct {
		path, token string
		want        bool
	}{
		{under("TOKEN", "photos", "file_1.jpg"), "TOKEN", true},
		{under("TOKEN", "file_1.jpg"), "TOKEN", true},
		{root + "/TOKEN\\photos/file_1.jpg", "TOKEN", true},
		{under("TOKEN"), "TOKEN", false},
		{under("TOKEN", "..", "secret.txt"), "TOKEN", false},
		{under("..", "TOKEN", "photos", "file_1.jpg"), "TOKEN", false},
		{under("TOKENS", "photos", "file_1.jpg"), "TOKEN", false},
		{under("other", "photos", "file_1.jpg"), "TOKEN", false},
		{"TOKEN/photos/file_1.jpg", "TOKEN", false},
		{under("TOKEN", "photos", "file_1.jpg"), "", false},
	} {
		if got := served(c.path, c.token); got != c.want {
			t.Errorf("served(%q, %q) = %v, want %v", c.path, c.token, got, c.want)
		}
	}
}

// TestReplyToTheBotExpectsAnAnswer verifies that a group reply to one of the bot's own messages, which carries no mention, is recorded
// as expecting a reply once the reply it quotes is known.
func TestReplyToTheBotExpectsAnAnswer(t *testing.T) {
	api := &fake{t: t, updates: []map[string]any{
		{"update_id": 20, "message": map[string]any{"message_id": 8, "date": 1700000000, "text": "sounds good",
			"chat": map[string]any{"id": -100, "type": "supergroup", "title": "Team"}, "from": map[string]any{"id": 77, "first_name": "Ada"},
			"reply_to_message": map[string]any{"message_id": 3, "text": "Shall I book it", "chat": map[string]any{"id": -100},
				"from": map[string]any{"id": 42, "is_bot": true, "first_name": "Ice", "username": "IceBot"}}}},
	}}
	conn, heard, _ := connected(t, api)
	got := heard.Next(t)
	if got.Reply == nil || !got.Reply.Own || !got.Mentioned {
		t.Fatalf("reply to the bot = %+v", got)
	}
	b := conn.(*bot)
	b.mu.Lock()
	expected, known := b.expects["-100\x00"+"8"]
	b.mu.Unlock()
	if !known || !expected {
		t.Errorf("expectation for a reply to the bot = %v, known %v, want expected", expected, known)
	}
}
