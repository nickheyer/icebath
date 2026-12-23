package osv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func TestBatchRejectsShortAnswer(t *testing.T) {
	var queryCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			// Return only one result for two queries.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{}},
			})
		case "/query":
			queryCalls.Add(1)
			var req question
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Package.Name == "second-bad" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"vulns": []map[string]any{{"id": "MAL-0055", "summary": "bad"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	if _, err := Audit(context.Background(), cfg, []Package{
		{Ecosystem: "npm", Name: "first-ok", Version: "1.0.0"},
		{Ecosystem: "npm", Name: "second-bad", Version: "1.0.0"},
	}); err == nil {
		t.Fatal("Audit succeeded on short batch response, want error")
	}

	got := Screen(context.Background(), cfg, []Named{
		{Launcher: "npx", Ecosystem: "npm", Token: "first-ok"},
		{Launcher: "npx", Ecosystem: "npm", Token: "second-bad"},
	})
	if queryCalls.Load() != 2 {
		t.Fatalf("Screen fallback /query calls = %d, want 2", queryCalls.Load())
	}
	if !strings.Contains(got[1], "MAL-0055") {
		t.Fatalf("Screen fallback = %v, want index 1 blocked with MAL-0055", got)
	}
}

func TestAuditFixesWithdrawnAndCacheVersion(t *testing.T) {
	var withdrawnFetches atomic.Int32
	commitHash := strings.Repeat("a", 40)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			var req struct {
				Queries []question `json:"queries"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			results := make([]map[string]any, len(req.Queries))
			for i, q := range req.Queries {
				switch q.Package.Name {
				case "foo-bar", "other":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "GHSA-multi"}}}
				case "branched":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "GHSA-lines"}}}
				case "postrel":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "GHSA-post"}}}
				case "retracted":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "GHSA-withdrawn"}}}
				case "unfetchable":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "GHSA-missing"}}}
				default:
					results[i] = map[string]any{}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case "/vulns/GHSA-multi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "GHSA-multi",
				"summary": "multi-package issue",
				"affected": []map[string]any{
					{
						"package": map[string]any{"ecosystem": "PyPI", "name": "Foo_Bar"},
						"ranges": []map[string]any{
							{"type": "ECOSYSTEM", "events": []map[string]string{{"introduced": "0"}, {"fixed": "1.4.2"}}},
							{"type": "GIT", "events": []map[string]string{{"introduced": "0"}, {"fixed": commitHash}}},
						},
					},
					{
						"package": map[string]any{"ecosystem": "npm", "name": "other"},
						"ranges": []map[string]any{
							{"type": "SEMVER", "events": []map[string]string{{"introduced": "0"}, {"fixed": "9.9.9"}}},
						},
					},
				},
			})
		case "/vulns/GHSA-lines":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "GHSA-lines",
				"summary": "multi-branch fix",
				"affected": []map[string]any{
					{
						"package": map[string]any{"ecosystem": "npm", "name": "branched"},
						"ranges": []map[string]any{
							{"type": "SEMVER", "events": []map[string]string{{"introduced": "1.0.0"}, {"fixed": "1.4.2"}}},
							{"type": "SEMVER", "events": []map[string]string{{"introduced": "2.0.0"}, {"fixed": "2.3.1"}}},
						},
					},
				},
			})
		case "/vulns/GHSA-post":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "GHSA-post",
				"summary": "post-release fix",
				"affected": []map[string]any{
					{
						"package": map[string]any{"ecosystem": "PyPI", "name": "postrel"},
						"ranges": []map[string]any{
							{"type": "ECOSYSTEM", "events": []map[string]string{{"introduced": "0"}, {"fixed": "1.0.post1"}}},
						},
					},
				},
			})
		case "/vulns/GHSA-withdrawn":
			withdrawnFetches.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "GHSA-withdrawn",
				"summary":   "withdrawn advisory",
				"withdrawn": "2026-01-01T00:00:00Z",
			})
		case "/vulns/GHSA-missing":
			http.Error(w, "unavailable", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")

	// Seed an outdated v1 cache file to confirm Audit ignores it and writes v2 without a "fixed" field.
	cacheFile := shelfPath(cfg)
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o700); err != nil {
		t.Fatal(err)
	}
	v1 := `{"version":1,"entries":{"GHSA-multi":{"expiry":9999999999,"advisory":{"id":"GHSA-multi","fixed":["stale"]}}}}`
	if err := os.WriteFile(cacheFile, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}

	pkgs := []Package{
		{Ecosystem: "PyPI", Name: "foo-bar", Version: "1.0.0"},
		{Ecosystem: "npm", Name: "other", Version: "1.0.0"},
		{Ecosystem: "npm", Name: "branched", Version: "2.1.0"},
		{Ecosystem: "npm", Name: "branched", Version: "1.2.0"},
		{Ecosystem: "npm", Name: "branched", Version: "3.0.0"},
		{Ecosystem: "PyPI", Name: "postrel", Version: "1.0"},
		{Ecosystem: "npm", Name: "retracted", Version: "1.0.0"},
		{Ecosystem: "npm", Name: "unfetchable", Version: "1.0.0"},
	}
	got, err := Audit(context.Background(), cfg, pkgs)
	if err != nil {
		t.Fatalf("Audit = %v", err)
	}

	// PyPI foo-bar gets only 1.4.2 (no GIT commit hash, no npm 9.9.9).
	if len(got[0]) != 1 || !slices.Equal(got[0][0].Fixed, []string{"1.4.2"}) {
		t.Fatalf("foo-bar Fixed = %v, want [1.4.2]", got[0])
	}
	// npm other gets 9.9.9.
	if len(got[1]) != 1 || !slices.Equal(got[1][0].Fixed, []string{"9.9.9"}) {
		t.Fatalf("other Fixed = %v, want [9.9.9]", got[1])
	}
	// Branched release lines filter fixes newer than installed version.
	if len(got[2]) != 1 || !slices.Equal(got[2][0].Fixed, []string{"2.3.1"}) {
		t.Fatalf("branched 2.1.0 Fixed = %v, want [2.3.1]", got[2])
	}
	if len(got[3]) != 1 || !slices.Equal(got[3][0].Fixed, []string{"1.4.2", "2.3.1"}) {
		t.Fatalf("branched 1.2.0 Fixed = %v, want [1.4.2 2.3.1]", got[3])
	}
	if len(got[4]) != 1 || len(got[4][0].Fixed) != 0 {
		t.Fatalf("branched 3.0.0 Fixed = %v, want empty", got[4])
	}
	// PyPI PEP 440 post-release is newer than 1.0.
	if len(got[5]) != 1 || !slices.Equal(got[5][0].Fixed, []string{"1.0.post1"}) {
		t.Fatalf("postrel 1.0 Fixed = %v, want [1.0.post1]", got[5])
	}
	// Withdrawn advisory is omitted.
	if len(got[6]) != 0 {
		t.Fatalf("retracted advisories = %v, want omitted", got[6])
	}
	// Failed fetch still returns an ID-only advisory.
	if len(got[7]) != 1 || got[7][0].ID != "GHSA-missing" || got[7][0].Summary != "" {
		t.Fatalf("unfetchable = %v, want ID-only GHSA-missing", got[7])
	}

	// Second Audit should not refetch the withdrawn advisory because it was cached.
	if _, err := Audit(context.Background(), cfg, []Package{{Ecosystem: "npm", Name: "retracted", Version: "1.0.0"}}); err != nil {
		t.Fatalf("second Audit = %v", err)
	}
	if withdrawnFetches.Load() != 1 {
		t.Fatalf("withdrawn /vulns fetches = %d, want 1 (cached)", withdrawnFetches.Load())
	}

	// Verify disk cache was rewritten at schema version 2 without a "fixed" field.
	raw, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Version != shelfVersion {
		t.Fatalf("cache version = %d, want %d", disk.Version, shelfVersion)
	}
	if strings.Contains(string(raw), `"fixed"`) {
		t.Fatalf("cache JSON unexpectedly contains legacy \"fixed\" field: %s", raw)
	}
}

func TestBatchStopsAfterMaxPagesAndWritersSkipLockedCache(t *testing.T) {
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/querybatch" {
			http.NotFound(w, r)
			return
		}
		pages.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{"next_page_token": "more"}},
		})
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	_, err := Audit(context.Background(), cfg, []Package{{Ecosystem: "npm", Name: "endless", Version: "1.0.0"}})
	if err == nil || !strings.Contains(err.Error(), "100 pages") {
		t.Fatalf("Audit on endless pagination = %v, want 100 pages cap error", err)
	}
	if pages.Load() != maxPages {
		t.Fatalf("pagination requests = %d, want %d", pages.Load(), maxPages)
	}

	origWait := cacheLockWait
	cacheLockWait = 20 * time.Millisecond
	t.Cleanup(func() { cacheLockWait = origWait })

	dir := t.TempDir()
	shelfFile := filepath.Join(dir, "osv_advisories.json")
	release, err := fsx.Lock(context.Background(), shelfFile+".lock", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	keepRecords(shelfFile, map[string]Advisory{"GHSA-1": {ID: "GHSA-1"}}, 10, 100)
	release()
	if _, err := os.Stat(shelfFile); !os.IsNotExist(err) {
		t.Fatalf("keepRecords wrote cache while lock was held: stat err = %v", err)
	}

	checkFile := filepath.Join(dir, "osv_check.json")
	release, err = fsx.Lock(context.Background(), checkFile+".lock", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	storeAll(checkFile, map[string]answer{"npm|pkg|1.0.0": {Expiry: 100}}, 10)
	release()
	if _, err := os.Stat(checkFile); !os.IsNotExist(err) {
		t.Fatalf("storeAll wrote cache while lock was held: stat err = %v", err)
	}
}
