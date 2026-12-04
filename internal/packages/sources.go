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

// Registry the pins record npm tarballs against
const npmPublic = "https://registry.npmjs.org/"

// Download of a pinned archive: npm tarballs from the registry the environment's user set, an archive of Termux's repository from the mirror
// the phone's pkg uses with the other mirrors after it, the same bytes checked by the same hash
func pinnedSource(env httpx.Env, rawURL, dest, sha string) (Source, error) {
	if !fullSHA256.MatchString(sha) {
		return Source{}, errors.New("A pinned download needs its whole SHA-256 in lower case.")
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

// Path of an archive of Termux's repository under any mirror, from its address on the origin. false for any other address
func termuxPool(rawURL string) (string, bool) {
	rest, ok := strings.CutPrefix(rawURL, termux.Upstream+"/")
	if !ok || !strings.HasPrefix(rest, "pool/") {
		return "", false
	}
	return rest, true
}

// Registry npm resolves from in the environment, such as the profile's: its npm_config_registry, otherwise the registry of the npmrc its
// npm_config_userconfig names or of the user's own, otherwise the public one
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

// A public npm registry address moved onto the registry the environment's user set, any other address unchanged
func npmRegistryURL(env httpx.Env, rawURL string) string {
	if rest, ok := strings.CutPrefix(rawURL, npmPublic); ok {
		return npmRegistry(env) + rest
	}
	return rawURL
}
