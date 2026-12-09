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
	// tableColumns is the maximum number of columns for a list of objects laid out as a table
	tableColumns = 6
)

// Outline returns readable rows for a structured value with a shape that icebath does not know, such as the structured content from an MCP
// tool. An object becomes a row for each field with the field name and value, a list of objects that share plain fields becomes a table, a
// short list of plain values fits on one row, and nested values sit indented under their name.
func Outline(value any, width int, look theme.Theme) []string {
	o := &outliner{width: max(width, 20), look: look}
	o.value(value, 0)
	return o.rows
}

// Arguments returns readable rows for the call arguments in raw, unfolded under the call title: a row with the name and value for each
// argument, and a long text as its lines under its name. The rows are laid out once for each width and look, and a window that draws the
// call again reads them from the cache.
func Arguments(raw string, width int, look theme.Theme) []string {
	key := basis{kind: kindArguments, width: width, look: look.ID(), text: maphash.String(seed, raw), sizes: [3]int{len(raw)}}
	if rows, ok := arguments.get(key); ok {
		return rows
	}
	rows := laidOut(raw, width, look)
	arguments.put(key, rows)
	return rows
}

// laidOut returns the arguments in raw as an outline, or as plain text rows when raw is not valid JSON.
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

// value adds the rows for a value at depth: a plain value as its text, an object as its fields, and a list as its items.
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
	// An empty object adds nothing. The outline does not show a word in place of the value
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

// inline joins a list of plain values on one row, separated by commas. The bool is false when the list is empty, when an item is not plain
// or has a line break, or when the row is wider than width.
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

// table lays out a list as a table and returns true when the list has two or more items, every item is an object with the same field set
// of one to tableColumns fields, and every value is plain. Otherwise it returns false without adding rows.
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

// scalar returns a plain value as text: a string unchanged, a number in its written form, a bool as yes or no, and a null as an empty
// string. The bool is false when value is an object or a list.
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

// lines splits the text for a plain value into the rows that Text returns, or one empty row when the text is blank.
func lines(text string) []string {
	if rows := Text(text); len(rows) > 0 {
		return rows
	}
	return []string{""}
}

// label turns a field key into a readable name. It splits the key into words at underscores, dashes, spaces, dots and case changes,
// lowercases each mixed-case word, keeps all-caps words, and capitalizes the first word, for example Created at for created_at or createdAt.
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
