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
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	osvconfig "github.com/nickheyer/icebath/v2/internal/osv/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Supported package runner executables mapped to their OSV ecosystem.
var launchers = map[string]string{
	"npx":      "npm",
	"npx.cmd":  "npm",
	"npx.exe":  "npm",
	"uvx":      "PyPI",
	"uvx.cmd":  "PyPI",
	"uvx.exe":  "PyPI",
	"uv":       "PyPI",
	"uv.cmd":   "PyPI",
	"uv.exe":   "PyPI",
	"pipx":     "PyPI",
	"pipx.cmd": "PyPI",
	"pipx.exe": "PyPI",
}

var (
	npmScoped   = regexp.MustCompile(`^(@[^/]+/[^@]+)(?:@(.+))?$`)
	pypiPackage = regexp.MustCompile(`^([a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?)(?:\[[^\]]*\])?(?:==(.+))?$`)
	pypiName    = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?`)
	// Matches an exact npm version rather than a range or tag.
	exact = regexp.MustCompile(`^v?\d+(?:\.\d+)*(?:[-+][0-9A-Za-z.-]+)?$`)
)

// Maximum cached malware check entries.
const kept = 256

// Ecosystem returns the OSV ecosystem for a launcher command, or "" if unrecognized.
func Ecosystem(command string) string {
	return launchers[strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/")))]
}

// Long value-taking flags per launcher family (excluding package-specifying flags handled explicitly).
var (
	npxValueFlags = []string{
		"--cache", "--userconfig", "--globalconfig", "--prefix", "--registry", "--shell", "--workspace", "--script-shell", "--loglevel",
	}
	uvValueFlags = []string{
		"--python", "--index-url", "--default-index", "--index", "--extra-index-url", "--find-links",
		"--constraint", "--constraints", "--build-constraint", "--build-constraints", "--override", "--overrides",
		"--with-requirements", "--with-editable", "--prerelease", "--index-strategy", "--keyring-provider",
		"--allow-insecure-host", "--trusted-host", "--exclude-newer", "--upgrade-package", "--reinstall-package",
		"--config-file", "--cache-dir", "--directory", "--project", "--color", "--python-preference",
		"--python-fetch", "--python-downloads", "--resolution", "--fork-strategy", "--link-mode", "--env-file",
		"--script", "--requirement", "--requirements", "--editable", "--target", "--prefix",
	}
	pipxValueFlags = []string{
		"--python", "--pip-args", "--index-url", "--suffix", "--editable",
	}
)

// Packages extracts all target package specifiers from an npx, uvx, uv, or pipx invocation.
func Packages(command string, args []string) []string {
	launcher := strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/")))
	launcher = strings.TrimSuffix(strings.TrimSuffix(launcher, ".cmd"), ".exe")
	var raw []string
	switch launcher {
	case "npx":
		raw = npxPackages(args)
	case "uvx":
		raw = uvPackages(args, true, false, true)
	case "uv":
		raw = uvSubcommandPackages(args)
	case "pipx":
		raw = pipxPackages(args)
	}
	var out []string
	for _, spec := range raw {
		spec = strings.TrimSpace(spec)
		if spec != "" && !localSpec(spec) && !slices.Contains(out, spec) {
			out = append(out, spec)
		}
	}
	return out
}

// localSpec reports whether spec is a filesystem path or URL rather than a registry package specifier.
func localSpec(spec string) bool {
	return spec == "." || spec == ".." ||
		strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") ||
		strings.HasPrefix(spec, `.\`) || strings.HasPrefix(spec, `..\`) ||
		strings.HasPrefix(spec, "/") || strings.HasPrefix(spec, `\`) ||
		strings.HasPrefix(spec, "~") || strings.Contains(spec, "://") ||
		strings.HasPrefix(spec, "file:") || strings.HasPrefix(spec, "git+")
}

// hasLongValue checks whether arg matches any flag in flags (either "--flag" consuming the next token or "--flag=value").
func hasLongValue(arg string, flags []string) (exactMatch, attached bool) {
	for _, flag := range flags {
		if arg == flag {
			return true, false
		}
		if strings.HasPrefix(arg, flag+"=") {
			return false, true
		}
	}
	return false, false
}

// npxPackages extracts all -p/--package values or the primary positional package from npx arguments.
func npxPackages(args []string) []string {
	var explicit []string
	positional := ""
	hasCall := false
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if endOfFlags {
			if len(explicit) == 0 && !hasCall && positional == "" {
				positional = arg
			}
			break
		}
		if arg == "--" {
			endOfFlags = true
			continue
		}
		if arg == "--package" || arg == "-p" {
			if i+1 < len(args) {
				i++
				explicit = append(explicit, args[i])
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--package="); ok {
			explicit = append(explicit, val)
			continue
		}
		if val, ok := strings.CutPrefix(arg, "-p="); ok {
			explicit = append(explicit, val)
			continue
		}
		if arg == "--call" || arg == "-c" {
			hasCall = true
			i++
			continue
		}
		if strings.HasPrefix(arg, "--call=") || strings.HasPrefix(arg, "-c=") {
			hasCall = true
			continue
		}
		if exactMatch, attached := hasLongValue(arg, npxValueFlags); exactMatch || attached {
			if exactMatch {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'p':
					if j+1 < len(arg) {
						explicit = append(explicit, strings.TrimPrefix(arg[j+1:], "="))
					} else if i+1 < len(args) {
						i++
						explicit = append(explicit, args[i])
					}
					j = len(arg)
				case 'c':
					hasCall = true
					if j+1 == len(arg) {
						i++
					}
					j = len(arg)
				case 'w':
					if j+1 == len(arg) {
						i++
					}
					j = len(arg)
				}
			}
			continue
		}
		if len(explicit) == 0 && !hasCall && positional == "" {
			positional = arg
		}
		break
	}
	if len(explicit) > 0 {
		return explicit
	}
	if positional != "" {
		return []string{positional}
	}
	return nil
}

// uvSubcommandPackages dispatches uv invocations (such as "uv tool run", "uv tool install", "uv run --with", or "uv pip install").
func uvSubcommandPackages(args []string) []string {
	var rest []string
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(words) == 0 && strings.HasPrefix(arg, "-") {
			if exactMatch, attached := hasLongValue(arg, uvValueFlags); exactMatch || attached {
				if exactMatch {
					i++
				}
			}
			continue
		}
		words = append(words, arg)
		rest = args[i+1:]
		break
	}
	if len(words) == 0 {
		return nil
	}
	switch words[0] {
	case "x":
		return uvPackages(rest, true, false, true)
	case "run":
		return uvPackages(rest, false, false, true)
	case "tool":
		for i := 0; i < len(rest); i++ {
			if strings.HasPrefix(rest[i], "-") {
				if exactMatch, attached := hasLongValue(rest[i], uvValueFlags); exactMatch && !attached {
					i++
				}
				continue
			}
			switch rest[i] {
			case "run":
				return uvPackages(rest[i+1:], true, false, true)
			case "install":
				return uvPackages(rest[i+1:], true, false, false)
			}
			return nil
		}
	case "pip":
		for i := 0; i < len(rest); i++ {
			if strings.HasPrefix(rest[i], "-") {
				if exactMatch, attached := hasLongValue(rest[i], uvValueFlags); exactMatch && !attached {
					i++
				}
				continue
			}
			if rest[i] == "install" {
				return uvPackages(rest[i+1:], true, true, false)
			}
			return nil
		}
	}
	return nil
}

// uvPackages extracts --from, all --with/-w values, and positional package specs from uvx or uv subcommand arguments.
func uvPackages(args []string, takePositional, allPositional, trailingCommand bool) []string {
	fromPkg := ""
	var withPkgs, positionals []string
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if endOfFlags {
			if takePositional && fromPkg == "" {
				positionals = append(positionals, arg)
				if !allPositional {
					break
				}
				continue
			}
			break
		}
		if arg == "--" {
			endOfFlags = true
			continue
		}
		if arg == "--from" {
			if i+1 < len(args) {
				i++
				fromPkg = args[i]
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--from="); ok {
			fromPkg = val
			continue
		}
		if arg == "--with" || arg == "-w" {
			if i+1 < len(args) {
				i++
				withPkgs = append(withPkgs, args[i])
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--with="); ok {
			withPkgs = append(withPkgs, val)
			continue
		}
		if val, ok := strings.CutPrefix(arg, "-w="); ok {
			withPkgs = append(withPkgs, val)
			continue
		}
		if exactMatch, attached := hasLongValue(arg, uvValueFlags); exactMatch || attached {
			if exactMatch {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'w':
					if j+1 < len(arg) {
						withPkgs = append(withPkgs, strings.TrimPrefix(arg[j+1:], "="))
					} else if i+1 < len(args) {
						i++
						withPkgs = append(withPkgs, args[i])
					}
					j = len(arg)
				case 'p', 'i', 'f', 'c', 'b', 'P', 'r', 'e':
					if j+1 == len(arg) {
						i++
					}
					j = len(arg)
				}
			}
			continue
		}
		if takePositional && fromPkg == "" {
			positionals = append(positionals, arg)
		}
		if trailingCommand {
			break
		}
	}
	var out []string
	if fromPkg != "" {
		out = append(out, fromPkg)
	} else {
		out = append(out, positionals...)
	}
	return append(out, withPkgs...)
}

// pipxPackages extracts --spec, --preinstall, and positional package specs from pipx arguments.
func pipxPackages(args []string) []string {
	sub := ""
	specPkg := ""
	var extraPkgs, positionals []string
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if endOfFlags {
			positionals = append(positionals, arg)
			if sub == "run" {
				break
			}
			continue
		}
		if arg == "--" {
			endOfFlags = true
			continue
		}
		if arg == "--spec" {
			if i+1 < len(args) {
				i++
				specPkg = args[i]
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--spec="); ok {
			specPkg = val
			continue
		}
		if arg == "--preinstall" {
			if i+1 < len(args) {
				i++
				extraPkgs = append(extraPkgs, args[i])
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--preinstall="); ok {
			extraPkgs = append(extraPkgs, val)
			continue
		}
		if exactMatch, attached := hasLongValue(arg, pipxValueFlags); exactMatch || attached {
			if exactMatch {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			for j := 1; j < len(arg); j++ {
				if arg[j] == 'i' || arg[j] == 'e' {
					if j+1 == len(arg) {
						i++
					}
					break
				}
			}
			continue
		}
		if sub == "" {
			switch arg {
			case "run", "install", "inject":
				sub = arg
				continue
			case "list", "uninstall", "uninstall-all", "reinstall", "reinstall-all", "upgrade", "upgrade-all", "upgrade-shared",
				"ensurepath", "environment", "completions", "pin", "unpin", "interpreter":
				return nil
			default:
				sub = "run"
			}
		}
		positionals = append(positionals, arg)
		if sub == "run" {
			break
		}
	}
	var out []string
	switch {
	case specPkg != "":
		out = append(out, specPkg)
	case sub == "inject" && len(positionals) > 1:
		out = append(out, positionals[1:]...)
	case sub != "inject" && len(positionals) > 0:
		out = append(out, positionals...)
	}
	return append(out, extraPkgs...)
}

// Launched extracts the primary target package specifier from an npx, uvx, uv, or pipx invocation.
func Launched(command string, args []string) string {
	pkgs := Packages(command, args)
	if len(pkgs) == 0 {
		return ""
	}
	return pkgs[0]
}

// Launch checks every target package of a launcher command for malware and returns a block message, or "" if clean or unchecked.
func Launch(ctx context.Context, cfg *config.Config, command string, args []string) string {
	ecosystem := Ecosystem(command)
	if ecosystem == "" {
		return ""
	}
	for _, token := range Packages(command, args) {
		if msg := Check(ctx, cfg, ecosystem, token); msg != "" {
			return msg
		}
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

// cacheLockWait bounds waiting for the OSV cache file lock.
const cacheLockWait = 5 * time.Second

// cacheMu serializes in-process reads and updates of osv_check.json.
var cacheMu sync.Mutex

// loadLocked reads the malware check cache from disk, returning an empty map if missing or invalid.
func loadLocked(path string) map[string]answer {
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

// load reads the malware check cache from disk under cacheMu.
func load(path string) map[string]answer {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	return loadLocked(path)
}

// store writes a malware check result to the disk cache atomically with owner-only permissions, pruning expired and oldest entries.
func store(path, key string, value answer, now float64) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		if release, err := fsx.Lock(context.Background(), path+".lock", cacheLockWait); err == nil {
			defer release()
		}
	}
	entries := loadLocked(path)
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
		err = fsx.Write(path, data, 0o600)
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
