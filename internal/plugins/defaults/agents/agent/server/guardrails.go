package server

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// attended lists interactive surfaces where loop warnings suffice unless LoopHardStop is enabled.
var attended = []string{"cli", "tui", "desktop", "acp", "subagent", "api_server"}

const (
	// identicalThreshold is the number of consecutive identical calls that triggers a loop notice.
	identicalThreshold = 3
	// cyclePeriod and cycleHistory bound repeating call-cycle detection.
	cyclePeriod  = 4
	cycleHistory = 64
	// Minimum result length for replacing repeated identical outputs with a reference note, and argument preview limit.
	referenceMinChars    = 512
	referencePreviewRune = 120
)

// readOnlyActions lists action parameter values that only read state and do not replay side effects.
var readOnlyActions = []string{"list", "status", "get", "show", "read", "view", "search", "poll", "wait", "log", "logs", "info", "describe"}

// Dynamic result keys and suffixes excluded when comparing successful calls for replay detection.
var (
	identifierKeys     = []string{"id", "ids", "uuid", "guid", "url", "uri", "href", "link", "etag", "timestamp", "created", "updated"}
	identifierSuffixes = []string{"_id", "_ids", "_url", "_uri", "_at", "_ts", "Id", "Ids", "Url", "At"}
)

// verdict represents a guardrail decision (allow, warn, steer, block, or halt).
type verdict struct {
	// allow/warn run the call, steer refuses the call without stopping the turn, and block/halt stop the turn after the batch.
	action  string
	code    string
	message string
	tool    string
	count   int
	hash    string
}

// allows reports whether the call should execute.
func (v verdict) allows() bool { return v.action == "allow" || v.action == "warn" }

// halts reports whether the turn should stop after the current batch finishes.
func (v verdict) halts() bool { return v.action == "block" || v.action == "halt" }

// changeCourse is appended to steer messages to direct the model to try a different approach.
const changeCourse = "Repeating it will not change the outcome. Change your approach (different arguments or a different tool) or answer the " +
	"user using what you already have."

// verdictMessage returns the message template for a verdict code, with {key} placeholders that fill substitutes.
func verdictMessage(code string) string {
	switch code {
	case "repeated_exact_failure_steer":
		return "Not run again: this is attempt {count} of the exact same {tool_name} call with identical arguments, and every " +
			"run failed the same way. " + changeCourse
	case "idempotent_no_progress_steer":
		return "Not run again: this is attempt {count} of the exact same {tool_name} call with identical arguments, and every " +
			"run returned the same result (already above). " + changeCourse
	case "repeated_successful_call_steer":
		return "Not run again: this is attempt {count} of the exact same {tool_name} call with identical arguments. It " +
			"already succeeded, so the action is done and running it again would only duplicate its effect. Take the next step or " +
			"answer the user."
	case "same_tool_failure_halt":
		return "Stopped {tool_name}: it failed {count} times this turn. Stop retrying the same failing tool path and choose a " +
			"different approach."
	case "repeated_exact_failure_warning":
		return "{tool_name} has failed {count} times with identical arguments. This looks like a loop. Inspect the error and change " +
			"strategy instead of retrying it unchanged."
	case "idempotent_no_progress_warning":
		return "{tool_name} returned the same result {count} times. Use the result already provided or change the query instead of " +
			"repeating it unchanged."
	case "identical_call_streak_steer":
		return "This is the {ordinal} consecutive identical call to {tool_name}: you have now made it {count} times in a row with " +
			"identical arguments and it returned the same result each time. " + changeCourse
	case "identical_cycle_steer":
		return "You have now repeated the same cycle of {period} tool calls (ending with {tool_name}) {count} times with identical " +
			"arguments and identical results. " + changeCourse
	case "loop_web_search_cap":
		return "Blocked {tool_name}: this turn has already made {cap} web searches, the per-turn limit. This looks like a runaway " +
			"search loop. Work with the results you already have and give the user your answer."
	case "loop_subagent_cap":
		return "Blocked {tool_name}: this turn has already spawned {count} subagents (limit {cap}). This looks like a runaway delegation " +
			"loop. Finish the work with the results you have and answer the user."
	}
	return ""
}

const identicalCallNotice = "[icebath note: this is the {ordinal} consecutive identical call to {tool_name} with identical arguments returning the " +
	"same result. Do not repeat it. Change arguments, use a different tool, or proceed with the results you have.]"

const identicalCycleNotice = "[icebath note: the last {count} rounds repeated the same cycle of {period} tool calls (ending with {tool_name}) with " +
	"identical arguments and identical results. Do not repeat the batch. Change arguments, use a different tool, or proceed with the results you have.]"

const identicalSuccessNotice = "[icebath note: this is the {ordinal} consecutive call to {tool_name} with identical arguments, and each one " +
	"succeeded. The action is already done, so repeating it unchanged only duplicates its effect. Move on to the next step or report back.]"

// fill substitutes {key} placeholders in template in a single pass.
func fill(template string, fields map[string]string) string {
	pairs := make([]string, 0, 2*len(fields))
	for name, value := range fields {
		pairs = append(pairs, "{"+name+"}", value)
	}
	return strings.NewReplacer(pairs...).Replace(template)
}

// signature uniquely identifies a tool call by tool name and canonical argument hash.
type signature struct {
	tool, args string
}

type noProgress struct {
	hash  string
	count int
}

type observed struct {
	sig        signature
	hash       string
	repeatable bool
}

// limits holds loop-detection and per-turn guardrail thresholds for a session surface.
type limits struct {
	warnings, hardStop                    bool
	exactWarn, sameWarn, noProgressWarn   int
	exactBlock, sameHalt, noProgressBlock int
	webSearches, subagents                int
	stalls                                bool
}

func guardLimits(settings *config.Config, platform string) limits {
	l := limits{
		warnings:        settings.GetBool(agentconfig.LoopWarnings),
		hardStop:        settings.GetBool(agentconfig.LoopHardStop),
		exactWarn:       settings.GetInt(agentconfig.LoopWarnExactFailure),
		sameWarn:        settings.GetInt(agentconfig.LoopWarnSameToolFailure),
		noProgressWarn:  settings.GetInt(agentconfig.LoopWarnNoProgress),
		exactBlock:      settings.GetInt(agentconfig.LoopStopExactFailure),
		sameHalt:        settings.GetInt(agentconfig.LoopStopSameToolFailure),
		noProgressBlock: settings.GetInt(agentconfig.LoopStopNoProgress),
		webSearches:     settings.GetInt(agentconfig.LoopMaxWebSearches),
		subagents:       settings.GetInt(agentconfig.LoopMaxSubagents),
		stalls:          settings.GetBool(agentconfig.StallGuards),
	}
	// Enable hard stops on unattended surfaces (chat apps, cron) unless disabled in settings.
	p := strings.ToLower(strings.TrimSpace(platform))
	if p != "" && !slices.Contains(attended, p) && settings.GetBool(agentconfig.LoopUnattendedHardStop) {
		l.hardStop = true
	}
	return l
}

// guardrails tracks per-turn tool failures, no-progress loops, replay streaks, cycles, and call caps.
type guardrails struct {
	limits
	// Protects concurrent updates from parallel tool calls in the same batch.
	mu   sync.Mutex
	defs map[string]tools.Def
	// Consecutive exact-argument failures and flags indicating a mutation occurred since the last failure.
	exact      map[signature]int
	progressed map[signature]bool
	// Distinct failing call signatures per tool in the current turn.
	failing map[string]map[signature]bool
	stuck   map[signature]noProgress
	halt    *verdict
	// Consecutive successful identical calls (ignoring dynamic IDs) for replay detection.
	succeeded      *signature
	succeededHash  string
	succeededCount int
	streak         *signature
	streakHash     string
	streakCount    int
	streakFirst    string
	history        []observed
	// Disk spill paths by tool call ID, used in duplicate-output reference notes.
	saved map[string]string
	// Per-turn web search and subagent counters.
	searched, spawned int
}

func newGuardrails(l limits, defs map[string]tools.Def) *guardrails {
	return &guardrails{limits: l, defs: defs, exact: map[signature]int{}, progressed: map[signature]bool{}, failing: map[string]map[signature]bool{},
		stuck: map[signature]noProgress{}, saved: map[string]string{}}
}

// decide builds a verdict and records the first halting verdict on g.
func (g *guardrails) decide(action, code, tool string, count int, sig signature, extra map[string]string) verdict {
	fields := map[string]string{"tool_name": tool, "count": strconv.Itoa(count)}
	for key, value := range extra {
		fields[key] = value
	}
	v := verdict{action: action, code: code, message: fill(verdictMessage(code), fields), tool: tool, count: count, hash: sig.args}
	if v.halts() && g.halt == nil {
		g.halt = &v
	}
	return v
}

func (g *guardrails) idempotent(tool string) bool {
	return g.defs[tool].Effect == tools.ReadOnly
}

// tracksReplay reports whether repeated identical successes of tool indicate an unintended side-effect replay.
func (g *guardrails) tracksReplay(tool string, args map[string]any) bool {
	def := g.defs[tool]
	if def.Effect == tools.ReadOnly || def.Fallible || def.Polls || def.Live {
		return false
	}
	action, _ := args["action"].(string)
	return !slices.Contains(readOnlyActions, strings.ToLower(strings.TrimSpace(action)))
}

// replayed reports whether sig has exceeded the consecutive identical success threshold; g.mu must be held.
func (g *guardrails) replayed(tool string, args map[string]any, sig signature) bool {
	return g.succeeded != nil && *g.succeeded == sig && g.tracksReplay(tool, args) && g.succeededCount >= g.noProgressBlock
}

// failures returns consecutive failure count for sig, resetting to 0 after a mutating call succeeds; g.mu must be held.
func (g *guardrails) failures(sig signature) int {
	if g.progressed[sig] {
		return 0
	}
	return g.exact[sig]
}

// unchanged returns the no-progress record for sig and whether it reached the block threshold; g.mu must be held.
func (g *guardrails) unchanged(tool string, sig signature) (noProgress, bool) {
	record, ok := g.stuck[sig]
	return record, ok && g.idempotent(tool) && record.count >= g.noProgressBlock
}

// capOf returns the error code, call weight, turn limit, and counter pointer for capped tools, or nil counter; g.mu must be held.
func (g *guardrails) capOf(tool string, args map[string]any) (string, int, int, *int) {
	counted := g.defs[tool].Counted
	if counted == nil {
		return "", 0, 0, nil
	}
	name, n := counted(args)
	switch name {
	case tools.CapSearches:
		return "loop_web_search_cap", n, g.webSearches, &g.searched
	case tools.CapSubagents:
		return "loop_subagent_cap", n, g.subagents, &g.spawned
	}
	return "", 0, 0, nil
}

// before evaluates pre-execution loop guards and per-turn caps, incrementing caps when allowed.
func (g *guardrails) before(tool string, args map[string]any) verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	sig := signatureOf(tool, args)
	if g.succeeded == nil || *g.succeeded != sig {
		g.succeeded, g.succeededCount = nil, 0
	} else if g.replayed(tool, args, sig) {
		g.succeededCount++
		return g.decide("steer", "repeated_successful_call_steer", tool, g.succeededCount, sig, nil)
	}
	if count := g.failures(sig); count >= g.exactBlock {
		g.exact[sig] = count + 1
		return g.decide("steer", "repeated_exact_failure_steer", tool, count+1, sig, nil)
	}
	if record, refused := g.unchanged(tool, sig); refused {
		g.stuck[sig] = noProgress{hash: record.hash, count: record.count + 1}
		return g.decide("steer", "idempotent_no_progress_steer", tool, record.count+1, sig, nil)
	}
	if code, n, limit, counter := g.capOf(tool, args); counter != nil {
		if n > 0 && limit > 0 && *counter >= limit {
			return g.decide("block", code, tool, *counter, sig, map[string]string{"cap": strconv.Itoa(limit)})
		}
		*counter += n
	}
	return verdict{action: "allow", code: "allow", tool: tool, hash: sig.args}
}

// screen builds the tools-host check for compression markers and pre-execution guardrails, recording steers if steered is non-nil.
func (g *guardrails) screen(def tools.Def, name string, steered *bool) func(args map[string]any) *tools.Screened {
	return func(args map[string]any) *tools.Screened {
		if paths := prunedArguments(def, args); len(paths) > 0 {
			blocked, _ := json.Marshal(map[string]any{"error": prunedArgumentsError, "message": prunedArgumentsMessage, "argument_paths": paths})
			return &tools.Screened{Result: string(blocked), Type: prunedArgumentsError, Message: prunedArgumentsMessage}
		}
		// Steers refuse the call without failing the turn, while blocks stop the turn after the batch completes.
		if v := g.before(name, args); !v.allows() {
			if steered != nil {
				*steered = !v.halts()
			}
			return &tools.Screened{Result: blockedResult(v), Type: "guardrail_block", Message: cmp.Or(v.message, "Tool blocked by guardrail policy")}
		}
		return nil
	}
}

// refuses reports whether before would currently reject the call without mutating counters.
func (g *guardrails) refuses(tool string, args map[string]any) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	sig := signatureOf(tool, args)
	if _, refused := g.unchanged(tool, sig); refused || g.replayed(tool, args, sig) || g.failures(sig) >= g.exactBlock {
		return true
	}
	_, n, limit, counter := g.capOf(tool, args)
	return counter != nil && n > 0 && limit > 0 && *counter >= limit
}

// after updates failure, replay, and no-progress state from a completed call and returns any warning or halt; g.mu must be held.
func (g *guardrails) after(tool string, args map[string]any, result string, failed bool) verdict {
	sig := signatureOf(tool, args)
	def := g.defs[tool]
	if failed {
		g.succeeded, g.succeededCount = nil, 0
		// Reset exact-failure count if a mutating tool succeeded since the last failure.
		if g.progressed[sig] {
			delete(g.progressed, sig)
			delete(g.exact, sig)
		}
		// Skip loop warnings for rate-limited errors since retrying is expected, though exact counts still track repeats.
		throttled := rateLimited(result)
		count := g.exact[sig] + 1
		g.exact[sig] = count
		if g.failing[tool] == nil {
			g.failing[tool] = map[signature]bool{}
		}
		g.failing[tool][sig] = true
		same := len(g.failing[tool])
		delete(g.stuck, sig)
		switch {
		case g.hardStop && !def.Fallible && same >= g.sameHalt:
			return g.decide("halt", "same_tool_failure_halt", tool, same, sig, nil)
		case g.warnings && !throttled && count >= g.exactWarn:
			return g.decide("warn", "repeated_exact_failure_warning", tool, count, sig, nil)
		case g.warnings && same >= g.sameWarn:
			v := g.decide("warn", "same_tool_failure_warning", tool, same, sig, nil)
			v.message = recoveryHint(def, tool, same)
			return v
		}
		return verdict{action: "allow", code: "allow", tool: tool, count: count, hash: sig.args}
	}
	delete(g.exact, sig)
	delete(g.failing, tool)
	// A successful mutation invalidates prior failure and unchanged-read state.
	if def.Effect == tools.Mutates || tools.Proved(def, result) {
		for s := range g.exact {
			g.progressed[s] = true
		}
		clear(g.failing)
		clear(g.stuck)
	}
	if g.tracksReplay(tool, args) {
		hash := replayHash(result)
		if g.succeeded != nil && *g.succeeded == sig && g.succeededHash == hash {
			g.succeededCount++
		} else {
			g.succeeded, g.succeededHash, g.succeededCount = &sig, hash, 1
		}
	} else {
		g.succeeded, g.succeededCount = nil, 0
	}
	if !g.idempotent(tool) {
		delete(g.stuck, sig)
		return verdict{action: "allow", code: "allow", tool: tool, hash: sig.args}
	}
	hash := resultHash(result, def.Volatile)
	repeat := 1
	if previous, ok := g.stuck[sig]; ok && previous.hash == hash {
		repeat = previous.count + 1
	}
	g.stuck[sig] = noProgress{hash: hash, count: repeat}
	if g.warnings && repeat >= g.noProgressWarn {
		return g.decide("warn", "idempotent_no_progress_warning", tool, repeat, sig, nil)
	}
	return verdict{action: "allow", code: "allow", tool: tool, count: repeat, hash: sig.args}
}

// observe tracks identical call streaks, cycles, and replays, returning any appended notice and duplicate-output reference; g.mu must be held.
func (g *guardrails) observe(tool string, args map[string]any, result, id string, failed, media bool) (notice, reference string) {
	sig := signatureOf(tool, args)
	def := g.defs[tool]
	hash := ""
	if !media {
		hash = resultHash(result, def.Volatile)
	}
	if !media && g.streak != nil && *g.streak == sig && g.streakHash == hash {
		g.streakCount++
	} else {
		g.streak, g.streakCount, g.streakHash, g.streakFirst = nil, 0, hash, id
		if !media {
			g.streak, g.streakCount = &sig, 1
		}
	}
	count := g.streakCount
	var steer *verdict
	if !def.Polls && count >= identicalThreshold {
		notice = fill(identicalCallNotice, map[string]string{"ordinal": strs.Ordinal(count), "tool_name": tool})
		// At the block threshold, emit a steer note for any repeated identical call without blocking execution.
		if count >= g.noProgressBlock {
			v := g.decide("steer", "identical_call_streak_steer", tool, count, sig, map[string]string{"ordinal": strs.Ordinal(count)})
			steer = &v
		}
	}
	if media {
		g.history = nil
	} else {
		g.history = append(g.history, observed{sig: sig, hash: hash, repeatable: def.Polls})
		if len(g.history) > cycleHistory {
			g.history = g.history[len(g.history)-cycleHistory:]
		}
		if notice == "" {
			if period, laps, ok := g.cycle(); ok {
				notice = fill(identicalCycleNotice, map[string]string{"count": strconv.Itoa(laps), "period": strconv.Itoa(period), "tool_name": tool})
				if laps >= g.noProgressBlock {
					v := g.decide("steer", "identical_cycle_steer", tool, laps, sig, map[string]string{"period": strconv.Itoa(period)})
					steer = &v
				}
			}
		}
	}
	// Warn when an identical mutating call repeats with only identifier fields changing.
	succeeded := 0
	if g.succeeded != nil && *g.succeeded == sig {
		succeeded = g.succeededCount
	}
	if notice == "" && !failed && succeeded >= identicalThreshold {
		notice = fill(identicalSuccessNotice, map[string]string{"ordinal": strs.Ordinal(succeeded), "tool_name": tool})
	}
	if !media && count >= 2 && !failed && utf8.RuneCountInString(result) >= referenceMinChars {
		preview := canonical(args)
		if utf8.RuneCountInString(preview) > referencePreviewRune {
			preview = strs.Head(preview, referencePreviewRune) + "..."
		}
		reference = tools.Repeated(tool, g.streakFirst, preview, g.saved[g.streakFirst])
	}
	// Escalated steer notes supersede lower-severity notices.
	if steer != nil {
		notice = loopNote(*steer)
	}
	return notice, reference
}

// cycle detects repeating call-and-result sequences of length 2..cyclePeriod; g.mu must be held.
func (g *guardrails) cycle() (int, int, bool) {
	h := g.history
	n := len(h)
	for period := 2; period <= cyclePeriod; period++ {
		if n < period*identicalThreshold {
			continue
		}
		laps := 1
		for base := n - period*2; base >= 0; base -= period {
			same := true
			for i := range period {
				if h[base+i].sig != h[n-period+i].sig || h[base+i].hash != h[n-period+i].hash {
					same = false
					break
				}
			}
			if !same {
				break
			}
			laps++
		}
		if laps < identicalThreshold {
			continue
		}
		polled := true
		for i := range period {
			polled = polled && h[n-period+i].repeatable
		}
		if !polled {
			return period, laps, true
		}
	}
	return 0, 0, false
}

// fold applies post-execution loop guards and stall detection to a completed tool result before spill/truncation.
func (g *guardrails) fold(tool string, args map[string]any, result, id string, failed, media bool) (reference, after string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v := g.after(tool, args, result, failed)
	notice := ""
	if g.stalls {
		notice, reference = g.observe(tool, args, result, id, failed, media)
	}
	if (v.action == "warn" || v.action == "halt") && v.message != "" {
		after += "\n\n" + loopNote(v)
	}
	if notice != "" {
		after += "\n\n" + notice
	}
	return reference, after
}

// kept records the spill file path for call id so repeated identical results can reference it.
func (g *guardrails) kept(id, result string) {
	if id == "" {
		return
	}
	if path, _, _, ok := tools.Saved(result); ok {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.saved[id] = path
	}
}

// blockedResult serializes a guardrail block or steer payload as JSON for the model.
func blockedResult(v verdict) string {
	body := map[string]any{"error": v.message, "guardrail": map[string]any{"action": v.action, "code": v.code, "message": v.message,
		"tool_name": v.tool, "count": v.count, "signature": map[string]any{"tool_name": v.tool, "args_hash": v.hash}}}
	if v.action == "steer" {
		body["error"], body[tools.GuardrailRefusal] = loopNote(v), true
	}
	return tools.JSON(body)
}

// loopNote formats a bracketed warning, steer, or hard-stop note for tool output.
func loopNote(v verdict) string {
	label := "Tool loop warning"
	switch v.action {
	case "halt":
		label = "Tool loop hard stop"
	case "steer":
		label = "Tool loop steer"
	}
	return fmt.Sprintf("[%s: %s; count=%d; %s]", label, v.code, v.count, v.message)
}

// haltNotice formats the user-facing notification when a loop guardrail stops a turn.
func haltNotice(v verdict, title string) string {
	why := "kept failing"
	if v.action == "block" {
		why = "reached the per-turn call limit"
	}
	return fmt.Sprintf("The reply was stopped because tool %s %s. Adjust limits in /settings tool loops.", cmp.Or(title, "in use"), why)
}

// haltReply formats the final assistant message when loop guardrails stop a turn.
func haltReply(v verdict, title string) string {
	name := cmp.Or(title, "the same tool")
	return fmt.Sprintf("I stopped retrying because I kept running %s %d times without making progress. The last result above shows what "+
		"blocked it. Tell me how you'd like to proceed, or send `continue` and I'll try a different approach.", name, v.count)
}

// recoveryHint returns diagnostic guidance when a tool fails repeatedly.
func recoveryHint(def tools.Def, tool string, count int) string {
	common := fmt.Sprintf("%s has failed %d times this turn. This looks like a loop. ", tool, count) +
		"Do not switch to text-only replies. Keep using tools, but diagnose before retrying. First inspect the latest error/output and verify your assumptions. "
	if def.Runs == tools.RunsCommands {
		return common + "For failed commands, run a small diagnostic such as `pwd && ls -la` in the same tool, then try an absolute path, a " +
			"simpler command, a different working directory, or a different tool that reads, writes or patches files directly."
	}
	return common + "Try different arguments, a narrower query/path, an absolute path when relevant, or a different tool that can make progress. If " +
		"the blocker is external, report the blocker after one diagnostic attempt instead of repeating the same failing path."
}

func signatureOf(tool string, args map[string]any) signature {
	return signature{tool: tool, args: digest(canonical(args))}
}

// canonical serializes args as sorted, compact JSON.
func canonical(args map[string]any) string {
	if args == nil {
		args = map[string]any{}
	}
	return canonicalJSON(args)
}

// canonicalJSON encodes value on one line without HTML escaping.
func canonicalJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// resultHash hashes result canonically when JSON, stripping volatile keys configured on the tool.
func resultHash(result string, volatile []string) string {
	parsed, ok := exactJSON(result)
	if !ok {
		return digest(result)
	}
	if object, ok := parsed.(map[string]any); ok {
		for _, key := range volatile {
			drop(object, key)
		}
	}
	return digest(canonicalJSON(parsed))
}

// drop deletes a dot-separated key path from object.
func drop(object map[string]any, path string) {
	head, rest, nested := strings.Cut(path, ".")
	if !nested {
		delete(object, head)
		return
	}
	if inner, ok := object[head].(map[string]any); ok {
		drop(inner, rest)
	}
}

// replayHash hashes a successful result after stripping dynamic identifier keys at all depths.
func replayHash(result string) string {
	parsed, ok := exactJSON(result)
	if !ok || parsed == nil {
		return digest(result)
	}
	return digest(canonicalJSON(withoutIdentifiers(parsed)))
}

// withoutIdentifiers recursively strips dynamic identifier keys from parsed JSON values.
func withoutIdentifiers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, inner := range v {
			if !identifierKey(key) {
				out[key] = withoutIdentifiers(inner)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, inner := range v {
			out[i] = withoutIdentifiers(inner)
		}
		return out
	}
	return value
}

// identifierKey reports whether key matches a dynamic identifier name or suffix.
func identifierKey(key string) bool {
	if slices.Contains(identifierKeys, strings.ToLower(key)) {
		return true
	}
	for _, suffix := range identifierSuffixes {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// rateLimit matches the words a throttled tool result uses: rate limit, too many requests, or the status 429.
var rateLimit = lazyRegexp(`(?i)rate[\s_-]?limit|too many requests|\b429\b`)

// rateLimited reports whether a failed tool result indicates upstream throttling.
func rateLimited(result string) bool {
	object := tools.Object(result)
	if object == nil {
		return rateLimit().MatchString(result[:min(len(result), 500)])
	}
	for _, key := range []string{"retry_after", "retryAfter", "retry_after_seconds", "retry_after_ms"} {
		if config.Truthy(object[key]) {
			return true
		}
	}
	for _, key := range []string{"status", "status_code", "code"} {
		if n, ok := object[key].(float64); ok && n == 429 {
			return true
		}
	}
	text := ""
	switch e := object["error"].(type) {
	case map[string]any:
		text, _ = e["message"].(string)
		if text == "" {
			text, _ = e["code"].(string)
		}
	case string:
		text = e
	}
	return text != "" && rateLimit().MatchString(text)
}

// Minimum length before untrusted tool output is wrapped in data delimiters.
const wrapMinChars = 32

// Window bounds for scanning provider elision markers.
const (
	elisionMin = 1000
	elisionMax = 65536
)

// elisions match the markers a provider leaves in a result it cut short.
var elisions = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`(?i)\.\.\.\s*\d+\s+more\s+items?`),
		regexp.MustCompile(`(?i)"has_more"\s*:\s*true`),
		regexp.MustCompile(`(?i)saved to sandbox`),
		regexp.MustCompile(`(?i)data_preview`),
	}
})

const elisionNotice = "\n[icebath note: this result contains provider-side elision markers (e.g. \"...N more items\" / has_more:true). The data " +
	"shown is INCOMPLETE, so page/fetch the remainder before treating any enumeration as complete.]"

// untrusted annotates elided output, scans for prompt injections with scans, the scanner that knows the declared variable names, and
// fences untrusted tool output above wrapMinChars.
func untrusted(scans *prompt.Scanner, def tools.Def, result string) (string, []string) {
	if len(result) >= elisionMin {
		window := result[:min(len(result), elisionMax)]
		for _, marker := range elisions() {
			if marker.MatchString(window) {
				result += elisionNotice
				break
			}
		}
	}
	found := scans.Threats(result, prompt.Context)
	if len(result) < wrapMinChars {
		return result, found
	}
	return tools.Outside(def.Name, result), found
}
