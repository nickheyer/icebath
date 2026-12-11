package preview

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Issue is a Linear issue preview card.
type Issue struct {
	// Workspace and Identifier are canonical: an issue that moved teams answers under its new identifier.
	Workspace, Identifier string
	Title                 string
	// StateName is the workflow state's name, StateType one of the Linear state types and StateColor a hex color or "".
	StateName, StateType, StateColor string
	// Priority is 0 for none, then 1 (urgent) to 4 (low).
	Priority      int
	PriorityLabel string
	Assignee      string
	TeamKey       string
	TeamName      string
	ProjectName   string
	// Labels holds at most three labels.
	Labels    []Label
	Excerpt   string
	URL       string
	UpdatedAt string
	// Body is the description, at most 8192 characters, for attaching to a message; a card shows Excerpt.
	Body string
	// Stale marks the last known card, answered while a rate limit keeps lookups from going out.
	Stale bool
}

// Label is one issue label with its hex color, or "" when Linear gave none.
type Label struct {
	Name, Color string
}

// Linear lookup settings.
const (
	linearAPI     = "https://api.linear.app/graphql"
	linearAgent   = "icebath-linear-preview"
	linearTimeout = 8 * time.Second
	linearWait    = 3 * linearTimeout
	linearURL     = "https://linear.app/"
	labelsMost    = 3
	// linearKey is the variable holding a profile's Linear API key.
	linearKey = "LINEAR_API_KEY"
)

// How long Linear answers are cached: open issues move, completed and canceled ones settle, a missing one rarely appears within
// minutes, and failures, including Linear not being set up, retry soon so setting it up takes effect quickly.
const (
	linearActive  = 5 * time.Minute
	linearSettled = 30 * time.Minute
	linearMissing = 10 * time.Minute
)

// linearBudget is the preview budget of one profile's Linear key.
var linearBudget = rate{burst: 30, refill: 10.0 / 60}

// linearQuery asks for the issue and the organization the key belongs to, so an issue of another workspace never decorates a link.
const linearQuery = "query LinearIssuePreview($id: String!) { organization { urlKey } issue(id: $id) { identifier title description " +
	"url priority priorityLabel updatedAt state { name type color } assignee { name displayName } team { key name } project { name } " +
	"labels(first: 4) { nodes { name color } } } }"

// Workspace keys and identifiers as they appear in https://linear.app/<workspace>/issue/<KEY-N>, and label and state colors.
var (
	workspaceShape  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	identifierShape = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,9}-[1-9][0-9]{0,9}$`)
	colorShape      = regexp.MustCompile(`^#(?:[0-9A-Fa-f]{3}|[0-9A-Fa-f]{6})$`)
)

// stateTypes are Linear's workflow state types; settledStates are the ones that no longer move.
var (
	stateTypes    = []string{"triage", "backlog", "unstarted", "started", "completed", "canceled"}
	settledStates = []string{"completed", "canceled"}
	priorities    = []string{"No priority", "Urgent", "High", "Medium", "Low"}
)

// Reasons a Linear answer blames something other than the issue.
const (
	// unconfigured: no key, a rejected key.
	unconfigured = "unconfigured"
	// mismatch: the key belongs to another workspace.
	mismatch = "mismatch"
	// ambiguous: not found, and the answer did not name its workspace.
	ambiguous = "ambiguous"
)

// Failures a Linear lookup answers with.
var (
	linearLimited  = &Failure{Kind: Limited, Detail: "Linear's rate limit was reached, so the issue preview waits until it resets."}
	linearUnlinked = &Failure{Kind: Unlinked, Detail: "Linear is not connected for this profile. Set LINEAR_API_KEY to a Linear API key."}
	linearMissed   = &Failure{Kind: Missing, Detail: "The issue does not exist, or this profile's Linear key cannot see it."}
	linearDown     = &Failure{Kind: Down, Detail: "Linear could not be reached for the issue preview. Try again later."}
)

// CheckIssue returns workspace trimmed and identifier upper-cased when they name a valid issue, or an Invalid failure.
func CheckIssue(workspace, identifier string) (string, string, error) {
	workspace, identifier = strings.TrimSpace(workspace), strings.TrimSpace(identifier)
	if !workspaceShape.MatchString(workspace) {
		return "", "", &Failure{Kind: Invalid, Detail: "The workspace is not a valid Linear workspace key."}
	}
	if !identifierShape.MatchString(identifier) {
		return "", "", &Failure{Kind: Invalid, Detail: "The issue identifier must look like ENG-12."}
	}
	return workspace, strings.ToUpper(identifier), nil
}

// LinearReady reports whether cfg's profile holds a Linear API key.
func LinearReady(cfg *config.Config) bool {
	return linearSecret(cfg) != ""
}

// linearSecret returns the profile's own LINEAR_API_KEY; another profile's launch environment never answers.
func linearSecret(cfg *config.Config) string {
	value, _ := cfg.LookupEnv(linearKey)
	return strings.TrimSpace(value)
}

// Issue returns the preview of workspace's issue identifier, read with cfg's profile's LINEAR_API_KEY. Linear resolves the identifier
// inside the key's own organization, so an answer from another workspace is refused rather than shown.
func (p *Previews) Issue(ctx context.Context, cfg *config.Config, workspace, identifier string) (*Issue, error) {
	workspace, identifier, err := CheckIssue(workspace, identifier)
	if err != nil {
		return nil, err
	}
	key := cfg.Profile() + "\x00" + strings.ToLower(workspace) + "\x00" + identifier
	return p.issues.look(ctx, key, linearWait, linearDown, func(ctx context.Context, expired *Issue) (*Issue, *Failure, time.Duration) {
		answer, err := p.fetchIssue(ctx, cfg, workspace, identifier)
		if err == nil {
			card := answer.card(workspace, identifier)
			keep := linearActive
			if slices.Contains(settledStates, card.StateType) {
				keep = linearSettled
			}
			return card, nil, keep
		}
		u, _ := err.(*upstream)
		switch {
		case u == nil:
			return nil, linearDown, errorKeep
		case u.limited && expired != nil:
			stale := *expired
			stale.Stale = true
			return &stale, nil, 0
		case u.limited:
			return nil, linearLimited, 0
		case u.reason == unconfigured || u.status == 401 || u.status == 403:
			return nil, linearUnlinked, errorKeep
		case u.status == 404:
			return nil, linearMissed, linearMissing
		}
		return nil, linearDown, errorKeep
	})
}

// fetchIssue asks Linear with the profile's key, charged to the profile's Linear budget, and checks the answer's workspace.
func (p *Previews) fetchIssue(ctx context.Context, cfg *config.Config, workspace, identifier string) (*linearData, error) {
	secret := linearSecret(cfg)
	if secret == "" {
		return nil, &upstream{status: 404, reason: unconfigured}
	}
	budget := "linear\x00key\x00" + cfg.Profile()
	if !p.budget.admit(budget, linearBudget) {
		return nil, limitedFor(429, 0)
	}
	var data *linearData
	err := p.budget.upstreamCall(budget, func() error {
		var err error
		data, err = p.linearCall(ctx, cfg, budget, identifier, secret)
		return err
	})
	if err != nil {
		return nil, err
	}
	return data, data.checked(workspace)
}

// linearCall posts the issue query with secret in the Authorization header: a personal API key goes bare, and an OAuth value already
// starting "Bearer " is kept as it is. The key never appears anywhere else.
func (p *Previews) linearCall(ctx context.Context, cfg *config.Config, budget, identifier, secret string) (*linearData, error) {
	payload, err := json.Marshal(map[string]any{"query": linearQuery, "variables": map[string]string{"id": identifier}})
	if err != nil {
		return nil, &upstream{}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, linearAPI, bytes.NewReader(payload))
	if err != nil {
		return nil, &upstream{}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", linearAgent)
	request.Header.Set("Authorization", secret)
	response, err := httpx.Client(cfg.Getenv, linearTimeout).Do(request)
	if err != nil {
		return nil, &upstream{}
	}
	defer response.Body.Close()
	var answer linearAnswer
	if response.StatusCode != http.StatusOK {
		// Linear reports GraphQL failures such as rate limits and rejected keys as 400 with an errors list.
		if response.StatusCode == http.StatusTooManyRequests {
			return nil, limitedFor(429, linearCooldown(response.Header))
		}
		if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&answer) == nil && len(answer.Errors) > 0 {
			if found := linearError(answer.Errors, response.Header); found.limited || found.status != 0 {
				return nil, found
			}
		}
		status := response.StatusCode
		if status != 401 && status != 403 {
			status = max(status, 500)
		}
		return nil, &upstream{status: status}
	}
	if reserve, ok := linearReserve(response.Header); ok {
		p.budget.coolFor(budget, reserve)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, bodyMost)).Decode(&answer); err != nil {
		return nil, &upstream{}
	}
	if answer.Data != nil && (answer.Data.Issue != nil || answer.Data.Organization != nil) {
		return answer.Data, nil
	}
	if len(answer.Errors) > 0 {
		return nil, linearError(answer.Errors, response.Header)
	}
	if answer.Data != nil {
		return answer.Data, nil
	}
	return nil, &upstream{}
}

// linearError returns the failure a GraphQL errors list stands for.
func linearError(errs []graphError, h http.Header) *upstream {
	var codes []string
	var text strings.Builder
	for _, e := range errs {
		codes = append(codes, strings.ToUpper(e.Extensions.Code))
		text.WriteString(strings.ToLower(e.Message + " " + e.Extensions.Shown + " "))
	}
	said := text.String()
	switch {
	case slices.Contains(codes, "RATELIMITED") || strings.Contains(said, "rate limit"):
		return limitedFor(429, linearCooldown(h))
	case slices.Contains(codes, "AUTHENTICATION_ERROR") || strings.Contains(said, "authentication"):
		return &upstream{status: 401}
	case slices.Contains(codes, "FORBIDDEN"):
		return &upstream{status: 403}
	case strings.Contains(said, "not found") || strings.Contains(said, "could not find"):
		return &upstream{status: 404, reason: ambiguous}
	}
	return &upstream{}
}

// linearCooldown returns Retry-After, else the time until Linear's request quota resets, clamped.
func linearCooldown(h http.Header) time.Duration {
	if after, ok := httpx.RetryAfter(h.Get("Retry-After")); ok {
		return clamp(after)
	}
	return linearReset(h)
}

// linearReset returns the time until X-RateLimit-Requests-Reset, clamped. Linear sends epoch milliseconds.
func linearReset(h http.Header) time.Duration {
	reset, err := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Requests-Reset")), 64)
	if err != nil {
		return coolLeast
	}
	if reset > 1e12 {
		reset /= 1000
	}
	return clamp(time.Until(time.Unix(0, int64(reset*float64(time.Second)))))
}

// linearReserve returns a cooldown once a successful answer leaves less than a tenth of the request quota.
func linearReserve(h http.Header) (time.Duration, bool) {
	remaining, err1 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Requests-Remaining")), 64)
	limit, err2 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Requests-Limit")), 64)
	if err1 != nil || err2 != nil || limit <= 0 || remaining >= limit*reserveShare {
		return 0, false
	}
	return linearReset(h), true
}

// linearAnswer is a GraphQL answer to linearQuery.
type linearAnswer struct {
	Data   *linearData  `json:"data"`
	Errors []graphError `json:"errors"`
}

type graphError struct {
	Message    string `json:"message"`
	Extensions struct {
		Code  string `json:"code"`
		Shown string `json:"userPresentableMessage"`
	} `json:"extensions"`
}

type linearData struct {
	Organization *struct {
		URLKey string `json:"urlKey"`
	} `json:"organization"`
	Issue *linearIssue `json:"issue"`
}

type linearIssue struct {
	Identifier    string   `json:"identifier"`
	Title         string   `json:"title"`
	Description   *string  `json:"description"`
	URL           string   `json:"url"`
	Priority      *float64 `json:"priority"`
	PriorityLabel string   `json:"priorityLabel"`
	UpdatedAt     string   `json:"updatedAt"`
	State         *struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Color string `json:"color"`
	} `json:"state"`
	Assignee *struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"assignee"`
	Team *struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	} `json:"team"`
	Project *struct {
		Name string `json:"name"`
	} `json:"project"`
	Labels *struct {
		Nodes []struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"nodes"`
	} `json:"labels"`
}

// checked refuses an answer whose issue is not proven to belong to workspace: another workspace's key answers with its own issue of
// the same identifier, and an answer that does not name its workspace fails closed.
func (d *linearData) checked(workspace string) error {
	key := ""
	if d.Organization != nil {
		key = strings.TrimSpace(d.Organization.URLKey)
	}
	switch {
	case key != "" && !strings.EqualFold(key, workspace):
		return &upstream{status: 404, reason: mismatch}
	case key == "":
		return &upstream{status: 404, reason: ambiguous}
	case d.Issue == nil || strings.TrimSpace(d.Issue.Identifier) == "":
		return &upstream{status: 404}
	}
	return nil
}

// card normalizes a checked answer.
func (d *linearData) card(workspace, identifier string) *Issue {
	issue := d.Issue
	out := &Issue{Workspace: strings.ToLower(workspace), Identifier: identifier, Title: strings.TrimSpace(issue.Title),
		StateType: "unstarted", PriorityLabel: strings.TrimSpace(issue.PriorityLabel), UpdatedAt: strings.TrimSpace(issue.UpdatedAt)}
	if d.Organization != nil && strings.TrimSpace(d.Organization.URLKey) != "" {
		out.Workspace = strings.TrimSpace(d.Organization.URLKey)
	}
	if found := strings.ToUpper(strings.TrimSpace(issue.Identifier)); identifierShape.MatchString(found) {
		out.Identifier = found
	}
	if issue.State != nil {
		out.StateName, out.StateColor = strings.TrimSpace(issue.State.Name), color(issue.State.Color)
		if kind := strings.ToLower(strings.TrimSpace(issue.State.Type)); slices.Contains(stateTypes, kind) {
			out.StateType = kind
		}
	}
	if issue.Priority != nil {
		out.Priority = min(4, max(0, int(*issue.Priority)))
	}
	if out.PriorityLabel == "" {
		out.PriorityLabel = priorities[out.Priority]
	}
	if issue.Assignee != nil {
		out.Assignee = strings.TrimSpace(issue.Assignee.Name)
		if out.Assignee == "" {
			out.Assignee = strings.TrimSpace(issue.Assignee.DisplayName)
		}
	}
	if issue.Team != nil {
		out.TeamKey, out.TeamName = strings.TrimSpace(issue.Team.Key), strings.TrimSpace(issue.Team.Name)
	}
	if issue.Project != nil {
		out.ProjectName = strings.TrimSpace(issue.Project.Name)
	}
	if issue.Labels != nil {
		for _, node := range issue.Labels.Nodes {
			if name := strings.TrimSpace(node.Name); name != "" && len(out.Labels) < labelsMost {
				out.Labels = append(out.Labels, Label{Name: name, Color: color(node.Color)})
			}
		}
	}
	if issue.Description != nil {
		out.Excerpt, out.Body = Excerpt(*issue.Description), head(*issue.Description, excerptScan)
	}
	out.URL = strings.TrimSpace(issue.URL)
	if !strings.HasPrefix(out.URL, linearURL) {
		out.URL = linearURL + out.Workspace + "/issue/" + out.Identifier
	}
	return out
}

// color returns value when it is a hex color, else "".
func color(value string) string {
	value = strings.TrimSpace(value)
	if colorShape.MatchString(value) {
		return value
	}
	return ""
}
