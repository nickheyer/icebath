package account

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// Kind and id a reference names: the last two parts of a spotify: URI, such as spotify:track:ID or spotify:user:NAME:playlist:ID, or of the
// path of an open.spotify.com address, a part such as intl-de before them left out; false for a bare id
func parts(value string) (kind, id string, ok bool) {
	if rest, uri := strings.CutPrefix(value, "spotify:"); uri {
		fields := strings.Split(rest, ":")
		if len(fields) >= 2 {
			return fields[len(fields)-2], fields[len(fields)-1], true
		}
		return "", "", false
	}
	if !strings.Contains(value, "open.spotify.com") {
		return "", "", false
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	address, err := url.Parse(value)
	if err != nil {
		return "", "", false
	}
	var segments []string
	for _, segment := range strings.Split(address.Path, "/") {
		segment, _, _ = strings.Cut(segment, ";")
		if segment != "" && !strings.HasPrefix(segment, "intl-") {
			segments = append(segments, segment)
		}
	}
	if len(segments) < 2 {
		return "", "", false
	}
	return segments[len(segments)-2], segments[len(segments)-1], true
}

// Refusal of a reference of another kind than the one expected
func mismatch(kind, expected string) error {
	return fmt.Errorf("That is a Spotify %s, not a %s.", kind, expected)
}

// The id a reference names: a bare id, a spotify: URI or an open.spotify.com address; its kind checked when one is expected
func ID(value, expected string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", errors.New("A Spotify id, URI or address is needed.")
	}
	kind, id, ok := parts(cleaned)
	if !ok {
		return cleaned, nil
	}
	if expected != "" && kind != expected {
		return "", mismatch(kind, expected)
	}
	return id, nil
}

// The URI a reference names, a bare id made into one of the kind expected; a reference of no known kind as it is
func URI(value, expected string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", errors.New("A Spotify URI, address or id is needed.")
	}
	kind, id, ok := parts(cleaned)
	switch {
	case ok && expected != "" && kind != expected:
		return "", mismatch(kind, expected)
	case ok:
		return "spotify:" + kind + ":" + id, nil
	case expected != "":
		return "spotify:" + expected + ":" + cleaned, nil
	}
	return cleaned, nil
}

// The URIs the references name, each once in the order first named; at least one is needed
func URIs(values []string, expected string) ([]string, error) {
	var out []string
	for _, value := range values {
		uri, err := URI(value, expected)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, uri) {
			out = append(out, uri)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("At least one Spotify item is needed.")
	}
	return out, nil
}

// Whether the text names something of Spotify by URI or address rather than words to search for
func Reference(value string) bool {
	_, _, ok := parts(strings.TrimSpace(value))
	return ok
}
