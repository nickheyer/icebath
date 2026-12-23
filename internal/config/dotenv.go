package config

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Assignment represents a variable assignment in .env content and its byte span.
type Assignment struct {
	Name, Value string
	// Start and End are byte offsets in the decoded UTF-8 data from the start of the assignment line
	// to the end of its value line (excluding the trailing line break).
	Start, End int
}

// After returns the byte offset immediately following the assignment's line break in UTF-8 data, or End at EOF.
func (a Assignment) After(data []byte) int {
	switch {
	case bytes.HasPrefix(data[a.End:], []byte("\r\n")):
		return a.End + 2
	case a.End < len(data) && lineBreak(rune(data[a.End])):
		return a.End + 1
	}
	return a.End
}

// Assignments parses variable assignments from .env data matching python-dotenv syntax.
// Comments, unsupported lines, and names containing '=' are skipped (see Malformed). Offsets refer to decoded UTF-8 bytes after any BOM.
func Assignments(data []byte) []Assignment {
	statements, at := dotenvStatements(data)
	var out []Assignment
	for _, s := range statements {
		if s.assigns {
			out = append(out, Assignment{Name: s.name, Value: s.value, Start: at[s.line], End: at[s.end]})
		}
	}
	return out
}

// ReadDotenv parses variable assignments from the .env file at path, returning an empty map if the file does not exist.
func ReadDotenv(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return map[string]string{}, err
	}
	return ParseDotenv(data)
}

// ParseDotenv parses variable assignments from .env content, keeping the last value on duplicate keys and skipping invalid lines.
func ParseDotenv(data []byte) (map[string]string, error) {
	out := map[string]string{}
	for _, one := range Assignments(data) {
		out[one.Name] = one.Value
	}
	return out, nil
}

// Malformed returns 1-based starting line numbers for non-comment .env statements that fail to parse or contain '=' in the variable name.
func Malformed(data []byte) []int {
	statements, _ := dotenvStatements(data)
	var out []int
	for _, s := range statements {
		if s.malformed {
			out = append(out, s.number)
		}
	}
	return out
}

// Assigned parses a single .env line and returns its variable name, returning false for comments, blank lines, or unclosed quotes.
func Assigned(line string) (string, bool) {
	name, _, ok := assignment(line)
	return name, ok
}

// assignment parses a single .env line into its variable name and value.
func assignment(line string) (string, string, bool) {
	statements, _ := dotenvStatements([]byte(line))
	if len(statements) == 0 || !statements[0].assigns {
		return "", "", false
	}
	return statements[0].name, statements[0].value, true
}

// quote formats a value for a .env line, double-quoting and escaping values containing '#', quotes, or whitespace.
func quote(value string) string {
	if value == "" || !strings.ContainsAny(value, `#"'`) && strings.IndexFunc(value, strs.Space) < 0 {
		return value
	}
	// Backslashes are doubled before quotes are escaped, so the backslash added before each quote stays single.
	return `"` + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), `"`, `\"`) + `"`
}

// Recoded converts non-UTF-8 .env content (UTF-16/UTF-32 with BOM, or invalid UTF-8 bytes treated as Latin-1) to UTF-8.
func Recoded(data []byte) []byte {
	if utf8.Valid(bytes.TrimPrefix(data, []byte(utf8Mark))) {
		return data
	}
	chars, _ := dotenvChars(data)
	return []byte(string(chars))
}

// utf8Mark is the UTF-8 byte order mark.
const utf8Mark = "\xef\xbb\xbf"

// Escape sequences supported in double-quoted and single-quoted .env values, matching python-dotenv.
var (
	doubleEscapes = sync.OnceValue(func() *strings.Replacer {
		return strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\"`, `"`, `\a`, "\a", `\b`, "\b", `\f`, "\f", `\n`, "\n", `\r`, "\r",
			`\t`, "\t", `\v`, "\v")
	})
	singleEscapes = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer(`\\`, `\`, `\'`, `'`) })
)

// dotenvChars decodes .env bytes into runes and their source byte offsets (plus len(data) at EOF).
// Handles UTF-32/UTF-16 BOMs, UTF-8, Latin-1 fallback, leading U+FEFF, and strips NUL bytes.
func dotenvChars(data []byte) ([]rune, []int) {
	chars, at := make([]rune, 0, len(data)), make([]int, 0, len(data)+1)
	marked := false
	add := func(r rune, from int) {
		switch {
		case r == 0:
		case r == 0xfeff && len(chars) == 0 && !marked:
			marked = true
		default:
			chars = append(chars, r)
			at = append(at, from)
		}
	}
	// Decode size-byte code units in the given byte order starting after the BOM.
	wide := func(size int, order binary.ByteOrder) {
		for i := size; i < len(data); {
			switch {
			case len(data)-i < size:
				add(utf8.RuneError, i)
				i = len(data)
			case size == 4:
				r := rune(order.Uint32(data[i:]))
				if !utf8.ValidRune(r) {
					r = utf8.RuneError
				}
				add(r, i)
				i += 4
			default:
				unit := rune(order.Uint16(data[i:]))
				if utf16.IsSurrogate(unit) && len(data)-i >= 4 {
					if r := utf16.DecodeRune(unit, rune(order.Uint16(data[i+2:]))); r != utf8.RuneError {
						add(r, i)
						i += 4
						continue
					}
				}
				if utf16.IsSurrogate(unit) {
					unit = utf8.RuneError
				}
				add(unit, i)
				i += 2
			}
		}
	}
	switch {
	case bytes.HasPrefix(data, []byte("\xff\xfe\x00\x00")):
		wide(4, binary.LittleEndian)
	case bytes.HasPrefix(data, []byte("\x00\x00\xfe\xff")):
		wide(4, binary.BigEndian)
	case bytes.HasPrefix(data, []byte("\xff\xfe")):
		wide(2, binary.LittleEndian)
	case bytes.HasPrefix(data, []byte("\xfe\xff")):
		wide(2, binary.BigEndian)
	default:
		start := 0
		if bytes.HasPrefix(data, []byte(utf8Mark)) {
			start = len(utf8Mark)
		}
		if utf8.Valid(data[start:]) {
			for i := start; i < len(data); {
				r, size := utf8.DecodeRune(data[i:])
				add(r, i)
				i += size
			}
		} else {
			for i := start; i < len(data); i++ {
				add(rune(data[i]), i)
			}
		}
	}
	return chars, append(at, len(data))
}

// dotenvStatement represents a parsed statement from .env content.
type dotenvStatement struct {
	name, value string
	// Rune indices for the statement's starting line, trimmed start, and ending line before the line break.
	line, head, end int
	// 1-based starting line number.
	number int
	// True when a valid environment variable name is assigned a value.
	assigns bool
	// True when parsing fails or the variable name contains '='.
	malformed bool
}

// dotenvStatements parses .env data into statements and rune-to-byte offset mappings.
func dotenvStatements(data []byte) ([]dotenvStatement, []int) {
	chars, at := dotenvChars(data)
	read := &dotenvReader{chars: chars}
	var out []dotenvStatement
	number, counted := 1, 0
	for {
		s, ok := read.statement()
		if !ok {
			return out, at
		}
		// Count line breaks (\r\n, \n, or \r) to match python-dotenv line numbering.
		for ; counted < s.head; counted++ {
			if chars[counted] == '\n' || chars[counted] == '\r' && (counted+1 == len(chars) || chars[counted+1] != '\n') {
				number++
			}
		}
		s.number = number
		out = append(out, s)
	}
}

// dotenvReader scans .env runes using python-dotenv 1.2.4 rules (interpolation disabled).
type dotenvReader struct {
	chars []rune
	// Next rune index to read.
	p int
}

// statement parses the next statement, returning false at EOF. Malformed lines consume until the next line break.
func (d *dotenvReader) statement() (dotenvStatement, bool) {
	c, mark := d.chars, d.p
	d.p = d.past(d.p, true)
	if d.p == len(c) {
		return dotenvStatement{}, false
	}
	s := dotenvStatement{head: d.p, line: d.p}
	for s.line > mark && !lineBreak(c[s.line-1]) {
		s.line--
	}
	if !d.binding(&s) {
		for d.p < len(c) && !lineBreak(c[d.p]) {
			d.p++
		}
		end := d.p
		if d.p < len(c) {
			d.p++
		}
		return dotenvStatement{line: s.line, head: s.head, end: end, malformed: true}, true
	}
	if s.assigns && strings.Contains(s.name, "=") {
		s.assigns, s.malformed = false, true
	}
	return s, true
}

// binding parses a single assignment or comment statement starting at d.p.
func (d *dotenvReader) binding(s *dotenvStatement) bool {
	c, n := d.chars, len(d.chars)
	if q := d.p + len("export"); q < n && string(c[d.p:q]) == "export" && inLine(c[q]) {
		d.p = d.past(q, false)
	}
	switch {
	case d.p < n && c[d.p] == '#':
		// Comment line.
	case d.p < n && c[d.p] == '\'':
		q := d.p + 1
		for q < n && c[q] != '\'' {
			q++
		}
		if q == n || q == d.p+1 {
			return false
		}
		s.name, d.p = string(c[d.p+1:q]), q+1
	default:
		q := d.p
		for q < n && c[q] != '=' && c[q] != '#' && !strs.Space(c[q]) {
			q++
		}
		if q == d.p {
			return false
		}
		s.name, d.p = string(c[d.p:q]), q
	}
	d.p = d.past(d.p, false)
	given := d.p < n && c[d.p] == '='
	if given {
		equals := d.p
		d.p = d.past(d.p+1, false)
		// A '#' after '=' separated by whitespace starts a comment, and one immediately after '=' is part of the value.
		if d.p-equals == 1 || d.p == n || c[d.p] != '#' {
			value, ok := d.value()
			if !ok {
				return false
			}
			s.value = value
		}
	}
	if q := d.past(d.p, false); q < n && c[q] == '#' {
		for q < n && !lineBreak(c[q]) {
			q++
		}
		d.p = q
	}
	q := d.past(d.p, false)
	switch {
	case q == n:
		s.end, d.p = q, q
	case c[q] == '\r' && q+1 < n && c[q+1] == '\n':
		s.end, d.p = q, q+2
	case lineBreak(c[q]):
		s.end, d.p = q, q+1
	default:
		return false
	}
	s.assigns = s.name != "" && given
	return true
}

// value parses an unquoted or quoted .env value starting at d.p.
func (d *dotenvReader) value() (string, bool) {
	c, n := d.chars, len(d.chars)
	if d.p == n || lineBreak(c[d.p]) {
		return "", true
	}
	if quote := c[d.p]; quote == '\'' || quote == '"' {
		// Skip escaped characters, including line breaks, so escaped quotes do not close the string.
		q := d.p + 1
		for ; q < n && c[q] != quote; q++ {
			if c[q] == '\\' {
				q++
			}
		}
		if q >= n {
			return "", false
		}
		raw := string(c[d.p+1 : q])
		d.p = q + 1
		if quote == '"' {
			return doubleEscapes().Replace(raw), true
		}
		return singleEscapes().Replace(raw), true
	}
	q := d.p
	for q < n && !lineBreak(c[q]) {
		q++
	}
	part := c[d.p:q]
	d.p = q
	for i := 1; i < len(part); i++ {
		if part[i] == '#' && strs.Space(part[i-1]) {
			for i > 0 && strs.Space(part[i-1]) {
				i--
			}
			part = part[:i]
			break
		}
	}
	return strings.TrimRightFunc(string(part), strs.Space), true
}

// past advances past whitespace starting at index i, treating line breaks as whitespace only when lines is true.
func (d *dotenvReader) past(i int, lines bool) int {
	for i < len(d.chars) && strs.Space(d.chars[i]) && (lines || !lineBreak(d.chars[i])) {
		i++
	}
	return i
}

// lineBreak reports whether r is a line break rune.
func lineBreak(r rune) bool {
	return r == '\n' || r == '\r'
}

// inLine reports whether r is horizontal whitespace.
func inLine(r rune) bool {
	return strs.Space(r) && !lineBreak(r)
}
