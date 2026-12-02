package app

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"image"
	"image/png"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pet/hatch"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context of the Hatch page
const hatchContext = "hatch"

var hatchKeys = []keys.Action{
	{ID: "hatch.use", Context: hatchContext, Label: "pick", Doc: "Hatch the highlighted look, or keep the pet that hatched", Default: []string{"enter"}},
	{ID: "hatch.prev", Context: hatchContext, Label: "previous look", Doc: "Highlight the look before", Default: []string{"left"}, Quiet: true},
	{ID: "hatch.next", Context: hatchContext, Label: "next look", Doc: "Highlight the look after", Default: []string{"right"}, Quiet: true},
	{ID: "hatch.another", Context: hatchContext, Label: "another look", Doc: "Draw one more look to pick from", Default: []string{"a"}},
	{ID: "hatch.preview", Context: hatchContext, Label: "preview", Doc: "Watch the pet that hatched go through its moves", Default: []string{"p"}},
	{ID: "hatch.resume", Context: hatchContext, Label: "go on", Doc: "Go on with a hatch that stopped or failed", Default: []string{"r"}},
	{ID: "hatch.discard", Context: hatchContext, Label: "let go", Doc: "Stop the hatch, or let go of the pet it made", Default: []string{"d"}},
	{ID: "hatch.new", Context: hatchContext, Label: "new", Doc: "Describe another pet to hatch", Default: []string{"n"}},
}

// How a hatch stands, as the service names it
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

// How a hatch stands, in words
var hatchWords = map[string]string{hatchDrawing: "drawing the first looks", hatchPicking: "waiting for you to pick a look",
	hatchHatching: "drawing the moves", hatchReady: "hatched", hatchStopped: "stopped", hatchFailed: "failed", hatchCancelled: "stopped by you",
	hatchKept: "kept", hatchDiscarded: "let go"}

const (
	// Columns of the box of a hatch beside the chat inside its frame, and of the look it shows there
	hatchBoxCols = 26
	hatchBoxLook = 12
	// Columns of a look on the Hatch page, and the pause before the window follows a hatch again once its stream broke
	pageLookCols = 20
	refollow     = 2 * time.Second
)

// Whether the hatch ended for good: it failed, was stopped by the person, kept or let go
func ended(it *petv1.Hatching) bool {
	switch it.GetState() {
	case hatchFailed, hatchCancelled, hatchKept, hatchDiscarded:
		return true
	}
	return false
}

// The hatch of a list, newest first, a window follows: the newest one under way, else the newest of all; nil for none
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

// The hatch a window follows: the newest of the profile as the service told it last, the stream that follows it while one does, its first
// looks read so far by their place with their pictures, and the sheet of the pet it made with the pet at rest drawn from it
type watching struct {
	id   string
	it   *petv1.Hatching
	live bool
	stop context.CancelFunc
	// First looks read, cut to what they show, those asked for, and the picture of each, drawn as the pet is drawn
	looks    map[int]*image.NRGBA
	asked    map[int]bool
	pictures map[int]*gfx.Picture
	// Sheet of the pet made, whether it is being read, and the pet at rest drawn from it with what it was made for
	sheet   *pet.Sheet
	reading bool
	idle    *look
	idleKey lookKey
}

// Lets go of the pictures of the hatch, the terminal letting go of their images
func (w *watching) release() {
	for _, picture := range w.pictures {
		picture.Close()
	}
	if w.idle != nil {
		w.idle.close()
	}
}

// The Hatch screen: /hatch with what to hatch, cancel or status
func (c *companion) hatchScreen() tui.Screen {
	return tui.Screen{
		ID:      hatchScreen,
		Group:   tui.GroupApp,
		Order:   31,
		Title:   "Hatch",
		Short:   "Make a pet of your own from what you describe, drawn by your image service",
		Slash:   []string{"hatch"},
		Usage:   "[description|cancel|status]",
		Actions: hatchKeys,
		Where:   map[string]string{hatchContext: "Hatch"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return c.hatchOpen(kit, strings.TrimSpace(argument))
		},
	}
}

// Runs /hatch with the words after it: cancel stops the hatch under way or lets go of what it made, status says how it stands, anything
// else opens the Hatch page, with the form that describes a new pet when the words describe one or no hatch is under way
func (c *companion) hatchOpen(kit *tui.Kit, argument string) tea.Cmd {
	switch strings.ToLower(argument) {
	case "cancel", "stop":
		return c.stopHatch(kit)
	case "status":
		return c.hatchStatus(kit)
	}
	p := &hatchPage{c: c, kit: kit, since: time.Now()}
	return p.open(argument)
}

// Reads the hatches of the profile and follows the newest, so a hatch started in another window, or before the app started, shows here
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

// Follows the hatch as it stands: the box above the pet and the Hatch page show it, and a stream tells every change of it until it ended.
// Nil lets go of the hatch followed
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
		return c.touch()
	}
	if it.GetId() != w.id {
		if w.stop != nil {
			w.stop()
		}
		w.release()
		c.hatch = watching{id: it.GetId(), looks: map[int]*image.NRGBA{}, asked: map[int]bool{}, pictures: map[int]*gfx.Picture{}}
	}
	cmd := c.hatched(it)
	if !c.hatch.live && !ended(it) {
		c.stream(it.GetId())
	}
	return cmd
}

// Opens the stream that tells every change of the hatch, each handed to the UI loop when it differs from the one before; once the stream
// breaks while the hatch goes on, as when the server restarts, it is opened again after a pause
func (c *companion) stream(id string) {
	kit := c.kit
	ctx, stop := context.WithCancel(kit.Env.Ctx)
	c.hatch.stop, c.hatch.live = stop, true
	go func() {
		stream, err := c.service.Follow(ctx, &petv1.HatchIdRequest{Id: id})
		if err == nil {
			var last *petv1.Hatching
			for {
				response, err := stream.Receive()
				if err != nil {
					break
				}
				if it := response.GetHatch(); !proto.Equal(it, last) {
					last = it
					kit.Apply(func() tea.Cmd { return c.hatched(it) })
				}
			}
			stream.Close()
		}
		kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil || c.hatch.id != id {
				return nil
			}
			c.hatch.live = false
			if ended(c.hatch.it) {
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

// Takes in the hatch as the service told it: its looks not read yet asked for, its sheet once it hatched, and the chat drawn again
func (c *companion) hatched(it *petv1.Hatching) tea.Cmd {
	w := &c.hatch
	if it.GetId() != w.id {
		return nil
	}
	var cmds []tea.Cmd
	if !proto.Equal(it, w.it) {
		w.it = it
		c.version++
		cmds = append(cmds, c.touch())
	}
	for _, i := range it.GetDrawn() {
		if at := int(i); w.looks[at] == nil && !w.asked[at] {
			cmds = append(cmds, c.readLook(it.GetId(), at))
		}
	}
	if it.GetState() == hatchReady && w.sheet == nil && !w.reading {
		cmds = append(cmds, c.readSheet(it.GetId()))
	}
	return tea.Batch(cmds...)
}

// Reads a first look of the hatch off the UI loop, cut to what it shows; one that does not read is asked for again at the next change
func (c *companion) readLook(id string, at int) tea.Cmd {
	c.hatch.asked[at] = true
	ctx := c.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.Look(ctx, &petv1.LookRequest{Id: id, Look: int32(at)})
		var img *image.NRGBA
		if err == nil {
			if decoded, err := png.Decode(bytes.NewReader(response.GetData())); err == nil {
				img = pet.NRGBA(decoded)
				if shown := pet.Opaque(img); !shown.Empty() {
					img = pet.NRGBA(img.SubImage(shown))
				}
			}
		}
		return func() tea.Cmd {
			if c.hatch.id != id {
				return nil
			}
			delete(c.hatch.asked, at)
			if img == nil {
				return nil
			}
			c.hatch.looks[at] = img
			c.version++
			return c.touch()
		}
	})
}

// Reads the sheet of the pet the hatch made off the UI loop; one that does not read is asked for again at the next change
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
			if c.hatch.idle != nil {
				c.hatch.idle.close()
			}
			c.hatch.reading, c.hatch.sheet, c.hatch.idle = false, sheet, nil
			return nil
		}
	})
}

// Rows of a first look of the hatch at most cols wide over the surface, drawn as the pet is drawn, its picture made once; none before it is
// read
func (c *companion) thumb(at, cols int, t theme.Theme) []string {
	img := c.hatch.looks[at]
	if img == nil {
		return nil
	}
	picture := c.hatch.pictures[at]
	if picture == nil {
		w, h := img.Rect.Dx(), img.Rect.Dy()
		picture = c.kit.Env.Graphics.Frames([][]byte{pixelsOf(img)}, w, h)
		c.hatch.pictures[at] = picture
	}
	picture.Draw(c.set.way)
	rows, _ := picture.Rows(cols, cols, t.Surface)
	return rows
}

// Four bytes a pixel of a picture, row after row from its top left, whatever part of a larger one it is
func pixelsOf(img *image.NRGBA) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	out := make([]byte, w*h*4)
	for y := range h {
		at := img.PixOffset(img.Rect.Min.X, img.Rect.Min.Y+y)
		copy(out[y*w*4:(y+1)*w*4], img.Pix[at:at+w*4])
	}
	return out
}

// The pet the hatch made at rest, drawn as the pet beside the chats is at its size, made again once that changed; nil before its sheet
// is read
func (c *companion) idleLook() *look {
	w := &c.hatch
	if w.sheet == nil {
		return nil
	}
	key := lookKey{revision: w.id, state: pet.Idle, proto: c.proto, scale: c.set.scale, width: c.set.cols}
	key.cw, key.ch = c.kit.Env.Graphics.Cell()
	if w.idle != nil && w.idleKey == key {
		return w.idle
	}
	if w.idle != nil {
		w.idle.close()
	}
	w.idle, w.idleKey = makeLook(c.kit.Env.Graphics, w.sheet, w.sheet.Bounds(), key, c.set.way), key
	return w.idle
}

// Box of the hatch under way above the pet beside the chat: its title, what it does now, how far its moves went and the look it hatches
// from, with how to see it; none while no hatch is under way
func (c *companion) hatchBox(t theme.Theme) []string {
	it := c.hatch.it
	if it == nil || ended(it) {
		return nil
	}
	inner := hatchBoxCols - 2
	var body []string
	shown := int(it.GetPicked())
	if drawn := it.GetDrawn(); shown < 0 && len(drawn) > 0 {
		shown = int(drawn[len(drawn)-1])
	}
	if rows := c.thumb(shown, hatchBoxLook, t); len(rows) > 0 {
		pad := strings.Repeat(" ", max((inner-hatchBoxLook)/2, 0))
		for _, row := range rows {
			body = append(body, pad+row)
		}
	}
	step := strings.Split(render.Wrap(cmp.Or(it.GetStep(), strs.Full(capital(hatchWords[it.GetState()]))), inner), "\n")
	body = append(body, step[:min(len(step), 2)]...)
	if it.GetState() == hatchHatching && it.GetTotal() > 0 {
		body = append(body, bar(int(it.GetDone()), int(it.GetTotal()), inner, t))
	}
	body = append(body, render.Dim("/hatch to see it", t))
	return framed("Hatching "+it.GetTitle(), body, hatchBoxCols, t)
}

// Rows of a frame around the lines, titled, inner columns wide inside it with a blank column at each side of the lines
func framed(title string, lines []string, inner int, t theme.Theme) []string {
	edge := lipgloss.NewStyle().Foreground(t.Steel)
	border := t.Border
	head := ansi.Truncate(" "+title+" ", max(inner-2, 0), "…")
	rows := []string{edge.Render(border.TopLeft+border.Top) + head + edge.Render(strings.Repeat(border.Top, max(inner-1-ansi.StringWidth(head), 0))+
		border.TopRight)}
	for _, line := range lines {
		line = ansi.Truncate(line, max(inner-2, 0), "…")
		rows = append(rows, edge.Render(border.Left)+" "+line+strings.Repeat(" ", max(inner-2-ansi.StringWidth(line), 0))+" "+edge.Render(border.Right))
	}
	return append(rows, edge.Render(border.BottomLeft+strings.Repeat(border.Bottom, inner)+border.BottomRight))
}

// Bar of how far the rows went, width columns with its count
func bar(done, total, width int, t theme.Theme) string {
	label := fmt.Sprintf(" %d of %d", done, total)
	cells := max(width-len(label), 4)
	filled := cells * min(max(done, 0), total) / max(total, 1)
	return render.Good(strings.Repeat("█", filled), t) + render.Dim(strings.Repeat("░", cells-filled)+label, t)
}

// The words with their first letter a capital
func capital(words string) string {
	if words == "" {
		return ""
	}
	return strings.ToUpper(words[:1]) + words[1:]
}

// Says in a toast how the hatch under way stands, or that none is
func (c *companion) hatchStatus(kit *tui.Kit) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		listed, err := c.service.Hatches(kit.Env.Ctx, &petv1.HatchesRequest{})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(tui.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			it := newestOf(listed.GetHatches())
			if it == nil || ended(it) && it.GetState() != hatchFailed {
				return tea.Batch(c.watch(it), kit.WM.Toast("No pet is being hatched. /hatch with what the pet is starts one.", wm.Info,
					wm.DefaultToastTTL))
			}
			said := it.GetTitle() + ": " + hatchWords[it.GetState()] + "."
			switch {
			case it.GetState() == hatchFailed:
				said += " " + strs.Full(it.GetError()) + " /hatch goes on with it."
			case it.GetStep() != "":
				said += " " + it.GetStep()
			}
			said += " " + strs.Full(strs.Count(int(it.GetImages()), "picture")+" drawn so far")
			return tea.Batch(c.watch(it), kit.WM.Toast(said, wm.Info, wm.DefaultToastTTL))
		}
	})
}

// Stops the hatch under way, or lets go of the pet it made or of one that failed, saying so in a toast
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
				return kit.WM.Toast(tui.Reason(err), wm.Warn, wm.DefaultToastTTL)
			case !stopped:
				return kit.WM.Toast("No pet is being hatched.", wm.Info, wm.DefaultToastTTL)
			case it.GetState() == hatchCancelled:
				return tea.Batch(c.watch(it), kit.WM.Toast("Stopped hatching "+it.GetTitle()+".", wm.Info, wm.DefaultToastTTL))
			}
			return tea.Batch(c.watch(it), kit.WM.Toast("Let go of "+it.GetTitle()+".", wm.Info, wm.DefaultToastTTL))
		}
	})
}

// The Hatch page of one window: the hatch the window follows as it stands, its first looks to pick from, the pet it made, and the form
// that describes a new one
type hatchPage struct {
	c    *companion
	kit  *tui.Kit
	hub  *cards.Hub
	page *cards.Page
	// The hatches were read, the hatch the page showed last and the look highlighted among those it drew
	listed bool
	id     string
	at     int
	// When the page opened, the clock the pet that hatched moves by
	since time.Time
}

// What the form of a new hatch starts from: what a hatch costs, and the style, first looks and looking around the settings ask for
type hatchAsk struct {
	quote   *petv1.QuoteResponse
	style   string
	looks   int
	looking bool
}

// Opens the page, reads the hatches and follows the newest, then opens the form of a new hatch when the words describe a pet or no hatch is
// under way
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
			"hatch.new":     func(*cards.Page) tea.Cmd { return p.describe("") },
		},
		Hints: func(*cards.Page) []wm.Hint { return p.hints() },
		Frame: p.frame,
	})
	hub, cmd := p.kit.Show(hatchScreen, p.page)
	p.hub = hub
	p.hub.Busy("Reading the hatches…")
	return tea.Batch(cmd, tui.Call(p.hub, func() (*petv1.HatchesResponse, error) {
		return c.service.Hatches(p.kit.Env.Ctx, &petv1.HatchesRequest{})
	}, func(listed *petv1.HatchesResponse) tea.Cmd {
		p.hub.Quiet()
		p.listed = true
		newest := newestOf(listed.GetHatches())
		cmd := c.watch(newest)
		if description != "" || newest == nil || ended(newest) {
			return tea.Batch(cmd, p.describe(description))
		}
		return cmd
	}))
}

// Reads what a hatch costs and what the settings ask for, then opens the form of a new hatch with the cost said in it; a hatch that can't
// draw says why instead
func (p *hatchPage) describe(description string) tea.Cmd {
	c, ctx := p.c, p.kit.Env.Ctx
	p.hub.Busy("Reading what a hatch costs…")
	return tui.Call(p.hub, func() (hatchAsk, error) {
		quote, err := c.service.Quote(ctx, &petv1.QuoteRequest{})
		if err != nil {
			return hatchAsk{}, err
		}
		style, _ := app.Used(ctx, c.settings, petconfig.HatchStyle, "")
		looks, _ := app.Used(ctx, c.settings, petconfig.HatchLooks, "")
		looking, err := app.Used(ctx, c.settings, petconfig.HatchLooking, "")
		return hatchAsk{quote: quote, style: text(style), looks: cast.ToInt(held(looks)), looking: err != nil || app.On(looking)}, nil
	}, func(ask hatchAsk) tea.Cmd {
		p.hub.Quiet()
		if problem := ask.quote.GetProblem(); problem != "" {
			return p.hub.Fail(problem)
		}
		return p.hub.Push(p.form(description, ask))
	})
}

// Form of a new hatch: what the pet is, its title, the style and the first looks, with what it costs said under them and said again as
// the first looks change
func (p *hatchPage) form(description string, ask hatchAsk) *cards.Form {
	styles := make([]cards.Choice, 0, len(petconfig.Styles))
	for _, option := range petconfig.Styles {
		styles = append(styles, cards.Choice{Value: option.Value, Label: option.Title, Meaning: option.About})
	}
	looks := make([]cards.Choice, 0, petconfig.MostLooks)
	for n := 1; n <= petconfig.MostLooks; n++ {
		looks = append(looks, cards.Choice{Value: strconv.Itoa(n), Label: strs.Count(n, "look")})
	}
	fields := func(values map[string]string) []cards.Field {
		count, _ := strconv.Atoi(values["looks"])
		looking := values["looking"] == "true"
		return []cards.Field{
			{ID: "concept", Label: "Pet", Value: values["concept"], Required: true, Placeholder: "a sleepy fox in a scarf",
				Help: "What the pet is, how it looks and its mood. Pets of brands and real people are refused by the services."},
			{ID: "title", Label: "Title", Value: values["title"], Placeholder: "made of the words", Help: "What the pet is called beside the chats."},
			{ID: "style", Label: "Style", Kind: cards.FieldChoice, Value: values["style"], Choices: styles},
			{ID: "looks", Label: "First looks", Kind: cards.FieldChoice, Value: values["looks"], Choices: looks,
				Help: "Looks drawn for you to pick from before the moves are drawn, each one more picture."},
			{ID: "looking", Label: "Looks around", Kind: cards.FieldBool, Value: strconv.FormatBool(looking),
				Help: "Draw it looking every way too, so it turns toward the pointer and what happens: one more row of poses."},
			{ID: "cost", Kind: cards.FieldNote, Label: cost(ask.quote, count, looking)},
		}
	}
	start := map[string]string{"concept": description, "style": cmp.Or(ask.style, "auto"),
		"looks": strconv.Itoa(max(1, min(petconfig.MostLooks, ask.looks))), "looking": strconv.FormatBool(ask.looking)}
	return cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Hatch a pet",
		Fields: fields(start),
		Submit: "Hatch",
		Changed: func(f *cards.Form, field cards.Field) tea.Cmd {
			if field.ID == "looks" || field.ID == "looking" {
				f.SetFields(fields(f.Values()))
			}
			return nil
		},
		Done: func(f *cards.Form, values map[string]string) tea.Cmd { return p.start(f, values) },
	})
}

// What a hatch of so many first looks costs, in words, looking around or not: the service and model that draw it, the price of a picture
// as the service lists it, and how many pictures it draws at least and at most
func cost(quote *petv1.QuoteResponse, looks int, looking bool) string {
	looks = max(looks, 1)
	least, most := hatch.Pictures(looks, looking)
	rows := least - looks
	drawn := "Drawn by " + quote.GetTitle()
	if model := quote.GetModel(); model != "" {
		drawn += " with " + model
	}
	price := "The service lists no price of a picture."
	if listed := quote.GetPrice(); listed != "" {
		price = "Price of a picture as the service lists it: " + listed + "."
	}
	poses := "rows of moves"
	if looking {
		poses = "rows of moves and of the ways it looks"
	}
	return fmt.Sprintf("%s. %s A hatch draws %d to %d pictures: %s, then %d %s, each tried up to %d times until one comes out right.",
		drawn, price, least, most, strs.Count(looks, "first look"), rows, poses, (most-looks)/max(rows, 1))
}

// Starts the hatch the form describes, the form closed through its hub once the service took it, and follows it
func (p *hatchPage) start(f *cards.Form, values map[string]string) tea.Cmd {
	c, ctx := p.c, p.kit.Env.Ctx
	looks, _ := strconv.Atoi(values["looks"])
	request := &petv1.HatchRequest{Concept: strings.TrimSpace(values["concept"]), Style: values["style"], Looks: int32(looks),
		Title: strings.TrimSpace(values["title"]), Looking: proto.Bool(values["looking"] == "true")}
	f.SetBusy(true)
	p.hub.Busy("Starting the hatch…")
	return tui.Async(func() func() tea.Cmd {
		started, err := c.service.Hatch(ctx, request)
		return func() tea.Cmd {
			f.SetBusy(false)
			if err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
			p.at = 0
			return tea.Batch(p.hub.Close(f), c.watch(started.GetHatch()),
				p.hub.Done("Hatching "+started.GetHatch().GetTitle()+". It goes on if you leave, and /hatch brings you back."))
		}
	})
}

// Lines of the page: the hatch, what it draws with and what it drew, how it stands, then its looks to pick from, the look it hatches from
// or the pet it made
func (p *hatchPage) lines(w int) []string {
	t := p.kit.Env.Theme
	it := p.c.hatch.it
	if it == nil {
		if !p.listed {
			return []string{render.Dim("Reading the hatches…", t)}
		}
		return []string{"No pet is being hatched.",
			render.Dim("Press n and describe one: your image service draws a few looks, you pick one, and its moves are drawn from it.", t)}
	}
	if it.GetId() != p.id {
		p.id, p.at = it.GetId(), 0
	}
	state := it.GetState()
	lines := []string{render.Heading(it.GetTitle(), t) + render.Dim(" · "+hatchWords[state], t), render.Dim(it.GetConcept(), t)}
	made := "Drawn by " + it.GetService()
	if model := it.GetModel(); model != "" {
		made += " with " + model
	}
	for _, option := range petconfig.Styles {
		if option.Value == it.GetStyle() {
			made += " as " + strings.ToLower(option.Title)
		}
	}
	if it.GetLooking() {
		made += ", looking around"
	}
	made += " · " + strs.Count(int(it.GetImages()), "picture") + " drawn"
	if price := it.GetPrice(); price != "" {
		made += ", " + price
	}
	lines = append(lines, render.Dim(made, t), "")
	switch state {
	case hatchFailed:
		lines = append(lines, render.Bad(strs.Full(it.GetError()), t), render.Dim("Go on draws what it lacks again, or let it go.", t))
	case hatchKept:
		lines = append(lines, render.Good("Kept as "+it.GetPet()+", and out beside the chats.", t), render.Dim("Press n to hatch another pet.", t))
	case hatchCancelled, hatchDiscarded:
		lines = append(lines, render.Dim("Let go, its pictures removed. Press n to hatch another pet.", t))
	case hatchStopped:
		lines = append(lines, render.Warm(it.GetStep(), t))
	default:
		if step := it.GetStep(); step != "" {
			lines = append(lines, step)
		}
	}
	if state == hatchHatching && it.GetTotal() > 0 {
		lines = append(lines, bar(int(it.GetDone()), int(it.GetTotal()), min(max(w, 20), 48), t))
	}
	switch {
	case state == hatchDrawing, state == hatchPicking:
		lines = append(append(lines, ""), p.looks(w, t)...)
	case state == hatchReady:
		lines = append(append(lines, ""), p.ready(w, t)...)
		for _, warning := range it.GetWarnings() {
			lines = append(lines, render.Warm("The check of the sheet: "+warning+".", t))
		}
	case it.GetPicked() >= 0 && !ended(it):
		if rows := p.c.thumb(int(it.GetPicked()), min(pageLookCols, max(w, 8)), t); len(rows) > 0 {
			lines = append(append(lines, "", render.Dim(fmt.Sprintf("Look %d, which the moves are drawn from", it.GetPicked()+1), t)), rows...)
		}
	}
	return lines
}

// Lines of the first looks drawn side by side, as many to a line as the width holds, each with its number under it and the highlighted
// one marked
func (p *hatchPage) looks(w int, t theme.Theme) []string {
	drawn := p.c.hatch.it.GetDrawn()
	if len(drawn) == 0 {
		return nil
	}
	p.at = max(0, min(p.at, len(drawn)-1))
	cols := min(pageLookCols, max(w, 8))
	per := max(1, (w+2)/(cols+2))
	var out []string
	for first := 0; first < len(drawn); first += per {
		group := drawn[first:min(len(drawn), first+per)]
		rows := make([][]string, len(group))
		height := 1
		for j, at := range group {
			rows[j] = p.c.thumb(int(at), cols, t)
			height = max(height, len(rows[j]))
		}
		for r := range height {
			var b strings.Builder
			for j := range group {
				if j > 0 {
					b.WriteString("  ")
				}
				cell := ""
				switch {
				case r < len(rows[j]):
					cell = rows[j][r]
				case r == 0 && len(rows[j]) == 0:
					cell = render.Dim("Reading…", t)
				}
				b.WriteString(cell + strings.Repeat(" ", max(cols-ansi.StringWidth(cell), 0)))
			}
			out = append(out, b.String())
		}
		var b strings.Builder
		for j, at := range group {
			if j > 0 {
				b.WriteString("  ")
			}
			label := fmt.Sprintf("Look %d", at+1)
			pad := max(cols-ansi.StringWidth(label)-2, 0)
			if first+j == p.at {
				label = render.Heading("▲ "+label, t)
			} else {
				label = render.Dim("  "+label, t)
			}
			b.WriteString(strings.Repeat(" ", pad/2) + label + strings.Repeat(" ", pad-pad/2))
		}
		out = append(out, b.String(), "")
	}
	return out
}

// Lines of the pet that hatched moving at rest in the middle of the width, drawn as the pet beside the chats is
func (p *hatchPage) ready(w int, t theme.Theme) []string {
	l := p.c.idleLook()
	if l == nil || l.count() == 0 {
		return []string{render.Dim("Reading the pet…", t)}
	}
	frame, _ := p.frame()
	pad := strings.Repeat(" ", max((w-l.cols)/2, 0))
	var out []string
	for _, row := range l.at(frame, t.Surface) {
		out = append(out, pad+row+"\x1b[m")
	}
	return out
}

// Frame of the pet that hatched, and whether it moves: it does once the hatch is ready and its sheet read
func (p *hatchPage) frame() (int, bool) {
	l := p.c.hatch.idle
	if p.c.hatch.it.GetState() != hatchReady || l == nil || l.count() < 2 {
		return 0, false
	}
	return int(time.Since(p.since)/pet.Frame) % l.count(), true
}

// Buttons for how the hatch stands
func (p *hatchPage) hints() []wm.Hint {
	switch it := p.c.hatch.it; it.GetState() {
	case hatchPicking:
		return []wm.Hint{{Action: "hatch.use", Label: "hatch this look"}, {Action: "hatch.another"}, {Action: "hatch.discard"}}
	case hatchReady:
		return []wm.Hint{{Action: "hatch.use", Label: "keep"}, {Action: "hatch.preview"}, {Action: "hatch.discard"}}
	case hatchStopped, hatchFailed:
		return []wm.Hint{{Action: "hatch.resume"}, {Action: "hatch.discard"}}
	case hatchDrawing, hatchHatching:
		return []wm.Hint{{Action: "hatch.discard", Label: "stop"}}
	}
	return []wm.Hint{{Action: "hatch.new", Label: "hatch a pet"}}
}

// Moves the highlight among the looks drawn
func (p *hatchPage) move(by int) tea.Cmd {
	if n := len(p.c.hatch.it.GetDrawn()); n > 0 {
		p.at = ((p.at+by)%n + n) % n
	}
	return nil
}

// Hatches the highlighted look while the hatch waits for a pick, or keeps the pet once it hatched
func (p *hatchPage) use() tea.Cmd {
	switch p.c.hatch.it.GetState() {
	case hatchPicking:
		return p.pick()
	case hatchReady:
		return p.keep()
	}
	return nil
}

// Runs a change of the hatch on the service off the UI loop, follows the hatch as it stands after it and says what was done
func (p *hatchPage) call(busy, done string, change func(ctx context.Context, id string) (*petv1.HatchResponse, error)) tea.Cmd {
	id, ctx := p.c.hatch.id, p.kit.Env.Ctx
	p.hub.Busy(busy)
	return tui.Call(p.hub, func() (*petv1.HatchResponse, error) { return change(ctx, id) }, func(changed *petv1.HatchResponse) tea.Cmd {
		return tea.Batch(p.c.watch(changed.GetHatch()), p.hub.Done(done))
	})
}

// Draws the moves of the highlighted look
func (p *hatchPage) pick() tea.Cmd {
	drawn := p.c.hatch.it.GetDrawn()
	if len(drawn) == 0 {
		return nil
	}
	look := drawn[max(0, min(p.at, len(drawn)-1))]
	return p.call("Starting on the moves…", fmt.Sprintf("Drawing the moves of look %d. It goes on if you leave.", look+1),
		func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
			return p.c.service.Pick(ctx, &petv1.PickRequest{Id: id, Look: look})
		})
}

// Draws one more look to pick from
func (p *hatchPage) another() tea.Cmd {
	if p.c.hatch.it.GetState() != hatchPicking {
		return nil
	}
	return p.call("Asking for another look…", "Drawing another look.", func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
		return p.c.service.Another(ctx, &petv1.HatchIdRequest{Id: id})
	})
}

// Goes on with a hatch that stopped
func (p *hatchPage) resume() tea.Cmd {
	if state := p.c.hatch.it.GetState(); state != hatchStopped && state != hatchFailed {
		return nil
	}
	return p.call("Going on…", "Going on with "+p.c.hatch.it.GetTitle()+".", func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
		return p.c.service.Resume(ctx, &petv1.HatchIdRequest{Id: id})
	})
}

// Stops the hatch being drawn, or lets go of a hatch waiting, one that failed or the pet it made, once the person says so
func (p *hatchPage) discard() tea.Cmd {
	it := p.c.hatch.it
	if it == nil || ended(it) && it.GetState() != hatchFailed {
		return nil
	}
	question := cards.Question{Text: "Let go of " + it.GetTitle() + "? Its pictures are removed.", Verb: "Let go", Deletes: true}
	done := "Let go of " + it.GetTitle() + "."
	if state := it.GetState(); state == hatchDrawing || state == hatchHatching {
		question = cards.Question{Text: "Stop hatching " + it.GetTitle() + "? What it drew so far is let go.", Verb: "Stop", Deletes: true}
		done = "Stopped hatching " + it.GetTitle() + "."
	}
	p.page.Confirm(question, func() tea.Cmd {
		return p.call("Letting it go…", done, func(ctx context.Context, id string) (*petv1.HatchResponse, error) {
			return p.c.service.Discard(ctx, &petv1.HatchIdRequest{Id: id})
		})
	})
	return nil
}

// Keeps the pet that hatched among the person's own under the title they give, and shows it beside the chats
func (p *hatchPage) keep() tea.Cmd {
	it := p.c.hatch.it
	return p.kit.Ask(p.hub, "Keep "+it.GetTitle(), cards.Field{ID: "title", Label: "Title", Value: it.GetTitle(), Select: true}, "Keep",
		func(title string) tea.Cmd {
			p.hub.Busy("Keeping…")
			return tui.Call(p.hub, func() (*petv1.KeepResponse, error) {
				return p.c.service.Keep(p.kit.Env.Ctx, &petv1.KeepRequest{Id: it.GetId(), Title: title, Choose: true})
			}, func(kept *petv1.KeepResponse) tea.Cmd {
				return tea.Batch(p.hub.PopTo(p.page), p.c.watch(kept.GetHatch()), p.c.chose(p.kit, kept.GetPet().GetName()),
					p.hub.Done(kept.GetPet().GetTitle()+" is yours, and out beside the chats."))
			})
		})
}

// Opens the stage on the pet that hatched before it is kept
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
