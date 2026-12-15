package osv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestScreenChecksEveryPackageInOneBatch(t *testing.T) {
	var batchCalls, queryCalls, batchSize atomic.Int32
	var queried []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			batchCalls.Add(1)
			var req struct {
				Queries []question `json:"queries"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			batchSize.Store(int32(len(req.Queries)))
			results := make([]map[string]any, len(req.Queries))
			for i, q := range req.Queries {
				if q.Package.Name == "bad-pkg" {
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "MAL-0041"}}}
				} else {
					results[i] = map[string]any{}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case "/query":
			queryCalls.Add(1)
			var req question
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			queried = append(queried, req.Package.Name)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"vulns": []map[string]any{{"id": "MAL-0041", "summary": "credential stealer"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	named := make([]Named, 0, 41)
	for i := range 40 {
		named = append(named, Named{Launcher: "npx", Ecosystem: "npm", Token: fmt.Sprintf("clean-%02d", i)})
	}
	named = append(named, Named{Launcher: "npx", Ecosystem: "npm", Token: "bad-pkg"})

	got := Screen(context.Background(), cfg, named)
	if batchCalls.Load() != 1 || batchSize.Load() != 41 {
		t.Fatalf("batch calls=%d size=%d, want 1 call with 41 queries", batchCalls.Load(), batchSize.Load())
	}
	if queryCalls.Load() != 1 {
		t.Fatalf("single /query calls = %d, want 1", queryCalls.Load())
	}
	if len(queried) != 1 || queried[0] != "bad-pkg" {
		t.Fatalf("single queried = %v, want [bad-pkg]", queried)
	}
	if len(got) != 1 || !strings.Contains(got[40], "bad-pkg") || !strings.Contains(got[40], "MAL-0041") {
		t.Fatalf("Screen result = %v, want only index 40 naming bad-pkg and MAL-0041", got)
	}

	// Second call should be served completely from the profile cache.
	got2 := Screen(context.Background(), cfg, named)
	if batchCalls.Load() != 1 || queryCalls.Load() != 1 {
		t.Fatalf("second Screen made HTTP calls (batch=%d, query=%d), want cached", batchCalls.Load(), queryCalls.Load())
	}
	if got2[40] != got[40] || len(got2) != 1 {
		t.Fatalf("cached Screen = %v, want %v", got2, got)
	}
}

func TestScreenFallsBackToSingleQueries(t *testing.T) {
	var seen sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			http.NotFound(w, r)
		case "/query":
			var req question
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			seen.Store(req.Package.Name, true)
			if req.Package.Name == "flagged-pkg" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"vulns": []map[string]any{{"id": "MAL-0009", "summary": "trojan"}},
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
	named := []Named{
		{Launcher: "npx", Ecosystem: "npm", Token: "clean-a"},
		{Launcher: "npx", Ecosystem: "npm", Token: "flagged-pkg"},
		{Launcher: "npx", Ecosystem: "npm", Token: "clean-b"},
	}
	got := Screen(context.Background(), cfg, named)
	if len(got) != 1 || !strings.Contains(got[1], "MAL-0009") {
		t.Fatalf("Screen fallback result = %v, want flagged index 1", got)
	}
	for _, pkg := range []string{"clean-a", "flagged-pkg", "clean-b"} {
		if _, ok := seen.Load(pkg); !ok {
			t.Errorf("package %q was not queried via /query fallback", pkg)
		}
	}
}

func TestScreenBlocksAndCachesWhenSummaryLookupFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"vulns": []map[string]any{{"id": "MAL-0001"}}}},
			})
		case "/query":
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))

	cfg := testOSVConfig(t, srv.URL+"/query")
	named := []Named{{Launcher: "uvx", Ecosystem: "PyPI", Token: "bad-summary"}}
	first := Screen(context.Background(), cfg, named)
	if !strings.Contains(first[0], "MAL-0001") {
		t.Fatalf("first Screen = %v, want block naming MAL-0001", first)
	}

	// Closing the server verifies the fallback block was cached for subsequent offline calls.
	srv.Close()
	second := Screen(context.Background(), cfg, named)
	if second[0] != first[0] {
		t.Fatalf("cached offline Screen = %q, want %q", second[0], first[0])
	}
}

func TestLaunchScreensEveryPackage(t *testing.T) {
	var batchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			batchCalls.Add(1)
			var req struct {
				Queries []question `json:"queries"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			results := make([]map[string]any, len(req.Queries))
			for i, q := range req.Queries {
				if q.Package.Name == "evil-mal" {
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "MAL-0077"}}}
				} else {
					results[i] = map[string]any{}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case "/query":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"vulns": []map[string]any{{"id": "MAL-0077", "summary": "bad package"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	msg := Launch(context.Background(), cfg, "uvx", []string{"--from", "good", "--with", "evil-mal", "tool"})
	if batchCalls.Load() != 1 {
		t.Fatalf("batch calls = %d, want 1", batchCalls.Load())
	}
	if !strings.Contains(msg, "evil-mal") || !strings.Contains(msg, "MAL-0077") {
		t.Fatalf("Launch = %q, want block naming evil-mal and MAL-0077", msg)
	}
}

func TestLaunchJudgesAllPackagesWithOneRequest(t *testing.T) {
	var batchCalls, batchLen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/querybatch":
			batchCalls.Add(1)
			var req struct {
				Queries []question `json:"queries"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			batchLen.Store(int32(len(req.Queries)))
			results := make([]map[string]any, len(req.Queries))
			for i := range results {
				results[i] = map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case "/query":
			t.Errorf("unexpected /query call for clean packages")
			http.Error(w, "unexpected", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	args := []string{"--from", "pkg-a", "--with", "pkg-b", "--with", "pkg-c", "tool"}
	if msg := Launch(context.Background(), cfg, "uvx", args); msg != "" {
		t.Fatalf("Launch = %q, want empty", msg)
	}
	if batchCalls.Load() != 1 || batchLen.Load() != 3 {
		t.Fatalf("batch calls=%d queries=%d, want 1/3", batchCalls.Load(), batchLen.Load())
	}
	if msg := Launch(context.Background(), cfg, "uvx", args); msg != "" {
		t.Fatalf("second Launch = %q, want empty", msg)
	}
	if batchCalls.Load() != 1 {
		t.Fatalf("second Launch made %d batch calls, want 1 (cached)", batchCalls.Load())
	}
}

func TestLaunchReturnsTheFirstFlaggedPackage(t *testing.T) {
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
				case "pkg-b":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "MAL-0002"}}}
				case "pkg-c":
					results[i] = map[string]any{"vulns": []map[string]any{{"id": "MAL-0003"}}}
				default:
					results[i] = map[string]any{}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case "/query":
			var req question
			_ = json.NewDecoder(r.Body).Decode(&req)
			id := "MAL-0003"
			if req.Package.Name == "pkg-b" {
				id = "MAL-0002"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"vulns": []map[string]any{{"id": id, "summary": "flagged " + req.Package.Name}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	msg := Launch(context.Background(), cfg, "uvx", []string{"--from", "pkg-a", "--with", "pkg-b", "--with", "pkg-c", "tool"})
	if !strings.Contains(msg, "pkg-b") || !strings.Contains(msg, "MAL-0002") {
		t.Fatalf("Launch = %q, want first flagged package pkg-b (MAL-0002)", msg)
	}
}

func TestLaunchStopsAtItsDeadline(t *testing.T) {
	slowServer := func(t *testing.T) (*httptest.Server, chan struct{}, chan struct{}) {
		t.Helper()
		arrived := make(chan struct{}, 1)
		cancelled := make(chan struct{}, 1)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Drain the request body so net/http starts monitoring the connection for client disconnect.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case arrived <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				select {
				case cancelled <- struct{}{}:
				default:
				}
			case <-release:
			}
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})
		return srv, arrived, cancelled
	}

	t.Run("stops at launch deadline", func(t *testing.T) {
		prev := launchWait
		launchWait = 150 * time.Millisecond
		t.Cleanup(func() { launchWait = prev })

		srv, arrived, cancelled := slowServer(t)
		cfg := testOSVConfig(t, srv.URL+"/query")
		done := make(chan string, 1)
		go func() {
			done <- Launch(context.Background(), cfg, "npx", []string{"pkg-slow-deadline"})
		}()

		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("OSV request never reached test server")
		}
		select {
		case msg := <-done:
			if msg != "" {
				t.Fatalf("timed-out Launch = %q, want empty", msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Launch did not stop at its deadline")
		}
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("server request context was not cancelled at launch deadline")
		}
	})

	t.Run("stops on caller cancellation", func(t *testing.T) {
		srv, arrived, cancelled := slowServer(t)
		cfg := testOSVConfig(t, srv.URL+"/query")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan string, 1)
		go func() {
			done <- Launch(ctx, cfg, "npx", []string{"pkg-slow-cancel"})
		}()

		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("OSV request never reached test server")
		}
		cancel()

		select {
		case msg := <-done:
			if msg != "" {
				t.Fatalf("cancelled Launch = %q, want empty", msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Launch did not stop after context cancellation")
		}
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("server request context was not cancelled")
		}
	})
}
