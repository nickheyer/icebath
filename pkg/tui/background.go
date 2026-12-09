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

// answerWait is how long the terminal has to report its background color before the window falls back to other signals.
// answerWaitRemote doubles that wait over SSH, where the answer crosses the network.
const (
	answerWait       = time.Second
	answerWaitRemote = 2 * time.Second
)

// background tracks how the window learns whether the terminal background is light or dark. A background color answer settles the
// question, and so does a light or dark mode report from the terminal. Until either arrives, a pure black answer defers to the foreground
// color, and after the wait runs out the fallback signals decide until the terminal answers.
type background struct {
	settled bool
	black   bool
	// asked counts the questions sent to the terminal, so the timer for an earlier question does nothing once a later question was sent.
	asked int
	// before is the background look that the previous run recorded for this terminal: LookLight, LookDark or empty. remember saves what
	// this run learns for the next run, and it is nil when nothing should be saved.
	before   string
	remember func(dark bool)
}

// askLook asks the terminal for its background color, also through tmux or screen when either sits in between, and waits for the
// answer. When the wait runs out without an answer, the fallback signals in unanswered decide. The wait is longer over SSH.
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

// remote reports whether the app runs over SSH, where the surrounding desktop belongs to another computer.
func remote() bool { return tty.Identify(os.Getenv).Remote }

// answered takes the background color that the terminal reported or, after a pure black background, its foreground color. A background
// color settles whether the background is light or dark, except pure black, which a translucent terminal profile also reports, so a pure
// black answer asks for the foreground color instead. A dark foreground then means a light background. An answer without a usable color
// changes nothing.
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

// settle marks the background as known, saves it for the next run in a goroutine, and applies the matching style when it differs.
func (k *Kit) settle(dark bool) tea.Cmd {
	k.background.settled = true
	if k.background.remember != nil {
		remember := k.background.remember
		go remember(dark)
	}
	return k.heard(dark)
}

// colorAnswer parses the raw color reply from the terminal and passes the color to answered.
func (k *Kit) colorAnswer(msg tty.ColorAnswerMsg) tea.Cmd {
	c, _ := theme.ColorAnswered(msg.Reply)
	return k.answered(c, msg.Foreground)
}

// reported takes a light or dark mode report, which the terminal sends when its mode changes. The report settles the background, and the
// kit asks for the background color again because a mode change also changes that color.
func (k *Kit) reported(dark bool) tea.Cmd {
	return tea.Batch(k.settle(dark), k.askLook())
}

// unanswered decides whether the background is light or dark when the terminal did not answer in time, and does that work off the UI
// loop. It tries COLORFGBG, then the desktop light or dark setting when the app runs locally, then the look that the previous run
// recorded for this terminal, and then a light background for the macOS Terminal app. When no signal decides, the style stays unchanged.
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
