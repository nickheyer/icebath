package icebath

import (
	"cmp"
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/install"
	packagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
)

// driverWait bounds the question a client asks this computer's server about the cua-driver its packages installed.
const driverWait = 2 * time.Second

// DeviceOptions say how a client offers this computer to the agents a server on another computer runs, so they run commands and use
// the apps on the user's own computer. The user at this computer decides whether and how: the mode is kept in this computer's settings
// folder (device.json), never in a server's settings, so a server can neither set it nor widen it. The client offers the computer only
// to a server it dialed (Remote, or Connect on a saved server) whose hello names DeviceBridge.
type DeviceOptions struct {
	// Dir is this computer's settings folder, which keeps the device's ID and mode. Empty takes the settings folder the client belongs
	// to, or Home for a client made with Remote
	Dir string
	// Consent asks the user about one action in ask mode, one action at a time. It answers DeviceDeny when ctx ends, which happens when
	// the server stops waiting or the mode changes. Nil denies every action in ask mode
	Consent func(ctx context.Context, ask DeviceConsent) DeviceDecision
	// Driver returns the cua-driver program computer use runs with, empty to look for it on PATH. Nil asks the server of this computer's
	// settings folder for the cua-driver its packages installed, and looks on PATH when there is none
	Driver func() string
}

// DeviceConsent is one action a remote server asks to take on this computer, which the user allows or denies in ask mode. Allowing it
// runs exactly what the server sent. Every field comes from the server and its model, so each one shows its hidden and control
// characters as visible escapes, and Profile, Session, Tool and Summary are one line each.
type DeviceConsent struct {
	// Profile and Session are where on the server the action comes from
	Profile, Session string
	// Tool is the model's tool, Summary a one-line summary and Detail the whole command, path or input
	Tool, Summary, Detail string
	// Hidden is set when the server or this client found hidden or control characters in any field, which a prompt tells the user
	// before they answer
	Hidden bool
}

// DeviceDecision is the user's answer to a DeviceConsent.
type DeviceDecision int

// Answers to a DeviceConsent.
const (
	// DeviceDeny refuses the action.
	DeviceDeny DeviceDecision = iota
	// DeviceAllowOnce allows this one action.
	DeviceAllowOnce
	// DeviceAllowSession allows this action and the later ones of the same session for 12 hours, or until the mode changes.
	DeviceAllowSession
)

// device returns the computer a client with opts offers, nil when no settings folder keeps its mode.
func (c *Client) device(opts *DeviceOptions) *client.Computer {
	dir := cmp.Or(opts.Dir, c.dir)
	if dir == "" {
		home, err := Home()
		if err != nil {
			return nil
		}
		dir = home
	}
	driver := opts.Driver
	if driver == nil {
		driver = c.driver(dir)
	}
	var consent func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision
	if opts.Consent != nil {
		consent = func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
			switch opts.Consent(ctx, DeviceConsent{Profile: ask.Profile, Session: ask.Session, Tool: ask.Tool, Summary: ask.Summary,
				Detail: ask.Detail, Hidden: ask.Hidden}) {
			case DeviceAllowOnce:
				return client.DeviceAllowOnce
			case DeviceAllowSession:
				return client.DeviceAllowSession
			}
			return client.DeviceDeny
		}
	}
	return client.NewComputer(dir, cmp.Or(c.opts.Label.Version, install.Running().Version, "unknown"), driver, consent)
}

// driver returns what finds the cua-driver the packages of the settings folder dir installed: the folder's server on this computer
// resolves it, through this client when it reaches that server, and empty means none is installed there or no server serves the folder.
func (c *Client) driver(dir string) func() string {
	return func() string {
		ctx, cancel := context.WithTimeout(c.life, driverWait)
		defer cancel()
		conn, release := c.folderServer(ctx, dir)
		if conn == nil {
			return ""
		}
		defer release()
		found, err := packagesv1connect.NewPackageServiceClient(conn).Resolve(ctx, &packagesv1.ResolveRequest{Command: client.DeviceDriver})
		if err != nil {
			return ""
		}
		return found.GetPath()
	}
}

// folderServer returns a connection to the server of the settings folder dir on this computer and what closes it: the client's own when
// it reaches that server, and otherwise one attached through the folder's control channel to a server that is ready. It returns nil when
// no server serves the folder now.
func (c *Client) folderServer(ctx context.Context, dir string) (*connect.Client, func()) {
	if t := c.sw.current(); t != nil && t.kind != dialed && c.dir == dir {
		return t.conn, func() {}
	}
	switch client.Observe(ctx, dir).State {
	case client.StateReady, client.StateHosted:
	default:
		return nil, nil
	}
	conn, _, release, err := client.Local(ctx, dir, nil)
	if err != nil {
		return nil, nil
	}
	return conn, release
}

// errUnoffered refuses a device mode on a client that offers no computer.
var errUnoffered = errors.New("This client offers no computer. Give it DeviceOptions to offer this computer to a remote server.")

// DeviceMode returns how this computer is offered to remote servers: DeviceOff, DeviceAsk or DeviceAlways. It follows a mode another
// program on this computer keeps in the same settings folder, and is DeviceOff for a client that offers no computer.
func (c *Client) DeviceMode() string {
	if c.computer == nil {
		return DeviceOff
	}
	return c.computer.DeviceMode()
}

// SetDeviceMode switches how this computer is offered, to DeviceOff, DeviceAsk or DeviceAlways, keeps the choice in this computer's
// settings folder and declares the device again on the server the client offers it to. A change forgets every grant the user gave, and
// DeviceOff stops every command still running at once.
func (c *Client) SetDeviceMode(mode string) error {
	if c.computer == nil {
		return errUnoffered
	}
	return c.computer.SetDeviceMode(mode)
}
