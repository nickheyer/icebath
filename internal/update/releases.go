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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Longest one request to GitHub may take
const githubTimeout = 60 * time.Second

// Most bytes of an answer of GitHub that is no asset
const answerLimit = 32 << 20

// Commit as git names it
var commitShape = regexp.MustCompile(`^[0-9a-f]{40}$`)

// A repository of releases: its page, its API and its name
type repo struct {
	Web, API, Owner, Name string
}

// Repository of an address in https form or in the form ssh gives it, git@host:owner/name
var sshRepo = regexp.MustCompile(`^(?:ssh://)?git@([^:/]+)[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)

// The repository an address names; an error a person reads for one that names none
func parseRepo(raw string) (repo, error) {
	raw = strings.TrimSpace(raw)
	var scheme, host, owner, name string
	if m := sshRepo.FindStringSubmatch(raw); m != nil {
		scheme, host, owner, name = "https", m[1], m[2], m[3]
	} else {
		u, err := url.Parse(raw)
		parts := []string{}
		if err == nil {
			parts = strings.Split(strings.Trim(u.Path, "/"), "/")
		}
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return repo{}, fmt.Errorf("%q names no repository: give the address of one, such as %s.", raw, install.Repository)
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

// Whether it is icebath's own repository
func (r repo) official() bool {
	own, _ := parseRepo(install.Repository)
	return strings.EqualFold(r.Web, own.Web)
}

// Owner and name, as the channel archive names a repository
func (r repo) slug() string {
	return r.Owner + "/" + r.Name
}

// An asset of a release as GitHub lists it
type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Digest GitHub publishes of the asset, its sha256 in lower case; empty when it publishes none
func (a asset) sha256() string {
	digest, ok := strings.CutPrefix(a.Digest, "sha256:")
	if _, err := hex.DecodeString(digest); !ok || len(digest) != 64 || err != nil {
		return ""
	}
	return strings.ToLower(digest)
}

// A release as GitHub lists it, with the commit its tag names once known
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

// The asset of the name, false when the release lists none
func (r *release) asset(name string) (asset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return asset{}, false
}

// Version the tag names, its v left out
func (r *release) version() string {
	return strings.TrimPrefix(r.Tag, "v")
}

// Reads of the releases of one repository, made in the environment of the settings
type github struct {
	repo  repo
	env   httpx.Env
	token string
}

// Reads of the releases of the repository, with the GitHub token of the environment when one is set
func newGithub(r repo, env httpx.Env) *github {
	return &github{repo: r, env: env, token: cmp.Or(strings.TrimSpace(env("ICEBATH_GITHUB_TOKEN")), strings.TrimSpace(env("GITHUB_TOKEN")))}
}

// Failure of a read of GitHub, said in a sentence
type githubError struct {
	status int
	text   string
}

func (e *githubError) Error() string { return e.text }

// Bytes of the address, an API read carrying the token and asked again without it when GitHub refuses the token; an error a person reads
// that says what went wrong: GitHub's limit of requests, no such release, GitHub out of reach
func (g *github) get(ctx context.Context, address string, api bool, limit int64) ([]byte, error) {
	body, status, header, err := g.fetch(ctx, address, api, api && g.token != "", limit)
	if status == http.StatusUnauthorized && api && g.token != "" {
		body, status, header, err = g.fetch(ctx, address, api, false, limit)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return nil, fmt.Errorf("GitHub did not answer in time (%s). Try again in a while.", g.repo.Web)
		}
		return nil, fmt.Errorf("GitHub can't be reached (%v). Check the network of this computer, or its proxy.", httpx.Unaddressed(err))
	}
	switch {
	case status == http.StatusForbidden && header.Get("X-RateLimit-Remaining") == "0", status == http.StatusTooManyRequests:
		reset := ""
		if seconds, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			reset = " until " + time.Unix(seconds, 0).Format("15:04")
		}
		advice := "Set GITHUB_TOKEN in the .env of the profile to a token of your GitHub account, which GitHub gives far more."
		if g.token != "" {
			advice = "Wait for it to reset."
		}
		return nil, &githubError{status: status, text: "GitHub refuses more requests from this computer" + reset + ". " + advice}
	case status == http.StatusNotFound:
		return nil, &githubError{status: status, text: "GitHub has nothing at " + address + "."}
	case status < 200 || status > 299:
		said := ""
		var answer any
		if json.Unmarshal(body, &answer) == nil {
			said = httpx.Message(answer)
		}
		return nil, &githubError{status: status, text: strings.TrimSpace(fmt.Sprintf("GitHub answered %d for %s. %s", status, address, said))}
	}
	return body, nil
}

// One request of the address, its body cut at the limit, its status and headers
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
		err = fmt.Errorf("the answer is larger than %d bytes", limit)
	}
	return body, resp.StatusCode, resp.Header, err
}

// A release read whole: its tag and assets, with the commit its tag names
func (g *github) read(ctx context.Context, suffix string) (*release, error) {
	body, err := g.get(ctx, g.repo.API+suffix, true, answerLimit)
	if err != nil {
		return nil, err
	}
	var r release
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("GitHub answered something that is no release for %s: %v.", g.repo.Web, err)
	}
	return &r, nil
}

// The latest stable release, never a draft or a prerelease, with the commit its tag names
func (g *github) latest(ctx context.Context) (*release, error) {
	r, err := g.read(ctx, "/releases/latest")
	if err != nil {
		var missing *githubError
		if errors.As(err, &missing) && missing.status == http.StatusNotFound {
			return nil, fmt.Errorf("%s has published no stable release yet.", g.repo.Web)
		}
		return nil, err
	}
	if r.Draft || r.Prerelease || !install.Stable(r.Tag) {
		return nil, fmt.Errorf("The latest release of %s, %s, is no stable release.", g.repo.Web, r.Tag)
	}
	return r, g.commit(ctx, r)
}

// The release of the tag, with the commit the tag names
func (g *github) tagged(ctx context.Context, tag string) (*release, error) {
	r, err := g.read(ctx, "/releases/tags/"+url.PathEscape(tag))
	if err != nil {
		var missing *githubError
		if errors.As(err, &missing) && missing.status == http.StatusNotFound {
			return nil, fmt.Errorf("%s has published no release of %s.", g.repo.Web, tag)
		}
		return nil, err
	}
	if r.Draft {
		return nil, fmt.Errorf("The release %s of %s is a draft, which nobody may install yet.", tag, g.repo.Web)
	}
	return r, g.commit(ctx, r)
}

// Every published release, newest first, up to a thousand
func (g *github) list(ctx context.Context) ([]release, error) {
	var all []release
	for page := 1; page <= 10; page++ {
		body, err := g.get(ctx, g.repo.API+"/releases?per_page=100&page="+strconv.Itoa(page), true, answerLimit)
		if err != nil {
			return nil, err
		}
		var batch []release
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, fmt.Errorf("GitHub answered something that is no list of releases for %s: %v.", g.repo.Web, err)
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

// The newest published release built from the branch, prereleases among them, with the commit its tag names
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
	return nil, fmt.Errorf("%s has published no release built from the branch %s.", g.repo.Web, branch)
}

// Fills in the commit the release's tag names: the one the repository's git advertises for the tag, which the commit GitHub's API names
// must agree with when it names one
func (g *github) commit(ctx context.Context, r *release) error {
	refs, err := g.refs(ctx)
	if err == nil {
		r.Commit = tagCommit(refs, r.Tag)
	}
	body, apiErr := g.get(ctx, g.repo.API+"/commits/"+url.PathEscape(r.Tag), true, answerLimit)
	var named struct {
		SHA string `json:"sha"`
	}
	if apiErr == nil && json.Unmarshal(body, &named) == nil && commitShape.MatchString(named.SHA) {
		if r.Commit != "" && r.Commit != named.SHA {
			return fmt.Errorf("The tag %s of %s names the commit %s in git and %s in GitHub's API, so the release was not trusted.", r.Tag,
				g.repo.Web, r.Commit, named.SHA)
		}
		r.Commit = named.SHA
	}
	if r.Commit == "" {
		return fmt.Errorf("The commit of the release %s of %s can't be read: %v", r.Tag, g.repo.Web, cmp.Or(err, apiErr))
	}
	return nil
}

// Commit a tag names among the refs, the commit an annotated tag points at first
func tagCommit(refs map[string]string, tag string) string {
	return cmp.Or(refs["refs/tags/"+tag+"^{}"], refs["refs/tags/"+tag])
}

// Refs the repository's git advertises over smart HTTP, by name: the commits of its branches and tags, read without git
func (g *github) refs(ctx context.Context) (map[string]string, error) {
	body, err := g.get(ctx, g.repo.Web+".git/info/refs?service=git-upload-pack", false, answerLimit)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for len(body) >= 4 {
		n, err := strconv.ParseUint(string(body[:4]), 16, 16)
		if err != nil {
			return nil, fmt.Errorf("The refs %s advertises do not read.", g.repo.Web)
		}
		if n == 0 {
			body = body[4:]
			continue
		}
		if int(n) > len(body) || n < 4 {
			return nil, fmt.Errorf("The refs %s advertises end part way.", g.repo.Web)
		}
		line := strings.TrimRight(string(body[4:n]), "\n")
		body = body[n:]
		if i := strings.IndexByte(line, 0); i >= 0 {
			line = line[:i]
		}
		if sha, ref, ok := strings.Cut(line, " "); ok && commitShape.MatchString(sha) {
			refs[ref] = sha
		}
	}
	return refs, nil
}

// How head stands against base as GitHub compares them: ahead, behind, diverged or identical, and the commits head has that base lacks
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
