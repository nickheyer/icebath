package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// Canonical server-to-client request kinds.
const (
	RequestApproval    = "approval"
	RequestBrowserCode = "browser_code"
	RequestClarify     = "clarify"
	RequestDoctor      = "doctor"
	RequestSecret      = "secret"
	RequestStatus      = "status"
	RequestSudo        = "sudo"
)

// CapabilitiesMost is the limit on entries in handled_requests or client_features.
const CapabilitiesMost = 64

// coreRequestKinds lists all built-in server-to-client request kinds in sorted order.
var coreRequestKinds = []string{
	RequestApproval,
	RequestBrowserCode,
	RequestClarify,
	RequestDoctor,
	RequestSecret,
	RequestStatus,
	RequestSudo,
}

// CoreRequestKinds returns the built-in server-to-client request kinds in sorted order.
func CoreRequestKinds() []string {
	return slices.Clone(coreRequestKinds)
}

// Client names a connecting client. Attribution only: it grants nothing.
type Client struct {
	Name, Version, Kind string
}

var (
	clientName    = lazyRegexp(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	clientVersion = lazyRegexp(`^[!-~]{1,64}$`)
	deviceID      = lazyRegexp(`^[A-Za-z0-9_-]{8,64}$`)
	capabilityKey = lazyRegexp(`^[a-z][a-z0-9_.-]{0,63}$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// CapabilityProblem explains why name is not a valid capability key, or returns "".
func CapabilityProblem(name string) string {
	if !capabilityKey().MatchString(name) {
		return `must be 1-64 characters of a-z, 0-9, "_", "." or "-", starting with a lowercase letter`
	}
	return ""
}

// capabilityListProblem explains why items is not a valid capability list for field, or returns "".
func capabilityListProblem(field string, items []string) string {
	if len(items) > CapabilitiesMost {
		return fmt.Sprintf("%s allows at most %d entries", field, CapabilitiesMost)
	}
	for _, item := range items {
		if problem := CapabilityProblem(item); problem != "" {
			return field + " entry " + problem
		}
	}
	return ""
}

// ClientProblem says why c is not a client label, or returns "".
func ClientProblem(c Client) string {
	switch {
	case !clientName().MatchString(c.Name):
		return `name must be 1-64 characters of a-z, 0-9, ".", "_" or "-", starting with a letter or digit`
	case c.Version != "" && !clientVersion().MatchString(c.Version):
		return "version must be 1-64 printable ASCII characters without spaces"
	case utf8.RuneCountInString(c.Kind) > 32:
		return "kind must be a string of 1-32 characters"
	}
	return ""
}

// Fit returns the label nearest c that ClientProblem passes, for a client that would rather be listed under a close name than have its
// whole declaration refused. The name is lowercased, each run of characters a name cannot hold becomes one "-", and a name with nothing
// left is "client". The version keeps its printable ASCII characters, and a kind that is too long is dropped.
func (c Client) Fit() Client {
	var name strings.Builder
	for _, r := range strings.ToLower(c.Name) {
		kept := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		switch {
		case name.Len() == 64:
		case kept || name.Len() > 0 && (r == '.' || r == '_'):
			name.WriteRune(r)
		case name.Len() > 0 && !strings.HasSuffix(name.String(), "-"):
			name.WriteByte('-')
		}
	}
	c.Name = cmp.Or(strings.TrimRight(name.String(), "-"), "client")
	version := strings.Map(func(r rune) rune {
		if r < '!' || r > '~' {
			return -1
		}
		return r
	}, c.Version)
	c.Version = version[:min(len(version), 64)]
	if utf8.RuneCountInString(c.Kind) > 32 {
		c.Kind = ""
	}
	return c
}

// Device is the user's own computer that a desktop client on another machine offers for execution.
type Device struct {
	ID string
	// ask, always or off. Off carries only ID, so the server learns the device was turned off and nothing about the computer.
	Mode                                                 string
	OS, OSVersion, Arch, Hostname, Username, Home, Shell string
	ShellAvailable                                       bool
	Cwd, TempDir                                         string
	ComputerUse                                          bool
	AppVersion                                           string
}

// Off reports whether the declaration withdraws the device.
func (d Device) Off() bool {
	return d.Mode == "off"
}

// DeviceBridge is the feature a server names in capability negotiation when it takes a declared device and serves its requests. A client
// declares its computer only to a server that names it.
const DeviceBridge = "device_bridge"

// deviceProblem says why d is not a device declaration, or returns "".
func deviceProblem(d Device) string {
	if !deviceID().MatchString(d.ID) {
		return "device_id must be 8-64 characters of A-Z, a-z, 0-9, \"_\" or \"-\""
	}
	switch d.Mode {
	case "off":
		if d != (Device{ID: d.ID, Mode: d.Mode}) {
			return "an off device carries only its device_id"
		}
		return ""
	case "ask", "always":
	default:
		return `mode must be "ask", "always" or "off"`
	}
	if !slices.Contains([]string{"windows", "macos", "linux"}, d.OS) {
		return `os must be "windows", "macos" or "linux"`
	}
	for _, text := range []string{d.OSVersion, d.Hostname, d.Username, d.Home, d.Shell, d.Cwd, d.TempDir} {
		if utf8.RuneCountInString(text) > 512 {
			return "device text fields are at most 512 characters"
		}
	}
	if utf8.RuneCountInString(d.Arch) > 32 || utf8.RuneCountInString(d.AppVersion) > 64 {
		return "arch is at most 32 characters and app_version at most 64"
	}
	return ""
}

// Declaration is what a client declares about itself. A nil or empty field keeps the window's prior declaration.
type Declaration struct {
	ServerRequests  *bool
	DesktopLocal    *bool
	Client          *Client
	Device          *Device
	HandledRequests []string
	ClientFeatures  []string
}

// Declared answers a declaration.
type Declared struct {
	// Server-to-client request kinds and named features this server offers, sorted.
	Requests, Features []string
	// The window's Activity reports are kept.
	ClientActivity bool
	// The desktop_local declaration counted for this window.
	DesktopLocal bool
	// Server-to-client request kinds both offered by this server and handled by this window, sorted.
	NegotiatedRequests []string
}

// RefusedDeclaration is a malformed declaration. Nothing in it took effect.
type RefusedDeclaration struct {
	Problem string
}

func (r *RefusedDeclaration) Error() string {
	return "The client declaration was refused: " + strings.TrimSuffix(r.Problem, ".") + "."
}

// Offers names what a registrant adds to capability negotiation.
type Offers struct {
	// Features are named behaviors this server enforces or accepts, such as per_session_exclusive_submit.
	Features []string
	// Requests are server-to-client request kinds the registrant may send, such as approval or clarify.
	Requests []string
}

// Offerer is implemented by registrants that add features or request kinds to capability negotiation.
type Offerer interface {
	Offers() Offers
}

// DeviceTaker is implemented by registrants that execute on a device a window declared. It is told every declaration, with nil when
// the window is gone.
type DeviceTaker interface {
	// DeviceDeclared tells the registrant the window's device, which is off when withdrawn, or nil when the window closed.
	DeviceDeclared(window string, device *Device)
}

// LocalDesktop is implemented by registrants that react when this machine's desktop app connects, such as first-run onboarding.
type LocalDesktop interface {
	// DesktopConnected tells the registrant a window proved it is the desktop app on this machine.
	DesktopConnected(ctx context.Context, window string)
}

// CapabilityObserver is implemented by registrants that react when a window's handled request kinds change.
type CapabilityObserver interface {
	// CapabilitiesChanged notifies the registrant that window's effective handled request kinds changed.
	CapabilitiesChanged(window string)
}

// offered collects every registrant's offers, sorted and without duplicates.
func (s *Server) offered() Offers {
	var all Offers
	for _, registrant := range s.registrants {
		if offerer, ok := registrant.(Offerer); ok {
			offers := offerer.Offers()
			all.Features = append(all.Features, offers.Features...)
			all.Requests = append(all.Requests, offers.Requests...)
		}
	}
	slices.Sort(all.Features)
	slices.Sort(all.Requests)
	return Offers{Features: slices.Compact(all.Features), Requests: slices.Compact(all.Requests)}
}

// Capabilities reports what this server offers the calling window.
func (s *Server) Capabilities(ctx context.Context) Declared {
	offers := s.offered()
	window := WindowID(ctx)
	return Declared{
		Requests:           offers.Requests,
		Features:           offers.Features,
		ClientActivity:     window != "",
		DesktopLocal:       s.Windows.DesktopLocal(window),
		NegotiatedRequests: s.Windows.negotiated(window, offers.Requests),
	}
}

// Declare records the calling window's declaration and answers what this server may send it. A malformed client, device, or capability
// declaration refuses the whole call before anything takes effect. An in-process window never takes a desktop identity or a device.
// desktop_local counts only on a connection that redeemed a host-scoped local interactive ticket.
func (s *Server) Declare(ctx context.Context, d Declaration) (Declared, error) {
	if d.Client != nil {
		if problem := ClientProblem(*d.Client); problem != "" {
			return Declared{}, &RefusedDeclaration{Problem: "client " + problem}
		}
	}
	if d.Device != nil {
		if problem := deviceProblem(*d.Device); problem != "" {
			return Declared{}, &RefusedDeclaration{Problem: problem}
		}
	}
	if d.ServerRequests != nil && !*d.ServerRequests && len(d.HandledRequests) > 0 {
		return Declared{}, &RefusedDeclaration{Problem: "Handled requests cannot be set when server requests are disabled."}
	}
	if problem := capabilityListProblem("handled_requests", d.HandledRequests); problem != "" {
		return Declared{}, &RefusedDeclaration{Problem: problem}
	}
	if problem := capabilityListProblem("client_features", d.ClientFeatures); problem != "" {
		return Declared{}, &RefusedDeclaration{Problem: problem}
	}
	window := WindowID(ctx)
	if window == "" {
		return s.Capabilities(ctx), nil
	}
	remote := !Own(ctx)
	grant, granted := Granted(ctx)
	// Only a local, host-scoped interactive ticket can claim desktop_local, and agent processes cannot declare capabilities or devices.
	native := Here(ctx)
	if granted && grant.Agent {
		d.ServerRequests, d.HandledRequests, d.ClientFeatures, d.Device = nil, nil, nil, nil
	}
	var device *Device
	turnedLocal := false
	requestsChanged := false
	s.Windows.with(window, func(c *client) {
		if d.Client != nil {
			label := *d.Client
			// A kind that is not one of surface.Kinds is dropped rather than refused.
			if !surface.IsKind(label.Kind) {
				label.Kind = ""
			}
			c.label, c.labeled = label, true
		}
		before := c.handledRequests()
		switch {
		case len(d.HandledRequests) > 0:
			c.declaredRequests = true
			c.answersAll = false
			c.handled = make(map[string]bool, len(d.HandledRequests))
			for _, kind := range d.HandledRequests {
				c.handled[kind] = true
			}
		case d.ServerRequests != nil:
			c.declaredRequests = true
			c.answersAll = *d.ServerRequests
			c.handled = nil
		}
		requestsChanged = !slices.Equal(before, c.handledRequests())
		if len(d.ClientFeatures) > 0 {
			c.features = make(map[string]bool, len(d.ClientFeatures))
			for _, feature := range d.ClientFeatures {
				c.features[feature] = true
			}
		}
		if d.Device != nil && remote {
			kept := *d.Device
			c.device, device = &kept, &kept
		}
		if d.DesktopLocal != nil && remote {
			was := c.desktop
			c.desktop = *d.DesktopLocal && native
			turnedLocal = c.desktop && !was
		}
	})
	for _, registrant := range s.registrants {
		if taker, ok := registrant.(DeviceTaker); ok && device != nil {
			taker.DeviceDeclared(window, device)
		}
		if desktop, ok := registrant.(LocalDesktop); ok && turnedLocal {
			desktop.DesktopConnected(ctx, window)
		}
		if observer, ok := registrant.(CapabilityObserver); ok && requestsChanged {
			observer.CapabilitiesChanged(window)
		}
	}
	if turnedLocal {
		log.Debug().Str("window", window).Msg("The desktop app on this machine connected")
	}
	return s.Capabilities(ctx), nil
}

// answersKind reports whether c handles server-to-client requests for kind.
func (c *client) answersKind(kind string) bool {
	if c == nil || kind == "" {
		return false
	}
	if c.handled != nil {
		return c.handled[kind]
	}
	return c.answersAll && slices.Contains(coreRequestKinds, kind)
}

// handledRequests returns the sorted effective request kinds c handles, or nil when empty.
func (c *client) handledRequests() []string {
	if c == nil {
		return nil
	}
	if c.handled != nil {
		return slices.Sorted(maps.Keys(c.handled))
	}
	if c.answersAll {
		return slices.Clone(coreRequestKinds)
	}
	return nil
}

// negotiated returns the offered request kinds that window handles, preserving offered order.
func (w *Windows) negotiated(window string, offered []string) []string {
	if w == nil || window == "" || len(offered) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	if c == nil {
		return nil
	}
	var out []string
	for _, kind := range offered {
		if c.answersKind(kind) {
			out = append(out, kind)
		}
	}
	return out
}

// Answers reports whether the window declared that it handles at least one server-to-client request kind.
func (w *Windows) Answers(window string) bool {
	if w == nil || window == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c != nil && (c.answersAll || len(c.handled) > 0)
}

// AnswersKind reports whether the window handles server-to-client requests for kind.
func (w *Windows) AnswersKind(window, kind string) bool {
	if w == nil || window == "" || kind == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.clients[window].answersKind(kind)
}

// Accepts reports whether window may be sent server-to-client requests of kind. A window that declared which requests it handles
// accepts only those kinds. A caller that declared nothing accepts every kind, because it asks for a kind by opening that kind's
// stream.
func (w *Windows) Accepts(window, kind string) bool {
	if w == nil || window == "" {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c == nil || !c.declaredRequests || c.answersKind(kind)
}

// DeclaredRequests reports whether the window made an explicit request-handling declaration.
func (w *Windows) DeclaredRequests(window string) bool {
	if w == nil || window == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c != nil && c.declaredRequests
}

// HandledRequests returns the sorted server-to-client request kinds the window effectively handles.
func (w *Windows) HandledRequests(window string) []string {
	if w == nil || window == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.clients[window].handledRequests()
}

// ClientFeatures returns the sorted client capabilities the window declared.
func (w *Windows) ClientFeatures(window string) []string {
	if w == nil || window == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	if c == nil || len(c.features) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(c.features))
}

// HasFeature reports whether the window declared feature in its client capabilities.
func (w *Windows) HasFeature(window, feature string) bool {
	if w == nil || window == "" || feature == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c != nil && c.features[feature]
}

// Label returns the client label the window declared, or false when it declared none.
func (w *Windows) Label(window string) (Client, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := w.clients[window]; c != nil && c.labeled {
		return c.label, true
	}
	return Client{}, false
}

// Device returns the device the window declared, or false when it declared none. A withdrawn device is returned with mode off.
func (w *Windows) Device(window string) (Device, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := w.clients[window]; c != nil && c.device != nil {
		return *c.device, true
	}
	return Device{}, false
}

// DesktopLocal reports whether the window proved it is the desktop app on this machine.
func (w *Windows) DesktopLocal(window string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c != nil && c.desktop
}
