package voice

import (
	"context"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// How what people say in a call is cut into recordings: a person who was quiet this long has said their piece, a piece shorter than
// half a second is no speech, and one that goes on past two minutes is handed on in parts
const (
	pause    = 1500 * time.Millisecond
	shortest = 0.5
	longest  = 120.0
)

// After this many packets in a row that would not decrypt, what decrypts them is read anew from the call
const rekeyAfter = 25

// How long frames that are not encrypted from end to end are taken from people nobody announced, while the call moves off the protocol
// and back onto it
const (
	plainOff = 120 * time.Second
	plainOn  = 10 * time.Second
)

// What one person said in a call, as 48 kHz stereo sound
type Utterance struct {
	// Id of the person on Discord
	User string
	PCM  []byte
}

// What decrypts the packets of a call at one moment, swapped whole so no packet meets the secret of one moment with the keys of another
type creds struct {
	aead    cipher.AEAD
	keys    Session
	version int
	// The call fell off the end to end encryption and has not come back onto it
	downgraded bool
}

// Listens to a call: decrypts what arrives, the transport first and the end to end encryption after it, turns the Opus of each person
// into sound, and cuts that into what each of them said
type Receiver struct {
	call *Call
	// Id of the one other person in the channel the bot may listen to, empty when there is none or more than one: whoever sends under a
	// source number Discord never announced is that person
	sole    func() string
	running atomic.Bool
	paused  atomic.Bool
	creds   atomic.Pointer[creds]
	own     atomic.Uint32

	windowed sync.Mutex
	window   time.Time

	mu       sync.Mutex
	users    map[uint32]string
	buffers  map[uint32][]byte
	last     map[uint32]time.Time
	decoders map[uint32]Decoder
	// Packets in a row that would not decrypt, and what was counted since the listening began
	failing               int
	heard, failed, nobody int
	listener              int
}

// Starts listening to the call. Sole names the one other person in the channel the bot may listen to, when there is exactly one
func (c *Call) Listen(sole func() string) (*Receiver, error) {
	r := &Receiver{call: c, sole: sole, users: map[uint32]string{}, buffers: map[uint32][]byte{}, last: map[uint32]time.Time{},
		decoders: map[uint32]Decoder{}}
	r.creds.Store(&creds{})
	if err := r.resolve(); err != nil {
		return nil, err
	}
	conn := c.conn
	conn.mu.Lock()
	before := conn.watch
	conn.watch = func(ctx context.Context, f frame) {
		r.watch(f)
		if before != nil {
			before(ctx, f)
		}
		r.after(f)
	}
	conn.mu.Unlock()
	r.listener = conn.reader.listen(r.packet)
	r.running.Store(true)
	return r, nil
}

// Reads what decrypts the call now. A call about to move off the end to end encryption takes plain frames for a while already
func (r *Receiver) resolve() error {
	conn := r.call.conn
	conn.mu.Lock()
	if conn.secret == nil {
		conn.mu.Unlock()
		return errors.New("the secret of the call has not arrived yet")
	}
	mode, secret := conn.mode, append([]byte(nil), conn.secret...)
	fresh := &creds{keys: conn.e2ee, version: conn.daveVersion, downgraded: conn.downgraded}
	ssrc := conn.ssrc
	leaving := false
	for _, version := range conn.pending {
		leaving = leaving || version == 0
	}
	conn.mu.Unlock()
	aead, err := sealer(mode, secret)
	if err != nil {
		return err
	}
	fresh.aead = aead
	r.creds.Store(fresh)
	r.own.Store(ssrc)
	r.windowed.Lock()
	shut := !time.Now().Before(r.window)
	r.windowed.Unlock()
	if leaving && shut {
		r.open(plainOff)
	}
	return nil
}

// Takes plain frames from people nobody announced for so long from now
func (r *Receiver) open(length time.Duration) {
	r.windowed.Lock()
	r.window = time.Now().Add(length)
	r.windowed.Unlock()
}

// Reads what decrypts the call anew, such as after someone joined or left the channel
func (r *Receiver) Refresh(reason string) {
	if !r.running.Load() {
		return
	}
	if err := r.resolve(); err != nil {
		r.call.log.Warn().Str("reason", reason).Err(err).Msg("What decrypts the call could not be read anew")
		return
	}
	r.mu.Lock()
	r.failing = 0
	r.mu.Unlock()
}

// Stops listening and lets go of what was heard and not handed on
func (r *Receiver) Stop() {
	if !r.running.Swap(false) {
		return
	}
	r.call.conn.reader.unlisten(r.listener)
	r.mu.Lock()
	clear(r.buffers)
	clear(r.last)
	clear(r.decoders)
	clear(r.users)
	heard, failed, nobody := r.heard, r.failed, r.nobody
	r.mu.Unlock()
	r.call.log.Debug().Int("frames", heard).Int("undecrypted", failed).Int("unannounced", nobody).Msg("The listening to a call ended")
}

// Hears nothing for a while, such as while the bot speaks, and hears again
func (r *Receiver) Pause()  { r.paused.Store(true) }
func (r *Receiver) Resume() { r.paused.Store(false) }

// Whether the call is still listened to
func (r *Receiver) Running() bool { return r.running.Load() }

// A frame of the voice gateway before the call took note of it: who speaks under which source number
func (r *Receiver) watch(f frame) {
	if f.Op != opSpeaking {
		return
	}
	ssrc, numbered := number(f.D["ssrc"])
	user, named := snowflake(f.D["user_id"])
	if numbered && named && ssrc != 0 {
		r.mu.Lock()
		r.users[uint32(ssrc)] = user
		r.mu.Unlock()
	}
}

// A frame of the voice gateway after the call took note of it: what decrypts the call is read anew whenever it changed
func (r *Receiver) after(f frame) {
	switch f.Op {
	case opSessionDescription, opPrepareEpoch:
		r.Refresh("the keys of the call changed")
	case opPrepareTransition:
		if version, ok := number(f.D["protocol_version"]); ok && version == 0 {
			r.open(plainOff)
		}
	case opExecuteTransition:
		was := r.creds.Load().downgraded
		r.Refresh("the call moved to other keys")
		if now := r.creds.Load(); was && !now.downgraded && now.version > 0 {
			r.open(plainOn)
		}
	}
}

// Takes one packet off the socket: one that carries sound is decrypted, its Opus turned into sound, and the sound kept for whoever
// sent it
func (r *Receiver) packet(data []byte) {
	if !r.running.Load() || r.paused.Load() || len(data) < 16 {
		return
	}
	// Sound travels as version 2 of the protocol under the kind Discord gives Opus, anything else is talk about the transport
	if data[0]>>6 != 2 || data[1]&0x7f != 0x78 {
		return
	}
	ssrc := binary.BigEndian.Uint32(data[8:])
	if ssrc == r.own.Load() {
		return
	}
	// The header grows by the sources mixed in and by the start of an extension, the rest of which is encrypted with the sound
	size := 12 + 4*int(data[0]&0x0f)
	extended, padded := data[0]&0x10 != 0, data[0]&0x20 != 0
	extension := 0
	if extended {
		if len(data) < size+4 {
			return
		}
		extension = int(binary.BigEndian.Uint16(data[size+2:])) * 4
		size += 4
	}
	if len(data) < size+4 {
		return
	}
	now := r.creds.Load()
	if now.aead == nil || len(data)-size-4 < now.aead.Overhead() {
		return
	}
	head, body, count := data[:size], data[size:len(data)-4], data[len(data)-4:]
	sound, err := now.aead.Open(nil, nonce(now.aead, count), body, head)
	if err != nil {
		r.mu.Lock()
		r.failed++
		r.failing++
		failing := r.failing
		r.mu.Unlock()
		if failing%250 == 1 {
			r.call.log.Debug().Err(err).Int("in a row", failing).Msg("Sound of the call would not decrypt")
		}
		if failing >= rekeyAfter {
			r.Refresh("sound would not decrypt")
		}
		return
	}
	r.mu.Lock()
	r.failing = 0
	r.mu.Unlock()
	if extension != 0 && len(sound) > extension {
		sound = sound[extension:]
	}
	if padded {
		if len(sound) == 0 {
			return
		}
		padding := int(sound[len(sound)-1])
		if padding == 0 || padding >= len(sound) {
			return
		}
		sound = sound[:len(sound)-padding]
	}
	if now.keys != nil {
		r.mu.Lock()
		user := r.users[ssrc]
		if user == "" {
			user = r.guess(ssrc)
		}
		r.mu.Unlock()
		if user != "" {
			plain, err := now.keys.Decrypt(user, sound)
			switch {
			case err == nil:
				sound = plain
			case !errors.Is(err, errUnencrypted):
				return
			}
		} else {
			r.windowed.Lock()
			shut := !time.Now().Before(r.window)
			r.windowed.Unlock()
			if now.version > 0 && shut {
				r.mu.Lock()
				r.nobody++
				r.mu.Unlock()
				return
			}
		}
	}
	r.mu.Lock()
	decoder, ok := r.decoders[ssrc]
	r.mu.Unlock()
	if !ok {
		if decoder, err = r.call.codec.Decoder(); err != nil {
			return
		}
		r.mu.Lock()
		r.decoders[ssrc] = decoder
		r.mu.Unlock()
	}
	pcm, err := decoder.Decode(sound)
	if err != nil {
		// A decoder that lost its place starts over with the next packet
		r.mu.Lock()
		delete(r.decoders, ssrc)
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	if r.running.Load() {
		r.heard++
		r.buffers[ssrc] = append(r.buffers[ssrc], pcm...)
		r.last[ssrc] = time.Now()
	}
	r.mu.Unlock()
}

// Whoever sends under a source number Discord never announced, as after the bot joined a call again: the one other person there the
// bot may listen to, when there is exactly one. Called with the receiver held
func (r *Receiver) guess(ssrc uint32) string {
	if r.sole == nil {
		return ""
	}
	user := r.sole()
	if user != "" {
		r.users[ssrc] = user
	}
	return user
}

// What people said and ended with a pause, or went on with past the longest piece. Sound nobody can be named for is let go once it is old
func (r *Receiver) Heard() []Utterance {
	now := time.Now()
	var out []Utterance
	r.mu.Lock()
	defer r.mu.Unlock()
	for ssrc, pcm := range r.buffers {
		last, ok := r.last[ssrc]
		if !ok {
			last = now
		}
		quiet := now.Sub(last)
		switch length := seconds(pcm); {
		case quiet >= pause && length >= shortest || length >= longest:
			user := r.users[ssrc]
			if user == "" {
				user = r.guess(ssrc)
			}
			if user != "" {
				out = append(out, Utterance{User: user, PCM: pcm})
			}
			delete(r.buffers, ssrc)
			if quiet >= pause {
				delete(r.last, ssrc)
			}
		case quiet >= 2*pause:
			delete(r.buffers, ssrc)
			delete(r.last, ssrc)
		}
	}
	return out
}

// Everything people said that was not handed on yet, pause or none, as when the bot leaves
func (r *Receiver) Flush() []Utterance {
	var out []Utterance
	r.mu.Lock()
	defer r.mu.Unlock()
	for ssrc, pcm := range r.buffers {
		if seconds(pcm) >= shortest {
			user := r.users[ssrc]
			if user == "" {
				user = r.guess(ssrc)
			}
			if user != "" {
				out = append(out, Utterance{User: user, PCM: pcm})
			}
		}
		delete(r.buffers, ssrc)
		delete(r.last, ssrc)
	}
	return out
}

// Lets go of what was heard and not handed on
func (r *Receiver) Discard() {
	r.mu.Lock()
	clear(r.buffers)
	clear(r.last)
	r.mu.Unlock()
}

// Who sent sound within the time given
func (r *Receiver) Speaking(within time.Duration) map[string]bool {
	now := time.Now()
	out := map[string]bool{}
	r.mu.Lock()
	defer r.mu.Unlock()
	for ssrc, last := range r.last {
		if user := r.users[ssrc]; user != "" && now.Sub(last) < within {
			out[user] = true
		}
	}
	return out
}
