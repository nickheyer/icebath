package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Source is the runner delivery source identifier for Teams meeting summaries.
const Source = "teams-pipeline"

// Final marks a permanent job error; Later marks a transient error eligible for retry.
type (
	Final struct{ Text string }
	Later struct{ Text string }
)

func (f *Final) Error() string { return f.Text }
func (l *Later) Error() string { return l.Text }

// Helpers bundles external registries used for summarization and delivery.
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
}

// Happened describes a pipeline lifecycle event emitted to monitoring.
type Happened struct {
	// notified, completed, failed, retrying, delivered, or lost
	Kind    string
	Profile string
	// True when a delivery destination failed.
	Failed bool
}

// Event kinds emitted to monitoring.
const (
	HappenedNotified  = "notified"
	HappenedCompleted = "completed"
	HappenedFailed    = "failed"
	HappenedRetrying  = "retrying"
	HappenedDelivered = "delivered"
	HappenedLost      = "lost"
)

// Counts tracks per-profile pipeline counters since process startup.
type Counts struct {
	Notified, Completed, Failed, Retrying, Delivered, Undelivered int64
}

// runningJob tracks an active job execution so Halt and Stop can cancel it and wait for it to finish.
type runningJob struct {
	profile string
	cancel  context.CancelFunc
	done    chan struct{}
}

// Pipeline coordinates Teams meeting notifications, transcript retrieval, summarization, and delivery.
type Pipeline struct {
	config  *config.Config
	host    *runner.Runner
	speech  *speech.Speech
	graphs  *msgraph.Registry
	helpers Helpers

	mu     sync.Mutex
	counts map[string]*Counts
	// Active job executions keyed by job ID.
	busy map[string]*runningJob
	told atomic.Pointer[func(Happened)]
	// Wakes the service when a notification creates a job.
	wake chan struct{}
	// Registers state.json watches on the runner once.
	watched sync.Once
}

func New(cfg *config.Config, host *runner.Runner, voices *speech.Speech, graphs *msgraph.Registry, helpers Helpers) *Pipeline {
	return &Pipeline{config: cfg, host: host, speech: voices, graphs: graphs, helpers: helpers,
		counts: map[string]*Counts{}, busy: map[string]*runningJob{}, wake: make(chan struct{}, 1)}
}

// Telling registers the monitoring callback for pipeline events.
func (p *Pipeline) Telling(tell func(Happened)) {
	p.told.Store(&tell)
}

// tell increments per-profile counters and emits the event to monitoring.
func (p *Pipeline) tell(happened Happened) {
	p.mu.Lock()
	counts := p.counts[happened.Profile]
	if counts == nil {
		counts = &Counts{}
		p.counts[happened.Profile] = counts
	}
	switch happened.Kind {
	case HappenedNotified:
		counts.Notified++
	case HappenedCompleted:
		counts.Completed++
	case HappenedFailed:
		counts.Failed++
	case HappenedRetrying:
		counts.Retrying++
	case HappenedDelivered:
		if happened.Failed {
			counts.Undelivered++
		} else {
			counts.Delivered++
		}
	}
	p.mu.Unlock()
	if tell := p.told.Load(); tell != nil {
		(*tell)(happened)
	}
}

// Counted returns a snapshot of per-profile pipeline counters.
func (p *Pipeline) Counted() map[string]Counts {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]Counts{}
	for profile, counts := range p.counts {
		out[profile] = *counts
	}
	return out
}

// scrubbed copies the raw Graph notification payload with clientState and encryptedContent removed.
func scrubbed(n graph.Notification) json.RawMessage {
	var raw map[string]any
	if json.Unmarshal(n.Raw, &raw) != nil {
		return nil
	}
	delete(raw, "clientState")
	delete(raw, "encryptedContent")
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	return data
}

// Notified records incoming Graph notifications as pending jobs, emits monitoring events, and wakes the runner.
func (p *Pipeline) Notified(ctx context.Context, cfg *config.Config, batch []graph.Notification) error {
	made := 0
	err := Update(ctx, cfg, func(state *State) error {
		for _, n := range batch {
			if n.Lifecycle != "" {
				continue
			}
			key := graph.ReceiptKey(n)
			if slices.ContainsFunc(state.Sorted(), func(job *Job) bool { return job.Event == key }) {
				continue
			}
			now := time.Now().UTC()
			state.Jobs[jobID()] = &Job{Event: key, Change: strs.Filled(n.Change, "graph.notification"), Subscription: n.Subscription,
				Resource: n.Resource, Status: Received, Created: now, Updated: now, Meeting: MeetingOf(n), Notification: scrubbed(n)}
			made++
		}
		for id, job := range state.Jobs {
			job.ID = id
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, n := range batch {
		if n.Lifecycle == graph.Removed {
			p.tell(Happened{Kind: HappenedLost, Profile: cfg.Profile()})
		}
	}
	for range made {
		p.tell(Happened{Kind: HappenedNotified, Profile: cfg.Profile()})
	}
	if made > 0 {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// jobID mints a new job id: teams-job- and twelve random hex digits
func jobID() string {
	raw := make([]byte, 6)
	rand.Read(raw)
	return "teams-job-" + hex.EncodeToString(raw)
}

// save applies change to job in state.json and updates job with the persisted copy.
func (p *Pipeline) save(ctx context.Context, cfg *config.Config, job *Job, change func(job *Job)) error {
	return Update(ctx, cfg, func(state *State) error {
		kept := state.Jobs[job.ID]
		if kept == nil {
			return &Final{Text: "Job " + job.ID + " no longer exists."}
		}
		change(kept)
		kept.Updated = time.Now().UTC()
		*job = *kept
		return nil
	})
}

// passing reports whether err is transient and eligible for retry.
func passing(err error) bool {
	if _, ok := errors.AsType[*Later](err); ok {
		return true
	}
	if failure, ok := errors.AsType[*msgraph.Failure](err); ok {
		return failure.Passing()
	}
	if _, ok := errors.AsType[*NotFound](err); ok {
		return true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	return strings.Contains(err.Error(), "could not be reached")
}

// Holds reports why profile has active meeting summarization work in progress, or empty when idle.
func (p *Pipeline) Holds(profile string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, active := range p.busy {
		if active.profile == profile {
			return "The profile is summarizing a Teams meeting. Wait for it to finish."
		}
	}
	return ""
}

// Halt cancels active meeting jobs for profile (or all profiles when empty) and returns the number interrupted.
func (p *Pipeline) Halt(profile string) int {
	p.mu.Lock()
	var list []*runningJob
	for _, active := range p.busy {
		if profile == "" || active.profile == profile {
			list = append(list, active)
		}
	}
	p.mu.Unlock()
	for _, active := range list {
		active.cancel()
	}
	return len(list)
}

// Stop cancels all active meeting jobs for profile and waits for them to finish before profile directory changes.
func (p *Pipeline) Stop(profile string) error {
	p.mu.Lock()
	var list []*runningJob
	for _, active := range p.busy {
		if active.profile == profile {
			list = append(list, active)
		}
	}
	p.mu.Unlock()
	for _, active := range list {
		active.cancel()
	}
	for _, active := range list {
		<-active.done
	}
	return nil
}

// admit registers a meeting job before checking the pause state, so Halt can see all admitted jobs.
func (p *Pipeline) admit(ctx context.Context, profile, id string) (context.Context, func(), error) {
	runCtx, cancel := context.WithCancel(ctx)
	active := &runningJob{profile: profile, cancel: cancel, done: make(chan struct{})}
	p.mu.Lock()
	if p.busy[id] != nil {
		p.mu.Unlock()
		cancel()
		return nil, nil, errors.New("Job " + id + " is already running.")
	}
	p.busy[id] = active
	p.mu.Unlock()
	finish := func() {
		cancel()
		p.mu.Lock()
		delete(p.busy, id)
		p.mu.Unlock()
		close(active.done)
	}
	// Re-check pause state after registration to close the admission race. Once admitted, only the pause dispatcher decides whether to
	// interrupt active jobs through Halt.
	if p.host != nil {
		if why := p.host.Held(profile); why != "" {
			finish()
			return nil, nil, errors.New(why)
		}
	}
	return runCtx, finish, nil
}

// Run executes the summary pipeline for job id, resending to all destinations if force is true.
// Transient errors schedule an exponential-backoff retry until Retries is exhausted.
func (p *Pipeline) Run(ctx context.Context, cfg *config.Config, id string, force bool) (Job, error) {
	runCtx, finish, err := p.admit(ctx, cfg.Profile(), id)
	if err != nil {
		return Job{}, err
	}
	defer finish()
	state, err := Load(cfg)
	if err != nil {
		return Job{}, err
	}
	kept := state.Jobs[id]
	if kept == nil {
		return Job{}, fmt.Errorf("Job %s not found.", id)
	}
	job := *kept
	ranErr := p.run(runCtx, cfg, &job, state, force)
	if ranErr == nil {
		p.tell(Happened{Kind: HappenedCompleted, Profile: cfg.Profile()})
		return job, nil
	}
	switch {
	case errors.Is(runCtx.Err(), context.Canceled):
		// Re-queue on cancellation, preserving Delivering once a summary exists so resume skips refetching and summarizing.
		status := Received
		if job.Summary != nil {
			status = Delivering
		}
		p.save(context.Background(), cfg, &job, func(j *Job) { j.Status = status })
		return job, runCtx.Err()
	case runCtx.Err() != nil:
		ranErr = &Later{Text: "The meeting job exceeded the run time limit and will be retried later."}
	}
	tries := max(cfg.GetInt(pipelineconfig.Retries), 1)
	wait := cfg.GetDuration(pipelineconfig.TranscriptWait)
	err = p.save(context.Background(), cfg, &job, func(j *Job) {
		j.Tries++
		j.Error, j.Retryable = strs.Full(ranErr.Error()), passing(ranErr)
		if j.Retryable && j.Tries < tries {
			j.Status, j.Next = Retrying, time.Now().UTC().Add(wait<<min(j.Tries-1, 10))
			return
		}
		j.Status, j.Next, j.Retryable = Failed, time.Time{}, false
	})
	if err != nil {
		return job, err
	}
	if job.Status == Retrying {
		p.tell(Happened{Kind: HappenedRetrying, Profile: cfg.Profile()})
	} else {
		p.tell(Happened{Kind: HappenedFailed, Profile: cfg.Profile()})
	}
	return job, ranErr
}

// run executes one pipeline pass for job.
func (p *Pipeline) run(ctx context.Context, cfg *config.Config, job *Job, state *State, force bool) error {
	var client *msgraph.Client
	meeting := job.Meeting
	if force || job.Summary == nil || job.Status != Delivering {
		var err error
		if client, err = p.Client(cfg); err != nil {
			return &Final{Text: err.Error()}
		}
		scratch, err := os.MkdirTemp("", "icebath-teams-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(scratch)
		if err := p.save(ctx, cfg, job, func(j *Job) { j.Status, j.Error = Resolving, "" }); err != nil {
			return err
		}
		if meeting, err = Resolve(ctx, client, job.Meeting); err != nil {
			return err
		}
		if err := p.save(ctx, cfg, job, func(j *Job) { j.Meeting, j.Status = meeting, Fetching }); err != nil {
			return err
		}
		var found []Artifact
		artifact, text, err := Transcript(ctx, client, meeting, scratch)
		if err != nil {
			return err
		}
		strategy := "transcript_first"
		if artifact != nil && utf8.RuneCountInString(strings.TrimSpace(text)) >= cfg.GetInt(pipelineconfig.TranscriptMinChars) {
			found = append(found, *artifact)
		} else {
			text = ""
			if cfg.GetBool(pipelineconfig.TranscriptRequired) || !cfg.GetBool(pipelineconfig.RecordingFallback) {
				return &Later{Text: "Teams does not have a transcript for meeting " + meeting.ID + " yet."}
			}
			strategy = "recording_stt_fallback"
			if text, found, err = p.fromRecording(ctx, cfg, client, job, meeting, scratch); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(meetingsDir(cfg), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(TranscriptPath(cfg, job.ID), []byte(text+"\n"), 0o600); err != nil {
			return err
		}
		if record, err := CallRecord(ctx, client, meeting.CallRecord); err != nil {
			return err
		} else if record != nil {
			found = append(found, *record)
		}
		if err := p.save(ctx, cfg, job, func(j *Job) { j.Strategy, j.Status = strategy, Summarizing }); err != nil {
			return err
		}
		aux := &auxiliary.Client{Tasks: p.helpers.Tasks, Config: cfg, Providers: p.helpers.Providers, Transports: p.helpers.Transports,
			Credentials: p.helpers.Credentials}
		summary, err := summarize(ctx, aux, meeting, text, found)
		if err != nil {
			return err
		}
		summary.Title = strs.Filled(meeting.Subject, "Meeting "+meeting.ID)
		summary.Start, summary.End, summary.Participants, summary.Artifacts = meeting.Start, meeting.End, meeting.Participants, found
		summary.Metrics = map[string]any{"artifact_count": len(found)}
		for _, a := range found {
			for key, value := range a.Metrics {
				summary.Metrics[key] = value
			}
		}
		if err := os.WriteFile(SummaryPath(cfg, job.ID), []byte(summary.Markdown(meeting.ID)+"\n"), 0o600); err != nil {
			return err
		}
		if err := p.save(ctx, cfg, job, func(j *Job) { j.Summary, j.Status = &summary, Delivering }); err != nil {
			return err
		}
	}
	var problems []string
	for _, s := range p.sinks(cfg, client, job) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !s.on {
			continue
		}
		key := sinkKey(s.name, meeting.ID)
		existing := state.Sinks[key]
		if existing.Record != nil && !force {
			continue
		}
		record, err := s.write(ctx, existing.Record)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			problems = append(problems, s.name+": "+strs.Full(err.Error()))
			continue
		}
		// Record sink state so retries update the existing target rather than posting duplicates.
		if err := Update(context.Background(), cfg, func(state *State) error {
			state.Sinks[key] = Sink{Record: record, At: time.Now().UTC()}
			return nil
		}); err != nil {
			problems = append(problems, s.name+" accepted the summary, but saving its sink record failed (a retry may repost it): "+
				strs.Full(err.Error()))
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p.deliver(ctx, cfg, job, force)
	if err := p.save(ctx, cfg, job, func(j *Job) {
		j.Status, j.Next, j.Retryable = Completed, time.Time{}, false
		j.Error = strings.Join(problems, " ")
	}); err != nil {
		return err
	}
	if err := Update(ctx, cfg, func(state *State) error {
		prune(cfg, state, cfg.GetInt(pipelineconfig.Keep))
		return nil
	}); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Failed to prune expired Teams pipeline jobs")
	}
	return nil
}

// fromRecording downloads the newest recording, extracts audio with ffmpeg if needed, and transcribes it.
func (p *Pipeline) fromRecording(ctx context.Context, cfg *config.Config, client *msgraph.Client, job *Job, m Meeting, scratch string) (string,
	[]Artifact, error) {
	if err := p.save(ctx, cfg, job, func(j *Job) { j.Status = Downloading }); err != nil {
		return "", nil, err
	}
	recordings, err := Recordings(ctx, client, m)
	if err != nil {
		return "", nil, err
	}
	if len(recordings) == 0 {
		return "", nil, &Later{Text: "Teams has neither a transcript nor a recording for meeting " + m.ID + " yet."}
	}
	recording := recordings[0]
	name := filepath.Base(strs.Filled(recording.Name, recording.ID+".mp4"))
	if name == "." || name == ".." || name == string(filepath.Separator) {
		name = "recording.mp4"
	}
	file := filepath.Join(scratch, name)
	if err := download(ctx, client, m, recording, file, ""); err != nil {
		return "", nil, err
	}
	audio := file
	switch strings.ToLower(filepath.Ext(file)) {
	case ".wav", ".mp3", ".m4a", ".ogg", ".flac", ".aac", ".webm":
	default:
		ffmpeg := p.speech.Job(cfg).FFmpeg(ctx)
		if ffmpeg == "" {
			return "", nil, &Later{Text: "ffmpeg is required to extract audio from recordings, but it is not installed."}
		}
		audio = strings.TrimSuffix(file, filepath.Ext(file)) + ".wav"
		out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", file, "-vn", "-ac", "1", "-ar", "16000",
			audio).CombinedOutput()
		if err != nil {
			return "", nil, &Later{Text: "ffmpeg failed to extract audio from the recording: " + strs.Line(strings.TrimSpace(string(out)))}
		}
	}
	if err := p.save(ctx, cfg, job, func(j *Job) { j.Status = Transcribing }); err != nil {
		return "", nil, err
	}
	heard := p.speech.Job(cfg).Transcribe(ctx, audio, "", "teams-pipeline")
	if !heard.Success {
		return "", nil, &Later{Text: "Speech-to-text transcription failed: " + strs.Full(heard.Error)}
	}
	if strings.TrimSpace(heard.Text) == "" {
		return "", nil, &Later{Text: "Speech-to-text transcription returned empty text."}
	}
	return strings.TrimSpace(heard.Text), []Artifact{recording}, nil
}

// Fetched contains the results of a dry-run meeting lookup.
type Fetched struct {
	Meeting    Meeting
	Transcript *Artifact
	Text       string
	Recordings []Artifact
	CallRecord *Artifact
}

// Fetch resolves a meeting and retrieves its transcript, recordings, and call record without saving state.
func (p *Pipeline) Fetch(ctx context.Context, cfg *config.Config, ref Meeting) (Fetched, error) {
	client, err := p.Client(cfg)
	if err != nil {
		return Fetched{}, err
	}
	meeting, err := Resolve(ctx, client, ref)
	if err != nil {
		return Fetched{}, err
	}
	out := Fetched{Meeting: meeting}
	scratch, err := os.MkdirTemp("", "icebath-teams-")
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(scratch)
	artifact, text, err := Transcript(ctx, client, meeting, scratch)
	if err != nil {
		return out, err
	}
	out.Transcript = artifact
	out.Text = text
	if out.Recordings, err = Recordings(ctx, client, meeting); err != nil {
		return out, err
	}
	out.CallRecord, err = CallRecord(ctx, client, ref.CallRecord)
	return out, err
}

// Ask queues an on-demand summarization job for a meeting identified by ID or join URL.
func (p *Pipeline) Ask(ctx context.Context, cfg *config.Config, ref Meeting) (Job, error) {
	if ref.ID == "" && ref.JoinURL == "" {
		return Job{}, errors.New("Provide a meeting ID or join URL.")
	}
	raw, _ := json.Marshal(map[string]any{"meeting": ref, "asked": time.Now().UTC()})
	now := time.Now().UTC()
	// Resolve fills in meeting details during job execution when only a join URL is given.
	job := Job{ID: jobID(), Event: "asked:" + strs.Filled(ref.ID, ref.JoinURL) + ":" + now.Format(time.RFC3339Nano), Change: "asked",
		Status: Received, Created: now, Updated: now, Meeting: ref, Notification: raw}
	err := Update(ctx, cfg, func(state *State) error {
		state.Jobs[job.ID] = &job
		return nil
	})
	if err == nil {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
	return job, err
}
