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

// Main sends Discord gateway voice state updates on behalf of a call.
type Main interface {
	// Voice updates the bot's voice state in server (an empty channel leaves voice).
	Voice(server, channel string, mute, deaf bool) error
}

// Options configures a Discord voice call session.
type Options struct {
	Main Main
	// Dialer from the main gateway, reused for proxy and TLS configuration.
	Dialer *websocket.Dialer
	// End-to-end encryption provider, or nil if unavailable.
	E2EE E2EE
	// Opus codec provider (defaults to Opus (libopus) when nil).
	Codec *Codec
	Log   *zerolog.Logger
	// Bot user ID and target guild ID.
	Self, Server string
	// Leading silence prepended when starting speech so initial audio is not clipped.
	Lead time.Duration
	// Invoked once when the call terminates permanently.
	Ended func()
}

// Join and move handshake timeout.
const joinWait = 30 * time.Second

// Call manages an active Discord voice channel connection, audio playback, and E2EE state for one guild.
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
	// Cached transport AEAD cipher, rebuilt only when the mode or secret key changes.
	aead   cipher.AEAD
	mode   string
	secret []byte
	over   bool
}

// Join initializes a Call for channel. Call Connect to perform the voice handshake.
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

// Connect performs the voice gateway handshake and starts the playback loop.
// Gateway voice State and Server events must be routed to the Call before Connect is called.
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

// State delivers a Discord VOICE_STATE_UPDATE for the bot (empty channel indicates disconnect).
func (c *Call) State(channel, session string) { c.conn.stateUpdate(c.ctx, channel, session) }

// Server delivers a Discord VOICE_SERVER_UPDATE for the call.
func (c *Call) Server(token, endpoint string) { c.conn.serverUpdate(c.ctx, token, c.server, endpoint) }

// Channel returns the bot's current voice channel ID.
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

// Connected reports whether the call's voice transport is ready to send and receive audio.
func (c *Call) Connected() bool { return c.conn.connected() }

// Done returns a channel closed when the call terminates permanently.
func (c *Call) Done() <-chan struct{} { return c.ctx.Done() }

// Mixer returns the call's audio mixer for outbound playback.
func (c *Call) Mixer() *Mixer { return c.mixer }

// Move switches the bot to another voice channel in the same guild.
func (c *Call) Move(ctx context.Context, channel string) { c.conn.move(ctx, channel, joinWait) }

// Leave disconnects from the voice channel and waits for Discord's confirmation.
func (c *Call) Leave(ctx context.Context) {
	c.Stop()
	c.conn.disconnect(ctx, true, true, true)
	c.cleanup()
}

// Stop discards all active and queued speech from the mixer.
func (c *Call) Stop() { c.mixer.Hush() }

// Keep sends a silent Opus packet to keep the UDP NAT mapping alive while idle.
func (c *Call) Keep() error { return c.conn.write(silence) }

// cleanup tears down the mixer, context, and E2EE session once.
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

// play streams audio from the mixer whenever audio is available until the call closes.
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

// speak paces 20 ms Opus frames from the mixer, preceded by lead-in silence and followed by trailing silence frames.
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
			// Wait briefly for an in-progress reconnect before dropping queued speech.
			if !c.conn.wait(c.conn.patience()) || c.ctx.Err() != nil {
				c.mixer.Hush()
				return
			}
			c.flag(speaking)
			began, sent = time.Now(), 0
		}
		if err := c.send(pcm, true); err != nil {
			c.log.Warn().Err(err).Msg("Failed to send voice audio, dropping queued speech")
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

// flag sends a speaking state update on the voice gateway if connected.
func (c *Call) flag(state int) {
	if ws := c.conn.gateway(); ws != nil {
		if err := ws.speak(state); err != nil {
			c.log.Debug().Err(err).Msg("Failed to send bot speaking state")
		}
	}
}

// send encodes, encrypts, and writes a single 20 ms audio frame over UDP, dropping packets on write error.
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
		c.log.Debug().Err(err).Msg("Dropped outbound voice packet")
	}
	c.mu.Lock()
	c.timestamp += frameSamples
	c.mu.Unlock()
	return nil
}

// packet applies E2EE (if active) and transport AEAD encryption to an encoded Opus frame.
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
