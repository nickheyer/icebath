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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// answering sets the file path that the fake Bot API gives for every later getFile call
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

// fetchAll fetches a file through the connected bot and reads every byte
func fetchAll(conn gateway.Connection) (string, error) {
	body, err := conn.(gateway.Fetcher).Fetch(context.Background(), gateway.File{ID: "big", Size: 99})
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	return string(data), err
}

// A Bot API server on this computer gets its file read from disk only inside the folder named after the token. Every other local path
// goes to the file address, where the fake Bot API answers with the path it got, so no byte of the local file reaches the bot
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
			t.Errorf("%s: the bot read %q, %v, want %q", path, got, err, want)
		}
	}
}

// A file address that can't be parsed and a file server that does not answer both give a failure without the token
func TestFetchFailuresHideTheToken(t *testing.T) {
	api := &fake{t: t}
	conn, _, _ := set(t, api, nil)
	// The parser quotes the whole file address when it refuses the address
	api.answering(t, "photos/%zz.jpg")
	if _, err := fetchAll(conn); err == nil || strings.Contains(err.Error(), "TOKEN") {
		t.Errorf("the file address that can't be parsed gave %v", err)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	address := closed.URL
	closed.Close()
	conn, _, _ = set(t, &fake{t: t}, map[string]any{telegramconfig.FileURL: address + "/file/bot"})
	_, err := fetchAll(conn)
	if err == nil || strings.Contains(err.Error(), "TOKEN") {
		t.Errorf("the file server that does not answer gave %v", err)
	}
	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Errorf("the failure lost the failed request: %#v", err)
	}
}

// A file in the token folder reads its bytes, and a failure to read or close it, which includes the file path, does not show the token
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
		t.Fatalf("the file read %q, %v", data, err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	_, read := body.Read(make([]byte, 8))
	for name, err := range map[string]error{"read": read, "close": body.Close()} {
		if err == nil || strings.Contains(err.Error(), "disk-SECRET") {
			t.Errorf("a %s after the close gave %v", name, err)
		}
	}
}

// served accepts an absolute path with a name after the token folder and no .. part, with either separator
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
