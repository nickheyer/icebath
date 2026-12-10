// Package voice implements Discord voice gateway signaling, encrypted UDP transport, DAVE E2EE, audio mixing, and speech segmentation.
package voice

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/crypto/chacha20poly1305"
)

// Supported Discord voice transport encryption modes in preference order.
const (
	modeAES    = "aead_aes256_gcm_rtpsize"
	modeChaCha = "aead_xchacha20_poly1305_rtpsize"
)

var modes = []string{modeAES, modeChaCha}

// pick selects the highest-priority supported transport encryption mode from offered.
func pick(offered []string) (string, error) {
	for _, mode := range modes {
		if slices.Contains(offered, mode) {
			return mode, nil
		}
	}
	return "", fmt.Errorf("Discord offered no supported voice encryption mode: %v", offered)
}

// sealer creates an AEAD cipher for mode using key.
func sealer(mode string, key []byte) (cipher.AEAD, error) {
	switch mode {
	case modeAES:
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(block)
	case modeChaCha:
		return chacha20poly1305.NewX(key)
	}
	return nil, fmt.Errorf("unsupported voice encryption mode %q", mode)
}

// nonce zero-pads the 4-byte RTP packet counter to aead.NonceSize().
func nonce(aead cipher.AEAD, counter []byte) []byte {
	out := make([]byte, aead.NonceSize())
	copy(out, counter)
	return out
}

// seal encrypts payload with header as AAD and appends the 4-byte big-endian counter.
func seal(aead cipher.AEAD, header, payload []byte, counter uint32) []byte {
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], counter)
	out := append([]byte{}, header...)
	out = aead.Seal(out, nonce(aead, count[:]), payload, header)
	return append(out, count[:]...)
}

// header constructs a 12-byte RTP header for an Opus voice packet.
func header(sequence uint16, timestamp, ssrc uint32) []byte {
	h := make([]byte, 12)
	h[0], h[1] = 0x80, 0x78
	binary.BigEndian.PutUint16(h[2:], sequence)
	binary.BigEndian.PutUint32(h[4:], timestamp)
	binary.BigEndian.PutUint32(h[8:], ssrc)
	return h
}

// discovery builds a 74-byte Discord UDP IP discovery request packet for ssrc.
func discovery(ssrc uint32) []byte {
	p := make([]byte, 74)
	binary.BigEndian.PutUint16(p[0:], 1)
	binary.BigEndian.PutUint16(p[2:], 70)
	binary.BigEndian.PutUint32(p[4:], ssrc)
	return p
}

// discovered parses the external IP and UDP port from a Discord IP discovery response.
func discovered(reply []byte) (string, int, error) {
	end := -1
	for i := 8; i < len(reply); i++ {
		if reply[i] == 0 {
			end = i
			break
		}
	}
	if end < 0 || len(reply) < 10 {
		return "", 0, errors.New("malformed Discord IP discovery response")
	}
	return string(reply[8:end]), int(binary.BigEndian.Uint16(reply[len(reply)-2:])), nil
}

// reader dispatches incoming UDP packets to registered listeners and sleeps when idle.
type reader struct {
	log       *zerolog.Logger
	mu        sync.Mutex
	wake      *sync.Cond
	socket    *net.UDPConn
	listeners []listener
	last      int
	running   bool
	ended     bool
	idle      bool
}

// listener pairs a callback with its registration ID.
type listener struct {
	id   int
	take func([]byte)
}

func newReader(logger *zerolog.Logger) *reader {
	r := &reader{log: logger, idle: true}
	r.wake = sync.NewCond(&r.mu)
	go r.run()
	return r
}

// listen registers a packet callback and wakes the reader loop if idle.
func (r *reader) listen(take func([]byte)) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last++
	r.listeners = append(r.listeners, listener{id: r.last, take: take})
	if r.idle {
		r.idle, r.running = false, true
		r.wake.Broadcast()
	}
	return r.last
}

// unlisten removes a listener by ID and pauses the reader when no listeners remain.
func (r *reader) unlisten(id int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, l := range r.listeners {
		if l.id == id {
			r.listeners = slices.Delete(slices.Clone(r.listeners), i, i+1)
			if len(r.listeners) == 0 && r.running {
				r.idle, r.running = true, false
			}
			return
		}
	}
}

// pause stops reading until resume is called.
func (r *reader) pause() {
	r.mu.Lock()
	r.idle, r.running = false, false
	r.mu.Unlock()
}

// resume restarts reading if listeners are registered or force is true.
func (r *reader) resume(force bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return
	}
	if !force && len(r.listeners) == 0 {
		r.idle = true
		return
	}
	r.idle, r.running = false, true
	r.wake.Broadcast()
}

// stop permanently terminates the reader goroutine.
func (r *reader) stop() {
	r.mu.Lock()
	r.ended, r.running = true, true
	r.wake.Broadcast()
	r.mu.Unlock()
}

// use swaps the active UDP socket and wakes the reader loop.
func (r *reader) use(socket *net.UDPConn) {
	r.mu.Lock()
	r.socket = socket
	r.wake.Broadcast()
	r.mu.Unlock()
}

// run reads UDP packets from the active socket and fans them out to listeners.
func (r *reader) run() {
	buf := make([]byte, 2048)
	for {
		r.mu.Lock()
		for !r.ended && (!r.running || r.socket == nil) {
			r.wake.Wait()
		}
		if r.ended {
			r.listeners, r.running = nil, false
			r.mu.Unlock()
			return
		}
		socket := r.socket
		r.mu.Unlock()
		socket.SetReadDeadline(time.Now().Add(30 * time.Second))
		n, err := socket.Read(buf)
		if err != nil {
			if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
				continue
			}
			// Expect read errors when the socket is closed during reconnects, so clear stale reference.
			r.log.Debug().Err(err).Msg("Voice UDP socket read error")
			r.mu.Lock()
			if r.socket == socket {
				r.socket = nil
			}
			r.mu.Unlock()
			continue
		}
		data := slices.Clone(buf[:n])
		r.mu.Lock()
		listeners := slices.Clone(r.listeners)
		r.mu.Unlock()
		for _, l := range listeners {
			func() {
				defer func() {
					if failure := recover(); failure != nil {
						r.log.Error().Str("failure", fmt.Sprint(failure)).Msg("Voice packet listener panicked")
					}
				}()
				l.take(data)
			}()
		}
	}
}
