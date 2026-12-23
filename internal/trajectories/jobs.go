package trajectories

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	trajectoriesconfig "github.com/lotekrelay/icebath/v2/internal/trajectories/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Job directory file and lock names.
const (
	jobFile   = "job.json"
	doneFile  = "done.jsonl"
	jobLog    = "job.log"
	jobLock   = "job.lock"
	inputDir  = "input"
	inputFile = "trajectories.jsonl"
)

// DefaultSeed is the default random seed used when sampling trajectories.
const DefaultSeed = 42

// microStamp is the RFC3339 microsecond timestamp format used in metrics output.
const microStamp = "2006-01-02T15:04:05.000000Z07:00"

// jobStop is the grace period for running jobs to stop during shutdown.
const jobStop = 30 * time.Second

// Compression job states.
const (
	Running = "running"
	Stopped = "stopped"
	Done    = "done"
	Failed  = "failed"
	// Job was running when its icebath process exited.
	Cut = "cut"
)

// Options configures a trajectory compression job.
type Options struct {
	// Input file or directory of JSONL files, and optional output path.
	Input  string `json:"input"`
	Output string `json:"output,omitempty"`
	// Optional overrides for profile compression settings.
	Tokenizer string `json:"tokenizer,omitempty"`
	Target    int    `json:"target_max_tokens,omitempty"`
	Summary   int    `json:"summary_target_tokens,omitempty"`
	// Percentage of trajectories to sample (0 compresses all).
	Sample float64 `json:"sample_percent,omitempty"`
	Seed   int64   `json:"seed"`
	// Plan and count tokens without generating summaries or writing output.
	Dry bool `json:"dry_run,omitempty"`
	// Optional provider:model override for summary generation; empty uses the Trajectory summaries task.
	Model string `json:"model,omitempty"`
}

// Job records the state and progress of a trajectory compression job.
type Job struct {
	ID string `json:"id"`
	Options
	State   string    `json:"state"`
	Reason  string    `json:"reason,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	// Whether input is a folder, plus resolved output and metrics paths.
	Folder      bool   `json:"folder"`
	Output      string `json:"output_path"`
	MetricsFile string `json:"metrics_path,omitempty"`
	// Trajectory counts by completion status.
	Total      int `json:"total"`
	Done       int `json:"done"`
	Compressed int `json:"compressed"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
	Timeouts   int `json:"timeouts"`
	// Active workers and total summary requests made.
	Flight int `json:"in_flight"`
	Calls  int `json:"summaries"`
	// Aggregate metrics computed when the job finishes.
	Totals *Aggregate `json:"aggregate,omitempty"`
	// OS process ID running the job.
	PID int `json:"pid,omitempty"`
	// Set on shutdown so the job resumes automatically on next startup.
	Resume bool `json:"resume,omitempty"`
	// The profile's folder and icebath's folder as they were when the paths in the record were resolved. A record read under other
	// folders, after the profile was renamed, moved or copied, has its paths moved along (see follow).
	Home string `json:"profile_dir"`
	Root string `json:"root_dir"`
	// Job directory path (not persisted).
	Dir string `json:"-"`
}

// located returns an absolute path, rewriting symlinked targets under the first matching base directory
// so relocating that base later updates the path cleanly.
func located(path string, bases ...string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	for _, base := range bases {
		if fsx.Within(path, base) {
			return path
		}
		if !fsx.Inside(path, base) {
			continue
		}
		if rel, err := filepath.Rel(fsx.Resolved(base), fsx.Resolved(path)); err == nil && filepath.IsLocal(rel) {
			return filepath.Join(base, rel)
		}
	}
	return path
}

// carried returns path moved from the folder was to the folder is when it lies inside was, and whether it lies there.
func carried(path, was, is string) (string, bool) {
	if was == "" || !fsx.Within(path, was) {
		return path, false
	}
	rel, err := filepath.Rel(was, path)
	if err != nil {
		return path, false
	}
	return filepath.Join(is, rel), true
}

// follow relocates stored absolute paths when the profile or icebath root directories move:
// paths under j.Home move to home, and other paths under j.Root move to root. Input, output,
// metrics, and tokenizer paths follow renamed, moved, or copied profiles while external paths stay unchanged.
func (j *Job) follow(home, root string) {
	for _, path := range []*string{&j.Input, &j.Options.Output, &j.Output, &j.MetricsFile, &j.Tokenizer} {
		if !filepath.IsAbs(*path) {
			continue
		}
		if moved, inside := carried(*path, j.Home, home); inside {
			*path = moved
		} else if moved, inside := carried(*path, j.Root, root); inside {
			*path = moved
		}
	}
	j.Home, j.Root = home, root
}

// Record returns the path of the file that keeps j's record, which the process running j writes each time it saves j's progress.
func (j *Job) Record() string {
	return filepath.Join(j.Dir, jobFile)
}

// JobsFolder returns the directory storing compression jobs for the profile, one folder per job.
func JobsFolder(cfg *config.Config) string {
	return filepath.Join(Folder(cfg), "jobs")
}

// readJob loads a job record for cfg's profile from dir, relocating stored paths if the profile or root
// directory moved, and marks stale running jobs as Cut.
func readJob(cfg *config.Config, dir string) (*Job, error) {
	data, err := os.ReadFile(filepath.Join(dir, jobFile))
	if err != nil {
		return nil, err
	}
	var job Job
	if err := json.Unmarshal(data, &job); err != nil {
		return nil, fmt.Errorf("Unreadable compression record in %s: %v. Remove its folder.", dir, err)
	}
	job.Dir = dir
	job.follow(cfg.ProfileDir(cfg.Profile()), cfg.Dir())
	if job.State == Running && !lockHeld(filepath.Join(dir, jobLock)) {
		job.State, job.Flight = Cut, 0
		job.Reason = cmp.Or(job.Reason, "The icebath process exited before the compression finished.")
	}
	return &job, nil
}

// lockHeld reports whether the lock file at path is currently acquired.
func lockHeld(path string) bool {
	release, ok, err := fsx.TryLock(path)
	if err != nil {
		return false
	}
	if ok {
		release()
		return false
	}
	return true
}

// writeJob atomically writes the job record to disk.
func writeJob(job *Job) error {
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(job.Dir, jobFile), append(data, '\n'), 0o600)
}

// job tracks a live in-process compression job.
type job struct {
	cfg    *config.Config
	record *Job
	// host is told each time the record is saved, so the clients watching the jobs hear of it.
	host   *Trajectories
	cancel context.CancelFunc
	over   chan struct{}
	mu     sync.Mutex
	why    string
	log    *logx.LineWriter
}

func (j *job) say(text string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.log != nil {
		j.log.Write([]byte(strs.Line(text) + "\n"))
	}
}

func (j *job) save() {
	j.mu.Lock()
	record := *j.record
	j.mu.Unlock()
	if err := writeJob(&record); err != nil {
		j.say("Failed to save compression record: " + err.Error())
	}
	if j.host != nil {
		j.host.moved(j.cfg.Profile())
	}
}

// Listen calls fn with the name of the profile whose compression jobs changed in this process: one started, was saved with its
// progress, ended or was removed. fn runs on the path that changed them, so it must return at once. It returns the call that stops
// the calls.
func (t *Trajectories) Listen(fn func(profile string)) (stop func()) {
	t.listening.Lock()
	defer t.listening.Unlock()
	if t.listeners == nil {
		t.listeners = map[int]func(profile string){}
	}
	t.listened++
	id := t.listened
	t.listeners[id] = fn
	return func() {
		t.listening.Lock()
		defer t.listening.Unlock()
		delete(t.listeners, id)
	}
}

// moved tells every listener that profile's compression jobs changed.
func (t *Trajectories) moved(profile string) {
	t.listening.Lock()
	listeners := make([]func(profile string), 0, len(t.listeners))
	for _, fn := range t.listeners {
		listeners = append(listeners, fn)
	}
	t.listening.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

func (j *job) stop(why string) {
	j.mu.Lock()
	if j.why == "" {
		j.why = why
	}
	j.mu.Unlock()
	j.cancel()
}

// halt stops the job during shutdown and marks it to resume on next startup.
func (j *job) halt(why string) bool {
	j.mu.Lock()
	first := j.why == ""
	if first {
		j.why, j.record.Resume = why, true
	}
	j.mu.Unlock()
	j.cancel()
	return first
}

var (
	ErrDown  = errors.New("The trajectories service is not running. Start it with /services up trajectories.")
	ErrNoJob = errors.New("No compression job found with that ID. /trajectory jobs lists the jobs of this profile.")
)

// StateError refuses a request a compression job's state does not allow, such as stopping a job that is not running.
type StateError struct {
	Said string
}

func (e *StateError) Error() string { return e.Said }

// Stopping is the maximum wait time for active compression jobs during shutdown.
const Stopping = jobStop

// Hold runs the trajectories service until ctx is canceled, resuming interrupted jobs for scheduled profiles
// on startup, when schedule shifts assign new profiles to this process, and when Wake is called. Shifts that do
// not add profiles skip reading job records because the runner shifts on every watched file change.
func (t *Trajectories) Hold(ctx context.Context) error {
	t.mu.Lock()
	t.ctx = ctx
	t.mu.Unlock()
	// Profiles the pass before found free to continue their jobs.
	var before []string
	// Forces a full job scan on the next pass: initially, after Wake, or after a job failed to resume.
	scan := true
	first := true
	for {
		var shifted <-chan struct{}
		t.mu.Lock()
		host := t.runner
		t.mu.Unlock()
		if host != nil {
			shifted = host.Shifted()
		}
		names := t.continuing(host)
		if scan || slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(before, name) }) {
			scan = !t.resume(names)
		}
		before = names
		if first {
			first = false
			t.mu.Lock()
			if t.upped == nil {
				t.upped = make(chan struct{})
			}
			if ctx.Err() == nil && !t.up {
				t.up = true
				close(t.upped)
			}
			t.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			t.mu.Lock()
			wasUp := t.up
			t.ctx, t.up = nil, false
			if wasUp {
				t.upped = make(chan struct{})
			}
			live := make([]*job, 0, len(t.live))
			for _, j := range t.live {
				live = append(live, j)
			}
			t.mu.Unlock()
			for _, j := range live {
				j.halt("Stopped because icebath exited. The job will resume on next startup.")
			}
			t.group.Wait()
			return nil
		case <-shifted:
		case <-t.wake:
			scan = true
		}
	}
}

// Wake has Hold continue interrupted jobs now, as after a pause is lifted. It never blocks.
func (t *Trajectories) Wake() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// Halt stops running compressions for profile (or all profiles if empty), setting the stop reason to why
// and marking them to auto-resume once unpaused. Returns the count stopped without waiting for them to exit.
func (t *Trajectories) Halt(profile, why string) int {
	t.mu.Lock()
	var jobs []*job
	for k, j := range t.live {
		if profile == "" || strings.HasPrefix(k, profile+"/") {
			jobs = append(jobs, j)
		}
	}
	t.mu.Unlock()
	stopped := 0
	for _, j := range jobs {
		select {
		case <-j.over:
			continue
		default:
		}
		if j.halt(why) {
			stopped++
		}
	}
	return stopped
}

// Interrupted returns how many compressions for the profile were stopped and will auto-resume once unpaused.
func (t *Trajectories) Interrupted(cfg *config.Config) int {
	waiting := 0
	for _, stopped := range t.Jobs(cfg) {
		if stopped.State == Stopped && stopped.Resume {
			waiting++
		}
	}
	return waiting
}

// held reports the active emergency-stop pause reason for profile, or empty if unpaused.
func (t *Trajectories) held(profileName string) string {
	t.mu.Lock()
	host := t.runner
	t.mu.Unlock()
	if host == nil || profileName == "" {
		return ""
	}
	return host.Held(profileName)
}

// continuing returns profiles eligible to resume interrupted jobs here: profiles scheduled on host that are not
// paused, or all profiles when host is nil. Only inspects profile names and host state without reading job files.
func (t *Trajectories) continuing(host Host) []string {
	names, err := profile.Names(t.config)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read profiles; skipping auto-resume of interrupted compressions")
		return nil
	}
	if host == nil {
		return names
	}
	// A paused profile keeps its interrupted jobs until the pause is lifted, which wakes Hold.
	return slices.DeleteFunc(names, func(name string) bool { return !host.Starts(name) || host.Held(name) != "" })
}

// resume restarts jobs in names marked to auto-resume after a shutdown, pause, or profile move.
// It never stops running jobs (active-work pauses use Halt, while new-work pauses let active jobs finish).
// Returns true if every job resumed or is waiting on a pause, or false to make Hold retry on the next pass.
func (t *Trajectories) resume(names []string) bool {
	all := true
	for _, name := range names {
		cfg := t.config.In(name)
		for _, stopped := range t.Jobs(cfg) {
			if stopped.State != Stopped || !stopped.Resume {
				continue
			}
			if _, err := t.Continue(cfg, stopped.ID); err != nil {
				if t.held(name) != "" {
					// A pause started after listing profiles. Lifting it will wake Hold.
					break
				}
				all = false
				log.Warn().Str("profile", name).Str("compression", stopped.ID).Err(err).Msg("Failed to resume interrupted compression")
			}
		}
	}
	return all
}

// StopProfile halts and waits for all active trajectory compression jobs belonging to profileName before folder moves or deletion.
func (t *Trajectories) StopProfile(profileName string) error {
	if profileName == "" {
		return nil
	}
	prefix := profileName + "/"
	t.mu.Lock()
	var jobs []*job
	for k, j := range t.live {
		if strings.HasPrefix(k, prefix) {
			jobs = append(jobs, j)
		}
	}
	t.mu.Unlock()
	for _, j := range jobs {
		j.halt("Stopped because the profile folder was moved or deleted.")
	}
	deadline := time.NewTimer(jobStop)
	defer deadline.Stop()
	for _, j := range jobs {
		select {
		case <-j.over:
		case <-deadline.C:
			return errors.New("A trajectory compression job for this profile did not stop in time.")
		}
	}
	return nil
}

// Holds returns a reason if any trajectory compression job is currently running for profileName.
func (t *Trajectories) Holds(profileName string) string {
	if profileName == "" {
		return ""
	}
	prefix := profileName + "/"
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, j := range t.live {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		select {
		case <-j.over:
			continue
		default:
		}
		return "A trajectory compression job is running for profile " + profileName + ". Stop it with /trajectory stop " + j.record.ID +
			", or wait for it to finish."
	}
	return ""
}

// Defaults returns default compression options from the profile configuration.
func Defaults(cfg *config.Config) Options {
	return Options{Tokenizer: cfg.GetString(trajectoriesconfig.Tokenizer), Target: cfg.GetInt(trajectoriesconfig.Target),
		Summary: cfg.GetInt(trajectoriesconfig.Summary), Seed: DefaultSeed}
}

// outputOf resolves the output file or folder path for a compression job.
func outputOf(input string, folder bool, o Options, suffix string) string {
	if out := strings.TrimSpace(o.Output); out != "" {
		return filepath.Clean(fsx.ExpandHome(out))
	}
	parent, name := filepath.Dir(input), filepath.Base(input)
	if folder {
		return filepath.Join(parent, name+suffix)
	}
	if i := strings.LastIndexByte(name, '.'); i > 0 && i < len(name)-1 {
		name = name[:i]
	}
	return filepath.Join(parent, name+suffix+".jsonl")
}

// helpers returns an auxiliary model client for the given profile.
func (t *Trajectories) helpers(cfg *config.Config) *auxiliary.Client {
	return &auxiliary.Client{Tasks: t.tasks, Config: cfg, Providers: t.providers, Transports: t.transports, Credentials: t.credentials}
}

// Compress validates options and starts a background trajectory compression job.
func (t *Trajectories) Compress(cfg *config.Config, o Options) (*Job, error) {
	// Store absolute file paths relative to the profile or icebath root when inside them so resumed jobs
	// target the same files regardless of working directory and relocate cleanly if folders move.
	home, root := cfg.ProfileDir(cfg.Profile()), cfg.Dir()
	given := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(o.Input)))
	o.Input = located(given, home, root)
	if name := strings.TrimSpace(o.Tokenizer); name != "" {
		// An existing tokenizer path is a local file that relocates alongside the job input.
		if _, err := os.Stat(name); err == nil {
			o.Tokenizer = located(name, home, root)
		}
	}
	info, err := os.Stat(o.Input)
	switch {
	case given == ".":
		return nil, errors.New("Specify a trajectory file or folder to compress.")
	case err != nil:
		return nil, fmt.Errorf("File or folder not found: %s.", o.Input)
	case math.IsNaN(o.Sample) || math.IsInf(o.Sample, 0) || o.Sample < 0 || o.Sample > 100:
		return nil, errors.New("Sample percentage must be from 0 to 100.")
	case o.Target < 0 || o.Summary < 0:
		return nil, errors.New("Target and summary token counts cannot be negative.")
	}
	if o.Seed == 0 {
		o.Seed = DefaultSeed
	}
	o.Model = strings.TrimSpace(o.Model)
	if o.Model != "" && !o.Dry {
		if _, err := t.helpers(cfg).Pinned(trajectoriesconfig.Task, o.Model); err != nil {
			return nil, err
		}
	}
	folder := info.IsDir()
	if folder && len(jsonl(o.Input)) == 0 {
		return nil, fmt.Errorf("No trajectory JSONL files found in %s.", o.Input)
	}
	s := settingsOf(cfg, o)
	// Token counting requires the training model's tokenizer.
	if strings.TrimSpace(s.Tokenizer) == "" {
		return nil, errors.New("Specify a tokenizer for the model being trained (Hugging Face repository or local tokenizer folder).")
	}
	record := &Job{ID: strs.Random(10), Options: o, State: Running, Started: time.Now(), Folder: folder,
		Output: located(outputOf(o.Input, folder, o, s.Suffix), home, root), PID: os.Getpid(), Home: home, Root: root}
	record.Dir = filepath.Join(JobsFolder(cfg), record.ID)
	if fsx.Within(record.Output, o.Input) && folder {
		return nil, errors.New("Output cannot be inside the input folder. Choose a different output path.")
	}
	if err := os.MkdirAll(record.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("Failed to create compression folder: %v.", err)
	}
	if err := t.spawn(cfg, record); err != nil {
		os.RemoveAll(record.Dir)
		return nil, err
	}
	t.moved(cfg.Profile())
	return t.Job(cfg, record.ID)
}

// Continue resumes a stopped, failed, or cut compression job from its last checkpoint.
func (t *Trajectories) Continue(cfg *config.Config, id string) (*Job, error) {
	record, err := readJob(cfg, filepath.Join(JobsFolder(cfg), filepath.Base(strings.TrimSpace(id))))
	if err != nil {
		return nil, ErrNoJob
	}
	switch record.State {
	case Running:
		return nil, &StateError{Said: "Compression job " + record.ID + " is already running. /trajectory stop " + record.ID + " stops it."}
	case Done:
		return nil, &StateError{Said: "Compression job " + record.ID + " is already complete. Start a new job with /trajectory compress to " +
			"compress again."}
	}
	record.State, record.Reason, record.Ended, record.PID, record.Flight, record.Resume = Running, "", time.Time{}, os.Getpid(), 0, false
	if err := t.spawn(cfg, record); err != nil {
		return nil, err
	}
	t.moved(cfg.Profile())
	return t.Job(cfg, record.ID)
}

// spawn acquires the job lock, writes the record, and launches the background compression worker.
func (t *Trajectories) spawn(cfg *config.Config, record *Job) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx == nil {
		return ErrDown
	}
	// Asked under the lock Halt lists the running jobs under: a pause that began before this job is listed refuses it here, and one
	// that begins after finds it listed, so no job starts between the two.
	if t.runner != nil && cfg.Profile() != "" {
		if why := t.runner.Held(cfg.Profile()); why != "" {
			return errors.New(why)
		}
	}
	k := cfg.Profile() + "/" + record.ID
	if t.live[k] != nil {
		return errors.New("Compression job is already running.")
	}
	release, ok, err := fsx.TryLock(filepath.Join(record.Dir, jobLock))
	if err != nil {
		return fmt.Errorf("Failed to acquire compression lock: %v.", err)
	}
	if !ok {
		return errors.New("Another icebath instance is already running this compression job.")
	}
	if err := writeJob(record); err != nil {
		release()
		return fmt.Errorf("Failed to save compression record: %v.", err)
	}
	ctx, cancel := context.WithCancel(t.ctx)
	j := &job{cfg: cfg, record: record, host: t, cancel: cancel, over: make(chan struct{}),
		log: logs.Lines(cfg, filepath.Join(record.Dir, jobLog), true)}
	t.live[k] = j
	t.group.Add(1)
	go func() {
		defer t.group.Done()
		defer close(j.over)
		// A job stopped to continue later is off the running list and has its lock free only here, so a pass that ran while it was
		// stopping passed it over: Hold is woken for it.
		defer func() {
			j.mu.Lock()
			resume := j.record.Resume
			j.mu.Unlock()
			if resume {
				t.Wake()
			}
		}()
		defer release()
		defer func() {
			t.mu.Lock()
			delete(t.live, k)
			t.mu.Unlock()
			j.mu.Lock()
			j.log.Close()
			j.log = nil
			j.mu.Unlock()
			// The job no longer runs here, which the clients watching the jobs hear.
			t.moved(cfg.Profile())
		}()
		t.run(ctx, j)
	}()
	return nil
}

// going returns the active in-process job for profile name and id, or nil.
func (t *Trajectories) going(name, id string) *job {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.live[name+"/"+id]
}

// Exists reports whether a job record exists for id in cfg.
func (t *Trajectories) Exists(cfg *config.Config, id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && id == filepath.Base(id) && fsx.IsFile(filepath.Join(JobsFolder(cfg), id, jobFile))
}

// Here reports whether the job id is running in this process.
func (t *Trajectories) Here(cfg *config.Config, id string) bool {
	return t.going(cfg.Profile(), id) != nil
}

// Job returns the current job record for id, or ErrNoJob if not found.
func (t *Trajectories) Job(cfg *config.Config, id string) (*Job, error) {
	id = filepath.Base(strings.TrimSpace(id))
	if j := t.going(cfg.Profile(), id); j != nil {
		j.mu.Lock()
		record := *j.record
		j.mu.Unlock()
		return &record, nil
	}
	record, err := readJob(cfg, filepath.Join(JobsFolder(cfg), id))
	if err != nil {
		return nil, ErrNoJob
	}
	return record, nil
}

// Jobs returns all compression jobs for cfg, newest first.
func (t *Trajectories) Jobs(cfg *config.Config) []*Job {
	entries, _ := os.ReadDir(JobsFolder(cfg))
	var out []*Job
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		record, err := t.Job(cfg, entry.Name())
		if err == nil {
			out = append(out, record)
		}
	}
	slices.SortFunc(out, func(a, b *Job) int { return b.Started.Compare(a.Started) })
	return out
}

// Stop cancels a running compression job while preserving completed trajectories.
func (t *Trajectories) Stop(cfg *config.Config, id string) (string, error) {
	j := t.going(cfg.Profile(), filepath.Base(strings.TrimSpace(id)))
	if j == nil {
		record, err := t.Job(cfg, id)
		if err != nil {
			return "", err
		}
		switch record.State {
		case Running:
			return "", &StateError{Said: "Compression job " + record.ID + " is running in another icebath process. Stop it there."}
		case Done:
			return "", &StateError{Said: "Compression job " + record.ID + " is complete, so there is nothing to stop."}
		}
		return "", &StateError{Said: "Compression job " + record.ID + " is not running, so there is nothing to stop. /trajectory continue " +
			record.ID + " resumes it."}
	}
	j.stop("Stopped by user.")
	select {
	case <-j.over:
	case <-time.After(jobStop):
		return "Stopping compression after in-flight trajectories finish.", nil
	}
	return "Compression stopped. Resume it to process remaining trajectories.", nil
}

// Remove deletes a non-running job directory while keeping its output files.
func (t *Trajectories) Remove(cfg *config.Config, id string) (string, error) {
	record, err := t.Job(cfg, id)
	if err != nil {
		return "", err
	}
	if record.State == Running {
		return "", &StateError{Said: "Compression job " + record.ID + " is running. Stop it first with /trajectory stop " + record.ID + "."}
	}
	if err := os.RemoveAll(record.Dir); err != nil {
		return "", fmt.Errorf("Failed to remove compression folder: %v.", err)
	}
	t.moved(cfg.Profile())
	return "Removed compression job. Output remains at " + record.Output + ".", nil
}

// Run starts a compression job and waits for it to finish, stopping it if ctx is canceled.
func (t *Trajectories) Run(ctx context.Context, cfg *config.Config, o Options) (*Job, error) {
	record, err := t.Begin(ctx, cfg, o)
	if err != nil {
		return nil, err
	}
	return t.Follow(ctx, cfg, record.ID)
}

// Begin starts a compression job after waiting for the trajectories service to come up.
func (t *Trajectories) Begin(ctx context.Context, cfg *config.Config, o Options) (*Job, error) {
	if err := t.awaitUp(ctx); err != nil {
		return nil, err
	}
	return t.Compress(cfg, o)
}

// awaitUp waits up to one minute for the trajectories service to start and resume interrupted jobs.
func (t *Trajectories) awaitUp(ctx context.Context) error {
	t.mu.Lock()
	if t.up {
		t.mu.Unlock()
		return nil
	}
	if t.upped == nil {
		t.upped = make(chan struct{})
	}
	ready := t.upped
	t.mu.Unlock()
	deadline := time.NewTimer(time.Minute)
	defer deadline.Stop()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-deadline.C:
		return ErrDown
	}
}

// Follow waits for job id to complete, resuming it first if stopped, failed, or cut.
func (t *Trajectories) Follow(ctx context.Context, cfg *config.Config, id string) (*Job, error) {
	record, err := t.Job(cfg, id)
	if err != nil {
		return nil, err
	}
	if record.State != Done && record.State != Running {
		if err := t.awaitUp(ctx); err != nil {
			return nil, err
		}
		// The service may have resumed and completed the job during startup.
		if record, err = t.Job(cfg, id); err != nil {
			return nil, err
		}
		if record.State != Done && record.State != Running {
			if _, err := t.Continue(cfg, id); err != nil {
				return nil, err
			}
		}
	}
	if record.State == Done {
		return record, nil
	}
	j := t.going(cfg.Profile(), record.ID)
	if j == nil {
		now, err := t.Job(cfg, record.ID)
		if err == nil && now.State == Running {
			return nil, fmt.Errorf("Compression %s is running in another icebath process and cannot be followed here.", record.ID)
		}
		return now, err
	}
	select {
	case <-j.over:
	case <-ctx.Done():
		j.stop("Canceled by caller.")
		<-j.over
	}
	return t.Job(cfg, record.ID)
}

// compressed returns output files produced by completed non-dry compression jobs.
func (t *Trajectories) compressed(cfg *config.Config) []File {
	var out []File
	for _, record := range t.Jobs(cfg) {
		if record.State != Done || record.Dry {
			continue
		}
		paths := []string{record.Output}
		if record.Folder {
			paths = jsonl(record.Output)
		}
		for _, path := range paths {
			if fsx.IsFile(path) {
				out = append(out, File{Path: path, Title: "Compressed " + filepath.Base(path), Kind: KindCompressed,
					Name: "compressed/" + record.ID + "/" + filepath.Base(path)})
			}
		}
	}
	return out
}

// jsonl returns sorted .jsonl file paths inside dir.
func jsonl(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if ok, _ := filepath.Match("*.jsonl", entry.Name()); ok && !entry.IsDir() {
			out = append(out, filepath.Join(dir, entry.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// line stores a decoded JSONL line and its line number.
type line struct {
	file  string
	n     int
	value any
}

// readLines reads non-empty JSONL lines starting at line number start, skipping malformed lines.
func readLines(path string, start int, warn func(n int, err error)) ([]line, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	var out []line
	for k, raw := range strings.SplitAfter(text, "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		value, err := jsonx.Decode([]byte(raw))
		if err != nil {
			if warn != nil {
				warn(start+k, err)
			}
			continue
		}
		out = append(out, line{file: path, n: start + k, value: value})
	}
	return out, nil
}

// writeLines atomically writes values as JSONL with owner-only permissions.
func writeLines(path string, values []any) error {
	var b bytes.Buffer
	for _, value := range values {
		data, err := jsonx.Encode(value)
		if err != nil {
			return err
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsx.Replace(path, b.Bytes(), 0o600)
}

// sample deterministically selects percent of values using rng.
func sample(rng *rand.Rand, values []any, percent float64) []any {
	k := min(max(1, int(float64(len(values))*percent/100)), len(values))
	picked := slices.Clone(values)
	for i := range k {
		j := i + rng.IntN(len(picked)-i)
		picked[i], picked[j] = picked[j], picked[i]
	}
	return picked[:k]
}

// inputs prepares and returns the input JSONL files for a job, applying optional sampling.
func (t *Trajectories) inputs(j *job) ([]string, error) {
	r, dir := j.record, filepath.Join(j.record.Dir, inputDir)
	warn := func(name string) func(int, error) {
		return func(n int, err error) {
			j.say(fmt.Sprintf("Skipped line %[2]d in %[1]s: invalid JSON (%[3]v).", name, n, err))
		}
	}
	switch {
	case !r.Folder:
		made := filepath.Join(dir, inputFile)
		if fsx.IsFile(made) {
			return []string{made}, nil
		}
		lines, err := readLines(r.Input, 1, warn(filepath.Base(r.Input)))
		if err != nil {
			return nil, err
		}
		values := make([]any, len(lines))
		for i, l := range lines {
			values[i] = l.value
		}
		j.say(fmt.Sprintf("Loaded %s from %s.", strs.Count(len(values), "trajectory"), filepath.Base(r.Input)))
		if r.Sample > 0 {
			total := len(values)
			values = sample(rand.New(rand.NewPCG(uint64(r.Seed), 0)), values, r.Sample)
			j.say(fmt.Sprintf("Sampled %s (%s%% of %d).", strs.Count(len(values), "trajectory"), strs.Number(r.Sample), total))
		}
		return []string{made}, writeLines(made, values)
	case r.Sample <= 0:
		return jsonl(r.Input), nil
	}
	if files := jsonl(dir); len(files) > 0 {
		return files, nil
	}
	rng := rand.New(rand.NewPCG(uint64(r.Seed), 0))
	original, sampled := 0, 0
	var out []string
	for _, file := range jsonl(r.Input) {
		lines, err := readLines(file, 0, nil)
		if err != nil {
			return nil, err
		}
		values := make([]any, len(lines))
		for i, l := range lines {
			values[i] = l.value
		}
		picked := values
		if len(values) > 0 {
			picked = sample(rng, values, r.Sample)
		}
		original, sampled = original+len(values), sampled+len(picked)
		made := filepath.Join(dir, filepath.Base(file))
		if err := writeLines(made, picked); err != nil {
			return nil, err
		}
		out = append(out, made)
	}
	j.say(fmt.Sprintf("Sampled %s of %d (%s%% of each file).", strs.Count(sampled, "trajectory"), original, strs.Number(r.Sample)))
	return out, nil
}

// outcome stores the checkpointed result of compressing a single trajectory.
type outcome struct {
	File    string          `json:"file"`
	Line    int             `json:"line"`
	Entry   json.RawMessage `json:"entry,omitempty"`
	Dropped bool            `json:"dropped,omitempty"`
	Failed  bool            `json:"failed,omitempty"`
	Timeout bool            `json:"timeout,omitempty"`
	Metrics *Metrics        `json:"metrics,omitempty"`
}

// readFinished loads previously checkpointed outcomes keyed by filename and line number.
func readFinished(dir string) map[string]map[int]outcome {
	out := map[string]map[int]outcome{}
	f, err := os.Open(filepath.Join(dir, doneFile))
	if err != nil {
		return out
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 1<<30)
	for scanner.Scan() {
		var done outcome
		if json.Unmarshal(scanner.Bytes(), &done) != nil {
			continue
		}
		if out[done.File] == nil {
			out[done.File] = map[int]outcome{}
		}
		out[done.File][done.Line] = done
	}
	return out
}

// run executes a compression job: prepares inputs, loads tokenizer and helpers, processes pending trajectories, and writes output.
func (t *Trajectories) run(ctx context.Context, j *job) {
	cfg, r := j.cfg, j.record
	s := settingsOf(cfg, r.Options)
	started := time.Now()
	if r.Dry {
		j.say("Dry run: planning compression for " + r.Input + " without generating summaries or writing files.")
	} else {
		j.say("Compressing " + r.Input + " into " + r.Output + ".")
	}
	files, err := t.inputs(j)
	if err != nil {
		t.end(j, Failed, "Failed to read trajectories: "+err.Error())
		return
	}
	model, err := t.tokenizers.Named(ctx, cfg, s.Tokenizer)
	if err != nil {
		t.end(j, Failed, fmt.Sprintf("Failed to load tokenizer %s: %s", s.Tokenizer, strs.Full(err.Error())))
		return
	}
	j.say("Counting tokens with tokenizer " + s.Tokenizer + ".")
	c := &compressor{s: s, count: model.Text}
	if !r.Dry {
		c.helpers, c.pinned = t.helpers(cfg), r.Model
		if c.pinned != "" {
			route, err := c.helpers.Pinned(trajectoriesconfig.Task, c.pinned)
			if err != nil {
				t.end(j, Failed, err.Error())
				return
			}
			j.say("Generating summaries with " + route.Model + " via " + route.Provider + ".")
		} else if !c.helpers.Resolves(ctx, trajectoriesconfig.Task) {
			t.end(j, Failed, "No helper model configured for summaries. Connect a provider with /providers, or set Trajectory summaries under "+
				"Helper models in /settings.")
			return
		}
	}
	var all []line
	for _, file := range files {
		lines, err := readLines(file, 0, func(n int, err error) {
			j.say(fmt.Sprintf("Skipped line %[2]d in %[1]s: invalid JSON (%[3]v).", filepath.Base(file), n, err))
		})
		if err != nil {
			t.end(j, Failed, "Failed to read trajectories: "+err.Error())
			return
		}
		all = append(all, lines...)
	}
	before := readFinished(r.Dir)
	totals := &Aggregate{Started: started.Format(microStamp)}
	var pending []line
	j.mu.Lock()
	r.Total, r.Done, r.Compressed, r.Skipped, r.Failed, r.Timeouts, r.Calls = len(all), 0, 0, 0, 0, 0, 0
	for _, l := range all {
		done, ok := before[filepath.Base(l.file)][l.n]
		if !ok {
			pending = append(pending, l)
			continue
		}
		t.count(r, totals, done)
	}
	j.mu.Unlock()
	j.save()
	if len(pending) < len(all) {
		j.say(fmt.Sprintf("%s of %d already completed and skipped.", strs.Count(len(all)-len(pending), "trajectory"),
			len(all)))
	}
	j.say(fmt.Sprintf("%s queued (%d concurrent, target %s tokens, summary ~%d tokens).", strs.Count(len(pending), "trajectory"),
		s.Concurrency, strs.Thousands(s.Target), s.Summary))
	// A line an earlier run was cut off writing is closed off first, so the first line this run writes is not lost with it.
	record, err := fsx.OpenRecords(filepath.Join(r.Dir, doneFile), 0o600, '\n')
	if err != nil {
		t.end(j, Failed, "Failed to open checkpoint file: "+err.Error())
		return
	}
	queue := make(chan line)
	var workers sync.WaitGroup
	for range min(s.Concurrency, max(len(pending), 1)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for l := range queue {
				done, ok := t.one(ctx, j, c, s, l)
				if !ok {
					continue
				}
				data, _ := json.Marshal(done)
				j.mu.Lock()
				record.Write(append(data, '\n'))
				t.count(r, totals, done)
				r.Flight--
				j.mu.Unlock()
			}
		}()
	}
	// Periodically flush job progress so other processes see updates; wait for the ticker goroutine before writing final state.
	saving := time.NewTicker(2 * time.Second)
	quit, saved := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(saved)
		for {
			select {
			case <-saving.C:
				j.save()
			case <-quit:
				return
			}
		}
	}()
	for _, l := range pending {
		if ctx.Err() != nil {
			break
		}
		select {
		case queue <- l:
		case <-ctx.Done():
		}
	}
	close(queue)
	workers.Wait()
	saving.Stop()
	close(quit)
	<-saved
	record.Close()
	if ctx.Err() != nil {
		j.mu.Lock()
		why := cmp.Or(j.why, "Compression stopped.")
		r.Flight = 0
		j.mu.Unlock()
		t.end(j, Stopped, why)
		return
	}
	totals.Ended, totals.Seconds = time.Now().Format(microStamp), time.Since(started).Seconds()
	j.mu.Lock()
	r.Totals = totals
	j.mu.Unlock()
	if !r.Dry {
		if err := t.write(j, files, s, totals); err != nil {
			t.end(j, Failed, "Failed to write compressed trajectories: "+err.Error())
			return
		}
	}
	t.report(j, totals)
	t.end(j, Done, "")
}

// count updates job and aggregate counters for a completed trajectory outcome.
func (t *Trajectories) count(r *Job, totals *Aggregate, done outcome) {
	r.Done++
	switch {
	case done.Timeout:
		r.Timeouts++
		r.Failed++
		totals.Failed++
	case done.Failed:
		r.Failed++
		totals.Failed++
	case done.Metrics != nil:
		totals.add(done.Metrics)
		r.Calls += done.Metrics.Calls
		switch {
		case done.Metrics.Compressed, r.Dry && done.Metrics.Region > 0:
			r.Compressed++
		case done.Metrics.Skipped:
			r.Skipped++
		}
	}
}

// one compresses a single trajectory with per-trajectory timeout; returns false if the job was canceled.
func (t *Trajectories) one(ctx context.Context, j *job, c *compressor, s Settings, l line) (outcome, bool) {
	j.mu.Lock()
	j.record.Flight++
	j.mu.Unlock()
	out := outcome{File: filepath.Base(l.file), Line: l.n}
	limit := s.Timeout
	if limit <= 0 {
		limit = time.Hour
	}
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	type result struct {
		entry any
		m     *Metrics
		err   error
	}
	results := make(chan result, 1)
	go func() {
		entry, m, err := c.entry(tctx, l.value, j.record.Dry)
		results <- result{entry, m, err}
	}()
	var res result
	select {
	case res = <-results:
	case <-tctx.Done():
		res.err = tctx.Err()
	}
	switch {
	case ctx.Err() != nil:
		j.mu.Lock()
		j.record.Flight--
		j.mu.Unlock()
		return out, false
	case errors.Is(res.err, context.DeadlineExceeded):
		j.say(fmt.Sprintf("Dropped %s line %d: timed out after %s.", out.File, out.Line, strs.Span(limit)))
		out.Dropped, out.Timeout = true, true
	case res.err != nil:
		j.say(fmt.Sprintf("Left %s line %d unchanged: %v.", out.File, out.Line, res.err))
		out.Failed = true
		out.Entry, _ = jsonx.Encode(l.value)
	default:
		out.Metrics = res.m
		if !j.record.Dry {
			out.Entry, _ = jsonx.Encode(res.entry)
		}
	}
	return out, true
}

// write writes compressed JSONL output files and aggregate metrics.
func (t *Trajectories) write(j *job, files []string, s Settings, totals *Aggregate) error {
	r := j.record
	done := readFinished(r.Dir)
	write := func(file, path string) error {
		var b bytes.Buffer
		lines := done[filepath.Base(file)]
		numbers := make([]int, 0, len(lines))
		for n := range lines {
			numbers = append(numbers, n)
		}
		sort.Ints(numbers)
		for _, n := range numbers {
			if f := lines[n]; !f.Dropped && len(f.Entry) > 0 {
				b.Write(f.Entry)
				b.WriteByte('\n')
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return fsx.Replace(path, b.Bytes(), 0o600)
	}
	metrics := ""
	if r.Folder {
		for _, file := range files {
			if err := write(file, filepath.Join(r.Output, filepath.Base(file))); err != nil {
				return err
			}
		}
		metrics = filepath.Join(r.Output, s.MetricsFile)
	} else {
		if err := write(files[0], r.Output); err != nil {
			return err
		}
		stem := filepath.Base(r.Output)
		if i := strings.LastIndexByte(stem, '.'); i > 0 {
			stem = stem[:i]
		}
		metrics = filepath.Join(filepath.Dir(r.Output), stem+"_metrics.json")
	}
	if !s.Metrics {
		return nil
	}
	data, err := jsonx.Indent(totals.object(), true)
	if err != nil {
		return err
	}
	if err := fsx.Replace(metrics, data, 0o600); err != nil {
		return err
	}
	j.mu.Lock()
	r.MetricsFile = metrics
	j.mu.Unlock()
	j.say("Wrote metrics to " + metrics + ".")
	return nil
}

// report logs the final compression summary statistics.
func (t *Trajectories) report(j *job, a *Aggregate) {
	total := max(a.Total, 1)
	percent := func(n int) string { return strs.Number(rounded(float64(n)/float64(total)*100, 1)) + "%" }
	lines := []string{
		fmt.Sprintf("Trajectories: %d total, %d compressed (%s), %d under budget (%s), %d still over (%s), %d failed.", a.Total, a.Compressed,
			percent(a.Compressed), a.Skipped, percent(a.Skipped), a.OverLimit, percent(a.OverLimit), a.Failed),
		fmt.Sprintf("Tokens: %s before, %s after, %s saved (%s remaining).", strs.Thousands(a.TokensBefore),
			strs.Thousands(a.TokensAfter), strs.Thousands(a.TokensSaved), strs.Number(rounded(share(a.TokensAfter, a.TokensBefore)*100, 1))+"%"),
		fmt.Sprintf("Turns: %s before, %s after, %s removed.", strs.Thousands(a.TurnsBefore), strs.Thousands(a.TurnsAfter),
			strs.Thousands(a.TurnsRemoved)),
		fmt.Sprintf("Summaries: %d requested, %d failed.", a.Calls, a.Errors),
		"Duration: " + strs.Span(time.Duration(a.Seconds*float64(time.Second)).Round(time.Second)) + ".",
	}
	if len(a.Ratios) > 0 {
		ratios, saved := a.Spread()
		ratio := func(f float64) string { return strconv.FormatFloat(f*100, 'f', 2, 64) + "%" }
		lines = append(lines, fmt.Sprintf("Ratios: min %s, max %s, median %s.", ratio(ratios[0]), ratio(ratios[1]), ratio(ratios[2])),
			fmt.Sprintf("Tokens saved: min %s, max %s, median %s.", strs.Thousands(saved[0]), strs.Thousands(saved[1]),
				strs.Thousands(saved[2])))
	}
	for _, line := range lines {
		j.say(line)
	}
}

// end finalizes the job record, logs the final status, and notifies listeners.
func (t *Trajectories) end(j *job, state, why string) {
	j.mu.Lock()
	j.record.State, j.record.Reason, j.record.Ended, j.record.PID = state, why, time.Now(), 0
	j.record.Resume = j.record.Resume && state == Stopped
	told := Ended{Profile: j.cfg.Profile(), State: state, Total: j.record.Total, Compressed: j.record.Compressed}
	if a := j.record.Totals; a != nil {
		told.Saved, told.Seconds = a.TokensSaved, a.Seconds
	}
	j.mu.Unlock()
	if state == Done {
		j.say("Compression finished.")
	} else {
		j.say(why)
	}
	j.save()
	t.mu.Lock()
	ended := t.ended
	t.mu.Unlock()
	if ended != nil {
		ended(told)
	}
}
