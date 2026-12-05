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

// Request headers carrying the window's profile, its id, and whether its sessions run without asking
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

// Shape of a window id: hex digits, so it can name a file
var windowID = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// Puts the window's profile, id, own-connection flag and yolo flag in the request context, and fills an empty profile field of a request
// with the window's profile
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

// Id of the window a request came from, empty when it names none
func WindowID(ctx context.Context) string {
	id, _ := ctx.Value(windowIDKey{}).(string)
	return id
}

// Whether the request came through this process's own connection rather than over the network
func Own(ctx context.Context) bool {
	own, _ := ctx.Value(ownKey{}).(bool)
	return own
}

// Whether the window the request came from runs its sessions without asking
func Yolo(ctx context.Context) bool {
	on, _ := ctx.Value(yoloKey{}).(bool)
	return on
}

// Stream of a request of a window, whose messages that name no profile take the window's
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

// Sets the message's own field named profile, when it is one text and empty, to the profile
func fill(message protoreflect.Message, profile string) {
	field := message.Descriptor().Fields().ByName("profile")
	if field == nil || field.Kind() != protoreflect.StringKind || field.IsList() || field.IsMap() {
		return
	}
	if message.Get(field).String() == "" {
		message.Set(field, protoreflect.ValueOfString(profile))
	}
}

// Profile the window a request came from is on, empty for a caller that names none
func Window(ctx context.Context) string {
	profile, _ := ctx.Value(windowKey{}).(string)
	return profile
}

// Whether the request came over the network from another process
func Remote(ctx context.Context) bool {
	return !Own(ctx)
}

// AttendPauseMost is the pause limit for a window that opens its attending stream again after the stream broke, such as while its server
// restarts or its network drops for a moment.
const AttendPauseMost = 30 * time.Second

// windowGrace is how long another process's window stays live after its last stream closed. It is twice the pause limit a window keeps to
// before it attends again (AttendPauseMost), so a terminal that is still connected and opens its stream again is never taken for gone.
const windowGrace = 2 * AttendPauseMost

// Windows are the windows connected to this server. A window is live while one of its streams is open. Another process's window stays
// live for windowGrace after that, and this process's own window stays live while the process runs.
type Windows struct {
	mu sync.Mutex
	// Open streams per window id
	open map[string]int
	// Windows of this process
	own map[string]bool
	// Grace timers per window id
	leaving map[string]*time.Timer
	gone    []func(id string)
}

func newWindows() *Windows {
	return &Windows{open: map[string]int{}, own: map[string]bool{}, leaving: map[string]*time.Timer{}}
}

// Whether the window is live
func (w *Windows) Live(id string) bool {
	if id == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.own[id] || w.open[id] > 0 || w.leaving[id] != nil
}

// Calls fn with the id of each window that goes away
func (w *Windows) OnGone(fn func(id string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gone = append(w.gone, fn)
}

// Counts an open stream of the window until the returned leave is called. Own marks a window of this process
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

// Counts a closed stream. When another process's window has none left, its grace timer starts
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

// Reports the window gone unless a stream came back or a newer timer replaced this one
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
