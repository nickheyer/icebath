package app

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the shelf itself, and the prefix of the screens of the widgets, which reading the widgets again drops first
const (
	shelfScreen  = Screen + ".shelf"
	widgetScreen = Screen + ".widget:"
)

const (
	// Shortest refresh of a widget
	shortest = 100 * time.Millisecond
	// Columns of an ambient widget's box when it names none, the fewest a box is drawn at, and the rows a box of a dock may take
	ambientWidth = 44
	narrowest    = 12
	dockRows     = 12
)

// The widgets and styles of the extensions of the profile in use, read through one connection: each widget a slash command of its id, the
// modal ones shown over the windows and the ambient ones in their places around the transcript of the window in view
type widgets struct {
	kit     *tui.Kit
	service extensionsv1connect.ExtensionServiceClient
	modal   map[string]*widgetCard
	ambient []*widgetCard
	// Widgets whose open call is under way, by key, so a second press of their command waits for it
	opening map[string]bool
	// Count that moves each time what the ambient widgets show changed
	version uint64
	// A reading is under way and another is wanted once it ends, so answers never land out of order, and what hears how the last one went
	busy    bool
	again   bool
	reports []func(reading) tea.Cmd
	// Name of the saved style, worn once the styles of the extensions are known when it is one of theirs
	style string
	// Profile the window runs on as last heard, empty before
	active string
	// The shelf follows whether each installed extension loads, by these keys, and their values as last heard
	tracking bool
	tracked  []string
	heard    map[string]string
	// Screens are being added, so what a followed setting says now is only what it starts at
	adding     bool
	spanStyles spanStyles
	// Ends the watch of the extensions of the profile the window runs on, and what of them decides the widgets and styles as it last heard
	unwatch context.CancelFunc
	shelved string
	// Widgets whose commands were added as last read, and the styles as last read: a reading that finds them as they were adds and wears
	// nothing again
	placed []*extensionsv1.Widget
	listed bool
	styles string
	styled bool
	// boxes has each ambient widget box's last spot in its place's rows. held is the box that has a drag, and it is nil between drags.
	boxes map[string][]boxSpot
	held  *boxSpot
}

// boxSpot is an ambient widget box's spot in its place's rows: its first cell and its size.
type boxSpot struct {
	card       *widgetCard
	x, y, w, h int
}

func newWidgets(service extensionsv1connect.ExtensionServiceClient) *widgets {
	return &widgets{service: service, modal: map[string]*widgetCard{}, opening: map[string]bool{}, heard: map[string]string{}}
}

// Takes the kit of the app when the shelf has none yet
func (w *widgets) adopt(kit *tui.Kit) {
	if w.kit == nil {
		w.kit = kit
	}
}

// Screen of the shelf: opened as the app starts to read the widgets, the styles and the extensions installed, following the saved style
// and, once those are known, the profile the window runs on and whether each installed extension loads
func (w *widgets) screen() tui.Screen {
	follows := map[string]func(*tui.Kit, string) tea.Cmd{appconfig.Style: w.wears}
	if w.tracking {
		follows[profileconfig.Active] = w.switched
		for _, key := range w.tracked {
			follows[key] = w.loads(key)
		}
	}
	return tui.Screen{
		ID:      shelfScreen,
		Startup: true,
		Follows: follows,
		Open: func(kit *tui.Kit, _ string) tea.Cmd {
			w.adopt(kit)
			w.follow()
			return tea.Batch(w.reload(nil), w.installed())
		},
	}
}

// Value of a setting as YAML read as text, the value itself when it is no YAML text
func scalar(value string) string {
	var out string
	if yaml.Unmarshal([]byte(value), &out) != nil {
		return value
	}
	return out
}

// Hears the saved style, so one of an extension is worn once its colors are known
func (w *widgets) wears(_ *tui.Kit, value string) tea.Cmd {
	w.style = scalar(value)
	return nil
}

// The window switched to another profile: the widgets and styles of that one are read, and what it has installed followed
func (w *widgets) switched(_ *tui.Kit, value string) tea.Cmd {
	name := scalar(value)
	was := w.active
	w.active = name
	if was == name || was == "" && w.adding {
		return nil
	}
	w.follow()
	return tea.Batch(w.reload(nil), w.installed())
}

// Follows how the extensions of the profile the window runs on stand while the app runs: those installed followed, and the widgets and
// styles read again once what they add or whether they run changed. A watch the server ended is taken up again a moment later, and one of
// a profile switched from let go of
func (w *widgets) follow() {
	if w.kit == nil {
		return
	}
	if w.unwatch != nil {
		w.unwatch()
	}
	watched, stop := context.WithCancel(w.kit.Env.Ctx)
	w.unwatch = stop
	go func() {
		for watched.Err() == nil {
			w.watchOnce(watched)
			select {
			case <-watched.Done():
			case <-time.After(rewatch):
			}
		}
	}()
}

// Follows one watch of the extensions until it ends or is let go of
func (w *widgets) watchOnce(ctx context.Context) {
	stream, err := w.service.Watch(ctx, &extensionsv1.WatchRequest{})
	if err != nil {
		return
	}
	defer stream.Close()
	for {
		response, err := stream.Receive()
		if err != nil {
			return
		}
		w.kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil {
				return nil
			}
			installed := response.GetExtensions()
			cmds := []tea.Cmd{w.track(installed)}
			if now := shelved(installed); now != w.shelved {
				w.shelved = now
				cmds = append(cmds, w.reload(nil))
			}
			return tea.Batch(cmds...)
		})
	}
}

// What of the extensions decides the widgets and styles: those that are on and can load, whether each runs, and the widgets and styles each
// adds
func shelved(installed []*extensionsv1.Extension) string {
	var parts []string
	for _, e := range installed {
		if !e.GetOn() || e.GetProblem() != "" {
			continue
		}
		part := e.GetName() + ":" + strconv.FormatBool(e.GetRunning())
		for _, kind := range e.GetAdds() {
			if kind.GetNoun() == "widget" || kind.GetNoun() == "style" {
				part += ":" + kind.GetNoun() + "=" + strings.Join(kind.GetNames(), ",")
			}
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

// Follows whether the extension of the key loads: a value other than the one last heard reads the widgets and styles again
func (w *widgets) loads(key string) func(*tui.Kit, string) tea.Cmd {
	return func(_ *tui.Kit, value string) tea.Cmd {
		was, heard := w.heard[key]
		w.heard[key] = value
		if !heard || was == value {
			return nil
		}
		return w.reload(nil)
	}
}

// An extension of the profile in use turned on or off here: whatever follows whether it loads hears of it, and the widgets and styles are
// read again
func (w *widgets) turned(kit *tui.Kit, name string, on bool) tea.Cmd {
	key, value := enabledKey(name), strconv.FormatBool(on)
	w.heard[key] = value
	return tea.Batch(kit.Changed(key, value), w.reload(nil))
}

// Reads which extensions the profile in use has installed, so the shelf follows whether each loads
func (w *widgets) installed() tea.Cmd {
	if w.kit == nil {
		return nil
	}
	ctx := w.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.List(ctx, &extensionsv1.ListRequest{})
		return func() tea.Cmd {
			if err != nil {
				log.Warn().Err(err).Msg("The installed extensions could not be read")
				return nil
			}
			return w.track(response.GetExtensions())
		}
	})
}

// Follows whether each of the extensions loads, and the profile the window runs on, through the screen of the shelf added again
func (w *widgets) track(installed []*extensionsv1.Extension) tea.Cmd {
	if w.kit == nil {
		return nil
	}
	followed := make([]string, 0, len(installed))
	for _, e := range installed {
		followed = append(followed, enabledKey(e.GetName()))
	}
	slices.Sort(followed)
	if w.tracking && slices.Equal(followed, w.tracked) {
		return nil
	}
	w.tracking, w.tracked = true, followed
	for key := range w.heard {
		if !slices.Contains(followed, key) {
			delete(w.heard, key)
		}
	}
	w.adding = true
	cmd, err := w.kit.Add(w.screen())
	w.adding = false
	if err != nil {
		log.Warn().Err(err).Msg("The extensions could not follow their settings")
	}
	return cmd
}

// What one reading of the widgets and styles found
type reading struct {
	// Widgets of the extensions that are on, and whether they could be read
	widgets []*extensionsv1.Widget
	listed  bool
	// Styles that read, whether the styles could be read, and every style as the extensions handed it, one after the other
	looks  []theme.Theme
	styled bool
	styles string
	// Sentences of what could not be read
	problems []string
}

// What went wrong, as sentences, empty when nothing did
func (r reading) problem() string { return strings.Join(r.problems, " ") }

// said returns the toast after the extensions were read again on request, with the widgets and styles they add.
func (r reading) said() string {
	var parts []string
	if n := len(r.widgets); n > 0 {
		parts = append(parts, strs.Count(n, "widget"))
	}
	if n := len(r.looks); n > 0 {
		parts = append(parts, strs.Count(n, "style"))
	}
	if len(parts) == 0 {
		return "Read your extensions again."
	}
	return "Read your extensions again, with " + strs.And(parts) + "."
}

// Reads the widgets and styles of the extensions again, each widget's slash command added and those gone dropped with what they showed. A
// reading asked for while one runs follows it, and report, when given, hears how the last one went
func (w *widgets) reload(report func(reading) tea.Cmd) tea.Cmd {
	if w.kit == nil {
		return nil
	}
	if report != nil {
		w.reports = append(w.reports, report)
	}
	if w.busy {
		w.again = true
		return nil
	}
	w.busy = true
	ctx := w.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		found := w.read(ctx)
		return func() tea.Cmd {
			w.busy = false
			took := w.take(found)
			if w.again {
				w.again = false
				return tea.Batch(took, w.reload(nil))
			}
			reports := w.reports
			w.reports = nil
			if len(reports) == 0 {
				for _, problem := range found.problems {
					log.Warn().Str("problem", problem).Msg("Extension widgets and styles loaded with a problem")
				}
			}
			cmds := []tea.Cmd{took}
			for _, hear := range reports {
				cmds = append(cmds, hear(found))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Reads the widgets and the styles, each style's file read into a theme, off the UI thread
func (w *widgets) read(ctx context.Context) reading {
	var found reading
	if response, err := w.service.Widgets(ctx, &extensionsv1.WidgetsRequest{}); err != nil {
		found.problems = append(found.problems, "Couldn't read your extensions' widgets. "+strs.Full(tui.Reason(err)))
	} else {
		found.widgets, found.listed = response.GetWidgets(), true
	}
	response, err := w.service.Skins(ctx, &extensionsv1.SkinsRequest{})
	if err != nil {
		found.problems = append(found.problems, "Couldn't read your extensions' styles. "+strs.Full(tui.Reason(err)))
		return found
	}
	found.styled = true
	var handed strings.Builder
	for _, style := range response.GetSkins() {
		for _, part := range []string{style.GetExtension(), style.GetName(), style.GetData()} {
			handed.WriteString(strconv.Itoa(len(part)) + ":" + part)
		}
	}
	found.styles = handed.String()
	for _, style := range response.GetSkins() {
		look, err := theme.Parse(style.GetName(), []byte(style.GetData()))
		if err != nil {
			found.problems = append(found.problems, strs.Full(err.Error())+" It comes with "+style.GetExtension()+".")
			continue
		}
		found.looks = append(found.looks, look)
	}
	return found
}

// Puts what a reading found in place: the commands of the widgets, the widgets shown pointed at what is registered now, and the styles.
// Styles read as they were are neither handed to the app nor worn again, as either draws every window again
func (w *widgets) take(found reading) tea.Cmd {
	var cmds []tea.Cmd
	if found.listed {
		cmds = append(cmds, w.place(found.widgets))
	}
	if found.styled && (!w.styled || found.styles != w.styles) {
		w.styled, w.styles = true, found.styles
		w.kit.Env.Styles.Replace(extensionsconfig.Key, found.looks)
		w.spanStyles = spanStyles{}
		w.redraw()
		cmds = append(cmds, w.kit.Wear(w.style))
	}
	return tea.Batch(cmds...)
}

// Adds the slash command of each widget in place of those added before, and points the widgets shown at what is registered now. Widgets
// registered as they were last read keep the commands added for them
func (w *widgets) place(registered []*extensionsv1.Widget) tea.Cmd {
	if w.listed && slices.EqualFunc(registered, w.placed, func(a, b *extensionsv1.Widget) bool { return proto.Equal(a, b) }) {
		return w.keep(registered)
	}
	w.listed, w.placed = true, registered
	w.kit.Drop(widgetScreen)
	var commands []tui.Screen
	for _, widget := range registered {
		if widget.GetSpec().GetId() != "" && widget.GetKey() != "" {
			commands = append(commands, w.command(widget))
		}
	}
	added, err := w.kit.Add(commands...)
	if err != nil {
		log.Warn().Err(err).Msg("An extension widget was skipped")
	}
	return tea.Batch(added, w.keep(registered))
}

// Slash command of a widget, which opens it or closes it
func (w *widgets) command(widget *extensionsv1.Widget) tui.Screen {
	spec := widget.GetSpec()
	id := spec.GetId()
	return tui.Screen{
		ID:    widgetScreen + cardKey(widget.GetExtension(), widget.GetKey()),
		Title: id,
		Short: cmp.Or(printable(spec.GetHelp()), widget.GetExtension()+" widget"),
		Slash: []string{id},
		Usage: usageOf(spec),
		Open:  func(_ *tui.Kit, argument string) tea.Cmd { return w.toggle(widget, argument) },
	}
}

// Text an extension gave a widget, such as its help, on one line with no escape sequence or control character of the terminal left in it
func printable(text string) string {
	return strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(text)))
}

// What follows a widget's command, without the command
func usageOf(spec *protocolv1.Widget) string {
	usage := printable(spec.GetUsage())
	if len(usage) >= len("usage:") && strings.EqualFold(usage[:len("usage:")], "usage:") {
		usage = strings.TrimSpace(usage[len("usage:"):])
	}
	return strings.TrimSpace(strings.TrimPrefix(usage, "/"+spec.GetId()))
}

// Key of a widget of an extension, by the key it is registered under
func cardKey(extension, registered string) string { return extension + ":" + registered }

// Whether a widget shows over the windows, the mode it names, one that names none sitting beside the window
func modal(spec *protocolv1.Widget) bool { return spec.GetMode() == protocolv1.Mode_MODE_MODAL }

// Points the widgets shown at what their extensions register now, closing those no extension registers any more or whose mode changed,
// drawing again those whose spec changed, and starts refreshing again one whose spec changed or that does not refresh now
func (w *widgets) keep(registered []*extensionsv1.Widget) tea.Cmd {
	find := func(c *widgetCard) *protocolv1.Widget {
		for _, widget := range registered {
			if widget.GetExtension() == c.extension && widget.GetKey() == c.registered {
				return widget.GetSpec()
			}
		}
		return nil
	}
	var cmds []tea.Cmd
	shown := slices.Concat(w.ambient, slices.Collect(maps.Values(w.modal)))
	for _, c := range shown {
		spec := find(c)
		if spec == nil || modal(spec) != c.overlay {
			cmds = append(cmds, c.close())
			continue
		}
		changed := !proto.Equal(spec, c.spec)
		c.spec = spec
		if changed {
			c.redraw()
		}
		if changed || !c.ticking {
			c.begin()
		}
	}
	return tea.Batch(cmds...)
}

// Opens a widget by its command: a modal one shown is closed instead, an ambient one shown is closed by its bare command and opened again
// by one with an argument
func (w *widgets) toggle(widget *extensionsv1.Widget, argument string) tea.Cmd {
	spec := widget.GetSpec()
	key := cardKey(widget.GetExtension(), widget.GetKey())
	if card := w.modal[key]; card != nil {
		return card.close()
	}
	var closing tea.Cmd
	if at := slices.IndexFunc(w.ambient, func(c *widgetCard) bool { return c.key == key }); at >= 0 {
		closing = w.ambient[at].close()
		if strings.TrimSpace(argument) == "" {
			return closing
		}
	}
	if w.opening[key] {
		return closing
	}
	w.opening[key] = true
	// Shown at once with a spinner in its place, as its open call may start its extension first. The spinner of an ambient one turns with
	// the frames of the window it is drawn around, which keep coming while it loads
	card := &widgetCard{shelf: w, extension: widget.GetExtension(), spec: spec, key: key, registered: widget.GetKey(), overlay: modal(spec),
		opened: time.Now()}
	kit := w.kit
	var shown tea.Cmd
	if card.overlay {
		w.modal[key] = card
		shown = kit.WM.ShowOverlay(card)
	} else {
		w.ambient = append(w.ambient, card)
		w.changed()
		shown = kit.WM.Wake()
	}
	request := &extensionsv1.OpenWidgetRequest{Extension: card.extension, Id: card.registered, Argument: argument}
	return tea.Batch(closing, shown, tui.Async(func() func() tea.Cmd {
		response, err := w.service.OpenWidget(kit.Env.Ctx, request)
		return func() tea.Cmd {
			delete(w.opening, key)
			if card.closed {
				return nil
			}
			state := response.GetState()
			switch {
			case err != nil:
				return tea.Batch(card.close(), kit.WM.Toast(card.Title()+" didn't open. "+strs.Full(tui.Reason(err)), wm.Error, 0))
			case !state.GetOpen():
				return tea.Batch(card.close(), kit.WM.Toast("Usage: "+strings.TrimSpace(card.Title()+" "+usageOf(spec)), wm.Info, 0))
			}
			card.state, card.ready = state.GetState(), true
			cmd := tea.Batch(card.render(), card.pressed())
			card.begin()
			return cmd
		}
	}))
}

// Places of the zones a widget names, an ambient one that names none sitting at the top right
var places = map[protocolv1.Zone]string{
	protocolv1.Zone_ZONE_TOP_LEFT:     toolsapp.TopLeft,
	protocolv1.Zone_ZONE_TOP_RIGHT:    toolsapp.TopRight,
	protocolv1.Zone_ZONE_BOTTOM_LEFT:  toolsapp.BottomLeft,
	protocolv1.Zone_ZONE_BOTTOM_RIGHT: toolsapp.BottomRight,
	protocolv1.Zone_ZONE_DOCK_TOP:     toolsapp.DockTop,
	protocolv1.Zone_ZONE_DOCK_BOTTOM:  toolsapp.DockBottom,
}

// Rows returns the ambient widgets' rows for a place around the visible window's transcript: a stack of boxes in a corner, or boxes side
// by side at a dock's right end, the frame inset apart. Each box keeps its drawing until its content, its size, its first visible line or
// the theme changes. Rows notes each box's spot for the pointer.
func (w *widgets) Rows(place string, width, rows int, t theme.Theme) []string {
	dock := place == toolsapp.DockTop || place == toolsapp.DockBottom
	height := dockRows
	if !dock {
		height = max(rows/2, 4)
	}
	var boxes [][]string
	var cards []*widgetCard
	for _, c := range w.ambient {
		if c.place() == place {
			if box := c.boxAt(width, height, t); len(box) > 0 {
				boxes, cards = append(boxes, box), append(cards, c)
			}
		}
	}
	if w.boxes == nil {
		w.boxes = map[string][]boxSpot{}
	}
	spots := w.boxes[place][:0]
	if dock {
		// The boxes sit side by side at the right end, the inset apart, so the first starts where their total width leaves off
		gap, total := w.kit.Env.InsetX(), 0
		for i, box := range boxes {
			if i > 0 {
				total += gap
			}
			total += ansi.StringWidth(box[0])
		}
		x := max(width-total, 0)
		for i, box := range boxes {
			cols := ansi.StringWidth(box[0])
			spots = append(spots, boxSpot{card: cards[i], x: x, y: 0, w: cols, h: len(box)})
			x += cols + gap
		}
		w.boxes[place] = spots
		return render.Beside(boxes, width, gap)
	}
	// Boxes stacked in a corner are a block apart from each other
	var stack []string
	for i, box := range boxes {
		if i > 0 {
			stack = append(stack, make([]string, space.Gap)...)
		}
		spots = append(spots, boxSpot{card: cards[i], x: 0, y: len(stack), w: ansi.StringWidth(box[0]), h: len(box)})
		stack = append(stack, box...)
	}
	w.boxes[place] = spots
	return stack
}

// spotAt returns the box laid on the cell x, y in the place's rows. It returns nil when no box is there.
func (w *widgets) spotAt(place string, x, y int) *boxSpot {
	for i := range w.boxes[place] {
		b := &w.boxes[place][i]
		if x >= b.x && x < b.x+b.w && y >= b.y && y < b.y+b.h {
			return b
		}
	}
	return nil
}

// Pointer delivers a mouse message at a cell in the place's rows to the box laid there. A move or a release goes to the box that has a drag,
// wherever the pointer is. It reports whether the boxes changed.
func (w *widgets) Pointer(place string, x, y int, msg tea.MouseMsg) bool {
	b := w.spotAt(place, x, y)
	switch msg.(type) {
	case tea.MouseMotionMsg, tea.MouseReleaseMsg:
		b = w.held
		if _, up := msg.(tea.MouseReleaseMsg); up {
			w.held = nil
		}
	case tea.MouseClickMsg:
		if b != nil && b.card.boxScroll.Grabs(x-b.x, y-b.y) {
			held := *b
			w.held = &held
		}
	}
	if b == nil {
		return false
	}
	return b.card.boxPointer(x-b.x, y-b.y, msg)
}

// Grabs reports whether a press at a cell in the place's rows grabs the thumb on the scrollbar in the box laid there.
func (w *widgets) Grabs(place string, x, y int) bool {
	b := w.spotAt(place, x, y)
	return b != nil && b.card.boxScroll.Grabs(x-b.x, y-b.y)
}

// Hover puts the pointer on a cell in the place's rows. The scrollbar part under the pointer lights, every other box's scrollbar goes dark,
// and Hover reports whether the boxes changed.
func (w *widgets) Hover(place string, x, y int) bool {
	changed := false
	for _, b := range w.boxes[place] {
		if b.card.boxScroll.Hover(x-b.x, y-b.y) {
			changed = true
		}
	}
	if changed {
		w.changed()
	}
	return changed
}

func (w *widgets) Version() uint64 {
	// Pictures the kit laid out for the widgets that came ready change what they show too
	if w.kit == nil {
		return w.version
	}
	return w.version + w.kit.Env.Graphics.Laid()
}

// Turns the spinner of each ambient widget whose first lines are on their way, its box drawn again as it turns: whether any turned. The
// window the widgets are drawn around steps it with its frames
func (w *widgets) Animate(float64) bool {
	turned := false
	for _, c := range w.ambient {
		if c.loading() && c.turned() {
			c.redraw()
			turned = true
		}
	}
	return turned
}

// Whether an ambient widget waits for its first lines, so the frames keep coming while its spinner turns
func (w *widgets) Awake() bool { return slices.ContainsFunc(w.ambient, (*widgetCard).loading) }

// What the ambient widgets show changed
func (w *widgets) changed() { w.version++ }

// Every widget shown is drawn again, as the styles it is drawn in changed
func (w *widgets) redraw() {
	for _, c := range w.ambient {
		c.redraw()
	}
	for _, c := range w.modal {
		c.redraw()
	}
	w.changed()
}
