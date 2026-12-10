package termux

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// Stanza stores one Debian control paragraph, keyed by lowercase field name with multi-line values joined by newlines.
type Stanza map[string]string

// Field returns the value for name using case-insensitive lookup.
func (s Stanza) Field(name string) string {
	return s[strings.ToLower(name)]
}

// longestLine sets the scanner buffer limit for control files.
const longestLine = 1 << 22

// Stanzas parses Debian control paragraphs separated by blank lines, supporting folded continuation lines.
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
				return nil, fmt.Errorf("line %d has a continuation with no preceding field", line)
			}
			current[last] += "\n" + strings.TrimSpace(text)
		case text[0] == '#':
		default:
			name, value, ok := strings.Cut(text, ":")
			if !ok || strings.TrimSpace(name) == "" || strings.ContainsAny(name, " \t") {
				return nil, fmt.Errorf("line %d is not a valid field: %s", line, text)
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

// Relation represents a package dependency constraint with an optional version operator and version.
type Relation struct {
	Name string
	// Op is "<<", "<=", "=", ">=", ">>", or empty when matching any version.
	Op      string
	Version string
}

// String formats the relation in Debian control syntax.
func (r Relation) String() string {
	if r.Op == "" {
		return r.Name
	}
	return r.Name + " (" + r.Op + " " + r.Version + ")"
}

// Takes reports whether version satisfies the relation's version constraint.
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

// Either formats a slice of alternative Relations joined by " | ".
func Either(group []Relation) string {
	parts := make([]string, len(group))
	for i, r := range group {
		parts[i] = r.String()
	}
	return strings.Join(parts, " | ")
}

// Relations parses a comma-separated dependency field into OR-groups of Relations.
// Architecture qualifiers and build profile restrictions are stripped, and < / > are normalized to <= / >=.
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

// relation parses one dependency alternative such as "openssl (>= 3.0.3)" or "python3:any".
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
		return Relation{}, fmt.Errorf("%q is missing a package name", strings.TrimSpace(text))
	}
	r := Relation{Name: name}
	if !versioned {
		return r, nil
	}
	inside, _, closed := strings.Cut(rest, ")")
	if !closed {
		return Relation{}, fmt.Errorf("%q has an unclosed version constraint", strings.TrimSpace(text))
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
		return Relation{}, fmt.Errorf("%q uses invalid version comparison operator %q", strings.TrimSpace(text), op)
	}
	if version == "" {
		return Relation{}, fmt.Errorf("%q is missing a version", strings.TrimSpace(text))
	}
	r.Op, r.Version = op, version
	return r, nil
}
