package hooks

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Directive contains the combined outcome of pre_tool_call hooks.
type Directive struct {
	// Block reason from the first blocking hook, or empty if allowed.
	Block string
	// Approval prompt requested by a hook, or nil if none.
	Approve *Ask
	// Merged tool arguments rewritten by modify hooks, or nil if unchanged.
	Args map[string]any
}

// Ask describes a user approval prompt requested by a hook, with an optional rule name for remembering the decision.
type Ask struct {
	Message string
	Rule    string
}

// PreToolCall runs pre_tool_call hooks in order: the first block with a reason stops evaluation,
// modify args merge sequentially, and the first approve prompt is retained.
func (h *Hooks) PreToolCall(ctx context.Context, cfg *config.Config, call ToolCall) Directive {
	var d Directive
	for _, r := range h.Fire(ctx, cfg, call) {
		switch r.Action {
		case Modify:
			if len(r.Args) == 0 {
				continue
			}
			merged := maps.Clone(d.Args)
			if merged == nil {
				merged = maps.Clone(call.Args)
			}
			if merged == nil {
				merged = map[string]any{}
			}
			maps.Copy(merged, r.Args)
			d.Args = merged
		case Block:
			if r.Message != "" {
				d.Block = r.Message
				return d
			}
		case Approve:
			if d.Approve == nil {
				d.Approve = &Ask{Message: r.Message, Rule: strings.TrimSpace(r.Rule)}
			}
		}
	}
	return d
}

// Verdict contains the outcome of pre_command hooks for a slash command.
type Verdict struct {
	// Action is Block, Handled, Rewrite, or empty to run the command normally.
	Action string
	// User-facing explanation or result message, if provided.
	Message string
	// Rewritten command name (without leading slash) and arguments when Action is Rewrite.
	Command, Args string
}

// PreCommand runs pre_command hooks in order, and the first block, handled, or non-empty rewrite wins.
func (h *Hooks) PreCommand(ctx context.Context, cfg *config.Config, command Command) Verdict {
	for _, r := range h.Fire(ctx, cfg, command) {
		switch r.Action {
		case Block, Handled:
			return Verdict{Action: r.Action, Message: strings.TrimSpace(r.Message)}
		case Rewrite:
			if name := strings.TrimLeft(strings.TrimSpace(r.Set["command"]), "/"); name != "" {
				return Verdict{Action: Rewrite, Message: strings.TrimSpace(r.Message), Command: name, Args: strings.TrimSpace(r.Set["args"])}
			}
		}
	}
	return Verdict{}
}

// Said returns the user-facing message for a blocked or handled command.
func (v Verdict) Said(command string) string {
	if v.Message == "" && v.Action == Block {
		return "Command `/" + command + "` was blocked by a hook."
	}
	return v.Message
}

// replaced returns the first non-nil Replace value from results.
func replaced(results []Result) (string, bool) {
	for _, r := range results {
		if r.Replace != nil {
			return *r.Replace, true
		}
	}
	return "", false
}

// TransformResult runs transform_tool_result hooks and returns the first replacement text.
func (h *Hooks) TransformResult(ctx context.Context, cfg *config.Config, result ToolResult) (string, bool) {
	return replaced(h.Fire(ctx, cfg, result))
}

// TransformTerminal runs transform_terminal_output hooks and returns the first replacement, or the original output.
func (h *Hooks) TransformTerminal(ctx context.Context, cfg *config.Config, output TerminalOutput) string {
	if text, ok := replaced(h.Fire(ctx, cfg, output)); ok {
		return text
	}
	return output.Output
}

// Fallback message shown when a buffered reply cannot be transformed due to a hook failure.
const withheld = "A plugin that rewrites replies in this session failed, so this reply is withheld."

// TransformReply runs transform_llm_output hooks and returns the first non-empty replacement.
// If held is true and a hook failed without a replacement, it returns the withheld fallback.
func (h *Hooks) TransformReply(ctx context.Context, cfg *config.Config, reply Reply, held bool) (string, bool) {
	if reply.Text == "" {
		return "", false
	}
	results, failed := h.fire(ctx, cfg, reply)
	for _, r := range results {
		if r.Replace != nil && *r.Replace != "" {
			return *r.Replace, true
		}
	}
	if held && failed > 0 {
		return withheld, true
	}
	return reply.Text, false
}

// PreLLMCall runs pre_llm_call hooks. If any hook blocks with a reason, it returns that block alone;
// otherwise it runs deferred Prompt.Cleared callbacks first, collects notices, and joins injected context.
func (h *Hooks) PreLLMCall(ctx context.Context, cfg *config.Config, prompt Prompt) (block, context string, notices []string) {
	held := &clearance{}
	prompt.cleared = held
	results := h.Fire(ctx, cfg, prompt)
	later := held.close()
	var blocks, parts []string
	for _, r := range results {
		if r.Action != Block {
			continue
		}
		if message := strings.TrimSpace(r.Message); message != "" {
			blocks = append(blocks, message)
		}
	}
	if len(blocks) > 0 {
		return blocks[0], "", nil
	}
	for _, work := range later {
		if ctx.Err() != nil {
			break
		}
		r := clearedWork(ctx, work)
		if r == nil {
			continue
		}
		if notice := strings.TrimSpace(r.Message); notice != "" {
			notices = append(notices, notice)
		}
		if strings.TrimSpace(r.Context) != "" {
			parts = append(parts, r.Context)
		}
	}
	for _, r := range results {
		if r.Action == Block {
			continue
		}
		if notice := strings.TrimSpace(r.Message); notice != "" {
			notices = append(notices, notice)
		}
		if strings.TrimSpace(r.Context) == "" {
			continue
		}
		parts = append(parts, Spill(cfg, r.Context, prompt.Session, "plugin hook"))
	}
	return "", strings.Join(parts, "\n\n"), notices
}

// clearedWork executes a deferred Prompt.Cleared callback, recovering from panics.
func clearedWork(ctx context.Context, work func(ctx context.Context) *Result) (result *Result) {
	defer func() {
		if p := recover(); p != nil {
			log.Warn().Msgf("deferred pre_llm_call callback failed: %v", p)
			result = nil
		}
	}()
	return work(ctx)
}

// PreVerify runs pre_verify hooks and returns the first Continue or Block message, or empty to allow completion.
func (h *Hooks) PreVerify(ctx context.Context, cfg *config.Config, verify Verify) string {
	for _, r := range h.Fire(ctx, cfg, verify) {
		action := strings.ToLower(strings.TrimSpace(r.Action))
		if message := strings.TrimSpace(r.Message); (action == Continue || action == Block) && message != "" {
			return message
		}
	}
	return ""
}

// endBound caps how long one session's on_session_finalize or on_session_reset callbacks hold the caller. Those callbacks are a plugin's
// last chance to flush the session, so each one runs to completion instead of being cut off by the callback timeout, but the session
// close, the reset, or the process stop waiting on them moves on after this bound.
const endBound = 10 * time.Second

// Finalize runs on_session_finalize hooks and returns non-empty trimmed user messages. It waits at most endBound, or until ctx ends: the
// callbacks still running then finish in the background, their messages are dropped, and the caller moves on, so a slow plugin cannot
// hold a session close or the process stop past the shutdown watchdog.
func (h *Hooks) Finalize(ctx context.Context, cfg *config.Config, finalized Finalized) []string {
	results, ok := h.within(ctx, cfg, finalized)
	if !ok {
		log.Warn().Str("session", finalized.Session).Str("reason", finalized.Reason).
			Msgf("Session close hooks ran longer than %gs, so icebath moved on and lets them finish in the background", endBound.Seconds())
		return nil
	}
	var out []string
	for _, r := range results {
		if message := strings.TrimSpace(r.Message); message != "" {
			out = append(out, message)
		}
	}
	return out
}

// Reset runs on_session_reset hooks under the same bound as Finalize.
func (h *Hooks) Reset(ctx context.Context, cfg *config.Config, reset Reset) {
	if _, ok := h.within(ctx, cfg, reset); !ok {
		log.Warn().Str("session", strs.Deref(reset.Old)).Str("reason", reset.Reason).
			Msgf("Session reset hooks ran longer than %gs, so icebath moved on and lets them finish in the background", endBound.Seconds())
	}
}

// within fires event in the background and waits up to endBound or until ctx ends, reporting false when callbacks are still running then.
// The callbacks keep running without ctx's cancellation, so a flush already under way is not cut short by the caller leaving, until
// Settle stops them at shutdown. Once Settle ran nothing fires: the stores a callback may use are closing.
func (h *Hooks) within(ctx context.Context, cfg *config.Config, event Event) ([]Result, bool) {
	if !h.Has(cfg, event.Point()) {
		return nil, true
	}
	h.mu.Lock()
	if h.settled {
		h.mu.Unlock()
		log.Warn().Str("point", event.Point()).Msg("Session hooks did not run because icebath is shutting down and has already stopped its hooks")
		return nil, true
	}
	h.late.Add(1)
	h.mu.Unlock()
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(h.life, cancel)
	done := make(chan []Result, 1)
	go func() {
		defer h.late.Done()
		defer cancel()
		defer stop()
		done <- h.Fire(run, cfg, event)
	}()
	timer := time.NewTimer(endBound)
	defer timer.Stop()
	select {
	case results := <-done:
		return results, true
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil, false
}

// Settle ends the session close and reset callbacks still running in the background, so none outlives the stores it may use. It lets
// them finish for up to endBound, then cancels their context and waits until they return. The shutdown watchdog bounds a callback that
// ignores its context. Call it at shutdown once every session was closed and before the stores close.
func (h *Hooks) Settle() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.settled = true
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.late.Wait()
		close(done)
	}()
	timer := time.NewTimer(endBound)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}
	log.Warn().Msgf("Session close hooks were still running %gs after the sessions closed, so icebath stopped them", endBound.Seconds())
	h.end()
	<-done
}

// Classify runs transform_api_error_classification hooks and returns the first classification accepted by known, or nil.
func (h *Hooks) Classify(ctx context.Context, cfg *config.Config, failure Classify, known func(reason string) bool) *Classification {
	var picks []*Classification
	for _, r := range h.Fire(ctx, cfg, failure) {
		if r.Class == nil {
			continue
		}
		class := *r.Class
		class.Reason = strings.ToLower(strings.TrimSpace(class.Reason))
		if !known(class.Reason) {
			continue
		}
		class.Message = strings.TrimSpace(class.Message)
		picks = append(picks, &class)
	}
	if len(picks) == 0 {
		return nil
	}
	if len(picks) > 1 {
		log.Warn().Msgf("transform_api_error_classification: skipped %s after the first result in registration order won "+
			"(run-all-then-pick-first)", strs.Count(len(picks)-1, "valid classification"))
	}
	return picks[0]
}

// Editable fields for pre_transcription hooks.
var transcriptionFields = []string{"model", "language", "prompt"}

// Transcribe runs pre_transcription hooks and applies the last-written model, language, and prompt overrides while keeping file_path read-only.
func (h *Hooks) Transcribe(ctx context.Context, cfg *config.Config, audio Transcription) (model, language, prompt string) {
	model, prompt = strs.Deref(audio.Model), strs.Deref(audio.Prompt)
	set := map[string]string{}
	for _, r := range h.Fire(ctx, cfg, audio) {
		if r.Context != "" {
			log.Debug().Msg("pre_transcription hook returned unsupported field context, ignoring.")
		}
		for _, key := range slices.Sorted(maps.Keys(r.Set)) {
			switch {
			case key == "file_path":
				log.Warn().Msg("pre_transcription hook attempted to change file_path (read-only), ignoring the attempt.")
			case !slices.Contains(transcriptionFields, key):
				log.Debug().Msg("pre_transcription hook returned unsupported field " + key + ", ignoring.")
			default:
				set[key] = r.Set[key]
			}
		}
	}
	if value, ok := set["model"]; ok {
		model = value
	}
	if value, ok := set["prompt"]; ok {
		prompt = value
	}
	return model, set["language"], prompt
}
