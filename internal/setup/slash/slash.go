// Package slash implements /setup for clients without a setup screen, such as chat apps: the first-run plan as text, and every action
// the setup screen takes.
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage is the /setup argument syntax summary.
const usage = "[status|start|quick|full|blank [apply]|import|test <step>|skip [step]|unskip <step>|finish|again|reset [confirm]]"

// guide is the /setup help text.
const guide = "/setup shows each first-run step and what it found. /setup start begins or resumes setup, and /setup quick, full, blank, " +
	"or import chooses a mode. /setup test <step> runs a step's check. /setup skip <step> skips a step, /setup unskip <step> restores " +
	"it, and /setup skip alone ends setup and skips everything left. /setup finish completes setup, and /setup again starts it over.\n" +
	"/setup blank apply disables optional features. /setup reset backs up the settings file and restores default settings."

type commands struct {
	setup *setup.Setup
}

// Register registers /setup.
func Register(registry *slash.Slash, st *setup.Setup) {
	registry.Register(commands{setup: st})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "setup", UiAction: slash.OpenView("setup"), Usage: usage, Help: "Show first-run setup and take its steps", Run: c.run}}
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
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("setup", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	if err := floor(call, verb, given); err != nil {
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
	return "", slash.Wrong("setup", usage, fmt.Sprintf("Unknown /setup subcommand %s. ", strs.Typed(verb))+guide)
}

// floor refuses every /setup change to a sender whose chat app limits their commands, and a settings reset or a blank-slate apply sent
// from a chat app: both rewrite the profile's settings, so they run only in icebath itself.
func floor(call *slash.Call, verb string, given slash.Given) error {
	if verb == "" || verb == "status" {
		return nil
	}
	if call.Commands != nil {
		return fmt.Errorf("Only command admins can run /setup %s here.", verb)
	}
	if (verb == "reset" || verb == firstrun.Blank && len(given.Words) > 0) && !tools.Local(call.Platform) {
		return fmt.Errorf("/setup %s rewrites this profile's settings, so it runs only in icebath itself, not from a chat app.", verb)
	}
	return nil
}

// way chooses a setup mode and shows the plan it leads to.
func (c commands) way(ctx context.Context, cfg *config.Config, caller setup.Caller, way string) (string, error) {
	if _, _, _, err := c.setup.Start(ctx, cfg, caller, false, false, way); err != nil {
		return "", err
	}
	return c.status(ctx, cfg, caller, "Setup mode is "+way+".")
}

// mark records a step action named by the first word.
func (c commands) mark(ctx context.Context, cfg *config.Config, caller setup.Caller, given slash.Given, mark, done string) (string, error) {
	id, err := given.One("Name the step.")
	if err != nil {
		return "", err
	}
	if _, ok := c.setup.Step(cfg, id); !ok {
		return "", fmt.Errorf("Setup step %s does not exist in this profile. /setup lists the steps.", strs.Typed(id))
	}
	if _, _, err := c.setup.Mark(ctx, cfg, caller, mark, id); err != nil {
		return "", err
	}
	return c.status(ctx, cfg, caller, done)
}

// blank chooses the blank mode and previews the optional features it disables, or disables them with apply.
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
		return "Setup mode is blank. No optional features can be disabled here.", nil
	}
	lines := []string{"Setup mode is blank. These optional features can be disabled:"}
	for _, blank := range blanks {
		state := "will be turned " + blank.Said
		if blank.Held(cfg) {
			state = "already " + blank.Said
		}
		lines = append(lines, "- "+blank.Title+": "+state)
	}
	return strings.Join(append(lines, "", "/setup blank apply disables them. Each one can be turned on again in its settings."), "\n"), nil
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
		firstrun.Due: "to do"}[row.State]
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
	return "Configure it in the setup screen"
}
