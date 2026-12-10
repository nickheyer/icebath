package packages

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// command configures a child process execution.
type command struct {
	argv []string
	dir  string
	// Complete environment; defaults to the machine environment when nil.
	env     map[string]string
	timeout time.Duration
	// Optional stdin content; empty means no stdin.
	stdin string
}

type result struct {
	code   int
	stdout string
	stderr string
}

// errTimedOut indicates a child process exceeded its timeout.
var errTimedOut = errors.New("Process timed out.")

// run executes command c until completion, timeout, or context cancellation.
func run(ctx context.Context, c command) (result, error) {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...)
	cmd.Dir = c.dir
	env := c.env
	if env == nil {
		env = proc.Machine()
	}
	cmd.Env = proc.Environ(env)
	if c.stdin != "" {
		cmd.Stdin = strings.NewReader(c.stdin)
	}
	cmd.WaitDelay = 5 * time.Second
	proc.HideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return result{}, errTimedOut
	}
	if ctx.Err() != nil {
		return result{}, ctx.Err()
	}
	out := result{stdout: strings.ToValidUTF8(stdout.String(), "�"), stderr: strings.ToValidUTF8(stderr.String(), "�")}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		out.code = exit.ExitCode()
		return out, nil
	}
	return out, err
}

// Which resolves name against path (trying PATHEXT extensions on Windows), returning "" if not found.
func Which(name, path string) string {
	names := []string{name}
	if runtime.GOOS == "windows" {
		names = nil
		exts := strings.Split(cmp.Or(os.Getenv("PATHEXT"), ".COM;.EXE;.BAT;.CMD"), ";")
		for _, ext := range exts {
			if ext != "" && strings.HasSuffix(strings.ToUpper(name), strings.ToUpper(ext)) {
				names = []string{name}
				break
			}
		}
		for _, ext := range exts {
			if ext != "" {
				names = append(names, name+ext)
			}
		}
	}
	// Treat names containing path separators as direct paths.
	if strings.ContainsAny(name, `/\`) {
		for _, candidate := range names {
			if fsx.Executable(candidate) {
				return candidate
			}
		}
		return ""
	}
	for _, dir := range strings.Split(path, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		for _, candidate := range names {
			full := dir + string(os.PathSeparator) + candidate
			if fsx.Executable(full) {
				return full
			}
		}
	}
	return ""
}

// Lookup resolves name on env's PATH, falling back to name if not found.
func Lookup(name string, env map[string]string) string {
	for key, value := range env {
		if key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH") {
			if found := Which(name, value); found != "" {
				return found
			}
		}
	}
	return name
}
