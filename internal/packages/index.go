package packages

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Body of an upstream index page a package's newest versions are read from, remembered within one operation
func Fetch(cfg *config.Config, rawURL string) ([]byte, error) {
	return fetch(cfg, rawURL)
}

// One published release of a GitHub repository, with the names of its assets
type Release struct {
	Tag    string
	Assets []string
}

// Releases of up to pages pages of a GitHub repository, newest first as GitHub lists them, drafts and prereleases left out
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
		return nil, fmt.Errorf("The releases of %s could not be read: %w", repo, err)
	}
	return out, nil
}

// Builds of up to pages pages of a GitHub repository, newest first as GitHub lists them, drafts left out: its releases with those marked
// prerelease, for a project that publishes every build as one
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
		return nil, fmt.Errorf("The builds of %s could not be read: %w", repo, err)
	}
	return out, nil
}

// Digests GitHub publishes for the files of one release of a repository, in hex by the name of each file, so a pin is made without
// downloading them. A file it publishes none for is left out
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
	for _, asset := range published.Assets {
		if digest, ok := strings.CutPrefix(asset.Digest, "sha256:"); ok && fullSHA256.MatchString(digest) {
			out[asset.Name] = digest
		}
	}
	return out, nil
}
