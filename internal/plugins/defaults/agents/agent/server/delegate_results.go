package server

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// failedStatuses lists subagent statuses indicating the task did not complete.
var failedStatuses = []string{"failed", "error", "timeout"}

// entry represents a single subagent's execution outcome returned to the parent agent.
type entry struct {
	TaskIndex int `json:"task_index"`
	// completed, failed, error, timeout, or interrupted.
	Status string `json:"status"`
	// The subagent's final report, or nil if none was produced.
	Summary  *string `json:"summary"`
	Error    string  `json:"error,omitempty"`
	APICalls int     `json:"api_calls"`
	Duration float64 `json:"duration_seconds"`
	Model    string  `json:"model,omitempty"`
	// completed, max_iterations, interrupted, error, or timeout.
	ExitReason string `json:"exit_reason,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Tokens     *usage `json:"tokens,omitempty"`
	ToolTrace  []step `json:"tool_trace,omitempty"`
	// Estimated USD cost for model calls and its confidence status.
	Cost       *float64 `json:"cost_usd,omitempty"`
	CostStatus string   `json:"cost_status,omitempty"`
	Route      *routed  `json:"route,omitempty"`
	// Normalized failure reason from the provider error.
	FailureReason string `json:"failure_reason,omitempty"`
	// Epoch seconds when the rate limit resets, if reported by the provider.
	FailureResetsAt *float64 `json:"failure_resets_at,omitempty"`
	// How the subagent can be resumed, or empty when completed or manually stopped.
	ResumeMode string `json:"resume_mode,omitempty"`
	// Scheduled auto-resume state and failure reason, if any.
	AutoResume *autoPromise `json:"auto_resume,omitempty"`
	AutoGaveUp string       `json:"auto_gave_up,omitempty"`
	// WaitingToResume indicates a pending auto-resume, and UnstartedAuto indicates an auto-resume cancelled before execution started.
	WaitingToResume bool `json:"waiting_to_resume,omitempty"`
	UnstartedAuto   bool `json:"unstarted_auto,omitempty"`
	// Output schema validation result, retry count, errors, and note.
	SchemaValid   *bool    `json:"schema_valid,omitempty"`
	SchemaRetries int      `json:"schema_retries,omitempty"`
	SchemaErrors  []string `json:"schema_errors,omitempty"`
	SchemaNote    string   `json:"schema_note,omitempty"`
	// Steering message that failed to reach the subagent.
	MissedSteer string `json:"missed_steer,omitempty"`
	// Idle timeout diagnostics for a stalled subagent.
	TimeoutSeconds *float64 `json:"timeout_seconds,omitempty"`
	TimedOutAfter  *float64 `json:"timed_out_after_seconds,omitempty"`
	TimeoutPhase   string   `json:"timeout_phase,omitempty"`
	LastEventAge   *float64 `json:"last_event_age,omitempty"`
	DiagnosticPath string   `json:"diagnostic_path,omitempty" tools:"saved"`
	// Git worktree state and uncommitted changes, if any.
	Worktree *worktreeReport `json:"worktree,omitempty"`
	// Background processes handed off, terminated on exit, or completed without being read.
	HandedOff []handed `json:"handed_off_processes,omitempty"`
	Orphaned  []orphan `json:"orphaned_processes,omitempty"`
	Unread    []unread `json:"unread_completions,omitempty"`
	Stale     []string `json:"stale_paths,omitempty"`
	// True when Summary was truncated to fit context and written to SummaryFullPath.
	SummaryTruncated bool   `json:"summary_truncated,omitempty"`
	SummaryFullPath  string `json:"summary_full_path,omitempty" tools:"saved"`
	LiveTranscript   string `json:"live_transcript,omitempty" tools:"saved"`
	// Internal role and cost fields for parent session cost rollup.
	role string
	cost float64
	// Redacted summary text persisted on disk and in profile memory.
	forced string
}

// autoPromise describes a scheduled auto-resume attempt (timestamp or next startup, attempt number, and expiry in epoch seconds).
type autoPromise struct {
	At        *float64 `json:"at,omitempty"`
	OnBoot    bool     `json:"on_boot,omitempty"`
	Attempt   int      `json:"attempt"`
	GivesUpAt float64  `json:"gives_up_at,omitempty"`
}

type usage struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
}

// step records one tool call in a subagent trace, including argument size, target summary, and result status.
type step struct {
	Tool      string  `json:"tool"`
	ArgsBytes int     `json:"args_bytes"`
	Input     summary `json:"input_summary"`
	Result    *int    `json:"result_bytes,omitempty"`
	Status    string  `json:"status,omitempty"`
}

// summary captures top-level argument keys and target paths or URLs without full payloads.
type summary struct {
	Keys    []string       `json:"argument_keys"`
	Targets map[string]any `json:"targets"`
}

// routed records the backend and model routing metadata used by a subagent.
type routed struct {
	Backend          string `json:"backend"`
	Label            string `json:"label,omitempty"`
	Refused          bool   `json:"refused,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	ReasoningEffort  string `json:"reasoning_effort,omitempty"`
	ServiceTier      string `json:"service_tier,omitempty"`
	FallbackActivate bool   `json:"fallback_activated,omitempty"`
}

type handed struct {
	Process string `json:"session_id"`
	Command string `json:"command"`
	Note    string `json:"note"`
}

type orphan struct {
	Process string `json:"session_id"`
	Command string `json:"command"`
	Runtime int    `json:"runtime_seconds"`
}

type unread struct {
	Process string `json:"session_id"`
	Command string `json:"command"`
	Code    *int   `json:"exit_code"`
	Tail    string `json:"output_tail"`
}

type worktreeReport struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Commits int    `json:"commits"`
	Dirty   bool   `json:"dirty"`
	Pruned  bool   `json:"pruned"`
	Archive string `json:"archive,omitempty"`
	Failed  bool   `json:"inspection_failed,omitempty"`
	Note    string `json:"note,omitempty"`
}

func (e *entry) summaryText() string {
	if e.Summary == nil {
		return ""
	}
	return *e.Summary
}

func text(s string) *string { return &s }

// failedEntry creates an error entry for a task that failed before or without producing a result.
func failedEntry(index int, status, reason string, duration float64) *entry {
	return &entry{TaskIndex: index, Status: status, Error: reason, Duration: duration}
}

// childText redacts secrets and bearer credentials from subagent text unless RedactSecrets is disabled (force always redacts for
// persistence), returning redact.Unavailable on panic.
func childText(cfg *config.Config, text string, force bool) (out string) {
	off := !cfg.GetBool(toolsconfig.RedactSecrets)
	if force || !off {
		return redact.Egress(cfg.Profile(), text, false, false)
	}
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("error", fmt.Sprint(p)).Msg("Failed to redact subagent text, returning unavailable marker")
			out = redact.Unavailable
		}
	}()
	return redact.Text(cfg.Profile(), text, redact.Mode{Off: off})
}

const (
	// Minimum characters preserved per summary regardless of context budget.
	minSummaryChars = 2000
	// Fraction of remaining parent context allocated to batch summaries.
	summaryShare = 0.5
)

// budgetSummaries truncates summaries in results to fit MaxSummaryChars and the parent's free context (free tokens, or 0 if unknown),
// spilling full text to disk.
func (a *Agent) budgetSummaries(cfg *config.Config, env *tools.Env, results []*entry, free int) {
	var long []*entry
	for _, e := range results {
		if e.summaryText() != "" {
			long = append(long, e)
		}
	}
	if len(long) == 0 {
		return
	}
	var limits []int
	if ceiling := cfg.GetInt(delegationconfig.MaxSummaryChars); ceiling > 0 {
		limits = append(limits, ceiling)
	}
	if free != 0 {
		if free < 0 {
			limits = append(limits, minSummaryChars)
		} else {
			limits = append(limits, max(minSummaryChars, int(float64(free)*summaryShare)/len(long)*4))
		}
	}
	if len(limits) == 0 {
		return
	}
	limit := slices.Min(limits)
	for _, e := range long {
		summary := e.summaryText()
		length := utf8.RuneCountInString(summary)
		if length <= limit {
			continue
		}
		path := spillSummary(cfg, e.TaskIndex, cmp.Or(e.forced, childText(cfg, summary, true)))
		shown := path
		if path != "" && env != nil && env.Visible != nil {
			shown = env.Visible(path)
		}
		e.Summary = text(headTail(summary, limit, shown))
		e.forced = headTail(cmp.Or(e.forced, summary), limit, shown)
		e.SummaryTruncated, e.SummaryFullPath = true, shown
		log.Debug().Msgf("[subagent-%d] summary trimmed %d → ~%d chars (spill=%s)", e.TaskIndex, length, limit, cmp.Or(shown, "none"))
	}
}

// spillSummary writes the full summary under the profile's delegation cache and returns its path, or empty on error.
func spillSummary(cfg *config.Config, index int, summary string) string {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "delegation")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Debug().Msg("Failed to spill subagent summary to file: " + err.Error())
		return ""
	}
	now := time.Now()
	path := filepath.Join(dir, fmt.Sprintf("subagent-summary-%d-%s_%06d.txt", index, now.Format("20060102_150405"), now.Nanosecond()/1000))
	if err := fsx.Write(path, []byte(summary), 0o600); err != nil {
		log.Debug().Msg("Failed to spill subagent summary to file: " + err.Error())
		return ""
	}
	return path
}

// headTail truncates summary to limit runes by keeping 75% head and 25% tail at nearby line boundaries, with an omission marker and file footer.
func headTail(summary string, limit int, path string) string {
	runes := []rune(summary)
	headRoom := limit * 3 / 4
	tailRoom := limit - headRoom
	head := runes[:min(headRoom, len(runes))]
	tail := runes
	if tailRoom > 0 && tailRoom < len(runes) {
		tail = runes[len(runes)-tailRoom:]
	}
	if nl := lastIndex(head, '\n'); float64(nl) > float64(headRoom)*0.5 {
		head = head[:nl]
	}
	if nl := slices.Index(tail, '\n'); nl >= 0 && float64(nl) < float64(tailRoom)*0.5 {
		tail = tail[nl+1:]
	}
	rule := strings.Repeat("─", 8)
	footer := []string{"", rule + " [SUMMARY TRUNCATED] " + rule, "",
		fmt.Sprintf("Showing %s chars (head) + %s chars (tail) of %s total, trimmed to protect the parent's context window.",
			strs.Thousands(int64(len(head))), strs.Thousands(int64(len(tail))), strs.Thousands(int64(len(runes))))}
	if path != "" {
		footer = append(footer, "Full subagent output saved to: "+path,
			fmt.Sprintf("To read the omitted middle: read_file path=\"%s\" offset=%d limit=200  (the file contains the complete summary, so adjust offset to "+
				"page through it).", path, strings.Count(string(head), "\n")+2))
	} else {
		footer = append(footer, "Full output could not be stored to disk, so only the head+tail above was preserved.")
	}
	footer = append(footer, "", strings.Repeat("─", 37))
	return string(head) + "\n\n[... middle omitted, see footer ...]\n\n" + string(tail) + strings.Join(footer, "\n")
}

func lastIndex(runes []rune, r rune) int {
	for i := len(runes) - 1; i >= 0; i-- {
		if runes[i] == r {
			return i
		}
	}
	return -1
}

// Maximum command preview lengths for handed-off and terminated/unread child processes.
const (
	handedCommand = 120
	leftCommand   = 100
)

// processLines formats parent-visible status lines for background processes handed off, terminated, or unread by a subagent.
func processLines(cfg *config.Config, e *entry) []string {
	var lines []string
	// Truncate command previews to fit the parent's context budget.
	for _, h := range e.HandedOff {
		lines = append(lines, fmt.Sprintf("Handed off to you: %s (%s). Note: %s. You own it now, and its completion notice will arrive here.", h.Process,
			strs.Head(strs.Line(childText(cfg, h.Command, false)), handedCommand), strs.Line(childText(cfg, h.Note, false))))
	}
	if len(e.Orphaned) > 0 {
		var parts []string
		for _, o := range e.Orphaned {
			parts = append(parts, fmt.Sprintf("%s `%s` (%ds)", o.Process, strs.Head(strs.Line(childText(cfg, o.Command, false)), leftCommand),
				o.Runtime))
		}
		lines = append(lines, fmt.Sprintf("Child left %d background process(es) running that were TERMINATED with it (subagent process notices never "+
			"reach you): %s. Re-launch in this session anything you still need.", len(e.Orphaned), strings.Join(parts, "; ")))
	}
	for _, u := range e.Unread {
		finished := "finished"
		if u.Code != nil {
			finished = fmt.Sprintf("finished (exit code %d)", *u.Code)
		}
		lines = append(lines, fmt.Sprintf("Child's process %s `%s` %s but the child never read its result. Output tail:\n%s", u.Process,
			strs.Head(strs.Line(childText(cfg, u.Command, false)), leftCommand), finished, asData(childText(cfg, u.Tail, false))))
	}
	return lines
}

// asData wraps text in a Markdown code fence longer than any backtick run it contains (at least 3 backticks).
func asData(text string) string {
	longest, run := 0, 0
	for _, r := range text {
		if r != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + text + "\n" + fence
}

// modelNotFound lists provider error substrings indicating an unknown model ID.
var modelNotFound = []string{"is not a valid model", "invalid model", "model not found", "model_not_found", "does not exist", "no such model",
	"unknown model", "unsupported model", "no endpoints found that support tool use", "is no longer free"}

// modelRejected returns warning lines if the configured subagent model was rejected as unknown, or nil otherwise.
func (a *Agent) modelRejected(cfg *config.Config, results []*entry) []string {
	model := strings.ToLower(strings.TrimSpace(cfg.GetString(delegationconfig.Model)))
	if model == "" {
		return nil
	}
	rejected := slices.ContainsFunc(results, func(e *entry) bool {
		text := strings.ToLower(e.Error + " " + e.summaryText())
		return strings.Contains(text, model) && (e.FailureReason == string(provider.ReasonModelNotFound) ||
			slices.ContainsFunc(modelNotFound, func(p string) bool { return strings.Contains(text, p) }))
	})
	if !rejected {
		return nil
	}
	// Display raw configured model and provider values rather than expanded env variables.
	named := func(key string) string { return strings.TrimSpace(cast.ToString(cfg.Written(key))) }
	lines := []string{"", fmt.Sprintf("SUBAGENT MODEL REJECTED: the configured subagent model %q was rejected by provider %q (HTTP 400: not a "+
		"valid model ID).", named(delegationconfig.Model), cmp.Or(named(delegationconfig.Provider), "configured provider")),
		"Every task in this batch failed for this reason before doing any work.",
		"Check " + delegationconfig.Model + " in /settings."}
	if len(delegationconfig.SubagentFallbacks(cfg)) == 0 {
		lines = append(lines, "No fallback chain is configured, so no failover was attempted.")
	}
	return lines
}

// truncatedNote is prepended when a subagent summary was cut short by its iteration limit.
const truncatedNote = "[TRUNCATED: subagent hit its iteration cap, so the summary below may be incomplete. Verify before relying on it, or re-dispatch " +
	"the unfinished part.]"

func done(status string) bool { return status == "completed" || status == "success" }

// seconds rounds d to two decimal places in seconds.
func seconds(d time.Duration) float64 {
	return float64(d.Round(10*time.Millisecond).Milliseconds()) / 1000
}
