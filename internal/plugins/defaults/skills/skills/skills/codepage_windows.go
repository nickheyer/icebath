//go:build windows

package skills

import (
	"errors"
	"strconv"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows code page constants and flags matching CPython's decode_code_page_stateful.
const (
	cpACP             = 0
	cpOEMCP           = 1
	cpUTF7            = 65000
	cpUTF8            = 65001
	mbErrInvalidChars = 0x08
	wcErrInvalidChars = 0x80
	wcNoBestFitChars  = 0x400
	// CPython DECODING_CHUNK_SIZE (INT_MAX/4): split long inputs between complete sequences.
	codePageChunk = 536870911
)

// kernel32 WideCharToMultiByte, resolved on its first Find or Call.
var wideCharToMultiByte = windows.NewLazySystemDLL("kernel32.dll").NewProc("WideCharToMultiByte")

// codePageModule resolves mbcs and oem to the system ANSI and OEM code pages.
func codePageModule(module string) (codec, bool) {
	switch module {
	case "mbcs":
		return codec{kind: decodedCodec, decode: codePage(cpACP)}, true
	case "oem":
		return codec{kind: decodedCodec, decode: codePage(cpOEMCP)}, true
	}
	return codec{}, false
}

// codePageNamed implements CPython's Windows code page search function for cpXXXX names.
func codePageNamed(name string) (codec, bool) {
	lowered := strings.Map(func(r rune) rune {
		switch {
		case r == ' ' || r == '-':
			return '_'
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return r
	}, name)
	digits, ok := strings.CutPrefix(lowered, "cp")
	if !ok || !pythonInt(digits) {
		return codec{}, false
	}
	n, err := strconv.ParseUint(strings.ReplaceAll(digits, "_", ""), 10, 64)
	if err != nil || n > 1<<31-1 {
		return codec{}, false
	}
	cp := uint32(n)
	flags := uintptr(wcNoBestFitChars)
	switch cp {
	case cpUTF8:
		flags = wcErrInvalidChars
	case cpUTF7:
		flags = 0
	}
	if wideCharToMultiByte.Find() != nil {
		return codec{}, false
	}
	x := []uint16{'x'}
	var used int32
	usedAt := uintptr(unsafe.Pointer(&used))
	if cp == cpUTF7 || cp == cpUTF8 {
		usedAt = 0
	}
	r, _, err := wideCharToMultiByte.Call(uintptr(cp), flags, uintptr(unsafe.Pointer(&x[0])), 1, 0, 0, 0, usedAt)
	switch {
	case int32(r) > 0 && used == 0:
		return codec{kind: decodedCodec, decode: codePage(cp)}, true
	case int32(r) > 0 || errors.Is(err, windows.ERROR_NO_UNICODE_TRANSLATION):
		return codec{kind: refusedCodec}, true
	}
	return codec{}, false
}

// pythonInt reports whether s is an unsigned Python integer literal (digits with single internal underscores).
func pythonInt(s string) bool {
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' || strings.Contains(s, "__") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && s[i] != '_' {
			return false
		}
	}
	return true
}

// codePage decodes raw bytes via Windows MultiByteToWideChar in strict and replace modes.
func codePage(cp uint32) func([]byte) decoded {
	return func(raw []byte) decoded {
		_, strict := codePageDecode(cp, raw, false)
		units, replace := codePageDecode(cp, raw, true)
		return decoded{text: string(utf16.Decode(units)), strict: strict, replace: replace}
	}
}

// codePageDecode implements CPython's decode_code_page_stateful in strict or replace mode.
func codePageDecode(cp uint32, raw []byte, replace bool) ([]uint16, failure) {
	var units []uint16
	for len(raw) > 0 {
		chunk, final := raw, true
		if len(raw) > codePageChunk {
			chunk, final = raw[:codePageChunk], false
		}
		n, err := codePageStrict(cp, chunk, &units)
		if err != nil {
			if !errors.Is(err, windows.ERROR_NO_UNICODE_TRANSLATION) {
				return units, internalFailure
			}
			if !replace && final {
				return units, unicodeFailure
			}
			var f failure
			n, f = codePageErrors(cp, chunk, final, replace, &units)
			if f != noFailure {
				return units, f
			}
			if n == 0 {
				// Chunk > 500 MB containing only an incomplete trailing sequence; CPython asserts this is unreachable.
				return units, unicodeFailure
			}
		}
		raw = raw[n:]
	}
	return units, noFailure
}

// codePageStrict runs MultiByteToWideChar with MB_ERR_INVALID_CHARS, retrying without flags if rejected.
func codePageStrict(cp uint32, in []byte, units *[]uint16) (int, error) {
	flags := uint32(mbErrInvalidChars)
	for {
		n, err := windows.MultiByteToWideChar(cp, flags, &in[0], int32(len(in)), nil, 0)
		if n > 0 {
			buf := make([]uint16, n)
			m, err := windows.MultiByteToWideChar(cp, flags, &in[0], int32(len(in)), &buf[0], n)
			if m <= 0 {
				return 0, err
			}
			*units = append(*units, buf[:m]...)
			return len(in), nil
		}
		if flags == 0 || !errors.Is(err, windows.ERROR_INVALID_FLAGS) {
			return 0, err
		}
		flags = 0
	}
}

// codePageErrors decodes one character at a time, replacing invalid sequences with U+FFFD or deferring trailing fragments across chunks.
func codePageErrors(cp uint32, in []byte, final, replace bool, units *[]uint16) (int, failure) {
	flags := uint32(mbErrInvalidChars)
	var buffer [2]uint16
	at := 0
	for at < len(in) {
		insize := 1
		var outsize int32
		for {
			var err error
			outsize, err = windows.MultiByteToWideChar(cp, flags, &in[at], int32(insize), &buffer[0], int32(len(buffer)))
			if outsize > 0 {
				break
			}
			if errors.Is(err, windows.ERROR_INVALID_FLAGS) && flags != 0 {
				flags = 0
				continue
			}
			if !errors.Is(err, windows.ERROR_NO_UNICODE_TRANSLATION) && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
				return at, internalFailure
			}
			insize++
			if insize > 4 || at+insize > len(in) {
				break
			}
		}
		if outsize <= 0 {
			if at+insize >= len(in) && !final {
				break
			}
			if !replace {
				return at, unicodeFailure
			}
			*units = append(*units, 0xfffd)
			at++
			continue
		}
		*units = append(*units, buffer[:outsize]...)
		at += insize
	}
	return at, noFailure
}
