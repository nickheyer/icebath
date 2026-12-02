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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/transport"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source the deliveries of the summaries name
const Source = "teams-pipeline"

// A job given up as not to be tried again, and one tried again later
type (
	Final struct{ Text string }
	Later struct{ Text string }
)

func (f *Final) Error() string { return f.Text }
func (l *Later) Error() string { return l.Text }

// What a summary is made with: the helper models of the profile
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
}

// Something that happened in the pipeline, as monitoring is told it
type Happened struct {
	// notified, completed, failed, retrying, delivered or lost
	Kind    string
	Profile string
	// A place did not take a summary
	Failed bool
}

// Kinds of what happened
const (
	HappenedNotified  = "notified"
	HappenedCompleted = "completed"
	HappenedFailed    = "failed"
	HappenedRetrying  = "retrying"
	HappenedDelivered = "delivered"
	HappenedLost      = "lost"
)

// Counts of the pipeline of a profile since this process started
type Counts struct {
	Notified, Completed, Failed, Retrying, Delivered, Undelivered int64
}

// The pipeline of the profiles: their notifications, jobs and summaries; its subscriptions are kept, and its notifications taken, by
// Microsoft Graph
type Pipeline struct {
	config  *config.Config
	host    *runner.Runner
	speech  *speech.Speech
	graphs  *msgraph.Registry
	helpers Helpers
	learned *auxiliary.State

	mu     sync.Mutex
	counts map[string]*Counts
	// Jobs being run, by id
	busy map[string]bool
	told atomic.Pointer[func(Happened)]
	// Wakes the service when a notification made a job
	wake chan struct{}
}

func New(cfg *config.Config, host *runner.Runner, voices *speech.Speech, graphs *msgraph.Registry, helpers Helpers) *Pipeline {
	return &Pipeline{config: cfg, host: host, speech: voices, graphs: graphs, helpers: helpers, learned: auxiliary.NewState(),
		counts: map[string]*Counts{}, busy: map[string]bool{}, wake: make(chan struct{}, 1)}
}

// Hands over what tells monitoring what happened
func (p *Pipeline) Telling(tell func(Happened)) {
	p.told.Store(&tell)
}

// Counts what happened and tells monitoring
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

// Counts of each profile since this process started
func (p *Pipeline) Counted() map[string]Counts {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]Counts{}
	for profile, counts := range p.counts {
		out[profile] = *counts
	}
	return out
}

// The notification as a job keeps it: as Graph sent it, without the secret it carried or the resource data still encrypted
func scrubbed(n graph.Notification) json.RawMessage {
	var whole map[string]any
	if json.Unmarshal(n.Raw, &whole) != nil {
		return nil
	}
	delete(whole, "clientState")
	delete(whole, "encryptedContent")
	data, err := json.Marshal(whole)
	if err != nil {
		return nil
	}
	return data
}

// Takes the notifications of the profile's subscriptions, each checked against its secret and taken once by the receiver of Microsoft
// Graph: each change becomes a job, which the service is woken to run; the news that Microsoft removed a subscription is told, the keeper
// making it again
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
			state.Jobs[newID()] = &Job{Event: key, Change: strs.Filled(n.Change, "graph.notification"), Subscription: n.Subscription,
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

// A new id of a job, alpha's shape
func newID() string {
	raw := make([]byte, 6)
	rand.Read(raw)
	return "teams-job-" + hex.EncodeToString(raw)
}

// Notes the change of the job in the state, the job as kept after it
func (p *Pipeline) save(ctx context.Context, cfg *config.Config, job *Job, change func(job *Job)) error {
	return Update(ctx, cfg, func(state *State) error {
		kept := state.Jobs[job.ID]
		if kept == nil {
			return &Final{Text: "The job " + job.ID + " is no longer kept."}
		}
		change(kept)
		kept.Updated = time.Now().UTC()
		*job = *kept
		return nil
	})
}

// Whether the failure passes, so the job is tried again later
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

// Runs the job of the id through the meeting, its transcript, the summary and the places it goes; force sends it again to places that
// took it before. A failure that passes leaves it to be tried again after a wait twice the last, until its tries run out
func (p *Pipeline) Run(ctx context.Context, cfg *config.Config, id string, force bool) (Job, error) {
	p.mu.Lock()
	if p.busy[id] {
		p.mu.Unlock()
		return Job{}, errors.New("The job " + id + " runs now.")
	}
	p.busy[id] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.busy, id)
		p.mu.Unlock()
	}()
	state, err := Load(cfg)
	if err != nil {
		return Job{}, err
	}
	kept := state.Jobs[id]
	if kept == nil {
		return Job{}, fmt.Errorf("There is no job %s.", id)
	}
	job := *kept
	ranErr := p.run(ctx, cfg, &job, state, force)
	if ranErr == nil {
		p.tell(Happened{Kind: HappenedCompleted, Profile: cfg.Profile()})
		return job, nil
	}
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		// Stopped with icebath: taken up again at the next start
		p.save(context.Background(), cfg, &job, func(j *Job) { j.Status = Received })
		return job, ctx.Err()
	case ctx.Err() != nil:
		ranErr = &Later{Text: "The meeting took longer than a run may, and is tried again later."}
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

// One run of the job
func (p *Pipeline) run(ctx context.Context, cfg *config.Config, job *Job, state *State, force bool) error {
	client, err := p.Client(cfg)
	if err != nil {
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
	meeting, err := Resolve(ctx, client, job.Meeting)
	if err != nil {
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
			return &Later{Text: "Teams has no transcript of meeting " + meeting.ID + " yet."}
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
		Credentials: p.helpers.Credentials, State: p.learned}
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
	var problems []string
	for _, s := range p.sinks(cfg, client, job) {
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
			problems = append(problems, s.name+": "+strs.Full(err.Error()))
			continue
		}
		// What the place took is kept, so a run again changes it rather than posting the summary twice
		if err := Update(ctx, cfg, func(state *State) error {
			state.Sinks[key] = Sink{Record: record, At: time.Now().UTC()}
			return nil
		}); err != nil {
			problems = append(problems, s.name+" took the summary, but what it took could not be kept, so a run again posts it anew: "+
				strs.Full(err.Error()))
		}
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
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("The meetings past those the Teams pipeline keeps could not be let go of")
	}
	return nil
}

// The text of the meeting's newest recording: downloaded, its sound taken out with ffmpeg unless it is sound already, and turned into
// text by the profile's speech to text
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
		return "", nil, &Later{Text: "Teams has neither a transcript nor a recording of meeting " + m.ID + " yet."}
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
			return "", nil, &Later{Text: "Reading a recording needs ffmpeg, which is not on this computer."}
		}
		audio = strings.TrimSuffix(file, filepath.Ext(file)) + ".wav"
		out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", file, "-vn", "-ac", "1", "-ar", "16000",
			audio).CombinedOutput()
		if err != nil {
			return "", nil, &Later{Text: "ffmpeg could not take the sound out of the recording: " + strs.Line(strings.TrimSpace(string(out)))}
		}
	}
	if err := p.save(ctx, cfg, job, func(j *Job) { j.Status = Transcribing }); err != nil {
		return "", nil, err
	}
	heard := p.speech.Job(cfg).Transcribe(ctx, audio, "", "teams-pipeline")
	if !heard.Success {
		return "", nil, &Later{Text: "The recording could not be turned into text: " + strs.Full(heard.Error)}
	}
	if strings.TrimSpace(heard.Text) == "" {
		return "", nil, &Later{Text: "The speech to text of the recording came back empty."}
	}
	return strings.TrimSpace(heard.Text), []Artifact{recording}, nil
}

// What a dry run found of a meeting: the meeting, whether it has a transcript and its start, its recordings and its call record
type Fetched struct {
	Meeting    Meeting
	Transcript *Artifact
	Preview    string
	Recordings []Artifact
	CallRecord *Artifact
}

// Looks a meeting up by its id or join address and finds what Teams has of it, keeping nothing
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
	runes := []rune(text)
	out.Preview = string(runes[:min(len(runes), 240)])
	if out.Recordings, err = Recordings(ctx, client, meeting); err != nil {
		return out, err
	}
	out.CallRecord, err = CallRecord(ctx, client, ref.CallRecord)
	return out, err
}

// Asks for a meeting to be summarized as a notification would: a job made from its id or join address, run by the service
func (p *Pipeline) Ask(ctx context.Context, cfg *config.Config, ref Meeting) (Job, error) {
	if ref.ID == "" && ref.JoinURL == "" {
		return Job{}, errors.New("Name the meeting by its id or its join address.")
	}
	raw, _ := json.Marshal(map[string]any{"meeting": ref, "asked": time.Now().UTC()})
	now := time.Now().UTC()
	// A meeting named by its join address alone is found by it as the job runs
	job := Job{ID: newID(), Event: "asked:" + strs.Filled(ref.ID, ref.JoinURL) + ":" + now.Format(time.RFC3339Nano), Change: "asked",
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
