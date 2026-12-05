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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	// A repository as a contract names it, OWNER/REPO
	contractRepo = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)$`)
	// Exact address of a pull request on GitHub, with its repository and its number
	contractPR = regexp.MustCompile(`^(?:https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([1-9][0-9]*))$`)
	// Commit a pull request's head is at, as GitHub names it
	headCommit = regexp.MustCompile(`^(?:[0-9a-f]{40})$`)
	// Refusal of GitHub that gh tells of
	refusedHTTP = regexp.MustCompile(`HTTP (40[134])`)
)

// Contract of a task its worker completes on its own word, no pull request read
const localOnly = "local-only"

// What a completion whose pull request did not pass is told to do
const acceptanceRecovery = "Fix required failures, rerun infrastructure checks or wait, then retry completion. Use kanban_block if human " +
	"input is needed. Receipts remain on the task event log."

// Longest one read of GitHub may take
const githubLimit = 30 * time.Second

// Most pages of one list GitHub gives that are read, a hundred items each. A list that goes on past them is evidence not read whole
const githubPages = 100

// Variables of the profile's GitHub account that gh signs in with
var githubTokens = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// Checks a completion contract as typed, the one it is kept as
func Contract(text string) (string, error) {
	switch text = strings.TrimSpace(text); {
	case text == "" || text == localOnly:
		return localOnly, nil
	case contractRepo.MatchString(text) || contractPR.MatchString(text):
		return text, nil
	}
	return "", errors.New("A completion contract is local-only, OWNER/REPO, or an exact GitHub pull request address, such as " +
		"https://github.com/owner/repo/pull/12.")
}

// What the read of a pull request found: whether the task may complete, how the checks stand and why, the contract the task is kept as,
// the head commit and the address of the pull request, and the payload of the pr_acceptance event that records it
type receipt struct {
	OK                     bool
	Classification, Detail string
	Contract, Head, PR     string
	Payload                map[string]any
}

// A read of GitHub that failed: refused when GitHub turned the account down, otherwise the evidence was not there to read
type githubFailure struct {
	refused bool
	words   string
}

func (e *githubFailure) Error() string { return e.words }

// A check the base branch of a pull request requires: its name, and the app that must report it, any app for zero
type requiredCheck struct {
	context string
	app     int64
}

// One report on the head of a pull request for a required check: a check run, or a commit status
type checkReport struct {
	id                    int64
	head, url, conclusion string
	// A check run rather than a status, and whether it finished
	run, finished bool
}

// Receipt of the pull request a non-local contract names, read before the transaction. nil for a local-only task
func (s *Store) acceptance(ctx context.Context, task Task, metadata map[string]any) (*receipt, error) {
	contract := strings.TrimSpace(task.Contract)
	if contract == "" || contract == localOnly {
		return nil, nil
	}
	published, _ := metadata["published_pr"].(string)
	published = strings.TrimSpace(published)
	// A contract naming a repository is kept as the pull request the worker published in it. GitHub names a repository in any case
	if match := contractPR.FindStringSubmatch(published); match != nil && strings.EqualFold(match[1], contract) {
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
		login = fmt.Sprintf("assignee profile '%s''s gh account", assignee)
		if !s.boards.known(assignee) {
			r.Classification = "auth"
			r.Detail = refusedDetail(fmt.Sprintf("assignee profile '%s' cannot be resolved", assignee), login)
			return r, nil
		}
	}
	declared := contractPR.MatchString(contract)
	ref := published
	if declared {
		ref = contract
	}
	match := contractPR.FindStringSubmatch(ref)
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
		log.Warn().Str("task", task.ID).Str("pr", r.PR).Err(err).Msg("The checks on a task's pull request could not be read")
		r.Classification = "infra"
		r.Detail = "GitHub acceptance evidence unavailable or incomplete. Check gh authentication/API access and retry."
	}
	return r, nil
}

// Detail of a receipt GitHub refused the read of, with what it refused and whose account read it
func refusedDetail(refusal, login string) string {
	return fmt.Sprintf("GitHub refused the acceptance read (%s) as %s. Fix that profile's GitHub credentials/access to the repository, then "+
		"retry completion.", refusal, login)
}

// Reads the checks the base branch of the pull request requires as they stand on its head, under the GitHub account of the settings, and
// classifies the receipt by them: success when every one passed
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
		return &githubFailure{words: "the pull request " + number + " of " + repo + " is not there"}
	}
	r.Head = pr.Head
	if !headCommit.MatchString(pr.Head) || pr.State != "OPEN" && pr.State != "MERGED" {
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
		return &githubFailure{words: "the base branch has more rule pages than icebath reads"}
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
		return &githubFailure{words: "the head commit has more check run pages than icebath reads"}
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
		return &githubFailure{words: "the head commit has more status pages than icebath reads"}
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
		// Commit statuses do not have an app, so only a check that any app can report accepts a status: the newest status with its name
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
		r.Classification, r.Detail = "stale", "PR head/base changed while collecting evidence; retry."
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

// Order of required checks: by name, then by the app that reports them, any app first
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

// App id of a required check as the receipt keeps it, null for any app
func appID(app int64) any {
	if app == 0 {
		return nil
	}
	return app
}

// How a report stands on the head: stale for another head, pending for a run not finished, otherwise success, failure or pending as it
// says, and infra for anything else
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

// Asks gh api of GitHub for the endpoint under the settings of the profile, its own GitHub token signing gh in and nothing prompted, and
// reads what it answered, through the jq filter given, into the value
func (s *Store) github(ctx context.Context, cfg *config.Config, into any, endpoint string, args ...string) error {
	host := s.boards.Host()
	if host == nil {
		return &githubFailure{words: "nothing runs programs in this icebath"}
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
		switch match := refusedHTTP.FindStringSubmatch(ran.Err); {
		case match != nil:
			return &githubFailure{refused: true, words: "HTTP " + match[1] + " on " + short}
		case ran.Code == 4:
			return &githubFailure{refused: true, words: "gh is signed in to no account for " + short}
		}
		return &githubFailure{words: strs.Filled(ran.Err, err.Error())}
	}
	if strings.HasSuffix(ran.Out, "... [output cut]") {
		return &githubFailure{words: "the answer of gh for " + endpoint + " was longer than icebath keeps"}
	}
	if err := json.Unmarshal([]byte(ran.Out), into); err != nil {
		return &githubFailure{words: "the answer of gh for " + endpoint + " is not JSON: " + err.Error()}
	}
	return nil
}
