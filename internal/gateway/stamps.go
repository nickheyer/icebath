package gateway

import (
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// datePrefix matches a timestamp that opens a message: the form dateLine writes, "[Tue 2026-04-28 13:40:53 CEST]", or the ISO form
// "[2026-04-13T17:02:06+0200]", with the space after it.
var datePrefix = lazyRegexp(`^\[(?:[A-Z][a-z]{2} (\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})(?: [A-Za-z0-9_+\-/:]+)?|(\d{4}-\d{2}-\d{2}T[^\]]+))\]\s*`)

// isoForms are the ISO 8601 layouts a timestamp prefix may use: with a numeric or colon offset, with a Z, or without a zone.
var isoForms = []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04:05",
	"2006-01-02T15:04:05.999999999"}

// zoneOf returns the time zone message times are shown in: the profile's own, or the host's local zone.
func zoneOf(cfg *config.Config) *time.Location {
	if zone, err := cfg.Zone(); err == nil && zone != nil {
		return zone
	}
	return time.Local
}

// dateLine formats at as the prefix that tells the agent when a message was sent, such as "[Tue 2026-04-28 13:40:53 CEST]".
func dateLine(at time.Time, zone *time.Location) string {
	return at.In(zone).Format("[Mon 2006-01-02 15:04:05 MST]")
}

// prefixTime parses the time a timestamp prefix match names, reading a time without a zone in zone. It reports false when the prefix
// does not name a real time.
func prefixTime(text string, match []int, zone *time.Location) (time.Time, bool) {
	if match[2] >= 0 {
		at, err := time.ParseInLocation("2006-01-02 15:04:05", text[match[2]:match[3]], zone)
		return at, err == nil
	}
	written := text[match[4]:match[5]]
	for _, layout := range isoForms {
		if at, err := time.ParseInLocation(layout, written, zone); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

// undated strips every timestamp prefix that opens text and returns the text with the time the last one names, the one closest to the
// text, or the zero time when none names a real time. A message keeps no prefix in the chat history however it arrived, so replaying it
// never piles prefixes up.
func undated(text string, zone *time.Location) (string, time.Time) {
	var at time.Time
	prefix := datePrefix()
	for {
		match := prefix.FindStringSubmatchIndex(text)
		if match == nil {
			return text, at
		}
		if parsed, ok := prefixTime(text, match, zone); ok {
			at = parsed
		}
		text = text[match[1]:]
	}
}

// dated returns text with exactly one timestamp prefix, so the agent knows when the message was sent. A prefix text already carried is
// replaced, and the time it named wins over at. A zero at with no prefix leaves text unchanged.
func dated(text string, at time.Time, zone *time.Location) string {
	clean, embedded := undated(text, zone)
	if !embedded.IsZero() {
		at = embedded
	}
	if at.IsZero() {
		return clean
	}
	if strings.TrimSpace(clean) == "" {
		return dateLine(at, zone)
	}
	return dateLine(at, zone) + " " + clean
}
