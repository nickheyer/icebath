package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	filesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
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

type noopHostEnv struct {
	cwd string
}

func (e *noopHostEnv) Execute(context.Context, string, terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{Code: 1}, nil
}
func (e *noopHostEnv) Cleanup(bool) error                                   { return nil }
func (e *noopHostEnv) Backend() string                                      { return "local" }
func (e *noopHostEnv) Cwd() string                                          { return e.cwd }
func (e *noopHostEnv) SetCwd(cwd string)                                    { e.cwd = cwd }
func (e *noopHostEnv) TempDir() string                                      { return os.TempDir() }
func (e *noopHostEnv) Mount() (string, string)                              { return "", "" }
func (e *noopHostEnv) SandboxHome() string                                  { return "" }
func (e *noopHostEnv) Persistent() bool                                     { return true }
func (e *noopHostEnv) SessionScoped() bool                                  { return false }
func (e *noopHostEnv) HostFiles() bool                                      { return true }
func (e *noopHostEnv) FetchFile(context.Context, string, string, int) error { return nil }
func (e *noopHostEnv) FetchRealpath(_ context.Context, remote string) string {
	return remote
}

func hostTestOps(t *testing.T) (*ops, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	work := filepath.Join(root, "work")
	for _, d := range []string{home, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(filepath.Join(root, "icebath"))
	toolsconfig.Register(cfg, nil, nil, nil)
	filesconfig.Register(cfg)
	host := terminal.New(cfg, nil)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})
	r := &registrant{terminal: host, memory: newMemory(), checkers: &tools.Registry{}}
	env := &noopHostEnv{cwd: work}
	o := &ops{
		r:      r,
		ctx:    t.Context(),
		cfg:    cfg,
		env:    env,
		host:   true,
		native: true,
		base:   work,
		cache:  &commands{env: env, found: map[string]bool{}, ordered: map[string]*string{}},
	}
	return o, home, work
}

// TestV4AValidationGuardsAndTransactionalRollback verifies that write/delete guards run during V4A validation so no earlier file is
// modified on refusal, and that a runtime apply failure restores every touched file cleanly.
func TestV4AValidationGuardsAndTransactionalRollback(t *testing.T) {
	o, home, work := hostTestOps(t)

	first := filepath.Join(work, "first.txt")
	cfgJSON := filepath.Join(work, "config.json")
	if err := os.WriteFile(first, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgJSON, []byte("{\"ok\": true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Second file becomes invalid JSON: validation catches it and leaves first.txt untouched.
	badJSONPatch := "*** Begin Patch\n" +
		"*** Update File: " + first + "\n" +
		"@@\n-original\n+updated\n" +
		"*** Update File: " + cfgJSON + "\n" +
		"@@\n-{\"ok\": true}\n+{\"ok\": }\n" +
		"*** End Patch"
	res := o.patchV4A(badJSONPatch)
	if res.Success || !strings.Contains(res.Error, "Patch validation failed") || !strings.Contains(res.Error, "JSON") {
		t.Fatalf("invalid JSON patch result = %+v, want validation JSON error", res)
	}
	if got, _ := os.ReadFile(first); string(got) != "original\n" {
		t.Fatalf("first.txt changed to %q after failed JSON validation", string(got))
	}

	// Second operation deletes a protected SSH credential file: validation refuses it and leaves first.txt untouched.
	sshKey := filepath.Join(home, ".ssh", "id_rsa")
	if err := os.MkdirAll(filepath.Dir(sshKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sshKey, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	deleteCredPatch := "*** Begin Patch\n" +
		"*** Update File: " + first + "\n" +
		"@@\n-original\n+updated\n" +
		"*** Delete File: " + sshKey + "\n" +
		"*** End Patch"
	res = o.patchV4A(deleteCredPatch)
	if res.Success || !strings.Contains(res.Error, "Patch validation failed") || !strings.Contains(res.Error, "Delete denied") {
		t.Fatalf("credential delete patch result = %+v, want validation Delete denied error", res)
	}
	if got, _ := os.ReadFile(first); string(got) != "original\n" {
		t.Fatalf("first.txt changed to %q after refused credential delete", string(got))
	}
	if _, err := os.Stat(sshKey); err != nil {
		t.Fatalf("credential file disappeared: %v", err)
	}

	// Apply-time failure after validation succeeds: first.txt and added blocker are rolled back cleanly.
	moveSrc := filepath.Join(work, "source.txt")
	blocker := filepath.Join(work, "blocker")
	if err := os.WriteFile(moveSrc, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rollbackPatch := "*** Begin Patch\n" +
		"*** Update File: " + first + "\n" +
		"@@\n-original\n+updated\n" +
		"*** Add File: " + blocker + "\n" +
		"+file blocking mkdir\n" +
		"*** Move File: " + moveSrc + " -> " + filepath.Join(blocker, "nested.txt") + "\n" +
		"*** End Patch"
	res = o.patchV4A(rollbackPatch)
	if res.Success || !strings.Contains(res.Error, "Patch failed and every file was restored") {
		t.Fatalf("apply failure patch result = %+v, want transactional rollback error", res)
	}
	if got, _ := os.ReadFile(first); string(got) != "original\n" {
		t.Fatalf("first.txt = %q after rollback, want original", string(got))
	}
	if _, err := os.Lstat(blocker); !os.IsNotExist(err) {
		t.Fatalf("added file %s still exists after rollback (err=%v)", blocker, err)
	}
	if got, _ := os.ReadFile(moveSrc); string(got) != "keep me\n" {
		t.Fatalf("source.txt = %q after rollback, want keep me", string(got))
	}
}

// TestAutoRunWritesAlwaysAskApprovalAndRunsLaterMatches verifies that auto-run writes invoke Env.Approve with autoRunRisk even under
// EditApproval=session, that WriteFile and Patch declare autoRunRisk, and that approvals.RunsLater matches all deferred execution paths.
func TestAutoRunWritesAlwaysAskApprovalAndRunsLaterMatches(t *testing.T) {
	o, home, work := hostTestOps(t)
	if err := o.cfg.Set(toolsconfig.EditApproval, toolsconfig.EditsSession); err != nil {
		t.Fatal(err)
	}
	for _, def := range o.r.Tools() {
		if (def.Name == WriteFile || def.Name == Patch) && !slices.Contains(def.Risks, autoRunRisk) {
			t.Errorf("%s Risks = %v, want %q included", def.Name, def.Risks, autoRunRisk)
		}
	}
	for _, target := range []string{
		filepath.Join(home, ".config", "fish", "config.fish"),
		filepath.Join(home, ".config", "systemd", "user", "app.service"),
		filepath.Join(home, ".gitconfig"),
	} {
		var gotRisk string
		o.call = &tools.Call{
			Name:      WriteFile,
			SessionID: "sess-autorun",
			Env: &tools.Env{
				Config: o.cfg,
				Cwd:    work,
				Approve: func(_ context.Context, _, risk string) error {
					gotRisk = risk
					return errors.New("denied in test")
				},
			},
		}
		reply := o.write(target, "echo hi\n", false)
		if gotRisk != autoRunRisk {
			t.Errorf("write(%q) invoked Approve with risk %q, want %q (reply=%s)", target, gotRisk, autoRunRisk, reply)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("write(%q) modified disk despite denied approval", target)
		}
	}

	for _, path := range []string{
		"/home/u/.gitconfig",
		"/home/u/.config/git/config",
		"/home/u/.config/autostart/app.desktop",
		"C:/Users/alice/AppData/Roaming/Microsoft/Windows/Start Menu/Programs/Startup/run.bat",
		"/home/u/.ssh/rc",
		"/home/u/.bash_aliases",
		"/home/u/.xprofile",
		"/home/u/.xsessionrc",
		"/home/u/.xinitrc",
		"/repo/.git/config",
		"/repo/.git/hooks/pre-commit",
		"/home/u/.config/fish/config.fish",
		"/home/u/.config/fish/conf.d/custom.fish",
		"/repo/.envrc",
	} {
		if !approvals.RunsLater().MatchString(path) {
			t.Errorf("approvals.RunsLater did not match %q", path)
		}
	}
}

// TestNativeMoveRefusesExistingDestinationAndCrossDeviceSymlink verifies that native moves fail without overwriting an existing target
// and that cross-device symlink moves recreate the symlink rather than failing.
func TestNativeMoveRefusesExistingDestinationAndCrossDeviceSymlink(t *testing.T) {
	o, _, work := hostTestOps(t)
	src := filepath.Join(work, "a.txt")
	dst := filepath.Join(work, "b.txt")
	if err := os.WriteFile(src, []byte("from\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if failed := o.move(src, dst); !strings.Contains(failed, "destination already exists") {
		t.Fatalf("o.move onto existing dst = %q, want destination already exists", failed)
	}
	if got, _ := os.ReadFile(dst); string(got) != "existing\n" {
		t.Fatalf("existing dst was modified to %q", string(got))
	}

	linkSrc := filepath.Join(work, "link-src")
	linkDst := filepath.Join(work, "link-dst")
	if err := os.Symlink("target-rel", linkSrc); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on Windows: " + err.Error())
		}
		t.Fatal(err)
	}
	if err := moveCrossDevice(linkSrc, linkDst); err != nil {
		t.Fatalf("moveCrossDevice(symlink) failed: %v", err)
	}
	if _, err := os.Lstat(linkSrc); !os.IsNotExist(err) {
		t.Fatalf("symlink source %s still exists after cross-device move", linkSrc)
	}
	if target, err := os.Readlink(linkDst); err != nil || target != "target-rel" {
		t.Fatalf("recreated symlink target = (%q, %v), want target-rel", target, err)
	}
}

// TestSearchOutputSplitsIntoMatchesAndDiagnostics verifies how search tool output splits into match lines and diagnostics, which
// unreadable paths the diagnostics name once the quotes GNU find adds in any locale are removed, and how timeouts, match lines, context
// lines, output modes and ripgrep versions read.
func TestSearchOutputSplitsIntoMatchesAndDiagnostics(t *testing.T) {
	diagnostics, payload := splitDiagnostics("src/a.go:3:package a\n" +
		"rg: ./secret: Permission denied (os error 13)\n" +
		"find: \u2018/root/private\u2019: Permission denied\n" +
		"find: '/srv/locked': Permission denied\n" +
		"rg: ... 4 more diagnostic lines omitted\n" +
		"stray text\n")
	if payload != "src/a.go:3:package a" {
		t.Errorf("payload = %q, want the one match line", payload)
	}
	if got := unreadable(diagnostics); !slices.Equal(got, []string{"./secret", "/root/private", "/srv/locked"}) {
		t.Errorf("unreadable paths = %q, want ./secret, /root/private and /srv/locked", got)
	}
	if got := omittedCount(diagnostics); got != 4 {
		t.Errorf("omitted diagnostic count = %d, want 4", got)
	}
	if permissionOnly(diagnostics) {
		t.Error("permissionOnly accepted diagnostics holding a stray line")
	}
	if !permissionOnly(strings.TrimSuffix(diagnostics, "\nstray text")) {
		t.Error("permissionOnly refused permission errors with an omitted-lines note")
	}
	if output, reason := timedOut(run{output: "a.go:1:x\n[Command timed out after 60s]\n", code: 124}); output != "a.go:1:x" ||
		reason != searchTimeoutMarker {
		t.Errorf("timed-out output = %q, %q", output, reason)
	}
	if path, line, content, ok := contextLine("src/a-b.go-12-  body"); !ok || path != "src/a-b.go" || line != "12" || content != "  body" {
		t.Errorf("context line = %q, %q, %q, %v", path, line, content, ok)
	}
	if _, _, _, ok := contextLine("-3-x"); ok {
		t.Error("a line starting with its separator read as a context line")
	}
	found := parseSearch(run{output: "src/a.go:3:package a\nC:\\src\\b.go:007:func b()\n"}, "content", 50, 0, 0, "")
	if want := []match{{"src/a.go", "3", "package a"}, {`C:\src\b.go`, "7", "func b()"}}; found.err != "" || found.total != 2 ||
		!slices.Equal(found.matches, want) {
		t.Errorf("content search = %+v, want %+v", found, want)
	}
	listed := parseSearch(run{output: "a.go\nb.go\n"}, "files_only", 1, 1, 0, "")
	if listed.total != 2 || !slices.Equal(listed.files, []string{"b.go"}) {
		t.Errorf("files search = %+v, want b.go of 2", listed)
	}
	if counted := parseSearch(run{output: "a.go:3\nb.go:2\n"}, "count", 50, 0, 0, ""); counted.total != 5 || len(counted.counts) != 2 {
		t.Errorf("count search = %+v, want 5 matches in 2 files", counted)
	}
	for mode, want := range map[string][]string{
		"count":      {"grep", "-C", "2", "--include", "'*.go'", "-c", "-e", "'x'"},
		"files_only": {"grep", "-C", "2", "--include", "'*.go'", "-l", "-e", "'x'"},
		"content":    {"grep", "-C", "2", "--include", "'*.go'", "-e", "'x'"},
	} {
		if got := grepWords([]string{"grep"}, "x", mode, 2, "*.go"); !slices.Equal(got, want) {
			t.Errorf("grep words for %s = %q, want %q", mode, got, want)
		}
	}
	for output, major := range map[string]string{"ripgrep 14.1.0 (rev 4649aa9700)\n\nfeatures:+pcre2\n": "14", "ripgrep 13.0.0\n": "13",
		"rg 14\n": ""} {
		if got := firstOr(rgVersion().FindStringSubmatch(output), 1); got != major {
			t.Errorf("ripgrep major version of %q = %q, want %q", output, got, major)
		}
	}
	if globs := pruneGlobs(); !slices.Contains(globs, "!.git/**") || !slices.Contains(globs, "!**/.git/**") {
		t.Errorf("prune globs %q leave .git out", globs)
	}
}

// TestV4APatchesParseEveryOperation verifies that a V4A patch parses into its update, add, delete and move operations with hunk hints
// and lines, with any Unicode whitespace between the header words.
func TestV4APatchesParseEveryOperation(t *testing.T) {
	operations, failed := parseV4A("*** Begin Patch\n*** Update File: src/a.go\n@@ func main @@\n context\n-old\n+new\n*** Add File: notes.txt\n" +
		"+hello\n***\u00a0Delete File:\tgone.txt\n*** Move File: from.txt -> to.txt\n*** End Patch")
	if failed != "" || len(operations) != 4 {
		t.Fatalf("parsed %d operations with error %q, want 4 operations", len(operations), failed)
	}
	update, add, deleted, move := operations[0], operations[1], operations[2], operations[3]
	if update.kind != v4aUpdate || update.path != "src/a.go" || len(update.hunks) != 1 || update.hunks[0].hint != "func main" ||
		!slices.Equal(update.hunks[0].lines, []hunkLine{{' ', "context"}, {'-', "old"}, {'+', "new"}}) {
		t.Errorf("update operation = %+v", update)
	}
	if add.kind != v4aAdd || add.path != "notes.txt" || len(add.hunks) != 1 || !slices.Equal(add.hunks[0].lines, []hunkLine{{'+', "hello"}}) {
		t.Errorf("add operation = %+v", add)
	}
	if deleted.kind != v4aDelete || deleted.path != "gone.txt" {
		t.Errorf("delete operation = %+v", deleted)
	}
	if move.kind != v4aMove || move.path != "from.txt" || move.to != "to.txt" {
		t.Errorf("move operation = %+v", move)
	}
}

// TestFileTextHelpersReadMarkersPathsAndNames verifies merge conflict counting, Git Bash drive paths, terminal output cleanup, base64
// decoding, executable quoting, confusable filename characters, guarded names, binary and document extensions, blocked devices, search
// summaries, and the linters chosen per extension.
func TestFileTextHelpersReadMarkersPathsAndNames(t *testing.T) {
	page := "     1|<<<<<<< HEAD\n     2|ours\n     3|=======\n     4|theirs\n     5|>>>>>>> topic\n     6|<<<<<<< HEAD\n"
	if got := conflicts(page); got != 1 {
		t.Errorf("conflict blocks = %d, want 1", got)
	}
	if got := conflicts("     1|plain\n"); got != 0 {
		t.Errorf("conflict blocks without markers = %d, want 0", got)
	}
	for raw, want := range map[string]string{"/c/Users/me": `C:\Users\me`, "/mnt/d": `D:\`, "/cygdrive/e/x/y": `E:\x\y`, "/home/u": "/home/u"} {
		if got := msysToWindowsFor(raw, true); got != want {
			t.Errorf("msysToWindowsFor(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := msysToWindowsFor("/c/Users", false); got != "/c/Users" {
		t.Errorf("msysToWindowsFor off Windows = %q, want the path unchanged", got)
	}
	if got := clean("\x1b]0;title\x07real output\n'\x07__ICEBATH_FENCE_ab12__\x07'\n"); got != "real output\n" {
		t.Errorf("cleaned output = %q, want the real output line alone", got)
	}
	if data, ok := unbase64("aGVs\nbG8=\n"); !ok || string(data) != "hello" {
		t.Errorf("unbase64 = %q, %v, want hello", data, ok)
	}
	if _, ok := unbase64("not base64!"); ok {
		t.Error("text outside the base64 alphabet decoded")
	}
	if got := (&ops{}).executable("rg"); got != "rg" {
		t.Errorf("bare executable = %q, want rg", got)
	}
	if got := (&ops{}).executable("/opt/my tools/rg"); got != "'/opt/my tools/rg'" {
		t.Errorf("executable with a space = %q, want it quoted", got)
	}
	if got := canonical("caf\u00e9\u00a0menu \u2018special\u2019"); got != "caf\u00e9 menu 'special'" {
		t.Errorf("canonical name = %q, want plain spaces and quotes", got)
	}
	if got := canonical("a\xffb\u2018"); got != "a\xffb'" {
		t.Errorf("canonical name with an invalid byte = %q, want the byte kept", got)
	}
	for path, want := range map[string]bool{"/home/u/project/.env": true, "/repo/.git/config": true, "/repo/ID_RSA": true, "/repo/main.go": false} {
		if got := guarded(path); got != want {
			t.Errorf("guarded(%q) = %v, want %v", path, got, want)
		}
	}
	for path, want := range map[string]bool{"photo.PNG": true, "db.sqlite-wal": true, "main.go": false} {
		if got := binaryExtension(path); got != want {
			t.Errorf("binaryExtension(%q) = %v, want %v", path, got, want)
		}
	}
	if !opaqueDocument("report.DOCX") || opaqueDocument("notes.txt") || !image("a.webp") || image("a.tiff") || !sqliteSidecar("x.db-journal") ||
		sqliteSidecar("x.txt-wal") {
		t.Error("document, image, or SQLite sidecar extensions read wrong")
	}
	for path, want := range map[string]bool{"/dev/zero": true, "/proc/self/environ": true, "/proc/cpuinfo": false, "/dev/null": false} {
		if got := blockedDevice(path); got != want {
			t.Errorf("blockedDevice(%q) = %v, want %v", path, got, want)
		}
	}
	args := map[string]any{"pattern": "TODO", "path": "src"}
	summary := "[search_files] content search for 'TODO' in src -> 12 matches"
	if got := searchSummary(args, `{"total_count": 12, "matches": []}`, 0, 0); got != summary {
		t.Errorf("search summary = %q, want %q", got, summary)
	}
	if got := searchSummary(args, "{}", 0, 0); !strings.HasSuffix(got, "-> ? matches") {
		t.Errorf("search summary without a count = %q", got)
	}
	for extension, want := range map[string]bool{".json": true, ".yml": true, ".yaml": true, ".toml": true, ".py": true, ".go": false} {
		if got := contentChecked(extension); got != want {
			t.Errorf("contentChecked(%q) = %v, want %v", extension, got, want)
		}
	}
	if refusal := refuseUnparsed("a.json", "{"); !strings.HasPrefix(refusal, "Refusing to write 'a.json'") {
		t.Errorf("broken JSON refusal = %q", refusal)
	}
	if refuseUnparsed("a.json", "{}") != "" || refuseUnparsed("a.go", "{") != "" {
		t.Error("valid JSON or a format without a parser was refused")
	}
	if command, ok := shellLinter(".rs"); !ok || command != "rustfmt --check {file} 2>&1" {
		t.Errorf("Rust shell linter = %q, %v", command, ok)
	}
	if _, ok := shellLinter(".tsx"); ok {
		t.Error("a .tsx file got a shell linter instead of its language server")
	}
	if spec, ok := managedLinter(".ts"); !ok || !slices.Equal(spec, []string{"npx", "tsc", "--noEmit"}) {
		t.Errorf("TypeScript managed linter = %q, %v", spec, ok)
	}
	if _, ok := managedLinter(".go"); ok {
		t.Error("a .go file got a managed Node.js linter")
	}
	if !unusableLinter("npx", "npm error: This is not the TSC command, install typescript") || unusableLinter("go", "ok") ||
		unusableLinter("node", "this is not the tsc command") {
		t.Error("unusable linter output read wrong")
	}
}
