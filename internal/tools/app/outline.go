package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// outlineDepth is how deep an outline nests before it shows a value nested deeper as its compact JSON, whole and wrapped at that depth,
	// so deep values keep room to read
	outlineDepth = 6
	// Most columns a list of objects is laid out in as a table
	tableColumns = 6
)

// Rows of a structured value as a user reads it, for a result whose shape icebath does not know, such as the structured content of an
// MCP tool: each field of an object a row of its name and value, a list of objects that share plain fields a table, a short list of plain
// values on one row, nested values indented under their name
func Outline(value any, width int, look theme.Theme) []string {
	o := &outliner{width: max(width, 20), look: look}
	o.value(value, 0)
	return o.rows
}

// Rows of the arguments a call was given as a user reads them, unfolded under its title: each argument a row of its name and value, a
// long text under its name as its lines. They are laid out once for each width and look, a window drawing the call again reading them from
// memory
func Arguments(raw string, width int, look theme.Theme) []string {
	key := basis{kind: kindArguments, width: width, look: look.ID(), text: maphash.String(seed, raw), sizes: [3]int{len(raw)}}
	if rows, ok := arguments.get(key); ok {
		return rows
	}
	rows := laidOut(raw, width, look)
	arguments.put(key, rows)
	return rows
}

// Rows of the arguments as an outline, or as their text when they are no JSON
func laidOut(raw string, width int, look theme.Theme) []string {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return Text(raw)
	}
	return Outline(value, width, look)
}

type outliner struct {
	width int
	look  theme.Theme
	rows  []string
}

// add adds a row set in by depth tree levels.
func (o *outliner) add(depth int, row string) {
	o.rows = append(o.rows, render.Nested(depth, row))
}

// deep adds a value nested past outlineDepth as its compact JSON, every line of it, set in by depth tree levels.
func (o *outliner) deep(depth int, value any) {
	encoded, err := json.Marshal(value)
	if err != nil {
		encoded = []byte(fmt.Sprint(value))
	}
	for _, line := range lines(string(encoded)) {
		o.add(depth, line)
	}
}

// room returns the width left for a row set in by depth tree levels.
func (o *outliner) room(depth int) int { return max(o.width-space.Lead*depth, 1) }

// Rows of a value at a depth: a plain value as its text, an object as its fields, a list as its items
func (o *outliner) value(value any, depth int) {
	if text, ok := scalar(value); ok {
		for _, line := range lines(text) {
			o.add(depth, line)
		}
		return
	}
	switch v := value.(type) {
	case map[string]any:
		o.object(v, depth)
	case []any:
		o.list(v, depth)
	}
}

// object adds an object's fields: each run of fields with a value on one line laid out as kit facts, so their values line up like every
// other labeled value, and each other field as its name with its value nested under it.
func (o *outliner) object(object map[string]any, depth int) {
	// An empty object adds no line, so no word stands in for a value
	if len(object) == 0 {
		return
	}
	var run []render.Fact
	flush := func() {
		for _, row := range render.Facts(run, o.room(depth), o.look) {
			o.add(depth, row)
		}
		run = nil
	}
	for _, key := range sortedKeys(object) {
		name, value := label(key), object[key]
		if line, ok := o.oneLine(name, value, depth); ok {
			run = append(run, render.Fact{Label: name, Value: line})
			continue
		}
		flush()
		o.add(depth, render.Dim(name, o.look))
		if depth+1 >= outlineDepth {
			o.deep(depth+1, value)
			continue
		}
		o.value(value, depth+1)
	}
	flush()
}

// oneLine returns a field's value on one line when the value fits on a line: a plain value without line breaks, or a short list of plain
// values that fits beside the name. An empty value never shows, so it is written as a dash.
func (o *outliner) oneLine(name string, value any, depth int) (string, bool) {
	if text, ok := scalar(value); ok {
		if parts := lines(text); len(parts) == 1 {
			return cmp.Or(parts[0], "-"), true
		}
		return "", false
	}
	if items, ok := value.([]any); ok {
		return o.inline(items, o.room(depth)-ansi.StringWidth(name)-render.ColumnGap)
	}
	return "", false
}

func (o *outliner) list(items []any, depth int) {
	if len(items) == 0 {
		return
	}
	if line, fits := o.inline(items, o.room(depth)); fits {
		o.add(depth, line)
		return
	}
	if o.table(items, depth) {
		return
	}
	for i, item := range items {
		if text, ok := scalar(item); ok {
			parts := lines(text)
			o.add(depth, render.Dim(o.look.Glyphs.Bullet, o.look)+" "+parts[0])
			for _, part := range parts[1:] {
				o.add(depth+1, part)
			}
			continue
		}
		o.add(depth, render.Dim(strconv.Itoa(i+1)+".", o.look))
		if depth+1 >= outlineDepth {
			o.deep(depth+1, item)
			continue
		}
		o.value(item, depth+1)
	}
}

// A list of plain values joined on one row when it fits the width, as a user lists them
func (o *outliner) inline(items []any, width int) (string, bool) {
	texts := make([]string, len(items))
	for i, item := range items {
		text, ok := scalar(item)
		if !ok || strings.Contains(text, "\n") {
			return "", false
		}
		texts[i] = text
	}
	line := strings.Join(texts, ", ")
	return line, len(items) > 0 && ansi.StringWidth(line) <= width
}

// A list of objects that share their fields, every value of them plain, laid out as a table. false for any other list
func (o *outliner) table(items []any, depth int) bool {
	if len(items) < 2 {
		return false
	}
	var keys []string
	cells := make([][]string, len(items))
	for i, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			return false
		}
		own := sortedKeys(object)
		if i == 0 {
			keys = own
		}
		if !slices.Equal(own, keys) || len(keys) == 0 || len(keys) > tableColumns {
			return false
		}
		for _, key := range keys {
			text, ok := scalar(object[key])
			if !ok {
				return false
			}
			cells[i] = append(cells[i], strs.Line(text))
		}
	}
	cols := make([]render.Column, len(keys))
	for i, key := range keys {
		cols[i] = render.Column{Title: label(key), Flex: 1}
	}
	for _, row := range strings.Split(render.Table(cols, cells, o.room(depth), o.look), "\n") {
		o.add(depth, row)
	}
	return true
}

// A plain value as text: a text as it is, a number as it was written, a switch as yes or no, and a null as an empty text. The bool is
// false for an object or a list.
func scalar(value any) (string, bool) {
	switch v := value.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case bool:
		if v {
			return "yes", true
		}
		return "no", true
	case json.Number:
		return v.String(), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case int, int64, int32:
		return fmt.Sprint(v), true
	}
	return "", false
}

// Lines of a plain value's text, an empty text as one empty line
func lines(text string) []string {
	if rows := Text(text); len(rows) > 0 {
		return rows
	}
	return []string{""}
}

// Name of a field as a user reads it: its words apart and the first a capital, such as Created at for created_at or createdAt
func label(key string) string {
	key = ansi.Strip(key)
	var words []string
	var word []rune
	runes := []rune(key)
	flush := func() {
		if len(word) > 0 {
			words = append(words, string(word))
			word = nil
		}
	}
	for i, r := range runes {
		switch {
		case r == '_' || r == '-' || r == ' ' || r == '.':
			flush()
		case unicode.IsUpper(r) && i > 0 && (unicode.IsLower(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1]) && unicode.IsUpper(runes[i-1])):
			flush()
			word = append(word, r)
		default:
			word = append(word, r)
		}
	}
	flush()
	for i, w := range words {
		if lower := strings.ToLower(w); lower != w && strings.ToUpper(w) != w {
			words[i] = lower
		}
	}
	if len(words) == 0 {
		return key
	}
	return strs.Capital(strings.Join(words, " "))
}

func sortedKeys(object map[string]any) []string {
	return slices.Sorted(maps.Keys(object))
}
