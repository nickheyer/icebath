package sessions

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const stampLayout = "20060102_150405"

// TestNewIDWidths checks that DefaultHex, GatewayHex and ImportHex each mint the stamp, an underscore and that many lowercase hex digits,
// and that KnownID recognises every minted id
func TestNewIDWidths(t *testing.T) {
	if DefaultHex != 6 || GatewayHex != 8 || ImportHex != 12 {
		t.Fatalf("widths are %d, %d and %d, and the surfaces mint 6, 8 and 12", DefaultHex, GatewayHex, ImportHex)
	}
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.Local)
	for _, width := range []int{DefaultHex, GatewayHex, ImportHex} {
		id := NewID(at, width)
		shape := regexp.MustCompile(`^[0-9]{8}_[0-9]{6}_[0-9a-f]{` + strconv.Itoa(width) + `}$`)
		if !shape.MatchString(id) || !strings.HasPrefix(id, "20260102_030405_") {
			t.Errorf("NewID(2026-01-02 03:04:05, %d) = %q", width, id)
		}
		if !KnownID(id) {
			t.Errorf("KnownID(%q) = false for a minted id", id)
		}
	}
}

// TestNewIDSlicesTheUUID checks that a width past 32 gives all 32 digits, that a negative width drops digits from the end, and that the
// digits come from a version 4 UUID
func TestNewIDSlicesTheUUID(t *testing.T) {
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.Local)
	hexDigits := regexp.MustCompile(`^[0-9a-f]*$`)
	for _, c := range []struct{ width, want int }{
		{0, 0}, {1, 1}, {6, 6}, {13, 13}, {17, 17}, {31, 31}, {32, 32}, {33, 32}, {100, 32},
		{-1, 31}, {-4, 28}, {-31, 1}, {-32, 0}, {-33, 0}, {-100, 0},
	} {
		id := NewID(at, c.width)
		tail, ok := strings.CutPrefix(id, "20260102_030405_")
		if !ok || len(tail) != c.want || !hexDigits.MatchString(tail) {
			t.Errorf("NewID(at, %d) = %q, want the stamp and %d lowercase hex digits", c.width, id, c.want)
			continue
		}
		if c.want > 12 && tail[12] != '4' {
			t.Errorf("NewID(at, %d) = %q has digit 13 %q, want the UUID version 4", c.width, id, tail[12])
		}
		if c.want > 16 && !strings.ContainsRune("89ab", rune(tail[16])) {
			t.Errorf("NewID(at, %d) = %q has digit 17 %q, want the UUID variant 8, 9, a or b", c.width, id, tail[16])
		}
		if !KnownID(id) {
			t.Errorf("KnownID(%q) = false for a minted id", id)
		}
	}
}

// TestNewIDClock checks that a zero time mints with the current time, that the stamp is the local time for any zone the caller gives,
// and that a time outside the years 0 to 9999 still mints a stamp with eight digits for the date
func TestNewIDClock(t *testing.T) {
	before := time.Now()
	id := NewID(time.Time{}, DefaultHex)
	after := time.Now()
	allowed := map[string]bool{}
	for second := before.Truncate(time.Second); !second.After(after); second = second.Add(time.Second) {
		allowed[second.Local().Format(stampLayout)+"_"] = true
	}
	if len(id) < 16 || !allowed[id[:16]] {
		t.Errorf("NewID(zero time) = %q, want a stamp between %s and %s", id, before.Local().Format(stampLayout),
			after.Local().Format(stampLayout))
	}

	instant := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	want := instant.Local().Format(stampLayout) + "_"
	for _, at := range []time.Time{instant, instant.In(time.FixedZone("ahead", 5*60*60)), instant.In(time.FixedZone("behind", -7*60*60))} {
		if id := NewID(at, DefaultHex); !strings.HasPrefix(id, want) {
			t.Errorf("NewID(%s) = %q, want the local stamp %q", at, id, want)
		}
	}

	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(12026, time.January, 2, 3, 4, 5, 0, time.Local), "99991231_235959_"},
		{time.Date(-26, time.January, 2, 3, 4, 5, 0, time.Local), "00000101_000000_"},
		{time.Date(9999, time.December, 31, 23, 59, 59, 0, time.Local), "99991231_235959_"},
		{time.Date(0, time.January, 1, 0, 0, 0, 0, time.Local), "00000101_000000_"},
	} {
		id := NewID(c.at, DefaultHex)
		if !strings.HasPrefix(id, c.want) || !KnownID(id) {
			t.Errorf("NewID(%s) = %q, want the stamp %q", c.at, id, c.want)
		}
	}
}

// TestNewIDRandomTail checks that a thousand ids minted with ImportHex digits at one instant all differ, because an import mints many
// ids within a second
func TestNewIDRandomTail(t *testing.T) {
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.Local)
	seen := map[string]bool{}
	for range 1000 {
		id := NewID(at, ImportHex)
		if seen[id] {
			t.Fatalf("NewID minted %q twice at one instant", id)
		}
		seen[id] = true
	}
}

// TestKnownID checks every id shape the surfaces mint against near misses and arbitrary cells that sit where a salvaged row keeps its id
func TestKnownID(t *testing.T) {
	// indic swaps each ASCII digit for the Arabic-Indic digit with the same value. The stamp, cron, bg and api shapes take any Unicode
	// decimal digit where they want a digit, and a hex digit is always ASCII
	indic := func(ascii string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r - '0' + 0x0660
			}
			return r
		}, ascii)
	}
	known := []string{
		"cron_0b36145ae5c7_20260626_100059",
		"cron_job-1_20260707_195958",
		"bg_124526_be5bed",
		"room_" + strings.Repeat("0123456789abcdef", 2),
		"bg_be5bed",
		"api_1790000000_0123abcd",
		"api-0123456789abcdef",
		"run_" + strings.Repeat("0123456789abcdef", 2),
		"0b36145a-e5c7-4d2a-9f00-0123456789ab",
		"20260102_030405_be5bed",
		"20260102_030405_",
		"20260102_030405_ and any text after the stamp",
		"api_123456789_0123abcd",
		"cron_a.b-c_d_20260101_100500",
		"0b36145a-e5c7-4d2a-bf00-0123456789ab",
		"bg_be5bed\n",
		"cron_job-1_20260707_195958\n",
		"api-0123456789abcdef\n",
		"run_" + strings.Repeat("0123456789abcdef", 2) + "\n",
		"0b36145a-e5c7-4d2a-9f00-0123456789ab\n",
		indic("20260102_030405_") + "be5bed",
		"cron_job-1_" + indic("20260707_195958"),
		"bg_" + indic("124526_") + "be5bed",
		"api_" + indic("1790000000_") + "0123abcd",
	}
	for _, value := range known {
		if !KnownID(value) {
			t.Errorf("KnownID(%q) = false, want true", value)
		}
	}
	unknown := []string{
		"", "s", "session-key", "pre-compress-key",
		"cron", "cron_", "bg_", "room_",
		"cron_job1", "cron_abc", "cron_abc_2026", "cron_abc_20260101",
		"cron_abc_20260101_1005", "cron__20260101_100500",
		"cron_abc_20260101_100500_extra",
		"bg_12345_abcdef", "bg_1234567_abcdef", "bg_123456_abcdeg", "bg_123456_ABCDEF",
		"room_" + strings.Repeat("a", 31), "room_" + strings.Repeat("a", 33), "room_" + strings.Repeat("g", 32),
		"/Users/adam/some/path", "https://example.com", "hello world",
		`{"json": true}`, "vendor/model-b", "assistant",
		"20260101_100500",
		"bg_abcde", "api_123_0123abcd", "api-0123", "run_" + strings.Repeat("a", 31),
		"0b36145a-e5c7-1d2a-9f00-0123456789ab",
		"api_12345678_0123abcd",
		"run_" + strings.Repeat("a", 33),
		"0B36145A-E5C7-4D2A-9F00-0123456789AB",
		"0b36145a-e5c7-4d2a-cf00-0123456789ab",
		"bg_be5bed\n\n",
		"bg_be5bed\r\n",
		"\nbg_be5bed",
		" bg_be5bed",
		"bg_be5be" + string(rune(0xff15)),
		"bg_" + indic("be5bed"),
		"api-" + indic("0123456789abcdef"),
		indic("0b36145a-e5c7-4d2a-9f00-0123456789ab"),
		"2026010_030405_be5bed",
		"20260102-030405_be5bed",
	}
	for _, value := range unknown {
		if KnownID(value) {
			t.Errorf("KnownID(%q) = true, want false", value)
		}
	}
}

// TestIDPattern checks that the pattern reads only the stamp at the start of an id
func TestIDPattern(t *testing.T) {
	for value, want := range map[string]bool{
		"20260102_030405_":         true,
		"20260102_030405_be5bed":   true,
		"20260102_030405_ANYTHING": true,
		"20260102_030405":          false,
		"x20260102_030405_be5bed":  false,
		"2026-01-02_030405_be5bed": false,
	} {
		if got := IDPattern.MatchString(value); got != want {
			t.Errorf("IDPattern.MatchString(%q) = %v, want %v", value, got, want)
		}
	}
}
