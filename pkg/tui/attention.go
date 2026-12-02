package tui

import (
	"cmp"
	"os"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// What happened in a window that may deserve the person's attention: a reply ended, a reply failed, or the agent waits on the person for
// an approval or an answer
const (
	ReplyDone   = "done"
	ReplyFailed = "failed"
	WaitsOnYou  = "waiting"
)

// Values of Notifications: none, only as the agent waits on the person, or as a reply ends too
const (
	NotifyOff     = "off"
	NotifyWaiting = "waiting"
	NotifyAll     = "all"
)

// Something that happened, as the one rule of what deserves the person's attention weighs it: its kind, whether the bell of its kind is on,
// whether the person stopped the reply themselves, and what a notification of the desktop says of it: the title of the session with what
// looks like a secret masked, one line, and for Warp the session and the folder and project it works in
type Attention struct {
	Kind    string
	Bell    bool
	Stopped bool
	Title   string
	Body    string
	Session string
	Folder  string
	Project string
	// How long the reply that ended ran, and the shortest whose end rings the bell, 0 for every one; a wait on the person rings whatever
	// they are
	Took, After time.Duration
	// The person is typing in the window it happened in: it is in front, the terminal has the focus, and its prompt changed a moment ago
	Typing bool
}

// What the one rule says of something that happened: whether the terminal's bell rings, and whether a notification of the desktop goes
type Heed struct {
	Bell, Notify bool
}

// The one rule of what deserves the person's attention: nothing for a reply the person stopped, nor while they type in the window it
// happened in; the bell where its setting for the kind says so, for a reply that ended or failed only once it ran at least as long as the
// bell asks; a notification where Notifications covers the kind, the terminal shows them, and the person is not looking at the terminal,
// as far as it reports its focus, a terminal that reports none told every time since it can't be known
func Weigh(a Attention, notify string, ignores, blurred, reported bool) Heed {
	if a.Stopped || a.Typing {
		return Heed{}
	}
	long := a.Kind == WaitsOnYou || a.Took >= a.After
	covered := notify == NotifyAll || notify == NotifyWaiting && a.Kind == WaitsOnYou
	return Heed{Bell: a.Bell && long, Notify: covered && !ignores && (blurred || !reported)}
}

// Tells the person of what happened as Weigh says, through the kit's writer to the terminal: the bell, then the notification in the form
// the terminal takes it, wrapped for tmux or screen where one stands between
func (k *Kit) Attend(a Attention) tea.Cmd {
	terminal := k.Notifier()
	heed := Weigh(a, cmp.Or(k.notify, NotifyAll), terminal.Ignores(), k.WM.Blurred(), k.WM.FocusReported())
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

// Sets what sends a notification of the desktop, as Notifications says: off, waiting or all
func (k *Kit) Notifying(mode string) { k.notify = mode }

// The terminal this window runs in as its notifications go, read off the environment of the process once
func (k *Kit) Notifier() tty.Notifier {
	if k.notifying == nil {
		terminal := tty.NotifierOf(os.Getenv)
		k.notifying = &terminal
	}
	return *k.notifying
}
