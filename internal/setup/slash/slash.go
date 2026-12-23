// Package slash implements /setup: the first-run plan as text, and every action SetupService takes, for a client that shows no setup
// of its own, such as a chat app.
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is the /setup argument syntax summary.
const usage = "[status|start|next [step]|modes|quick|full|blank [apply]|import|<step>|test <step>|skip [step]|unskip <step>|" +
	"reviewed <step>|finish|again|reset [confirm]]"

// guide is the /setup help text.
const guide = "/setup shows each first-run step and what it found. /setup start begins or resumes setup, /setup modes describes the " +
	"modes, and /setup quick, full, blank, or import chooses one. /setup <step> opens a step and says where it is configured, and " +
	"/setup next names the step after it. /setup test <step> runs a step's check. /setup skip <step> skips a step, /setup unskip <step> " +
	"restores it, /setup reviewed <step> records that you looked at its settings, and /setup skip alone ends setup and skips everything " +
	"left. /setup finish completes setup, and /setup again starts it over.\n" +
	"/setup blank apply turns off optional features. /setup reset backs up the settings file and restores default settings."

type commands struct {
	setup *setup.Setup
}

// Register registers /setup.
func Register(registry *slash.Slash, st *setup.Setup) {
	registry.Register(commands{setup: st})
}

// Commands returns /setup.
func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "setup", UiAction: slash.OpenView("setup"), Usage: usage, Help: "Show first-run setup and take its steps", Run: c.run,
		// A settings reset and a blank-slate apply rewrite the profile's settings, which SetupService keeps to CanLower.
		Who: []slash.Who{{Verbs: []string{"reset confirm", "blank apply"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "rewrites this profile's settings"}}}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	if call.Config == nil {
		return "", errors.New("/setup needs a session.")
	}
	cfg := call.Config
	verb, typed := "", ""
	if len(words) > 0 {
		typed = words[0].Text
		verb, words = strings.ToLower(typed), words[1:]
	}
	given, err := slash.Parse("setup", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	if err := floor(call, verb); err != nil {
		return "", err
	}
	caller := setup.Caller{Here: tools.Local(call.Platform) && server.Here(ctx), Window: server.WindowID(ctx)}
	switch verb {
	case "", "status":
		return c.status(ctx, cfg, caller, "")
	case "start":
		_, _, resumed, err := c.setup.Start(ctx, cfg, caller, false, false, "")
		if err != nil {
			return "", err
		}
		lead := "Setup started."
		if resumed {
			lead = "Setup continues where it left off."
		}
		return c.status(ctx, cfg, caller, lead)
	case "next":
		return c.next(ctx, cfg, caller, given)
	case "modes":
		if len(given.Words) > 0 {
			return "", given.Wrong("/setup modes takes nothing after it.")
		}
		return modes(), nil
	case firstrun.Quick, firstrun.Full, firstrun.Import:
		return c.way(ctx, cfg, caller, verb)
	case firstrun.Blank:
		return c.blank(ctx, cfg, caller, given)
	case "test", "try":
		id, err := given.One("Name the step to test.")
		if err != nil {
			return "", err
		}
		proof, err := c.setup.Prove(ctx, cfg, caller, id)
		outcome := "The check failed. " + proof.Said
		if proof.Worked {
			outcome = "The check passed. " + proof.Said
		}
		switch {
		case err != nil && (proof.Worked || proof.Said != ""):
			// The check ran and only saving its result failed, so both are reported.
			return "", fmt.Errorf("%s %w", strs.Full(strings.TrimSpace(outcome)), err)
		case err != nil:
			return "", err
		}
		return outcome, nil
	case "skip":
		if len(given.Words) == 0 {
			skipped, _, _, err := c.setup.Skip(ctx, cfg, caller)
			if err != nil {
				return "", err
			}
			if !skipped {
				return "Setup is not in progress, so there is nothing to skip.", nil
			}
			return "Setup is finished, and the remaining steps were skipped. /setup again starts it over.", nil
		}
		return c.mark(ctx, cfg, caller, given, setup.MarkSkip, "Skipped.")
	case "unskip", "restore":
		return c.mark(ctx, cfg, caller, given, setup.MarkUnskip, "Restored.")
	case "reviewed":
		return c.mark(ctx, cfg, caller, given, setup.MarkGone, "Marked as reviewed.")
	case "finish", "done":
		if _, _, err := c.setup.Mark(ctx, cfg, caller, setup.MarkFinish, ""); err != nil {
			return "", err
		}
		return "Setup is complete. /setup shows it again at any time.", nil
	case "again", "restart":
		if _, _, err := c.setup.Mark(ctx, cfg, caller, setup.MarkAgain, ""); err != nil {
			return "", err
		}
		return c.status(ctx, cfg, caller, "Setup starts over. Checks that passed stay verified.")
	case "reset":
		return c.reset(ctx, cfg, caller, given)
	}
	if len(given.Words) > 0 {
		return "", slash.Wrong("setup", usage, fmt.Sprintf("/setup has no verb called %s. ", strs.Typed(typed))+guide)
	}
	return c.open(ctx, cfg, caller, typed)
}

// floor refuses every /setup change to a sender whose chat app limits their commands. Who may rewrite the profile's settings with a
// reset or a blank-slate apply is the command's rule (Who): an icebath client holding what SetupService asks for the same change.
func floor(call *slash.Call, verb string) error {
	switch verb {
	case "", "status", "modes", "next":
		return nil
	}
	if call.Commands != nil {
		return fmt.Errorf("Only command admins can run /setup %s here.", verb)
	}
	return nil
}

// open records that the person opened step and says where it is configured.
func (c commands) open(ctx context.Context, cfg *config.Config, caller setup.Caller, id string) (string, error) {
	if _, _, err := c.setup.Mark(ctx, cfg, caller, setup.MarkView, id); err != nil {
		return "", err
	}
	steps, progress := c.setup.Standing(ctx, cfg, caller)
	plan := firstrun.Make(steps, progress)
	row, ok := plan.Row(id)
	if !ok {
		return "", fmt.Errorf("Setup step %s does not apply here, so there is nothing to open.", strs.Typed(id))
	}
	lines := []string{row.Step.Title + " (`" + row.Step.ID + "`): " + standing(row) + "."}
	if about := row.Step.About; about != "" {
		lines = append(lines, about)
	}
	if said := row.Step.Found.Said; said != "" {
		lines = append(lines, said)
	}
	if offers := row.Step.Found.Offers; len(offers) > 0 {
		lines = append(lines, "Found on this computer: "+strs.And(offers)+".")
	}
	if row.Step.HostOnly() {
		lines = append(lines, "This step applies to the computer that runs the icebath server.")
	}
	lines = append(lines, where(row.Step)+".")
	if row.Step.Proves {
		lines = append(lines, "/setup test "+row.Step.ID+" checks that it works.")
	}
	if plan.Finished {
		lines = append(lines, "Setup is complete.")
	}
	return strings.Join(lines, "\n"), nil
}

// next names the step after the one given, or after the start of the run, and says where it is configured.
func (c commands) next(ctx context.Context, cfg *config.Config, caller setup.Caller, given slash.Given) (string, error) {
	after := ""
	switch len(given.Words) {
	case 0:
	case 1:
		step, err := c.setup.Named(cfg, caller, given.Words[0])
		if err != nil {
			return "", err
		}
		after = step.ID
	default:
		return "", given.Wrong("/setup next takes one step or nothing.")
	}
	steps, progress := c.setup.Standing(ctx, cfg, caller)
	plan := firstrun.Make(steps, progress)
	id := plan.Next(after)
	row, ok := plan.Row(id)
	if !ok {
		return "All steps are complete. /setup finish completes setup.", nil
	}
	return "Next: " + row.Step.Title + " (`" + row.Step.ID + "`). " + where(row.Step) + ".", nil
}

// modes describes every mode of the run.
func modes() string {
	lines := []string{"Setup modes:"}
	for _, way := range setup.Ways() {
		lines = append(lines, "- "+way.ID+": "+way.About+".")
	}
	return strings.Join(append(lines, "", "/setup <mode> chooses one."), "\n")
}

// way chooses a setup mode and shows the plan it leads to, starting with the step the mode begins with.
func (c commands) way(ctx context.Context, cfg *config.Config, caller setup.Caller, way string) (string, error) {
	steps, progress, _, err := c.setup.Start(ctx, cfg, caller, false, false, way)
	if err != nil {
		return "", err
	}
	lead := "Setup mode is " + way + "."
	plan := firstrun.Make(steps, progress)
	if row, ok := plan.Row(setup.WayStep(plan, way)); ok {
		lead += " It starts with " + row.Step.Title + ": " + where(row.Step) + "."
	}
	return c.status(ctx, cfg, caller, lead)
}

// mark records a step action named by the first word.
func (c commands) mark(ctx context.Context, cfg *config.Config, caller setup.Caller, given slash.Given, mark, done string) (string, error) {
	id, err := given.One("Name the step.")
	if err != nil {
		return "", err
	}
	if _, _, err := c.setup.Mark(ctx, cfg, caller, mark, id); err != nil {
		return "", err
	}
	return c.status(ctx, cfg, caller, done)
}

// blank chooses the blank mode and previews the optional features it turns off, or turns them off with apply.
func (c commands) blank(ctx context.Context, cfg *config.Config, caller setup.Caller, given slash.Given) (string, error) {
	if len(given.Words) > 0 {
		if word, err := given.One("Say apply."); err != nil || !strings.EqualFold(word, "apply") {
			return "", given.Wrong("Say apply.")
		}
		said, _, err := c.setup.Blankout(ctx, cfg, caller)
		if err != nil {
			return said, err
		}
		return said, nil
	}
	if _, _, _, err := c.setup.Start(ctx, cfg, caller, false, false, firstrun.Blank); err != nil {
		return "", err
	}
	blanks := c.setup.Blanks(cfg)
	if len(blanks) == 0 {
		return "Setup mode is blank. No optional features can be turned off here.", nil
	}
	lines := []string{"Setup mode is blank. These optional features can be turned off:"}
	for _, blank := range blanks {
		state := "will be turned " + blank.Said
		if blank.Held(cfg) {
			state = "already " + blank.Said
		}
		lines = append(lines, "- "+blank.Title+": "+state)
	}
	return strings.Join(append(lines, "", "/setup blank apply turns them off. Each one can be turned on again in its settings."), "\n"), nil
}

// reset previews a settings reset, or performs it once confirmed.
func (c commands) reset(ctx context.Context, cfg *config.Config, caller setup.Caller, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		_, own := cfg.Files()
		if own == "" {
			return "", errors.New("Remote Config manages settings for this profile, so they cannot be reset here.")
		}
		if !caller.Here {
			return "This backs up this profile's settings file on the server, restores default settings, and starts setup over.\n\n" +
				"/setup reset confirm resets the settings.", nil
		}
		return "This copies " + own + " next to itself, restores default settings for this profile, and starts setup over.\n\n" +
			"/setup reset confirm resets the settings.", nil
	}
	if word, err := given.One("Say confirm."); err != nil || !strings.EqualFold(word, "confirm") {
		return "", given.Wrong("Say confirm.")
	}
	said, _, err := c.setup.Reset(ctx, cfg, caller)
	return said, err
}

// status describes setup progress and each step shown in the current mode, after an optional lead sentence.
func (c commands) status(ctx context.Context, cfg *config.Config, caller setup.Caller, lead string) (string, error) {
	steps, progress := c.setup.Standing(ctx, cfg, caller)
	plan := firstrun.Make(steps, progress)
	var lines []string
	if lead != "" {
		lines = append(lines, lead)
	}
	switch {
	case plan.Finished:
		lines = append(lines, "Setup finished on "+progress.Finished.Local().Format("2 Jan 2006")+". Mode: "+plan.Way+".")
	case !progress.Started.IsZero():
		lines = append(lines, "Setup is in progress. Mode: "+plan.Way+".")
	default:
		lines = append(lines, "Setup has not started. Mode: "+plan.Way+".")
	}
	lines = append(lines, "")
	for _, row := range plan.Shown() {
		line := "- " + mark(row, plan.Current) + " " + row.Step.Title + " (`" + row.Step.ID + "`): " + standing(row)
		if said := row.Step.Found.Said; said != "" {
			line += ". " + strings.TrimSuffix(said, ".")
		}
		lines = append(lines, line+".")
	}
	for _, step := range plan.Needs {
		lines = append(lines, "", step.Title+" is not configured, so the agent cannot reply. "+where(step)+".")
	}
	if current, ok := plan.Row(plan.Current); ok && !plan.Finished {
		lines = append(lines, "", "Next: "+current.Step.Title+". "+where(current.Step)+".")
	}
	return strings.Join(lines, "\n"), nil
}

// mark returns the marker before a step line: next, done, skipped, or waiting.
func mark(row firstrun.Row, current string) string {
	switch {
	case row.Step.ID == current:
		return "→"
	case row.State == firstrun.Done || row.State == firstrun.Gone:
		return "✓"
	case row.State == firstrun.Skipped:
		return "–"
	}
	return "·"
}

// standing names a step row's state.
func standing(row firstrun.Row) string {
	said := map[firstrun.State]string{firstrun.Done: "set up", firstrun.Gone: "reviewed", firstrun.Skipped: "skipped",
		firstrun.Due: "to do", firstrun.Hidden: "not in this mode"}[row.State]
	switch {
	case row.State == firstrun.Due && row.Step.Needed:
		said = "needed"
	case row.State == firstrun.Due && row.Step.Found.Lacks:
		said = "incomplete"
	}
	switch {
	case row.Proved:
		said += ", verified"
	case row.Step.Proves && (row.State == firstrun.Done || row.State == firstrun.Gone):
		said += ", untested (/setup test " + row.Step.ID + ")"
	}
	return said
}

// where tells the user how to configure step.
func where(step firstrun.Step) string {
	switch {
	case step.Slash != "":
		return "Configure it with " + step.Slash
	case step.Area != "":
		return "Configure it with /settings " + step.Area
	case step.Setting != "":
		return "Configure it with /settings " + step.Setting
	}
	return "It has no setting of its own: /setup reviewed " + step.ID + " records that you took it, and /setup test " + step.ID +
		" checks it when it has a check"
}
