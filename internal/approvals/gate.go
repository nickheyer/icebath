package approvals

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/launch"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hands over the launch flags that take a value, which the approval policy rule reads past to the config command after them. The rule is
// built once, on first use
func (a *Approvals) SetLaunch(r *launch.Registry) {
	rule := sync.OnceValue(func() *regexp2.Regexp { return detect.PolicyRule(r.Flags()) })
	a.rule.Store(&rule)
}

// The approval policy rule over the launch flags of the hand-over, nil before it, which the reader takes as the rule for -p and --profile
func (a *Approvals) policy() *regexp2.Regexp {
	if a == nil {
		return nil
	}
	if rule := a.rule.Load(); rule != nil {
		return (*rule)()
	}
	return nil
}

// Reader of commands for the profile for one pass of the guards, its icebath folders folded, with the policy rule of the launch flags
func (a *Approvals) reader(cfg *config.Config) *detect.Reader {
	return newReader(cfg, a.policy())
}

// Reader of commands for the profile with the policy rule given
func newReader(cfg *config.Config, policy *regexp2.Regexp) *detect.Reader {
	homes := []string{cfg.Dir(), cfg.ProfileDir(cfg.Profile())}
	for _, dir := range homes[:2] {
		homes = append(homes, fsx.Resolved(dir))
	}
	return detect.New(detect.Options{Profile: cfg.Profile(), Homes: homes, Policy: policy})
}

// Text shown to the user to decide on, on every surface an approval is shown: every secret masked whatever the profile's switch says, the
// values held for the profile among them, and anything that could hide part of it made visible
func display(cfg *config.Config, text string) string {
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	return tools.Visible(redact.Text(profile, text, redact.Mode{Force: true}))
}

// The approval as its hooks read it: what is asked, its keys, the session, where it is asked, and the turn and tool call that asked
func approval(ctx context.Context, c Context, p Prompt, surface string) hooks.Approval {
	return hooks.Approval{Command: p.Command, Description: p.Description, Key: strs.First(p.Keys), Keys: strs.List(slices.Clone(p.Keys)), SessionKey: c.Session,
		Surface: surface, Session: cmp.Or(hooks.TurnOf(ctx).Session, c.Session), Turn: hooks.TurnOf(ctx).ID, Call: hooks.CallOf(ctx),
		DataUse: hooks.TurnOf(ctx).DataUse}
}

// The wait for the user as the human input hooks read it
func humanInput(ctx context.Context, c Context, p Prompt) hooks.HumanInput {
	return hooks.HumanInput{Kind: "approval", ID: strs.Random(16), Session: cmp.Or(hooks.TurnOf(ctx).Session, c.Session), SessionKey: c.Session,
		Platform: cmp.Or(c.platform(), "cli"), Prompt: display(c.Config, p.Command), Turn: hooks.TurnOf(ctx).ID, Call: hooks.CallOf(ctx),
		DataUse: hooks.TurnOf(ctx).DataUse}
}

// Answer an approval came to as its hooks name it: the choice, cancelled when nobody could answer, timeout when nobody did
func choiceOf(out outcome) string {
	switch {
	case out.cancelled != "":
		return "cancelled"
	case out.choice != "":
		return out.choice
	}
	return "timeout"
}

// Wording of one kind of gate
type spec struct {
	noun string
	// Template of a refusal after the prompt, filled with reason, reason_addendum, timeout_addendum and breaker
	refused string
	// Refusal after a transport's deny, empty where transports aren't used
	transportDenied string
	// Log line of a smart approval
	smartLog string
	// The user's answer counts as theirs, resetting the denial count
	user bool
}

const stopCommand = " The user has NOT consented to this action. Do NOT retry this command, do NOT rephrase it, and do NOT attempt the same " +
	"outcome via a different command. Stop the current workflow and wait for the user to respond before taking any further destructive or " +
	"irreversible action."

const stopAction = " The user has NOT consented to this action. Do NOT retry it, do NOT rephrase it, and do NOT attempt the same outcome via a " +
	"different path."

var commandSpec = spec{noun: "command", user: true,
	refused: "BLOCKED: Command {reason}.{reason_addendum}" + stopCommand + "{timeout_addendum}{breaker}",
	transportDenied: "BLOCKED: User denied this command through the selected approval transport.{reason_addendum} The user has NOT consented to " +
		"this action. Do NOT retry or attempt the same outcome through another route.{breaker}",
	smartLog: "Smart approval: auto-approved '{command}' ({description})"}

var actionSpec = spec{noun: "action", refused: "BLOCKED: Action {reason}.{reason_addendum}" + stopAction + "{timeout_addendum}",
	transportDenied: "BLOCKED: User denied this action through the selected approval transport.{reason_addendum}" + stopAction}

// Template filled with the values by field name
func fill(template string, fields map[string]string) string {
	for k, v := range fields {
		template = strings.ReplaceAll(template, "{"+k+"}", v)
	}
	return template
}

// One plain sentence for the user on what became of what they were asked about. A prompt that ran out of time also says what to set
// Timeout to for a longer wait
func summary(cfg *config.Config, outcome, noun string) string {
	switch outcome {
	case "denied":
		return fmt.Sprintf("You denied this %s, so it did not run.", noun)
	case "timeout":
		waited, suggested := TimeoutNotice(cfg)
		text := fmt.Sprintf("No answer came within %s, so the %s did not run.", waited, noun)
		if suggested > max(timeout(cfg), 0) {
			text += fmt.Sprintf(" Set Timeout in Approvals to %s to wait longer.", window(suggested))
		}
		return text
	case "notify_failed":
		return fmt.Sprintf("The question could not reach you, so the %s did not run.", noun)
	case "cancelled":
		return fmt.Sprintf("The question was withdrawn or never reached you, so the %s did not run.", noun)
	case "blocked":
		return fmt.Sprintf("This %s is not allowed where nobody can answer, so it did not run.", noun)
	}
	return fmt.Sprintf("This %s did not run.", noun)
}

type refusal = tools.Refusal

func refused(cfg *config.Config, message, outcome, noun, reason string) *refusal {
	return &refusal{Message: message, Outcome: outcome, Summary: summary(cfg, outcome, noun), Reason: reason}
}

// Refusal of a detached fork's prompt, filled with what it was flagged as: nobody watches a fork, so nobody could answer it
const forkDenied = "BLOCKED: this needs the user's approval (%s), but a background task cannot ask the user. Do NOT retry; find an approach " +
	"that needs no approval."

// Refusal of an answer that is neither consent nor deny
const unrecognizedAnswer = "BLOCKED: the approval response was not a recognized decision (expected one of once/session/always to approve, or " +
	"deny to refuse). An unrecognized answer is treated as NO consent. Do NOT retry this action, do NOT rephrase it, and do NOT attempt the " +
	"same outcome via a different route. Report the failed approval to the user instead."

// Refusal of a command the scanners could not read to the end where no person reviews it, filled with why nobody does
const scanIncompleteMessage = "BLOCKED: this command is too long or complex for the approval guard to read to the end, so only a human may " +
	"approve it, and %s. Split it into smaller commands the guard can read, or ask the user to run it themselves. Do not run it from a file to " +
	"get around this check."

// Why nobody reviews a command: asking is off, nobody is there, or icebath confirmed it itself
const (
	noReviewerBypass       = "approvals are skipped or Mode is Never"
	noReviewerPresent      = "no person is present to review it"
	noReviewerPreconfirmed = "icebath pre-confirmed it without a person reviewing it"
)

func scanIncomplete(why string) *refusal {
	return &refusal{Outcome: "blocked", Message: fmt.Sprintf(scanIncompleteMessage, why)}
}

// What is asked: the text shown, what it was flagged as, the keys its answer is remembered under
type ask struct {
	target, description string
	// What the smart reviewer reads, the target when empty
	reviewed string
	keys     []string
	// The smart reviewer checks it first
	smart bool
	// Answers that last past this one may be given
	lasting bool
	// Changes to files the action makes
	edits []tools.Edit
	// Context nobody watches whose mode asks the channel of approvals, which alone asks then. nil where a window of the session asks
	unwatched *unattended
}

// Sentence of a refusal that gives the reason the user denied it with, empty for none
func givenReason(reason string) string {
	if reason == "" {
		return ""
	}
	return fmt.Sprintf(" Reason given by the user: \"%s\".", reason)
}

// What a decision came to: let through by the user or the reviewer, or refused. And who answered when not the user in a window of the
// session, such as a transport and the user it says answered
type decided struct {
	refusal *refusal
	user    bool
	smart   bool
	by      string
}

// Asks the user, after the smart reviewer when it is on, and turns the answer into the decision. A detached fork is refused before anyone
// hears of it. A finding only the person whose work it can lose may decide skips the reviewer. A reviewer's deny the user overrides, such a
// finding and a command too complex to read to the end are allowed for one run alone. A background child's prompt nothing in the session
// can show goes through the transport alone, and is refused once no transport answered it. A deny through a transport counts toward the
// breaker as a reviewer's does. Only once, session and always count as consent: anything else refuses
func (a *Approvals) decide(ctx context.Context, c Context, s spec, q ask) decided {
	cfg, id := c.Config, c.Session
	if c.Fork != "" {
		log.Warn().Str("fork", c.Fork).Str("key", strs.First(q.keys)).Msgf("An approval of a %s was refused in a detached fork, which nobody watches",
			s.noun)
		return decided{refusal: refused(cfg, fmt.Sprintf(forkDenied, q.description), "blocked", s.noun, "")}
	}
	manual := slices.ContainsFunc(q.keys, func(key string) bool { return detect.ManualOnly[key] })
	smartDenied := false
	if q.smart && !manual {
		// The approval hooks hear of the reviewer's look, and of its verdict when it gave one
		asked := approval(ctx, c, Prompt{Command: display(cfg, q.target), Description: display(cfg, q.description), Keys: q.keys}, "smart")
		a.hooks.Fire(ctx, cfg, asked)
		verdict := a.review(ctx, c, cmp.Or(q.reviewed, q.target), q.description)
		if verdict == approve || verdict == reject {
			a.hooks.Fire(ctx, cfg, hooks.Approved{Approval: asked, Choice: "smart_" + verdict, DecidedBy: "aux_llm"})
		}
		switch verdict {
		case approve:
			a.reset(id)
			log.Debug().Msg(fill(s.smartLog, map[string]string{"command": strs.Head(q.target, 60), "description": q.description,
				"session_key": id}))
			return decided{smart: true}
		case reject:
			a.deny(id)
			smartDenied = true
		}
	}
	oneShot := smartDenied || manual || slices.Contains(q.keys, detect.ScanIncomplete)
	lasting := q.lasting && !oneShot
	deny := func(template, outcome, reason string, fields map[string]string) decided {
		all := map[string]string{"description": q.description, "breaker": "", "reason": "", "reason_addendum": "", "timeout_addendum": ""}
		if strings.Contains(template, "{breaker}") {
			all["breaker"] = a.breaker(cfg, id)
		}
		for k, v := range fields {
			all[k] = v
		}
		return decided{refusal: refused(cfg, fill(template, all), outcome, s.noun, reason)}
	}
	grant := func(choice, by string) decided {
		if choice = Canonical(choice); !consent[choice] {
			log.Warn().Str("answer", strs.Head(choice, 40)).Strs("keys", q.keys).Str("session", id).
				Msg("Refused an approval answer, since only once, session and always count as consent")
			return decided{refusal: refused(cfg, unrecognizedAnswer, "unrecognized_answer", s.noun, "")}
		}
		if lasting {
			if err := a.remember(cfg, id, choice, q.keys); err != nil {
				log.Warn().Strs("keys", q.keys).Err(err).Msg("The always answer is in effect but could not be saved to allowed commands")
			}
		}
		if s.user {
			a.reset(id)
		}
		return decided{user: s.user, by: by}
	}
	p := Prompt{Command: display(cfg, q.target), Description: display(cfg, q.description), Keys: q.keys, Choices: choices(lasting, lasting),
		SmartDenied: smartDenied, Edits: q.edits, identity: q.target}
	// An unattended session asks only the channel, ignoring Session too.
	// A prompt the channel refuses or cannot ask is denied.
	if u := q.unwatched; u != nil {
		through := a.send(ctx, c, p, kindAsked(s.noun))
		through.fallback = false
		if !through.chosen {
			return decided{refusal: refused(cfg, u.block(fmt.Sprintf("approval required (%s)", q.description), s.noun+"s that need approval",
				"No approval channel accepts it, so find an alternative approach that avoids it."), "blocked", s.noun, "")}
		}
		choice, by, failed := a.transported(c, through, s.noun)
		switch {
		case failed != nil:
			return decided{refusal: failed}
		case Canonical(choice) == Deny:
			a.deny(id)
			return deny(s.transportDenied, "denied", through.reason, map[string]string{"reason_addendum": givenReason(through.reason)})
		}
		return grant(choice, by)
	}
	var out outcome
	asked := false
	if s.transportDenied != "" && c.Answer == nil {
		kind := kindAsked(s.noun)
		// Beside the session the prompt waits in the windows of the session and goes through the transport at once, the first answer taken; a
		// transport that is not there leaves it to the windows. A background child's prompt nothing in the session can show goes through the
		// transport alone
		if chosen, transport, written, _ := a.picked(c, kind); chosen && cfg.GetBool(approvalsconfig.TransportBeside) &&
			(transport == nil || c.Lease == nil || c.Lease.deliverable()) {
			if transport == nil {
				log.Warn().Str("transport", written).Msg("Selected approval transport is unavailable, so the prompt is asked only in the session")
				a.tellTransported(written, "unavailable")
				out = a.answered(ctx, c, p)
			} else {
				out = a.both(ctx, c, p, *transport, written, kind)
			}
			asked = true
		} else {
			through := a.send(ctx, c, p, kind)
			choice, by, failed := a.transported(c, through, s.noun)
			if failed != nil {
				return decided{refusal: failed}
			}
			switch Canonical(choice) {
			case "":
			case Deny:
				a.deny(id)
				return deny(s.transportDenied, "denied", through.reason, map[string]string{"reason_addendum": givenReason(through.reason)})
			default:
				return grant(choice, by)
			}
		}
	}
	if !asked {
		out = a.answered(ctx, c, p)
	}
	switch {
	case out.undelivered:
		return decided{refusal: refused(cfg, strandedMessage(s.noun), "notify_failed", s.noun, "")}
	case out.cancelled != "":
		return deny(s.refused, "cancelled", "", map[string]string{"reason": fmt.Sprintf("approval was withdrawn before the user answered (%s)", out.cancelled)})
	case out.choice == "":
		return deny(s.refused, "timeout", out.reason, map[string]string{"reason": "timed out without user response", "timeout_addendum": " Silence is not consent."})
	case out.transported && Canonical(out.choice) == Deny:
		a.deny(id)
		return deny(s.transportDenied, "denied", out.reason, map[string]string{"reason_addendum": givenReason(out.reason)})
	case Canonical(out.choice) == Deny:
		return deny(s.refused, "denied", out.reason, map[string]string{"reason": "denied by user", "reason_addendum": givenReason(out.reason)})
	}
	return grant(out.choice, out.by)
}

// One thing a flagged command needs consent for: the key an answer to it is kept under, and what it was flagged as
type finding struct{ key, description string }

// What the command needs consent for, each once: the first rule it matches, then every content rule apart from it, so an answer for a pipe
// to a shell never waves through a credential upload in the same command, then the finding of a command too complex to read to the end,
// so an answer kept for its first match cannot run what was never read. None when nothing flags it
func findings(r *detect.Reader, command string) []finding {
	first := r.Dangerous(command)
	if first == "" {
		return nil
	}
	out := []finding{{first, first}}
	add := func(key string) {
		if !slices.ContainsFunc(out, func(f finding) bool { return f.key == key }) {
			out = append(out, finding{key, key})
		}
	}
	for _, key := range r.Contents(command) {
		add(key)
	}
	if first != detect.ScanIncomplete && r.ScanIncomplete(command) {
		add(detect.ScanIncomplete)
	}
	return out
}

// Keys of the findings no earlier answer covers, by the scopes the check read, and their descriptions joined
func pending(found []finding, scopes map[string]string) ([]string, string) {
	var keys, texts []string
	for _, f := range found {
		if scopes[f.key] == "" {
			keys, texts = append(keys, f.key), append(texts, f.description)
		}
	}
	return keys, strings.Join(texts, "; ")
}

// One finding an earlier answer covers, where that answer is kept, and the allowlist entry when it is one
type covered struct{ description, scope, rule string }

// How the note names where each earlier answer is kept
var scopePhrases = map[string]string{
	scopeAllowlist: "the approvals.allowlist entry `{rule}` in config.yaml",
	scopePermanent: "an 'always' approval the user saved earlier",
	// Both a session and an always answer allow their keys for the session, so a session grant may be what is left of an always answer
	// whose allowlist entry was removed
	scopeSession: "an approval the user gave earlier in this session",
}

// The sentence the model reads of a flagged command an earlier answer let through, so the run reads as the user's decision rather than a
// way around the guard: what flagged it, and the answers that covered it, each named once. Empty for none
func note(entries []covered) string {
	if len(entries) == 0 {
		return ""
	}
	var flagged, reasons []string
	for _, entry := range entries {
		flagged = append(flagged, entry.description)
		phrase := strings.ReplaceAll(scopePhrases[entry.scope], "{rule}", entry.rule)
		if len(entries) > 1 {
			phrase = entry.description + ": " + phrase
		}
		if !slices.Contains(reasons, phrase) {
			reasons = append(reasons, phrase)
		}
	}
	return fmt.Sprintf("Command was flagged (%s) and auto-approved by %s.", strings.Join(flagged, "; "), strings.Join(reasons, "; "))
}

// The note for findings every one of which an earlier answer covers, labeled by the scopes the check itself read, so an answer taken back
// between the check and the note is never named. Empty when nothing flagged the command
func preapproved(found []finding, scopes map[string]string) string {
	entries := make([]covered, 0, len(found))
	for _, f := range found {
		entries = append(entries, covered{description: f.description, scope: scopes[f.key]})
	}
	return note(entries)
}

// The note for a command an allowlist entry let through whole, naming the entry. Empty when nothing flagged it
func allowlistNote(r *detect.Reader, command, rule string) string {
	found := findings(r, command)
	if len(found) == 0 {
		return ""
	}
	texts := make([]string, 0, len(found))
	for _, f := range found {
		texts = append(texts, f.description)
	}
	return note([]covered{{description: strings.Join(texts, "; "), scope: scopeAllowlist, rule: rule}})
}

// Writes to a remote repository the command makes that the allowlist does not hold, each once
func (a *Approvals) remoteWrites(r *detect.Reader, cfg *config.Config, command string) []string {
	var out []string
	for _, key := range r.RemoteWrites(command) {
		if !a.permanent(cfg, key) && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

// Refusal of the command in a context nobody watches whose mode denies, nil when it may run there: a finding the allowlist does not hold,
// then, in a context icebath started rather than a person, a write to a remote repository the allowlist does not hold
func (a *Approvals) unattendedDeny(r *detect.Reader, cfg *config.Config, u unattended, command string) *refusal {
	var texts []string
	for _, f := range findings(r, command) {
		if !a.permanent(cfg, f.key) {
			texts = append(texts, f.description)
		}
	}
	if len(texts) > 0 {
		return &refusal{Outcome: "blocked", Message: u.block(fmt.Sprintf("Command flagged as dangerous (%s)", strings.Join(texts, "; ")),
			"dangerous commands", "Find an alternative approach that avoids this command.")}
	}
	if u.personAsked {
		return nil
	}
	if writes := a.remoteWrites(r, cfg, command); len(writes) > 0 {
		return &refusal{Outcome: "blocked", Message: u.block(fmt.Sprintf("Command writes to a remote repository (%s)", strings.Join(writes, "; ")),
			"remote repository writes", "Do not retry it by another route; leave the merge or push for the user and report that it is waiting for them.")}
	}
	return nil
}

// Checks a shell command against every rule before it runs, asking the user when they flag it. cwd is the folder the command starts in,
// the process's own when empty. On an isolated backend only the always-deny patterns apply. A command the scanners could not read to the
// end only a person may allow: no skip, mode, allowlist entry, unattended mode or reviewer lets it through. A flagged command an earlier
// answer covers runs with a note naming that answer. A verdict that lets the command through says whether a person, the smart reviewer
// or the policy in force decided
func (a *Approvals) Command(ctx context.Context, c Context, command, cwd string, isolated bool) tools.Verdict {
	c.Session = a.home(c)
	cfg := c.Config
	r := a.reader(cfg)
	if isolated {
		if pattern := userDeny(r, cfg, command); pattern != "" {
			log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
			return tools.Verdict{Refusal: userDenyRefusal(pattern)}
		}
		return tools.Verdict{Policy: true}
	}
	if blocked := floor(r, cfg, command, cwd, cfg.GetString(terminalconfig.SudoPassword) != ""); blocked != nil {
		return tools.Verdict{Refusal: blocked}
	}
	mode := Mode(cfg)
	unread := r.ScanIncomplete(command)
	if a.Skips(c.Session) || mode == approvalsconfig.Off {
		if unread {
			return tools.Verdict{Refusal: scanIncomplete(noReviewerBypass)}
		}
		return tools.Verdict{Policy: true}
	}
	if !unread {
		if rule := allowlistEntry(cfg, command); rule != "" {
			return tools.Verdict{Note: allowlistNote(r, command, rule), Policy: true}
		}
	}
	// Where nobody watches, each context whose mode denies refuses what it flags, any of them deciding whatever the others say. One whose
	// mode asks the channel of approvals has it asked there alone. Else the command runs
	var through *unattended
	if !a.present(c) {
		if unread {
			return tools.Verdict{Refusal: scanIncomplete(noReviewerPresent)}
		}
		contexts, _, channel := c.unattendedScan(nil)
		for _, u := range contexts {
			if u.mode(cfg) != approvalsconfig.Refuse {
				continue
			}
			if refusal := a.unattendedDeny(r, cfg, u, command); refusal != nil {
				return tools.Verdict{Refusal: refusal}
			}
		}
		if channel == nil {
			return tools.Verdict{Policy: true}
		}
		through = channel
	}
	found := findings(r, command)
	// The channel asks of a remote repository write too where icebath started the turn, as a deny there refuses it
	if through != nil && !through.personAsked {
		for _, key := range a.remoteWrites(r, cfg, command) {
			if !slices.ContainsFunc(found, func(f finding) bool { return f.key == key }) {
				found = append(found, finding{key, key})
			}
		}
	}
	scopes := make(map[string]string, len(found))
	for _, f := range found {
		scopes[f.key] = a.scope(cfg, c.Session, f.key)
	}
	keys, description := pending(found, scopes)
	if len(keys) == 0 {
		return tools.Verdict{Note: preapproved(found, scopes), Policy: true}
	}
	// The reviewer never decides a command the scanners could not read to the end: a person must
	d := a.decide(ctx, c, commandSpec, ask{target: command, description: description, keys: keys, lasting: true, unwatched: through,
		smart: mode == approvalsconfig.Smart && !unread && !slices.Contains(keys, detect.ScanIncomplete)})
	switch {
	case d.refusal != nil:
		return tools.Verdict{Refusal: d.refusal}
	case d.user && d.by != "":
		return tools.Verdict{User: true, Note: fmt.Sprintf("Command required approval (%s) and was approved through %s.", description, d.by)}
	case d.user:
		return tools.Verdict{User: true, Note: fmt.Sprintf("Command required approval (%s) and was approved by the user.", description)}
	case d.smart:
		return tools.Verdict{Note: fmt.Sprintf("Command was flagged (%s) and auto-approved by smart approval.", description), Smart: true}
	}
	return tools.Verdict{Policy: true}
}

// Checks a command its caller already confirmed: a confirmation outranks nothing that skipping approvals or Mode Never cannot, so every
// rule no mode lets through still applies, and so does the refusal of a command the scanners could not read to the end, since the caller
// vouched for the command, not for what the guard could not see. cwd is the folder the command starts in, the process's own when empty.
// On an isolated backend only the always-deny patterns apply
func (a *Approvals) Preconfirmed(_ context.Context, c Context, command, cwd string, isolated bool) tools.Verdict {
	cfg := c.Config
	r := a.reader(cfg)
	if isolated {
		if pattern := userDeny(r, cfg, command); pattern != "" {
			log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
			return tools.Verdict{Refusal: userDenyRefusal(pattern)}
		}
		return tools.Verdict{Policy: true}
	}
	if blocked := floor(r, cfg, command, cwd, cfg.GetString(terminalconfig.SudoPassword) != ""); blocked != nil {
		return tools.Verdict{Refusal: blocked}
	}
	if r.ScanIncomplete(command) {
		return tools.Verdict{Refusal: scanIncomplete(noReviewerPreconfirmed)}
	}
	return tools.Verdict{Policy: true}
}

// Namespace of the keys an answer to a gate a plugin's rule raised is kept under
const pluginRules = "plugin_rule:"

// Plugin rule that raised the gate, as its answer is kept under, empty for a gate no plugin raised
func pluginRule(g tools.Gate, key string) string {
	if rule, ok := strings.CutPrefix(key, pluginRules); ok {
		return rule
	}
	return g.Rule
}

// What the model reads when a context nobody watches refuses the gate. A plugin rule reserves its action for a person, so its refusal names
// the rule and points at the user, never at a setting the agent could change itself
func gateBlock(g tools.Gate, u unattended, key, description string) string {
	if rule := pluginRule(g, key); rule != "" {
		subject := cmp.Or(g.Subject, fmt.Sprintf("approval required (%s)", description))
		return cmp.Or(g.Blocked, fmt.Sprintf("BLOCKED: %s but %s. Plugin rule '%s' reserves this action for a human decision, so the block "+
			"stands. Do not retry it by another route; ask the user how to proceed when they are available.", subject, u.clause, rule))
	}
	subject, noun, advice := fmt.Sprintf("approval required (%s)", description), "flagged actions", "Find an alternative approach that avoids this action."
	if g.Subject != "" && u.name != "unattended" {
		subject, noun, advice = g.Subject, cmp.Or(g.Noun, noun), cmp.Or(g.Advice, advice)
	}
	return cmp.Or(g.Blocked, u.block(subject, noun, advice))
}

// Asks the user to allow an action a tool flagged, unless yolo, approvals off or an earlier answer let it through. nil when it may go
// ahead. A strict gate asks every time and takes no answer that lasts. Where nobody watches, any context whose mode denies refuses it,
// whatever the others say
func (a *Approvals) Gate(ctx context.Context, c Context, g tools.Gate) error {
	c.Session = a.home(c)
	cfg := c.Config
	key, description := cmp.Or(g.Key, g.Description), cmp.Or(g.Description, g.Key)
	noHuman := cmp.Or(g.Unanswered, "BLOCKED: approval required ("+description+") but no interactive user or gateway is present to approve it.")
	if g.Code {
		return a.code(ctx, c, g, key, description)
	}
	if g.Strict {
		// Where nobody can answer in a window, only the channel of approvals asks, and only where every context nobody watches has it asked
		var through *unattended
		if c.unanswerable() || !a.present(c) {
			if through = c.channelAlone(); through == nil {
				return refused(cfg, noHuman, "blocked", "action", "")
			}
		}
		if d := a.decide(ctx, c, actionSpec, ask{target: g.Target, description: description, keys: []string{key}, edits: g.Edits,
			unwatched: through}); d.refusal != nil {
			return d.refusal
		}
		return nil
	}
	if a.Skips(c.Session) || Mode(cfg) == approvalsconfig.Off || a.approved(cfg, c.Session, key) {
		return nil
	}
	var through *unattended
	if !a.present(c) {
		contexts, deny, channel := c.unattendedScan(nil)
		switch {
		case deny != nil:
			return &refusal{Outcome: "blocked", Message: gateBlock(g, *deny, key, description)}
		case channel != nil:
			through = channel
		case slices.ContainsFunc(contexts, func(u unattended) bool { return u.name == "single_query" }):
			log.Warn().Msgf("flagged action (pattern: %s): %s. Approved automatically in a single-question run "+
				"(approvals.single_query_mode: approve).", key, description)
			return nil
		case len(contexts) > 0:
			log.Warn().Msgf("flagged action (pattern: %s): %s. Approved by the %s approve mode.", key, description, contexts[0].name)
			return nil
		default:
			log.Warn().Msgf("flagged action (pattern: %s): %s. BLOCKED, because no interactive user or gateway is present.", key, description)
			return &refusal{Outcome: "blocked", Message: noHuman}
		}
	}
	if d := a.decide(ctx, c, actionSpec, ask{target: g.Target, description: description, keys: []string{key}, lasting: true, edits: g.Edits,
		unwatched: through}); d.refusal != nil {
		return d.refusal
	}
	return nil
}

// Wording of a code gate, the name of the tool running the code in place of {tool}
var codeSpec = spec{noun: "code", user: true,
	refused: "BLOCKED: {tool} script {reason}.{reason_addendum} The user has NOT consented to running this code. Do NOT retry, do NOT rephrase the " +
		"script, and do NOT attempt the same outcome via a different tool.{timeout_addendum}{breaker}",
	transportDenied: "BLOCKED: User denied {tool} through the selected approval transport.{reason_addendum} The user has NOT consented.",
	smartLog:        "Smart approval: auto-approved {tool} for session {session_key}"}

// Asks before code runs that can reach past the command checks: let through under yolo, approvals off, where every context nobody watches
// trusts it, where nobody can be asked and no such context applies, as a command there runs, and on the user's own window for a turn they
// submitted. Refused where any context nobody watches does not trust it. A surface nobody answers is left out of those contexts while the
// session can still be asked on it. Else asked, the smart reviewer first
func (a *Approvals) code(ctx context.Context, c Context, g tools.Gate, key, description string) error {
	cfg := c.Config
	if a.Skips(c.Session) || Mode(cfg) == approvalsconfig.Off {
		return nil
	}
	asked := a.present(c)
	contexts, deny, channel := c.unattendedScan(func(u unattended) bool { return !(u.name == "unattended" && c.unattendedPlatform() && asked) })
	var through *unattended
	switch {
	case deny != nil:
		return refused(cfg, "BLOCKED: "+cmp.Or(g.Subject, description)+". "+deny.tail(), "blocked", codeSpec.noun, "")
	case channel != nil:
		through = channel
	case len(contexts) > 0:
		return nil
	}
	if (through == nil && localSurfaces[c.platform()] && !c.execAsk() && c.viewing()) || a.approved(cfg, c.Session, key) {
		return nil
	}
	if through == nil && !asked {
		return nil
	}
	s := codeSpec
	for _, text := range []*string{&s.refused, &s.transportDenied, &s.smartLog} {
		*text = strings.ReplaceAll(*text, "{tool}", key)
	}
	q := ask{target: g.Target, description: description, reviewed: g.Reviewed, keys: []string{key}, smart: Mode(cfg) == approvalsconfig.Smart,
		lasting: true, unwatched: through}
	if d := a.decide(ctx, c, s, q); d.refusal != nil {
		return d.refusal
	}
	return nil
}

// Asks before a slash command that deletes or resets something, unless confirmations are off: go ahead or not, and what to add to the
// command's reply, such as that it won't ask again
func (a *Approvals) Confirm(ctx context.Context, c Context, command, detail string) (bool, string) {
	if !Confirms(c.Config) || !a.present(c) {
		return true, ""
	}
	p := Prompt{Title: "Run /" + command + "?", Command: "/" + command, Description: detail, Keys: []string{"destructive_slash:" + command},
		Choices: []Choice{{Once, "Yes"}, {Always, "Yes, stop asking"}, {Deny, "No"}}, quiet: true}
	out := a.answered(ctx, c, p)
	switch out.choice {
	case Once:
		return true, ""
	case Always:
		if err := c.Config.Set(approvalsconfig.DestructiveConfirm, false); err != nil {
			log.Warn().Str("session", c.Session).Err(err).Msg("Could not persist destructive_slash_confirm=false")
			return true, "\n\n⚠ That choice could not be saved, so /" + command + " and the other commands that delete or reset things ask again next " +
				"time. Turn off Confirm in Approvals to stop the questions."
		}
		log.Info().Str("session", c.Session).Msg("User opted out of destructive slash confirm")
		return true, "\n\n/" + command + " and the other commands that delete or reset things now run without asking. Confirm, " +
			"in Approvals, turns the questions back on."
	}
	return false, "Cancelled /" + command + ", so nothing changed."
}

// The answer to a prompt: the one the context gives in place of a user, otherwise the user's own, waited for
func (a *Approvals) answered(ctx context.Context, c Context, p Prompt) outcome {
	if c.Answer != nil {
		asked := approval(ctx, c, p, c.surface())
		a.heard(p).Fire(ctx, c.Config, asked)
		out := outcome{choice: Canonical(c.Answer(p.Command, p.Description))}
		a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.Approved{Approval: asked, Choice: choiceOf(out)})
		return out
	}
	return a.await(ctx, c, p)
}

// Binds the session's approvals into the environment of a turn
func (a *Approvals) Bind(env *tools.Env, c Context) {
	env.Gate = func(ctx context.Context, g tools.Gate) error { return a.Gate(ctx, c, g) }
	env.Approve = func(ctx context.Context, action, reason string) error {
		return a.Gate(ctx, c, tools.Gate{Key: reason, Target: action})
	}
	env.Command = func(ctx context.Context, command, cwd string, isolated bool) tools.Verdict {
		return a.Command(ctx, c, command, cwd, isolated)
	}
}

// Everything the rules key a decision on for the command, the same for two commands the rules treat alike
func Identity(cfg *config.Config, command string) string {
	r := newReader(cfg, nil)
	key, _ := json.Marshal([]any{r.Hardline(command), r.Dangerous(command), r.Contents(command), r.ScanIncomplete(command),
		r.RemoteWrites(command), r.SudoStdin(command, cfg.GetString(terminalconfig.SudoPassword) != ""), deletesRuntime(cfg, command, ""),
		userDeny(r, cfg, command), allowlistEntry(cfg, command)})
	return string(key)
}

// Dry run of the rules for a command
type Evaluation struct {
	Command string
	// Backend it would run on
	Backend string
	// allow, ask-approval, hardline-deny or user-deny
	Verdict string
	// Exit code the check gives: 0 allow, 2 ask, 3 deny
	Code   int
	Rule   string
	Detail string
	// Spellings of the command the rules read
	Variants []string
}

// Verdicts of a dry run and their exit codes
const (
	Allowed  = "allow"
	Asks     = "ask-approval"
	Hardline = "hardline-deny"
	UserDeny = "user-deny"
)

var exits = map[string]int{Allowed: 0, Asks: 2, Hardline: 3, UserDeny: 3}

// What the rules would do with the command on the backend named, in the order they run, without running, asking or remembering anything
func (a *Approvals) Evaluate(cfg *config.Config, session, command, backend string, isolated bool) Evaluation {
	r := a.reader(cfg)
	result := func(verdict, rule, detail string) Evaluation {
		return Evaluation{Command: command, Backend: backend, Verdict: verdict, Code: exits[verdict], Rule: rule, Detail: detail, Variants: r.Variants(command)}
	}
	if isolated {
		if pattern := userDeny(r, cfg, command); pattern != "" {
			return result(UserDeny, pattern, "It matches a command in Blocked, which stays blocked even in an isolated sandbox, when approvals "+
				"are skipped, or when Mode is Never.")
		}
		return result(Allowed, "", fmt.Sprintf("It runs in the isolated %q sandbox, so only the commands in Blocked are checked.", backend))
	}
	if description := r.Hardline(command); description != "" {
		return result(Hardline, description, "It is on the list of commands that are always blocked, even when approvals are skipped or Mode is Never.")
	}
	if target := deletesRuntime(cfg, command, ""); target != "" {
		_, rule, detail := runtimeVerdict(target)
		return result(Hardline, rule, detail)
	}
	if description := r.SudoStdin(command, cfg.GetString(terminalconfig.SudoPassword) != ""); description != "" {
		return result(Hardline, description, "It pipes a password into sudo, which is always blocked.")
	}
	if pattern := userDeny(r, cfg, command); pattern != "" {
		return result(UserDeny, pattern, "It matches a command in Blocked, which stays blocked even when approvals are skipped or Mode is Never.")
	}
	unread := r.ScanIncomplete(command)
	if a.Skips(session) || Mode(cfg) == approvalsconfig.Off {
		if unread {
			return result(Hardline, detect.ScanIncomplete, "It is too long or complex for the approval guard to read to the end, so only a person "+
				"may allow it, and asking is off because approvals are skipped or Mode is Never.")
		}
		return result(Allowed, "", "Asking is off, because approvals are skipped or Mode is Never, so only the always-blocked commands and the "+
			"commands in Blocked would stop it.")
	}
	if !unread {
		if entry := allowlistEntry(cfg, command); entry != "" {
			return result(Allowed, entry, "It matches what you let run without asking.")
		}
	}
	if description := r.Dangerous(command); description != "" {
		return result(Asks, description, fmt.Sprintf("It looks risky, as %s, so the agent would ask you first.", description))
	}
	return result(Allowed, "", "No check matched, so it would run without asking.")
}

// Text every surface shows for a kill aimed at the program hosting the server
const hostKillRefusal = "Blocked: this command kills every process whose image/name matches the interpreter hosting this gateway (and this command). " +
	"Stop only the process you own instead: process(action=\"kill\", session_id=\"proc_...\") for a background job icebath started, or kill/taskkill " +
	"by its explicit PID."

// Refusal of a script run inside the server whose text would stop, restart or uninstall the gateway or kill the program hosting it, which
// would kill the script before it could finish. Empty when it may run or this process is no server
func (a *Approvals) Script(cfg *config.Config, code string) string {
	if !a.serving.Load() || !detect.ContainsLifecycle(code, cfg.Profile()) {
		return ""
	}
	if detect.WithinBudget(code) && detect.ContainsHostKill(code) {
		return hostKillRefusal
	}
	return "Blocked: cannot restart or stop the gateway from inside the gateway process. The gateway would kill this script before it could " +
		"complete (SIGTERM propagates to child processes). Run the lifecycle command from a shell outside the gateway."
}

// Refusal of a command run inside the server that would stop, restart or uninstall the gateway or kill the program hosting it, or that runs
// a script that can't be read to make sure. Empty when it may run or this process is no server. read fetches a script through the
// session's backend when it is not on this machine
func (a *Approvals) Lifecycle(cfg *config.Config, command, cwd string, read func(path string) (string, bool)) string {
	if !a.serving.Load() {
		return ""
	}
	if detect.WithinBudget(command) && detect.ContainsLaunchctlSubmit(command) {
		return "Blocked: launchctl submit/bootstrap is restricted inside a supervised gateway regardless of the job label, to prevent indirect " +
			"gateway restart loops. This guard does not inspect the job's KeepAlive settings or determine whether it is independent of icebath. " +
			"Perform authorized LaunchAgent maintenance from a separate shell outside the gateway, not by switching launchctl verbs to bypass " +
			"this rejection."
	}
	unsafe, why := detect.ScanLifecycle(command, cwd, cfg.Profile(), read)
	switch {
	case unsafe && why != "":
		return fmt.Sprintf("Blocked: the lifecycle guard could not scan this command or referenced script: %s. ", why) +
			"Nothing in the command is known to contain a gateway lifecycle command, but any script it runs must be scannable (a " +
			"regular text file under 1 MiB) before it can run inside the gateway process."
	case unsafe && detect.WithinBudget(command) && detect.ContainsHostKill(command):
		return hostKillRefusal
	case unsafe:
		return "Blocked: command or referenced script cannot restart, stop, or uninstall the gateway from inside the gateway process. The " +
			"gateway would kill this command before it could complete (SIGTERM propagates to child processes). Restart icebath's server from " +
			"a separate shell outside the running gateway."
	}
	return ""
}
