package skills

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	hubconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// tapProviders maps lowercase owner/repo names to display provider labels.
var tapProviders = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"openai/skills": "OpenAI", "anthropics/skills": "Anthropic", "huggingface/skills": "HuggingFace", "nvidia/skills": "NVIDIA",
		"voltagent/awesome-agent-skills": "VoltAgent", "garrytan/gstack": "gstack", "minimax-ai/cli": "MiniMax",
		"wandb/skills": "Weights & Biases", "qdrant/skills": "Qdrant", "pinecone-io/skills": "Pinecone", "makenotion/skills": "Notion",
		"airtable/skills": "Airtable", "shopify/shopify-ai-toolkit": "Shopify",
	}
})

// providerFor returns the display provider name for repo, or empty if unknown.
func providerFor(repo string) string {
	return tapProviders()[strings.ToLower(strings.TrimSpace(repo))]
}

// tap describes a GitHub repository and subdirectory searched for skills.
type tap struct {
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Bucket string `json:"bucket,omitempty"`
}

// defaultTaps lists built-in GitHub skill repositories searched before user taps.
var defaultTaps = sync.OnceValue(func() []tap {
	taps := []tap{
		{"openai/skills", "skills/.curated/", ""}, {"openai/skills", "skills/.system/", ""}, {"anthropics/skills", "skills/", ""},
		{"huggingface/skills", "skills/", ""}, {"NVIDIA/skills", "skills/", ""}, {"wandb/skills", "skills/", ""}, {"qdrant/skills", "skills/", ""},
		{"pinecone-io/skills", "skills/", ""}, {"makenotion/skills", "skills/", ""}, {"Airtable/skills", "plugins/airtable/skills/", ""},
		{"Shopify/Shopify-AI-Toolkit", "skills/", ""}, {"garrytan/gstack", "", ""}, {"K-Dense-AI/scientific-agent-skills", "skills/", "science"},
	}
	for _, category := range []string{"biology", "chemistry", "cloud-compute", "coding", "data-engineering", "databases", "document-parsing",
		"llm-tools", "ml-inference", "ml-training", "other", "physics", "quantum", "research", "scholar-evaluation", "visualization", "writing"} {
		taps = append(taps, tap{"synthetic-sciences/openscience", "backend/cli/skills/" + category + "/", "science"})
	}
	return taps
})

const (
	githubAPI  = "https://api.github.com/repos"
	acceptJSON = "application/vnd.github.v3+json"
)

// githubTrust returns "trusted" for curated repositories and "community" otherwise.
func githubTrust(identifier string) string {
	if parts := strings.SplitN(identifier, "/", 3); len(parts) >= 2 && trustedRepos()[parts[0]+"/"+parts[1]] {
		return "trusted"
	}
	return "community"
}

// splitRepo splits an identifier with at least three segments into owner/repo and subpath.
func splitRepo(identifier string) (string, string, bool) {
	parts := strings.SplitN(identifier, "/", 3)
	if len(parts) < 3 {
		return "", "", false
	}
	return parts[0] + "/" + parts[1], parts[2], true
}

// within joins dir and name, returning name when dir is empty.
func within(dir, name string) string {
	if dir != "" {
		return dir + "/" + name
	}
	return name
}

// auth resolves GitHub API credentials in order: explicit token, configured PAT, gh CLI, and GitHub App.
// Falls back to anonymous access; rejected tokens are cached so they are not retried.
type auth struct {
	// Profile configuration for PAT and GitHub App settings; nil outside a profile.
	cfg    *config.Config
	client *http.Client
	// Profile child environment used for gh CLI lookups; nil outside a profile.
	env func() map[string]string
	// Explicit token passed when building the site index; empty in profile runs.
	given string

	mu            sync.Mutex
	token, method string
	expiry        time.Time
	refused       map[string]bool
	refusedMethod map[string]bool
	// Human-readable labels for credentials rejected with 401, in rejection order.
	rejected []string
}

// headers returns HTTP headers for a GitHub API request, including Authorization if available.
func (a *auth) headers(ctx context.Context) map[string]string {
	a.mu.Lock()
	token := a.resolve(ctx)
	a.mu.Unlock()
	out := map[string]string{"Accept": acceptJSON}
	if token != "" {
		out["Authorization"] = "token " + token
	}
	return out
}

// signedIn reports whether any GitHub credential resolves.
func (a *auth) signedIn(ctx context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.resolve(ctx) != ""
}

// refusals returns labels of rejected credentials.
func (a *auth) refusals() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.rejected)
}

// resolve returns the active token or finds the next valid credential, caching anonymous fallback.
func (a *auth) resolve(ctx context.Context) string {
	if a.token != "" && (a.method != "github-app" || time.Now().Before(a.expiry)) {
		return a.token
	}
	if a.method == "anonymous" {
		return ""
	}
	for _, m := range []struct {
		name string
		get  func(context.Context) string
	}{{"given", a.outright}, {"pat", a.pat}, {"gh-cli", a.gh}, {"github-app", a.app}} {
		if a.refusedMethod[m.name] {
			continue
		}
		if token := m.get(ctx); token != "" && !a.refused[token] {
			a.token, a.method = token, m.name
			if m.name == "github-app" {
				a.expiry = time.Now().Add(3500 * time.Second)
			}
			return token
		}
	}
	a.token, a.method = "", "anonymous"
	return ""
}

// reject marks a token as rejected after a 401 response so the next credential is tried.
func (a *auth) reject(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refused[token] {
		return
	}
	a.refused[token] = true
	if token != a.token || a.method == "" {
		return
	}
	label, ok := map[string]string{"given": "the provided GitHub token", "pat": "the skills hub GitHub token",
		"gh-cli": "the gh CLI login"}[a.method]
	if !ok {
		label = "the GitHub App token"
	}
	a.refusedMethod[a.method] = true
	a.rejected = append(a.rejected, label)
	a.token, a.method = "", ""
	log.Warn().Msgf("GitHub rejected %s (401 Bad credentials); trying the next credential", label)
}

func (a *auth) outright(context.Context) string {
	return strings.TrimSpace(a.given)
}

func (a *auth) pat(context.Context) string {
	if a.cfg == nil {
		return ""
	}
	return strings.TrimSpace(a.cfg.GetString(hubconfig.GitHubToken))
}

// gh retrieves a token from the gh CLI without inheriting profile GITHUB_TOKEN/GH_TOKEN overrides.
func (a *auth) gh(ctx context.Context) string {
	if a.env == nil {
		return ""
	}
	env := a.env()
	delete(env, "GH_TOKEN")
	delete(env, "GITHUB_TOKEN")
	maps.Copy(env, map[string]string{"GH_PROMPT_DISABLED": "1", "GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "never"})
	path, _ := terminal.PathKey(env)
	gh := packages.Which("gh", env[path])
	if gh == "" {
		return ""
	}
	argv := []string{gh, "auth", "token"}
	out, err := terminal.Capture(ctx, argv, 10*time.Second, proc.Environ(env))
	if err == nil {
		err = out.Err(argv)
	}
	if err != nil {
		log.Debug().Err(err).Msg("gh auth token lookup failed")
		return ""
	}
	return strings.TrimSpace(out.Stdout)
}

// app mints a GitHub App installation token from configured credentials, returning empty on failure.
func (a *auth) app(ctx context.Context) string {
	if a.cfg == nil {
		return ""
	}
	id, keyPath := strings.TrimSpace(a.cfg.GetString(hubconfig.GitHubAppID)), strings.TrimSpace(a.cfg.GetString(hubconfig.GitHubAppKey))
	installation := strings.TrimSpace(a.cfg.GetString(hubconfig.GitHubAppInstallation))
	if id == "" || keyPath == "" || installation == "" || !fsx.Exists(keyPath) {
		return ""
	}
	token, err := a.mint(ctx, id, keyPath, installation)
	if err != nil {
		log.Debug().Err(err).Msg("GitHub App auth failed")
		return ""
	}
	return token
}

// mint signs a 10-minute RS256 JWT and exchanges it for a GitHub App installation access token.
func (a *auth) mint(ctx context.Context, id, keyPath, installation string) (string, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("GitHub App key file %s is not valid text", keyPath)
	}
	block, _ := pem.Decode(bytes.TrimPrefix(raw, []byte("\xEF\xBB\xBF")))
	if block == nil {
		return "", fmt.Errorf("GitHub App key file %s does not contain a PEM key", keyPath)
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		parsed, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err8 != nil {
			return "", err
		}
		var ok bool
		if key, ok = parsed.(*rsa.PrivateKey); !ok {
			return "", fmt.Errorf("GitHub App key file %s does not contain an RSA private key", keyPath)
		}
	}
	now := time.Now().Unix()
	claims, err := json.Marshal(map[string]any{"iat": now - 60, "exp": now + 600, "iss": id})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	signing := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signing))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := fmt.Sprintf("https://api.github.com/app/installations/%s/access_tokens", url.PathEscape(installation))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+signing+"."+encode(signature))
	req.Header.Set("Accept", acceptJSON)
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("GitHub returned status %d requesting GitHub App installation token", resp.StatusCode)
	}
	var answer struct {
		Token string `json:"token"`
	}
	return answer.Token, json.NewDecoder(resp.Body).Decode(&answer)
}

// github caches repository trees, revisions, and skill groupings for a single hub operation.
type github struct {
	at   *reach
	auth *auth

	mu sync.Mutex
	// Default branch and tree entries per repo; nil if unreadable or truncated.
	trees map[string]*tree
	// Default-branch tree SHA per repo.
	revisions map[string]string
	// Skill-to-category mappings parsed from each repo's skills.sh.json.
	groupings map[string]map[string]string
	// True after hitting the unauthenticated rate limit.
	limited bool
	// True if raw.githubusercontent.com failed, falling back to the contents API.
	rawUnusable bool
}

type tree struct {
	branch  string
	entries []treeEntry
}

type treeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Mode string `json:"mode"`
}

// regular reports whether the tree entry is a regular file (not a symlink).
func (e treeEntry) regular() bool {
	return e.Type == "blob" && e.Mode != "120000"
}

func newGitHub(at *reach, credentials *auth) *github {
	return &github{at: at, auth: credentials, trees: map[string]*tree{}, revisions: map[string]string{},
		groupings: map[string]map[string]string{}}
}

func (g *github) rateLimited() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.limited
}

// pause sleeps for d or returns false if ctx is canceled first.
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// get performs a GitHub API GET with retries on rate limits, server errors, and network failures, rotating credentials on 401.
func (g *github) get(ctx context.Context, raw string, query url.Values, header map[string]string, timeout time.Duration) *response {
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	if header == nil {
		header = g.auth.headers(ctx)
	}
	const attempts = 3
	backoff := time.Second
	var last *response
	for attempt := range attempts {
		final := attempt == attempts-1
		wait := backoff
		resp, err := g.at.get(ctx, raw, request{query: query, header: header, timeout: timeout, follow: true})
		switch {
		case err != nil:
			log.Debug().Msgf("GitHub GET %s failed (attempt %d/%d): %s", raw, attempt+1, attempts, err)
			// A hop refused by URL safety or website policy is refused again on every attempt.
			if final || policyRefusal(err) {
				return nil
			}
		case resp.status == http.StatusOK:
			return resp
		case resp.status == http.StatusUnauthorized && header["Authorization"] != "":
			sent := header["Authorization"]
			g.auth.reject(sent[strings.Index(sent, " ")+1:])
			retry := map[string]string{}
			for k, v := range header {
				if k != "Authorization" {
					retry[k] = v
				}
			}
			if value, ok := g.auth.headers(ctx)["Authorization"]; ok {
				retry["Authorization"] = value
			}
			return g.get(ctx, raw, query, retry, timeout)
		case resp.status == http.StatusForbidden || resp.status == http.StatusTooManyRequests:
			last = resp
			limited := resp.status == http.StatusTooManyRequests || resp.header.Get("X-RateLimit-Remaining") == "0"
			if !limited || final {
				if limited {
					g.mu.Lock()
					g.limited = true
					g.mu.Unlock()
					log.Warn().Msg("GitHub API rate limit exhausted (unauthenticated: 60 req/hr). Set GITHUB_TOKEN or install the gh CLI " +
						"to raise the limit to 5,000/hr.")
				}
				return resp
			}
			if after, ok := httpx.RetryAfter(resp.header.Get("Retry-After")); ok {
				wait = min(after, time.Minute)
			} else if reset, err := strconv.ParseInt(resp.header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				if delta := time.Until(time.Unix(reset, 0)); delta > 0 && delta <= time.Minute {
					wait = delta
				}
			}
			log.Debug().Msgf("GitHub rate limited on %s, waiting %.1fs (attempt %d/%d)", raw, wait.Seconds(), attempt+1, attempts)
		default:
			last = resp
			if resp.status < 500 || resp.status >= 600 || final {
				return resp
			}
		}
		if !pause(ctx, wait) {
			return last
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	return last
}

// json fetches raw and unmarshals a 200 OK JSON response into v.
func (g *github) json(ctx context.Context, raw string, query url.Values, timeout time.Duration, v any) bool {
	resp := g.get(ctx, raw, query, nil, timeout)
	return resp.ok() && json.Unmarshal(resp.body, v) == nil
}

// tree fetches and caches a repository's default branch tree, returning nil if unreadable or truncated.
func (g *github) tree(ctx context.Context, repo string) *tree {
	g.mu.Lock()
	t, seen := g.trees[repo]
	g.mu.Unlock()
	if seen {
		return t
	}
	t = g.readTree(ctx, repo)
	g.mu.Lock()
	g.trees[repo] = t
	g.mu.Unlock()
	return t
}

func (g *github) readTree(ctx context.Context, repo string) *tree {
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	if !g.json(ctx, githubAPI+"/"+repo, nil, 0, &info) {
		return nil
	}
	branch := cmp.Or(info.DefaultBranch, "main")
	var data struct {
		SHA       string      `json:"sha"`
		Truncated bool        `json:"truncated"`
		Tree      []treeEntry `json:"tree"`
	}
	if !g.json(ctx, githubAPI+"/"+repo+"/git/trees/"+branch, url.Values{"recursive": {"1"}}, 30*time.Second, &data) {
		return nil
	}
	if data.Truncated {
		log.Debug().Msg("Git tree truncated for " + repo)
		return nil
	}
	if data.SHA != "" {
		g.mu.Lock()
		g.revisions[repo] = data.SHA
		g.mu.Unlock()
	}
	return &tree{branch: branch, entries: data.Tree}
}

// revision returns the cached default-branch tree SHA for repo.
func (g *github) revision(ctx context.Context, repo string) string {
	g.tree(ctx, repo)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.revisions[repo]
}

// bytes fetches a file from raw.githubusercontent.com when pinned, falling back to the GitHub contents API.
func (g *github) bytes(ctx context.Context, repo, path, ref string) ([]byte, bool) {
	g.mu.Lock()
	raw := ref != "" && !g.rawUnusable
	g.mu.Unlock()
	if raw {
		resp, err := g.at.get(ctx, "https://raw.githubusercontent.com/"+repo+"/"+ref+"/"+escapePath(path), request{timeout: 15 * time.Second})
		switch {
		case err != nil:
			g.mu.Lock()
			g.rawUnusable = true
			g.mu.Unlock()
		case resp.ok():
			return resp.body, true
		}
	}
	header := g.auth.headers(ctx)
	header["Accept"] = "application/vnd.github.v3.raw"
	var query url.Values
	if ref != "" {
		query = url.Values{"ref": {ref}}
	}
	resp := g.get(ctx, githubAPI+"/"+repo+"/contents/"+escapePath(path), query, header, 0)
	if !resp.ok() {
		return nil, false
	}
	return resp.body, true
}

// text fetches a file and returns its contents if valid UTF-8.
func (g *github) text(ctx context.Context, repo, path, ref string) (string, bool) {
	data, ok := g.bytes(ctx, repo, path, ref)
	if !ok || !utf8.Valid(data) {
		return "", false
	}
	return string(data), true
}

// escapePath URL-escapes each path segment while preserving slashes.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// grouped loads category mappings from a repo's skills.sh.json, keeping the first group per skill.
func (g *github) grouped(ctx context.Context, repo string) map[string]string {
	g.mu.Lock()
	m, seen := g.groupings[repo]
	g.mu.Unlock()
	if seen {
		return m
	}
	if content, ok := g.text(ctx, repo, "skills.sh.json", ""); ok && content != "" {
		var doc struct {
			Groupings []json.RawMessage `json:"groupings"`
		}
		if json.Unmarshal([]byte(content), &doc) == nil && doc.Groupings != nil {
			m = map[string]string{}
			for _, raw := range doc.Groupings {
				var group struct {
					Title  *string           `json:"title"`
					Skills []json.RawMessage `json:"skills"`
				}
				if json.Unmarshal(raw, &group) != nil || group.Title == nil || group.Skills == nil {
					continue
				}
				for _, member := range group.Skills {
					var name string
					if json.Unmarshal(member, &name) == nil && name != "" {
						if _, taken := m[name]; !taken {
							m[name] = *group.Title
						}
					}
				}
			}
		}
	}
	g.mu.Lock()
	g.groupings[repo] = m
	g.mu.Unlock()
	return m
}

// tapKey returns the index cache key for a tap.
func tapKey(repo, path, bucket string) string {
	return strings.NewReplacer("/", "_", " ", "_").Replace(repo + "_" + path + "_" + bucket)
}

// list fetches and caches skill metadata under path in repo.
func (g *github) list(ctx context.Context, repo, path, bucket string) []Meta {
	key := tapKey(repo, path, bucket)
	var cached []Meta
	if g.at.cached(key, cacheTTL, &cached) {
		return cached
	}
	prefix := strings.TrimRight(path, "/")
	var entries []struct {
		Type web.Text `json:"type"`
		Name web.Text `json:"name"`
	}
	if !g.json(ctx, githubAPI+"/"+repo+"/contents/"+prefix, nil, 0, &entries) {
		return nil
	}
	groups := g.grouped(ctx, repo)
	out := []Meta{}
	for _, entry := range entries {
		name := string(entry.Name)
		if entry.Type != "dir" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		id := repo + "/" + name
		if prefix != "" {
			id = repo + "/" + prefix + "/" + name
		}
		meta := g.inspect(ctx, id)
		if meta == nil {
			continue
		}
		category := cmp.Or(groups[meta.Name], groups[name], bucket)
		if category != "" {
			if meta.Extra == nil {
				meta.Extra = map[string]any{}
			}
			meta.Extra["category"] = category
		}
		out = append(out, *meta)
	}
	g.at.keep(key, out)
	return out
}

// tapsCatalog lists skills across all configured taps; whole is false if any tap failed.
func tapsCatalog(ctx context.Context, g *github, taps []tap) (results []Meta, whole bool) {
	whole = true
	for _, t := range taps {
		listed := g.list(ctx, t.Repo, t.Path, t.Bucket)
		if listed == nil {
			whole = false
		}
		results = append(results, listed...)
	}
	return dedupe(results), whole
}

// inspect fetches and parses SKILL.md metadata for identifier.
func (g *github) inspect(ctx context.Context, identifier string) *Meta {
	repo, path, ok := splitRepo(identifier)
	if !ok {
		return nil
	}
	path = strings.TrimRight(path, "/")
	content, ok := g.text(ctx, repo, within(path, "SKILL.md"), "")
	if !ok || content == "" {
		return nil
	}
	fm, _ := skills.Parse(content)
	tags := tagsOf(fm.Meta()["tags"])
	if len(tags) == 0 {
		if list, isList := fm["tags"].([]any); isList {
			tags = tagsOf(list)
		}
	}
	name := path[strings.LastIndex(path, "/")+1:]
	if name == "" {
		name = repo[strings.LastIndex(repo, "/")+1:]
	}
	if v, ok := fm["name"]; ok && v != nil {
		name = fmt.Sprint(v)
	}
	description := ""
	if v, ok := fm["description"]; ok && v != nil {
		description = fmt.Sprint(v)
	}
	extra := map[string]any{}
	if provider := providerFor(repo); provider != "" {
		extra["provider"] = provider
	}
	return &Meta{Name: name, Description: description, Source: "github", Identifier: identifier, Trust: githubTrust(identifier), Repo: repo,
		Path: path, Tags: tags, Extra: extra}
}

// tagsOf converts a YAML sequence to a string slice.
func tagsOf(v any) []string {
	list, _ := v.([]any)
	out := []string{}
	for _, item := range list {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

// fetch downloads SKILL.md and supporting files for a GitHub skill, returning nil on missing SKILL.md or unsafe paths/symlinks.
func (g *github) fetch(ctx context.Context, identifier string) *Bundle {
	repo, path, ok := splitRepo(identifier)
	if !ok {
		return nil
	}
	dir := strings.TrimRight(path, "/")
	t := g.tree(ctx, repo)
	g.mu.Lock()
	pinned := g.revisions[repo]
	g.mu.Unlock()
	content, ok := g.text(ctx, repo, within(dir, "SKILL.md"), pinned)
	if !ok {
		return nil
	}
	named, ok := referenced(content)
	if !ok {
		return nil
	}
	bundle := &Bundle{Files: []File{{Path: "SKILL.md", Data: []byte(content)}}}
	revision := ""
	if t != nil {
		complete, ok := g.collect(ctx, repo, dir, t.entries, pinned, named, bundle)
		if !ok {
			return nil
		}
		if complete {
			revision = cmp.Or(pinned, t.branch)
		}
	} else {
		for _, rel := range slices.Sorted(maps.Keys(named)) {
			g.support(ctx, repo, within(dir, rel), rel, bundle, "")
		}
	}
	sourceURL := "https://github.com/" + repo + "/" + path
	if revision != "" {
		sourceURL = "https://github.com/" + repo + "/tree/" + revision
		if path != "" {
			sourceURL += "/" + path
		}
	}
	name := dir[strings.LastIndex(dir, "/")+1:]
	if name == "" {
		name = repo[strings.LastIndex(repo, "/")+1:]
	}
	bundle.Name, bundle.Source, bundle.Identifier, bundle.Trust = name, "github", identifier, githubTrust(identifier)
	bundle.Metadata = map[string]any{"source_url": sourceURL, "source_revision": revision}
	return bundle
}

// support fetches a supporting file into bundle, logging a warning if unavailable.
func (g *github) support(ctx context.Context, repo, path, rel string, bundle *Bundle, ref string) bool {
	data, ok := g.bytes(ctx, repo, path, ref)
	if !ok {
		log.Warn().Msg("Failed to fetch referenced skill support file; continuing without it: " + path)
		return false
	}
	bundle.set(rel, data)
	return true
}

// collect downloads all regular files under dir from the repo tree;
// returns (complete, ok) where ok is false on unsafe paths or symlinked references.
func (g *github) collect(ctx context.Context, repo, dir string, entries []treeEntry, ref string, named map[string]bool, bundle *Bundle) (bool, bool) {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	files := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Path, prefix) && entry.regular() {
			files++
		}
	}
	if why := oversized(files, 0); why != "" {
		log.Warn().Msg("Rejected skill bundle " + repo + "/" + dir + " because " + why)
		return false, false
	}
	linked := map[string]bool{}
	complete := true
	for _, entry := range entries {
		rel, ok := strings.CutPrefix(entry.Path, prefix)
		if !ok {
			continue
		}
		if why := oversized(len(bundle.Files), bundle.size()); why != "" {
			log.Warn().Msg("Rejected skill bundle " + repo + "/" + dir + " because " + why)
			return false, false
		}
		if !entry.regular() {
			linked[rel] = true
			continue
		}
		if rel == "SKILL.md" || skipped(rel) {
			continue
		}
		safe, err := bundlePath(rel)
		if err != nil {
			log.Warn().Msg("Rejected unsafe file path in skill bundle: " + entry.Path)
			return false, false
		}
		complete = g.support(ctx, repo, entry.Path, safe, bundle, ref) && complete
	}
	for _, rel := range slices.Sorted(maps.Keys(named)) {
		if linked[rel] {
			log.Warn().Msg("Rejected non-regular referenced file in skill bundle: " + prefix + rel)
			return false, false
		}
		if _, ok := bundle.file(rel); !ok {
			log.Warn().Msg("Referenced skill support file is missing; continuing without it: " + prefix + rel)
		}
	}
	return complete, true
}

// findSkill locates a skill directory by name in a repository tree or standard skills directory.
func (g *github) findSkill(ctx context.Context, repo, name string) string {
	t := g.tree(ctx, repo)
	if t == nil {
		return ""
	}
	suffix := "/" + name + "/SKILL.md"
	var dirs []string
	for _, entry := range t.entries {
		if !entry.regular() || !strings.HasSuffix("/"+entry.Path, "/SKILL.md") {
			continue
		}
		if strings.HasSuffix(entry.Path, suffix) || entry.Path == suffix[1:] {
			return repo + "/" + strings.TrimSuffix(entry.Path, "/SKILL.md")
		}
		dirs = append(dirs, strings.TrimRight(strings.TrimSuffix(entry.Path, "SKILL.md"), "/"))
	}
	if len(dirs) == 1 && slices.Contains([]string{"skills", ".agents/skills", ".claude/skills"}, dirs[0]) {
		return repo + "/" + dirs[0]
	}
	return ""
}

// rootSkill returns "<repo>/" if the repository contains a single root SKILL.md.
func (g *github) rootSkill(ctx context.Context, repo string) string {
	t := g.tree(ctx, repo)
	if t == nil {
		return ""
	}
	var found []string
	for _, entry := range t.entries {
		if entry.regular() && (entry.Path == "SKILL.md" || strings.HasSuffix(entry.Path, "/SKILL.md")) {
			found = append(found, entry.Path)
		}
	}
	if len(found) == 1 && found[0] == "SKILL.md" {
		return repo + "/"
	}
	return ""
}

// githubSource searches and fetches skills from configured GitHub taps.
type githubSource struct {
	r    *run
	taps []tap
}

func (g *githubSource) ID() string { return "github" }

func (g *githubSource) Search(ctx context.Context, query string, limit int, provider string) []Meta {
	q := strings.ToLower(query)
	var results []Meta
	for _, t := range g.taps {
		if provider != "" && strings.ToLower(providerFor(t.Repo)) != provider {
			continue
		}
		for _, skill := range g.r.gh.list(ctx, t.Repo, t.Path, t.Bucket) {
			if matches(q, skill.Name, skill.Description, skill.Tags) {
				results = append(results, skill)
			}
		}
	}
	return head(dedupe(results), limit)
}

func (g *githubSource) Fetch(ctx context.Context, identifier string) *Bundle {
	return g.r.gh.fetch(ctx, identifier)
}

func (g *githubSource) Inspect(ctx context.Context, identifier string) *Meta {
	return g.r.gh.inspect(ctx, identifier)
}

func (g *githubSource) Revision(ctx context.Context, identifier string) string {
	repo, _, ok := splitRepo(identifier)
	if !ok {
		return ""
	}
	return g.r.gh.revision(ctx, repo)
}
