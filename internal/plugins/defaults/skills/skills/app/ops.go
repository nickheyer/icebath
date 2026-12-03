package app

import (
	"errors"

	tea "charm.land/bubbletea/v2"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Tone of a line of the hub as a job page colors and marks it
var tones = map[skillsv1.Tone]tui.Tone{skillsv1.Tone_TONE_DIM: tui.ToneDim, skillsv1.Tone_TONE_GOOD: tui.ToneGood,
	skillsv1.Tone_TONE_WARN: tui.ToneWarn, skillsv1.Tone_TONE_BAD: tui.ToneBad, skillsv1.Tone_TONE_HEADING: tui.ToneStep,
	skillsv1.Tone_TONE_ACCENT: tui.ToneNote}

// Says each line of the hub on the page of its job, in its tone
func said(out tui.Output) func(*skillsv1.Line) {
	return func(l *skillsv1.Line) { out.Line(l.GetText(), tones[l.GetTone()]) }
}

// What a stream that stops before its last message is told as
var errEarly = errors.New("The server stopped before it finished. Try again.")

// A message of a stream of hub lines: a line to say, and whether it is the last
type streamed interface {
	GetLine() *skillsv1.Line
	GetDone() bool
}

// Reads a stream of hub lines to its end, handing each line on: its last message, or why there is none
func receive[R streamed](recv func() (R, error), say func(*skillsv1.Line)) (R, error) {
	var final, none R
	ended := false
	outcome := tui.Stream(recv, func(response R, _ *tui.Outcome) {
		if line := response.GetLine(); line != nil {
			say(line)
		}
		if response.GetDone() {
			final, ended = response, true
		}
	})
	switch {
	case outcome.Err != nil:
		return none, outcome.Err
	case !ended:
		return none, errEarly
	}
	return final, nil
}

// Runs a stream of hub lines on a job page, read by run, whose last message says whether everything went through: an update, a scan or a
// publish. done is the last line when it did; ended runs on the UI loop once the job is over
func (s *screen) checkedJob(title, done string, run func(say func(*skillsv1.Line)) (bool, error), ended func() tea.Cmd) tea.Cmd {
	return s.kit.Job(s.hub, title, func(out tui.Output) tui.Outcome {
		ok, err := run(said(out))
		switch {
		case err != nil:
			return tui.Outcome{Err: err}
		case !ok:
			return tui.Outcome{Problems: true, Note: "Not everything went through. The lines above say why."}
		}
		return tui.Outcome{Note: done}
	}, ended)
}

// Updates the skills from the hub, or the one named, over the changes the person made when forced; after runs once the update is over,
// whether or not all of it went through, since what did changes the skills
func (s *screen) update(name string, force bool, after func() tea.Cmd) tea.Cmd {
	title, done := "Updating every skill", "Updated your skills from the hub."
	if name != "" {
		title, done = "Updating "+name, "Updated "+name+"."
	}
	request := &skillsv1.UpdateRequest{Scope: s.scope(), Name: name, Force: force}
	return s.checkedJob(title, done, func(say func(*skillsv1.Line)) (bool, error) {
		stream, err := s.service.Update(s.kit.Env.Ctx, request)
		if err != nil {
			return false, err
		}
		defer stream.Close()
		final, err := receive(stream.Receive, say)
		return final.GetOk(), err
	}, func() tea.Cmd {
		s.updated++
		return after()
	})
}

// Scans the skills from the hub again for danger, or the one named, with the deep scan of their Python code
func (s *screen) audit(name string) tea.Cmd {
	title, done := "Scanning your skills", "Scanned your skills from the hub."
	if name != "" {
		title, done = "Scanning "+name, "Scanned "+name+"."
	}
	request := &skillsv1.AuditRequest{Scope: s.scope(), Name: name, Deep: true}
	return s.checkedJob(title, done, func(say func(*skillsv1.Line)) (bool, error) {
		stream, err := s.service.Audit(s.kit.Env.Ctx, request)
		if err != nil {
			return false, err
		}
		defer stream.Close()
		final, err := receive(stream.Receive, say)
		return final.GetOk(), err
	}, nil)
}

// A page of the lines draw makes at the width, in the look of the theme, made again only for another width or look so long text is not
// drawn on every frame
func (s *screen) drawnPage(title, key string, draw func(w int, t theme.Theme) []string) tea.Cmd {
	var drawn struct {
		made  bool
		look  theme.ID
		width int
		lines []string
	}
	return s.hub.Push(cards.NewPage(s.kit.Env, cards.PageSpec{Title: title, Key: key, Fitted: true, Lines: func(w int) []string {
		if t := s.kit.Env.Theme; !drawn.made || drawn.look != t.ID() || drawn.width != w {
			drawn.made, drawn.look, drawn.width, drawn.lines = true, t.ID(), w, draw(w, t)
		}
		return drawn.lines
	}}))
}

// Trusts a folder with its own skills, or stops trusting it, the note saying what happened once the skills are read again and show it;
// after then puts what was made in hand
func (s *screen) trust(path string, untrust bool, after func()) tea.Cmd {
	s.hub.Busy("Saving...")
	request := &skillsv1.TrustRequest{Scope: s.scope(), Path: path, Untrust: untrust}
	return tui.Call(s.hub, func() (*skillsv1.TrustResponse, error) {
		return s.service.Trust(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.TrustResponse) tea.Cmd {
		if !response.GetOk() {
			return s.hub.Fail(response.GetSaid())
		}
		s.after = after
		return s.read(func() tea.Cmd { return s.hub.Done(response.GetSaid()) })
	})
}
