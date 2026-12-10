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

// Schedule defines when a job runs: via cron expression, fixed interval, or a single timestamp.
type Schedule struct {
	Kind  string        `json:"kind"`
	Expr  string        `json:"expr,omitempty"`
	Every time.Duration `json:"every,omitempty"`
	RunAt time.Time     `json:"run_at,omitzero"`
	// Display is the human-readable schedule string.
	Display string `json:"display"`
	// Hash is the job ID used to compute H cron offsets; populated in memory and omitted from JSON.
	Hash string `json:"-"`
}

// Schedule kind constants.
const (
	KindCron     = "cron"
	KindInterval = "interval"
	KindOnce     = "once"
)

func (s Schedule) Recurring() bool { return s.Kind == KindCron || s.Kind == KindInterval }

// Repeat tracks the maximum run count (nil for unlimited) and completed run count.
type Repeat struct {
	Times     *int `json:"times"`
	Completed int  `json:"completed"`
}

// MonitorState records the last observed monitor output hash and change timestamp.
type MonitorState struct {
	LastOutputHash string    `json:"last_output_hash,omitempty"`
	LastChangedAt  time.Time `json:"last_changed_at,omitzero"`
}

// Job represents a persisted scheduled job in jobs.json.
type Job struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Prompt string   `json:"prompt"`
	Skills []string `json:"skills,omitempty"`
	// Model and Provider pin the job to a specific model; empty uses the profile default.
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Script runs before each execution (or alone when NoAgent is true), using Interpreter if specified.
	Script      string `json:"script,omitempty"`
	NoAgent     bool   `json:"no_agent,omitempty"`
	Interpreter string `json:"interpreter,omitempty"`
	// MonitorScript or MonitorURL defines a change-detection source; MonitorState stores the last snapshot.
	MonitorScript string        `json:"monitor_script,omitempty"`
	MonitorURL    string        `json:"monitor_url,omitempty"`
	MonitorState  *MonitorState `json:"monitor_state,omitempty"`
	// ContextFrom lists job IDs (or "self") to inject previous answers from into the prompt.
	ContextFrom []string  `json:"context_from,omitempty"`
	Schedule    Schedule  `json:"schedule"`
	Repeat      Repeat    `json:"repeat"`
	Enabled     bool      `json:"enabled"`
	State       string    `json:"state"`
	PausedAt    time.Time `json:"paused_at,omitzero"`
	// PausedReason explains why the job is paused; ResumeAt schedules automatic resumption (zero for indefinite).
	PausedReason string    `json:"paused_reason,omitempty"`
	ResumeAt     time.Time `json:"resume_at,omitzero"`
	CreatedAt    time.Time `json:"created_at"`
	NextRunAt    time.Time `json:"next_run_at,omitzero"`
	LastRunAt    time.Time `json:"last_run_at,omitzero"`
	LastStatus   string    `json:"last_status,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	// LastDeliveryError records the most recent delivery failure, or empty on success.
	LastDeliveryError string `json:"last_delivery_error,omitempty"`
	FailureStreak     int    `json:"failure_streak,omitempty"`
	// LastAlertAt records when the user was last notified of repeated failures.
	LastAlertAt time.Time `json:"last_alert_at,omitzero"`
	// Deliver and FailureDeliver specify delivery targets for results and failures.
	Deliver        string         `json:"deliver"`
	FailureDeliver string         `json:"failure_deliver,omitempty"`
	Origin         *runner.Origin `json:"origin,omitempty"`
	// EnabledToolsets restricts available toolsets (nil uses defaults; empty slice disables all).
	EnabledToolsets *[]string `json:"enabled_toolsets,omitempty"`
	Workdir         string    `json:"workdir,omitempty"`
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	// Speed sets the provider speed tier (normal, slow, fast, ultrafast), or empty to use the jobs setting.
	Speed string `json:"speed,omitempty"`
	// Writable lists directories job runs may modify without confirmation, in addition to the session directory.
	Writable []string `json:"writable,omitempty"`
	// Timezone is the IANA timezone for cron schedules, or empty to use the profile timezone.
	Timezone string `json:"timezone,omitempty"`
	// Grace sets the late-start threshold (zero uses profile/cadence defaults); CatchUp overrides missed-run behavior when non-nil.
	Grace   time.Duration `json:"grace,omitempty"`
	CatchUp *bool         `json:"catch_up,omitempty"`
	// Attach reuses a single persistent session across runs; Session stores its ID once created.
	Attach  bool   `json:"attach,omitempty"`
	Session string `json:"session,omitempty"`
	// Limit sets the maximum run duration, or zero for unlimited.
	Limit time.Duration `json:"limit,omitempty"`
	// ManualRunPrompt injects one-time context into the next run and is cleared afterward.
	ManualRunPrompt string `json:"manual_run_prompt,omitempty"`
	// FromSuggestion records the suggestion or blueprint ID that created the job.
	FromSuggestion string `json:"from_suggestion,omitempty"`
	// Claim tracks an active fire claim across processes; Fired records the last fired schedule timestamp to prevent duplicate triggers.
	Claim *FireClaim `json:"claim,omitempty"`
	Fired time.Time  `json:"fired,omitzero"`
	// Retry, QuotaHoldUntil, and QuotaHoldExpr track pending outage retries and quota catch-up runs (see outages.go).
	Retry          *outages.Retry `json:"unreachable_retry,omitempty"`
	QuotaHoldUntil time.Time      `json:"quota_hold_until,omitzero"`
	QuotaHoldExpr  string         `json:"quota_hold_cron_expr,omitempty"`
}

// FireClaim aliases a clock fire claim for serialization in jobs.json.
type FireClaim = clocks.Claim

// Job state constants.
const (
	Scheduled = "scheduled"
	Paused    = "paused"
	Completed = "completed"
)

// Catch-up policy values ("run" or "skip"; empty defers to the profile setting).
const (
	CatchUpRun  = "run"
	CatchUpSkip = "skip"
)

// clone returns a deep copy of j.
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

// Title returns the display name of the job, falling back to its prompt, first skill, or ID.
func (j *Job) Title() string {
	return cmp.Or(j.Name, strs.Line(j.Prompt), strs.First(j.Skills), j.ID)
}

// Runnable reports whether the job is enabled and not completed.
func (j *Job) Runnable() bool {
	return j.Enabled && j.State != Completed
}

// Effective returns the user-facing job state.
func (j *Job) Effective() string {
	switch {
	case j.State == Completed:
		return Completed
	case !j.Enabled:
		return Paused
	}
	return Scheduled
}

// CatchUpWord returns "run", "skip", or empty if inheriting the profile setting.
func (j *Job) CatchUpWord() string {
	switch {
	case j.CatchUp == nil:
		return ""
	case *j.CatchUp:
		return CatchUpRun
	}
	return CatchUpSkip
}

// Continuity reports whether the job injects its own previous answer as context.
func (j *Job) Continuity() bool {
	for _, ref := range j.ContextFrom {
		if isSelf(j, ref) {
			return true
		}
	}
	return false
}

// Reads returns the external job references in ContextFrom, excluding self-references.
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

// RepeatDisplay formats the repeat limit and progress for display.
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
