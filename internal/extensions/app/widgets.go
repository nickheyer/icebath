package app

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen IDs for the widget shelf and dynamically registered widget slash commands.
const (
	shelfScreen  = Screen + ".shelf"
	widgetScreen = Screen + ".widget:"
)

// Widget reports whether the screen with the ID id is the slash command of an extension widget. Such a screen takes its argument as it
// was typed and hands it to the extension whole, so a caller opening it never puts a profile in front of the argument.
func Widget(id string) bool {
	return strings.HasPrefix(id, widgetScreen)
}

const (
	// Minimum widget auto-refresh interval.
	shortest = 100 * time.Millisecond
	// Default ambient widget box width, minimum drawable box width, and dock height limit.
	ambientWidth = 44
	narrowest    = 12
	dockRows     = 12
)

// widgets manages extension widgets and styles for the active profile, exposing widget slash commands and rendering ambient panels.
type widgets struct {
	kit     *tui.Kit
	service extensionsv1connect.ExtensionServiceClient
	// drawn lists, opens, and draws the widgets.
	drawn   extensionsv1connect.WidgetServiceClient
	modal   map[string]*widgetCard
	ambient []*widgetCard
	// Keys with an Open call in flight, so a widget is not opened twice.
	opening map[string]bool
	// Incremented whenever ambient widget output changes.
	version uint64
	// Active reload coalescing state and completion callbacks.
	busy    bool
	again   bool
	reports []func(reading) tea.Cmd
	// Configured style name applied once extension styles finish loading.
	style string
	// Active window profile name from the last settings update.
	active string
	// Dynamic settings tracking for enabled extension toggles.
	tracking bool
	tracked  []string
	heard    map[string]string
	// True during screen re-registration to suppress redundant initial-value reloads.
	adding     bool
	spanStyles spanStyles
	// Active watch canceler and cached widget/style state key.
	unwatch context.CancelFunc
	shelved string
	// Cached widget commands and style signature from the last reload to avoid unnecessary UI rebuilds.
	placed []*extensionsv1.Widget
	listed bool
	styles string
	styled bool
	// Ambient widget bounding boxes per zone and active scrollbar drag target.
	boxes map[string][]boxSpot
	held  *boxSpot
	// evict removes this shelf from the parent connection map when its run ends.
	evict func()
}

// boxSpot records an ambient widget box's position and size within its dock or corner zone.
type boxSpot struct {
	card       *widgetCard
	x, y, w, h int
}

func newWidgets(service extensionsv1connect.ExtensionServiceClient, drawn extensionsv1connect.WidgetServiceClient, evict func()) *widgets {
	return &widgets{service: service, drawn: drawn, modal: map[string]*widgetCard{}, opening: map[string]bool{}, heard: map[string]string{}, evict: evict}
}

// clear stops active watchers and closes open widget cards on the UI thread.
func (w *widgets) clear() {
	if w.unwatch != nil {
		w.unwatch()
		w.unwatch = nil
	}
	for _, c := range slices.Clone(w.ambient) {
		c.forget()
	}
	for _, c := range slices.Collect(maps.Values(w.modal)) {
		c.forget()
	}
	clear(w.opening)
	clear(w.boxes)
	w.held = nil
	w.busy, w.again, w.reports = false, false, nil
	w.tracking, w.tracked = false, nil
	clear(w.heard)
	w.shelved, w.placed, w.listed = "", nil, false
	w.styles, w.styled, w.spanStyles = "", false, spanStyles{}
}

// adopt binds kit for the current TUI run and schedules shelf teardown when the run context ends.
func (w *widgets) adopt(kit *tui.Kit) {
	if kit == nil || w.kit == kit {
		return
	}
	w.clear()
	w.kit = kit
	if kit.Env != nil && kit.Env.Ctx != nil {
		context.AfterFunc(kit.Env.Ctx, func() {
			if w.evict != nil {
				w.evict()
			}
			kit.Apply(func() tea.Cmd {
				if w.kit == kit {
					w.clear()
				}
				return nil
			})
		})
	}
}

// screen returns the startup shelf screen that tracks styles, active profile changes, and extension enablement.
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

// scalar decodes a YAML-formatted setting string, returning value as-is if decoding fails.
func scalar(value string) string {
	var out string
	if yaml.Unmarshal([]byte(value), &out) != nil {
		return value
	}
	return out
}

// Record the configured style name so extension styles apply once loaded.
func (w *widgets) wears(_ *tui.Kit, value string) tea.Cmd {
	w.style = scalar(value)
	return nil
}

// switched reloads widgets, styles, and extension tracking when the active window profile changes.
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

// follow watches extensions in the active profile and reloads widgets and styles when runtime or registration state changes.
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

// watchOnce consumes one extension watch stream until closed or canceled.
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

// shelved builds a comparison fingerprint of enabled extensions' running states and widget/style names.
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

// loads triggers a widget/style reload when an extension's enabled setting changes.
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

// turned notifies listening screens and reloads widgets and styles after toggling an extension in the active profile.
func (w *widgets) turned(kit *tui.Kit, name string, on bool) tea.Cmd {
	key, value := enabledKey(name), strconv.FormatBool(on)
	w.heard[key] = value
	return tea.Batch(kit.Changed(key, value), w.reload(nil))
}

// installed fetches installed extensions so the shelf can subscribe to their enabled settings.
func (w *widgets) installed() tea.Cmd {
	if w.kit == nil {
		return nil
	}
	ctx := w.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := w.service.List(ctx, &extensionsv1.ListRequest{})
		return func() tea.Cmd {
			if err != nil {
				log.Warn().Err(err).Msg("Failed to read installed extensions")
				return nil
			}
			return w.track(response.GetExtensions())
		}
	})
}

// track updates the shelf screen's setting subscriptions for the installed extension list.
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
		log.Warn().Err(err).Msg("Failed to update extension setting subscriptions")
	}
	return cmd
}

// reading holds the result of loading extension widgets and styles.
type reading struct {
	// Listed extension widgets and whether the RPC succeeded.
	widgets []*extensionsv1.Widget
	listed  bool
	// Parsed themes, whether the RPC succeeded, and serialized signature for change detection.
	looks  []theme.Theme
	styled bool
	styles string
	// Errors encountered while loading widgets or styles.
	problems []string
}

// problem joins all reading error messages into a single string.
func (r reading) problem() string { return strings.Join(r.problems, " ") }

// said formats a summary toast after reloading extensions, including loaded widget and style counts.
func (r reading) said() string {
	var parts []string
	if n := len(r.widgets); n > 0 {
		parts = append(parts, strs.Count(n, "widget"))
	}
	if n := len(r.looks); n > 0 {
		parts = append(parts, strs.Count(n, "style"))
	}
	if len(parts) == 0 {
		return "Reloaded extensions."
	}
	return "Reloaded extensions (" + strs.And(parts) + ")."
}

// reload fetches widgets and styles asynchronously, coalescing concurrent reload requests.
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
					log.Warn().Str("problem", problem).Msg("Failed to load extension widgets or styles")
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

// read fetches and parses extension widgets and styles off the UI thread.
func (w *widgets) read(ctx context.Context) reading {
	var found reading
	if response, err := w.drawn.List(ctx, &extensionsv1.WidgetsRequest{}); err != nil {
		found.problems = append(found.problems, "Failed to load extension widgets: "+strs.Full(lang.Reason(err)))
	} else {
		found.widgets, found.listed = response.GetWidgets(), true
	}
	response, err := w.service.Skins(ctx, &extensionsv1.SkinsRequest{})
	if err != nil {
		found.problems = append(found.problems, "Failed to load extension styles: "+strs.Full(lang.Reason(err)))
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
			found.problems = append(found.problems, strs.Full(err.Error())+" (from extension "+style.GetExtension()+").")
			continue
		}
		found.looks = append(found.looks, look)
	}
	return found
}

// take applies newly loaded widgets and styles, skipping unchanged styles to avoid redundant full-screen redraws.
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

// place updates registered widget slash commands and syncs open widget cards.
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
		log.Warn().Err(err).Msg("Skipped invalid extension widget")
	}
	return tea.Batch(added, w.keep(registered))
}

// command builds the tui.Screen slash command definition for widget.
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

// printable strips ANSI escapes and replaces control characters so extension text renders safely on one line.
func printable(text string) string {
	return strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(text)))
}

// usageOf normalizes widget usage help by stripping any leading "usage:" label and command prefix.
func usageOf(spec *protocolv1.Widget) string {
	usage := printable(spec.GetUsage())
	if len(usage) >= len("usage:") && strings.EqualFold(usage[:len("usage:")], "usage:") {
		usage = strings.TrimSpace(usage[len("usage:"):])
	}
	return strings.TrimSpace(strings.TrimPrefix(usage, "/"+spec.GetId()))
}

// cardKey returns the unique widget map key from extension name and registration key.
func cardKey(extension, registered string) string { return extension + ":" + registered }

// modal reports whether spec configures a modal overlay widget rather than an ambient panel.
func modal(spec *protocolv1.Widget) bool { return spec.GetMode() == protocolv1.Mode_MODE_MODAL }

// keep reconciles open widget cards with current registrations, closing removed or mode-changed widgets and updating specs.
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

// toggle opens or closes a widget when invoked by slash command.
// Already-open modal widgets close; open ambient widgets close if argument is empty or reopen with the new argument.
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
	// Show the loading card immediately because Open may block while starting the extension.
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
		response, err := w.drawn.Open(kit.Env.Ctx, request)
		return func() tea.Cmd {
			delete(w.opening, key)
			if card.closed {
				return nil
			}
			state := response.GetState()
			switch {
			case err != nil:
				return tea.Batch(card.close(), kit.WM.Toast("Failed to open "+card.Title()+": "+strs.Full(lang.Reason(err)), wm.Error, 0))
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

// places maps widget zones to layout positions, defaulting to TopRight.
var places = sync.OnceValue(func() map[protocolv1.Zone]string {
	return map[protocolv1.Zone]string{
		protocolv1.Zone_ZONE_TOP_LEFT:     toolsapp.TopLeft,
		protocolv1.Zone_ZONE_TOP_RIGHT:    toolsapp.TopRight,
		protocolv1.Zone_ZONE_BOTTOM_LEFT:  toolsapp.BottomLeft,
		protocolv1.Zone_ZONE_BOTTOM_RIGHT: toolsapp.BottomRight,
		protocolv1.Zone_ZONE_DOCK_TOP:     toolsapp.DockTop,
		protocolv1.Zone_ZONE_DOCK_BOTTOM:  toolsapp.DockBottom,
	}
})

// Rows renders ambient widget panels for place (stacked in corners, side-by-side at dock right edge) and records hit boxes for mouse events.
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
		// Right-align dock panels separated by inset gaps.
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
	// Stack corner panels vertically with space.Gap rows between them.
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

// spotAt returns the ambient widget box at (x, y) within place, or nil if none.
func (w *widgets) spotAt(place string, x, y int) *boxSpot {
	for i := range w.boxes[place] {
		b := &w.boxes[place][i]
		if x >= b.x && x < b.x+b.w && y >= b.y && y < b.y+b.h {
			return b
		}
	}
	return nil
}

// Pointer dispatches a mouse event in place to the target or dragged widget box and reports whether the layout changed.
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

// Grabs reports whether a pointer press at (x, y) in place grabs a widget scrollbar thumb.
func (w *widgets) Grabs(place string, x, y int) bool {
	b := w.spotAt(place, x, y)
	return b != nil && b.card.boxScroll.Grabs(x-b.x, y-b.y)
}

// Hover updates scrollbar hover state across widget boxes in place and reports whether any box changed.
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
	// Include laid-out graphics count so newly ready images trigger ambient widget redraws.
	if w.kit == nil {
		return w.version
	}
	return w.version + w.kit.Env.Graphics.Laid()
}

// Animate advances spinners on loading ambient widgets and reports whether any frame changed.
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

// Awake reports whether any ambient widget is still loading and needs spinner animation frames.
func (w *widgets) Awake() bool { return slices.ContainsFunc(w.ambient, (*widgetCard).loading) }

// changed increments the ambient widget version counter.
func (w *widgets) changed() { w.version++ }

// redraw marks all open widgets for redraw after a theme or style change.
func (w *widgets) redraw() {
	for _, c := range w.ambient {
		c.redraw()
	}
	for _, c := range w.modal {
		c.redraw()
	}
	w.changed()
}
