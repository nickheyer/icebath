package packages

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/termux"
)

// Default npm registry URL recorded in package pins.
const npmPublic = "https://registry.npmjs.org/"

// pinnedSource builds a download Source for a pinned archive: the archive's own origin (through the user's npm registry for npm
// tarballs and through the Termux mirrors for Termux pool archives), then each content-addressed artifact mirror at <mirror>/<sha256>.
// The pinned digest is checked whichever source serves the bytes.
func pinnedSource(env httpx.Env, home, rawURL, dest, sha string, mirrors []string) (Source, error) {
	if !fullSHA256().MatchString(sha) {
		return Source{}, errors.New("pinned download requires a full lowercase SHA-256 digest")
	}
	source := Source{URL: npmRegistryURL(env, home, rawURL), Dest: dest, SHA256: sha}
	// A LAN npm registry is often plain HTTP, and only the URL rewritten onto it may use it.
	if registry := npmRegistry(env, home); source.URL != rawURL && strings.HasPrefix(registry, "http://") {
		source.Plain = append(source.Plain, registry)
	}
	if filename, ok := termuxPool(rawURL); ok {
		var pools []string
		for _, mirror := range termuxMirrors() {
			pools = append(pools, termux.Pool(mirror, filename))
		}
		source.URL, source.Fallbacks = pools[0], pools[1:]
	}
	for _, mirror := range mirrors {
		mirror = strings.TrimRight(strings.TrimSpace(mirror), "/")
		if mirror == "" {
			continue
		}
		at := mirror + "/" + sha
		if at == source.URL || slices.Contains(source.Fallbacks, at) {
			continue
		}
		source.Fallbacks = append(source.Fallbacks, at)
		if strings.HasPrefix(at, "http://") {
			source.Plain = append(source.Plain, mirror+"/")
		}
	}
	return source, nil
}

// termuxPool extracts the pool relative path from an upstream Termux archive URL.
func termuxPool(rawURL string) (string, bool) {
	rest, ok := strings.CutPrefix(rawURL, termux.Upstream+"/")
	if !ok || !strings.HasPrefix(rest, "pool/") {
		return "", false
	}
	return rest, true
}

// npmRegistry returns the npm registry the user configured, as npm resolves it: npm_config_registry beats registry= in the user
// npmrc (userNpmrc), and the public registry is the default. home is icebath's state directory, which may hold its own npmrc.
func npmRegistry(env httpx.Env, home string) string {
	value := strings.TrimSpace(cmp.Or(env("npm_config_registry"), env("NPM_CONFIG_REGISTRY")))
	if value == "" {
		if npmrc := userNpmrc(env, home); npmrc != "" {
			value = strings.TrimSpace(readNpmrc(npmrc, env)["registry"])
		}
	}
	if strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://") {
		return strings.TrimRight(value, "/") + "/"
	}
	return npmPublic
}

// npmRegistryURL rewrites public npm tarball URLs to use the configured registry mirror.
func npmRegistryURL(env httpx.Env, home, rawURL string) string {
	if rest, ok := strings.CutPrefix(rawURL, npmPublic); ok {
		return npmRegistry(env, home) + rest
	}
	return rawURL
}
