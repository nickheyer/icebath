package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestFileToolsDeclareTheirPreviews verifies preview settings: edits render whole, while reads and searches truncate body fields.
func TestFileToolsDeclareTheirPreviews(t *testing.T) {
	want := map[string]struct {
		whole, long     bool
		bodies, scalars []string
	}{
		ReadFile: {long: true, bodies: []string{"content"}, scalars: []string{"total_lines", "file_size", "path", "truncated", "next_offset",
			"is_binary"}},
		SearchFiles: {long: true, bodies: []string{"matches_text"}, scalars: []string{"total_count", "count", "truncated"}},
		WriteFile:   {whole: true},
		Patch:       {whole: true},
	}
	defs := (&registrant{}).Tools()
	if len(defs) != len(want) {
		t.Fatalf("got %d tools, want %d", len(defs), len(want))
	}
	for _, def := range defs {
		w, known := want[def.Name]
		if p := def.Preview; !known || p.Whole != w.whole || p.Long != w.long || !slices.Equal(p.Bodies, w.bodies) ||
			!slices.Equal(p.Scalars, w.scalars) {
			t.Errorf("%s preview = %+v, want %+v", def.Name, p, w)
		}
	}
}

type fakeWindowsDeviceEnv struct {
	cwd  string
	home string
}

func (e *fakeWindowsDeviceEnv) Execute(context.Context, string, terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{}, nil
}
func (e *fakeWindowsDeviceEnv) Cleanup(bool) error                                   { return nil }
func (e *fakeWindowsDeviceEnv) Backend() string                                      { return "device" }
func (e *fakeWindowsDeviceEnv) Cwd() string                                          { return e.cwd }
func (e *fakeWindowsDeviceEnv) SetCwd(cwd string)                                    { e.cwd = cwd }
func (e *fakeWindowsDeviceEnv) TempDir() string                                      { return "/c/Users/alice/AppData/Local/Temp" }
func (e *fakeWindowsDeviceEnv) Mount() (string, string)                              { return "", "" }
func (e *fakeWindowsDeviceEnv) SandboxHome() string                                  { return e.home }
func (e *fakeWindowsDeviceEnv) Persistent() bool                                     { return true }
func (e *fakeWindowsDeviceEnv) SessionScoped() bool                                  { return true }
func (e *fakeWindowsDeviceEnv) HostFiles() bool                                      { return false }
func (e *fakeWindowsDeviceEnv) FetchFile(context.Context, string, string, int) error { return nil }
func (e *fakeWindowsDeviceEnv) FetchRealpath(_ context.Context, remote string) string {
	return e.ShellPath(remote)
}
func (e *fakeWindowsDeviceEnv) ShellPath(p string) string {
	return bashPathFor(p, true)
}

// TestRemoteWindowsDeviceResolveEntryAndPathFormatting verifies that Windows device paths resolve without CWD corruption on any server OS.
func TestRemoteWindowsDeviceResolveEntryAndPathFormatting(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	env := &fakeWindowsDeviceEnv{cwd: "/c/Users/alice/project", home: "/c/Users/alice"}
	o := &ops{
		r:     &registrant{memory: newMemory()},
		cfg:   cfg,
		env:   env,
		host:  false,
		base:  env.cwd,
		cache: &commands{env: env, found: map[string]bool{}, ordered: map[string]*string{}},
	}
	if got, want := o.resolveEntry(`C:\Users\alice\project\pkg\item.go`), "/c/Users/alice/project/pkg/item.go"; got != want {
		t.Fatalf("resolveEntry(abs) = %q, want %q", got, want)
	}
	if got, want := o.resolveEntry(`sub\added.txt`), "/c/Users/alice/project/sub/added.txt"; got != want {
		t.Fatalf("resolveEntry(rel) = %q, want %q", got, want)
	}
	patchText := "*** Begin Patch\n*** Delete File: C:\\Users\\alice\\project\\old.txt\n*** Move File: sub\\a.txt -> C:\\Users\\alice\\project\\b.txt\n*** End Patch"
	all, _, acted, refusal := headerPaths(patchText)
	if refusal != "" {
		t.Fatalf("headerPaths refused: %s", refusal)
	}
	resolved, entry := map[string]string{}, map[string]string{}
	for _, p := range all {
		resolved[p] = o.resolve(p)
	}
	for _, p := range acted {
		entry[p] = o.resolveEntry(p)
	}
	rewritten := rewriteHeaders(patchText, resolved, entry)
	if strings.Contains(rewritten, `C:\`) || !strings.Contains(rewritten, "*** Delete File: /c/Users/alice/project/old.txt") ||
		!strings.Contains(rewritten, "*** Move File: /c/Users/alice/project/sub/a.txt -> /c/Users/alice/project/b.txt") {
		t.Fatalf("rewriteHeaders() =\n%s", rewritten)
	}
	if got, want := o.toolPath("/c/Users/alice/project"), "C:/Users/alice/project"; got != want {
		t.Fatalf("toolPath() = %q, want %q", got, want)
	}
}

// TestTrackAndArchiveIsolationAcrossDeviceLeases verifies per-lease file tracker isolation and remote archive lookup skipping.
func TestTrackAndArchiveIsolationAcrossDeviceLeases(t *testing.T) {
	root := t.TempDir()
	cfg := config.New(root)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	r := &registrant{memory: newMemory()}
	r.memory.mu.Lock()
	agentTrack := r.memory.track(cfg, "sess-1", "default/local/session:sess-1")
	deviceTrack := r.memory.track(cfg, "sess-1", "default/device/win-pc:sess-1")
	r.memory.mu.Unlock()
	if agentTrack == deviceTrack {
		t.Fatal("agent and user-device leases must not share a file tracker")
	}

	// A file that exists on the server host must not invalidate or collide with the remote device's missing-path cache.
	hostExisting := filepath.Join(root, "present.txt")
	if err := os.WriteFile(hostExisting, []byte("server-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.memory.rememberMissing(agentTrack, "read", "/shared/missing.txt", `{"error":"not on agent"}`)
	if _, ok := r.memory.cachedMissing(deviceTrack, "read", "/shared/missing.txt", false); ok {
		t.Fatal("agent missing-path cache leaked into user-device tracker")
	}
	r.memory.rememberMissing(deviceTrack, "read", hostExisting, `{"error":"not on user device"}`)
	if got, ok := r.memory.cachedMissing(deviceTrack, "read", hostExisting, false); !ok || !strings.Contains(got, "not on user device") {
		t.Fatalf("remote missing-path cache was invalidated by server host file: ok=%v got=%q", ok, got)
	}

	// KnownReads aggregates across leases while Dispatched resets both trackers.
	r.memory.recordRead(agentTrack, "/agent/a.txt", "v1", false)
	r.memory.recordRead(deviceTrack, "/c/Users/alice/b.txt", "v1", false)
	if got, want := r.KnownReads(cfg, "sess-1"), []string{"/agent/a.txt", "/c/Users/alice/b.txt"}; !slices.Equal(got, want) {
		t.Fatalf("KnownReads() = %v, want %v", got, want)
	}
	r.Dispatched(t.Context(), &tools.Call{Name: "terminal", SessionID: "sess-1", Env: &tools.Env{Config: cfg}})
	if _, ok := r.memory.cachedMissing(agentTrack, "read", "/shared/missing.txt", true); ok {
		t.Fatal("Dispatched should clear agent missing-path cache")
	}
	if _, ok := r.memory.cachedMissing(deviceTrack, "read", hostExisting, false); ok {
		t.Fatal("Dispatched should clear user-device missing-path cache")
	}

	// Pruned server archives resolve on local host leases and never resolve on bound user devices or remote backends.
	prunedDir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "pruned")
	if err := os.MkdirAll(prunedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	archiveFile := filepath.Join(prunedDir, "tool_1234abcd.txt")
	if err := os.WriteFile(archiveFile, []byte("archived server output\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostOps := &ops{cfg: cfg, host: true, lease: &terminal.Lease{Key: "default/local/session:sess-1", Backend: terminal.Backend{Name: "local"}}}
	if got := hostOps.archivedPath(archiveFile, archiveFile); got == "" {
		t.Fatal("expected local host ops to resolve server pruned archive")
	}
	deviceOps := &ops{
		cfg:   cfg,
		host:  false,
		env:   &fakeWindowsDeviceEnv{cwd: "/c/Users/alice", home: "/c/Users/alice"},
		lease: &terminal.Lease{Key: "default/device/win-pc:sess-1", Backend: terminal.Backend{Name: "device", Bound: true, Remote: true}},
	}
	if got := deviceOps.archivedPath(archiveFile, archiveFile); got != "" {
		t.Fatalf("bound user-device ops resolved server archive %q, want empty", got)
	}
}
