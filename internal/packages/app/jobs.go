package app

import (
	"errors"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/packages"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Stream reads events from a streaming package operation.
type Stream interface {
	Receive() (*packagesv1.Event, error)
	Close() error
}

// streamTones maps protobuf event tones to UI output tones.
var streamTones = sync.OnceValue(func() map[packagesv1.Tone]tui.Tone {
	return map[packagesv1.Tone]tui.Tone{
		packagesv1.Tone_TONE_UNSPECIFIED: tui.TonePlain,
		packagesv1.Tone_TONE_STEP:        tui.ToneStep,
		packagesv1.Tone_TONE_GOOD:        tui.ToneGood,
		packagesv1.Tone_TONE_WARN:        tui.ToneWarn,
		packagesv1.Tone_TONE_BAD:         tui.ToneBad,
		packagesv1.Tone_TONE_DIM:         tui.ToneDim,
	}
})

// localTones maps in-process package reporter tones to UI output tones.
var localTones = sync.OnceValue(func() map[packages.Tone]tui.Tone {
	return map[packages.Tone]tui.Tone{
		packages.TonePlain: tui.TonePlain,
		packages.ToneStep:  tui.ToneStep,
		packages.ToneGood:  tui.ToneGood,
		packages.ToneWarn:  tui.ToneWarn,
		packages.ToneBad:   tui.ToneBad,
		packages.ToneDim:   tui.ToneDim,
	}
})

// Terminal returns terminal dimensions for a job page. Call on the UI loop before starting the job.
func Terminal(kit *tui.Kit) *packagesv1.Terminal {
	width, _ := kit.WM.Size()
	return &packagesv1.Terminal{Live: true, Width: int32(width)}
}

// Follow streams package service events to out until completion and returns the outcome.
func Follow(out tui.Output, s Stream) tui.Outcome {
	defer s.Close()
	ended := false
	outcome := tui.Stream(s.Receive, func(event *packagesv1.Event, outcome *tui.Outcome) {
		switch kind := event.GetKind().(type) {
		case *packagesv1.Event_Line:
			out.Line(kind.Line.GetText(), streamTones()[kind.Line.GetTone()])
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
		outcome.Err = errors.New("Server closed the stream before reporting a final status.")
	}
	return outcome
}

// output adapts tui.Output to packages.Reporter.
type output struct {
	out   tui.Output
	width int
}

func (o output) Line(text string, tone packages.Tone) { o.out.Line(text, localTones()[tone]) }

func (o output) Status(text string) { o.out.Status(text) }

func (o output) Terminal() (bool, int) { return true, o.width }

// Local runs an in-process package job and writes its output to out.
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

// job runs a streaming package RPC on a job page and refreshes the program list afterward.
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

// install installs the named programs, or all required and default programs when names is empty.
func (p *page) install(title string, names ...string) tea.Cmd {
	return p.job(title, func(t *packagesv1.Terminal) (Stream, error) {
		return p.service.Install(p.kit.Env.Ctx, &packagesv1.InstallRequest{Profile: p.profile, Terminal: t, Names: names})
	})
}
