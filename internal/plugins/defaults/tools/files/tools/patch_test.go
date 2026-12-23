package tools

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// heard counts the starts a Starter registrant hears of, by tool call ID.
type heard map[string]int

func (h heard) Tools() []tools.Def { return nil }

func (h heard) Starting(_ context.Context, call *tools.Call) { h[call.ToolCallID]++ }

// TestPatchWithArgumentsThatMakeNoEditNeverStarts runs patch calls whose arguments can make no edit through a registry: a replace
// naming a path without old_string, one without a path, a patch without content and an unknown mode. It checks that each is refused
// with its reason before anything resolves its paths, asks for approval or reports a start.
func TestPatchWithArgumentsThatMakeNoEditNeverStarts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir).In("default")
	starts := heard{}
	registry := &tools.Registry{}
	registry.Register(starts)
	replaced := "new text"
	for _, tc := range []struct {
		name string
		call patchCall
		want string
	}{
		{"no old_string", patchCall{mode: "replace", path: "a.txt", new: &replaced}, "old_string and new_string required"},
		{"no path", patchCall{mode: "replace", new: &replaced}, "path required"},
		{"no patch", patchCall{mode: "patch"}, "patch content required"},
		{"unknown mode", patchCall{mode: "rewrite", path: "a.txt"}, "Unknown mode: rewrite"},
	} {
		def := tools.Def{Name: "patch", Starts: true, Handler: func(ctx context.Context, call *tools.Call) string {
			return (&ops{ctx: ctx, call: call, cfg: cfg}).patch(tc.call)
		}}
		out := registry.Whole(t.Context(), def, &tools.Call{Name: def.Name, ToolCallID: tc.name, SessionID: "sess-1",
			Env: &tools.Env{Config: cfg, Cwd: dir}})
		if !strings.Contains(out, tc.want) || starts[tc.name] != 0 {
			t.Fatalf("%s: result %q with %d starts heard, want %q and none", tc.name, out, starts[tc.name], tc.want)
		}
	}
}

// shellEnv runs commands with /bin/sh on this computer, standing in for a host terminal environment whose files the tools reach through
// its shell when native file access is off.
type shellEnv struct{ cwd string }

func (s *shellEnv) Execute(ctx context.Context, command string, opts terminal.Exec) (*terminal.Result, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = cmp.Or(opts.Cwd, s.cwd)
	if opts.Stdin != nil {
		cmd.Stdin = strings.NewReader(*opts.Stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return &terminal.Result{Output: out.String(), Code: exit.ExitCode()}, nil
	}
	if err != nil {
		return nil, err
	}
	return &terminal.Result{Output: out.String()}, nil
}
func (s *shellEnv) Cleanup(bool) error                                   { return nil }
func (s *shellEnv) Backend() string                                      { return "local" }
func (s *shellEnv) Cwd() string                                          { return s.cwd }
func (s *shellEnv) SetCwd(cwd string)                                    { s.cwd = cwd }
func (s *shellEnv) TempDir() string                                      { return os.TempDir() }
func (s *shellEnv) Mount() (string, string)                              { return "", "" }
func (s *shellEnv) SandboxHome() string                                  { return "" }
func (s *shellEnv) Persistent() bool                                     { return false }
func (s *shellEnv) SessionScoped() bool                                  { return false }
func (s *shellEnv) HostFiles() bool                                      { return true }
func (s *shellEnv) FetchFile(context.Context, string, string, int) error { return nil }
func (s *shellEnv) FetchRealpath(_ context.Context, remote string) string {
	return remote
}

// onHost returns file operations on host files under dir, with native file access on or off.
func onHost(dir string, native bool) *ops {
	env := &shellEnv{cwd: dir}
	return &ops{r: &registrant{memory: newMemory()}, ctx: context.Background(), env: env, host: true, native: native, base: dir,
		cache: &commands{env: env, found: map[string]bool{}, ordered: map[string]*string{}}}
}

// TestV4ARollbackRestoresThroughEachIOPath verifies that a failed patch's rollback restores the exact bytes and permission bits of a
// deleted file, restores a file updated through a symlink along with the symlink, and removes an added file and the folders made for it,
// both with native file access and through the environment's shell on a host whose native access is off, as on Windows.
func TestV4ARollbackRestoresThroughEachIOPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the rollback scenario uses /bin/sh, symlinks, and POSIX permission bits")
	}
	content := []byte("first\r\nsecond\x00\xff\xfe tail")
	for _, native := range []bool{false, true} {
		dir := t.TempDir()
		o := onHost(dir, native)
		deleted := filepath.Join(dir, "tool.bin")
		target := filepath.Join(dir, "target.txt")
		link := filepath.Join(dir, "link.txt")
		added := filepath.Join(dir, "new", "deep", "added.txt")
		if err := os.WriteFile(deleted, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(deleted, 0o751); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("original target\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target.txt", link); err != nil {
			t.Fatal(err)
		}

		snaps, failed := o.snapshotV4A([]*operation{{kind: v4aDelete, path: deleted}, {kind: v4aUpdate, path: link}, {kind: v4aAdd, path: added}})
		if failed != "" {
			t.Fatalf("native %t: snapshotV4A failed: %s", native, failed)
		}
		// Land every step's effect, as when a later step of the same patch fails.
		if err := os.Remove(deleted); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(link, []byte("patched target\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(added), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(added, []byte("added\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if errs := o.restoreV4A(snaps); len(errs) != 0 {
			t.Fatalf("native %t: restoreV4A errors: %v", native, errs)
		}
		if got, err := os.ReadFile(deleted); err != nil || !bytes.Equal(got, content) {
			t.Errorf("native %t: deleted file restored as %q (%v), want %q", native, got, err, content)
		}
		if st, err := os.Stat(deleted); err != nil || st.Mode().Perm() != 0o751 {
			t.Errorf("native %t: deleted file restored with mode %v (%v), want -rwxr-x--x", native, st, err)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "original target\n" {
			t.Errorf("native %t: symlink target restored as %q (%v)", native, got, err)
		}
		if got, err := os.Readlink(link); err != nil || got != "target.txt" {
			t.Errorf("native %t: symlink restored pointing at %q (%v), want target.txt", native, got, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "new")); !os.IsNotExist(err) {
			t.Errorf("native %t: folders made for the added file were left behind (err=%v)", native, err)
		}
	}
}

// TestV4ASnapshotRefusesWhatItCannotRestore verifies a patch touching a directory or a FIFO is refused before anything changes, with
// native file access and through the shell, without ever reading the FIFO.
func TestV4ASnapshotRefusesWhatItCannotRestore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FIFOs need a POSIX system")
	}
	for _, native := range []bool{false, true} {
		dir := t.TempDir()
		o := onHost(dir, native)
		folder := filepath.Join(dir, "folder")
		pipe := filepath.Join(dir, "pipe")
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := exec.Command("mkfifo", pipe).Run(); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]string{folder: "is a directory", pipe: unrestorable} {
			snaps, failed := o.snapshotV4A([]*operation{{kind: v4aDelete, path: path}})
			if snaps != nil || !strings.Contains(failed, want) {
				t.Errorf("native %t: snapshotV4A(%s) = %v, %q, want a refusal saying %q", native, path, snaps, failed, want)
			}
		}
	}
}
