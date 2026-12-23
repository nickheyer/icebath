package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prompt templates for goal continuations, judge evaluations, and contract drafting.
const (
	goalContinuation = "[Continuing toward your standing goal]\nGoal: {goal}\n\nContinue working toward this goal. Take the next concrete " +
		"step. If you believe the goal is complete, state so explicitly and stop. If you are blocked and need input from the user, say so " +
		"clearly and stop."
	goalContinuationContract = "[Continuing toward your standing goal]\nGoal: {goal}\n\nCompletion contract:\n{contract_block}\n\nContinue " +
		"working toward the outcome above. Take the next concrete step. Stay within the stated boundaries and do not violate the constraints. " +
		"Before claiming the goal is done, satisfy the Verification criterion and show the concrete evidence (command output, file contents, " +
		"test result). If you hit the stated stop condition or are otherwise blocked and need user input, say so clearly and stop."
	goalContinuationSubgoals = "[Continuing toward your standing goal]\nGoal: {goal}\n\nAdditional criteria the user added along the way:\n" +
		"{subgoals_block}\n\nContinue working toward the goal AND all additional criteria. Take the next concrete step. If you believe the goal " +
		"and every additional criterion are complete, state so explicitly and stop. If you are blocked and need input from the user, say so " +
		"clearly and stop."
	goalContinuationGate = "[Continuing toward your standing goal, a quality gate failed]\nGoal: {goal}\n\nThe quality gate command below " +
		"must pass before this goal can be declared done, and it just failed (attempt {attempt} of {max_retries}):\n  $ {command}\nExit code: " +
		"{exit_code}\nOutput (tail):\n```\n{output}\n```\n\nFix the underlying problem so this gate passes, then run it again to confirm. Do not " +
		"declare the goal complete while any gate fails. If the gate itself is wrong or cannot pass, say so clearly and stop."
	judgeSystem = "You are a strict judge evaluating whether an autonomous agent has achieved a user's stated goal. You receive the goal text, " +
		"the agent's most recent response, and, when present, a list of background processes the agent has running. Decide one of four " +
		"verdicts.\n\nDONE: the goal is fully satisfied.\n- The response explicitly confirms the goal was completed, OR\n- The response " +
		"clearly shows the final deliverable was produced.\nDONE requires the deliverable to actually exist. If the response only explains why " +
		"the goal cannot be reached, the verdict is BLOCKED, not DONE.\n\nBLOCKED: the goal cannot be satisfied as stated.\n- The response " +
		"explains the goal is genuinely unachievable (impossible, out of scope, no valid path to the deliverable), or refuses to fabricate a " +
		"deliverable that cannot exist, OR\n- The response explains progress is blocked and the next step needs user input to proceed.\nReturn " +
		"BLOCKED with the reason describing what is blocking. BLOCKED is a refusal, not a completion. Never return BLOCKED for a goal that was " +
		"achieved.\nWhen the block is an error the agent hit (an HTTP status, an API, sign-in or token failure), quote the error text verbatim " +
		"in the reason and attribute it only to a provider, service or credential the response itself mentions. Never infer one the response does " +
		"not mention. An unnamed 401 belongs to the model provider the agent was calling, not to some other service's token.\n\nWAIT: the goal " +
		"is NOT done, but the next step is to wait for async work to finish rather than act again. Choose this ONLY when the agent's progress " +
		"is genuinely gated on something running independently:\n- A background process listed below is still running AND the response shows the " +
		"agent is waiting on its result (for example a CI poller, build, test run or deploy). If the process has a session id, return it in " +
		"wait_on_session. That releases when the process exits OR its watch_patterns trigger fires, so use it for a long-lived watcher " +
		"that signals mid-run and may never exit. Otherwise return its pid in wait_on_pid, which releases on exit only.\n- The agent says it " +
		"is rate-limited, backing off or must wait a fixed period. Return seconds in wait_for_seconds.\n- The agent has delegated " +
		"subagents still running (stated below as active delegations) and the response says it is waiting on them with nothing else " +
		"dispatchable. Return wait_for_seconds between 600 and 1800. Their results wake the agent automatically, and poking it again now only " +
		"produces a status recap.\nPicking WAIT parks the loop without burning a turn. It resumes automatically when the pid exits or the time " +
		"elapses. Do NOT pick WAIT just because work remains, only when poking the agent again now would be pure busy-work because it can't " +
		"progress until the async thing finishes.\n\nCONTINUE: not done, and there is a concrete next step the agent can take right now. " +
		"This is the default when in doubt.\n\nReply ONLY with a single JSON object on one line. Shapes:\n{\"verdict\": \"done\", \"reason\": " +
		"\"<one sentence>\"}\n{\"verdict\": \"blocked\", \"reason\": \"<one sentence>\"}\n{\"verdict\": \"continue\", \"reason\": \"<one " +
		"sentence>\"}\n{\"verdict\": \"wait\", \"wait_on_session\": \"<id>\", \"reason\": \"<one sentence>\"}\n{\"verdict\": \"wait\", " +
		"\"wait_on_pid\": <int>, \"reason\": \"<one sentence>\"}\n{\"verdict\": \"wait\", \"wait_for_seconds\": <int>, \"reason\": \"<one " +
		"sentence>\"}"
	judgeDelegations = "Active delegations: the agent has {count} delegated subagent batch(es) still running. Their results are delivered to " +
		"it automatically when they finish.\n\n"
	judgeBackground = "Background processes the agent currently has running (it may be waiting on one of these):\n{background_lines}\n\n"
	judgeUser       = "Goal:\n{goal}\n\nAgent's most recent response:\n{response}\n\n{background_block}Current time: {current_time}\n\nIs the " +
		"goal satisfied: done, blocked, continue, or wait?"
	judgeUserSubgoals = "Goal:\n{goal}\n\nAdditional criteria the user added along the way (all must also be satisfied for the goal to be " +
		"DONE):\n{subgoals_block}\n\nAgent's most recent response:\n{response}\n\n{background_block}Current time: {current_time}\n\nDecision: For " +
		"each numbered criterion above, find concrete evidence in the agent's response that the criterion is satisfied. Do not accept generic " +
		"phrases like 'all requirements met' or 'implying it was done'. Require specific evidence (a file contents excerpt, an output line, a " +
		"command result). If ANY criterion lacks specific evidence in the response, the goal is NOT done, so return CONTINUE (or WAIT if " +
		"blocked on a listed background process).\n\nIs the goal AND every additional criterion satisfied?"
	judgeUserContract = "Goal:\n{goal}\n\nCompletion contract (the authoritative definition of done):\n{contract_block}\n\nAgent's most " +
		"recent response:\n{response}\n\n{background_block}Current time: {current_time}\n\nDecision rules:\n- The goal is DONE only when the " +
		"Verification criterion is satisfied AND the response shows concrete evidence (a command result, file contents excerpt, " +
		"test or benchmark output), not a claim like 'done' or 'all tests pass' without evidence.\n- If any stated Constraint was violated, the " +
		"goal is NOT done, so return CONTINUE.\n- If the response shows the agent is waiting on a listed background process to satisfy the " +
		"Verification criterion (for example CI is the verification and it is still running), return WAIT on that process instead of poking " +
		"the agent again, which would be pure busy-work.\n- If the response explains the work is genuinely unachievable or hits the stated " +
		"Stop condition and needs user input, the goal is NOT done, so return BLOCKED with the reason describing the block.\n- Otherwise the " +
		"goal is NOT done, so return CONTINUE.\n\nIs the goal satisfied per its completion contract: done, blocked, continue, or wait?"
	draftSystem = "You turn a user's plain-language objective into a structured completion contract for an autonomous coding agent. The " +
		"contract has five fields:\n- outcome: the single end state that must be true when done\n- verification: the specific test, command " +
		"or artifact that PROVES the outcome (must be concrete and checkable)\n- constraints: what must NOT change or regress\n- boundaries: " +
		"which files, dirs, tools, or systems are in scope\n- stop_when: the condition under which the agent should stop and ask for human " +
		"input instead of pushing on\n\nInfer sensible, specific values from the objective and any project context implied by it. Prefer " +
		"concrete verification (a named test command, a build, a benchmark) over vague phrases. Keep each field to one or two sentences. If a " +
		"field genuinely cannot be inferred, use an empty string for it.\n\nReply ONLY with a single JSON object on one line:\n{\"outcome\": " +
		"\"...\", \"verification\": \"...\", \"constraints\": \"...\", \"boundaries\": \"...\", \"stop_when\": \"...\"}"
)

// Judge verdict values.
const (
	verdictDone     = "done"
	verdictBlocked  = "blocked"
	verdictContinue = "continue"
	verdictWait     = "wait"
)

// contractField maps a lowercased goal line prefix to its completion contract field, and reports false when the prefix is unknown.
func contractField(prefix string) (string, bool) {
	switch prefix {
	case "outcome", "goal", "done", "done when":
		return "outcome", true
	case "verification", "verify", "verified by", "evidence", "proof":
		return "verification", true
	case "constraints", "constraint", "preserve", "must not", "do not change":
		return "constraints", true
	case "boundaries", "boundary", "scope", "allowed", "files":
		return "boundaries", true
	case "stop when", "stop_when", "blocked", "stop if blocked", "give up when":
		return "stop_when", true
	}
	return "", false
}

// judgeObject matches the first brace-delimited object in a judge reply, across lines.
var judgeObject = lazyRegexp(`(?s)\{.*?\}`)

// parseContract extracts the goal headline and structured contract fields from text.
func parseContract(text string) (string, goalContract) {
	var headline []string
	fields := map[string][]string{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if prefix, value, ok := strings.Cut(line, ":"); ok {
			if key, known := contractField(strings.ToLower(strings.TrimSpace(prefix))); known && strings.TrimSpace(value) != "" {
				fields[key] = append(fields[key], strings.TrimSpace(value))
				continue
			}
		}
		headline = append(headline, line)
	}
	joined := func(key string) string { return strings.TrimSpace(strings.Join(fields[key], " ")) }
	return strings.TrimSpace(strings.Join(headline, " ")), goalContract{Outcome: joined("outcome"), Verification: joined("verification"),
		Constraints: joined("constraints"), Boundaries: joined("boundaries"), StopWhen: joined("stop_when")}
}

// subgoalLines formats subgoals as a numbered markdown list.
func subgoalLines(subgoals []string, label string) string {
	lines := make([]string, len(subgoals))
	for i, text := range subgoals {
		lines[i] = fmt.Sprintf("- %s%d. %s", label, i+1, text)
	}
	return strings.Join(lines, "\n")
}

// goalPrompt formats the continuation prompt for an active goal, including any contract and subgoals.
func goalPrompt(g *goalState) string {
	switch {
	case !g.Contract.empty():
		block := g.Contract.block()
		if len(g.Subgoals) > 0 {
			block = extraCriteria(block, g.Subgoals)
		}
		return fill(goalContinuationContract, map[string]string{"goal": g.Goal, "contract_block": block})
	case len(g.Subgoals) > 0:
		return fill(goalContinuationSubgoals, map[string]string{"goal": g.Goal, "subgoals_block": subgoalLines(g.Subgoals, "")})
	}
	return fill(goalContinuation, map[string]string{"goal": g.Goal})
}

// extraCriteria appends subgoals to a contract block.
func extraCriteria(block string, subgoals []string) string {
	lines := []string{block}
	for i, text := range subgoals {
		lines = append(lines, fmt.Sprintf("- Extra criterion %d: %s", i+1, text))
	}
	return strings.Join(lines, "\n")
}

// kickoff returns goal, or a short reference if the user just pasted the same goal text.
func kickoff(goal, last string) string {
	g, l := strs.Line(goal), strs.Line(last)
	if utf8.RuneCountInString(g) >= goalRepasteMinChars && strings.Contains(l, g) &&
		float64(utf8.RuneCountInString(g)) >= goalRepasteMinShare*float64(utf8.RuneCountInString(l)) {
		return goalAlreadySeenKick
	}
	return goal
}

// replyObject extracts a JSON object from raw, stripping optional code fences.
func replyObject(raw string) map[string]any {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "```") {
		text = strings.Trim(text, "`")
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = rest
		}
	}
	var object map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(&object) == nil && object != nil {
		return object
	}
	if match := judgeObject().FindString(text); match != "" {
		decoder := json.NewDecoder(strings.NewReader(match))
		decoder.UseNumber()
		if decoder.Decode(&object) == nil {
			return object
		}
	}
	return nil
}

// positive parses a positive integer from a JSON number or string, returning 0 otherwise.
func positive(value any) int {
	switch v := value.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return int(min(n, 1<<31-1))
		}
		if f, err := v.Float64(); err == nil && f >= 1 {
			return int(min(f, 1<<31-1))
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// judgement holds the parsed verdict from the goal judge.
type judgement struct {
	verdict, reason string
	parseFailed     bool
	transportFailed bool
	// Wait target: background session ID, PID, or duration in seconds.
	process string
	pid     int
	seconds int
}

// parseVerdict parses the judge's JSON response, failing open to continue on invalid output.
func parseVerdict(raw string) judgement {
	if strings.TrimSpace(raw) == "" {
		return judgement{verdict: verdictContinue, reason: "The judge did not answer", parseFailed: true}
	}
	object := replyObject(raw)
	word, ok := object[verdictKey].(string)
	if object == nil || !ok {
		log.Debug().Str("answer", strs.Clip(raw, 200)).Msg("Goal judge returned an unparseable response")
		return judgement{verdict: verdictContinue, reason: "The judge's answer could not be read", parseFailed: true}
	}
	reason := ""
	if text, ok := object["reason"].(string); ok {
		reason = strings.TrimSpace(text)
	}
	out := judgement{verdict: strings.ToLower(strings.TrimSpace(word)), reason: reason}
	switch out.verdict {
	case verdictDone, verdictBlocked, verdictContinue:
		return out
	case verdictWait:
	default:
		out.verdict = verdictContinue
		return out
	}
	if id, ok := object["wait_on_session"].(string); ok && strings.TrimSpace(id) != "" {
		out.process = strings.TrimSpace(id)
		return out
	}
	if out.pid = positive(object["wait_on_pid"]); out.pid > 0 {
		return out
	}
	if out.seconds = positive(object["wait_for_seconds"]); out.seconds > 0 {
		return out
	}
	return judgement{verdict: verdictContinue, reason: strs.Filled(reason, "The judge asked to wait without specifying a target")}
}

// verdictKey is the JSON field containing the judge's verdict.
const verdictKey = "verdict"

// backgroundBlock formats running background jobs for the judge prompt.
func (a *Agent) backgroundBlock(r *run) string {
	if a.terminal == nil || a.terminal.Jobs == nil {
		return ""
	}
	var lines []string
	for _, p := range a.terminal.Jobs.List(a.settings(r), r.sessionID(), false) {
		if p.Status != "running" || p.Pid == 0 {
			continue
		}
		// Truncate process fields to 120 characters for the judge prompt budget.
		field := func(text string) string {
			return strs.Clip(strings.TrimSpace(strings.ReplaceAll(text, "\n", " ")), 120)
		}
		line := fmt.Sprintf("- pid %d", p.Pid)
		if p.SessionID != "" {
			line += ", session " + p.SessionID
		}
		line += ": " + field(p.Command)
		if p.Uptime != nil {
			line += fmt.Sprintf(" (running %ds)", *p.Uptime)
		}
		if len(p.WatchPatterns) > 0 {
			line += " | watch_patterns=" + fmt.Sprint(p.WatchPatterns)
			if p.WatchHit != nil && *p.WatchHit {
				line += " [already matched]"
			}
		} else if p.Notify {
			line += " | notify_on_complete"
		}
		if p.OutputPreview != nil {
			if tail := field(*p.OutputPreview); tail != "" {
				line += " | recent output: " + tail
			}
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return fill(judgeBackground, map[string]string{"background_lines": strings.Join(lines, "\n")})
}

// askJudge invokes the goal-judge helper model with system and prompt.
func (a *Agent) askJudge(ctx context.Context, r *run, system, prompt string) (string, error) {
	settings := a.settings(r)
	_, route, _ := a.current(r)
	aux := a.helpers(r, settings, route)
	zero := 0.0
	tokens := settings.GetInt(auxiliary.Task{Name: agentconfig.GoalJudgeTask}.Key(agentconfig.GoalJudgeMaxTokens))
	return aux.Complete(ctx, auxiliary.Request{Task: agentconfig.GoalJudgeTask, Messages: auxiliary.Prompt(system, prompt), MaxTokens: tokens,
		Temperature: &zero})
}

// judge evaluates whether response satisfies g, failing open to continue on transport errors.
func (a *Agent) judge(ctx context.Context, r *run, g *goalState, response string) judgement {
	if strings.TrimSpace(response) == "" {
		return judgement{verdict: verdictContinue, reason: "The reply was empty"}
	}
	background := a.backgroundBlock(r)
	if n := a.async.liveFor(r.sessionID()); n > 0 {
		background += fill(judgeDelegations, map[string]string{"count": strconv.Itoa(n)})
	}
	// Clip prompt inputs to fit the helper model's context budget.
	values := map[string]string{"goal": strs.Clip(g.Goal, 2000), "response": strs.Clip(response, judgeResponseChars), "background_block": background,
		"current_time": time.Now().Format("2006-01-02 15:04:05 MST")}
	template := judgeUser
	switch {
	case !g.Contract.empty():
		block := g.Contract.block()
		if len(g.Subgoals) > 0 {
			block = extraCriteria(block, g.Subgoals)
		}
		values["contract_block"] = strs.Clip(block, 2500)
		template = judgeUserContract
	case len(g.Subgoals) > 0:
		values["subgoals_block"] = strs.Clip(subgoalLines(g.Subgoals, ""), 2000)
		template = judgeUserSubgoals
	}
	raw, err := a.askJudge(ctx, r, judgeSystem, fill(template, values))
	if err != nil {
		log.Info().Str("session", r.sessionID()).Err(err).Msg("Goal judge unreachable, continuing")
		if _, none := errors.AsType[*auxiliary.NoProvider](err); none {
			return judgement{verdict: verdictContinue, reason: "No model is set up for Goal checks", transportFailed: true}
		}
		// Provider is configured for Goal checks but currently unavailable.
		if unavailable, ok := errors.AsType[*auxiliary.Unavailable](err); ok {
			return judgement{verdict: verdictContinue, reason: unavailable.Reason(), transportFailed: true}
		}
		return judgement{verdict: verdictContinue, reason: "The judge could not be reached", transportFailed: true}
	}
	judged := parseVerdict(raw)
	log.Info().Str("session", r.sessionID()).Str("verdict", judged.verdict).Str("reason", strs.Clip(judged.reason, 120)).Msg("Goal judged")
	return judged
}

// draftContract asks the judge helper model to generate a completion contract from objective.
func (a *Agent) draftContract(ctx context.Context, r *run, objective string) *goalContract {
	// Truncate objective to 4000 characters for the helper prompt budget.
	raw, err := a.askJudge(ctx, r, draftSystem, "Objective:\n"+strs.Clip(objective, 4000))
	if err != nil {
		log.Info().Str("session", r.sessionID()).Err(err).Msg("Failed to draft goal contract")
		return nil
	}
	object := replyObject(raw)
	if object == nil {
		return nil
	}
	text := func(key string) string {
		value, _ := object[key].(string)
		return strings.TrimSpace(value)
	}
	contract := goalContract{Outcome: text("outcome"), Verification: text("verification"), Constraints: text("constraints"),
		Boundaries: text("boundaries"), StopWhen: text("stop_when")}
	if contract.empty() {
		return nil
	}
	return &contract
}

// goalStep holds the post-turn user notice, optional continuation prompt, and the goal's author.
type goalStep struct {
	note, prompt string
	by           tools.Author
}

// haltGoal pauses g with reason, drops queued goal continuations, and returns note.
func (a *Agent) haltGoal(ctx context.Context, r *run, g *goalState, reason, note string) goalStep {
	g.Status, g.PausedReason = agentconfig.GoalPaused, reason
	g.clearWait()
	if err := a.commitGoal(ctx, r, g); err != nil {
		if errors.Is(err, errGoalChanged) {
			return goalStep{}
		}
		return goalStep{note: goalNotKept(err)}
	}
	r.dropContinuations()
	return goalStep{note: note}
}

// goalNotKept formats the notice shown when a goal update fails to persist.
func goalNotKept(err error) string {
	return "The goal could not be saved, so the agent stops working on it: " + strs.Sentence(err.Error()) + " Type /goal resume to try again."
}

// evaluateGoal judges the active goal after a turn (ignoring goals created after began) and returns the next step.
func (a *Agent) evaluateGoal(ctx context.Context, r *run, reply string, began time.Time) (goalStep, error) {
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil || g == nil || g.Status != agentconfig.GoalActive || g.Created.After(began) {
		return goalStep{}, err
	}
	if a.goalWaiting(r, g) {
		return goalStep{note: "Goal waiting on " + goalWaitWords(g) + "."}, nil
	}
	g.TurnsUsed++
	g.LastTurn = time.Now()
	r.waiting("Checking whether the goal is done...")
	judged := a.judge(ctx, r, g, reply)
	r.waiting("")
	g.LastVerdict, g.LastReason = judged.verdict, judged.reason
	if judged.parseFailed {
		g.ParseFailures++
	} else {
		g.ParseFailures = 0
	}
	if judged.transportFailed {
		g.TransportFailures++
	} else {
		g.TransportFailures = 0
	}
	reason := strings.TrimSuffix(judged.reason, ".")
	if judged.verdict == verdictWait {
		if step, ok := a.parkGoal(ctx, r, g, judged); ok {
			return step, nil
		}
	}
	switch {
	case judged.verdict == verdictBlocked:
		why := "the judge found it unreachable"
		if reason != "" {
			why += ": " + strs.Lower(reason)
		}
		return a.haltGoal(ctx, r, g, why, "Goal paused because "+why+". Change the goal with /goal followed by new text, or continue anyway with "+
			"/goal resume."), nil
	case judged.verdict == verdictDone:
		// Verify quality gates pass before marking the goal done.
		if step, err := a.checkGates(ctx, r, g); err != nil || step != nil {
			if step == nil {
				return goalStep{}, err
			}
			return *step, err
		}
		g.Status = agentconfig.GoalDone
		g.clearWait()
		if err := a.commitGoal(ctx, r, g); err != nil {
			return goalStep{}, err
		}
		r.dropContinuations()
		if reason == "" {
			return goalStep{note: "Goal reached."}, nil
		}
		return goalStep{note: "Goal reached: " + reason + "."}, nil
	case g.TransportFailures >= judgeTransportFails:
		return a.haltGoal(ctx, r, g, fmt.Sprintf("the judge could not be reached %d times in a row", g.TransportFailures),
			fmt.Sprintf("Goal paused. The model that checks goals could not be reached %d times in a row. Pick another model for Goal checks in "+
				"/settings helper models, then /goal resume.", g.TransportFailures)), nil
	case g.ParseFailures >= judgeParseFailures:
		return a.haltGoal(ctx, r, g, fmt.Sprintf("the judge failed to give a usable verdict %d times in a row", g.ParseFailures),
			fmt.Sprintf("Goal paused. The goal check model failed to give a usable verdict %d times in a row. Pick a stricter model for Goal "+
				"checks in /settings helper models, then /goal resume.", g.ParseFailures)), nil
	case g.TurnsUsed >= g.MaxTurns:
		return a.haltGoal(ctx, r, g, fmt.Sprintf("it used all %d turns", g.MaxTurns),
			fmt.Sprintf("Goal paused after %d of %d turns. Use /goal resume to continue, or /goal clear to stop.", g.TurnsUsed, g.MaxTurns)), nil
	}
	if err := a.commitGoal(ctx, r, g); err != nil {
		return goalStep{}, err
	}
	note := fmt.Sprintf("Not done yet, turn %d of %d.", g.TurnsUsed, g.MaxTurns)
	if reason != "" {
		note = fmt.Sprintf("Not done yet, turn %d of %d: %s.", g.TurnsUsed, g.MaxTurns, reason)
	}
	return goalStep{note: note, prompt: goalPrompt(g), by: g.By}, nil
}

// continueGoal queues a goal continuation prompt and starts a turn if idle, unless one is already queued. The turn runs as by
// (the goal's chat sender, or the local user when zero). Caller holds r.mu.
func (a *Agent) continueGoal(r *run, by tools.Author, prompt string) {
	if prompt == "" || r.child != nil || slices.ContainsFunc(r.queue, func(q queued) bool { return q.goal }) {
		return
	}
	r.push(queued{text: prompt, hidden: true, goal: true, byline: byline{author: by}})
	if err := a.kick(r); err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to start goal continuation turn")
	}
}

// goalGoes reports whether the session's goal is active and not parked.
func (a *Agent) goalGoes(ctx context.Context, r *run) bool {
	g, err := a.loadGoal(ctx, r.sessionID())
	return err == nil && g != nil && g.Status == agentconfig.GoalActive && !g.parked()
}

// errGoalChanged indicates the goal was modified or cleared while being evaluated.
var errGoalChanged = errors.New("The goal changed while it was being checked.")

// commitGoal persists g unless the stored goal was modified concurrently.
func (a *Agent) commitGoal(ctx context.Context, r *run, g *goalState) error {
	r.goalMu.Lock()
	defer r.goalMu.Unlock()
	current, err := a.loadGoal(ctx, r.sessionID())
	if err != nil {
		return err
	}
	if current == nil || current.Status != agentconfig.GoalActive || !current.Created.Equal(g.Created) || current.Goal != g.Goal {
		return errGoalChanged
	}
	// Preserve subgoals and gates added concurrently, and the chat sender who wrote them into the goal meanwhile.
	g.Subgoals, g.SubgoalsBy, g.By = current.Subgoals, current.SubgoalsBy, current.By
	if len(current.Gates) != len(g.Gates) {
		g.Gates = current.Gates
	}
	return a.swapGoal(ctx, r, current, g)
}

// afterTurn evaluates the session's goal after a root turn completes and schedules any continuation.
func (a *Agent) afterTurn(ctx context.Context, r *run, reply string, began time.Time) {
	if r.subagent() != nil {
		return
	}
	step, err := a.evaluateGoal(ctx, r, reply, began)
	if errors.Is(err, errGoalChanged) {
		return
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to evaluate goal")
		step = goalStep{note: goalNotKept(err)}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if step.note != "" {
		a.notify(r, step.note)
	}
	a.continueGoal(r, step.by, step.prompt)
}
