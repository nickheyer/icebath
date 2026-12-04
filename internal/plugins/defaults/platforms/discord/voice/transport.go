// Package voice talks and listens in the voice channels of Discord: it opens Discord's voice gateway for a server, sends and reads
// Opus over the encrypted UDP transport, keeps the end to end encryption of the call with Discord's own library, plays speech in
// 20 millisecond frames and cuts what each person says into recordings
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

// Ways Discord encrypts the transport, in the order this client asks for them
const (
	modeAES    = "aead_aes256_gcm_rtpsize"
	modeChaCha = "aead_xchacha20_poly1305_rtpsize"
)

var modes = []string{modeAES, modeChaCha}

// The first way of encrypting this client knows among those the server offers
func pick(offered []string) (string, error) {
	for _, mode := range modes {
		if slices.Contains(offered, mode) {
			return mode, nil
		}
	}
	return "", fmt.Errorf("Discord does not offer a voice encryption mode that icebath supports, only %v", offered)
}

// Cipher of a way of encrypting, keyed with the secret of the call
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
	return nil, fmt.Errorf("icebath does not know the voice encryption %q", mode)
}

// The nonce one packet is sealed with: its four byte counter, then zeros up to what the cipher takes
func nonce(aead cipher.AEAD, counter []byte) []byte {
	out := make([]byte, aead.NonceSize())
	copy(out, counter)
	return out
}

// Seals the payload of one packet with its header as what is signed beside it, the counter of its nonce after it
func seal(aead cipher.AEAD, header, payload []byte, counter uint32) []byte {
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], counter)
	out := append([]byte{}, header...)
	out = aead.Seal(out, nonce(aead, count[:]), payload, header)
	return append(out, count[:]...)
}

// Header of one packet of Opus the bot sends
func header(sequence uint16, timestamp, ssrc uint32) []byte {
	h := make([]byte, 12)
	h[0], h[1] = 0x80, 0x78
	binary.BigEndian.PutUint16(h[2:], sequence)
	binary.BigEndian.PutUint32(h[4:], timestamp)
	binary.BigEndian.PutUint32(h[8:], ssrc)
	return h
}

// The packet that asks the voice server which address it sees the bot under
func discovery(ssrc uint32) []byte {
	p := make([]byte, 74)
	binary.BigEndian.PutUint16(p[0:], 1)
	binary.BigEndian.PutUint16(p[2:], 70)
	binary.BigEndian.PutUint32(p[4:], ssrc)
	return p
}

// The address and port the voice server answered that packet with
func discovered(reply []byte) (string, int, error) {
	end := -1
	for i := 8; i < len(reply); i++ {
		if reply[i] == 0 {
			end = i
			break
		}
	}
	if end < 0 || len(reply) < 10 {
		return "", 0, errors.New("Discord's voice server answered the address check with something else")
	}
	return string(reply[8:end]), int(binary.BigEndian.Uint16(reply[len(reply)-2:])), nil
}

// Reads the UDP socket of one call and hands each packet to whoever listens, resting while nobody does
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

// One listener of the socket, with the number it is taken off by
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

// Adds a listener, waking a reader that rested for want of one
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

// Takes a listener off, the reader resting once it was the last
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

// Stops the reading until it is resumed
func (r *reader) pause() {
	r.mu.Lock()
	r.idle, r.running = false, false
	r.mu.Unlock()
}

// Goes on reading when anyone listens, or whatever listens when forced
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

// Ends the reader for good
func (r *reader) stop() {
	r.mu.Lock()
	r.ended, r.running = true, true
	r.wake.Broadcast()
	r.mu.Unlock()
}

// The socket read, another with every server the call moves to
func (r *reader) use(socket *net.UDPConn) {
	r.mu.Lock()
	r.socket = socket
	r.wake.Broadcast()
	r.mu.Unlock()
}

// Reads packets while running and hands each to every listener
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
			// A socket closed for the next one reads no more, which the next one mends
			r.log.Debug().Err(err).Msg("The voice socket could not be read")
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
						r.log.Error().Str("failure", fmt.Sprint(failure)).Msg("A voice socket listener failed")
					}
				}()
				l.take(data)
			}()
		}
	}
}
