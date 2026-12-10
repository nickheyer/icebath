package termux

import (
	"cmp"
	"strconv"
	"strings"
)

// Compare orders two Debian version strings ([epoch:]upstream[-revision]) using dpkg rules, returning -1, 0, or 1.
// Epochs and numeric runs compare numerically; non-digits sort tilde before end-of-part, then letters, then other bytes.
func Compare(a, b string) int {
	ae, au, ar := split(a)
	be, bu, br := split(b)
	if c := cmp.Compare(ae, be); c != 0 {
		return c
	}
	if c := compareRun(au, bu); c != 0 {
		return c
	}
	return compareRun(ar, br)
}

// split divides version into epoch, upstream version, and revision at the first colon and last hyphen.
func split(version string) (int, string, string) {
	version = strings.TrimSpace(version)
	epoch := 0
	if head, rest, ok := strings.Cut(version, ":"); ok {
		if n, err := strconv.Atoi(head); err == nil {
			epoch, version = n, rest
		}
	}
	if i := strings.LastIndexByte(version, '-'); i >= 0 {
		return epoch, version[:i], version[i+1:]
	}
	return epoch, version, ""
}

// weight returns the sort key for a non-digit character in Debian version comparison.
func weight(c byte) int {
	switch {
	case c == '~':
		return -1
	case c == 0 || isDigit(c):
		return 0
	case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
		return int(c)
	}
	return int(c) + 256
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// at returns s[i] or 0 if i is past the end of s.
func at(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

// compareRun compares two upstream version or revision strings segment by segment.
func compareRun(a, b string) int {
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for i < len(a) && !isDigit(a[i]) || j < len(b) && !isDigit(b[j]) {
			wa, wb := weight(at(a, i)), weight(at(b, j))
			if wa != wb {
				return cmp.Compare(wa, wb)
			}
			i++
			j++
		}
		for i < len(a) && a[i] == '0' {
			i++
		}
		for j < len(b) && b[j] == '0' {
			j++
		}
		first := 0
		for i < len(a) && isDigit(a[i]) && j < len(b) && isDigit(b[j]) {
			if first == 0 {
				first = cmp.Compare(a[i], b[j])
			}
			i++
			j++
		}
		if i < len(a) && isDigit(a[i]) {
			return 1
		}
		if j < len(b) && isDigit(b[j]) {
			return -1
		}
		if first != 0 {
			return first
		}
	}
	return 0
}
