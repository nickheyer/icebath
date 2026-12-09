// Package stylefile reads style files, the YAML files that users and extensions ship to change how icebath looks. A style file starts
// from a built-in style and sets colors, ring colors, glyphs, greetings and banner art over it. Parse checks the whole format and draws
// nothing, so a server, a command and a window all refuse a bad file the same way.
package stylefile

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File is a style file that Parse read and found valid
type File struct {
	// The name the style goes by, in lower case
	Name string
	// A few words on how the style looks. Empty when the file leaves about out
	About string
	// The built-in style the file starts from, in lower case. DefaultName when the file leaves base out
	Base string
	// The colors the file sets, keyed by part. A part the file leaves out keeps the color from its base
	Colors map[string]RGB
	// Ring colors in order. Empty when the file keeps the ring from its base
	Ring []RGB
	// The glyphs the file sets, keyed by glyph name
	Glyphs map[string]Glyph
	// The line over the banner in a new session and the line written as icebath quits, trimmed
	Welcome, Goodbye string
	// Banner art in text, the wide art and the stacked art, with blank lines at either end trimmed
	Logo, Hero string
	// The keys the file sets that the format does not have. Parse leaves them out, and a check for an author warns about them
	Unread []Unread
}

// Glyph is one glyph a style file sets, in the field its shape uses
type Glyph struct {
	Shape Shape
	// The glyph for Text and Symbol
	Text string
	// The frames for Frames
	Frames []string
	// The symbols for Ramp, Steps in all
	Symbols []rune
}

// Unread is a key in a style file that the format does not have
type Unread struct {
	// The key with the keys above it, such as colors.acent
	Key string
	// Line number for the key
	Line int
	// The keys the format has at the same place, written the same way, to suggest the one meant
	Known []string
}

// Error is why Parse refused a style file: a sentence for the user, and the line it is about. The line is zero when the sentence is
// about the whole file.
type Error struct {
	Line int
	Text string
}

func (e *Error) Error() string {
	return e.Text
}

// Keys a style file reads at the top, under colors, under brand and under banner
var (
	topKeys    = []string{"name", "about", "base", "colors", "glyphs", "brand", "banner"}
	colorKeys  = append(slices.Clone(parts), "ring")
	brandKeys  = []string{"welcome", "goodbye"}
	bannerKeys = []string{"logo", "hero"}
)

// The line number in a YAML error
var errorLine = regexp.MustCompile(`line ([0-9]+)`)

// Parse reads a style file and checks it against the format. The style takes the fallback as its name when the file leaves name out, for
// example the file name without its extension. Every error Parse returns is an *Error.
func Parse(fallback string, data []byte) (File, error) {
	r := &reader{named: called(fallback), merging: map[*yaml.Node]bool{}}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		line := 0
		if m := errorLine.FindStringSubmatch(err.Error()); m != nil {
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

// The state of one Parse
type reader struct {
	file File
	// How messages refer to the style, such as the style frost
	named string
	// The mappings that entries is expanding through <<, to catch a mapping merged into itself
	merging map[*yaml.Node]bool
}

// One key in a mapping, with its value
type entry struct {
	key, value *yaml.Node
}

// name reads the name of the style, or takes the fallback, and checks that no built-in style has it
func (r *reader) name(e entry, fallback string) error {
	name, err := r.text(e, "name")
	if err != nil {
		return err
	}
	r.file.Name = strings.ToLower(strings.TrimSpace(cmp.Or(strings.TrimSpace(name), fallback)))
	switch {
	case r.file.Name == "":
		return r.refuse(e.key, "The style has no name. Give it a name under the key name.")
	case slices.Contains(builtin, r.file.Name):
		return r.refuse(e.key, "%s has the same name as a built-in style. Give it another name.", strs.Capital(called(r.file.Name)))
	}
	r.named = called(r.file.Name)
	return nil
}

// base reads the built-in style the file starts from
func (r *reader) base(e entry) error {
	base, err := r.text(e, "base")
	if err != nil {
		return err
	}
	base = strings.TrimSpace(base)
	r.file.Base = cmp.Or(strings.ToLower(base), DefaultName)
	if !slices.Contains(builtin, r.file.Base) {
		return r.refuse(e.value, "%s starts from the base %s, which is not a built-in style. Use %s.", strs.Capital(r.named), base,
			strs.Or(builtin))
	}
	return nil
}

// colors reads the colors under colors and the ring
func (r *reader) colors(e entry) error {
	keys, err := r.keys(e.value, "colors", colorKeys)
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
				return r.refuse(set.key, "%s sets the color %s to nothing, because YAML reads %s as a comment. Put the color in quotes: %q.",
					strs.Capital(r.named), part, hidden, hidden)
			}
			continue
		}
		c, ok := Color(text)
		if !ok {
			return r.refuse(set.value, "%s sets the color %s to %q, which is not a #rrggbb color.", strs.Capital(r.named), part, text)
		}
		if r.file.Colors == nil {
			r.file.Colors = map[string]RGB{}
		}
		r.file.Colors[part] = c
	}
	return r.ring(keys["ring"])
}

// ring reads the ring colors in order. A missing or empty list keeps the ring from the base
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
				return r.refuse(item, "%s has an empty ring color, because YAML reads %s as a comment. Put the color in quotes: %q.",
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
			return r.refuse(item, "%s has the ring color %q, which is not a #rrggbb color.", strs.Capital(r.named), text)
		}
		r.file.Ring = append(r.file.Ring, c)
	}
	return nil
}

// glyphs reads the glyphs the file sets, each found by the form its name folds to
func (r *reader) glyphs(e entry) error {
	list, err := r.entries(e.value, "glyphs")
	if err != nil {
		return err
	}
	written := map[string]string{}
	for _, set := range list {
		as := set.key.Value
		name, known := folded[Fold(as)]
		switch {
		case !known:
			return r.refuse(set.key, "%s sets the glyph %s, which icebath does not have.", strs.Capital(r.named), as)
		case shapes[name] == Fixed:
			return r.refuse(set.key, "%s sets the glyph %s, which looks the same in every style.", strs.Capital(r.named), as)
		case written[name] != "":
			return r.refuse(set.key, "%s sets the glyph %s twice, written %s and %s.", strs.Capital(r.named), name, written[name], as)
		}
		written[name] = as
		glyph, err := r.glyph(set.value, as, shapes[name])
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

// glyph reads the value for one glyph in the shape it takes
func (r *reader) glyph(node *yaml.Node, as string, shape Shape) (Glyph, error) {
	bad := func(at *yaml.Node, want string) (Glyph, error) {
		return Glyph{}, r.refuse(at, "The glyph %s in %s must be %s, not %s.", as, r.named, want, shown(at))
	}
	out := Glyph{Shape: shape}
	text, isText := word(node)
	switch shape {
	case Frames:
		if node.Kind != yaml.SequenceNode {
			return bad(node, "a list of frames")
		}
		if len(node.Content) == 0 {
			return Glyph{}, r.refuse(node, "The glyph %s in %s must have at least one frame.", as, r.named)
		}
		for _, item := range node.Content {
			item = target(item)
			frame, ok := word(item)
			if !ok || strings.TrimSpace(frame) == "" {
				return Glyph{}, r.refuse(item, "The glyph %s in %s has the frame %s, and every frame must be text that is not blank.", as,
					r.named, shown(item))
			}
			out.Frames = append(out.Frames, frame)
		}
	case Ramp:
		if !isText || utf8.RuneCountInString(text) != Steps {
			return bad(node, fmt.Sprintf("text with %d symbols", Steps))
		}
		out.Symbols = []rune(text)
	case Symbol:
		if !isText || utf8.RuneCountInString(text) != 1 || strings.TrimSpace(text) == "" {
			return bad(node, "one character that is not blank")
		}
		out.Text = text
	default:
		if !isText || strings.TrimSpace(text) == "" {
			return bad(node, "text that is not blank")
		}
		out.Text = text
	}
	return out, nil
}

// words reads the greetings under brand and the banner art under banner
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

// lines trims the blank lines at either end of banner art and keeps the spaces that place its letters
func lines(art string) string {
	return strings.Trim(art, "\n")
}

// keys reads a mapping with the keys given. A key the mapping sets that is not among them goes to Unread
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

// entries lists the keys a mapping sets, with their values. A key the mapping sets itself wins over a key merged in with <<, and an
// earlier mapping in a merge wins over a later one. A key set twice in one mapping is an error, as in any YAML. A value of nothing gives an
// empty list, and any value besides a mapping is an error
func (r *reader) entries(node *yaml.Node, at string) ([]entry, error) {
	node = target(node)
	if node == nil || null(node) {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, r.wrong(node, at, "a mapping")
	}
	if r.merging[node] {
		return nil, r.refuse(node, "%s merges a mapping into itself with <<.", strs.Capital(r.named))
	}
	r.merging[node] = true
	defer delete(r.merging, node)
	var out []entry
	put := func(e entry) {
		if i := slices.IndexFunc(out, func(had entry) bool { return had.key.Value == e.key.Value }); i >= 0 {
			out[i] = e
			return
		}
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
	return out, nil
}

// text reads a key that takes text. Empty when the key is missing or set to nothing
func (r *reader) text(e entry, at string) (string, error) {
	if e.value == nil {
		return "", nil
	}
	var out string
	if e.value.Kind != yaml.ScalarNode || e.value.Decode(&out) != nil {
		return "", r.wrong(e.value, at, "text")
	}
	return out, nil
}

// wrong refuses a key set to the wrong kind of value. An empty path stands for the whole file
func (r *reader) wrong(node *yaml.Node, at, want string) error {
	if at == "" {
		return r.refuse(node, "%s must be a YAML mapping, with keys such as name, base and colors.", strs.Capital(r.named))
	}
	return r.refuse(node, "The key %s in %s must be %s, not %s.", at, r.named, want, shown(node))
}

// refuse makes the error about a node in the file, at the line the node is on
func (r *reader) refuse(node *yaml.Node, format string, args ...any) error {
	line := 0
	if node != nil {
		line = node.Line
	}
	return &Error{Line: line, Text: fmt.Sprintf(format, args...)}
}

// called words a style for a message, such as the style frost
func called(name string) string {
	if name = strings.TrimSpace(name); name == "" {
		return "the style"
	}
	return "the style " + name
}

// under gives the path to a key below the keys at, such as colors.accent
func under(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}

// target follows an alias to the node it points at. Any other node is its own target
func target(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		return node.Alias
	}
	return node
}

// null is whether a node is YAML's nothing, such as ~ or a key with no value after it
func null(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.ShortTag() == "!!null"
}

// word gives the text of a node that YAML reads as a string. False for a number, true or false, nothing, a list and a mapping
func word(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
		return "", false
	}
	return node.Value, true
}

// shown words a value for a message: a string in quotes, a number or true or false as written, and a list, a mapping or nothing by its kind
func shown(node *yaml.Node) string {
	switch {
	case node == nil || null(node):
		return "nothing"
	case node.Kind == yaml.SequenceNode:
		return "a list"
	case node.Kind == yaml.MappingNode:
		return "a mapping"
	case node.ShortTag() == "!!str":
		return strconv.Quote(node.Value)
	}
	return node.Value
}

// commented finds a #rrggbb color that YAML read as a comment, which happens when a file writes a color without quotes. It looks only at a
// value that is nothing, and at the comments on that value and on the nodes given with it. Empty when no comment is a color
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
