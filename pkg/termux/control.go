package termux

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// One paragraph of a control file, such as a package of an index or of dpkg's status: its fields by name in lower case, a field folded
// over several lines kept with its lines joined by newlines
type Stanza map[string]string

// Value of a field, its name in any case
func (s Stanza) Field(name string) string {
	return s[strings.ToLower(name)]
}

// Longest line of a control file read, the folded lines of an index's longest field each counting alone
const longestLine = 1 << 22

// Paragraphs of a control file as Debian's policy writes them: a field "Name: value", its continuation lines starting with a space or a
// tab, paragraphs apart by blank lines
func Stanzas(r io.Reader) ([]Stanza, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), longestLine)
	var out []Stanza
	current, last := Stanza{}, ""
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimRight(scanner.Text(), "\r")
		switch {
		case strings.TrimSpace(text) == "":
			if len(current) > 0 {
				out = append(out, current)
			}
			current, last = Stanza{}, ""
		case text[0] == ' ' || text[0] == '\t':
			if last == "" {
				return nil, fmt.Errorf("Line %d continues a field, but no field comes before it.", line)
			}
			current[last] += "\n" + strings.TrimSpace(text)
		case text[0] == '#':
		default:
			name, value, ok := strings.Cut(text, ":")
			if !ok || strings.TrimSpace(name) == "" || strings.ContainsAny(name, " \t") {
				return nil, fmt.Errorf("Line %d is not a field: %s", line, text)
			}
			last = strings.ToLower(name)
			current[last] = strings.TrimSpace(value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(current) > 0 {
		out = append(out, current)
	}
	return out, nil
}

// One package a relation names, with the version it asks for when it asks one
type Relation struct {
	Name string
	// <<, <=, =, >= or >>, empty for any version
	Op      string
	Version string
}

// The relation as a control file writes it
func (r Relation) String() string {
	if r.Op == "" {
		return r.Name
	}
	return r.Name + " (" + r.Op + " " + r.Version + ")"
}

// Whether a version of the package the relation names meets it
func (r Relation) Takes(version string) bool {
	if r.Op == "" {
		return true
	}
	c := Compare(version, r.Version)
	switch r.Op {
	case "<<":
		return c < 0
	case "<=":
		return c <= 0
	case "=":
		return c == 0
	case ">=":
		return c >= 0
	case ">>":
		return c > 0
	}
	return false
}

// Alternatives of one group of a relation field as a control file writes them, joined by a pipe
func Either(group []Relation) string {
	parts := make([]string, len(group))
	for i, r := range group {
		parts[i] = r.String()
	}
	return strings.Join(parts, " | ")
}

// Groups of alternatives of a field such as Depends: commas read as and, pipes as or, binding tighter. An architecture qualifier after a
// colon and the restrictions in brackets or angle brackets are dropped, as Termux builds one architecture per index. The operators < and
// > are read as <= and >=, as dpkg reads them
func Relations(field string) ([][]Relation, error) {
	var out [][]Relation
	for _, part := range strings.Split(field, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		var group []Relation
		for _, alternative := range strings.Split(part, "|") {
			r, err := relation(alternative)
			if err != nil {
				return nil, err
			}
			group = append(group, r)
		}
		out = append(out, group)
	}
	return out, nil
}

// One alternative of a relation, such as "openssl (>= 3.0.3)" or "python3:any"
func relation(text string) (Relation, error) {
	text = strings.TrimSpace(text)
	if i := strings.IndexAny(text, "[<"); i >= 0 && !strings.Contains(text[:i], "(") {
		text = strings.TrimSpace(text[:i])
	}
	name, rest, versioned := strings.Cut(text, "(")
	name = strings.TrimSpace(name)
	if i := strings.IndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	if name == "" || strings.ContainsAny(name, " \t") {
		return Relation{}, fmt.Errorf("%q has no package name.", strings.TrimSpace(text))
	}
	r := Relation{Name: name}
	if !versioned {
		return r, nil
	}
	inside, _, closed := strings.Cut(rest, ")")
	if !closed {
		return Relation{}, fmt.Errorf("%q leaves its version open.", strings.TrimSpace(text))
	}
	inside = strings.TrimSpace(inside)
	op := strings.TrimRight(inside[:len(inside)-len(strings.TrimLeft(inside, "<>="))], " ")
	version := strings.TrimSpace(strings.TrimLeft(inside, "<>="))
	switch op {
	case "<":
		op = "<="
	case ">":
		op = ">="
	case "<<", "<=", "=", ">=", ">>":
	default:
		return Relation{}, fmt.Errorf("%q uses %q, which is not a version comparison operator.", strings.TrimSpace(text), op)
	}
	if version == "" {
		return Relation{}, fmt.Errorf("%q has no version.", strings.TrimSpace(text))
	}
	r.Op, r.Version = op, version
	return r, nil
}
