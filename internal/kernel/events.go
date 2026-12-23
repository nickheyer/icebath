package kernel

import (
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// Kinds of Event.
const (
	// EventNotice is a startup or runtime warning for Profile, or for the whole server when Profile is empty: a setting that could not
	// be read, a profile that could not open, an earlier server whose exit went wrong. The server keeps it as a notice for its clients
	// as well. Dropped counts the notices dropped before this one because the program received events too slowly.
	EventNotice = "notice"
	// EventPublished says the server publishes its settings folder: the other clients of this computer reach it at Address.
	EventPublished = "published"
	// EventUnshared says the server serves only the clients of this program, and Text says why. PID names the process that holds the
	// folder when one does. While that process closes or does not answer, the server waits for it to exit and publishes the folder then
	// (EventClaimed).
	EventUnshared = "unshared"
	// EventClaimed says the process that held the settings folder is gone, so the server publishes the folder now at Address.
	EventClaimed = "claimed"
	// EventYielded says an icebath server, process PID, started for the settings folder and took it over. New clients of this computer
	// attach to that server, while this one keeps serving its own sessions and the clients already attached to it. When that server
	// stops, this one publishes the folder again (EventHosting).
	EventYielded = "yielded"
	// EventHosting says the server that took the settings folder over stopped, so this server publishes the folder again at Address.
	EventHosting = "hosting"
	// EventUpdate reports an update of icebath on this computer: a newer Version found, an update another process runs, an update that
	// finished or failed. Restart is set when the update finished and the program restarts to run the new version.
	EventUpdate = "update"
	// EventShed asks the program to release the memory it can, because the process approaches its memory limit. All is set at the last
	// threshold, past which the server stops. Embedding.Shed has been called by then.
	EventShed = "shed"
	// EventStopped is the last event: the server stopped. Err says why when the server ended itself or its teardown failed, and nil
	// after a stop the program asked for. Restart is set when the server stopped so that the program starts it again.
	EventStopped = "stopped"
)

// Event is something an embedded server tells the program that runs it: a notice, a change of its place in the settings folder, an
// update, memory pressure or its stop. Events arrive in the order they happened, one at a time, from one goroutine.
type Event struct {
	// Kind is one of the Event kinds
	Kind string
	// Profile the event concerns, empty for the whole server
	Profile string
	// Text says what happened in a sentence a program can show
	Text string
	// Address the server publishes the settings folder at, on EventPublished, EventClaimed and EventHosting
	Address string
	// PID of the other process the event names: the server that took the folder over, or the process that holds it
	PID int
	// Version of icebath an EventUpdate names
	Version string
	// Restart is set when the program starts again: to run a new version on EventUpdate, or to start the server again on EventStopped
	Restart bool
	// All is set on EventShed at the last memory threshold
	All bool
	// Err is why the server stopped on EventStopped, nil after a stop the program asked for
	Err error
	// Dropped counts the notices dropped before an EventNotice because the program received events too slowly
	Dropped int
}

// noticesWaiting bounds the notices that wait for a program that receives events slowly. A notice past it drops the oldest notice that
// waits, while every other event waits however long the program takes.
const noticesWaiting = 256

// outbox delivers the events of an embedded server to its program in order from one goroutine, so a program that receives them slowly
// never holds the server up.
type outbox struct {
	to func(Event)
	mu sync.Mutex
	// waiting holds the events not delivered yet, oldest first, and notices counts the notices among them
	waiting []Event
	notices int
	// dropped counts the notices dropped since the last notice delivered
	dropped int
	// shut is set once the last event was posted, after which every post is refused
	shut bool
	// wake tells the delivering goroutine that an event waits, and done is closed once it delivered the last one
	wake chan struct{}
	done chan struct{}
}

// newOutbox returns an outbox that delivers to to. With no receiver it delivers nothing and starts no goroutine.
func newOutbox(to func(Event)) *outbox {
	o := &outbox{to: to, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if to == nil {
		o.shut = true
		close(o.done)
		return o
	}
	go o.deliver()
	return o
}

// post queues event for delivery. A notice that finds noticesWaiting notices waiting drops the oldest of them.
func (o *outbox) post(event Event) {
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.shut {
		o.mu.Unlock()
		return
	}
	if event.Kind == EventNotice {
		if o.notices == noticesWaiting {
			oldest := slices.IndexFunc(o.waiting, func(waits Event) bool { return waits.Kind == EventNotice })
			o.waiting = slices.Delete(o.waiting, oldest, oldest+1)
			o.notices--
			o.dropped++
		}
		o.notices++
	}
	o.waiting = append(o.waiting, event)
	o.mu.Unlock()
	o.poke()
}

// notice posts a warning the server told for profile, in the words its clients read it in.
func (o *outbox) notice(profile, text string) {
	if text = said(text); text != "" {
		o.post(Event{Kind: EventNotice, Profile: profile, Text: text})
	}
}

// last posts the final event and refuses every later one. The delivering goroutine ends once it delivered what waits.
func (o *outbox) last(event Event) {
	if o == nil {
		return
	}
	o.post(event)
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

// deliver hands the waiting events to the program one at a time, oldest first, until the last one was delivered.
func (o *outbox) deliver() {
	defer close(o.done)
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
		o.waiting[0] = Event{}
		o.waiting = o.waiting[1:]
		if event.Kind == EventNotice {
			o.notices--
			event.Dropped, o.dropped = o.dropped, 0
		}
		o.mu.Unlock()
		o.to(event)
	}
}

// said returns text as a program may show it: trimmed, and without escape sequences, control characters or hidden tag characters.
func said(text string) string {
	return strings.TrimSpace(safetext.StripTags(safetext.SanitizeDisplay(text)))
}
