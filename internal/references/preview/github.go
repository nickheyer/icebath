package preview

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// PullRequest is a GitHub pull request preview card.
type PullRequest struct {
	// Owner and Repo are canonical: they follow a repository that moved.
	Owner, Repo string
	Number      int64
	Title       string
	// State is "open", "draft", "merged" or "closed".
	State         string
	Draft, Merged bool
	// HeadRef is the branch the changes come from and BaseRef the branch they merge into.
	HeadRef, BaseRef string
	// Author is the author's GitHub login.
	Author  string
	Excerpt string
	URL     string
	Private bool
	// Additions, Deletions and ChangedFiles are nil when GitHub did not report them.
	Additions, Deletions, ChangedFiles *int64
	UpdatedAt                          string
	// Body is the description, at most 8192 characters, for attaching to a message; a card shows Excerpt.
	Body string
	// Stale marks the last known card, answered while a rate limit keeps lookups from going out.
	Stale bool
}

// GitHub lookup settings.
const (
	githubAPI     = "https://api.github.com"
	githubAgent   = "icebath-pr-preview"
	githubTimeout = 8 * time.Second
	ghTimeout     = 10 * time.Second
	// githubWait is how long a lookup waits for one already in flight: at most two REST calls and one gh call.
	githubWait = 3*githubTimeout + ghTimeout
	// ghKeep is how long the gh command's sign-in, or its absence, is remembered per profile.
	ghKeep = 5 * time.Minute
	// bodyMost bounds a decoded GitHub answer.
	bodyMost = 4 << 20
	// numberMost is the largest pull request number GitHub issues.
	numberMost = 1<<31 - 1
)

// How long GitHub answers are cached: open and draft pull requests move, merged and closed ones settle, a missing one rarely appears
// within minutes, and failures retry soon.
const (
	githubActive  = 5 * time.Minute
	githubSettled = 30 * time.Minute
	githubMissing = 10 * time.Minute
)

// GitHub preview budgets: at most 600 lookups an hour of a signed-in profile's 5,000, and 30 an hour of the 60 GitHub allows one
// address without credentials, shared by every profile.
var (
	githubSigned = rate{burst: 30, refill: 10.0 / 60}
	githubAnon   = rate{burst: 10, refill: 1.0 / 120}
)

// Owner, repository and number checks: logins are letters, digits and single inner hyphens, at most 39 characters; repository names
// are letters, digits, dots, hyphens and underscores.
var (
	ownerShape = regexp.MustCompile(`^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*$`)
	repoShape  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ghCredentials are the variables gh reads before its own sign-in. The process environment belongs to whoever started icebath, so
// they never reach a gh started for a profile; the profile's own tokens are read before gh runs.
var ghCredentials = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR", "GH_HOST"}

// Failures a GitHub lookup answers with.
var (
	githubLimited = &Failure{Kind: Limited, Detail: "GitHub's rate limit was reached, so the pull request preview waits until it resets."}
	githubMissed  = &Failure{Kind: Missing, Detail: "The pull request does not exist, or this profile's GitHub credentials cannot see it."}
	// PublicMissed answers a lookup without credentials for a pull request that does not exist and for one in a private repository
	// alike, so the answer never tells the two apart.
	PublicMissed = &Failure{Kind: Missing, Detail: "The pull request does not exist or is not in a public repository."}
	githubDown   = &Failure{Kind: Down, Detail: "GitHub could not be reached for the pull request preview. Try again later."}
)

// CheckPull returns owner and repo trimmed when they and number name a valid pull request, or an Invalid failure.
func CheckPull(owner, repo string, number int64) (string, string, error) {
	owner, repo = strings.TrimSpace(owner), strings.TrimSpace(repo)
	switch {
	case len(owner) > 39 || !ownerShape.MatchString(owner):
		return "", "", &Failure{Kind: Invalid, Detail: "The repository owner is not a valid GitHub login."}
	case !repoShape.MatchString(repo) || repo == "." || repo == "..":
		return "", "", &Failure{Kind: Invalid, Detail: "The repository name is not a valid GitHub repository name."}
	case number < 1 || number > numberMost:
		return "", "", &Failure{Kind: Invalid, Detail: "The pull request number must be a whole number from 1 to 2147483647."}
	}
	return owner, repo, nil
}

// PullRequest returns the preview of owner/repo#number as cfg's profile sees it. Credentials, in order: the profile's GH_TOKEN or
// GITHUB_TOKEN, the gh command's sign-in (remembered for five minutes), GitHub without credentials for public repositories, and gh
// itself when no token could be read but gh is installed, since its own credential store may still reach a private repository.
func (p *Previews) PullRequest(ctx context.Context, cfg *config.Config, owner, repo string, number int64) (*PullRequest, error) {
	return p.pull(ctx, cfg, owner, repo, number, false)
}

// PublicPullRequest returns the preview of owner/repo#number as anyone sees it: GitHub is asked without credentials, the profile's and
// gh's alike, and charged to the shared budget for lookups without them. A pull request of a private repository answers PublicMissed,
// exactly as a missing one does, so a person without access to the profile learns nothing about its private repositories and spends none
// of its quota.
func (p *Previews) PublicPullRequest(ctx context.Context, cfg *config.Config, owner, repo string, number int64) (*PullRequest, error) {
	return p.pull(ctx, cfg, owner, repo, number, true)
}

// pull answers PullRequest, or PublicPullRequest when public is set. The two keep apart cache entries, so an answer read with
// credentials never answers a public lookup.
func (p *Previews) pull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, public bool) (*PullRequest, error) {
	owner, repo, err := CheckPull(owner, repo, number)
	if err != nil {
		return nil, err
	}
	key := cfg.Profile() + "\x00" + strings.ToLower(owner) + "/" + strings.ToLower(repo) + "#" + strconv.FormatInt(number, 10)
	missed := githubMissed
	if public {
		key, missed = "public\x00"+key, PublicMissed
	}
	return p.pulls.look(ctx, key, githubWait, githubDown, func(ctx context.Context, expired *PullRequest) (*PullRequest, *Failure,
		time.Duration) {
		token := ""
		if !public {
			token = p.githubToken(ctx, cfg)
		}
		var raw rawPull
		err := p.fetchPull(ctx, cfg, owner, repo, number, token, public, &raw)
		if err == nil {
			card, ok := raw.card(owner, repo, number)
			if ok && public && card.Private {
				return nil, PublicMissed, githubMissing
			}
			if ok {
				keep := githubActive
				if card.State == "merged" || card.State == "closed" {
					keep = githubSettled
				}
				return card, nil, keep
			}
			err = &upstream{}
		}
		u, _ := err.(*upstream)
		switch {
		case u == nil:
			return nil, githubDown, errorKeep
		case u.limited && expired != nil:
			// Never cached: the next lookup after the cooldown or refill goes upstream again.
			stale := *expired
			stale.Stale = true
			return &stale, nil, 0
		case u.limited:
			return nil, githubLimited, 0
		case u.status == 404:
			// GitHub answers 404 for a private repository the credentials cannot see.
			return nil, missed, githubMissing
		case u.status == 401 || u.status == 403:
			// Rejected credentials are retried soon, so a fixed token or sign-in takes effect quickly.
			return nil, missed, errorKeep
		}
		return nil, githubDown, errorKeep
	})
}

// githubKey returns the budget a lookup is charged to: the profile's own when it signs in, one shared budget otherwise, since GitHub's
// limit without credentials is per address.
func githubKey(cfg *config.Config, token string) (string, rate) {
	if token != "" {
		return "github\x00signed\x00" + cfg.Profile(), githubSigned
	}
	return "github\x00anon", githubAnon
}

// fetchPull runs one lookup, normally one upstream call, into raw. A second call follows only an answer that blames the credentials:
// a rejected (401) or denied (403) token is retried without it, and with no token a repository GitHub hides (404 or 403) is asked of
// gh, unless the lookup is public, which never reaches gh's credentials. Rate limits, server errors and network failures never fan out.
func (p *Previews) fetchPull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, token string, public bool,
	raw *rawPull) error {
	key, r := githubKey(cfg, token)
	if !p.budget.admit(key, r) {
		return limitedFor(429, 0)
	}
	if token != "" {
		err := p.budget.upstreamCall(key, func() error { return p.restPull(ctx, cfg, owner, repo, number, token, raw) })
		u, ok := err.(*upstream)
		if !ok {
			return err
		}
		if u.status == 401 && envToken(cfg) == "" {
			// A revoked gh sign-in: forget it so the next lookup asks gh again.
			p.tokens.forget(cfg.Profile())
		}
		if u.status != 401 && !denied(u) {
			return err
		}
	}
	anon, anonRate := githubKey(cfg, "")
	if token != "" {
		// Charged to the signed-in budget above, the retry without credentials still stays inside the shared budget and cooldown.
		if !p.budget.admit(anon, anonRate) {
			return limitedFor(429, 0)
		}
	} else if p.budget.cooling(anon) {
		return limitedFor(429, 0)
	}
	err := p.budget.upstreamCall(anon, func() error { return p.restPull(ctx, cfg, owner, repo, number, "", raw) })
	if u, ok := err.(*upstream); ok && token == "" && !public && (u.status == 404 || denied(u)) && ghPath(cfg) != "" {
		return p.budget.upstreamCall(anon, func() error { return ghPull(ctx, cfg, owner, repo, number, raw) })
	}
	return err
}

// denied reports whether u is a permission answer rather than a rate limit.
func denied(u *upstream) bool { return u.status == 403 && !u.limited }

// restPull asks GitHub's REST API for the pull request, with token in the Authorization header when it is set. The token never
// appears anywhere else: not in an error, a log line or a card.
func (p *Previews) restPull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, token string, raw *rawPull) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+"/repos/"+owner+"/"+repo+"/pulls/"+
		strconv.FormatInt(number, 10), nil)
	if err != nil {
		return &upstream{}
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", githubAgent)
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := httpx.Client(cfg.Getenv, githubTimeout).Do(request)
	if err != nil {
		return &upstream{}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return &upstream{status: response.StatusCode, limited: githubLimitedAnswer(response.StatusCode, response.Header),
			cool: githubCooldown(response.StatusCode, response.Header)}
	}
	if reserve, ok := githubReserve(response.Header); ok {
		key, _ := githubKey(cfg, token)
		p.budget.coolFor(key, reserve)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, bodyMost)).Decode(raw); err != nil {
		return &upstream{}
	}
	return nil
}

// githubLimitedAnswer reports whether status and h are a rate-limit answer: 429, or 403 with Retry-After or no requests remaining.
func githubLimitedAnswer(status int, h http.Header) bool {
	return status == http.StatusTooManyRequests || status == http.StatusForbidden &&
		(h.Get("Retry-After") != "" || strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0")
}

// githubCooldown returns how long to stay away after a rate-limit answer: Retry-After, else until X-RateLimit-Reset, clamped.
func githubCooldown(status int, h http.Header) time.Duration {
	if !githubLimitedAnswer(status, h) {
		return 0
	}
	if after, ok := httpx.RetryAfter(h.Get("Retry-After")); ok {
		return clamp(after)
	}
	return githubReset(h)
}

// githubReset returns the time until X-RateLimit-Reset (epoch seconds), clamped, or the shortest cooldown when it is absent.
func githubReset(h http.Header) time.Duration {
	reset, err := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 64)
	if err != nil {
		return coolLeast
	}
	return clamp(time.Until(time.Unix(0, int64(reset*float64(time.Second)))))
}

// githubReserve returns a cooldown once a successful answer leaves less than a tenth of the quota.
func githubReserve(h http.Header) (time.Duration, bool) {
	remaining, err1 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Remaining")), 64)
	limit, err2 := strconv.ParseFloat(strings.TrimSpace(h.Get("X-RateLimit-Limit")), 64)
	if err1 != nil || err2 != nil || limit <= 0 || remaining >= limit*reserveShare {
		return 0, false
	}
	return githubReset(h), true
}

// envToken returns the profile's own GH_TOKEN or GITHUB_TOKEN; another profile's launch environment never answers.
func envToken(cfg *config.Config) string {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if value, ok := cfg.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// githubToken returns the profile's token, else the gh command's sign-in for github.com, else "".
func (p *Previews) githubToken(ctx context.Context, cfg *config.Config) string {
	if token := envToken(cfg); token != "" {
		return token
	}
	return p.tokens.read(ctx, cfg.Profile(), func(ctx context.Context) string { return ghToken(ctx, cfg) })
}

// ghEnv returns the environment of a gh started for cfg's profile: the process environment without GitHub credentials or gh settings,
// plus the profile's own GH_CONFIG_DIR, so a profile never signs in as whoever started icebath.
func ghEnv(cfg *config.Config) map[string]string {
	env := maps.Clone(cfg.ProcessEnv())
	for name := range env {
		for _, credential := range ghCredentials {
			if strings.EqualFold(name, credential) {
				delete(env, name)
			}
		}
	}
	if dir, ok := cfg.LookupEnv("GH_CONFIG_DIR"); ok && strings.TrimSpace(dir) != "" {
		env["GH_CONFIG_DIR"] = strings.TrimSpace(dir)
	}
	env["GH_PROMPT_DISABLED"] = "1"
	return env
}

// ghPath returns the gh command icebath manages or finds on PATH, or "" when there is none.
func ghPath(cfg *config.Config) string {
	found, err := exec.LookPath(packages.Lookup(packages.GH, ghEnv(cfg)))
	if err != nil {
		return ""
	}
	return found
}

// ghRun runs gh with args for cfg's profile within the gh time limit and returns its output and whether it exited cleanly.
func ghRun(ctx context.Context, cfg *config.Config, args ...string) (stdout, stderr string, ok bool) {
	gh := ghPath(cfg)
	if gh == "" {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(ctx, ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, args...)
	cmd.Env = proc.Environ(ghEnv(cfg))
	terminal.NewSession(cmd)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := terminal.SignalGroup(cmd.Process.Pid, true); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	return out.String(), errs.String(), err == nil
}

// ghToken returns the gh command's sign-in token for github.com, or "".
func ghToken(ctx context.Context, cfg *config.Config) string {
	out, _, ok := ghRun(ctx, cfg, "auth", "token", "--hostname", "github.com")
	if !ok {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(line)
}

// ghPull asks gh for the pull request on github.com, whatever host gh is set up for.
func ghPull(ctx context.Context, cfg *config.Config, owner, repo string, number int64, raw *rawPull) error {
	out, errs, ok := ghRun(ctx, cfg, "api", "--hostname", "github.com", "repos/"+owner+"/"+repo+"/pulls/"+strconv.FormatInt(number, 10))
	if !ok {
		said := errs + out
		switch {
		case strings.Contains(said, "HTTP 429") || strings.Contains(strings.ToLower(said), "rate limit"):
			return limitedFor(429, coolLeast)
		case strings.Contains(said, "HTTP 404") || strings.Contains(said, "Not Found"):
			return &upstream{status: 404}
		}
		return &upstream{}
	}
	if err := json.Unmarshal([]byte(out), raw); err != nil {
		return &upstream{}
	}
	return nil
}

// rawPull is the part of GitHub's pull request answer a card reads.
type rawPull struct {
	Title    string  `json:"title"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	Merged   bool    `json:"merged"`
	MergedAt *string `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
		} `json:"repo"`
	} `json:"base"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body         *string `json:"body"`
	HTMLURL      string  `json:"html_url"`
	Additions    *int64  `json:"additions"`
	Deletions    *int64  `json:"deletions"`
	ChangedFiles *int64  `json:"changed_files"`
	UpdatedAt    string  `json:"updated_at"`
}

// card normalizes raw, or reports false when GitHub's answer has no title.
func (raw *rawPull) card(owner, repo string, number int64) (*PullRequest, bool) {
	title := strings.TrimSpace(raw.Title)
	if title == "" {
		return nil, false
	}
	state := "open"
	switch {
	case raw.Merged || raw.MergedAt != nil && *raw.MergedAt != "":
		state = "merged"
	case strings.EqualFold(raw.State, "closed"):
		state = "closed"
	case raw.Draft:
		state = "draft"
	}
	out := &PullRequest{Owner: owner, Repo: repo, Number: number, Title: title, State: state, Draft: raw.Draft, Merged: state == "merged",
		HeadRef: raw.Head.Ref, BaseRef: raw.Base.Ref, Author: raw.User.Login, Private: raw.Base.Repo.Private, Additions: raw.Additions,
		Deletions: raw.Deletions, ChangedFiles: raw.ChangedFiles, UpdatedAt: raw.UpdatedAt,
		URL: "https://github.com/" + owner + "/" + repo + "/pull/" + strconv.FormatInt(number, 10)}
	if canonOwner, canonRepo, ok := strings.Cut(raw.Base.Repo.FullName, "/"); ok && canonOwner != "" && canonRepo != "" {
		out.Owner, out.Repo = canonOwner, canonRepo
	}
	if raw.HTMLURL != "" {
		out.URL = raw.HTMLURL
	}
	if raw.Body != nil {
		out.Excerpt, out.Body = Excerpt(*raw.Body), head(*raw.Body, excerptScan)
	}
	return out, true
}

// token is a remembered gh sign-in, "" when gh had none.
type token struct {
	value string
	at    time.Time
}

// tokenFlight is a gh sign-in read in progress that other lookups of the profile wait on.
type tokenFlight struct {
	done  chan struct{}
	value string
}

// tokens remembers the gh sign-in per profile. Its lock guards only the maps: gh runs outside it, so one profile's slow gh never holds
// up another profile's lookup, and concurrent lookups of one profile share a single gh run.
type tokens struct {
	mu      sync.Mutex
	known   map[string]token
	flights map[string]*tokenFlight
}

// read returns the remembered sign-in of profile, or runs ask once for every concurrent caller and remembers its answer.
func (t *tokens) read(ctx context.Context, profile string, ask func(ctx context.Context) string) string {
	t.mu.Lock()
	if known, ok := t.known[profile]; ok && time.Since(known.at) < ghKeep {
		t.mu.Unlock()
		return known.value
	}
	if f, ok := t.flights[profile]; ok {
		t.mu.Unlock()
		timer := time.NewTimer(2 * ghTimeout)
		defer timer.Stop()
		select {
		case <-f.done:
			return f.value
		case <-timer.C:
			return ""
		case <-ctx.Done():
			return ""
		}
	}
	f := &tokenFlight{done: make(chan struct{})}
	t.flights[profile] = f
	t.mu.Unlock()
	value := ask(context.WithoutCancel(ctx))
	t.mu.Lock()
	if t.flights[profile] == f {
		delete(t.flights, profile)
		t.known[profile] = token{value: value, at: time.Now()}
	}
	t.mu.Unlock()
	f.value = value
	close(f.done)
	return value
}

// forget drops the remembered sign-in of profile.
func (t *tokens) forget(profile string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.known, profile)
}

func (t *tokens) clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.known)
	clear(t.flights)
}
