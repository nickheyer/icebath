package server

import (
	"context"
	"regexp"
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
var windowID = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// windowed populates the request context with window metadata and fills an empty request profile field.
func windowed(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		info, ok := connect.CallInfoForServerContext(ctx)
		if !ok {
			return next(ctx, spec, stream)
		}
		if info.PeerAddr == "" {
			ctx = context.WithValue(ctx, ownKey{}, true)
		}
		if id := strings.TrimSpace(info.RequestHeader().Get(WindowHeader)); windowID.MatchString(id) {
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
	own, _ := ctx.Value(ownKey{}).(bool)
	return own
}

// Yolo reports whether the request's window runs sessions without confirmation prompts.
func Yolo(ctx context.Context) bool {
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

// Remote reports whether the request arrived from another process over the network.
func Remote(ctx context.Context) bool {
	return !Own(ctx)
}

// AttendPauseMost is the reconnect grace window for a client after a stream drops during a server restart or brief network outage.
const AttendPauseMost = 30 * time.Second

// windowGrace is how long a remote window stays marked live after its last stream closes (2x AttendPauseMost to allow reconnects).
const windowGrace = 2 * AttendPauseMost

// Windows tracks active client windows. In-process windows stay live for the process lifetime. Remote windows stay live while streaming or within windowGrace.
type Windows struct {
	mu sync.Mutex
	// Active stream counts per window ID.
	open map[string]int
	// In-process window IDs.
	own map[string]bool
	// Disconnect grace timers per window ID.
	leaving map[string]*time.Timer
	gone    []func(id string)
}

func newWindows() *Windows {
	return &Windows{open: map[string]int{}, own: map[string]bool{}, leaving: map[string]*time.Timer{}}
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
	told := append([]func(string){}, w.gone...)
	w.mu.Unlock()
	for _, fn := range told {
		fn(id)
	}
}
