package memory

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	retaindbconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/retaindb/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

func testService(t *testing.T, handler http.HandlerFunc) (*service, *config.Config) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	memoryconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	retaindbconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(retaindbconfig.BaseURL, srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(retaindbconfig.APIKey, "test-token"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &service{cfg: cfg, client: srv.Client(), ready: map[string]string{}}, cfg
}

func TestDoRejectsOversizedJSONReply(t *testing.T) {
	s, _ := testService(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		chunk := bytes.Repeat([]byte("a"), 64<<10)
		// Send more than maxReply (8 MiB) so the client stops at limit+1 and reports an error.
		for written := 0; written <= maxReply+len(chunk); written += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	_, err := s.do(context.Background(), http.MethodGet, "/v1/memory/profile/default", nil, nil, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "RetainDB sent a reply larger than") {
		t.Fatalf("do() error = %v, want oversized reply error", err)
	}
}

func TestReadFileTruncatesOversizedContentWithoutError(t *testing.T) {
	s, _ := testService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files/f1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"file":{"id":"f1","rdb_uri":"rdb://f1","name":"notes.txt","mime_type":"text/plain"}}`))
		case "/v1/files/f1/content":
			w.Header().Set("Content-Type", "text/plain")
			// Write 4-byte runes well past readChars*4+1 to verify both byte-cap truncation and UTF-8 boundary trimming.
			chunk := []byte(strings.Repeat("😀", 1024))
			for range 64 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	})
	got, err := s.readFile(context.Background(), "f1")
	if err != nil {
		t.Fatalf("readFile() error = %v", err)
	}
	fields, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("readFile() type = %T, want map[string]any", got)
	}
	if truncated, _ := fields["truncated"].(bool); !truncated {
		t.Fatalf("readFile() truncated = %v, want true", fields["truncated"])
	}
	content, _ := fields["content"].(string)
	if !utf8.ValidString(content) || utf8.RuneCountInString(content) != readChars {
		t.Fatalf("content valid=%t runes=%d, want %d", utf8.ValidString(content), utf8.RuneCountInString(content), readChars)
	}
}

func TestUploadStreamsFileAndRefusesOversizedFiles(t *testing.T) {
	var gotPath, gotScope, gotBody string
	s, cfg := testService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/files" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotPath = r.FormValue("path")
		gotScope = r.FormValue("scope")
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		data, _ := io.ReadAll(f)
		gotBody = string(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"file":{"id":"up1"}}`))
	})
	dir := t.TempDir()
	small := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(small, []byte("hello streamed upload"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := &tools.Call{Env: &tools.Env{Config: cfg, Cwd: dir}, Args: map[string]any{"local_path": small, "remote_path": "/docs/sample.txt"}}
	res, err := s.upload(context.Background(), call)
	if err != nil {
		t.Fatalf("upload(small) error = %v", err)
	}
	if gotPath != "/docs/sample.txt" || gotScope != "PROJECT" || gotBody != "hello streamed upload" {
		t.Fatalf("uploaded path=%q scope=%q body=%q", gotPath, gotScope, gotBody)
	}
	if fields, _ := res.(map[string]any); fields["file"] == nil {
		t.Fatalf("upload(small) result = %+v", res)
	}

	// Refuse files larger than maxUpload (100 MiB) before sending any request.
	big := filepath.Join(dir, "huge.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxUpload + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	bigCall := &tools.Call{Env: &tools.Env{Config: cfg, Cwd: dir}, Args: map[string]any{"local_path": big}}
	bigRes, err := s.upload(context.Background(), bigCall)
	if err != nil {
		t.Fatalf("upload(big) error = %v", err)
	}
	if fields, _ := bigRes.(map[string]any); !strings.Contains(text(fields["error"]), "upload limit") {
		t.Fatalf("upload(big) = %+v, want upload limit error", bigRes)
	}
}

// TestCallsThatNameOnlyAnIDHideIt verifies that a call naming its target by an internal ID alone has an empty subject on clients, so a
// label never previews a memory or file ID, while a call with its own words keeps them as its subject.
func TestCallsThatNameOnlyAnIDHideIt(t *testing.T) {
	opaque := map[string]bool{Forget: true, Read: true, Ingest: true, Delete: true}
	for _, def := range defs() {
		shown := def.ShownArguments(nil, `{"memory_id":"mem-a","file_id":"file-a"}`)
		subject := def.SubjectOf(shown)
		switch {
		case opaque[def.Name] && (subject != "" || strings.Contains(shown, "mem-a") || strings.Contains(shown, "file-a")):
			t.Errorf("%s shows %q with subject %q, want the IDs left out", def.Name, shown, subject)
		case !opaque[def.Name] && def.Shown != nil:
			t.Errorf("%s hides arguments, although its target is not an internal ID", def.Name)
		}
	}
	for _, def := range defs() {
		if def.Name == Search {
			if subject := def.SubjectOf(def.ShownArguments(nil, `{"query":"words-a"}`)); subject != "words-a" {
				t.Errorf("%s subject = %q, want the query", def.Name, subject)
			}
		}
	}
}

// TestEveryToolDeclaresWhatItsResultHolds verifies that every RetainDB tool declares the JSON Schema for its result, with the failure
// fields any result can carry and the fields a client reads from each result kind.
func TestEveryToolDeclaresWhatItsResultHolds(t *testing.T) {
	want := map[string][]string{Profile: {"memories"}, Search: {"results"}, Context: {"profile", "relevant", "message"},
		Upload: {"file", "ingest"}, Files: {"files"}, Read: {"file_id", "name", "content", "note", "truncated"}}
	for _, def := range defs() {
		properties, _ := def.Returns["properties"].(map[string]any)
		if def.Returns["type"] != "object" || properties["error"] == nil || properties["text"] == nil {
			t.Errorf("%s Returns = %v, want an object with the failure fields", def.Name, def.Returns)
		}
		for _, field := range want[def.Name] {
			if properties[field] == nil {
				t.Errorf("%s Returns lacks %s", def.Name, field)
			}
		}
	}
}
