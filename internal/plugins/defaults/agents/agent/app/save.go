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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Export format named by a format name or alias, empty when the name is unknown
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
	{ID: export.FormatMD, Title: "Markdown", Detail: "Readable conversation text"},
	{ID: export.FormatJSONL, Title: "JSONL", Detail: "Complete session backup for import into icebath"},
	{ID: export.FormatHTML, Title: "HTML", Detail: "Web page"},
	{ID: export.FormatQMD, Title: "Quarto", Detail: "Markdown for Quarto"},
	{ID: export.FormatTrace, Title: "Trace", Detail: "Agent trace format for the Hugging Face trace viewer"},
	{ID: export.FormatTrajectory, Title: "Trajectory", Detail: "ShareGPT format for training tools"},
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

// Saves the profile's session to a file through the server, in the format given. A named file goes under the home folder for ~, and a
// relative path goes under the session's folder, or under the folder the app works in for a session without a folder. With no file named,
// the file goes into the profile's exports folder, replacing a file already there. Secrets are hidden when asked, and always in a trace and
// a trajectory. Returns the lines the save told, each in its tone
func (d *desk) save(ctx context.Context, profile, id, format, file, workDir string, redact bool) ([]saveLine, error) {
	if file = strings.TrimSpace(file); file == "-" {
		return nil, errors.New("Enter a file path, or leave empty to use the exports folder.")
	}
	masked := format == export.FormatTrace || format == export.FormatTrajectory
	stream, err := d.sessions.Save(ctx, &sessionsv1.SaveRequest{Format: format, Session: id, Profile: profile, Output: file,
		Base: workDir, Redact: redact, Raw: !redact && !masked, Force: true})
	if err != nil {
		return nil, errors.New(lang.Reason(err))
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
		return nil, errors.New(lang.Reason(outcome.Err))
	}
	return lines, nil
}

// Saves a session to a file in steps: the kind of file, whether its secrets are hidden, then where it goes. The one way a user saves
// one session, from the sessions list and from /save alike. The outcome shows along the bottom of the flow's dialog
func (d *desk) saveFlow(flow *tui.Flow, profile, id, name string) tea.Cmd {
	kit, hub := d.kit, flow.Hub()
	secrets := []tui.Choice{
		{ID: "hide", Title: "Redact", Detail: "Hide API keys and other secrets in the exported file"},
		{ID: "keep", Title: "Keep", Detail: "Include secrets in the exported file"},
	}
	file := cards.Field{ID: "file", Label: "File"}
	return flow.Pick("Choose an export format.", saveFormats, "", func(format tui.Choice) tea.Cmd {
		return flow.Pick("Choose how to handle secrets.", secrets, "", func(secret tui.Choice) tea.Cmd {
			return flow.Ask("Choose a destination.", []cards.Field{file}, "Save", func(values map[string]string) tea.Cmd {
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

// The lines a save told, worded for a note in the window, each after its tone's mark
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

// /save [<md|jsonl|html|qmd|trace|trajectory> [file] [redact]]: bare, the steps of saving the session. With a format, the save at once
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
		c.say(echo, "No session to export.")
		return nil, true
	case !c.log.conversed():
		c.say(echo, "No messages to export.")
		return nil, true
	case len(words) == 0:
		return c.desk.saveFlow(c.kit.FlowAlone("Export"), c.on(), id, c.Title()), true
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

// /branch or /fork [title]: clones the session into a new one, which takes this window's place. The cloned session continues where it runs
func (c *chat) branch(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/branch " + argument)
	switch {
	case c.id == "":
		c.say(echo, "No session to clone.")
		return nil, true
	case !c.log.conversed():
		c.say(echo, "This session has no messages yet. Send a message first, then clone it.")
		return nil, true
	}
	return c.clone(strings.TrimSpace(argument), 0, ""), true
}
