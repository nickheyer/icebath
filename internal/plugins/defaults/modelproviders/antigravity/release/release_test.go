package release

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func binaryZip(t *testing.T, changelist string) []byte {
	t.Helper()
	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	other, _ := writer.Create("Antigravity.app/Contents/Resources/bin/helper")
	fmt.Fprint(other, "changelist 9999999999 with baseline 1 in a mint client based on //depot/branches/antigravity_web_release_branch/1")
	file, err := writer.Create("Antigravity.app/Contents/Resources/bin/language_server")
	if err != nil {
		t.Fatal(err)
	}
	// The stamp crosses a scan-buffer boundary, and another binary carries a different stamp.
	io.WriteString(file, strings.Repeat("x", (128<<10)-12))
	if changelist != "" {
		fmt.Fprintf(file, "changelist %s with baseline 1 in a mint client based on //depot/branches/antigravity_web_release_branch/1", changelist)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestDiscoveryReadsTheManifestAndTheLanguageServersStamp(t *testing.T) {
	archive := binaryZip(t, "2000000000")
	version, artifact, failRanges := "3.0.0", "build-a", false
	var distributionMu sync.Mutex
	var rangeCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		distributionMu.Lock()
		defer distributionMu.Unlock()
		if r.URL.Path == "/manifest" {
			fmt.Fprintf(w, "version: %s\nfiles:\n  - url: https://storage.googleapis.com/antigravity-public/antigravity-hub/%s-%s/darwin-arm/Antigravity.zip\n    size: %d\n", version, version, artifact, len(archive))
			return
		}
		rangeCalls.Add(1)
		if r.Header.Get("Range") == "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("archive fetch did not request an unencoded byte range")
		}
		if failRanges {
			w.Write(archive) // A server ignoring Range must not trigger a whole-archive download.
			return
		}
		http.ServeContent(w, r, "Antigravity.zip", time.Time{}, bytes.NewReader(archive))
	}))
	defer server.Close()
	local, _ := url.Parse(server.URL)
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		copy := req.Clone(req.Context())
		copy.URL.Scheme, copy.URL.Host = local.Scheme, local.Host
		return server.Client().Transport.RoundTrip(copy)
	})}
	ctx := context.Background()
	found, err := discover(ctx, client, server.URL+"/manifest", snapshot{Identity: fallback()})
	if err != nil || found.Identity != (Identity{"3.0.0", "2000000000"}) {
		t.Fatalf("discovery returned %+v, %v", found, err)
	}
	before := rangeCalls.Load()
	if _, err := discover(ctx, client, server.URL+"/manifest", found); err != nil || rangeCalls.Load() != before {
		t.Fatalf("an unchanged artifact was downloaded again: %v", err)
	}
	distributionMu.Lock()
	artifact = "build-b"
	archive = binaryZip(t, "2000000001")
	distributionMu.Unlock()
	rebuilt, err := discover(ctx, client, server.URL+"/manifest", found)
	if err != nil || rebuilt.Changelist != "2000000001" || rebuilt.Version != found.Version {
		t.Fatalf("a rebuilt release was not discovered: %+v, %v", rebuilt, err)
	}
	distributionMu.Lock()
	version = "3.1.0"
	archive = binaryZip(t, "")
	distributionMu.Unlock()
	if _, err := discover(ctx, client, server.URL+"/manifest", rebuilt); err == nil {
		t.Fatal("an unstamped language server borrowed another binary's changelist")
	}
	distributionMu.Lock()
	archive = binaryZip(t, "2000000002")
	failRanges = true
	distributionMu.Unlock()
	if _, err := discover(ctx, client, server.URL+"/manifest", rebuilt); err == nil {
		t.Fatal("an ignored Range header was accepted")
	}
	distributionMu.Lock()
	failRanges = false
	version = "2.38.0"
	distributionMu.Unlock()
	if got, err := discover(ctx, client, server.URL+"/manifest", rebuilt); err != nil || got.Identity != rebuilt.Identity {
		t.Fatalf("a stale manifest downgraded the identity: %+v, %v", got, err)
	}
}

func TestFailedUpdatesKeepTheCompleteCachedIdentityAcrossRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "release.json")
	var calls int
	broken := false
	resolver := cache{fetch: func(context.Context, httpx.Env, string, snapshot) (snapshot, error) {
		calls++
		if broken {
			return snapshot{}, errors.New("new release has no readable stamp")
		}
		return snapshot{Identity: Identity{"3.0.0", "2000000000"}, Artifact: "release-a"}, nil
	}}
	want := Identity{"3.0.0", "2000000000"}
	if got := resolver.latest(context.Background(), nil, path, "manifest"); got != want {
		t.Fatal(got)
	}
	resolver.latest(context.Background(), nil, path, "manifest")
	if calls != 1 {
		t.Fatal("a fresh cache triggered discovery")
	}
	resolver.next = time.Time{}
	broken = true
	if got := resolver.latest(context.Background(), nil, path, "manifest"); got != want {
		t.Fatalf("an incomplete update replaced a good pair: %+v", got)
	}
	resolver.latest(context.Background(), nil, path, "manifest")
	if calls != 2 {
		t.Fatal("a failed refresh was retried without backoff")
	}
	restarted := cache{fetch: resolver.fetch}
	if got := restarted.latest(context.Background(), nil, path, "manifest"); got != want || calls != 2 {
		t.Fatalf("restart lost the cached release: %+v, calls %d", got, calls)
	}
	restarted.next = time.Time{}
	if got := restarted.latest(context.Background(), nil, path, "manifest"); got != want {
		t.Fatalf("an offline restart lost the last successful identity: %+v", got)
	}
}

func TestConcurrentDiscoveryIsSharedAndWaitingCanBeCanceled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "release.json")
	started, finish := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	resolver := cache{fetch: func(ctx context.Context, _ httpx.Env, _ string, _ snapshot) (snapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-finish:
			return snapshot{Identity: Identity{"3.0.0", "2000000000"}}, nil
		case <-ctx.Done():
			return snapshot{}, ctx.Err()
		}
	}}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			got := resolver.latest(context.Background(), nil, path, "manifest")
			if got != (Identity{"3.0.0", "2000000000"}) {
				t.Errorf("concurrent request used %+v", got)
			}
		})
	}
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := resolver.latest(ctx, nil, path, "manifest"); got != fallback() {
		t.Errorf("canceled waiter returned %+v", got)
	}
	close(finish)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("started %d concurrent discoveries", calls.Load())
	}
}

func TestManifestRejectsInvalidVersionsAndUnofficialArtifacts(t *testing.T) {
	for _, manifest := range []string{
		"version: not-a-version\n",
		"version: 3.0.0\nfiles:\n  - url: https://example.com/Antigravity.zip\n    size: 123\n",
		"version: 3.0.0\nfiles:\n  - url: https://storage.googleapis.com/antigravity-public/antigravity-hub/2.38.0-build/darwin-arm/Antigravity.zip\n    size: 123\n",
		strings.Repeat("x", (64<<10)+1),
	} {
		requests := 0
		client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(manifest)), Header: http.Header{}}, nil
		})}
		if _, err := discover(context.Background(), client, "https://example.com/manifest", snapshot{Identity: fallback()}); err == nil {
			t.Fatal("an invalid manifest was accepted")
		}
		if requests != 1 {
			t.Fatal("an invalid manifest triggered an artifact download")
		}
	}
}

func TestOfficialRelease(t *testing.T) {
	if os.Getenv("ICEBATH_TEST_ANTIGRAVITY_RELEASE") != "1" {
		t.Skip("set ICEBATH_TEST_ANTIGRAVITY_RELEASE=1 to exercise Google's public distribution")
	}
	ctx, cancel := context.WithTimeout(context.Background(), fetchWait)
	defer cancel()
	got, err := discover(ctx, httpx.Client(os.Getenv, fetchWait), antigravityconfig.ReleaseManifest, snapshot{Identity: fallback()})
	if err != nil || !valid(got.Identity) || got.Artifact == "" {
		t.Fatalf("official discovery: %+v, %v", got, err)
	}
	t.Logf("Discovered version %s, changelist %s", got.Version, got.Changelist)
}
