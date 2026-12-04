package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// Owner slash repository, as GitHub spells it
var repository = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// Variables that hold the profile's GitHub account, handed to gh alone
var githubTokens = []string{"GH_TOKEN", "GITHUB_TOKEN"}

// Longest gh may take to post a comment
const githubLimit = 30 * time.Second

// Repository and number of a pull request an address names, owner/repo#number
func pullRequest(rest string) (string, int, error) {
	repo, number, ok := strings.Cut(strings.TrimSpace(rest), "#")
	n, err := strconv.Atoi(strings.TrimSpace(number))
	switch {
	case !ok || err != nil || n <= 0:
		return "", 0, runner.Permanent(fmt.Errorf("github needs a pull request after it, such as github:owner/repo#12, not %s.", rest))
	case !repository.MatchString(strings.TrimSpace(repo)):
		return "", 0, runner.Permanent(fmt.Errorf("%s is not a GitHub repository. Use the form owner/repo.", repo))
	}
	return strings.TrimSpace(repo), n, nil
}

func (t targets) checkPullRequest(_ *config.Config, rest string) error {
	_, _, err := pullRequest(rest)
	return err
}

// Posts the result as a comment on the pull request through gh, signed in with the profile's own GitHub account
func (t targets) github(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	repo, number, err := pullRequest(rest)
	if err != nil {
		return err
	}
	child := t.terminal.ChildEnv(cfg, nil)
	path, _ := terminal.PathKey(child)
	gh := packages.Which("gh", child[path])
	if gh == "" {
		return runner.Permanent(errors.New("The GitHub program gh is not installed, so the comment was not posted. Install it from cli.github.com."))
	}
	extra := map[string]string{}
	environ := cfg.Environ()
	for _, name := range githubTokens {
		if value := environ[name]; value != "" {
			extra["_ICEBATH_FORCE_"+name] = value
		}
	}
	body := strings.TrimSpace(delivery.Text)
	// The comment carries the mark of the result, and a result whose mark one of the newest comments of the pull request carries went there
	// already: a try again follows the one before within the day the ladder lasts
	if marked := mark(delivery); marked != "" {
		listed, err := t.host().Exec(ctx, cfg, runner.Process{Argv: []string{gh, "pr", "view", strconv.Itoa(number), "--repo", repo, "--json",
			"comments", "--jq", ".comments[-20:][].body"}, Name: "gh", Env: extra, Limit: githubLimit, Purpose: "delivery"})
		if err != nil {
			return fmt.Errorf("gh could not read the pull request's comments to avoid a duplicate post: %s", cmp.Or(strings.TrimSpace(listed.Err),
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
		return fmt.Errorf("gh could not post the comment: %s", cmp.Or(strings.TrimSpace(ran.Err), err.Error()))
	}
	return nil
}
