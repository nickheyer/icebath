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

// Utterance segmentation thresholds: silence gap ending an utterance, minimum speech duration, and max chunk duration.
const (
	pause    = 1500 * time.Millisecond
	shortest = 0.5
	longest  = 120.0
)

// Consecutive transport decryption failures before refreshing keys from the connection.
const rekeyAfter = 25

// Grace windows for accepting unannounced-SSRC unencrypted packets during DAVE protocol transitions.
const (
	plainOff = 120 * time.Second
	plainOn  = 10 * time.Second
)

// Utterance holds 48 kHz stereo PCM audio spoken by one Discord user.
type Utterance struct {
	User string
	PCM  []byte
}

// creds bundles the transport AEAD and DAVE E2EE session for atomic credential swaps.
type creds struct {
	aead    cipher.AEAD
	keys    Session
	version int
	// True when the call temporarily downgraded from DAVE E2EE.
	downgraded bool
}

// Receiver decrypts, decodes, and segments incoming voice packets per speaker.
type Receiver struct {
	call *Call
	// Returns the sole permitted speaker's user ID when unambiguous, used as fallback for unannounced SSRCs.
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
	// Consecutive decryption failures and cumulative packet counters.
	failing               int
	heard, failed, nobody int
	listener              int
}

// Listen starts receiving and decoding voice audio for c.
// sole returns the user ID of the single permitted speaker when unambiguous, or "".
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

// resolve snapshots transport and E2EE credentials from c.conn and opens a plain-frame window if downgrading.
func (r *Receiver) resolve() error {
	conn := r.call.conn
	conn.mu.Lock()
	if conn.secret == nil {
		conn.mu.Unlock()
		return errors.New("voice transport secret key is not available yet")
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

// open allows unannounced-SSRC unencrypted packets for length from now.
func (r *Receiver) open(length time.Duration) {
	r.windowed.Lock()
	r.window = time.Now().Add(length)
	r.windowed.Unlock()
}

// Refresh reloads transport and E2EE decryption credentials, e.g. after participant or key changes.
func (r *Receiver) Refresh(reason string) {
	if !r.running.Load() {
		return
	}
	if err := r.resolve(); err != nil {
		r.call.log.Warn().Str("reason", reason).Err(err).Msg("Failed to reload voice decryption keys")
		return
	}
	r.mu.Lock()
	r.failing = 0
	r.mu.Unlock()
}

// Stop halts packet reception and discards buffered audio.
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
	r.call.log.Debug().Int("frames", heard).Int("undecrypted", failed).Int("unannounced", nobody).Msg("Stopped listening to voice call")
}

// Pause temporarily ignores incoming audio packets (e.g. while the bot is speaking), and Resume re-enables listening.
func (r *Receiver) Pause()  { r.paused.Store(true) }
func (r *Receiver) Resume() { r.paused.Store(false) }

// Running reports whether the receiver is active.
func (r *Receiver) Running() bool { return r.running.Load() }

// watch maps SSRC to user ID from incoming opSpeaking frames before conn processes them.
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

// after refreshes decryption credentials when key-change opcodes arrive.
func (r *Receiver) after(f frame) {
	switch f.Op {
	case opSessionDescription, opPrepareEpoch:
		r.Refresh("session keys changed")
	case opPrepareTransition:
		if version, ok := number(f.D["protocol_version"]); ok && version == 0 {
			r.open(plainOff)
		}
	case opExecuteTransition:
		was := r.creds.Load().downgraded
		r.Refresh("DAVE transition executed")
		if now := r.creds.Load(); was && !now.downgraded && now.version > 0 {
			r.open(plainOn)
		}
	}
}

// packet decrypts, decodes, and buffers one incoming RTP voice packet.
func (r *Receiver) packet(data []byte) {
	if !r.running.Load() || r.paused.Load() || len(data) < 16 {
		return
	}
	// Accept only RTP v2 packets with Discord's Opus payload type (0x78), skipping RTCP and other control packets.
	if data[0]>>6 != 2 || data[1]&0x7f != 0x78 {
		return
	}
	ssrc := binary.BigEndian.Uint32(data[8:])
	if ssrc == r.own.Load() {
		return
	}
	// Advance past CSRC entries and the unencrypted RTP extension header (extension payload is encrypted with the audio).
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
			r.call.log.Debug().Err(err).Int("in a row", failing).Msg("Failed to decrypt incoming voice audio")
		}
		if failing >= rekeyAfter {
			r.Refresh("decryption failures reached threshold")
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
		// Reset the per-SSRC decoder so the next packet starts with fresh state.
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

// guess assigns ssrc to the sole permitted speaker when unambiguous (caller holds r.mu).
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

// Heard returns completed utterances (ended by a pause or reaching max duration), dropping unattributed buffers after 2*pause.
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

// Flush returns all buffered speech exceeding the minimum duration without waiting for a pause.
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

// Discard clears all buffered incoming speech.
func (r *Receiver) Discard() {
	r.mu.Lock()
	clear(r.buffers)
	clear(r.last)
	r.mu.Unlock()
}

// Speaking returns a set of user IDs that sent audio within the last within duration.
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
