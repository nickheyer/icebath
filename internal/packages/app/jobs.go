package app

import (
	"errors"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/packages"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Stream is a streamed job from the package service
type Stream interface {
	Receive() (*packagesv1.Event, error)
	Close() error
}

// streamTones maps each line tone in a package service job to the job page tone for that line
var streamTones = map[packagesv1.Tone]tui.Tone{
	packagesv1.Tone_TONE_UNSPECIFIED: tui.TonePlain,
	packagesv1.Tone_TONE_STEP:        tui.ToneStep,
	packagesv1.Tone_TONE_GOOD:        tui.ToneGood,
	packagesv1.Tone_TONE_WARN:        tui.ToneWarn,
	packagesv1.Tone_TONE_BAD:         tui.ToneBad,
	packagesv1.Tone_TONE_DIM:         tui.ToneDim,
}

// localTones maps each line tone in a job from the in-process package manager to the job page tone for that line
var localTones = map[packages.Tone]tui.Tone{
	packages.TonePlain: tui.TonePlain,
	packages.ToneStep:  tui.ToneStep,
	packages.ToneGood:  tui.ToneGood,
	packages.ToneWarn:  tui.ToneWarn,
	packages.ToneBad:   tui.ToneBad,
	packages.ToneDim:   tui.ToneDim,
}

// Terminal returns the terminal description for a kit job page: live, and as wide as the screen. Call it on the UI loop before the job
// starts.
func Terminal(kit *tui.Kit) *packagesv1.Terminal {
	width, _ := kit.WM.Size()
	return &packagesv1.Terminal{Live: true, Width: int32(width)}
}

// Follow shows a streamed package service job on a job page until the job ends, and returns the job outcome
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

// output reports a job from the in-process package manager onto a job page
type output struct {
	out   tui.Output
	width int
}

func (o output) Line(text string, tone packages.Tone) { o.out.Line(text, localTones[tone]) }

func (o output) Status(text string) { o.out.Status(text) }

func (o output) Terminal() (bool, int) { return true, o.width }

// Local runs a single in-process package manager job on a job page with the width from the given terminal, and returns the job outcome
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

// job runs a server job on a job page over the hub, and reads the programs again when the job ends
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

// install installs programs by name. Without names, it installs the programs icebath needs and the programs it installs by default
func (p *page) install(title string, names ...string) tea.Cmd {
	return p.job(title, func(t *packagesv1.Terminal) (Stream, error) {
		return p.service.Install(p.kit.Env.Ctx, &packagesv1.InstallRequest{Profile: p.profile, Terminal: t, Names: names})
	})
}
