//go:build !windows

package portaudio

import "strings"

// C long and unsigned long match pointer width on non-Windows Unix platforms.
type (
	clong  = int
	culong = uint
)

// deviceName normalizes invalid UTF-8 bytes in a device name.
func deviceName(raw string, _ int32) string { return strings.ToValidUTF8(raw, "�") }
