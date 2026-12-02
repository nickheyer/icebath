package references

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Longest a run of git for a reference may take
	gitTimeout = 30 * time.Second
	// Commits @git attaches at most, and those completion offers
	mostCommits = 10
)

// Why the git prefixes attach nothing on this computer, empty when git is there
func gitLacks(*config.Config) string {
	if git.Installed(nil) {
		return ""
	}
	return "git is not installed. Install git to attach the changes and the commits of a folder."
}

// @diff: the changes of the working tree of the session's checkout that are not staged
func (b *builtin) diff(ctx context.Context, ask references.Ask, _ references.Reference) (string, error) {
	return b.changes(ctx, ask, "diff")
}

// @staged: the changes staged for the next commit of the session's checkout
func (b *builtin) staged(ctx context.Context, ask references.Ask, _ references.Reference) (string, error) {
	return b.changes(ctx, ask, "diff", "--staged")
}

// @git:N: the last N commits of the session's checkout with their changes, 1 to 10, one when no number is given
func (b *builtin) log(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	count := 1
	if word := strings.TrimSpace(ref.Target); word != "" {
		n, err := strconv.Atoi(word)
		if err != nil {
			return "", fmt.Errorf("%q is no whole number of commits. Write @git:5 for the last five.", word)
		}
		count = n
	}
	return b.changes(ctx, ask, "log", fmt.Sprintf("-%d", min(max(count, 1), mostCommits)), "-p")
}

// Output of a run of git in the session's checkout as a block, headed by the command it ran: with no prompt, pager, hook, filter driver,
// external diff or text conversion of the repository's own, cut off when it holds more than one reference may attach
func (b *builtin) changes(ctx context.Context, ask references.Ask, args ...string) (string, error) {
	env, err := repository(ctx, ask.Folder)
	if err != nil {
		return "", err
	}
	label := "git " + strings.Join(args, " ")
	most := max(ask.Budget, 1)*charsPerToken + 1
	hardened := append([]string{"-c", "core.quotePath=false", args[0], "--no-ext-diff", "--no-textconv"}, args[1:]...)
	result, cut, err := git.Capped(ctx, ask.Folder, env, gitTimeout, most, hardened...)
	var timeout *git.TimeoutError
	switch {
	case errors.As(err, &timeout):
		return "", fmt.Errorf("%s did not finish within %s.", label, strs.Span(gitTimeout))
	case err != nil:
		return "", fmt.Errorf("%s could not run: %s", label, strs.Lower(strs.Full(err.Error())))
	case cut:
		return "", fmt.Errorf("What %s gives is larger than one reference may attach. Attach the files that changed with @file, or fewer "+
			"commits.", label)
	case result.Code != 0:
		return "", fmt.Errorf("%s failed: %s", label, strs.Lower(strs.Full(strings.TrimSpace(strs.Filled(result.Stderr, "git gave no reason")))))
	}
	content := strings.TrimSpace(result.Stdout)
	if content == "" {
		content = "(no output)"
	}
	return references.Block(ask, references.SignGit, label, "```diff\n"+content+"\n```"), nil
}

// Environment git runs in for the checkout the folder lies in, every filter driver of the repository's config turned off; an error when
// the folder lies in no checkout or its config includes what can't be followed with certainty
func repository(ctx context.Context, folder string) (map[string]string, error) {
	if folder == "" {
		return nil, errors.New("The session works in no folder, so there is no git checkout to read.")
	}
	root := tools.Worktree(folder)
	if root == "" {
		return nil, fmt.Errorf("The session's folder %s lies in no git checkout.", folder)
	}
	env := git.RepoEnv(ctx, nil, root)
	if env == nil {
		return nil, fmt.Errorf("git can't be run safely in %s, as its config includes files icebath can't follow with certainty.", root)
	}
	return env, nil
}

// Files a checkout holds under the folder that git does not ignore, slash separated and relative to it, at most the number given; false
// outside a checkout or where git can't list them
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

// The numbers of commits @git attaches, each with the commit it reaches back to, those the typed digits start
func (b *builtin) commits(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	env, err := repository(ctx, ask.Folder)
	if err != nil {
		return nil
	}
	result, _, err := git.Capped(ctx, ask.Folder, env, 5*time.Second, 1<<20, "log", fmt.Sprintf("-%d", mostCommits), "--format=%h %s")
	if err != nil || result.Code != 0 {
		return nil
	}
	var out []references.Offer
	for i, line := range git.Lines(result.Stdout) {
		n := strconv.Itoa(i + 1)
		if !strings.HasPrefix(n, strings.TrimSpace(typed)) || len(out) >= limit {
			continue
		}
		meta := "The last commit, " + line
		if i > 0 {
			meta = "The last " + strs.Count(i+1, "commit") + ", back to " + line
		}
		out = append(out, references.Offer{Text: "@git:" + n, Meta: strs.Clip(meta, 80)})
	}
	return out
}
