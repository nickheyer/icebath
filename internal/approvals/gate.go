package approvals

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	installer "github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// reader creates a command detector configured for cfg, for commands that start in a fresh shell.
func (a *Approvals) reader(cfg *config.Config) *detect.Reader {
	return a.readerIn(cfg, nil)
}

// readerIn creates a command detector configured for cfg and optional carried shell state (nil when starting fresh).
func (a *Approvals) readerIn(cfg *config.Config, carried *shell.Carried) *detect.Reader {
	return newReader(cfg, carried)
}

// newReader builds a command detector for cfg and optional carried shell state (nil when starting fresh).
func newReader(cfg *config.Config, carried *shell.Carried) *detect.Reader {
	homes := []string{cfg.Dir(), cfg.ProfileDir(cfg.Profile())}
	for _, dir := range homes[:2] {
		homes = append(homes, fsx.Resolved(dir))
	}
	return detect.New(detect.Options{Profile: cfg.Profile(), Homes: homes, Secrets: cfg.Secrets(), Carried: carried})
}

// display redacts secrets and reveals hidden characters in text before showing it in an approval prompt.
func display(cfg *config.Config, text string) string {
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	return tools.Visible(redact.Text(profile, text, redact.Mode{Force: true}))
}

// approval constructs a hooks.Approval payload for p.
func approval(ctx context.Context, c Context, p Prompt, surface string) hooks.Approval {
	return hooks.Approval{Command: p.Command, Description: p.Description, Key: strs.First(p.Keys), Keys: strs.List(slices.Clone(p.Keys)), SessionKey: c.Session,
		Surface: surface, Session: cmp.Or(hooks.TurnOf(ctx).Session, c.Session), Turn: hooks.TurnOf(ctx).ID, Call: hooks.CallOf(ctx),
		DataUse: hooks.TurnOf(ctx).DataUse}
}

// humanInput constructs a hooks.HumanInput payload for p.
func humanInput(ctx context.Context, c Context, p Prompt) hooks.HumanInput {
	return hooks.HumanInput{Kind: "approval", ID: strs.Random(16), Session: cmp.Or(hooks.TurnOf(ctx).Session, c.Session), SessionKey: c.Session,
		Platform: cmp.Or(c.platform(), surface.Unstated), Prompt: display(c.Config, p.Command), Turn: hooks.TurnOf(ctx).ID, Call: hooks.CallOf(ctx),
		DataUse: hooks.TurnOf(ctx).DataUse}
}

// choiceOf returns the hook outcome string corresponding to out.
func choiceOf(out outcome) string {
	switch {
	case out.undelivered:
		return SettledUndelivered
	case out.cancelled != "":
		return "cancelled"
	case out.choice != "":
		return out.choice
	}
	return "timeout"
}

// spec defines refusal templates and logging behavior for a gate category.
type spec struct {
	noun string
	// refused templates the refusal message using reason, reason_addendum, timeout_addendum, and breaker.
	refused string
	// transportDenied templates the refusal when denied via an external transport, or empty if unused.
	transportDenied string
	// smartLog templates the debug log entry when auto-approved by smart mode.
	smartLog string
	// user indicates whether a user approval resets the session's consecutive denial counter.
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

// fill substitutes {key} placeholders in template using fields.
func fill(template string, fields map[string]string) string {
	for k, v := range fields {
		template = strings.ReplaceAll(template, "{"+k+"}", v)
	}
	return template
}

// summary returns a plain user-facing sentence explaining why an approval request did not run.
func summary(cfg *config.Config, outcome, noun string) string {
	switch outcome {
	case "denied":
		return fmt.Sprintf("You denied this %s, so it did not run.", noun)
	case "timeout":
		waited, suggested := TimeoutNotice(cfg)
		text := fmt.Sprintf("Timed out after %s with no response, so the %s did not run.", waited, noun)
		if suggested > max(timeout(cfg), 0) {
			text += fmt.Sprintf(" Set Timeout in Approvals to %s to wait longer.", window(suggested))
		}
		return text
	case "notify_failed":
		return fmt.Sprintf("Could not deliver the approval prompt, so the %s did not run.", noun)
	case "cancelled":
		return fmt.Sprintf("The approval prompt was withdrawn or could not be delivered, so the %s did not run.", noun)
	case "blocked":
		return fmt.Sprintf("This %s is not permitted in non-interactive runs, so it did not run.", noun)
	}
	return fmt.Sprintf("This %s did not run.", noun)
}

type refusal = tools.Refusal

func refused(cfg *config.Config, message, outcome, noun, reason string) *refusal {
	return &refusal{Message: message, Outcome: outcome, Summary: summary(cfg, outcome, noun), Reason: reason}
}

// unanswerableMessage returns the refusal message when no connected client handles approval prompts.
func unanswerableMessage(noun string) string {
	return "BLOCKED: no connected client handles approval prompts. This " + noun +
		" requires user approval and did not run. Do NOT retry or rephrase it. Connect a client that supports approvals or configure an approval channel."
}

const forkDenied = "BLOCKED: this needs the user's approval (%s), but a background task cannot ask the user. Do NOT retry. Find an approach " +
	"that does not need approval."

const unrecognizedAnswer = "BLOCKED: the approval response was not a recognized decision (expected one of once/session/always to approve, or " +
	"deny to refuse). An unrecognized answer is treated as NO consent. Do NOT retry this action, do NOT rephrase it, and do NOT attempt the " +
	"same outcome via a different route. Report the failed approval to the user instead."

const scanIncompleteMessage = "BLOCKED: this command is too long or complex for the approval guard to read to the end, so only a human may " +
	"approve it, and %s. Split it into smaller commands the guard can read, or ask the user to run it themselves. Do not run it from a file to " +
	"get around this check."

// Reasons why a command cannot receive human review.
const (
	noReviewerBypass       = "approvals are skipped or Mode is Never"
	noReviewerPresent      = "no user is present to review it"
	noReviewerPreconfirmed = "icebath pre-confirmed it without user review"
)

func scanIncomplete(why string) *refusal {
	return &refusal{Outcome: "blocked", Message: fmt.Sprintf(scanIncompleteMessage, why)}
}

// ask describes a pending approval evaluation request.
type ask struct {
	target, description string
	// reviewed overrides target for smart-approval evaluation when non-empty.
	reviewed string
	keys     []string
	// smart enables auxiliary model review prior to prompting.
	smart bool
	// lasting permits Session and Always choices.
	lasting bool
	// edits lists proposed file modifications for display.
	edits []tools.Edit
	// unwatched routes prompts to the external approval channel when non-nil.
	unwatched *unattended
}

// givenReason formats the user's denial reason if provided.
func givenReason(reason string) string {
	if reason == "" {
		return ""
	}
	return fmt.Sprintf(" Reason given by the user: \"%s\".", reason)
}

// decided stores the outcome of decide().
type decided struct {
	refusal *refusal
	user    bool
	smart   bool
	by      string
}

// decide evaluates q via smart approval (if enabled) and prompts the user or external transport, enforcing single-use limits on
// smart-denied, manual-only, and ScanIncomplete items.
func (a *Approvals) decide(ctx context.Context, c Context, s spec, q ask) decided {
	cfg, id := c.Config, c.Session
	if c.Fork != "" {
		log.Warn().Str("fork", c.Fork).Str("key", strs.First(q.keys)).Msgf("Refused %s approval in a detached fork (non-interactive)",
			s.noun)
		return decided{refusal: refused(cfg, fmt.Sprintf(forkDenied, q.description), "blocked", s.noun, "")}
	}
	manual := slices.ContainsFunc(q.keys, func(key string) bool { return detect.ManualOnly[key] })
	smartDenied := false
	if q.smart && !manual {
		// Emit approval hooks around the smart reviewer evaluation.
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
				Msg("Rejected approval response: only once, session, and always grant consent")
			return decided{refusal: refused(cfg, unrecognizedAnswer, "unrecognized_answer", s.noun, "")}
		}
		if lasting {
			if err := a.remember(cfg, id, choice, q.keys); err != nil {
				log.Warn().Strs("keys", q.keys).Err(err).Msg("Granted 'always' approval for this session, but failed to persist to allowlist")
			}
		}
		if s.user {
			a.reset(id)
		}
		return decided{user: s.user, by: by}
	}
	p := Prompt{Command: display(cfg, q.target), Description: display(cfg, q.description), Keys: q.keys, Choices: choices(lasting, lasting),
		SmartDenied: smartDenied, Edits: q.edits, identity: q.target}
	// Unattended contexts route exclusively to the configured approval channel and fail closed if unavailable.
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
		home := a.home(c)
		// Prompt concurrently in the session and transport when TransportBeside is enabled and both channels can deliver prompts.
		if chosen, transport, written, _ := a.picked(c, kind); chosen && cfg.GetBool(approvalsconfig.TransportBeside) &&
			(transport == nil || (c.Lease == nil || c.Lease.deliverable()) && a.deliverable(home)) {
			if transport == nil {
				log.Warn().Str("transport", written).Msg("Selected approval transport is unavailable, prompting in session only")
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
		message := strandedMessage(s.noun)
		if out.unanswerable {
			message = unanswerableMessage(s.noun)
		}
		return decided{refusal: refused(cfg, message, "notify_failed", s.noun, "")}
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

// finding pairs a grant key with its human-readable flag description.
type finding struct{ key, description string }

// findings returns deduplicated safety findings for command: primary match, additional content matches (so approving one pattern does not
// mask another), and ScanIncomplete if the parser stopped early.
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

// pending collects keys and joined descriptions for findings not covered by scopes.
func pending(found []finding, scopes map[string]string) ([]string, string) {
	var keys, texts []string
	for _, f := range found {
		if scopes[f.key] == "" {
			keys, texts = append(keys, f.key), append(texts, f.description)
		}
	}
	return keys, strings.Join(texts, "; ")
}

type covered struct{ description, scope, rule string }

var scopePhrases = map[string]string{
	scopeAllowlist: "the approvals.allowlist entry `{rule}` in config.yaml",
	scopePermanent: "an 'always' approval the user saved earlier",
	// Session grants persist for the session even if a matching allowlist entry is later removed.
	scopeSession: "an approval the user gave earlier in this session",
}

// note formats the auto-approval note shown to the model for preapproved findings.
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

// preapproved builds the note for findings already covered by scopes captured at check time.
func preapproved(found []finding, scopes map[string]string) string {
	entries := make([]covered, 0, len(found))
	for _, f := range found {
		entries = append(entries, covered{description: f.description, scope: scopes[f.key]})
	}
	return note(entries)
}

// allowlistNote builds the note for a command covered by allowlist entry rule.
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

// remoteWrites returns deduplicated non-allowlisted remote repository write targets in command.
func (a *Approvals) remoteWrites(r *detect.Reader, cfg *config.Config, command string) []string {
	var out []string
	for _, key := range r.RemoteWrites(command) {
		if !a.permanent(cfg, key) && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

// unattendedDeny returns a refusal if command triggers non-allowlisted findings or automated remote repository writes in context u.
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
			"remote repository writes", "Do not retry it by another route, and leave the merge or push for the user while reporting that it is waiting for them.")}
	}
	return nil
}

// Command checks command against hardline, deny, allowlist, unattended, and interactive approval rules. On isolated sandboxes only user
// deny rules apply. Commands exceeding scanner limits always require direct human approval. Every rule reads the command as starting in
// c.Carried, the shell state the session's earlier commands left.
func (a *Approvals) Command(ctx context.Context, c Context, command, cwd string, isolated bool) tools.Verdict {
	c.Session = a.home(c)
	cfg := c.Config
	r := a.readerIn(cfg, c.Carried)
	if isolated {
		switch pattern := userDeny(r, cfg, command); pattern {
		case "":
			return tools.Verdict{Policy: true}
		case detect.ScanIncomplete:
			return a.unreadIsolated(ctx, c, command)
		default:
			log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
			return tools.Verdict{Refusal: userDenyRefusal(pattern)}
		}
	}
	if blocked := floor(r, cfg, command, cwd, cfg.GetString(terminalconfig.SudoPassword) != ""); blocked != nil {
		return tools.Verdict{Refusal: blocked}
	}
	mode := a.EffectiveMode(cfg, c.Session)
	unread := r.ScanIncomplete(command)
	if mode == approvalsconfig.Off {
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
	// In non-interactive contexts, enforce denying policies first and route through a channel only when configured.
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
	// Include remote repository writes when routing automated turns through an approval channel.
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
	// Never let smart approval auto-approve commands that hit scanner limits.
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

// Covered reports whether every approval finding a command raises when it starts in the carried shell state is one it raises in a fresh
// shell, so an approval given for its fresh reading covers it. A nil state is covered.
func (a *Approvals) Covered(cfg *config.Config, command string, carried *shell.Carried) bool {
	if carried == nil {
		return true
	}
	fresh := findings(a.reader(cfg), command)
	for _, f := range findings(a.readerIn(cfg, carried), command) {
		if !slices.ContainsFunc(fresh, func(g finding) bool { return g.key == f.key }) {
			return false
		}
	}
	return true
}

// unreadIsolated evaluates an isolated-sandbox command containing code hidden from Blocked rules (such as piped downloads or dynamic code):
// only interactive user approval can allow it once, and it is refused when approvals are skipped or unattended.
func (a *Approvals) unreadIsolated(ctx context.Context, c Context, command string) tools.Verdict {
	cfg := c.Config
	if a.EffectiveMode(cfg, c.Session) == approvalsconfig.Off {
		return tools.Verdict{Refusal: scanIncomplete(noReviewerBypass)}
	}
	if !a.present(c) {
		return tools.Verdict{Refusal: scanIncomplete(noReviewerPresent)}
	}
	d := a.decide(ctx, c, commandSpec, ask{target: command, description: detect.ScanIncomplete, keys: []string{detect.ScanIncomplete}})
	switch {
	case d.refusal != nil:
		return tools.Verdict{Refusal: d.refusal}
	case d.user && d.by != "":
		return tools.Verdict{User: true, Note: fmt.Sprintf("Command required approval (%s) and was approved through %s.", detect.ScanIncomplete, d.by)}
	case d.user:
		return tools.Verdict{User: true, Note: fmt.Sprintf("Command required approval (%s) and was approved by the user.", detect.ScanIncomplete)}
	}
	return tools.Verdict{Refusal: scanIncomplete(noReviewerPresent)}
}

// Preconfirmed verifies floor rules (hardline, runtime self-protection, sudo stdin, user deny, and scan completeness) for caller-confirmed
// commands. On isolated sandboxes only user deny rules apply. Every rule reads the command as starting in c.Carried.
func (a *Approvals) Preconfirmed(_ context.Context, c Context, command, cwd string, isolated bool) tools.Verdict {
	cfg := c.Config
	r := a.readerIn(cfg, c.Carried)
	if isolated {
		switch pattern := userDeny(r, cfg, command); pattern {
		case "":
			return tools.Verdict{Policy: true}
		case detect.ScanIncomplete:
			return tools.Verdict{Refusal: scanIncomplete(noReviewerPreconfirmed)}
		default:
			log.Warn().Str("rule", pattern).Str("command", strs.Head(command, logged)).Msg("User deny rule blocked command")
			return tools.Verdict{Refusal: userDenyRefusal(pattern)}
		}
	}
	if blocked := floor(r, cfg, command, cwd, cfg.GetString(terminalconfig.SudoPassword) != ""); blocked != nil {
		return tools.Verdict{Refusal: blocked}
	}
	if r.ScanIncomplete(command) {
		return tools.Verdict{Refusal: scanIncomplete(noReviewerPreconfirmed)}
	}
	return tools.Verdict{Policy: true}
}

// pluginRules is the key prefix for plugin-defined approval gates.
const pluginRules = "plugin_rule:"

// pluginRule extracts the plugin rule identifier for g, if any.
func pluginRule(g tools.Gate, key string) string {
	if rule, ok := strings.CutPrefix(key, pluginRules); ok {
		return rule
	}
	return g.Rule
}

// gateBlock formats the refusal message when an unattended context blocks g. Plugin rules point to human review rather than config edits.
func gateBlock(g tools.Gate, u unattended, key, description string) string {
	if rule := pluginRule(g, key); rule != "" {
		subject := cmp.Or(g.Subject, fmt.Sprintf("approval required (%s)", description))
		return cmp.Or(g.Blocked, fmt.Sprintf("BLOCKED: %s but %s. Plugin rule '%s' reserves this action for a human decision, so the block "+
			"remains. Do not retry it by another route, and ask the user how to proceed when they are available.", subject, u.clause, rule))
	}
	subject, noun, advice := fmt.Sprintf("approval required (%s)", description), "flagged actions", "Find an alternative approach that avoids this action."
	if g.Subject != "" && u.name != "unattended" {
		subject, noun, advice = g.Subject, cmp.Or(g.Noun, noun), cmp.Or(g.Advice, advice)
	}
	return cmp.Or(g.Blocked, u.block(subject, noun, advice))
}

// Gate enforces approval policies for a non-shell tool action or code execution request, returning nil if permitted.
func (a *Approvals) Gate(ctx context.Context, c Context, g tools.Gate) error {
	c.Session = a.home(c)
	cfg := c.Config
	key, description := cmp.Or(g.Key, g.Description), cmp.Or(g.Description, g.Key)
	noHuman := cmp.Or(g.Unanswered, "BLOCKED: approval required ("+description+") but no interactive user or gateway is present to approve it.")
	if g.Code {
		return a.code(ctx, c, g, key, description)
	}
	if g.Strict {
		// Non-interactive strict gates only proceed if all unattended contexts delegate to the external approval channel.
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
	if a.EffectiveMode(cfg, c.Session) == approvalsconfig.Off || a.approved(cfg, c.Session, key) {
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
			log.Warn().Msgf("flagged action (pattern: %s): %s. Approved automatically in single-query mode "+
				"(approvals.single_query_mode: approve).", key, description)
			return nil
		case len(contexts) > 0:
			log.Warn().Msgf("flagged action (pattern: %s): %s. Approved by %s approve mode.", key, description, contexts[0].name)
			return nil
		default:
			log.Warn().Msgf("flagged action (pattern: %s): %s. BLOCKED: no interactive user or gateway is present.", key, description)
			return &refusal{Outcome: "blocked", Message: noHuman}
		}
	}
	if d := a.decide(ctx, c, actionSpec, ask{target: g.Target, description: description, keys: []string{key}, lasting: true, edits: g.Edits,
		unwatched: through}); d.refusal != nil {
		return d.refusal
	}
	return nil
}

// codeSpec templates refusal and log messages for code-execution gates, substituting {tool}.
var codeSpec = spec{noun: "code", user: true,
	refused: "BLOCKED: {tool} script {reason}.{reason_addendum} The user has NOT consented to running this code. Do NOT retry, do NOT rephrase the " +
		"script, and do NOT attempt the same outcome via a different tool.{timeout_addendum}{breaker}",
	transportDenied: "BLOCKED: User denied {tool} through the selected approval transport.{reason_addendum} The user has NOT consented.",
	smartLog:        "Smart approval: auto-approved {tool} for session {session_key}"}

// code enforces approval policy for code-execution tools, auto-allowing user-submitted local viewer turns unless ICEBATH_EXEC_ASK is set.
func (a *Approvals) code(ctx context.Context, c Context, g tools.Gate, key, description string) error {
	cfg := c.Config
	mode := a.EffectiveMode(cfg, c.Session)
	if mode == approvalsconfig.Off {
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
	if (through == nil && c.direct() && !c.execAsk() && c.viewing()) || a.approved(cfg, c.Session, key) {
		return nil
	}
	if through == nil && !asked {
		return nil
	}
	s := codeSpec
	for _, text := range []*string{&s.refused, &s.transportDenied, &s.smartLog} {
		*text = strings.ReplaceAll(*text, "{tool}", key)
	}
	q := ask{target: g.Target, description: description, reviewed: g.Reviewed, keys: []string{key}, smart: mode == approvalsconfig.Smart,
		lasting: true, unwatched: through}
	if d := a.decide(ctx, c, s, q); d.refusal != nil {
		return d.refusal
	}
	return nil
}

// Confirm prompts before executing a destructive slash command when confirmation is enabled, returning whether to proceed and a note.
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
			return true, "\n\n⚠ That preference could not be saved, so /" + command + " and other destructive commands will still ask next time. " +
				"Turn off Confirm in Approvals to disable prompts."
		}
		log.Info().Str("session", c.Session).Msg("User opted out of destructive slash confirm")
		return true, "\n\n/" + command + " and other destructive commands now run without asking. Confirm in Approvals re-enables prompts."
	}
	if out.undelivered && out.unanswerable {
		return false, "Cancelled /" + command + ". No connected client handles approval prompts, so no changes were made."
	}
	return false, "Cancelled /" + command + ". No changes were made."
}

// answered resolves p via c.Answer if provided, otherwise waits interactively via await.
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

// Governing returns the effective approval mode for the session governing c, following c.Lease when present.
func (a *Approvals) Governing(c Context) string {
	return a.EffectiveMode(c.Config, a.home(c))
}

// Bind wires approval callbacks into env for a turn.
func (a *Approvals) Bind(env *tools.Env, c Context) {
	env.Gate = func(ctx context.Context, g tools.Gate) error { return a.Gate(ctx, c, g) }
	env.Approve = func(ctx context.Context, action, reason string) error {
		return a.Gate(ctx, c, tools.Gate{Key: reason, Target: action})
	}
	env.Command = func(ctx context.Context, command, cwd string, isolated bool, carried string) tools.Verdict {
		c := c
		c.Carried = shell.ReadCarried(carried)
		return a.Command(ctx, c, command, cwd, isolated)
	}
	env.Mode = func() string { return a.Governing(c) }
	env.Lifecycle = func(command, cwd string) string {
		return a.LifecycleIn(c.Config, command, cwd, true, HostScript(cwd), nil)
	}
}

// Recipe gates an unreviewed project-supplied command (such as a verify recipe step) running in a fresh shell in cwd.
// Lifecycle checks run first (reading referenced scripts via read) to block server stop, restart, or uninstall actions, then Command
// applies normal session approval grants, interactive user prompts, and fail-closed refusals. local is true when running in this host's PID namespace.
func (a *Approvals) Recipe(ctx context.Context, c Context, command, cwd string, local bool, read func(path string) (string, bool)) tools.Verdict {
	if refusal := a.LifecycleIn(c.Config, command, cwd, local, read, nil); refusal != "" {
		return tools.Verdict{Refusal: &tools.Refusal{Message: refusal, Outcome: "blocked",
			Summary: "It would stop, restart or go around the icebath server running it, or runs a script icebath could not read."}}
	}
	return a.Command(ctx, c, command, cwd, false)
}

// Identity returns a canonical JSON key covering every rule input for command so equivalent commands share the same identity.
func Identity(cfg *config.Config, command string) string {
	r := newReader(cfg, nil)
	key, _ := json.Marshal([]any{r.Hardline(command), r.Dangerous(command), r.Contents(command), r.ScanIncomplete(command),
		r.RemoteWrites(command), r.SudoStdin(command, cfg.GetString(terminalconfig.SudoPassword) != ""), deletesRuntime(cfg, command, ""),
		userDeny(r, cfg, command), allowlistEntry(cfg, command)})
	return string(key)
}

// Evaluation describes the dry-run approval verdict for a command.
type Evaluation struct {
	// Command as it was given
	Command string
	// Name of the command backend the command was evaluated for
	Backend string
	// Verdict is allow, ask-approval, hardline-deny, or user-deny.
	Verdict string
	// Rule that decided the verdict, empty when none matched
	Rule string
	// Sentence explaining the verdict
	Detail string
	// Normalized spellings of the command the rules read
	Variants []string
}

// Dry-run verdict strings.
const (
	Allowed  = "allow"
	Asks     = "ask-approval"
	Hardline = "hardline-deny"
	UserDeny = "user-deny"
)

// Evaluate performs a dry-run evaluation of command for session and backend without executing or modifying state, as the command
// tool would read it starting in a fresh shell. The approvals test RPC and the /approvals test verb are its callers.
func (a *Approvals) Evaluate(cfg *config.Config, session, command, backend string, isolated bool) Evaluation {
	r := a.reader(cfg)
	result := func(verdict, rule, detail string) Evaluation {
		return Evaluation{Command: command, Backend: backend, Verdict: verdict, Rule: rule, Detail: detail, Variants: r.Variants(command)}
	}
	// The self-protection guard refuses before any approval rule is read, on every backend that can reach this server.
	if rule, refusal := a.guarded(command, "", !isolated, nil, nil); refusal != "" {
		return result(Hardline, rule, refusal)
	}
	if isolated {
		switch pattern := userDeny(r, cfg, command); {
		case pattern == detect.ScanIncomplete && a.EffectiveMode(cfg, session) == approvalsconfig.Off:
			return result(Hardline, detect.ScanIncomplete, "Runs a program that Blocked rules cannot inspect, so only interactive user "+
				"approval can allow it, and prompts are disabled because approvals are skipped or Mode is Never.")
		case pattern == detect.ScanIncomplete:
			return result(Asks, detect.ScanIncomplete, "Runs a program that Blocked rules cannot inspect, so the agent asks the user before "+
				"running it.")
		case pattern != "":
			return result(UserDeny, pattern, "Matches a rule in Blocked, which still applies in an isolated sandbox, when approvals "+
				"are skipped, or when Mode is Never.")
		}
		return result(Allowed, "", fmt.Sprintf("Runs in the isolated %q sandbox, so only rules in Blocked are checked.", backend))
	}
	if description := r.Hardline(command); description != "" {
		return result(Hardline, description, "Matches the built-in blocklist, which always blocks execution even when approvals are skipped or Mode is Never.")
	}
	if target := deletesRuntime(cfg, command, ""); target != "" {
		_, rule, detail := runtimeVerdict(target)
		return result(Hardline, rule, detail)
	}
	if description := r.SudoStdin(command, cfg.GetString(terminalconfig.SudoPassword) != ""); description != "" {
		return result(Hardline, description, "Pipes a password into sudo, which is always blocked.")
	}
	if pattern := userDeny(r, cfg, command); pattern != "" && pattern != detect.ScanIncomplete {
		return result(UserDeny, pattern, "Matches a rule in Blocked, which still applies even when approvals are skipped or Mode is Never.")
	}
	unread := r.ScanIncomplete(command)
	if a.EffectiveMode(cfg, session) == approvalsconfig.Off {
		if unread {
			return result(Hardline, detect.ScanIncomplete, "Command is too long or complex for the approval guard to scan completely, so only "+
				"interactive human approval can allow it, and prompts are disabled because approvals are skipped or Mode is Never.")
		}
		return result(Allowed, "", "Approval prompts are disabled (skipped or Mode is Never), so only built-in and Blocked rules apply.")
	}
	if !unread {
		if entry := allowlistEntry(cfg, command); entry != "" {
			return result(Allowed, entry, "Matches an entry in Allowed.")
		}
	}
	if description := r.Dangerous(command); description != "" {
		return result(Asks, description, fmt.Sprintf("Flagged as %s, so the agent prompts before running it.", description))
	}
	return result(Allowed, "", "No approval rule matched, runs without prompting.")
}

// Routes hands over the procedures the server holds to the user's own standing, by capability: answering its asks, lowering a protection
// and changing a skill lock. The self-protection guard refuses an agent command or code that calls one of them.
func (a *Approvals) Routes(guarding func(capabilities ...string) []string) {
	a.guarding.Store(&guarding)
}

// guard returns what the self-protection guard reads commands against: the control routes of the core services, the routes the server
// holds to the user's own standing, and the folder of the profile launchers.
func (a *Approvals) guard() detect.Guard {
	var held []string
	if guarding := a.guarding.Load(); guarding != nil {
		held = (*guarding)(server.CanApprove, server.CanLower, server.CanLock)
	}
	return detect.Guard{Routes: detect.ControlRoutes(held...), Launchers: installer.Bin(false)}
}

// Longest command span quoted in a refusal.
const scriptMatchChars = 120

// protection returns the rule and the refusal of the self-protection guard for what what (a command, a script, a scheduled job) would
// do to the server running it. matched is the service command span the guard keyed on, or "".
func protection(hit detect.Target, what, matched string) (rule, refusal string) {
	quoted := ""
	if matched != "" {
		quoted = " Matched `" + strs.Head(matched, scriptMatchChars) + "`."
	}
	switch hit {
	case detect.TargetService:
		return "stops, restarts or edits an icebath service", "Blocked: " + what + " stops, restarts, disables, removes or edits the " +
			"service of an icebath server, which would end the server running this session and everything it runs." + quoted + " Ask the " +
			"user to manage the service from their icebath client."
	case detect.TargetKill:
		return "kills the icebath server", "Blocked: " + what + " kills the icebath server running this session, by its process name or " +
			"its process ID. Stop only a process you started: process(action=\"kill\", session_id=\"proc_...\") for a background job " +
			"icebath started, or kill or taskkill with that process's own ID."
	case detect.TargetStart:
		return "starts another icebath server", "Blocked: " + what + " starts an icebath server (the icebath program, a profile " +
			"launcher, an icebath service or container, or a service, scheduled job or task whose command runs the icebath program). A " +
			"second server on these settings would compete with this one for them, " +
			"and a server on other settings would run agents outside these approvals." + quoted + " Ask the user to start it themselves."
	case detect.TargetRoute:
		return "calls a protected route of the icebath server", "Blocked: " + what + " calls a route of the icebath server that " +
			"loosens approvals, changes settings or credentials, answers the server's own requests, or stops, updates, moves or removes " +
			"the server. Agent commands never call these routes: use your tools, or ask the user to do it from their icebath client."
	case detect.TargetJob:
		return "submits a launchd job", "Blocked: " + what + " runs launchctl submit or launchctl bootstrap, which are refused " +
			"whatever the job while an icebath server runs this session, because a job outside the server can stop or restart it. Ask " +
			"the user to manage launchd jobs themselves."
	}
	return "", ""
}

// Script returns a refusal message if code would stop, restart, remove or edit the server running it or its service, kill its
// process, start another icebath server, or call a protected route of the server.
func (a *Approvals) Script(cfg *config.Config, code string) string {
	// A cell that only mentions a command (a printed runbook, a file it writes) cannot start or signal a process.
	if !a.serving.Load() || detect.InertPython(code) {
		return ""
	}
	hit := a.guard().Aimed(code)
	if hit == "" {
		return ""
	}
	_, refusal := protection(hit, "this code", detect.FirstLifecycle(code))
	return refusal + " If the code only prints or writes that text as documentation, write it as straight-line top-level code (no def, " +
		"lambda, class, loop, if, try or comprehension) that imports only pure stdlib modules (json, pathlib, re, textwrap and their kind) " +
		"and calls no process, shell or dynamic-code API (os, subprocess, exec, terminal, helpers from earlier cells), and it is then " +
		"treated as inert data."
}

// CronJob returns a refusal when a scheduled job's prompt or script would stop, restart, remove or edit the server or its service,
// kill its process, start another icebath server or call a protected route of the server, or when its script cannot be scanned, and ""
// when the job may be saved. script is the resolved path of the job's script ("" when it has none). Jobs always run inside the server,
// so the check applies whether or not this process is serving chats.
func (a *Approvals) CronJob(cfg *config.Config, prompt, script string) string {
	if script != "" && detect.Cloud(script) {
		return "Blocked: the job's script lives on a cloud-synced path (iCloud Drive or ~/Library/CloudStorage). Opening an evicted " +
			"FileProvider placeholder can hang the guard's scan indefinitely, so it is refused without being read. Move the script to a " +
			"local path and save the job again."
	}
	hit, why := a.guard().ScanJob(prompt, script)
	switch {
	case why != "":
		return fmt.Sprintf("Blocked: the self-protection guard could not read this scheduled job or a script it runs: %s. ", why) +
			"Nothing in the job is known to touch the icebath server, but a script the job runs must be a regular text file under 1 MiB, " +
			"so the guard can read it before it runs."
	case hit != "":
		_, refusal := protection(hit, "this scheduled job", detect.FirstLifecycle(prompt))
		return refusal
	}
	return ""
}

// Lifecycle is LifecycleIn for a command that runs on this computer, in this process's process table, in a fresh shell.
func (a *Approvals) Lifecycle(cfg *config.Config, command, cwd string, read func(path string) (string, bool)) string {
	return a.LifecycleIn(cfg, command, cwd, true, read, nil)
}

// LifecycleIn returns a refusal message if command or any script it runs would stop, restart, remove or edit the server running it or
// its service, kill its process, start another icebath server or call a protected route of the server, or cannot be scanned safely.
// local is true when running in this process's PID namespace (blocking literal kills targeting the server's PID), while sandboxes and
// remote hosts have independent PID tables. carried supplies prior session shell state, or nil when starting fresh.
func (a *Approvals) LifecycleIn(cfg *config.Config, command, cwd string, local bool, read func(path string) (string, bool),
	carried *shell.Carried) string {
	if !a.serving.Load() {
		return ""
	}
	_, refusal := a.guarded(command, cwd, local, read, carried)
	return refusal
}

// guarded returns the self-protection rule command breaks and the refusal that says so, or two empty strings. It runs whether or not
// this process serves sessions, so a dry run reads the guard the way the server applies it.
func (a *Approvals) guarded(command, cwd string, local bool, read func(path string) (string, bool), carried *shell.Carried) (rule,
	refusal string) {
	pid := 0
	if local {
		pid = os.Getpid()
	}
	if detect.WithinBudget(command) && detect.ContainsLaunchctlSubmit(command) {
		return protection(detect.TargetJob, "this command", "")
	}
	hit, why := a.guard().Scan(command, cwd, pid, read, carried)
	switch {
	case why != "":
		return detect.ScanIncomplete, fmt.Sprintf("Blocked: the self-protection guard could not read this "+
			"command or a script it runs: %s. A script the command runs must be a regular text file under 1 MiB, so the guard can read it "+
			"before it runs.", why)
	case hit != "":
		return protection(hit, "this command", detect.FirstLifecycle(command))
	}
	return "", ""
}
