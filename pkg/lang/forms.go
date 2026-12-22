package lang

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"time"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

// Arg formats a typed value (number, duration, byte size, date, list, toggle state, ordinal, or registry copy) according to the target
// language. The server and a client program put one in a Text, which says it in the language the Text is said in.
type Arg struct {
	kind  string
	n     float64
	d     time.Duration
	t     time.Time
	items []string
	on    bool
	parts int
	// Structural key and English fallback for registry copy.
	name, english string
}

// Number formats a numeric value using locale grouping and decimal rules, up to 3 decimal places.
func Number(x any) Arg { return Arg{kind: "number", n: float(x)} }

// Span formats a duration using the largest unit that divides it evenly (for example, "1 hour", "90 minutes", "1.5 seconds").
func Span(d time.Duration) Arg { return Arg{kind: "span", d: d} }

// Ago formats an elapsed duration rounded down to its largest whole unit (for example, "3 minutes ago").
func Ago(d time.Duration) Arg { return Arg{kind: "ago", d: d} }

// Size formats a byte count in the largest fitting unit (for example, "512 bytes", "1.5 KB", "5 MB").
func Size(bytes float64) Arg { return Arg{kind: "size", n: bytes} }

// When formats a timestamp with both date and time.
func When(t time.Time) Arg { return Arg{kind: "when", t: t} }

// Date formats the calendar date (day, month name, and year).
func Date(t time.Time) Arg { return Arg{kind: "date", t: t} }

// Clock formats the time of day.
func Clock(t time.Time) Arg { return Arg{kind: "clock", t: t} }

// Day formats the localized weekday name.
func Day(t time.Time) Arg { return Arg{kind: "day", t: t} }

// List joins items with localized conjunction formatting (for example, "a, b and c").
func List(items ...string) Arg { return Arg{kind: "list", items: items} }

// Either joins items with localized disjunction formatting (for example, "a, b or c").
func Either(items ...string) Arg { return Arg{kind: "either", items: items} }

// ListMore joins items up to parts elements, summarizing any overflow as "N more".
func ListMore(parts int, items ...string) Arg { return Arg{kind: "more", parts: parts, items: items} }

// OnOff formats a boolean state as localized "On" or "Off".
func OnOff(on bool) Arg { return Arg{kind: "onoff", on: on} }

// Ordinal formats an integer with its localized ordinal suffix (for example, "1st", "2nd", "3rd").
func Ordinal(n int) Arg { return Arg{kind: "ordinal", n: float64(n)} }

// Copy embeds registry copy inside a message, resolved via Language.Copy.
func Copy(name, english string) Arg { return Arg{kind: "copy", name: name, english: english} }

// String formats the argument in English.
func (a Arg) String() string { return a.in(English()) }

// in formats the argument for l.
func (a Arg) in(l *Language) string {
	switch a.kind {
	case "number":
		return l.Number(a.n)
	case "span":
		return l.Span(a.d)
	case "ago":
		return l.Ago(a.d)
	case "size":
		return l.Size(a.n)
	case "when":
		return l.When(a.t)
	case "date":
		return l.Date(a.t)
	case "clock":
		return l.Clock(a.t)
	case "day":
		return l.Day(a.t)
	case "list":
		return l.List(a.items...)
	case "either":
		return l.Either(a.items...)
	case "more":
		return l.ListMore(a.parts, a.items...)
	case "onoff":
		return l.OnOff(a.on)
	case "ordinal":
		return l.Ordinal(int(a.n))
	case "copy":
		return l.Copy(a.name, a.english)
	}
	return ""
}

// argOut is the JSON wire representation of Arg.
type argOut struct {
	Kind    string        `json:"kind"`
	N       float64       `json:"n,omitempty"`
	D       time.Duration `json:"d,omitempty"`
	T       *time.Time    `json:"t,omitempty"`
	Items   []string      `json:"items,omitempty"`
	On      bool          `json:"on,omitempty"`
	Parts   int           `json:"parts,omitempty"`
	Name    string        `json:"name,omitempty"`
	English string        `json:"english,omitempty"`
}

// MarshalJSON writes the argument as its kind and value, so a Text that carries it can be kept and said later.
func (a Arg) MarshalJSON() ([]byte, error) {
	out := argOut{Kind: a.kind, N: a.n, D: a.d, Items: a.items, On: a.on, Parts: a.parts, Name: a.name, English: a.english}
	if !a.t.IsZero() {
		out.T = &a.t
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads an argument MarshalJSON wrote.
func (a *Arg) UnmarshalJSON(data []byte) error {
	var in argOut
	if err := json.Unmarshal(data, &in); err != nil {
		return fmt.Errorf("decoding lang.Arg: %w", err)
	}
	*a = Arg{kind: in.Kind, n: in.N, d: in.D, items: in.Items, on: in.On, parts: in.Parts, name: in.Name, english: in.English}
	if in.T != nil {
		a.t = *in.T
	}
	return nil
}

// float converts any numeric value to float64, returning 0 for non-numeric values.
func float(x any) float64 {
	value := reflect.ValueOf(x)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(value.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return float64(value.Uint())
	case reflect.Float32, reflect.Float64:
		return value.Float()
	}
	return 0
}

// Number formats x using l's number grouping and decimal rules, up to 3 decimal places.
func (l *Language) Number(x any) string {
	n := math.Round(float(x)*1000) / 1000
	return message.NewPrinter(l.tag).Sprint(number.Decimal(n, number.MaxFractionDigits(3)))
}

// Format n using l's digits without grouping separators.
func (l *Language) whole(n int) string {
	return message.NewPrinter(l.tag).Sprint(number.Decimal(n, number.NoSeparator()))
}

// digits formats n using l's digits without grouping, zero-padded to at least the given minimum width.
func (l *Language) digits(n, least int) string {
	return message.NewPrinter(l.tag).Sprint(number.Decimal(n, number.NoSeparator(), number.MinIntegerDigits(least)))
}

// Span formats duration d in l using the largest unit that divides it evenly.
func (l *Language) Span(d time.Duration) string {
	for _, unit := range []struct {
		length time.Duration
		which  string
	}{{24 * time.Hour, "days"}, {time.Hour, "hours"}, {time.Minute, "minutes"}, {time.Second, "seconds"}} {
		if d != 0 && d%unit.length == 0 {
			return l.unit(unit.which, float64(d/unit.length))
		}
	}
	switch {
	case d == 0:
		return l.unit("seconds", 0)
	case d > -time.Second && d < time.Second:
		return l.unit("milliseconds", float64(d)/float64(time.Millisecond))
	}
	return l.unit("seconds", d.Seconds())
}

// unit formats a duration count with its localized time unit.
func (l *Language) unit(which string, n float64) string {
	count := l.Number(n)
	switch which {
	case "days":
		return l.N(n, "%s day", "%s days", count)
	case "hours":
		return l.N(n, "%s hour", "%s hours", count)
	case "minutes":
		return l.N(n, "%s minute", "%s minutes", count)
	case "milliseconds":
		return l.N(n, "%s millisecond", "%s milliseconds", count)
	}
	return l.N(n, "%s second", "%s seconds", count)
}

// Ago formats elapsed duration d in l, truncated to its largest whole unit.
func (l *Language) Ago(d time.Duration) string {
	for _, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second} {
		if d >= unit {
			return l.T("%s ago", l.Span(d.Truncate(unit)))
		}
	}
	return l.T("a moment ago")
}

// Size formats byte count n in l using binary (1024) units when evenly divisible by 1024, otherwise decimal (1000) units.
func (l *Language) Size(n float64) string {
	base := 1000.0
	if n >= 1024 && math.Mod(n, 1024) == 0 {
		base = 1024
	}
	at := 0
	for math.Abs(n) >= base && at < 4 {
		n /= base
		at++
	}
	rounded := l.Number(math.Round(n*10) / 10)
	switch at {
	case 0:
		return l.N(n, "%s byte", "%s bytes", l.Number(n))
	case 1:
		return l.T("%s KB", rounded)
	case 2:
		return l.T("%s MB", rounded)
	case 3:
		return l.T("%s GB", rounded)
	}
	return l.T("%s TB", rounded)
}

// List joins items in l using localized conjunction formatting.
func (l *Language) List(items ...string) string { return l.joined(items, false) }

// Either joins items in l using localized disjunction formatting.
func (l *Language) Either(items ...string) string { return l.joined(items, true) }

// ListMore joins items in l up to parts elements, collapsing extra items into a localized count.
func (l *Language) ListMore(parts int, items ...string) string {
	if len(items) <= parts || parts < 2 {
		return l.List(items...)
	}
	rest := len(items) - parts + 1
	shown := append(append([]string(nil), items[:parts-1]...), l.N(rest, "%s more", "%s more", l.Number(rest)))
	return l.List(shown...)
}

// joined combines items with localized separators and final conjunction or disjunction.
func (l *Language) joined(items []string, or bool) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	head := items[0]
	for _, item := range items[1 : len(items)-1] {
		head = l.As("list", "%[1]s, %[2]s", head, item)
	}
	if or {
		return l.As("list", "%[1]s or %[2]s", head, items[len(items)-1])
	}
	return l.As("list", "%[1]s and %[2]s", head, items[len(items)-1])
}

// OnOff returns the localized "On" or "Off" label.
func (l *Language) OnOff(on bool) string {
	if on {
		return l.As("state", "On")
	}
	return l.As("state", "Off")
}

// Ordinal formats n with l's localized ordinal suffix.
func (l *Language) Ordinal(n int) string {
	num := l.whole(n)
	switch l.ordinal(n) {
	case plural.Zero:
		return l.As("ordinal zero", "%sth", num)
	case plural.One:
		return l.As("ordinal one", "%sst", num)
	case plural.Two:
		return l.As("ordinal two", "%snd", num)
	case plural.Few:
		return l.As("ordinal few", "%srd", num)
	case plural.Many:
		return l.As("ordinal many", "%sth", num)
	}
	return l.As("ordinal other", "%sth", num)
}

// Date formats t as a localized calendar date.
func (l *Language) Date(t time.Time) string {
	return l.As("date", "%[2]s %[1]s, %[3]s", l.whole(t.Day()), l.month(t.Month()), l.whole(t.Year()))
}

// Clock formats the time of day in l using 12-hour or 24-hour style according to the locale's "hours of the clock" setting.
func (l *Language) Clock(t time.Time) string {
	if l.As("hours of the clock", "12") == "24" {
		return l.As("clock of 24 hours", "%[1]s:%[2]s", l.digits(t.Hour(), 2), l.digits(t.Minute(), 2))
	}
	hour := t.Hour() % 12
	if hour == 0 {
		hour = 12
	}
	half := l.As("clock", "AM")
	if t.Hour() >= 12 {
		half = l.As("clock", "PM")
	}
	return l.As("clock of 12 hours", "%[1]s:%[2]s %[3]s", l.whole(hour), l.digits(t.Minute(), 2), half)
}

// When formats t with both date and time in l.
func (l *Language) When(t time.Time) string {
	return l.As("date and time", "%[1]s, %[2]s", l.Date(t), l.Clock(t))
}

// DayMonth formats a short day and month (for example, "2 Nov"). It is for a client program, which says a date of the current year
// in the person's language.
func (l *Language) DayMonth(t time.Time) string {
	return l.As("day and month", "%[1]s %[2]s", l.whole(t.Day()), l.datedMonth(t.Month()))
}

// MonthYear formats a short month and year (for example, "Nov 2026"). It is for a client program, which says a month in the person's
// language.
func (l *Language) MonthYear(t time.Time) string {
	return l.As("month and year", "%[1]s %[2]s", l.shortMonth(t.Month()), l.whole(t.Year()))
}

// Year formats the year using l's digits.
func (l *Language) Year(t time.Time) string { return l.whole(t.Year()) }

// datedMonth returns the short month name inflected for use after a day number.
func (l *Language) datedMonth(m time.Month) string {
	switch m {
	case time.January:
		return l.As("short month of a date", "Jan")
	case time.February:
		return l.As("short month of a date", "Feb")
	case time.March:
		return l.As("short month of a date", "Mar")
	case time.April:
		return l.As("short month of a date", "Apr")
	case time.May:
		return l.As("short month of a date", "May")
	case time.June:
		return l.As("short month of a date", "Jun")
	case time.July:
		return l.As("short month of a date", "Jul")
	case time.August:
		return l.As("short month of a date", "Aug")
	case time.September:
		return l.As("short month of a date", "Sep")
	case time.October:
		return l.As("short month of a date", "Oct")
	case time.November:
		return l.As("short month of a date", "Nov")
	}
	return l.As("short month of a date", "Dec")
}

// shortMonth returns the standalone abbreviated month name.
func (l *Language) shortMonth(m time.Month) string {
	switch m {
	case time.January:
		return l.As("short month", "Jan")
	case time.February:
		return l.As("short month", "Feb")
	case time.March:
		return l.As("short month", "Mar")
	case time.April:
		return l.As("short month", "Apr")
	case time.May:
		return l.As("short month", "May")
	case time.June:
		return l.As("short month", "Jun")
	case time.July:
		return l.As("short month", "Jul")
	case time.August:
		return l.As("short month", "Aug")
	case time.September:
		return l.As("short month", "Sep")
	case time.October:
		return l.As("short month", "Oct")
	case time.November:
		return l.As("short month", "Nov")
	}
	return l.As("short month", "Dec")
}

// month returns the full localized month name.
func (l *Language) month(m time.Month) string {
	switch m {
	case time.January:
		return l.As("month", "January")
	case time.February:
		return l.As("month", "February")
	case time.March:
		return l.As("month", "March")
	case time.April:
		return l.As("month", "April")
	case time.May:
		return l.As("month", "May")
	case time.June:
		return l.As("month", "June")
	case time.July:
		return l.As("month", "July")
	case time.August:
		return l.As("month", "August")
	case time.September:
		return l.As("month", "September")
	case time.October:
		return l.As("month", "October")
	case time.November:
		return l.As("month", "November")
	}
	return l.As("month", "December")
}

// Day returns the localized weekday name for t.
func (l *Language) Day(t time.Time) string {
	switch t.Weekday() {
	case time.Monday:
		return l.As("weekday", "Monday")
	case time.Tuesday:
		return l.As("weekday", "Tuesday")
	case time.Wednesday:
		return l.As("weekday", "Wednesday")
	case time.Thursday:
		return l.As("weekday", "Thursday")
	case time.Friday:
		return l.As("weekday", "Friday")
	case time.Saturday:
		return l.As("weekday", "Saturday")
	}
	return l.As("weekday", "Sunday")
}
