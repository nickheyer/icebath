package packages

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

// Default npm registry URL recorded in package pins.
const npmPublic = "https://registry.npmjs.org/"

// pinnedSource builds a download Source for a pinned archive, applying npm registry overrides and Termux mirror fallbacks.
func pinnedSource(env httpx.Env, rawURL, dest, sha string) (Source, error) {
	if !fullSHA256.MatchString(sha) {
		return Source{}, errors.New("pinned download requires a full lowercase SHA-256 digest")
	}
	source := Source{URL: npmRegistryURL(env, rawURL), Dest: dest, SHA256: sha}
	if filename, ok := termuxPool(rawURL); ok {
		var mirrors []string
		for _, mirror := range termuxMirrors() {
			mirrors = append(mirrors, termux.Pool(mirror, filename))
		}
		source.URL, source.Fallbacks = mirrors[0], mirrors[1:]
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

// npmRegistry returns the configured npm registry URL from env or .npmrc, defaulting to npmPublic.
func npmRegistry(env httpx.Env) string {
	value := strings.TrimSpace(cmp.Or(env("npm_config_registry"), env("NPM_CONFIG_REGISTRY")))
	if value == "" {
		npmrc := strings.TrimSpace(cmp.Or(env("npm_config_userconfig"), env("NPM_CONFIG_USERCONFIG")))
		if npmrc == "" {
			if home, err := os.UserHomeDir(); err == nil {
				npmrc = filepath.Join(home, ".npmrc")
			}
		}
		if data, err := os.ReadFile(fsx.ExpandHome(npmrc)); err == nil {
			scanner := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
			for scanner.Scan() {
				if key, candidate, ok := strings.Cut(scanner.Text(), "="); ok && strings.EqualFold(strings.TrimSpace(key), "registry") {
					value = strings.Trim(strings.TrimSpace(candidate), `"'`)
				}
			}
		}
	}
	if strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://") {
		return strings.TrimRight(value, "/") + "/"
	}
	return npmPublic
}

// npmRegistryURL rewrites public npm tarball URLs to use the configured registry mirror.
func npmRegistryURL(env httpx.Env, rawURL string) string {
	if rest, ok := strings.CutPrefix(rawURL, npmPublic); ok {
		return npmRegistry(env) + rest
	}
	return rawURL
}
