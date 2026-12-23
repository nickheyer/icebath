package bridge

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Name is the bound terminal backend whose commands run on the user's computer. The terminal.backend setting never offers it.
const Name = "device"

// Longest chain of delegated sessions followed to the session that holds a device.
const parentsMost = 16

// sessionKey names one session of one profile: one process serves many profiles, and two profiles' sessions never share a route.
type sessionKey struct {
	profile, session string
}

// client is what the bridge keeps about one window.
type client struct {
	// Last device the window declared, nil before any.
	device *server.Device
	// The window's open Serve stream, or nil.
	serving *Serving
	// Sessions the window shows right now, with their open view counts.
	views map[sessionKey]int
}

// idle reports whether the record holds nothing worth keeping.
func (c *client) idle() bool {
	return c.device == nil && c.serving == nil && len(c.views) == 0
}

// servingFor returns the active Serve stream on c for deviceID, or nil when c does not currently serve deviceID.
func (c *client) servingFor(deviceID string) *Serving {
	if c == nil || c.serving == nil || c.device == nil || c.device.Off() || c.device.ID != deviceID || c.serving.device != deviceID {
		return nil
	}
	if c.serving.closing() {
		return nil
	}
	return c.serving
}

// Bridge keeps the user's own computer behind each session: the sticky device a client window offered, the grants its client minted, and
// the requests that cross the window's Serve stream.
//
// A window that reaches this server from another machine may declare the computer it runs on. Each session then has a sticky device:
// the device and window of the device-declaring window that showed the session while it had none, or that acted in it last. It changes
// only when that window declares again or the user acts in the session from another computer's window; merely viewing never takes it.
// A window of the same computer takes it over across a reconnect, keeping its grants. A window that goes away does not drop it, so a
// scheduled or notified turn still builds the same tools and prompt, and a device="user" call fails with the not-connected error until
// the client is back. A device turned off does not drop it either: the route is withdrawn and its fingerprint stays, so the schema and prompt stay and a
// call is refused at once; the same device declaring again on any window takes it back with no grants. A session that had no device when
// the setting went off never gets one.
type Bridge struct {
	terminal *terminal.Terminal

	mu sync.Mutex
	// Sticky device of each session.
	routes map[sessionKey]*Route
	// What each window declared, serves and shows.
	clients map[string]*client
	// Route each bound environment talks to, by profile and environment key.
	envs map[sessionKey]*Route
	// Parent of each delegated session, whose device a delegated call reaches.
	parents map[sessionKey]string
}

// New returns an empty bridge running commands through term.
func New(term *terminal.Terminal) *Bridge {
	return &Bridge{terminal: term, routes: map[sessionKey]*Route{}, clients: map[string]*client{}, envs: map[sessionKey]*Route{},
		parents: map[sessionKey]string{}}
}

// clientLocked returns the window's record, creating it. Caller holds b.mu.
func (b *Bridge) clientLocked(window string) *client {
	c := b.clients[window]
	if c == nil {
		c = &client{views: map[sessionKey]int{}}
		b.clients[window] = c
	}
	return c
}

// tidyLocked drops the window's record once it holds nothing. Caller holds b.mu.
func (b *Bridge) tidyLocked(window string) {
	if c := b.clients[window]; c != nil && c.idle() {
		delete(b.clients, window)
	}
}

// fallbackWindowLocked finds another connected window actively serving deviceID that can reach key.profile, preferring one currently
// showing key. Caller holds b.mu.
func (b *Bridge) fallbackWindowLocked(deviceID string, key sessionKey) string {
	windows := slices.Sorted(maps.Keys(b.clients))
	for _, requireView := range []bool{true, false} {
		for _, win := range windows {
			c := b.clients[win]
			if requireView && c.views[key] <= 0 {
				continue
			}
			s := c.servingFor(deviceID)
			if s != nil && server.Reaches(s.ctx, key.profile) {
				return win
			}
		}
	}
	return ""
}

// rebindRoutesFromLocked moves any route bound to window onto a fallback window when window no longer serves that route's device.
// Caller holds b.mu.
func (b *Bridge) rebindRoutesFromLocked(window string) {
	for key, route := range b.routes {
		if route.withdrawn || route.window != window {
			continue
		}
		if b.clients[window].servingFor(route.device.ID) != nil {
			continue
		}
		if alt := b.fallbackWindowLocked(route.device.ID, key); alt != "" {
			route.window = alt
		}
	}
}

// Declared applies a window's device declaration: nil when the window is gone, off when the user turned execution off. Every session
// whose sticky device is this window or this device moves to the new declaration, and a device turned on adopts the sessions the window
// shows that have no device yet. The window's Serve stream ends when the window is gone, turned execution off or declared another
// device, since only a window that declared the device with execution on may serve it.
func (b *Bridge) Declared(window string, device *server.Device) {
	if window == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if device == nil {
		if c := b.clients[window]; c != nil {
			if c.serving != nil {
				c.serving.close()
			}
			delete(b.clients, window)
		}
		b.rebindRoutesFromLocked(window)
		return
	}
	declared := *device
	c := b.clientLocked(window)
	c.device = &declared
	off := declared.Off()
	if c.serving != nil && (off || c.serving.device != declared.ID) {
		c.serving.close()
	}
	for key, route := range b.routes {
		mine := route.window == window
		same := route.device.ID == declared.ID
		switch {
		case off && (mine || same):
			// Off on that computer, from whichever of its windows.
			route.withdrawLocked()
		case off || !(mine || same && route.withdrawn):
		case same:
			route.redeclareLocked(declared, window, true)
			// The client forgets its grants when the setting changes.
			route.grants.drop("")
		default:
			b.routes[key] = newRoute(b, key, declared, window)
		}
	}
	if off {
		return
	}
	for key := range c.views {
		if b.routes[key] == nil {
			b.routes[key] = newRoute(b, key, declared, window)
		}
	}
}

// Showing records that window started or stopped showing session of profile. A window that starts showing a session offers it its
// device, which the session takes when it has none or has the same device: merely viewing a session never takes it from another computer.
func (b *Bridge) Showing(window, profile, session string, on bool) {
	if window == "" || session == "" {
		return
	}
	key := sessionKey{profile: profile, session: session}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !on {
		if c := b.clients[window]; c != nil {
			if c.views[key]--; c.views[key] <= 0 {
				delete(c.views, key)
			}
			b.tidyLocked(window)
		}
		b.rebindRoutesFromLocked(window)
		return
	}
	b.clientLocked(window).views[key]++
	b.noteLocked(window, key, false)
}

// Acted records the user's own hand on window acting in session of profile, such as a submit, which makes the window's device the
// session's device.
func (b *Bridge) Acted(window, profile, session string) {
	if window == "" || session == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.noteLocked(window, sessionKey{profile: profile, session: session}, true)
}

// noteLocked makes the window's device the session's sticky device. A window that declared nothing changes nothing, a device turned off
// never reaches a session that did not have it, and only acting in a session (take) moves it from another computer's device. Caller
// holds b.mu.
func (b *Bridge) noteLocked(window string, key sessionKey, take bool) {
	c := b.clients[window]
	if c == nil || c.device == nil {
		return
	}
	device := *c.device
	if route := b.routes[key]; route != nil && route.device.ID == device.ID {
		if device.Off() {
			// The window came back with execution off: the session keeps the device, withdrawn.
			if take || b.clients[route.window] == nil {
				route.window = window
			}
			route.withdrawLocked()
			return
		}
		canServe := c.servingFor(device.ID) != nil
		curServing := route.servingLocked() != nil
		curGone := b.clients[route.window] == nil
		rebind := route.withdrawn || (take && (canServe || !curServing)) || (!curServing && (canServe || curGone))
		// A window of the same device keeps the session's grants unless the device was off.
		route.redeclareLocked(device, window, rebind)
		return
	}
	if device.Off() || b.routes[key] != nil && !take {
		return
	}
	b.routes[key] = newRoute(b, key, device, window)
}

// Release lets closed or deleted sessions of profile go of their devices. A device environment still cached for one refuses at once.
func (b *Bridge) Release(profile string, sessions ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, session := range sessions {
		key := sessionKey{profile: profile, session: session}
		delete(b.parents, key)
		route := b.routes[key]
		if route == nil {
			continue
		}
		delete(b.routes, key)
		route.withdrawLocked()
		for env, bound := range b.envs {
			if bound == route {
				delete(b.envs, env)
			}
		}
	}
}

// Leave lets the sessions go of their devices once the background commands they left running there were stopped. The commands go
// first, under the standing grant the route still holds: a route that was let go carries nothing, so a kill after it would leave them
// running on the user's computer.
func (b *Bridge) Leave(ctx context.Context, profile string, sessions ...string) {
	ctx = context.WithoutCancel(ctx)
	for _, session := range sessions {
		if killed := b.terminal.Jobs.ReleaseOn(ctx, session, Name); killed > 0 {
			log.Info().Str("session", session).Int("processes", killed).Msg("Stopped background commands on the user's computer")
		}
	}
	b.Release(profile, sessions...)
}

// Moved carries a session's device and parent links to the session its history continues in after compaction.
func (b *Bridge) Moved(profile, from, to string) {
	if from == "" || to == "" || from == to {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	old, next := sessionKey{profile: profile, session: from}, sessionKey{profile: profile, session: to}
	if parent, ok := b.parents[old]; ok {
		b.parents[next] = parent
		delete(b.parents, old)
	}
	for child, parent := range b.parents {
		if child.profile == profile && parent == from {
			b.parents[child] = to
		}
	}
	route := b.routes[old]
	if route == nil {
		return
	}
	delete(b.routes, old)
	if existing := b.routes[next]; existing != nil && existing != route {
		existing.withdrawLocked()
		for env, bound := range b.envs {
			if bound == existing {
				b.envs[env] = route
			}
		}
	}
	route.key = next
	b.routes[next] = route
}

// route returns the route a call of session reaches: its own, else the one of the session it was delegated from. A non-empty parent
// records the delegation first.
func (b *Bridge) route(profile, session, parent string) *Route {
	b.mu.Lock()
	defer b.mu.Unlock()
	if parent != "" && parent != session {
		b.parents[sessionKey{profile: profile, session: session}] = parent
	}
	seen := map[string]bool{}
	for range parentsMost {
		key := sessionKey{profile: profile, session: session}
		if route := b.routes[key]; route != nil {
			return route
		}
		seen[session] = true
		next, ok := b.parents[key]
		if !ok || seen[next] {
			return nil
		}
		session = next
	}
	return nil
}

// Device returns the user's computer session's tools can act on, or nil. parent names the session a delegated session runs for, whose
// device it reaches. A hosted profile never gets one: its tools act only inside its own sandbox.
func (b *Bridge) Device(cfg *config.Config, session, parent string) *prompt.Device {
	if cfg == nil || session == "" || tools.HostedProfile(cfg) {
		return nil
	}
	route := b.route(cfg.Profile(), session, parent)
	if route == nil {
		return nil
	}
	d := route.Device()
	return &prompt.Device{ID: d.ID, OS: d.OS, OSVersion: d.OSVersion, Arch: d.Arch, Hostname: d.Hostname, Username: d.Username, Home: d.Home,
		Shell: d.Shell, ShellAvailable: d.ShellAvailable, Cwd: d.Cwd, ComputerUse: d.ComputerUse, Host: b.host(cfg)}
}

// host names the machine the agent's own tools act on: this computer's OS for a backend on this computer, else where the configured
// backend runs.
func (b *Bridge) host(cfg *config.Config) string {
	backend, err := b.terminal.Configured(cfg)
	if err != nil || !backend.Remote && !backend.Container {
		return terminal.Host()
	}
	return cmp.Or(backend.Where, "the "+cmp.Or(backend.Title, backend.Name)+" command environment")
}

// bindEnv records that the bound environment key of profile talks to route.
func (b *Bridge) bindEnv(profile, key string, route *Route) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.envs[sessionKey{profile: profile, session: key}] = route
}

// EnvRoute returns the route the bound environment key of profile talks to, or nil when no device call registered it.
func (b *Bridge) EnvRoute(profile, key string) *Route {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.envs[sessionKey{profile: profile, session: key}]
}
