package app

import (
	"cmp"
	"context"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// hatchContext is the keymap context for the Hatch page.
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

// Hatch state constants matching the RPC API.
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
	// hatchBoxCols is the hatch box width inside its border; hatchBoxLook and hatchBoxLookRows size the look block, and hatchBoxSay
	// reserves text lines.
	hatchBoxCols     = 26
	hatchBoxLook     = 12
	hatchBoxLookRows = hatchBoxLook / 2
	hatchBoxSay      = 2
	// pageLookCols and pageLookRows size a look preview on the Hatch page; pageLookLeast is the minimum drawable width.
	pageLookCols  = 20
	pageLookRows  = pageLookCols / 2
	pageLookLeast = 10
	// refollow is the delay before reconnecting to a broken hatch stream.
	refollow = 2 * time.Second
)

// ended reports whether the hatch has reached a terminal state.
func ended(it *petv1.Hatching) bool {
	switch it.GetState() {
	case hatchFailed, hatchCancelled, hatchKept, hatchDiscarded:
		return true
	}
	return false
}

// newestOf returns the newest active hatch from hatches (ordered newest first), or the newest overall if all have ended.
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

// watching tracks the active hatch subscription, fetched preview images, and decoded sprite sheet for the terminal.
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

// release frees terminal image resources associated with the watched hatch.
func (w *watching) release() {
	for _, picture := range w.pictures {
		picture.Close()
	}
	w.idle.close()
}

// hatchScreen returns the /hatch screen definition.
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

// hatchOpen handles /hatch subcommands (cancel, status) or opens the Hatch page.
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

// hatches fetches the profile's hatches and attaches to the newest one.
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

// watch updates the active hatch subscription and opens an event stream while the hatch is running.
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

// stream listens for hatch progress updates and reconnects after a delay if interrupted.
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

// hatched applies a hatch update, fetches missing look previews or sheets, and shows milestone toasts.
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
	// Ended hatches have their preview images removed, so only fetch looks for active hatches.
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

// reached shows a toast when a hatch transitions to a user-actionable or failed state.
func (c *companion) reached(before, it *petv1.Hatching) tea.Cmd {
	if before == nil || before.GetState() == it.GetState() {
		return nil
	}
	title := it.GetTitle()
	switch it.GetState() {
	case hatchPicking:
		return c.kit.WM.Toast("Looks for "+title+" are ready. Select a look in /hatch.", wm.Info, wm.DefaultToastTTL)
	case hatchReady:
		return c.kit.WM.Toast(title+" hatched. Keep or discard it in /hatch.", wm.Success, wm.DefaultToastTTL)
	case hatchFailed:
		return c.kit.WM.Toast("Hatching "+title+" failed: "+strs.Full(it.GetError()), wm.Error, wm.DefaultToastTTL)
	}
	return nil
}

// readLook fetches and crops a hatch preview image off the UI loop; transient failures are retried on the next update.
func (c *companion) readLook(id string, at int) tea.Cmd {
	c.hatch.asked[at] = true
	ctx := c.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.Look(ctx, &petv1.LookRequest{Id: id, Look: int32(at)})
		var pixels []byte
		var w, h int
		if err == nil {
			w, h, pixels = looked(response.GetData())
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

// looked decodes a hatch look image through the guarded pictures reader, which refuses one past pet.MaxPixels from its header before
// decoding it, and crops it to its opaque part. It returns the size and pixels, or no pixels when the image cannot be read.
func looked(data []byte) (int, int, []byte) {
	decoded, _, err := pictures.Read(data, pet.MaxPixels)
	if err != nil {
		return 0, 0, nil
	}
	img := pet.NRGBA(decoded)
	if shown := pet.Opaque(img); !shown.Empty() {
		img = pet.NRGBA(img.SubImage(shown))
	}
	return img.Rect.Dx(), img.Rect.Dy(), pixelsOf(img)
}

// readSheet fetches and decodes the hatched pet's sprite sheet off the UI loop.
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

// pixelsOf extracts tightly packed RGBA pixel bytes from img.
func pixelsOf(img *image.NRGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	out := make([]byte, w*h*4)
	for y := range h {
		at := img.PixOffset(img.Rect.Min.X, img.Rect.Min.Y+y)
		copy(out[y*w*4:(y+1)*w*4], img.Pix[at:at+w*4])
	}
	return out
}

// pageMode returns the rendering mode for hatch previews, falling back to the app mode when the pet is hidden.
func (c *companion) pageMode() string {
	if c.set.way == pictures.Off {
		return c.kit.Env.Graphics.Mode()
	}
	return c.set.way
}

// pictured reports whether images can be rendered in the current theme and mode.
func (c *companion) pictured(t theme.Theme) bool {
	return !t.Plain && !c.kit.Env.Graphics.Pick(c.pageMode()).Off
}

// pageKey returns the lookKey for state using pageMode.
func (c *companion) pageKey(revision string, state pet.State) lookKey {
	key := lookKey{revision: revision, state: state, proto: c.kit.Env.Graphics.Pick(c.pageMode()).Protocol, scale: c.set.scale,
		width: c.set.cols}
	key.cw, key.ch = c.kit.Env.Graphics.Cell()
	return key
}

// thumb renders a cropped hatch preview centered inside a fixed cols-by-rows cell grid.
func (c *companion) thumb(at, cols, rows int, t theme.Theme) []string {
	picture := c.hatch.pictures[at]
	if picture != nil {
		picture.Draw(c.pageMode())
	}
	return (&look{picture: picture, cols: cols, rows: rows}).at(t.Surface)
}

// idleLook builds and caches the resting preview look for a ready hatch off the UI loop.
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

// boxWords maps active hatch states to short status strings fitting within hatchBoxSay rows, built on first use.
var boxWords = sync.OnceValue(func() map[string]string {
	return map[string]string{
		hatchDrawing:  "Drawing looks.",
		hatchPicking:  "Pick a look in /hatch.",
		hatchHatching: "Drawing moves.",
		hatchReady:    "Keep or discard in /hatch.",
		hatchStopped:  "Stopped. Continue in /hatch.",
	}
})

// progressOf returns completed and total counts for the current hatching phase.
func progressOf(it *petv1.Hatching) (done, total int) {
	if it.GetPicked() < 0 {
		return len(it.GetDrawn()), max(int(it.GetLooks()), len(it.GetDrawn()))
	}
	return int(it.GetDone()), int(it.GetTotal())
}

// hatchBox renders the fixed-size status box displayed above the pet widget during a hatch.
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
	said := strings.Split(render.Wrap(boxWords()[it.GetState()], room), "\n")
	for len(said) < hatchBoxSay {
		said = append(said, "")
	}
	done, total := progressOf(it)
	blocks = append(blocks, said, []string{bar(done, total, room, t)})
	rows := framed(edgeTitle(edgeRoom(hatchBoxCols), "Hatching ", it.GetTitle(), ""), render.Blocks(blocks...), hatchBoxCols, t)
	c.hatchBoxed.ok, c.hatchBoxed.version, c.hatchBoxed.style, c.hatchBoxed.rows = true, c.Version(), t.ID(), rows
	return rows
}

// barLeast is the minimum bar width shown alongside the numeric progress count.
const barLeast = 4

// bar renders a progress bar of width columns with an optional numeric count.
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

// statusOf formats a summary sentence for a hatch toast.
func statusOf(it *petv1.Hatching) string {
	title := it.GetTitle()
	done, total := progressOf(it)
	var said string
	switch it.GetState() {
	case hatchDrawing:
		said = fmt.Sprintf("Drawing looks for %s: %d of %d.", title, done, total)
	case hatchPicking:
		said = "Looks for " + title + " are ready. Select a look in /hatch."
	case hatchHatching:
		said = fmt.Sprintf("Drawing moves for %s: %d of %d.", title, done, total)
	case hatchReady:
		said = title + " hatched. Keep or discard it in /hatch."
	case hatchStopped:
		said = "Hatching " + title + " stopped when icebath closed. Continue it in /hatch."
	case hatchFailed:
		said = "Hatching " + title + " failed: " + strs.Full(it.GetError())
	}
	return said + " " + strs.Count(int(it.GetImages()), "picture") + " drawn."
}

// hatchStatus displays a toast with the latest hatch status.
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

// stopHatch cancels the active hatch or discards a finished or failed hatch.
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

// hatchPage manages the /hatch page state, preview navigation, and new-hatch form.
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

// hatchAsk stores initial form defaults and the cost quote for a new hatch.
type hatchAsk struct {
	quote   *petv1.QuoteResponse
	style   string
	looks   int
	looking bool
}

// open opens the Hatch page, loads hatches, and opens the new-hatch form if no hatch is active.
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

// follow updates the hub footer spinner with active hatch progress and clears its note on completion.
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

// busy shows a toast refusing a new hatch while another hatch is active.
func (p *hatchPage) busy(it *petv1.Hatching) tea.Cmd {
	return p.kit.WM.Toast(it.GetTitle()+" is still hatching. Finish or discard it first.", wm.Warn, wm.DefaultToastTTL)
}

// renew opens the new-hatch form if no hatch is currently active.
func (p *hatchPage) renew() tea.Cmd {
	if it := p.c.hatch.it; it != nil && !ended(it) {
		return p.busy(it)
	}
	return p.describe("")
}

// describe fetches the cost quote and defaults, then opens the new-hatch form.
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

// form constructs the new-hatch form and updates picture counts dynamically when Looking poses changes.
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

// cost formats the image service, model, and per-picture price note for the form.
func cost(quote *petv1.QuoteResponse) string {
	drawn := "Drawn by " + quote.GetTitle()
	if model := quote.GetModel(); model != "" {
		drawn += " with " + model
	}
	if listed := quote.GetPrice(); listed != "" {
		return drawn + ", " + listed + " per picture."
	}
	return drawn + ". No price listed."
}

// start submits the hatch form to start a new hatch in the background.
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

// lines builds the Hatch page content with fixed-size preview grids and progress footer.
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

// madeBy formats the image service, model, style, and looking-poses summary.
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

// spent formats the generated image count and price summary.
func spent(it *petv1.Hatching) string {
	said := strs.Count(int(it.GetImages()), "picture") + " drawn."
	if price := it.GetPrice(); price != "" {
		said += " Price: " + strs.Full(price)
	}
	return said
}

// stateLine formats the single-line status message for the Hatch page.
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
		return render.Warm("Hatching stopped when icebath closed. Continue to finish.", t)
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

// lookCols returns the column width per preview slot and whether preview images should be drawn.
func (p *hatchPage) lookCols(w int, t theme.Theme) (int, bool) {
	cols := max(min(pageLookCols, w), 1)
	return cols, cols >= pageLookLeast && p.c.pictured(t)
}

// looks renders the fixed-size grid of candidate look slots and their labels.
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

// lookLabel centers label within cols, reserving leading space for the selection marker.
func lookLabel(label string, cols int, highlighted bool, t theme.Theme) string {
	pad := max(cols-ansi.StringWidth(label)-space.Lead, 0)
	if highlighted {
		label = render.Heading("▲"+strings.Repeat(" ", space.Lead-space.Mark)+label, t)
	} else {
		label = render.Dim(strings.Repeat(" ", space.Lead)+label, t)
	}
	return strings.Repeat(" ", pad/2) + label + strings.Repeat(" ", pad-pad/2)
}

// picked renders the selected look preview and its label.
func (p *hatchPage) picked(w int, t theme.Theme) []string {
	at := int(p.c.hatch.it.GetPicked())
	cols, pictured := p.lookCols(w, t)
	var out []string
	if pictured {
		out = append(p.c.thumb(at, cols, pageLookRows, t), "")
	}
	return append(out, lookLabel(fmt.Sprintf("Look %d", at+1), cols, false, t))
}

// ready renders the animated idle preview centered within the page width.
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

// tick advances the ready-hatched pet animation frame when visible, redrawing only when text-block rows changed.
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

// inView reports whether the Hatch page is visible on the active workspace or as an overlay.
func (p *hatchPage) inView() bool {
	m := p.kit.WM
	if m.ShowsOverlay(p.hub) {
		return true
	}
	return m.WorkspaceOf(p.hub) == m.Active() && !m.Covered(p.hub)
}

// hints returns context-sensitive key hints for the current hatch state.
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

// move shifts the look selection index cyclically.
func (p *hatchPage) move(by int) tea.Cmd {
	if n := len(p.c.hatch.it.GetDrawn()); n > 0 {
		p.at = ((p.at+by)%n + n) % n
	}
	return nil
}

// use triggers the primary action for the current hatch state (pick or keep).
func (p *hatchPage) use() tea.Cmd {
	switch p.c.hatch.it.GetState() {
	case hatchPicking:
		return p.pick()
	case hatchReady:
		return p.keep()
	}
	return nil
}

// call executes a hatch RPC off the UI loop and updates the watched hatch state.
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

// pick starts generating movement rows for the highlighted look.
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

// another requests one additional candidate look.
func (p *hatchPage) another() tea.Cmd {
	if p.c.hatch.it.GetState() != hatchPicking {
		return nil
	}
	return p.call("Asking for another look...", "Drawing another look.", func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
		return p.c.service.Another(ctx, &petv1.HatchIdRequest{Id: id})
	})
}

// resume resumes a stopped or failed hatch from saved intermediate images.
func (p *hatchPage) resume() tea.Cmd {
	if state := p.c.hatch.it.GetState(); state != hatchStopped && state != hatchFailed {
		return nil
	}
	return p.call("Continuing the hatch...", "Continuing "+p.c.hatch.it.GetTitle()+".",
		func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
			return p.c.service.Resume(ctx, &petv1.HatchIdRequest{Id: id})
		})
}

// discard cancels an active hatch or discards a waiting or failed hatch after confirmation.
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

// keep saves the hatched pet to the user's library and activates it across terminals.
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

// preview opens the animation stage for a ready hatch before saving.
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
