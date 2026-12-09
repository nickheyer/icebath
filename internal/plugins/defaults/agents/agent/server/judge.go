package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the agent and the judge model are told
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
		"in the reason and attribute it only to a provider, service or credential the response itself names. Never infer one the response does " +
		"not name. An unnamed 401 belongs to the model provider the agent was calling, not to some other service's token.\n\nWAIT: the goal " +
		"is NOT done, but the next step is to wait for async work to finish rather than act again. Choose this ONLY when the agent's progress " +
		"is genuinely gated on something running on its own:\n- A background process listed below is still running AND the response shows the " +
		"agent is waiting on its result (for example a CI poller, build, test run or deploy). If the process has a session id, return it in " +
		"wait_on_session. That releases when the process exits OR its watch_patterns trigger fires, so use it for a long-lived watcher " +
		"that signals mid-run and may never exit. Otherwise return its pid in wait_on_pid, which releases on exit only.\n- The agent says it " +
		"is rate-limited, backing off or must wait a fixed period. Return seconds in wait_for_seconds.\n- The agent has delegated " +
		"subagents still running (stated below as active delegations) and the response says it is waiting on them with nothing else " +
		"dispatchable. Return wait_for_seconds between 600 and 1800. Their results wake the agent on their own, and poking it again now only " +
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

// Verdicts of the judge
const (
	verdictDone     = "done"
	verdictBlocked  = "blocked"
	verdictContinue = "continue"
	verdictWait     = "wait"
)

// Words a line of goal text may start with to fill a part of the contract, such as "verify: go test ./..."
var contractWords = map[string]string{
	"outcome": "outcome", "goal": "outcome", "done": "outcome", "done when": "outcome",
	"verification": "verification", "verify": "verification", "verified by": "verification", "evidence": "verification", "proof": "verification",
	"constraints": "constraints", "constraint": "constraints", "preserve": "constraints", "must not": "constraints", "do not change": "constraints",
	"boundaries": "boundaries", "boundary": "boundaries", "scope": "boundaries", "allowed": "boundaries", "files": "boundaries",
	"stop when": "stop_when", "stop_when": "stop_when", "blocked": "stop_when", "stop if blocked": "stop_when", "give up when": "stop_when",
}

var judgeObject = regexp.MustCompile(`(?s)\{.*?\}`)

// The headline of goal text and the contract its field lines give
func parseContract(text string) (string, goalContract) {
	var headline []string
	fields := map[string][]string{}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if prefix, value, ok := strings.Cut(line, ":"); ok {
			if key, known := contractWords[strings.ToLower(strings.TrimSpace(prefix))]; known && strings.TrimSpace(value) != "" {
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

// Subgoals as numbered lines
func subgoalLines(subgoals []string, label string) string {
	lines := make([]string, len(subgoals))
	for i, text := range subgoals {
		lines[i] = fmt.Sprintf("- %s%d. %s", label, i+1, text)
	}
	return strings.Join(lines, "\n")
}

// The message that has the agent go on toward the goal: the contract first, the subgoals folded in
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

// The contract block with the subgoals as extra criteria after it
func extraCriteria(block string, subgoals []string) string {
	lines := []string{block}
	for i, text := range subgoals {
		lines = append(lines, fmt.Sprintf("- Extra criterion %d: %s", i+1, text))
	}
	return strings.Join(lines, "\n")
}

// What the first turn of a goal is sent: the goal, or a pointer to it when the message just sent was the goal pasted again
func kickoff(goal, last string) string {
	g, l := strs.Line(goal), strs.Line(last)
	if utf8.RuneCountInString(g) >= goalRepasteMinChars && strings.Contains(l, g) &&
		float64(utf8.RuneCountInString(g)) >= goalRepasteMinShare*float64(utf8.RuneCountInString(l)) {
		return goalAlreadySeenKick
	}
	return goal
}

// The JSON object of a model's reply: the whole reply with any code fence dropped, otherwise its first braced part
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
	if match := judgeObject.FindString(text); match != "" {
		decoder := json.NewDecoder(strings.NewReader(match))
		decoder.UseNumber()
		if decoder.Decode(&object) == nil {
			return object
		}
	}
	return nil
}

// A whole number above zero a field holds, 0 for anything else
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

// What the judge decided, with why in words a user reads, empty when it gave no reason
type judgement struct {
	verdict, reason string
	parseFailed     bool
	transportFailed bool
	// What a wait verdict waits on: a background process, a pid or seconds
	process string
	pid     int
	seconds int
}

// The verdict of a judge's reply, failing open to continue
func parseVerdict(raw string) judgement {
	if strings.TrimSpace(raw) == "" {
		return judgement{verdict: verdictContinue, reason: "The judge did not answer", parseFailed: true}
	}
	object := replyObject(raw)
	word, ok := object[verdictKey].(string)
	if object == nil || !ok {
		log.Debug().Str("answer", strs.Clip(raw, 200)).Msg("The goal judge's answer was not a verdict")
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
	return judgement{verdict: verdictContinue, reason: strs.Filled(reason, "The judge asked to wait but named nothing to wait on")}
}

// Field of a judge's reply that holds its verdict
const verdictKey = "verdict"

// Lines of the session's running background processes for the judge, empty when none runs
func (a *Agent) backgroundBlock(r *run) string {
	if a.terminal == nil || a.terminal.Jobs == nil {
		return ""
	}
	var lines []string
	for _, p := range a.terminal.Jobs.List(a.settings(r), r.sessionID(), false) {
		if p.Status != "running" || p.Pid == 0 {
			continue
		}
		// Each process field is cut to 120 characters with "..." for the judge's prompt budget, enough to identify the process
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

// The helper model's answer to a goal task, on the session's settings and route
func (a *Agent) askJudge(ctx context.Context, r *run, system, prompt string) (string, error) {
	settings := a.settings(r)
	_, route, _ := a.current(r)
	aux := a.helpers(r, settings, route)
	zero := 0.0
	tokens := settings.GetInt(auxiliary.Task{Name: agentconfig.GoalJudgeTask}.Key(agentconfig.GoalJudgeMaxTokens))
	return aux.Complete(ctx, auxiliary.Request{Task: agentconfig.GoalJudgeTask, Messages: auxiliary.Prompt(system, prompt), MaxTokens: tokens,
		Temperature: &zero})
}

// Asks the judge whether the goal is done after the reply, failing open to continue when it can't be reached
func (a *Agent) judge(ctx context.Context, r *run, g *goalState, response string) judgement {
	if strings.TrimSpace(response) == "" {
		return judgement{verdict: verdictContinue, reason: "The reply was empty"}
	}
	background := a.backgroundBlock(r)
	if n := a.async.liveFor(r.sessionID()); n > 0 {
		background += fill(judgeDelegations, map[string]string{"count": strconv.Itoa(n)})
	}
	// The judge is a helper model without tools, so each part of its prompt has a budget in its context, and a cut part ends in "..."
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
		log.Info().Str("session", r.sessionID()).Err(err).Msg("The goal judge could not be reached; continuing")
		if _, none := errors.AsType[*auxiliary.NoProvider](err); none {
			return judgement{verdict: verdictContinue, reason: "No model is set up for Goal checks", transportFailed: true}
		}
		// The provider set for Goal checks is there and can't take the call now
		if unavailable, ok := errors.AsType[*auxiliary.Unavailable](err); ok {
			return judgement{verdict: verdictContinue, reason: unavailable.Reason(), transportFailed: true}
		}
		return judgement{verdict: verdictContinue, reason: "The judge could not be reached", transportFailed: true}
	}
	judged := parseVerdict(raw)
	log.Info().Str("session", r.sessionID()).Str("verdict", judged.verdict).Str("reason", strs.Clip(judged.reason, 120)).Msg("Goal judged")
	return judged
}

// A completion contract the judge's model drafts from a plain objective, nil when it can't
func (a *Agent) draftContract(ctx context.Context, r *run, objective string) *goalContract {
	// The objective is cut to 4000 characters with "..." for the drafting helper's prompt budget
	raw, err := a.askJudge(ctx, r, draftSystem, "Objective:\n"+strs.Clip(objective, 4000))
	if err != nil {
		log.Info().Str("session", r.sessionID()).Err(err).Msg("A goal's contract could not be drafted")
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

// What comes after a turn toward a goal: a note for the user, and the message that has the agent go on, empty when it stops
type goalStep struct {
	note, prompt string
}

// The step after the gates failed, the judge failed or the turns ran out: the goal paused for the reason, what would go on toward it taken
// out of the queue, the user told the note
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

// Note of a goal whose change could not be kept, which stops the agent going on toward it
func goalNotKept(err error) string {
	return "⚠ The goal could not be saved, so the agent stops working on it: " + strs.Sentence(err.Error()) + " Type /goal resume to try again."
}

// Judges the goal after a turn that began at the time given and ended with the reply, and says what comes next. A goal set after the turn
// began is not what the turn worked on, so its first turn is the one its kickoff starts
func (a *Agent) evaluateGoal(ctx context.Context, r *run, reply string, began time.Time) (goalStep, error) {
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil || g == nil || g.Status != agentconfig.GoalActive || g.Created.After(began) {
		return goalStep{}, err
	}
	if a.goalWaiting(r, g) {
		return goalStep{note: "The goal waits on " + goalWaitWords(g) + "."}, nil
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
		why := "the judge found it can't be reached"
		if reason != "" {
			why += ": " + strs.Lower(reason)
		}
		return a.haltGoal(ctx, r, g, why, "Goal paused because "+why+". Change the goal with /goal followed by new text, or go on anyway with "+
			"/goal resume."), nil
	case judged.verdict == verdictDone:
		// The quality gates must pass before the goal counts as done, a gate that fails sending the agent on to fix it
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
	return goalStep{note: note, prompt: goalPrompt(g)}, nil
}

// Queues the message that has the agent go on toward the goal, after what the user queued, starting it when nothing runs. None when one
// waits already, so the goal never has two turns queued. r.mu held
func (a *Agent) continueGoal(r *run, prompt string) {
	if prompt == "" || r.child != nil || slices.ContainsFunc(r.queue, func(q queued) bool { return q.goal }) {
		return
	}
	r.push(queued{text: prompt, hidden: true, goal: true})
	if err := a.kick(r); err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not go on toward the goal")
	}
}

// Whether a message that goes on toward the session's goal still may: the goal active and not parked
func (a *Agent) goalGoes(ctx context.Context, r *run) bool {
	g, err := a.loadGoal(ctx, r.sessionID())
	return err == nil && g != nil && g.Status == agentconfig.GoalActive && !g.parked()
}

// The goal changed while it was judged, such as paused or cleared by the user, so what the judge found is let go
var errGoalChanged = errors.New("The goal changed while it was being checked.")

// Keeps what judging found of the goal, unless the user changed the goal meanwhile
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
	// Subgoals and gates added meanwhile stay
	g.Subgoals = current.Subgoals
	if len(current.Gates) != len(g.Gates) {
		g.Gates = current.Gates
	}
	return a.swapGoal(ctx, r, current, g)
}

// After a turn that began at the time given: the goal judged on its reply, an empty one counting as a turn not done, what the judge said
// told, and the agent sent on when the goal is not done. It runs on the turn's context, so stopping the session stops a gate or the judge's
// call too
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
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not judge the goal")
		step = goalStep{note: goalNotKept(err)}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if step.note != "" {
		a.notify(r, step.note)
	}
	a.continueGoal(r, step.prompt)
}
