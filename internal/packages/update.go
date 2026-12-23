package packages

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/termux"
)

const indexTimeout = 60 * time.Second

var (
	nodeRelease = lazyRegexp(`^\p{Nd}+\.\p{Nd}+\.\p{Nd}+$`)
	pbsTag      = lazyRegexp(`^[0-9]{8}$`)
)

// reading caches HTTP responses within a single remembering operation.
type reading struct {
	ctx       context.Context
	mu        sync.Mutex
	responses map[string][]byte
}

// Active remembering operations keyed by cloned Config pointer.
var readings sync.Map

// remembering runs operation with a cloned Config that shares an in-memory HTTP response cache and context.
func remembering[T any](ctx context.Context, cfg *config.Config, operation func(cfg *config.Config) (T, error)) (T, error) {
	own := *cfg
	readings.Store(&own, &reading{ctx: ctx, responses: map[string][]byte{}})
	defer readings.Delete(&own)
	return operation(&own)
}

// fetch downloads rawURL using cfg's environment, authenticating GitHub API requests and caching within remembering.
func fetch(cfg *config.Config, rawURL string) ([]byte, error) {
	ctx := context.Background()
	var within *reading
	if found, ok := readings.Load(cfg); ok {
		within = found.(*reading)
		ctx = within.ctx
		within.mu.Lock()
		cached, ok := within.responses[rawURL]
		within.mu.Unlock()
		if ok {
			return cached, nil
		}
	}
	headers := map[string]string{"User-Agent": "icebath-pm"}
	// Credentials go only to the exact origin they belong to: GitHub's API, and Hugging Face for bucket and repository fetches.
	switch origin(rawURL) {
	case "https://api.github.com":
		if token := cmp.Or(cfg.Getenv("GH_TOKEN"), cfg.Getenv("GITHUB_TOKEN")); token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	case "https://huggingface.co":
		if token := cfg.Getenv("HF_TOKEN"); token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	}
	body, err := retry(ctx, func() ([]byte, error) {
		resp, err := open(ctx, cfg.Getenv, rawURL, headers, indexTimeout)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}, retrying{})
	if err != nil {
		return nil, err
	}
	if within != nil {
		within.mu.Lock()
		within.responses[rawURL] = body
		within.mu.Unlock()
	}
	return body, nil
}

// origin returns scheme://host[:port] of rawURL with the default port dropped, or "" when it does not parse.
func origin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
		host += ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// bucketBuild matches a top-level b<number>/ folder in a Hugging Face bucket tree.
var bucketBuild = lazyRegexp(`^b([0-9]+)/`)

// HuggingFaceBucketTags returns the build numbers a Hugging Face bucket's tree lists as top-level b<number>/ folders, newest first.
// The bucket tree API ignores its offset, so it only ever lists the oldest thousand paths: the result supplements a release index or
// the bucket's latest pointer and is never the authority on the newest build.
func HuggingFaceBucketTags(cfg *config.Config, bucket string) ([]string, error) {
	var tree []struct {
		Path string `json:"path"`
	}
	if err := fetchJSON(cfg, "https://huggingface.co/api/buckets/"+bucket+"/tree?limit=1000&offset=0", &tree); err != nil {
		return nil, err
	}
	seen := map[int]bool{}
	var numbers []int
	buildPattern := bucketBuild()
	for _, entry := range tree {
		m := buildPattern.FindStringSubmatch(entry.Path)
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil && !seen[n] {
			seen[n] = true
			numbers = append(numbers, n)
		}
	}
	slices.SortFunc(numbers, func(a, b int) int { return b - a })
	out := make([]string, len(numbers))
	for i, n := range numbers {
		out[i] = strconv.Itoa(n)
	}
	return out, nil
}

// fetchJSON downloads rawURL and unmarshals the JSON response into into.
func fetchJSON(cfg *config.Config, rawURL string, into any) error {
	body, err := fetch(cfg, rawURL)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("invalid JSON response from %s: %w", rawURL, err)
	}
	return nil
}

// release models an entry from the GitHub releases API.
type release struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
	} `json:"assets"`
}

// releasePages iterates up to pages pages of GitHub releases until each returns true or a short page is reached.
func releasePages(cfg *config.Config, repo string, pages int, each func(release) bool) error {
	for page := 1; page <= pages; page++ {
		var listed []release
		if err := fetchJSON(cfg, fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=30&page=%d", repo, page), &listed); err != nil {
			return err
		}
		for _, r := range listed {
			if each(r) {
				return nil
			}
		}
		if len(listed) < 30 {
			return nil
		}
	}
	return nil
}

// GitHubTags returns numeric version tags from non-draft, non-prerelease GitHub releases.
func GitHubTags(cfg *config.Config, repo, strip string) ([]string, error) {
	tags := []string{}
	err := releasePages(cfg, repo, 3, func(r release) bool {
		if r.Draft || r.Prerelease || r.Tag == "latest" {
			return false
		}
		tag := strings.TrimPrefix(r.Tag, strip)
		if first, _ := utf8.DecodeRuneInString(tag); tag != "" && unicode.IsDigit(first) {
			tags = append(tags, tag)
		}
		return false
	})
	return tags, err
}

// NpmLatest returns the "latest" dist-tag version for npm package name.
func NpmLatest(cfg *config.Config, name string) (string, error) {
	tags := map[string]string{}
	if err := fetchJSON(cfg, npmRegistry(cfg.Getenv, cfg.Dir())+"-/package/"+name+"/dist-tags", &tags); err != nil {
		return "", err
	}
	if tags["latest"] == "" {
		return "", fmt.Errorf("npm registry has no latest version for %s", name)
	}
	return tags["latest"], nil
}

// nodeVersions returns Node.js release versions from nodejs.org.
func nodeVersions(cfg *config.Config) ([]string, error) {
	var index []struct {
		Version string `json:"version"`
	}
	if err := fetchJSON(cfg, "https://nodejs.org/dist/index.json", &index); err != nil {
		return nil, err
	}
	var out []string
	releasePattern := nodeRelease()
	for _, entry := range index {
		if v := strings.TrimPrefix(entry.Version, "v"); releasePattern.MatchString(v) {
			out = append(out, v)
		}
	}
	return out, nil
}

// standaloneVersions returns the newest python-build-standalone version string matching minor and triple.
func standaloneVersions(cfg *config.Config, minor, triple string) ([]string, error) {
	var found []string
	err := releasePages(cfg, "astral-sh/python-build-standalone", 2, func(r release) bool {
		if r.Draft || r.Prerelease || !pbsTag().MatchString(r.Tag) {
			return false
		}
		pattern := regexp.MustCompile(`^cpython-(` + regexp.QuoteMeta(minor) + `\.[0-9]+\+` + r.Tag + `)-` + regexp.QuoteMeta(triple) + `-install_only\.tar\.gz$`)
		for _, asset := range r.Assets {
			if m := pattern.FindStringSubmatch(asset.Name); m != nil {
				found = []string{m[1]}
				return true
			}
		}
		return false
	})
	return found, err
}

// decision represents the update calculation for a single package.
type decision struct {
	name   string
	locked *string
	style  string
	// Target version to pin, nil if none. For the "minor" style it stays on locked while the minor version and the URLs match.
	version *string
	// Upstream version to install archives for.
	build string
	// Lookup error message, empty on success.
	failure string
	// Updated archive URLs for "minor" style when downloads changed within the same minor.
	moved []string
}

// changed reports whether decision updates the package pin or download URLs.
func (d *decision) changed() bool {
	switch {
	case d.version == nil:
		return false
	case d.locked == nil:
		return true
	case d.style == termuxStyle:
		return d.moved != nil || termux.Compare(*d.version, *d.locked) != 0
	case d.style == "minor":
		lockedMinor, _ := strs.MinorVersion(*d.locked)
		versionMinor, _ := strs.MinorVersion(*d.version)
		return d.moved != nil || lockedMinor != versionMinor
	}
	return strs.CompareVersions(*d.version, *d.locked) > 0
}

// resolvePackage queries upstream versions for p on target and returns an update decision.
func resolvePackage(cfg *config.Config, p *Package, target string, locked *string, pinned Archives) (*decision, error) {
	d := &decision{name: p.Name, locked: locked, style: p.style()}
	if p.Latest == nil {
		return d, nil
	}
	versions, err := p.Latest(cfg, target, strs.Deref(locked))
	if err != nil || len(versions) == 0 {
		return d, err
	}
	if d.style != "minor" {
		best := slices.MaxFunc(versions, strs.CompareVersions)
		d.version, d.build = &best, best
		return d, nil
	}
	minors := map[string]bool{}
	for _, v := range versions {
		if m, ok := strs.MinorVersion(v); ok {
			minors[m] = true
		}
	}
	if len(minors) == 0 {
		return d, nil
	}
	newest := slices.MaxFunc(slices.Collect(maps.Keys(minors)), strs.CompareVersions)
	for _, v := range versions {
		if m, _ := strs.MinorVersion(v); m == newest && (d.build == "" || strs.CompareVersions(v, d.build) > 0) {
			d.build = v
		}
	}
	urls, err := p.urls(d.build, target)
	if err != nil {
		return nil, err
	}
	var existing []string
	for _, a := range pinned {
		existing = append(existing, a.URL)
	}
	if !slices.Equal(urls, existing) {
		d.moved = urls
	}
	d.version = &d.build
	if lockedMinor, _ := strs.MinorVersion(strs.Deref(locked)); locked != nil && lockedMinor == newest && d.moved == nil {
		d.version = locked
	}
	return d, nil
}

// pinArtifacts resolves archive SHA-256 digests and sizes for a package update decision.
func pinArtifacts(ctx context.Context, cfg *config.Config, p *Package, d *decision, current Archives, r Reporter) (map[string]Archives, error) {
	// Termux closures are resolved during install.
	if p.termux(CurrentTarget()) {
		return map[string]Archives{}, nil
	}
	return remembering(ctx, cfg, func(cfg *config.Config) (map[string]Archives, error) {
		urls := d.moved
		if urls == nil {
			var err error
			if urls, err = p.urls(d.build, CurrentTarget()); err != nil {
				return nil, err
			}
		}
		known := map[string]Artifact{}
		for _, a := range current {
			known[a.URL] = a
		}
		return archives(ctx, cfg, p, d.build, urls, known, r)
	})
}

// pinVersion resolves archive URLs and digests for an explicit package version on the current target.
func (h *Packages) pinVersion(ctx context.Context, cfg *config.Config, p *Package, version string, r Reporter) (map[string]Archives, error) {
	target := CurrentTarget()
	if reason := p.Missing(target); reason != "" {
		return nil, fmt.Errorf("unsupported on this system: %s", reason)
	}
	urls, err := p.urls(version, target)
	if err != nil {
		return nil, err
	}
	return archives(ctx, cfg, p, version, urls, nil, r)
}

// archives resolves or hashes SHA-256 digests for urls, reusing known entries.
func archives(ctx context.Context, cfg *config.Config, p *Package, version string, urls []string, known map[string]Artifact, r Reporter) (map[string]Archives,
	error) {
	var pinned Archives
	for i, u := range urls {
		pin := known[u]
		if pin.SHA256 == "" {
			reporter(r).Status(fmt.Sprintf("Checking %s %s downloads (%d/%d)...", p.Name, version, i+1, len(urls)))
			pin = Artifact{URL: u}
			var err error
			if p.Digest != nil {
				if pin.SHA256, err = p.Digest(cfg, version, u); err != nil {
					return nil, err
				}
			}
			if pin.SHA256 == "" {
				if pin, err = hashURL(ctx, cfg.Getenv, u); err != nil {
					return nil, err
				}
			}
		}
		pinned = append(pinned, Artifact{URL: u, SHA256: pin.SHA256, Size: pin.Size})
	}
	return map[string]Archives{CurrentTarget(): pinned}, nil
}
