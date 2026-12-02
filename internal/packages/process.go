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

// A child the package manager runs
type command struct {
	argv []string
	dir  string
	// Its whole environment, such as the profile's that the program works for, the variables of this machine alone when nil
	env     map[string]string
	timeout time.Duration
	// What goes on its stdin, such as the password sudo reads there; no input when empty
	stdin string
}

type result struct {
	code   int
	stdout string
	stderr string
}

// A child stopped at its deadline
var errTimedOut = errors.New("The program did not finish in time.")

// Runs a child to its end with the input it is given, none for most, killing it at its deadline or when the context ends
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

// Executable a name resolves to on a search path, Windows trying its program extensions; empty when none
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
	// A name with a folder in it is the program itself, Windows trying its extensions as it does on the search path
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

// Path of the program of the name on the search path of the environment a child is given, PATH as Windows spells it there too, the one
// the child finds; the name itself, for this process to find, when that search path has none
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
