package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Longest a change of the state waits for another icebath's
const lockWait = 10 * time.Second

// States of a job
const (
	Received     = "received"
	Resolving    = "resolving_meeting"
	Fetching     = "fetching_transcript"
	Downloading  = "downloading_recording"
	Transcribing = "transcribing_audio"
	Summarizing  = "summarizing"
	Delivering   = "delivering"
	Completed    = "completed"
	Failed       = "failed"
	Retrying     = "retry_scheduled"
)

// States of a job in flight, which a job stopped by icebath stopping is taken up from again
var running = []string{Resolving, Fetching, Downloading, Transcribing, Summarizing, Delivering}

// A Teams meeting as Graph tells of it
type Meeting struct {
	ID        string `json:"id"`
	Organizer string `json:"organizer,omitempty"`
	JoinURL   string `json:"join_url,omitempty"`
	Calendar  string `json:"calendar_event,omitempty"`
	Thread    string `json:"thread,omitempty"`
	Tenant    string `json:"tenant,omitempty"`
	Subject   string `json:"subject,omitempty"`
	// When it began and ended, and who took part
	Start        time.Time `json:"start,omitzero"`
	End          time.Time `json:"end,omitzero"`
	Participants []string  `json:"participants,omitempty"`
	// The transcript, recording and call record the notification named
	Transcript string `json:"transcript_id,omitempty"`
	Recording  string `json:"recording_id,omitempty"`
	CallRecord string `json:"call_record_id,omitempty"`
}

// A transcript, a recording or a call record of a meeting
type Artifact struct {
	Kind        string    `json:"kind"`
	ID          string    `json:"id"`
	Name        string    `json:"name,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	Source      string    `json:"source,omitempty"`
	Download    string    `json:"-"`
	Status      string    `json:"status,omitempty"`
	Created     time.Time `json:"created,omitzero"`
	Available   time.Time `json:"available,omitzero"`
	Size        int64     `json:"size,omitempty"`
	// What a call record measured
	Metrics map[string]any `json:"metrics,omitempty"`
}

// Kinds of artifact
const (
	TranscriptKind = "transcript"
	RecordingKind  = "recording"
	CallRecordKind = "call_record"
)

// The summary of a meeting
type Summary struct {
	Title        string         `json:"title"`
	Start        time.Time      `json:"start,omitzero"`
	End          time.Time      `json:"end,omitzero"`
	Participants []string       `json:"participants,omitempty"`
	Text         string         `json:"summary"`
	Decisions    []string       `json:"key_decisions,omitempty"`
	Actions      []string       `json:"action_items,omitempty"`
	Risks        []string       `json:"risks,omitempty"`
	Confidence   string         `json:"confidence,omitempty"`
	Notes        string         `json:"confidence_notes,omitempty"`
	Artifacts    []Artifact     `json:"source_artifacts,omitempty"`
	Metrics      map[string]any `json:"call_metrics,omitempty"`
	// The model wrote it, rather than the summary made of the transcript's lines when it could not
	Model bool `json:"model,omitempty"`
}

// One meeting's way through the pipeline, from the notification that told of it
type Job struct {
	ID string `json:"id"`
	// Receipt key of the notification, which a second notification of it is known by
	Event  string `json:"event"`
	Change string `json:"change,omitempty"`
	// Subscription and resource the notification came through
	Subscription string `json:"subscription,omitempty"`
	Resource     string `json:"resource,omitempty"`
	Status       string `json:"status"`
	// Tries so far, and when the next is due
	Tries   int       `json:"tries,omitempty"`
	Next    time.Time `json:"next,omitzero"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
	Meeting Meeting   `json:"meeting"`
	// transcript_first or recording_stt_fallback, as alpha named them
	Strategy string   `json:"strategy,omitempty"`
	Summary  *Summary `json:"summary,omitempty"`
	// Why it failed or waits, and whether it is tried again
	Error     string `json:"error,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	// What each place it was delivered to said, by the place
	Delivered map[string]string `json:"delivered,omitempty"`
	// The notification as it came
	Notification json.RawMessage `json:"notification,omitempty"`
}

// What a place of a meeting's summary took, so a job run again does not post twice
type Sink struct {
	Record map[string]any `json:"record"`
	At     time.Time      `json:"at"`
}

// Everything the pipeline keeps of a profile across restarts. Its subscriptions are the keeper's of Microsoft Graph
type State struct {
	Jobs  map[string]*Job `json:"jobs"`
	Sinks map[string]Sink `json:"sinks"`
}

// Folder of the profile's pipeline
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "teams_pipeline")
}

// File of the state
func statePath(cfg *config.Config) string { return filepath.Join(Folder(cfg), "state.json") }

// Folder of the transcripts and summaries of the meetings
func meetingsDir(cfg *config.Config) string { return filepath.Join(Folder(cfg), "meetings") }

// Files of a job's transcript and summary
func TranscriptPath(cfg *config.Config, job string) string {
	return filepath.Join(meetingsDir(cfg), job+".txt")
}
func SummaryPath(cfg *config.Config, job string) string {
	return filepath.Join(meetingsDir(cfg), job+".md")
}

// The state of every profile is changed one change at a time in this process, and under the file's lock across processes
var stateMu sync.Mutex

// The state of the profile, empty before anything was kept
func Load(cfg *config.Config) (*State, error) {
	state := &State{}
	data, err := os.ReadFile(statePath(cfg))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, state); err != nil {
			return nil, fmt.Errorf("The state of the Teams pipeline in %s can't be read: %s", statePath(cfg), err.Error())
		}
	}
	if state.Jobs == nil {
		state.Jobs = map[string]*Job{}
	}
	if state.Sinks == nil {
		state.Sinks = map[string]Sink{}
	}
	return state, nil
}

// Changes the state of the profile and writes it whole: what change returns it failed for leaves the state as it was
func Update(ctx context.Context, cfg *config.Config, change func(state *State) error) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	release, err := fsx.Lock(ctx, statePath(cfg)+".lock", lockWait)
	if err != nil {
		return err
	}
	defer release()
	state, err := Load(cfg)
	if err != nil {
		return err
	}
	if err := change(state); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(statePath(cfg), data, 0o600)
}

// Jobs of the state, the most recently changed first
func (s *State) Sorted() []*Job {
	out := make([]*Job, 0, len(s.Jobs))
	for _, job := range s.Jobs {
		out = append(out, job)
	}
	slices.SortFunc(out, func(a, b *Job) int { return b.Updated.Compare(a.Updated) })
	return out
}

// Drops the oldest finished jobs past the number kept, with their files and the records of their places
func prune(cfg *config.Config, state *State, most int) {
	jobs := state.Sorted()
	for i, job := range jobs {
		if i < max(most, 1) || (job.Status != Completed && job.Status != Failed) {
			continue
		}
		delete(state.Jobs, job.ID)
		os.Remove(TranscriptPath(cfg, job.ID))
		os.Remove(SummaryPath(cfg, job.ID))
		for key := range state.Sinks {
			if sinkMeeting(key) == job.Meeting.ID && !meetingKept(state, job.Meeting.ID) {
				delete(state.Sinks, key)
			}
		}
	}
}

// Whether another job kept is of the meeting
func meetingKept(state *State, meeting string) bool {
	for _, job := range state.Jobs {
		if job.Meeting.ID == meeting {
			return true
		}
	}
	return false
}
