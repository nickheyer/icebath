package voice

import (
	"bytes"
	"context"
	"crypto/cipher"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// What a call needs of the bot's own gateway to Discord
type Main interface {
	// Tells Discord which voice channel of the server the bot is in, none to leave voice there
	Voice(server, channel string, mute, deaf bool) error
}

// What a call is joined with
type Options struct {
	Main Main
	// Dialer of the bot's own gateway, whose proxy and authorities the voice gateway is reached through as well
	Dialer *websocket.Dialer
	// What keeps the call encrypted from end to end, nil for a computer that has none of it
	E2EE E2EE
	// What turns sound into Opus and back, nil for libopus
	Codec *Codec
	Log   *zerolog.Logger
	// Ids of the bot and of the server the call is in
	Self, Server string
	// Silence sent before sound each time the bot starts to speak, so the first word is not lost while the call warms up
	Lead time.Duration
	// Called once the call is over for good, however it ended
	Ended func()
}

// How long a join may take
const joinWait = 30 * time.Second

// The bot in the voice channel of one server
type Call struct {
	main   Main
	dialer *websocket.Dialer
	e2ee   E2EE
	codec  *Codec
	log    *zerolog.Logger
	self   string
	server string
	lead   time.Duration
	ended  func()
	ctx    context.Context
	cancel context.CancelFunc
	conn   *conn
	mixer  *Mixer

	mu        sync.Mutex
	channel   string
	sequence  uint16
	timestamp uint32
	counter   uint32
	encoder   Encoder
	// The cipher of the transport, kept for as long as the call is on the same way of encrypting and the same secret
	aead   cipher.AEAD
	mode   string
	secret []byte
	over   bool
}

// Joins the voice channel and waits until sound flows there. The call then plays what its mixer is given until it is left
func Join(ctx context.Context, options Options, channel string) (*Call, error) {
	codec := options.Codec
	if codec == nil {
		codec = Opus
	}
	encoder, err := codec.Encoder()
	if err != nil {
		return nil, err
	}
	c := &Call{main: options.Main, dialer: options.Dialer, e2ee: options.E2EE, codec: codec, log: options.Log, self: options.Self,
		server: options.Server, lead: options.Lead, ended: options.Ended, channel: channel, encoder: encoder, mixer: newMixer()}
	if c.e2ee == nil {
		c.e2ee = plain{}
	}
	if c.log == nil {
		c.log = &log.Logger
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.conn = newConn(c)
	return c, nil
}

// Has the call that was made join its channel: Discord's answers have to reach State and Server from here on, so whoever hands them on
// knows of the call first
func (c *Call) Connect(ctx context.Context) error {
	if err := c.conn.connect(ctx, true, joinWait, false, false, true); err != nil {
		if errors.Is(err, ErrSlow) || ctx.Err() != nil {
			c.conn.disconnect(context.WithoutCancel(ctx), true, true, false)
		}
		return err
	}
	go c.play()
	return nil
}

// Discord said which channel the bot is in and under which session, no channel once it is in none
func (c *Call) State(channel, session string) { c.conn.stateUpdate(c.ctx, channel, session) }

// Discord said which voice server takes the call
func (c *Call) Server(token, endpoint string) { c.conn.serverUpdate(c.ctx, token, c.server, endpoint) }

// Channel the bot is in
func (c *Call) Channel() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channel
}

func (c *Call) moved(channel string) {
	c.mu.Lock()
	c.channel = channel
	c.mu.Unlock()
}

// Whether sound flows now
func (c *Call) Connected() bool { return c.conn.connected() }

// Closed once the call is over for good
func (c *Call) Done() <-chan struct{} { return c.ctx.Done() }

// What the call plays
func (c *Call) Mixer() *Mixer { return c.mixer }

// Moves the bot to another voice channel of the server
func (c *Call) Move(ctx context.Context, channel string) { c.conn.move(ctx, channel, joinWait) }

// Leaves the call for good, waiting for Discord to say the bot left
func (c *Call) Leave(ctx context.Context) {
	c.Stop()
	c.conn.disconnect(ctx, true, true, true)
	c.cleanup()
}

// Drops whatever speech plays or waits
func (c *Call) Stop() { c.mixer.Hush() }

// Sends a packet that keeps the path to the voice server open while nothing is said
func (c *Call) Keep() error { return c.conn.write(silence) }

// The call is over: what it holds is let go, once
func (c *Call) cleanup() {
	c.mu.Lock()
	if c.over {
		c.mu.Unlock()
		return
	}
	c.over = true
	c.mu.Unlock()
	c.mixer.close()
	c.cancel()
	if keys := c.conn.keys(); keys != nil {
		keys.Close()
	}
	if c.ended != nil {
		c.ended()
	}
}

// Plays what the mixer holds for as long as the call stands, resting while it holds nothing
func (c *Call) play() {
	for c.ctx.Err() == nil {
		if !c.mixer.sounding() {
			select {
			case <-c.mixer.wake:
			case <-c.ctx.Done():
				return
			}
			continue
		}
		c.speak()
	}
}

// Sends the mixer's sound a frame every 20 milliseconds until it goes quiet, then the silence that ends a stream cleanly
func (c *Call) speak() {
	c.flag(speaking)
	began, sent := time.Now(), 0
	pace := func() {
		sent++
		if wait := time.Until(began.Add(time.Duration(sent) * frameLength * time.Millisecond)); wait > 0 {
			select {
			case <-time.After(wait):
			case <-c.ctx.Done():
			}
		}
	}
	quiet := make([]byte, frameBytes)
	for range int(c.lead / (frameLength * time.Millisecond)) {
		if c.ctx.Err() != nil || c.send(quiet, true) != nil {
			break
		}
		pace()
	}
	for c.ctx.Err() == nil {
		pcm, ok := c.mixer.frame()
		if !ok {
			break
		}
		if !c.conn.connected() {
			// A call that fell is waited for, and what was to be said is dropped when it does not come back
			if !c.conn.wait(c.conn.patience()) || c.ctx.Err() != nil {
				c.mixer.Hush()
				return
			}
			c.flag(speaking)
			began, sent = time.Now(), 0
		}
		if err := c.send(pcm, true); err != nil {
			c.log.Warn().Err(err).Msg("Sound could not be sent to the voice channel, so what was being said is dropped")
			c.mixer.Hush()
			break
		}
		pace()
	}
	if c.conn.connected() {
		for range 5 {
			if c.send(silence, false) != nil {
				break
			}
			pace()
		}
	}
	c.flag(silent)
}

// Says whether the bot speaks, which a call that just fell can't be told
func (c *Call) flag(state int) {
	if ws := c.conn.gateway(); ws != nil {
		if err := ws.speak(state); err != nil {
			c.log.Debug().Err(err).Msg("The bot's speaking state could not be sent to Discord")
		}
	}
}

// Sends one frame: sound is encoded first, then the frame is encrypted and sent. One the socket refuses is dropped, as sound that
// arrives late is worth nothing
func (c *Call) send(data []byte, encode bool) error {
	c.mu.Lock()
	c.sequence++
	encoder := c.encoder
	c.mu.Unlock()
	frame := data
	if encode {
		var err error
		if frame, err = encoder.Encode(data); err != nil {
			return err
		}
	}
	packet, err := c.packet(frame)
	if err != nil {
		return err
	}
	if err := c.conn.write(packet); err != nil {
		c.log.Debug().Err(err).Msg("A packet of sound was dropped")
	}
	c.mu.Lock()
	c.timestamp += frameSamples
	c.mu.Unlock()
	return nil
}

// The packet of one frame of Opus: encrypted from end to end where the call is, then sealed for the transport
func (c *Call) packet(frame []byte) ([]byte, error) {
	conn := c.conn
	conn.mu.Lock()
	keys, ssrc, mode, secret := conn.e2ee, conn.ssrc, conn.mode, conn.secret
	conn.mu.Unlock()
	if keys != nil && conn.encrypts() {
		var err error
		if frame, err = keys.Encrypt(ssrc, frame); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.aead == nil || c.mode != mode || !bytes.Equal(c.secret, secret) {
		aead, err := sealer(mode, secret)
		if err != nil {
			return nil, err
		}
		c.aead, c.mode, c.secret = aead, mode, bytes.Clone(secret)
	}
	count := c.counter
	c.counter++
	return seal(c.aead, header(c.sequence, c.timestamp, ssrc), frame, count), nil
}
