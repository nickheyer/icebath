//go:build !windows

package msalruntime

import "unsafe"

// osString is a NUL-terminated UTF-8 byte string on non-Windows platforms.
type osString []byte

func encodeOSString(s string) osString {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func (o osString) ptr() uintptr { return uintptr(unsafe.Pointer(&o[0])) }

// osBuffer is a byte buffer populated by a native string getter.
type osBuffer []byte

func newOSBuffer(n int32) osBuffer { return make([]byte, n) }

func (b osBuffer) ptr() uintptr { return uintptr(unsafe.Pointer(&b[0])) }

// text returns the string up to the first NUL byte.
func (b osBuffer) text() string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// decodeOSString decodes a NUL-terminated string owned by the runtime.
func decodeOSString(p uintptr) string {
	if p == 0 {
		return ""
	}
	base := *(*unsafe.Pointer)(unsafe.Pointer(&p))
	n := 0
	for *(*byte)(unsafe.Add(base, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(base), n))
}
