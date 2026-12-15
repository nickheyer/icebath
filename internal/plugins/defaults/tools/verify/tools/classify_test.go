package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRecipeRunsAreReadThroughTheirWrappers verifies that a check run behind a wrapper that keeps its exit status is matched to its
// recipe with the wrapper's options read the way the approvals reader reads them: abbreviated long options, an option the old flag
// lists never held, a wrapper spelled as a path and time's own option. A wrapper whose readings place the command apart, that hands its
// command to a shell, or that fails on its duration leaves the run unmatched.
func TestRecipeRunsAreReadThroughTheirWrappers(t *testing.T) {
	recipe := []string{"go test ./..."}
	for _, command := range []string{
		"timeout --sig KILL 600 go test ./...",
		"timeout --preserve 600 go test ./...",
		"nice --adj=5 go test ./...",
		"/usr/bin/env -u GOFLAGS go test ./...",
		"time -p go test ./...",
		"GOFLAGS=-count=1 nohup stdbuf -oL go test ./...",
	} {
		if m := findCanonical(command, recipe, 0, nil, true); m == nil || !m.known {
			t.Errorf("findCanonical(%q) = %+v, want the recipe with its status", command, m)
		}
	}
	for _, command := range []string{
		"timeout --not-an-option 600 go test ./...",
		"env -S 'go test ./...'",
		"timeout soon go test ./...",
	} {
		if m := findCanonical(command, recipe, 0, nil, true); m != nil {
			t.Errorf("findCanonical(%q) = %+v, want no match", command, m)
		}
	}
}

// TestAdHocScriptsAreReadThroughTheirWrappers verifies that a temporary verification script run by an interpreter behind a wrapper's
// abbreviated long option counts as an ad hoc check.
func TestAdHocScriptsAreReadThroughTheirWrappers(t *testing.T) {
	root, temp := t.TempDir(), t.TempDir()
	script := filepath.Join(temp, "icebath-verify-a.py")
	if err := os.WriteFile(script, []byte("print('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"nice --adj=5 python3 " + script, "/usr/bin/env -i python3 " + script} {
		if !adHoc(command, root, 0, []string{temp}) {
			t.Errorf("adHoc(%q) = false, want the script read as an ad hoc check", command)
		}
	}
	shellScript := filepath.Join(temp, "icebath-verify-a.sh")
	if err := os.WriteFile(shellScript, []byte("echo ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !adHoc("zsh-5.9 "+shellScript, root, 0, []string{temp}) {
		t.Errorf("adHoc(%q) = false, want versioned shell script read as an ad hoc check", "zsh-5.9 "+shellScript)
	}
}

func TestRecipeRunsMatchShellScriptInvocations(t *testing.T) {
	t.Run("script recipe matched through shells and wrappers", func(t *testing.T) {
		recipe := []string{"./scripts/test.sh"}
		for _, command := range []string{
			"bash scripts/test.sh",
			"zsh-5.9.2 scripts/test.sh",
			"/usr/local/bin/bash-5.2 -e scripts/test.sh a",
			"timeout --sig KILL 60 dash ./scripts/test.sh",
		} {
			if m := findCanonical(command, recipe, 0, nil, true); m == nil {
				t.Errorf("findCanonical(%q) = nil, want recipe match", command)
			}
		}
		for _, command := range []string{
			"bash -c scripts/test.sh",
			"bash -s scripts/test.sh",
		} {
			if m := findCanonical(command, recipe, 0, nil, true); m != nil {
				t.Errorf("findCanonical(%q) = %+v, want no match", command, m)
			}
		}
	})

	t.Run("shell recipe matches same shell family only", func(t *testing.T) {
		recipe := []string{"bash scripts/test.sh"}
		for _, command := range []string{
			"bash5 scripts/test.sh",
			"/bin/bash-5.2 scripts/test.sh",
		} {
			if m := findCanonical(command, recipe, 0, nil, true); m == nil {
				t.Errorf("findCanonical(%q) = nil, want recipe match", command)
			}
		}
		if m := findCanonical("zsh scripts/test.sh", recipe, 0, nil, true); m != nil {
			t.Errorf("findCanonical(zsh scripts/test.sh) = %+v, want no match", m)
		}
	})
}
