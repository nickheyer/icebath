package references

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum duration for git reference commands.
	gitTimeout = 30 * time.Second
	// Maximum commits attached by @git or offered in completion.
	mostCommits = 10
)

// Reports why git reference prefixes are unavailable, or empty when git is available. Sandboxed profiles run git inside
// the sandbox (or locally for mounted folders), so availability is checked when expanding a reference.
func (b *builtin) gitLacks(cfg *config.Config) string {
	if _, boxed := b.sandboxed(references.Ask{Config: cfg}); boxed || git.Installed(nil) {
		return ""
	}
	return "git is not installed. Install git to attach repository changes and commits."
}

// Expands @diff: to unstaged working tree changes.
func (b *builtin) diff(ctx context.Context, ask references.Ask, _ references.Reference) (string, error) {
	return b.changes(ctx, ask, "diff")
}

// Expands @staged: to staged changes.
func (b *builtin) staged(ctx context.Context, ask references.Ask, _ references.Reference) (string, error) {
	return b.changes(ctx, ask, "diff", "--staged")
}

// Expands @git:N: to the last N commits with diffs (clamped to 1..10).
func (b *builtin) log(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	count := 1
	if word := strings.TrimSpace(ref.Target); word != "" {
		n, err := strconv.Atoi(word)
		if err != nil {
			return "", fmt.Errorf("%q is not a valid commit count. Use @git:5 for the last five commits.", word)
		}
		count = n
	}
	return b.changes(ctx, ask, "log", fmt.Sprintf("-%d", min(max(count, 1), mostCommits)), "-p")
}

// Runs a hardened git command in ask.Folder and formats the diff output as a reference block. For sandboxed repositories,
// the command runs in the sandbox's working directory.
func (b *builtin) changes(ctx context.Context, ask references.Ask, args ...string) (string, error) {
	label := "git " + strings.Join(args, " ")
	most := max(ask.Budget, 1)*charsPerToken + 1
	if b.boxedRepository(ask) {
		out, cut, err := b.ran(ctx, ask, "", "git -c core.quotePath=false "+strs.Quote(hardened(args)...), most)
		switch {
		case err != nil:
			return "", fmt.Errorf("%s failed in the sandbox: %s", label, strs.Lower(err.Error()))
		case cut:
			return "", fmt.Errorf("%s output exceeds the single-reference size limit. Attach changed files with @file or request fewer commits.", label)
		}
		return references.Block(ask, references.SignGit, label, "```diff\n"+strs.Filled(strings.TrimSpace(out), "(no output)")+"\n```"), nil
	}
	env, err := repository(ctx, ask.Folder)
	if err != nil {
		return "", err
	}
	result, cut, err := git.Capped(ctx, ask.Folder, env, gitTimeout, most, append([]string{"-c", "core.quotePath=false"}, hardened(args)...)...)
	var timeout *git.TimeoutError
	switch {
	case errors.As(err, &timeout):
		return "", fmt.Errorf("%s did not finish within %s.", label, strs.Span(gitTimeout))
	case err != nil:
		return "", fmt.Errorf("%s could not run: %s", label, strs.Lower(strs.Full(err.Error())))
	case cut:
		return "", fmt.Errorf("%s output exceeds the single-reference size limit. Attach changed files with @file or request fewer commits.", label)
	case result.Code != 0:
		return "", fmt.Errorf("%s failed: %s", label, strs.Lower(strs.Full(strings.TrimSpace(strs.Filled(result.Stderr, "git did not print a reason")))))
	}
	content := strings.TrimSpace(result.Stdout)
	if content == "" {
		content = "(no output)"
	}
	return references.Block(ask, references.SignGit, label, "```diff\n"+content+"\n```"), nil
}

// Returns args, a git diff or git log command, with the flags that keep the programs a repository's config names from running: its
// diff drivers and, for a log, the signature check.
func hardened(args []string) []string {
	if args[0] == "log" {
		return git.LogArgs(args[1:]...)
	}
	return git.DiffArgs(args[1:]...)
}

// Returns a hardened git environment for the repository containing folder.
func repository(ctx context.Context, folder string) (map[string]string, error) {
	if folder == "" {
		return nil, errors.New("Session has no working directory, so there is no git repository to inspect.")
	}
	root := tools.Worktree(folder)
	if root == "" {
		return nil, fmt.Errorf("Session directory %s is not inside a git repository.", folder)
	}
	env := git.RepoEnv(ctx, nil, root)
	if env == nil {
		return nil, fmt.Errorf("Cannot run git safely in %s because its config includes files that cannot be verified.", root)
	}
	return env, nil
}

// Lists up to most non-ignored relative paths under folder using git ls-files, or false outside a repo.
func tracked(ctx context.Context, folder string, most int) ([]string, bool) {
	env, err := repository(ctx, folder)
	if err != nil {
		return nil, false
	}
	result, _, err := git.Capped(ctx, folder, env, gitTimeout, 8<<20, "-c", "core.quotePath=false", "ls-files", "--cached", "--others",
		"--exclude-standard", "-z", "--", ".")
	if err != nil || result.Code != 0 {
		return nil, false
	}
	var out []string
	seen := map[string]bool{}
	for _, name := range strings.Split(result.Stdout, "\x00") {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, filepath.ToSlash(name))
		if len(out) >= most {
			break
		}
	}
	return out, true
}

// Completes @git:N offers with recent commit summaries.
func (b *builtin) commits(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	if limit <= 0 {
		return nil
	}
	// A repository in the session's sandbox is not asked on every keystroke.
	if b.boxedRepository(ask) {
		return nil
	}
	env, err := repository(ctx, ask.Folder)
	if err != nil {
		return nil
	}
	result, _, err := git.Capped(ctx, ask.Folder, env, 5*time.Second, 1<<20, git.LogArgs(fmt.Sprintf("-%d", mostCommits), "--format=%h %s")...)
	if err != nil || result.Code != 0 {
		return nil
	}
	var out []references.Offer
	for i, line := range git.Lines(result.Stdout) {
		n := strconv.Itoa(i + 1)
		if !strings.HasPrefix(n, strings.TrimSpace(typed)) || len(out) >= limit {
			continue
		}
		meta := "Latest commit: " + line
		if i > 0 {
			meta = "Last " + strs.Count(i+1, "commit") + " (back to " + line + ")"
		}
		out = append(out, references.Offer{Text: "@git:" + n, Meta: meta})
	}
	return out
}
