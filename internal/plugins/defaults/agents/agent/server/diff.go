package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// diffTimeout bounds each git command, and the full patch uses twice this limit.
	diffTimeout = 15 * time.Second
)

// diffMode returns the internal mode that a /diff mode flag selects, or "" for a word that is not a mode flag. The default mode compares
// the working tree against the index.
func diffMode(flag string) string {
	switch flag {
	case "staged", "--staged", "cached", "--cached":
		return "staged"
	case "all", "--all", "head":
		return "all"
	case "session":
		return "session"
	}
	return ""
}

// workingDiff stores diff stat, patch text, untracked files, or an error message.
type workingDiff struct {
	stat, patch string
	untracked   []string
	failure     string
}

// diffGit runs git without external diff drivers or textconv filters.
func diffGit(ctx context.Context, dir string, env map[string]string, timeout time.Duration, args ...string) (*git.Result, error) {
	if len(args) > 0 && args[0] == "diff" {
		args = git.DiffArgs(args[1:]...)
	}
	return git.Run(ctx, dir, env, timeout, nil, append([]string{"-c", "core.quotePath=false"}, args...)...)
}

// gitFailure formats a user-facing error message for a failed git invocation.
func gitFailure(err error) string {
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return "git is not installed, or not on your PATH. Install git to use /diff."
	}
	if _, ok := errors.AsType[*git.TimeoutError](err); ok {
		return "git took too long to list the changes. Try /diff --stat, or name fewer paths."
	}
	return "git failed. " + strs.Full(err.Error())
}

// collect gathers git diff stat, patch, and untracked files for dir in the given mode.
func collect(ctx context.Context, dir, mode string, paths []string) workingDiff {
	env := git.Env(ctx, nil)
	inside, err := git.Run(ctx, dir, env, 5*time.Second, nil, "rev-parse", "--is-inside-work-tree")
	switch {
	case err != nil:
		return workingDiff{failure: gitFailure(err)}
	case inside.Code != 0:
		return workingDiff{failure: "This session's folder is not in a git repository, so there are no git changes to show."}
	}
	// A diff reads the working tree through the filter programs the repository's config names, so it runs with those turned off.
	if env = git.RepoEnv(ctx, nil, dir); env == nil {
		return workingDiff{failure: "git cannot run safely in this folder, because the repository's git config includes files that could " +
			"not be checked. Remove the include from the repository's config, then run /diff again."}
	}
	base := []string{"diff"}
	switch mode {
	case "staged":
		base = append(base, "--cached")
	case "all":
		base = append(base, "HEAD")
	}
	var pathspec []string
	if len(paths) > 0 {
		pathspec = append([]string{"--"}, paths...)
	}
	stat, err := diffGit(ctx, dir, env, diffTimeout, slices.Concat(base, []string{"--stat"}, pathspec)...)
	if err != nil {
		return workingDiff{failure: gitFailure(err)}
	}
	patch, err := diffGit(ctx, dir, env, 2*diffTimeout, slices.Concat(base, pathspec)...)
	if err != nil {
		return workingDiff{failure: gitFailure(err)}
	}
	out := workingDiff{stat: strings.TrimSpace(stat.Stdout), patch: strings.TrimSpace(patch.Stdout)}
	if mode == "staged" || len(paths) > 0 {
		return out
	}
	listed, err := git.Run(ctx, dir, env, diffTimeout, nil, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return workingDiff{failure: gitFailure(err)}
	}
	if listed.Code == 0 {
		for _, line := range strings.Split(listed.Stdout, "\n") {
			if line = strings.TrimSuffix(line, "\r"); strings.TrimSpace(line) != "" {
				out.untracked = append(out.untracked, line)
			}
		}
	}
	var chunks []string
	for _, file := range out.untracked {
		if added, err := diffGit(ctx, dir, env, diffTimeout, "diff", "--no-index", "--", os.DevNull, file); err == nil {
			if text := strings.TrimRight(added.Stdout, "\n"); strings.TrimSpace(text) != "" {
				chunks = append(chunks, text)
			}
		}
	}
	if len(chunks) > 0 {
		out.patch = strings.TrimSpace(out.patch + "\n" + strings.Join(chunks, "\n"))
	}
	return out
}

// Diff returns the git or session-checkpoint changes for a session, supporting staged, all, session, --stat, and path filters. It only
// reads the session, so a session nobody runs here is read as stored (readRun).
func (a *Agent) Diff(ctx context.Context, id, argument string) (string, error) {
	r, err := a.readRun(ctx, id)
	if err != nil {
		return "", err
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	mode, summary := "working", false
	var paths []string
	for words := strings.Fields(argument); len(words) > 0; {
		word := words[0]
		lower := strings.ToLower(word)
		switch words = words[1:]; {
		case word == "--":
			paths, words = append(paths, words...), nil
		case lower == "--stat" || lower == "stat":
			summary = true
		case diffMode(lower) != "" && len(paths) == 0:
			mode = diffMode(lower)
		default:
			paths = append(paths, word)
		}
	}
	var found workingDiff
	if mode == "session" {
		scope := checkpoints.For(a.settings(r), session.GetDirectory(), a.terminal)
		switch {
		case !scope.Enabled():
			return "", errors.New(checkpoints.NotEnabled + "\nPlain /diff still works, because it uses git.")
		case scope.Refusal != "":
			return "", errors.New(scope.Refusal)
		}
		diff, err := scope.SessionDiffContext(ctx, scope.Directory)
		if err != nil {
			return "", err
		}
		found = workingDiff{stat: diff.Stat, patch: diff.Patch}
	} else {
		found = collect(ctx, session.GetDirectory(), mode, paths)
	}
	if found.failure != "" {
		return "", errors.New(found.failure)
	}
	return rendered(found, summary), nil
}

// rendered formats the diff stat, untracked files, and patch as Markdown.
func rendered(d workingDiff, summary bool) string {
	if d.stat == "" && d.patch == "" && len(d.untracked) == 0 {
		return "No changes to show."
	}
	var parts []string
	if d.stat != "" {
		parts = append(parts, "```\n"+d.stat+"\n```")
	}
	if len(d.untracked) > 0 {
		var lines []string
		for _, file := range d.untracked {
			lines = append(lines, "+ "+file)
		}
		parts = append(parts, "**Untracked files**\n```\n"+strings.Join(lines, "\n")+"\n```")
	}
	if !summary && d.patch != "" {
		parts = append(parts, "```diff\n"+d.patch+"\n```")
	}
	return strings.Join(parts, "\n\n")
}
