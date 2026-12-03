package app

import (
	"cmp"
	"context"
	"errors"
	"strings"

	tea "charm.land/bubbletea/v2"

	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Format of an export a name given for one stands for, empty for none
func saveFormat(name string) string {
	switch strings.ToLower(name) {
	case "jsonl", "json", "snapshot":
		return export.FormatJSONL
	case "md", "markdown":
		return export.FormatMD
	case "html":
		return export.FormatHTML
	case "qmd", "quarto":
		return export.FormatQMD
	case "trace":
		return export.FormatTrace
	case "trajectory", "sharegpt":
		return export.FormatTrajectory
	}
	return ""
}

// Kinds of file a session is saved as
var saveFormats = []tui.Choice{
	{ID: export.FormatMD, Title: "Markdown", Detail: "The messages as text you can read"},
	{ID: export.FormatJSONL, Title: "JSONL", Detail: "Every message with all its details, a backup icebath can bring back"},
	{ID: export.FormatHTML, Title: "HTML", Detail: "One page to open in a browser"},
	{ID: export.FormatQMD, Title: "Quarto", Detail: "Markdown for Quarto"},
	{ID: export.FormatTrace, Title: "Trace", Detail: "The Claude Code format of the Hugging Face trace viewer"},
	{ID: export.FormatTrajectory, Title: "Trajectory", Detail: "The ShareGPT turns that training tools read"},
}

// A line a save told, in its tone
type saveLine struct {
	text string
	tone sessionsv1.Tone
}

// The lines a save told on one line, and whether any of them says what went wrong
func joined(lines []saveLine) (string, bool) {
	said := make([]string, len(lines))
	bad := false
	for i, line := range lines {
		said[i], bad = line.text, bad || line.tone == sessionsv1.Tone_TONE_BAD
	}
	return strings.Join(said, " "), bad
}

// Saves the session of the profile to a file through the server: in the format, to the file named, under the home folder for ~ and a
// relative one under the session's folder or, for a session with none, the folder the app works in, else into the exports folder of the
// profile, a file there already replaced. Secrets hidden when asked, and in a trace and a trajectory always. What the save told, each
// line in its tone
func (d *desk) save(ctx context.Context, profile, id, format, file, workDir string, redact bool) ([]saveLine, error) {
	if file = strings.TrimSpace(file); file == "-" {
		return nil, errors.New("Name a file, or leave it out for the exports folder.")
	}
	masked := format == export.FormatTrace || format == export.FormatTrajectory
	stream, err := d.sessions.Save(ctx, &sessionsv1.SaveRequest{Format: format, Session: id, Profile: profile, Output: file,
		Base: workDir, Redact: redact, Raw: !redact && !masked, Force: true})
	if err != nil {
		return nil, errors.New(tui.Reason(err))
	}
	defer stream.Close()
	var lines []saveLine
	outcome := sessionsapp.Through(stream.Receive, func(response *sessionsv1.SaveResponse, outcome *tui.Outcome) {
		switch {
		case response.GetFailed():
			outcome.Err = errors.New(response.GetLine())
		case response.GetLine() != "":
			lines = append(lines, saveLine{text: strings.TrimSpace(response.GetLine()), tone: response.GetTone()})
		}
	})
	if outcome.Err != nil {
		return nil, errors.New(tui.Reason(outcome.Err))
	}
	return lines, nil
}

// Saves a session to a file in steps: the kind of file, whether its secrets are hidden, then where it goes. The one way a person saves
// one session, from the sessions list and from /save alike; what came of it is said along the bottom of the flow's dialog
func (d *desk) saveFlow(flow *tui.Flow, profile, id, name string) tea.Cmd {
	kit, hub := d.kit, flow.Hub()
	secrets := []tui.Choice{
		{ID: "hide", Title: "Hide them", Detail: "API keys and other secrets are replaced with a mark"},
		{ID: "keep", Title: "Keep them", Detail: "The file holds them as they are"},
	}
	file := cards.Field{ID: "file", Label: "File"}
	return flow.Pick("Which kind of file?", saveFormats, "", func(format tui.Choice) tea.Cmd {
		return flow.Pick("What happens to the API keys and other secrets in it?", secrets, "", func(secret tui.Choice) tea.Cmd {
			return flow.Ask("Where should the file go?", []cards.Field{file}, "Save", func(values map[string]string) tea.Cmd {
				var workDir string
				if kit.Env.WorkDir != nil {
					workDir = kit.Env.WorkDir()
				}
				hub.Busy("Saving " + name + "...")
				return tui.Call(hub, func() ([]saveLine, error) {
					return d.save(kit.Env.Ctx, profile, id, format.ID, values["file"], workDir, secret.ID == "hide")
				}, func(lines []saveLine) tea.Cmd {
					said, bad := joined(lines)
					if bad {
						return tea.Batch(flow.End(), hub.Fail(said))
					}
					return tea.Batch(flow.End(), hub.Done(cmp.Or(said, "Saved "+name+".")))
				})
			})
		})
	})
}

// The lines a save told as a note of the window says them, each after the mark of its tone
func (c *chat) saved(lines []saveLine) string {
	g := c.kit.Env.Theme.Glyphs
	marks := map[sessionsv1.Tone]string{sessionsv1.Tone_TONE_GOOD: g.Success + " ", sessionsv1.Tone_TONE_WARN: g.Warn + " ",
		sessionsv1.Tone_TONE_BAD: g.Fail + " "}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = marks[line.tone] + line.text
	}
	return strings.Join(out, "\n\n")
}

// /save [<md|jsonl|html|qmd|trace|trajectory> [file] [redact]]: bare, the steps of saving the session; with a format, the save at once
func (c *chat) saveTo(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/save " + argument)
	words := strings.Fields(argument)
	redact := false
	if n := len(words); n > 0 {
		switch strings.ToLower(words[n-1]) {
		case "redact", "-redact", "--redact":
			redact, words = true, words[:n-1]
		}
	}
	id := c.id
	switch {
	case id == "":
		c.say(echo, "This window has no session yet, so there is nothing to save.")
		return nil, true
	case !c.log.conversed():
		c.say(echo, "This session has no messages yet, so there is nothing to save.")
		return nil, true
	case len(words) == 0:
		return c.desk.saveFlow(c.kit.FlowAlone("Save to a file"), c.on(), id, c.Title()), true
	}
	format := saveFormat(words[0])
	if format == "" {
		c.say(echo, "There is no format "+words[0]+". Use md, jsonl, html, qmd, trace or trajectory.")
		return nil, true
	}
	file := strings.Join(words[1:], " ")
	var workDir string
	if c.kit.Env.WorkDir != nil {
		workDir = c.kit.Env.WorkDir()
	}
	on := c.on()
	saving := c.await("Saving the session...")
	return tui.Async(func() func() tea.Cmd {
		lines, err := c.desk.save(c.kit.Env.Ctx, on, id, format, file, workDir, redact)
		return func() tea.Cmd {
			saving()
			if err != nil {
				c.say(echo, "The session was not saved. "+err.Error())
				return nil
			}
			c.say(echo, c.saved(lines))
			return nil
		}
	}), true
}

// /branch or /fork [title]: clones the session into a new one, which takes this window's place; the session cloned goes on where it runs
func (c *chat) branch(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/branch " + argument)
	switch {
	case c.id == "":
		c.say(echo, "This window has no session yet, so there is nothing to clone.")
		return nil, true
	case !c.log.conversed():
		c.say(echo, "This session has no messages yet. Send one first, then clone it.")
		return nil, true
	}
	return c.clone(strings.TrimSpace(argument), 0, ""), true
}
