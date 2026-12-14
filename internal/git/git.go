// Package git runs git commands in non-interactive, sanitized environments and manages shared repository maintenance.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Result stores the exit code and UTF-8-sanitized output from a git invocation.
type Result struct {
	Code   int
	Stdout string
	Stderr string
}

// TimeoutError indicates a git command exceeded its timeout.
type TimeoutError struct {
	Args    []string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("git %s timed out after %s.", strings.Join(e.Args, " "), strs.Span(e.Timeout))
}

// environ returns env, or the host environment preserving XDG_CONFIG_HOME when env is nil.
func environ(env map[string]string) map[string]string {
	if env == nil {
		return proc.Machine("XDG_CONFIG_HOME")
	}
	return env
}

// executable returns the git env resolves to, with a broken Git for Windows launcher shim replaced by the real git it fails to start.
func executable(env map[string]string) string {
	return unshim(packages.Lookup("git", env), env)
}

// pathIn returns env's PATH entry and whether env explicitly defines one (matching case-insensitively on Windows).
func pathIn(env map[string]string) (string, bool) {
	if env == nil {
		return "", false
	}
	if value, ok := env["PATH"]; ok {
		return value, true
	}
	if runtime.GOOS == "windows" {
		for key, value := range env {
			if strings.EqualFold(key, "PATH") {
				return value, true
			}
		}
	}
	return "", false
}

// Installed reports whether a git that can run is available in env (or on the host PATH when env is nil); the macOS developer tools
// placeholder does not count.
func Installed(env map[string]string) bool {
	if path, ok := pathIn(env); ok {
		found := packages.Which("git", path)
		return found != "" && guard(found, env) == nil
	}
	if found := packages.Lookup("git", environ(env)); found != "git" {
		return guard(found, env) == nil
	}
	found, err := exec.LookPath("git")
	return err == nil && guard(found, env) == nil
}

// Run executes git in dir with env and optional stdin, killing its process group on timeout.
// Non-zero exit codes are returned in Result; start failures and timeouts return an error.
func Run(ctx context.Context, dir string, env map[string]string, timeout time.Duration, input []byte, args ...string) (*Result, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	explicit := env
	env = environ(env)
	var exe string
	if _, ok := pathIn(explicit); ok {
		found := packages.Which("git", searchPath(explicit, dir))
		if found == "" {
			return nil, &exec.Error{Name: "git", Err: exec.ErrNotFound}
		}
		exe = unshim(found, env)
	} else {
		exe = executable(env)
	}
	// Launching the macOS placeholder opens an install dialog and fails, so it is refused before any process starts.
	if err := guard(exe, explicit); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = dir
	cmd.Env = proc.Environ(env)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	group(cmd)
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &TimeoutError{Args: args, Timeout: timeout}
	}
	result := &Result{Stdout: strings.ToValidUTF8(stdout.String(), "�"), Stderr: strings.ToValidUTF8(stderr.String(), "�")}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		result.Code = exit.ExitCode()
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Output runs git and returns trimmed stdout if it exits 0, or false otherwise.
func Output(ctx context.Context, dir string, env map[string]string, timeout time.Duration, args ...string) (string, bool) {
	result, err := Run(ctx, dir, env, timeout, nil, args...)
	if err != nil || result.Code != 0 {
		return "", false
	}
	return strings.TrimSpace(result.Stdout), true
}

// Lines splits text into trimmed, non-empty lines.
func Lines(text string) []string {
	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// overrides disables interactive prompts, hooks, pagers, editors, external diff/proxy helpers, ext remote transport, and fsmonitor.
var overrides = [][2]string{
	{"credential.helper", ""},
	{"core.askPass", ""},
	{"core.fsmonitor", "false"},
	{"core.untrackedCache", "false"},
	{"core.hooksPath", os.DevNull},
	{"core.pager", "cat"},
	{"core.editor", "true"},
	{"sequence.editor", "true"},
	{"diff.external", ""},
	{"core.gitProxy", ""},
	{"protocol.ext.allow", "never"},
	{"core.sshCommand", "ssh -o BatchMode=yes"},
}

var (
	discoveryKeys = `^(filter\..*\.(clean|smudge|process)|remote\..*\.(uploadpack|receivepack|vcs|proxyauthmethod)|diff\..*\.(textconv|command)|include\.path|includeif\..*\.path)$`
	includeIfKey  = regexp.MustCompile(`(?i)^includeif\..*\.path$`)
	includeKey    = regexp.MustCompile(`(?i)^include(?:if\..*)?\.path$`)
	filterKey     = regexp.MustCompile(`(?i)^filter\..+\.(?:clean|smudge|process)$`)
	execDriverKey = regexp.MustCompile(`(?i)^(?:remote\..+\.(?:uploadpack|receivepack|vcs|proxyauthmethod)|diff\..+\.(?:textconv|command))$`)
)

const (
	// includeTargets caps included config files inspected for filter drivers before untrusting a repository.
	includeTargets = 16
	// filterKeys caps filter driver keys disabled before untrusting a repository.
	filterKeys    = 256
	configTimeout = 2 * time.Second
)

// stripInjected removes GIT_CONFIG_* environment injection variables.
func stripInjected(env map[string]string) {
	for key := range env {
		if key == "GIT_CONFIG_PARAMETERS" || key == "GIT_CONFIG_COUNT" || strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			delete(env, key)
		}
	}
}

// safeDirectories returns safe.directory entries from system and global git config.
func safeDirectories(ctx context.Context, base map[string]string) []string {
	env := maps.Clone(base)
	stripInjected(env)
	env["GIT_TERMINAL_PROMPT"] = "0"
	var dirs []string
	for _, scope := range []string{"--system", "--global"} {
		result, err := Run(ctx, "", env, 5*time.Second, nil, "config", scope, "-z", "--get-all", "safe.directory")
		if err != nil || result.Code != 0 {
			continue
		}
		dirs = append(dirs, strings.Split(strings.TrimSuffix(result.Stdout, "\x00"), "\x00")...)
	}
	return dirs
}

// remembered caches per-context git config lookups (safe directories and repo environments).
type remembered struct {
	mu    sync.Mutex
	found map[string]*finding
}

// finding stores a single memoized lookup result.
type finding struct {
	once  sync.Once
	value any
}

type rememberedKey struct{}

// Remembering returns a context that memoizes Env and RepoEnv lookups for its lifetime.
func Remembering(ctx context.Context) context.Context {
	if _, ok := ctx.Value(rememberedKey{}).(*remembered); ok {
		return ctx
	}
	return context.WithValue(ctx, rememberedKey{}, &remembered{found: map[string]*finding{}})
}

// recall returns the memoized result for key under ctx, or calls find directly if ctx is not memoizing.
func recall[T any](ctx context.Context, key string, find func() T) T {
	memo, ok := ctx.Value(rememberedKey{}).(*remembered)
	if !ok {
		return find()
	}
	memo.mu.Lock()
	entry := memo.found[key]
	if entry == nil {
		entry = &finding{}
		memo.found[key] = entry
	}
	memo.mu.Unlock()
	entry.once.Do(func() { entry.value = find() })
	value, _ := entry.value.(T)
	return value
}

// keyOf produces a deterministic cache key from env.
func keyOf(env map[string]string) string {
	var key strings.Builder
	for _, name := range slices.Sorted(maps.Keys(env)) {
		key.WriteString(name)
		key.WriteByte('=')
		key.WriteString(env[name])
		key.WriteByte(0)
	}
	return key.String()
}

// Env returns a non-interactive git environment based on base, preserving user safe.directory entries and disabling user config.
func Env(ctx context.Context, base map[string]string) map[string]string {
	base = environ(base)
	env := maps.Clone(base)
	settings := slices.Clone(overrides)
	safe := recall(ctx, "safe\x00"+keyOf(base), func() []string { return safeDirectories(ctx, base) })
	for _, dir := range safe {
		settings = append(settings, [2]string{"safe.directory", dir})
	}
	stripInjected(env)
	maps.Copy(env, map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GCM_INTERACTIVE":     "Never",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_SYSTEM":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_PAGER":           "cat",
		"PAGER":               "cat",
		"GIT_EDITOR":          "true",
		"GIT_CONFIG_COUNT":    strconv.Itoa(len(settings)),
	})
	for i, setting := range settings {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = setting[0]
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = setting[1]
	}
	return env
}

// Configure appends git config key-value pairs to an Env-created environment.
func Configure(env map[string]string, settings ...[2]string) {
	count, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	for _, setting := range settings {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(count)], env["GIT_CONFIG_VALUE_"+strconv.Itoa(count)] = setting[0], setting[1]
		count++
	}
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(count)
}

// RepoEnv returns a cloned Env for dir with repository filter drivers disabled, or nil if included configs cannot be verified.
func RepoEnv(ctx context.Context, base map[string]string, dir string) map[string]string {
	env := recall(ctx, "repo\x00"+dir+"\x00"+keyOf(environ(base)), func() map[string]string { return repoEnv(ctx, base, dir) })
	return maps.Clone(env)
}

// repoEnv builds a RepoEnv by inspecting dir's config and included files for filter drivers.
func repoEnv(ctx context.Context, base map[string]string, dir string) map[string]string {
	env := Env(ctx, base)
	listed, err := Run(ctx, "", env, configTimeout, nil, "-C", dir, "config", "--includes", "--show-origin", "-z", "--get-regexp", discoveryKeys)
	if err != nil || listed.Code != 0 && listed.Code != 1 {
		return nil
	}
	var names []string
	followed := map[string]bool{}
	toplevel := ""
	fields := strings.Split(listed.Stdout, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		origin, entry := fields[i], fields[i+1]
		key, value, _ := strings.Cut(entry, "\n")
		if !includeIfKey.MatchString(key) {
			names = append(names, key)
			continue
		}
		file, ok := strings.CutPrefix(origin, "file:")
		if !ok {
			return nil
		}
		if !filepath.IsAbs(file) {
			if env["GIT_DIR"] != "" || env["GIT_WORK_TREE"] != "" {
				return nil
			}
			if toplevel == "" {
				top, err := Run(ctx, "", env, configTimeout, nil, "-C", dir, "rev-parse", "--show-toplevel")
				if err != nil || top.Code != 0 {
					return nil
				}
				toplevel = strings.TrimRight(top.Stdout, "\r\n")
			}
			file = filepath.Join(toplevel, file)
		}
		target := fsx.Resolved(filepath.Join(filepath.Dir(file), fsx.ExpandHome(value)))
		info, err := os.Stat(target)
		if followed[target] || err != nil {
			continue
		}
		if !info.Mode().IsRegular() || len(followed) >= includeTargets {
			return nil
		}
		followed[target] = true
		included, err := Run(ctx, "", env, configTimeout, nil, "config", "--file", target, "--name-only", "-z", "--get-regexp", discoveryKeys)
		if err != nil || included.Code != 0 && included.Code != 1 {
			return nil
		}
		found := strings.Split(included.Stdout, "\x00")
		if slices.ContainsFunc(found, includeKey.MatchString) {
			return nil
		}
		names = append(names, found...)
	}
	var off [][2]string
	var required []string
	seen := map[string]bool{}
	for _, name := range names {
		key := strings.TrimSpace(name)
		if key == "" || seen[key] {
			continue
		}
		isFilter := filterKey.MatchString(key)
		if !isFilter && !execDriverKey.MatchString(key) {
			continue
		}
		seen[key] = true
		if off = append(off, [2]string{key, ""}); len(off) > filterKeys {
			return nil
		}
		if isFilter {
			need := key[:strings.LastIndex(key, ".")] + ".required"
			if !seen[need] {
				seen[need] = true
				required = append(required, need)
			}
		}
	}
	for _, key := range required {
		off = append(off, [2]string{key, "false"})
	}
	Configure(env, off...)
	return env
}

// bashDrive matches Git Bash drive paths such as /c/x, /mnt/c/x, or /cygdrive/c/x.
var bashDrive = regexp.MustCompile(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])/(.*)$`)

// Root returns the top-level working tree directory for dir, or an empty string outside a repository.
func Root(ctx context.Context, dir string, env map[string]string) string {
	root, ok := Output(ctx, dir, env, 5*time.Second, "rev-parse", "--show-toplevel")
	if !ok {
		return ""
	}
	if runtime.GOOS == "windows" {
		if m := bashDrive.FindStringSubmatch(root); m != nil {
			root = strings.ToUpper(m[1]) + `:\` + strings.ReplaceAll(m[2], "/", `\`)
		}
	}
	return filepath.Clean(root)
}

// CommonDir returns the shared git directory (resolving worktrees and submodules), or an empty string outside a repository.
func CommonDir(ctx context.Context, dir string, env map[string]string) string {
	common, ok := Output(ctx, dir, env, 10*time.Second, "rev-parse", "--git-common-dir")
	if !ok || common == "" {
		return ""
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return fsx.Resolved(common)
}
