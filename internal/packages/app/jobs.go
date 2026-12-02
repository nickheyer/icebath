package app

import (
	"errors"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/packages"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// A streamed job of the package service
type Stream interface {
	Receive() (*packagesv1.Event, error)
	Close() error
}

// Tones of the lines of a job of the package service, as a job page colors them
var streamTones = map[packagesv1.Tone]tui.Tone{
	packagesv1.Tone_TONE_UNSPECIFIED: tui.TonePlain,
	packagesv1.Tone_TONE_STEP:        tui.ToneStep,
	packagesv1.Tone_TONE_GOOD:        tui.ToneGood,
	packagesv1.Tone_TONE_WARN:        tui.ToneWarn,
	packagesv1.Tone_TONE_BAD:         tui.ToneBad,
	packagesv1.Tone_TONE_DIM:         tui.ToneDim,
}

// Tones of the lines of a job of this process's package manager
var localTones = map[packages.Tone]tui.Tone{
	packages.TonePlain: tui.TonePlain,
	packages.ToneStep:  tui.ToneStep,
	packages.ToneGood:  tui.ToneGood,
	packages.ToneWarn:  tui.ToneWarn,
	packages.ToneBad:   tui.ToneBad,
	packages.ToneDim:   tui.ToneDim,
}

// Terminal a job page of the kit draws the statuses of a job in: live, as wide as the screen; read on the UI loop before the job starts
func Terminal(kit *tui.Kit) *packagesv1.Terminal {
	width, _ := kit.WM.Size()
	return &packagesv1.Terminal{Live: true, Width: int32(width)}
}

// Follows a streamed job of the package service onto a job page to its end, answering how it ended
func Follow(out tui.Output, s Stream) tui.Outcome {
	defer s.Close()
	ended := false
	outcome := tui.Stream(s.Receive, func(event *packagesv1.Event, outcome *tui.Outcome) {
		switch kind := event.GetKind().(type) {
		case *packagesv1.Event_Line:
			out.Line(kind.Line.GetText(), streamTones[kind.Line.GetTone()])
		case *packagesv1.Event_Status:
			out.Status(kind.Status)
		case *packagesv1.Event_Done:
			ended = true
			switch {
			case kind.Done.GetError() != "":
				outcome.Err = errors.New(kind.Done.GetError())
			case !kind.Done.GetOk():
				outcome.Problems = true
			}
		}
	})
	if !ended && outcome.Err == nil {
		outcome.Err = errors.New("The server stopped answering before it said how it went.")
	}
	return outcome
}

// Reporter of a job of this process's package manager onto a job page
type output struct {
	out   tui.Output
	width int
}

func (o output) Line(text string, tone packages.Tone) { o.out.Line(text, localTones[tone]) }

func (o output) Status(text string) { o.out.Status(text) }

func (o output) Terminal() (bool, int) { return true, o.width }

// Runs one job of this process's package manager onto a job page as wide as the terminal given, answering how it ended
func Local(out tui.Output, terminal *packagesv1.Terminal, h *packages.Packages, run func(r packages.Reporter) (bool, error)) tui.Outcome {
	ok, err := run(output{out: out, width: int(terminal.GetWidth())})
	switch {
	case err != nil:
		if message, known := h.Failed(err); known {
			return tui.Outcome{Err: errors.New(message)}
		}
		return tui.Outcome{Err: err}
	case !ok:
		return tui.Outcome{Problems: true}
	}
	return tui.Outcome{}
}

// Runs a job of the server on a job page over the hub, reading the programs again once it ends
func (p *page) job(title string, start func(t *packagesv1.Terminal) (Stream, error)) tea.Cmd {
	terminal := Terminal(p.kit)
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		s, err := start(terminal)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		return Follow(out, s)
	}, func() tea.Cmd { return p.load(false, nil) })
}

// Installs programs by name, or with none those icebath needs and those it installs by default
func (p *page) install(title string, names ...string) tea.Cmd {
	return p.job(title, func(t *packagesv1.Terminal) (Stream, error) {
		return p.service.Install(p.kit.Env.Ctx, &packagesv1.InstallRequest{Profile: p.profile, Terminal: t, Names: names})
	})
}
