package app

import (
	"errors"

	tea "charm.land/bubbletea/v2"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// tones maps each hub line tone to the job page tone that colors and marks the line
var tones = map[skillsv1.Tone]tui.Tone{skillsv1.Tone_TONE_DIM: tui.ToneDim, skillsv1.Tone_TONE_GOOD: tui.ToneGood,
	skillsv1.Tone_TONE_WARN: tui.ToneWarn, skillsv1.Tone_TONE_BAD: tui.ToneBad, skillsv1.Tone_TONE_HEADING: tui.ToneStep,
	skillsv1.Tone_TONE_ACCENT: tui.ToneNote}

// said returns a function that writes each hub line to the job page output in the line's tone. A hub line quotes a remote skill's name,
// its description and what a scan found in it, so it is made safe to draw first
func said(out tui.Output) func(*skillsv1.Line) {
	return func(l *skillsv1.Line) { out.Line(drawable(l.GetText()), tones[l.GetTone()]) }
}

// errEarly is the error for a stream that stops before its last message
var errEarly = errors.New("The server stopped before it finished. Try again.")

// streamed is a message in a hub line stream: GetLine returns the line to show, and GetDone reports whether the stream ends with it
type streamed interface {
	GetLine() *skillsv1.Line
	GetDone() bool
}

// receive reads a hub line stream to its end and passes each line to say. It returns the final message, or the error that explains why the
// stream has no final message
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

// checkedJob runs a hub line stream on a job page: an update, a scan or a publish. run reads the stream and reports whether everything went
// through. done is the closing note when everything went through. ended runs on the UI loop once the job is over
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

// update updates every hub skill, or only the named skill. With force, the update overwrites the changes the user made. after runs once the
// update is over, even when part of it failed, because the parts that went through still change the skills
func (s *screen) update(name string, force bool, after func() tea.Cmd) tea.Cmd {
	title, done := "Updating every skill", "Updated your skills from the hub."
	if name != "" {
		title, done = "Updating "+plain(name), "Updated "+plain(name)+"."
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

// audit scans every hub skill again for danger, or only the named skill, and runs the deep scan on their Python code
func (s *screen) audit(name string) tea.Cmd {
	title, done := "Scanning your skills", "Scanned your skills from the hub."
	if name != "" {
		title, done = "Scanning "+plain(name), "Scanned "+plain(name)+"."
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

// drawnPage pushes a page with the lines that draw makes for the page width and theme. It draws the lines again only when the width or the
// theme changes, so long text is not drawn on every frame. The title, which can name a skill, reads safe to draw
func (s *screen) drawnPage(title, key string, draw func(w int, t theme.Theme) []string) tea.Cmd {
	var drawn struct {
		made  bool
		look  theme.ID
		width int
		lines []string
	}
	return s.hub.Push(cards.NewPage(s.kit.Env, cards.PageSpec{Title: plain(title), Key: key, Fitted: true, Lines: func(w int) []string {
		if t := s.kit.Env.Theme; !drawn.made || drawn.look != t.ID() || drawn.width != w {
			drawn.made, drawn.look, drawn.width, drawn.lines = true, t.ID(), w, draw(w, t)
		}
		return drawn.lines
	}}))
}

// trust trusts a folder that has its own skills, or stops trusting the folder. Once the skills are read again, after selects the new row
// when it is set, and the note reports what happened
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
