//go:build unix

package checkpoints

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func installGitWrapper(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	path := filepath.Join(bin, "git")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRestoreRefusesWhenTheSafetyListingFails(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found on PATH: %v", err)
	}
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	one := checkpoint(t, s, wd, "one")
	put(t, filepath.Join(wd, "a.txt"), "two")
	put(t, filepath.Join(wd, "extra.txt"), "keep me")
	beforeCount := len(s.List(t.Context(), wd))

	script := fmt.Sprintf(`#!/bin/sh
has_ls=0
has_skip=0
for arg in "$@"; do
	case "$arg" in
		ls-files) has_ls=1 ;;
		--others|--stage) has_skip=1 ;;
	esac
done
if [ "$has_ls" -eq 1 ] && [ "$has_skip" -eq 0 ]; then
	echo "listing refused" >&2
	exit 1
fi
exec %q "$@"
`, realGit)
	installGitWrapper(t, script)

	_, err = s.Restore(wd, one, "", false)
	if err == nil || !strings.HasPrefix(err.Error(), "Could not list the files in the safety checkpoint, so nothing was restored.") {
		t.Fatalf("Restore error = %v, want safety listing refusal", err)
	}
	holding(t, filepath.Join(wd, "extra.txt"), "keep me")
	holding(t, filepath.Join(wd, "a.txt"), "two")
	if after := len(s.List(t.Context(), wd)); after != beforeCount {
		t.Fatalf("checkpoint count changed from %d to %d; safety snapshot was not taken back", beforeCount, after)
	}
}

func TestRestoreRefusesWhenTheLargeFileListingFails(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found on PATH: %v", err)
	}

	// Count how many ls-files --others calls a normal restore makes under fileMB=1.
	baseStore, baseWD := fresh(t)
	baseStore.fileMB = 1
	put(t, filepath.Join(baseWD, "a.txt"), "one")
	baseOne := checkpoint(t, baseStore, baseWD, "one")
	put(t, filepath.Join(baseWD, "a.txt"), "two")
	put(t, filepath.Join(baseWD, "extra.txt"), "keep me")

	countFile := filepath.Join(t.TempDir(), "count")
	origPath := os.Getenv("PATH")
	counterScript := fmt.Sprintf(`#!/bin/sh
has_ls=0
has_others=0
for arg in "$@"; do
	case "$arg" in
		ls-files) has_ls=1 ;;
		--others) has_others=1 ;;
	esac
done
if [ "$has_ls" -eq 1 ] && [ "$has_others" -eq 1 ]; then
	n=0
	[ -f %q ] && n=$(cat %q)
	n=$((n + 1))
	printf '%%s' "$n" > %q
fi
exec %q "$@"
`, countFile, countFile, countFile, realGit)
	installGitWrapper(t, counterScript)
	if _, err := baseStore.Restore(baseWD, baseOne, "", false); err != nil {
		t.Fatalf("baseline restore failed: %v", err)
	}
	rawCount, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("reading --others call count: %v", err)
	}
	totalCalls, err := strconv.Atoi(strings.TrimSpace(string(rawCount)))
	if err != nil || totalCalls < 1 {
		t.Fatalf("unexpected --others call count %q (%v)", rawCount, err)
	}

	// Restore PATH to create the target store cleanly, then install the failing wrapper for the final --others call.
	t.Setenv("PATH", origPath)
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "a.txt"), "one")
	one := checkpoint(t, s, wd, "one")
	put(t, filepath.Join(wd, "a.txt"), "two")
	put(t, filepath.Join(wd, "extra.txt"), "keep me")
	beforeCount := len(s.List(t.Context(), wd))

	failCountFile := filepath.Join(t.TempDir(), "fail-count")
	failScript := fmt.Sprintf(`#!/bin/sh
has_ls=0
has_others=0
for arg in "$@"; do
	case "$arg" in
		ls-files) has_ls=1 ;;
		--others) has_others=1 ;;
	esac
done
if [ "$has_ls" -eq 1 ] && [ "$has_others" -eq 1 ]; then
	n=0
	[ -f %q ] && n=$(cat %q)
	n=$((n + 1))
	printf '%%s' "$n" > %q
	if [ "$n" -ge %d ]; then
		echo "large listing refused" >&2
		exit 1
	fi
fi
exec %q "$@"
`, failCountFile, failCountFile, failCountFile, totalCalls, realGit)
	installGitWrapper(t, failScript)

	_, err = s.Restore(wd, one, "", false)
	if err == nil || !strings.HasPrefix(err.Error(), "Could not list files over the checkpoint size limit, so nothing was restored.") {
		t.Fatalf("Restore error = %v, want large-file listing refusal", err)
	}
	holding(t, filepath.Join(wd, "extra.txt"), "keep me")
	holding(t, filepath.Join(wd, "a.txt"), "two")
	if after := len(s.List(t.Context(), wd)); after != beforeCount {
		t.Fatalf("checkpoint count changed from %d to %d; safety snapshot was not taken back", beforeCount, after)
	}
}
