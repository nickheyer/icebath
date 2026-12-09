// Package gfx shows pixel images over terminal cells through the graphics protocol a terminal is verified to draw
package gfx

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Protocol is the way a terminal takes an image
type Protocol int

const (
	None Protocol = iota
	KittyCells
	KittyPlaced
	Sixel
	ITerm
)

// Name of the protocol, which a terminal app reports and a status line shows
func (p Protocol) String() string {
	switch p {
	case KittyCells:
		return pictures.ProtocolKittyCells
	case KittyPlaced:
		return pictures.ProtocolKittyPlaced
	case Sixel:
		return pictures.ProtocolSixel
	case ITerm:
		return pictures.ProtocolITerm
	}
	return pictures.ProtocolNone
}

const (
	queryID      = 31
	kittyQuery   = "\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\"
	sizeQueries  = "\x1b[16t\x1b[14t"
	sixelQueries = "\x1b[?1;1;0S\x1b[?2;1;0S"
	assumedCellW = 9
	assumedCellH = 18
	firstID      = 0x2c0000
)

// traits lists the queries to send a terminal and the image features to expect from it, judged by its identity before it answers anything
type traits struct {
	kittyQuery, cells, shm, itermSure, itermMaybe, sixelQuery, sizeOnly bool
}

// known maps each terminal identity to its traits. Any other terminal gets the zero traits
var known = map[string]traits{
	"kitty":     {kittyQuery: true, cells: true, shm: true},
	"ghostty":   {kittyQuery: true, cells: true, shm: true},
	"wezterm":   {kittyQuery: true, itermMaybe: true, sixelQuery: true},
	"konsole":   {kittyQuery: true, sixelQuery: true},
	"rio":       {kittyQuery: true},
	"vscode":    {itermMaybe: true, sixelQuery: true},
	"iterm":     {itermSure: true, itermMaybe: true},
	"mintty":    {itermMaybe: true},
	"hyper":     {itermMaybe: true},
	"foot":      {sixelQuery: true},
	"xterm":     {sixelQuery: true},
	"mlterm":    {sixelQuery: true},
	"alacritty": {sizeOnly: true},
	"linux":     {sizeOnly: true},
	"dumb":      {sizeOnly: true},
}

// Terminal is a terminal the way the environment identifies it and the way it answered the probe.
type Terminal struct {
	mu      sync.Mutex
	id      tty.Identity
	program string
	traits  traits
	probed  bool
	// screen reports that GNU screen sits between the program and the terminal and does not pass images through, so images are not drawn
	// and the terminal is not queried
	screen bool
	// The terminal answered what it draws: its device attributes or the kitty graphics query
	answered                  bool
	tmux                      bool
	kitty                     bool
	sixel                     bool
	shm                       bool
	registers, sixelW, sixelH int
	cellW, cellH, pixW, pixH  int
	cols, rows                int
	broken                    [ITerm + 1]bool
	nextID                    uint32
	surfaces                  map[uint32]*Surface
	// Reels by the image id for each frame, so a refused frame marks its reel's protocol broken
	reels map[uint32]*Reel
	clock func() time.Time
	// Pictures the cards show and their layouts (picture.go)
	gallery gallery
	// wipe is the kitty command that deletes every image by the range of image ids that icebath gives out (Wipe)
	wipe string
}

// Terminal read from the process environment. Where shared memory may be used it makes and removes an object to learn whether this machine
// has them, so the app makes it off the UI loop
func New() *Terminal { return NewWith(os.Getenv) }

// NewWith returns the terminal an environment lookup identifies, for tests. Objects that ended icebath processes left are removed in
// the background.
func NewWith(getenv func(string) string) *Terminal {
	id := tty.Identify(getenv)
	t := &Terminal{id: id, program: id.Name, nextID: firstID, surfaces: map[uint32]*Surface{}, reels: map[uint32]*Reel{}, clock: time.Now}
	t.traits = known[t.program]
	t.tmux, t.screen = id.Tmux, id.Screen
	t.shm = t.traits.shm && !t.tmux && !t.screen && !id.Remote && shmWorks()
	if t.shm {
		go shmReap()
	}
	t.kitty = t.tmux && t.traits.cells
	t.wipe = t.Wrap("\x1b_Ga=d,d=R,x=" + strconv.Itoa(firstID) + ",y=" + strconv.FormatUint(math.MaxUint32, 10) + ",q=2\x1b\\")
	return t
}

// Identity returns how the app identifies the terminal, with tty.Identify
func (t *Terminal) Identity() tty.Identity { return t.id }

// Queries worth sending at start, nil when none is
func (t *Terminal) Probe() tea.Cmd {
	t.mu.Lock()
	t.probed = true
	t.mu.Unlock()
	if q := t.probe(); q != "" {
		return tea.Raw(q)
	}
	return nil
}

// Reports whether the terminal was asked what it draws
func (t *Terminal) Probed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.probed
}

// Kitty query by identity, cell and window pixel sizes, sixel limits by identity and device attributes last. No query goes through tmux
// or GNU screen, because the multiplexer would answer for the terminal
func (t *Terminal) probe() string {
	if t.tmux || t.screen {
		return ""
	}
	var b strings.Builder
	if t.traits.kittyQuery {
		b.WriteString(kittyQuery)
	}
	b.WriteString(sizeQueries)
	if t.traits.sizeOnly {
		return b.String()
	}
	if t.traits.sixelQuery {
		b.WriteString(sixelQueries)
	}
	b.WriteString(ansi.RequestPrimaryDeviceAttributes)
	return b.String()
}

// Sends the cell and pixel size queries again after a resize, once the terminal was asked what it draws
func (t *Terminal) Measure() tea.Cmd {
	if t.tmux || t.screen || !t.Probed() {
		return nil
	}
	return tea.Raw(sizeQueries)
}

// look has the facts that make a card repaint when they change
type look struct {
	proto    Protocol
	cw, ch   int
	measured bool
	shm      bool
}

func (t *Terminal) lookLocked() look {
	w, h, m := t.cellLocked()
	return look{t.protocolLocked(), w, h, m, t.shm}
}

// Takes a terminal answer and reports whether a change in it should make a card repaint
func (t *Terminal) Update(msg tea.Msg) bool {
	if m, ok := msg.(uv.KittyGraphicsEvent); ok {
		return t.graphicsAnswer(m)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	before := t.lookLocked()
	switch m := msg.(type) {
	case uv.CellSizeEvent:
		if m.Width > 0 && m.Height > 0 {
			t.cellW, t.cellH = m.Width, m.Height
		}
	case uv.PixelSizeEvent:
		if m.Width > 0 && m.Height > 0 {
			t.pixW, t.pixH = m.Width, m.Height
		}
	case tea.WindowSizeMsg:
		t.cols, t.rows = m.Width, m.Height
	case uv.PrimaryDeviceAttributesEvent:
		t.answered = true
		for _, a := range m {
			t.sixel = t.sixel || a == 4
		}
	case uv.UnknownCsiEvent:
		t.sixelLimit(string(m))
	default:
		return false
	}
	return t.lookLocked() != before
}

// Reads an XTSMGRAPHICS answer giving the color registers or the largest sixel image
func (t *Terminal) sixelLimit(seq string) {
	if !strings.HasPrefix(seq, "\x1b[?") || !strings.HasSuffix(seq, "S") {
		return
	}
	var v []int
	for _, f := range strings.Split(seq[3:len(seq)-1], ";") {
		n, err := strconv.Atoi(f)
		if err != nil {
			return
		}
		v = append(v, n)
	}
	switch {
	case len(v) == 3 && v[0] == 1 && v[1] == 0 && v[2] > 0:
		t.registers = v[2]
	case len(v) == 4 && v[0] == 2 && v[1] == 0 && v[2] > 0 && v[3] > 0:
		t.sixelW, t.sixelH = v[2], v[3]
	}
}

// graphicsAnswer routes a kitty graphics answer to the query, or to the surface or reel that uses the answered image id.
func (t *Terminal) graphicsAnswer(m uv.KittyGraphicsEvent) bool {
	ok := bytes.HasPrefix(m.Payload, []byte("OK"))
	t.mu.Lock()
	if m.Options.ID == queryID {
		before := t.lookLocked()
		t.kitty, t.answered = t.kitty || ok, true
		changed := t.lookLocked() != before
		t.mu.Unlock()
		return changed
	}
	if m.Options.ID <= 0 {
		t.mu.Unlock()
		return false
	}
	s := t.surfaces[uint32(m.Options.ID)]
	reel := t.reels[uint32(m.Options.ID)]
	now := t.clock()
	t.mu.Unlock()
	if s == nil {
		switch {
		case reel == nil || ok:
			return false
		case bytes.HasPrefix(m.Payload, []byte("ENOENT")):
			// Kitty no longer has the image a placement identified: the reel sends its frames again, and the stage finds the change
			t.lost(reel)
			return false
		}
		return t.refused(reel)
	}
	r := s.answer(uint32(m.Options.ID), ok, now)
	if !r.refused && !r.broken {
		return r.repaint
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	before := t.lookLocked()
	if r.refused {
		t.shm = false
	}
	if r.broken {
		t.broken[s.proto] = true
	}
	return r.repaint || t.lookLocked() != before
}

// Best protocol the terminal has been verified to draw, None when none is
func (t *Terminal) Protocol() Protocol {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.protocolLocked()
}

func (t *Terminal) protocolLocked() Protocol {
	for _, p := range []Protocol{KittyCells, KittyPlaced, ITerm, Sixel} {
		if t.drawsLocked(p) {
			return p
		}
	}
	return None
}

// Reports whether the terminal has been verified to draw the protocol
func (t *Terminal) Draws(p Protocol) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.drawsLocked(p)
}

// Verified check for one protocol: only kitty cells pass through tmux, and no protocol passes through GNU screen
func (t *Terminal) drawsLocked(p Protocol) bool {
	if t.screen {
		return false
	}
	_, _, measured := t.cellLocked()
	switch p {
	case KittyCells:
		return t.kitty && t.traits.cells && !t.broken[KittyCells]
	case KittyPlaced:
		return !t.tmux && t.kitty && !t.broken[KittyPlaced]
	case ITerm:
		return !t.tmux && t.traits.itermSure && !t.broken[ITerm]
	case Sixel:
		return !t.tmux && t.sixel && measured && !t.broken[Sixel]
	}
	return false
}

// Best protocol worth trying when the user forces images, the verified one else iTerm2 where it is plausible
func (t *Terminal) Guess() Protocol {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.guessLocked()
}

// Pixels across and down one cell, measured or assumed
func (t *Terminal) Cell() (w, h int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	w, h, _ = t.cellLocked()
	return w, h
}

// Reports whether the cell size came from the terminal rather than the assumption
func (t *Terminal) Measured() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _, m := t.cellLocked()
	return m
}

// Cell size from the cell report, otherwise the window in pixels over its cells, otherwise assumed
func (t *Terminal) cellLocked() (w, h int, measured bool) {
	switch {
	case t.cellW > 0 && t.cellH > 0:
		return t.cellW, t.cellH, true
	case t.pixW > 0 && t.pixH > 0 && t.cols > 0 && t.rows > 0:
		return max(t.pixW/t.cols, 1), max(t.pixH/t.rows, 1), true
	}
	return assumedCellW, assumedCellH, false
}

// Program returns the terminal's identity: a known name or the lower cased TERM
func (t *Terminal) Program() string { return t.program }

// Reports whether the terminal multiplexer wraps the session
func (t *Terminal) Tmux() bool { return t.tmux }

// One line of what was found, for a status line
func (t *Terminal) Describe() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	name := t.program
	if name == "" {
		name = "unknown terminal"
	}
	proto := t.protocolLocked()
	parts := []string{name, proto.String()}
	if t.shm && (proto == KittyCells || proto == KittyPlaced) {
		parts = append(parts, "shared memory")
	}
	w, h, measured := t.cellLocked()
	cells := fmt.Sprintf("%dx%d cells", w, h)
	if !measured {
		cells += " assumed"
	}
	parts = append(parts, cells)
	switch {
	case t.tmux:
		parts = append(parts, "tmux")
	case t.screen:
		parts = append(parts, "screen")
	}
	return strings.Join(parts, ", ")
}

// Reports whether kitty transmissions go through shared memory now
func (t *Terminal) shared() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.shm
}

// Stops shared memory for good after this machine failed to make an object
func (t *Terminal) dropShm() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.shm = false
}

// Color registers and largest sixel image, zero for whatever went unreported
func (t *Terminal) sixelLimits() (registers, w, h int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.registers, t.sixelW, t.sixelH
}

// Two fresh image ids for a surface
func (t *Terminal) allocIDs() [2]uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.nextID
	t.nextID += 2
	if t.nextID < firstID {
		t.nextID = firstID
	}
	return [2]uint32{a, a + 1}
}

// Routes kitty answers naming the images of the surface to it
func (t *Terminal) register(s *Surface) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.surfaces[s.ids[0]], t.surfaces[s.ids[1]] = s, s
}

// Stops routing kitty answers to the surface
func (t *Terminal) unregister(s *Surface) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range s.ids {
		if t.surfaces[id] == s {
			delete(t.surfaces, id)
		}
	}
}

// Sequence wrapped for tmux to pass to the terminal under it, unchanged outside tmux
func (t *Terminal) Wrap(seq string) string {
	if !t.tmux {
		return seq
	}
	return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
}
