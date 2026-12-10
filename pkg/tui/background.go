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

// answerWait and answerWaitRemote bound how long to wait for the terminal background color query before falling back.
const (
	answerWait       = time.Second
	answerWaitRemote = 2 * time.Second
)

// background tracks terminal light/dark detection from color queries, mode reports, and fallback signals.
// A pure black background reply defers to the foreground color; fallback signals apply after answerWait until a query or report arrives.
type background struct {
	settled bool
	black   bool
	// asked tracks the latest color query generation so stale timeouts are ignored.
	asked int
	// before is the cached background mode (LookLight, LookDark, or empty) from the previous run; remember persists updates if non-nil.
	before   string
	remember func(dark bool)
}

// askLook queries the terminal background color (wrapping for tmux or screen if active) and schedules fallback detection on timeout.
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

// remote reports whether the session runs over SSH.
func remote() bool { return tty.Identify(os.Getenv).Remote }

// answered processes a terminal background or foreground color reply to determine light or dark mode.
// A pure black background queries the foreground color instead because translucent terminals often report black.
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

// settle records the detected dark/light state, persists it asynchronously, and updates the theme if needed.
func (k *Kit) settle(dark bool) tea.Cmd {
	k.background.settled = true
	if k.background.remember != nil {
		remember := k.background.remember
		go remember(dark)
	}
	return k.heard(dark)
}

// colorAnswer parses a raw terminal color reply and passes it to answered.
func (k *Kit) colorAnswer(msg tty.ColorAnswerMsg) tea.Cmd {
	c, _ := theme.ColorAnswered(msg.Reply)
	return k.answered(c, msg.Foreground)
}

// reported handles a terminal color scheme notification and re-queries the background color.
func (k *Kit) reported(dark bool) tea.Cmd {
	return tea.Batch(k.settle(dark), k.askLook())
}

// unanswered runs off the UI loop when a color query times out.
// It checks COLORFGBG, local desktop settings, the cached previous mode, and Apple Terminal defaults.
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
