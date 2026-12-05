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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes one piece of a file carries between icebath and an extension, and the largest copy of a sandbox's files a place without
// files of its own hands back through its commands
const (
	piece      = 8 << 20
	mostCopied = 256 << 20
)

// Longest the making of an environment, the start of a command, one piece of a file and the cleanup of an environment may take
const (
	makeLimit    = 10 * time.Minute
	startLimit   = time.Minute
	pieceLimit   = 2 * time.Minute
	cleanupLimit = 5 * time.Minute
)

// The environment of a place of an extension as the terminal host keeps it: icebath's shell over the processes of the extension, with
// what the place registered of copying files, streams into it, sandboxes made again and stopped when idle
type environment struct {
	*terminal.Shell
	runner *runner
}

// What runs the commands of a place on its extension
type runner struct {
	places *places
	site   site
	cfg    *config.Config
	// The place's registration, and what the terminal host made the environment for. Both nil for the process that readies a place
	spec  *protocolv1.TerminalBackend
	asked *terminal.Spec
	shell *terminal.Shell
	// Ends once the environment was cleaned up, and with it the reads of its commands
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// What the extension made, nil once cleaned up, and the copies of the profile's files it keeps
	made  *protocolv1.TerminalCreated
	files *terminal.FileSync
	// The environment is being made again, so a command of that making that finds it unknown again fails rather than make it once more
	remaking bool
	// Variables of the profile the argv of the place runs with, as its extension last gave them
	argv map[string]string
}

// Why a command of an environment that was cleaned up did not start
var cleaned = errors.New("The place of the extension was removed. Run the command again.")

// Has the extension make an environment for what the terminal host asks, takes the snapshot of its login shell and keeps copies of the
// profile's files in it
func (p *places) create(ctx context.Context, at site, name string, spec *protocolv1.TerminalBackend, asked *terminal.Spec) (terminal.Environment,
	error) {
	cfg := asked.Config
	if err := p.check(cfg, at, cmp.Or(spec.GetTitle(), name), variables(spec.GetNeeds())); err != nil {
		return nil, err
	}
	r := &runner{places: p, site: at, cfg: cfg, spec: spec, asked: asked}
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
	r.shell = terminal.NewShell(asked, r, terminal.ShellOptions{Backend: name, Cwd: cmp.Or(asked.Cwd, made.GetCwd(), "~"),
		Timeout: asked.Timeout, Persist: true, Heredoc: spec.GetHeredoc(), SudoProbe: spec.GetSudo(), Persistent: made.GetPersistent(),
		SessionScoped: made.GetSessionScoped(), HostFiles: made.GetHostFiles(), HostCwd: asked.HostCwd, Mount: mount, Forwarded: r.forwarded})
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
	// The image a run names over the place's own setting reaches the extension through the settings of the run alone
	if image := strings.TrimSpace(r.spec.GetImage()); config.Named(image) {
		asked.Image = strings.TrimSpace(r.cfg.GetString(extensionsconfig.Of(r.site.extension, image)))
	}
	var made protocolv1.TerminalCreated
	if err := r.places.call(ctx, r.cfg, r.site, asked, &made, makeLimit); err != nil {
		return terminal.NewConnectionError(fmt.Sprintf("The extension %s did not make a place for the commands: %s", r.site.from,
			strs.Full(err.Error())), "")
	}
	if made.GetEnvironment() == "" {
		return terminal.NewConnectionError("The extension "+r.site.from+" did not make a place for the commands.", "")
	}
	r.mu.Lock()
	r.made = &made
	r.mu.Unlock()
	return nil
}

// What the extension made, nil once the environment was cleaned up
func (r *runner) current() *protocolv1.TerminalCreated {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.made
}

// Copies of the profile's files the environment keeps, nil for none
func (r *runner) syncer() *terminal.FileSync {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.files
}

// Makes the environment again under its key, as the extension no longer knows the one it made, such as after it started again: the next
// result says the sandbox was made again, the shell takes its snapshot again and the profile's files go in again
func (r *runner) again(ctx context.Context) error {
	r.mu.Lock()
	if r.remaking {
		r.mu.Unlock()
		return errors.New("The extension " + r.site.from + " lost the place it had just made again.")
	}
	r.remaking = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.remaking = false
		r.mu.Unlock()
	}()
	log.Warn().Str("extension", r.site.extension).Str("key", r.asked.Key).
		Msg("A place's extension no longer knew its environment, so the environment is recreated")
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

// Variables handed each command and the names unset for it: those the profile passes through and those its skills need
func (r *runner) forward() (map[string]string, []string) {
	_, extra := r.asked.Skills(r.places.skills)
	return r.asked.Terminal.Forward(r.cfg, extra)
}

// Names of the variables handed each command, kept out of the snapshot
func (r *runner) forwarded() []string {
	values, unset := r.forward()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// Starts bash with the script in the environment, the variables of the command handed over and those it must not see unset first; an
// environment the extension no longer knows, as after it started again, is made again under its key first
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

// Has the extension start the command, answering what names its process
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

// The failure of a command that did not start as the model reads it: the place's failure, not the command's
func (r *runner) unreachable(err error) error {
	if errors.Is(err, cleaned) {
		return terminal.NewConnectionError(err.Error(), "")
	}
	if _, ok := errors.AsType[*terminal.ConnectionError](err); ok {
		return err
	}
	return terminal.NewConnectionError(fmt.Sprintf("The extension %s that runs this place did not start the command: %s", r.site.from,
		strs.Full(err.Error())), "")
}

func (r *runner) Kill(p terminal.Proc)      { r.kill(p, false) }
func (r *runner) ForceKill(p terminal.Proc) { r.kill(p, true) }

func (r *runner) kill(p terminal.Proc, force bool) {
	if proc, ok := p.(*process); ok {
		proc.stop(force)
	}
}

// Folder of the environment's own files, as the extension told it
func (r *runner) TempDir() string {
	return cmp.Or(strings.TrimRight(r.current().GetTemp(), "/"), "/tmp")
}

// Readies the environment before each command where the place wakes its sandboxes, such as one stopped behind its back, made again when
// the extension lost it, then brings the copies of the profile's files up to date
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
			return terminal.NewConnectionError(fmt.Sprintf("The extension %s could not ready the place for the command: %s", r.site.from,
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

// Copies what the commands changed of the profile's files back, then has the extension remove the environment, or stop one it keeps
// between sessions, behind the host, which waits for it as icebath stops
func (r *runner) Cleanup(force bool) error {
	return r.release(func(environment string) proto.Message {
		return &protocolv1.TerminalCleanup{Environment: environment, Force: force}
	})
}

// Lets go of the environment with the request the extension is asked, behind the terminal host, the reads of its commands ending with it;
// an environment let go of already asks nothing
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
			r.places.log(r.cfg.Profile(), r.site.from, err, "A place's extension did not release an environment")
		}
	})
	return nil
}

// Stops a sandbox kept between sessions that went idle, where the place stops its sandboxes rather than removing them. One that does not
// is cleaned up as any environment goes
func (e *environment) StopIdle() error {
	if !e.runner.spec.GetIdles() {
		return e.runner.Cleanup(false)
	}
	return e.runner.release(func(environment string) proto.Message { return &protocolv1.TerminalIdle{Environment: environment} })
}

// Pushes the profile's files that changed into the environment now, however recently it last did
func (e *environment) SyncFiles() {
	if files := e.runner.syncer(); files != nil {
		files.Sync(true)
	}
}

// Whether the output of a command says the extension's sandbox was removed behind its back, made again when it was, where the place can
// tell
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

// Variables the argv of the place runs with on this computer: those a command of the profile gets, with those the extension named for
// it. None for a place without one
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

// Whether the argv of the place joins the rest into one line for a remote login shell, as the extension said making the environment
func (e *environment) ShellJoined() bool {
	return e.runner.current().GetJoined()
}

// Copies a file of at most max bytes out of the environment: through the extension where it moves files itself, through a command of the
// environment otherwise
func (e *environment) FetchFile(ctx context.Context, remote, local string, max int) error {
	if !e.runner.spec.GetFiles() {
		return e.Shell.FetchFile(ctx, remote, local, max)
	}
	return e.runner.get(ctx, remote, local, int64(max))
}

// Keeps copies of the profile's files in the environment where the place keeps them in a home of its own: its credential files and the
// skills its sessions need, as every remote place does
func (r *runner) syncing() {
	home, made := strings.TrimSpace(r.spec.GetHome()), r.current()
	if home == "" || made == nil || made.GetHostFiles() {
		return
	}
	if rest, ok := strings.CutPrefix(home, "~"); ok {
		home = cmp.Or(made.GetHome(), "/root") + rest
	}
	base := path.Clean(home)
	files := terminal.NewFileSync(r.cfg, func() []terminal.SyncFile {
		needs, _ := r.asked.Skills(r.places.skills)
		return terminal.SyncFiles(r.cfg, base, needs)
	}, terminal.Transport{Upload: r.upload, Delete: r.remove, BulkUpload: r.uploads,
		BulkDownload: func(tar string) error { return r.download(base, tar) }})
	r.mu.Lock()
	r.files = files
	r.mu.Unlock()
	files.Sync(true)
}

// Runs a script of icebath's own in the environment, such as one that makes folders, answering what it wrote. One that ends with another
// code than 0 fails with the end of what it wrote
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
		err = fmt.Errorf("it ended with code %d: %s", code, strings.TrimSpace(string(output)))
	}
	return string(output), err
}

// Writes a file of this computer into the environment: in pieces through the extension where it moves files itself, as text the shell
// decodes otherwise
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
			return fmt.Errorf("%s is larger than %d MB, the most copied into a place through its commands", host, mostCopied>>20)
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
		// An empty file is made by one piece of nothing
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

// Writes many files into the environment, the folders they go in made first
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

// Writes a tar of the environment's copies of the profile's files to the path, made inside it and copied out
func (r *runner) download(base, tar string) error {
	remote := cmp.Or(strings.TrimRight(r.current().GetTemp(), "/"), "/tmp") + "/.icebath_sync." + strs.Random(8) + ".tar"
	ctx, cancel := context.WithTimeout(r.ctx, pieceLimit)
	defer cancel()
	if _, err := r.command(ctx, "tar cf "+strs.Quote(remote)+" --exclude='*.sock' -C / "+strs.Quote(strings.TrimLeft(base, "/"))); err != nil {
		return err
	}
	defer r.command(context.WithoutCancel(ctx), "rm -f "+strs.Quote(remote))
	if !r.spec.GetFiles() {
		return r.shell.FetchFile(ctx, remote, tar, mostCopied)
	}
	return r.get(ctx, remote, tar, 4*mostCopied)
}

// Copies a file of at most most bytes out of the environment through the extension, in pieces
func (r *runner) get(ctx context.Context, remote, local string, most int64) error {
	made := r.current()
	if made == nil {
		return cleaned
	}
	file, err := os.OpenFile(local, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var offset int64
	for {
		var got protocolv1.TerminalBytes
		asked := &protocolv1.TerminalGet{Environment: made.GetEnvironment(), Path: remote, Offset: offset, Limit: piece}
		if err := r.places.call(ctx, r.cfg, r.site, asked, &got, pieceLimit); err != nil {
			file.Close()
			return &terminal.FetchError{Reason: fmt.Sprintf("could not read %q in the sandbox: %s", remote, strs.Full(err.Error()))}
		}
		if got.GetSize() > most {
			file.Close()
			return &terminal.FetchError{Reason: fmt.Sprintf("%q exceeds the %d MB delivery limit", remote, most>>20)}
		}
		if _, err := file.Write(got.GetData()); err != nil {
			file.Close()
			return err
		}
		offset += int64(len(got.GetData()))
		if got.GetEnd() || len(got.GetData()) == 0 {
			return file.Close()
		}
	}
}

// Says in the log what an extension of the profile failed to do, its words masked as every line of the log is
func (p *places) log(profile, from string, err error, message string) {
	log.Warn().Str("profile", profile).Str("extension", from).Err(err).Msg(message)
}

// Whether the extension that brings the place runs as a program, the one form that may name programs of this computer to run
func program(e *extensions.Extension) bool {
	return e.Manifest != nil && e.Manifest.Runtime == extensions.Program
}
