// Package stylefile parses and validates YAML style files used to customize icebath colors, glyphs, greetings, and banners.
package stylefile

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File represents a validated style file parsed by Parse.
type File struct {
	// Name is the lowercased style name.
	Name string
	// About is a short description of the style, or empty if omitted.
	About string
	// Base is the lowercased built-in style name to inherit from, defaulting to DefaultName.
	Base string
	// Colors maps overridden part names to their RGB values.
	Colors map[string]RGB
	// Ring lists custom ring colors in order, or is empty to inherit from Base.
	Ring []RGB
	// Glyphs maps glyph names to their parsed definitions.
	Glyphs map[string]Glyph
	// Welcome and Goodbye are the trimmed session startup and exit messages.
	Welcome, Goodbye string
	// Logo and Hero are the wide and stacked banner strings with leading and trailing blank lines removed.
	Logo, Hero string
	// Unread records unrecognized keys ignored during parsing so validation can warn about them.
	Unread []Unread
}

// Resolved represents the effective palette and ring colors after overlaying style-file overrides onto a base style.
type Resolved struct {
	// Colors maps color part names to resolved 24-bit RGB values, or is nil for plain styles without color overrides.
	Colors map[string]RGB
	// Ring lists resolved ring colors in order, or is nil for plain styles without a ring override.
	Ring []RGB
	// Plain reports whether the style inherits from the plain built-in style.
	Plain bool
}

// Resolve merges color and ring overrides from f onto its base built-in style.
func (f File) Resolve() Resolved {
	base, ok := BuiltinSpec(cmp.Or(strings.TrimSpace(f.Base), DefaultName))
	if !ok {
		base, _ = BuiltinSpec(DefaultName)
	}
	out := Resolved{
		Colors: base.Colors,
		Ring:   base.Ring,
		Plain:  base.Plain,
	}
	if len(f.Colors) > 0 {
		if out.Colors == nil {
			out.Colors = make(map[string]RGB, len(f.Colors))
		}
		maps.Copy(out.Colors, f.Colors)
	}
	if len(f.Ring) > 0 {
		out.Ring = slices.Clone(f.Ring)
	}
	return out
}

// Glyph represents a single glyph override stored in the field matching its Shape.
type Glyph struct {
	Shape Shape
	// Text is the string value for Text and Symbol shapes.
	Text string
	// Frames lists animation frames for Frames shapes.
	Frames []string
	// Symbols lists the Steps runes for Ramp shapes.
	Symbols []rune
}

// Unread describes an unrecognized key encountered while parsing a style file.
type Unread struct {
	// Key is the dotted key path, such as "colors.acent".
	Key string
	// Line is the 1-based YAML line number for Key.
	Line int
	// Known lists valid keys at the same nesting level to suggest corrections.
	Known []string
}

// Error reports a style-file validation failure with its user-facing message and 1-based line number (0 for file-level errors).
type Error struct {
	Line int
	Text string
}

func (e *Error) Error() string {
	return e.Text
}

// Recognized YAML keys at the top level and inside colors, brand, and banner sections. colorKeys is built on first use.
var (
	topKeys    = []string{"name", "about", "base", "colors", "glyphs", "brand", "banner"}
	colorKeys  = sync.OnceValue(func() []string { return append(slices.Clone(parts), "ring") })
	brandKeys  = []string{"welcome", "goodbye"}
	bannerKeys = []string{"logo", "hero"}
)

// errorLine extracts the line number from a YAML parser error, compiled on first use.
var errorLine = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`line ([0-9]+)`) })

// Parse reads and validates a style file against the format, falling back to fallback when name is omitted.
// Any error returned is an *Error.
func Parse(fallback string, data []byte) (File, error) {
	r := &reader{named: called(fallback), merging: map[*yaml.Node]bool{}, expanded: map[*yaml.Node][]entry{}}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		line := 0
		if m := errorLine().FindStringSubmatch(err.Error()); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		return File{}, &Error{Line: line, Text: fmt.Sprintf("%s is not valid YAML: %s", strs.Capital(r.named),
			strs.Sentence(strings.TrimPrefix(strs.Line(err.Error()), "yaml: ")))}
	}
	var root *yaml.Node
	if len(doc.Content) > 0 {
		root = target(doc.Content[0])
	}
	if root != nil && root.Kind != yaml.MappingNode && !null(root) {
		return File{}, r.wrong(root, "", "")
	}
	top, err := r.keys(root, "", topKeys)
	if err != nil {
		return File{}, err
	}
	if err := r.name(top["name"], fallback); err != nil {
		return File{}, err
	}
	about, err := r.text(top["about"], "about")
	if err != nil {
		return File{}, err
	}
	r.file.About = strings.TrimSpace(about)
	if err := r.base(top["base"]); err != nil {
		return File{}, err
	}
	if err := r.colors(top["colors"]); err != nil {
		return File{}, err
	}
	if err := r.glyphs(top["glyphs"]); err != nil {
		return File{}, err
	}
	if err := r.words(top["brand"], top["banner"]); err != nil {
		return File{}, err
	}
	return r.file, nil
}

// reader tracks state for a single Parse call.
type reader struct {
	file File
	// named is the label used in error messages, such as "the style frost".
	named string
	// Active << merge targets, tracked to detect self-referential merges.
	merging map[*yaml.Node]bool
	// Mappings already expanded, so a mapping that aliases merge many times over is expanded once instead of once per path to it.
	expanded map[*yaml.Node][]entry
}

// entry pairs a YAML mapping key node with its value node.
type entry struct {
	key, value *yaml.Node
}

// name parses the style name or fallback and rejects conflicts with built-in styles.
func (r *reader) name(e entry, fallback string) error {
	name, err := r.text(e, "name")
	if err != nil {
		return err
	}
	r.file.Name = strings.ToLower(strings.TrimSpace(cmp.Or(strings.TrimSpace(name), fallback)))
	switch {
	case r.file.Name == "":
		return r.refuse(e.key, "The style is missing a name. Set one under the name key.")
	case slices.Contains(builtin(), r.file.Name):
		return r.refuse(e.key, "%s conflicts with a built-in style name. Choose another name.", strs.Capital(called(r.file.Name)))
	}
	r.named = called(r.file.Name)
	return nil
}

// base parses the built-in base style name.
func (r *reader) base(e entry) error {
	base, err := r.text(e, "base")
	if err != nil {
		return err
	}
	base = strings.TrimSpace(base)
	r.file.Base = cmp.Or(strings.ToLower(base), DefaultName)
	if !slices.Contains(builtin(), r.file.Base) {
		return r.refuse(e.value, "%s specifies unknown base style %s. Use %s.", strs.Capital(r.named), base,
			strs.Or(builtin()))
	}
	return nil
}

// colors parses color overrides and the ring palette under colors.
func (r *reader) colors(e entry) error {
	keys, err := r.keys(e.value, "colors", colorKeys())
	if err != nil {
		return err
	}
	for _, part := range parts {
		set, ok := keys[part]
		if !ok {
			continue
		}
		text, err := r.text(set, "colors."+part)
		if err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			if hidden := commented(set.value, set.key); hidden != "" {
				return r.refuse(set.key, "%s leaves color %s empty because YAML parses %s as a comment. Quote the color: %q.",
					strs.Capital(r.named), part, hidden, hidden)
			}
			continue
		}
		c, ok := Color(text)
		if !ok {
			return r.refuse(set.value, "%s sets color %s to %q, which is not a valid #rrggbb color.", strs.Capital(r.named), part, text)
		}
		if r.file.Colors == nil {
			r.file.Colors = map[string]RGB{}
		}
		r.file.Colors[part] = c
	}
	return r.ring(keys["ring"])
}

// ring parses ordered ring colors. Missing or empty values inherit from the base style.
func (r *reader) ring(e entry) error {
	if e.value == nil || null(e.value) {
		return nil
	}
	if e.value.Kind != yaml.SequenceNode {
		return r.wrong(e.value, "colors.ring", "a list of colors")
	}
	for _, item := range e.value.Content {
		item = target(item)
		if null(item) {
			if hidden := commented(item); hidden != "" {
				return r.refuse(item, "%s has an empty ring color because YAML parses %s as a comment. Quote the color: %q.",
					strs.Capital(r.named), hidden, hidden)
			}
			return r.refuse(item, "%s has an empty ring color. Write each ring color as #rrggbb.", strs.Capital(r.named))
		}
		var text string
		if item.Kind != yaml.ScalarNode || item.Decode(&text) != nil {
			return r.refuse(item, "%s has %s in its ring colors. Write each ring color as #rrggbb.", strs.Capital(r.named), shown(item))
		}
		c, ok := Color(text)
		if !ok {
			return r.refuse(item, "%s has ring color %q, which is not a valid #rrggbb color.", strs.Capital(r.named), text)
		}
		r.file.Ring = append(r.file.Ring, c)
	}
	return nil
}

// glyphs parses glyph overrides after normalizing their names.
func (r *reader) glyphs(e entry) error {
	list, err := r.entries(e.value, "glyphs")
	if err != nil {
		return err
	}
	written := map[string]string{}
	names, kinds := folded(), shapes()
	for _, set := range list {
		as := set.key.Value
		name, known := names[Fold(as)]
		switch {
		case !known:
			return r.refuse(set.key, "%s defines unknown glyph %s.", strs.Capital(r.named), as)
		case kinds[name] == Fixed:
			return r.refuse(set.key, "%s sets glyph %s, which is fixed across all styles.", strs.Capital(r.named), as)
		case written[name] != "":
			return r.refuse(set.key, "%s defines glyph %s twice (as %s and %s).", strs.Capital(r.named), name, written[name], as)
		}
		written[name] = as
		glyph, err := r.glyph(set.value, as, kinds[name])
		if err != nil {
			return err
		}
		if r.file.Glyphs == nil {
			r.file.Glyphs = map[string]Glyph{}
		}
		r.file.Glyphs[name] = glyph
	}
	return nil
}

// glyph parses a single glyph node according to its expected Shape.
func (r *reader) glyph(node *yaml.Node, as string, shape Shape) (Glyph, error) {
	bad := func(at *yaml.Node, want string) (Glyph, error) {
		return Glyph{}, r.refuse(at, "Glyph %s in %s must be %s, not %s.", as, r.named, want, shown(at))
	}
	out := Glyph{Shape: shape}
	text, isText := word(node)
	switch shape {
	case Frames:
		if node.Kind != yaml.SequenceNode {
			return bad(node, "a list of frames")
		}
		if len(node.Content) == 0 {
			return Glyph{}, r.refuse(node, "Glyph %s in %s must include at least one frame.", as, r.named)
		}
		for _, item := range node.Content {
			item = target(item)
			frame, ok := word(item)
			if !ok || strings.TrimSpace(frame) == "" {
				return Glyph{}, r.refuse(item, "Glyph %s in %s has frame %s, which must be a non-blank string.", as,
					r.named, shown(item))
			}
			out.Frames = append(out.Frames, frame)
		}
	case Ramp:
		if !isText || utf8.RuneCountInString(text) != Steps {
			return bad(node, fmt.Sprintf("a string of %d symbols", Steps))
		}
		out.Symbols = []rune(text)
	case Symbol:
		if !isText || utf8.RuneCountInString(text) != 1 || strings.TrimSpace(text) == "" {
			return bad(node, "a single non-blank character")
		}
		out.Text = text
	default:
		if !isText || strings.TrimSpace(text) == "" {
			return bad(node, "a non-blank string")
		}
		out.Text = text
	}
	return out, nil
}

// words parses greeting strings under brand and banner art under banner.
func (r *reader) words(brand, banner entry) error {
	greetings, err := r.keys(brand.value, "brand", brandKeys)
	if err != nil {
		return err
	}
	art, err := r.keys(banner.value, "banner", bannerKeys)
	if err != nil {
		return err
	}
	for _, text := range []struct {
		into *string
		set  entry
		at   string
		trim func(string) string
	}{
		{&r.file.Welcome, greetings["welcome"], "brand.welcome", strings.TrimSpace},
		{&r.file.Goodbye, greetings["goodbye"], "brand.goodbye", strings.TrimSpace},
		{&r.file.Logo, art["logo"], "banner.logo", lines},
		{&r.file.Hero, art["hero"], "banner.hero", lines},
	} {
		value, err := r.text(text.set, text.at)
		if err != nil {
			return err
		}
		*text.into = text.trim(value)
	}
	return nil
}

// lines trims leading and trailing newlines from banner art while preserving indentation.
func lines(art string) string {
	return strings.Trim(art, "\n")
}

// keys extracts recognized keys from a mapping and records unrecognized keys in Unread.
func (r *reader) keys(node *yaml.Node, at string, known []string) (map[string]entry, error) {
	list, err := r.entries(node, at)
	if err != nil {
		return nil, err
	}
	out := map[string]entry{}
	for _, e := range list {
		if slices.Contains(known, e.key.Value) {
			out[e.key.Value] = e
			continue
		}
		paths := make([]string, 0, len(known))
		for _, key := range known {
			paths = append(paths, under(at, key))
		}
		r.file.Unread = append(r.file.Unread, Unread{Key: under(at, e.key.Value), Line: e.key.Line, Known: paths})
	}
	return out, nil
}

// entries expands YAML << merges (local keys override merged keys, and earlier merge items take precedence) and rejects duplicate keys or non-mappings.
func (r *reader) entries(node *yaml.Node, at string) ([]entry, error) {
	node = target(node)
	if node == nil || null(node) {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, r.wrong(node, at, "a mapping")
	}
	if done, ok := r.expanded[node]; ok {
		return done, nil
	}
	if r.merging[node] {
		return nil, r.refuse(node, "%s merges a mapping into itself with <<.", strs.Capital(r.named))
	}
	r.merging[node] = true
	defer delete(r.merging, node)
	var out []entry
	placed := map[string]int{}
	put := func(e entry) {
		if i, had := placed[e.key.Value]; had {
			out[i] = e
			return
		}
		placed[e.key.Value] = len(out)
		out = append(out, e)
	}
	var own []entry
	seen := map[string]int{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := target(node.Content[i]), target(node.Content[i+1])
		if key.Kind == yaml.ScalarNode && key.Value == "<<" && key.ShortTag() == "!!merge" {
			sources := []*yaml.Node{value}
			if value.Kind == yaml.SequenceNode {
				sources = value.Content
			}
			for j := len(sources) - 1; j >= 0; j-- {
				merged, err := r.entries(sources[j], at)
				if err != nil {
					return nil, err
				}
				for _, e := range merged {
					put(e)
				}
			}
			continue
		}
		if line, twice := seen[key.Value]; twice {
			return nil, r.refuse(key, "%s sets the key %s twice, at lines %d and %d.", strs.Capital(r.named), under(at, key.Value), line,
				key.Line)
		}
		seen[key.Value] = key.Line
		own = append(own, entry{key: key, value: value})
	}
	for _, e := range own {
		put(e)
	}
	// Callers only read the list, and a merging caller copies its entries into a list of its own.
	r.expanded[node] = out
	return out, nil
}

// text reads a scalar string value, returning "" when the key is missing or null.
func (r *reader) text(e entry, at string) (string, error) {
	if e.value == nil {
		return "", nil
	}
	var out string
	if e.value.Kind != yaml.ScalarNode || e.value.Decode(&out) != nil {
		return "", r.wrong(e.value, at, "a string")
	}
	return out, nil
}

// wrong returns a type error for key path at, or for the root document when at is empty.
func (r *reader) wrong(node *yaml.Node, at, want string) error {
	if at == "" {
		return r.refuse(node, "%s must be a YAML mapping, with keys such as name, base and colors.", strs.Capital(r.named))
	}
	return r.refuse(node, "Key %s in %s must be %s, not %s.", at, r.named, want, shown(node))
}

// refuse constructs an *Error anchored at node's line number.
func (r *reader) refuse(node *yaml.Node, format string, args ...any) error {
	line := 0
	if node != nil {
		line = node.Line
	}
	return &Error{Line: line, Text: fmt.Sprintf(format, args...)}
}

// called formats a style label for error messages (for example, "the style frost").
func called(name string) string {
	if name = strings.TrimSpace(name); name == "" {
		return "the style"
	}
	return "the style " + name
}

// under joins a parent key path and child key with a dot.
func under(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}

// target dereferences YAML alias nodes through arbitrarily chained aliases, stopping on cycles.
func target(node *yaml.Node) *yaml.Node {
	var seen map[*yaml.Node]bool
	for node != nil && node.Kind == yaml.AliasNode && node.Alias != nil && !seen[node] {
		if seen == nil {
			seen = map[*yaml.Node]bool{}
		}
		seen[node] = true
		node = node.Alias
	}
	return node
}

// null reports whether node is a YAML !!null scalar.
func null(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.ShortTag() == "!!null"
}

// word returns the string content of a !!str scalar node.
func word(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
		return "", false
	}
	return node.Value, true
}

// shown formats a YAML node kind or value for error messages.
func shown(node *yaml.Node) string {
	switch {
	case node == nil || null(node):
		return "null"
	case node.Kind == yaml.SequenceNode:
		return "a list"
	case node.Kind == yaml.MappingNode:
		return "a mapping"
	case node.ShortTag() == "!!str":
		return strconv.Quote(node.Value)
	}
	return node.Value
}

// commented returns a #rrggbb value accidentally written as an unquoted YAML line comment on a null node.
func commented(value *yaml.Node, with ...*yaml.Node) string {
	if value == nil || !null(value) {
		return ""
	}
	for _, node := range append([]*yaml.Node{value}, with...) {
		comment := strings.TrimSpace(node.LineComment)
		if _, ok := Color(comment); ok && strings.HasPrefix(comment, "#") {
			return comment
		}
	}
	return ""
}
