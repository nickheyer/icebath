package tui

import (
	"image/color"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// How long a terminal may take to answer the color of its background before the window goes by what else tells it, alpha's second; twice
// that over SSH, where the answer crosses the network
const (
	answerWait       = time.Second
	answerWaitRemote = 2 * time.Second
)

// How the window learns whether the terminal's background is light or dark: the answer of the terminal settles it, a report of its light
// or dark look too. While neither came, a pure black answer waits on the foreground, and once the wait ran out what else tells it decides
// until the terminal answers
type background struct {
	settled bool
	black   bool
	// Count of the questions asked, so the wait of one a later question overtook ends for nothing
	asked int
	// What the window was told of this terminal's background the run before, light, dark or empty, and how what it learns is kept for the
	// next run, nil for not at all
	before   string
	remember func(dark bool)
}

// Asks the terminal the color of its background, also through tmux or screen where one stands between, and waits for its answer; what
// else tells the light or dark of it decides once the wait runs out unanswered
func (k *Kit) askLook() tea.Cmd {
	k.background.asked++
	asked := k.background.asked
	wait := answerWait
	if remote() {
		wait = answerWaitRemote
	}
	cmds := []tea.Cmd{tea.Raw(ansi.RequestBackgroundColor)}
	if terminal := tty.Identify(os.Getenv); terminal.Tmux || terminal.Screen {
		cmds = append(cmds, tea.Raw(terminal.Wrap(ansi.RequestBackgroundColor)))
	}
	cmds = append(cmds, After(k.Env.Ctx, wait, func() tea.Cmd {
		if asked != k.background.asked || k.background.settled {
			return nil
		}
		return k.unanswered()
	}))
	return tea.Batch(cmds...)
}

// Whether the app runs over SSH, where the desktop around it is another computer's
func remote() bool { return tty.Identify(os.Getenv).Remote }

// Takes the color the terminal answered of its background or, after a pure black one, of its foreground: a background settles the light or
// dark of it, except pure black, as a see-through profile answers, which asks the foreground to tell. A dark foreground then stands for a
// light background. An answer that names no color is let go of
func (k *Kit) answered(c color.Color, foreground bool) tea.Cmd {
	light, ok := theme.Lit(c)
	switch {
	case !ok:
		return nil
	case foreground:
		if !k.background.black || k.background.settled {
			return nil
		}
		return k.settle(light)
	case theme.Black(c):
		k.background.black = true
		return tea.Raw(ansi.RequestForegroundColor)
	}
	k.background.black = false
	return k.settle(!light)
}

// Takes the terminal's light or dark as settled and wears for it, keeping it for the next run
func (k *Kit) settle(dark bool) tea.Cmd {
	k.background.settled = true
	if k.background.remember != nil {
		remember := k.background.remember
		go remember(dark)
	}
	return k.heard(dark)
}

// Takes an answer of a color as the terminal sent it, whole
func (k *Kit) colorAnswer(msg tty.ColorAnswerMsg) tea.Cmd {
	c, _ := theme.ColorAnswered(msg.Reply)
	return k.answered(c, msg.Foreground)
}

// Takes the terminal's report of its light or dark look, which it sends as the look changes: it settles the light or dark of the
// background, and the color of the background is asked again, as a look changing changes it
func (k *Kit) reported(dark bool) tea.Cmd {
	return tea.Batch(k.settle(dark), k.askLook())
}

// What tells the light or dark of the background where the terminal did not answer in time, off the UI loop: COLORFGBG, then the look of
// the desktop around the app where the app runs on it, then what the run before was told of this terminal, then Terminal of macOS being
// light as it comes. Nothing changes where none tells
func (k *Kit) unanswered() tea.Cmd {
	before := k.background.before
	return Async(func() func() tea.Cmd {
		light, ok := theme.FromColorFGBG(os.Getenv("COLORFGBG"))
		if !ok && !remote() {
			light, ok = theme.SystemLight(k.Env.Ctx)
		}
		if !ok && before != "" {
			light, ok = before == LookLight, true
		}
		if !ok && os.Getenv("TERM_PROGRAM") == "Apple_Terminal" {
			light, ok = true, true
		}
		if !ok {
			return nil
		}
		return func() tea.Cmd {
			if k.background.settled {
				return nil
			}
			return k.heard(!light)
		}
	})
}
