package packages

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

const indexTimeout = 60 * time.Second

var (
	nodeRelease = regexp.MustCompile(`^\p{Nd}+\.\p{Nd}+\.\p{Nd}+$`)
	pbsTag      = regexp.MustCompile(`^[0-9]{8}$`)
)

// Index reads of one operation: the context they are asked under, and the answers of upstream indexes, so an index read for several
// packages or versions is asked once
type reading struct {
	ctx       context.Context
	mu        sync.Mutex
	responses map[string][]byte
}

// Operations under way by the settings each hands its index reads, which are its own
var readings sync.Map

// Runs an operation whose index reads are asked under the context, so they stop with it, and remembered until it ends. The operation is
// handed settings of its own that read as those given do, through which every index read it makes, a declaring plugin's included, finds it
func remembering[T any](ctx context.Context, cfg *config.Config, operation func(cfg *config.Config) (T, error)) (T, error) {
	own := *cfg
	readings.Store(&own, &reading{ctx: ctx, responses: map[string][]byte{}})
	defer readings.Delete(&own)
	return operation(&own)
}

// Body of an index address asked through the proxy and authorities of the profile's environment, remembered within the operation the
// settings are of and asked under its context, GitHub asked with the token of that environment, which lifts its anonymous rate limit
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
	if token := cmp.Or(cfg.Getenv("GH_TOKEN"), cfg.Getenv("GITHUB_TOKEN")); token != "" && strings.HasPrefix(rawURL, "https://api.github.com/") {
		headers["Authorization"] = "Bearer " + token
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

// JSON of an index address
func fetchJSON(cfg *config.Config, rawURL string, into any) error {
	body, err := fetch(cfg, rawURL)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%s did not answer with the JSON icebath expects: %w", rawURL, err)
	}
	return nil
}

// One release of a GitHub releases listing
type release struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
	} `json:"assets"`
}

// Releases of up to pages pages of a GitHub repository, stopping at a short page or when each says so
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

// Newest first version tags of a GitHub repository's releases, a prefix stripped, drafts and prereleases left out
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

// Newest version of an npm package on the registry the profile's environment sets, what its latest dist tag names, for a package a plugin
// declares that npm installs
func NpmLatest(cfg *config.Config, name string) (string, error) {
	tags := map[string]string{}
	if err := fetchJSON(cfg, npmRegistry(cfg.Getenv)+"-/package/"+name+"/dist-tags", &tags); err != nil {
		return "", err
	}
	if tags["latest"] == "" {
		return "", fmt.Errorf("The npm registry names no latest version of %s.", name)
	}
	return tags["latest"], nil
}

// Newest first Node versions of nodejs.org's index
func nodeVersions(cfg *config.Config) ([]string, error) {
	var index []struct {
		Version string `json:"version"`
	}
	if err := fetchJSON(cfg, "https://nodejs.org/dist/index.json", &index); err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range index {
		if v := strings.TrimPrefix(entry.Version, "v"); nodeRelease.MatchString(v) {
			out = append(out, v)
		}
	}
	return out, nil
}

// The interpreter of the newest python-build-standalone release that builds the minor for the triple, as release+tag
func standaloneVersions(cfg *config.Config, minor, triple string) ([]string, error) {
	var found []string
	err := releasePages(cfg, "astral-sh/python-build-standalone", 2, func(r release) bool {
		if r.Draft || r.Prerelease || !pbsTag.MatchString(r.Tag) {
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

// What an update decided for one package on this computer
type decision struct {
	name   string
	locked *string
	style  string
	// Version to pin, nil when none: the newest, or for a package compared by its minor version alone the version pinned while that minor
	// stays and its archives did not move
	version *string
	// Version whose archives this computer installs: the newest upstream offers, the newest of the newest minor for a package compared by
	// its minor version
	build string
	// Why its newest version could not be looked up, empty when it was
	failure string
	// Addresses of the archives of that build for a package compared by its minor version, when they are not the pinned ones; nil when they
	// are
	moved []string
}

// Whether the decision moves the pin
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

// Newest version upstream offers a package for the target from what its pin there is, and for a package compared by its minor version
// alone whether the archives of the newest build of its newest minor differ from the pinned ones; no version for a package pinned by hand
// or one upstream lists none of. The settings are those of the operation that asks, whose index reads it shares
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

// Archives of a decision for this computer, whose pins are its own, the digests of addresses that did not change kept and the others taken
// from upstream or hashed, upstream asked with the variables of the profile whose update it is; the status says which download is checked
func pinArtifacts(ctx context.Context, cfg *config.Config, p *Package, d *decision, current Archives, r Reporter) (map[string]Archives, error) {
	// The closure of a Termux package is planned by its install, from the repository as it stands then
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

// Archives of a version for this computer, whose pins are its own, each digest taken from upstream or hashed, upstream asked with the
// variables of the profile whose pin it is; the status says which download is checked
func (h *Packages) pinVersion(ctx context.Context, cfg *config.Config, p *Package, version string, r Reporter) (map[string]Archives, error) {
	target := CurrentTarget()
	if reason := p.Missing(target); reason != "" {
		return nil, fmt.Errorf("There is no build of it for this computer: %s", reason)
	}
	urls, err := p.urls(version, target)
	if err != nil {
		return nil, err
	}
	return archives(ctx, cfg, p, version, urls, nil, r)
}

// Archives of the addresses of a version for this computer, a digest already known kept and the others taken from upstream or hashed, the
// index reads of the operation that asks remembered
func archives(ctx context.Context, cfg *config.Config, p *Package, version string, urls []string, known map[string]Artifact, r Reporter) (map[string]Archives,
	error) {
	var pinned Archives
	for i, u := range urls {
		pin := known[u]
		if pin.SHA256 == "" {
			reporter(r).Status(fmt.Sprintf("Checking the downloads of %s %s: %d of %d", p.Name, version, i+1, len(urls)))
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
