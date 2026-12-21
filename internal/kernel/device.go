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

// Consenter is an optional interface for frontends that may ask the user about one action a server on another machine wants to take
// on this computer.
type Consenter interface {
	// Consenter returns the function that asks the user, or nil when the frontend cannot ask. The function answers deny when ctx
	// ends, which happens when the server stops waiting.
	Consenter() func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision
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

	setting   sync.Mutex
	declareMu sync.Mutex
	mu        sync.Mutex
	device    *client.Device
	// Active remote connection, or nil while disconnected.
	conn *connect.Client
	// Generation counter for connection and mode changes, and the last generation declared on conn.
	seq, declared uint64
	// Closed and replaced after every mode update so a waiting serve loop wakes.
	changed chan struct{}
}

func newComputer(dir, version string, driver func() string, consent func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision) *computer {
	return &computer{dir: dir, version: version, driver: driver, consent: consent, seq: 1, changed: make(chan struct{})}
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
	c.setting.Lock()
	defer c.setting.Unlock()
	device, err := c.load()
	if err != nil {
		return err
	}
	was := device.Mode()
	settings, err := client.LoadDevice(c.dir)
	if err != nil {
		return err
	}
	settings.Mode = mode
	if err := client.SaveDevice(c.dir, settings); err != nil {
		return err
	}
	if err := device.SetMode(context.Background(), nil, mode); err != nil {
		return err
	}
	modeChanged := device.Mode() != was
	c.mu.Lock()
	conn := c.conn
	if modeChanged {
		c.seq++
	}
	needDeclare := conn != nil && c.declared != c.seq
	c.mu.Unlock()
	var declareErr error
	if needDeclare {
		declareErr = c.declare(context.Background(), device, conn)
	}
	c.mu.Lock()
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
	return declareErr
}

// declare sends the device's current declaration on conn, serialized so an older mode's declaration never arrives after a newer mode.
func (c *computer) declare(ctx context.Context, device *client.Device, conn *connect.Client) error {
	c.declareMu.Lock()
	defer c.declareMu.Unlock()
	c.mu.Lock()
	if c.conn != conn {
		c.mu.Unlock()
		return nil
	}
	seq := c.seq
	if c.declared == seq {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	declared, cancel := context.WithTimeout(ctx, helloWait)
	err := device.Declare(declared, conn)
	cancel()
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.conn == conn && c.seq == seq {
		c.declared = seq
	}
	c.mu.Unlock()
	return nil
}

// serve declares the device on conn, a connection to a server on another machine, and serves remote requests while the mode allows until
// ctx ends. Failed declarations and broken Serve streams are retried with backoff.
func (c *computer) serve(ctx context.Context, conn *connect.Client) {
	device, err := c.load()
	if err != nil {
		log.Warn().Err(err).Msg("This computer's settings for offering it to a remote agent could not be read, so it is not offered")
		return
	}
	c.mu.Lock()
	c.conn = conn
	c.seq++
	c.declared = 0
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
			c.declared = 0
		}
		c.mu.Unlock()
	}()
	wait := offerRetry
	for ctx.Err() == nil {
		c.mu.Lock()
		changed := c.changed
		needDeclare := c.declared != c.seq
		c.mu.Unlock()
		if needDeclare {
			if err := c.declare(ctx, device, conn); err != nil {
				if ctx.Err() == nil {
					log.Debug().Err(err).Msg("The server did not take this computer's declaration")
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
				case <-changed:
					wait = offerRetry
				case <-timer.C:
					wait = min(wait*2, offerRetryMost)
				}
				timer.Stop()
				continue
			}
			wait = offerRetry
			c.mu.Lock()
			current := c.declared == c.seq
			changed = c.changed
			c.mu.Unlock()
			if !current {
				continue
			}
		}
		if device.Mode() == client.DeviceOff {
			select {
			case <-ctx.Done():
			case <-changed:
				wait = offerRetry
			}
			continue
		}
		started := time.Now()
		if err := device.Serve(ctx, conn); err != nil && ctx.Err() == nil {
			log.Debug().Err(err).Msg("The server stopped taking requests for this computer")
			if connect.CodeOf(err) == connect.CodeFailedPrecondition {
				c.mu.Lock()
				if c.conn == conn {
					c.declared = 0
				}
				c.mu.Unlock()
			}
		}
		if device.Mode() == client.DeviceOff {
			wait = offerRetry
			continue
		}
		if time.Since(started) > offerRetryMost {
			wait = offerRetry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-changed:
			wait = offerRetry
		case <-timer.C:
			wait = min(wait*2, offerRetryMost)
		}
		timer.Stop()
	}
}
