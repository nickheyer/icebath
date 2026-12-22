package server

import (
	"context"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Request headers carrying the window's profile, ID, and unattended-mode flag.
const (
	ProfileHeader = "Icebath-Profile"
	WindowHeader  = "Icebath-Window"
	YoloHeader    = "Icebath-Yolo"
)

type (
	windowKey   struct{}
	windowIDKey struct{}
	ownKey      struct{}
	yoloKey     struct{}
)

// windowID validates hex window IDs safe for use in file names.
var windowID = lazyRegexp(`^[0-9a-f]{16,64}$`)

// windowed populates the request context with window metadata and fills an empty request profile field.
func windowed(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		info, ok := connect.CallInfoForServerContext(ctx)
		if !ok {
			return next(ctx, spec, stream)
		}
		ctx = context.WithValue(ctx, ownKey{}, info.PeerAddr == "")
		if id := strings.TrimSpace(info.RequestHeader().Get(WindowHeader)); windowID().MatchString(id) {
			ctx = context.WithValue(ctx, windowIDKey{}, id)
		}
		if info.RequestHeader().Get(YoloHeader) == "1" {
			ctx = context.WithValue(ctx, yoloKey{}, true)
		}
		profile := strings.TrimSpace(info.RequestHeader().Get(ProfileHeader))
		if profile == "" {
			return next(ctx, spec, stream)
		}
		return next(context.WithValue(ctx, windowKey{}, profile), spec, &profiled{ServerStream: stream, profile: profile})
	}
}

// WindowID returns the request's window ID, or empty if absent.
func WindowID(ctx context.Context) string {
	id, _ := ctx.Value(windowIDKey{}).(string)
	return id
}

// Own reports whether the request arrived over an in-process connection rather than the network.
func Own(ctx context.Context) bool {
	if own, ok := ctx.Value(ownKey{}).(bool); ok {
		return own
	}
	info, ok := connect.CallInfoForServerContext(ctx)
	return ok && info.PeerAddr == ""
}

// Yolo reports whether the calling window disables confirmation prompts. The yolo header is
// always ignored on connections from agent-spawned processes.
func Yolo(ctx context.Context) bool {
	if grant, ticketed := Granted(ctx); ticketed && grant.Agent {
		return false
	}
	on, _ := ctx.Value(yoloKey{}).(bool)
	return on
}

// profiled wraps a ServerStream to inject the window's profile into incoming messages with an empty profile field.
type profiled struct {
	connect.ServerStream
	profile string
}

func (p *profiled) Receive(msg any) error {
	if err := p.ServerStream.Receive(msg); err != nil {
		return err
	}
	if message, ok := msg.(proto.Message); ok {
		fill(message.ProtoReflect(), p.profile)
	}
	return nil
}

// fill sets a singular string "profile" field to profile if currently empty.
func fill(message protoreflect.Message, profile string) {
	field := message.Descriptor().Fields().ByName("profile")
	if field == nil || field.Kind() != protoreflect.StringKind || field.IsList() || field.IsMap() {
		return
	}
	if message.Get(field).String() == "" {
		message.Set(field, protoreflect.ValueOfString(profile))
	}
}

// Window returns the request's window profile, or empty if unset.
func Window(ctx context.Context) string {
	profile, _ := ctx.Value(windowKey{}).(string)
	return profile
}

// AttendPauseMost is the reconnect grace window for a client after a stream drops during a server restart or brief network outage.
const AttendPauseMost = 30 * time.Second

// windowGrace is how long a remote window stays marked live after its last stream closes (2x AttendPauseMost to allow reconnects).
const windowGrace = 2 * AttendPauseMost

// Windows tracks active client windows. In-process windows stay live for the process lifetime. Remote windows stay live while streaming or within windowGrace.
type Windows struct {
	// Serialize view changes through their Showing callbacks. Acquire before mu and release mu before calling registrants.
	viewMu sync.Mutex
	mu     sync.Mutex
	// Active stream counts per window ID.
	open map[string]int
	// In-process window IDs.
	own map[string]bool
	// Disconnect grace timers per window ID.
	leaving map[string]*time.Timer
	gone    []func(id string)
	// What each window declared, the sessions it shows and its presence records.
	clients map[string]*client
	// Told the ID of an expired window that had declared a device it had not withdrawn.
	withdrawn func(id string)
	// Returns the registrants following which window shows or submits in each session.
	attenders func() []Attender
	// When a window of another process last connected or left, zero before the first
	seen time.Time
}

func newWindows() *Windows {
	return &Windows{open: map[string]int{}, own: map[string]bool{}, leaving: map[string]*time.Timer{}, clients: map[string]*client{}}
}

// Live reports whether the window is currently connected or within its disconnect grace period.
func (w *Windows) Live(id string) bool {
	if id == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.own[id] || w.open[id] > 0 || w.leaving[id] != nil
}

// Streaming reports whether the window holds a stream to the server right now: one in this process, or one with an open stream. A
// window in its reconnect grace is not streaming.
func (w *Windows) Streaming(id string) bool {
	if id == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.own[id] || w.open[id] > 0
}

// Attached returns how many windows of other processes hold a stream to this server or may still reconnect within their grace, and when
// one last connected or left. In-process windows are not counted, so a server's own window does not hold it awake.
func (w *Windows) Attached() (int, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	attached := len(w.leaving)
	for id, n := range w.open {
		if n > 0 && !w.own[id] {
			attached++
		}
	}
	return attached, w.seen
}

// Attaching reports whether a ticket was minted and not yet redeemed, or redeemed within TicketLife while its client finishes attaching.
func (s *Server) Attaching() bool {
	tickets := s.tickets.Load()
	return tickets != nil && tickets.Outstanding()
}

// OnGone registers a callback invoked with the ID of each expired window.
func (w *Windows) OnGone(fn func(id string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gone = append(w.gone, fn)
}

// Attend increments the active stream count for window id and returns a function to release it. Set own for in-process windows.
func (w *Windows) Attend(id string, own bool) (leave func()) {
	if id == "" {
		return func() {}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if own {
		w.own[id] = true
	}
	if !w.own[id] {
		w.seen = time.Now()
	}
	if timer := w.leaving[id]; timer != nil {
		timer.Stop()
		delete(w.leaving, id)
	}
	w.open[id]++
	var once sync.Once
	return func() { once.Do(func() { w.leave(id) }) }
}

// leave decrements the stream count for id and starts the grace timer when a remote window has no remaining streams.
func (w *Windows) leave(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open[id]--; w.open[id] > 0 {
		return
	}
	delete(w.open, id)
	if w.own[id] {
		return
	}
	w.seen = time.Now()
	var timer *time.Timer
	timer = time.AfterFunc(windowGrace, func() { w.expire(id, func() *time.Timer { return timer }) })
	w.leaving[id] = timer
}

// expire notifies OnGone listeners if no stream reconnected and the grace timer was not superseded.
func (w *Windows) expire(id string, mine func() *time.Timer) {
	w.mu.Lock()
	if w.open[id] > 0 || w.leaving[id] != mine() {
		w.mu.Unlock()
		return
	}
	delete(w.leaving, id)
	gone := w.clients[id]
	delete(w.clients, id)
	told := append([]func(string){}, w.gone...)
	withdrawn := w.withdrawn
	w.mu.Unlock()
	for _, fn := range told {
		fn(id)
	}
	if withdrawn != nil && gone != nil && gone.device != nil && !gone.device.Off() {
		withdrawn(id)
	}
}
