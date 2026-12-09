// Colors and chrome shared by every icebath surface
package theme

import (
	"image/color"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"charm.land/lipgloss/v2"
)

// Theme is the palette and border set for drawing a deck
type Theme struct {
	Name string
	// About describes the style look in a few words
	About       string
	Bg          color.Color
	Surface     color.Color
	Text        color.Color
	TextDim     color.Color
	Steel       color.Color
	SteelBright color.Color
	Ghost       color.Color
	Accent      color.Color
	Ice         color.Color
	Pulse       color.Color
	Alive       color.Color
	Alarm       color.Color
	Ring        []color.Color
	Border      lipgloss.Border
	Glyphs      Glyphs
	Plain       bool
	// Sixteen ANSI colors programs in a terminal paint with, a nil entry leaving the host terminal color
	Terminal [16]color.Color
	// Brand has the extra parts that a style file adds beside its colors and marks. A kit style has an empty Brand
	Brand Brand
	// Serial is the number assigned when a source added the style, so a style that a source adds again under the same name counts as a
	// different style. A kit style has a zero Serial
	Serial uint64
}

// The words a style greets and parts with and its banner art, as alpha's skins have them
type Brand struct {
	// Welcome is the line over the banner for a new session, and Goodbye is the line that the app writes when it quits. Each is empty
	// when the style has no such line
	Welcome, Goodbye string
	// Logo and Hero are banner art written in text that replaces the icebath backdrop: Logo is the wide art for a window with enough
	// width, and Hero is the stacked art otherwise. Each is empty when the style has no such art. A color mark is [#rrggbb], [on #rrggbb]
	// for the ground or a style part such as [accent], [#rrggbb on surface] for both, and [/] ends the color
	Logo, Hero string
}

// ID identifies a style by its name and the serial from when a source added it, so drawings that use a style draw again once a different
// style takes that name
type ID struct {
	Name   string
	Serial uint64
}

// ID returns the style identity, which drawing caches use as a key
func (t Theme) ID() ID { return ID{Name: t.Name, Serial: t.Serial} }

// serials counts the serial numbers assigned to styles from sources. Each added style takes the next number
var serials atomic.Uint64

// Sixteen colors from their 24 bit values, dark then bright
func palette(v ...uint32) [16]color.Color {
	var out [16]color.Color
	for i := 0; i < len(v) && i < 16; i++ {
		out[i] = Hex(v[i])
	}
	return out
}

// Blackwall returns the near black palette from icebath.app
func Blackwall() Theme {
	return Theme{
		Name:        "blackwall",
		About:       "Near black with a red accent",
		Bg:          Hex(0x05070a),
		Surface:     Hex(0x0a0e13),
		Text:        Hex(0xdfe9f2),
		TextDim:     Hex(0x6c7f92),
		Steel:       Hex(0x18222d),
		SteelBright: Hex(0x2a3a4b),
		Ghost:       Hex(0x131b25),
		Accent:      Hex(0xe3122b),
		Ice:         Hex(0x9cc7e8),
		Pulse:       Hex(0xe3122b),
		Alive:       Hex(0x7fc7a5),
		Alarm:       Hex(0xff4757),
		Ring:        []color.Color{Hex(0x3b5169)},
		Border:      IcebathBorder(),
		Glyphs:      IcebathGlyphs(),
		Terminal:    palette(0x18222d, 0xe3122b, 0x7fc7a5, 0xe0b35a, 0x5b8fd6, 0xb07cd8, 0x9cc7e8, 0xdfe9f2, 0x3b5169, 0xff4757, 0x9fe3c1, 0xf0cc7a, 0x7fb0f0, 0xcf9cf0, 0xbfe0f8, 0xffffff),
	}
}

// Paper palette for bright rooms with the same red accent
func Light() Theme {
	return Theme{
		Name:        "light",
		About:       "Light background",
		Bg:          Hex(0xeef1f5),
		Surface:     Hex(0xfafbfd),
		Text:        Hex(0x141c26),
		TextDim:     Hex(0x647081),
		Steel:       Hex(0xd3dae3),
		SteelBright: Hex(0xb3bfcc),
		Ghost:       Hex(0xe3e8ee),
		Accent:      Hex(0xc8102e),
		Ice:         Hex(0x2f6f9f),
		Pulse:       Hex(0xc8102e),
		Alive:       Hex(0x2e8b63),
		Alarm:       Hex(0xd12f3f),
		Ring:        []color.Color{Hex(0x7d93a9)},
		Border:      IcebathBorder(),
		Glyphs:      IcebathGlyphs(),
		Terminal:    palette(0x141c26, 0xc8102e, 0x2e8b63, 0x9a6b00, 0x2f6f9f, 0x7a3fa0, 0x1d7f8f, 0x5c6b7d, 0x8a95a3, 0xd12f3f, 0x3aa077, 0xb8860b, 0x3f86bf, 0x9150c0, 0x2697ab, 0x2b3542),
	}
}

// Deep indigo palette with amber, cyan and magenta
func Taro() Theme {
	return Theme{
		Name:        "taro",
		About:       "Deep indigo with amber, cyan and magenta",
		Bg:          Hex(0x070a12),
		Surface:     Hex(0x0c1120),
		Text:        Hex(0xd6def7),
		TextDim:     Hex(0x667199),
		Steel:       Hex(0x2a3654),
		SteelBright: Hex(0x4b5d8c),
		Ghost:       Hex(0x1c2544),
		Accent:      Hex(0xffc857),
		Ice:         Hex(0x5ff1ff),
		Pulse:       Hex(0xff4fd8),
		Alive:       Hex(0x7cff9e),
		Alarm:       Hex(0xff5f6d),
		Ring:        []color.Color{Hex(0x5ff1ff), Hex(0x8a7dff), Hex(0xff4fd8), Hex(0x5ff1ff)},
		Border:      IcebathBorder(),
		Glyphs:      IcebathGlyphs(),
		Terminal:    palette(0x2a3654, 0xff5f6d, 0x7cff9e, 0xffc857, 0x8a7dff, 0xff4fd8, 0x5ff1ff, 0xd6def7, 0x4b5d8c, 0xff8a94, 0xa6ffbd, 0xffd98a, 0xa9a0ff, 0xff85e4, 0x9ff6ff, 0xffffff),
	}
}

// Black and white palette with saturated signal colors and a thick border for low vision
func Contrast() Theme {
	return Theme{
		Name:        "contrast",
		About:       "High contrast black and white with thick borders",
		Bg:          Hex(0x000000),
		Surface:     Hex(0x000000),
		Text:        Hex(0xffffff),
		TextDim:     Hex(0xbfbfbf),
		Steel:       Hex(0xffffff),
		SteelBright: Hex(0xffffff),
		Ghost:       Hex(0x808080),
		Accent:      Hex(0xffff00),
		Ice:         Hex(0x00ffff),
		Pulse:       Hex(0xff00ff),
		Alive:       Hex(0x00ff00),
		Alarm:       Hex(0xff0000),
		Ring:        []color.Color{Hex(0x00ffff)},
		Border:      lipgloss.ThickBorder(),
		Glyphs:      IcebathGlyphs(),
		Terminal:    palette(0x000000, 0xff0000, 0x00ff00, 0xffff00, 0x5c5cff, 0xff00ff, 0x00ffff, 0xffffff, 0x808080, 0xff5555, 0x55ff55, 0xffff55, 0x8080ff, 0xff55ff, 0x55ffff, 0xffffff),
	}
}

// Sixteen color palette with an ASCII border for terminals without true color or box drawing
func Plain() Theme {
	return Theme{
		Name:        "plain",
		About:       "16 colors and ASCII borders, for any terminal",
		Bg:          lipgloss.Black,
		Surface:     lipgloss.Black,
		Text:        lipgloss.White,
		TextDim:     lipgloss.BrightBlack,
		Steel:       lipgloss.BrightBlack,
		SteelBright: lipgloss.White,
		Ghost:       lipgloss.BrightBlack,
		Accent:      lipgloss.Yellow,
		Ice:         lipgloss.Cyan,
		Pulse:       lipgloss.Magenta,
		Alive:       lipgloss.Green,
		Alarm:       lipgloss.Red,
		Ring:        []color.Color{lipgloss.Cyan},
		Border:      lipgloss.ASCIIBorder(),
		Glyphs:      ASCIIGlyphs(),
		Plain:       true,
	}
}

// Neon green on black, the matrix terminal
func Cyberpunk() Theme {
	return Theme{
		Name:        "cyberpunk",
		About:       "Neon green on black",
		Bg:          Hex(0x000a00),
		Surface:     Hex(0x001200),
		Text:        Hex(0x00e038),
		TextDim:     Hex(0x1a8a30),
		Steel:       Hex(0x003000),
		SteelBright: Hex(0x004800),
		Ghost:       Hex(0x001a00),
		Accent:      Hex(0x00ff41),
		Ice:         Hex(0x00cc34),
		Pulse:       Hex(0xffb000),
		Alive:       Hex(0x00ff41),
		Alarm:       Hex(0xff003c),
		Ring:        []color.Color{Hex(0x00ff41)},
		Border:      IcebathBorder(),
		Glyphs:      IcebathGlyphs(),
	}
}

// The Dracula palette, purple and pink on slate
func Dracula() Theme {
	return Theme{
		Name:        "dracula",
		About:       "Purple and pink on slate",
		Bg:          Hex(0x282a36),
		Surface:     Hex(0x21222c),
		Text:        Hex(0xf8f8f2),
		TextDim:     Hex(0x6272a4),
		Steel:       Hex(0x44475a),
		SteelBright: Hex(0x6272a4),
		Ghost:       Hex(0x343746),
		Accent:      Hex(0xbd93f9),
		Ice:         Hex(0x8be9fd),
		Pulse:       Hex(0xff79c6),
		Alive:       Hex(0x50fa7b),
		Alarm:       Hex(0xff5555),
		Ring:        []color.Color{Hex(0xbd93f9), Hex(0xff79c6), Hex(0x8be9fd), Hex(0xbd93f9)},
		Border:      IcebathBorder(),
		Glyphs:      IcebathGlyphs(),
		Terminal:    palette(0x21222c, 0xff5555, 0x50fa7b, 0xf1fa8c, 0xbd93f9, 0xff79c6, 0x8be9fd, 0xf8f8f2, 0x6272a4, 0xff6e6e, 0x69ff94, 0xffffa5, 0xd6acff, 0xff92df, 0xa4ffff, 0xffffff),
	}
}

// builtin maps the kit style names to their constructors. The map is built once and never changes, so an application style can never
// replace a kit style
var builtin = func() map[string]func() Theme {
	out := map[string]func() Theme{}
	for _, style := range []func() Theme{Blackwall, Taro, Light, Contrast, Plain, Cyberpunk, Dracula} {
		out[style().Name] = style
	}
	return out
}()

// Named returns the kit style with the given name, or false when the name is unknown
func Named(name string) (Theme, bool) {
	fn, ok := builtin[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return Theme{}, false
	}
	return fn(), true
}

// All returns every kit style, sorted by name
func All() []Theme {
	out := make([]Theme, 0, len(builtin))
	for _, name := range Names() {
		out = append(out, builtin[name]())
	}
	return out
}

// Names returns the kit style names, sorted
func Names() []string {
	out := make([]string, 0, len(builtin))
	for name := range builtin {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Set is the style collection for one surface: the kit styles and the styles from each source, such as a profile styles folder or the
// profile extensions. Each surface keeps a separate Set, so styles from a source for one surface never reach another surface
type Set struct {
	mu      sync.RWMutex
	sources map[string]map[string]Theme
	// order lists the sources in the order that they first added styles. A style from an earlier source wins over a style with the same
	// name from a later source, so the styles that the user keeps, which arrive when the surface starts, win over extension styles
	order []string
}

func NewSet() *Set {
	return &Set{sources: map[string]map[string]Theme{}}
}

// Replace swaps the earlier styles from a source for its new styles and skips any style with an empty name or a kit style name. Each
// added style takes a new serial, so every cache keyed by style identity treats a style added again as a different style
func (s *Set) Replace(source string, styles []Theme) {
	added := map[string]Theme{}
	for _, style := range styles {
		name := strings.ToLower(strings.TrimSpace(style.Name))
		if _, kit := builtin[name]; kit || name == "" {
			continue
		}
		style.Name, style.Serial = name, serials.Add(1)
		added[name] = style
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.sources[source]; !known {
		s.order = append(s.order, source)
	}
	s.sources[source] = added
}

// Named returns the style with the given name: a kit style first, then the style from the first source that added that name. It returns
// false when the name is unknown
func (s *Set) Named(name string) (Theme, bool) {
	if look, ok := Named(name); ok {
		return look, true
	}
	name = strings.ToLower(strings.TrimSpace(name))
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, source := range s.order {
		if look, ok := s.sources[source][name]; ok {
			return look, true
		}
	}
	return Theme{}, false
}

// Every style, a name once, sorted by name
func (s *Set) All() []Theme {
	out := All()
	seen := map[string]bool{}
	s.mu.RLock()
	for _, source := range s.order {
		for name, look := range s.sources[source] {
			if !seen[name] {
				seen[name] = true
				out = append(out, look)
			}
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Names of every style, sorted
func (s *Set) Names() []string {
	var out []string
	for _, look := range s.All() {
		out = append(out, look.Name)
	}
	return out
}

// Ratio returns the perceived contrast ratio between two colors, from 1 for the same lightness to 21 for black on white
func Ratio(a, b color.Color) float64 {
	hi, lo := luminance(a), luminance(b)
	if hi < lo {
		hi, lo = lo, hi
	}
	return (hi + 0.05) / (lo + 0.05)
}

// Least contrast at which a color still reads as text on a background
const legible = 3

// On returns a text color that is legible on the background: the style text color, or the style backdrop color when the background is
// as light as the text
func (t Theme) On(bg color.Color) color.Color {
	if Ratio(t.Text, bg) >= Ratio(t.Bg, bg) {
		return t.Text
	}
	return t.Bg
}

// The wanted color where it reads on the background, otherwise the text color that does
func (t Theme) Over(bg, want color.Color) color.Color {
	if Ratio(want, bg) >= legible {
		return want
	}
	return t.On(bg)
}

// How light a color is to the eye, from 0 for black to 1 for white
func luminance(c color.Color) float64 {
	r, g, b, _ := c.RGBA()
	channel := func(v uint32) float64 {
		s := float64(v) / 0xffff
		if s <= 0.03928 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(r) + 0.7152*channel(g) + 0.0722*channel(b)
}

// Opaque color from a 24 bit RGB value
func Hex(v uint32) color.Color {
	return color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}
}

// Mix returns the color at fraction t on the way from a to b, and treats a nil side as the other side
func Mix(a, b color.Color, t float64) color.Color {
	if a == nil {
		a = b
	}
	if b == nil {
		b = a
	}
	if a == nil || t <= 0 {
		return a
	}
	if t >= 1 {
		return b
	}
	ar, ag, ab, _ := a.RGBA()
	br, bg, bb, _ := b.RGBA()
	return color.RGBA{R: lerp8(ar, br, t), G: lerp8(ag, bg, t), B: lerp8(ab, bb, t), A: 0xff}
}

// Darkens c toward black by amount
func Shade(c color.Color, amount float64) color.Color {
	return Mix(c, color.Black, amount)
}

// Produces n colors that run through the stops and return to the first so they tile seamlessly
func Ring(n int, stops ...color.Color) []color.Color {
	if len(stops) == 0 {
		return nil
	}
	if len(stops) == 1 || n < 2 {
		out := make([]color.Color, max(n, 1))
		for i := range out {
			out[i] = stops[0]
		}
		return out
	}
	if stops[0] != stops[len(stops)-1] {
		stops = append(append([]color.Color{}, stops...), stops[0])
	}
	return lipgloss.Blend1D(n, stops...)
}

func lerp8(a, b uint32, t float64) uint8 {
	fa, fb := float64(a>>8), float64(b>>8)
	return uint8(fa + (fb-fa)*t + 0.5)
}

// Glyphs is every mark the interface draws, swapped as one set so the full surface keeps one look.
type Glyphs struct {
	// Brand is the product mark beside the product name
	Brand    string
	Session  string
	Trace    string
	Agent    string
	Approval string
	Metrics  string
	Findings string
	Jobs     string
	Mission  string
	Sessions string
	Settings string
	Config   string
	Palette  string
	Terminal string
	Card     string
	Profiles string
	Models   string
	Rules    string
	Hooks    string
	MCP      string
	Tools    string
	Keys     string
	Ext      string
	Flow     string
	Read     string
	Write    string
	Edit     string
	Glob     string
	Grep     string
	Shell    string
	Output   string
	Kill     string
	Fetch    string
	Spawn    string
	Record   string
	Plan     string
	Server   string
	Tool     string
	Steer    string
	Thinking string
	Compact  string
	Hook     string
	Note     string
	Error    string
	Flag     string
	Ask      string
	Child    string
	Attach   string
	Cursor   string
	Marked   string
	Live     string
	Hollow   string
	Check    string
	Skip     string
	Todo     string
	Done     string
	Active   string
	Bullet   string
	Mask     string
	Fork     string
	// Send is the send button arrow, Voice is the voice input mark and Speak is the spoken replies mark
	Send  string
	Voice string
	Speak string
	Sep   string
	// Ellipsis marks text left out of a long output, always three periods
	Ellipsis string
	Close    string
	Prompt   string
	Notch    string
	Grip     string
	Back     string
	Forward  string
	Info     string
	Success  string
	Warn     string
	Fail     string
	Search   string
	// Bell is the notification button's mark on the bar, and Muted replaces it while pop-up notifications are silenced. Each is one code
	// point, because a terminal may draw a combining mark beside its letter.
	Bell      string
	Muted     string
	None      string
	Rule      string
	Dashed    string
	Bar       string
	Fill      string
	Slide     string
	Thumb     string
	SwitchOn  string
	SwitchOff string
	Caret     string
	Up        string
	Down      string
	Track     string
	Heavy     string
	Tick      string
	HeavyTick string
	Hit       string
	Full      string
	Empty     string
	// Ramp has eight bar graph levels from lowest to highest
	Ramp []rune
	// Spinner lists the working spinner frames
	Spinner []string
	// Chords maps bare navigation chords such as pgup to one cell symbols. A chord missing here shows as a text label
	Chords map[string]string
}

// IcebathGlyphs returns the icebath set: frost, signal and hazard marks in single cells.
func IcebathGlyphs() Glyphs {
	return Glyphs{
		Brand: "󰆧", Session: "❆", Trace: "⟁", Agent: "⟁", Approval: "!", Metrics: "⌬", Findings: "⌖", Jobs: "⎔", Mission: "⟐", Sessions: "⧈", Settings: "◩", Config: "⎈", Palette: "$", Terminal: "❯", Card: "▰",
		Profiles: "⍟", Models: "⟡", Rules: "§", Hooks: "↯", MCP: "⇆", Tools: "⌗", Keys: "⌥", Ext: "⧉", Flow: "⟳",
		Read: "◇", Write: "◆", Edit: "◈", Glob: "✶", Grep: "⚲", Shell: "⌁", Output: "⇩", Kill: "⊗", Fetch: "⇶", Spawn: "⟁", Record: "⌖", Plan: "≔", Server: "⇆", Tool: "⊳",
		Steer: "⤷", Thinking: "∴", Compact: "⇊", Hook: "↯", Note: "◦", Error: "✘", Flag: "!", Ask: "?", Child: "⟁", Attach: "⎘", Cursor: "▍", Marked: "▮",
		Live: "◉", Hollow: "○", Check: "✓", Skip: "⊠", Todo: "□", Done: "■", Active: "◈", Bullet: "▹", Mask: "∙", Fork: "⋔", Send: "➤", Voice: "∿", Speak: "♪",
		Sep: "│", Ellipsis: "...", Close: "✕", Prompt: "›", Notch: "▍", Grip: "⊹", Back: "❮", Forward: "❯", Info: "◈", Success: "✓", Warn: "◬", Fail: "✘", Search: "⚲", Bell: "✦", Muted: "⊘", None: "∅",
		Rule: "─", Dashed: "┈", Bar: "▎", Fill: "━", Slide: "┈", Thumb: "◆", SwitchOn: "━━●", SwitchOff: "●┈┈", Caret: "▎", Up: "⌃", Down: "⌄", Track: "┊", Heavy: "┃", Tick: "╂", HeavyTick: "╋", Hit: "◈", Full: "━", Empty: "─",
		Ramp:    []rune("▁▂▃▄▅▆▇█"),
		Spinner: []string{"⣾", "⣽", "⣻", "⢿", "⡿", "⣟", "⣯", "⣷"},
		Chords:  map[string]string{"pgup": "▲", "pgdown": "▼", "home": "↖", "end": "↘", "up": "↑", "down": "↓"},
	}
}

// ASCIIGlyphs returns the same marks in printable ASCII, for terminals without box drawing or symbol fonts.
func ASCIIGlyphs() Glyphs {
	return Glyphs{
		Brand: "#", Session: "~", Trace: "&", Agent: "&", Approval: "!", Metrics: "%", Findings: "!", Jobs: "@", Mission: "o", Sessions: "=", Settings: "%", Config: "*", Palette: "$", Terminal: ">", Card: "*",
		Profiles: "@", Models: "o", Rules: "S", Hooks: "!", MCP: "=", Tools: "+", Keys: "k", Ext: "x", Flow: "@",
		Read: "r", Write: "w", Edit: "e", Glob: "*", Grep: "/", Shell: "$", Output: "v", Kill: "x", Fetch: "@", Spawn: "&", Record: "!", Plan: ":", Server: "=", Tool: ">",
		Steer: "~", Thinking: ":", Compact: "v", Hook: "!", Note: "-", Error: "x", Flag: "!", Ask: "?", Child: "&", Attach: "+", Cursor: ">", Marked: "#",
		Live: "*", Hollow: "o", Check: "+", Skip: "x", Todo: "_", Done: "#", Active: ">", Bullet: "-", Mask: "*", Fork: "Y", Send: ">", Voice: "~", Speak: "*",
		Sep: "|", Ellipsis: "...", Close: "x", Prompt: ">", Notch: "|", Grip: "+", Back: "<", Forward: ">", Info: "*", Success: "+", Warn: "!", Fail: "x", Search: "/", Bell: "!", Muted: "z", None: "-",
		Rule: "-", Dashed: "-", Bar: "|", Fill: "=", Slide: "-", Thumb: "O", SwitchOn: "==O", SwitchOff: "O--", Caret: "|", Up: "^", Down: "v", Track: "|", Heavy: "#", Tick: "+", HeavyTick: "#", Hit: "*", Full: "#", Empty: "-",
		Ramp:    []rune(".:-=+*#%"),
		Spinner: []string{"|", "/", "-", "\\"},
		Chords:  map[string]string{},
	}
}

// Single line frame with square corners, the icebath border
func IcebathBorder() lipgloss.Border {
	return lipgloss.NormalBorder()
}
