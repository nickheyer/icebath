package update

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// githubTimeout is the HTTP timeout for GitHub API requests.
const githubTimeout = 60 * time.Second

// answerLimit is the maximum response size for non-asset GitHub requests.
const answerLimit = 32 << 20

// commitShape matches 40-character lowercase hex commit SHAs.
var commitShape = lazyRegexp(`^[0-9a-f]{40}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// repo stores parsed repository web, API, owner, and name fields.
type repo struct {
	Web, API, Owner, Name string
}

// sshRepo matches SSH git repository URLs.
var sshRepo = lazyRegexp(`^(?:ssh://)?git@([^:/]+)[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)

// parseRepo parses an HTTPS or SSH repository URL into a repo struct.
func parseRepo(raw string) (repo, error) {
	raw = strings.TrimSpace(raw)
	var scheme, host, owner, name string
	if m := sshRepo().FindStringSubmatch(raw); m != nil {
		scheme, host, owner, name = "https", m[1], m[2], m[3]
	} else {
		u, err := url.Parse(raw)
		parts := []string{}
		if err == nil {
			parts = strings.Split(strings.Trim(u.Path, "/"), "/")
		}
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return repo{}, fmt.Errorf("%q is not a valid repository URL, such as %s.", raw, install.Repository)
		}
		scheme, host, owner, name = u.Scheme, u.Host, parts[0], strings.TrimSuffix(parts[1], ".git")
	}
	r := repo{Web: scheme + "://" + host + "/" + owner + "/" + name, Owner: owner, Name: name}
	if strings.EqualFold(host, "github.com") {
		r.API = "https://api.github.com/repos/" + owner + "/" + name
	} else {
		r.API = scheme + "://" + host + "/api/v3/repos/" + owner + "/" + name
	}
	return r, nil
}

// official reports whether r matches the official icebath repository.
func (r repo) official() bool {
	own, _ := parseRepo(install.Repository)
	return strings.EqualFold(r.Web, own.Web)
}

// slug returns the owner/name repository identifier.
func (r repo) slug() string {
	return r.Owner + "/" + r.Name
}

// asset represents a GitHub release asset.
type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// sha256 returns the lowercase hex SHA-256 digest of the asset, or empty if absent.
func (a asset) sha256() string {
	digest, ok := strings.CutPrefix(a.Digest, "sha256:")
	if _, err := hex.DecodeString(digest); !ok || len(digest) != 64 || err != nil {
		return ""
	}
	return strings.ToLower(digest)
}

// release represents a GitHub release and its resolved tag commit.
type release struct {
	Tag        string    `json:"tag_name"`
	Target     string    `json:"target_commitish"`
	Draft      bool      `json:"draft"`
	Prerelease bool      `json:"prerelease"`
	Published  time.Time `json:"published_at"`
	Page       string    `json:"html_url"`
	Assets     []asset   `json:"assets"`
	Commit     string    `json:"-"`
}

// asset returns the named asset, or false if not found.
func (r *release) asset(name string) (asset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return asset{}, false
}

// version returns the tag without a leading v.
func (r *release) version() string {
	return strings.TrimPrefix(r.Tag, "v")
}

// github queries releases and git refs for a repository.
type github struct {
	repo  repo
	env   httpx.Env
	token string
}

// hosted reports whether r is served by github.com, whose credentials GITHUB_TOKEN, GH_TOKEN and the gh command hold.
func (r repo) hosted() bool {
	return strings.HasPrefix(r.API, "https://api.github.com/")
}

// github returns a client for r that authenticates with the first credential found: ICEBATH_GITHUB_TOKEN for any host, then for
// github.com GITHUB_TOKEN, GH_TOKEN and the gh command's sign-in. Authenticated requests get the token's hourly budget instead of the
// anonymous one that everyone behind the same network address shares.
func (u *Updater) github(r repo) *github {
	env := httpx.Env(u.config.Getenv)
	g := &github{repo: r, env: env, token: strings.TrimSpace(env("ICEBATH_GITHUB_TOKEN"))}
	if g.token == "" && r.hosted() {
		g.token = cmp.Or(strings.TrimSpace(env("GITHUB_TOKEN")), strings.TrimSpace(env("GH_TOKEN")))
	}
	if g.token == "" && r.hosted() {
		u.signin.Do(func() { u.signedIn = ghToken(env) })
		g.token = u.signedIn
	}
	return g
}

// ghTimeout bounds the gh command asked for its sign-in token.
const ghTimeout = 3 * time.Second

// ghToken returns the token of the gh command's own sign-in, or empty when gh is missing, signed out or slow. The exported token
// variables are dropped so gh answers with its stored sign-in rather than echoing them.
func ghToken(env httpx.Env) string {
	machine := proc.Machine("XDG_CONFIG_HOME", "GH_CONFIG_DIR", "GH_HOST")
	for _, name := range []string{"XDG_CONFIG_HOME", "GH_CONFIG_DIR", "GH_HOST"} {
		if value := env(name); value != "" {
			machine[name] = value
		}
	}
	gh := packages.Lookup("gh", machine)
	if _, err := exec.LookPath(gh); err != nil {
		return ""
	}
	machine["GH_PROMPT_DISABLED"] = "1"
	delete(machine, "GH_TOKEN")
	delete(machine, "GITHUB_TOKEN")
	ctx, cancel := context.WithTimeout(context.Background(), ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, "auth", "token")
	cmd.Env, cmd.Stdin = proc.Environ(machine), nil
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// githubError represents an HTTP error response from GitHub.
type githubError struct {
	status int
	text   string
}

func (e *githubError) Error() string { return e.text }

// get fetches a GitHub URL, retrying API calls without the token on 401. A rate limit reached by the anonymous retry is worded as
// the anonymous budget, since the rejected token no longer counts.
func (g *github) get(ctx context.Context, address string, api bool, limit int64) ([]byte, error) {
	authenticated := api && g.token != ""
	body, status, header, err := g.fetch(ctx, address, api, authenticated, limit)
	if status == http.StatusUnauthorized && authenticated {
		authenticated = false
		body, status, header, err = g.fetch(ctx, address, api, false, limit)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return nil, fmt.Errorf("GitHub request timed out (%s). Try again later.", g.repo.Web)
		}
		return nil, fmt.Errorf("Cannot reach GitHub (%v). Check network or proxy settings.", httpx.Unaddressed(err))
	}
	switch {
	case status == http.StatusForbidden && header.Get("X-RateLimit-Remaining") == "0", status == http.StatusTooManyRequests:
		return nil, &githubError{status: status, text: limited(status, header, authenticated, time.Now())}
	case status == http.StatusNotFound:
		return nil, &githubError{status: status, text: "GitHub returned 404 Not Found for " + address + "."}
	case status >= 500:
		return nil, &githubError{status: status, text: fmt.Sprintf("GitHub is having trouble (HTTP %d from %s). Check githubstatus.com "+
			"and try again later.", status, hostOf(address))}
	case status < 200 || status > 299:
		said := ""
		var answer any
		if json.Unmarshal(body, &answer) == nil {
			said = httpx.Message(answer)
		}
		return nil, &githubError{status: status, text: strings.TrimSpace(fmt.Sprintf("GitHub returned HTTP %d for %s. %s", status, address, said))}
	}
	return body, nil
}

// limited explains a rate-limited GitHub answer: when the budget resets, and for an anonymous request that the hourly limit is shared by
// everyone behind the same network address and how to lift it.
func limited(status int, header http.Header, authenticated bool, now time.Time) string {
	when := "within an hour"
	if seconds, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		when = soon(time.Unix(seconds, 0).Sub(now))
	} else if seconds, err := strconv.ParseInt(header.Get("Retry-After"), 10, 64); err == nil {
		when = soon(time.Duration(seconds) * time.Second)
	}
	if authenticated {
		return fmt.Sprintf("GitHub API rate limit reached for your token (HTTP %d). It resets %s.", status, when)
	}
	return fmt.Sprintf("GitHub API rate limit reached (HTTP %d). Anonymous requests are limited to 60 an hour per network address, "+
		"shared with everyone behind the same connection. It resets %s. Set GITHUB_TOKEN in the environment, or sign in with the gh "+
		"command, to lift the limit.", status, when)
}

// soon words a wait rounded up to whole minutes.
func soon(wait time.Duration) string {
	minutes := int((wait + time.Minute - time.Second) / time.Minute)
	switch {
	case minutes < 1:
		return "within a minute"
	case minutes == 1:
		return "in about a minute"
	}
	return fmt.Sprintf("in about %d minutes", minutes)
}

// hostOf returns the host of address, or address itself when it does not parse.
func hostOf(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return address
}

// fetch executes a single GitHub HTTP request up to limit bytes.
func (g *github) fetch(ctx context.Context, address string, api, token bool, limit int64) ([]byte, int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("User-Agent", "icebath/"+install.Running().Shown())
	if api {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if token {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	resp, err := httpx.Client(g.env, githubTimeout).Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, resp.StatusCode, resp.Header, err
}

// read fetches and unmarshals a single release JSON payload.
func (g *github) read(ctx context.Context, suffix string) (*release, error) {
	body, err := g.get(ctx, g.repo.API+suffix, true, answerLimit)
	if err != nil {
		return nil, err
	}
	var r release
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("GitHub returned an invalid release for %s: %v.", g.repo.Web, err)
	}
	return &r, nil
}

// latest returns the newest published stable release and its commit.
func (g *github) latest(ctx context.Context) (*release, error) {
	r, err := g.read(ctx, "/releases/latest")
	if err != nil {
		var missing *githubError
		if errors.As(err, &missing) && missing.status == http.StatusNotFound {
			return nil, fmt.Errorf("%s has not published a stable release yet.", g.repo.Web)
		}
		return nil, err
	}
	if r.Draft || r.Prerelease || !install.Stable(r.Tag) {
		return nil, fmt.Errorf("Latest release for %s (%s) is not a stable release.", g.repo.Web, r.Tag)
	}
	return r, g.commit(ctx, r)
}

// tagged returns the published release for tag and its commit.
func (g *github) tagged(ctx context.Context, tag string) (*release, error) {
	r, err := g.read(ctx, "/releases/tags/"+url.PathEscape(tag))
	if err != nil {
		var missing *githubError
		if errors.As(err, &missing) && missing.status == http.StatusNotFound {
			return nil, fmt.Errorf("%s has not published release %s.", g.repo.Web, tag)
		}
		return nil, err
	}
	if r.Draft {
		return nil, fmt.Errorf("Release %s of %s is a draft and cannot be installed.", tag, g.repo.Web)
	}
	return r, g.commit(ctx, r)
}

// list returns up to 1000 published releases, newest first.
func (g *github) list(ctx context.Context) ([]release, error) {
	var all []release
	for page := 1; page <= 10; page++ {
		body, err := g.get(ctx, g.repo.API+"/releases?per_page=100&page="+strconv.Itoa(page), true, answerLimit)
		if err != nil {
			return nil, err
		}
		var batch []release
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, fmt.Errorf("GitHub returned an invalid release list for %s: %v.", g.repo.Web, err)
		}
		for _, r := range batch {
			if !r.Draft {
				all = append(all, r)
			}
		}
		if len(batch) < 100 {
			break
		}
	}
	slices.SortStableFunc(all, func(a, b release) int { return b.Published.Compare(a.Published) })
	return all, nil
}

// branched returns the newest published release targeting branch and its commit.
func (g *github) branched(ctx context.Context, branch string) (*release, error) {
	all, err := g.list(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		if r.Target == branch {
			found := r
			return &found, g.commit(ctx, &found)
		}
	}
	return nil, fmt.Errorf("%s has no published release for branch %s.", g.repo.Web, branch)
}

// commit resolves the tag commit via git smart HTTP refs and verifies it against the GitHub API.
func (g *github) commit(ctx context.Context, r *release) error {
	refs, err := g.refs(ctx)
	if err == nil {
		r.Commit = tagCommit(refs, r.Tag)
	}
	body, apiErr := g.get(ctx, g.repo.API+"/commits/"+url.PathEscape(r.Tag), true, answerLimit)
	var named struct {
		SHA string `json:"sha"`
	}
	if apiErr == nil && json.Unmarshal(body, &named) == nil && commitShape().MatchString(named.SHA) {
		if r.Commit != "" && r.Commit != named.SHA {
			return fmt.Errorf("Tag %s in %s points to commit %s in git and %s in the GitHub API, so it was rejected.", r.Tag,
				g.repo.Web, r.Commit, named.SHA)
		}
		r.Commit = named.SHA
	}
	if r.Commit == "" {
		return fmt.Errorf("Cannot resolve commit for release %s in %s: %v", r.Tag, g.repo.Web, cmp.Or(err, apiErr))
	}
	return nil
}

// tagCommit returns the commit for tag, preferring dereferenced annotated tags.
func tagCommit(refs map[string]string, tag string) string {
	return cmp.Or(refs["refs/tags/"+tag+"^{}"], refs["refs/tags/"+tag])
}

// refs fetches branch and tag commits via git smart HTTP without invoking git.
func (g *github) refs(ctx context.Context) (map[string]string, error) {
	body, err := g.get(ctx, g.repo.Web+".git/info/refs?service=git-upload-pack", false, answerLimit)
	if err != nil {
		return nil, err
	}
	refs, commit := map[string]string{}, commitShape()
	for len(body) >= 4 {
		n, err := strconv.ParseUint(string(body[:4]), 16, 16)
		if err != nil {
			return nil, fmt.Errorf("Invalid git refs response from %s.", g.repo.Web)
		}
		if n == 0 {
			body = body[4:]
			continue
		}
		if int(n) > len(body) || n < 4 {
			return nil, fmt.Errorf("Truncated git refs response from %s.", g.repo.Web)
		}
		line := strings.TrimRight(string(body[4:n]), "\n")
		body = body[n:]
		if i := strings.IndexByte(line, 0); i >= 0 {
			line = line[:i]
		}
		if sha, ref, ok := strings.Cut(line, " "); ok && commit.MatchString(sha) {
			refs[ref] = sha
		}
	}
	return refs, nil
}

// compare compares base and head via the GitHub API and returns status and commits ahead.
func (g *github) compare(ctx context.Context, base, head string) (string, int, error) {
	body, err := g.get(ctx, g.repo.API+"/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head), true, answerLimit)
	if err != nil {
		return "", 0, err
	}
	var compared struct {
		Status string `json:"status"`
		Ahead  int    `json:"ahead_by"`
	}
	if err := json.Unmarshal(body, &compared); err != nil {
		return "", 0, err
	}
	return compared.Status, compared.Ahead, nil
}
