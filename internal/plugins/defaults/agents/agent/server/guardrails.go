package server

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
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

// Surfaces someone watches as the turn runs, where a looping tool is only warned about unless the user stops it too
var attended = map[string]bool{"cli": true, "tui": true, "desktop": true, "acp": true, "subagent": true, "api_server": true}

const (
	// Identical calls in a row that earn the model a notice
	identicalThreshold = 3
	// Longest repeating cycle of calls looked for, and how many calls are kept to look in
	cyclePeriod  = 4
	cycleHistory = 64
	// Smallest repeated result worth replacing by a note pointing at the first, and how much of the arguments the note quotes. The note
	// replaces a large result to save the model's context. The quoted arguments only identify the call, a longer quote ends in "...", and
	// the full arguments are in the model's own call, which the note gives by its id
	referenceMinChars    = 512
	referencePreviewRune = 120
)

// Values of an action argument that only read state: a call repeated with one of them that succeeds with a changing result observes,
// such as a listing or a status, and replays no side effect
var readOnlyActions = map[string]bool{"list": true, "status": true, "get": true, "show": true, "read": true, "view": true, "search": true,
	"poll": true, "wait": true, "log": true, "logs": true, "info": true, "describe": true}

// Keys of a result whose values a call that changes something refreshes each time it runs, such as the id, link or time of what it made,
// and the endings that mark such keys. Everything else of the result must match for a repeated call to count as a replay of the first
var (
	identifierKeys = map[string]bool{"id": true, "ids": true, "uuid": true, "guid": true, "url": true, "uri": true, "href": true, "link": true,
		"etag": true, "timestamp": true, "created": true, "updated": true}
	identifierSuffixes = []string{"_id", "_ids", "_url", "_uri", "_at", "_ts", "Id", "Ids", "Url", "At"}
)

// What the guardrails make of one call
type verdict struct {
	// allow, warn, steer, block or halt. A steer refuses the call while the turn goes on, a block refuses it and the turn stops after its
	// batch, a halt stops the turn after the batch of a call that ran
	action  string
	code    string
	message string
	tool    string
	count   int
	hash    string
}

// Whether the call runs
func (v verdict) allows() bool { return v.action == "allow" || v.action == "warn" }

// Whether the turn stops once the call's batch is done
func (v verdict) halts() bool { return v.action == "block" || v.action == "halt" }

// What every steer tells the model to do in place of the call it refused
const changeCourse = "Repeating it will not change the outcome. Change your approach (different arguments or a different tool) or answer the " +
	"user with what you already have."

var verdictMessages = map[string]string{
	"repeated_exact_failure_steer": "Not run again: this is attempt {count} of the exact same {tool_name} call with identical arguments, and every " +
		"run failed the same way. " + changeCourse,
	"idempotent_no_progress_steer": "Not run again: this is attempt {count} of the exact same {tool_name} call with identical arguments, and every " +
		"run returned the same result (already above). " + changeCourse,
	"repeated_successful_call_steer": "Not run again: this is attempt {count} of the exact same {tool_name} call with identical arguments. It " +
		"already succeeded, so the action is done and running it again would only duplicate its effect. Take the next step or answer the user.",
	"same_tool_failure_halt":         "Stopped {tool_name}: it failed {count} times this turn. Stop retrying the same failing tool path and choose a different approach.",
	"repeated_exact_failure_warning": "{tool_name} has failed {count} times with identical arguments. This looks like a loop. Inspect the error and change strategy instead of retrying it unchanged.",
	"idempotent_no_progress_warning": "{tool_name} returned the same result {count} times. Use the result already provided or change the query instead of repeating it unchanged.",
	"identical_call_streak_steer": "This is the {ordinal} consecutive identical call to {tool_name}: you have now made it {count} times in a row with " +
		"identical arguments and it returned the same result each time. " + changeCourse,
	"identical_cycle_steer": "You have now repeated the same cycle of {period} tool calls (ending with {tool_name}) {count} times with identical " +
		"arguments and identical results. " + changeCourse,
	"loop_web_search_cap": "Blocked {tool_name}: this turn has already made {cap} web searches, the per-turn limit. This looks like a runaway " +
		"search loop. Work with the results you already have and give the user your answer.",
	"loop_subagent_cap": "Blocked {tool_name}: this turn has already spawned {count} subagents (limit {cap}). This looks like a runaway delegation " +
		"loop. Finish the work with the results you have and answer the user.",
}

const identicalCallNotice = "[icebath note: this is the {ordinal} consecutive identical call to {tool_name} with identical arguments returning the " +
	"same result. Do not repeat it. Change arguments, use a different tool, or proceed with the results you have.]"

const identicalCycleNotice = "[icebath note: the last {count} rounds repeated the same cycle of {period} tool calls (ending with {tool_name}) with " +
	"identical arguments and identical results. Do not repeat the batch. Change arguments, use a different tool, or proceed with the results you have.]"

const identicalSuccessNotice = "[icebath note: this is the {ordinal} consecutive call to {tool_name} with identical arguments, and each one " +
	"succeeded. The action is already done, so repeating it unchanged only duplicates its effect. Move on to the next step or report back.]"

// Fills the {name} places of a template in one pass, so a value that holds braces of its own is never filled in turn
func fill(template string, fields map[string]string) string {
	pairs := make([]string, 0, 2*len(fields))
	for name, value := range fields {
		pairs = append(pairs, "{"+name+"}", value)
	}
	return strings.NewReplacer(pairs...).Replace(template)
}

// Identity of a call: its tool and a hash of its arguments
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

// Limits of the guardrails, from the profile's settings and the surface the session is on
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
	// Nobody watches a chat app or a scheduled run, so a tool failing over and over there stops the reply unless that is turned off
	if p := strings.ToLower(strings.TrimSpace(platform)); p != "" && !attended[p] && settings.GetBool(agentconfig.LoopUnattendedHardStop) {
		l.hardStop = true
	}
	return l
}

// What the guardrails keep of one turn's calls: failures, results that did not change, replays of calls that succeeded, streaks and cycles
// of identical calls, the files results were saved to, and the per turn caps. A repeated identical call never ends the turn: it is
// refused, the count rising, and the turn's step limit is the backstop
type guardrails struct {
	limits
	// Calls of a batch run at once tell it what they did one at a time
	mu   sync.Mutex
	defs map[string]tools.Def
	// Failures of each call, and the calls a change landed after since they last failed, whose next failure counts from one
	exact      map[signature]int
	progressed map[signature]bool
	// Distinct failing calls of each tool this turn, so identical repeats count once
	failing map[string]map[signature]bool
	stuck   map[signature]noProgress
	halt    *verdict
	// The call made over and over in a row whose runs all succeeded with the same result but for its identifiers, and how many times
	succeeded      *signature
	succeededHash  string
	succeededCount int
	streak         *signature
	streakHash     string
	streakCount    int
	streakFirst    string
	history        []observed
	// Files the results of calls were saved to, by call id, which the note in place of a later identical result points at
	saved map[string]string
	// Web searches made and subagents started this turn
	searched, spawned int
}

func newGuardrails(l limits, defs map[string]tools.Def) *guardrails {
	return &guardrails{limits: l, defs: defs, exact: map[signature]int{}, progressed: map[signature]bool{}, failing: map[string]map[signature]bool{},
		stuck: map[signature]noProgress{}, saved: map[string]string{}}
}

// The verdict of the code for the call, a block or a halt kept as the one the turn stops for when it is the first
func (g *guardrails) decide(action, code, tool string, count int, sig signature, extra map[string]string) verdict {
	fields := map[string]string{"tool_name": tool, "count": strconv.Itoa(count)}
	for key, value := range extra {
		fields[key] = value
	}
	v := verdict{action: action, code: code, message: fill(verdictMessages[code], fields), tool: tool, count: count, hash: sig.args}
	if v.halts() && g.halt == nil {
		g.halt = &v
	}
	return v
}

func (g *guardrails) idempotent(tool string) bool {
	return g.defs[tool].Effect == tools.ReadOnly
}

// Whether a call that succeeded with the same arguments and result again replays a side effect: a tool that may change something, whose
// failures are no part of its normal output, that is not polled and drives no live screen, called with no action that only reads
func (g *guardrails) tracksReplay(tool string, args map[string]any) bool {
	def := g.defs[tool]
	if def.Effect == tools.ReadOnly || def.Fallible || def.Polls || def.Live {
		return false
	}
	action, _ := args["action"].(string)
	return !readOnlyActions[strings.ToLower(strings.TrimSpace(action))]
}

// Whether the call replays one that succeeded in a row as many times as no progress may run; g.mu held
func (g *guardrails) replayed(tool string, args map[string]any, sig signature) bool {
	return g.succeeded != nil && *g.succeeded == sig && g.tracksReplay(tool, args) && g.succeededCount >= g.noProgressBlock
}

// Failures of the call that count against it, none once a change landed since it last failed; g.mu held
func (g *guardrails) failures(sig signature) int {
	if g.progressed[sig] {
		return 0
	}
	return g.exact[sig]
}

// The record of a read whose result did not change, and whether it repeated as many times as no progress may run; g.mu held
func (g *guardrails) unchanged(tool string, sig signature) (noProgress, bool) {
	record, ok := g.stuck[sig]
	return record, ok && g.idempotent(tool) && record.count >= g.noProgressBlock
}

// The cap of the turn a call of the tool counts against, as the tool counts its calls: the code of its refusal, how many the call counts,
// the cap, zero for none, and the count so far. A nil count for a call that counts against no cap; g.mu held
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

// Whether a call may run, given what this turn's calls did so far: a replay of a call that succeeded, a call that failed the same way as
// often as it may and a read that returned the same result as often as it may are refused as steers on every surface, each counting the
// refused call, and a call past a cap of the turn is blocked. Every other call is counted against its cap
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

// The checks a call of the tool runs inside the tools host after the pre_tool_call hooks, on the arguments they left: the compression marker
// check, then the guardrails. steered, when set, tells whether a refusal of the guardrails was a steer, which fails nothing
func (g *guardrails) screen(def tools.Def, name string, steered *bool) func(args map[string]any) *tools.Screened {
	return func(args map[string]any) *tools.Screened {
		if paths := prunedArguments(def, args); len(paths) > 0 {
			blocked, _ := json.Marshal(map[string]any{"error": prunedArgumentsError, "message": prunedArgumentsMessage, "argument_paths": paths})
			return &tools.Screened{Result: string(blocked), Type: prunedArgumentsError, Message: prunedArgumentsMessage}
		}
		// A steer fails nothing and the turn goes on, a block stops the turn once the batch is done
		if v := g.before(name, args); !v.allows() {
			if steered != nil {
				*steered = !v.halts()
			}
			return &tools.Screened{Result: blockedResult(v), Type: "guardrail_block", Message: cmp.Or(v.message, "Tool blocked by guardrail policy")}
		}
		return nil
	}
}

// Whether before would refuse the call were it made now, nothing counted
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

// Takes in how a call went, giving the warning or the stop it earns; g.mu held
func (g *guardrails) after(tool string, args map[string]any, result string, failed bool) verdict {
	sig := signatureOf(tool, args)
	def := g.defs[tool]
	if failed {
		g.succeeded, g.succeededCount = nil, 0
		// A failure after a change landed is a new attempt, not a replay
		if g.progressed[sig] {
			delete(g.progressed, sig)
			delete(g.exact, sig)
		}
		// A throttled call retried later is right, so it earns no warning, though it counts toward the refusal of an endpoint that keeps
		// throttling the same call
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
	// A change that landed is progress for every call still counted as failing, and the state the reads saw may have moved, so a read
	// refused as unchanged runs again
	if def.Effect == tools.Mutates || tools.Wrote(tool, result) {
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

// Tracks calls identical to the one before, cycles of them and replays of calls that succeeded: the notice the model is given after the
// result, the steer that takes its place once a streak or cycle runs on, and the note that takes the place of a long result identical to
// the first of the streak. A result with images forms no streak. It never refuses a call; g.mu held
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
		// The streak steers at the threshold of no progress whatever the tool, the call still run, since an unchanged result may be a
		// wait that is right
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
	// A call that succeeded again with the same result but for its identifiers replayed its side effect, which the next one is refused for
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
	// The steer of a streak or cycle stands in place of the notice it follows on from
	if steer != nil {
		notice = loopNote(*steer)
	}
	return notice, reference
}

// Period and laps of a cycle of identical calls ending with the last one, false when there is none. A cycle of polled calls alone is none;
// g.mu held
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

// What the guardrails make of the whole result of a call that ran, before any of it is saved aside: the note that takes its place when it
// is identical to the first result of a streak, empty to keep it, and what follows the result: the warning or stop the call earned and the
// notice or steer of a streak, a cycle or a replay. media for a result that hands the model images, which forms no streak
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

// Keeps the file the session's copy of the call's result points at, when it was saved aside, for the note in place of a later identical
// result to point at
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

// Result handed the model in place of a call the guardrails refused. A steer refused it with nothing failed, so it is marked a refusal no
// failure count takes in, and says why in the words of its note
func blockedResult(v verdict) string {
	body := map[string]any{"error": v.message, "guardrail": map[string]any{"action": v.action, "code": v.code, "message": v.message,
		"tool_name": v.tool, "count": v.count, "signature": map[string]any{"tool_name": v.tool, "args_hash": v.hash}}}
	if v.action == "steer" {
		body["error"], body[tools.GuardrailRefusal] = loopNote(v), true
	}
	return tools.JSON(body)
}

// The line a warning, steer or stop adds to a result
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

// What the user is told of a loop that stopped the reply
func haltNotice(v verdict, title string) string {
	why := "kept failing"
	if v.action == "block" {
		why = "was called as many times as one reply allows"
	}
	return fmt.Sprintf("The reply was stopped because the tool %s %s. /settings tool loops sets when this happens.", cmp.Or(title, "in use"), why)
}

// Reply the turn ends with when the guardrails stopped it, the tool named by its title
func haltReply(v verdict, title string) string {
	name := cmp.Or(title, "the same tool")
	return fmt.Sprintf("I stopped retrying because I kept running %s %d times without making progress. The last result above shows what "+
		"blocked it. Tell me how you'd like to proceed, or send `continue` and I'll try a different approach.", name, v.count)
}

// What the model is told to do once a tool failed as often as earns a warning, more of it for a tool that runs commands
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

// Arguments as sorted compact JSON
func canonical(args map[string]any) string {
	if args == nil {
		args = map[string]any{}
	}
	return canonicalJSON(args)
}

// A value as JSON on one line, object keys sorted and text left unescaped
func canonicalJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// Hash of a result, read as JSON when it is, so key order and spacing don't count. The keys the tool says a run again changes on its own,
// such as the bookkeeping of a code kernel, left out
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

// Removes the key a dotted path names from the object, a key inside an object it holds for a path with dots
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

// Hash of a result that succeeded for the streak of replays: its identifiers left out at every depth, so a comment posted again matches
// the first while a poll whose state moved does not
func replayHash(result string) string {
	parsed, ok := exactJSON(result)
	if !ok || parsed == nil {
		return digest(result)
	}
	return digest(canonicalJSON(withoutIdentifiers(parsed)))
}

// A value read from JSON with every key that names an identifier left out of the objects it holds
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

// Whether a key of a result names an identifier a repeated call refreshes
func identifierKey(key string) bool {
	if identifierKeys[strings.ToLower(key)] {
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

var rateLimit = regexp.MustCompile(`(?i)rate[\s_-]?limit|too many requests|\b429\b`)

// Whether a failed result says the backend throttled the call, which retrying unchanged later can fix
func rateLimited(result string) bool {
	object := tools.Object(result)
	if object == nil {
		return rateLimit.MatchString(result[:min(len(result), 500)])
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
	return text != "" && rateLimit.MatchString(text)
}

// Untrusted results: wrapped in delimiters past this size
const wrapMinChars = 32

// Bounds of the look for a provider's own elision markers in a result
const (
	elisionMin = 1000
	elisionMax = 65536
)

var elisions = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\.\.\.\s*\d+\s+more\s+items?`),
	regexp.MustCompile(`(?i)"has_more"\s*:\s*true`),
	regexp.MustCompile(`(?i)saved to sandbox`),
	regexp.MustCompile(`(?i)data_preview`),
}

const elisionNotice = "\n[icebath note: this result contains provider-side elision markers (e.g. \"...N more items\" / has_more:true). The data " +
	"shown is INCOMPLETE, so page/fetch the remainder before treating any enumeration as complete.]"

// Result of a tool returning outside content as the model is handed it: a note when a provider cut it short, and wrapped so the model reads
// it as data. Any other result as it is. With it, what the scanner of injected instructions found in it, which the user is told of
func untrusted(def tools.Def, result string) (string, []string) {
	if len(result) >= elisionMin {
		window := result[:min(len(result), elisionMax)]
		for _, marker := range elisions {
			if marker.MatchString(window) {
				result += elisionNotice
				break
			}
		}
	}
	found := prompt.Threats(result, prompt.Context)
	if len(result) < wrapMinChars {
		return result, found
	}
	return tools.Outside(def.Name, result), found
}
