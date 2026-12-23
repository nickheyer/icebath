package transport

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// ReadingClock measures server prompt-reading time from prefill progress events,
// excluding queuing and model-loading overhead by clamping to the minimum of wall and server delta.
type ReadingClock struct {
	mark      time.Time
	processed int64
	serverMS  int64
	// Spent accumulates counted prompt-reading duration.
	Spent time.Duration
}

// NewReadingClock creates a ReadingClock initialized at started.
func NewReadingClock(started time.Time) *ReadingClock {
	return &ReadingClock{mark: started, processed: -1}
}

// Tick advances the clock on a progress report at now, returning the newly counted duration if progress increased.
func (c *ReadingClock) Tick(progress map[string]any, now time.Time) (time.Duration, bool) {
	wall := now.Sub(c.mark)
	c.mark = now
	processed, ok := readCount(progress, "processed")
	if !ok || processed <= c.processed {
		return 0, false
	}
	spent := wall
	if ms, timed := readCount(progress, "time_ms"); timed {
		server := (float64(ms) - float64(c.serverMS)) * float64(time.Millisecond)
		c.serverMS = ms
		switch {
		case server <= 0:
			spent = 0
		case server < float64(wall):
			spent = time.Duration(server)
		}
	}
	c.processed = processed
	spent = max(0, spent)
	c.Spent += spent
	return spent, true
}

type readingKey struct{}

// WithReading attaches a prompt-reading callback to ctx, chaining any outer callback already present.
func WithReading(ctx context.Context, hear func(time.Duration)) context.Context {
	if hear == nil {
		return ctx
	}
	if outer := Reading(ctx); outer != nil {
		inner := hear
		hear = func(d time.Duration) {
			inner(d)
			outer(d)
		}
	}
	return context.WithValue(ctx, readingKey{}, hear)
}

// Reading returns the prompt-reading callback attached to ctx, or nil if unset.
func Reading(ctx context.Context) func(time.Duration) {
	hear, _ := ctx.Value(readingKey{}).(func(time.Duration))
	return hear
}

// ProgressPercent computes the completion percentage (0-100) from a server progress payload, or false if invalid.
func ProgressPercent(progress map[string]any) (int, bool) {
	total, okTotal := countOrZero(progress["total"])
	processed, okProcessed := countOrZero(progress["processed"])
	if !okTotal || !okProcessed || total <= 0 {
		return 0, false
	}
	return int(min(100, max(0, math.RoundToEven(float64(processed)/float64(total)*100)))), true
}

// readCount parses an integer field from progress, returning false if missing or non-numeric.
func readCount(progress map[string]any, key string) (int64, bool) {
	v, ok := progress[key]
	if !ok {
		return 0, false
	}
	return asInteger(v)
}

// countOrZero parses v as an integer, treating nil, zero, false, or empty values as 0.
func countOrZero(v any) (int64, bool) {
	if !truthyJSON(v) {
		return 0, true
	}
	return asInteger(v)
}

// truthyJSON reports whether v is a non-zero JSON number or truthy value.
func truthyJSON(v any) bool {
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		return err != nil || f != 0
	}
	return config.Truthy(v)
}

// asInteger converts numeric, boolean, or decimal string values into int64, clamping out-of-range values.
func asInteger(v any) (int64, bool) {
	switch n := v.(type) {
	case nil:
		return 0, false
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		return cutFloat(f)
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return value.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return int64(min(value.Uint(), math.MaxInt64)), true
	case reflect.Float32, reflect.Float64:
		return cutFloat(value.Float())
	case reflect.Bool:
		if value.Bool() {
			return 1, true
		}
		return 0, true
	case reflect.String:
		return integerText(value.String())
	}
	return 0, false
}

// cutFloat truncates f toward zero and clamps to int64 bounds, returning false for NaN or infinity.
func cutFloat(f float64) (int64, bool) {
	switch {
	case math.IsNaN(f) || math.IsInf(f, 0):
		return 0, false
	case f >= math.MaxInt64:
		return math.MaxInt64, true
	case f <= math.MinInt64:
		return math.MinInt64, true
	}
	return int64(f), true
}

// integerText parses signed decimal integers (including Unicode digits and single underscores) from text.
func integerText(text string) (int64, bool) {
	text = strings.TrimFunc(text, pythonSpace)
	negative := false
	if text != "" && (text[0] == '+' || text[0] == '-') {
		negative = text[0] == '-'
		text = text[1:]
	}
	const limit = uint64(1) << 63
	var magnitude uint64
	digits, underscore := 0, false
	for _, r := range text {
		if r == '_' {
			if digits == 0 || underscore {
				return 0, false
			}
			underscore = true
			continue
		}
		d := decimalDigit(r)
		if d < 0 {
			return 0, false
		}
		digits, underscore = digits+1, false
		if magnitude <= (limit-uint64(d))/10 {
			magnitude = magnitude*10 + uint64(d)
		} else {
			magnitude = limit
		}
	}
	if digits == 0 || underscore {
		return 0, false
	}
	if negative {
		if magnitude >= limit {
			return math.MinInt64, true
		}
		return -int64(magnitude), true
	}
	return int64(min(magnitude, math.MaxInt64)), true
}

// decimalDigit returns the 0-9 digit value for Unicode decimal runes, or -1 for non-digits.
func decimalDigit(r rune) int {
	if r >= '0' && r <= '9' {
		return int(r - '0')
	}
	if !unicode.IsDigit(r) {
		return -1
	}
	start := r
	for unicode.IsDigit(start - 1) {
		start--
	}
	return int(r-start) % 10
}

// pythonSpace reports whether r matches Python str.strip() whitespace (Unicode spaces plus 0x1c-0x1f).
func pythonSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}
