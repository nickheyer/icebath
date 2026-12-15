package packages

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fence"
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

// straggle bounds two waits once a command is over or was told to end: for the command to exit, and for output that a process outside
// the command's tree still holds open.
const straggle = 5 * time.Second

// captured runs cmd inside tree and captures stdout and stderr into the given buffers.
// Dedicated OS pipes decouple tree.Wait from leaked child descriptors. After the tree exits,
// any escaped child still holding the pipes open gets up to straggle before the read ends close.
func captured(cmd *exec.Cmd, tree *proc.Tree, stdout, stderr *bytes.Buffer) error {
	outR, outW, err := os.Pipe()
	if err != nil {
		return err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	err = tree.Start(cmd)
	// Close parent write ends so readers see EOF once the child tree exits.
	outW.Close()
	errW.Close()
	if err != nil {
		outR.Close()
		errR.Close()
		return err
	}
	read := make(chan struct{}, 2)
	go func() {
		io.Copy(stdout, outR)
		read <- struct{}{}
	}()
	go func() {
		io.Copy(stderr, errR)
		read <- struct{}{}
	}()
	err = tree.Wait()
	limit := time.NewTimer(straggle)
	defer limit.Stop()
	for left := 2; left > 0; {
		select {
		case <-read:
			left--
		case <-limit.C:
			outR.Close()
			errR.Close()
			for ; left > 0; left-- {
				<-read
			}
		}
	}
	outR.Close()
	errR.Close()
	return err
}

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
	cmd.WaitDelay = straggle
	proc.HideWindow(cmd)
	// A package's install scripts are whatever the package brings, so the manager runs under the hold the operating system keeps on the
	// locked skills. One that runs through sudo stays outside where that hold stops a command from gaining root, since the hold could
	// not bind a program that is root.
	tree := &proc.Tree{Begin: fence.Start}
	if base := strings.TrimSuffix(filepath.Base(c.argv[0]), ".exe"); base == "sudo" && !fence.Elevates() {
		tree.Begin = nil
	}
	// The manager and everything it starts end together: at once when the time runs out or the caller gives up, and, for what the
	// manager left running, when the manager itself is over.
	cmd.Cancel = tree.Kill
	defer tree.Close()
	var stdout, stderr bytes.Buffer
	err := captured(cmd, tree, &stdout, &stderr)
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
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		for _, candidate := range names {
			full := filepath.Join(dir, candidate)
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
