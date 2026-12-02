package gfx

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Values of a setting that says how pictures are drawn, as the settings of the app name them
const (
	ModeAuto   = "auto"
	ModeKitty  = "kitty"
	ModeSixel  = "sixel"
	ModeITerm  = "iterm"
	ModeBlocks = "unicode"
	ModeOff    = "off"
)

// The way pictures are drawn as a setting asks and the terminal draws, and why, in a sentence a person reads
type Pick struct {
	// Protocol of the pixels, None for blocks of text or for nothing at all
	Protocol Protocol
	// Nothing is drawn
	Off bool
	Why string
}

// Name of the way, as the doctor, the report of the installation and the terminal's record say it: a protocol, blocks or off
func (p Pick) Way() string {
	switch {
	case p.Off:
		return ModeOff
	case p.Protocol == None:
		return "blocks"
	}
	return p.Protocol.String()
}

// The protocol as a person reads it in a sentence
func (p Protocol) Words() string {
	switch p {
	case KittyCells:
		return "kitty graphics in cells"
	case KittyPlaced:
		return "kitty graphics placed on the screen"
	case Sixel:
		return "sixel"
	case ITerm:
		return "iTerm2 images"
	}
	return "text blocks"
}

// The way a pick names, as Way gives it, as a person reads it: a protocol in words, text blocks, or off
func WayWords(way string) string {
	for _, p := range []Protocol{KittyCells, KittyPlaced, Sixel, ITerm} {
		if p.String() == way {
			return p.Words()
		}
	}
	if way == ModeOff {
		return "off"
	}
	return None.Words()
}

// The mode a setting's value names, automatic for one it does not
func Mode(value string) string {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case ModeKitty, ModeSixel, ModeITerm, ModeBlocks, ModeOff:
		return value
	case "blocks", "text":
		return ModeBlocks
	}
	return ModeAuto
}

// Way pictures are drawn as the mode asks and the terminal was found to draw: automatic takes the best protocol it answered; kitty takes
// cells, else placed; sixel takes it once the terminal listed it and measured its cells; iTerm2 takes it where the terminal is iTerm2 or
// may be, as alpha draws the pet; a protocol the terminal does not draw falls to text blocks, and the reason says why
func (t *Terminal) Pick(mode string) Pick {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pickLocked(mode)
}

func (t *Terminal) pickLocked(mode string) Pick {
	name := t.id.Title()
	asked := func(p Protocol) string { return "Images are set to " + p.Words() }
	switch Mode(mode) {
	case ModeOff:
		return Pick{Off: true, Why: "Images are set off, so none is drawn."}
	case ModeBlocks:
		return Pick{Why: "Images are set to text blocks, which every terminal draws."}
	case ModeKitty:
		for _, p := range []Protocol{KittyCells, KittyPlaced} {
			if t.drawsLocked(p) {
				return Pick{Protocol: p, Why: asked(p) + ", which " + name + " draws."}
			}
		}
		return Pick{Why: "Images are set to kitty graphics, which " + name + " " + t.lacksLocked(KittyPlaced) + ", so text blocks are drawn."}
	case ModeSixel:
		if t.drawsLocked(Sixel) {
			return Pick{Protocol: Sixel, Why: asked(Sixel) + ", which " + name + " draws."}
		}
		return Pick{Why: asked(Sixel) + ", which " + name + " " + t.lacksLocked(Sixel) + ", so text blocks are drawn."}
	case ModeITerm:
		if t.drawsLocked(ITerm) || t.guessLocked() == ITerm {
			return Pick{Protocol: ITerm, Why: asked(ITerm) + ", which " + name + " draws."}
		}
		return Pick{Why: asked(ITerm) + ", which " + name + " " + t.lacksLocked(ITerm) + ", so text blocks are drawn."}
	}
	if p := t.protocolLocked(); p != None {
		return Pick{Protocol: p, Why: tty.Opening(name) + " draws " + p.Words() + ", the best way it answered."}
	}
	return Pick{Why: tty.Opening(name) + " " + t.lacksLocked(None) + ", so images are drawn in text blocks."}
}

// Why the terminal does not draw the protocol, the words after its name; for None why it draws no protocol at all
func (t *Terminal) lacksLocked(p Protocol) string {
	switch {
	case t.screen:
		return "runs behind GNU screen, which passes no image on"
	case t.tmux && p != KittyCells && p != KittyPlaced:
		return "runs behind tmux, which passes on only kitty images drawn in cells"
	case t.tmux && !t.traits.placeholders:
		return "runs behind tmux, which passes on only kitty images drawn in cells, and is not kitty or Ghostty"
	case p != None && t.broken[p]:
		return "refused three of its images in a row"
	case !t.probed:
		return "was not asked what it draws yet"
	case !t.answered:
		return "has not answered what it draws"
	}
	_, _, measured := t.cellLocked()
	switch p {
	case KittyCells, KittyPlaced:
		return "did not answer the kitty graphics query"
	case Sixel:
		if t.sixel && !measured {
			return "did not say how large its cells are"
		}
		return "did not list sixel among what it draws"
	case ITerm:
		return "is not iTerm2 nor a terminal that takes its images"
	}
	return "answered no way of drawing images"
}

// Best protocol worth trying when the person forces images, with the lock held
func (t *Terminal) guessLocked() Protocol {
	if p := t.protocolLocked(); p != None {
		return p
	}
	if !t.tmux && !t.screen && t.traits.itermMaybe && !t.broken[ITerm] {
		return ITerm
	}
	return None
}

// What a terminal was found to draw and the way pictures are drawn in it, as the doctor and the report of the installation tell it and
// the app keeps it for them
type Report struct {
	Terminal string `json:"terminal"`
	Title    string `json:"title"`
	Tmux     bool   `json:"tmux,omitempty"`
	Screen   bool   `json:"screen,omitempty"`
	Remote   bool   `json:"remote,omitempty"`
	// The terminal answered what it draws
	Answered bool `json:"answered,omitempty"`
	// Protocols it was found to draw, and those it refused three images of
	Draws   []string `json:"draws,omitempty"`
	Refused []string `json:"refused,omitempty"`
	// Kitty images go through shared memory
	Shared bool `json:"shared,omitempty"`
	// Colour registers and largest sixel image it reported, zero for what it did not
	Registers   int `json:"registers,omitempty"`
	SixelWidth  int `json:"sixel_width,omitempty"`
	SixelHeight int `json:"sixel_height,omitempty"`
	// Pixels of a cell, and whether the terminal said them rather than their being assumed
	CellWidth  int  `json:"cell_width"`
	CellHeight int  `json:"cell_height"`
	Measured   bool `json:"measured,omitempty"`
	// The setting, the way it gave and why
	Mode string `json:"mode"`
	Way  string `json:"way"`
	Why  string `json:"why"`
}

// What the terminal was found to draw and the way pictures are drawn in it as the mode asks
func (t *Terminal) Report(mode string) Report {
	t.mu.Lock()
	defer t.mu.Unlock()
	pick := t.pickLocked(mode)
	w, h, measured := t.cellLocked()
	r := Report{Terminal: t.program, Title: t.id.Title(), Tmux: t.tmux, Screen: t.screen, Remote: t.id.Remote, Answered: t.answered,
		Shared: t.shm, Registers: t.registers, SixelWidth: t.sixelW, SixelHeight: t.sixelH, CellWidth: w, CellHeight: h, Measured: measured,
		Mode: Mode(mode), Way: pick.Way(), Why: pick.Why}
	for _, p := range []Protocol{KittyCells, KittyPlaced, Sixel, ITerm} {
		if t.drawsLocked(p) {
			r.Draws = append(r.Draws, p.String())
		}
		if t.broken[p] {
			r.Refused = append(r.Refused, p.String())
		}
	}
	return r
}
