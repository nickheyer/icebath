// Package osv queries the OSV database for package malware advisories and security vulnerabilities, caching results per profile.
package osv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	osvconfig "github.com/lotekrelay/icebath/v2/internal/osv/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Package runner commands mapped to the OSV ecosystem their packages come from.
var launchers = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"npx":  "npm",
		"npm":  "npm",
		"pnpx": "npm",
		"pnpm": "npm",
		"yarn": "npm",
		"bunx": "npm",
		"bun":  "npm",
		"uvx":  "PyPI",
		"uv":   "PyPI",
		"pipx": "PyPI",
	}
})

// Node package manager subcommands that fetch and execute packages like npx.
var nodeVerbs = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"npm":  {"exec", "x"},
		"pnpm": {"dlx"},
		"yarn": {"dlx"},
		"bun":  {"x"},
	}
})

var (
	npmScoped   = lazyRegexp(`^(@[^/]+/[^@]+)(?:@(.+))?$`)
	pypiPackage = lazyRegexp(`^([a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?)(?:\[[^\]]*\])?(?:==(.+))?$`)
	pypiName    = lazyRegexp(`^[a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?`)
	// Matches the name@version form accepted by uv, uvx, and poetry alongside name==version.
	// The version must start with a digit (after an optional v), so tags like @latest and ranges like @^2.1 are unpinned.
	pypiTagged = lazyRegexp(`^([a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?)(?:\[[^\]]*\])?@([vV]?\d[0-9A-Za-z.+_-]*)$`)
	// Matches an exact npm version rather than a range or tag.
	exact = lazyRegexp(`^v?\d+(?:\.\d+)*(?:[-+][0-9A-Za-z.-]+)?$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// tagging lists Python runners that accept name@version syntax alongside name==version.
// For other tools (such as pip and pipx), @ introduces a direct URL or path rather than a version pin.
var tagging = sync.OnceValue(func() map[string]bool { return map[string]bool{"uv": true, "uvx": true, "poetry": true} })

// Maximum cached malware check entries.
const kept = 256

// runner returns the lowercase name of a launcher command without its folder and without a Windows script or executable suffix.
func runner(command string) string {
	name := strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/")))
	for _, suffix := range []string{".cmd", ".exe", ".bat", ".ps1"} {
		if bare, ok := strings.CutSuffix(name, suffix); ok {
			return bare
		}
	}
	return name
}

// Ecosystem returns the OSV ecosystem for a launcher command, or "" if unrecognized.
func Ecosystem(command string) string {
	return launchers()[runner(command)]
}

// Long value-taking flags per launcher family (excluding package-specifying flags handled explicitly).
var (
	npxValueFlags = []string{
		"--cache", "--userconfig", "--globalconfig", "--prefix", "--registry", "--shell", "--workspace", "--script-shell", "--loglevel",
		"--dir", "--filter", "--cwd", "--config",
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

// Packages extracts all target package specifiers from a package runner invocation: npx, npm exec, pnpx, pnpm dlx, yarn dlx, bunx, bun x,
// uvx, uv, or pipx.
func Packages(command string, args []string) []string {
	launcher := runner(command)
	var raw []string
	switch launcher {
	case "npx":
		raw = nodePackages(args, true, false)
	case "pnpx", "bunx":
		raw = nodePackages(args, false, false)
	case "npm", "pnpm", "yarn", "bun":
		raw = verbPackages(args, launcher == "npm", nodeVerbs()[launcher])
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

// verbPackages extracts the packages a node package manager fetches when its subcommand is one of verbs. The flags ahead of the subcommand
// are read together with the ones behind it, because the managers accept --package in both places.
func verbPackages(args []string, npm bool, verbs []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return nil
		case !strings.HasPrefix(arg, "-"):
			if !slices.Contains(verbs, arg) {
				return nil
			}
			return nodePackages(slices.Concat(args[:i], args[i+1:]), npm, npm)
		case arg == "--package" || arg == "-p" || arg == "-C" || arg == "-F" || npm && (arg == "--call" || arg == "-c" || arg == "-w"):
			i++
		default:
			if exactMatch, _ := hasLongValue(arg, npxValueFlags); exactMatch {
				i++
			}
		}
	}
	return nil
}

// nodePackages extracts all -p/--package values, or the positional package when none is set, from npx and similar runners.
// npm enables npm flags where -c/--call supplies a shell command instead of a positional package and -w selects a workspace.
// anywhere continues reading flags after the positional package up to "--", matching npm exec.
func nodePackages(args []string, npm, anywhere bool) []string {
	var explicit []string
	positional := ""
	hasCall := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if positional == "" && i+1 < len(args) {
				positional = args[i+1]
			}
			break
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
		if npm && (arg == "--call" || arg == "-c") {
			hasCall = true
			i++
			continue
		}
		if npm && (strings.HasPrefix(arg, "--call=") || strings.HasPrefix(arg, "-c=")) {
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
				case 'c', 'w':
					if !npm {
						continue
					}
					hasCall = hasCall || arg[j] == 'c'
					if j+1 == len(arg) {
						i++
					}
					j = len(arg)
				case 'C', 'F':
					if j+1 == len(arg) {
						i++
					}
					j = len(arg)
				}
			}
			continue
		}
		if positional == "" {
			positional = arg
		}
		if !anywhere {
			break
		}
	}
	switch {
	case len(explicit) > 0:
		return explicit
	case hasCall || positional == "":
		return nil
	}
	return []string{positional}
}

// uvFlagConsumesNext reports whether a uv flag token consumes the following argument as its value.
func uvFlagConsumesNext(arg string) bool {
	if exactMatch, attached := hasLongValue(arg, uvValueFlags); exactMatch || attached {
		return exactMatch
	}
	if strings.HasPrefix(arg, "--") || !strings.HasPrefix(arg, "-") || len(arg) <= 1 {
		return false
	}
	for j := 1; j < len(arg); j++ {
		switch arg[j] {
		case 'C', 'p', 'i', 'f', 'c', 'b', 'P', 'r', 'e':
			return j+1 == len(arg)
		}
	}
	return false
}

// uvSubcommandPackages dispatches uv invocations (such as "uv tool run", "uv tool install", "uv run --with", or "uv pip install").
func uvSubcommandPackages(args []string) []string {
	var rest []string
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(words) == 0 && strings.HasPrefix(arg, "-") {
			if uvFlagConsumesNext(arg) {
				i++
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
				if uvFlagConsumesNext(rest[i]) {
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
				if uvFlagConsumesNext(rest[i]) {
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

// requirements splits a uv --with value on commas while ignoring commas inside extras brackets or version ranges like "name>=1,<2".
func requirements(value string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range value {
		switch {
		case r == '[':
			depth++
		case r == ']' && depth > 0:
			depth--
		case r == ',' && depth == 0:
			if rest := strings.TrimSpace(value[i+1:]); rest != "" && strings.ContainsRune("!=<>~", rune(rest[0])) {
				continue
			}
			if part := strings.TrimSpace(value[start:i]); part != "" {
				out = append(out, part)
			}
			start = i + 1
		}
	}
	if part := strings.TrimSpace(value[start:]); part != "" {
		out = append(out, part)
	}
	return out
}

// uvPackages extracts --from, all --with/-w and --with-executables-from values, and positional package specs from uvx or uv subcommand
// arguments.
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
		if arg == "--with" || arg == "-w" || arg == "--with-executables-from" {
			if i+1 < len(args) {
				i++
				withPkgs = append(withPkgs, requirements(args[i])...)
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--with="); ok {
			withPkgs = append(withPkgs, requirements(val)...)
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--with-executables-from="); ok {
			withPkgs = append(withPkgs, requirements(val)...)
			continue
		}
		if val, ok := strings.CutPrefix(arg, "-w="); ok {
			withPkgs = append(withPkgs, requirements(val)...)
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
						withPkgs = append(withPkgs, requirements(strings.TrimPrefix(arg[j+1:], "="))...)
					} else if i+1 < len(args) {
						i++
						withPkgs = append(withPkgs, requirements(args[i])...)
					}
					j = len(arg)
				case 'C', 'p', 'i', 'f', 'c', 'b', 'P', 'r', 'e':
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

// pipxPackages extracts --spec, --preinstall, --with, and positional package specs from pipx arguments.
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
		if arg == "--preinstall" || arg == "--with" {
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
		if val, ok := strings.CutPrefix(arg, "--with="); ok {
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

// Maximum time Launch spends checking packages in a single command against OSV.
var launchWait = 10 * time.Second

// Launch checks every package a command would fetch through a package runner (including wrappers and shells) for malware,
// returning the block message for the first flagged package in Targets order, or "" if all are clean or unchecked.
func Launch(ctx context.Context, cfg *config.Config, command string, args []string) string {
	named := Targets(command, args)
	if len(named) == 0 {
		return ""
	}
	// Screen all packages in one batch under a single deadline.
	ctx, cancel := context.WithTimeout(ctx, launchWait)
	defer cancel()
	found := Screen(ctx, cfg, named)
	for i := range named {
		if found[i] != "" {
			return found[i]
		}
	}
	return ""
}

// Parse extracts the package name and exact pinned version from an npm or PyPI specifier according to launcher syntax.
// Pass "" for launcher when parsing standalone specifiers such as script metadata.
// Versions are normalized without a leading "v" to match OSV, and ranges or tags like "latest" return "".
func Parse(launcher, ecosystem, token string) (string, string) {
	name, version := token, ""
	switch {
	case ecosystem == "npm" && strings.HasPrefix(token, "@"):
		if found := npmScoped().FindStringSubmatch(token); found != nil {
			name, version = found[1], found[2]
		}
	case ecosystem == "npm":
		if at := strings.LastIndex(token, "@"); at > 0 {
			name, version = token[:at], token[at+1:]
		}
	default:
		if found := pypiPackage().FindStringSubmatch(token); found != nil {
			name, version = found[1], found[2]
		} else if found := pypiTagged().FindStringSubmatch(token); found != nil && tagging()[runner(launcher)] {
			name, version = found[1], found[2]
		} else {
			name = pypiName().FindString(token)
		}
		if strings.ContainsAny(version, "*,<>!~= ") {
			version = ""
		}
		return name, unprefixed(version)
	}
	if !exact().MatchString(version) {
		version = ""
	}
	return name, unprefixed(version)
}

// unprefixed returns version without the v some people write before it (v1.2.3), which npm and the Python tools read as the same
// release and OSV never lists.
func unprefixed(version string) string {
	if len(version) > 1 && (version[0] == 'v' || version[0] == 'V') && version[1] >= '0' && version[1] <= '9' {
		return version[1:]
	}
	return version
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
var cacheLockWait = 5 * time.Second

// cacheMu serializes in-process writes to osv_check.json.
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

// load reads the malware check cache from disk without waiting on the writer mutex.
func load(path string) map[string]answer {
	return loadLocked(path)
}

// store writes one malware check result to the disk cache.
func store(path, key string, value answer, now float64) {
	storeAll(path, map[string]answer{key: value}, now)
}

// storeAll writes malware check results to the disk cache atomically with owner-only permissions, pruning expired and oldest entries.
// It skips writing if the file lock cannot be acquired.
func storeAll(path string, fresh map[string]answer, now float64) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Skipped saving OSV check cache because its directory could not be created")
		return
	}
	release, err := fsx.Lock(context.Background(), path+".lock", cacheLockWait)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Skipped saving OSV check cache because the file lock could not be acquired")
		return
	}
	defer release()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	entries := loadLocked(path)
	maps.Copy(entries, fresh)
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
func Check(ctx context.Context, cfg *config.Config, launcher, ecosystem, token string) string {
	name, version := Parse(launcher, ecosystem, token)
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
			Msg("OSV malware check failed, allowing package")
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

// query fetches MAL-prefixed malware advisories for a package from the OSV API across all response pages.
func query(ctx context.Context, env httpx.Env, endpoint, name, ecosystem, version string) ([]advisory, error) {
	payload := map[string]any{"package": map[string]any{"name": name, "ecosystem": ecosystem}}
	if version != "" {
		payload["version"] = version
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var found []advisory
	for round := 0; ; round++ {
		if round >= maxPages {
			return nil, errors.New("OSV kept paging past 100 pages, so the check stopped.")
		}
		vulns, next, err := queryPage(ctx, env, endpoint, payload)
		if err != nil {
			return nil, err
		}
		found = append(found, vulns...)
		if next == "" {
			break
		}
		payload["page_token"] = next
	}
	return slices.DeleteFunc(found, func(v advisory) bool { return !strings.HasPrefix(v.ID, "MAL-") }), nil
}

// queryPage sends one OSV query and returns the page's advisories plus the next page token, or "" on the final page.
func queryPage(ctx context.Context, env httpx.Env, endpoint string, payload map[string]any) ([]advisory, string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "icebath-agent-osv-check/1.0")
	resp, err := httpx.Client(env, 10*time.Second).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("OSV returned %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	var result struct {
		Vulns         []advisory `json:"vulns"`
		NextPageToken string     `json:"next_page_token"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, "", err
	}
	return result.Vulns, result.NextPageToken, nil
}
