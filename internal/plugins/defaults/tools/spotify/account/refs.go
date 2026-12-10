package account

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// Extracts the Spotify entity type and ID from a spotify: URI or open.spotify.com URL, returning ok=false for bare IDs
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

// Returns an error when a reference type does not match expected
func mismatch(kind, expected string) error {
	return fmt.Errorf("That is a Spotify %s, not a %s.", kind, expected)
}

// Extracts the Spotify ID from a bare ID, URI, or URL, validating expected type if set
func ID(value, expected string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", errors.New("A Spotify ID, URI, or URL is required.")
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

// Normalizes a bare ID, URI, or URL into a spotify:<kind>:<id> URI
func URI(value, expected string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", errors.New("A Spotify URI, URL, or ID is required.")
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

// Normalizes a non-empty list of references into deduplicated Spotify URIs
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
		return nil, errors.New("At least one Spotify item is required.")
	}
	return out, nil
}

// Reports whether value is a Spotify URI or URL rather than a search query
func Reference(value string) bool {
	_, _, ok := parts(strings.TrimSpace(value))
	return ok
}
