package bridge

import (
	"context"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/server"
	devicev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1"
)

// Request limits and waits.
const (
	// A consent prompt waits for the user.
	authorizeWait = 10 * time.Minute
	releaseWait   = 10 * time.Second
	cancelWait    = 10 * time.Second
	// How long an exec's answer may come after its own timeout.
	execGrace = 30 * time.Second
	// Longest timeout one exec may ask for, in seconds.
	execMost = 86_400
	// A session grant the client gave no lifetime for lasts this long.
	sessionGrantLife = 12 * time.Hour
	// Longest lifetime a session grant is kept for here, in seconds.
	grantLongest = 7 * 24 * 60 * 60
	// Longest grant, tool name, tool call ID, reason and failure message the wire carries, in characters.
	grantMost   = 200
	toolMost    = 64
	callIDMost  = 200
	reasonMost  = 500
	summaryMost = 500
	detailMost  = 1_000_000
)

// Route is one session's user device: the window that offers it, the grants its client minted, and the requests that cross to it.
type Route struct {
	b *Bridge
	// Guarded by b.mu.
	key       sessionKey
	device    server.Device
	window    string
	withdrawn bool
	grants    grants
}

func newRoute(b *Bridge, key sessionKey, device server.Device, window string) *Route {
	return &Route{b: b, key: key, device: device, window: window}
}

// withdrawLocked keeps the device for the session while nothing may run on it, and forgets every grant. Caller holds b.mu.
func (r *Route) withdrawLocked() {
	r.withdrawn = true
	r.grants.drop("")
}

// redeclareLocked takes the same device declared again: a mode change, a window that came back, or on after off. Caller holds b.mu.
func (r *Route) redeclareLocked(device server.Device, window string, rebind bool) {
	if r.withdrawn {
		r.withdrawn = false
		r.grants.drop("")
		rebind = true
	}
	r.device = device
	if rebind {
		r.window = window
	}
}

// Device returns the device as its window declared it.
func (r *Route) Device() server.Device {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	return r.device
}

// Withdrawn reports whether the user turned execution off: the session keeps the device and nothing runs on it.
func (r *Route) Withdrawn() bool {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	return r.withdrawn
}

// Connected reports whether a request can reach the device now.
func (r *Route) Connected() bool {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	return r.servingLocked() != nil
}

// servingLocked returns the Serve stream requests reach the device through, falling back to another connected window serving the same
// device when r.window stopped serving. Caller holds b.mu.
func (r *Route) servingLocked() *Serving {
	if r.withdrawn {
		return nil
	}
	if s := r.b.clients[r.window].servingFor(r.device.ID); s != nil {
		return s
	}
	if alt := r.b.fallbackWindowLocked(r.device.ID, r.key); alt != "" {
		r.window = alt
		return r.b.clients[alt].servingFor(r.device.ID)
	}
	return nil
}

// ask sends one request to the device and waits up to wait for its answer. ctx ending withdraws it.
func (r *Route) ask(ctx context.Context, ask *devicev1.Ask, wait time.Duration) (*devicev1.Answer, *RequestError) {
	r.b.mu.Lock()
	serving := r.servingLocked()
	withdrawn := r.withdrawn
	device, key := r.device, r.key
	r.b.mu.Unlock()
	switch {
	case withdrawn:
		return nil, &RequestError{Message: "the user turned off execution on this computer"}
	case serving == nil:
		return nil, errNotConnected
	case !server.Reaches(serving.ctx, key.profile):
		// The window's connection may act for other profiles only; this session's requests never reach it.
		return nil, errNotConnected
	}
	ask.DeviceId, ask.Profile, ask.SessionId = device.ID, key.profile, key.session
	return serving.ask(ctx, ask, wait)
}

// grants are the grants a route holds past one tool call: the session's standing grant, reused until it expires or the client refuses
// it, and grants kept for background processes, whose output is read after the call that started them returned.
type grants struct {
	mu      sync.Mutex
	session string
	until   time.Time
	kept    []string
	// refused is set once the user declined a standing grant or let its consent prompt lapse. Work outside a call asks for none while
	// it is set, so a background command's polls never raise the prompt again. A grant that comes with a call clears it, and so does
	// the device declared again.
	refused bool
	// renewing serializes the asks for a standing grant, so every poll that needs one waits on the same prompt.
	renewing sync.Mutex
}

// sessionGrant returns the live session grant, or "".
func (g *grants) sessionGrant() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessionLocked()
}

func (g *grants) sessionLocked() string {
	if g.session != "" && !time.Now().Before(g.until) {
		g.session = ""
	}
	return g.session
}

// keepSession holds grant for later calls of the session for seconds, or the default lifetime when the client gave none.
func (g *grants) keepSession(grant string, seconds int64) {
	life := sessionGrantLife
	if seconds > 0 {
		// A lifetime past a week is the client's own business: the grant is asked for again after one.
		life = time.Duration(min(seconds, grantLongest)) * time.Second
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.session, g.until, g.refused = grant, time.Now().Add(life), false
}

// keepForBackground holds grant for work a background process left behind its call.
func (g *grants) keepForBackground(grant string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refused = false
	for _, kept := range g.kept {
		if kept == grant {
			return
		}
	}
	g.kept = append(g.kept, grant)
}

// refuse records that the user declined a standing grant or let its consent prompt lapse.
func (g *grants) refuse() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refused = true
}

// declined reports whether the user declined a standing grant since the last grant the route was given.
func (g *grants) declined() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refused
}

// standing returns a grant for work outside any tool call, such as a background process's output poll, or "".
func (g *grants) standing() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if session := g.sessionLocked(); session != "" {
		return session
	}
	if len(g.kept) > 0 {
		return g.kept[len(g.kept)-1]
	}
	return ""
}

// drop forgets grant, which the client refused, or every grant when grant is "".
func (g *grants) drop(grant string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if grant == "" || g.session == grant {
		g.session = ""
	}
	if grant == "" {
		g.kept, g.refused = nil, false
		return
	}
	kept := g.kept[:0]
	for _, k := range g.kept {
		if k != grant {
			kept = append(kept, k)
		}
	}
	g.kept = kept
}

// callGrant is the grant one device="user" tool call carries on each exec. A goroutine the call started keeps its context after the
// call ended, so the call marks itself ended and later work runs on the route's standing grant instead.
type callGrant struct {
	mu     sync.Mutex
	grant  string
	active bool
	// Asks the client once more for this call after it refused the grant as unknown, or nil once used.
	again func(ctx context.Context) string
}

// current returns the call's grant while the call runs, or "".
func (c *callGrant) current() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active {
		return ""
	}
	return c.grant
}

// end marks the call over.
func (c *callGrant) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = false
}

// reauthorize asks once for a fresh grant after the client refused the call's grant as unknown, as after a client restart. The consent
// prompt is withdrawn when ctx ends.
func (c *callGrant) reauthorize(ctx context.Context) string {
	c.mu.Lock()
	again := c.again
	c.again = nil
	active := c.active
	c.mu.Unlock()
	if again == nil || !active {
		return ""
	}
	fresh := again(ctx)
	if fresh != "" {
		c.mu.Lock()
		c.grant = fresh
		c.mu.Unlock()
	}
	return fresh
}

// binding pins a device="user" call to the user's computer: every terminal environment the call acquires is the bound device
// environment key, and every exec carries the call's grant.
type binding struct {
	profile string
	// Bound environment key: one environment per device and session.
	key   string
	route *Route
	call  *callGrant
}

type bindingKey struct{}

func withBinding(ctx context.Context, b *binding) context.Context {
	return context.WithValue(ctx, bindingKey{}, b)
}

func bindingOf(ctx context.Context) *binding {
	b, _ := ctx.Value(bindingKey{}).(*binding)
	return b
}

// Binding returns the bound environment key a call of profile made under ctx runs in, or false outside a device="user" call.
func Binding(ctx context.Context, profile string) (string, bool) {
	b := bindingOf(ctx)
	if b == nil || b.profile != profile {
		return "", false
	}
	return b.key, true
}
