package tui

import (
	"cmp"
	"os"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// What happened in a window that may deserve the user's attention: a reply ended, a reply failed, or the agent waits on the user for
// an approval or an answer
const (
	ReplyDone   = "done"
	ReplyFailed = "failed"
	WaitsOnYou  = "waiting"
)

// Attention is an event that Weigh judges for the user's attention: its kind, whether the bell for its kind is on, whether the user
// stopped the reply, and the desktop notification text: the session title with text that looks like a secret masked, one line, and the
// session, its working folder and its project for Warp
type Attention struct {
	Kind    string
	Bell    bool
	Stopped bool
	Title   string
	Body    string
	Session string
	Folder  string
	Project string
	// Took is how long the reply ran, and After is the minimum reply length that rings the bell. When After is zero, every reply rings
	// the bell. A wait on the user rings the bell regardless of both durations
	Took, After time.Duration
	// Typing reports whether the user is typing in the window where the event happened: the window is frontmost, the terminal has the
	// focus, and its prompt changed a moment ago
	Typing bool
}

// Heed is the Weigh verdict for an event: whether the terminal bell rings, and whether a desktop notification goes out
type Heed struct {
	Bell, Notify bool
}

// Weigh is the single rule for what deserves the user's attention. A reply that the user stopped gets nothing, and so does any event
// while the user types in its window. The bell rings when its setting for the kind is on, and for a reply that ended or failed only after
// the reply ran at least as long as the bell setting asks. A notification goes out when Notifications covers the kind, the terminal shows
// notifications and the user is not looking at the terminal, as far as the terminal reports its focus. A terminal that does not report
// focus gets every notification, because the focus is unknown there
func Weigh(a Attention, notify string, ignores, blurred, reported bool) Heed {
	if a.Stopped || a.Typing {
		return Heed{}
	}
	long := a.Kind == WaitsOnYou || a.Took >= a.After
	covered := notify == display.NotifyAll || notify == display.NotifyWaiting && a.Kind == WaitsOnYou
	return Heed{Bell: a.Bell && long, Notify: covered && !ignores && (blurred || !reported)}
}

// Attend alerts the user to an event according to Weigh, through the kit writer to the terminal: the bell, then the notification in the
// terminal's own format, wrapped for tmux or screen when one of them runs in between
func (k *Kit) Attend(a Attention) tea.Cmd {
	terminal := k.Notifier()
	heed := Weigh(a, cmp.Or(k.notify, display.NotifyAll), terminal.Ignores(), k.WM.Blurred(), k.WM.FocusReported())
	sequence := ""
	if heed.Bell {
		sequence = "\a"
	}
	if heed.Notify {
		k.notes++
		event := "stop"
		if a.Kind == WaitsOnYou {
			event = "permission_request"
		}
		sequence += terminal.Sequence(tty.Note{Title: a.Title, Body: a.Body, Event: event, Session: a.Session, Folder: a.Folder,
			Project: a.Project, ID: "icebath-" + strconv.Itoa(k.notes)})
	}
	if sequence == "" {
		return nil
	}
	return tea.Raw(sequence)
}

// Notifying sets the desktop notification mode from the Notifications setting: off, waiting or all
func (k *Kit) Notifying(mode string) { k.notify = mode }

// Notifier returns the notifier for the terminal that runs this window, read once from the process environment
func (k *Kit) Notifier() tty.Notifier {
	if k.notifying == nil {
		terminal := tty.NotifierOf(os.Getenv)
		k.notifying = &terminal
	}
	return *k.notifying
}
