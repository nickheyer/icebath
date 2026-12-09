package clock

import (
	"testing"
	"time"
)

// A place five and a half hours east of UTC, so a zoneless time read there differs from one read as UTC whatever zone the test runs in
var east = time.FixedZone("east", 5*3600+30*60)

// Locations a text is read in, each with the words a failure names it by, since a nil location prints as UTC
var places = []struct {
	name string
	loc  *time.Location
}{{"UTC", time.UTC}, {"a zone east of UTC", east}, {"the local zone", time.Local}, {"no location", nil}}

// Offset from UTC, in seconds, of the zone a moment is in
func offsetOf(at time.Time) int {
	_, offset := at.Zone()
	return offset
}

// TestISOReadsTheSevenLayouts checks that every text of the seven Go layouts reads as time.ParseInLocation reads it, to the nanosecond and
// at the same offset, a zoneless one in UTC, in a zone east of it and in the local zone, an hour of one digit included.
func TestISOReadsTheSevenLayouts(t *testing.T) {
	for _, c := range []struct{ layout, text string }{
		{time.RFC3339Nano, "2024-03-05T06:07:08.123456789Z"},
		{time.RFC3339Nano, "2024-03-05T06:07:08Z"},
		{time.RFC3339Nano, "2024-03-05T06:07:08+05:30"},
		{time.RFC3339Nano, "2024-03-05T06:07:08.5-08:00"},
		{time.RFC3339Nano, "2024-03-05T06:07:08,123Z"},
		{"2006-01-02T15:04:05.999999999", "2024-03-05T06:07:08.123456789"},
		{"2006-01-02T15:04:05.999999999", "2024-03-05T06:07:08"},
		{"2006-01-02 15:04:05.999999999Z07:00", "2024-03-05 06:07:08.25Z"},
		{"2006-01-02 15:04:05.999999999Z07:00", "2024-03-05 06:07:08-03:00"},
		{"2006-01-02 15:04:05.999999999", "2024-03-05 06:07:08.000001"},
		{"2006-01-02 15:04:05.999999999", "2024-03-05 06:07:08"},
		{"2006-01-02T15:04Z07:00", "2024-03-05T06:07Z"},
		{"2006-01-02T15:04Z07:00", "2024-03-05T06:07+01:00"},
		{"2006-01-02T15:04", "2024-03-05T06:07"},
		{"2006-01-02T15:04", "2024-03-05T6:07"},
		{"2006-01-02", "2024-03-05"},
		{"2006-01-02", "2024-02-29"},
	} {
		for _, loc := range []*time.Location{time.UTC, east, time.Local} {
			want, err := time.ParseInLocation(c.layout, c.text, loc)
			if err != nil {
				t.Fatalf("the layout %q does not read %q: %v", c.layout, c.text, err)
			}
			got, ok := ISO(c.text, loc)
			if !ok || !got.Equal(want) || offsetOf(got) != offsetOf(want) {
				t.Errorf("%q read in %s gives %v (%v), want %v", c.text, loc, got, ok, want)
			}
		}
	}
}

// TestISOReadsAZonelessTimeInTheLocationGiven checks both readings of a time that names no zone: as UTC, as key command expiries and
// usage resets read it, and in the local zone, as rate limit resets read it, here also in a zone east of UTC so that the two readings
// differ by that zone's offset. With no location such a time is refused, and a time that names its zone is one moment in every location.
func TestISOReadsAZonelessTimeInTheLocationGiven(t *testing.T) {
	for text, wall := range map[string]time.Time{
		"2024-03-05T06:07:08":   time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC),
		"2024-03-05 06:07:08.5": time.Date(2024, 3, 5, 6, 7, 8, 5e8, time.UTC),
		"2024-03-05T06:07":      time.Date(2024, 3, 5, 6, 7, 0, 0, time.UTC),
		"20240305T0607":         time.Date(2024, 3, 5, 6, 7, 0, 0, time.UTC),
		"2024-03-05":            time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC),
	} {
		utc, ok := ISO(text, time.UTC)
		if !ok || !utc.Equal(wall) || utc.Location() != time.UTC {
			t.Errorf("%q read as UTC gives %v (%v), want %v", text, utc, ok, wall)
		}
		there, ok := ISO(text, east)
		if !ok || utc.Sub(there) != 5*time.Hour+30*time.Minute || there.Location() != east {
			t.Errorf("%q read east of UTC gives %v (%v), want five and a half hours before %v", text, there, ok, utc)
		}
		local, ok := ISO(text, time.Local)
		want := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), time.Local)
		if !ok || !local.Equal(want) || local.Location() != time.Local {
			t.Errorf("%q read in the local zone gives %v (%v), want %v", text, local, ok, want)
		}
		if at, ok := ISO(text, nil); ok {
			t.Errorf("%q read with no location gives %v, want it refused", text, at)
		}
	}
	want := time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC)
	for _, text := range []string{"2024-03-05T06:07:08Z", "2024-03-05T11:37:08+05:30", "2024-03-05 01:07:08-05:00", "20240305T060708Z"} {
		for _, place := range places {
			if got, ok := ISO(text, place.loc); !ok || !got.Equal(want) {
				t.Errorf("%q read with %s gives %v (%v), want %v", text, place.name, got, ok, want)
			}
		}
	}
}

// TestISOReadsWhatFromisoformatReads checks the forms Python's datetime.fromisoformat reads beyond the seven layouts, each to its moment
// and the offset of its zone: the basic forms without dashes or colons, an hour alone, a comma before the fraction, digits past the
// nanosecond dropped, 24:00 as the next midnight with a fraction under a microsecond dropped, offsets of hours alone, with seconds and
// with a fraction of a second, week dates and week 53, any one character between the date and the time, a separator with nothing after
// it, and blank space around the text.
func TestISOReadsWhatFromisoformatReads(t *testing.T) {
	for _, c := range []struct {
		text   string
		want   time.Time
		offset int
	}{
		{"20240305", time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC), 0},
		{"20240305T060708Z", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"20240305T060708.25+0530", time.Date(2024, 3, 5, 0, 37, 8, 25e7, time.UTC), 19800},
		{"2024-03-05T06", time.Date(2024, 3, 5, 6, 0, 0, 0, time.UTC), 0},
		{"2024-03-05T06Z", time.Date(2024, 3, 5, 6, 0, 0, 0, time.UTC), 0},
		{"2024-03-05T0607", time.Date(2024, 3, 5, 6, 7, 0, 0, time.UTC), 0},
		{"2024-03-05T060708", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"2024-03-05T06:07:08,5Z", time.Date(2024, 3, 5, 6, 7, 8, 5e8, time.UTC), 0},
		{"2024-03-05T06:07:08.1234567891234Z", time.Date(2024, 3, 5, 6, 7, 8, 123456789, time.UTC), 0},
		{"2024-03-05T06:07:08+05", time.Date(2024, 3, 5, 1, 7, 8, 0, time.UTC), 18000},
		{"2024-03-05T06:07:08-0130", time.Date(2024, 3, 5, 7, 37, 8, 0, time.UTC), -5400},
		{"2024-03-05T06:07:08+05:30:15", time.Date(2024, 3, 5, 0, 36, 53, 0, time.UTC), 19815},
		{"2024-03-05T06:07:08+053015", time.Date(2024, 3, 5, 0, 36, 53, 0, time.UTC), 19815},
		{"2024-03-05T06:07:08+05:30:15.5", time.Date(2024, 3, 5, 0, 36, 52, 5e8, time.UTC), 0},
		{"2024-03-05T06:07:08-00:00", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"2024-03-05T06:07:08+05:60", time.Date(2024, 3, 5, 0, 7, 8, 0, time.UTC), 21600},
		{"2024-03-05T24:00", time.Date(2024, 3, 6, 0, 0, 0, 0, time.UTC), 0},
		{"2024-12-31T24:00:00Z", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), 0},
		{"2024-03-05T24:00:00.0000009", time.Date(2024, 3, 6, 0, 0, 0, 0, time.UTC), 0},
		{"2024-02-29T24:00:00.000+01:00", time.Date(2024, 2, 29, 23, 0, 0, 0, time.UTC), 3600},
		{"2024-W10-2", time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC), 0},
		{"2024W102", time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC), 0},
		{"2024-W10", time.Date(2024, 3, 4, 0, 0, 0, 0, time.UTC), 0},
		{"2024W10", time.Date(2024, 3, 4, 0, 0, 0, 0, time.UTC), 0},
		{"2024-W10-2T06:07Z", time.Date(2024, 3, 5, 6, 7, 0, 0, time.UTC), 0},
		{"2024W102T0607Z", time.Date(2024, 3, 5, 6, 7, 0, 0, time.UTC), 0},
		{"2026-W53-1", time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), 0},
		{"2020-W53-7", time.Date(2021, 1, 3, 0, 0, 0, 0, time.UTC), 0},
		{"2026-W01-1", time.Date(2025, 12, 29, 0, 0, 0, 0, time.UTC), 0},
		{"2024-03-05x06:07:08Z", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"2024-03-05\U000000e906:07:08Z", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"2024-03-05\U0001F40D06:07:08Z", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"2024-03-05T", time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC), 0},
		{" \t2024-03-05T06:07:08Z\r\n", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"\x1c2024-03-05T06:07:08Z\x1f", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
		{"\U000030002024-03-05T06:07:08Z\U000000a0", time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC), 0},
	} {
		got, ok := ISO(c.text, time.UTC)
		if !ok || !got.Equal(c.want) || offsetOf(got) != c.offset {
			t.Errorf("%q gives %v (%v), want %v at the offset %d", c.text, got, ok, c.want, c.offset)
		}
	}
}

// TestISORefusesWhatNeitherReads checks texts that neither fromisoformat nor the seven layouts read, in every location: no date, a date
// cut short or with its dashes mixed, a day, an hour, a minute or a second out of range, 24:00 with a second or a microsecond or past the
// year 9999, week numbers and week days out of range, week 53 in a year of 52 weeks, a fraction after the hour or the minutes, a point
// with no digits or with a letter after it, a lowercase z, an offset of a day or more, cut short or with a space before it, text after
// the zone, a sign before the year, and a digit that is not ASCII.
func TestISORefusesWhatNeitherReads(t *testing.T) {
	for _, text := range []string{
		"", "   ", "now", "06:07:08", "2024", "2024-03", "202403", "2024-3-5", "2024-0305", "202403-05",
		"2024-13-01", "2024-02-30", "2023-02-29", "2024-03-05T25:00", "2024-03-05T06:60", "2024-03-05T06:07:60",
		"2024-03-05T24:00:01", "2024-03-05T24:00:00.000001", "9999-12-31T24:00", "2024-W54-1", "2024-W10-8", "2024-W10-0", "2025-W53", "2024-W10-", "2024W1",
		"2024-03-05T06.5", "2024-03-05T06:07.5", "2024-03-05T0607:08", "2024-03-05T06:07:08.", "2024-03-05T06:07:08.12a",
		"2024-03-05T06:07:08z", "2024-03-05T06:07:08+25:00", "2024-03-05T06:07:08+05:3", "2024-03-05T06:07:08+5",
		"2024-03-05T06:07:08 +05:30", "2024-03-05T06:07:08Z+01:00", "2024-03-05T06:07:08+05:30Z", "+2024-03-05",
		"\U0000ff12024-03-05", "2024-03-05T0\U00000666:07",
	} {
		for _, place := range places {
			if at, ok := ISO(text, place.loc); ok {
				t.Errorf("%q read with %s gives %v, want it refused", text, place.name, at)
			}
		}
	}
}

// TestDeadlineNeverGoesBack checks that a reading is at least the monotonic time since the package loaded, which every clock Deadline
// reads had counted by then, and that no reading is smaller than the one before it.
func TestDeadlineNeverGoesBack(t *testing.T) {
	since := time.Since(start)
	last := Deadline()
	if last < since {
		t.Fatalf("Deadline reads %v, less than the %v since the package loaded", last, since)
	}
	for range 10000 {
		next := Deadline()
		if next < last {
			t.Fatalf("Deadline went back from %v to %v", last, next)
		}
		last = next
	}
}

// TestDeadlineGoesOnFromTheLastReadingWhenTheSystemRefusesItsClock checks that once the system's clock is refused, a reading carries on
// from the last one by the monotonic clock, at least the last reading's lead over it plus the time since the package loaded.
func TestDeadlineGoesOnFromTheLastReadingWhenTheSystemRefusesItsClock(t *testing.T) {
	last := Deadline()
	was := refused.Swap(true)
	t.Cleanup(func() { refused.Store(was) })
	since := time.Since(start)
	next := Deadline()
	if next < last || next < time.Duration(ahead.Load())+since {
		t.Fatalf("after the clock was refused Deadline reads %v, want at least %v and %v past the package's load", next, last, since)
	}
	if later := Deadline(); later < next {
		t.Fatalf("after the clock was refused Deadline went back from %v to %v", next, later)
	}
}
