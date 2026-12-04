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
	"time"
)

// Positions of the fields: minute, hour, day of the month, month, day of the week, then the second and the year when given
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
	// Years searched past the start before an expression is said to never run, croniter's 50
	searchYears = 50
	// A step past every field's span, so a range with a larger step gives its first value alone
	stepCap = 1 << 20
)

var (
	// Bounds of each field, and how many values a field that names them all has
	bounds = [7][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}, {0, 59}, {1970, 2099}}
	sizes  = [7]int{60, 24, 31, 12, 7, 60, 130}
	// The words that stand for a whole expression
	aliases = map[string]string{"@midnight": "0 0 * * *", "@hourly": "0 * * * *", "@daily": "0 0 * * *", "@weekly": "0 0 * * 0",
		"@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *"}
	// Months and days of the week by their names, three letters as cron writes them and whole
	months = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11,
		"dec": 12, "january": 1, "february": 2, "march": 3, "april": 4, "june": 6, "july": 7, "august": 8, "september": 9, "october": 10,
		"november": 11, "december": 12}
	days = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6, "sunday": 0, "monday": 1, "tuesday": 2,
		"tues": 2, "wednesday": 3, "weds": 3, "thursday": 4, "thur": 4, "thurs": 4, "friday": 5, "saturday": 6}
	// Names of the fields as a user reads them
	fieldNames = [7]string{"minute", "hour", "day of the month", "month", "day of the week", "second", "year"}

	bandRe    = regexp.MustCompile(`^([^-]+)-([^-/]+)(/(\d+))?$`)
	onlyInt   = regexp.MustCompile(`^\d+$`)
	starInt   = regexp.MustCompile(`^(\d+|\*)$`)
	nearestRe = regexp.MustCompile(`^(?:(\d+)w|w(\d+))$`)
	hashRe    = regexp.MustCompile(`^(h|r)(\((\d+)-(\d+)\))?(/(\d+))?$`)
	starStep  = regexp.MustCompile(`^\*(/.+)$`)
	slashRe   = regexp.MustCompile(`^(.+)/(.+)$`)
	// A day of the week, or a range of them, by which of the month, fri#2 or mon-wed#1; or the last of the month, l5 as croniter writes
	// it and 5l
	nthRe     = regexp.MustCompile(`^(\w+(?:-\w+)?)#(\d+)$`)
	lastRe    = regexp.MustCompile(`^l(\d+)$`)
	lastAfter = regexp.MustCompile(`^(\w+?)l$`)
	allowedRe = regexp.MustCompile(`^[a-z\d*?#\-,/()@]+$`)
	errNever  = errors.New("The expression has no run in the next 50 years.")
)

// One value of a field: a number, the star, or the last day of the month
type value struct {
	kind byte
	n    int
}

// The values of a field, the star first and the last day of the month after the numbers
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

// The numbers of the field, in order
func (f field) numbers() []int {
	var out []int
	for _, v := range f {
		if v.kind == 'n' {
			out = append(out, v.n)
		}
	}
	return out
}

// A cron expression expanded as croniter expands it: the values of each field, the days of the week by which of the month (0 for the
// last), the days of the month whose nearest weekday runs, and the fields drawn at random or from the hash id
type Expr struct {
	text     string
	fields   []field
	nth      map[int][]int
	nthOrder []int
	nearest  []int
	random   map[int]bool
	hashed   map[int]bool
}

// The expression as it was written
func (e *Expr) String() string { return e.text }

// Whether the expression reads seconds, a sixth field
func (e *Expr) Seconds() bool { return len(e.fields) > 5 }

// Whether a field takes its value from the hash id, and whether one is drawn at random
func (e *Expr) Picks() (bool, bool) { return len(e.hashed) > 0, len(e.random) > 0 }

// A failure of a field, in words that name it
func bad(i int, token, why string) error {
	return fmt.Errorf("The %s field %q is not valid: %s", fieldNames[i], token, why)
}

// Expands the expression, H taking its values from the hash id given, a job's id. An empty one refuses H. R is drawn here, so each
// expansion draws again
func Parse(text, hash string) (*Expr, error) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if alias, ok := aliases[lower]; ok {
		lower = alias
	}
	tokens := strings.Fields(lower)
	if len(tokens) < 5 || len(tokens) > 7 {
		return nil, fmt.Errorf("A cron expression has 5 fields, minute hour day month weekday, or 6 with the seconds after them, or 7 with "+
			"a year after the seconds. This one has %d.", len(tokens))
	}
	e := &Expr{text: strings.TrimSpace(text), nth: map[int][]int{}, random: map[int]bool{}, hashed: map[int]bool{}}
	for i, token := range tokens {
		if !allowedRe.MatchString(token) {
			return nil, bad(i, token, "it holds a character a cron field never has.")
		}
		expanded, err := e.hash(i, token, hash)
		if err != nil {
			return nil, err
		}
		if strings.Contains(expanded, "?") {
			if expanded != "?" {
				return nil, bad(i, token, "? stands alone in its field.")
			}
			if i != dayField && i != dowField {
				return nil, bad(i, token, "? is only valid for the day of the month or the day of the week.")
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
			return nil, bad(dowField, tokens[dowField], "it mixes plain days ("+strings.Join(plain, ", ")+") with days by which of the "+
				"month, which cron can't. Make a job for each.")
		}
	}
	return e, nil
}

// The field's H or R form as plain values, croniter's hash expander: H from the CRC-32 of the hash id, R at random, each shifted right by
// the field's index and taken modulo the span from its start
func (e *Expr) hash(i int, token, id string) (string, error) {
	m := hashRe.FindStringSubmatch(token)
	if m == nil {
		return token, nil
	}
	kind, begin, end, divisor := m[1], m[3], m[4], m[6]
	if kind == "h" && id == "" {
		return "", bad(i, token, "H takes its value from the job's id, and there is no job to take it from.")
	}
	if begin != "" && end != "" && digits(begin) >= digits(end) {
		return "", bad(i, token, "the range in the brackets must end above where it begins.")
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
			return "", bad(i, token, "the step must be above zero.")
		}
		start := digits(begin)
		return strconv.Itoa(pick(start, start+div-1)) + "-" + strconv.Itoa(digits(end)) + "/" + strconv.Itoa(div), nil
	case begin != "" && end != "":
		return strconv.Itoa(pick(digits(begin), digits(end))), nil
	case divisor != "":
		div := digits(divisor)
		if div == 0 {
			return "", bad(i, token, "the step must be above zero.")
		}
		return strconv.Itoa(pick(low, low+div-1)) + "-" + strconv.Itoa(high) + "/" + strconv.Itoa(div), nil
	}
	return strconv.Itoa(pick(low, high)), nil
}

// The expression's H forms worked out from the hash id, R left to draw, for what reads cron elsewhere. The text as it is when it can't be
func Hashed(text, hash string) string {
	lower := strings.ToLower(strings.TrimSpace(text))
	if alias, ok := aliases[lower]; ok {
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

// Value of a run of digits, capped past every field's span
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

// A month, a day of the week or L, by its name, as the field takes it
func named(i int, word string) (string, bool) {
	switch i {
	case dayField:
		if word == "l" {
			return "l", true
		}
	case monthField:
		if n, ok := months[word]; ok {
			return strconv.Itoa(n), true
		}
	case dowField:
		if n, ok := days[word]; ok {
			return strconv.Itoa(n), true
		}
	}
	return "", false
}

// What a value stands for, croniter's aliases: 0 for the first day or month, and 7 for Sunday, each only where the count of fields lets it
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

// The values of one field's comma list, distinct and in order, noting the days by which of the month and the nearest weekdays as croniter
// does
func (e *Expr) expand(i int, token, text string, count int) (field, error) {
	low, high := bounds[i][0], bounds[i][1]
	pending := strings.Split(text, ",")
	seen := map[string]bool{}
	var out []value
	for len(pending) > 0 {
		part := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		which := -1
		if i == dowField {
			if m := nthRe.FindStringSubmatch(part); m != nil {
				n := digits(m[2])
				if n < 1 || n > 5 {
					return nil, bad(i, token, "which of the month after # is 1 to 5, such as fri#2 for the second Friday.")
				}
				part, which = m[1], n
			} else if m := lastRe.FindStringSubmatch(part); m != nil {
				part, which = m[1], 0
			} else if m := lastAfter.FindStringSubmatch(part); m != nil {
				if _, isDay := days[m[1]]; isDay || onlyInt.MatchString(m[1]) {
					part, which = m[1], 0
				}
			}
		}
		if i == dayField {
			if m := nearestRe.FindStringSubmatch(part); m != nil {
				day := digits(m[1] + m[2])
				if day < 1 || day > 31 {
					return nil, bad(i, token, "the day of W is 1 to 31, such as 15W for the weekday nearest the 15th.")
				}
				if len(pending) > 0 || len(out) > 0 {
					return nil, bad(i, token, "W takes one day of the month, not a list or a range.")
				}
				e.nearest = append(e.nearest, day)
				out = append(out, value{kind: 'n', n: day})
				continue
			}
		}
		band := part
		if m := starStep.FindStringSubmatch(part); m != nil {
			band = fmt.Sprintf("%d-%d%s", low, high, m[1])
		}
		m := bandRe.FindStringSubmatch(band)
		if m == nil {
			band = part
			if s := slashRe.FindStringSubmatch(part); s != nil {
				band = fmt.Sprintf("%s-%d/%s", s[1], high, s[2])
			}
			m = bandRe.FindStringSubmatch(band)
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
			return nil, bad(i, token, "a value can't be below zero.")
		}
		if !starInt.MatchString(part) {
			number, ok := named(i, part)
			if !ok {
				return nil, bad(i, token, fmt.Sprintf("%q is not a %s.", part, noun(i)))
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
				return nil, bad(i, token, fmt.Sprintf("%d is out of %d to %d.", n, low, high))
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

// What a value of the field is called, for a refusal
func noun(i int) string {
	switch i {
	case monthField:
		return "month, 1 to 12 or a name such as jan"
	case dowField:
		return "day of the week, 0 to 7 or a name such as mon"
	case dayField:
		return "day of the month, 1 to 31 or L for the last"
	}
	return "number"
}

// Values of a low-high/step band, one whose end comes before its start wrapping past the field's end as croniter's does
func span(i int, token string, count int, low, high, stepText string) ([]int, error) {
	lo, hi := bounds[i][0], bounds[i][1]
	if i == dayField && high == "l" {
		high = "31"
	}
	if !onlyInt.MatchString(low) {
		n, ok := named(i, low)
		if !ok {
			return nil, bad(i, token, fmt.Sprintf("%q is not a %s.", low, noun(i)))
		}
		low = n
	}
	if !onlyInt.MatchString(high) {
		n, ok := named(i, high)
		if !ok {
			return nil, bad(i, token, fmt.Sprintf("%q is not a %s.", high, noun(i)))
		}
		high = n
	}
	step := 1
	if stepText != "" {
		if step = digits(stepText); step == 0 {
			return nil, bad(i, token, "the step must be above zero.")
		}
	}
	if !onlyInt.MatchString(low) || !onlyInt.MatchString(high) {
		return nil, bad(i, token, fmt.Sprintf("the range %s-%s is not one of numbers.", low, high))
	}
	l, h := alias(digits(low), i, count), alias(digits(high), i, count)
	if max(l, h) > max(lo, hi) {
		return nil, bad(i, token, fmt.Sprintf("the range %d-%d goes past %d.", l, h, hi))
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
				return nil, bad(i, token, fmt.Sprintf("the range %d-%d is out of %d to %d.", l, h, lo, hi))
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

// Notes a day of the week by which of the month, 0 for the last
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

// Distinct values in croniter's order: the star first, numbers rising, the last day of the month after them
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

// A wall clock with its year, month, day, hour, minute and second set where given, none below zero, the month moved by months with the
// day held within it, then moved on by the length given: relativedelta's sum, as croniter adds it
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

// The fields of the time of day set from the hour down, the rest kept
func clock(hour, minute, second int) [6]int { return [6]int{-1, -1, -1, hour, minute, second} }

// Distance from x up to the next value of the field, wrapping by the span given. false for a field that does not wrap and has none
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

// Days of the month that fall on the day of the week, in order
func weekdaysOf(year int, month time.Month, dow int) []int {
	var out []int
	for d := 1; d <= daysIn(year, month); d++ {
		if int(time.Date(year, month, d, 0, 0, 0, 0, time.UTC).Weekday()) == dow {
			out = append(out, d)
		}
	}
	return out
}

// The weekday nearest the day of the month, never leaving the month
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

// One search of the next wall clock: the fields to match, with the day fields as one pass of the union leaves them
type search struct {
	e      *Expr
	fields []field
}

// Moves to the first of the candidate days on or after the day, or past the month when none is left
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

// One step of croniter's walk over the fields from the year down: whether it moved the wall clock, which starts the walk again, and
// whether the year field has no value left, which ends it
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
		if len(s.e.nearest) > 0 {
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
		if len(s.e.nth) > 0 {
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

// The first wall clock the fields match after the one given, walking the fields from the year down until none moves it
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

// The first wall clock the expression matches after the wall clock of t, read with no zone and given in UTC. With both day fields
// restricted a day matching either runs: the sooner of a search on the day of the month alone and one on the day of the week alone
func (e *Expr) Next(t time.Time) (time.Time, error) {
	from := wallOf(t).Truncate(time.Microsecond)
	fields := append([]field(nil), e.fields...)
	if !fields[dayField].star() && !fields[dowField].star() {
		byDay := append([]field(nil), fields...)
		byDay[dowField] = field{{kind: '*'}}
		first, err := search{e: e, fields: byDay}.after(from)
		if err != nil {
			return time.Time{}, err
		}
		byWeekday := append([]field(nil), fields...)
		byWeekday[dayField] = field{{kind: '*'}}
		second, err := search{e: e, fields: byWeekday}.after(from)
		if err != nil {
			return time.Time{}, err
		}
		if first.Before(second) {
			return first, nil
		}
		return second, nil
	}
	return search{e: e, fields: fields}.after(from)
}

// The first moment the expression runs after the base, read in the zone as alpha reads it: the next wall clock after the base's, then of
// its two readings in the zone the first that comes after the base, trying twice. A time a change of the clock skips runs at the wall
// clock read in the offset before the change, such as 03:30 for 02:30 on a spring-forward night. A time that comes twice runs once, at its
// first coming, unless the base lies between the two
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

// The fires of the expression after the base, as many as asked, fewer when it runs out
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

// The wall clock of a time, its fields read in UTC
func wallOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// Both readings of a wall clock in the zone, the first in the offset before a change of the clock and the second in the offset after it;
// the same twice away from a change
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
