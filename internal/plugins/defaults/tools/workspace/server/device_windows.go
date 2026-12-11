package server

import (
	"path/filepath"
	"strings"
)

// deviceNames are the names Windows maps to devices in every folder, with or without an extension.
var deviceNames = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true, "conin$": true, "conout$": true, "clock$": true}

// device returns why Windows would not treat p as an ordinary file on a local drive, or "": a device or network path rather than a
// drive letter, a device name such as NUL or COM1 in any element, an alternate data stream (a colon after the drive), or an element
// ending in a dot or space, which Windows drops so the name aliases another file.
func device(p string) string {
	volume := filepath.VolumeName(p)
	if len(volume) != 2 || volume[1] != ':' || strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return "Only paths on a local drive, such as C:\\work, can be opened."
	}
	for _, element := range strings.FieldsFunc(p[len(volume):], func(r rune) bool { return r == '\\' || r == '/' }) {
		if strings.ContainsRune(element, ':') {
			return "Alternate data streams cannot be opened."
		}
		if strings.HasSuffix(element, ".") && element != "." && element != ".." || strings.HasSuffix(element, " ") {
			return "A name ending in a dot or a space cannot be opened, because Windows reads it as another name."
		}
		stem, _, _ := strings.Cut(strings.ToLower(element), ".")
		stem = strings.TrimRight(stem, " ")
		if deviceNames[stem] || isPort(stem) {
			return "Device names such as NUL or COM1 cannot be opened."
		}
	}
	return ""
}

// isPort reports whether stem is COM or LPT followed by one digit or superscript digit, which Windows maps to a device.
func isPort(stem string) bool {
	for _, prefix := range []string{"com", "lpt"} {
		if rest, ok := strings.CutPrefix(stem, prefix); ok && (len(rest) == 1 && rest[0] >= '0' && rest[0] <= '9' ||
			rest == "\u00b9" || rest == "\u00b2" || rest == "\u00b3") {
			return true
		}
	}
	return false
}
