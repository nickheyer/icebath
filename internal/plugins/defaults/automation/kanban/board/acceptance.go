package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// Repository slug pattern: OWNER/REPO.
	contractRepo = lazyRegexp(`^(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)$`)
	// Canonical GitHub pull request URL pattern.
	contractPR = lazyRegexp(`^(?:https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([1-9][0-9]*))$`)
	// 40-character hex SHA pattern for a pull request head commit.
	headCommit = lazyRegexp(`^(?:[0-9a-f]{40})$`)
	// HTTP 401/403/404 status pattern from gh CLI output.
	refusedHTTP = lazyRegexp(`HTTP (40[134])`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// localOnly marks tasks that complete without verifying a pull request.
const localOnly = "local-only"

// acceptanceRecovery advises how to proceed when pull request acceptance fails.
const acceptanceRecovery = "Fix required failures, rerun infrastructure checks or wait, then retry completion. Use kanban_block if human " +
	"input is needed. Receipts remain on the task event log."

// Maximum duration for a single GitHub API call.
const githubLimit = 30 * time.Second

// Maximum GitHub API pages (100 items each) fetched before treating results as truncated.
const githubPages = 100

// Environment variables checked for profile-scoped GitHub tokens.
var githubTokens = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// Contract validates and normalizes a completion contract string.
func Contract(text string) (string, error) {
	switch text = strings.TrimSpace(text); {
	case text == "" || text == localOnly:
		return localOnly, nil
	case contractRepo().MatchString(text) || contractPR().MatchString(text):
		return text, nil
	}
	return "", errors.New("Completion contract must be local-only, OWNER/REPO, or an exact GitHub pull request URL such as " +
		"https://github.com/owner/repo/pull/12.")
}

// receipt stores the result of verifying a pull request's required checks.
type receipt struct {
	OK                     bool
	Classification, Detail string
	Contract, Head, PR     string
	Payload                map[string]any
}

// githubFailure distinguishes GitHub authorization errors from transient or missing evidence errors.
type githubFailure struct {
	refused bool
	words   string
}

func (e *githubFailure) Error() string { return e.words }

// requiredCheck identifies a status check context and optional GitHub App ID (0 allows any app).
type requiredCheck struct {
	context string
	app     int64
}

// checkReport represents a check run or commit status reported for the head commit.
type checkReport struct {
	id                    int64
	head, url, conclusion string
	// True for check runs (vs commit statuses), and whether the run completed.
	run, finished bool
}

// acceptance verifies the pull request for non-local contracts before committing completion, and returns nil for local-only tasks.
func (s *Store) acceptance(ctx context.Context, task Task, metadata map[string]any) (*receipt, error) {
	contract := strings.TrimSpace(task.Contract)
	if contract == "" || contract == localOnly {
		return nil, nil
	}
	published, _ := metadata["published_pr"].(string)
	published = strings.TrimSpace(published)
	// Upgrade a repository contract to the published PR URL if it matches case-insensitively.
	if match := contractPR().FindStringSubmatch(published); match != nil && strings.EqualFold(match[1], contract) {
		contract = published
	}
	r := &receipt{Contract: contract, Classification: "missing", PR: published, Payload: map[string]any{"checks": []any{}}}
	defer func() {
		r.Payload["ok"], r.Payload["classification"], r.Payload["head_sha"] = r.OK, r.Classification, strs.Nullable(r.Head)
		r.Payload["pr_url"], r.Payload["recovery"] = strs.Nullable(r.PR), acceptanceRecovery
		if r.Detail != "" {
			r.Payload["detail"] = r.Detail
		}
	}()
	assignee := strings.TrimSpace(task.Assignee)
	login := "the ambient gh account"
	if assignee != "" {
		login = fmt.Sprintf("the gh account for assignee profile '%s'", assignee)
		if !s.boards.known(assignee) {
			r.Classification = "auth"
			r.Detail = refusedDetail(fmt.Sprintf("assignee profile '%s' cannot be resolved", assignee), login)
			return r, nil
		}
	}
	declared := contractPR().MatchString(contract)
	ref := published
	if declared {
		ref = contract
	}
	match := contractPR().FindStringSubmatch(ref)
	if match == nil || !declared && !strings.EqualFold(match[1], contract) || declared && published != "" &&
		!strings.EqualFold(published, contract) {
		r.Detail = "Supply metadata.published_pr matching the persisted completion contract."
		return r, nil
	}
	r.PR = ref
	err := s.collect(ctx, s.settings(assignee), r, match[1], match[2])
	if failure, ok := errors.AsType[*githubFailure](err); ok && failure.refused {
		r.Classification, r.Detail = "auth", refusedDetail(failure.words, login)
	} else if err != nil {
		log.Warn().Str("task", task.ID).Str("pr", r.PR).Err(err).Msg("Failed to read pull request checks for task")
		r.Classification = "infra"
		r.Detail = "GitHub acceptance evidence unavailable or incomplete. Check gh authentication/API access and retry."
	}
	return r, nil
}

// refusedDetail formats an authorization error message for a rejected GitHub query.
func refusedDetail(refusal, login string) string {
	return fmt.Sprintf("GitHub refused the acceptance read (%s) as %s. Fix that profile's GitHub credentials/access to the repository, then "+
		"retry completion.", refusal, login)
}

// collect fetches required status checks for the PR's base branch and evaluates them against the head commit.
func (s *Store) collect(ctx context.Context, cfg *config.Config, r *receipt, repo, number string) error {
	owner, name, _ := strings.Cut(repo, "/")
	quotedOwner, _ := json.Marshal(owner)
	quotedName, _ := json.Marshal(name)
	query := "{repository(owner:" + string(quotedOwner) + ",name:" + string(quotedName) + "){pullRequest(number:" + number + "){headRefOid " +
		"baseRefName state baseRef{branchProtectionRule{requiredStatusChecks{context app{databaseId}}}}}}}"
	var answer struct {
		Data struct {
			Repository *struct {
				PullRequest *struct {
					Head    string `json:"headRefOid"`
					Base    string `json:"baseRefName"`
					State   string `json:"state"`
					BaseRef *struct {
						Protection *struct {
							Required []struct {
								Context string `json:"context"`
								App     *struct {
									ID int64 `json:"databaseId"`
								} `json:"app"`
							} `json:"requiredStatusChecks"`
						} `json:"branchProtectionRule"`
					} `json:"baseRef"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := s.github(ctx, cfg, &answer, "graphql", "-f", "query="+query); err != nil {
		return err
	}
	if len(answer.Errors) > 0 {
		return &githubFailure{words: "GitHub returned incomplete GraphQL evidence"}
	}
	if answer.Data.Repository == nil {
		return &githubFailure{refused: true, words: "HTTP 404 on graphql " + repo}
	}
	pr := answer.Data.Repository.PullRequest
	if pr == nil {
		return &githubFailure{words: "pull request " + number + " in " + repo + " was not found"}
	}
	r.Head = pr.Head
	if !headCommit().MatchString(pr.Head) || pr.State != "OPEN" && pr.State != "MERGED" {
		return &githubFailure{words: "PR is closed or current head is unavailable"}
	}
	var required []requiredCheck
	need := func(label string, app int64) {
		if check := (requiredCheck{context: label, app: max(app, 0)}); !slices.Contains(required, check) {
			required = append(required, check)
		}
	}
	if pr.BaseRef != nil && pr.BaseRef.Protection != nil {
		for _, check := range pr.BaseRef.Protection.Required {
			app := int64(0)
			if check.App != nil {
				app = check.App.ID
			}
			need(check.Context, app)
		}
	}
	whole := false
	for page := 1; page <= githubPages && !whole; page++ {
		var rules struct {
			Count  int `json:"n"`
			Checks []struct {
				Context string `json:"context"`
				App     *int64 `json:"app"`
			} `json:"checks"`
		}
		endpoint := fmt.Sprintf("repos/%s/rules/branches/%s?per_page=100&page=%d", repo, url.PathEscape(pr.Base), page)
		if err := s.github(ctx, cfg, &rules, endpoint, "--jq", `{n: length, checks: [.[] | select(.type == "required_status_checks") | `+
			`.parameters.required_status_checks[] | {context, app: .integration_id}]}`); err != nil {
			return err
		}
		for _, check := range rules.Checks {
			app := int64(0)
			if check.App != nil {
				app = *check.App
			}
			need(check.Context, app)
		}
		whole = rules.Count < 100
	}
	if !whole {
		return &githubFailure{words: "base branch exceeds the maximum rule pages supported"}
	}
	slices.SortFunc(required, orderChecks)
	kept := make([]any, len(required))
	for i, check := range required {
		kept[i] = map[string]any{"context": check.context, "app_id": appID(check.app)}
	}
	r.Payload["required"] = kept
	if len(required) == 0 {
		r.Detail = "No repository-required checks are configured. Explicitly use a local-only contract for non-CI tasks."
		return nil
	}
	type checkRun struct {
		ID         int64   `json:"id"`
		Name       string  `json:"name"`
		Status     string  `json:"status"`
		Conclusion *string `json:"conclusion"`
		Head       string  `json:"head_sha"`
		URL        string  `json:"url"`
		App        *int64  `json:"app"`
	}
	var runs []checkRun
	total := 0
	whole = false
	for page := 1; page <= githubPages && !whole; page++ {
		var answer struct {
			Total int        `json:"total"`
			Runs  []checkRun `json:"runs"`
		}
		endpoint := fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100&filter=latest&page=%d", repo, pr.Head, page)
		if err := s.github(ctx, cfg, &answer, endpoint, "--jq", `{total: .total_count, runs: [.check_runs[] | {id, name, status, `+
			`conclusion, head_sha, url: (.html_url // ""), app: .app.id}]}`); err != nil {
			return err
		}
		if page == 1 {
			total = answer.Total
		}
		runs = append(runs, answer.Runs...)
		whole = len(answer.Runs) < 100 || len(runs) >= total
	}
	if !whole {
		return &githubFailure{words: "head commit exceeds the maximum check-run pages supported"}
	}
	seen := map[int64]bool{}
	for _, run := range runs {
		seen[run.ID] = true
	}
	if len(seen) != total {
		return &githubFailure{words: "Incomplete check-run pagination"}
	}
	type commitStatus struct {
		ID      int64  `json:"id"`
		Context string `json:"context"`
		State   string `json:"state"`
		URL     string `json:"url"`
	}
	var statuses []commitStatus
	whole = false
	for page := 1; page <= githubPages && !whole; page++ {
		var answer []commitStatus
		endpoint := fmt.Sprintf("repos/%s/commits/%s/statuses?per_page=100&page=%d", repo, pr.Head, page)
		if err := s.github(ctx, cfg, &answer, endpoint, "--jq", `[.[] | {id, context, state, url: (.target_url // "")}]`); err != nil {
			return err
		}
		statuses = append(statuses, answer...)
		whole = len(answer) < 100
	}
	if !whole {
		return &githubFailure{words: "head commit exceeds the maximum commit status pages supported"}
	}
	var outcomes []string
	checks := []any{}
	for _, check := range required {
		var reports []checkReport
		for _, run := range runs {
			if run.Name == check.context && (check.app == 0 || run.App != nil && *run.App == check.app) {
				conclusion := ""
				if run.Conclusion != nil {
					conclusion = *run.Conclusion
				}
				reports = append(reports, checkReport{id: run.ID, head: run.Head, url: run.URL, conclusion: conclusion, run: true,
					finished: run.Status == "completed"})
			}
		}
		// Commit statuses do not have an app ID, so match the newest status only when any app is allowed.
		if check.app == 0 {
			var newest *commitStatus
			for i := range statuses {
				if statuses[i].Context == check.context && (newest == nil || statuses[i].ID > newest.ID) {
					newest = &statuses[i]
				}
			}
			if newest != nil {
				reports = append(reports, checkReport{id: newest.ID, head: pr.Head, url: newest.URL, conclusion: newest.State})
			}
		}
		if len(reports) == 0 {
			outcomes = append(outcomes, "missing")
			checks = append(checks, map[string]any{"name": check.context, "classification": "missing", "head_sha": pr.Head})
		}
		for _, report := range reports {
			classification := classifyCheck(report, pr.Head)
			outcomes = append(outcomes, classification)
			checks = append(checks, map[string]any{"name": check.context, "id": report.id, "url": strs.Nullable(report.url),
				"head_sha": report.head, "classification": classification, "conclusion": strs.Nullable(report.conclusion)})
		}
	}
	r.Payload["checks"] = checks
	var current struct {
		Head   string `json:"sha"`
		Base   string `json:"base"`
		State  string `json:"state"`
		Merged bool   `json:"merged"`
	}
	err := s.github(ctx, cfg, &current, "repos/"+repo+"/pulls/"+number, "--jq", `{sha: .head.sha, base: .base.ref, state, merged}`)
	if err != nil {
		return err
	}
	if current.Head != pr.Head || current.Base != pr.Base || current.State == "closed" && !current.Merged {
		r.Classification, r.Detail = "stale", "PR head/base changed while collecting evidence. Retry."
		return nil
	}
	r.Classification = "success"
	if len(outcomes) == 0 {
		r.Classification = "missing"
	}
	for _, outcome := range outcomes {
		if outcome != "success" {
			r.Classification = outcome
			break
		}
	}
	r.OK = r.Classification == "success"
	return nil
}

// orderChecks sorts required checks by context name, then app ID (0 first).
func orderChecks(a, b requiredCheck) int {
	if order := strings.Compare(a.context, b.context); order != 0 {
		return order
	}
	switch {
	case a.app < b.app:
		return -1
	case a.app > b.app:
		return 1
	}
	return 0
}

// appID converts a zero app ID to nil for JSON serialization.
func appID(app int64) any {
	if app == 0 {
		return nil
	}
	return app
}

// classifyCheck maps a check report to stale, pending, success, failure, or infra.
func classifyCheck(report checkReport, head string) string {
	switch {
	case report.head != head:
		return "stale"
	case report.run && !report.finished:
		return "pending"
	}
	switch report.conclusion {
	case "success", "failure", "pending":
		return report.conclusion
	}
	return "infra"
}

// github runs gh api for endpoint using profile GitHub credentials and unmarshals the JSON response into into.
func (s *Store) github(ctx context.Context, cfg *config.Config, into any, endpoint string, args ...string) error {
	host := s.boards.Host()
	if host == nil {
		return &githubFailure{words: "command execution is disabled in this instance"}
	}
	env := map[string]string{"GH_PROMPT_DISABLED": "1", "GH_NO_UPDATE_NOTIFIER": "1"}
	for _, name := range githubTokens {
		if value, ok := cfg.LookupEnv(name); ok {
			env["_ICEBATH_FORCE_"+name] = value
		}
	}
	argv := append([]string{"gh", "api", endpoint, "--hostname", "github.com"}, args...)
	ran, err := host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "gh", Env: env, Limit: githubLimit, Purpose: "kanban"})
	if err != nil {
		short, _, _ := strings.Cut(endpoint, "?")
		switch match := refusedHTTP().FindStringSubmatch(ran.Err); {
		case match != nil:
			return &githubFailure{refused: true, words: "HTTP " + match[1] + " on " + short}
		case ran.Code == 4:
			return &githubFailure{refused: true, words: "gh is not authenticated for " + short}
		}
		return &githubFailure{words: strs.Filled(ran.Err, err.Error())}
	}
	if strings.HasSuffix(ran.Out, "... [output cut]") {
		return &githubFailure{words: "gh output for " + endpoint + " exceeded the maximum size limit"}
	}
	if err := json.Unmarshal([]byte(ran.Out), into); err != nil {
		return &githubFailure{words: "gh returned invalid JSON for " + endpoint + ": " + err.Error()}
	}
	return nil
}
