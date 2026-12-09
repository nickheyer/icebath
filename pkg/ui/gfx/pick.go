package gfx

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// The way pictures are drawn for a setting and a terminal, and why, in a sentence a user reads
type Pick struct {
	// Pixel protocol in use, None for blocks of text or for nothing at all
	Protocol Protocol
	// Nothing is drawn
	Off bool
	Why string
}

// Name of the way, as the doctor, the report of the installation and the terminal's record say it: a protocol, blocks or off
func (p Pick) Way() string {
	switch {
	case p.Off:
		return pictures.WayOff
	case p.Protocol == None:
		return pictures.WayBlocks
	}
	return p.Protocol.String()
}

// The protocol in the words a user reads in a sentence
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

// A way name from Way in the words a user reads: a protocol in words, text blocks, or off
func WayWords(way string) string {
	for _, p := range []Protocol{KittyCells, KittyPlaced, Sixel, ITerm} {
		if p.String() == way {
			return p.Words()
		}
	}
	if way == pictures.WayOff {
		return "off"
	}
	return None.Words()
}

// The mode a setting's value names, or automatic for an unknown value
func Mode(value string) string {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case pictures.Kitty, pictures.Sixel, pictures.ITerm, pictures.Blocks, pictures.Off:
		return value
	// Other words for text blocks, from a value that a reference such as ${IMAGES} gives
	case "blocks", "text":
		return pictures.Blocks
	}
	return pictures.Auto
}

// The way pictures are drawn for the mode and what the terminal was found to draw: automatic takes the best protocol it answered. Kitty
// takes cells, otherwise placed. Sixel takes it once the terminal listed it and measured its cells. iTerm2 takes it where the terminal is
// or may be iTerm2, the same rule alpha uses for the pet. A protocol the terminal does not draw falls back to text blocks, and the reason
// says why
func (t *Terminal) Pick(mode string) Pick {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pickLocked(mode)
}

func (t *Terminal) pickLocked(mode string) Pick {
	name := t.id.Title()
	asked := func(p Protocol) string { return "Using " + p.Words() + " in " + name + "." }
	switch Mode(mode) {
	case pictures.Off:
		return Pick{Off: true, Why: "Image display is disabled."}
	case pictures.Blocks:
		return Pick{Why: "Images use text blocks, supported by all terminals."}
	case pictures.Kitty:
		for _, p := range []Protocol{KittyCells, KittyPlaced} {
			if t.drawsLocked(p) {
				return Pick{Protocol: p, Why: asked(p)}
			}
		}
		return Pick{Why: "Kitty graphics unavailable: " + name + " " + t.lacksLocked(KittyPlaced) + ". Using text blocks."}
	case pictures.Sixel:
		if t.drawsLocked(Sixel) {
			return Pick{Protocol: Sixel, Why: asked(Sixel)}
		}
		return Pick{Why: "Sixel unavailable: " + name + " " + t.lacksLocked(Sixel) + ". Using text blocks."}
	case pictures.ITerm:
		if t.drawsLocked(ITerm) || t.guessLocked() == ITerm {
			return Pick{Protocol: ITerm, Why: asked(ITerm)}
		}
		return Pick{Why: "iTerm2 images unavailable: " + name + " " + t.lacksLocked(ITerm) + ". Using text blocks."}
	}
	if p := t.protocolLocked(); p != None {
		return Pick{Protocol: p, Why: asked(p)}
	}
	return Pick{Why: tty.Opening(name) + " " + t.lacksLocked(None) + ". Using text blocks."}
}

// Why the terminal does not draw the protocol, the words after its name. For None, why it draws with no protocol at all
func (t *Terminal) lacksLocked(p Protocol) string {
	switch {
	case t.screen:
		return "runs in GNU screen, which does not support images"
	case t.tmux && p != KittyCells && p != KittyPlaced:
		return "runs in tmux, which supports only cell-based kitty images"
	case t.tmux && !t.traits.cells:
		return "runs in tmux outside kitty or Ghostty, so cell-based kitty images are unavailable"
	case p != None && t.broken[p]:
		return "rejected three consecutive images"
	case !t.probed:
		return "has not been checked for image support"
	case !t.answered:
		return "did not respond to the graphics check"
	}
	_, _, measured := t.cellLocked()
	switch p {
	case KittyCells, KittyPlaced:
		return "did not answer the kitty graphics query"
	case Sixel:
		if t.sixel && !measured {
			return "did not report its cell size"
		}
		return "did not report sixel support"
	case ITerm:
		return "does not support iTerm2 images"
	}
	return "did not report an image protocol"
}

// Best protocol worth trying when the user forces images, with the lock held
func (t *Terminal) guessLocked() Protocol {
	if p := t.protocolLocked(); p != None {
		return p
	}
	if !t.tmux && !t.screen && t.traits.itermMaybe && !t.broken[ITerm] {
		return ITerm
	}
	return None
}

// The protocols a terminal was found to draw and the way pictures are drawn in it, recorded by the app for the doctor and the installation
// report
type Report struct {
	Terminal string `json:"terminal"`
	Title    string `json:"title"`
	Tmux     bool   `json:"tmux,omitempty"`
	Screen   bool   `json:"screen,omitempty"`
	Remote   bool   `json:"remote,omitempty"`
	// The terminal answered what it draws
	Answered bool `json:"answered,omitempty"`
	// Protocols it was found to draw, and protocols for which it rejected three images in a row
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

// The protocols the terminal was found to draw and the way pictures are drawn in it for the mode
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
