package trajectories

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/profile"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Files of a compression in its folder: what it does and how it stands, each trajectory it finished, its log, the lock the icebath that
// runs it holds, and the inputs it took a sample of or made of one file
const (
	jobFile   = "job.json"
	doneFile  = "done.jsonl"
	jobLog    = "job.log"
	jobLock   = "job.lock"
	inputDir  = "input"
	inputFile = "trajectories.jsonl"
)

// Seed a sample is drawn with when the compression names none
const DefaultSeed = 42

// Time as a compression stamps its metrics, to the microsecond with the offset of the zone
const microStamp = "2006-01-02T15:04:05.000000Z07:00"

// Longest the compressions take to stop once icebath stops
const jobStop = 30 * time.Second

// States of a compression
const (
	Running = "running"
	Stopped = "stopped"
	Done    = "done"
	Failed  = "failed"
	// It was running when the icebath that ran it ended
	Cut = "cut"
)

// What a compression shrinks and how, as it was asked
type Options struct {
	// File or folder of JSONL files of trajectories, and where the compressed ones go, beside it with the ending of the settings when empty
	Input  string `json:"input"`
	Output string `json:"output,omitempty"`
	// Tokenizer, budget and size of a summary over the settings', none for theirs
	Tokenizer string `json:"tokenizer,omitempty"`
	Target    int    `json:"target_max_tokens,omitempty"`
	Summary   int    `json:"summary_target_tokens,omitempty"`
	// Percent of the trajectories compressed, chosen with the seed. Every one when zero
	Sample float64 `json:"sample_percent,omitempty"`
	Seed   int64   `json:"seed"`
	// Counts and plans alone, asking for no summary and writing nothing
	Dry bool `json:"dry_run,omitempty"`
	// Provider and model of the profile, provider:model, every summary is asked of. The helper models of Trajectory summaries when empty
	Model string `json:"model,omitempty"`
}

// A compression as its folder keeps it
type Job struct {
	ID string `json:"id"`
	Options
	State   string    `json:"state"`
	Reason  string    `json:"reason,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	// The input is a folder, and the file or folder the compressed trajectories go to with the file of the metrics
	Folder      bool   `json:"folder"`
	Output      string `json:"output_path"`
	MetricsFile string `json:"metrics_path,omitempty"`
	// Trajectories in all and those that ended, and how
	Total      int `json:"total"`
	Done       int `json:"done"`
	Compressed int `json:"compressed"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
	Timeouts   int `json:"timeouts"`
	// Trajectories being compressed now, and the summaries asked for
	Flight int `json:"in_flight"`
	Calls  int `json:"summaries"`
	// What it came to over every trajectory, once it ended
	Totals *Aggregate `json:"aggregate,omitempty"`
	// Process of this computer that runs it while it does
	PID int `json:"pid,omitempty"`
	// It stopped because icebath stopped, not because a user stopped it, so it goes on once icebath runs again
	Resume bool `json:"resume,omitempty"`
	// Folder of its files, not kept in them
	Dir string `json:"-"`
}

// Folder the compressions of the profile keep their files in
func jobsFolder(cfg *config.Config) string {
	return filepath.Join(Folder(cfg), "jobs")
}

// Reads the compression in the folder
func readJob(dir string) (*Job, error) {
	data, err := os.ReadFile(filepath.Join(dir, jobFile))
	if err != nil {
		return nil, err
	}
	var job Job
	if err := json.Unmarshal(data, &job); err != nil {
		return nil, fmt.Errorf("The compression record in %s is unreadable: %v. Remove its folder.", dir, err)
	}
	job.Dir = dir
	if job.State == Running && !lockHeld(filepath.Join(dir, jobLock)) {
		job.State, job.Flight = Cut, 0
		job.Reason = cmp.Or(job.Reason, "The icebath that ran it ended before the compression did.")
	}
	return &job, nil
}

// Whether an icebath holds the lock at the path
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

// Keeps the record of the compression in its folder, replaced whole
func writeJob(job *Job) error {
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(job.Dir, jobFile), append(data, '\n'), 0o600)
}

// One compression going on in this icebath
type job struct {
	cfg    *config.Config
	record *Job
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
		j.say("The compression record could not be saved: " + err.Error())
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

// Stops the compression as icebath stops, to go on once icebath runs again, unless a user stopped it first
func (j *job) halt(why string) {
	j.mu.Lock()
	if j.why == "" {
		j.why, j.record.Resume = why, true
	}
	j.mu.Unlock()
	j.cancel()
}

var (
	ErrDown  = errors.New("The trajectories service is down here, so the compression did not start. Bring it up on the Services screen, /services.")
	ErrNoJob = errors.New("There is no compression with that id. The profile's compressions are on the Trajectories screen.")
)

// Longest the compressions take to stop once icebath stops, which the service of the runner that holds them waits
const Stopping = jobStop

// Takes compressions while icebath runs, until the context ends. Then stops those going on, the trajectories they finished kept, and waits
// for them
func (t *Trajectories) Hold(ctx context.Context) error {
	t.mu.Lock()
	t.ctx = ctx
	t.mu.Unlock()
	t.resume()
	t.mu.Lock()
	t.up = ctx.Err() == nil
	t.mu.Unlock()
	<-ctx.Done()
	t.mu.Lock()
	t.ctx, t.up = nil, false
	live := make([]*job, 0, len(t.live))
	for _, j := range t.live {
		live = append(live, j)
	}
	t.mu.Unlock()
	for _, j := range live {
		j.halt("icebath stopped, so the compression stopped. It resumes when icebath runs again.")
	}
	t.group.Wait()
	return nil
}

// Goes on with the compressions of every profile that stopped because icebath stopped, as the service starts again
func (t *Trajectories) resume() {
	names, err := profile.Names(t.config)
	if err != nil {
		log.Warn().Err(err).Msg("The profiles could not be read, so interrupted compressions do not resume")
		return
	}
	for _, name := range names {
		cfg := t.config.In(name)
		for _, stopped := range t.Jobs(cfg) {
			if stopped.State != Stopped || !stopped.Resume {
				continue
			}
			if _, err := t.Continue(cfg, stopped.ID); err != nil {
				log.Warn().Str("profile", name).Str("compression", stopped.ID).Err(err).Msg("A compression interrupted by an icebath stop could not resume")
			}
		}
	}
}

// What a compression takes that it leaves empty, as the settings of the profile say
func Defaults(cfg *config.Config) Options {
	return Options{Tokenizer: cfg.GetString(trajectoriesconfig.Tokenizer), Target: cfg.GetInt(trajectoriesconfig.Target),
		Summary: cfg.GetInt(trajectoriesconfig.Summary), Seed: DefaultSeed}
}

// File or folder the compressed trajectories of the input go to, as the options name it, otherwise beside the input with the ending of the
// settings: a file's stem with the ending and .jsonl, a folder's name with the ending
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

// Helper models of the profile, through which the summaries are asked for
func (t *Trajectories) helpers(cfg *config.Config) *auxiliary.Client {
	return &auxiliary.Client{Tasks: t.tasks, Config: cfg, Providers: t.providers, Transports: t.transports, Credentials: t.credentials}
}

// Starts a compression of a file or a folder of trajectories. What it is kept as
func (t *Trajectories) Compress(cfg *config.Config, o Options) (*Job, error) {
	o.Input = filepath.Clean(fsx.ExpandHome(strings.TrimSpace(o.Input)))
	info, err := os.Stat(o.Input)
	switch {
	case strings.TrimSpace(o.Input) == "" || o.Input == ".":
		return nil, errors.New("Give the trajectory file or folder to compress.")
	case err != nil:
		return nil, fmt.Errorf("There is no file or folder %s.", o.Input)
	case o.Sample < 0 || o.Sample > 100:
		return nil, errors.New("The sample is a percent of the trajectories, from more than 0 up to 100.")
	case o.Target < 0 || o.Summary < 0:
		return nil, errors.New("The budget and the size of a summary can't be fewer than none.")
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
		return nil, fmt.Errorf("The folder %s has no trajectory JSONL files.", o.Input)
	}
	s := settingsOf(cfg, o)
	// Tokens are counted as the model that is trained counts them, which only the user can name
	if strings.TrimSpace(s.Tokenizer) == "" {
		return nil, errors.New("Give the tokenizer for the model you train: a Hugging Face repository or a local tokenizer folder.")
	}
	record := &Job{ID: strs.Random(10), Options: o, State: Running, Started: time.Now(), Folder: folder,
		Output: outputOf(o.Input, folder, o, s.Suffix), PID: os.Getpid()}
	record.Dir = filepath.Join(jobsFolder(cfg), record.ID)
	if fsx.Within(record.Output, o.Input) && folder {
		return nil, errors.New("The output can't be inside the input folder. Give another output.")
	}
	if err := os.MkdirAll(record.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("The compression folder could not be created: %v.", err)
	}
	if err := t.spawn(cfg, record); err != nil {
		os.RemoveAll(record.Dir)
		return nil, err
	}
	return t.Job(cfg, record.ID)
}

// Goes on with a compression that stopped, failed or was cut short: the trajectories it finished are not compressed again
func (t *Trajectories) Continue(cfg *config.Config, id string) (*Job, error) {
	record, err := readJob(filepath.Join(jobsFolder(cfg), filepath.Base(strings.TrimSpace(id))))
	if err != nil {
		return nil, ErrNoJob
	}
	switch record.State {
	case Running:
		return nil, errors.New("The compression is already running.")
	case Done:
		return nil, errors.New("The compression is done. Start another to compress again.")
	}
	record.State, record.Reason, record.Ended, record.PID, record.Flight, record.Resume = Running, "", time.Time{}, os.Getpid(), 0, false
	if err := t.spawn(cfg, record); err != nil {
		return nil, err
	}
	return t.Job(cfg, record.ID)
}

// Starts the compression going here: its lock taken, its record kept, and its trajectories compressed in the background
func (t *Trajectories) spawn(cfg *config.Config, record *Job) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx == nil {
		return ErrDown
	}
	k := cfg.Profile() + "/" + record.ID
	if t.live[k] != nil {
		return errors.New("The compression is already running.")
	}
	release, ok, err := fsx.TryLock(filepath.Join(record.Dir, jobLock))
	if err != nil {
		return fmt.Errorf("The compression could not lock its folder: %v.", err)
	}
	if !ok {
		return errors.New("Another icebath on this computer is running the compression.")
	}
	if err := writeJob(record); err != nil {
		release()
		return fmt.Errorf("The compression record could not be saved: %v.", err)
	}
	ctx, cancel := context.WithCancel(t.ctx)
	j := &job{cfg: cfg, record: record, cancel: cancel, over: make(chan struct{}), log: logs.Lines(cfg, filepath.Join(record.Dir, jobLog), true)}
	t.live[k] = j
	t.group.Add(1)
	go func() {
		defer t.group.Done()
		defer close(j.over)
		defer release()
		defer func() {
			t.mu.Lock()
			delete(t.live, k)
			t.mu.Unlock()
			j.mu.Lock()
			j.log.Close()
			j.log = nil
			j.mu.Unlock()
		}()
		t.run(ctx, j)
	}()
	return nil
}

// The compression going on here of the profile and the id, nil for none
func (t *Trajectories) going(name, id string) *job {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.live[name+"/"+id]
}

// Whether the profile keeps a compression of the id
func (t *Trajectories) Exists(cfg *config.Config, id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && id == filepath.Base(id) && fsx.IsFile(filepath.Join(jobsFolder(cfg), id, jobFile))
}

// Whether the compression of the profile of the id runs in this icebath
func (t *Trajectories) Here(cfg *config.Config, id string) bool {
	return t.going(cfg.Profile(), id) != nil
}

// The compression of the profile of the id as it stands. ErrNoJob for none
func (t *Trajectories) Job(cfg *config.Config, id string) (*Job, error) {
	id = filepath.Base(strings.TrimSpace(id))
	if j := t.going(cfg.Profile(), id); j != nil {
		j.mu.Lock()
		record := *j.record
		j.mu.Unlock()
		return &record, nil
	}
	record, err := readJob(filepath.Join(jobsFolder(cfg), id))
	if err != nil {
		return nil, ErrNoJob
	}
	return record, nil
}

// Compressions of the profile, newest first
func (t *Trajectories) Jobs(cfg *config.Config) []*Job {
	entries, _ := os.ReadDir(jobsFolder(cfg))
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

// Stops the compression going on here, the trajectories it finished kept
func (t *Trajectories) Stop(cfg *config.Config, id string) (string, error) {
	j := t.going(cfg.Profile(), filepath.Base(strings.TrimSpace(id)))
	if j == nil {
		record, err := t.Job(cfg, id)
		if err != nil {
			return "", err
		}
		if record.State == Running {
			return "", errors.New("The compression runs in another icebath on this computer. Stop it there.")
		}
		return "The compression is not running.", nil
	}
	j.stop("You stopped the compression.")
	select {
	case <-j.over:
	case <-time.After(jobStop):
		return "The compression is stopping after its current trajectories finish.", nil
	}
	return "Stopped the compression. Continue it to compress the trajectories left.", nil
}

// Forgets a compression that is not going on, what it wrote kept
func (t *Trajectories) Remove(cfg *config.Config, id string) (string, error) {
	record, err := t.Job(cfg, id)
	if err != nil {
		return "", err
	}
	if record.State == Running {
		return "", errors.New("The compression is running. Stop it first.")
	}
	if err := os.RemoveAll(record.Dir); err != nil {
		return "", fmt.Errorf("The compression folder could not be removed: %v.", err)
	}
	return "Forgot the compression. What it wrote stays at " + record.Output + ".", nil
}

// Compresses the trajectories and waits for the compression to end, stopping it when the context ends first. How it ended
func (t *Trajectories) Run(ctx context.Context, cfg *config.Config, o Options) (*Job, error) {
	record, err := t.Begin(ctx, cfg, o)
	if err != nil {
		return nil, err
	}
	return t.Follow(ctx, cfg, record.ID)
}

// Starts a compression as Compress does once the service of the compressions runs here, for what asks as icebath starts
func (t *Trajectories) Begin(ctx context.Context, cfg *config.Config, o Options) (*Job, error) {
	if err := t.awaitUp(ctx); err != nil {
		return nil, err
	}
	return t.Compress(cfg, o)
}

// Waits a minute at most for the service of the compressions to run here and to have gone on with those icebath's stop interrupted, as it
// starts with icebath beside what may ask it, such as a batch going on again
func (t *Trajectories) awaitUp(ctx context.Context) error {
	deadline := time.NewTimer(time.Minute)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		t.mu.Lock()
		up := t.up
		t.mu.Unlock()
		if up {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return ErrDown
		case <-tick.C:
		}
	}
}

// Waits for the compression of the id to end, going on with it first when it stopped, failed or was cut short, and stopping it when the
// context ends first. How it ended. One going on in another icebath can't be waited for here
func (t *Trajectories) Follow(ctx context.Context, cfg *config.Config, id string) (*Job, error) {
	record, err := t.Job(cfg, id)
	if err != nil {
		return nil, err
	}
	if record.State != Done && record.State != Running {
		if err := t.awaitUp(ctx); err != nil {
			return nil, err
		}
		// The service may have gone on with it by itself as it came up, and even ended it since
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
			return nil, fmt.Errorf("The compression %s is running in another icebath, so it can't be followed here.", record.ID)
		}
		return now, err
	}
	select {
	case <-j.over:
	case <-ctx.Done():
		j.stop("What asked for the compression stopped, so the compression stopped.")
		<-j.over
	}
	return t.Job(cfg, record.ID)
}

// Files of trajectories the compressions of the profile wrote that are there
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

// The JSONL files of a folder, by name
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

// One line of a file of trajectories and its number
type line struct {
	file  string
	n     int
	value any
}

// Lines of a file of trajectories as Python reads lines, numbered from start: a blank one skipped, one that is no JSON told and skipped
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

// Writes one JSON line for each value, the file the owner's alone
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

// About percent of the values in an order chance gives, at least one and at most all, as the compressor of the training sets samples them
func sample(rng *rand.Rand, values []any, percent float64) []any {
	k := min(max(1, int(float64(len(values))*percent/100)), len(values))
	picked := slices.Clone(values)
	for i := range k {
		j := i + rng.IntN(len(picked)-i)
		picked[i], picked[j] = picked[j], picked[i]
	}
	return picked[:k]
}

// The files the compression works on, made the first time it runs: a file's lines, sampled when asked, written in its folder as one file;
// a folder's files as they are, or sampled each into its folder
func (t *Trajectories) inputs(j *job) ([]string, error) {
	r, dir := j.record, filepath.Join(j.record.Dir, inputDir)
	warn := func(name string) func(int, error) {
		return func(n int, err error) {
			j.say(fmt.Sprintf("Skipped line %[2]d in %[1]s because it is not JSON: %[3]v.", name, n, err))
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
		j.say(fmt.Sprintf("Read %s from %s.", strs.Count(len(values), "trajectory"), filepath.Base(r.Input)))
		if r.Sample > 0 {
			total := len(values)
			values = sample(rand.New(rand.NewPCG(uint64(r.Seed), 0)), values, r.Sample)
			j.say(fmt.Sprintf("Sampled %s, %s%% of %d.", strs.Count(len(values), "trajectory"), strs.Number(r.Sample), total))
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
	j.say(fmt.Sprintf("Sampled %s of %d, %s%% of each file.", strs.Count(sampled, "trajectory"), original, strs.Number(r.Sample)))
	return out, nil
}

// A trajectory the compression finished, as its record of them keeps it
type outcome struct {
	File    string          `json:"file"`
	Line    int             `json:"line"`
	Entry   json.RawMessage `json:"entry,omitempty"`
	Dropped bool            `json:"dropped,omitempty"`
	Failed  bool            `json:"failed,omitempty"`
	Timeout bool            `json:"timeout,omitempty"`
	Metrics *Metrics        `json:"metrics,omitempty"`
}

// What the compression finished before, by file and line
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

// Runs the compression: its inputs made, the tokenizer and the helper models readied, every trajectory not finished before compressed by
// as many at once as the settings say, each kept as it ends, then the compressed files and the metrics written
func (t *Trajectories) run(ctx context.Context, j *job) {
	cfg, r := j.cfg, j.record
	s := settingsOf(cfg, r.Options)
	started := time.Now()
	if r.Dry {
		j.say("Planning a compression of " + r.Input + " without asking for any summary or writing anything.")
	} else {
		j.say("Compressing " + r.Input + " into " + r.Output + ".")
	}
	files, err := t.inputs(j)
	if err != nil {
		t.end(j, Failed, "The trajectories could not be read: "+err.Error())
		return
	}
	model, err := t.tokenizers.Named(ctx, cfg, s.Tokenizer)
	if err != nil {
		t.end(j, Failed, fmt.Sprintf("The tokenizer %s could not be loaded: %s", s.Tokenizer, strs.Full(err.Error())))
		return
	}
	j.say("Counting tokens with the tokenizer " + s.Tokenizer + ".")
	c := &compressor{s: s, count: model.Text}
	if !r.Dry {
		c.helpers, c.pinned = t.helpers(cfg), r.Model
		if c.pinned != "" {
			route, err := c.helpers.Pinned(trajectoriesconfig.Task, c.pinned)
			if err != nil {
				t.end(j, Failed, err.Error())
				return
			}
			j.say("Every summary is asked of " + route.Model + " of " + route.Provider + ".")
		} else if !c.helpers.Resolves(ctx, trajectoriesconfig.Task) {
			t.end(j, Failed, "No helper model can write the summaries. Connect a provider with /providers, or pick a model for "+
				"Trajectory summaries under Helper models in /settings.")
			return
		}
	}
	var all []line
	for _, file := range files {
		lines, err := readLines(file, 0, func(n int, err error) {
			j.say(fmt.Sprintf("Skipped line %[2]d in %[1]s because it is not JSON: %[3]v.", filepath.Base(file), n, err))
		})
		if err != nil {
			t.end(j, Failed, "The trajectories could not be read: "+err.Error())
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
		j.say(fmt.Sprintf("%s of %d were finished before and are not compressed again.", strs.Count(len(all)-len(pending), "trajectory"),
			len(all)))
	}
	j.say(fmt.Sprintf("%s to go, %d at a time, to a budget of %s tokens with summaries of about %d.", strs.Count(len(pending), "trajectory"),
		s.Concurrency, strs.Thousands(s.Target), s.Summary))
	record, err := os.OpenFile(filepath.Join(r.Dir, doneFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.end(j, Failed, "The finished trajectories record could not be opened: "+err.Error())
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
	// The record is kept every little while as the trajectories end, so the screens of other icebaths follow it. A keeping under way when
	// they all ended is waited for, so it never lands over the record of how the compression ended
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
		why := cmp.Or(j.why, "The compression was stopped.")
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
			t.end(j, Failed, "The compressed trajectories could not be written: "+err.Error())
			return
		}
	}
	t.report(j, totals)
	t.end(j, Done, "")
}

// Counts a trajectory that ended in the record of the compression and its totals, the record of the compression held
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

// Compresses one trajectory within the time the settings give it: what it came to, false when the compression stopped first so it is done
// again when it goes on. One that took too long is dropped, one that failed kept as it was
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
		j.say(fmt.Sprintf("Left out the trajectory of %s, line %d: it took longer than %s.", out.File, out.Line, strs.Span(limit)))
		out.Dropped, out.Timeout = true, true
	case res.err != nil:
		j.say(fmt.Sprintf("The trajectory in %s, line %d, was not changed: %v.", out.File, out.Line, res.err))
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

// Writes the compressed trajectories: each input file's in the order they came, those dropped left out, into the output folder under its
// name or for one file into the output file. Then the metrics, as the settings ask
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
	j.say("Wrote the metrics to " + metrics + ".")
	return nil
}

// Says what the compression came to, as the report of the compressor of the training sets says it
func (t *Trajectories) report(j *job, a *Aggregate) {
	total := max(a.Total, 1)
	percent := func(n int) string { return strs.Number(rounded(float64(n)/float64(total)*100, 1)) + "%" }
	lines := []string{
		fmt.Sprintf("Trajectories: %d, compressed %d (%s), under the budget %d (%s), still over it %d (%s), failed %d.", a.Total, a.Compressed,
			percent(a.Compressed), a.Skipped, percent(a.Skipped), a.OverLimit, percent(a.OverLimit), a.Failed),
		fmt.Sprintf("Tokens: %s before, %s after, %s saved, %s of what they were.", strs.Thousands(a.TokensBefore),
			strs.Thousands(a.TokensAfter), strs.Thousands(a.TokensSaved), strs.Number(rounded(share(a.TokensAfter, a.TokensBefore)*100, 1))+"%"),
		fmt.Sprintf("Turns: %s before, %s after, %s removed.", strs.Thousands(a.TurnsBefore), strs.Thousands(a.TurnsAfter),
			strs.Thousands(a.TurnsRemoved)),
		fmt.Sprintf("Summaries: %d asked, %d failed.", a.Calls, a.Errors),
		"It took " + strs.Span(time.Duration(a.Seconds*float64(time.Second)).Round(time.Second)) + ".",
	}
	if len(a.Ratios) > 0 {
		ratios, saved := a.Spread()
		ratio := func(f float64) string { return strconv.FormatFloat(f*100, 'f', 2, 64) + "%" }
		lines = append(lines, fmt.Sprintf("Ratios: least %s, most %s, middle %s.", ratio(ratios[0]), ratio(ratios[1]), ratio(ratios[2])),
			fmt.Sprintf("Tokens saved: least %s, most %s, middle %s.", strs.Thousands(saved[0]), strs.Thousands(saved[1]),
				strs.Thousands(saved[2])))
	}
	for _, line := range lines {
		j.say(line)
	}
}

// Ends the compression in the state, saying why when it did not end done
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
		j.say("The compression ended.")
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
