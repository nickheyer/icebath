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

// Attention event kinds: a finished reply, a failed reply, or a pending user prompt.
const (
	ReplyDone   = "done"
	ReplyFailed = "failed"
	WaitsOnYou  = "waiting"
)

// Attention describes an event evaluated by Weigh for bell and notification alerts.
type Attention struct {
	Kind    string
	Bell    bool
	Stopped bool
	Title   string
	Body    string
	Session string
	Folder  string
	Project string
	// Took is the reply duration and After is the minimum duration required to ring the bell (zero rings on every reply). Waits always ring.
	Took, After time.Duration
	// Typing reports whether the user is actively typing in the focused event window.
	Typing bool
}

// Heed is the Weigh result specifying whether to ring the bell and send a desktop notification.
type Heed struct {
	Bell, Notify bool
}

// Weigh decides whether an attention event rings the bell or sends a notification.
// Stopped replies and events while typing are ignored; notifications require focus loss unless the terminal does not report focus.
func Weigh(a Attention, notify string, ignores, blurred, reported bool) Heed {
	if a.Stopped || a.Typing {
		return Heed{}
	}
	long := a.Kind == WaitsOnYou || a.Took >= a.After
	covered := notify == display.NotifyAll || notify == display.NotifyWaiting && a.Kind == WaitsOnYou
	return Heed{Bell: a.Bell && long, Notify: covered && !ignores && (blurred || !reported)}
}

// Attend rings the terminal bell and sends a desktop notification according to Weigh, wrapping for tmux or screen if active.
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

// Notifying sets the desktop notification mode (off, waiting, or all).
func (k *Kit) Notifying(mode string) { k.notify = mode }

// Notifier returns the terminal notifier, detected once from the process environment.
func (k *Kit) Notifier() tty.Notifier {
	if k.notifying == nil {
		terminal := tty.NotifierOf(os.Getenv)
		k.notifying = &terminal
	}
	return *k.notifying
}
