package terminals

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Transfer chunk size for extension file operations and max inline transfer size for shell-based file sync.
const (
	piece      = 8 << 20
	mostCopied = 256 << 20
)

// Timeouts for environment creation, command startup, file chunks, and cleanup.
const (
	makeLimit    = 10 * time.Minute
	startLimit   = time.Minute
	pieceLimit   = 2 * time.Minute
	cleanupLimit = 5 * time.Minute
)

// environment wraps terminal.Shell for an extension-managed terminal backend.
type environment struct {
	*terminal.Shell
	runner *runner
}

// runner executes commands and manages lifecycle state for an extension terminal environment.
type runner struct {
	places *places
	site   site
	cfg    *config.Config
	// spec and asked are nil during backend readiness checks.
	spec  *protocolv1.TerminalBackend
	asked *terminal.Spec
	// Remote profile directory inside the environment (terminal.Backend.ProfileHome), or empty when sharing local host files.
	home  string
	shell *terminal.Shell
	// ctx and cancel terminate active command output readers on cleanup.
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// made is the active extension environment metadata (nil after cleanup), and files syncs profile files.
	made  *protocolv1.TerminalCreated
	files *terminal.FileSync
	// remaking prevents recursive recreation attempts when recreation itself loses the environment.
	remaking bool
	// argv caches environment variables returned by the extension for local execution prefixes.
	argv map[string]string
}

// cleaned is returned when starting a command in a cleaned-up environment.
var cleaned = errors.New("Extension terminal environment was removed. Run the command again.")

// create initializes an extension terminal environment, captures its shell snapshot, and starts file synchronization with home, the
// profile's folder inside the environment (terminal.Backend.ProfileHome).
func (p *places) create(ctx context.Context, at site, name string, spec *protocolv1.TerminalBackend, asked *terminal.Spec,
	home string) (terminal.Environment, error) {
	cfg := asked.Config
	if err := p.check(cfg, at, cmp.Or(spec.GetTitle(), name), variables(spec.GetNeeds())); err != nil {
		return nil, err
	}
	r := &runner{places: p, site: at, cfg: cfg, spec: spec, asked: asked, home: strings.TrimSpace(home)}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	if err := r.make(ctx); err != nil {
		r.cancel()
		return nil, err
	}
	made := r.current()
	mount := ""
	if asked.HostCwd != "" {
		mount = strings.TrimSpace(spec.GetMount())
	}
	// A machine that keeps a folder for each profile outlives its environments, so its files, the profile's copy of its icebath folder
	// among them, outlive every session.
	r.shell = terminal.NewShell(asked, r, terminal.ShellOptions{Backend: name, Cwd: cmp.Or(asked.Cwd, made.GetCwd(), "~"),
		Timeout: asked.Timeout, Persist: true, Heredoc: spec.GetHeredoc(), SudoProbe: spec.GetSudo(),
		Persistent: made.GetPersistent() || (spec.GetPerProfile() && r.home != ""), SessionScoped: made.GetSessionScoped(),
		HostFiles: made.GetHostFiles(), HostCwd: asked.HostCwd, Mount: mount, Forwarded: r.forwarded})
	r.shell.StampHome(made.GetHome())
	if !asked.Probe {
		r.syncing()
		r.shell.Init(ctx)
	}
	p.counted(cfg.Profile(), 1)
	return &environment{Shell: r.shell, runner: r}, nil
}

// make asks the extension to create the key's environment, which the extension can reuse when it already has an environment for the key
func (r *runner) make(ctx context.Context) error {
	resources, err := terminal.SandboxResources(r.cfg)
	if err != nil {
		return err
	}
	asked := &protocolv1.TerminalCreate{Key: r.asked.Key, Session: r.asked.Session, Cwd: r.asked.Cwd, HostCwd: r.asked.HostCwd,
		Folder: r.asked.Folder, Timeout: durationpb.New(r.asked.Timeout), Probe: r.asked.Probe, Cpu: resources.CPU,
		Memory: int32(resources.Memory), Disk: int32(resources.Disk), Persistent: resources.Persistent}
	// Any per-run image override reaches the extension exclusively through run settings.
	if image := strings.TrimSpace(r.spec.GetImage()); config.Named(image) {
		asked.Image = strings.TrimSpace(r.cfg.GetString(extensionsconfig.Of(r.site.extension, image)))
	}
	var made protocolv1.TerminalCreated
	if err := r.places.call(ctx, r.cfg, r.site, asked, &made, makeLimit); err != nil {
		return terminal.NewConnectionError(fmt.Sprintf("Extension %s failed to create command environment: %s", r.site.from,
			strs.Full(err.Error())), "")
	}
	if made.GetEnvironment() == "" {
		return terminal.NewConnectionError("Extension "+r.site.from+" did not create a command environment.", "")
	}
	r.mu.Lock()
	r.made = &made
	r.mu.Unlock()
	return nil
}

// current returns the active environment metadata, or nil if cleaned up.
func (r *runner) current() *protocolv1.TerminalCreated {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.made
}

// syncer returns the file synchronizer, or nil if unconfigured.
func (r *runner) syncer() *terminal.FileSync {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.files
}

// again recreates an environment lost by the extension and re-initializes shell state and synced files.
func (r *runner) again(ctx context.Context) error {
	r.mu.Lock()
	if r.remaking {
		r.mu.Unlock()
		return errors.New("Extension " + r.site.from + " lost the environment it just recreated.")
	}
	r.remaking = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.remaking = false
		r.mu.Unlock()
	}()
	log.Warn().Str("extension", r.site.extension).Str("key", r.asked.Key).
		Msg("Extension lost terminal environment, recreating it")
	if err := r.make(ctx); err != nil {
		return err
	}
	r.shell.MarkRecreated()
	r.shell.StampHome(r.current().GetHome())
	r.shell.Init(ctx)
	if files := r.syncer(); files != nil {
		files.Sync(true)
	}
	return nil
}

// forward returns environment variables to pass to each command and names to unset.
func (r *runner) forward() (map[string]string, []string) {
	_, extra := r.asked.Skills(r.places.skills)
	return r.asked.Terminal.Forward(r.cfg, extra)
}

// forwarded returns variable names excluded from the shell snapshot.
func (r *runner) forwarded() []string {
	values, unset := r.forward()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// Run starts bash in the environment with forwarded variables applied, recreating the environment if the extension lost it.
func (r *runner) Run(ctx context.Context, script string, login bool, timeout time.Duration, stdin *string) (terminal.Proc, error) {
	values, unset := r.forward()
	asked := &protocolv1.TerminalRun{Script: terminal.Unset(script, unset), Login: login, Timeout: durationpb.New(timeout), Env: values}
	if stdin != nil {
		asked.Stdin = []byte(*stdin)
	}
	id, err := r.start(ctx, asked)
	if unknown(err) {
		if err = r.again(ctx); err == nil {
			id, err = r.start(ctx, asked)
		}
	}
	if err != nil {
		return nil, r.unreachable(err)
	}
	return r.follow(id)
}

// start launches a command in the extension environment and returns its process ID.
func (r *runner) start(ctx context.Context, asked *protocolv1.TerminalRun) (string, error) {
	made := r.current()
	if made == nil {
		return "", cleaned
	}
	asked.Environment = made.GetEnvironment()
	var started protocolv1.TerminalProcess
	if err := r.places.call(ctx, r.cfg, r.site, asked, &started, startLimit); err != nil {
		return "", err
	}
	return started.GetProcess(), nil
}

// unreachable wraps command startup errors as terminal connection errors.
func (r *runner) unreachable(err error) error {
	if errors.Is(err, cleaned) {
		return terminal.NewConnectionError(err.Error(), "")
	}
	if _, ok := errors.AsType[*terminal.ConnectionError](err); ok {
		return err
	}
	return terminal.NewConnectionError(fmt.Sprintf("Extension %s failed to start command: %s", r.site.from,
		strs.Full(err.Error())), "")
}

func (r *runner) Kill(p terminal.Proc)      { r.kill(p, false) }
func (r *runner) ForceKill(p terminal.Proc) { r.kill(p, true) }

func (r *runner) kill(p terminal.Proc, force bool) {
	if proc, ok := p.(*process); ok {
		proc.stop(force)
	}
}

// TempDir returns the environment's temporary directory path.
func (r *runner) TempDir() string {
	return cmp.Or(strings.TrimRight(r.current().GetTemp(), "/"), "/tmp")
}

// Prepare wakes paused environments if supported and syncs modified profile files before each command.
func (r *runner) Prepare(ctx context.Context) error {
	made := r.current()
	if made == nil {
		return terminal.NewConnectionError(cleaned.Error(), "")
	}
	if r.spec.GetWakes() {
		var woke protocolv1.TerminalWoke
		err := r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalWake{Environment: made.GetEnvironment()}, &woke, startLimit)
		switch {
		case unknown(err):
			if err := r.again(ctx); err != nil {
				return r.unreachable(err)
			}
		case err != nil:
			return terminal.NewConnectionError(fmt.Sprintf("Extension %s failed to prepare environment: %s", r.site.from,
				strs.Full(err.Error())), "")
		case woke.GetRecreated():
			r.shell.MarkRecreated()
			r.shell.Init(ctx)
			if files := r.syncer(); files != nil {
				files.Sync(true)
			}
		}
	}
	if files := r.syncer(); files != nil {
		files.Sync(false)
	}
	return nil
}

// Cleanup syncs changed profile files back and tears down the environment asynchronously.
func (r *runner) Cleanup(force bool) error {
	return r.release(func(environment string) proto.Message {
		return &protocolv1.TerminalCleanup{Environment: environment, Force: force}
	})
}

// release syncs files back and sends the teardown RPC in the background. Subsequent calls are no-ops.
func (r *runner) release(request func(environment string) proto.Message) error {
	r.mu.Lock()
	made, files := r.made, r.files
	r.made, r.files = nil, nil
	r.mu.Unlock()
	if made == nil {
		return nil
	}
	r.places.counted(r.cfg.Profile(), -1)
	r.asked.Terminal.Background(func() {
		defer r.cancel()
		if files != nil {
			files.SyncBack()
		}
		ctx, cancel := context.WithTimeout(context.Background(), cleanupLimit)
		defer cancel()
		if err := r.places.call(ctx, r.cfg, r.site, request(made.GetEnvironment()), nil, cleanupLimit); err != nil && !unknown(err) {
			r.places.log(r.cfg.Profile(), r.site.from, err, "Extension failed to release terminal environment")
		}
	})
	return nil
}

// StopIdle pauses a persistent sandbox when idle, or falls back to standard cleanup.
func (e *environment) StopIdle() error {
	if !e.runner.spec.GetIdles() {
		return e.runner.Cleanup(false)
	}
	return e.runner.release(func(environment string) proto.Message { return &protocolv1.TerminalIdle{Environment: environment} })
}

// SyncFiles forces an immediate upload of modified profile files.
func (e *environment) SyncFiles() {
	if files := e.runner.syncer(); files != nil {
		files.Sync(true)
	}
}

// RecoverGone checks command output for signs of a disappeared sandbox and recreates it if supported.
func (e *environment) RecoverGone(ctx context.Context, output string) bool {
	r := e.runner
	made := r.current()
	if made == nil || !r.spec.GetRecovers() {
		return false
	}
	var ready protocolv1.Ready
	if err := r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalRecover{Environment: made.GetEnvironment(), Output: output}, &ready,
		startLimit); err != nil || !ready.GetOk() {
		return false
	}
	r.shell.MarkRecreated()
	r.shell.Init(ctx)
	if files := r.syncer(); files != nil {
		files.Sync(true)
	}
	return true
}

// ExecPrefix returns the local argv that runs the rest of a command inside the environment, from the site's extension when that extension
// is a program with streams. It is nil otherwise
func (e *environment) ExecPrefix(user string, interactive bool) ([]string, error) {
	r := e.runner
	made := r.current()
	if made == nil || !r.spec.GetStreams() || !r.site.program {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var argv protocolv1.TerminalArgv
	asked := &protocolv1.TerminalPrefix{Environment: made.GetEnvironment(), User: user, Interactive: interactive}
	if err := r.places.call(ctx, r.cfg, r.site, asked, &argv, quick); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.argv = maps.Clone(argv.GetEnv())
	r.mu.Unlock()
	return argv.GetArgv(), nil
}

// ExecEnv returns host environment variables for executing the local argv prefix, or nil if unsupported.
func (e *environment) ExecEnv() map[string]string {
	r := e.runner
	if !r.spec.GetStreams() || !r.site.program {
		return nil
	}
	r.mu.Lock()
	given := r.argv
	r.mu.Unlock()
	if given == nil {
		e.ExecPrefix("", false)
		r.mu.Lock()
		given = r.argv
		r.mu.Unlock()
	}
	return r.asked.Terminal.ChildEnv(r.cfg, given)
}

// ShellJoined reports whether the environment's argv expects a single joined command string.
func (e *environment) ShellJoined() bool {
	return e.runner.current().GetJoined()
}

// FetchFile copies a remote file out of the environment via extension RPC or shell fallback.
func (e *environment) FetchFile(ctx context.Context, remote, local string, max int) error {
	if !e.runner.spec.GetFiles() {
		return e.Shell.FetchFile(ctx, remote, local, max)
	}
	return e.runner.get(ctx, remote, local, int64(max))
}

// syncing sets up bidirectional profile file synchronization with the profile's folder for environments with a separate home directory.
func (r *runner) syncing() {
	home, made := r.home, r.current()
	if home == "" || made == nil || made.GetHostFiles() {
		return
	}
	if home == "~" || strings.HasPrefix(home, "~/") {
		home = cmp.Or(made.GetHome(), "/root") + home[1:]
	}
	// Relative paths or paths under another user's home have no stable absolute sync root.
	if !strings.HasPrefix(home, "/") {
		log.Warn().Str("extension", r.site.extension).Str("folder", home).
			Msg("Extension terminal declares a profile folder that is not an absolute path or under ~/, so profile files are not synced")
		return
	}
	base := path.Clean(home)
	// Ensures the profile folder and sync subdirectories exist before the first sync, matching the SSH backend.
	// The extension does not know per-profile folder names, so icebath creates them here.
	folders := []string{base, base + "/skills", base + "/credentials", base + "/cache"}
	if _, err := r.command(r.ctx, terminal.MkdirCommand(folders)); err != nil {
		log.Warn().Str("extension", r.site.extension).Str("folder", base).Err(err).
			Msg("Extension terminal could not create the profile folder before syncing profile files")
	}
	files := terminal.NewFileSync(r.cfg, func() []terminal.SyncFile {
		needs, _ := r.asked.Skills(r.places.skills)
		return terminal.SyncFiles(r.cfg, base, needs)
	}, terminal.Transport{Upload: r.upload, Delete: r.remove, BulkUpload: r.uploads,
		BulkDownload: r.download})
	r.mu.Lock()
	r.files = files
	r.mu.Unlock()
	files.Sync(true)
}

// command runs an internal helper script in the environment and returns its output.
func (r *runner) command(ctx context.Context, script string) (string, error) {
	id, err := r.start(ctx, &protocolv1.TerminalRun{Script: script, Timeout: durationpb.New(pieceLimit)})
	if err != nil {
		return "", err
	}
	proc, err := r.follow(id)
	if err != nil {
		return "", err
	}
	output, err := io.ReadAll(proc.out)
	proc.out.Close()
	code, _ := proc.Wait(0)
	if err == nil && code != 0 {
		err = fmt.Errorf("command exited with code %d: %s", code, strings.TrimSpace(string(output)))
	}
	return string(output), err
}

// upload writes a local file into the environment via chunked extension RPCs or base64 shell encoding.
func (r *runner) upload(host, remote string) error {
	file, err := os.Open(host)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !r.spec.GetFiles() {
		data, err := io.ReadAll(io.LimitReader(file, mostCopied+1))
		if err != nil {
			return err
		}
		if len(data) > mostCopied {
			return fmt.Errorf("%s exceeds the %d MB shell file transfer limit", host, mostCopied>>20)
		}
		delimiter := "ICEBATH_FILE_" + strs.Random(6)
		_, err = r.command(r.ctx, fmt.Sprintf("mkdir -p %s && base64 -d > %s << '%s' && chmod %o %s\n%s\n%s", strs.Quote(path.Dir(remote)),
			strs.Quote(remote), delimiter, info.Mode().Perm(), strs.Quote(remote), base64.StdEncoding.EncodeToString(data), delimiter))
		return err
	}
	made := r.current()
	if made == nil {
		return cleaned
	}
	buffer := make([]byte, piece)
	var offset int64
	for {
		n, err := io.ReadFull(file, buffer)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		// Upload a single zero-byte chunk for empty files.
		if n > 0 || offset == 0 {
			put := &protocolv1.TerminalPut{Environment: made.GetEnvironment(), Path: remote, Data: buffer[:n], Offset: offset,
				Mode: uint32(info.Mode().Perm())}
			ctx, cancel := context.WithTimeout(r.ctx, pieceLimit)
			err := r.places.call(ctx, r.cfg, r.site, put, nil, pieceLimit)
			cancel()
			if err != nil {
				return err
			}
			offset += int64(n)
		}
		if n < len(buffer) {
			return nil
		}
	}
}

// uploads creates parent directories and uploads a batch of synced files.
func (r *runner) uploads(files []terminal.SyncFile) error {
	if parents := terminal.Parents(files); len(parents) > 0 {
		if _, err := r.command(r.ctx, terminal.MkdirCommand(parents)); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := r.upload(f.Host, f.Remote); err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) remove(remotes []string) error {
	_, err := r.command(r.ctx, terminal.RemoveCommand(remotes))
	return err
}

// download archives the requested subdirectories under the synced profile folder into a tar file and copies it locally.
func (r *runner) download(tar string, folders []string) error {
	remote := cmp.Or(strings.TrimRight(r.current().GetTemp(), "/"), "/tmp") + "/.icebath_sync." + strs.Random(8) + ".tar"
	ctx, cancel := context.WithTimeout(r.ctx, pieceLimit)
	defer cancel()
	if _, err := r.command(ctx, terminal.ArchiveCommand(remote, folders)); err != nil {
		return err
	}
	defer r.command(context.WithoutCancel(ctx), "rm -f "+strs.Quote(remote))
	if !r.spec.GetFiles() {
		return r.shell.FetchFile(ctx, remote, tar, mostCopied)
	}
	return r.get(ctx, remote, tar, 4*mostCopied)
}

// get downloads a remote file from the environment in chunks via extension RPCs.
func (r *runner) get(ctx context.Context, remote, local string, most int64) error {
	made := r.current()
	if made == nil {
		return cleaned
	}
	file, err := os.OpenFile(local, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	abort := func(err error) error {
		file.Close()
		os.Remove(local)
		return err
	}
	var offset int64
	for {
		var got protocolv1.TerminalBytes
		asked := &protocolv1.TerminalGet{Environment: made.GetEnvironment(), Path: remote, Offset: offset, Limit: piece}
		if err := r.places.call(ctx, r.cfg, r.site, asked, &got, pieceLimit); err != nil {
			return abort(&terminal.FetchError{Reason: fmt.Sprintf("could not read %q in the sandbox: %s", remote, strs.Full(err.Error()))})
		}
		data := got.GetData()
		if most > 0 && (got.GetSize() > most || int64(len(data)) > most-offset) {
			return abort(&terminal.FetchError{Reason: fmt.Sprintf("%q exceeds the %d MB delivery limit", remote, most>>20), TooLarge: true})
		}
		if _, err := file.Write(data); err != nil {
			return abort(err)
		}
		offset += int64(len(data))
		if got.GetEnd() || len(data) == 0 {
			if err := file.Close(); err != nil {
				os.Remove(local)
				return err
			}
			return nil
		}
	}
}

// log records an extension terminal warning with redacted context.
func (p *places) log(profile, from string, err error, message string) {
	log.Warn().Str("profile", profile).Str("extension", from).Err(err).Msg(message)
}

// program reports whether the extension uses the program runtime (which can spawn local binaries).
func program(e *extensions.Extension) bool {
	return e.Manifest != nil && e.Manifest.Runtime == extensions.Program
}
