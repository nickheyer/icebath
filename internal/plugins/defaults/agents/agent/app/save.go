package app

import (
	"cmp"
	"context"
	"errors"
	"strings"

	tea "charm.land/bubbletea/v2"

	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// What /save says when run bare or with a format it doesn't know: what it does, how it is typed, the formats, where the file goes, the
// exports folder of the profile when no file is named, and examples
func saveUsage(folder string) string {
	return "/save writes this session to a file, as Export in /storage does.\n" +
		"Usage: /save " + saveUsageLine + "\n\n" +
		"Formats\n" +
		"  md          the messages as readable Markdown that checks itself\n" +
		"  jsonl       every message with all its details, a backup icebath can bring back\n" +
		"  html        one page to open in a browser, with nothing else needed\n" +
		"  qmd         Markdown for Quarto\n" +
		"  trace       the Claude Code format of the Hugging Face trace viewer, its secrets always hidden\n" +
		"  trajectory  the ShareGPT turns training tools read, its secrets always hidden\n\n" +
		"Options\n" +
		"  file     where to write it. A name alone goes in the folder of the session, else the folder the app works in.\n" +
		"           With no file, icebath names it and puts it in " + folder + ".\n" +
		"  redact   hide API keys and other secrets in the file\n\n" +
		"Examples\n" +
		"  /save md\n" +
		"  /save html\n" +
		"  /save md notes.md\n" +
		"  /save html session.html redact"
}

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

// Exports folder of the profile as the server names it, written for a person; a phrase for it when it can't be read
func (d *desk) exports(ctx context.Context, profile string) string {
	stats, err := d.sessions.Stats(ctx, &sessionsv1.StatsRequest{Profile: profile})
	if err != nil || stats.GetExports() == "" {
		return "the exports folder of the profile"
	}
	return fsx.Tilde(stats.GetExports())
}

// Saves the session of the profile to a file through the server, as Export in /storage does: in the format, to the file named, under the
// home folder for ~ and a relative one under the session's folder or, for a session with none, the folder the app works in, else into the
// exports folder of the profile, a file there already replaced. Secrets hidden when asked, and in a trace and a trajectory always. What the
// save told, each line in its tone
func (d *desk) save(ctx context.Context, profile, id, format, file, workDir string, redact bool) ([]saveLine, error) {
	if file = strings.TrimSpace(file); file == "-" {
		return nil, errors.New("A save from here goes to a file. Name one, or leave it out for the exports folder.")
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

// The lines a save told as a note of the chat says them, each after the mark of its tone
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

// /save <md|jsonl|html|qmd|trace|trajectory> [file] [redact]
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
	// How /save is typed, after what was wrong with it, once the server named the exports folder of the chat's profile
	usage := func(wrong string) tea.Cmd {
		on := c.on()
		reading := c.await("Reading where saves go…")
		return tui.Async(func() func() tea.Cmd {
			folder := c.desk.exports(c.kit.Env.Ctx, on)
			return func() tea.Cmd {
				reading()
				c.say(echo, wrong+"```\n"+saveUsage(folder)+"\n```")
				return nil
			}
		})
	}
	if len(words) == 0 {
		return usage(""), true
	}
	format := saveFormat(words[0])
	if format == "" {
		return usage("There is no format “" + words[0] + "”. Use md, jsonl, html, qmd, trace or trajectory.\n\n"), true
	}
	id := c.id
	if id == "" {
		c.say(echo, "This chat has no session yet, so there is nothing to save.")
		return nil, true
	}
	if !c.log.conversed() {
		c.say(echo, "This session has no messages yet, so there is nothing to save.")
		return nil, true
	}
	file := strings.Join(words[1:], " ")
	var workDir string
	if c.kit.Env.WorkDir != nil {
		workDir = c.kit.Env.WorkDir()
	}
	on := c.on()
	saving := c.await("Saving the session…")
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

// /branch [--here] [title]: copies the session into a new one that goes its own way, which this window then shows
func (c *chat) branch(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/branch " + argument)
	words := strings.Fields(argument)
	kept := words[:0]
	for _, word := range words {
		if word != "--here" {
			kept = append(kept, word)
		}
	}
	title := strings.Join(kept, " ")
	id := c.id
	if id == "" {
		c.say(echo, "This chat has no session yet, so there is nothing to branch.")
		return nil, true
	}
	if !c.log.conversed() {
		c.say(echo, "This session has no messages yet. Send one first, then branch it.")
		return nil, true
	}
	on := c.on()
	branching := c.await("Branching the session…")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Branch(c.kit.Env.Ctx, &sessionsv1.BranchRequest{Id: id, Title: title, Profile: on})
		return func() tea.Cmd {
			branching()
			if err != nil {
				c.say(echo, "The branch was not made. "+tui.Reason(err))
				return nil
			}
			child := response.GetSession()
			cmd := c.switchTo(child)
			c.say(echo, "This chat now shows the branch "+label(child.GetId(), cmp.Or(child.GetTitle(), title))+". The session it came from stays in /sessions.")
			return cmd
		}
	}), true
}
