package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// repository matches GitHub owner/repo identifiers, compiled on first use.
var repository = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`) })

// githubTokens lists environment variables forwarded to gh for authentication.
var githubTokens = []string{"GH_TOKEN", "GITHUB_TOKEN"}

// githubLimit is the timeout for each run of the gh program.
const githubLimit = 30 * time.Second

// pullRequest parses an owner/repo#number reference.
func pullRequest(rest string) (string, int, error) {
	repo, number, ok := strings.Cut(strings.TrimSpace(rest), "#")
	n, err := strconv.Atoi(strings.TrimSpace(number))
	switch {
	case !ok || err != nil || n <= 0:
		return "", 0, runner.Permanent(fmt.Errorf("github target requires a pull request reference, such as github:owner/repo#12, not %s.", rest))
	case !repository().MatchString(strings.TrimSpace(repo)):
		return "", 0, runner.Permanent(fmt.Errorf("%s is not a valid GitHub repository. Use owner/repo format.", repo))
	}
	return strings.TrimSpace(repo), n, nil
}

func (t targets) checkPullRequest(_ *config.Config, rest string) error {
	_, _, err := pullRequest(rest)
	return err
}

// github posts a delivery result as a pull request comment via gh.
func (t targets) github(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	repo, number, err := pullRequest(rest)
	if err != nil {
		return err
	}
	child := t.terminal.ChildEnv(cfg, nil)
	path, _ := terminal.PathKey(child)
	gh := packages.Which("gh", child[path])
	if gh == "" {
		return runner.Permanent(errors.New("GitHub CLI (gh) is not installed, so the comment could not be posted. Install it from cli.github.com."))
	}
	extra := map[string]string{}
	environ := cfg.Environ()
	for _, name := range githubTokens {
		if value := environ[name]; value != "" {
			extra["_ICEBATH_FORCE_"+name] = value
		}
	}
	body := strings.TrimSpace(delivery.Text)
	// Embed a delivery marker and check recent comments to prevent duplicate posts across retries.
	if marked := mark(delivery); marked != "" {
		listed, err := t.host().Exec(ctx, cfg, runner.Process{Argv: []string{gh, "pr", "view", strconv.Itoa(number), "--repo", repo, "--json",
			"comments", "--jq", ".comments[-20:][].body"}, Name: "gh", Env: extra, Limit: githubLimit, Purpose: "delivery"})
		if err != nil {
			return fmt.Errorf("gh failed to list pull request comments for duplicate check: %s", cmp.Or(strings.TrimSpace(listed.Err),
				err.Error()))
		}
		if strings.Contains(listed.Out, marked) {
			return nil
		}
		body += "\n\n" + marked
	}
	ran, err := t.host().Exec(ctx, cfg, runner.Process{Argv: []string{gh, "pr", "comment", strconv.Itoa(number), "--repo", repo, "--body-file", "-"},
		Name: "gh", Env: extra, Input: []byte(body), Limit: githubLimit, Purpose: "delivery"})
	if err != nil {
		return fmt.Errorf("gh failed to post comment: %s", cmp.Or(strings.TrimSpace(ran.Err), err.Error()))
	}
	return nil
}
