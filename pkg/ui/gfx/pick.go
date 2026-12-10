package gfx

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Pick describes the resolved image rendering mode and a user-facing explanation.
type Pick struct {
	// Protocol is the active graphics protocol, or None for text blocks or disabled.
	Protocol Protocol
	// Off indicates image display is disabled.
	Off bool
	Why string
}

// Way returns the short identifier for the selected rendering mode (protocol, blocks, or off).
func (p Pick) Way() string {
	switch {
	case p.Off:
		return pictures.WayOff
	case p.Protocol == None:
		return pictures.WayBlocks
	}
	return p.Protocol.String()
}

// Words returns a human-readable phrase for the protocol.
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

// WayWords returns a human-readable phrase for a Way identifier.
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

// Mode normalizes an image mode setting value, defaulting to Auto.
func Mode(value string) string {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case pictures.Kitty, pictures.Sixel, pictures.ITerm, pictures.Blocks, pictures.Off:
		return value
	// Accept legacy/alias values for text blocks.
	case "blocks", "text":
		return pictures.Blocks
	}
	return pictures.Auto
}

// Pick selects the best graphics protocol for mode and terminal capabilities, falling back to text blocks with a reason.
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

// lacksLocked returns a clause explaining why p (or any protocol for None) is unavailable.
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

// guessLocked returns the verified protocol or plausible iTerm2 fallback; caller must hold t.mu.
func (t *Terminal) guessLocked() Protocol {
	if p := t.protocolLocked(); p != None {
		return p
	}
	if !t.tmux && !t.screen && t.traits.itermMaybe && !t.broken[ITerm] {
		return ITerm
	}
	return None
}

// Report summarizes terminal graphics capabilities and the selected rendering mode.
type Report struct {
	Terminal string `json:"terminal"`
	Title    string `json:"title"`
	Tmux     bool   `json:"tmux,omitempty"`
	Screen   bool   `json:"screen,omitempty"`
	Remote   bool   `json:"remote,omitempty"`
	// Answered indicates the terminal responded to capability queries.
	Answered bool `json:"answered,omitempty"`
	// Draws lists verified protocols; Refused lists protocols that rejected three consecutive images.
	Draws   []string `json:"draws,omitempty"`
	Refused []string `json:"refused,omitempty"`
	// Shared indicates Kitty shared memory transport is active.
	Shared bool `json:"shared,omitempty"`
	// Registers and Sixel limits reported by the terminal (0 if unset).
	Registers   int `json:"registers,omitempty"`
	SixelWidth  int `json:"sixel_width,omitempty"`
	SixelHeight int `json:"sixel_height,omitempty"`
	// Cell dimensions in pixels and whether they were measured from terminal reports.
	CellWidth  int  `json:"cell_width"`
	CellHeight int  `json:"cell_height"`
	Measured   bool `json:"measured,omitempty"`
	// Configured Mode, resolved Way, and explanation Why.
	Mode string `json:"mode"`
	Way  string `json:"way"`
	Why  string `json:"why"`
}

// Report returns a snapshot of terminal graphics capabilities for mode.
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
