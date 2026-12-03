package cards

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// What a view says in place of what it shows while that is being read. A list whose Empty says exactly this shows it beside a spinner
// that turns until its rows come, so a view that reads what it shows never sits still or blank meanwhile
const Loading = "Loading..."

// Time each frame of a spinner shows
const SpinEvery = 100 * time.Millisecond

// Frame of a spinner that began to turn at the time, which a page hands as the frame of its motion while it reads what it shows, so it
// draws again as the spinner turns
func SpinFrame(since time.Time) int { return int(time.Since(since) / SpinEvery) }

// Words that say something is under way beside the spinner frame of the moment, the spinner having begun to turn at the time: the words
// alone in a theme without spinner frames. Loading is the kit's own word, said in the window's language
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
