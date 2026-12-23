package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Waits between attempts to offer this computer while a server cannot take its declaration or its Serve stream.
const (
	offerRetry     = time.Second
	offerRetryMost = time.Minute
)

// declareWait bounds one declaration this computer sends.
const declareWait = 5 * time.Second

// followLook is how often an offered computer reads its settings for a mode another program on this computer chose, while the folder
// cannot be watched or its last read failed.
const followLook = 5 * time.Second

// Computer offers this computer to the agents that servers on other machines run, as the user chose on this computer. One Computer
// serves every connection a process makes: the grants the user gave survive a reconnect, and a mode change reaches every server at once.
// Its ID and mode are kept in this computer's settings folder, never in a server's settings, so only the user at this computer decides
// whether and how it is offered, and a mode another program on this computer keeps in the same folder is followed.
type Computer struct {
	// This computer's settings folder, which holds device.json.
	dir     string
	version string
	// Returns the cua-driver this computer manages, or "" to look for it on PATH. Nil looks on PATH only.
	driver  func() string
	consent func(ctx context.Context, ask DeviceConsent) DeviceDecision

	// Serializes reading the settings and making the device.
	loading sync.Mutex
	device  *Device
	// Serializes mode changes, so the mode kept in the folder and the one in use never part.
	setting sync.Mutex

	mu sync.Mutex
	// Connections that offer the device, each with its declaration state.
	offers map[*connect.Client]*offer
	// Mode generation: it grows on every mode change, and a connection that declared an older generation is declared again.
	seq uint64
	// Closed and replaced after every mode change and every forced declaration, so a waiting serve loop looks again at once.
	changed chan struct{}
}

// offer is the state of one connection that offers the device.
type offer struct {
	// Serializes declarations on the connection, so an older mode's declaration never arrives after a newer one.
	declaring sync.Mutex
	// Mode generation last declared, 0 before any or once the server forgot it. Guarded by Computer.mu.
	declared uint64
	// Held by the single Serve loop that serves the connection: two streams from one window would replace each other.
	turn chan struct{}
	// Serve calls that hold the offer. Guarded by Computer.mu.
	users int
}

// NewComputer returns this computer with its settings in dir, this computer's own settings folder and never the folder a server uses.
// version is the client program's version. driver returns the cua-driver this computer manages, or "" to look for it on PATH, and may
// be nil. consent asks the user about one action in ask mode, one action at a time, and answers DeviceDeny when its ctx ends, which
// happens when the server stops waiting or the mode changes. Nil consent denies every action in ask mode.
func NewComputer(dir, version string, driver func() string, consent func(ctx context.Context, ask DeviceConsent) DeviceDecision) *Computer {
	return &Computer{dir: dir, version: version, driver: driver, consent: consent, offers: map[*connect.Client]*offer{}, seq: 1,
		changed: make(chan struct{})}
}

// load returns the device, reading its settings the first time. A computer with settings that cannot be read is offered to nobody, and
// they are read again on the next call.
func (c *Computer) load() (*Device, error) {
	c.loading.Lock()
	defer c.loading.Unlock()
	if c.device != nil {
		return c.device, nil
	}
	settings, err := LoadDevice(c.dir)
	if err != nil {
		return nil, err
	}
	c.device = NewDevice(settings.ID, c.version, settings.Mode, c.driver, c.consent)
	return c.device, nil
}

// DeviceMode returns off, ask or always: the mode in use, which follows a mode another program on this computer keeps in the folder.
// A computer with settings that cannot be read is off.
func (c *Computer) DeviceMode() string {
	device, err := c.load()
	if err != nil {
		return DeviceOff
	}
	c.mu.Lock()
	offered := len(c.offers) > 0
	c.mu.Unlock()
	// While the device is offered, every Serve follows the folder. Otherwise it is read here, and there is no server to tell.
	if !offered {
		c.refresh(context.Background())
	}
	return device.Mode()
}

// SetDeviceMode switches the mode to ask, always or off, keeps it in this computer's settings and declares the device again on every
// connection that offers it, which withdraws it from those servers' sessions when the mode is off. A change forgets every grant the
// user gave, and off stops every command still running at once.
func (c *Computer) SetDeviceMode(mode string) error {
	if mode != DeviceAsk && mode != DeviceAlways && mode != DeviceOff {
		return fmt.Errorf("%q is not a way to offer this computer. Use %s, %s or %s.", mode, DeviceAsk, DeviceAlways, DeviceOff)
	}
	device, err := c.load()
	if err != nil {
		return err
	}
	c.setting.Lock()
	defer c.setting.Unlock()
	if err := SaveDevice(c.dir, DeviceSettings{ID: device.id, Mode: mode}); err != nil {
		return err
	}
	if err := c.apply(context.Background(), device, mode); err != nil {
		return fmt.Errorf("This computer is set to %s from this moment, but the change did not reach every server yet (%w). It reaches "+
			"them when they answer again.", mode, err)
	}
	return nil
}

// apply switches the device to mode and declares it again on every connection that offers it, side by side, so each server learns the
// new mode. Caller holds c.setting.
func (c *Computer) apply(ctx context.Context, device *Device, mode string) error {
	was := device.Mode()
	if err := device.SetMode(ctx, nil, mode); err != nil {
		return err
	}
	if device.Mode() == was {
		return nil
	}
	c.mu.Lock()
	c.seq++
	offered := maps.Clone(c.offers)
	c.mu.Unlock()
	var (
		told sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for conn, o := range offered {
		told.Go(func() {
			if err := c.declare(ctx, device, conn, o, false); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	told.Wait()
	c.wake()
	return errors.Join(errs...)
}

// refresh applies the mode kept in the folder when another program on this computer changed it, and reports whether the folder could be
// read. Settings that are gone, or that belong to another device, turn the device off: only a mode the user chose for this device keeps
// it offered. Settings that cannot be read change nothing until they can.
func (c *Computer) refresh(ctx context.Context) bool {
	device, err := c.load()
	if err != nil {
		return false
	}
	c.setting.Lock()
	defer c.setting.Unlock()
	settings, found, err := readDevice(c.dir)
	if err != nil {
		return false
	}
	mode := DeviceOff
	if found && settings.ID == device.id {
		mode = settings.Mode
	}
	if mode == device.Mode() {
		return true
	}
	if err := c.apply(ctx, device, mode); err != nil && ctx.Err() == nil {
		log.Debug().Err(err).Msg("A server did not receive the mode another program on this computer chose")
	}
	return true
}

// follow takes every mode another program on this computer keeps in the folder until ctx ends, so off from any program reaches every
// server at once. read says whether the folder could be read last.
func (c *Computer) follow(ctx context.Context, read bool) {
	watch := fsx.NewWatch(filepath.Join(c.dir, deviceFile))
	defer watch.Close()
	for {
		var look <-chan time.Time
		if !read || !watch.Works() {
			look = time.After(followLook)
		}
		select {
		case <-ctx.Done():
			return
		case <-watch.Changed():
		case <-look:
		}
		read = c.refresh(ctx)
	}
}

// Declare sends this computer's declaration on conn now and returns the server's refusal. Declaring again tells a server that lost the
// declaration, as after the connection moved to another server, and a Serve on conn then opens its stream at once instead of waiting
// out its retry. A server forgets the grants it holds for the device when it is declared again. On a connection no Serve offers the
// device on, the declaration is sent once and a later mode change is not sent there.
func (c *Computer) Declare(ctx context.Context, conn *connect.Client) error {
	device, err := c.load()
	if err != nil {
		return err
	}
	c.mu.Lock()
	o := c.offers[conn]
	c.mu.Unlock()
	if o == nil {
		declaring, cancel := context.WithTimeout(ctx, declareWait)
		defer cancel()
		return device.Declare(declaring, conn)
	}
	err = c.declare(ctx, device, conn, o, true)
	c.wake()
	return err
}

// declare sends the device's declaration on conn unless the current mode was declared there already, or always when again is set.
func (c *Computer) declare(ctx context.Context, device *Device, conn *connect.Client, o *offer, again bool) error {
	o.declaring.Lock()
	defer o.declaring.Unlock()
	c.mu.Lock()
	if again {
		o.declared = 0
	}
	seq, current := c.seq, o.declared == c.seq
	c.mu.Unlock()
	if current {
		return nil
	}
	declaring, cancel := context.WithTimeout(ctx, declareWait)
	err := device.Declare(declaring, conn)
	cancel()
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.seq == seq {
		o.declared = seq
	}
	c.mu.Unlock()
	return nil
}

// wake closes and replaces changed, so every serve loop waiting out a retry or an off mode looks again at once.
func (c *Computer) wake() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.changed)
	c.changed = make(chan struct{})
}

// join returns conn's offer, making it on the first Serve of conn.
func (c *Computer) join(conn *connect.Client) *offer {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.offers[conn]
	if o == nil {
		o = &offer{turn: make(chan struct{}, 1)}
		c.offers[conn] = o
	}
	o.users++
	return o
}

// leave drops conn's offer once no Serve holds it.
func (c *Computer) leave(conn *connect.Client, o *offer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o.users--; o.users == 0 && c.offers[conn] == o {
		delete(c.offers, conn)
	}
}

// Serve offers this computer on conn, a connection to a server on another machine that names DeviceBridge among its features, until ctx
// ends: it declares the device, keeps its Serve stream open while the mode allows, declares it again on every mode change and after the
// server forgot it, and retries a refused declaration or a broken stream after a wait from 1 second doubling to 1 minute. A second
// Serve on the same connection waits for the first to end, since two streams from one window would replace each other. A computer with
// settings that cannot be read is offered to nobody.
func (c *Computer) Serve(ctx context.Context, conn *connect.Client) {
	device, err := c.load()
	if err != nil {
		log.Warn().Err(err).Msg("This computer's settings for offering it to a remote agent could not be read, so it is not offered")
		return
	}
	o := c.join(conn)
	defer c.leave(conn, o)
	select {
	case o.turn <- struct{}{}:
		defer func() { <-o.turn }()
	case <-ctx.Done():
		return
	}
	// A mode another program on this computer chose while nothing was offered is taken before the first declaration.
	read := c.refresh(ctx)
	followed, stopFollowing := context.WithCancel(ctx)
	var following sync.WaitGroup
	following.Go(func() { c.follow(followed, read) })
	defer func() {
		stopFollowing()
		following.Wait()
	}()
	wait := offerRetry
	for ctx.Err() == nil {
		c.mu.Lock()
		changed, needDeclare := c.changed, o.declared != c.seq
		c.mu.Unlock()
		if needDeclare {
			if err := c.declare(ctx, device, conn, o, false); err != nil {
				if ctx.Err() == nil {
					log.Debug().Err(err).Msg("The server did not take this computer's declaration")
				}
				wait = offerPause(ctx, changed, wait)
				continue
			}
			wait = offerRetry
			c.mu.Lock()
			current := o.declared == c.seq
			changed = c.changed
			c.mu.Unlock()
			if !current {
				continue
			}
		}
		if device.Mode() == DeviceOff {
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
				// The server forgot the declaration, as after a restart: it is declared again before the next stream.
				c.mu.Lock()
				o.declared = 0
				c.mu.Unlock()
			}
		}
		if device.Mode() == DeviceOff {
			wait = offerRetry
			continue
		}
		if time.Since(started) > offerRetryMost {
			wait = offerRetry
		}
		wait = offerPause(ctx, changed, wait)
	}
}

// offerPause waits out wait before the next attempt, or less when ctx ends or the mode changes, and returns the wait before the attempt
// after it: doubled up to offerRetryMost, or offerRetry again after a mode change.
func offerPause(ctx context.Context, changed <-chan struct{}, wait time.Duration) time.Duration {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-changed:
		return offerRetry
	case <-timer.C:
	}
	return min(wait*2, offerRetryMost)
}
