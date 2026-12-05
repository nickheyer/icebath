package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

func TestWhatAMessageCarries(t *testing.T) {
	a, base, _ := served(t)
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 40)...)
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cat.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(png)
		case "/untyped":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(png)
		case "/page":
			w.Write([]byte("<html><body>Sign in</body></html>"))
		case "/notes.txt":
			w.Write([]byte("remember the milk"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer files.Close()
	// The files of the test are served from this computer, which a profile reads from only when it lets private addresses be read
	cfg := base.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	ctx := context.Background()
	read := func(cfg *config.Config, body any, textOnly bool) (content, error) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return a.content(ctx, cfg, raw, textOnly)
	}
	inline := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	// Text is text, however it is written
	for what, body := range map[string]any{"plain text": "hello there", "one part": []any{map[string]any{"type": "text", "text": "hello there"}},
		"a part of another dialect": []any{map[string]any{"type": "input_text", "text": "hello there"}}, "bare parts": []any{"hello there"}} {
		if got, err := read(cfg, body, false); err != nil || got.text != "hello there" || len(got.media) != 0 || !got.visible() {
			t.Errorf("%s read as %+v, %v", what, got, err)
		}
	}
	if got, err := read(cfg, nil, false); err != nil || got.visible() {
		t.Errorf("nothing read as %+v, %v", got, err)
	}
	if got, _ := read(cfg, strings.Repeat("é", fileLimit+50), false); len([]rune(got.text)) != fileLimit+50 {
		t.Errorf("a long text was cut to %d characters", len([]rune(got.text)))
	}
	// Images are shown to the model, whether they come in the message or are read from an address
	got, err := read(cfg, []any{map[string]any{"type": "text", "text": "What is this?"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": inline, "detail": "high"}},
		map[string]any{"type": "input_image", "image_url": files.URL + "/cat.png"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": files.URL + "/untyped"}}}, false)
	if err != nil || got.text != "What is this?" || len(got.media) != 3 {
		t.Fatalf("a message with images read as %+v, %v", got, err)
	}
	for i, image := range got.media {
		if image.GetMimeType() != "image/png" || string(image.GetData()) != string(png) {
			t.Errorf("image %d is %s of %d bytes", i, image.GetMimeType(), len(image.GetData()))
		}
	}
	// A file that is an image is shown too, and any other file is kept where the agent's tools read it and told with what it says
	got, err = read(cfg, []any{map[string]any{"type": "file", "file": map[string]any{"file_data": inline, "filename": "shot.png"}},
		map[string]any{"type": "input_file", "file_data": base64.StdEncoding.EncodeToString([]byte("line one\nline two")), "filename": "../notes final.txt"},
		map[string]any{"type": "file", "file": map[string]any{"file_url": files.URL + "/notes.txt"}}}, false)
	if err != nil || len(got.media) != 1 {
		t.Fatalf("a message with files read as %+v, %v", got, err)
	}
	kept, _ := filepath.Glob(filepath.Join(base.ProfileDir("default"), "cache", "documents", "doc_*_notes_final.txt"))
	if len(kept) != 1 {
		t.Fatalf("the file was kept as %q", kept)
	}
	if data, _ := os.ReadFile(kept[0]); string(data) != "line one\nline two" {
		t.Errorf("the kept file holds %q", data)
	}
	if !strings.HasPrefix(got.text, "[A file came with the message: notes_final.txt, kept at "+kept[0]+". Its contents follow.]\nline one\nline two\n[A file came with the message: document") ||
		!strings.HasSuffix(got.text, "Its contents follow.]\nremember the milk") {
		t.Errorf("the files are told as %q", got.text)
	}
	// A message of the conversation so far is read for what it says alone
	if got, err := read(cfg, []any{map[string]any{"type": "text", "text": "earlier"}, map[string]any{"type": "image_url", "image_url": "nonsense"},
		map[string]any{"type": "hologram"}}, true); err != nil || got.text != "earlier" || len(got.media) != 0 {
		t.Errorf("an earlier message read as %+v, %v", got, err)
	}
	// What can't be read is refused, each with the code a client tells it by
	for code, body := range map[string]any{
		"invalid_content":          map[string]any{"type": "text"},
		"unsupported_content_type": []any{map[string]any{"type": "hologram"}},
		"invalid_image_url":        []any{map[string]any{"type": "image_url", "image_url": "ftp://example.com/cat.png"}},
		"invalid_content_part":     []any{map[string]any{"type": "file", "file": map[string]any{"file_id": "file-123"}}},
		"invalid_file_data":        []any{map[string]any{"type": "file", "file": map[string]any{"file_data": "not base64 at all!"}}},
		"file_fetch_failed":        []any{map[string]any{"type": "file", "file": map[string]any{"file_url": files.URL + "/missing"}}},
		"invalid_file_url":         []any{map[string]any{"type": "file", "file": map[string]any{"file_url": "file:///etc/passwd"}}},
	} {
		_, err := read(cfg, body, false)
		if refused, ok := errors.AsType[*failure](err); !ok || refused.Code != code || refused.Status != http.StatusBadRequest {
			t.Errorf("%v gave %v, want %s", body, err, code)
		}
	}
	for what, body := range map[string]any{"an image with no address": []any{map[string]any{"type": "image_url"}},
		"data that is no image":    []any{map[string]any{"type": "image_url", "image_url": "data:text/plain;base64,aGk="}},
		"an address of no image":   []any{map[string]any{"type": "image_url", "image_url": files.URL + "/page"}},
		"a file with nothing sent": []any{map[string]any{"type": "file", "file": map[string]any{}}}} {
		if _, err := read(cfg, body, false); err == nil {
			t.Errorf("%s was read", what)
		}
	}
	// An address that leads into a private network is read from by no profile that did not say so
	_, err = read(base, []any{map[string]any{"type": "image_url", "image_url": files.URL + "/cat.png"}}, false)
	if refused, ok := errors.AsType[*failure](err); !ok || refused.Code != "invalid_file_url" {
		t.Errorf("an image of a private network gave %v", err)
	}
}
