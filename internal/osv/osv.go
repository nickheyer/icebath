// Package osv queries the OSV database for package malware advisories and security vulnerabilities, caching results per profile.
package osv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	osvconfig "github.com/nickheyer/icebath/v2/internal/osv/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Supported package runner executables mapped to their OSV ecosystem.
var launchers = map[string]string{"npx": "npm", "npx.cmd": "npm", "uvx": "PyPI", "uvx.cmd": "PyPI", "uvx.exe": "PyPI", "pipx": "PyPI", "pipx.exe": "PyPI"}

var (
	npmScoped   = regexp.MustCompile(`^(@[^/]+/[^@]+)(?:@(.+))?$`)
	pypiPackage = regexp.MustCompile(`^([a-zA-Z0-9._-]+)(?:\[[^\]]*\])?(?:==(.+))?$`)
	pypiName    = regexp.MustCompile(`^[a-zA-Z0-9._-]+`)
	// Matches an exact npm version rather than a range or tag.
	exact = regexp.MustCompile(`^v?\d+(?:\.\d+)*(?:[-+][0-9A-Za-z.-]+)?$`)
)

// Maximum cached malware check entries.
const kept = 256

// Ecosystem returns the OSV ecosystem for a launcher command, or "" if unrecognized.
func Ecosystem(command string) string {
	return launchers[strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/")))]
}

// Launcher flags specifying the target package vs. other value-taking flags.
var (
	packageOptions = map[string][]string{"npx": {"--package", "-p"}, "uvx": {"--from"}, "pipx": {"--spec"}}
	valueOptions   = map[string][]string{"npx": {"--call", "-c", "--cache", "--registry"},
		"uvx": {"--python", "-p", "--with", "--index-url", "--extra-index-url", "-i"}, "pipx": {"--python", "--pip-args", "--index-url", "-i"}}
)

// Launched extracts the target package specifier from an npx, uvx, or pipx invocation.
func Launched(command string, args []string) string {
	launcher := strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/")))
	launcher = strings.TrimSuffix(strings.TrimSuffix(launcher, ".cmd"), ".exe")
	subcommand := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if slices.Contains(packageOptions[launcher], arg) {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		for _, option := range packageOptions[launcher] {
			if value, ok := strings.CutPrefix(arg, option+"="); ok && strings.HasPrefix(option, "--") {
				return value
			}
		}
		if strings.HasPrefix(arg, "-") {
			if slices.Contains(valueOptions[launcher], arg) {
				i++
			}
			continue
		}
		if launcher == "pipx" && !subcommand && (arg == "run" || arg == "install" || arg == "inject") {
			subcommand = true
			continue
		}
		return arg
	}
	return ""
}

// Launch checks the target package of a launcher command for malware and returns a block message, or "" if clean or unchecked.
func Launch(ctx context.Context, cfg *config.Config, command string, args []string) string {
	ecosystem := Ecosystem(command)
	if ecosystem == "" {
		return ""
	}
	if token := Launched(command, args); token != "" {
		return Check(ctx, cfg, ecosystem, token)
	}
	return ""
}

// Parse extracts the package name and exact pinned version from an npm or PyPI package specifier.
func Parse(ecosystem, token string) (string, string) {
	name, version := token, ""
	switch {
	case ecosystem == "npm" && strings.HasPrefix(token, "@"):
		if found := npmScoped.FindStringSubmatch(token); found != nil {
			name, version = found[1], found[2]
		}
	case ecosystem == "npm":
		if at := strings.LastIndex(token, "@"); at > 0 {
			name, version = token[:at], token[at+1:]
		}
	default:
		if found := pypiPackage.FindStringSubmatch(token); found != nil {
			name, version = found[1], found[2]
		} else {
			name = pypiName.FindString(token)
		}
		if strings.ContainsAny(version, "*,<>!~= ") {
			version = ""
		}
		return name, version
	}
	if !exact.MatchString(version) {
		version = ""
	}
	return name, version
}

// answer stores a cached malware check result and its expiration timestamp.
type answer struct {
	Expiry float64 `json:"expiry"`
	Result *string `json:"result"`
}

type cache struct {
	Version int               `json:"version"`
	Entries map[string]answer `json:"entries"`
}

func cachePath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "osv_check.json")
}

// load reads the malware check cache from disk, returning an empty map if missing or invalid.
func load(path string) map[string]answer {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]answer{}
	}
	var disk cache
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF")), &disk) != nil || disk.Version != 1 || disk.Entries == nil {
		return map[string]answer{}
	}
	return disk.Entries
}

// store writes a malware check result to the disk cache, pruning expired and oldest entries.
func store(path, key string, value answer, now float64) {
	entries := load(path)
	entries[key] = value
	maps.DeleteFunc(entries, func(_ string, a answer) bool { return a.Expiry <= now })
	if len(entries) > kept {
		keys := slices.SortedFunc(maps.Keys(entries), func(a, b string) int {
			switch ea, eb := entries[a].Expiry, entries[b].Expiry; {
			case ea < eb:
				return -1
			case ea > eb:
				return 1
			}
			return strings.Compare(a, b)
		})
		for _, old := range keys[:len(entries)-kept] {
			delete(entries, old)
		}
	}
	data, err := json.Marshal(cache{Version: 1, Entries: entries})
	if err == nil {
		err = fsx.Write(path, data, 0o644)
	}
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Failed to save OSV check cache")
	}
}

// Check queries OSV for malware advisories on an npm or PyPI package, returning a block message if found or "" if clean or unreachable.
func Check(ctx context.Context, cfg *config.Config, ecosystem, token string) string {
	name, version := Parse(ecosystem, token)
	if name == "" {
		return ""
	}
	key := ecosystem + "|" + name + "|" + version
	path := cachePath(cfg)
	now := float64(time.Now().UnixNano()) / 1e9
	if cached, ok := load(path)[key]; ok && now < cached.Expiry {
		if cached.Result == nil {
			return ""
		}
		return *cached.Result
	}
	advisories, err := query(ctx, cfg.Getenv, cfg.GetString(osvconfig.Endpoint), name, ecosystem, version)
	if err != nil {
		log.Debug().Str("ecosystem", ecosystem).Str("package", name).Err(httpx.Unaddressed(err)).
			Msg("OSV malware check failed; allowing package")
		return ""
	}
	var result *string
	if len(advisories) > 0 {
		ids, summaries := make([]string, len(advisories)), make([]string, len(advisories))
		for i, a := range advisories {
			ids[i] = a.ID
			summary := a.Summary
			if summary == "" {
				summary = a.ID
			}
			summaries[i] = strings.TrimRight(strings.TrimSpace(summary), ".;")
		}
		message := fmt.Sprintf("Blocked %s package %s due to known malware advisories (%s): %s.", ecosystem, name,
			strings.Join(ids, ", "), strings.Join(summaries, ". "))
		result = &message
	}
	store(path, key, answer{Expiry: now + cfg.GetDuration(osvconfig.CacheTTL).Seconds(), Result: result}, now)
	if result == nil {
		return ""
	}
	return *result
}

type advisory struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
}

// query fetches MAL-prefixed malware advisories for a package from the OSV API.
func query(ctx context.Context, env httpx.Env, endpoint, name, ecosystem, version string) ([]advisory, error) {
	payload := map[string]any{"package": map[string]any{"name": name, "ecosystem": ecosystem}}
	if version != "" {
		payload["version"] = version
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "icebath-agent-osv-check/1.0")
	resp, err := httpx.Client(env, 10*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OSV returned %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var result struct {
		Vulns []advisory `json:"vulns"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(result.Vulns, func(v advisory) bool { return !strings.HasPrefix(v.ID, "MAL-") }), nil
}
