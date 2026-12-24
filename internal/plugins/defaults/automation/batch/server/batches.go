package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	batchconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesconfig "github.com/lotekrelay/icebath/v2/internal/trajectories/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Source identifies batch-triggered agent runs in the runner ledger.
const Source = "batch"

// Graceful shutdown timeout for in-flight batch rows.
const stopLimit = 45 * time.Second

// Outcome reports a finished row's profile, terminal state, duration, and token usage to metrics.
type Outcome struct {
	Profile, State string
	Seconds        float64
	Usage          Usage
}

// Batches manages dataset batch runs across profiles, executing rows concurrently, checkpointing progress,
// combining trajectories, and computing tool and reasoning statistics.
type Batches struct {
	config *config.Config
	host   *runner.Runner
	tools  *tools.Registry
	shells *terminal.Terminal
	// trajectories compresses combined batch outputs when enabled.
	trajectories *trajectories.Trajectories

	mu sync.Mutex
	// Service context while running, nil before Start or after shutdown.
	ctx context.Context
	// Active batches keyed by profile and batch name.
	live map[string]*running
	// Tracks active batch goroutines during shutdown.
	group sync.WaitGroup
	// Callback invoked when a row finishes.
	told func(Outcome)
	// wake signals the recovery loop when a batch starts or resumes.
	wake chan struct{}
	// watch registers batch state files with the runner once when Start runs.
	watch sync.Once
	// moves wakes the Watch streams when a batch of this process changes
	moves moves
	// answered holds the answers of the BatchService calls that carried a request ID
	answered answers
}

func New(cfg *config.Config, host *runner.Runner, toolset *tools.Registry, shells *terminal.Terminal, kept *trajectories.Trajectories) *Batches {
	return &Batches{config: cfg, host: host, tools: toolset, shells: shells, trajectories: kept, live: map[string]*running{},
		wake: make(chan struct{}, 1)}
}

func (b *Batches) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Batch"}}
}

// origin builds the runner origin string from batch name, chunk index, and row index.
func origin(name string, number, index int) string {
	return fmt.Sprintf("%s/%d/%d", name, number, index)
}

// TakeUp handles orphaned batch row runs after an unexpected exit, recording the row as stopped so resuming restarts it.
func (b *Batches) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	taking := runner.Taking{Way: runner.TakeFail, Why: "The process running the batch exited before the row finished. It will restart " +
		"when the batch resumes."}
	parts := strings.Split(cut.Record.Origin, "/")
	if cut.Stopping || len(parts) != 3 || !validName(parts[0]) {
		return taking
	}
	number, err := strconv.Atoi(parts[1])
	index, failed := strconv.Atoi(parts[2])
	dir := filepath.Join(Folder(cfg), parts[0])
	if err != nil || failed != nil || !fsx.IsFile(filepath.Join(dir, stateFile)) {
		return taking
	}
	row := Row{Index: index, Batch: number, State: rowStopped, Session: cut.Record.Session, Run: cut.Record.ID, Attempts: 1,
		Error: taking.Why, Started: cut.Record.Started, Ended: time.Now(), Prompt: cut.Request.Text}
	if err := appendRow(dir, row); err != nil {
		log.Warn().Str("batch", parts[0]).Int("row", index).Err(err).Msg("Failed to save interrupted batch row")
	}
	return taking
}

// Service returns the runner service definition for batch execution.
func (b *Batches) Service() runner.Service {
	return runner.Service{Name: "batches", Title: "Batches", About: "Runs the agent over prompt datasets, one run per row",
		Limit: stopLimit}
}

// Poll interval while batches may need automatic recovery.
const sweep = 30 * time.Second

// Start resumes eligible interrupted or halted batches and monitors for recovery until ctx is canceled.
func (b *Batches) Start(ctx context.Context, _ *runner.Runner) error {
	b.watch.Do(func() { b.host.Watch(b.stateFiles) })
	b.mu.Lock()
	b.ctx = ctx
	b.mu.Unlock()
	for b.takeUp(ctx); ctx.Err() == nil; {
		shifted := b.host.Shifted()
		// Only schedule a timer while at least one batch is pending recovery.
		var timer *time.Timer
		var tick <-chan time.Time
		if b.pending() {
			timer = time.NewTimer(sweep)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-b.wake:
		case <-shifted:
			b.takeUp(ctx)
		case <-tick:
			b.takeUp(ctx)
		}
		if timer != nil {
			timer.Stop()
		}
	}
	b.mu.Lock()
	b.ctx = nil
	live := make([]*running, 0, len(b.live))
	for _, r := range b.live {
		live = append(live, r)
	}
	b.mu.Unlock()
	for _, r := range live {
		r.halt("icebath stopped, pausing the batch. It will resume automatically when icebath restarts.")
	}
	b.group.Wait()
	return nil
}

// takeUp resumes batches that stopped due to shutdown or were interrupted while auto-resume is enabled.
func (b *Batches) takeUp(ctx context.Context) {
	for _, name := range b.host.Starting() {
		cfg := b.host.Settings(name)
		for _, record := range records(cfg) {
			if ctx.Err() != nil {
				return
			}
			why := ""
			switch {
			case record.State == Stopped && record.Resume:
				why = "icebath restarted, resuming batch."
			case record.State == Cut && b.takenUp(cfg, record):
				why = "Previous process exited unexpectedly, resuming batch automatically."
			default:
				continue
			}
			if _, err := b.checked(cfg, record.Options); err != nil {
				b.unresumed(record, "Could not resume automatically: "+strs.Full(err.Error()))
				continue
			}
			if _, err := b.resume(cfg, record.Name, why); err != nil {
				log.Warn().Str("profile", name).Str("batch", record.Name).Err(err).Msg("Failed to resume interrupted batch")
			}
		}
	}
}

// stateFiles returns each batch state file and root batch folder for profiles this process owns so external changes wake recovery.
func (b *Batches) stateFiles() []string {
	var files []string
	for _, name := range b.host.Starting() {
		root := Folder(b.host.Settings(name))
		files = append(files, root)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				files = append(files, filepath.Join(root, entry.Name(), stateFile))
			}
		}
	}
	return files
}

// pending reports whether any batch in a managed profile needs recovery or automatic resumption.
func (b *Batches) pending() bool {
	for _, name := range b.host.Starting() {
		cfg := b.host.Settings(name)
		for _, record := range records(cfg) {
			switch {
			case record.State == Cut && b.takenUp(cfg, record),
				record.State == Stopped && record.Resume:
				return true
			}
		}
	}
	return false
}

// takenUp reports whether auto-recovery is enabled and the batch had recent activity within the configured window.
func (b *Batches) takenUp(cfg *config.Config, record *Record) bool {
	if !cfg.GetBool(runnerconfig.TakeUp) {
		return false
	}
	within := cfg.GetDuration(runnerconfig.TakeUpWithin)
	return within <= 0 || time.Since(moved(record.Folder)) <= within
}

// unresumed marks a batch that could not auto-resume as Failed if no other process modified it.
func (b *Batches) unresumed(record *Record, why string) {
	release, ok, err := fsx.TryLock(filepath.Join(record.Folder, lockFile))
	if err != nil || !ok {
		return
	}
	defer release()
	data, err := os.ReadFile(filepath.Join(record.Folder, stateFile))
	var kept Record
	if err != nil || json.Unmarshal(data, &kept) != nil || !kept.Started.Equal(record.Started) || kept.PID != record.PID {
		return
	}
	kept.Folder, kept.State, kept.Reason, kept.Resume, kept.PID = record.Folder, Failed, why, false, 0
	if kept.Ended.IsZero() {
		kept.Ended = moved(record.Folder)
	}
	if err := writeRecord(&kept); err != nil {
		log.Warn().Str("batch", record.Name).Err(err).Msg("Failed to save automatic resume failure reason")
	}
}

// Telling registers a callback invoked whenever a batch row finishes.
func (b *Batches) Telling(tell func(Outcome)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.told = tell
}

// Going returns the count of active batches and running rows in this process.
func (b *Batches) Going() (batches, rows int) {
	b.mu.Lock()
	live := make([]*running, 0, len(b.live))
	for _, r := range b.live {
		live = append(live, r)
	}
	b.mu.Unlock()
	for _, r := range live {
		r.mu.Lock()
		rows += len(r.rows)
		r.mu.Unlock()
	}
	return len(live), rows
}

// Refusals the batch service reports with their own Connect codes: Unavailable for ErrDown and NotFound for ErrNoBatch.
var (
	ErrDown    = errors.New("Batches service is not running, so the batch could not start. Start it with /services up batches.")
	ErrNoBatch = errors.New("Batch not found. List batches with /batch list.")
)

// stateError refuses a request because of the state the batch is in, such as continuing one that runs or is complete, which an RPC
// reports as FailedPrecondition.
type stateError string

func (e stateError) Error() string { return string(e) }

// takenError refuses to start a batch under a name another batch has, which an RPC reports as AlreadyExists.
type takenError string

func (e takenError) Error() string { return string(e) }

// Conflicts reports whether err refuses a request because of the state the batch is in or because another batch has the name, rather
// than because of what the request asked.
func Conflicts(err error) bool {
	_, state := errors.AsType[stateError](err)
	_, taken := errors.AsType[takenError](err)
	return state || taken
}

// Here reports whether the named batch runs in this process.
func (b *Batches) Here(cfg *config.Config, name string) bool {
	return b.going(cfg.Profile(), strings.TrimSpace(name)) != nil
}

// Batch actions a client can offer for a batch, each named after the RPC that performs it.
const (
	ActionStop     = "stop"
	ActionContinue = "continue"
	ActionRemove   = "remove"
)

// Continues reports whether Continue accepts the batch: one that is not running and has rows left to run, so a batch that finished
// with no failed rows is complete.
func Continues(record *Record) bool {
	return record.State != Running && (record.State != Done || record.Failed > 0)
}

// Actions lists what can be done to the batch at the moment, here saying whether it runs in this process: stop while it runs here,
// continue while Continues accepts it, and remove unless it runs in another process, which alone can stop it.
func Actions(record *Record, here bool) []string {
	out := []string{}
	if record.State == Running && here {
		out = append(out, ActionStop)
	}
	if Continues(record) {
		out = append(out, ActionContinue)
	}
	if record.State != Running || here {
		out = append(out, ActionRemove)
	}
	return out
}

// running tracks an active batch execution within this process.
type running struct {
	cfg    *config.Config
	record *Record
	cancel context.CancelFunc
	// Closed when batch execution finishes.
	over chan struct{}

	mu sync.Mutex
	// Active rows indexed by dataset position.
	rows map[int]*Row
	// Stop reason, empty while running normally.
	why string
	log *logx.LineWriter
	// Cumulative statistics for the current run.
	tools     *toolStats
	reasoning reasoningStats
	// Container image preparation guards keyed by image name.
	images map[string]*readying
	// Deduplicates repeated warning messages in the batch log.
	warned map[string]bool
	// Callback invoked when a row finishes.
	told func(Outcome)
	// moves is the Batches broadcast told each time the batch's record or active rows change
	moves *moves
}

// readying ensures each container image is prepared at most once per batch run.
type readying struct {
	once sync.Once
	err  error
}

// stop cancels the batch with a user-visible reason.
func (r *running) stop(why string) {
	r.mu.Lock()
	if r.why == "" {
		r.why = why
	}
	r.mu.Unlock()
	r.cancel()
}

// halt cancels the batch on shutdown and marks it for automatic resume unless already stopped.
func (r *running) halt(why string) {
	r.mu.Lock()
	if r.why == "" {
		r.why, r.record.Resume = why, true
	}
	r.mu.Unlock()
	r.cancel()
}

// say appends a single line to the batch log.
func (r *running) say(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.log != nil {
		r.log.Write([]byte(strs.Line(text) + "\n"))
	}
}

// warn logs a warning message at most once per batch run.
func (r *running) warn(text string) {
	r.mu.Lock()
	seen := r.warned[text]
	r.warned[text] = true
	r.mu.Unlock()
	if !seen {
		r.say(text)
	}
}

// save persists the current batch record to disk and tells the Watch streams.
func (r *running) save() {
	r.mu.Lock()
	record := *r.record
	r.mu.Unlock()
	if err := writeRecord(&record); err != nil {
		r.say("Could not save batch record: " + err.Error())
	}
	r.moves.tell()
}

// key builds the live map key from profile and batch name.
func key(owner, name string) string {
	return owner + "/" + name
}

// going returns the active batch execution for owner and name, or nil if not running here.
func (b *Batches) going(owner, name string) *running {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.live[key(owner, name)]
}

// Defaults returns batch options populated from profile configuration.
func Defaults(cfg *config.Config) Options {
	distribution := cmp.Or(strings.TrimSpace(cfg.GetString(batchconfig.Distribution)), batchconfig.DefaultDistribution)
	return Options{Size: cfg.GetInt(batchconfig.Size), Workers: cfg.GetInt(batchconfig.Workers), Distribution: distribution,
		Turns: cfg.GetInt(batchconfig.Turns), Timeout: int(cfg.GetDuration(batchconfig.Limit) / time.Second),
		Retries: cfg.GetInt(batchconfig.Retries), Reasoning: cfg.GetBool(batchconfig.Reasoning), Compress: cfg.GetBool(batchconfig.Compress),
		Speed: strings.TrimSpace(cfg.GetString(batchconfig.Speed))}
}

// speedWord validates and normalizes a static provider speed tier name.
func speedWord(word string) (string, bool) {
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		return word, false
	}
	return provider.TierWord(tier), true
}

// checked fills omitted options from defaults, validates fields, and resolves readable dataset and prefill paths.
func (b *Batches) checked(cfg *config.Config, given Options) (Options, error) {
	o := given
	defaults := Defaults(cfg)
	o.Name = strings.TrimSpace(o.Name)
	folders, refused := toolsconfig.JobFolders(o.Writable)
	if refused != nil {
		return Options{}, refused
	}
	o.Writable = folders
	if o.Size <= 0 {
		o.Size = defaults.Size
	}
	if o.Workers <= 0 {
		o.Workers = defaults.Workers
	}
	if o.Distribution = strings.TrimSpace(o.Distribution); o.Distribution == "" {
		o.Distribution = defaults.Distribution
	}
	if o.Turns <= 0 {
		o.Turns = defaults.Turns
	}
	if o.Timeout <= 0 {
		o.Timeout = defaults.Timeout
	}
	o.Effort = strings.ToLower(strings.TrimSpace(o.Effort))
	if o.Speed = strings.TrimSpace(o.Speed); o.Speed == "" {
		o.Speed = defaults.Speed
	}
	speed, known := speedWord(o.Speed)
	o.Speed = speed
	switch {
	case !validName(o.Name):
		return o, fmt.Errorf("%q is not a valid batch name. Use up to 64 letters, digits, dots, dashes, and underscores, starting with a letter "+
			"or digit.", o.Name)
	case strings.TrimSpace(o.Dataset) == "":
		return o, errors.New("Batch requires a dataset: a JSONL file with a prompt object on each line.")
	case o.Size < 1:
		return o, errors.New("Batch size must be at least 1 row.")
	case o.Workers < 1:
		return o, errors.New("Batch requires at least 1 worker.")
	case o.Retries < 0:
		return o, errors.New("Retries cannot be negative.")
	case o.Samples < 0:
		return o, errors.New("Samples cannot be negative.")
	case o.Effort != "" && !slices.Contains(provider.Ladder, o.Effort):
		return o, fmt.Errorf("Reasoning effort must be one of %s.", strs.Or(provider.Ladder))
	case !known:
		return o, fmt.Errorf("%q is not a valid speed. Use normal, slow, fast, or ultrafast.", o.Speed)
	}
	if !o.Restricted {
		if _, ok := lookup(cfg, o.Distribution); !ok {
			names := []string{}
			for _, d := range Distributions(cfg) {
				names = append(names, d.Name)
			}
			return o, fmt.Errorf("Distribution %s not found. Choose %s.", o.Distribution, strs.Or(names))
		}
	}
	var err error
	if o.Dataset, err = b.readable(cfg, o.Dataset, "dataset"); err != nil {
		return o, err
	}
	if strings.TrimSpace(o.Prefill) != "" {
		if o.Prefill, err = b.readable(cfg, o.Prefill, "prefill messages file"); err != nil {
			return o, err
		}
	}
	return o, nil
}

// readable resolves path relative to the profile folder and verifies that it exists and is readable.
func (b *Batches) readable(cfg *config.Config, path, what string) (string, error) {
	path = fsx.ExpandHome(strings.TrimSpace(path))
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.ProfileDir(cfg.Profile()), path)
	}
	path = filepath.Clean(path)
	if refusal := b.host.Unreadable(cfg, path); refusal != "" {
		return "", errors.New(refusal)
	}
	if !fsx.IsFile(path) {
		return "", fmt.Errorf("Missing %s: %s.", what, path)
	}
	return path, nil
}

// Unused generates an unused batch name from stem (such as a dataset stem), appending -2, -3, etc. on collision.
func (b *Batches) Unused(cfg *config.Config, stem string) string {
	stem = strings.Trim(strings.Map(func(r rune) rune {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return r
		}
		return '-'
	}, stem), ".-_")
	stem = cmp.Or(strs.Head(stem, 56), "batch")
	name := stem
	for n := 2; fsx.Exists(filepath.Join(Folder(cfg), name)); n++ {
		name = fmt.Sprintf("%s-%d", stem, n)
	}
	return name
}

// Begin validates options, creates the batch directory, and starts executing the dataset.
func (b *Batches) Begin(cfg *config.Config, given Options) (*Record, error) {
	if why := b.host.Held(cfg.Profile()); why != "" {
		return nil, errors.New(why)
	}
	o, err := b.checked(cfg, given)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(Folder(cfg), o.Name)
	if fsx.Exists(filepath.Join(dir, stateFile)) {
		return nil, takenError(fmt.Sprintf("Batch %s already exists. Continue it with /batch continue %s, or remove it and start again.",
			o.Name, o.Name))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("Could not create batch folder: %v.", err)
	}
	record := &Record{Options: o, State: Running, Started: time.Now(), PID: os.Getpid(), Folder: dir}
	if err := b.spawn(cfg, record, false, ""); err != nil {
		return nil, err
	}
	return b.Record(cfg, o.Name)
}

// Continue resumes a stopped, failed, or interrupted batch, skipping completed rows and retrying failed rows.
func (b *Batches) Continue(cfg *config.Config, name string) (*Record, error) {
	if why := b.host.Held(cfg.Profile()); why != "" {
		return nil, errors.New(why)
	}
	return b.resume(cfg, name, "")
}

// Holds reports why profile has active batch work in progress, or empty when idle.
func (b *Batches) Holds(profile string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.live {
		if r.cfg.Profile() == profile {
			return fmt.Sprintf("The profile has an active batch run, %s. Stop it with /batch stop %s, or wait for it to finish.",
				r.record.Name, r.record.Name)
		}
	}
	return ""
}

// StopProfile halts all active batches belonging to profile for automatic resume and waits for them to finish.
func (b *Batches) StopProfile(profile string) error {
	b.mu.Lock()
	var live []*running
	for _, r := range b.live {
		if r.cfg.Profile() == profile {
			live = append(live, r)
		}
	}
	b.mu.Unlock()
	if len(live) == 0 {
		return nil
	}
	for _, r := range live {
		r.halt("The profile stopped, pausing the batch. It will resume automatically when the profile runs again.")
	}
	wait := time.NewTimer(stopLimit)
	defer wait.Stop()
	for _, r := range live {
		select {
		case <-r.over:
		case <-wait.C:
			return fmt.Errorf("Batch %s did not stop in time before the profile changed. Stop it with /batch stop %s and try again.",
				r.record.Name, r.record.Name)
		}
	}
	return nil
}

// waitUnpaused blocks while profile is paused until resumed or ctx is canceled.
func (b *Batches) waitUnpaused(ctx context.Context, profile string) bool {
	for b.host.Held(profile) != "" {
		shifted := b.host.Shifted()
		if b.host.Held(profile) == "" {
			break
		}
		select {
		case <-ctx.Done():
			return false
		case <-shifted:
		}
	}
	return ctx.Err() == nil
}

// resume reloads and restarts an inactive batch, logging why if resumed automatically.
func (b *Batches) resume(cfg *config.Config, name, why string) (*Record, error) {
	// Begin accepts only a name that validName passes, so any other name means a batch that does not exist. Checking the name here also
	// keeps a path, which a URL can carry in the name as an escaped slash, from reaching a folder outside the profile's batches.
	name = strings.TrimSpace(name)
	if !validName(name) {
		return nil, ErrNoBatch
	}
	dir := filepath.Join(Folder(cfg), name)
	record, err := readRecord(dir)
	if err != nil {
		return nil, ErrNoBatch
	}
	if record.State == Running {
		return nil, stateError(fmt.Sprintf("Batch %s is already running.", record.Name))
	}
	// A run starts every count again from the rows it runs, so continuing a batch with nothing left to run would wipe its results.
	if !Continues(record) {
		return nil, stateError(fmt.Sprintf("Batch %s is complete. Remove it or start another.", record.Name))
	}
	if record.Options, err = b.checked(cfg, record.Options); err != nil {
		return nil, err
	}
	record.State, record.Reason, record.Started, record.Ended, record.PID = Running, "", time.Now(), time.Time{}, os.Getpid()
	record.Done, record.Discarded, record.Failed, record.Skipped, record.BatchesDone, record.Usage = 0, 0, 0, 0, 0, Usage{}
	record.Resume = false
	if err := b.spawn(cfg, record, true, why); err != nil {
		return nil, err
	}
	return b.Record(cfg, record.Name)
}

// spawn acquires the batch lock, saves the record, and starts background execution.
func (b *Batches) spawn(cfg *config.Config, record *Record, resume bool, why string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx == nil {
		return ErrDown
	}
	k := key(cfg.Profile(), record.Name)
	if b.live[k] != nil {
		return stateError(fmt.Sprintf("Batch %s is already running.", record.Name))
	}
	release, ok, err := fsx.TryLock(filepath.Join(record.Folder, lockFile))
	if err != nil {
		return fmt.Errorf("Could not lock batch folder: %v.", err)
	}
	if !ok {
		return stateError(fmt.Sprintf("Another icebath process on this host is running batch %s.", record.Name))
	}
	if err := writeRecord(record); err != nil {
		release()
		return fmt.Errorf("Could not save batch record: %v.", err)
	}
	ctx, cancel := context.WithCancel(b.ctx)
	r := &running{cfg: cfg, record: record, cancel: cancel, over: make(chan struct{}), rows: map[int]*Row{}, tools: newToolStats(),
		images: map[string]*readying{}, warned: map[string]bool{}, told: b.told, log: logs.Lines(cfg, filepath.Join(record.Folder, logFile), true),
		moves: &b.moves}
	b.live[k] = r
	b.moves.tell()
	select {
	case b.wake <- struct{}{}:
	default:
	}
	b.group.Add(1)
	go func() {
		defer b.group.Done()
		defer close(r.over)
		// The Watch streams are told once the batch left the live set and its lock is released, so they read it from its folder.
		defer b.moves.tell()
		defer release()
		defer func() {
			b.mu.Lock()
			delete(b.live, k)
			b.mu.Unlock()
			r.mu.Lock()
			r.log.Close()
			r.log = nil
			r.mu.Unlock()
		}()
		if why != "" {
			r.say(why)
		}
		b.run(ctx, r, resume)
	}()
	return nil
}

// Stop cancels a running batch in this process, preserving completed rows, and returns a status message.
func (b *Batches) Stop(cfg *config.Config, name string) (string, error) {
	// Only a valid name gives a batch folder, as in resume.
	name = strings.TrimSpace(name)
	if !validName(name) {
		return "", ErrNoBatch
	}
	r := b.going(cfg.Profile(), name)
	if r == nil {
		record, err := readRecord(filepath.Join(Folder(cfg), name))
		if err != nil {
			return "", ErrNoBatch
		}
		if record.State == Running {
			return "", stateError(fmt.Sprintf("Batch %s is running in another icebath process on this host. Stop it there.", record.Name))
		}
		return "Batch " + record.Name + " is not running.", nil
	}
	r.stop("Stopped by user.")
	select {
	case <-r.over:
	case <-time.After(stopLimit):
		return "Batch " + r.record.Name + " is stopping after active rows finish.", nil
	}
	return "Stopped batch " + r.record.Name + ". Continue it to run remaining rows.", nil
}

// Remove stops the batch if active, then deletes its folder and associated row sessions.
func (b *Batches) Remove(ctx context.Context, cfg *config.Config, name string) (string, error) {
	// Only a valid name gives a batch folder, as in resume, so the folder this removes is always one inside the profile's batches.
	name = strings.TrimSpace(name)
	if !validName(name) {
		return "", ErrNoBatch
	}
	if r := b.going(cfg.Profile(), name); r != nil {
		r.stop("Removed by user.")
		<-r.over
	}
	dir := filepath.Join(Folder(cfg), name)
	record, err := readRecord(dir)
	if err != nil {
		return "", ErrNoBatch
	}
	if record.State == Running {
		return "", stateError(fmt.Sprintf("Batch %s is running in another icebath process on this host. Stop it there first.",
			record.Name))
	}
	deleted := 0
	if store, err := b.host.Store(cfg); err == nil {
		for _, session := range rowSessions(dir) {
			if ids, err := store.Delete(ctx, session); err == nil {
				deleted += len(ids)
			}
		}
	}
	err = os.RemoveAll(dir)
	b.moves.tell()
	if err != nil {
		return "", fmt.Errorf("Could not remove batch folder: %v.", err)
	}
	return fmt.Sprintf("Removed batch %s and %s from its rows.", record.Name, strs.Count(deleted, "session")), nil
}

// Record returns the named batch record, preferring live in-memory state when active.
func (b *Batches) Record(cfg *config.Config, name string) (*Record, error) {
	// Only a valid name gives a batch folder, as in resume. Rows reads through Record.
	name = strings.TrimSpace(name)
	if !validName(name) {
		return nil, ErrNoBatch
	}
	if r := b.going(cfg.Profile(), name); r != nil {
		r.mu.Lock()
		record := *r.record
		r.mu.Unlock()
		return &record, nil
	}
	record, err := readRecord(filepath.Join(Folder(cfg), name))
	if err != nil {
		return nil, ErrNoBatch
	}
	return b.withCompressed(cfg, record), nil
}

// Records returns all batch records for the profile, newest first, merging live state for active batches.
func (b *Batches) Records(cfg *config.Config) []*Record {
	out := records(cfg)
	for i, record := range out {
		if r := b.going(cfg.Profile(), record.Name); r != nil {
			r.mu.Lock()
			copied := *r.record
			r.mu.Unlock()
			out[i] = &copied
			continue
		}
		out[i] = b.withCompressed(cfg, record)
	}
	return out
}

// Running returns a snapshot of currently executing rows for the named batch, keyed by dataset index.
func (b *Batches) Running(cfg *config.Config, name string) map[int]Row {
	out := map[int]Row{}
	if r := b.going(cfg.Profile(), name); r != nil {
		r.mu.Lock()
		for index, row := range r.rows {
			out[index] = *row
		}
		r.mu.Unlock()
	}
	return out
}

// Rows returns paginated row results merged with active rows, optionally filtered by state, plus total matching count.
func (b *Batches) Rows(cfg *config.Config, name, state string, offset, limit int) ([]Row, int, error) {
	record, err := b.Record(cfg, name)
	if err != nil {
		return nil, 0, err
	}
	rows := readRows(record.Folder)
	for index, row := range b.Running(cfg, record.Name) {
		rows[index] = row
	}
	var out []Row
	for _, row := range rows {
		if state == "" || row.State == state {
			out = append(out, row)
		}
	}
	slices.SortFunc(out, func(a, b Row) int { return a.Index - b.Index })
	total := len(out)
	if offset > len(out) {
		offset = len(out)
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, total, nil
}

// Statistics returns live or persisted statistics for a batch, or false if unavailable.
func (b *Batches) Statistics(cfg *config.Config, record *Record) (Stats, bool) {
	if r := b.going(cfg.Profile(), record.Name); r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		out := statsOf(r.tools, r.reasoning)
		out.Discarded, out.Seconds, out.Usage = r.record.Discarded, time.Since(r.record.Started).Seconds(), r.record.Usage
		return out, true
	}
	return readStatistics(record.Folder)
}

// Log returns the trailing lines from the batch log up to the configured line limit.
func (b *Batches) Log(cfg *config.Config, record *Record) []string {
	return tailLog(record.Folder, cfg.GetInt(batchconfig.Lines))
}

// names returns all registered tool names sorted alphabetically, along with a lookup set.
func (b *Batches) names() ([]string, map[string]bool) {
	known := map[string]bool{}
	var all []string
	for _, def := range b.tools.Tools() {
		if !known[def.Name] {
			known[def.Name] = true
			all = append(all, def.Name)
		}
	}
	slices.Sort(all)
	return all, known
}

// task represents a chunk of dataset entries assigned to a worker.
type task struct {
	number  int
	entries []entry
}

// run executes a batch dataset across worker goroutines, checkpoints completed chunks, combines trajectories, and writes statistics.
func (b *Batches) run(ctx context.Context, r *running, resume bool) {
	o, dir := r.record.Options, r.record.Folder
	started := time.Now()
	r.say(fmt.Sprintf("Starting batch %s on %s.", o.Name, o.Dataset))
	entries, err := loadDataset(o.Dataset, r.say)
	if err != nil {
		b.end(r, Failed, err.Error())
		return
	}
	if o.Samples > 0 && o.Samples < len(entries) {
		r.say(fmt.Sprintf("Using the first %d of %d dataset rows (Samples).", o.Samples, len(entries)))
		entries = entries[:o.Samples]
	}
	remaining := entries
	if resume {
		completed := completedPrompts(dir, r.say)
		if len(completed) > 0 {
			r.say(fmt.Sprintf("Found %s already completed by prompt.", strs.Count(len(completed), "row")))
			remaining = nil
			for _, e := range entries {
				if !e.done(completed) {
					remaining = append(remaining, e)
				}
			}
		}
	}
	cp, warnings := readCheckpoint(dir, o.Name)
	for _, warning := range warnings {
		r.say(warning)
	}
	if dropped := cp.unwritten(dir, remaining); dropped > 0 {
		r.say(fmt.Sprintf("The checkpoint lists %s as completed whose lines are not in the batch files. They run again.",
			strs.Count(dropped, "row")))
	}
	batches := chunk(remaining, o.Size)
	r.mu.Lock()
	r.record.Total, r.record.Batches, r.record.Skipped = len(entries), len(batches), len(entries)-len(remaining)
	r.mu.Unlock()
	r.save()
	how := "toolsets sampled from distribution " + o.Distribution
	if o.Restricted {
		how = "toolsets " + strs.And(o.Toolsets)
		if len(o.Toolsets) == 0 {
			how = "no tools"
		}
	}
	switch {
	case len(remaining) == 0:
		r.say("All dataset rows are already completed.")
	case resume:
		r.say(fmt.Sprintf("Resuming %s of %d: %s of up to %d rows, %d workers, using %s.", strs.Count(len(remaining), "row"),
			len(entries), strs.Count(len(batches), "batch"), o.Size, o.Workers, how))
	default:
		r.say(fmt.Sprintf("Dataset contains %s: %s of up to %d rows, %d workers, using %s.", strs.Count(len(entries), "row"),
			strs.Count(len(batches), "batch"), o.Size, o.Workers, how))
	}
	all, known := b.names()
	// Toolsets, composites, and individual tools known to the profile for distribution sampling.
	sets := b.tools.Sets(r.cfg)
	tasks := make(chan task)
	var workers sync.WaitGroup
	seed := time.Now().UnixNano()
	for n := range o.Workers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			rng := rand.New(rand.NewSource(seed + int64(n)*7919))
			for t := range tasks {
				if ctx.Err() != nil {
					continue
				}
				b.batch(ctx, r, cp, t, rng, sets, all)
			}
		}()
	}
	for i, group := range batches {
		select {
		case tasks <- task{number: i, entries: group}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(tasks)
	workers.Wait()
	r.mu.Lock()
	err = cp.write(dir)
	r.mu.Unlock()
	if err != nil {
		r.say("Could not write checkpoint: " + err.Error())
	}
	kept, files, err := combine(dir, known, r.say)
	if err != nil {
		b.end(r, Failed, "Could not combine batch files: "+err.Error())
		return
	}
	r.mu.Lock()
	r.record.Trajectories = filepath.Join(dir, combinedFile)
	r.mu.Unlock()
	if err := b.statistics(r, started); err != nil {
		r.say("Could not write statistics: " + err.Error())
	}
	b.summary(r, kept, files, started)
	if ctx.Err() != nil {
		r.mu.Lock()
		why := cmp.Or(r.why, "Batch stopped.")
		r.mu.Unlock()
		b.end(r, Stopped, why)
		return
	}
	if o.Compress {
		if !b.waitUnpaused(ctx, r.cfg.Profile()) {
			r.mu.Lock()
			why := cmp.Or(r.why, "Batch stopped before trajectory compression.")
			r.mu.Unlock()
			b.end(r, Stopped, why)
			return
		}
		b.compress(ctx, r)
		if ctx.Err() != nil {
			r.mu.Lock()
			why := cmp.Or(r.why, "Batch stopped during trajectory compression.")
			r.mu.Unlock()
			b.end(r, Stopped, why)
			return
		}
	}
	b.end(r, Done, "")
}

// compress compresses the combined batch trajectories to the configured token budget, logging the result.
func (b *Batches) compress(ctx context.Context, r *running) {
	if b.trajectories == nil {
		r.say("Trajectory compression is unavailable, so batch trajectories were not compressed.")
		return
	}
	r.mu.Lock()
	path, id, was := r.record.Trajectories, r.record.Compression, r.record.Digest
	r.mu.Unlock()
	digest, _ := fsx.Digest(path)
	// Resume an existing compression job if the combined file digest is unchanged.
	var job *trajectories.Job
	var err error
	if id != "" && digest != "" && digest == was && b.trajectories.Exists(r.cfg, id) {
		r.say("Resuming trajectory compression " + id + ".")
		job, err = b.trajectories.Follow(ctx, r.cfg, id)
	} else {
		var started *trajectories.Job
		r.say("Compressing batch trajectories to the Trajectories token budget.")
		if started, err = b.trajectories.Begin(ctx, r.cfg, trajectories.Options{Input: path}); err == nil {
			r.mu.Lock()
			r.record.Compression, r.record.Digest, r.record.Compressed = started.ID, digest, ""
			r.mu.Unlock()
			r.save()
			job, err = b.trajectories.Follow(ctx, r.cfg, started.ID)
		}
	}
	switch {
	case err != nil && ctx.Err() != nil:
		r.say("Batch stopped before trajectory compression finished. Compression will run when the batch resumes.")
	case err != nil:
		r.say("Could not compress batch trajectories: " + strs.Full(err.Error()))
	case job.State != trajectories.Done:
		r.say("Trajectory compression " + job.ID + " ended " + job.State + ": " + strs.Full(job.Reason))
	default:
		r.mu.Lock()
		r.record.Compressed = job.Output
		r.mu.Unlock()
		r.say(fmt.Sprintf("Compressed %d of %d trajectories into %s (%s).", job.Compressed, job.Total, job.Output, job.ID))
	}
}

// withCompressed populates Compressed if the referenced compression job completed asynchronously.
func (b *Batches) withCompressed(cfg *config.Config, record *Record) *Record {
	if record.Compressed != "" || record.Compression == "" || b.trajectories == nil {
		return record
	}
	if job, err := b.trajectories.Job(cfg, record.Compression); err == nil && job.State == trajectories.Done && !job.Dry {
		record.Compressed = job.Output
	}
	return record
}

// chunk splits entries into slices of at most size elements.
func chunk(entries []entry, size int) [][]entry {
	var out [][]entry
	for start := 0; start < len(entries); start += size {
		out = append(out, entries[start:min(start+size, len(entries))])
	}
	return out
}

// end records the terminal state and reason for the batch and persists it.
func (b *Batches) end(r *running, state, why string) {
	r.mu.Lock()
	r.record.State, r.record.Reason, r.record.Ended, r.record.PID = state, why, time.Now(), 0
	r.record.Resume = r.record.Resume && state == Stopped
	failed := r.record.Failed
	r.mu.Unlock()
	switch state {
	case Done:
		if failed > 0 {
			r.say(fmt.Sprintf("Batch finished. %s failed. Continue the batch to retry them.", strs.Count(failed, "row")))
		} else {
			r.say("Batch finished.")
		}
	default:
		r.say(why)
	}
	r.save()
}

// batch executes one chunk of rows sequentially and writes a checkpoint on completion.
func (b *Batches) batch(ctx context.Context, r *running, cp *checkpoint, t task, rng *rand.Rand, sets *tools.Sets, all []string) {
	var pending []entry
	r.mu.Lock()
	for _, e := range t.entries {
		if !cp.completed[e.index] {
			pending = append(pending, e)
		}
	}
	r.mu.Unlock()
	skipped := len(t.entries) - len(pending)
	if len(pending) == 0 {
		r.say(fmt.Sprintf("Batch %d is already complete.", t.number))
		r.mu.Lock()
		r.record.BatchesDone++
		r.mu.Unlock()
		return
	}
	r.say(fmt.Sprintf("Batch %d: running %s (%d already done).", t.number, strs.Count(len(pending), "row"), skipped))
	discarded := 0
	var completed []int
	for _, e := range pending {
		if ctx.Err() != nil {
			return
		}
		row := b.row(ctx, r, t.number, e, rng, sets, all)
		switch row.State {
		case rowDiscarded:
			discarded++
			completed = append(completed, e.index)
		case rowDone:
			completed = append(completed, e.index)
		}
	}
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	err := cp.record(r.record.Folder, t.number, len(pending), skipped, discarded, completed)
	r.record.BatchesDone++
	r.mu.Unlock()
	if err != nil {
		r.say("Could not write checkpoint: " + err.Error())
	}
	r.save()
	r.say(fmt.Sprintf("Batch %d finished: %s of %d completed.", t.number, strs.Count(len(completed), "row"), len(pending)))
}

// row executes a single dataset row with configured retries and records its outcome.
func (b *Batches) row(ctx context.Context, r *running, number int, e entry, rng *rand.Rand, sets *tools.Sets, all []string) Row {
	row := &Row{Index: e.index, Batch: number, State: rowRunning, Started: time.Now(), Prompt: promptText(e.row)}
	r.mu.Lock()
	r.rows[e.index] = row
	attempts := 1 + r.record.Retries
	r.mu.Unlock()
	r.moves.tell()
	for attempt := 1; ; attempt++ {
		if !b.waitUnpaused(ctx, r.cfg.Profile()) {
			r.mu.Lock()
			row.State, row.Error = rowStopped, "Batch stopped while paused."
			r.mu.Unlock()
			break
		}
		r.mu.Lock()
		if row.Session != "" {
			row.Tried, row.Session = append(row.Tried, row.Session), ""
		}
		row.Attempts, row.State, row.Error = attempt, rowRunning, ""
		r.mu.Unlock()
		// A pause-interrupted attempt does not count against the retry budget.
		if b.attempt(ctx, r, number, e, rng, sets, all, row) && ctx.Err() == nil {
			r.say(fmt.Sprintf("Row %d was interrupted by a pause and will restart when resumed.", e.index))
			attempt--
			continue
		}
		if row.State != rowFailed || attempt >= attempts || ctx.Err() != nil {
			break
		}
		r.say(fmt.Sprintf("Row %d failed, retrying (attempt %d of %d): %s", e.index, attempt+1, attempts, row.Error))
	}
	r.mu.Lock()
	row.Ended = time.Now()
	delete(r.rows, e.index)
	switch row.State {
	case rowDone:
		r.record.Done++
	case rowDiscarded:
		r.record.Discarded++
	case rowFailed:
		r.record.Failed++
	}
	r.record.Usage.add(row.Usage)
	ended, told := *row, r.told
	r.mu.Unlock()
	if err := appendRow(r.record.Folder, ended); err != nil {
		r.say("Could not save row " + fmt.Sprint(e.index) + " result: " + err.Error())
	}
	switch ended.State {
	case rowDone:
		state := "done"
		if ended.Partial {
			state = "done (reached model call limit)"
		}
		r.say(fmt.Sprintf("Row %d %s.", e.index, state))
	case rowDiscarded:
		r.say(fmt.Sprintf("Row %d discarded: %s", e.index, ended.Error))
	case rowFailed:
		r.say(fmt.Sprintf("Row %d failed (retry by continuing the batch): %s", e.index, ended.Error))
	}
	r.save()
	if told != nil {
		told(Outcome{Profile: r.cfg.Profile(), State: ended.State, Seconds: ended.Ended.Sub(ended.Started).Seconds(), Usage: ended.Usage})
	}
	return ended
}

// failRow marks row as failed with the normalized error reason.
func failRow(r *running, row *Row, reason string) {
	r.mu.Lock()
	row.State, row.Error = rowFailed, strs.Full(reason)
	r.mu.Unlock()
}

// attempt runs one unattended hidden-session attempt for a row, returning true if interrupted by a pause.
func (b *Batches) attempt(ctx context.Context, r *running, number int, e entry, rng *rand.Rand, sets *tools.Sets, all []string,
	row *Row) bool {
	cfg, o := r.cfg, r.record.Options
	text, media, err := e.prompt(ctx, cfg)
	if err != nil {
		failRow(r, row, err.Error())
		return false
	}
	if strings.TrimSpace(text) == "" {
		failRow(r, row, "Row prompt is empty.")
		return false
	}
	given := e.toolsets()
	switch {
	case given != nil:
	case o.Restricted:
		given = slices.Clone(o.Toolsets)
	default:
		d, ok := lookup(cfg, o.Distribution)
		if !ok {
			failRow(r, row, "Distribution "+o.Distribution+" not found.")
			return false
		}
		var warnings []string
		given, warnings = d.sample(rng, sets.Known)
		for _, warning := range warnings {
			r.warn(warning)
		}
	}
	if given == nil {
		given = []string{}
	}
	r.mu.Lock()
	row.Toolsets = given
	r.mu.Unlock()
	// Disable automatic trajectory saving because the batch writes its own combined trajectory file.
	settings := map[string]any{trajectoriesconfig.Save: false}
	maps.Copy(settings, toolsconfig.JobSettings(o.Writable))
	if image := e.image(); image != "" {
		key, err := b.image(ctx, r, image)
		if err != nil {
			failRow(r, row, err.Error())
			return false
		}
		if key != "" {
			// Isolate each row in an ephemeral container so rows do not share state.
			settings[key] = image
			settings[terminalconfig.ContainerPersistent] = false
		}
	}
	dir := e.folder(o.Dataset)
	if dir != "" && !fsx.IsDir(dir) {
		failRow(r, row, "Row working directory "+dir+" does not exist.")
		return false
	}
	// Rows in a chat-started batch only run while the initiator still has access in that chat.
	if why := b.host.Refuses(ctx, cfg, o.Asked, o.By); why != "" {
		failRow(r, row, "The row did not run. "+why)
		return false
	}
	instructions := strings.TrimSpace(strings.Join([]string{o.Instructions, e.text("system_prompt")}, "\n\n"))
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: origin(o.Name, number, e.index),
		Title: fmt.Sprintf("%s #%d", o.Name, e.index), Directory: dir, Text: text, Media: media, Author: o.By, Asked: o.Asked,
		Instructions: instructions,
		Prefill:      o.Prefill, Provider: o.Provider, Model: o.Model, Effort: o.Effort, Speed: o.Speed, Toolsets: given, Restricted: true,
		Settings: settings, Steps: o.Turns, Unattended: true, Finite: true, Hidden: true, Limit: o.limit()}
	ended := make(chan *runner.Run, 1)
	run, err := b.host.Dispatch(ctx, request, func(finished *runner.Run) { ended <- finished })
	if err != nil {
		failRow(r, row, err.Error())
		return false
	}
	r.mu.Lock()
	row.Run = run.ID
	r.mu.Unlock()
	var finished *runner.Run
	select {
	case finished = <-ended:
	case <-ctx.Done():
		b.host.Cancel(cfg.Profile(), run.ID)
		finished = <-ended
	}
	reply := finished.Reply
	session := cmp.Or(reply.Session, finished.Current())
	r.mu.Lock()
	row.Session = session
	r.mu.Unlock()
	var t *sessionsv1.Transcript
	// Usage for this attempt, accumulated onto the row across retries.
	var usage Usage
	if session != "" {
		t, usage, err = b.transcript(ctx, cfg, session)
		r.mu.Lock()
		row.Usage.add(usage)
		r.mu.Unlock()
		if err != nil {
			failRow(r, row, "Could not read row session: "+err.Error())
			return false
		}
	}
	switch {
	case finished.State == runner.Stopped && ctx.Err() != nil:
		r.mu.Lock()
		row.State, row.Error = rowStopped, strs.Full(cmp.Or(reply.Failure, "Batch stopped."))
		r.mu.Unlock()
		return false
	case finished.State == runner.Stopped && reply.Halt == runner.HaltPaused:
		r.mu.Lock()
		row.State, row.Error = rowStopped, strs.Full(cmp.Or(reply.Failure, "icebath was paused."))
		r.mu.Unlock()
		return true
	case finished.State != runner.Done:
		failRow(r, row, cmp.Or(reply.Failure, "Run ended without an answer."))
		return false
	case reply.Waiting:
		failRow(r, row, "Row paused for interactive input during an unattended run.")
		return false
	case t == nil:
		failRow(r, row, "Row run did not produce a saved session.")
		return false
	}
	b.keep(r, number, e, given, all, t, reply, usage.Calls, row)
	return false
}

// image prepares a row container image once per batch and returns the container config key, or empty if unsupported.
func (b *Batches) image(ctx context.Context, r *running, image string) (string, error) {
	backend, err := b.shells.Configured(r.cfg)
	if err != nil {
		return "", err
	}
	if backend.Image == "" {
		r.warn("Rows specify container images, but " + backend.Title + " does not support custom images, so image fields are ignored.")
		return "", nil
	}
	r.mu.Lock()
	ready := r.images[image]
	if ready == nil {
		ready = &readying{}
		r.images[image] = ready
	}
	r.mu.Unlock()
	ready.once.Do(func() {
		if backend.Prepare == nil {
			return
		}
		r.say("Preparing image " + image + " on " + backend.Title + ".")
		values := r.cfg.With(&config.Layer{Values: map[string]any{backend.Image: image}})
		if err := backend.Prepare(ctx, values, filepath.Dir(r.record.Dataset), func(line string) { r.say("  " + line) }); err != nil {
			ready.err = fmt.Errorf("Could not prepare image %s: %s", image, strs.Full(err.Error()))
		}
	})
	return backend.Image, ready.err
}

// transcript exports the merged session lineage for a row along with its total usage.
func (b *Batches) transcript(ctx context.Context, cfg *config.Config, session string) (*sessionsv1.Transcript, Usage, error) {
	store, err := b.host.Store(cfg)
	if err != nil {
		return nil, Usage{}, err
	}
	segments, err := store.Export(context.WithoutCancel(ctx), &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Profile: cfg.Profile(),
		Ids: []string{session}, IncludeHidden: true}, Lineage: true})
	if err != nil {
		return nil, Usage{}, err
	}
	if len(segments) == 0 {
		return nil, Usage{}, errors.New("session not found")
	}
	var usage Usage
	for _, segment := range segments {
		usage.add(usageOf(segment.GetSession().GetUsage()))
	}
	return export.Merge(segments), usage, nil
}

// usageOf converts session usage to batch Usage, preferring actual cost over estimated cost.
func usageOf(u *sessionsv1.Usage) Usage {
	return Usage{Input: u.GetInput(), Output: u.GetOutput(), CacheRead: u.GetCacheRead(), CacheWrite: u.GetCacheWrite(),
		Reasoning: u.GetReasoning(), Calls: u.GetApiCalls(), Cost: cmp.Or(u.GetActualCost(), u.GetEstimatedCost())}
}

// keep writes the row's trajectory (or a reasoning-discard tombstone) to its chunk file and updates run statistics.
func (b *Batches) keep(r *running, number int, e entry, given, all []string, t *sessionsv1.Transcript, reply runner.Reply, calls int64,
	row *Row) {
	messages := counted(t)
	stats := toolsOf(messages)
	reasoning, reasoned := reasoningOf(messages)
	turns, err := export.Trajectory(t, export.Tools(b.tools, r.cfg, t))
	if err != nil {
		failRow(r, row, "Could not build row trajectory: "+err.Error())
		return
	}
	if len(turns) < 2 {
		failRow(r, row, "Row session contains no messages.")
		return
	}
	// Preserve the original structured prompt from the dataset on the first user turn.
	if first, ok := turns[1].(*jsonx.Object); ok && first.Value("from") == export.TurnHuman {
		first.Set("value", e.row.Value("prompt"))
	}
	path := batchFile(r.record.Folder, number)
	if r.record.Reasoning && !reasoned {
		tombstone, err := jsonx.Encode(jsonx.NewObject("prompt_index", e.index, "discarded", "no_reasoning", "prompt", promptText(e.row)))
		if err == nil {
			err = appendLine(path, tombstone)
		}
		if err != nil {
			failRow(r, row, "Could not write discarded row marker: "+err.Error())
			return
		}
		r.mu.Lock()
		row.State, row.Error, row.Calls = rowDiscarded, "No reply contained reasoning.", stats.calls()
		r.mu.Unlock()
		return
	}
	completed := strings.TrimSpace(reply.Text) != "" && !reply.Exhausted
	model := cmp.Or(t.GetSession().GetModel(), r.record.Model)
	used := make([]any, len(given))
	for i, member := range given {
		used[i] = member
	}
	line, err := jsonx.Encode(jsonx.NewObject("prompt_index", e.index, "conversations", export.Mask(turns, export.FileMask),
		"metadata", jsonx.NewObject("batch_num", number, "timestamp", time.Now().Format(microStamp), "model", model),
		"completed", completed, "partial", reply.Exhausted, "api_calls", calls, "toolsets_used", used,
		"tool_stats", normalized(stats, all), "tool_error_counts", errorCounts(stats, all)))
	if err == nil {
		err = appendLine(path, line)
	}
	if err != nil {
		failRow(r, row, "Could not write row trajectory: "+err.Error())
		return
	}
	r.mu.Lock()
	row.State, row.Completed, row.Partial, row.Calls = rowDone, completed, reply.Exhausted, stats.calls()
	r.tools.merge(stats)
	r.reasoning.merge(reasoning)
	if r.record.Ran == "" {
		r.record.Ran = model
	}
	r.mu.Unlock()
}

// statistics writes statisticsFile with aggregated tool, reasoning, duration, and usage metrics.
func (b *Batches) statistics(r *running, started time.Time) error {
	r.mu.Lock()
	o := r.record.Options
	object := jsonx.NewObject("run_name", o.Name, "distribution", o.Distribution, "total_prompts", r.record.Total,
		"total_batches", r.record.Batches, "batch_size", o.Size, "model", cmp.Or(o.Model, r.record.Ran),
		"completed_at", time.Now().Format(microStamp), "duration_seconds", roundTo(time.Since(started).Seconds(), 2),
		"tool_statistics", r.tools.statistics(), "reasoning_statistics", r.reasoning.object(), "discarded_no_reasoning", r.record.Discarded,
		"failed_prompts", r.record.Failed, "usage", jsonx.NewObject("input_tokens", r.record.Usage.Input, "output_tokens", r.record.Usage.Output,
			"cache_read_tokens", r.record.Usage.CacheRead, "cache_write_tokens", r.record.Usage.CacheWrite,
			"reasoning_tokens", r.record.Usage.Reasoning, "api_calls", r.record.Usage.Calls, "cost_usd", roundTo(r.record.Usage.Cost, 6)))
	dir := r.record.Folder
	r.mu.Unlock()
	data, err := jsonx.Indent(object, false)
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(dir, statisticsFile), data, 0o600)
}

// summary logs the end-of-run breakdown of rows, tool calls, reasoning coverage, usage, and output paths.
func (b *Batches) summary(r *running, kept, files int, started time.Time) {
	r.mu.Lock()
	ran := r.record.Done + r.record.Discarded + r.record.Failed
	tools, reasoning, discarded, usage := r.tools, r.reasoning, r.record.Discarded, r.record.Usage
	dir := r.record.Folder
	var lines []string
	lines = append(lines, fmt.Sprintf("Rows run: %d.", ran), fmt.Sprintf("Trajectories in %s: %d.", combinedFile, kept),
		fmt.Sprintf("Batch files combined: %d.", files), "Duration: "+strs.Span(time.Since(started).Round(time.Second))+".")
	if len(tools.names) == 0 {
		lines = append(lines, "No tools were called.")
	} else {
		lines = append(lines, "Tool usage:")
		for _, name := range tools.byCount() {
			stat := tools.byTool[name]
			success, _ := stat.rates()
			lines = append(lines, fmt.Sprintf("  %s: %s, %d succeeded, %d failed, %s%% succeeded.", name, strs.Count(stat.count, "call"),
				stat.success, stat.failure, strs.Number(success)))
		}
	}
	if reasoning.total > 0 {
		lines = append(lines, fmt.Sprintf("Agent replies: %s, %s with reasoning, %s without.", strs.Thousands(reasoning.total),
			percentOf(reasoning.with, reasoning.total), percentOf(reasoning.without, reasoning.total)))
	} else {
		lines = append(lines, "No agent replies were saved.")
	}
	if discarded > 0 {
		lines = append(lines, fmt.Sprintf("Rows discarded without reasoning: %s.", strs.Thousands(discarded)))
	}
	lines = append(lines, fmt.Sprintf("Tokens: %s in, %s out, %s model calls, %s.", strs.Thousands(usage.Input), strs.Thousands(usage.Output),
		strs.Thousands(usage.Calls), cost(usage.Cost)))
	lines = append(lines, "Output directory: "+dir+" ("+combinedFile+", batch_N.jsonl, "+statisticsFile+", "+checkpointFile+").")
	r.mu.Unlock()
	for _, line := range lines {
		r.say(line)
	}
}

// percentOf formats part along with its percentage of total to one decimal place.
func percentOf(part, total int) string {
	return strs.Thousands(part) + " (" + strs.Number(roundTo(float64(part)/float64(total)*100, 1)) + "%)"
}

// cost formats a USD amount, or "no cost known" when zero.
func cost(dollars float64) string {
	if dollars == 0 {
		return "no cost known"
	}
	return fmt.Sprintf("$%.4f", dollars)
}
