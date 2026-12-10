package cards

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Loading is the text shown while view content loads; lists display it beside a spinner.
const Loading = "Loading..."

// SpinEvery is the interval between spinner animation frames.
const SpinEvery = 100 * time.Millisecond

// SpinFrame returns the current spinner frame index for an animation started at since.
func SpinFrame(since time.Time) int { return int(time.Since(since) / SpinEvery) }

// Spinning formats text preceded by the current spinner frame, or plain dim text when the theme omits spinner frames.
func Spinning(text string, since time.Time, t theme.Theme) string {
	if text == Loading {
		text = lang.T(Loading)
	}
	spinner := render.Spinner(SpinFrame(since), t)
	if spinner == "" {
		return render.Dim(text, t)
	}
	return render.Cool(spinner, t) + " " + render.Dim(text, t)
}

// LoadingView renders a centered loading spinner and localized loading label in a w by h viewport.
func LoadingView(w, h int, since time.Time, t theme.Theme) string {
	return placed(w, h, Spinning(Loading, since, t))
}

// EmptyView renders centered, dimmed empty-state text in a w by h viewport.
func EmptyView(w, h int, text string, t theme.Theme) string {
	return placed(w, h, render.Dim(text, t))
}
