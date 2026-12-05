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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	batchconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source the runs of the rows of a batch record
const Source = "batch"

// Longest the batches take to stop once icebath stops: the rows going on are stopped and waited for
const stopLimit = 45 * time.Second

// How a row ended, as the measures of the batches count it
type Outcome struct {
	Profile, State string
	Seconds        float64
	Usage          Usage
}

// The batches of every profile this icebath runs: each a dataset whose rows run as runs of the agent nobody types into, a few batches of
// rows at a time, each row's trajectory kept, every one combined once the batch ends, with the statistics of its tools and its reasoning.
// A batch stopped or cut short goes on where it was, the rows done never run again
type Batches struct {
	config *config.Config
	host   *runner.Runner
	tools  *tools.Registry
	shells *terminal.Terminal
	// What compresses the trajectories of a batch once it ends, when the batch asks
	trajectories *trajectories.Trajectories

	mu sync.Mutex
	// Context of the service while it runs here, nil before it started and once it stopped
	ctx context.Context
	// Batches going on here, by profile and name
	live map[string]*running
	// The batches going on, which the service waits for as it stops
	group sync.WaitGroup
	// Told of each row as it ends, nil until the measures hand their function over
	told func(Outcome)
	// wake rouses the look for batches to take up once a batch is made or goes on here
	wake chan struct{}
}

func New(cfg *config.Config, host *runner.Runner, toolset *tools.Registry, shells *terminal.Terminal, kept *trajectories.Trajectories) *Batches {
	return &Batches{config: cfg, host: host, tools: toolset, shells: shells, trajectories: kept, live: map[string]*running{},
		wake: make(chan struct{}, 1)}
}

func (b *Batches) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Batch"}}
}

// Origin of the run of a row: the batch's name, the number of its batch of rows and its place in the dataset
func origin(name string, number, index int) string {
	return fmt.Sprintf("%s/%d/%d", name, number, index)
}

// What becomes of the run of a row an icebath left cut off: it is told as cut off, as the batch runs the row again from its start once it
// goes on, and the row is kept among the rows of its batch as stopped in the session it was cut off in, which its page opens and a removal
// of the batch deletes. The row run again once the batch goes on started after it, so that run is the one its rows show
func (b *Batches) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	taking := runner.Taking{Way: runner.TakeFail, Why: "The icebath that ran the batch exited before the row finished. The row restarts " +
		"when the batch resumes."}
	parts := strings.Split(cut.Record.Origin, "/")
	if cut.Stopping || len(parts) != 3 || !namePattern.MatchString(parts[0]) {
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
		log.Warn().Str("batch", parts[0]).Int("row", index).Err(err).Msg("A batch row cut off by an icebath exit could not be saved")
	}
	return taking
}

// The batches as a service of this icebath, which holds those going on
func (b *Batches) Service() runner.Service {
	return runner.Service{Name: "batches", Title: "Batches", About: "Runs the agent over datasets of prompts, one run for each row",
		Limit: stopLimit}
}

// How often the batches look again while one may need taking up
const sweep = 30 * time.Second

// Start takes up stopped or cut batches at start, then again every 30 seconds while one may need it. As it stops, it stops the
// batches going on, their rows done kept, and waits for them.
func (b *Batches) Start(ctx context.Context, _ *runner.Runner) error {
	b.mu.Lock()
	b.ctx = ctx
	b.mu.Unlock()
	for b.takeUp(ctx); ctx.Err() == nil; {
		// The look comes back only while a batch may need taking up, and otherwise waits to be woken
		var timer *time.Timer
		var tick <-chan time.Time
		if b.pending() {
			timer = time.NewTimer(sweep)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-b.wake:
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
		r.halt("icebath stopped, so the batch stopped. It resumes when icebath runs again.")
	}
	b.group.Wait()
	return nil
}

// Goes on with the batches of the profiles whose work this icebath starts on its own, so no stop holds them: each that stopped because
// icebath stopped, and each that was going on when the icebath that ran it ended, as the settings of the runner take up the runs such an
// icebath left. One that can no longer go on as it was asked is failed with why, so a user puts it right and continues it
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
				why = "icebath is running again, so the batch resumes."
			case record.State == Cut && b.takenUp(cfg, record):
				why = "The icebath that ran the batch exited before the batch finished, so it resumes automatically."
			default:
				continue
			}
			if _, err := b.checked(cfg, record.Options); err != nil {
				b.unresumed(record, "It could not resume automatically: "+strs.Full(err.Error()))
				continue
			}
			if _, err := b.resume(cfg, record.Name, why); err != nil {
				log.Warn().Str("profile", name).Str("batch", record.Name).Err(err).Msg("A batch interrupted by an icebath stop could not resume")
			}
		}
	}
}

// pending reports whether a batch may need taking up: one running in another icebath, one cut short that goes on by itself, or one
// stopped to go on.
func (b *Batches) pending() bool {
	for _, name := range b.host.Starting() {
		cfg := b.host.Settings(name)
		for _, record := range records(cfg) {
			switch {
			case record.State == Running && b.going(name, record.Name) == nil,
				record.State == Cut && b.takenUp(cfg, record),
				record.State == Stopped && record.Resume:
				return true
			}
		}
	}
	return false
}

// Whether the batch the icebath that ran it ended under goes on by itself: the settings of the runner take up such runs, and it moved last
// no longer ago than they take one up within
func (b *Batches) takenUp(cfg *config.Config, record *Record) bool {
	if !cfg.GetBool(runnerconfig.TakeUp) {
		return false
	}
	within := cfg.GetDuration(runnerconfig.TakeUpWithin)
	return within <= 0 || time.Since(moved(record.Folder)) <= within
}

// Keeps the batch, which no icebath runs, as failed with why it could not go on by itself, its lock taken while it is written and nothing
// changed when an icebath took it up meanwhile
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
		log.Warn().Str("batch", record.Name).Err(err).Msg("The reason a batch could not resume automatically could not be saved")
	}
}

// Hands over what the measures of the batches are told of each row as it ends
func (b *Batches) Telling(tell func(Outcome)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.told = tell
}

// Batches going on here and the rows of them going on now, as the measures read them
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

var (
	ErrDown    = errors.New("The batches service is down here, so the batch did not start. Bring it up on the Services screen, /services.")
	ErrNoBatch = errors.New("There is no batch of that name. The batches of the profile are on the Batches screen, /batch list.")
)

// One batch going on in this icebath
type running struct {
	cfg    *config.Config
	record *Record
	cancel context.CancelFunc
	// Closed once the batch ended here
	over chan struct{}

	mu sync.Mutex
	// Rows going on now, by their place in the dataset
	rows map[int]*Row
	// Why it was stopped, empty while nothing stopped it
	why string
	log *logx.LineWriter
	// What it found of the rows it ran this time
	tools     *toolStats
	reasoning reasoningStats
	// Images the rows named, each readied once
	images map[string]*readying
	// Warnings already said, each said once
	warned map[string]bool
	// What a row reaching its end tells the measures
	told func(Outcome)
}

// An image readied once for every row that names it
type readying struct {
	once sync.Once
	err  error
}

// Stops the batch, saying why, the rows going on stopped and their batch kept for its next run
func (r *running) stop(why string) {
	r.mu.Lock()
	if r.why == "" {
		r.why = why
	}
	r.mu.Unlock()
	r.cancel()
}

// Stops the batch as icebath stops, to go on once icebath runs again, unless a user stopped it first
func (r *running) halt(why string) {
	r.mu.Lock()
	if r.why == "" {
		r.why, r.record.Resume = why, true
	}
	r.mu.Unlock()
	r.cancel()
}

// Says a line in the batch's log
func (r *running) say(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.log != nil {
		r.log.Write([]byte(strs.Line(text) + "\n"))
	}
}

// Says a warning in the batch's log the first time it comes
func (r *running) warn(text string) {
	r.mu.Lock()
	seen := r.warned[text]
	r.warned[text] = true
	r.mu.Unlock()
	if !seen {
		r.say(text)
	}
}

// Keeps the record of the batch as it stands
func (r *running) save() {
	r.mu.Lock()
	record := *r.record
	r.mu.Unlock()
	if err := writeRecord(&record); err != nil {
		r.say("The batch record could not be saved: " + err.Error())
	}
}

// Key a batch of a profile is kept under while it goes on
func key(owner, name string) string {
	return owner + "/" + name
}

// The batch going on here of the profile and the name, nil for none
func (b *Batches) going(owner, name string) *running {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.live[key(owner, name)]
}

// What a batch takes that it left empty, as the settings of the profile say
func Defaults(cfg *config.Config) Options {
	distribution := cmp.Or(strings.TrimSpace(cfg.GetString(batchconfig.Distribution)), batchconfig.DefaultDistribution)
	return Options{Size: cfg.GetInt(batchconfig.Size), Workers: cfg.GetInt(batchconfig.Workers), Distribution: distribution,
		Turns: cfg.GetInt(batchconfig.Turns), Timeout: int(cfg.GetDuration(batchconfig.Limit) / time.Second),
		Retries: cfg.GetInt(batchconfig.Retries), Reasoning: cfg.GetBool(batchconfig.Reasoning), Compress: cfg.GetBool(batchconfig.Compress),
		Speed: strings.TrimSpace(cfg.GetString(batchconfig.Speed))}
}

// The speed a batch asks of the provider by its word, normal, slow, fast or ultrafast, normal for none. false for any other word
func speedWord(word string) (string, bool) {
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		return word, false
	}
	return provider.TierWord(tier), true
}

// The options checked and filled in: what they leave at zero as the settings say, the dataset and the prefill as whole paths the tools may
// read. An error a user reads for what can't be
func (b *Batches) checked(cfg *config.Config, given Options) (Options, error) {
	o := given
	defaults := Defaults(cfg)
	o.Name = strings.TrimSpace(o.Name)
	folders, refused := filesconfig.JobFolders(o.Writable)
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
	case !namePattern.MatchString(o.Name):
		return o, fmt.Errorf("“%s” is not a valid batch name. Use up to 64 letters, digits, dots, dashes and underscores, starting with a letter "+
			"or a digit.", o.Name)
	case strings.TrimSpace(o.Dataset) == "":
		return o, errors.New("A batch needs a dataset: a JSONL file whose every line is an object with a prompt.")
	case o.Size < 1:
		return o, errors.New("A batch of rows must hold at least one row.")
	case o.Workers < 1:
		return o, errors.New("A batch needs at least one worker.")
	case o.Retries < 0:
		return o, errors.New("Retries can't be fewer than none.")
	case o.Samples < 0:
		return o, errors.New("Samples can't be fewer than none.")
	case o.Effort != "" && !slices.Contains(provider.Ladder, o.Effort):
		return o, fmt.Errorf("The reasoning effort must be one of %s.", strs.Or(provider.Ladder))
	case !known:
		return o, fmt.Errorf("“%s” is not a speed. The speed must be normal, slow, fast or ultrafast.", o.Speed)
	}
	if !o.Restricted {
		if _, ok := lookup(cfg, o.Distribution); !ok {
			names := []string{}
			for _, d := range Distributions(cfg) {
				names = append(names, d.Name)
			}
			return o, fmt.Errorf("There is no distribution %s. Choose %s.", o.Distribution, strs.Or(names))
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

// The path as a whole path of a file the tools may read, a relative one below the profile's folder. An error a user reads when it is not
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
		return "", fmt.Errorf("There is no %s %s.", what, path)
	}
	return path, nil
}

// Unused gives a batch name made of the stem, such as a dataset's name, that no batch of the profile has: the stem, otherwise the stem
// with -2, -3 and on. The name is the batch's folder name, so the stem is cut to 56 characters to keep the name short with room for the
// number.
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

// Starts a batch over its dataset, each row a run of the agent. What it was kept as
func (b *Batches) Begin(cfg *config.Config, given Options) (*Record, error) {
	o, err := b.checked(cfg, given)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(Folder(cfg), o.Name)
	if fsx.Exists(filepath.Join(dir, stateFile)) {
		return nil, fmt.Errorf("There is a batch named %s already. Continue it, or remove it and start it again.", o.Name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("The batch folder could not be created: %v.", err)
	}
	record := &Record{Options: o, State: Running, Started: time.Now(), PID: os.Getpid(), Folder: dir}
	if err := b.spawn(cfg, record, false, ""); err != nil {
		return nil, err
	}
	return b.Record(cfg, o.Name)
}

// Goes on with a batch that stopped, failed or was cut short: its rows done are not run again and those that failed are tried again; what
// it is kept as
func (b *Batches) Continue(cfg *config.Config, name string) (*Record, error) {
	return b.resume(cfg, name, "")
}

// Goes on with the batch of the name as Continue does, why said first in its log when it goes on by itself
func (b *Batches) resume(cfg *config.Config, name, why string) (*Record, error) {
	dir := filepath.Join(Folder(cfg), strings.TrimSpace(name))
	record, err := readRecord(dir)
	if err != nil {
		return nil, ErrNoBatch
	}
	if record.State == Running {
		return nil, fmt.Errorf("The batch %s is already running.", record.Name)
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

// Starts the batch going here: its lock taken so no other icebath runs it, its record kept and its rows run in the background, why it
// goes on said first in its log when it goes on by itself
func (b *Batches) spawn(cfg *config.Config, record *Record, resume bool, why string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx == nil {
		return ErrDown
	}
	k := key(cfg.Profile(), record.Name)
	if b.live[k] != nil {
		return fmt.Errorf("The batch %s is already running.", record.Name)
	}
	release, ok, err := fsx.TryLock(filepath.Join(record.Folder, lockFile))
	if err != nil {
		return fmt.Errorf("The batch could not lock its folder: %v.", err)
	}
	if !ok {
		return fmt.Errorf("Another icebath on this computer is running the batch %s.", record.Name)
	}
	if err := writeRecord(record); err != nil {
		release()
		return fmt.Errorf("The batch record could not be saved: %v.", err)
	}
	ctx, cancel := context.WithCancel(b.ctx)
	r := &running{cfg: cfg, record: record, cancel: cancel, over: make(chan struct{}), rows: map[int]*Row{}, tools: newToolStats(),
		images: map[string]*readying{}, warned: map[string]bool{}, told: b.told, log: logs.Lines(cfg, filepath.Join(record.Folder, logFile), true)}
	b.live[k] = r
	select {
	case b.wake <- struct{}{}:
	default:
	}
	b.group.Add(1)
	go func() {
		defer b.group.Done()
		defer close(r.over)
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

// Stops the batch going on here, the rows it finished kept. What a user is told of it
func (b *Batches) Stop(cfg *config.Config, name string) (string, error) {
	r := b.going(cfg.Profile(), strings.TrimSpace(name))
	if r == nil {
		record, err := readRecord(filepath.Join(Folder(cfg), strings.TrimSpace(name)))
		if err != nil {
			return "", ErrNoBatch
		}
		if record.State == Running {
			return "", fmt.Errorf("The batch %s runs in another icebath on this computer. Stop it there.", record.Name)
		}
		return "The batch " + record.Name + " is not running.", nil
	}
	r.stop("You stopped the batch.")
	select {
	case <-r.over:
	case <-time.After(stopLimit):
		return "The batch " + r.record.Name + " is stopping after its running rows finish.", nil
	}
	return "Stopped the batch " + r.record.Name + ". Continue it to run the rows left.", nil
}

// Removes the batch, stopped first when it goes on here: its folder and the sessions of its rows
func (b *Batches) Remove(ctx context.Context, cfg *config.Config, name string) (string, error) {
	name = strings.TrimSpace(name)
	if r := b.going(cfg.Profile(), name); r != nil {
		r.stop("You removed the batch.")
		<-r.over
	}
	dir := filepath.Join(Folder(cfg), name)
	record, err := readRecord(dir)
	if err != nil {
		return "", ErrNoBatch
	}
	if record.State == Running {
		return "", fmt.Errorf("The batch %s runs in another icebath on this computer. Stop it there first.", record.Name)
	}
	deleted := 0
	if store, err := b.host.Store(cfg); err == nil {
		for _, session := range rowSessions(dir) {
			if ids, err := store.Delete(ctx, session); err == nil {
				deleted += len(ids)
			}
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("The batch folder could not be removed: %v.", err)
	}
	return fmt.Sprintf("Removed the batch %s and %s from its rows.", record.Name, strs.Count(deleted, "session")), nil
}

// The batch of the profile of the name as it stands, with the rows going on here. ErrNoBatch for none
func (b *Batches) Record(cfg *config.Config, name string) (*Record, error) {
	name = strings.TrimSpace(name)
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

// Batches of the profile, newest first, those going on here as they stand now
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

// Rows going on now of the batch going on here, by their place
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

// Rows of the batch as they came out and those going on, by their place, of one state when given: those from offset on, at most limit, and
// how many match in all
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

// Statistics of the latest run of the batch: as they stand for one going on here, otherwise as its statistics file keeps them. false when
// it has none yet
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

// Last lines of the batch's log, oldest first, as many as the settings show
func (b *Batches) Log(cfg *config.Config, record *Record) []string {
	return tailLog(record.Folder, cfg.GetInt(batchconfig.Lines))
}

// Every tool here by name, sorted, which every row's statistics hold, and the same as a set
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

// One batch of rows handed to a worker
type task struct {
	number  int
	entries []entry
}

// Runs the batch: its dataset read, the rows a run before finished left out when it goes on, its batches of rows run by its workers, each
// checkpointed as it ends, then every batch file combined and its statistics written; stopped, it keeps what it did
func (b *Batches) run(ctx context.Context, r *running, resume bool) {
	o, dir := r.record.Options, r.record.Folder
	started := time.Now()
	r.say(fmt.Sprintf("Starting the batch %s over %s.", o.Name, o.Dataset))
	entries, err := loadDataset(o.Dataset, r.say)
	if err != nil {
		b.end(r, Failed, err.Error())
		return
	}
	if o.Samples > 0 && o.Samples < len(entries) {
		r.say(fmt.Sprintf("Using the first %d out of %d dataset rows (Samples).", o.Samples, len(entries)))
		entries = entries[:o.Samples]
	}
	remaining := entries
	if resume {
		completed := completedPrompts(dir, r.say)
		if len(completed) > 0 {
			r.say(fmt.Sprintf("Found %s done already by their prompts.", strs.Count(len(completed), "row")))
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
	batches := chunk(remaining, o.Size)
	r.mu.Lock()
	r.record.Total, r.record.Batches, r.record.Skipped = len(entries), len(batches), len(entries)-len(remaining)
	r.mu.Unlock()
	r.save()
	how := "toolsets sampled from the distribution " + o.Distribution
	if o.Restricted {
		how = "the toolsets " + strs.And(o.Toolsets)
		if len(o.Toolsets) == 0 {
			how = "no tools"
		}
	}
	switch {
	case len(remaining) == 0:
		r.say("Every dataset row is already done.")
	case resume:
		r.say(fmt.Sprintf("Going on with %s of %d: %s of up to %d rows, %d at a time, with %s.", strs.Count(len(remaining), "row"),
			len(entries), strs.Count(len(batches), "batch"), o.Size, o.Workers, how))
	default:
		r.say(fmt.Sprintf("The dataset has %s: %s with up to %d rows, %d at a time, with %s.", strs.Count(len(entries), "row"),
			strs.Count(len(batches), "batch"), o.Size, o.Workers, how))
	}
	all, known := b.names()
	// The toolsets of the profile, which a row's members are told by: toolsets, composites and single tools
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
		r.say("The checkpoint could not be written: " + err.Error())
	}
	kept, files, err := combine(dir, known, r.say)
	if err != nil {
		b.end(r, Failed, "The batch files could not be combined: "+err.Error())
		return
	}
	r.mu.Lock()
	r.record.Trajectories = filepath.Join(dir, combinedFile)
	r.mu.Unlock()
	if err := b.statistics(r, started); err != nil {
		r.say("The statistics could not be written: " + err.Error())
	}
	b.summary(r, kept, files, started)
	if ctx.Err() != nil {
		r.mu.Lock()
		why := cmp.Or(r.why, "The batch was stopped.")
		r.mu.Unlock()
		b.end(r, Stopped, why)
		return
	}
	if o.Compress {
		b.compress(ctx, r)
		if ctx.Err() != nil {
			r.mu.Lock()
			why := cmp.Or(r.why, "The batch was stopped while its trajectories were compressed.")
			r.mu.Unlock()
			b.end(r, Stopped, why)
			return
		}
	}
	b.end(r, Done, "")
}

// Compresses the combined trajectories of the batch to the token budget of Trajectories, the batch going on until the compression ended;
// what came of it said in the batch's log, the batch done whatever it came to
func (b *Batches) compress(ctx context.Context, r *running) {
	if b.trajectories == nil {
		r.say("Trajectory compression is unavailable here, so the batch's trajectories were not compressed.")
		return
	}
	r.mu.Lock()
	path, id, was := r.record.Trajectories, r.record.Compression, r.record.Digest
	r.mu.Unlock()
	digest, _ := fsx.Digest(path)
	// The compression this batch started before goes on where it was, or stands when it is done, unless the trajectories changed since
	var job *trajectories.Job
	var err error
	if id != "" && digest != "" && digest == was && b.trajectories.Exists(r.cfg, id) {
		r.say("Resuming the compression " + id + " for the batch's trajectories.")
		job, err = b.trajectories.Follow(ctx, r.cfg, id)
	} else {
		var started *trajectories.Job
		r.say("Compressing the batch's trajectories to the Trajectories token budget.")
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
		r.say("The batch stopped before its trajectories were compressed. They are compressed when it resumes.")
	case err != nil:
		r.say("The batch's trajectories were not compressed: " + strs.Full(err.Error()))
	case job.State != trajectories.Done:
		r.say("The compression " + job.ID + " of the trajectories ended " + job.State + ": " + strs.Full(job.Reason))
	default:
		r.mu.Lock()
		r.record.Compressed = job.Output
		r.mu.Unlock()
		r.say(fmt.Sprintf("Compressed %d of %d trajectories into %s, the compression %s.", job.Compressed, job.Total, job.Output, job.ID))
	}
}

// The record with the file its compression wrote once that compression ended, which it may do after the batch did: one icebath stopped in
// the middle goes on by itself when icebath runs again
func (b *Batches) withCompressed(cfg *config.Config, record *Record) *Record {
	if record.Compressed != "" || record.Compression == "" || b.trajectories == nil {
		return record
	}
	if job, err := b.trajectories.Job(cfg, record.Compression); err == nil && job.State == trajectories.Done && !job.Dry {
		record.Compressed = job.Output
	}
	return record
}

// Rows of the dataset in batches of the size, the last one shorter
func chunk(entries []entry, size int) [][]entry {
	var out [][]entry
	for start := 0; start < len(entries); start += size {
		out = append(out, entries[start:min(start+size, len(entries))])
	}
	return out
}

// Ends the batch in the state, saying why when it did not end done
func (b *Batches) end(r *running, state, why string) {
	r.mu.Lock()
	r.record.State, r.record.Reason, r.record.Ended, r.record.PID = state, why, time.Now(), 0
	r.record.Resume = r.record.Resume && state == Stopped
	failed := r.record.Failed
	r.mu.Unlock()
	switch state {
	case Done:
		if failed > 0 {
			r.say(fmt.Sprintf("The batch ended. %s failed: continue it to try them again.", strs.Count(failed, "row")))
		} else {
			r.say("The batch ended.")
		}
	default:
		r.say(why)
	}
	r.save()
}

// Runs one batch of rows in turn, each row's trajectory added to the batch's file, and checkpoints it once every row of it ended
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
		r.say(fmt.Sprintf("Batch %d is done already.", t.number))
		r.mu.Lock()
		r.record.BatchesDone++
		r.mu.Unlock()
		return
	}
	r.say(fmt.Sprintf("Batch %d: running %s, %d done before.", t.number, strs.Count(len(pending), "row"), skipped))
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
		r.say("The checkpoint could not be written: " + err.Error())
	}
	r.save()
	r.say(fmt.Sprintf("Batch %d ended, %s of %d done.", t.number, strs.Count(len(completed), "row"), len(pending)))
}

// Runs one row, tried again while it fails and retries are left, and keeps how it came out
func (b *Batches) row(ctx context.Context, r *running, number int, e entry, rng *rand.Rand, sets *tools.Sets, all []string) Row {
	row := &Row{Index: e.index, Batch: number, State: rowRunning, Started: time.Now(), Prompt: promptText(e.row)}
	r.mu.Lock()
	r.rows[e.index] = row
	attempts := 1 + r.record.Retries
	r.mu.Unlock()
	for attempt := 1; ; attempt++ {
		r.mu.Lock()
		if row.Session != "" {
			row.Tried, row.Session = append(row.Tried, row.Session), ""
		}
		row.Attempts, row.State, row.Error = attempt, rowRunning, ""
		r.mu.Unlock()
		// An attempt a stop of icebath cut off counts for nothing: the row runs again from its start once the stop is lifted
		if b.attempt(ctx, r, number, e, rng, sets, all, row) && ctx.Err() == nil {
			r.say(fmt.Sprintf("Row %d was stopped as icebath was paused, so it runs again once the stop is lifted.", e.index))
			attempt--
			continue
		}
		if row.State != rowFailed || attempt >= attempts || ctx.Err() != nil {
			break
		}
		r.say(fmt.Sprintf("Row %d failed, so it is tried again, attempt %d of %d: %s", e.index, attempt+1, attempts, row.Error))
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
		r.say("The row " + fmt.Sprint(e.index) + " could not be saved to the batch's rows: " + err.Error())
	}
	switch ended.State {
	case rowDone:
		state := "done"
		if ended.Partial {
			state = "done, cut short at its last model call"
		}
		r.say(fmt.Sprintf("Row %d %s.", e.index, state))
	case rowDiscarded:
		r.say(fmt.Sprintf("Row %d was discarded: %s", e.index, ended.Error))
	case rowFailed:
		r.say(fmt.Sprintf("Row %d failed and is tried again when you continue the batch: %s", e.index, ended.Error))
	}
	r.save()
	if told != nil {
		told(Outcome{Profile: r.cfg.Profile(), State: ended.State, Seconds: ended.Ended.Sub(ended.Started).Seconds(), Usage: ended.Usage})
	}
	return ended
}

// Fails the row with the reason
func failRow(r *running, row *Row, reason string) {
	r.mu.Lock()
	row.State, row.Error = rowFailed, strs.Full(reason)
	r.mu.Unlock()
}

// Runs one attempt of the row as a run of the agent nobody types into, in a hidden session of its own, held to the toolsets, composites
// and tools it was given, which the tools host resolves, on the image and in the folder it names. Then keeps its trajectory, or discards
// it, or fails it. True when a stop of icebath cut the attempt off, which the row takes as no attempt at all
func (b *Batches) attempt(ctx context.Context, r *running, number int, e entry, rng *rand.Rand, sets *tools.Sets, all []string,
	row *Row) bool {
	cfg, o := r.cfg, r.record.Options
	text, media, err := e.prompt(ctx, cfg)
	if err != nil {
		failRow(r, row, err.Error())
		return false
	}
	if strings.TrimSpace(text) == "" {
		failRow(r, row, "The row's prompt has no text.")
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
			failRow(r, row, "There is no distribution "+o.Distribution+".")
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
	// The batch keeps each row's trajectory itself, so the row's session is not saved among the trajectories of every session as well
	settings := map[string]any{trajectoriesconfig.Save: false}
	maps.Copy(settings, filesconfig.JobSettings(o.Writable))
	if image := e.image(); image != "" {
		key, err := b.image(ctx, r, image)
		if err != nil {
			failRow(r, row, err.Error())
			return false
		}
		if key != "" {
			// A row's sandbox is its own, so no other row's image or files are under it
			settings[key] = image
			settings[terminalconfig.ContainerPersistent] = false
		}
	}
	dir := e.folder(o.Dataset)
	if dir != "" && !fsx.IsDir(dir) {
		failRow(r, row, "The folder "+dir+" the row works in is not there.")
		return false
	}
	instructions := strings.TrimSpace(strings.Join([]string{o.Instructions, e.text("system_prompt")}, "\n\n"))
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: origin(o.Name, number, e.index),
		Title: fmt.Sprintf("%s #%d", o.Name, e.index), Directory: dir, Text: text, Media: media, Instructions: instructions, Prefill: o.Prefill,
		Provider: o.Provider, Model: o.Model, Effort: o.Effort, Speed: o.Speed, Toolsets: given, Restricted: true, Settings: settings, Steps: o.Turns,
		Unattended: true, Finite: true, Hidden: true, Limit: o.limit()}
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
	// What this attempt took, which the row adds to what its attempts before took
	var usage Usage
	if session != "" {
		t, usage, err = b.transcript(ctx, cfg, session)
		r.mu.Lock()
		row.Usage.add(usage)
		r.mu.Unlock()
		if err != nil {
			failRow(r, row, "The row's session could not be read: "+err.Error())
			return false
		}
	}
	switch {
	case finished.State == runner.Stopped && ctx.Err() != nil:
		r.mu.Lock()
		row.State, row.Error = rowStopped, strs.Full(cmp.Or(reply.Failure, "The batch was stopped."))
		r.mu.Unlock()
		return false
	case finished.State == runner.Stopped && reply.Halt == runner.HaltPaused:
		r.mu.Lock()
		row.State, row.Error = rowStopped, strs.Full(cmp.Or(reply.Failure, "icebath was paused."))
		r.mu.Unlock()
		return true
	case finished.State != runner.Done:
		failRow(r, row, cmp.Or(reply.Failure, "The run ended without an answer."))
		return false
	case reply.Waiting:
		failRow(r, row, "The row stopped to ask a question nobody answers.")
		return false
	case t == nil:
		failRow(r, row, "The row's run did not save a session.")
		return false
	}
	b.keep(r, number, e, given, all, t, reply, usage.Calls, row)
	return false
}

// Key of the setting that has the sandbox of a row start from the image, once the image is readied for every row of the batch that names
// it: empty when the backend commands run on starts from no image, said once in the batch's log
func (b *Batches) image(ctx context.Context, r *running, image string) (string, error) {
	backend, err := b.shells.Configured(r.cfg)
	if err != nil {
		return "", err
	}
	if backend.Image == "" {
		r.warn("The rows name images, but commands run on " + backend.Title + ", which starts from no image, so the images are not used.")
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
		r.say("Readying the image " + image + " on " + backend.Title + ".")
		values := r.cfg.With(&config.Layer{Values: map[string]any{backend.Image: image}})
		if err := backend.Prepare(ctx, values, filepath.Dir(r.record.Dataset), func(line string) { r.say("  " + line) }); err != nil {
			ready.err = fmt.Errorf("The image %s could not be readied: %s", image, strs.Full(err.Error()))
		}
	})
	return backend.Image, ready.err
}

// Every message of the session of a row and those it went on in, as one transcript, and the tokens and money they took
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
		return nil, Usage{}, errors.New("the session is gone")
	}
	var usage Usage
	for _, segment := range segments {
		usage.add(usageOf(segment.GetSession().GetUsage()))
	}
	return export.Merge(segments), usage, nil
}

// Usage of a session as a batch counts it, the money it took as charged when that is known, otherwise as estimated
func usageOf(u *sessionsv1.Usage) Usage {
	return Usage{Input: u.GetInput(), Output: u.GetOutput(), CacheRead: u.GetCacheRead(), CacheWrite: u.GetCacheWrite(),
		Reasoning: u.GetReasoning(), Calls: u.GetApiCalls(), Cost: cmp.Or(u.GetActualCost(), u.GetEstimatedCost())}
}

// Keeps the row that ran: its trajectory added to its batch's file with the statistics of its tools and the model calls of the attempt,
// or, with no reasoning in any reply where the batch asks for some, a mark that it was discarded
func (b *Batches) keep(r *running, number int, e entry, given, all []string, t *sessionsv1.Transcript, reply runner.Reply, calls int64,
	row *Row) {
	messages := counted(t)
	stats := toolsOf(messages)
	reasoning, reasoned := reasoningOf(messages)
	turns, err := export.Trajectory(t, export.Tools(b.tools, r.cfg, t))
	if err != nil {
		failRow(r, row, "The row's trajectory could not be built: "+err.Error())
		return
	}
	if len(turns) < 2 {
		failRow(r, row, "The row's session has no messages.")
		return
	}
	// The user's turn holds the prompt as the dataset gave it, parts and all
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
			failRow(r, row, "The row could not be marked discarded in its batch file: "+err.Error())
			return
		}
		r.mu.Lock()
		row.State, row.Error, row.Calls = rowDiscarded, "None of its replies held reasoning.", stats.calls()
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
		failRow(r, row, "The row's trajectory could not be written: "+err.Error())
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

// Writes the statistics of this run of the batch, as training tools read them, with what its rows took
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

// Says what this run of the batch did: the rows it ran, the trajectories combined, how long it took, the use of each tool, how many replies
// held reasoning, and where its files are
func (b *Batches) summary(r *running, kept, files int, started time.Time) {
	r.mu.Lock()
	ran := r.record.Done + r.record.Discarded + r.record.Failed
	tools, reasoning, discarded, usage := r.tools, r.reasoning, r.record.Discarded, r.record.Usage
	dir := r.record.Folder
	var lines []string
	lines = append(lines, fmt.Sprintf("Rows run this time: %d.", ran), fmt.Sprintf("Trajectories in %s: %d.", combinedFile, kept),
		fmt.Sprintf("Batch files combined: %d.", files), "It took "+strs.Span(time.Since(started).Round(time.Second))+".")
	if len(tools.names) == 0 {
		lines = append(lines, "No tool was called.")
	} else {
		lines = append(lines, "Use of the tools:")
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
		lines = append(lines, fmt.Sprintf("Rows discarded for holding no reasoning: %s.", strs.Thousands(discarded)))
	}
	lines = append(lines, fmt.Sprintf("Tokens: %s in, %s out, %s model calls, %s.", strs.Thousands(usage.Input), strs.Thousands(usage.Output),
		strs.Thousands(usage.Calls), cost(usage.Cost)))
	lines = append(lines, "The results are in "+dir+": the trajectories in "+combinedFile+", each batch's in batch_N.jsonl, and "+
		statisticsFile+" and "+checkpointFile+".")
	r.mu.Unlock()
	for _, line := range lines {
		r.say(line)
	}
}

// Count with its share of the total as a percent with one decimal
func percentOf(part, total int) string {
	return strs.Thousands(part) + " (" + strs.Number(roundTo(float64(part)/float64(total)*100, 1)) + "%)"
}

// Money in dollars as a user reads it
func cost(dollars float64) string {
	if dollars == 0 {
		return "no cost known"
	}
	return fmt.Sprintf("$%.4f", dollars)
}
