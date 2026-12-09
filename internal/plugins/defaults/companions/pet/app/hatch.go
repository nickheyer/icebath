package app

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"image"
	"image/png"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pet/hatch"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// hatchContext is the Hatch page's keymap context.
const hatchContext = "hatch"

var hatchKeys = []keys.Action{
	{ID: "hatch.use", Context: hatchContext, Label: "hatch", Doc: "Hatch the highlighted look, or keep the hatched pet", Default: []string{"enter"}},
	{ID: "hatch.prev", Context: hatchContext, Label: "previous look", Doc: "Highlight the previous look", Default: []string{"left"}, Quiet: true},
	{ID: "hatch.next", Context: hatchContext, Label: "next look", Doc: "Highlight the next look", Default: []string{"right"}, Quiet: true},
	{ID: "hatch.another", Context: hatchContext, Label: "another look", Doc: "Draw one more look to choose from", Default: []string{"a"}},
	{ID: "hatch.preview", Context: hatchContext, Label: "preview", Doc: "Watch the hatched pet's moves", Default: []string{"p"}},
	{ID: "hatch.resume", Context: hatchContext, Label: "continue", Doc: "Continue a stopped or failed hatch", Default: []string{"r"}},
	{ID: "hatch.discard", Context: hatchContext, Label: "discard", Doc: "Stop the hatch, or discard what it made", Default: []string{"d"}},
	{ID: "hatch.new", Context: hatchContext, Label: "new", Doc: "Describe a new pet to hatch"},
}

// Hatch states in the service's terms.
const (
	hatchDrawing   = "drawing"
	hatchPicking   = "picking"
	hatchHatching  = "hatching"
	hatchReady     = "ready"
	hatchStopped   = "stopped"
	hatchFailed    = "failed"
	hatchCancelled = "cancelled"
	hatchKept      = "kept"
	hatchDiscarded = "discarded"
)

const (
	// hatchBoxCols is the hatch box's width inside its frame. hatchBoxLook and hatchBoxLookRows are the block of cells that its look takes,
	// and hatchBoxSay the rows its words take, all fixed for the whole hatch so the box never changes size.
	hatchBoxCols     = 26
	hatchBoxLook     = 12
	hatchBoxLookRows = hatchBoxLook / 2
	hatchBoxSay      = 2
	// pageLookCols and pageLookRows size a look's block of cells on the Hatch page, and pageLookLeast is the narrowest block worth drawing.
	pageLookCols  = 20
	pageLookRows  = pageLookCols / 2
	pageLookLeast = 10
	// refollow is the pause before the terminal follows a hatch again after its stream broke.
	refollow = 2 * time.Second
)

// ended reports whether the hatch ended for good: it failed, the user stopped it, or its pet was kept or discarded.
func ended(it *petv1.Hatching) bool {
	switch it.GetState() {
	case hatchFailed, hatchCancelled, hatchKept, hatchDiscarded:
		return true
	}
	return false
}

// newestOf returns the hatch that a terminal follows from a list ordered newest first: the newest running one, otherwise the newest of
// all. It returns nil when the list is empty.
func newestOf(hatches []*petv1.Hatching) *petv1.Hatching {
	for _, it := range hatches {
		if !ended(it) {
			return it
		}
	}
	if len(hatches) > 0 {
		return hatches[0]
	}
	return nil
}

// watching is the hatch a terminal follows: the profile's newest hatch in the service's last message, and the stream that follows it
// while it runs. pictures has the first looks read so far by their number, drawn like the pet, and asked has the looks being read.
// sheet is the hatched pet's sheet, and idle its resting look for the key idleKey, made off the UI loop while idleMaking is set.
type watching struct {
	id         string
	it         *petv1.Hatching
	live       bool
	stop       context.CancelFunc
	asked      map[int]bool
	pictures   map[int]*gfx.Picture
	sheet      *pet.Sheet
	reading    bool
	idle       *look
	idleKey    lookKey
	idleMaking bool
}

// release has the terminal delete the hatch's pictures.
func (w *watching) release() {
	for _, picture := range w.pictures {
		picture.Close()
	}
	w.idle.close()
}

// hatchScreen returns the Hatch screen: /hatch with a description, cancel or status.
func (c *companion) hatchScreen() tui.Screen {
	return tui.Screen{
		ID:      hatchScreen,
		Group:   tui.GroupApp,
		Order:   31,
		Title:   "Hatch",
		Short:   "Create a pet from a description",
		Slash:   []string{"hatch"},
		Usage:   "[<description>|cancel|status]",
		Actions: hatchKeys,
		Where:   map[string]string{hatchContext: "Hatch"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return c.hatchOpen(kit, strings.TrimSpace(argument))
		},
	}
}

// hatchOpen runs /hatch with its arguments: cancel stops the running hatch or discards what it made, status reports the hatch in a toast,
// and anything else opens the Hatch page. The page opens the new hatch form when the arguments describe a pet or no hatch runs.
func (c *companion) hatchOpen(kit *tui.Kit, argument string) tea.Cmd {
	switch strings.ToLower(argument) {
	case "cancel", "stop":
		return c.stopHatch(kit)
	case "status":
		return c.hatchStatus(kit)
	}
	p := &hatchPage{c: c, kit: kit}
	return p.open(argument)
}

// hatches reads the profile's hatches and follows the newest, so a hatch started in another terminal, or before the app started, shows
// here too.
func (c *companion) hatches() tea.Cmd {
	ctx := c.kit.Env.Ctx
	return tui.Behind(func() func() tea.Cmd {
		listed, err := c.service.Hatches(ctx, &petv1.HatchesRequest{})
		if err != nil {
			return nil
		}
		return func() tea.Cmd { return c.watch(newestOf(listed.GetHatches())) }
	})
}

// watch follows the hatch in the service's message: the hatch box and the Hatch pages show it, and a stream reports every change until
// it ends. A nil hatch stops following the current hatch, and the terminal deletes its pictures.
func (c *companion) watch(it *petv1.Hatching) tea.Cmd {
	w := &c.hatch
	if it == nil {
		if w.id == "" {
			return nil
		}
		if w.stop != nil {
			w.stop()
		}
		w.release()
		c.hatch = watching{}
		c.version++
		for page := range c.pages {
			page.follow()
		}
		return c.touch()
	}
	if it.GetId() != w.id {
		if w.stop != nil {
			w.stop()
		}
		w.release()
		c.hatch = watching{id: it.GetId(), asked: map[int]bool{}, pictures: map[int]*gfx.Picture{}}
	}
	cmd := c.hatched(it)
	if !c.hatch.live && !ended(it) {
		c.stream(it.GetId())
	}
	return cmd
}

// stream opens a stream that reports each hatch change to the UI loop. When the stream breaks while the hatch runs, such as when the
// server restarts, it opens again after a pause. When the service no longer has the hatch, the terminal reads the profile's hatches again.
func (c *companion) stream(id string) {
	kit := c.kit
	ctx, stop := context.WithCancel(kit.Env.Ctx)
	c.hatch.stop, c.hatch.live = stop, true
	go func() {
		stream, err := c.service.Follow(ctx, &petv1.HatchIdRequest{Id: id})
		if err == nil {
			var last *petv1.Hatching
			for {
				response, failed := stream.Receive()
				if failed != nil {
					err = failed
					break
				}
				if it := response.GetHatch(); !proto.Equal(it, last) {
					last = it
					kit.Apply(func() tea.Cmd { return c.hatched(it) })
				}
			}
			stream.Close()
		}
		gone := connect.CodeOf(err) == connect.CodeNotFound
		kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil || c.hatch.id != id {
				return nil
			}
			c.hatch.live = false
			switch {
			case gone:
				return c.hatches()
			case ended(c.hatch.it):
				return nil
			}
			return tui.After(ctx, refollow, func() tea.Cmd {
				if c.hatch.id == id && !c.hatch.live && !ended(c.hatch.it) {
					c.stream(id)
				}
				return nil
			})
		})
	}()
}

// hatched takes in the hatch in the service's message: it reads the looks not read yet and the sheet once the pet hatched, draws the
// window again, updates the open Hatch pages, and raises a toast when the hatch reaches a step that waits for the user or fails.
func (c *companion) hatched(it *petv1.Hatching) tea.Cmd {
	w := &c.hatch
	if it.GetId() != w.id {
		return nil
	}
	var cmds []tea.Cmd
	if before := w.it; !proto.Equal(it, before) {
		w.it = it
		c.version++
		cmds = append(cmds, c.touch(), c.reached(before, it))
		for page := range c.pages {
			page.follow()
		}
	}
	// An ended hatch's pictures were removed, so only a running hatch's looks are read
	for _, i := range it.GetDrawn() {
		if at := int(i); !ended(it) && w.pictures[at] == nil && !w.asked[at] {
			cmds = append(cmds, c.readLook(it.GetId(), at))
		}
	}
	if it.GetState() == hatchReady && w.sheet == nil && !w.reading {
		cmds = append(cmds, c.readSheet(it.GetId()))
	}
	return tea.Batch(cmds...)
}

// reached returns the toast for a hatch that moved on to a step that waits for the user, or that failed, so the outcome reaches the user
// wherever they are. A hatch seen for the first time raises none, and so does a change that the user made, which says its own outcome.
func (c *companion) reached(before, it *petv1.Hatching) tea.Cmd {
	if before == nil || before.GetState() == it.GetState() {
		return nil
	}
	title := it.GetTitle()
	switch it.GetState() {
	case hatchPicking:
		return c.kit.WM.Toast("The looks for "+title+" are ready. Pick a look in /hatch.", wm.Info, wm.DefaultToastTTL)
	case hatchReady:
		return c.kit.WM.Toast(title+" hatched. Keep or discard it in /hatch.", wm.Success, wm.DefaultToastTTL)
	case hatchFailed:
		return c.kit.WM.Toast("Hatching "+title+" failed: "+strs.Full(it.GetError()), wm.Error, wm.DefaultToastTTL)
	}
	return nil
}

// readLook reads one of the hatch's first looks off the UI loop, cut to what it shows, and makes its picture. A look that can't be read
// is asked for again at the hatch's next change.
func (c *companion) readLook(id string, at int) tea.Cmd {
	c.hatch.asked[at] = true
	ctx := c.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.Look(ctx, &petv1.LookRequest{Id: id, Look: int32(at)})
		var pixels []byte
		var w, h int
		if err == nil {
			if decoded, err := png.Decode(bytes.NewReader(response.GetData())); err == nil {
				img := pet.NRGBA(decoded)
				if shown := pet.Opaque(img); !shown.Empty() {
					img = pet.NRGBA(img.SubImage(shown))
				}
				w, h, pixels = img.Rect.Dx(), img.Rect.Dy(), pixelsOf(img)
			}
		}
		return func() tea.Cmd {
			if c.hatch.id != id {
				return nil
			}
			delete(c.hatch.asked, at)
			if pixels == nil {
				return nil
			}
			c.hatch.pictures[at] = c.kit.Env.Graphics.Frames([][]byte{pixels}, w, h)
			c.version++
			return c.touch()
		}
	})
}

// readSheet reads the hatched pet's sheet off the UI loop. A sheet that can't be read is asked for again at the hatch's
// next change.
func (c *companion) readSheet(id string) tea.Cmd {
	c.hatch.reading = true
	ctx := c.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.Look(ctx, &petv1.LookRequest{Id: id, Sheet: true})
		var sheet *pet.Sheet
		if err == nil {
			sheet, _ = pet.Decode(response.GetData())
		}
		return func() tea.Cmd {
			if c.hatch.id != id {
				return nil
			}
			c.hatch.reading, c.hatch.sheet = false, sheet
			return nil
		}
	})
}

// pixelsOf returns a picture's pixels at four bytes each, row after row from its top left, for a picture that may be part of a larger one.
func pixelsOf(img *image.NRGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	out := make([]byte, w*h*4)
	for y := range h {
		at := img.PixOffset(img.Rect.Min.X, img.Rect.Min.Y+y)
		copy(out[y*w*4:(y+1)*w*4], img.Pix[at:at+w*4])
	}
	return out
}

// pageMode returns the mode that the hatch's pictures and the preview are drawn in: the pet's Rendering setting, or the app's image
// setting while the pet is set to Off, so looks can be picked with the pet hidden.
func (c *companion) pageMode() string {
	if c.set.way == pictures.Off {
		return c.kit.Env.Graphics.Mode()
	}
	return c.set.way
}

// pictured reports whether the hatch's pictures can be drawn at all: the theme draws pictures and the mode is not Off.
func (c *companion) pictured(t theme.Theme) bool {
	return !t.Plain && !c.kit.Env.Graphics.Pick(c.pageMode()).Off
}

// pageKey returns the key for the state's look when drawn in pageMode.
func (c *companion) pageKey(revision string, state pet.State) lookKey {
	key := lookKey{revision: revision, state: state, proto: c.kit.Env.Graphics.Pick(c.pageMode()).Protocol, scale: c.set.scale,
		width: c.set.cols}
	key.cw, key.ch = c.kit.Env.Graphics.Cell()
	return key
}

// thumb returns one of the hatch's first looks over the surface in a block of exactly cols by rows cells, the look shrunk into it and set
// in its middle. The block is blank before the look is read.
func (c *companion) thumb(at, cols, rows int, t theme.Theme) []string {
	picture := c.hatch.pictures[at]
	if picture != nil {
		picture.Draw(c.pageMode())
	}
	return (&look{picture: picture, cols: cols, rows: rows}).at(t.Surface)
}

// idleLook returns the hatched pet's resting look for the Hatch page, drawn like the pet beside the windows at its size, and nil before its
// sheet is read. When the size, the cell size or the method changes, it makes the look again off the UI loop and returns the look made
// before until the new one is ready. It is asked for while the page is drawn, so the new look reaches the UI loop through the kit.
func (c *companion) idleLook() *look {
	w := &c.hatch
	if w.sheet == nil {
		return nil
	}
	key := c.pageKey("hatch-"+w.id, pet.Idle)
	if (w.idle == nil || w.idleKey != key) && !w.idleMaking {
		w.idleMaking = true
		g, sheet, mode, id := c.kit.Env.Graphics, w.sheet, c.pageMode(), w.id
		go func() {
			made := makeLook(g, sheet, sheet.Bounds(), key, mode)
			c.kit.Apply(func() tea.Cmd {
				if c.hatch.id != id || c.hatch.sheet != sheet {
					made.close()
					if c.hatch.id == id {
						c.hatch.idleMaking = false
					}
					return nil
				}
				c.hatch.idle.close()
				c.hatch.idle, c.hatch.idleKey, c.hatch.idleMaking = made, key, false
				return nil
			})
		}()
	}
	return w.idle
}

// boxWords has the words that the hatch box says in each state that shows the box, each one statement short enough for hatchBoxSay rows.
var boxWords = map[string]string{
	hatchDrawing:  "Drawing the looks.",
	hatchPicking:  "Pick a look in /hatch.",
	hatchHatching: "Drawing the moves.",
	hatchReady:    "Keep or discard it in /hatch.",
	hatchStopped:  "Stopped. Continue it in /hatch.",
}

// progressOf returns the hatch's progress: looks drawn and asked for until a look is picked, then move rows drawn and in all.
func progressOf(it *petv1.Hatching) (done, total int) {
	if it.GetPicked() < 0 {
		return len(it.GetDrawn()), max(int(it.GetLooks()), len(it.GetDrawn()))
	}
	return int(it.GetDone()), int(it.GetTotal())
}

// hatchBox returns the box shown above the pet while a hatch runs or waits for the user: the hatch's newest look, one statement on what
// it does or waits for, and its progress bar, a block apart each. Every block keeps fixed rows from the first step to the last, so the box
// never changes size during the hatch. The plain style leaves the look out, because that style never draws pictures. It returns nil when
// no hatch runs.
func (c *companion) hatchBox(t theme.Theme) []string {
	it := c.hatch.it
	if it == nil || ended(it) {
		return nil
	}
	if b := &c.hatchBoxed; b.ok && b.version == c.Version() && b.style == t.ID() {
		return b.rows
	}
	room := hatchBoxCols - 2*boxPadX
	var blocks [][]string
	if c.pictured(t) {
		shown := int(it.GetPicked())
		if drawn := it.GetDrawn(); shown < 0 && len(drawn) > 0 {
			shown = int(drawn[len(drawn)-1])
		}
		block := c.thumb(shown, hatchBoxLook, hatchBoxLookRows, t)
		pad := strings.Repeat(" ", (room-hatchBoxLook)/2)
		for i := range block {
			block[i] = pad + block[i]
		}
		blocks = append(blocks, block)
	}
	said := strings.Split(render.Wrap(boxWords[it.GetState()], room), "\n")
	for len(said) < hatchBoxSay {
		said = append(said, "")
	}
	done, total := progressOf(it)
	blocks = append(blocks, said, []string{bar(done, total, room, t)})
	rows := framed(edgeTitle(edgeRoom(hatchBoxCols), "Hatching ", it.GetTitle(), ""), render.Blocks(blocks...), hatchBoxCols, t)
	c.hatchBoxed.ok, c.hatchBoxed.version, c.hatchBoxed.style, c.hatchBoxed.rows = true, c.Version(), t.ID(), rows
	return rows
}

// barLeast is the narrowest progress bar that is drawn beside its count.
const barLeast = 4

// bar returns a progress bar width columns wide in the theme's bar glyphs, its count render.ColumnGap columns after it. A width too narrow
// for a bar of barLeast columns beside its count shows the bar alone.
func bar(done, total, width int, t theme.Theme) string {
	done = min(max(done, 0), total)
	label := strings.Repeat(" ", render.ColumnGap) + strconv.Itoa(done) + " of " + strconv.Itoa(total)
	cells := width - ansi.StringWidth(label)
	if cells < barLeast {
		cells, label = max(width, 1), ""
	}
	filled := cells * done / max(total, 1)
	full, empty := cmp.Or(t.Glyphs.Full, "#"), cmp.Or(t.Glyphs.Empty, "-")
	return render.Good(strings.Repeat(full, filled), t) + render.Dim(strings.Repeat(empty, cells-filled)+label, t)
}

// statusOf returns one statement on the hatch for a toast: what it does or waits for, or why it failed, and the pictures drawn.
func statusOf(it *petv1.Hatching) string {
	title := it.GetTitle()
	done, total := progressOf(it)
	var said string
	switch it.GetState() {
	case hatchDrawing:
		said = fmt.Sprintf("Drawing the looks for %s: %d of %d.", title, done, total)
	case hatchPicking:
		said = "The looks for " + title + " are ready. Pick a look in /hatch."
	case hatchHatching:
		said = fmt.Sprintf("Drawing the moves for %s: %d of %d.", title, done, total)
	case hatchReady:
		said = title + " hatched. Keep or discard it in /hatch."
	case hatchStopped:
		said = "Hatching " + title + " stopped because icebath closed. Continue it in /hatch."
	case hatchFailed:
		said = "Hatching " + title + " failed: " + strs.Full(it.GetError())
	}
	return said + " " + strs.Count(int(it.GetImages()), "picture") + " drawn."
}

// hatchStatus reports the running hatch in a toast, or that no hatch runs.
func (c *companion) hatchStatus(kit *tui.Kit) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		listed, err := c.service.Hatches(kit.Env.Ctx, &petv1.HatchesRequest{})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			it := newestOf(listed.GetHatches())
			if it == nil || ended(it) && it.GetState() != hatchFailed {
				return tea.Batch(c.watch(it), kit.WM.Toast("No pet is being hatched.", wm.Info, wm.DefaultToastTTL))
			}
			return tea.Batch(c.watch(it), kit.WM.Toast(statusOf(it), wm.Info, wm.DefaultToastTTL))
		}
	})
}

// stopHatch stops the running hatch, or discards the pet it made or a failed hatch, and reports the result in a toast.
func (c *companion) stopHatch(kit *tui.Kit) tea.Cmd {
	ctx := kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		listed, err := c.service.Hatches(ctx, &petv1.HatchesRequest{})
		var it *petv1.Hatching
		stopped := false
		if err == nil {
			if it = newestOf(listed.GetHatches()); it != nil && (!ended(it) || it.GetState() == hatchFailed) {
				var response *petv1.HatchResponse
				if response, err = c.service.Discard(ctx, &petv1.HatchIdRequest{Id: it.GetId()}); err == nil {
					it, stopped = response.GetHatch(), true
				}
			}
		}
		return func() tea.Cmd {
			switch {
			case err != nil:
				return kit.WM.Toast(lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			case !stopped:
				return kit.WM.Toast("No pet is being hatched.", wm.Info, wm.DefaultToastTTL)
			case it.GetState() == hatchCancelled:
				return tea.Batch(c.watch(it), kit.WM.Toast("Stopped hatching "+it.GetTitle()+".", wm.Info, wm.DefaultToastTTL))
			}
			return tea.Batch(c.watch(it), kit.WM.Toast("Discarded "+it.GetTitle()+".", wm.Info, wm.DefaultToastTTL))
		}
	})
}

// hatchPage is one window's Hatch page: the followed hatch, its first looks to pick from, the pet it made, and the form that describes a
// new pet. listed is set once the hatches were read, id is the hatch shown last, and at is the highlighted look among those drawn. frame
// is the hatched pet's frame and gen the page clock's generation, which moves when the page closes. note is the hub's progress note
// number, zero while no note shows.
type hatchPage struct {
	c      *companion
	kit    *tui.Kit
	hub    *cards.Hub
	page   *cards.Page
	listed bool
	id     string
	at     int
	frame  int
	gen    int
	note   int
}

// hatchAsk has the new hatch form's starting values: the hatch's cost, and the settings' style, first looks and looking poses.
type hatchAsk struct {
	quote   *petv1.QuoteResponse
	style   string
	looks   int
	looking bool
}

// open opens the page, reads the hatches and follows the newest. It then opens the new hatch form when the arguments describe a pet or no
// hatch runs. A description given while a hatch runs does not open the form, because a profile hatches one pet at a time, and a toast
// explains this instead.
func (p *hatchPage) open(description string) tea.Cmd {
	c := p.c
	p.page = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "Hatch",
		Key:     hatchScreen,
		Context: hatchContext,
		Lines:   p.lines,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"hatch.use":     func(*cards.Page) tea.Cmd { return p.use() },
			"hatch.prev":    func(*cards.Page) tea.Cmd { return p.move(-1) },
			"hatch.next":    func(*cards.Page) tea.Cmd { return p.move(1) },
			"hatch.another": func(*cards.Page) tea.Cmd { return p.another() },
			"hatch.preview": func(*cards.Page) tea.Cmd { return p.preview() },
			"hatch.resume":  func(*cards.Page) tea.Cmd { return p.resume() },
			"hatch.discard": func(*cards.Page) tea.Cmd { return p.discard() },
			"hatch.new":     func(*cards.Page) tea.Cmd { return p.renew() },
		},
		Hints: func(*cards.Page) []wm.Hint { return p.hints() },
		Closed: func(*cards.Page) tea.Cmd {
			delete(c.pages, p)
			p.gen++
			return nil
		},
	})
	hub, cmd := p.kit.Show(hatchScreen, p.page)
	p.hub = hub
	c.pages[p] = true
	p.hub.Busy("Reading the hatches...")
	return tea.Batch(cmd, p.tick(p.gen), tui.Call(p.hub, func() (*petv1.HatchesResponse, error) {
		return c.service.Hatches(p.kit.Env.Ctx, &petv1.HatchesRequest{})
	}, func(listed *petv1.HatchesResponse) tea.Cmd {
		p.hub.Quiet()
		p.listed = true
		newest := newestOf(listed.GetHatches())
		cmd := c.watch(newest)
		p.follow()
		switch {
		case newest == nil || ended(newest):
			return tea.Batch(cmd, p.describe(description))
		case description != "":
			return tea.Batch(cmd, p.busy(newest))
		}
		return cmd
	}))
}

// follow shows the running hatch's progress beside the spinner in the hub's foot, and clears its own note once the hatch waits for the
// user or ended. A note for other work started in the meantime stays.
func (p *hatchPage) follow() {
	if p.hub == nil {
		return
	}
	it := p.c.hatch.it
	done, total := progressOf(it)
	switch it.GetState() {
	case hatchDrawing:
		p.note = p.hub.Busy(fmt.Sprintf("Drawing the looks: %d of %d", done, total))
	case hatchHatching:
		p.note = p.hub.Busy(fmt.Sprintf("Drawing the moves: %d of %d", done, total))
	default:
		if p.note != 0 {
			p.hub.Over(p.note)
			p.note = 0
		}
	}
}

// busy returns the toast that refuses a new hatch while the hatch runs or waits for the user.
func (p *hatchPage) busy(it *petv1.Hatching) tea.Cmd {
	return p.kit.WM.Toast(it.GetTitle()+" is still hatching. Finish or discard it first.", wm.Warn, wm.DefaultToastTTL)
}

// renew opens the new hatch form when no hatch runs, and otherwise says why it can't.
func (p *hatchPage) renew() tea.Cmd {
	if it := p.c.hatch.it; it != nil && !ended(it) {
		return p.busy(it)
	}
	return p.describe("")
}

// describe reads the hatch's cost and the settings' defaults, then opens the new hatch form with the cost in it. When the profile can't
// hatch, a toast says why instead.
func (p *hatchPage) describe(description string) tea.Cmd {
	c, ctx := p.c, p.kit.Env.Ctx
	p.hub.Busy("Reading the hatch cost...")
	return tui.Call(p.hub, func() (hatchAsk, error) {
		quote, err := c.service.Quote(ctx, &petv1.QuoteRequest{})
		if err != nil {
			return hatchAsk{}, err
		}
		style, _ := app.Used(ctx, c.settings, petconfig.HatchStyle, "")
		looks, _ := app.Used(ctx, c.settings, petconfig.HatchLooks, "")
		looking, err := app.Used(ctx, c.settings, petconfig.HatchLooking, "")
		return hatchAsk{quote: quote, style: text(style), looks: cast.ToInt(held(looks)), looking: err == nil && app.On(looking)}, nil
	}, func(ask hatchAsk) tea.Cmd {
		p.hub.Quiet()
		if problem := ask.quote.GetProblem(); problem != "" {
			return p.hub.Fail(problem)
		}
		return p.hub.Push(p.form(description, ask))
	})
}

// form returns the new hatch form: the pet's description, its title, the style, the first looks with each choice's picture count and the
// looking poses, with a static note on the image service and its price under them. Turning the looking poses on or off updates the
// choices' picture counts in place, so no row moves.
func (p *hatchPage) form(description string, ask hatchAsk) *cards.Form {
	styles := make([]cards.Choice, 0, len(petconfig.Styles))
	for _, option := range petconfig.Styles {
		styles = append(styles, cards.Choice{Value: option.Value, Label: option.Title, Meaning: option.About})
	}
	drawing := cost(ask.quote)
	fields := func(values map[string]string) []cards.Field {
		looking := values["looking"] == "true"
		looks := make([]cards.Choice, 0, petconfig.MostLooks)
		for n := 1; n <= petconfig.MostLooks; n++ {
			least, most := hatch.Pictures(n, looking)
			looks = append(looks, cards.Choice{Value: strconv.Itoa(n), Label: fmt.Sprintf("%s · %d to %d pictures", strs.Count(n, "look"), least, most)})
		}
		return []cards.Field{
			{ID: "concept", Label: "Description", Value: values["concept"], Required: true, Help: "Describe your pet's appearance and mood."},
			{ID: "title", Label: "Title", Value: values["title"], Help: "Leave empty to generate a title from the description."},
			{ID: "style", Label: "Style", Kind: cards.FieldChoice, Value: values["style"], Choices: styles},
			{ID: "looks", Label: "First looks", Kind: cards.FieldChoice, Value: values["looks"], Choices: looks,
				Help: "Generate one image per design, then choose a favorite."},
			{ID: "looking", Label: "Looking poses", Kind: cards.FieldBool, Value: strconv.FormatBool(looking),
				Help: "Generate an extra image so the pet can turn toward the pointer."},
			{ID: "cost", Kind: cards.FieldNote, Label: drawing},
		}
	}
	start := map[string]string{"concept": description, "style": cmp.Or(ask.style, "auto"),
		"looks": strconv.Itoa(max(1, min(petconfig.MostLooks, ask.looks))), "looking": strconv.FormatBool(ask.looking)}
	return cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Hatch a pet",
		Fields: fields(start),
		Submit: "Hatch",
		Changed: func(f *cards.Form, field cards.Field) tea.Cmd {
			if field.ID == "looking" {
				f.SetFields(fields(f.Values()))
			}
			return nil
		},
		Done: func(f *cards.Form, values map[string]string) tea.Cmd { return p.start(f, values) },
	})
}

// cost returns the hatch's cost in words, the same for every choice in the form: the service and model that draw it and the service's
// price for one picture. The first looks' choices give each choice's picture count.
func cost(quote *petv1.QuoteResponse) string {
	drawn := "Drawn by " + quote.GetTitle()
	if model := quote.GetModel(); model != "" {
		drawn += " with " + model
	}
	if listed := quote.GetPrice(); listed != "" {
		return drawn + ", " + listed + " per picture."
	}
	return drawn + ". The service does not list a price."
}

// start starts the hatch that the form describes. Once the service took it, the form closes, a toast says the hatch started and the
// terminal follows it. A refusal leaves the form open with its values and says why in a toast.
func (p *hatchPage) start(f *cards.Form, values map[string]string) tea.Cmd {
	c, ctx := p.c, p.kit.Env.Ctx
	looks, _ := strconv.Atoi(values["looks"])
	request := &petv1.HatchRequest{Concept: strings.TrimSpace(values["concept"]), Style: values["style"], Looks: int32(looks),
		Title: strings.TrimSpace(values["title"]), Looking: proto.Bool(values["looking"] == "true")}
	f.SetBusy(true)
	p.hub.Busy("Starting the hatch...")
	return tui.Async(func() func() tea.Cmd {
		started, err := c.service.Hatch(ctx, request)
		return func() tea.Cmd {
			f.SetBusy(false)
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			p.at = 0
			done := p.hub.Done("Hatching " + started.GetHatch().GetTitle() + ".")
			cmd := c.watch(started.GetHatch())
			p.follow()
			return tea.Batch(p.hub.Close(f), done, cmd)
		}
	})
}

// lines returns the page's lines: the hatch's title, description and how it is drawn, which stay the same for the whole hatch, then one
// statement on its state with the pictures drawn so far, then its looks, the look picked or the hatched pet, a block apart each. Progress
// shows in the hub's foot, so no line above the pictures moves while they are drawn, and the pictures keep fixed blocks of cells. The page
// is blank while the first read's spinner turns in the foot.
func (p *hatchPage) lines(w int) []string {
	t := p.kit.Env.Theme
	it := p.c.hatch.it
	if it == nil {
		if !p.listed {
			return nil
		}
		return []string{render.Dim("No hatches yet.", t)}
	}
	if it.GetId() != p.id {
		p.id, p.at = it.GetId(), 0
	}
	lines := []string{render.Heading(it.GetTitle(), t)}
	if concept := strings.TrimSpace(it.GetConcept()); concept != "" {
		lines = append(lines, render.Dim(concept, t))
	}
	lines = append(lines, render.Dim(madeBy(it), t), "", stateLine(it, t), render.Dim(spent(it), t))
	var shown []string
	switch state := it.GetState(); {
	case state == hatchDrawing, state == hatchPicking:
		shown = p.looks(w, t)
	case state == hatchReady:
		shown = p.ready(w, t)
	case it.GetPicked() >= 0 && !ended(it):
		shown = p.picked(w, t)
	}
	if len(shown) > 0 {
		lines = append(append(lines, ""), shown...)
	}
	if warnings := it.GetWarnings(); it.GetState() == hatchReady && len(warnings) > 0 {
		lines = append(lines, "")
		for _, warning := range warnings {
			lines = append(lines, render.Warm(strs.Full(warning), t))
		}
	}
	return lines
}

// madeBy returns how the hatch draws its pet, which stays the same for the whole hatch: the image service, its model, the style and the
// looking poses.
func madeBy(it *petv1.Hatching) string {
	said := "Drawn by " + it.GetService()
	if model := it.GetModel(); model != "" {
		said += " with " + model
	}
	for _, option := range petconfig.Styles {
		if option.Value == it.GetStyle() {
			said += " in the " + strings.ToLower(option.Title) + " style"
		}
	}
	if it.GetLooking() {
		said += ", with looking poses"
	}
	return said + "."
}

// spent returns the pictures that the hatch drew so far, with the service's price when it lists one.
func spent(it *petv1.Hatching) string {
	said := strs.Count(int(it.GetImages()), "picture") + " drawn."
	if price := it.GetPrice(); price != "" {
		said += " Price: " + strs.Full(price)
	}
	return said
}

// stateLine returns one statement on the hatch's state for the Hatch page: what it does, what it waits for, or how it ended.
func stateLine(it *petv1.Hatching, t theme.Theme) string {
	switch it.GetState() {
	case hatchDrawing:
		return "Drawing the looks."
	case hatchPicking:
		return "Pick the look to hatch."
	case hatchHatching:
		return "Drawing the moves."
	case hatchReady:
		return "Hatched. Keep the pet or discard it."
	case hatchStopped:
		return render.Warm("The hatch stopped because icebath closed. Continue it to finish.", t)
	case hatchFailed:
		return render.Bad(strs.Full(it.GetError()), t)
	case hatchCancelled:
		return render.Dim("Stopped. Its pictures were removed.", t)
	case hatchDiscarded:
		return render.Dim("Discarded. Its pictures were removed.", t)
	case hatchKept:
		return render.Good("Kept. Find it in /pets.", t)
	}
	return ""
}

// lookCols returns one look's columns on the page and whether the looks are drawn: a look takes pageLookCols columns, fewer in a
// narrow page, and shows only its label in a page too narrow for a pageLookLeast column look or when pictures are not drawn.
func (p *hatchPage) lookCols(w int, t theme.Theme) (int, bool) {
	cols := max(min(pageLookCols, w), 1)
	return cols, cols >= pageLookLeast && p.c.pictured(t)
}

// looks returns a slot for every first look asked for, render.ColumnGap columns apart and as many to a line as the width fits: each look
// in a fixed block of cells, blank until it is drawn and read, with its label space.Gap rows under it, the highlighted look's label marked.
// Every slot keeps its size from the first look to the last, so nothing moves as looks arrive. Each line of looks is a block apart from
// the next.
func (p *hatchPage) looks(w int, t theme.Theme) []string {
	it := p.c.hatch.it
	drawn := it.GetDrawn()
	slots := max(int(it.GetLooks()), len(drawn))
	for _, at := range drawn {
		slots = max(slots, int(at)+1)
	}
	highlighted := -1
	if len(drawn) > 0 {
		p.at = max(0, min(p.at, len(drawn)-1))
		highlighted = int(drawn[p.at])
	}
	cols, pictured := p.lookCols(w, t)
	gap := strings.Repeat(" ", render.ColumnGap)
	per := max(1, (w+render.ColumnGap)/(cols+render.ColumnGap))
	var out []string
	for first := 0; first < slots; first += per {
		if first > 0 {
			out = append(out, "")
		}
		last := min(slots, first+per)
		if pictured {
			blocks := make([][]string, 0, last-first)
			for at := first; at < last; at++ {
				blocks = append(blocks, p.c.thumb(at, cols, pageLookRows, t))
			}
			for r := range pageLookRows {
				parts := make([]string, len(blocks))
				for j, block := range blocks {
					parts[j] = block[r]
				}
				out = append(out, strings.Join(parts, gap))
			}
			out = append(out, "")
		}
		labels := make([]string, 0, last-first)
		for at := first; at < last; at++ {
			label := fmt.Sprintf("Look %d", at+1)
			if !slices.Contains(drawn, int32(at)) && it.GetState() == hatchPicking {
				label += " · not drawn"
			}
			labels = append(labels, lookLabel(label, cols, at == highlighted, t))
		}
		out = append(out, strings.Join(labels, gap))
	}
	return out
}

// lookLabel returns a look's label centred in cols columns. The highlighted look's label starts with its mark, and every other label leaves
// that room blank, so the labels line up.
func lookLabel(label string, cols int, highlighted bool, t theme.Theme) string {
	pad := max(cols-ansi.StringWidth(label)-space.Lead, 0)
	if highlighted {
		label = render.Heading("▲"+strings.Repeat(" ", space.Lead-space.Mark)+label, t)
	} else {
		label = render.Dim(strings.Repeat(" ", space.Lead)+label, t)
	}
	return strings.Repeat(" ", pad/2) + label + strings.Repeat(" ", pad-pad/2)
}

// picked returns the picked look, the source of the moves, in its fixed block of cells with its label under it.
func (p *hatchPage) picked(w int, t theme.Theme) []string {
	at := int(p.c.hatch.it.GetPicked())
	cols, pictured := p.lookCols(w, t)
	var out []string
	if pictured {
		out = append(p.c.thumb(at, cols, pageLookRows, t), "")
	}
	return append(out, lookLabel(fmt.Sprintf("Look %d", at+1), cols, false, t))
}

// ready returns the hatched pet's resting moves in the middle of the width, drawn like the pet beside the windows in its look's block
// of cells, narrowed to the width when the page is narrower. It returns nothing while the look is made, when pictures are not drawn,
// and in a page too narrow for a pageLookLeast column picture.
func (p *hatchPage) ready(w int, t theme.Theme) []string {
	if !p.c.pictured(t) || w < pageLookLeast {
		return nil
	}
	l := p.c.idleLook()
	if l.count() == 0 {
		return nil
	}
	cols := min(l.cols, w)
	pad := strings.Repeat(" ", (w-cols)/2)
	block := l.block(cols, l.rows, t.Surface)
	for i, row := range block {
		block[i] = pad + row
	}
	return block
}

// tick is one page clock beat, which moves the hatched pet on one frame once the hatch is ready and its look is made. The page is drawn
// again only when a text-block frame changed its rows, so a kitty or positional look's frame costs only the picture's own bytes.
// A page out of view, or without a pet to move, beats slower and costs nothing. The clock stops once the page closes.
func (p *hatchPage) tick(gen int) tea.Cmd {
	if gen != p.gen {
		return nil
	}
	next := func() tea.Cmd { return p.tick(gen) }
	l := p.c.hatch.idle
	if p.c.hatch.it.GetState() != hatchReady || l.count() < 2 || !p.c.pictured(p.kit.Env.Theme) || !p.inView() {
		return tui.After(p.kit.Env.Ctx, idling, next)
	}
	p.frame = (p.frame + 1) % l.count()
	if !l.show(p.frame) {
		return tui.After(p.kit.Env.Ctx, pet.Frame, next)
	}
	cards.Stir()
	return tea.Batch(p.kit.WM.Touch(p.hub), tui.After(p.kit.Env.Ctx, pet.Frame, next))
}

// inView reports whether the page's hub is on the screen: on the active workspace and neither behind a zoomed window nor a hidden tab, or
// shown as an overlay.
func (p *hatchPage) inView() bool {
	m := p.kit.WM
	if m.ShowsOverlay(p.hub) {
		return true
	}
	return m.WorkspaceOf(p.hub) == m.Active() && !m.Covered(p.hub)
}

// hints returns the buttons for the hatch's state.
func (p *hatchPage) hints() []wm.Hint {
	switch it := p.c.hatch.it; it.GetState() {
	case hatchPicking:
		return []wm.Hint{{Action: "hatch.use", Label: "hatch"}, {Action: "hatch.another"}, {Action: "hatch.discard"}}
	case hatchReady:
		return []wm.Hint{{Action: "hatch.use", Label: "keep"}, {Action: "hatch.preview"}, {Action: "hatch.discard"}}
	case hatchStopped:
		return []wm.Hint{{Action: "hatch.resume"}, {Action: "hatch.discard"}}
	case hatchFailed:
		return []wm.Hint{{Action: "hatch.resume"}, {Action: "hatch.discard"}, {Action: "hatch.new"}}
	case hatchDrawing, hatchHatching:
		return []wm.Hint{{Action: "hatch.discard", Label: "stop"}}
	}
	return []wm.Hint{{Action: "hatch.new", Label: "hatch"}}
}

// move moves the highlight among the looks drawn, around from the last to the first.
func (p *hatchPage) move(by int) tea.Cmd {
	if n := len(p.c.hatch.it.GetDrawn()); n > 0 {
		p.at = ((p.at+by)%n + n) % n
	}
	return nil
}

// use hatches the highlighted look while the hatch waits for a pick, and keeps the pet once it hatched.
func (p *hatchPage) use() tea.Cmd {
	switch p.c.hatch.it.GetState() {
	case hatchPicking:
		return p.pick()
	case hatchReady:
		return p.keep()
	}
	return nil
}

// call runs a hatch change on the service off the UI loop with its work in the hub's foot, then reports the outcome in a toast and
// follows the changed hatch. A refusal is reported in a toast.
func (p *hatchPage) call(busy, done string, change func(ctx context.Context, id string) (*petv1.HatchResponse, error)) tea.Cmd {
	id, ctx := p.c.hatch.id, p.kit.Env.Ctx
	p.hub.Busy(busy)
	return tui.Call(p.hub, func() (*petv1.HatchResponse, error) { return change(ctx, id) }, func(changed *petv1.HatchResponse) tea.Cmd {
		said := p.hub.Done(done)
		cmd := p.c.watch(changed.GetHatch())
		p.follow()
		return tea.Batch(said, cmd)
	})
}

// pick draws the highlighted look's moves.
func (p *hatchPage) pick() tea.Cmd {
	drawn := p.c.hatch.it.GetDrawn()
	if len(drawn) == 0 {
		return nil
	}
	look := drawn[max(0, min(p.at, len(drawn)-1))]
	return p.call("Starting the moves...", fmt.Sprintf("Hatching look %d.", look+1),
		func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
			return p.c.service.Pick(ctx, &petv1.PickRequest{Id: id, Look: look})
		})
}

// another draws one more look to choose from.
func (p *hatchPage) another() tea.Cmd {
	if p.c.hatch.it.GetState() != hatchPicking {
		return nil
	}
	return p.call("Asking for another look...", "Drawing another look.", func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
		return p.c.service.Another(ctx, &petv1.HatchIdRequest{Id: id})
	})
}

// resume continues a hatch that stopped or failed from the pictures it saved.
func (p *hatchPage) resume() tea.Cmd {
	if state := p.c.hatch.it.GetState(); state != hatchStopped && state != hatchFailed {
		return nil
	}
	return p.call("Continuing the hatch...", "Continuing "+p.c.hatch.it.GetTitle()+".",
		func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
			return p.c.service.Resume(ctx, &petv1.HatchIdRequest{Id: id})
		})
}

// discard stops the hatch being drawn, or discards a waiting or failed hatch or the pet it made, after the user confirms.
func (p *hatchPage) discard() tea.Cmd {
	it := p.c.hatch.it
	if it == nil || ended(it) && it.GetState() != hatchFailed {
		return nil
	}
	question := cards.Question{Text: "Discard " + it.GetTitle() + " and delete its images?", Verb: "Discard", Deletes: true}
	done := "Discarded " + it.GetTitle() + "."
	if state := it.GetState(); state == hatchDrawing || state == hatchHatching {
		question = cards.Question{Text: "Stop hatching " + it.GetTitle() + "? This deletes the images generated so far.", Verb: "Stop", Deletes: true}
		done = "Stopped hatching " + it.GetTitle() + "."
	}
	p.page.Confirm(question, func() tea.Cmd {
		return p.call("Discarding...", done, func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
			return p.c.service.Discard(ctx, &petv1.HatchIdRequest{Id: id})
		})
	})
	return nil
}

// keep keeps the hatched pet among the user's own pets under the title they give, and shows it beside the windows in every terminal on
// the profile.
func (p *hatchPage) keep() tea.Cmd {
	it := p.c.hatch.it
	return p.kit.Ask(p.hub, "Keep "+it.GetTitle(), cards.Field{ID: "title", Label: "Title", Value: it.GetTitle(), Select: true}, "Keep",
		func(title string) tea.Cmd {
			p.hub.Busy("Keeping...")
			return tui.Call(p.hub, func() (*petv1.KeepResponse, error) {
				return p.c.service.Keep(p.kit.Env.Ctx, &petv1.KeepRequest{Id: it.GetId(), Title: title, Choose: true})
			}, func(kept *petv1.KeepResponse) tea.Cmd {
				said := p.hub.Done("Kept " + kept.GetPet().GetTitle() + " and showed it beside the windows.")
				cmd := p.c.watch(kept.GetHatch())
				p.follow()
				return tea.Batch(p.hub.PopTo(p.page), said, cmd, p.c.chose(p.kit, kept.GetPet().GetName()))
			})
		})
}

// preview opens the stage on the hatched pet before it is kept.
func (p *hatchPage) preview() tea.Cmd {
	it := p.c.hatch.it
	if it.GetState() != hatchReady {
		return nil
	}
	c, id, title := p.c, it.GetId(), it.GetTitle()
	return p.kit.WM.OpenHere(&stage{c: c, kit: p.kit, name: "hatch-" + id, read: func(ctx context.Context) (string, []byte, string, error) {
		response, err := c.service.Look(ctx, &petv1.LookRequest{Id: id, Sheet: true})
		return title, response.GetData(), "hatch-" + id, err
	}})
}
