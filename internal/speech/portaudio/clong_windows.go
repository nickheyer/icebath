//go:build windows

package portaudio

import (
	"strings"

	"golang.org/x/sys/windows"
)

// C long and unsigned long are 32 bits on Windows.
type (
	clong  = int32
	culong = uint32
)

// codePageANSI selects the system ANSI code page (CP_ACP).
const codePageANSI = 0

// deviceName decodes Windows ANSI device names for legacy host APIs, or normalizes UTF-8.
func deviceName(raw string, host int32) string {
	if host == paHostApiTypeIdToHostApiIndex(paMME) || host == paHostApiTypeIdToHostApiIndex(paDirectSound) ||
		host == paHostApiTypeIdToHostApiIndex(paASIO) {
		if name, ok := ansi(raw); ok {
			return name
		}
	}
	return strings.ToValidUTF8(raw, "�")
}

// ansi decodes Windows ANSI code page bytes to UTF-8.
func ansi(raw string) (string, bool) {
	src := []byte(raw)
	if len(src) == 0 || len(src) > 1<<30 {
		return "", false
	}
	n, err := windows.MultiByteToWideChar(codePageANSI, 0, &src[0], int32(len(src)), nil, 0)
	if err != nil || n <= 0 {
		return "", false
	}
	wide := make([]uint16, n)
	if n, err = windows.MultiByteToWideChar(codePageANSI, 0, &src[0], int32(len(src)), &wide[0], n); err != nil || n <= 0 {
		return "", false
	}
	return windows.UTF16ToString(wide[:n]), true
}
