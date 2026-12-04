// Package git is icebath's own runs of git: environments that never prompt, page, open an editor, run hooks or filter drivers, or read
// the user's config beyond the directories it says are safe. The checkout a folder lies in. And the upkeep of a clone many processes
// share: what a killed git leaves behind, and maintenance one process at a time claims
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

// What one run of git gave: its exit status and its output, invalid text replaced
type Result struct {
	Code   int
	Stdout string
	Stderr string
}

// Run of git stopped once it outlasted its time
type TimeoutError struct {
	Args    []string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("`git %s` did not finish within %s.", strings.Join(e.Args, " "), strs.Span(e.Timeout))
}

// Environment of a git run: the one given, such as the profile's or a session's, otherwise this machine's variables alone with the folder
// the user's own git config is in
func environ(env map[string]string) map[string]string {
	if env == nil {
		return proc.Machine("XDG_CONFIG_HOME")
	}
	return env
}

// Whether git is on the search path of the environment, this machine's when nil, otherwise on this process's, which a run then finds it on
func Installed(env map[string]string) bool {
	if packages.Lookup("git", environ(env)) != "git" {
		return true
	}
	_, err := exec.LookPath("git")
	return err == nil
}

// Runs git in the folder with the environment, such as the profile's or a session's, this machine's variables alone when nil, input on
// its stdin, stopped with every process it started once the timeout passes. An error when it could not start or timed out, a non zero
// exit being a Result
func Run(ctx context.Context, dir string, env map[string]string, timeout time.Duration, input []byte, args ...string) (*Result, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	env = environ(env)
	cmd := exec.CommandContext(ctx, packages.Lookup("git", env), args...)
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

// Trimmed output of a run of git in the folder with the environment that succeeded, false for any failure
func Output(ctx context.Context, dir string, env map[string]string, timeout time.Duration, args ...string) (string, bool) {
	result, err := Run(ctx, dir, env, timeout, nil, args...)
	if err != nil || result.Code != 0 {
		return "", false
	}
	return strings.TrimSpace(result.Stdout), true
}

// Lines of text with the empty ones left out, each trimmed
func Lines(text string) []string {
	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// Settings every run of git here is given in place of the user's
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
	{"core.sshCommand", "ssh -o BatchMode=yes"},
}

var (
	discoveryKeys = `^(filter\..*\.(clean|smudge|process)|include\.path|includeif\..*\.path)$`
	includeIfKey  = regexp.MustCompile(`(?i)^includeif\..*\.path$`)
	includeKey    = regexp.MustCompile(`(?i)^include(?:if\..*)?\.path$`)
	filterKey     = regexp.MustCompile(`(?i)^filter\..+\.(?:clean|smudge|process)$`)
)

const (
	// Included config files followed while looking for filter drivers, past which the repository is not trusted
	includeTargets = 16
	// Filter driver keys turned off, past which the repository is not trusted
	filterKeys    = 256
	configTimeout = 2 * time.Second
)

// Removes the ways an environment hands git settings of its own
func stripInjected(env map[string]string) {
	for key := range env {
		if key == "GIT_CONFIG_PARAMETERS" || key == "GIT_CONFIG_COUNT" || strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			delete(env, key)
		}
	}
}

// Directories the user's own git config says are safe, in the order git reads them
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

// What the work done under one context asks of git's config, each asked once for all of that work: the user's safe directories by the
// environment they were read in, and the environment of each repository by its folder and the environment it was made from
type remembered struct {
	mu    sync.Mutex
	found map[string]*finding
}

// One answer the work under a context keeps, the work that needs it while it is asked waiting for it
type finding struct {
	once  sync.Once
	value any
}

type rememberedKey struct{}

// Context under which Env and RepoEnv ask git for the user's safe directories, and for the filter drivers of each repository, once for all
// the work done under it, such as the reads of one request: a change of git's config meanwhile reaches the next request rather than this
// one. A context that remembers already is given back as it is
func Remembering(ctx context.Context) context.Context {
	if _, ok := ctx.Value(rememberedKey{}).(*remembered); ok {
		return ctx
	}
	return context.WithValue(ctx, rememberedKey{}, &remembered{found: map[string]*finding{}})
}

// Answer of the key as the context keeps it, asked of find the first time and kept for every later ask. Asked of find every time under a
// context that remembers nothing. The answer is shared, so no caller changes it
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

// Environment as one text that tells it from any other: every variable with its value, in the order of their names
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

// Environment of a git run that never prompts or runs the user's hooks, pager or editor: base, such as the profile's or a session's,
// otherwise this machine's variables alone, with git's config replaced by the overrides and the user's safe directories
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

// Adds settings to an environment Env made, after those it holds
func Configure(env map[string]string, settings ...[2]string) {
	count, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	for _, setting := range settings {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(count)], env["GIT_CONFIG_VALUE_"+strconv.Itoa(count)] = setting[0], setting[1]
		count++
	}
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(count)
}

// Environment of a git run in one repository from base, as Env makes it, that also turns off every filter driver its config names,
// following its included files. nil when what it includes cannot be followed with certainty. Each call is given a map of its own
func RepoEnv(ctx context.Context, base map[string]string, dir string) map[string]string {
	env := recall(ctx, "repo\x00"+dir+"\x00"+keyOf(environ(base)), func() map[string]string { return repoEnv(ctx, base, dir) })
	return maps.Clone(env)
}

// Environment of a git run in one repository from base, as RepoEnv gives it, read from the repository's config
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
		if key == "" || seen[key] || !filterKey.MatchString(key) {
			continue
		}
		seen[key] = true
		if off = append(off, [2]string{key, ""}); len(off) > filterKeys {
			return nil
		}
		need := key[:strings.LastIndex(key, ".")] + ".required"
		if !seen[need] {
			seen[need] = true
			required = append(required, need)
		}
	}
	for _, key := range required {
		off = append(off, [2]string{key, "false"})
	}
	Configure(env, off...)
	return env
}

// A drive path as Git Bash writes it on Windows: /c/x, /mnt/c/x or /cygdrive/c/x
var bashDrive = regexp.MustCompile(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])/(.*)$`)

// Top of the checkout the folder lies in, as git in the environment finds it, in the form of this system. Empty outside one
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

// Folder holding the objects of the checkout the folder lies in, as git in the environment finds it, the one a worktree or submodule .git
// file leads to. Empty outside one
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
