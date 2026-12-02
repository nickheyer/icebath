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
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

var (
	templateVariable = regexp.MustCompile(`\$\{(ICEBATH_PYTHON|(?:ICEBATH|HERMES)_(?:SKILL_DIR|SESSION_ID))\}`)
	inlineShell      = regexp.MustCompile("!`([^`\n]+)`")
)

// Most characters of one snippet's output put in place
const snippetOutput = 4000

// Longest a shell snippet runs while the setting gives no length
const snippetTimeout = 10 * time.Second

// The skill's folder, the session id and the interpreter of the skill's Python set in place of their variables, a variable with no value
// left as it is
func substitute(content, dir, session, python string) string {
	return templateVariable.ReplaceAllStringFunc(content, func(m string) string {
		name := templateVariable.FindStringSubmatch(m)[1]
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

// Applies the profile's skill variables and shell snippets settings to a skill's content as it loads, python the interpreter of the
// Python set its scripts run on, empty when none is ready
func (s *Scope) preprocess(ctx context.Context, content, dir, python string) string {
	if content == "" {
		return content
	}
	if s.Config.GetBool(skillsconfig.TemplateVars) {
		content = substitute(content, dir, s.Session, python)
	}
	if s.Config.GetBool(skillsconfig.InlineShell) && !s.community(dir) {
		timeout := s.Config.GetDuration(skillsconfig.InlineShellTimeout)
		if timeout <= 0 {
			timeout = snippetTimeout
		}
		content = s.expand(ctx, content, dir, timeout)
	}
	return content
}

// Every shell snippet replaced by its output, run in the skill's folder
func (s *Scope) expand(ctx context.Context, content, dir string, timeout time.Duration) string {
	if !strings.Contains(content, "!`") {
		return content
	}
	return inlineShell.ReplaceAllStringFunc(content, func(m string) string {
		command := strings.TrimSpace(inlineShell.FindStringSubmatch(m)[1])
		if command == "" {
			return ""
		}
		return s.snippet(ctx, command, dir, timeout)
	})
}

// Output of one snippet: its trimmed output, its errors when it printed nothing else, or a marker saying why there is none
func (s *Scope) snippet(ctx context.Context, command, dir string, timeout time.Duration) string {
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
	err = cmd.Run()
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

// Variables a command run for a skill on this machine gets, as what runs the commands of skills gives them for the profile and the session
// of the scope; the profile's environment without the variables that hold credentials where nothing runs them
func (s *Scope) environment() map[string]string {
	if shell, ok := capability[Shell](s.registry); ok {
		return shell.Environment(s.Config, s.Session)
	}
	env := s.Config.Environ()
	maps.DeleteFunc(env, func(name, _ string) bool { return config.Credential(name) })
	return env
}

// Program the name resolves to on the search path of the variables, empty when it is on none
func (s *Scope) which(name string, variables map[string]string) string {
	if shell, ok := capability[Shell](s.registry); ok {
		return shell.Which(name, variables)
	}
	return packages.Which(name, variable(variables, "PATH"))
}

// Output as text with every line ending a newline
func newlines(output string) string {
	output = strings.ToValidUTF8(output, "\uFFFD")
	return strings.ReplaceAll(strings.ReplaceAll(output, "\r\n", "\n"), "\r", "\n")
}

// bash on the search path of the variables a snippet runs with, on Windows that of Git for Windows where the path has none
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
	return "", errors.New("bash was not found. Install Git for Windows, which brings it.")
}

// Value of the variable among the variables, its name in any case on Windows, whose variables ignore it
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

// Whether a skill folder was installed from the hub at community trust, which is never trusted to run snippets; true when the lock of
// its skills folder can't be read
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
