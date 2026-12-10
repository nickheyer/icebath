package transport

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Time a server spends reading a long prompt, counted from the progress it streams before the first token. A stretch counts only when the
// server reports more of the prompt read than before, and only as long as the smaller of the wall time since the last report and the
// server's own reading time, so time spent queued or loading the model never counts
type ReadingClock struct {
	mark      time.Time
	processed int64
	serverMS  int64
	// Spent is the reading counted so far
	Spent time.Duration
}

// NewReadingClock returns the reading clock of a request sent at started.
func NewReadingClock(started time.Time) *ReadingClock {
	return &ReadingClock{mark: started, processed: -1}
}

// Tick counts the reading up to a progress report that came at now. It returns the stretch counted and true when the report read more of
// the prompt than the one before, and false with no time for a report that read nothing new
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

// WithReading returns a context whose requests tell hear each stretch of prompt reading, and then the hook the context already had, so a
// helper call inside a compression extends both its own time limit and the compression's deadline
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

// Reading returns the hook that hears the prompt reading of requests made with the context, nil when nothing listens.
func Reading(ctx context.Context) func(time.Duration) {
	hear, _ := ctx.Value(readingKey{}).(func(time.Duration))
	return hear
}

// ProgressPercent returns the share of the prompt a progress report says the server has read, 0 to 100, and false for a report without a
// usable total. The counts may be numbers or numeric text
func ProgressPercent(progress map[string]any) (int, bool) {
	total, okTotal := countOrZero(progress["total"])
	processed, okProcessed := countOrZero(progress["processed"])
	if !okTotal || !okProcessed || total <= 0 {
		return 0, false
	}
	return int(min(100, max(0, math.RoundToEven(float64(processed)/float64(total)*100)))), true
}

// readCount returns the whole number a progress report gives under key, false when the key is missing or holds no number.
func readCount(progress map[string]any, key string) (int64, bool) {
	v, ok := progress[key]
	if !ok {
		return 0, false
	}
	return asInteger(v)
}

// countOrZero returns a count that is 0 when the value is missing, zero, false or empty, false for any other value that holds no number.
func countOrZero(v any) (int64, bool) {
	if !truthyJSON(v) {
		return 0, true
	}
	return asInteger(v)
}

// truthyJSON reports whether a decoded JSON value counts as given: a number other than zero, true, or a text, list or map that holds
// something.
func truthyJSON(v any) bool {
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		return err != nil || f != 0
	}
	return config.Truthy(v)
}

// asInteger returns a value as a whole number: a number cut toward zero, true as 1 and false as 0, or decimal text. It returns false for
// anything else. A count past what an int64 holds is held at its limit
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

// cutFloat returns a number cut toward zero, held at the limits of an int64, and false for a number that is not finite.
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

// integerText reads decimal text the way a whole number is read from text: spaces around it, a sign, then digits of any script with single
// underscores between them.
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

// decimalDigit returns the value of a decimal digit of any script, -1 for any other character. Decimal digits come in runs of ten that
// start at zero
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

// pythonSpace reports whether a character is a space that text around a number may hold: Unicode spaces and the separators 0x1c to 0x1f.
func pythonSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}
