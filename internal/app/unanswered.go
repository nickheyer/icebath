package app

import (
	"time"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// askAgainScreen identifies the screen with the key that retries every call that the server did not answer in time
const askAgainScreen = "ask_again"

// RequestWait returns how long the window waits for its server to answer a request, from the Request timeout setting. Zero removes the limit
func (a *App) RequestWait() time.Duration {
	return a.config.GetDuration(appconfig.RequestWait)
}

// Unanswered asks the user whether to retry a call that the server did not answer in time. A warning shows the call, the wait and the key
// that retries the call. Unanswered returns false when the user does not press that key while the warning is on screen, or when the window
// closes. It also returns false at once for a call made before the window runs or with no window at all
func (a *App) Unanswered(timed *calls.TimedOut) bool {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit == nil || kit.Env.Send == nil {
		return false
	}
	answer := make(chan bool, 1)
	a.asking.Lock()
	a.asked = append(a.asked, answer)
	a.asking.Unlock()
	defer a.unask(answer)
	// The Said text warns that a call that changes something may have taken effect already, so the user decides on a retry with that
	// knowledge
	text := timed.Said()
	if key := kit.Env.Keys.Reach("open." + askAgainScreen); key != "" {
		text += " Press " + key + " to retry."
	}
	// A separate goroutine sends the warning to the UI loop because Send blocks until the loop takes the message. A call made on that loop
	// then waits only for its answer
	go kit.Apply(func() tea.Cmd { return kit.WM.Toast(text, wm.Warn, calls.Offered) })
	timer := time.NewTimer(calls.Offered)
	defer timer.Stop()
	select {
	case again := <-answer:
		return again
	case <-timer.C:
	case <-kit.Env.Ctx.Done():
	}
	return false
}

// unask removes the answer channel for one call from the calls that wait on the user
func (a *App) unask(answer chan bool) {
	a.asking.Lock()
	defer a.asking.Unlock()
	for i, waiting := range a.asked {
		if waiting == answer {
			a.asked = append(a.asked[:i], a.asked[i+1:]...)
			return
		}
	}
}

// unanswered reports whether a call waits for the user to choose a retry
func (a *App) unanswered() bool {
	a.asking.Lock()
	defer a.asking.Unlock()
	return len(a.asked) > 0
}

// askAgain answers yes to every call that waits on the user, so each call retries
func (a *App) askAgain() {
	a.asking.Lock()
	defer a.asking.Unlock()
	for _, answer := range a.asked {
		select {
		case answer <- true:
		default:
		}
	}
	a.asked = nil
}

// againScreen returns the screen with the key that retries the calls that the server did not answer in time. The screen is ready while a
// call waits on the user
func (a *App) againScreen() tui.Screen {
	return tui.Screen{ID: askAgainScreen, Title: "Ask again", Short: "Retry the timed-out server request",
		Actions: []keys.Action{keys.Leading("", "open."+askAgainScreen, "ask again", "Retry the timed-out server request", "W")},
		Ready:   func(*tui.Kit) bool { return a.unanswered() },
		Open: func(*tui.Kit, string) tea.Cmd {
			a.askAgain()
			return nil
		}}
}
