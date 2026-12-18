package app

import (
	"errors"
	"sync"

	tea "charm.land/bubbletea/v2"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// tones maps each hub line tone to the job page tone that colors and marks the line, built on first use
var tones = sync.OnceValue(func() map[skillsv1.Tone]tui.Tone {
	return map[skillsv1.Tone]tui.Tone{skillsv1.Tone_TONE_DIM: tui.ToneDim, skillsv1.Tone_TONE_GOOD: tui.ToneGood,
		skillsv1.Tone_TONE_WARN: tui.ToneWarn, skillsv1.Tone_TONE_BAD: tui.ToneBad, skillsv1.Tone_TONE_HEADING: tui.ToneStep,
		skillsv1.Tone_TONE_ACCENT: tui.ToneNote}
})

// said returns a line writer that sanitizes hub output lines and renders them with the matching tone.
func said(out tui.Output) func(*skillsv1.Line) {
	return func(l *skillsv1.Line) { out.Line(drawable(l.GetText()), tones()[l.GetTone()]) }
}

// errEarly is the error for a stream that stops before its last message.
var errEarly = errors.New("The server closed the stream before finishing. Try again.")

// streamed represents a server stream message with a line and completion flag.
type streamed interface {
	GetLine() *skillsv1.Line
	GetDone() bool
}

// receive consumes a hub line stream, forwards each line to say, and returns the final message.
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

// checkedJob runs a hub stream operation on a job page and reports success or failure.
func (s *screen) checkedJob(title, done string, run func(say func(*skillsv1.Line)) (bool, error), ended func() tea.Cmd) tea.Cmd {
	return s.kit.Job(s.hub, title, func(out tui.Output) tui.Outcome {
		ok, err := run(said(out))
		switch {
		case err != nil:
			return tui.Outcome{Err: err}
		case !ok:
			return tui.Outcome{Problems: true, Note: "Some operations failed. See details above."}
		}
		return tui.Outcome{Note: done}
	}, ended)
}

// update updates all hub skills or a single named skill, optionally overwriting local edits.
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

// audit re-runs security and deep Python scans on all hub skills or a named skill.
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

// drawnPage pushes a fitted text page and caches rendered lines by width and theme.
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

// trust toggles project trust for path, refreshes skills, and runs any selection callback.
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
