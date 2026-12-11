package kernel

import (
	"context"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/client"
)

// Waits between Serve attempts while the server cannot take this computer's requests.
const (
	offerRetry     = time.Second
	offerRetryMost = time.Minute
)

// Consenter is an optional interface for frontends that can ask the user about one action a server on another machine wants to take on
// this computer. It answers deny when ctx ends, which happens when the server stops waiting.
type Consenter interface {
	Consent(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision
}

// computer offers this machine to the agent of a server on another machine when the user turned execution on this computer on. One
// client.Device serves the whole process, so the grants the user gave survive a reconnect, and its ID and mode are kept in this
// computer's settings folder, never in a server's settings: only the user at this computer decides whether and how it is offered.
type computer struct {
	// Settings folder of this computer.
	dir     string
	version string
	// driver returns the computer-use driver this computer manages, or "" to use one on PATH.
	driver  func() string
	consent func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision

	mu     sync.Mutex
	device *client.Device
	// Connection the device is declared on now, or nil.
	conn *connect.Client
	// Closed and replaced on every mode change, which wakes a serve loop waiting for the device to be turned on.
	changed chan struct{}
}

func newComputer(dir, version string, driver func() string, consent func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision) *computer {
	return &computer{dir: dir, version: version, driver: driver, consent: consent, changed: make(chan struct{})}
}

// load returns the device, reading its settings the first time. A computer whose settings cannot be read is offered to nobody.
func (c *computer) load() (*client.Device, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.device != nil {
		return c.device, nil
	}
	settings, err := client.LoadDevice(c.dir)
	if err != nil {
		return nil, err
	}
	c.device = client.NewDevice(settings.ID, c.version, settings.Mode, c.driver(), c.consent)
	return c.device, nil
}

// DeviceMode returns off, ask or always.
func (c *computer) DeviceMode() string {
	device, err := c.load()
	if err != nil {
		return client.DeviceOff
	}
	return device.Mode()
}

// SetDeviceMode switches the mode, keeps it in this computer's settings and declares the device again on the connection it is declared
// on, which withdraws it from that server's sessions when the mode is off.
func (c *computer) SetDeviceMode(mode string) error {
	device, err := c.load()
	if err != nil {
		return err
	}
	settings, err := client.LoadDevice(c.dir)
	if err != nil {
		return err
	}
	settings.Mode = mode
	if err := client.SaveDevice(c.dir, settings); err != nil {
		return err
	}
	c.mu.Lock()
	conn := c.conn
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
	if conn == nil {
		return device.SetMode(context.Background(), nil, mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), helloWait)
	defer cancel()
	return device.SetMode(ctx, conn, mode)
}

// serve declares the device on conn, a connection to a server on another machine that takes one, and serves its requests while the
// mode allows, until ctx ends. A Serve stream that fails is opened again with backoff.
func (c *computer) serve(ctx context.Context, conn *connect.Client) {
	device, err := c.load()
	if err != nil {
		log.Warn().Err(err).Msg("This computer's settings for offering it to a remote agent could not be read, so it is not offered")
		return
	}
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
	}()
	declared, cancel := context.WithTimeout(ctx, helloWait)
	err = device.Declare(declared, conn)
	cancel()
	if err != nil {
		log.Debug().Err(err).Msg("The server did not take this computer's declaration")
	}
	wait := offerRetry
	for ctx.Err() == nil {
		c.mu.Lock()
		changed := c.changed
		c.mu.Unlock()
		if device.Mode() == client.DeviceOff {
			select {
			case <-ctx.Done():
			case <-changed:
			}
			continue
		}
		started := time.Now()
		if err := device.Serve(ctx, conn); err != nil && ctx.Err() == nil {
			log.Debug().Err(err).Msg("The server stopped taking requests for this computer")
		}
		if time.Since(started) > offerRetryMost {
			wait = offerRetry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		wait = min(wait*2, offerRetryMost)
	}
}
