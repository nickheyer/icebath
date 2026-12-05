package cards

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Loading is the text that a view shows while its content loads. A list with exactly this Empty text shows it beside a spinner that turns
// until its rows arrive, so a loading view never sits still or blank.
const Loading = "Loading..."

// SpinEvery is the time that a spinner shows each frame.
const SpinEvery = 100 * time.Millisecond

// SpinFrame returns the current frame for a spinner that began to turn at since. A loading page returns it as its motion's frame, so the
// page draws again as the spinner turns.
func SpinFrame(since time.Time) int { return int(time.Since(since) / SpinEvery) }

// Spinning returns the text after the current spinner frame, for a spinner that began to turn at since, and only the text in a theme
// without spinner frames. The kit's Loading text shows in the window's language.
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

// LoadingView returns a whole view, w by h, that waits beside a spinner the way a list waits for its rows: the spinner and the loading
// word centered in the view. A card from another package shows it while it reads its content, so every card waits alike.
func LoadingView(w, h int, since time.Time, t theme.Theme) string {
	return placed(w, h, Spinning(Loading, since, t))
}

// EmptyView returns a whole view, w by h, with a static text centered and dim the way a list shows its empty text. A card from another
// package shows its empty or failed text with it, so every card says it alike.
func EmptyView(w, h int, text string, t theme.Theme) string {
	return placed(w, h, render.Dim(text, t))
}
