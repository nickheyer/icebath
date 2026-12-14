package strs

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Strftime formats t using C/Python strftime specifiers (%Y, %y, %m, %d, %e, %H, %I, %l, %M, %S, %p, %b, %h, %B, %a, %A, %j, %w, %Z, %z, %F, %T, %%).
// A "-" flag after % omits padding on numeric fields, and unrecognized % pairs are preserved verbatim.
func Strftime(t time.Time, format string) string {
	var b strings.Builder
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 >= len(format) {
			b.WriteByte(format[i])
			continue
		}
		i++
		pad := true
		if format[i] == '-' && i+1 < len(format) {
			pad = false
			i++
		}
		num := func(n, width int) string {
			if !pad {
				return strconv.Itoa(n)
			}
			return fmt.Sprintf("%0*d", width, n)
		}
		switch format[i] {
		case 'Y':
			b.WriteString(strconv.Itoa(t.Year()))
		case 'y':
			b.WriteString(num(t.Year()%100, 2))
		case 'm':
			b.WriteString(num(int(t.Month()), 2))
		case 'd':
			b.WriteString(num(t.Day(), 2))
		case 'e':
			if pad {
				b.WriteString(fmt.Sprintf("%2d", t.Day()))
			} else {
				b.WriteString(strconv.Itoa(t.Day()))
			}
		case 'H':
			b.WriteString(num(t.Hour(), 2))
		case 'I':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			b.WriteString(num(h, 2))
		case 'l':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			if pad {
				b.WriteString(fmt.Sprintf("%2d", h))
			} else {
				b.WriteString(strconv.Itoa(h))
			}
		case 'M':
			b.WriteString(num(t.Minute(), 2))
		case 'S':
			b.WriteString(num(t.Second(), 2))
		case 'p':
			b.WriteString(map[bool]string{true: "AM", false: "PM"}[t.Hour() < 12])
		case 'b', 'h':
			b.WriteString(t.Month().String()[:3])
		case 'B':
			b.WriteString(t.Month().String())
		case 'a':
			b.WriteString(t.Weekday().String()[:3])
		case 'A':
			b.WriteString(t.Weekday().String())
		case 'j':
			b.WriteString(num(t.YearDay(), 3))
		case 'w':
			b.WriteString(strconv.Itoa(int(t.Weekday())))
		case 'Z':
			name, _ := t.Zone()
			b.WriteString(name)
		case 'z':
			b.WriteString(t.Format("-0700"))
		case 'F':
			b.WriteString(t.Format("2006-01-02"))
		case 'T':
			b.WriteString(t.Format("15:04:05"))
		case '%':
			b.WriteByte('%')
		default:
			b.WriteByte('%')
			b.WriteByte(format[i])
		}
	}
	return b.String()
}
