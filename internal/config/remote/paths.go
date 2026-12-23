package remote

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Path represents a remote config key as a sequence of path segments.
type Path []string

// PathError reports an invalid remote config key path.
type PathError struct{ Message string }

func (e *PathError) Error() string { return e.Message }

// Remote Config key path length and segment limits.
const (
	maxSegments     = 32
	maxSegmentBytes = 256
	maxEncodedBytes = 2048
)

// Encode formats segments as a dot-separated key, escaping backslashes and dots within segments.
func Encode(segments []string) string {
	out := make([]string, len(segments))
	for i, s := range segments {
		out[i] = strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), ".", `\.`)
	}
	return strings.Join(out, ".")
}

// Decode parses an escaped dot-separated key into a validated Path, returning *PathError if malformed.
func Decode(encoded string) (Path, error) {
	var segments []string
	var current strings.Builder
	empty := true
	runes := []rune(encoded)
	for i := 0; i < len(runes); i++ {
		switch ch := runes[i]; ch {
		case '\\':
			if i+1 >= len(runes) || (runes[i+1] != '\\' && runes[i+1] != '.') {
				return nil, &PathError{fmt.Sprintf("Key %s is invalid: a backslash must escape a dot or another backslash.", strconv.Quote(encoded))}
			}
			current.WriteRune(runes[i+1])
			empty = false
			i++
		case '.':
			if empty {
				return nil, &PathError{fmt.Sprintf("Key %s has an empty segment.", strconv.Quote(encoded))}
			}
			segments = append(segments, current.String())
			current.Reset()
			empty = true
		default:
			current.WriteRune(ch)
			empty = false
		}
	}
	if empty {
		return nil, &PathError{fmt.Sprintf("Key %s has an empty segment.", strconv.Quote(encoded))}
	}
	segments = append(segments, current.String())
	if err := validate(segments, encoded); err != nil {
		return nil, err
	}
	return segments, nil
}

// validate enforces segment count, byte length, control-character, and reserved-name constraints.
func validate(segments []string, shown string) error {
	if len(segments) < 1 || len(segments) > maxSegments {
		return &PathError{fmt.Sprintf("Key %s must have between 1 and %d segments.", strconv.Quote(shown), maxSegments)}
	}
	if len(shown) > maxEncodedBytes {
		return &PathError{fmt.Sprintf("Key exceeds the maximum length of %s.", strs.Size(float64(maxEncodedBytes)))}
	}
	for _, seg := range segments {
		if len(seg) < 1 || len(seg) > maxSegmentBytes {
			return &PathError{fmt.Sprintf("Each segment of key %s must be between 1 and %s.", strconv.Quote(shown), strs.Size(float64(maxSegmentBytes)))}
		}
		for _, c := range seg {
			if c < 0x20 || c == 0x7F {
				return &PathError{fmt.Sprintf("Key %s contains an invalid control character.", strconv.Quote(shown))}
			}
		}
		if seg == "__proto__" {
			return &PathError{fmt.Sprintf("Key %s cannot contain a __proto__ segment.", strconv.Quote(shown))}
		}
	}
	return nil
}

// Covers reports whether lock is a segment-wise prefix of path.
func Covers(lock, path []string) bool {
	if len(lock) > len(path) {
		return false
	}
	for i := range lock {
		if lock[i] != path[i] {
			return false
		}
	}
	return true
}

// Lock represents a setting path locked by a higher config level.
type Lock struct {
	Path  Path
	Level string
}

// covering returns the first lock covering path, or false if none matches.
func covering(locks []Lock, path []string) (Lock, bool) {
	for _, l := range locks {
		if Covers(l.Path, path) {
			return l, true
		}
	}
	return Lock{}, false
}

// FromDotted parses a dotted key, falling back to splitting on '.' if escape syntax is invalid.
func FromDotted(dotted string) Path {
	if p, err := Decode(dotted); err == nil {
		return p
	}
	return strings.Split(dotted, ".")
}
