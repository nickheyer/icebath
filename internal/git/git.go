// Package git runs git commands in non-interactive, sanitized environments and manages shared repository maintenance.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	var stdout bytes.Buffer
	result, err := run(ctx, dir, env, timeout, input, &stdout, args...)
	if result != nil {
		result.Stdout = strings.ToValidUTF8(stdout.String(), "�")
	}
	return result, err
}

// run executes git like Run while streaming stdout to an io.Writer so callers filtering a few entries do not
// buffer the entire output in memory. The returned Result leaves Stdout empty.
func run(ctx context.Context, dir string, env map[string]string, timeout time.Duration, input []byte, stdout io.Writer, args ...string) (*Result, error) {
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
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	group(cmd)
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &TimeoutError{Args: args, Timeout: timeout}
	}
	result := &Result{Stderr: strings.ToValidUTF8(stderr.String(), "�")}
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

// overrides disables interactive prompts, hooks, pagers, editors, external diff programs, ext remote transport, fsmonitor,
// commit signing and signature verification, and submodule recursion (uninitialized submodules could carry unchecked config).
// Each key uses last-value-wins semantics, so these trailing values override repository config. The git:// proxy command is
// first-value-wins and is disabled via environment variable in Env.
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
	{"protocol.ext.allow", "never"},
	{"core.sshCommand", "ssh -o BatchMode=yes"},
	{"log.showSignature", "false"},
	{"commit.gpgSign", "false"},
	{"tag.gpgSign", "false"},
	{"push.gpgSign", "false"},
	{"merge.verifySignatures", "false"},
	{"submodule.recurse", "false"},
	{"fetch.recurseSubmodules", "false"},
	{"push.recurseSubmodules", "no"},
}

// The repository config keys RepoEnv looks for. A filter driver, a remote helper and the command that lists an alternate's refs are
// read last-value-wins, so an empty value appended after the repository's turns each off. The programs a remote names for upload-pack
// and receive-pack are first-value-wins and a diff driver's command stays a command when it is empty, so neither is a key here: the
// argument helpers (FetchArgs, LsRemoteArgs, DiffArgs, LogArgs) turn those off on the command line. Those arguments do not reach the
// git diff that git starts inside a submodule to show its changes inline, so the format that asks for it is a key here.
var (
	discoveryKeys = `^(filter\..*\.(clean|smudge|process)|remote\..*\.(vcs|proxyauthmethod)|core\.alternaterefscommand|diff\.submodule|include\.path|includeif\..*\.path)$`
	includeIfKey  = lazyRegexp(`(?i)^includeif\..*\.path$`)
	includeKey    = lazyRegexp(`(?i)^include(?:if\..*)?\.path$`)
	filterKey     = lazyRegexp(`(?i)^filter\..+\.(?:clean|smudge|process)$`)
	execDriverKey = lazyRegexp(`(?i)^(?:remote\..+\.(?:vcs|proxyauthmethod)|core\.alternaterefscommand)$`)
)

const (
	// submoduleFormat controls how git diff displays submodules with changed commits.
	submoduleFormat = "diff.submodule"
	// inlineFormat causes git to spawn an inline diff inside each submodule.
	inlineFormat = "diff"
	// listedFormat lists submodule commits directly without spawning child commands.
	listedFormat = "log"
)

// repoVars are the environment variables that point git at one repository, which git drops when it starts inside a submodule.
var repoVars = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_NAMESPACE", "GIT_PREFIX", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE"}

// uploadPack is the stock upload-pack program git invokes on the remote side of a fetch by default.
const uploadPack = "git-upload-pack"

// FetchArgs builds git fetch arguments that prevent executing repository-configured programs: the CLI upload-pack
// overrides remote.<name>.uploadpack, and submodule recursion is disabled so submodule remote configs are ignored.
// Place options before "--" and remote/refspecs after it so config values cannot be interpreted as flags.
func FetchArgs(args ...string) []string {
	return append([]string{"fetch", "--upload-pack=" + uploadPack, "--no-recurse-submodules"}, args...)
}

// LsRemoteArgs builds git ls-remote arguments forcing the stock upload-pack program regardless of remote config.
// Place options before "--" and remote/patterns after it.
func LsRemoteArgs(args ...string) []string {
	return append([]string{"ls-remote", "--upload-pack=" + uploadPack}, args...)
}

// DiffArgs builds git diff arguments that disable repository-configured external diff and textconv drivers.
func DiffArgs(args ...string) []string {
	return append([]string{"diff", "--no-ext-diff", "--no-textconv"}, args...)
}

// LogArgs builds git log arguments that disable signature verification (which spawns configured signing programs
// and injects status output) and diff drivers. Safe under any environment for non-patch logs. When printing patches,
// pair with RepoEnv so inline submodule diffs cannot run submodule diff drivers.
func LogArgs(args ...string) []string {
	return append([]string{"log", "--no-show-signature", "--no-ext-diff", "--no-textconv"}, args...)
}

// OptionLike reports whether name, a remote or ref name read from a repository, would be taken for an option where git expects it.
func OptionLike(name string) bool {
	return strings.HasPrefix(name, "-")
}

const (
	// includeTargets caps included config files inspected for filter drivers before untrusting a repository.
	includeTargets = 16
	// filterKeys caps filter driver keys disabled before untrusting a repository.
	filterKeys    = 256
	configTimeout = 2 * time.Second
	// modulesMost caps checked-out submodules inspected for config before treating a repository as untrusted.
	modulesMost = 64
	// indexTimeout bounds listing a working tree's index, which grows with the number of files tracked.
	indexTimeout = 20 * time.Second
	// gitlinkMode is the file mode the index records for a path that holds another repository's commit.
	gitlinkMode = "160000"
)

// stripInjected removes the environment variables that inject config, and the one that points git config at a single file in place
// of the config git itself reads.
func stripInjected(env map[string]string) {
	for key := range env {
		if key == "GIT_CONFIG" || key == "GIT_CONFIG_PARAMETERS" || key == "GIT_CONFIG_COUNT" || strings.HasPrefix(key, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			delete(env, key)
		}
	}
}

// safeDirectories returns safe.directory entries from system and global git config.
func safeDirectories(ctx context.Context, base map[string]string) []string {
	env := maps.Clone(base)
	stripInjected(env)
	if env["GIT_CONFIG_GLOBAL"] == os.DevNull {
		delete(env, "GIT_CONFIG_GLOBAL")
	}
	if env["GIT_CONFIG_SYSTEM"] == os.DevNull {
		delete(env, "GIT_CONFIG_SYSTEM")
	}
	if env["GIT_CONFIG_NOSYSTEM"] == "1" {
		delete(env, "GIT_CONFIG_NOSYSTEM")
	}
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

// injectedSafeDirectories collects safe.directory values already injected via GIT_CONFIG_KEY_n entries in base.
func injectedSafeDirectories(base map[string]string) []string {
	count, err := strconv.Atoi(base["GIT_CONFIG_COUNT"])
	if err != nil || count <= 0 {
		return nil
	}
	var dirs []string
	for i := range count {
		if !strings.EqualFold(base["GIT_CONFIG_KEY_"+strconv.Itoa(i)], "safe.directory") {
			continue
		}
		if value, ok := base["GIT_CONFIG_VALUE_"+strconv.Itoa(i)]; ok {
			dirs = append(dirs, value)
		}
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
	seen := map[string]bool{}
	for _, dir := range slices.Concat(safe, injectedSafeDirectories(base)) {
		if seen[dir] {
			continue
		}
		seen[dir] = true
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
		// GIT_PROXY_COMMAND overrides core.gitProxy, which uses first-value-wins semantics and cannot be overridden via appended config.
		"GIT_PROXY_COMMAND": "",
		"GIT_CONFIG_COUNT":  strconv.Itoa(len(settings)),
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

// RepoEnv returns a cloned Env for dir with repository-configured executable hooks disabled, covering filter drivers,
// remote helpers, alternate-ref commands across the repo and all checked-out submodules, and inline submodule diffs.
// Returns nil if any included config file cannot be verified. First-value-wins and attribute-driven programs are disabled
// via FetchArgs, LsRemoteArgs, DiffArgs, and LogArgs.
func RepoEnv(ctx context.Context, base map[string]string, dir string) map[string]string {
	env := recall(ctx, "repo\x00"+dir+"\x00"+keyOf(environ(base)), func() map[string]string { return repoEnv(ctx, base, dir) })
	return maps.Clone(env)
}

// repoEnv constructs a RepoEnv by scanning dir's repo config, included config files, and every checked-out
// submodule for keys that spawn external commands. Status and diff runs inside checked-out submodules inherit
// these appended overrides as well.
func repoEnv(ctx context.Context, base map[string]string, dir string) map[string]string {
	env := Env(ctx, base)
	names, ok := driverKeys(ctx, env, dir)
	if !ok {
		return nil
	}
	nested, ok := moduleKeys(ctx, env, dir)
	if !ok {
		return nil
	}
	return disabled(env, append(names, nested...))
}

// moduleKeys collects command-spawning config keys recursively from every checked-out submodule under dir's
// working tree, returning false if any submodule cannot be inspected or the count exceeds modulesMost.
func moduleKeys(ctx context.Context, env map[string]string, dir string) ([]string, bool) {
	// git starts inside a submodule without the variables that name the outer repository, so a submodule is inspected without them.
	inner := maps.Clone(env)
	for _, name := range repoVars {
		delete(inner, name)
	}
	var names []string
	seen := map[string]bool{}
	for queue, scope := []string{dir}, env; len(queue) > 0; queue, scope = queue[1:], inner {
		modules, ok := checkedOut(ctx, scope, queue[0])
		if !ok {
			return nil, false
		}
		for _, module := range modules {
			at := fsx.Resolved(module)
			if seen[at] {
				continue
			}
			if len(seen) >= modulesMost {
				return nil, false
			}
			seen[at] = true
			found, ok := driverKeys(ctx, inner, module)
			if !ok {
				return nil, false
			}
			// A submodule's diff.submodule setting only applies when diffing inside it directly, where that repo gets its own RepoEnv.
			found = slices.DeleteFunc(found, func(key string) bool { return strings.EqualFold(key, submoduleFormat) })
			names, queue = append(names, found...), append(queue, module)
		}
	}
	return names, true
}

// checkedOut returns directories for all checked-out submodules in dir's working tree: every gitlink entry in the
// index that has a .git entry (regardless of .gitmodules, because git traverses all of them). Directories without
// a working tree return an empty slice. Returns false if the index cannot be listed.
func checkedOut(ctx context.Context, env map[string]string, dir string) ([]string, bool) {
	top, err := Run(ctx, "", env, configTimeout, nil, "-C", dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, false
	}
	if top.Code != 0 {
		return nil, true
	}
	root := hostPath(strings.TrimRight(top.Stdout, "\r\n"))
	var links gitlinks
	listed, err := run(ctx, "", env, indexTimeout, nil, &links, "-C", root, "ls-files", "--stage", "-z")
	if err != nil || listed.Code != 0 {
		return nil, false
	}
	var out []string
	for _, name := range links.paths {
		module := filepath.Join(root, filepath.FromSlash(name))
		if _, err := os.Lstat(filepath.Join(module, ".git")); err == nil {
			out = append(out, module)
		}
	}
	return out, true
}

// gitlinks streams `git ls-files --stage -z` output (mode, object, stage, tab, path, NUL) and extracts gitlink
// paths without buffering multi-megabyte working-tree listings in memory.
type gitlinks struct {
	// Partial entry buffered across Write calls until the terminating NUL byte arrives
	entry []byte
	paths []string
}

func (g *gitlinks) Write(listing []byte) (int, error) {
	written := len(listing)
	for {
		end := bytes.IndexByte(listing, 0)
		if end < 0 {
			g.entry = append(g.entry, listing...)
			return written, nil
		}
		g.entry = append(g.entry, listing[:end]...)
		if meta, name, ok := bytes.Cut(g.entry, []byte{'\t'}); ok && bytes.HasPrefix(meta, []byte(gitlinkMode+" ")) {
			g.paths = append(g.paths, string(name))
		}
		g.entry, listing = g.entry[:0], listing[end+1:]
	}
}

// driverKeys lists the program-naming config keys set in the repository dir is in and in the files its config includes, or false if
// an included file cannot be verified. The submodule diff format is one of them when the value git uses asks for a diff inside each
// submodule, or when a file included on a condition sets it at all.
func driverKeys(ctx context.Context, env map[string]string, dir string) ([]string, bool) {
	listed, err := Run(ctx, "", env, configTimeout, nil, "-C", dir, "config", "--includes", "--show-origin", "-z", "--get-regexp", discoveryKeys)
	if err != nil || listed.Code != 0 && listed.Code != 1 {
		return nil, false
	}
	var names []string
	followed := map[string]bool{}
	toplevel := ""
	// Whether the last diff.submodule value listed, the one git uses, asks for a diff run inside each submodule
	inline := false
	fields := strings.Split(listed.Stdout, "\x00")
	includeIfPattern := includeIfKey()
	includePattern := includeKey()
	for i := 0; i+1 < len(fields); i += 2 {
		origin, entry := fields[i], fields[i+1]
		key, value, _ := strings.Cut(entry, "\n")
		if strings.EqualFold(key, submoduleFormat) {
			inline = value == inlineFormat
			continue
		}
		if !includeIfPattern.MatchString(key) {
			names = append(names, key)
			continue
		}
		file, ok := strings.CutPrefix(origin, "file:")
		if !ok {
			return nil, false
		}
		if !filepath.IsAbs(file) {
			if env["GIT_DIR"] != "" || env["GIT_WORK_TREE"] != "" {
				return nil, false
			}
			if toplevel == "" {
				top, err := Run(ctx, "", env, configTimeout, nil, "-C", dir, "rev-parse", "--show-toplevel")
				if err != nil || top.Code != 0 {
					return nil, false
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
			return nil, false
		}
		followed[target] = true
		included, err := Run(ctx, "", env, configTimeout, nil, "config", "--file", target, "--name-only", "-z", "--get-regexp", discoveryKeys)
		if err != nil || included.Code != 0 && included.Code != 1 {
			return nil, false
		}
		found := strings.Split(included.Stdout, "\x00")
		if slices.ContainsFunc(found, includePattern.MatchString) {
			return nil, false
		}
		names = append(names, found...)
	}
	if inline {
		names = append(names, submoduleFormat)
	}
	return names, true
}

// disabled appends empty overrides to env for every command-spawning key in names so they override repository config,
// marks filter drivers non-required so files are read unmodified, and replaces inline submodule diff formats with
// commit-list format. Returns nil if the number of keys exceeds filterKeys.
func disabled(env map[string]string, names []string) map[string]string {
	var off [][2]string
	var required []string
	seen := map[string]bool{}
	filterPattern := filterKey()
	driverPattern := execDriverKey()
	for _, name := range names {
		key := strings.TrimSpace(name)
		if key == "" || seen[key] {
			continue
		}
		if strings.EqualFold(key, submoduleFormat) {
			seen[key] = true
			off = append(off, [2]string{submoduleFormat, listedFormat})
			continue
		}
		isFilter := filterPattern.MatchString(key)
		if !isFilter && !driverPattern.MatchString(key) {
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
var bashDrive = lazyRegexp(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])/(.*)$`)

// Root returns the top-level working tree directory for dir, or an empty string outside a repository.
func Root(ctx context.Context, dir string, env map[string]string) string {
	root, ok := Output(ctx, dir, env, 5*time.Second, "rev-parse", "--show-toplevel")
	if !ok {
		return ""
	}
	return hostPath(root)
}

// hostPath returns a folder path git printed as this system writes it: a Git Bash drive path becomes a drive-letter path on Windows.
func hostPath(root string) string {
	if runtime.GOOS == "windows" {
		if m := bashDrive().FindStringSubmatch(root); m != nil {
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
