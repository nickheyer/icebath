package terminal

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sshconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Windows OpenSSH does not support Unix socket ControlMaster, so multiplexing is disabled.
var multiplex = runtime.GOOS != "windows"

// environment executes remote commands over a shared SSH ControlMaster connection.
type environment struct {
	*terminal.Shell
	runner *runner
}

// ExecPrefix returns the base ssh arguments for running a remote command.
func (e *environment) ExecPrefix(string, bool) ([]string, error) { return e.runner.command(nil), nil }

// ExecEnv returns a copy of the profile environment used by ExecPrefix.
func (e *environment) ExecEnv() map[string]string { return maps.Clone(e.runner.env) }

// ShellJoined reports that OpenSSH concatenates argv arguments for the remote shell.
func (e *environment) ShellJoined() bool { return true }

// SyncFiles immediately syncs modified host files to the remote .icebath directory.
func (e *environment) SyncFiles() {
	if e.runner.sync != nil {
		e.runner.sync.Sync(true)
	}
}

type runner struct {
	terminal.HostProcs
	spec   *terminal.Spec
	skills *skills.Registry
	shell  *terminal.Shell
	target
	// SSH client binary and profile environment.
	client
	// Base ControlMaster socket path without SendEnv overrides.
	socket string
	// Detected remote home directory and active file syncer.
	home string
	sync *terminal.FileSync
	// Remote kills still in flight, awaited before the connection closes.
	kills terminal.RemoteKills
}

// ProcessesOutlive reports that background processes on the remote host outlive Cleanup and stay reachable when the connection reopens,
// so their pollers keep collecting the real result.
func (e *environment) ProcessesOutlive() bool { return true }

// create connects to the SSH host, prepares the remote .icebath directory, syncs profile files, and initializes the shell.
func create(ctx context.Context, spec *terminal.Spec, skillset *skills.Registry) (terminal.Environment, error) {
	cfg := spec.Config
	t, err := targetOf(cfg)
	if err != nil {
		return nil, err
	}
	if t.host == "" || t.user == "" {
		return nil, errors.New("SSH host and user are not configured. Set them in the SSH settings of /sandbox, or choose another terminal there.")
	}
	c, err := clientOf(spec.Terminal.ChildEnv(cfg, nil))
	if err != nil {
		return nil, err
	}
	dir, err := socketDir()
	if err != nil {
		return nil, err
	}
	// Key the ControlMaster socket by credentials and agent so distinct identities do not share a connection.
	key := fmt.Sprintf("%s:%d:%s:%s", t.login(), t.port, t.key, c.env["SSH_AUTH_SOCK"])
	if spec.Probe {
		key += ":probe:" + rand.Text()
	}
	sum := sha256.Sum256([]byte(key))
	r := &runner{spec: spec, skills: skillset, target: t, client: c, socket: filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+".sock")}
	if err := r.connect(ctx); err != nil {
		return nil, err
	}
	r.shell = terminal.NewShell(spec, r, terminal.ShellOptions{
		Backend: "ssh",
		Cwd:     cmp.Or(spec.Cwd, "~"),
		Timeout: spec.Timeout,
		Persist: cfg.GetBool(sshconfig.Persistent),
		// The host's files, the profile's copy of its icebath folder among them, outlive every session.
		Persistent: true,
		SudoProbe:  true,
		Forwarded:  r.forwarded,
	})
	env := &environment{Shell: r.shell, runner: r}
	if spec.Probe {
		return env, nil
	}
	home, detected := r.detectHome(ctx)
	r.home = home
	if detected {
		r.shell.StampHome(home)
	}
	base := r.base()
	r.capture(ctx, terminal.MkdirCommand([]string{base, base + "/skills", base + "/credentials", base + "/cache"}), 10*time.Second)
	r.sync = terminal.NewFileSync(cfg, func() []terminal.SyncFile {
		needs, _ := spec.Skills(skillset)
		return terminal.SyncFiles(cfg, base, needs)
	}, terminal.Transport{Delete: r.remove, BulkUpload: r.upload, BulkDownload: r.download})
	r.sync.Sync(true)
	r.shell.Init(ctx)
	return env, nil
}

// base returns the remote folder holding the profile's files.
func (r *runner) base() string { return r.home + strings.TrimPrefix(remoteHome(r.spec.Config), "~") }

// Root directory on the SSH host storing synced profile folders separately from any local ~/.icebath install on that host.
const remoteRoot = "~/.icebath-remote"

// remoteHome returns the isolated remote directory for cfg's profile (terminal.ProfileFolder) so profiles, client machines,
// and any icebath installation on the SSH host do not share or overwrite each other's synced files.
func remoteHome(cfg *config.Config) string {
	return terminal.ProfileFolder(remoteRoot, cfg)
}

// socketFor returns the ControlMaster socket path for the given SendEnv variable names.
func (r *runner) socketFor(names []string) string {
	if len(names) == 0 {
		return r.socket
	}
	sum := sha256.Sum256([]byte(strings.Join(names, " ")))
	stem := strings.TrimSuffix(filepath.Base(r.socket), ".sock")
	return filepath.Join(filepath.Dir(r.socket), stem[:8]+hex.EncodeToString(sum[:])[:8]+".sock")
}

// sockets returns the base ControlMaster socket and any SendEnv sibling sockets.
func (r *runner) sockets() []string {
	out := []string{r.socket}
	stem := strings.TrimSuffix(filepath.Base(r.socket), ".sock")
	siblings, _ := filepath.Glob(filepath.Join(filepath.Dir(r.socket), stem[:8]+"*.sock"))
	slices.Sort(siblings)
	for _, sibling := range siblings {
		if sibling != r.socket {
			out = append(out, sibling)
		}
	}
	return out
}

// command builds the ssh argv with multiplexing, batch mode, SendEnv options, and target.
func (r *runner) command(sendEnv []string) []string {
	names := slices.Sorted(slices.Values(sendEnv))
	argv := []string{r.ssh}
	if multiplex {
		argv = append(argv, "-o", "ControlPath="+r.socketFor(names), "-o", "ControlMaster=auto", "-o", "ControlPersist=300")
	}
	argv = append(argv, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10")
	// Force IPv4 when icebath is configured to prefer IPv4.
	if httpx.IPv4() {
		argv = append(argv, "-o", "AddressFamily=inet")
	}
	for _, name := range names {
		argv = append(argv, "-o", "SendEnv="+name)
	}
	if r.port != 22 {
		argv = append(argv, "-p", strconv.Itoa(r.port))
	}
	if r.key != "" {
		argv = append(argv, "-i", r.key)
	}
	return append(argv, r.login())
}

// capture executes a remote shell command over the shared connection and returns its output.
func (r *runner) capture(ctx context.Context, remote string, timeout time.Duration) (*terminal.Captured, error) {
	return terminal.Capture(ctx, append(r.command(nil), remote), timeout, proc.Environ(r.env))
}

// syncError wraps a file sync failure as a ConnectionError with troubleshooting guidance.
func syncError(reason, subject, what string) error {
	return terminal.NewConnectionError(reason, fmt.Sprintf("%s failed. Verify %s is healthy, then retry.", subject, cmp.Or(what, "the SSH connection")))
}

// checked runs a remote command and returns a syncError if it fails or exits non-zero.
func (r *runner) checked(remote string, timeout time.Duration, reason, subject string) error {
	result, err := r.capture(context.Background(), remote, timeout)
	if err != nil {
		return syncError(reason+": "+err.Error(), subject, "")
	}
	if result.Code != 0 {
		return syncError(reason+": "+strings.TrimSpace(result.Stderr), subject, "")
	}
	return nil
}

// connect verifies SSH connectivity and returns an actionable ConnectionError on failure.
func (r *runner) connect(ctx context.Context) error {
	hint := fmt.Sprintf("Check that %s is up, sshd is running on port %s, and %s can sign in with the configured key, then retry. The "+
		"connection is re-established automatically.", r.shownHost, r.shownPort, r.shownUser)
	result, err := r.capture(ctx, "echo 'SSH connection established'", 15*time.Second)
	if errors.Is(err, terminal.ErrTimedOut) {
		return terminal.NewConnectionError(fmt.Sprintf("SSH connection to %s timed out", r.shown()),
			fmt.Sprintf("Check that %s is up and reachable on port %s and that sshd is running, then retry.", r.shownHost, r.shownPort))
	}
	if err != nil {
		return terminal.NewConnectionError("SSH connection failed: "+err.Error(), hint)
	}
	if result.Code != 0 {
		return terminal.NewConnectionError("SSH connection failed: "+cmp.Or(strings.TrimSpace(result.Stderr), strings.TrimSpace(result.Stdout)), hint)
	}
	return nil
}

// detectHome queries remote $HOME, falling back to the standard user home path if detection fails.
func (r *runner) detectHome(ctx context.Context) (string, bool) {
	if result, err := r.capture(ctx, "echo $HOME", 10*time.Second); err == nil && result.Code == 0 && strings.TrimSpace(result.Stdout) != "" {
		home := strings.TrimSpace(result.Stdout)
		log.Debug().Str("home", home).Msg("SSH: remote home")
		return home, true
	}
	if r.user == "root" {
		return "/root", false
	}
	return "/home/" + r.user, false
}

// forward returns environment variables to pass via SendEnv and variable names to unset.
func (r *runner) forward() (map[string]string, []string) {
	_, extra := r.spec.Skills(r.skills)
	return r.spec.Terminal.Forward(r.spec.Config, extra)
}

// forwarded returns forwarded and unset variable names to exclude from the shell snapshot.
func (r *runner) forwarded() []string {
	values, unset := r.forward()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// Prepare syncs modified host files before running a command.
func (r *runner) Prepare(context.Context) error {
	if r.sync != nil {
		r.sync.Sync(false)
	}
	return nil
}

// Run executes bash on the remote host with SendEnv forwarding and returns the tracked process.
func (r *runner) Run(_ context.Context, script string, login bool, _ time.Duration, stdin *string) (terminal.Proc, error) {
	values, unset := r.forward()
	shell := []string{"bash", "-c"}
	if login {
		shell = []string{"bash", "-l", "-c"}
	}
	pidfile := terminal.ExecPidfile(r.shell.TempDir())
	argv := append(append(r.command(slices.Collect(maps.Keys(values))), shell...),
		strs.Quote(terminal.RecordExecGroup(terminal.Unset(script, unset), pidfile)))
	cmd := exec.Command(argv[0], argv[1:]...)
	env := maps.Clone(r.env)
	maps.Copy(env, values)
	cmd.Env = proc.Environ(env)
	terminal.NewSession(cmd)
	p, err := terminal.Carry(cmd, stdin)
	if err != nil {
		return nil, err
	}
	p.Recorded(pidfile)
	p.Own(r.spec.Terminal.Supervisor)
	return p, nil
}

// Kill stops the remote command's process group over a separate ssh (the ControlMaster when one is up), then the local client: killing
// only the client closes the channel, and sshd does not signal a session without a pty, so the command would keep running on the host.
// It never waits for the round trip.
func (r *runner) Kill(p terminal.Proc) {
	r.killRemote(p)
	r.HostProcs.Kill(p)
}

// ForceKill stops the remote command and kills the client without grace, since icebath exits next.
func (r *runner) ForceKill(p terminal.Proc) {
	r.killRemote(p)
	r.HostProcs.ForceKill(p)
}

// killRemote launches the kill of a command's recorded process group on the remote host.
func (r *runner) killRemote(p terminal.Proc) {
	host, ok := p.(*terminal.HostProc)
	if !ok || host.Pidfile() == "" {
		return
	}
	argv := append(r.command(nil), strs.Quote("bash", "-c", terminal.ExecGroupKill(host.Pidfile())))
	r.kills.Add(terminal.LaunchRemoteKill(argv, proc.Environ(r.env), terminal.RemoteKillTimeout, "ssh-remote-kill"))
}

// Cleanup syncs remote file changes back to the host and closes all ControlMaster sockets. Kills still in flight may ride the
// ControlMaster the sockets close, so they get to land first, bounded once for all of them.
func (r *runner) Cleanup(bool) error {
	if r.sync != nil {
		log.Info().Msg("SSH: syncing files from sandbox...")
		r.sync.SyncBack()
	}
	r.kills.Wait(terminal.RemoteKillTimeout)
	for _, socket := range r.sockets() {
		if !fsx.Exists(socket) {
			continue
		}
		terminal.Capture(context.Background(), []string{r.ssh, "-o", "ControlPath=" + socket, "-O", "exit", r.login()}, 5*time.Second,
			proc.Environ(r.env))
		os.Remove(socket)
	}
	return nil
}
