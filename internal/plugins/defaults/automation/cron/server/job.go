package server

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// When a job runs: on a cron expression, every so often, or once at a time
type Schedule struct {
	Kind  string        `json:"kind"`
	Expr  string        `json:"expr,omitempty"`
	Every time.Duration `json:"every,omitempty"`
	RunAt time.Time     `json:"run_at,omitzero"`
	// The schedule as the person reads it
	Display string `json:"display"`
	// Id H takes its value from, the job's: filled as the job is read and made, never written
	Hash string `json:"-"`
}

// Kinds of schedule
const (
	KindCron     = "cron"
	KindInterval = "interval"
	KindOnce     = "once"
)

func (s Schedule) Recurring() bool { return s.Kind == KindCron || s.Kind == KindInterval }

// How many runs the job makes, nil times for no end, and how many it made
type Repeat struct {
	Times     *int `json:"times"`
	Completed int  `json:"completed"`
}

// What a monitor saw last
type MonitorState struct {
	LastOutputHash string    `json:"last_output_hash,omitempty"`
	LastChangedAt  time.Time `json:"last_changed_at,omitzero"`
}

// One scheduled job, as jobs.json keeps it
type Job struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Prompt string   `json:"prompt"`
	Skills []string `json:"skills,omitempty"`
	// Model and provider the job is held to, the main model's when empty
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Script run before each run whose output the prompt carries, or that is the whole job when NoAgent, and the interpreter that runs it
	// when its name does not say
	Script      string `json:"script,omitempty"`
	NoAgent     bool   `json:"no_agent,omitempty"`
	Interpreter string `json:"interpreter,omitempty"`
	// Source whose change wakes the agent, a script or an address, and what it gave last
	MonitorScript string        `json:"monitor_script,omitempty"`
	MonitorURL    string        `json:"monitor_url,omitempty"`
	MonitorState  *MonitorState `json:"monitor_state,omitempty"`
	// Jobs whose last output each run is given, self for the job's own
	ContextFrom []string  `json:"context_from,omitempty"`
	Schedule    Schedule  `json:"schedule"`
	Repeat      Repeat    `json:"repeat"`
	Enabled     bool      `json:"enabled"`
	State       string    `json:"state"`
	PausedAt    time.Time `json:"paused_at,omitzero"`
	// Why it was paused, as the person reads it; and when it resumes by itself, zero for a pause with no end (pauses.go)
	PausedReason string    `json:"paused_reason,omitempty"`
	ResumeAt     time.Time `json:"resume_at,omitzero"`
	CreatedAt    time.Time `json:"created_at"`
	NextRunAt    time.Time `json:"next_run_at,omitzero"`
	LastRunAt    time.Time `json:"last_run_at,omitzero"`
	LastStatus   string    `json:"last_status,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	// Why the last result was not delivered, empty when it was
	LastDeliveryError string `json:"last_delivery_error,omitempty"`
	FailureStreak     int    `json:"failure_streak,omitempty"`
	// When the person was last told the job keeps failing
	LastAlertAt time.Time `json:"last_alert_at,omitzero"`
	// Where results go, and failures when they go elsewhere
	Deliver        string         `json:"deliver"`
	FailureDeliver string         `json:"failure_deliver,omitempty"`
	Origin         *runner.Origin `json:"origin,omitempty"`
	// Toolsets runs may use, nil for the default ones and an empty list for none
	EnabledToolsets *[]string `json:"enabled_toolsets,omitempty"`
	Workdir         string    `json:"workdir,omitempty"`
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	// How fast its provider serves its runs: normal, slow, fast or ultrafast; Speed of the jobs settings when empty
	Speed string `json:"speed,omitempty"`
	// Writable lists the folders its runs change without asking, besides the session's folder.
	Writable []string `json:"writable,omitempty"`
	// Zone its cron expression is read in, the profile's when empty
	Timezone string `json:"timezone,omitempty"`
	// How late a run may still start, the profile's or worked out from its cadence when zero; and whether runs missed while icebath was
	// off run once on its return, the profile's setting when nil
	Grace   time.Duration `json:"grace,omitempty"`
	CatchUp *bool         `json:"catch_up,omitempty"`
	// Every run goes on in the one session of the job, which the person can open and answer and whose messages each run sees; and
	// that session, once a run made it
	Attach  bool   `json:"attach,omitempty"`
	Session string `json:"session,omitempty"`
	// Longest a run may take, none when zero
	Limit time.Duration `json:"limit,omitempty"`
	// Context of the next run alone, such as what a webhook told it, cleared once it runs
	ManualRunPrompt string `json:"manual_run_prompt,omitempty"`
	// Suggestion or blueprint the job came from
	FromSuggestion string `json:"from_suggestion,omitempty"`
	// The fire a clock claimed that has not ended yet, so no other icebath fires it, and the occurrence of its schedule fired last, which a
	// fire of it arriving again is refused for
	Claim *FireClaim `json:"claim,omitempty"`
	Fired time.Time  `json:"fired,omitzero"`
	// The run again its ladder waits for after its model could not be reached, nil for none; and the run made up once a provider's limit
	// that held it lifts, with the schedule it was set for, zero for none. Each is its next run while it waits (outages.go)
	Retry          *outages.Retry `json:"unreachable_retry,omitempty"`
	QuotaHoldUntil time.Time      `json:"quota_hold_until,omitzero"`
	QuotaHoldExpr  string         `json:"quota_hold_cron_expr,omitempty"`
}

// A fire of a job a clock claimed: when, by what, and the occurrence of its schedule it fires, zero for one fired by hand or off its time
type FireClaim = clocks.Claim

// States of a job
const (
	Scheduled = "scheduled"
	Paused    = "paused"
	Completed = "completed"
)

// Words of the catch up of a job: runs missed are run once, or skipped; neither for the profile's setting
const (
	CatchUpRun  = "run"
	CatchUpSkip = "skip"
)

// Copy of the job with every list it holds and every value it points to its own
func (j *Job) clone() *Job {
	out := *j
	out.Skills, out.ContextFrom = slices.Clone(j.Skills), slices.Clone(j.ContextFrom)
	if j.MonitorState != nil {
		state := *j.MonitorState
		out.MonitorState = &state
	}
	if j.Repeat.Times != nil {
		times := *j.Repeat.Times
		out.Repeat.Times = &times
	}
	if j.Origin != nil {
		origin := *j.Origin
		out.Origin = &origin
	}
	if j.EnabledToolsets != nil {
		toolsets := slices.Clone(*j.EnabledToolsets)
		out.EnabledToolsets = &toolsets
	}
	if j.CatchUp != nil {
		catchUp := *j.CatchUp
		out.CatchUp = &catchUp
	}
	if j.Claim != nil {
		claim := *j.Claim
		out.Claim = &claim
	}
	if j.Retry != nil {
		retry := *j.Retry
		out.Retry = &retry
	}
	return &out
}

// What a person calls the job: its name, else the start of its prompt, its first skill or its id
func (j *Job) Title() string {
	return cmp.Or(j.Name, strs.Clip(strs.Line(j.Prompt), 50), strs.First(j.Skills), j.ID)
}

// Whether the job runs on its own: enabled and not finished
func (j *Job) Runnable() bool {
	return j.Enabled && j.State != Completed
}

// State as a person reads it
func (j *Job) Effective() string {
	switch {
	case j.State == Completed:
		return Completed
	case !j.Enabled:
		return Paused
	}
	return Scheduled
}

// Catch up of the job in its word, empty for the profile's setting
func (j *Job) CatchUpWord() string {
	switch {
	case j.CatchUp == nil:
		return ""
	case *j.CatchUp:
		return CatchUpRun
	}
	return CatchUpSkip
}

// Whether the job gives itself its own last output
func (j *Job) Continuity() bool {
	for _, ref := range j.ContextFrom {
		if isSelf(j, ref) {
			return true
		}
	}
	return false
}

// Jobs other than itself whose last output each run is given
func (j *Job) Reads() []string {
	var out []string
	for _, ref := range j.ContextFrom {
		if !isSelf(j, ref) {
			out = append(out, ref)
		}
	}
	return out
}

func isSelf(j *Job, ref string) bool {
	ref = strings.TrimSpace(ref)
	return strings.EqualFold(ref, "self") || ref == j.ID
}

// Repeat in words: forever, once, or done of times
func (j *Job) RepeatDisplay() string {
	switch {
	case j.Repeat.Times == nil:
		return "forever"
	case *j.Repeat.Times == 1:
		if j.Repeat.Completed > 0 {
			return "once, done"
		}
		return "once"
	}
	return strs.Number(float64(j.Repeat.Completed)) + " of " + strs.Number(float64(*j.Repeat.Times))
}
