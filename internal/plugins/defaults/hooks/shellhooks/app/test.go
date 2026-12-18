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

// sampleTool is the default tool used when testing a tool hook without a selection.
const sampleTool = "terminal"

// ended formats the outcome and duration of a hook test run.
func (p *page) ended(run *hooksv1.Run) string {
	t := p.kit.Env.Theme
	took := strs.Span(run.GetTook().AsDuration())
	switch {
	case run.GetError() != "":
		return render.Bad("Failed to run. "+strs.Full(render.CleanLine(run.GetError())), t)
	case run.GetTimedOut():
		return render.Bad("Timed out after "+took+".", t)
	case run.GetExited() && run.GetExitCode() != 0:
		return render.Warm("Exited with code "+strconv.Itoa(int(run.GetExitCode()))+" after "+took+".", t)
	case run.GetExited():
		return render.Good("Succeeded in "+took+".", t)
	}
	return ""
}

// runLines formats outcome, stdout/stderr sections, and parsed directive for a hook run.
func (p *page) runLines(run *hooksv1.Run) []string {
	t := p.kit.Env.Theme
	var blocks [][]string
	if ended := p.ended(run); ended != "" {
		blocks = append(blocks, []string{ended})
	}
	if run.GetTruncated() {
		blocks = append(blocks, []string{render.Warm("Output was cut at 1 MB.", t)})
	}
	for _, stream := range []struct{ heading, text string }{{"Output", run.GetStdout()}, {"Errors", run.GetStderr()}} {
		if text := strings.TrimRight(render.Clean(stream.text), "\n"); strings.TrimSpace(text) != "" {
			blocks = append(blocks, render.Section(stream.heading, strings.Split(text, "\n"), t))
		}
	}
	answer := render.Dim("icebath ignores its output, so it has no effect.", t)
	if directive := render.CleanLine(run.GetDirective()); directive != "" {
		answer = "icebath parsed directive: " + directive
	}
	return render.Blocks(append(blocks, []string{answer})...)
}

// showPage pushes a text page onto the hub.
func (p *page) showPage(title, key string, lines []string) tea.Cmd {
	return p.hub.Push(p.linesPage(title, key, lines))
}

// linesPage builds a scrollable text page.
func (p *page) linesPage(title, key string, lines []string) *cards.Page {
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: key, Lines: func(int) []string { return lines }})
}

// test runs one hook on a sample event and displays the result.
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
			said := "Sample " + shellconfig.PointOf(hook.GetEvent()).Title + " event."
			if tool != "" {
				said = "Sample " + p.tools.title(tool) + " call."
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
	// Default selection: first matched tool, or sampleTool when no matcher is set.
	current := choices[0].ID
	if hook.GetMatcher() == "" && slices.ContainsFunc(choices, func(choice tui.Choice) bool { return choice.ID == sampleTool }) {
		current = sampleTool
	}
	return p.kit.PickFrom(p.hub, "Test", []string{"Pick a tool for the sample call."}, "test", choices, current, func(choice tui.Choice) tea.Cmd {
		return run(choice.ID)
	})
}

// testEvent runs all hooks for a chosen event with optional tool and JSON payload overrides.
func (p *page) testEvent() tea.Cmd {
	f := p.kit.Flow(p.hub, "Test an event")
	held := ""
	for _, hook := range p.sorted() {
		held = hook.GetEvent()
		break
	}
	return f.Pick("Event to test.", p.eventChoices(p.listing.GetEvents()), held, func(choice tui.Choice) tea.Cmd {
		event := choice.ID
		fields := []cards.Field{{ID: "payload", Label: "Payload", Check: object, Help: "Optional JSON fields merged into the sample event."}}
		// Tool events allow filtering the sample test to a single tool.
		if point, _ := hooks.PointOf(event); point.Tool {
			tool := cards.Field{ID: "tool", Label: "Tool", Kind: cards.FieldChoice, Unset: true,
				Help: "Run only hooks matching this tool, or leave empty to run all."}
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

// runEvent executes the event test and pushes the results page.
func (p *page) runEvent(f *tui.Flow, event, tool, payload string) tea.Cmd {
	title := shellconfig.PointOf(event).Title
	p.hub.Busy("Running " + title + " hooks...")
	return tui.Call(p.hub, func() (*hooksv1.TestResponse, error) {
		return p.service.Test(p.kit.Env.Ctx, &hooksv1.TestRequest{Profile: p.profile, Event: event, Tool: tool, Payload: payload})
	}, func(response *hooksv1.TestResponse) tea.Cmd {
		p.hub.Quiet()
		t := p.kit.Env.Theme
		blocks := [][]string{{render.Dim("Sample "+title+" event.", t)}}
		if len(response.GetRuns()) == 0 {
			blocks = append(blocks, []string{"No hooks configured for " + title + "."})
		}
		for _, tested := range response.GetRuns() {
			blocks = append(blocks, append([]string{render.Heading(render.CleanLine(tested.GetCommand()), t)}, p.runLines(tested.GetRun())...))
		}
		return f.Show(p.linesPage("Test an event", Screen+":test-event", render.Blocks(blocks...)))
	})
}

// object validates an optional JSON object override string.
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

// checkLines formats diagnostic checks for one hook.
func (p *page) checkLines(c *hooksv1.Checked) []string {
	t := p.kit.Env.Theme
	var lines []string
	if c.GetRunnable() {
		lines = append(lines, render.Good("Script exists and is executable.", t))
	} else {
		lines = append(lines, render.Bad("Script is missing or not executable.", t))
	}
	switch {
	case c.GetAllowed() && !c.GetListed():
		lines = append(lines, render.Good("Runs automatically via Automatic approval.", t))
	case c.GetAllowed():
		lines = append(lines, render.Good(strs.Line("Approved "+strs.On(c.GetApprovedAt().AsTime()))+".", t))
	default:
		lines = append(lines, render.Bad("Not approved, so it will not run.", t))
	}
	switch {
	case c.GetChanged():
		lines = append(lines, render.Bad(strs.Line("Script changed "+strs.On(c.GetChangedNow().AsTime()))+" after approval.", t))
	case c.GetCompared():
		lines = append(lines, render.Good("Unchanged since approval.", t))
	}
	if run := c.GetRun(); run != nil {
		switch c.GetOutput() {
		case "empty":
			lines = append(lines, render.Good("Ran with empty output (observe-only).", t))
		case "json":
			lines = append(lines, render.Good("Ran and returned valid JSON.", t))
		case "invalid":
			lines = append(lines, render.Bad("Invalid JSON output: "+render.CleanLine(run.GetStdout()), t))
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

// check runs diagnostics for one hook and opens the results page.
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

// checkAll runs diagnostics for all hooks and opens the results page.
func (p *page) checkAll() tea.Cmd {
	p.hub.Busy("Checking hooks...")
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
		blocks[0] = []string{render.Good("All hooks are healthy.", t)}
		if problems > 0 {
			blocks[0] = []string{render.Bad(strs.Count(problems, "problem")+" found.", t)}
		}
		return p.showPage("Check all hooks", Screen+":check-all", render.Blocks(blocks...))
	})
}
