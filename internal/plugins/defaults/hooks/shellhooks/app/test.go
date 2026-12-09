package app

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Default tool for a sample tool call when no tool is picked
const sampleTool = "terminal"

// ended returns a line about how a hook command's run ended, or nothing when that is still unknown.
func (p *page) ended(run *hooksv1.Run) string {
	t := p.kit.Env.Theme
	took := strs.Span(run.GetTook().AsDuration())
	switch {
	case run.GetError() != "":
		return render.Bad("It couldn't run. "+strs.Full(run.GetError()), t)
	case run.GetTimedOut():
		return render.Bad("It didn't finish within "+took+".", t)
	case run.GetExited() && run.GetExitCode() != 0:
		return render.Warm("It ended with exit code "+strconv.Itoa(int(run.GetExitCode()))+" after "+took+".", t)
	case run.GetExited():
		return render.Good("It finished successfully after "+took+".", t)
	}
	return ""
}

// runLines returns the blocks about a hook command's run: how it ended, what it printed under section headings, and what icebath does
// with its answer.
func (p *page) runLines(run *hooksv1.Run) []string {
	t := p.kit.Env.Theme
	var blocks [][]string
	if ended := p.ended(run); ended != "" {
		blocks = append(blocks, []string{ended})
	}
	for _, stream := range []struct{ heading, text string }{{"Output", run.GetStdout()}, {"Errors", run.GetStderr()}} {
		if text := strings.TrimRight(stream.text, "\n"); strings.TrimSpace(text) != "" {
			blocks = append(blocks, render.Section(stream.heading, strings.Split(render.Untab(text), "\n"), t))
		}
	}
	answer := render.Dim("icebath ignores its output, so it changes nothing.", t)
	if run.GetDirective() != "" {
		answer = "icebath reads its answer as " + run.GetDirective()
	}
	return render.Blocks(append(blocks, []string{answer})...)
}

// showPage pushes a page showing the lines onto the hub
func (p *page) showPage(title, key string, lines []string) tea.Cmd {
	return p.hub.Push(p.linesPage(title, key, lines))
}

// linesPage returns a page showing the lines, to push over the hub or to end a flow
func (p *page) linesPage(title, key string, lines []string) *cards.Page {
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: key, Lines: func(int) []string { return lines }})
}

// Runs a hook once on a sample event and shows what it printed on a page. A hook on a tool event first asks which tool to use for the
// sample call
func (p *page) test(hook *hooksv1.Hook) tea.Cmd {
	if hook == nil {
		return nil
	}
	run := func(tool string) tea.Cmd {
		p.hub.Busy("Running " + hook.GetCommand() + "...")
		return tui.Call(p.hub, func() (*hooksv1.TestResponse, error) {
			return p.service.Test(p.kit.Env.Ctx, &hooksv1.TestRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand(), Tool: tool})
		}, func(response *hooksv1.TestResponse) tea.Cmd {
			p.hub.Quiet()
			t := p.kit.Env.Theme
			said := "Ran on a sample " + shellconfig.PointOf(hook.GetEvent()).Title + " event."
			if tool != "" {
				said = "Ran on a sample " + p.tools.title(tool) + " call."
			}
			lines := []string{render.Dim(said, t), ""}
			for _, tested := range response.GetRuns() {
				lines = append(lines, p.runLines(tested.GetRun())...)
			}
			return p.showPage("Test", Screen+":test", lines)
		})
	}
	if !hook.GetTool() {
		return run("")
	}
	choices := p.tools.choices(hook.GetMatcher())
	if len(choices) == 0 {
		return run(sampleTool)
	}
	// Selected first: the first tool the pattern names, or the sample tool when the hook has no pattern and the sample tool is a choice
	current := choices[0].ID
	if hook.GetMatcher() == "" && slices.ContainsFunc(choices, func(choice tui.Choice) bool { return choice.ID == sampleTool }) {
		current = sampleTool
	}
	return p.kit.PickFrom(p.hub, "Test", []string{"Pick a tool for the sample call."}, "test", choices, current, func(choice tui.Choice) tea.Cmd {
		return run(choice.ID)
	})
}

// Runs every hook for an event on a sample event, in steps: the event, then fields to lay over the sample, typed or left empty, plus
// the tool for the sample call when the event is about a tool. The last step shows what each hook printed, so going back runs it again
// with other data
func (p *page) testEvent() tea.Cmd {
	f := p.kit.Flow(p.hub, "Test an event")
	held := ""
	for _, hook := range p.sorted() {
		held = hook.GetEvent()
		break
	}
	return f.Pick("The event to run the hooks of.", p.eventChoices(p.listing.GetEvents()), held, func(choice tui.Choice) tea.Cmd {
		event := choice.ID
		fields := []cards.Field{{ID: "payload", Label: "Your data", Check: object, Help: "Fields laid over the sample, as JSON."}}
		// An event about a tool also asks for the tool in the sample call. Leaving it empty runs every hook for the event
		if point, _ := hooks.PointOf(event); point.Tool {
			tool := cards.Field{ID: "tool", Label: "Tool", Kind: cards.FieldChoice, Unset: true,
				Help: "Only the hooks for this tool run. Leave empty to run every hook for the event."}
			for _, each := range p.tools.choices("") {
				tool.Choices = append(tool.Choices, cards.Choice{Value: each.ID, Label: each.Title, Meaning: each.Detail})
			}
			fields = append([]cards.Field{tool}, fields...)
		}
		return f.Ask("", fields, "Test", func(values map[string]string) tea.Cmd {
			return p.runEvent(f, event, values["tool"], strings.TrimSpace(values["payload"]))
		})
	})
}

// runEvent runs the event's hooks on its sample and shows each hook's output as the flow's last step
func (p *page) runEvent(f *tui.Flow, event, tool, payload string) tea.Cmd {
	title := shellconfig.PointOf(event).Title
	p.hub.Busy("Running " + title + " hooks...")
	return tui.Call(p.hub, func() (*hooksv1.TestResponse, error) {
		return p.service.Test(p.kit.Env.Ctx, &hooksv1.TestRequest{Profile: p.profile, Event: event, Tool: tool, Payload: payload})
	}, func(response *hooksv1.TestResponse) tea.Cmd {
		p.hub.Quiet()
		t := p.kit.Env.Theme
		blocks := [][]string{{render.Dim("Ran on a sample "+title+" event.", t)}}
		if len(response.GetRuns()) == 0 {
			blocks = append(blocks, []string{"No hook runs on " + title + "."})
		}
		for _, tested := range response.GetRuns() {
			blocks = append(blocks, append([]string{render.Heading(tested.GetCommand(), t)}, p.runLines(tested.GetRun())...))
		}
		return f.Show(p.linesPage("Test an event", Screen+":test-event", render.Blocks(blocks...)))
	})
}

// object returns what is wrong with fields typed to lay over a sample, or nothing when the text is blank or a JSON object
func object(typed string) string {
	if strings.TrimSpace(typed) == "" {
		return ""
	}
	var fields map[string]any
	if json.Unmarshal([]byte(typed), &fields) != nil {
		return "Must be a JSON object, such as {\"command\": \"ls\"}."
	}
	return ""
}

// checkLines words what a check found for one hook
func (p *page) checkLines(c *hooksv1.Checked) []string {
	t := p.kit.Env.Theme
	var lines []string
	if c.GetRunnable() {
		lines = append(lines, render.Good("The script is there and can run.", t))
	} else {
		lines = append(lines, render.Bad("The script is missing or can't run.", t))
	}
	switch {
	case c.GetAllowed() && !c.GetListed():
		lines = append(lines, render.Good("It runs without asking you first.", t))
	case c.GetAllowed():
		lines = append(lines, render.Good(strs.Line("You allowed it "+strs.On(c.GetApprovedAt().AsTime()))+".", t))
	default:
		lines = append(lines, render.Bad("Not allowed, so it doesn't run.", t))
	}
	switch {
	case c.GetChanged():
		lines = append(lines, render.Bad(strs.Line("Its script changed "+strs.On(c.GetChangedNow().AsTime()))+", after you allowed it.", t))
	case c.GetCompared():
		lines = append(lines, render.Good("Unchanged since you allowed it.", t))
	}
	if run := c.GetRun(); run != nil {
		switch c.GetOutput() {
		case "empty":
			lines = append(lines, render.Good("It ran and answered nothing, so it only watches.", t))
		case "json":
			lines = append(lines, render.Good("It ran and its answer is well formed.", t))
		case "invalid":
			lines = append(lines, render.Bad("Its answer is not well formed: "+strings.TrimSpace(run.GetStdout()), t))
		default:
			if ended := p.ended(run); ended != "" {
				lines = append(lines, ended)
			}
		}
	}
	if n := int(c.GetProblems()); n > 0 {
		return append(lines, render.Bad(strs.Count(n, "problem")+" found.", t))
	}
	return append(lines, render.Good("No problems found.", t))
}

// Checks one hook and shows what was found on a page
func (p *page) check(hook *hooksv1.Hook) tea.Cmd {
	p.hub.Busy("Checking " + hook.GetCommand() + "...")
	return tui.Call(p.hub, func() (*hooksv1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &hooksv1.CheckRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
	}, func(response *hooksv1.CheckResponse) tea.Cmd {
		p.hub.Quiet()
		var lines []string
		for _, c := range response.GetChecks() {
			lines = append(lines, p.checkLines(c)...)
		}
		return p.showPage("Check", Screen+":check", lines)
	})
}

// Checks every hook and shows what was found for each, under its command and event
func (p *page) checkAll() tea.Cmd {
	p.hub.Busy("Checking every hook...")
	return tui.Call(p.hub, func() (*hooksv1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &hooksv1.CheckRequest{Profile: p.profile})
	}, func(response *hooksv1.CheckResponse) tea.Cmd {
		p.hub.Quiet()
		t := p.kit.Env.Theme
		blocks := [][]string{nil}
		problems := 0
		for _, c := range response.GetChecks() {
			problems += int(c.GetProblems())
			blocks = append(blocks, append([]string{render.Heading(c.GetCommand(), t) + render.Dim(" · "+shellconfig.PointOf(c.GetEvent()).Title, t)},
				p.checkLines(c)...))
		}
		blocks[0] = []string{render.Good("Every hook looks healthy.", t)}
		if problems > 0 {
			blocks[0] = []string{render.Bad(strs.Count(problems, "problem")+" found.", t)}
		}
		return p.showPage("Check every hook", Screen+":check-all", render.Blocks(blocks...))
	})
}
