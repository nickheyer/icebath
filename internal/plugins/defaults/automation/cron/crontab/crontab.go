package crontab

import (
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Field indices in a cron expression: minute, hour, day of month, month, day of week, optional second and year.
const (
	minuteField = iota
	hourField
	dayField
	monthField
	dowField
	secondField
	yearField
)

const (
	// Maximum years scanned forward before concluding an expression has no matching runs.
	searchYears = 50
	// Upper bound for step sizes so oversized steps yield only the range start.
	stepCap = 1 << 20
)

var (
	// Inclusive [min, max] bounds and cardinality for each field.
	bounds = [7][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}, {0, 59}, {1970, 2099}}
	sizes  = [7]int{60, 24, 31, 12, 7, 60, 130}
	// Human-readable field names for error messages.
	fieldNames = [7]string{"minute", "hour", "day of the month", "month", "day of the week", "second", "year"}

	bandRe    = lazyRegexp(`^([^-]+)-([^-/]+)(/(\d+))?$`)
	onlyInt   = lazyRegexp(`^\d+$`)
	starInt   = lazyRegexp(`^(\d+|\*)$`)
	nearestRe = lazyRegexp(`^(?:(\d+)w|w(\d+))$`)
	hashRe    = lazyRegexp(`^(h|r)(\((\d+)-(\d+)\))?(/(\d+))?$`)
	starStep  = lazyRegexp(`^\*(/.+)$`)
	slashRe   = lazyRegexp(`^(.+)/(.+)$`)
	// Nth-weekday (fri#2, mon-wed#1) and last-weekday (l5, 5l) patterns.
	nthRe     = lazyRegexp(`^(\w+(?:-\w+)?)#(\d+)$`)
	lastRe    = lazyRegexp(`^l(\d+)$`)
	lastAfter = lazyRegexp(`^(\w+?)l$`)
	allowedRe = lazyRegexp(`^[a-z\d*?#\-,/()@]+$`)
	errNever  = errors.New("No valid run occurs within the next 50 years.")
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// macro returns the five-field expression a predefined cron alias such as @daily stands for.
func macro(name string) (string, bool) {
	switch name {
	case "@midnight", "@daily":
		return "0 0 * * *", true
	case "@hourly":
		return "0 * * * *", true
	case "@weekly":
		return "0 0 * * 0", true
	case "@monthly":
		return "0 0 1 * *", true
	case "@yearly", "@annually":
		return "0 0 1 1 *", true
	}
	return "", false
}

// monthNamed returns the month number for a three-letter or full lowercase month name.
func monthNamed(word string) (int, bool) {
	switch word {
	case "jan", "january":
		return 1, true
	case "feb", "february":
		return 2, true
	case "mar", "march":
		return 3, true
	case "apr", "april":
		return 4, true
	case "may":
		return 5, true
	case "jun", "june":
		return 6, true
	case "jul", "july":
		return 7, true
	case "aug", "august":
		return 8, true
	case "sep", "september":
		return 9, true
	case "oct", "october":
		return 10, true
	case "nov", "november":
		return 11, true
	case "dec", "december":
		return 12, true
	}
	return 0, false
}

// dayNamed returns the cron weekday number, 0 for Sunday, for a short or full lowercase weekday name.
func dayNamed(word string) (int, bool) {
	switch word {
	case "sun", "sunday":
		return 0, true
	case "mon", "monday":
		return 1, true
	case "tue", "tues", "tuesday":
		return 2, true
	case "wed", "weds", "wednesday":
		return 3, true
	case "thu", "thur", "thurs", "thursday":
		return 4, true
	case "fri", "friday":
		return 5, true
	case "sat", "saturday":
		return 6, true
	}
	return 0, false
}

// value represents a single field entry: numeric value ('n'), wildcard ('*'), or last day ('l').
type value struct {
	kind byte
	n    int
}

// field is a sorted list of values for one cron field.
type field []value

func (f field) star() bool { return len(f) > 0 && f[0].kind == '*' }

func (f field) hasLast() bool {
	for _, v := range f {
		if v.kind == 'l' {
			return true
		}
	}
	return false
}

// numbers returns the numeric values in the field in order.
func (f field) numbers() []int {
	var out []int
	for _, v := range f {
		if v.kind == 'n' {
			out = append(out, v.n)
		}
	}
	return out
}

// Expr represents a parsed cron expression with expanded fields, nth-weekday rules, nearest-weekday targets, and H/R metadata.
type Expr struct {
	text     string
	fields   []field
	nth      map[int][]int
	nthOrder []int
	nearest  []int
	random   map[int]bool
	hashed   map[int]bool
}

// String returns the original cron expression text.
func (e *Expr) String() string { return e.text }

// Seconds reports whether the expression includes a seconds field.
func (e *Expr) Seconds() bool { return len(e.fields) > 5 }

// Picks reports whether any field uses deterministic H hashing or per-parse R randomization.
func (e *Expr) Picks() (bool, bool) { return len(e.hashed) > 0, len(e.random) > 0 }

// bad formats a field-level validation error.
func bad(i int, token, why string) error {
	return fmt.Errorf("Invalid %s field %q: %s", fieldNames[i], token, why)
}

// Parse parses a cron expression, deriving H values deterministically from hash and drawing R values randomly.
func Parse(text, hash string) (*Expr, error) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if alias, ok := macro(lower); ok {
		lower = alias
	}
	tokens := strings.Fields(lower)
	if len(tokens) < 5 || len(tokens) > 7 {
		return nil, fmt.Errorf("Cron expression requires 5 fields (minute hour day month weekday), 6 with seconds, or 7 with year; got %d.", len(tokens))
	}
	e := &Expr{text: strings.TrimSpace(text), nth: map[int][]int{}, random: map[int]bool{}, hashed: map[int]bool{}}
	allowed := allowedRe()
	for i, token := range tokens {
		if !allowed.MatchString(token) {
			return nil, bad(i, token, "contains an invalid character.")
		}
		expanded, err := e.hash(i, token, hash)
		if err != nil {
			return nil, err
		}
		if strings.Contains(expanded, "?") {
			if expanded != "?" {
				return nil, bad(i, token, "? must appear alone in its field.")
			}
			if i != dayField && i != dowField {
				return nil, bad(i, token, "? is only valid for day of month or day of week.")
			}
			expanded = "*"
		}
		values, err := e.expand(i, token, expanded, len(tokens))
		if err != nil {
			return nil, err
		}
		if len(values) == sizes[i] && !(i == dayField && !strings.Contains(tokens[dowField], "*")) &&
			!(i == dowField && !strings.Contains(tokens[dayField], "*")) {
			values = field{{kind: '*'}}
		}
		e.fields = append(e.fields, values)
	}
	if len(e.nthOrder) > 0 {
		var plain []string
		for _, v := range e.fields[dowField] {
			if _, byWhich := e.nth[v.n]; v.kind == 'n' && !byWhich {
				plain = append(plain, strconv.Itoa(v.n))
			}
		}
		if len(plain) > 0 && len(e.fields[dowField]) != sizes[dowField] {
			return nil, bad(dowField, tokens[dowField], "cannot mix plain weekdays ("+strings.Join(plain, ", ")+") with nth weekdays; "+
				"create separate jobs instead.")
		}
	}
	return e, nil
}

// hash expands H or R tokens using CRC-32 of id (for H) or random bits (for R), shifted by field index.
func (e *Expr) hash(i int, token, id string) (string, error) {
	m := hashRe().FindStringSubmatch(token)
	if m == nil {
		return token, nil
	}
	kind, begin, end, divisor := m[1], m[3], m[4], m[6]
	if kind == "h" && id == "" {
		return "", bad(i, token, "H requires a job ID.")
	}
	if begin != "" && end != "" && digits(begin) >= digits(end) {
		return "", bad(i, token, "range end must be greater than start.")
	}
	if kind == "h" {
		e.hashed[i] = true
	} else {
		e.random[i] = true
	}
	pick := func(lo, hi int) int {
		var crc uint32
		if kind == "h" {
			crc = crc32.ChecksumIEEE([]byte(id))
		} else {
			crc = rand.Uint32()
		}
		return lo + int(uint64(crc>>uint(i))%uint64(hi-lo+1))
	}
	low, high := bounds[i][0], bounds[i][1]
	switch {
	case begin != "" && end != "" && divisor != "":
		div := digits(divisor)
		if div == 0 {
			return "", bad(i, token, "step must be greater than zero.")
		}
		start := digits(begin)
		return strconv.Itoa(pick(start, start+div-1)) + "-" + strconv.Itoa(digits(end)) + "/" + strconv.Itoa(div), nil
	case begin != "" && end != "":
		return strconv.Itoa(pick(digits(begin), digits(end))), nil
	case divisor != "":
		div := digits(divisor)
		if div == 0 {
			return "", bad(i, token, "step must be greater than zero.")
		}
		return strconv.Itoa(pick(low, low+div-1)) + "-" + strconv.Itoa(high) + "/" + strconv.Itoa(div), nil
	}
	return strconv.Itoa(pick(low, high)), nil
}

// Hashed expands H tokens from hash while leaving R tokens untouched, returning text unchanged on error.
func Hashed(text, hash string) string {
	lower := strings.ToLower(strings.TrimSpace(text))
	if alias, ok := macro(lower); ok {
		return alias
	}
	tokens := strings.Fields(lower)
	e := &Expr{random: map[int]bool{}, hashed: map[int]bool{}}
	for i, token := range tokens {
		if i >= len(bounds) || !strings.HasPrefix(token, "h") {
			continue
		}
		expanded, err := e.hash(i, token, hash)
		if err != nil {
			return strings.TrimSpace(text)
		}
		tokens[i] = expanded
	}
	return strings.Join(tokens, " ")
}

// digits parses a non-negative integer, clamping values above stepCap.
func digits(text string) int {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return stepCap
		}
		return 0
	}
	return int(min(n, stepCap))
}

// named maps month names, weekday names, and 'l' to field token values.
func named(i int, word string) (string, bool) {
	switch i {
	case dayField:
		if word == "l" {
			return "l", true
		}
	case monthField:
		if n, ok := monthNamed(word); ok {
			return strconv.Itoa(n), true
		}
	case dowField:
		if n, ok := dayNamed(word); ok {
			return strconv.Itoa(n), true
		}
	}
	return "", false
}

// alias normalizes 0 (day/month -> 1) and 7 (weekday -> 0) when field counts permit.
func alias(n, i, count int) int {
	mapped := -1
	switch {
	case (i == dayField || i == monthField) && n == 0:
		mapped = 1
	case i == dowField && n == 7:
		mapped = 0
	}
	if mapped < 0 {
		return n
	}
	switch {
	case (i == dayField || i == monthField) && count == 5, (i == monthField || i == dowField) && count == 6,
		(i == dayField || i == monthField || i == dowField) && count == 7:
		return n
	}
	return mapped
}

// expand parses a comma-separated cron field into sorted, deduplicated values and records nth/nearest-weekday constraints.
func (e *Expr) expand(i int, token, text string, count int) (field, error) {
	low, high := bounds[i][0], bounds[i][1]
	pending := strings.Split(text, ",")
	seen := map[string]bool{}
	var out []value
	nth, last, lastDay, nearest, integer := nthRe(), lastRe(), lastAfter(), nearestRe(), onlyInt()
	stepped, banded, slashed, single := starStep(), bandRe(), slashRe(), starInt()
	for len(pending) > 0 {
		part := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		which := -1
		if i == dowField {
			if m := nth.FindStringSubmatch(part); m != nil {
				n := digits(m[2])
				if n < 1 || n > 5 {
					return nil, bad(i, token, "weekday occurrence after # must be 1 to 5 (for example, fri#2 for the second Friday).")
				}
				part, which = m[1], n
			} else if m := last.FindStringSubmatch(part); m != nil {
				part, which = m[1], 0
			} else if m := lastDay.FindStringSubmatch(part); m != nil {
				if _, isDay := dayNamed(m[1]); isDay || integer.MatchString(m[1]) {
					part, which = m[1], 0
				}
			}
		}
		if i == dayField {
			if m := nearest.FindStringSubmatch(part); m != nil {
				day := digits(m[1] + m[2])
				if day < 1 || day > 31 {
					return nil, bad(i, token, "day for W must be 1 to 31 (for example, 15W for the weekday nearest the 15th).")
				}
				if len(pending) > 0 || len(out) > 0 {
					return nil, bad(i, token, "W accepts a single day of the month, not a list or range.")
				}
				e.nearest = append(e.nearest, day)
				out = append(out, value{kind: 'n', n: day})
				continue
			}
		}
		band := part
		if m := stepped.FindStringSubmatch(part); m != nil {
			band = fmt.Sprintf("%d-%d%s", low, high, m[1])
		}
		m := banded.FindStringSubmatch(band)
		if m == nil {
			band = part
			if s := slashed.FindStringSubmatch(part); s != nil {
				band = fmt.Sprintf("%s-%d/%s", s[1], high, s[2])
			}
			m = banded.FindStringSubmatch(band)
		}
		if m != nil {
			values, err := span(i, token, count, m[1], m[2], m[4])
			if err != nil {
				return nil, err
			}
			for _, v := range values {
				item := strconv.Itoa(v)
				if i == dowField && which > 0 {
					item += "#" + strconv.Itoa(which)
				} else if i == dowField && which == 0 {
					item = "l" + item
				}
				if !seen[item] {
					pending = append(pending, item)
					seen[item] = true
				}
			}
			continue
		}
		if strings.HasPrefix(part, "-") {
			return nil, bad(i, token, "negative values are not allowed.")
		}
		if !single.MatchString(part) {
			number, ok := named(i, part)
			if !ok {
				return nil, bad(i, token, fmt.Sprintf("%q is not a valid %s.", part, noun(i)))
			}
			part = number
		}
		var v value
		switch part {
		case "*":
			v = value{kind: '*'}
		case "l":
			v = value{kind: 'l'}
		default:
			n := alias(digits(part), i, count)
			if n < low || n > high {
				return nil, bad(i, token, fmt.Sprintf("%d is outside the range %d to %d.", n, low, high))
			}
			v = value{kind: 'n', n: n}
		}
		out = append(out, v)
		if i == dowField && which >= 0 && v.kind == 'n' {
			e.addNth(v.n, which)
		}
	}
	return sorted(out), nil
}

// noun returns the expected field value description for error messages.
func noun(i int) string {
	switch i {
	case monthField:
		return "month (1 to 12 or name such as jan)"
	case dowField:
		return "day of the week (0 to 7 or name such as mon)"
	case dayField:
		return "day of the month (1 to 31 or L for last)"
	}
	return "number"
}

// span expands a low-high/step range, wrapping around field bounds when low > high.
func span(i int, token string, count int, low, high, stepText string) ([]int, error) {
	lo, hi := bounds[i][0], bounds[i][1]
	if i == dayField && high == "l" {
		high = "31"
	}
	integer := onlyInt()
	if !integer.MatchString(low) {
		n, ok := named(i, low)
		if !ok {
			return nil, bad(i, token, fmt.Sprintf("%q is not a valid %s.", low, noun(i)))
		}
		low = n
	}
	if !integer.MatchString(high) {
		n, ok := named(i, high)
		if !ok {
			return nil, bad(i, token, fmt.Sprintf("%q is not a valid %s.", high, noun(i)))
		}
		high = n
	}
	step := 1
	if stepText != "" {
		if step = digits(stepText); step == 0 {
			return nil, bad(i, token, "step must be greater than zero.")
		}
	}
	if !integer.MatchString(low) || !integer.MatchString(high) {
		return nil, bad(i, token, fmt.Sprintf("range %s-%s must contain numbers.", low, high))
	}
	l, h := alias(digits(low), i, count), alias(digits(high), i, count)
	if max(l, h) > max(lo, hi) {
		return nil, bad(i, token, fmt.Sprintf("range %d-%d exceeds maximum %d.", l, h, hi))
	}
	var out []int
	switch {
	case l > h:
		for v := l; v <= hi; v += step {
			out = append(out, v)
		}
		skip := 0
		if len(out) > 0 {
			last := out[len(out)-1]
			if last < lo {
				return nil, bad(i, token, fmt.Sprintf("range %d-%d is outside %d to %d.", l, h, lo, hi))
			}
			if gone := hi - last; last-lo+step > hi-lo+1 && gone < step {
				skip = step - gone
			}
		}
		for v := lo + skip; v <= h; v += step {
			out = append(out, v)
		}
	case l == h:
		for v := lo; v <= hi; v += step {
			out = append(out, v)
		}
	default:
		for v := l; v <= h; v += step {
			out = append(out, v)
		}
	}
	return out, nil
}

// addNth records an nth-weekday constraint (with which=0 indicating the last occurrence in the month).
func (e *Expr) addNth(day, which int) {
	have, ok := e.nth[day]
	if !ok {
		e.nthOrder = append(e.nthOrder, day)
	}
	for _, w := range have {
		if w == which {
			return
		}
	}
	e.nth[day] = append(have, which)
}

// sorted deduplicates and sorts field values with wildcards first, numbers ascending, and 'l' last.
func sorted(values []value) field {
	seen := map[value]bool{}
	out := field{}
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	rank := func(v value) int {
		switch v.kind {
		case '*':
			return 0
		case 'l':
			return 2
		}
		return 1
	}
	sort.Slice(out, func(a, b int) bool {
		if ra, rb := rank(out[a]), rank(out[b]); ra != rb {
			return ra < rb
		}
		return out[a].n < out[b].n
	})
	return out
}

func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// moved computes date/time shifts and field overrides while clamping days to the target month's length.
func moved(t time.Time, years, months int, set [6]int, by time.Duration) (time.Time, error) {
	year, month := t.Year()+years, int(t.Month())
	if set[1] > 0 {
		month = set[1]
	}
	month += months
	for month > 12 {
		year, month = year+1, month-12
	}
	for month < 1 {
		year, month = year-1, month+12
	}
	if year < 1 || year > 9999 {
		return time.Time{}, errNever
	}
	day := t.Day()
	if set[2] > 0 {
		day = set[2]
	}
	day = min(day, daysIn(year, time.Month(month)))
	hour, minute, second := t.Hour(), t.Minute(), t.Second()
	if set[3] >= 0 {
		hour = set[3]
	}
	if set[4] >= 0 {
		minute = set[4]
	}
	if set[5] >= 0 {
		second = set[5]
	}
	out := time.Date(year, time.Month(month), day, hour, minute, second, t.Nanosecond(), time.UTC).Add(by)
	if out.Year() < 1 || out.Year() > 9999 {
		return time.Time{}, errNever
	}
	return out, nil
}

// clock returns an override array for hour, minute, and second while leaving year, month, and day unchanged.
func clock(hour, minute, second int) [6]int { return [6]int{-1, -1, -1, hour, minute, second} }

// nearestDiff returns the delta from x to the next matching field value, wrapping by span when wraps is true.
func nearestDiff(x int, check field, span int, wraps bool) (int, bool) {
	for _, v := range check {
		d := v.n
		if wraps {
			if v.kind == 'l' {
				d = span
			} else if d > span {
				continue
			}
		}
		if d >= x {
			return d - x, true
		}
	}
	if !wraps {
		return 0, false
	}
	return check[0].n - x + span, true
}

// weekdaysOf returns all day-of-month numbers matching weekday dow in the given month.
func weekdaysOf(year int, month time.Month, dow int) []int {
	var out []int
	for d := 1; d <= daysIn(year, month); d++ {
		if int(time.Date(year, month, d, 0, 0, 0, 0, time.UTC).Weekday()) == dow {
			out = append(out, d)
		}
	}
	return out
}

// nearestWeekday returns the closest Monday-Friday day to day within the same month.
func nearestWeekday(year int, month time.Month, day int) int {
	last := daysIn(year, month)
	day = min(day, last)
	switch time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday() {
	case time.Saturday:
		if day > 1 {
			return day - 1
		}
		return day + 2
	case time.Sunday:
		if day < last {
			return day + 1
		}
		return day - 2
	}
	return day
}

// search stores the normalized fields used during a next-occurrence search.
type search struct {
	e      *Expr
	fields []field
}

// toDay advances d to the earliest candidate day >= d.Day(), or into the next month if none remain.
func (s search) toDay(d time.Time, year int, month time.Month, candidates []int) (bool, time.Time, error) {
	var keep []int
	for _, c := range candidates {
		if d.Day() <= c {
			keep = append(keep, c)
		}
	}
	if len(keep) == 0 {
		out, err := moved(d, 0, 0, clock(0, 0, 0), time.Duration(daysIn(year, month)-d.Day()+1)*24*time.Hour)
		return true, out, err
	}
	sort.Ints(keep)
	diff := keep[0] - d.Day()
	if diff == 0 {
		return false, d, nil
	}
	out, err := moved(d, 0, 0, clock(0, 0, 0), time.Duration(diff)*24*time.Hour)
	return true, out, err
}

// step advances field i from largest unit to smallest, returning whether d changed or year bounds were exhausted.
func (s search) step(i int, d time.Time, year int, month time.Month) (bool, bool, time.Time, error) {
	f := s.fields
	day := 24 * time.Hour
	switch i {
	case 0:
		if len(f) != 7 || f[yearField].star() {
			return false, false, d, nil
		}
		diff, ok := nearestDiff(d.Year(), f[yearField], 0, false)
		if !ok {
			return false, true, d, nil
		}
		if diff == 0 {
			return false, false, d, nil
		}
		out, err := moved(d, diff, 0, [6]int{-1, 1, 1, 0, 0, 0}, 0)
		return true, false, out, err
	case 1:
		if f[monthField].star() {
			return false, false, d, nil
		}
		diff, _ := nearestDiff(int(d.Month()), f[monthField], 12, true)
		if diff == 0 {
			return false, false, d, nil
		}
		out, err := moved(d, 0, diff, [6]int{-1, -1, 1, 0, 0, 0}, 0)
		return true, false, out, err
	case 2:
		if !f[dayField].star() && len(s.e.nearest) > 0 {
			candidates := make([]int, 0, len(s.e.nearest))
			for _, w := range s.e.nearest {
				candidates = append(candidates, nearestWeekday(d.Year(), d.Month(), w))
			}
			changed, out, err := s.toDay(d, year, month, candidates)
			return changed, false, out, err
		}
		if f[dayField].star() {
			return false, false, d, nil
		}
		last := daysIn(year, month)
		if f[dayField].hasLast() && last == d.Day() {
			return false, false, d, nil
		}
		diff, _ := nearestDiff(d.Day(), f[dayField], last, true)
		if diff == 0 {
			return false, false, d, nil
		}
		out, err := moved(d, 0, 0, clock(0, 0, 0), time.Duration(diff)*day)
		return true, false, out, err
	case 3:
		if !f[dowField].star() && len(s.e.nth) > 0 {
			var candidates []int
			for dow, whiches := range s.e.nth {
				on := weekdaysOf(d.Year(), d.Month(), dow)
				for _, which := range whiches {
					switch {
					case which == 0:
						candidates = append(candidates, on[len(on)-1])
					case len(on) >= which:
						candidates = append(candidates, on[which-1])
					}
				}
			}
			changed, out, err := s.toDay(d, year, month, candidates)
			return changed, false, out, err
		}
		if f[dowField].star() {
			return false, false, d, nil
		}
		diff, _ := nearestDiff(int(d.Weekday()), f[dowField], 7, true)
		if diff == 0 {
			return false, false, d, nil
		}
		out, err := moved(d, 0, 0, clock(0, 0, 0), time.Duration(diff)*day)
		return true, false, out, err
	case 4:
		if f[hourField].star() {
			return false, false, d, nil
		}
		diff, _ := nearestDiff(d.Hour(), f[hourField], 24, true)
		if diff == 0 {
			return false, false, d, nil
		}
		out, err := moved(d, 0, 0, clock(-1, 0, 0), time.Duration(diff)*time.Hour)
		return true, false, out, err
	case 5:
		if f[minuteField].star() {
			return false, false, d, nil
		}
		diff, _ := nearestDiff(d.Minute(), f[minuteField], 60, true)
		if diff == 0 {
			return false, false, d, nil
		}
		out, err := moved(d, 0, 0, clock(-1, -1, 0), time.Duration(diff)*time.Minute)
		return true, false, out, err
	}
	if len(f) <= 5 {
		out, err := moved(d, 0, 0, clock(-1, -1, 0), 0)
		return false, false, out, err
	}
	if f[secondField].star() {
		return false, false, d, nil
	}
	diff, _ := nearestDiff(d.Second(), f[secondField], 60, true)
	if diff == 0 {
		return false, false, d, nil
	}
	return true, false, d.Add(time.Duration(diff) * time.Second), nil
}

// after finds the earliest matching wall-clock time strictly after from.
func (s search) after(from time.Time) (time.Time, error) {
	by := time.Minute
	if len(s.fields) > 5 {
		by = time.Second
	}
	d := from.Add(by).Truncate(by)
	year, month := d.Year(), d.Month()
	start := year
	for abs(year-start) <= searchYears {
		again := false
		for i := range 7 {
			changed, none, out, err := s.step(i, d, year, month)
			if err != nil {
				return time.Time{}, err
			}
			d = out
			if none {
				return time.Time{}, errNever
			}
			if changed {
				year, month = d.Year(), d.Month()
				again = true
				break
			}
		}
		if !again {
			return d, nil
		}
	}
	return time.Time{}, errNever
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// Next returns the earliest matching wall-clock time after t in UTC; when both day-of-month and day-of-week are restricted,
// either match satisfies the schedule.
func (e *Expr) Next(t time.Time) (time.Time, error) {
	from := wallOf(t).Truncate(time.Microsecond)
	fields := append([]field(nil), e.fields...)
	if !fields[dayField].star() && !fields[dowField].star() {
		byDay := append([]field(nil), fields...)
		byDay[dowField] = field{{kind: '*'}}
		first, errDay := search{e: e, fields: byDay}.after(from)
		if errDay != nil && !errors.Is(errDay, errNever) {
			return time.Time{}, errDay
		}
		byWeekday := append([]field(nil), fields...)
		byWeekday[dayField] = field{{kind: '*'}}
		second, errWeekday := search{e: e, fields: byWeekday}.after(from)
		if errWeekday != nil && !errors.Is(errWeekday, errNever) {
			return time.Time{}, errWeekday
		}
		switch {
		case errDay != nil && errWeekday != nil:
			return time.Time{}, errNever
		case errDay != nil:
			return second, nil
		case errWeekday != nil:
			return first, nil
		case first.Before(second):
			return first, nil
		default:
			return second, nil
		}
	}
	return search{e: e, fields: fields}.after(from)
}

// After returns the next occurrence after base in zone, handling DST transitions by running skipped times at the post-transition
// offset (e.g., 03:30 for 02:30 on spring-forward) and running ambiguous times once on their first occurrence.
func (e *Expr) After(base time.Time, zone *time.Location) (time.Time, error) {
	if zone == nil {
		zone = base.Location()
	}
	wall, err := e.Next(base.In(zone))
	if err != nil {
		return time.Time{}, err
	}
	for range 2 {
		first, second := inZone(wall, zone)
		for _, candidate := range []time.Time{first, second} {
			if candidate.After(base) {
				return candidate, nil
			}
		}
		if wall, err = e.Next(wall); err != nil {
			return time.Time{}, err
		}
	}
	first, _ := inZone(wall, zone)
	return first, nil
}

// Fires returns up to count upcoming fire timestamps after base in zone.
func (e *Expr) Fires(base time.Time, zone *time.Location, count int) []time.Time {
	if zone == nil {
		zone = base.Location()
	}
	var out []time.Time
	for range count {
		next, err := e.After(base, zone)
		if err != nil {
			break
		}
		out = append(out, next.In(zone))
		base = next
	}
	return out
}

// wallOf constructs a UTC time with the same wall-clock components as t.
func wallOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// inZone returns the pre-transition and post-transition instants for wall in zone (identical outside DST transitions).
func inZone(wall time.Time, zone *time.Location) (time.Time, time.Time) {
	g := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), zone)
	_, offset := g.Zone()
	w, ns := wall.Unix(), int64(wall.Nanosecond())
	at := func(off int) time.Time { return time.Unix(w-int64(off), ns).In(zone) }
	start, end := g.ZoneBounds()
	if !end.IsZero() {
		_, after := end.Zone()
		lo, hi := end.Unix()+int64(min(offset, after)), end.Unix()+int64(max(offset, after))
		if w >= lo && w < hi {
			return at(offset), at(after)
		}
	}
	if !start.IsZero() {
		_, before := start.Add(-time.Second).Zone()
		lo, hi := start.Unix()+int64(min(before, offset)), start.Unix()+int64(max(before, offset))
		if w >= lo && w < hi {
			return at(before), at(offset)
		}
	}
	return at(offset), at(offset)
}
