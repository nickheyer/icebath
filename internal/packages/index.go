package packages

import (
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Fetch downloads an upstream index URL, using the current operation's in-memory cache if active.
func Fetch(cfg *config.Config, rawURL string) ([]byte, error) {
	return fetch(cfg, rawURL)
}

// Release describes a published GitHub release tag and its asset filenames.
type Release struct {
	Tag    string
	Assets []string
}

// GitHubReleases returns non-draft, non-prerelease releases from up to pages pages of repo.
func GitHubReleases(cfg *config.Config, repo string, pages int) ([]Release, error) {
	var out []Release
	err := releasePages(cfg, repo, pages, func(r release) bool {
		if r.Draft || r.Prerelease {
			return false
		}
		published := Release{Tag: r.Tag}
		for _, asset := range r.Assets {
			published.Assets = append(published.Assets, asset.Name)
		}
		out = append(out, published)
		return false
	})
	if err != nil {
		return nil, fmt.Errorf("could not fetch releases for %s: %w", repo, err)
	}
	return out, nil
}

// GitHubBuilds returns non-draft releases (including prereleases) from up to pages pages of repo.
func GitHubBuilds(cfg *config.Config, repo string, pages int) ([]Release, error) {
	var out []Release
	err := releasePages(cfg, repo, pages, func(r release) bool {
		if r.Draft {
			return false
		}
		published := Release{Tag: r.Tag}
		for _, asset := range r.Assets {
			published.Assets = append(published.Assets, asset.Name)
		}
		out = append(out, published)
		return false
	})
	if err != nil {
		return nil, fmt.Errorf("could not fetch builds for %s: %w", repo, err)
	}
	return out, nil
}

// GitHubDigests returns published SHA-256 digests keyed by asset filename for a GitHub release tag.
func GitHubDigests(cfg *config.Config, repo, tag string) (map[string]string, error) {
	var published struct {
		Assets []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := fetchJSON(cfg, fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/%s", repo, tag), &published); err != nil {
		return nil, err
	}
	out := map[string]string{}
	digestPattern := fullSHA256()
	for _, asset := range published.Assets {
		if digest, ok := strings.CutPrefix(asset.Digest, "sha256:"); ok && digestPattern.MatchString(digest) {
			out[asset.Name] = digest
		}
	}
	return out, nil
}
