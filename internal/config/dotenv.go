package config

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One assignment of a .env text: the variable, its value, and the bytes from the start of its line to the end of its value's line
type Assignment struct {
	Name, Value string
	// Bytes of the data it was read from: where the line it starts on starts, its indent and an export before its name included, and
	// where the line its value ends on ends, a comment after the value included and the line break left out
	Start, End int
}

// Byte the line after the assignment starts at in the UTF-8 text it was read from, as Recoded gives it: past the \r\n, \n or \r ending
// the line its value ends on, End itself when that line is the last. Removing the assignment whole takes out the bytes from Start to it
func (a Assignment) After(data []byte) int {
	switch {
	case bytes.HasPrefix(data[a.End:], []byte("\r\n")):
		return a.End + 2
	case a.End < len(data) && lineBreak(rune(data[a.End])):
		return a.End + 1
	}
	return a.End
}

// Assignments of a .env text in order, as python-dotenv reads them, the reader upstream reads every .env with: an optional "export "
// before a name, the name bare or in single quotes, an equals sign with spaces around it or none, then the value in single quotes (which
// may span lines and takes \' and \\), in double quotes (which may span lines and takes \\ \' \" \a \b \f \n \r \t \v), or bare to the end
// of its line, where a # after a space starts a comment and trailing spaces are dropped. A ${VAR} in a value is kept as written. A comment,
// a name with no equals sign, a statement the grammar can't read and a name holding an equals sign, which no environment can hold, assign
// nothing; Malformed says where the last two are. The text is decoded as dotenvChars says, so the bytes of each assignment are those of
// the data as given, a byte order mark before the first left outside it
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

// Variables a .env file assigns, as Assignments reads its text, none when there is no file. The error is the one the file was read with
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

// Variables a .env text assigns, as ReadDotenv reads a file of it, such as one a snapshot holds: a name assigned twice holds what it is
// assigned last. A statement the grammar can't read is passed over as python-dotenv passes it over, so a text always reads
func ParseDotenv(data []byte) (map[string]string, error) {
	out := map[string]string{}
	for _, one := range Assignments(data) {
		out[one.Name] = one.Value
	}
	return out, nil
}

// Lines of a .env text, counted from 1, where a statement starts that assigns nothing although it is no comment: one the grammar of
// Assignments can't read, such as a quote never closed or words after a closing quote, or one that names a variable with an equals sign.
// What python-dotenv warns of as it reads a file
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

// Name of the variable one .env line assigns, read by the grammar of a whole .env text, false for a comment, a blank line, a line that
// assigns nothing or one that opens a quoted value it does not close: what a caller holding one line reads it by. A caller holding a
// whole text reads Assignments, which take a quoted value over several lines whole
func Assigned(line string) (string, bool) {
	name, _, ok := assignment(line)
	return name, ok
}

// Name and value of the assignment one .env line holds, as Assigned reads it, false for a line that assigns nothing
func assignment(line string) (string, string, bool) {
	statements, _ := dotenvStatements([]byte(line))
	if len(statements) == 0 || !statements[0].assigns {
		return "", "", false
	}
	return statements[0].name, statements[0].value, true
}

// Value as a .env line writes it: bare when it is empty or holds no hash, no quote and no whitespace, otherwise in double quotes with
// its backslashes and double quotes escaped, which Assignments reads back as the same value, a line break inside the quotes included
func quote(value string) string {
	if value == "" || !strings.ContainsAny(value, `#"'`) && strings.IndexFunc(value, strs.Space) < 0 {
		return value
	}
	return `"` + quoteEscapes.Replace(value) + `"`
}

// .env text as UTF-8, what a writer puts its lines into and takes the bytes of Assignments from: text that is not UTF-8 (UTF-16 or
// UTF-32 after a byte order mark, which Notepad and PowerShell write, or bytes that are not valid UTF-8, which are read as Latin-1) as
// the characters it reads as, so a line written into it in UTF-8 reads as written and every other variable reads as it did. UTF-8 text
// as it is, every byte kept
func Recoded(data []byte) []byte {
	if utf8.Valid(bytes.TrimPrefix(data, []byte(utf8Mark))) {
		return data
	}
	chars, _ := dotenvChars(data)
	return []byte(string(chars))
}

// Byte order mark of UTF-8
const utf8Mark = "\xef\xbb\xbf"

// Escapes the value of a .env line in double quotes takes, and those one in single quotes takes, as python-dotenv decodes them; every
// other backslash is kept with the character after it
var (
	doubleEscapes = strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\"`, `"`, `\a`, "\a", `\b`, "\b", `\f`, "\f", `\n`, "\n", `\r`, "\r",
		`\t`, "\t", `\v`, "\v")
	singleEscapes = strings.NewReplacer(`\\`, `\`, `\'`, `'`)
)

// Characters quote escapes in a value it puts in double quotes
var quoteEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// Characters of a .env text, with the byte of the data each starts at and, after the last, the length of the data. Text that starts
// with the byte order mark of UTF-32 or of UTF-16 is read in that encoding, a code unit that makes no character reading as U+FFFD; any
// other text is UTF-8 after its own mark, or one character to a byte as Latin-1 when it is not valid UTF-8, as upstream decodes it. One
// U+FEFF that still leads is passed over, as python-dotenv passes it over, and a NUL is no character at all: upstream takes each out of a
// .env before it reads one, which also makes UTF-16 written without a mark read as its letters, and no environment can hold one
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
	// Code units of size bytes in the order given, from the end of the mark on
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

// One statement of a .env text as python-dotenv reads it
type dotenvStatement struct {
	name, value string
	// Characters of the text: where the line the statement starts on starts, where the statement starts after the whitespace before it,
	// and where the line it ends on ends, before its line break
	line, head, end int
	// Line the statement starts on, counted from 1
	number int
	// A name given a value that an environment can hold
	assigns bool
	// A statement the grammar can't read, or one that names a variable with an equals sign
	malformed bool
}

// Statements of a .env text in order, whitespace after the last left out, and the byte of the data each character starts at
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
		// Lines end at \r\n, \n or \r, as python-dotenv counts them
		for ; counted < s.head; counted++ {
			if chars[counted] == '\n' || chars[counted] == '\r' && (counted+1 == len(chars) || chars[counted+1] != '\n') {
				number++
			}
		}
		s.number = number
		out = append(out, s)
	}
}

// .env text being read statement by statement, as python-dotenv 1.2.4 reads one (the version upstream pins) with its interpolation off
// as upstream reads it: whitespace is what Python's str.isspace takes, line breaks are \r\n, \n and \r
type dotenvReader struct {
	chars []rune
	// Character reading goes on from
	p int
}

// Next statement of the text, false when nothing but whitespace is left. A statement the grammar can't read takes the rest of the line
// reading stopped on and one line break, as python-dotenv's own reading of it does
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

// Reads the statement that starts at d.p into s as python-dotenv's parse_binding reads one: an optional export, a name or a comment, an
// equals sign and a value, an optional comment and the end of the line. False where the grammar stops, d.p left on the character it
// stopped at
func (d *dotenvReader) binding(s *dotenvStatement) bool {
	c, n := d.chars, len(d.chars)
	if q := d.p + len("export"); q < n && string(c[d.p:q]) == "export" && inLine(c[q]) {
		d.p = d.past(q, false)
	}
	switch {
	case d.p < n && c[d.p] == '#':
		// A comment, which names nothing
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
		// A # after the equals sign and a space starts a comment and leaves the value empty, one right after the sign is the value's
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

// Value that starts at d.p as python-dotenv's parse_value reads one, false for a quote that is never closed
func (d *dotenvReader) value() (string, bool) {
	c, n := d.chars, len(d.chars)
	if d.p == n || lineBreak(c[d.p]) {
		return "", true
	}
	if quote := c[d.p]; quote == '\'' || quote == '"' {
		// A backslash takes the character after it, a line break included, so an escaped quote closes nothing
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
			return doubleEscapes.Replace(raw), true
		}
		return singleEscapes.Replace(raw), true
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

// First character from i on that is no whitespace, a line break counting as whitespace only when lines is true
func (d *dotenvReader) past(i int, lines bool) int {
	for i < len(d.chars) && strs.Space(d.chars[i]) && (lines || !lineBreak(d.chars[i])) {
		i++
	}
	return i
}

// Whether the character ends a line of a .env text
func lineBreak(r rune) bool {
	return r == '\n' || r == '\r'
}

// Whether the character is whitespace inside a line of a .env text
func inLine(r rune) bool {
	return strs.Space(r) && !lineBreak(r)
}
