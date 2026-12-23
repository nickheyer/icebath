package terminal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sandboxResults is the private folder under a sandbox's temporary folder that oversized tool results are written into.
const sandboxResults = "icebath-results"

// Longest a readability probe inside a sandbox may take.
const sandboxProbe = 15 * time.Second

// Longest writing one result into a sandbox may take.
const sandboxStore = 45 * time.Second

// sandbox reaches the environment one session's tools run in, for tool results that must be readable inside it.
type sandbox struct {
	t       *Terminal
	cfg     *config.Config
	session string
	cwd     string
	// Key of the hosted sandbox the profile's agent owns, or empty outside a hosted profile.
	hosted string
}

// Sandbox returns the tools.Sandbox of the environment session's tools run in, or nil when that environment shares this computer's
// files. A hosted profile always gets one. Otherwise the configured backend decides: a remote or container backend never shares this
// computer's files, and any other backend shares them unless the session's live environment reports that it does not.
func (t *Terminal) Sandbox(cfg *config.Config, session, cwd string) tools.Sandbox {
	if scope, ok := Hosted(cfg); ok {
		return &sandbox{t: t, cfg: cfg, session: session, cwd: cwd, hosted: scope.Key()}
	}
	backend, err := t.Configured(cfg)
	if err != nil {
		return nil
	}
	if !backend.Remote && !backend.Container {
		key, _ := t.key(cfg, backend, session, cwd)
		t.mu.Lock()
		k := t.kept[key]
		t.mu.Unlock()
		if k == nil || k.env.HostFiles() {
			return nil
		}
	}
	return &sandbox{t: t, cfg: cfg, session: session, cwd: cwd}
}

// Hosted returns the key of the hosted sandbox the profile's agent owns, or "" outside a hosted profile.
func (s *sandbox) Hosted() string { return s.hosted }

// Readable reports whether path can be read inside the sandbox, after synced copies of host files are pushed into it.
func (s *sandbox) Readable(ctx context.Context, p string) bool {
	if p == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, sandboxProbe)
	defer cancel()
	lease, err := s.t.Acquire(ctx, s.cfg, s.session, s.cwd)
	if err != nil {
		return false
	}
	defer lease.Release()
	s.t.push(s.cfg)
	result, err := lease.Env.Execute(ctx, "builtin test -r "+strs.Quote(p), Exec{Cwd: "/", Timeout: sandboxProbe, Raw: true})
	return err == nil && result.Code == 0
}

// Store writes content to name inside the sandbox's private results folder and returns the path the sandbox reads it at. The content
// travels on the command's stdin, never in its arguments, whose size the system caps. A size measured after the write that differs
// from the content removes the file and fails; a size that cannot be measured (no wc, unreadable output) is accepted.
func (s *sandbox) Store(ctx context.Context, name, content string) (string, error) {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	if name == "" || name == "." || name == ".." || name == "/" {
		return "", errors.New("A tool result needs a file name to be written into the sandbox.")
	}
	ctx, cancel := context.WithTimeout(ctx, sandboxStore)
	defer cancel()
	lease, err := s.t.Acquire(ctx, s.cfg, s.session, s.cwd)
	if err != nil {
		return "", err
	}
	defer lease.Release()
	dir := strings.TrimRight(lease.Env.TempDir(), "/") + "/" + sandboxResults
	target := dir + "/" + name
	quoted := strs.Quote(target)
	script := `umask 077 && \command mkdir -p -- ` + strs.Quote(dir) + ` && \command cat > ` + quoted +
		` && { \command wc -c < ` + quoted + ` 2>/dev/null || :; }`
	result, err := lease.Env.Execute(ctx, script, Exec{Cwd: "/", Timeout: sandboxStore, Stdin: &content, Raw: true})
	if err != nil {
		return "", err
	}
	if result.Code != 0 {
		return "", fmt.Errorf("Writing %s in the sandbox failed with exit code %d.", target, result.Code)
	}
	if size, ok := measured(result.Output); ok && size != len(content) {
		if _, err := lease.Env.Execute(ctx, `\command rm -f -- `+quoted, Exec{Cwd: "/", Timeout: sandboxProbe, Raw: true}); err != nil {
			return "", fmt.Errorf("The sandbox holds %d of the %d bytes written to %s, and removing it failed: %w", size, len(content), target, err)
		}
		return "", fmt.Errorf("The sandbox holds %d of the %d bytes written to %s, so the file was removed.", size, len(content), target)
	}
	return target, nil
}

// Fetch copies the regular file at named, which has to lie directly in the sandbox's private results folder where Store writes, to local
// on this computer, at most max bytes. A path anywhere else, a path the sandbox resolves through a link and a withheld file are refused,
// and a file that is not there answers an error that matches fs.ErrNotExist. The copy is read as the sandbox's own user, so it never
// holds what a command in the sandbox could not print.
func (s *sandbox) Fetch(ctx context.Context, named, local string, max int) error {
	ctx, cancel := context.WithTimeout(ctx, sandboxStore)
	defer cancel()
	lease, err := s.t.Acquire(ctx, s.cfg, s.session, s.cwd)
	if err != nil {
		return err
	}
	defer lease.Release()
	dir := strings.TrimRight(lease.Env.TempDir(), "/") + "/" + sandboxResults
	at := path.Clean(strings.ReplaceAll(named, `\`, "/"))
	if !strings.HasPrefix(at, "/") || path.Dir(at) != dir {
		return errors.New("Only a file in the sandbox's results folder can be read, and " + named + " is not one.")
	}
	probe, err := lease.Env.Execute(ctx, "[ -e "+strs.Quote(at)+" ]", Exec{Cwd: "/", Timeout: sandboxProbe, Raw: true})
	if err != nil {
		return err
	}
	if probe.Code != 0 {
		return fmt.Errorf("%s is not in the sandbox: %w", named, fs.ErrNotExist)
	}
	real, kept := lease.Resolved(ctx, s.cfg.Secrets(), at)
	switch {
	case kept:
		return errors.New(named + " is a file icebath withholds from tool output, so it was not read.")
	case real == "":
		return fmt.Errorf("%s is not in the sandbox: %w", named, fs.ErrNotExist)
	}
	if folder := strings.TrimRight(lease.Env.FetchRealpath(ctx, dir), "/"); folder == "" || real != folder+"/"+path.Base(at) {
		return errors.New(named + " leads out of the sandbox's results folder through a link, so it was not read.")
	}
	return lease.Env.FetchFile(ctx, real, local, max)
}

// measured returns the byte count wc printed on the last line of output that holds only a number.
func measured(output string) (int, bool) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		size, err := strconv.Atoi(line)
		return size, err == nil && size >= 0
	}
	return 0, false
}
