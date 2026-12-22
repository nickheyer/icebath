package botdesktop

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// RFB client message types the input gate frames (RFC 6143 section 7.5 plus the TigerVNC and QEMU extensions noVNC sends).
const (
	rfbSetPixelFormat       = 0
	rfbSetEncodings         = 2
	rfbUpdateRequest        = 3
	rfbKeyEvent             = 4
	rfbPointerEvent         = 5
	rfbClientCutText        = 6
	rfbContinuousUpdates    = 150
	rfbFence                = 248
	rfbSetDesktopSize       = 251
	rfbQEMUClientMessage    = 255
	rfbHandshake            = 12 + 1 + 1
	rfbSetDesktopSizeHeader = 8
	rfbScreenSize           = 16
)

// MaxCutText caps a viewer's clipboard message at TigerVNC's default, the same bound launcher.sh passes to Xvnc as -MaxCutText.
const MaxCutText = 256 * 1024

// ErrCutTextTooLarge refuses a clipboard message that declares a length over MaxCutText, before its payload is buffered.
var ErrCutTextTooLarge = errors.New("The clipboard message is too large.")

// rfbFixed holds the total length of each fixed-size client message, type byte included.
var rfbFixed = [256]int{rfbSetPixelFormat: 20, rfbUpdateRequest: 10, rfbKeyEvent: 8, rfbPointerEvent: 6, rfbContinuousUpdates: 10,
	rfbQEMUClientMessage: 12}

// rfbInput marks the client messages that act on the screen: keys, pointer, clipboard, framebuffer resize and QEMU extended keys.
var rfbInput = [256]bool{rfbKeyEvent: true, rfbPointerEvent: true, rfbClientCutText: true, rfbSetDesktopSize: true, rfbQEMUClientMessage: true}

// RFBFilter parses the viewer-to-screen RFB stream and keeps only what a viewer may send. Xvnc runs with SecurityTypes None, so the
// handshake is a fixed 12-byte version, a 1-byte security choice and the 1-byte ClientInit. After it, every input message passes only
// while allow reports true. allow is asked per message, so a lease change applies to the very next key or pointer event. RFB messages
// do not align with transport frames, so Feed accepts arbitrary chunks.
type RFBFilter struct {
	allow     func() bool
	buf       []byte
	handshake int
}

// NewRFBFilter returns a filter that forwards input messages only while allow reports true.
func NewRFBFilter(allow func() bool) *RFBFilter {
	return &RFBFilter{allow: allow, handshake: rfbHandshake}
}

// Feed adds chunk to the stream and returns the bytes allowed to reach the screen. An error means the stream cannot be framed safely
// (an unknown message type, which could hide input behind it, or an oversized clipboard) and the viewer must be disconnected.
func (f *RFBFilter) Feed(chunk []byte) ([]byte, error) {
	f.buf = append(f.buf, chunk...)
	rest := f.buf
	var out []byte
	if f.handshake > 0 {
		take := min(f.handshake, len(rest))
		if take > 0 {
			out = append(out, rest[:take]...)
			f.handshake -= take
			// The ClientInit shared flag is forced on, so a human viewer never disconnects the agent's watcher or another observer.
			if f.handshake == 0 {
				out[len(out)-1] = 1
			}
			rest = rest[take:]
		}
	}
	for f.handshake == 0 && len(rest) > 0 {
		n, err := messageLength(rest)
		if err != nil {
			f.buf = f.buf[:0]
			return out, err
		}
		if n == 0 || len(rest) < n {
			break
		}
		msg := rest[:n]
		rest = rest[n:]
		if rfbInput[msg[0]] && !f.allow() {
			continue
		}
		out = append(out, msg...)
	}
	// Keep only the unframed tail, moved to the front so the buffer does not grow across chunks.
	f.buf = append(f.buf[:0], rest...)
	return out, nil
}

// messageLength returns the total length of the message at the head of buf, or 0 while its header is still incomplete.
func messageLength(buf []byte) (int, error) {
	t := buf[0]
	if n := rfbFixed[t]; n > 0 {
		return n, nil
	}
	switch t {
	case rfbSetEncodings:
		if len(buf) < 4 {
			return 0, nil
		}
		return 4 + 4*int(binary.BigEndian.Uint16(buf[2:4])), nil
	case rfbClientCutText:
		if len(buf) < 8 {
			return 0, nil
		}
		// Extended clipboard messages declare a negative length with the same number of bytes following.
		n := int64(int32(binary.BigEndian.Uint32(buf[4:8])))
		if n < 0 {
			n = -n
		}
		if n > MaxCutText {
			return 0, ErrCutTextTooLarge
		}
		return 8 + int(n), nil
	case rfbFence:
		if len(buf) < 9 {
			return 0, nil
		}
		return 9 + int(buf[8]), nil
	case rfbSetDesktopSize:
		if len(buf) < rfbSetDesktopSizeHeader {
			return 0, nil
		}
		return rfbSetDesktopSizeHeader + rfbScreenSize*int(buf[6]), nil
	}
	return 0, fmt.Errorf("The viewer sent RFB client message type %d, which the input gate cannot frame.", t)
}
