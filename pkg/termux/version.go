package termux

import (
	"cmp"
	"strconv"
	"strings"
)

// Order of two Debian versions as dpkg orders them, [epoch:]upstream[-revision]: negative when a is older than b, zero when they are the
// same, positive when it is newer. Epochs compare as numbers. The upstream versions, then the revisions (none being 0), compare part by
// part: the text before the next digit with letters before every other character and a tilde before anything, even the end, then the
// digits as a number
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

// Epoch, upstream version and revision of a version, split at the first colon and the last hyphen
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

// Weight of one character of the text between digits: a tilde first, then the end of the part and digits, then letters, then the rest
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

// Character of a string at an index, zero past its end
func at(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

// Order of two upstream versions or two revisions, part by part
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
