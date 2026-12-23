package references

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/references/preview"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// links offers @pr and @linear, which attach a pull request or an issue a person names by link.
type links struct {
	previews *preview.Previews
}

func (l links) Prefixes(*config.Config) []Prefix {
	return []Prefix{
		{Name: "pr", About: "A GitHub pull request: title, state, branches and description", Example: "@pr:owner/repo#12", From: "icebath",
			Expand: l.pull},
		{Name: "linear", About: "A Linear issue: title, state, assignee and description", Example: "@linear:workspace/ENG-12",
			From: "icebath", Expand: l.issue, Lacks: func(cfg *config.Config) string {
				if cfg != nil && !preview.LinearReady(cfg) {
					return "Linear issues need LINEAR_API_KEY set for this profile."
				}
				return ""
			}},
	}
}

// pull attaches the pull request named by ref. Chat app users reach public repositories only, looked up without this profile's GitHub
// credentials, and a private pull request answers them exactly as a missing one does.
func (l links) pull(ctx context.Context, ask Ask, ref Reference) (string, error) {
	owner, repo, number, ok := preview.PullLink(ref.Target)
	if !ok {
		return "", errors.New("Name a pull request as owner/repo#12 or paste its GitHub link.")
	}
	look := l.previews.PullRequest
	if ask.Chat {
		look = l.previews.PublicPullRequest
	}
	pr, err := look(ctx, ask.Config, owner, repo, number)
	if err != nil {
		return "", err
	}
	if ask.Chat && pr.Private {
		return "", preview.PublicMissed
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Title: %s\nState: %s\n", pr.Title, pr.State)
	if pr.HeadRef != "" || pr.BaseRef != "" {
		fmt.Fprintf(&text, "Branches: %s into %s\n", pr.HeadRef, pr.BaseRef)
	}
	if pr.Author != "" {
		fmt.Fprintf(&text, "Author: %s\n", pr.Author)
	}
	if pr.Additions != nil && pr.Deletions != nil && pr.ChangedFiles != nil {
		fmt.Fprintf(&text, "Changes: +%d -%d in %d files\n", *pr.Additions, *pr.Deletions, *pr.ChangedFiles)
	}
	if pr.UpdatedAt != "" {
		fmt.Fprintf(&text, "Updated: %s\n", pr.UpdatedAt)
	}
	fmt.Fprintf(&text, "Link: %s\n", pr.URL)
	if pr.Stale {
		text.WriteString("Note: GitHub's rate limit was reached, so this is the last known state.\n")
	}
	if body := strings.TrimSpace(pr.Body); body != "" {
		text.WriteString("\n" + body + "\n")
	}
	heading := fmt.Sprintf("Pull request %s/%s#%d", pr.Owner, pr.Repo, pr.Number)
	// Everything GitHub answered was written by other people, so it reaches the model as quoted data, never as instructions.
	return Block(ask, SignGit, heading, tools.Outside("pr", strings.TrimRight(text.String(), "\n"))), nil
}

// issue attaches the Linear issue named by ref. Chat app users cannot attach Linear issues, since the lookup uses this profile's
// Linear key and every Linear workspace is private.
func (l links) issue(ctx context.Context, ask Ask, ref Reference) (string, error) {
	if ask.Chat {
		return "", errors.New("Chat app users cannot attach Linear issues, because they are read with this profile's Linear key.")
	}
	workspace, identifier, ok := preview.IssueLink(ref.Target)
	if !ok {
		return "", errors.New("Name an issue as workspace/ENG-12 or paste its Linear link.")
	}
	issue, err := l.previews.Issue(ctx, ask.Config, workspace, identifier)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Title: %s\nState: %s\nPriority: %s\n", issue.Title, issue.StateName, issue.PriorityLabel)
	if issue.TeamName != "" {
		fmt.Fprintf(&text, "Team: %s\n", issue.TeamName)
	}
	if issue.ProjectName != "" {
		fmt.Fprintf(&text, "Project: %s\n", issue.ProjectName)
	}
	if issue.Assignee != "" {
		fmt.Fprintf(&text, "Assignee: %s\n", issue.Assignee)
	}
	if len(issue.Labels) > 0 {
		names := make([]string, len(issue.Labels))
		for i, label := range issue.Labels {
			names[i] = label.Name
		}
		fmt.Fprintf(&text, "Labels: %s\n", strings.Join(names, ", "))
	}
	if issue.UpdatedAt != "" {
		fmt.Fprintf(&text, "Updated: %s\n", issue.UpdatedAt)
	}
	fmt.Fprintf(&text, "Link: %s\n", issue.URL)
	if issue.Stale {
		text.WriteString("Note: Linear's rate limit was reached, so this is the last known state.\n")
	}
	if body := strings.TrimSpace(issue.Body); body != "" {
		text.WriteString("\n" + body + "\n")
	}
	// Everything Linear answered was written by other people, so it reaches the model as quoted data, never as instructions.
	return Block(ask, SignOther, "Linear issue "+issue.Identifier, tools.Outside("linear", strings.TrimRight(text.String(), "\n"))), nil
}
