package debug

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

func testDebug(t *testing.T) (*config.Config, *Debug) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	st := status.New(cfg)
	d := New(cfg, st)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg, d
}

func TestShareClaimsTokenAcrossConcurrentUploads(t *testing.T) {
	cfg, d := testDebug(t)
	var uploads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	d.Register(Service{
		Name:  "testpaste",
		Title: "TestPaste",
		Site:  "paste.test",
		Upload: func(context.Context, *http.Client, string, time.Duration) (string, error) {
			uploads.Add(1)
			once.Do(func() { close(started) })
			<-release
			return "https://paste.test/1", nil
		},
	})
	d.keep(Bundle{
		Token:   "tok-concurrent",
		Made:    time.Now(),
		Profile: "default",
		Parts:   []Part{{Title: "Report", Text: "hello"}},
	})

	type result struct {
		shared Shared
		err    error
	}
	first := make(chan result, 1)
	go func() {
		shared, err := d.Share(t.Context(), cfg, "tok-concurrent")
		first <- result{shared: shared, err: err}
	}()

	<-started
	if _, err := d.Share(t.Context(), cfg, "tok-concurrent"); !errors.Is(err, ErrSharing) {
		t.Fatalf("second Share error = %v, want ErrSharing", err)
	}
	close(release)

	got := <-first
	if got.err != nil {
		t.Fatalf("first Share failed: %v", got.err)
	}
	if uploads.Load() != 1 {
		t.Fatalf("upload count = %d, want 1", uploads.Load())
	}
	if len(got.shared.Links) != 1 || got.shared.Links[0].Address != "https://paste.test/1" {
		t.Fatalf("shared links = %+v", got.shared.Links)
	}

	if _, err := d.Share(t.Context(), cfg, "tok-concurrent"); !errors.Is(err, ErrExpired) {
		t.Fatalf("third Share error = %v, want ErrExpired", err)
	}
	if uploads.Load() != 1 {
		t.Fatalf("upload count after third Share = %d, want 1", uploads.Load())
	}
}

func TestShareReleasesClaimWhenUploadFails(t *testing.T) {
	cfg, d := testDebug(t)
	var attempts atomic.Int32
	d.Register(Service{
		Name:  "flaky",
		Title: "Flaky",
		Site:  "flaky.test",
		Upload: func(context.Context, *http.Client, string, time.Duration) (string, error) {
			if attempts.Add(1) == 1 {
				return "", errors.New("service rejected report")
			}
			return "https://flaky.test/2", nil
		},
	})
	d.keep(Bundle{
		Token:   "tok-retry",
		Made:    time.Now(),
		Profile: "default",
		Parts:   []Part{{Title: "Report", Text: "hello"}},
	})

	if _, err := d.Share(t.Context(), cfg, "tok-retry"); err == nil {
		t.Fatal("first Share unexpectedly succeeded")
	} else if errors.Is(err, ErrSharing) || errors.Is(err, ErrExpired) {
		t.Fatalf("first Share returned %v, want upload rejection error", err)
	}

	shared, err := d.Share(t.Context(), cfg, "tok-retry")
	if err != nil {
		t.Fatalf("retry Share failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("upload attempts = %d, want 2", attempts.Load())
	}
	if len(shared.Links) != 1 || shared.Links[0].Address != "https://flaky.test/2" {
		t.Fatalf("shared links = %+v", shared.Links)
	}
}

func TestClaimPrunesExpiredBundlesUnlessSharing(t *testing.T) {
	_, d := testDebug(t)
	old := time.Now().Add(-keptFor - time.Minute)
	d.mu.Lock()
	d.bundles["old-idle"] = Bundle{Token: "old-idle", Made: old}
	d.bundles["old-sharing"] = Bundle{Token: "old-sharing", Made: old, sharing: true}
	d.bundles["fresh"] = Bundle{Token: "fresh", Made: time.Now()}
	d.mu.Unlock()

	if _, err := d.claim("fresh"); err != nil {
		t.Fatalf("claim(fresh) = %v, want nil", err)
	}
	d.mu.Lock()
	_, hasIdle := d.bundles["old-idle"]
	_, hasSharing := d.bundles["old-sharing"]
	d.mu.Unlock()

	if hasIdle {
		t.Fatal("expired idle bundle was not pruned by claim")
	}
	if !hasSharing {
		t.Fatal("expired in-flight bundle was pruned while still sharing")
	}
	if _, err := d.claim("old-sharing"); !errors.Is(err, ErrSharing) {
		t.Fatalf("claim(old-sharing) = %v, want ErrSharing", err)
	}
}
