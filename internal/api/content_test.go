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

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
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
	// Test file URLs resolve to localhost, so allow private URLs in this test profile.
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
	// Verify plain text and multi-part text dialects.
	for what, body := range map[string]any{"plain text": "hello there", "one part": []any{map[string]any{"type": "text", "text": "hello there"}},
		"input_text dialect": []any{map[string]any{"type": "input_text", "text": "hello there"}}, "bare parts": []any{"hello there"}} {
		if got, err := read(cfg, body, false); err != nil || got.text != "hello there" || len(got.media) != 0 || !got.visible() {
			t.Errorf("%s parsed as %+v, %v", what, got, err)
		}
	}
	if got, err := read(cfg, nil, false); err != nil || got.visible() {
		t.Errorf("nil content parsed as %+v, %v", got, err)
	}
	if got, _ := read(cfg, strings.Repeat("é", fileLimit+50), false); len([]rune(got.text)) != fileLimit+50 {
		t.Errorf("inline text truncated to %d runes", len([]rune(got.text)))
	}
	// Verify inline data URLs and remote HTTP image URLs attach media.
	got, err := read(cfg, []any{map[string]any{"type": "text", "text": "What is this?"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": inline, "detail": "high"}},
		map[string]any{"type": "input_image", "image_url": files.URL + "/cat.png"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": files.URL + "/untyped"}}}, false)
	if err != nil || got.text != "What is this?" || len(got.media) != 3 {
		t.Fatalf("message with images parsed as %+v, %v", got, err)
	}
	for i, image := range got.media {
		if image.GetMimeType() != "image/png" || string(image.GetData()) != string(png) {
			t.Errorf("image %d = %s (%d bytes)", i, image.GetMimeType(), len(image.GetData()))
		}
	}
	// Verify image files attach as media and text files are cached to disk and inlined.
	got, err = read(cfg, []any{map[string]any{"type": "file", "file": map[string]any{"file_data": inline, "filename": "shot.png"}},
		map[string]any{"type": "input_file", "file_data": base64.StdEncoding.EncodeToString([]byte("line one\nline two")), "filename": "../notes final.txt"},
		map[string]any{"type": "file", "file": map[string]any{"file_url": files.URL + "/notes.txt"}}}, false)
	if err != nil || len(got.media) != 1 {
		t.Fatalf("message with files parsed as %+v, %v", got, err)
	}
	kept, _ := filepath.Glob(filepath.Join(base.ProfileDir("default"), "cache", "documents", "doc_*_notes_final.txt"))
	if len(kept) != 1 {
		t.Fatalf("expected 1 cached document file, got %q", kept)
	}
	if data, _ := os.ReadFile(kept[0]); string(data) != "line one\nline two" {
		t.Errorf("cached file contents = %q", data)
	}
	if !strings.HasPrefix(got.text, "[Attached file notes_final.txt saved at "+kept[0]+"]\nline one\nline two\n[Attached file document") ||
		!strings.HasSuffix(got.text, "]\nremember the milk") {
		t.Errorf("file attachment text = %q", got.text)
	}
	// When textOnly is true, non-text parts are ignored.
	if got, err := read(cfg, []any{map[string]any{"type": "text", "text": "earlier"}, map[string]any{"type": "image_url", "image_url": "nonsense"},
		map[string]any{"type": "hologram"}}, true); err != nil || got.text != "earlier" || len(got.media) != 0 {
		t.Errorf("textOnly message parsed as %+v, %v", got, err)
	}
	// Verify error codes for malformed or unsupported parts.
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
			t.Errorf("%v returned %v, want code %s", body, err, code)
		}
	}
	for what, body := range map[string]any{"missing image URL": []any{map[string]any{"type": "image_url"}},
		"non-image data URL": []any{map[string]any{"type": "image_url", "image_url": "data:text/plain;base64,aGk="}},
		"non-image HTTP URL": []any{map[string]any{"type": "image_url", "image_url": files.URL + "/page"}},
		"empty file part":    []any{map[string]any{"type": "file", "file": map[string]any{}}}} {
		if _, err := read(cfg, body, false); err == nil {
			t.Errorf("%s unexpectedly succeeded", what)
		}
	}
	// Private network URLs are blocked unless PrivateURLs is enabled.
	_, err = read(base, []any{map[string]any{"type": "image_url", "image_url": files.URL + "/cat.png"}}, false)
	if refused, ok := errors.AsType[*failure](err); !ok || refused.Code != "invalid_file_url" {
		t.Errorf("private network image returned %v", err)
	}
}
