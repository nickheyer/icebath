package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

var (
	templateVariable = lazyRegexp(`\$\{(ICEBATH_PYTHON|(?:ICEBATH|HERMES)_(?:SKILL_DIR|SESSION_ID))\}`)
	inlineShell      = lazyRegexp("!`([^`\n]+)`")
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// snippetOutput caps the maximum bytes kept from an inline shell snippet's output.
const snippetOutput = 4000

// substitute replaces ${ICEBATH_SKILL_DIR}, ${ICEBATH_SESSION_ID}, and ${ICEBATH_PYTHON} when non-empty.
func substitute(content, dir, session, python string) string {
	variables := templateVariable()
	return variables.ReplaceAllStringFunc(content, func(m string) string {
		name := variables.FindStringSubmatch(m)[1]
		value := session
		switch {
		case name == "ICEBATH_PYTHON":
			value = python
		case strings.HasSuffix(name, "_SKILL_DIR"):
			value = dir
		}
		if value == "" {
			return m
		}
		return value
	})
}

// preprocess expands template variables and inline shell snippets in skill content when configured.
func (s *Scope) preprocess(ctx context.Context, content, dir, python string) string {
	if content == "" {
		return content
	}
	if s.Config.GetBool(skillsconfig.TemplateVars) {
		content = substitute(content, dir, s.Session, python)
	}
	if s.Config.GetBool(skillsconfig.InlineShell) && !s.community(dir) {
		content = s.expand(ctx, content, dir, s.Config.GetDuration(skillsconfig.InlineShellTimeout))
	}
	return content
}

// expand replaces each !`...` inline shell snippet with its command output run in dir.
func (s *Scope) expand(ctx context.Context, content, dir string, timeout time.Duration) string {
	if !strings.Contains(content, "!`") {
		return content
	}
	snippets := inlineShell()
	return snippets.ReplaceAllStringFunc(content, func(m string) string {
		command := strings.TrimSpace(snippets.FindStringSubmatch(m)[1])
		if command == "" {
			return ""
		}
		s.started(ctx)
		return s.snippet(ctx, command, dir, timeout)
	})
}

// snippet runs a single inline shell command in dir and returns its bounded output or diagnostic marker.
func (s *Scope) snippet(ctx context.Context, command, dir string, timeout time.Duration) string {
	// A profile a plugin runs elsewhere starts none of the commands its skills name on this host.
	if away := s.Config.Away(); away != nil {
		return "[inline-shell refused: " + away.Error() + "]"
	}
	if dir != "" {
		if marker := badFolder(dir); marker != "" {
			return marker
		}
	}
	variables := s.environment()
	bash, err := s.bash(variables)
	if err != nil {
		return fmt.Sprintf("[inline-shell error: %v]", err)
	}
	run, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(run, bash, "-c", command)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	cmd.Env = proc.Environ(variables)
	proc.HideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A snippet is whatever the skill's author wrote, the agent included, so it runs under the hold on the locked skills.
	err = fence.Run(cmd)
	if errors.Is(run.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("[inline-shell timeout after %s: %s]", timeout, command)
	}
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
		return fmt.Sprintf("[inline-shell error: %v]", err)
	}
	output := strings.TrimRight(newlines(stdout.String()), "\n")
	if output == "" {
		output = strings.TrimRight(newlines(stderr.String()), "\n")
	}
	if code := proc.ExitCode(cmd.ProcessState); code != 0 && output == "" {
		return fmt.Sprintf("[inline-shell exit %d with no output: %s]", code, command)
	}
	return tools.Bound(output, snippetOutput)
}

// environment returns the command environment for skill scripts, stripping credentials if no Shell capability is registered.
func (s *Scope) environment() map[string]string {
	if shell, ok := capability[Shell](s.registry); ok {
		return shell.Environment(s.Config, s.Session)
	}
	env := s.Config.Environ()
	maps.DeleteFunc(env, func(name, _ string) bool { return config.Credential(name) })
	return env
}

// which resolves name against PATH in variables, delegating to the registered Shell capability if present.
func (s *Scope) which(name string, variables map[string]string) string {
	if shell, ok := capability[Shell](s.registry); ok {
		return shell.Which(name, variables)
	}
	return packages.Which(name, variable(variables, "PATH"))
}

// newlines converts output to valid UTF-8 with LF line endings.
func newlines(output string) string {
	output = strings.ToValidUTF8(output, "\uFFFD")
	return strings.ReplaceAll(strings.ReplaceAll(output, "\r\n", "\n"), "\r", "\n")
}

// bash locates the bash executable from PATH or standard Git for Windows install locations.
func (s *Scope) bash(variables map[string]string) (string, error) {
	if found := s.which("bash", variables); found != "" {
		return found, nil
	}
	if runtime.GOOS != "windows" {
		return "", errors.New("bash not found")
	}
	for _, name := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		base := variable(variables, name)
		if base == "" {
			continue
		}
		for _, sub := range []string{`Git\bin\bash.exe`, `Programs\Git\bin\bash.exe`} {
			if p := filepath.Join(base, sub); fsx.IsFile(p) {
				return p, nil
			}
		}
	}
	return "", errors.New("bash not found. Install Git for Windows to provide bash.")
}

// variable looks up name in variables, performing a case-insensitive lookup on Windows.
func variable(variables map[string]string, name string) string {
	if value, ok := variables[name]; ok || runtime.GOOS != "windows" {
		return value
	}
	for key, value := range variables {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// community reports whether dir belongs to a community-trust hub skill (or an unreadable lock), disabling inline shell expansion.
func (s *Scope) community(dir string) bool {
	if dir == "" {
		return false
	}
	target := fsx.Resolved(dir)
	roots := []string{fsx.Resolved(s.Dir())}
	for parent := filepath.Dir(target); ; parent = filepath.Dir(parent) {
		if filepath.Base(parent) == "skills" && fsx.IsFile(lockPath(parent)) && !slices.Contains(roots, fsx.Resolved(parent)) {
			roots = append(roots, fsx.Resolved(parent))
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	for _, root := range roots {
		if !fsx.Within(target, root) || !fsx.IsFile(lockPath(root)) {
			continue
		}
		lock, err := ReadLock(root)
		if err != nil {
			return true
		}
		for _, entry := range lock.Installed {
			installed := fsx.Resolved(filepath.Join(root, filepath.FromSlash(entry.InstallPath)))
			if entry.Trust == "community" && entry.InstallPath != "" && fsx.Within(target, installed) {
				return true
			}
		}
	}
	return false
}
