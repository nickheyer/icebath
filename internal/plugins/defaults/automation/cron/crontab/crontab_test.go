package crontab

import (
	"hash/crc32"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

func wall(y int, m time.Month, d, h, mi, s int) time.Time {
	return time.Date(y, m, d, h, mi, s, 0, time.UTC)
}

func zoneOf(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// The moment of a wall clock in the zone, its second coming when it comes twice and second is asked
func reading(t *testing.T, loc *time.Location, text string, second bool) time.Time {
	t.Helper()
	naive, err := time.Parse("2006-01-02T15:04:05", text)
	if err != nil {
		t.Fatal(err)
	}
	first, later := inZone(naive, loc)
	if second {
		return later
	}
	return first
}

// Alpha's refusals, H refused as alpha refuses it when no job's id is given
func TestRefusedInWords(t *testing.T) {
	for _, text := range []string{"", "0 9 * *", "0 9 * * FUNDAY", "60 * * * *", "* 24 * * *", "* * 32 * *", "* * * 13 *", "* * * * 8",
		"*/0 * * * *", "a b c d e f g h", "0 9 * * 5#6", "H * * * *", "0 9 1W,2 * *", "0 9 ? * 1?", "? 9 * * *", "0 9 * * 1,fri#2",
		"0 9 * * * 0 1960", "H(30-10) * * * *", "-5 * * * *"} {
		if _, err := Parse(text, ""); err == nil {
			t.Errorf("Parse(%q) accepted", text)
		}
	}
	_, err := Parse("0 9 * * funday", "job")
	if err == nil || !strings.Contains(err.Error(), "day of the week field") || !strings.Contains(err.Error(), `"funday" is not a day`) {
		t.Fatalf("a wrong day said %v", err)
	}
	_, err = Parse("0 9 *", "job")
	if err == nil || !strings.Contains(err.Error(), "This one has 3.") {
		t.Fatalf("a short expression said %v", err)
	}
}

// Alpha's documented forms, and the names, H and 5L this tree takes beside them
func TestAcceptedForms(t *testing.T) {
	for _, text := range []string{"0 9 * * *", "0 9 * * MON", "*/15 9-17 * * MON-FRI", "0 9 1 JAN *", "0 9 * * MON,WED,FRI", "0 9 * * 7",
		"0 9 L * *", "0 9 * * 1#2", "0 9 ? * ?", "0 0 * * 0 30", "0 0 1 1 * 0 2030", "@daily", "30 1 * * *", "0 9-17/2 * * *",
		"5/15 * * * *", "0 9 * * monday", "0 9 1 january *", "0 9 * * L5", "0 9 * * 5L", "0 9 * * fri#2", "0 9 15W * *", "0 9 W15 * *",
		"H H * * *", "H(0-29)/10 * * * *", "R 9 * * *", "0 22-2 * * *", "0 9 * * fri-mon", "0 9 * * mon-wed#1", "@weekly", "@annually"} {
		if _, err := Parse(text, "job"); err != nil {
			t.Errorf("Parse(%q): %v", text, err)
		}
	}
}

// Alpha's table of next fires, copied, and the forms beside them
func TestNextFires(t *testing.T) {
	cases := []struct {
		text       string
		from, want time.Time
	}{
		{"0 9 * * *", wall(2026, 3, 7, 9, 0, 0), wall(2026, 3, 8, 9, 0, 0)},
		{"0 9 * * *", wall(2026, 3, 7, 9, 0, 30), wall(2026, 3, 8, 9, 0, 0)},
		{"0 9 * * *", wall(2026, 3, 7, 8, 59, 59), wall(2026, 3, 7, 9, 0, 0)},
		{"*/15 9-17 * * MON-FRI", wall(2026, 8, 22, 10, 0, 0), wall(2026, 8, 24, 9, 0, 0)},
		{"0 7 * * 1-5", wall(2026, 8, 22, 6, 0, 0), wall(2026, 8, 24, 7, 0, 0)},
		{"0 9 1 JAN *", wall(2026, 2, 1, 0, 0, 0), wall(2027, 1, 1, 9, 0, 0)},
		{"0 9 L * *", wall(2026, 2, 10, 0, 0, 0), wall(2026, 2, 28, 9, 0, 0)},
		{"0 9 L * *", wall(2028, 2, 10, 0, 0, 0), wall(2028, 2, 29, 9, 0, 0)},
		{"0 9 * * 1#2", wall(2026, 8, 1, 0, 0, 0), wall(2026, 8, 10, 9, 0, 0)},
		{"0 9 15 * 1", wall(2026, 8, 11, 0, 0, 0), wall(2026, 8, 15, 9, 0, 0)},
		{"0 9 15 * 1", wall(2026, 8, 16, 0, 0, 0), wall(2026, 8, 17, 9, 0, 0)},
		{"0 9 * * 7", wall(2026, 8, 20, 0, 0, 0), wall(2026, 8, 23, 9, 0, 0)},
		{"0 0 * * 0 30", wall(2026, 8, 23, 0, 0, 0), wall(2026, 8, 23, 0, 0, 30)},
		{"0 0 1 1 * 0 2030", wall(2026, 1, 1, 0, 0, 0), wall(2030, 1, 1, 0, 0, 0)},
		{"5/15 * * * *", wall(2026, 1, 1, 0, 0, 0), wall(2026, 1, 1, 0, 5, 0)},
		{"5/15 * * * *", wall(2026, 1, 1, 0, 5, 0), wall(2026, 1, 1, 0, 20, 0)},
		{"0 9-17/2 * * *", wall(2026, 1, 1, 9, 0, 0), wall(2026, 1, 1, 11, 0, 0)},
		{"@hourly", wall(2026, 1, 1, 9, 10, 0), wall(2026, 1, 1, 10, 0, 0)},
		{"* * * * *", wall(2026, 11, 1, 1, 59, 0), wall(2026, 11, 1, 2, 0, 0)},
		// The weekday nearest a day: the 15th of August 2026 is a Saturday, the 1st too, and the 31st of May a Sunday
		{"0 9 15W * *", wall(2026, 8, 1, 0, 0, 0), wall(2026, 8, 14, 9, 0, 0)},
		{"0 9 1W * *", wall(2026, 7, 31, 12, 0, 0), wall(2026, 8, 3, 9, 0, 0)},
		{"0 9 31W * *", wall(2026, 5, 1, 0, 0, 0), wall(2026, 5, 29, 9, 0, 0)},
		// The last Friday, written both ways, and the second one by name
		{"0 9 * * L5", wall(2026, 8, 1, 0, 0, 0), wall(2026, 8, 28, 9, 0, 0)},
		{"0 9 * * 5L", wall(2026, 8, 1, 0, 0, 0), wall(2026, 8, 28, 9, 0, 0)},
		{"0 9 * * fri#2", wall(2026, 8, 1, 0, 0, 0), wall(2026, 8, 14, 9, 0, 0)},
		// Ranges that wrap past the end of the field
		{"0 22-2 * * *", wall(2026, 1, 1, 3, 0, 0), wall(2026, 1, 1, 22, 0, 0)},
		{"0 22-2 * * *", wall(2026, 1, 1, 23, 30, 0), wall(2026, 1, 2, 0, 0, 0)},
		{"0 9 * * fri-mon", wall(2026, 8, 5, 12, 0, 0), wall(2026, 8, 7, 9, 0, 0)},
		// Seconds
		{"* * * * * */20", wall(2026, 1, 1, 0, 0, 5), wall(2026, 1, 1, 0, 0, 20)},
		// Whole names
		{"0 9 * * monday", wall(2026, 8, 5, 0, 0, 0), wall(2026, 8, 10, 9, 0, 0)},
		{"@weekly", wall(2026, 8, 5, 0, 0, 0), wall(2026, 8, 9, 0, 0, 0)},
	}
	for _, c := range cases {
		e, err := Parse(c.text, "job")
		if err != nil {
			t.Fatalf("parse %q: %v", c.text, err)
		}
		got, err := e.Next(c.from)
		if err != nil {
			t.Fatalf("next %q from %v: %v", c.text, c.from, err)
		}
		if !got.Equal(c.want) {
			t.Errorf("Next(%q, %v) = %v, want %v", c.text, c.from, got, c.want)
		}
	}
	for _, text := range []string{"0 0 31 2 *", "0 0 1 1 * 0 2020"} {
		e, err := Parse(text, "job")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Next(wall(2026, 1, 1, 0, 0, 0)); err == nil {
			t.Fatalf("%q found a run it never has", text)
		}
	}
}

// Alpha's rule for a time a change of the clock skips or repeats, in Toronto
func TestDaylightSaving(t *testing.T) {
	toronto := zoneOf(t, "America/Toronto")
	morning, _ := Parse("0 9 * * *", "job")
	for _, base := range []string{"2026-03-07T09:00:00-05:00", "2026-10-31T09:00:00-04:00"} {
		at, _ := time.Parse(time.RFC3339, base)
		next, err := morning.After(at, toronto)
		if wall := next.In(toronto); err != nil || wall.Hour() != 9 || wall.Minute() != 0 {
			t.Fatalf("a day the clock changes: %v, %v", wall, err)
		}
	}
	// A whole year of mornings never drifts off 09:00
	last := time.Date(2026, 1, 1, 9, 0, 0, 0, toronto)
	for range 365 {
		next, err := morning.After(last, toronto)
		if wall := next.In(toronto); err != nil || wall.Hour() != 9 || wall.Minute() != 0 {
			t.Fatalf("drift after %v: %v, %v", last, wall, err)
		}
		last = next
	}
	// From the second coming of 01:15, the second coming of 01:30
	half, _ := Parse("30 1 * * *", "job")
	base := reading(t, toronto, "2026-11-01T01:15:00", true)
	next, err := half.After(base, toronto)
	if err != nil || !next.After(base) || next.In(toronto).Hour() != 1 || next.In(toronto).Minute() != 30 {
		t.Fatalf("from the second 01:15: %v, %v", next, err)
	}
	// Every minute from the first 01:59 goes forward
	every, _ := Parse("* * * * *", "job")
	base = reading(t, toronto, "2026-11-01T01:59:00", false)
	if next, err := every.After(base, toronto); err != nil || !next.After(base) {
		t.Fatalf("every minute from 01:59: %v, %v", next, err)
	}
	// A time that comes twice runs once, at its first coming, and next the day after
	midnight := time.Date(2026, 11, 1, 0, 0, 0, 0, toronto)
	first, _ := half.After(midnight, toronto)
	if !first.Equal(reading(t, toronto, "2026-11-01T01:30:00", false)) {
		t.Fatalf("01:30 on the night it comes twice ran at %v, want its first coming", first)
	}
	if then, _ := half.After(first, toronto); then.In(toronto).Day() != 2 {
		t.Fatalf("after the first 01:30 it ran again at %v, want the next day", then)
	}
	// A time the clock skips runs at it read in the offset before the change: 02:30 on the spring-forward night is 03:30
	skipped, _ := Parse("30 2 * * *", "job")
	at, _ := skipped.After(time.Date(2026, 3, 8, 0, 0, 0, 0, toronto), toronto)
	if wall := at.In(toronto); wall.Day() != 8 || wall.Hour() != 3 || wall.Minute() != 30 {
		t.Fatalf("02:30 on the spring-forward night ran at %v, want 03:30", wall)
	}
	if fires := morning.Fires(time.Date(2026, 3, 7, 12, 0, 0, 0, toronto), toronto, 3); len(fires) != 3 || fires[0].Day() != 8 ||
		fires[2].Day() != 10 {
		t.Fatalf("the next three fires: %v", fires)
	}
}

// H stays with the job's id by croniter's rule; R draws within its range at each expansion
func TestHashAndRandom(t *testing.T) {
	crc := crc32.ChecksumIEEE([]byte("job-a"))
	e, err := Parse("H H * * *", "job-a")
	if err != nil {
		t.Fatal(err)
	}
	if minute, hour := e.fields[minuteField].numbers(), e.fields[hourField].numbers(); minute[0] != int(crc%60) || hour[0] != int((crc>>1)%24) {
		t.Fatalf("H H for job-a is %v %v, want %d %d", minute, hour, crc%60, (crc>>1)%24)
	}
	again, _ := Parse("H H * * *", "job-a")
	if again.fields[minuteField][0] != e.fields[minuteField][0] {
		t.Fatal("H moved between two readings for one job")
	}
	stepped, _ := Parse("H(30-59)/10 * * * *", "job-a")
	if ms := stepped.fields[minuteField].numbers(); ms[0] < 30 || ms[0] > 39 || ms[1]-ms[0] != 10 || ms[len(ms)-1] > 59 {
		t.Fatalf("H(30-59)/10 gave %v", ms)
	}
	if got := Hashed("H 9 * * *", "job-a"); got != strconv.Itoa(int(crc%60))+" 9 * * *" {
		t.Fatalf("H worked out for elsewhere: %q", got)
	}
	for range 200 {
		r, err := Parse("R(10-20) 9 * * *", "job-a")
		if err != nil {
			t.Fatal(err)
		}
		if m := r.fields[minuteField].numbers()[0]; m < 10 || m > 20 {
			t.Fatalf("R(10-20) drew %d", m)
		}
		if !strings.Contains(r.Describe(), "drawn at random for each run") {
			t.Fatalf("R said %q", r.Describe())
		}
	}
	if !strings.Contains(e.Describe(), "come from the job's id") {
		t.Fatalf("H said %q", e.Describe())
	}
}

// The meaning in plain English
func TestDescribe(t *testing.T) {
	for text, want := range map[string]string{
		"0 9 * * 1-5":      "At 09:00, on Monday to Friday.",
		"*/15 9-17 * * *":  "Every 15 minutes, from 09:00 to 17:59, every day.",
		"0 9 L * *":        "At 09:00, on the last day of the month.",
		"0 9 * * 1#2":      "At 09:00, on the second Monday of the month.",
		"0 9 * * L5":       "At 09:00, on the last Friday of the month.",
		"0 9 15W * *":      "At 09:00, on the weekday nearest day 15 of the month.",
		"0 0 1 1,4,7,10 *": "At 00:00, on day 1 of the month, in January, April, July and October.",
		"0 9 15 * 1":       "At 09:00, on day 15 of the month or on Monday.",
		"0 9,12,17 * * *":  "At 09:00, 12:00 and 17:00, every day.",
		"@hourly":          "At minute 0 of every hour, every day.",
		"0 0 * * 0 30":     "At 00:00:30, on Sunday.",
		"0 0 1 1 * 0 2030": "At 00:00, on day 1 of the month, in January, in 2030.",
		"5/15 * * * *":     "Every 15 minutes from minute 5, every day.",
	} {
		e, err := Parse(text, "job")
		if err != nil {
			t.Fatal(err)
		}
		if got := e.Describe(); got != want {
			t.Errorf("Describe(%q) = %q, want %q", text, got, want)
		}
	}
}
