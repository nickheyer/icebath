package icebath

import (
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/kernel"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// EventKind says what an Event reports.
type EventKind string

// The events an embedded server tells the program that runs it (ServerOptions.Events).
const (
	// EventNotice is a startup or runtime warning for Profile, or for the whole server when Profile is empty: a setting that could not
	// be read, a profile that could not open, an earlier server that ended badly. The server keeps it as a notice for its clients as
	// well. Dropped counts the notices dropped before this one because the program received events too slowly.
	EventNotice EventKind = kernel.EventNotice
	// EventPublished says the server publishes its settings folder: the other clients on this computer reach it at Address.
	EventPublished EventKind = kernel.EventPublished
	// EventUnshared says the server serves only the clients in this program, and Text says why. PID is the process that holds the folder
	// when one does. While that process closes or does not answer, the server waits for it to exit and publishes the folder then
	// (EventClaimed).
	EventUnshared EventKind = kernel.EventUnshared
	// EventClaimed says the process that held the settings folder is gone, so the server publishes the folder now at Address.
	EventClaimed EventKind = kernel.EventClaimed
	// EventYielded says an icebath server, process PID, started for the settings folder and took it over. New clients on this computer
	// attach to that server, while this one keeps serving its own sessions and the clients already attached to it. When that server
	// stops, this one publishes the folder again (EventHosting).
	EventYielded EventKind = kernel.EventYielded
	// EventHosting says the server that took the settings folder over stopped, so this server publishes the folder again at Address.
	EventHosting EventKind = kernel.EventHosting
	// EventUpdate reports an icebath update on this computer: a newer Version found, an update another process runs, an update that
	// finished or failed. Restart is set when the update finished and the program restarts to run the new version.
	EventUpdate EventKind = kernel.EventUpdate
	// EventShed asks the program to release the memory it can, because the process approaches its memory limit. All is set at the last
	// threshold, past which the server stops. ServerOptions.Shed has been called by then.
	EventShed EventKind = kernel.EventShed
	// EventStopped is the last event a server tells: it stopped. Err says why when the server ended itself or its teardown failed, and
	// is nil after a stop the program asked for. Restart is set when the server stopped so that the program starts it again.
	EventStopped EventKind = kernel.EventStopped
)

// The events a client tells the program that uses it (ClientOptions.Events).
const (
	// EventJoined says the client reaches a server now, the first time and after every move: Reach says which server and for which
	// profile, and Text says it in a sentence. Calls made from now on go to that server. The streams the program kept open on the
	// server it left ended with Unavailable, and the program opens them again and calls Hello to catch up.
	EventJoined EventKind = "joined"
	// EventFell says the client uses a fallback server for now in place of the server its profile saved, and Text says why: that server
	// did not answer, or work running on the fallback held the move. Reach.Fell and Reach.Why say the same. The client keeps asking the
	// saved server and reports EventAnswers once it answers.
	EventFell EventKind = "fell"
	// EventAnswers says the saved server the client fell back from answers again. Reach.Answers is set, and the program calls Move to go
	// back to it once the sessions it shows allow.
	EventAnswers EventKind = "answers"
	// EventHostLeft says the settings folder's server the client attached to stopped hosting the folder. Embedded is set when that
	// server ran inside a program, and Replaced when a standalone server took the folder over from it. A client made with Connect joins
	// the next host at once and reports EventJoined. A client made with Local closes Left, and the program connects again.
	EventHostLeft EventKind = "host_left"
	// EventRestarting says a session open waits for the settings folder's server to come back from a restart. It comes once per wait,
	// when ClientOptions.Restarting is called.
	EventRestarting EventKind = "restarting"
	// EventRefused says the server the client moved to refused its hello, so approvals, questions and the client's own checks reach the
	// window only once the program calls Hello again. Err says why.
	EventRefused EventKind = "refused"
	// EventProfile says the profile the window works in was renamed or deleted on the server, and Profile is the profile the window
	// works in now: the new name, or the profile the deletion falls back to. Reach.Profile says the same.
	EventProfile EventKind = "profile"
)

// Event is something a server or a client tells the program: a notice, a change in the server's place in its settings folder, an
// update, memory pressure, a stop, or where the client reaches a server now. Events arrive in the order they happened, one at a time,
// from one goroutine, and the receiver must return quickly.
type Event struct {
	// Kind says what happened
	Kind EventKind
	// Profile is the profile the event concerns, empty when it concerns the whole server
	Profile string
	// Text says what happened in a sentence a program can show
	Text string
	// Address is where the server publishes the settings folder, on EventPublished, EventClaimed and EventHosting
	Address string
	// PID is the other process the event is about: the server that took the folder over, or the process that holds it
	PID int
	// Version is the icebath version an EventUpdate is about
	Version string
	// Restart is set when the program starts again: to run a new version on EventUpdate, or to start the server again on EventStopped
	Restart bool
	// All is set on EventShed at the last memory threshold
	All bool
	// Err is why the server stopped on EventStopped and why the hello was refused on EventRefused
	Err error
	// Dropped counts the notices dropped before an EventNotice because the program received events too slowly
	Dropped int
	// Reach is where the client reaches a server, on every client event
	Reach Reach
	// Hello is the answer the server gave the client's hello, on EventJoined, nil when it refused the hello
	Hello *Hello
	// Embedded and Replaced describe the host that left, on EventHostLeft
	Embedded, Replaced bool
}

// served converts an event an embedded server posted to its public form.
func served(event kernel.Event) Event {
	return Event{Kind: EventKind(event.Kind), Profile: event.Profile, Text: event.Text, Address: event.Address, PID: event.PID,
		Version: event.Version, Restart: event.Restart, All: event.All, Err: event.Err, Dropped: event.Dropped}
}

// outbox delivers a client's events to its program in order from one goroutine, so a program that receives them slowly never holds the
// client up.
type outbox struct {
	to func(Event)
	mu sync.Mutex
	// waiting keeps the events not delivered yet, oldest first
	waiting []Event
	// shut is set once the client closed, after which every post is refused and the delivering goroutine delivers what waits and ends
	shut bool
	wake chan struct{}
}

// newOutbox returns an outbox for the receiver to. Without a receiver it delivers nothing and starts nothing.
func newOutbox(to func(Event)) *outbox {
	o := &outbox{to: to, wake: make(chan struct{}, 1)}
	if to == nil {
		o.shut = true
		return o
	}
	go o.deliver()
	return o
}

// post queues event for delivery, with its text in the form a program may show.
func (o *outbox) post(event Event) {
	event.Text = plain(event.Text)
	o.mu.Lock()
	if o.shut {
		o.mu.Unlock()
		return
	}
	o.waiting = append(o.waiting, event)
	o.mu.Unlock()
	o.poke()
}

// end refuses every later event. The delivering goroutine delivers the events that wait, then ends. It never waits for the program,
// so a receiver may close the client.
func (o *outbox) end() {
	o.mu.Lock()
	o.shut = true
	o.mu.Unlock()
	o.poke()
}

// poke wakes the delivering goroutine without waiting for it.
func (o *outbox) poke() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// deliver gives the waiting events to the program one at a time, oldest first, until the client closed and nothing waits.
func (o *outbox) deliver() {
	for {
		o.mu.Lock()
		if len(o.waiting) == 0 {
			shut := o.shut
			o.mu.Unlock()
			if shut {
				return
			}
			<-o.wake
			continue
		}
		event := o.waiting[0]
		o.waiting = slices.Delete(o.waiting, 0, 1)
		o.mu.Unlock()
		o.to(event)
	}
}

// plain returns text in the form a program may show: trimmed, and without escape sequences, control characters or hidden tag
// characters.
func plain(text string) string {
	return strings.TrimSpace(safetext.StripTags(safetext.SanitizeDisplay(text)))
}
