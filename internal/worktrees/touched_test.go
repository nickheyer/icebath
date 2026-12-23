package worktrees

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

// Verify GitDirs reads the git -C directory inside a shell's command string under every option grammar the shell's name may follow,
// through option clusters, versioned names and redirections.
func TestGitDirsReadsEveryShellSpelling(t *testing.T) {
	dir := t.TempDir()
	for _, command := range []string{
		"bash -oc errexit 'git -C " + dir + " status'",
		"bash -c -- 'git -C " + dir + " status'",
		"sh -c -e 'git -C " + dir + " status'",
		"zsh -c- 'git -C " + dir + " status'",
		"bash +c 'git -C " + dir + " status'",
		"bash -rcfile /dev/null -c 'git -C " + dir + " status'",
		"zsh-5.9.2 -c 'git -C " + dir + " status'",
		"fish -c 'git -C " + dir + " status'",
		"bash -c 2>/dev/null 'git -C " + dir + " status'",
		// Behind wrappers, in a wrapper's string, on standard input, and with the line's own variables put in place.
		"sudo -u root git -C " + dir + " status",
		"env --uns V git -C " + dir + " status",
		"su root -c 'git -C " + dir + " status'",
		"echo 'git -C " + dir + " status' | sh",
		"D=" + dir + "; git -C $D status",
	} {
		if got := GitDirs(command, nil, nil); !slices.Contains(got, filepath.Clean(dir)) {
			t.Errorf("GitDirs(%q) = %q, want it to hold %q", command, got, dir)
		}
	}
}

// TestGitDirsUsesCarriedShellState verifies that GitDirs resolves exported variables, command variables, and aliases
// carried over from earlier shell commands in the session.
func TestGitDirsUsesCarriedShellState(t *testing.T) {
	dir := t.TempDir()
	aliased := t.TempDir()
	carried := shell.ReadCarried("export REPO='" + dir + "'\nexport GITCMD='git'\nalias g=\"git -C '" + aliased + "'\"\n")

	if got := GitDirs(`git -C "$REPO" commit`, nil, nil); slices.Contains(got, filepath.Clean(dir)) {
		t.Fatalf("GitDirs without carried state unexpectedly resolved $REPO: %q", got)
	}
	for _, tc := range []struct {
		command string
		want    string
	}{
		{command: `git -C "$REPO" commit`, want: dir},
		{command: `"$GITCMD" -C "$REPO" status`, want: dir},
		{command: `g status`, want: aliased},
	} {
		if got := GitDirs(tc.command, nil, carried); !slices.Contains(got, filepath.Clean(tc.want)) {
			t.Errorf("GitDirs(%q, carried) = %q, want it to include %q", tc.command, got, tc.want)
		}
	}
}

// write creates path with its folders and content, failing the test on error.
func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Verify Head and Main read HEAD, a linked worktree's gitfile and its commondir the way git does, trimming only ASCII whitespace from
// HEAD and only the line ending from the gitfile and commondir, so a branch name or folder ending in a Unicode space keeps it.
func TestHeadKeepsUnicodeSpaces(t *testing.T) {
	branch := "feature\u00a0"
	root := t.TempDir()
	write(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/"+branch+"\n")
	if got := Head(root); got != branch {
		t.Errorf("Head of a checkout on %q = %q", branch, got)
	}
	main := t.TempDir()
	admin := filepath.Join(main, ".git", "worktrees", "tree\u3000")
	write(t, filepath.Join(admin, "HEAD"), "ref:\t refs/heads/"+branch+" \r\n")
	write(t, filepath.Join(admin, "commondir"), "../..\r\n")
	tree := t.TempDir()
	write(t, filepath.Join(tree, ".git"), "gitdir: "+admin+"\n")
	if got := Head(tree); got != branch {
		t.Errorf("Head of a linked worktree on %q = %q", branch, got)
	}
	want, err := filepath.EvalSymlinks(main)
	if err != nil {
		t.Fatal(err)
	}
	if got := Main(tree); got != want {
		t.Errorf("Main of a linked worktree = %q, want %q", got, want)
	}
}
