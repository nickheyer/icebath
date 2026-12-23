package tokenizers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	tokenizersconfig "github.com/lotekrelay/icebath/v2/internal/tokenizers/config"
)

func hubFixture(t *testing.T, handler http.HandlerFunc) (*Tokenizers, *config.Config) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	pk := packages.New(cfg)
	host := New(cfg, pk, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(tokenizersconfig.Fetch, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(tokenizersconfig.Hub, srv.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return host, cfg
}

func TestFailedHubRefreshKeepsOldSnapshotIntact(t *testing.T) {
	const repo = "vendor-a/model-a"
	const oldCommit = "1111111111111111111111111111111111111111"
	const newCommit = "2222222222222222222222222222222222222222"

	oldTok := []byte(`{"model":{"type":"WordLevel","vocab":{"old":0},"unk_token":"old"}}`)
	oldCfg := []byte(`{"add_bos_token":false}`)
	newTok := []byte(`{"model":{"type":"WordLevel","vocab":{"new":0},"unk_token":"new"}}`)
	newCfg := []byte(`{"add_bos_token":true}`)

	badSecond := true
	host, cfg := hubFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/" + repo + "/revision/main":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":  repo,
				"sha": newCommit,
				"siblings": []map[string]any{
					{"rfilename": "tokenizer.json", "blobId": blobID(newTok), "size": len(newTok)},
					{"rfilename": "tokenizer_config.json", "blobId": blobID(newCfg), "size": len(newCfg)},
				},
			})
		case "/" + repo + "/resolve/" + newCommit + "/tokenizer.json":
			_, _ = w.Write(newTok)
		case "/" + repo + "/resolve/" + newCommit + "/tokenizer_config.json":
			if badSecond {
				// Return mismatched bytes so blob checksum verification fails after tokenizer.json succeeded.
				_, _ = w.Write([]byte(`{"corrupt":true}`))
				return
			}
			_, _ = w.Write(newCfg)
		default:
			http.NotFound(w, r)
		}
	})

	folder := host.hubFolder(repo, "main")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "tokenizer.json"), oldTok, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "tokenizer_config.json"), oldCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	oldRec := record{
		Name: repo, Kind: kindHub, Repo: repo, Revision: "main", Commit: oldCommit,
		Files: map[string]keptFile{
			"tokenizer.json":        {SHA256: digest(oldTok), Size: int64(len(oldTok))},
			"tokenizer_config.json": {SHA256: digest(oldCfg), Size: int64(len(oldCfg))},
		},
		Fetched: time.Now().Add(-2 * refreshAfter),
	}
	if err := writeRecord(folder, oldRec); err != nil {
		t.Fatal(err)
	}

	got, err := host.hub(agreedTo(context.Background()), cfg, repo, "main", false)
	if err != nil {
		t.Fatalf("hub() on failed refresh returned error %v, want cached folder fallback", err)
	}
	if got != folder {
		t.Fatalf("hub() = %q, want %q", got, folder)
	}
	// Every file and the metadata record must still belong to the old commit, with no leftover staging directories.
	if data, err := os.ReadFile(filepath.Join(folder, "tokenizer.json")); err != nil || string(data) != string(oldTok) {
		t.Fatalf("tokenizer.json changed after failed refresh: %q (err=%v)", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(folder, "tokenizer_config.json")); err != nil || string(data) != string(oldCfg) {
		t.Fatalf("tokenizer_config.json changed after failed refresh: %q (err=%v)", string(data), err)
	}
	kept, err := readRecord(folder)
	if err != nil || kept.Commit != oldCommit {
		t.Fatalf("record after failed refresh = %+v (err=%v), want commit %s", kept, err, oldCommit)
	}
	host.checks.mu.Lock()
	look := host.checks.looked[folder]
	host.checks.mu.Unlock()
	if look.whole {
		t.Fatal("failed refresh left looked[folder].whole = true")
	}
	entries, err := os.ReadDir(filepath.Dir(folder))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".fetch-") || strings.Contains(entry.Name(), ".old-") {
			t.Fatalf("leftover temporary directory %q after failed refresh", entry.Name())
		}
	}

	// Once the second file serves valid bytes, refresh swaps in the new snapshot cleanly and marks looked whole.
	badSecond = false
	got, err = host.hub(agreedTo(context.Background()), cfg, repo, "main", false)
	if err != nil || got != folder {
		t.Fatalf("hub() on valid refresh = (%q, %v), want (%q, nil)", got, err, folder)
	}
	if data, err := os.ReadFile(filepath.Join(folder, "tokenizer.json")); err != nil || string(data) != string(newTok) {
		t.Fatalf("tokenizer.json after refresh = %q (err=%v), want new snapshot", string(data), err)
	}
	kept, err = readRecord(folder)
	if err != nil || kept.Commit != newCommit {
		t.Fatalf("record after refresh = %+v (err=%v), want commit %s", kept, err, newCommit)
	}
	host.checks.mu.Lock()
	look = host.checks.looked[folder]
	host.checks.mu.Unlock()
	if !look.whole {
		t.Fatal("successful refresh did not mark looked[folder].whole = true")
	}
}
