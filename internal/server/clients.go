package server

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// Client names a connecting client. Attribution only: it grants nothing.
type Client struct {
	Name, Version, Kind string
}

// clientKinds lists the client kinds this server keeps on a label; another kind is dropped rather than refused.
var clientKinds = []string{"desktop", "webapp", "tui", "mobile", "cli"}

var (
	clientName    = lazyRegexp(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	clientVersion = lazyRegexp(`^[!-~]{1,64}$`)
	deviceID      = lazyRegexp(`^[A-Za-z0-9_-]{8,64}$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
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

// Declaration is what a client declares about itself. A nil field was not sent and keeps the window's last declaration.
type Declaration struct {
	ServerRequests *bool
	DesktopLocal   *bool
	Client         *Client
	Device         *Device
}

// Declared answers a declaration.
type Declared struct {
	// Server-to-client request kinds and named features this server offers, sorted.
	Requests, Features []string
	// The window's Activity reports are kept.
	ClientActivity bool
	// The desktop_local declaration counted for this window.
	DesktopLocal bool
}

// RefusedDeclaration is a malformed declaration. Nothing in it took effect.
type RefusedDeclaration struct {
	Problem string
}

func (r *RefusedDeclaration) Error() string {
	return "The client declaration was refused: " + r.Problem + "."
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
	return Declared{Requests: offers.Requests, Features: offers.Features, ClientActivity: WindowID(ctx) != "",
		DesktopLocal: s.Windows.DesktopLocal(WindowID(ctx))}
}

// Declare records the calling window's declaration and answers what this server may send it. A malformed client or device refuses
// the whole call before anything takes effect. An in-process window never takes a desktop identity or a device. desktop_local counts
// only on a connection that redeemed a ticket minted over this machine's private control channel.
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
	window := WindowID(ctx)
	if window == "" {
		return s.Capabilities(ctx), nil
	}
	remote := !Own(ctx)
	grant, granted := Granted(ctx)
	// Agent processes cannot act as desktop apps or answer server window requests.
	native := granted && grant.Purpose == PurposeInteractive && !grant.Agent
	if granted && grant.Agent {
		d.ServerRequests, d.Device = nil, nil
	}
	var device *Device
	turnedLocal := false
	s.Windows.with(window, func(c *client) {
		if d.Client != nil {
			label := *d.Client
			if !slices.Contains(clientKinds, label.Kind) {
				label.Kind = ""
			}
			c.label, c.labeled = label, true
		}
		if d.ServerRequests != nil {
			c.answers = *d.ServerRequests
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
	}
	if turnedLocal {
		log.Debug().Str("window", window).Msg("The desktop app on this machine connected")
	}
	return s.Capabilities(ctx), nil
}

// Answers reports whether the window declared that it answers server-to-client requests. A window that never said so is treated as a
// client older than such requests, and each request for it fails fast instead of stalling until its deadline.
func (w *Windows) Answers(window string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c != nil && c.answers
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
