package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	vercelconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	createAttempts = 3
	writeAttempts  = 3
	// Polling intervals and timeouts for session lifecycle transitions.
	runningWait = 30 * time.Second
	runningPoll = 250 * time.Millisecond
	stopWait    = 15 * time.Second
	stopPoll    = 500 * time.Millisecond
	// Minimum sandbox lifetime (also Vercel's maximum across plans).
	lifetime = 45 * time.Minute
)

// environment runs commands in a Vercel cloud microVM with optional filesystem snapshots.
type environment struct {
	*terminal.Shell
	runner *runner
}

// SyncFiles immediately syncs modified host files to the sandbox.
func (e *environment) SyncFiles() {
	if _, _, _, files := e.runner.current(); files != nil {
		files.Sync(true)
	}
}

type runner struct {
	spec   *terminal.Spec
	skills *skills.Registry
	shell  *terminal.Shell
	client *client
	params createParams
	// Enables filesystem snapshot save and restore for task.
	persistent bool
	task       string
	snapshots  terminal.Snapshots
	// Requested initial working directory.
	requested string
	// Serializes session health checks, recreation, and cleanup.
	ready sync.Mutex

	mu      sync.Mutex
	session *session
	// Sandbox root directory and user home directory.
	root, home string
	sync       *terminal.FileSync
}

// paramsOf builds sandbox creation parameters from config and command timeout.
func paramsOf(cfg *config.Config, timeout time.Duration) createParams {
	p := createParams{timeout: max(timeout, lifetime), runtime: setting(cfg, vercelconfig.Runtime), image: setting(cfg, vercelconfig.Image)}
	if p.runtime != "" {
		p.image = ""
	}
	if resources, err := terminal.SandboxResources(cfg); err == nil {
		if resources.CPU > 0 {
			p.vcpus = int(math.Floor(resources.CPU))
		}
		if resources.Memory > 0 {
			p.memory = resources.Memory
		}
	}
	return p
}

// newHTTP returns an HTTP client configured with the profile's proxy and CA settings.
func newHTTP(cfg *config.Config) *http.Client { return httpx.Client(cfg.Getenv, 0) }

// waitRunning polls until the sandbox reaches the running state, enters a terminal state, or times out.
func waitRunning(ctx context.Context, c *client, s *session) error {
	if s.Status == "" || s.Status == "running" {
		return nil
	}
	if ended(s.Status) {
		return fmt.Errorf("The Vercel sandbox stopped with status %s before starting.", s.Status)
	}
	for deadline := time.Now().Add(runningWait); time.Now().Before(deadline); {
		time.Sleep(runningPoll)
		current, err := c.get(ctx, s.ID)
		if err != nil {
			return err
		}
		s.Status = current.Status
		if s.Status == "running" {
			return nil
		}
		if ended(s.Status) {
			return fmt.Errorf("The Vercel sandbox stopped with status %s before starting.", s.Status)
		}
	}
	return fmt.Errorf("The Vercel sandbox did not start within %s (last status: %s).", strs.Span(runningWait), s.Status)
}

// stop requests session termination and polls until it enters a terminal state.
func stop(c *client, s session) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := c.stop(ctx, s.ID); err != nil {
		return
	}
	for deadline := time.Now().Add(stopWait); time.Now().Before(deadline); time.Sleep(stopPoll) {
		if current, err := c.get(ctx, s.ID); err != nil || ended(current.Status) {
			return
		}
	}
}

// create starts or restores a Vercel sandbox session, syncs profile files, and initializes the shell.
func create(ctx context.Context, spec *terminal.Spec, skillset *skills.Registry) (terminal.Environment, error) {
	cfg := spec.Config
	resources, err := terminal.SandboxResources(cfg)
	if err != nil {
		return nil, err
	}
	creds, err := credentialsOf(cfg)
	if err != nil {
		return nil, err
	}
	params := paramsOf(cfg, spec.Timeout)
	if params.runtime != "" {
		log.Warn().Msgf("Vercel: %s is deprecated by Vercel. Set %s (default %s) instead", vercelconfig.Runtime, vercelconfig.Image,
			vercelconfig.DefaultImage)
	}
	r := &runner{
		spec:       spec,
		skills:     skillset,
		client:     &client{credentials: creds, http: newHTTP(cfg)},
		params:     params,
		persistent: resources.Persistent && !spec.Probe,
		task:       cmp.Or(terminal.Task(cfg, "vercel_sandbox", spec.Key), "default"),
		snapshots:  terminal.NewSnapshots(cfg, snapshotsFile),
		requested:  cmp.Or(spec.Cwd, workspace),
		root:       workspace,
		home:       workspace,
	}
	r.shell = terminal.NewShell(spec, r, terminal.ShellOptions{
		// The askpass prologue checks sudo inside each command, so no probe has to run and be cancelled in the sandbox.
		AskpassChecked: true,
		Backend:        "vercel_sandbox",
		Cwd:            r.requested,
		Timeout:        spec.Timeout,
		Persist:        true,
		Persistent:     r.persistent,
		Forwarded:      r.forwarded,
	})
	if err := r.attach(ctx, r.requested); err != nil {
		return nil, err
	}
	if !spec.Probe {
		r.shell.Init(ctx)
	}
	return &environment{Shell: r.shell, runner: r}, nil
}

// current returns the active session, root/home paths, and file syncer.
func (r *runner) current() (*session, string, string, *terminal.FileSync) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session, r.root, r.home, r.sync
}

// Returned when a command runs after environment cleanup.
var cleaned = errors.New("The Vercel sandbox was removed. Run the command again.")

// make creates a new session, attempting to restore from a saved snapshot first if persistence is enabled.
func (r *runner) make(ctx context.Context) (session, error) {
	snapshot := ""
	if r.persistent {
		snapshot = r.snapshots.Get(r.task)
	}
	if snapshot != "" {
		s, err := retry("sandbox restore", createAttempts, func() (session, error) { return r.client.create(ctx, r.params, snapshot) })
		if err == nil {
			return s, nil
		}
		log.Warn().Str("snapshot", snapshot).Str("task", r.task).Err(err).
			Msg("Vercel: failed to restore snapshot; creating a fresh sandbox")
		r.snapshots.Delete(r.task, snapshot)
	}
	return retry("sandbox create", createAttempts, func() (session, error) { return r.client.create(ctx, r.params, "") })
}

// attach creates a session, waits for it to start, resolves working/home directories, and syncs profile files.
func (r *runner) attach(ctx context.Context, requested string) error {
	s, err := r.make(ctx)
	if err != nil {
		return err
	}
	if err := waitRunning(ctx, r.client, &s); err != nil {
		return err
	}
	root := workspace
	if strings.HasPrefix(s.Cwd, "/") {
		root = s.Cwd
	}
	home := root
	if output, _, err := r.client.run(ctx, s.ID, "sh", []string{"-lc", `printf %s "$HOME"`}, root, nil); err != nil {
		log.Debug().Str("task", r.task).Err(err).Msg("Vercel: home detection failed")
	} else if found := strings.TrimSpace(output); strings.HasPrefix(found, "/") {
		home = found
	}
	r.shell.StampHome(home)
	switch requested {
	case "~":
		r.shell.SetCwd(home)
	case "", workspace:
		r.shell.SetCwd(root)
	default:
		r.shell.SetCwd(requested)
	}
	r.mu.Lock()
	r.session, r.root, r.home = &s, root, home
	r.mu.Unlock()
	if r.spec.Probe {
		return nil
	}
	cfg, base := r.spec.Config, strings.TrimRight(home, "/")+"/.icebath"
	files := terminal.NewFileSync(cfg, func() []terminal.SyncFile {
		needs, _ := r.spec.Skills(r.skills)
		return terminal.SyncFiles(cfg, base, needs)
	}, terminal.Transport{Delete: r.remove, BulkUpload: r.upload, BulkDownload: r.download})
	r.mu.Lock()
	r.sync = files
	r.mu.Unlock()
	files.Sync(true)
	return nil
}

// checked runs script in a login shell inside the sandbox and returns an error on non-zero exit.
func (r *runner) checked(script, label string) error {
	s, root, _, _ := r.current()
	if s == nil {
		return cleaned
	}
	output, code, err := r.client.run(context.Background(), s.ID, "bash", []string{"-lc", script}, root, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("Vercel %s failed: %s", label, strings.TrimSpace(output))
	}
	return nil
}

func (r *runner) upload(files []terminal.SyncFile) error {
	s, _, _, _ := r.current()
	if s == nil {
		return cleaned
	}
	payload := make([]file, 0, len(files))
	for _, f := range files {
		data, err := os.ReadFile(f.Host)
		if err != nil {
			return err
		}
		st, err := os.Stat(f.Host)
		if err != nil {
			return err
		}
		payload = append(payload, file{path: f.Remote, content: data, mode: int64(st.Mode().Perm())})
	}
	_, err := retry("write_files", writeAttempts, func() (struct{}, error) {
		return struct{}{}, r.client.write(context.Background(), s.ID, payload)
	})
	return err
}

func (r *runner) remove(remotes []string) error {
	if len(remotes) == 0 {
		return nil
	}
	return r.checked(terminal.RemoveCommand(remotes), "delete")
}

// download archives the remote .icebath directory into a temporary tar file and writes it to dest.
func (r *runner) download(dest string) error {
	s, root, home, _ := r.current()
	if s == nil {
		return cleaned
	}
	remote := fmt.Sprintf("/tmp/.icebath_sync.%d.tar", os.Getpid())
	defer r.client.run(context.Background(), s.ID, "bash", []string{"-lc", "rm -f " + strs.Quote(remote)}, root, nil)
	member := strings.TrimLeft(strings.TrimRight(home, "/")+"/.icebath", "/")
	if err := r.checked("tar cf "+strs.Quote(remote)+" --exclude='*.sock' -C / "+strs.Quote(member), "bulk download"); err != nil {
		return err
	}
	data, err := r.client.read(context.Background(), s.ID, remote)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0o600)
}

// forward returns environment variables to inject and variable names to unset.
func (r *runner) forward() (map[string]string, []string) {
	_, extra := r.spec.Skills(r.skills)
	return r.spec.Terminal.Forward(r.spec.Config, extra)
}

// forwarded returns forwarded and unset variable names to exclude from the shell snapshot.
func (r *runner) forwarded() []string {
	values, unset := r.forward()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// Prepare ensures a running session is available (recreating it if stopped or missing) and syncs changed host files.
func (r *runner) Prepare(ctx context.Context) error {
	r.ready.Lock()
	defer r.ready.Unlock()
	s, _, _, _ := r.current()
	if s == nil {
		return cleaned
	}
	current, err := r.client.get(ctx, s.ID)
	switch {
	case err != nil && !notFound(err):
		return terminal.NewConnectionError("Vercel sandbox could not be reached: "+err.Error(), "")
	case err == nil && !ended(current.Status):
		if err := waitRunning(ctx, r.client, &current); err != nil {
			return err
		}
	default:
		if err != nil {
			log.Warn().Str("task", r.task).Err(err).Msg("Vercel: sandbox refresh failed; recreating sandbox")
		} else {
			log.Warn().Str("status", current.Status).Str("task", r.task).
				Msg("Vercel: sandbox entered a terminal state; recreating sandbox")
		}
		r.shell.MarkRecreated()
		if err := r.attach(ctx, cmp.Or(r.shell.Cwd(), r.requested, workspace)); err != nil {
			return err
		}
		r.shell.Init(ctx)
	}
	if _, _, _, files := r.current(); files != nil {
		files.Sync(false)
	}
	return nil
}

// Run executes bash inside the sandbox asynchronously, staging non-empty stdin as a remote file. Cancelling stops the session.
func (r *runner) Run(_ context.Context, script string, login bool, _ time.Duration, stdin *string) (terminal.Proc, error) {
	s, root, _, _ := r.current()
	if s == nil {
		return nil, errors.New("Vercel sandbox is not attached")
	}
	target := *s
	values, unset := r.forward()
	script = terminal.Unset(script, unset)
	var mu sync.Mutex
	cancelled, dispatched := false, false
	staged := ""
	scrub := func() {
		if staged != "" && !dispatched {
			r.client.write(context.Background(), target.ID, []file{{path: staged, mode: 0o600}})
			staged = ""
		}
	}
	cancel := func() {
		mu.Lock()
		cancelled = true
		scrub()
		mu.Unlock()
		stop(r.client, target)
	}
	run := func() (string, int) {
		command := script
		if stdin != nil && *stdin != "" {
			mu.Lock()
			if cancelled {
				mu.Unlock()
				return "", 130
			}
			mu.Unlock()
			remote := terminal.StdinPath(r.shell.TempDir())
			payload := []byte(*stdin)
			if _, err := retry("stdin upload", writeAttempts, func() (struct{}, error) {
				return struct{}{}, r.client.write(context.Background(), target.ID, []file{{path: remote, content: payload, mode: 0o600}})
			}); err != nil {
				return "Vercel stdin upload failed: " + err.Error(), 1
			}
			command = terminal.FromFile(script, remote)
			mu.Lock()
			staged = remote
			mu.Unlock()
		}
		mu.Lock()
		if cancelled {
			scrub()
			mu.Unlock()
			return "", 130
		}
		dispatched = true
		mu.Unlock()
		flag := "-c"
		if login {
			flag = "-lc"
		}
		output, code, err := r.client.run(context.Background(), target.ID, "bash", []string{flag, command}, root, values)
		if err != nil {
			return "Vercel exec failed: " + err.Error(), 1
		}
		return output, code
	}
	return terminal.NewFuncProc(run, cancel)
}

func (r *runner) Kill(p terminal.Proc)      { p.Kill() }
func (r *runner) ForceKill(p terminal.Proc) { p.Kill() }

// Cleanup syncs sandbox changes back to the host, snapshots the filesystem if persistent, and stops the session.
func (r *runner) Cleanup(force bool) error {
	r.ready.Lock()
	defer r.ready.Unlock()
	s, _, _, files := r.current()
	if s != nil && files != nil {
		files.SyncBack()
	}
	r.mu.Lock()
	r.session, r.sync = nil, nil
	r.mu.Unlock()
	if s == nil {
		return nil
	}
	if r.persistent && !force {
		r.snapshot(*s)
	}
	stop(r.client, *s)
	return nil
}

// snapshot saves a filesystem snapshot for the current task.
func (r *runner) snapshot(s session) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	id, err := r.client.snapshot(ctx, s.ID)
	switch {
	case err != nil:
		log.Warn().Str("task", r.task).Err(err).Msg("Vercel: filesystem snapshot failed")
	case id == "":
		log.Warn().Str("task", r.task).Msg("Vercel: filesystem snapshot did not return a snapshot id")
	default:
		if err := r.snapshots.Set(r.task, id); err != nil {
			log.Warn().Str("task", r.task).Err(err).Msg("Vercel: filesystem snapshot failed")
			return
		}
		log.Info().Str("snapshot", id).Str("task", r.task).Msg("Vercel: saved filesystem snapshot")
	}
}
