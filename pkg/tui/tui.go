package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const again = 2 * time.Second

type Screen struct {
	ID string
	// Command overrides the default palette/keybind action ID (open.<ID>).
	Command string
	Title   string
	Short   string
	// Group is the palette section heading (a Group constant, defaulting to GroupMore); Order sorts screens within it.
	Group string
	Order int
	Slash []string
	// Aliases lists extra slash command names hidden from /help and the palette.
	Aliases []string
	Usage   string
	Keys    []string
	Actions []keys.Action
	Where   map[string]string
	// Startup opens the screen automatically once at launch.
	Startup bool
	// Suggest includes the screen in empty-workspace hints.
	Suggest bool
	Ready   func(kit *Kit) bool
	Open    func(kit *Kit, argument string) tea.Cmd
	// Follows maps setting keys to handlers invoked at startup and whenever those settings change.
	Follows map[string]func(kit *Kit, value string) tea.Cmd
	// Area registers the screen as a settings area page, routing palette, slash, and Kit.Open invocations through the settings menu.
	Area string
	// Menu opens the settings menu focused on area with argument (set only by the settings menu screen).
	Menu func(kit *Kit, area, argument string) tea.Cmd
	// Pickers maps kind names to pickers provided by this screen.
	Pickers map[string]Picker
	// Pages returns searchable settings pages for this screen area; called off the UI loop on a Still snapshot.
	Pages func(kit *Kit, profile string) []Page
	// Start runs once at launch for background initialization.
	Start func(kit *Kit) tea.Cmd
	// Values returns autocomplete offers for a slash usage placeholder; called off the UI loop on a Still snapshot.
	Values func(kit *Kit, hole string, words []string) []cards.Offer
	// Reopen recreates a saved card from the previous layout using its saved key and JSON state, or returns nil if unsupported.
	Reopen func(kit *Kit, key string, state json.RawMessage) wm.Card
}

// Page represents a searchable settings sub-page within an area.
type Page struct {
	// Title is the page title; Trail lists ancestor page titles from outermost to immediate parent.
	Title string
	Trail []string
	// About is a one-line summary of the page.
	About string
	// Words provides extra search keywords for the page.
	Words string
	// Argument is passed to Open after the profile to navigate to this page.
	Argument string
	// Keys lists setting keys on this page (a trailing dot matches any key prefix).
	Keys []string
}

// Pages collects searchable settings pages by area across all screens. Runs off the UI loop on a Still snapshot.
func (k *Kit) Pages(profile string) map[string][]Page {
	pages := map[string][]Page{}
	for _, screen := range k.screens {
		if screen.Area != "" && screen.Pages != nil {
			pages[screen.Area] = append(pages[screen.Area], screen.Pages(k, profile)...)
		}
	}
	return pages
}

// Still returns a thread-safe snapshot of the kit for background work such as Pages.
func (k *Kit) Still() *Kit {
	if k == nil {
		return nil
	}
	still := *k
	if k.Env != nil {
		env := *k.Env
		if env.WorkDir != nil {
			dir := env.WorkDir()
			env.WorkDir = func() string { return dir }
		}
		if env.Settings != nil {
			values := env.Settings()
			env.Settings = func() map[string]string { return maps.Clone(values) }
		}
		if env.Screen != nil {
			w, h := env.Screen()
			env.Screen = func() (int, int) { return w, h }
		}
		still.Env = &env
	}
	if k.shared != nil {
		// Pre-populate pickers on the UI loop so Still copies share the map.
		k.pickers()
		common := *k.shared
		common.screens = slices.Clone(k.screens)
		common.values = maps.Clone(k.values)
		common.settings = maps.Clone(k.settings)
		if k.saved != nil {
			common.saved = make(map[string][]string, len(k.saved))
			for id, chords := range k.saved {
				common.saved[id] = slices.Clone(chords)
			}
		}
		still.shared = &common
	}
	still.WM = nil
	still.mount = nil
	return &still
}

type pageSlot struct {
	pages []Page
	ready bool
	busy  bool
	wait  chan struct{}
}

// pageCache caches Pages results by screen key and tracks in-flight refreshes.
type pageCache struct {
	mu    sync.Mutex
	slots map[string]*pageSlot
}

// Remembered returns cached pages for key on this Kit and refreshes them asynchronously if idle; the first call waits for the cold read.
func (k *Kit) Remembered(key string, read func() []Page) []Page {
	if k == nil || k.shared == nil || k.shared.remembered == nil {
		return read()
	}
	return k.shared.remembered.get(key, read)
}

func (c *pageCache) get(key string, read func() []Page) []Page {
	c.mu.Lock()
	if c.slots == nil {
		c.slots = map[string]*pageSlot{}
	}
	slot := c.slots[key]
	if slot == nil {
		slot = &pageSlot{busy: true, wait: make(chan struct{})}
		c.slots[key] = slot
		c.mu.Unlock()
		return slices.Clone(c.fill(key, slot, read, true))
	}
	if slot.ready {
		known := slices.Clone(slot.pages)
		if !slot.busy {
			slot.busy = true
			go c.fill(key, slot, read, false)
		}
		c.mu.Unlock()
		return known
	}
	wait := slot.wait
	c.mu.Unlock()
	<-wait
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(slot.pages)
}

func (c *pageCache) fill(key string, slot *pageSlot, read func() []Page, cold bool) (out []Page) {
	var pages []Page
	defer func() {
		c.mu.Lock()
		slot.busy = false
		if pages != nil {
			slot.pages, slot.ready = pages, true
		} else if !slot.ready && c.slots[key] == slot {
			delete(c.slots, key)
		}
		out = slot.pages
		if cold {
			close(slot.wait)
		}
		c.mu.Unlock()
	}()
	pages = read()
	return out
}

// Shows reports whether the page covers key.
func (p Page) Shows(key string) bool {
	key = strings.ToLower(key)
	for _, each := range p.Keys {
		each = strings.ToLower(each)
		if each == key || strings.HasSuffix(each, ".") && strings.HasPrefix(key, each) {
			return true
		}
	}
	return false
}

// Area describes a settings menu section shown in the command palette.
type Area struct {
	ID, Title, Group, About string
}

// Palette section headings in display order.
const (
	GroupSessions   = "Sessions"
	GroupModels     = "Models"
	GroupAbilities  = "Abilities"
	GroupAutomation = "Automation"
	GroupSafety     = "Safety"
	GroupMedia      = "Images and video"
	GroupVoice      = "Voice"
	GroupSecrets    = "Keys and passwords"
	GroupApp        = "This app"
	GroupMore       = "More"
)

// groups defines palette section display order.
var groups = []string{GroupSessions, GroupModels, GroupAbilities, GroupAutomation, GroupSafety, GroupMedia, GroupVoice, GroupSecrets, GroupApp,
	GroupMore}

// place returns the sort index of group, defaulting to GroupMore.
func place(group string) int {
	if at := slices.Index(groups, group); at >= 0 {
		return at
	}
	return slices.Index(groups, GroupMore)
}

type Options struct {
	Style string
	Keys  map[string][]string
	// FrameRate enables the status bar FPS counter; FrameLog writes slow frames to FrameLogFile.
	FrameRate, FrameLog bool
	FrameLogFloor       time.Duration
	FrameLogFile        string
	// Mouse selects terminal mouse tracking (display.MouseAll, display.MouseClicks, or display.MouseOff).
	Mouse string
	// Settings maps followed setting keys to their initial YAML values.
	Settings map[string]string
	// Read fetches the resolved YAML value for a setting key when needed.
	Read func(key string) (string, error)
	// Shown reports whether a changed setting value is a display form (such as ${VAR} or masked) that requires re-reading via Read.
	Shown func(value string) bool
	// ShellEnv provides extra KEY=value variables for terminal panes.
	ShellEnv func() []string
	// Styles maps source names to custom theme sets.
	Styles map[string][]theme.Theme
	// Background seeds initial light/dark state (LookLight, LookDark, or empty); Remember persists updates off the UI loop.
	Background string
	Remember   func(dark bool)
	// Graphics receives terminal graphics capability reports off the UI loop when they change.
	Graphics func(report gfx.Report)
	// Own indicates the server runs in-process so replies pause while suspended.
	Own bool
	// Elsewhere indicates the server runs on a remote machine without shared filesystem access (cards.Env.Elsewhere).
	Elsewhere bool
	// Directory is the initial working directory for the window, defaulting to os.Getwd when empty.
	Directory string
	// Layout restores windows from the previous run; Keep persists layout changes off the UI loop.
	Layout *wm.Layout
	Keep   func(layout wm.Layout)
	// Carried maps card keys to live cards transferred across a reconnect from the previous window (Kit.Carry).
	// Matching keys are placed directly in Layout with their child processes still running. Unmatched cards are closed.
	Carried map[string]wm.Card
	// Presence receives the window's presence reports off the UI loop: at start, when the window gains or loses focus, and when the
	// sessions it shows change.
	Presence func(report Presence)
	// ResumeToken is the pane's OSC 7577 token claimed before any child process started. Resume returns the command that brings this
	// window back after the terminal restarts, showing session again when its ID is not empty, or nil when none can.
	ResumeToken string
	Resume      func(session Shown) []string
}

type Kit struct {
	Env     *cards.Env
	WM      *wm.Model
	History cards.History

	*shared
	// mount tracks a screen mounted as an area page inside the settings menu.
	mount *mount
}

// shared holds state shared across all Kit copies.
type shared struct {
	// opened records the current overlay screen and argument so language switches can reopen it.
	opened struct {
		screen   Screen
		argument string
		card     wm.Card
	}
	screens []Screen
	// reports collects status bar providers; restatus marks the bar dirty.
	reports   []func(status *wm.Status)
	status    wm.Status
	restatus  bool
	terminals int
	// Tracks cards transferred to the replacement window via Carry so closing this window leaves them running.
	handed map[wm.Card]bool
	// own indicates whether the server runs in-process.
	own bool
	// refuses checks whether switching profile/backend would abandon active in-process work.
	refuses func(profile, backend, then string) string
	// desk manages session window opening, cloning, and ownership.
	desk SessionDesk
	// settings stores internal kit settings for cards.
	settings map[string]string
	// areas caches settings menu sections.
	areas []Area
	// saved stores custom keybindings by action ID; values caches followed setting YAML values; read resolves masked values.
	saved  map[string][]string
	values map[string]string
	read   func(key string) (string, error)
	// shown detects display-only setting values that require re-reading via read.
	shown func(value string) bool
	// changes increments on screen or area updates to invalidate derived caches.
	changes uint64
	// indicator selects the spinner animation style.
	indicator string
	// notify configures desktop notifications; notes counts sent alerts; notifying caches the terminal notifier.
	notify    string
	notes     int
	notifying *tty.Notifier
	// picked caches screen pickers by kind, keyed by changes.
	picked struct {
		ok      bool
		changes uint64
		byKind  map[string]Picker
	}
	// looking tracks active theme preferences and detected background brightness.
	looking looking
	// background tracks terminal light/dark detection.
	background background
	// graphics stores the capability report callback and last serialized report.
	graphics struct {
		tell func(report gfx.Report)
		told string
	}
	// presence tracks input and focus for presence reports, the pane's resume record, and the server's tips.
	presence presence
	// remembered caches searchable settings pages per Kit instance.
	remembered *pageCache
	// unapplied collects shortcut refusal messages until shown in a warning toast.
	unapplied []string
	// shownDirty marks that a Sessioned card updated its session or profile in place.
	shownDirty bool
}

// mount records the hub receiving a mounted area page's first view until Open returns.
type mount struct {
	hub  *cards.Hub
	done bool
}

// Followed returns sorted setting keys followed by screens.
func Followed(screens []Screen) []string {
	var keys []string
	for _, screen := range screens {
		for key := range screen.Follows {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	slices.Sort(keys)
	return keys
}

// Changed dispatches a setting update to followers and cards, resolving display-only values via read off the UI loop.
func (k *Kit) Changed(key, value string) tea.Cmd {
	if k.read == nil || k.shown == nil || !k.shown(value) {
		return k.changed(key, value)
	}
	return Async(func() func() tea.Cmd {
		used, err := k.read(key)
		return func() tea.Cmd {
			if err != nil {
				log.Warn().Str("key", key).Err(err).Msg("Could not load the updated setting")
				return nil
			}
			return k.changed(key, used)
		}
	})
}

// changed propagates a resolved setting value if it differs from the cached value.
func (k *Kit) changed(key, value string) tea.Cmd {
	if prev, ok := k.values[key]; ok && prev == value {
		return nil
	}
	k.values[key] = value
	var cmds []tea.Cmd
	for _, screen := range k.screens {
		if follow, ok := screen.Follows[key]; ok {
			cmds = append(cmds, follow(k, value))
		}
	}
	return tea.Batch(append(cmds, func() tea.Msg { return cards.SettingChangedMsg{Key: key, Value: value} })...)
}

// Set updates an internal kit setting and notifies cards if changed.
func (k *Kit) Set(name, value string) tea.Cmd {
	if k.settings[name] == value {
		return nil
	}
	k.settings[name] = value
	return func() tea.Msg { return cards.SettingChangedMsg{Key: name, Value: value} }
}

type ThemeMsg struct {
	Name string
}

type applyMsg func() tea.Cmd

type appliedMsg struct{}

// endMsg triggers clean shutdown when the application context is canceled.
type endMsg struct{}

func Theme(name string) tea.Cmd {
	return func() tea.Msg {
		return ThemeMsg{Name: name}
	}
}

// Wear reapplies saved after custom theme sources reload, falling back to the current or default theme if missing.
func (k *Kit) Wear(saved string) tea.Cmd {
	saved = k.as(saved)
	if _, kit := theme.Named(saved); kit {
		return nil
	}
	if _, known := k.Env.Styles.Named(saved); known {
		return Theme(saved)
	}
	if _, known := k.Env.Styles.Named(k.Env.Theme.Name); known {
		return nil
	}
	return Theme(stylefile.DefaultName)
}

// Async runs work off the UI loop and applies any returned UI command with a redraw; returning nil skips the redraw.
func Async(work func() func() tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		apply := work()
		if apply == nil {
			return nil
		}
		return applyMsg(apply)
	}
}

func (k *Kit) Apply(apply func() tea.Cmd) {
	k.Env.Send(applyMsg(apply))
}

// applyToMsg dispatches work from AsyncTo and ApplyTo for a single target card.
type applyToMsg struct {
	card  wm.Card
	apply func() tea.Cmd
}

// AsyncTo runs work off the UI loop and redraws only card when the returned command runs.
func AsyncTo(card wm.Card, work func() func() tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		apply := work()
		switch {
		case apply == nil:
			return nil
		case card == nil:
			return applyMsg(apply)
		}
		return applyToMsg{card: card, apply: apply}
	}
}

// rereadMsg carries a Reread comparison callback for a target card.
type rereadMsg struct {
	card wm.Card
	take func() bool
}

// Reread runs work off the UI loop and redraws card only if the returned check reports changes on the UI loop.
func Reread(card wm.Card, work func() func() bool) tea.Cmd {
	return func() tea.Msg {
		take := work()
		if take == nil {
			return nil
		}
		return rereadMsg{card: card, take: take}
	}
}

// behindMsg runs a command on the UI loop without triggering a redraw.
type behindMsg func() tea.Cmd

// Behind runs work off the UI loop and executes the returned callback on the UI loop without a redraw.
func Behind(work func() func() tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		apply := work()
		if apply == nil {
			return nil
		}
		return behindMsg(apply)
	}
}

// After waits for wait (unless ctx is canceled) and runs next on the UI loop without a redraw.
func After(ctx context.Context, wait time.Duration, next func() tea.Cmd) tea.Cmd {
	return Behind(func() func() tea.Cmd {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return next
		}
	})
}

// ApplyBehind schedules apply on the UI loop without triggering a redraw.
func (k *Kit) ApplyBehind(apply func() tea.Cmd) {
	k.Env.Send(behindMsg(apply))
}

// ApplyTo runs apply on the UI loop and redraws only card.
func (k *Kit) ApplyTo(card wm.Card, apply func() tea.Cmd) {
	if card == nil {
		k.Apply(apply)
		return
	}
	k.Env.Send(applyToMsg{card: card, apply: apply})
}

// While returns a context getter scoped to hub's lifetime, canceling in-flight reads when hub closes.
func (k *Kit) While(hub *cards.Hub) func() context.Context {
	var ctx context.Context
	var stop context.CancelFunc
	hub.OnClose(func() tea.Cmd {
		if stop != nil {
			stop()
			ctx, stop = nil, nil
		}
		return nil
	})
	return func() context.Context {
		if ctx == nil {
			ctx, stop = context.WithCancel(k.Env.Ctx)
		}
		return ctx
	}
}

// Hub creates a dialog hub rooted at root.
func (k *Kit) Hub(key string, root wm.Card) *cards.Hub {
	return cards.NewHub(k.Env, key, root, k.WM.Size)
}

// Show mounts root into an active area mount if open, otherwise displays it in an overlay hub.
func (k *Kit) Show(key string, root wm.Card) (*cards.Hub, tea.Cmd) {
	hub := k.Hub(key, root)
	if k.mount != nil && !k.mount.done && k.mount.hub == nil {
		k.mount.hub = hub
		return hub, nil
	}
	return hub, k.WM.ShowOverlay(hub)
}

// Mount opens the screen matching area and returns its hub and command, or false if none matches.
func (k *Kit) Mount(area, argument string) (*cards.Hub, tea.Cmd, bool) {
	for _, screen := range k.screens {
		if screen.Area != area || area == "" {
			continue
		}
		// Scope the mount target on k itself rather than copying Kit, so screens and setting followers keep canonical Kit identity.
		prev := k.mount
		active := &mount{}
		k.mount = active
		defer func() {
			active.done = true
			k.mount = prev
		}()
		cmd := screen.Open(k, argument)
		return active.hub, cmd, true
	}
	return nil, nil, false
}

// Areas updates the settings menu areas shown in the command palette.
func (k *Kit) Areas(areas []Area) {
	if k == nil || k.shared == nil {
		return
	}
	k.areas = slices.Clone(areas)
	k.changes++
}

// menu returns the settings menu screen, if registered.
func (k *Kit) menu() (Screen, bool) {
	if k == nil || k.shared == nil {
		return Screen{}, false
	}
	for _, screen := range k.screens {
		if screen.Menu != nil {
			return screen, true
		}
	}
	return Screen{}, false
}

func (k *Kit) Screens() []Screen {
	if k == nil || k.shared == nil {
		return nil
	}
	return slices.Clone(k.screens)
}

// Changes returns the monotonic count of screen and area updates for cache invalidation.
func (k *Kit) Changes() uint64 {
	if k == nil || k.shared == nil {
		return 0
	}
	return k.changes
}

// Add registers or replaces screens at runtime, restoring parked keybindings, applying saved bindings, and starting followers.
func (k *Kit) Add(screens ...Screen) (tea.Cmd, error) {
	var cmds []tea.Cmd
	var errs []error
	for _, screen := range screens {
		// Preserve parked custom bindings from a prior Drop over initial startup bindings.
		parked := k.Env.Keys.Parked()
		ids, err := k.ready(screen)
		if err != nil {
			errs = append(errs, fmt.Errorf("skipped screen %s: %w", screen.ID, err))
			continue
		}
		for _, id := range ids {
			if _, back := parked[id]; back {
				continue
			}
			if chords, ok := k.saved[id]; ok {
				if err := k.Env.Keys.Set(id, chords); err != nil {
					log.Warn().Str("action", id).Err(err).Msg("Failed to apply saved shortcut")
					k.noteUnapplied(id, err.Error())
				}
			}
		}
		if at := slices.IndexFunc(k.screens, func(s Screen) bool { return s.ID == screen.ID }); at >= 0 {
			k.screens[at] = screen
		} else {
			k.screens = append(k.screens, screen)
		}
		cmds = append(cmds, k.follow(screen))
		if screen.Start != nil {
			cmds = append(cmds, screen.Start(k))
		}
	}
	if warn := k.warnUnapplied(); warn != nil {
		cmds = append(cmds, warn)
	}
	k.changes++
	k.suggest()
	return tea.Batch(cmds...), errors.Join(errs...)
}

// Drop removes runtime screens matching prefix along with their exclusive keymap actions.
func (k *Kit) Drop(prefix string) {
	if prefix == "" {
		return
	}
	var gone []Screen
	k.screens = slices.DeleteFunc(k.screens, func(s Screen) bool {
		if strings.HasPrefix(s.ID, prefix) {
			gone = append(gone, s)
			return true
		}
		return false
	})
	kept := map[string]bool{}
	for _, screen := range k.screens {
		for _, id := range actionsOf(screen) {
			kept[id] = true
		}
	}
	for _, screen := range gone {
		for _, id := range actionsOf(screen) {
			if !kept[id] {
				k.Env.Keys.Remove(id)
			}
		}
	}
	k.changes++
	k.suggest()
}

// actionsOf returns all keymap action IDs registered by screen.
func actionsOf(screen Screen) []string {
	var ids []string
	if screen.Title != "" {
		ids = append(ids, commandOf(screen))
	}
	for _, action := range screen.Actions {
		ids = append(ids, action.ID)
	}
	return ids
}

// ready registers screen's contexts, open action, and custom actions in the keymap.
func (k *Kit) ready(screen Screen) ([]string, error) {
	for context, where := range screen.Where {
		if keys.ContextDoc(context) != "" {
			continue
		}
		if err := keys.AddContext(context, where); err != nil {
			return nil, err
		}
	}
	var left []keys.Refusal
	if screen.Title != "" {
		left = k.Env.Keys.Register(keys.Action{ID: commandOf(screen), Context: keys.Global, Label: screen.Title, Doc: screen.Short, Default: screen.Keys})
	}
	for _, action := range screen.Actions {
		left = append(left, k.Env.Keys.Register(action)...)
	}
	// Log and record default key conflicts instead of failing registration.
	for _, refused := range left {
		log.Warn().Str("screen", screen.ID).Str("action", refused.Action).Str("key", keys.Format(refused.Chord)).Str("why", refused.Why).
			Msg("Failed to apply default screen shortcut")
		k.noteUnapplied(refused.Action, refused.Why)
	}
	return actionsOf(screen), nil
}

// noteUnapplied records an unapplied shortcut reason for display in a warning toast.
func (k *Kit) noteUnapplied(id, why string) {
	if k == nil || k.shared == nil {
		return
	}
	why = strings.TrimPrefix(strings.TrimSpace(why), "keys: ")
	if why == "" {
		return
	}
	label := id
	if action, ok := k.Env.Keys.Action(id); ok && action.LabelText() != "" {
		label = action.LabelText()
	}
	k.unapplied = append(k.unapplied, lang.T("%s: %s", label, strings.TrimSuffix(why, ".")+"."))
}

// warnUnapplied returns a single warning toast for recorded unapplied shortcuts and clears the list.
func (k *Kit) warnUnapplied() tea.Cmd {
	if k == nil || k.shared == nil || len(k.unapplied) == 0 {
		return nil
	}
	msg := lang.T("Some shortcuts were not applied. %s", strings.Join(k.unapplied, " "))
	k.unapplied = nil
	return k.WM.Toast(msg, wm.Warn, wm.DefaultToastTTL)
}

// follow initializes each followed setting from cache or reads it off the UI loop.
func (k *Kit) follow(screen Screen) tea.Cmd {
	var cmds []tea.Cmd
	for key, follow := range screen.Follows {
		if value, ok := k.values[key]; ok {
			cmds = append(cmds, follow(k, value))
			continue
		}
		if k.read == nil {
			continue
		}
		cmds = append(cmds, Async(func() func() tea.Cmd {
			value, err := k.read(key)
			return func() tea.Cmd {
				if err != nil {
					log.Warn().Str("key", key).Err(err).Msg("Failed to load screen setting")
					return nil
				}
				k.values[key] = value
				return follow(k, value)
			}
		}))
	}
	return tea.Batch(cmds...)
}

// suggest updates empty-workspace hints from screens marked Suggest.
func (k *Kit) suggest() {
	var suggested []string
	for _, screen := range k.screens {
		if screen.Suggest && screen.Title != "" {
			suggested = append(suggested, commandOf(screen))
		}
	}
	k.WM.SetEmptyHints(append(suggested, "palette", keys.LeaderID)...)
}

func (k *Kit) Open(id, argument string) tea.Cmd {
	for _, screen := range k.screens {
		if screen.ID == id {
			return k.open(screen, argument)
		}
	}
	return nil
}

// open launches screen (routing area screens through the settings menu if available) and remembers it for language changes.
func (k *Kit) open(screen Screen, argument string) tea.Cmd {
	var cmd tea.Cmd
	if menu, ok := k.menu(); ok && screen.Area != "" {
		cmd = menu.Menu(k, screen.Area, argument)
	} else {
		cmd = screen.Open(k, argument)
	}
	k.opened.screen, k.opened.argument, k.opened.card = screen, argument, k.WM.Overlay()
	return cmd
}

func (k *Kit) Slash(line string) (tea.Cmd, bool) {
	word, argument, _ := strings.Cut(strings.TrimSpace(line), " ")
	name, ok := strings.CutPrefix(word, "/")
	if !ok || name == "" {
		return nil, false
	}
	for _, screen := range k.screens {
		if (slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)) && (screen.Ready == nil || screen.Ready(k)) {
			return k.open(screen, strings.TrimSpace(argument)), true
		}
	}
	return nil, false
}

// Picker returns the registered picker for the kind in picks, caching lookups per screen revision.
func (k *Kit) Picker(picks string) (Picker, bool) {
	kind, _ := PickOf(picks)
	if kind == "" {
		return Picker{}, false
	}
	picker, ok := k.pickers()[kind]
	return picker, ok
}

// pickers caches registered pickers by kind, keeping the first screen's picker for each kind.
func (k *Kit) pickers() map[string]Picker {
	if !k.picked.ok || k.picked.changes != k.changes {
		byKind := map[string]Picker{}
		for _, screen := range k.screens {
			for name, picker := range screen.Pickers {
				if _, held := byKind[name]; !held && picker.Open != nil {
					byKind[name] = picker
				}
			}
		}
		k.picked.ok, k.picked.changes, k.picked.byKind = true, k.changes, byKind
	}
	return k.picked.byKind
}

// Choose opens the picker for picks over hub, defaulting ask.Of to the picks suffix.
func (k *Kit) Choose(hub *cards.Hub, picks string, ask Ask) (tea.Cmd, bool) {
	picker, ok := k.Picker(picks)
	if !ok {
		return nil, false
	}
	if ask.Of == "" {
		_, ask.Of = PickOf(picks)
	}
	return picker.Open(k, hub, ask), true
}

// PickOf splits a picks string (kind:argument) into kind and optional filter argument.
func PickOf(picks string) (kind, of string) {
	kind, of, _ = strings.Cut(picks, ":")
	return kind, of
}

func (k *Kit) Terminal() *cards.Terminal {
	k.terminals++
	return cards.NewTerminal(k.Env, k.terminals, k.Env.WorkDir())
}

// Carry returns open cards (terminal panes with running shells) keyed by card key to transfer to a replacement
// window on reconnect. Closing this window leaves them running for Options.Carried. Must be called on the UI loop
// alongside capturing the layout.
func (k *Kit) Carry() map[string]wm.Card {
	carried := map[string]wm.Card{}
	k.handed = map[wm.Card]bool{}
	for _, card := range k.WM.Cards() {
		if pane, ok := card.(*cards.Terminal); ok && pane.Carries() {
			carried[pane.Key()], k.handed[card] = card, true
		}
	}
	return carried
}

// Discard tells each of the carried cards, which no window took, that the window ended, so a shell one of them runs is closed.
func Discard(carried map[string]wm.Card) {
	for _, card := range carried {
		card.Update(wm.EndedMsg{})
	}
}

// TerminalCommand creates a terminal card that runs line in a shell and closes on exit.
func (k *Kit) TerminalCommand(line string) *cards.Terminal {
	k.terminals++
	return cards.NewTerminalCommand(k.Env, k.terminals, k.Env.WorkDir(), line)
}

// TerminalProgram creates a terminal card that executes argv directly in the working directory and calls done on exit.
func (k *Kit) TerminalProgram(argv []string, done func(cards.TerminalEnd) tea.Cmd) *cards.Terminal {
	k.terminals++
	t := cards.NewTerminalArgv(k.Env, k.terminals, k.Env.WorkDir(), argv)
	t.OnEnd = done
	return t
}

// Move changes the working directory for terminal views and new sessions without changing the process cwd.
func (k *Kit) Move(folder string) error {
	folder = strings.TrimSpace(folder)
	if folder != "" && !filepath.IsAbs(folder) {
		if k.Env != nil && k.Env.WorkDir != nil {
			if base := k.Env.WorkDir(); base != "" {
				folder = filepath.Join(base, folder)
			}
		}
		if !filepath.IsAbs(folder) {
			if resolved, err := filepath.Abs(folder); err == nil {
				folder = resolved
			}
		}
	}
	if folder != "" {
		folder = filepath.Clean(folder)
	}
	info, err := os.Stat(folder)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return lang.Errorf("%s does not exist.", folder)
		case errors.Is(err, fs.ErrPermission):
			return lang.Errorf("You do not have permission to open %s.", folder)
		default:
			return lang.Errorf("%s could not be opened.", folder)
		}
	}
	if !info.IsDir() {
		return errors.New(folder + " is not a directory.")
	}
	k.Env.WorkDir = func() string { return folder }
	k.Env.ProjectDir, k.Env.Root = folder, folder
	k.presence.folder = folder
	if k.Env.Send != nil {
		k.ApplyBehind(func() tea.Cmd {
			return tea.Batch(k.reportPresence(true), k.syncResume(false))
		})
	}
	return nil
}

// Report registers a status bar provider and requests a bar refresh.
func (k *Kit) Report(report func(status *wm.Status)) {
	k.reports = append(k.reports, report)
	k.Restatus()
}

// Restatus marks the status bar dirty so providers run on the next frame.
func (k *Kit) Restatus() {
	k.restatus = true
	k.WM.BarChanged()
}

// Owner describes the process owning a session.
type Owner struct {
	Process, Purpose, Host string
	Pid                    int32
	Here                   bool
}

// SessionDesk provides session window operations across screens.
type SessionDesk interface {
	// Open opens or focuses the session window for profile (or the active profile when empty).
	Open(profile, id string) tea.Cmd
	// Clone duplicates the session into a new session window.
	Clone(profile, id string) tea.Cmd
	// RunBy returns a warning line when the session is owned by another process, or empty string if writable.
	RunBy(id string, owner *Owner) string
	// Runner returns a short owner label for list columns.
	Runner(id string, owner *Owner) string
	// HeldElsewhere reports whether another terminal owns the session.
	HeldElsewhere(id string) bool
	// Watch registers a callback invoked on the UI loop when the server's session list changes.
	Watch(tell func() tea.Cmd) func()
	// Version returns a monotonic counter incremented on session or window state changes.
	Version() uint64
	// Name returns the display title for a session from title, first message, and window state.
	Name(id, title, first string) string
}

// SetSessionDesk sets the session window service.
func (k *Kit) SetSessionDesk(desk SessionDesk) { k.desk = desk }

// OpenSession opens or focuses the session window via SessionDesk.
func (k *Kit) OpenSession(profile, id string) tea.Cmd {
	if k.desk == nil || id == "" {
		return nil
	}
	return k.desk.Open(profile, id)
}

// CloneSession clones a session into a new window via SessionDesk.
func (k *Kit) CloneSession(profile, id string) tea.Cmd {
	if k.desk == nil || id == "" {
		return nil
	}
	return k.desk.Clone(profile, id)
}

// RunBy returns an ownership warning line for a writable check, or empty string.
func (k *Kit) RunBy(id string, owner *Owner) string {
	if k.desk == nil || id == "" {
		return ""
	}
	return k.desk.RunBy(id, owner)
}

// Runner returns a short owner label for list columns.
func (k *Kit) Runner(id string, owner *Owner) string {
	if k.desk == nil || id == "" {
		return ""
	}
	return k.desk.Runner(id, owner)
}

// OwnServer reports whether the session server runs in-process.
func (k *Kit) OwnServer() bool { return k.shared != nil && k.own }

// SetRefusing sets the callback that checks whether switching profiles/backends would abandon active work.
func (k *Kit) SetRefusing(refuses func(profile, backend, then string) string) { k.refuses = refuses }

// Refuses checks whether switching to profile/backend would abandon active work, returning a reason ending with "then <next>" or empty.
func (k *Kit) Refuses(profile, backend, then string) string {
	if k.shared == nil || k.refuses == nil {
		return ""
	}
	return k.refuses(profile, backend, then)
}

// SessionName returns the display title for a session via SessionDesk, or title if unset.
func (k *Kit) SessionName(id, title, first string) string {
	if k.desk == nil {
		return title
	}
	return k.desk.Name(id, title, first)
}

// HeldElsewhere reports whether another terminal owns the session.
func (k *Kit) HeldElsewhere(id string) bool {
	return k.desk != nil && id != "" && k.desk.HeldElsewhere(id)
}

// WatchSessions registers a callback for session list changes via SessionDesk.
func (k *Kit) WatchSessions(tell func() tea.Cmd) func() {
	if k.desk == nil {
		return func() {}
	}
	return k.desk.Watch(tell)
}

// SessionsVersion returns the monotonic session/window change counter.
func (k *Kit) SessionsVersion() uint64 {
	if k.desk == nil {
		return 0
	}
	return k.desk.Version()
}

func (k *Kit) Focused() wm.Card {
	focused := k.WM.Focused()
	if tabs, ok := focused.(*wm.Tabs); ok {
		focused, _ = tabs.Active()
	}
	return focused
}

// Sessioned is implemented by cards displaying an agent session.
type Sessioned interface {
	// Session returns the displayed session ID, or empty string if unassigned.
	Session() string
	// Profile returns the profile associated with the displayed session.
	Profile() string
}

// Sessions returns unique session IDs open across all workspaces, with the focused session first.
func (k *Kit) Sessions() []string {
	var out []string
	for _, shown := range k.Shown() {
		out = append(out, shown.ID)
	}
	return out
}

// Reshown marks the open session list dirty so keepLayout syncs presence and the resume record.
func (k *Kit) Reshown() {
	if k == nil || k.shared == nil {
		return
	}
	k.shownDirty = true
}

// Shown pairs an open session ID with its profile.
type Shown struct{ ID, Profile string }

// Shown returns unique open sessions and their profiles across all workspaces, focused first.
func (k *Kit) Shown() []Shown {
	var out []Shown
	add := func(card wm.Card) {
		if shown, ok := card.(Sessioned); ok && shown.Session() != "" &&
			!slices.ContainsFunc(out, func(s Shown) bool { return s.ID == shown.Session() }) {
			out = append(out, Shown{ID: shown.Session(), Profile: shown.Profile()})
		}
	}
	add(k.Focused())
	for _, space := range k.WM.Workspaces() {
		for _, card := range space.Cards() {
			if tabs, ok := card.(*wm.Tabs); ok {
				for _, tab := range tabs.Cards() {
					add(tab)
				}
				continue
			}
			add(card)
		}
	}
	return out
}

type history struct {
	mu      sync.Mutex
	entries []cards.Entry
}

func (h *history) Entries() []cards.Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.entries)
}

// historyKept caps stored prompt history entries.
const historyKept = 1000

func (h *history) Add(entry cards.Entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = append(slices.DeleteFunc(h.entries, func(e cards.Entry) bool { return e.Text == entry.Text }), entry)
	if over := len(h.entries) - historyKept; over > 0 {
		// Clone into a new slice to release dropped entry memory.
		h.entries = slices.Clone(h.entries[over:])
	}
}

// Window hosts the TUI model and manages its terminal lifecycle.
type Window struct {
	model   *model
	options Options
}

// New constructs a Window with the configured screens, keybindings, and initial followed settings.
func New(ctx context.Context, screens []Screen, options Options) (*Window, error) {
	m, err := newModel(ctx, screens, options)
	if err != nil {
		// Close carried cards since this window failed to start.
		Discard(options.Carried)
		return nil, err
	}
	return &Window{model: m, options: options}, nil
}

// Run creates and runs a Window until the user quits or ctx cancels.
func Run(ctx context.Context, screens []Screen, options Options) error {
	window, err := New(ctx, screens, options)
	if err != nil {
		return err
	}
	return window.Run()
}

// Run executes the TUI program on the terminal until quit or context cancellation.
func (w *Window) Run() error {
	m, options, ctx := w.model, w.options, w.model.kit.Env.Ctx
	program := tty.NewProgram(context.WithoutCancel(ctx), m)
	stopOutbox := m.outbox.attach(program.Send)
	defer stopOutbox()
	// Write pending image sequences ahead of frames and notify when decoded.
	m.kit.Env.Graphics.Writing(program, program.Send)
	// Attach placed images per frame and delete terminal images on exit.
	m.pictures.hand = program.Pictures
	program.OnRelease(m.kit.Env.Graphics.Forget, m.kit.Env.Graphics.Wipe)
	// Clean up shared memory image segments on exit.
	defer gfx.Sweep()
	frames := newMeter(options)
	defer frames.close()
	m.frames = frames
	if timed := frames.listener(); timed != nil {
		program.OnFrame(timed)
	}
	if frames != nil && frames.shown {
		m.kit.WM.SetReadout(frames.readout)
	}
	// Log panics with stack traces before Bubble Tea restores the terminal.
	program.OnPanic(func(value any) {
		log.Error().Str("panic", fmt.Sprint(value)).Str("stack", string(debug.Stack())).Msg("The icebath terminal crashed")
	})
	// Emit resume instructions when suspended by an external signal.
	program.SuspendLine(m.suspended)
	frames.start(program.Send)
	defer context.AfterFunc(ctx, func() { program.Send(endMsg{}) })()
	_, err := program.Run()
	return m.finish(ctx, err, options.Keep)
}

// finish settles what running the window came to, given what the program returned, and saves the layout.
//
// Normal exits (user quit, signal, lost terminal, or reconnect via m.ended) and context cancellations (uninstall,
// SIGTERM, SIGHUP, or server switch) return nil so callers inspect context.Cause directly. Terminal errors during
// shutdown (such as writing to a closed terminal) are logged rather than returned. Program errors are returned only
// if the terminal failed to open or crashed before ending.
//
// Because the window manager layout is independent of terminal I/O, it is saved on any clean end once initial layout
// restoration completed regardless of terminal exit errors. Crashed windows are not saved because their state may be corrupt.
func (m *model) finish(ctx context.Context, err error, keep func(layout wm.Layout)) error {
	if m.ended && m.kept == nil && keep != nil {
		keep(m.kit.WM.Layout())
	}
	// Close any carried cards that were never placed because layout restoration did not run.
	Discard(m.carried)
	m.carried = nil
	if !m.ended && ctx.Err() == nil {
		return err
	}
	if err != nil {
		log.Warn().Err(err).Msg("The terminal reported an error while the window closed")
	}
	return nil
}

// outbox buffers messages in FIFO order and drains them serially into the attached program sender.
type outbox struct {
	mu      sync.Mutex
	cond    *sync.Cond
	closed  bool
	pending []tea.Msg
}

// put appends msg to the FIFO queue and wakes any attached drain worker.
func (o *outbox) put(msg tea.Msg) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if o.cond == nil {
		o.cond = sync.NewCond(&o.mu)
	}
	o.pending = append(o.pending, msg)
	o.cond.Signal()
	o.mu.Unlock()
}

// attach starts a serialized FIFO drain worker forwarding messages to send until the returned stop function runs.
func (o *outbox) attach(send func(tea.Msg)) func() {
	o.mu.Lock()
	if o.cond == nil {
		o.cond = sync.NewCond(&o.mu)
	}
	o.closed = false
	o.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			o.mu.Lock()
			for len(o.pending) == 0 && !o.closed {
				o.cond.Wait()
			}
			if len(o.pending) == 0 && o.closed {
				o.mu.Unlock()
				return
			}
			batch := slices.Clone(o.pending)
			clear(o.pending)
			o.pending = o.pending[:0]
			o.mu.Unlock()
			for _, msg := range batch {
				send(msg)
			}
		}
	}()
	return func() {
		o.mu.Lock()
		o.closed = true
		o.cond.Broadcast()
		o.mu.Unlock()
		<-done
	}
}

type model struct {
	kit         *Kit
	outbox      outbox
	spaces      int
	interrupted time.Time
	ended       bool
	// kept holds the saved layout to restore at startup, then cleared.
	kept *wm.Layout
	// carried stores cards transferred from the previous window until the saved layout places them, then clears.
	carried map[string]wm.Card
	// keep persists layout changes; keeping indicates a pending debounced save.
	keep    func(layout wm.Layout)
	keeping bool
	// present reports whether presence reports or the resume record follow the shown sessions, so window changes are watched even
	// without layout persistence.
	present bool
	// followed batches startup setting-follower commands.
	followed tea.Cmd
	// frames drives the optional FPS readout and frame log.
	frames *meter
	// pictures tracks placed terminal images per frame.
	pictures *stage
	// listed caches palette commands keyed by changes.
	listed struct {
		ok       bool
		changes  uint64
		commands []wm.Command
	}
}

func newModel(ctx context.Context, screens []Screen, options Options) (*model, error) {
	directory := options.Directory
	if directory == "" {
		var err error
		directory, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	bindings := keys.Default()
	cards.RegisterHubKeys(bindings)
	if err := registerJobKeys(bindings); err != nil {
		return nil, err
	}
	if err := registerFlowKeys(bindings); err != nil {
		return nil, err
	}
	// Apply initial style sources in sorted order so they take precedence over later sources.
	styles := theme.NewSet()
	for _, source := range slices.Sorted(maps.Keys(options.Styles)) {
		styles.Replace(source, options.Styles[source])
	}
	look, known := styles.Named(options.Style)
	if !known {
		look, _ = theme.Named(stylefile.DefaultName)
	}
	values := maps.Clone(options.Settings)
	if values == nil {
		values = map[string]string{}
	}
	m := &model{kept: options.Layout, carried: options.Carried, keep: options.Keep, present: options.Presence != nil || options.Resume != nil, kit: &Kit{
		shared: &shared{screens: screens, settings: map[string]string{}, saved: maps.Clone(options.Keys), values: values,
			read: options.Read, shown: options.Shown, own: options.Own, remembered: &pageCache{}},
		History: new(history),
		Env: &cards.Env{
			Theme:      look,
			Keys:       bindings,
			Ctx:        ctx,
			WorkDir:    func() string { return directory },
			ProjectDir: directory,
			Root:       directory,
			ShellEnv:   options.ShellEnv,
			Styles:     styles,
			Graphics:   gfx.New(),
			Elsewhere:  options.Elsewhere,
		},
		WM: wm.New(wm.WithTheme(look), wm.WithKeys(bindings), wm.WithWindowTitle("icebath"), wm.WithMouse(options.Mouse)),
	}}
	m.kit.WM.SetDirect(true)
	m.kit.Env.Send = m.outbox.put
	m.kit.Env.Settings = func() map[string]string { return maps.Clone(m.kit.settings) }
	m.kit.Env.Screen = m.kit.WM.Size
	// Seed initial background brightness from the cached value until the terminal replies.
	m.kit.background.before, m.kit.background.remember = options.Background, options.Remember
	if options.Background == LookLight || options.Background == LookDark {
		m.kit.looking.told, m.kit.looking.dark = true, options.Background == LookDark
	}
	m.pictures = &stage{kit: m.kit}
	m.kit.graphics.tell = options.Graphics
	m.kit.presence = presence{tell: options.Presence, input: time.Now(), focused: true, resumer: tty.NewResumer(options.ResumeToken),
		resume: options.Resume, folder: directory}
	lang.InstallKeys(bindings.Display)
	for _, screen := range screens {
		if _, err := m.kit.ready(screen); err != nil {
			return nil, err
		}
	}
	// Defer bindings for actions not yet registered until Add registers their screen.
	for _, id := range slices.Sorted(maps.Keys(options.Keys)) {
		chords := options.Keys[id]
		if _, known := bindings.Action(id); !known {
			continue
		}
		if err := bindings.Set(id, chords); err != nil {
			log.Warn().Str("action", id).Err(err).Msg("Failed to apply saved shortcut")
			m.kit.noteUnapplied(id, err.Error())
		}
	}
	var follows []tea.Cmd
	for _, screen := range screens {
		follows = append(follows, m.kit.follow(screen))
	}
	m.followed = tea.Batch(follows...)
	m.kit.WM.SetCommandSource(m.commands)
	m.kit.suggest()
	// Refresh status bar providers only when Restatus has been called.
	m.kit.status.Cards = map[wm.Card]wm.Signal{}
	m.kit.WM.SetBar(func() wm.Status {
		if m.kit.restatus {
			m.kit.restatus = false
			clear(m.kit.status.Cards)
			m.kit.status.Notice, m.kit.status.Dials = wm.Notice{}, m.kit.status.Dials[:0]
			m.kit.status.Sessions, m.kit.status.Hidden, m.kit.status.Open, m.kit.status.More = nil, 0, nil, ""
			for _, report := range m.kit.reports {
				report(&m.kit.status)
			}
		}
		return m.kit.status
	})
	return m, nil
}

// Init starts screens, initial settings, and the terminal color/graphics probes.
func (m *model) Init() tea.Cmd {
	init := m.kit.WM.Init()
	space := m.space()
	startup := m.startup()
	if m.kit.shared != nil {
		m.kit.shownDirty = false
	}
	return tea.Batch(init, m.followed, space, startup, m.kit.warnUnapplied(), m.kit.askLook(), m.kit.Env.Graphics.Probe(),
		m.kit.reportPresence(true), m.kit.syncResume(false))
}

// layoutRest debounces layout saves after window changes.
const layoutRest = 500 * time.Millisecond

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := m.update(msg)
	return m, tea.Batch(cmd, m.keepLayout())
}

// keepLayout debounces layout persistence off the UI loop, and after windows or shown sessions change reports the shown sessions to
// the server and to the terminal's resume record.
func (m *model) keepLayout() tea.Cmd {
	if m.keep == nil && !m.present || m.keeping || m.ended {
		return nil
	}
	reshown := m.kit.shared != nil && m.kit.shownDirty
	if !m.kit.WM.Reshaped() && !reshown {
		return nil
	}
	if m.kit.shared != nil {
		m.kit.shownDirty = false
	}
	m.keeping = true
	return After(m.kit.Env.Ctx, layoutRest, func() tea.Cmd {
		m.keeping = false
		if m.ended {
			return nil
		}
		m.kit.WM.Reshaped()
		if m.kit.shared != nil {
			m.kit.shownDirty = false
		}
		shown := tea.Batch(m.kit.reshown(), m.kit.syncResume(false))
		if m.keep == nil {
			return shown
		}
		layout, keep := m.kit.WM.Layout(), m.keep
		return tea.Batch(shown, Behind(func() func() tea.Cmd {
			keep(layout)
			return nil
		}))
	})
}

func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, own := msg.(readoutMsg); own {
		// Redraw only so the FPS readout updates without stirring the meter.
		m.kit.WM.Redraw()
		return m, nil
	}
	m.frames.stir()
	switch typed := msg.(type) {
	case tea.PasteMsg:
		// Remove bracketed paste markers and corruption that leaked into the paste before any card sees it.
		typed.Content = pasted.Sanitize(typed.Content)
		msg = typed
		m.kit.presence.touched()
	case tea.KeyPressMsg, tea.MouseClickMsg, tea.MouseWheelMsg:
		m.kit.presence.touched()
	}
	switch msg := msg.(type) {
	case tty.TerminateMsg, tty.GoneMsg, endMsg:
		return m, m.leave()
	case tty.SuspendRefusedMsg:
		// Notify the user when job control is unavailable to suspend.
		return m, m.kit.WM.Toast(suspendRefused(), wm.Warn, wm.DefaultToastTTL)
	case tea.ResumeMsg:
		// Re-query terminal background after resume in case the color scheme changed, and report the resume command again in case
		// the terminal lost it meanwhile.
		_, cmd := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, m.kit.askLook(), m.kit.syncResume(true))
	case uv.KittyGraphicsEvent, uv.CellSizeEvent, uv.PixelSizeEvent, uv.PrimaryDeviceAttributesEvent, uv.UnknownCsiEvent:
		// Repaint cards when terminal graphics capabilities change.
		if m.kit.Env.Graphics.Update(msg) {
			cards.Stir()
			m.kit.WM.Repaint()
		}
		m.kit.toldGraphics()
		return m, nil
	case gfx.ReadyMsg:
		// Repaint cards when async image layouts finish or the graphics mode changes.
		cards.Stir()
		m.kit.WM.Repaint()
		m.kit.toldGraphics()
		return m, nil
	case cards.ShedMsg:
		// Release terminal image memory when cards shed resources.
		m.kit.Env.Graphics.Shed(msg.All)
	case tty.ColorAnswerMsg:
		// Raw color query response from the terminal.
		return m, m.kit.colorAnswer(msg)
	case tea.BackgroundColorMsg:
		// Fallback color message when the terminal parser strips the raw reply.
		return m, m.kit.answered(msg.Color, false)
	case tea.ForegroundColorMsg:
		return m, m.kit.answered(msg.Color, true)
	case uv.DarkColorSchemeEvent:
		// Terminal color scheme change notification.
		return m, m.kit.reported(true)
	case uv.LightColorSchemeEvent:
		return m, m.kit.reported(false)
	case tea.FocusMsg:
		// Re-query terminal background on focus in case the OS theme switched.
		_, cmd := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, m.kit.askLook(), m.kit.focus(true))
	case tea.BlurMsg:
		_, cmd := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, m.kit.focus(false))
	case tea.WindowSizeMsg:
		m.kit.Env.Graphics.Update(msg)
		cmd := m.kit.Env.Graphics.Measure()
		_, repaint := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, repaint)
	case ThemeMsg:
		if look, known := m.kit.Env.Styles.Named(msg.Name); known {
			look = indicated(look, m.kit.indicator)
			m.kit.Env.Theme = look
			m.kit.WM.SetTheme(look)
		}
	case LanguageMsg:
		return m, m.kit.speak(msg.Language)
	case applyMsg:
		var cmd tea.Cmd
		if msg != nil {
			cmd = msg()
		}
		_, repaint := m.kit.WM.Update(appliedMsg{})
		return m, tea.Batch(cmd, repaint)
	case behindMsg:
		// Skip WM update because no visible content changed.
		return m, msg()
	case applyToMsg:
		cmd := msg.apply()
		// Mark cards dirty and redraw only the target card.
		cards.Stir()
		return m, tea.Batch(cmd, m.kit.WM.Touch(msg.card))
	case rereadMsg:
		// Redraw the target card only when the comparison reports visible changes.
		if !msg.take() {
			return m, nil
		}
		cards.Stir()
		return m, m.kit.WM.Touch(msg.card)
	}
	_, cmd := m.kit.WM.Update(msg)
	return m, cmd
}

func (m *model) View() tea.View {
	view := m.kit.WM.View()
	// Scan composed lines for placed images.
	m.pictures.frame(m.kit.WM.Composed())
	return view
}

// DirectLines passes the composed ultraviolet cell grid to tty.Program without ANSI text serialization.
func (m *model) DirectLines() ([]uv.Line, uint64) {
	return m.kit.WM.Composed()
}

// space creates and switches to a new workspace.
func (m *model) space() tea.Cmd {
	m.spaces++
	workspace, open := m.kit.WM.AddWorkspace(strconv.Itoa(m.spaces))
	return tea.Batch(open, m.kit.WM.Switch(m.kit.WM.IndexOf(workspace)))
}

// startup restores global window preferences, runs screen Start hooks, restores saved workspaces, and opens Startup screens.
func (m *model) startup() tea.Cmd {
	if m.kept != nil {
		m.kit.WM.Restore(*m.kept)
	}
	var cmds []tea.Cmd
	for _, screen := range m.kit.screens {
		if screen.Start != nil {
			cmds = append(cmds, screen.Start(m.kit))
		}
	}
	// Restore previous layout before opening Startup screens.
	cmds = append(cmds, m.reopen())
	for _, screen := range m.kit.screens {
		if screen.Startup {
			cmds = append(cmds, m.kit.open(screen, ""))
		}
	}
	return tea.Batch(cmds...)
}

// reopen restores saved layout state and recreates saved cards across workspaces.
func (m *model) reopen() tea.Cmd {
	kept, carried := m.kept, m.carried
	m.kept, m.carried = nil, nil
	// Close any carried cards that do not appear in the restored layout once all workspaces finish loading.
	defer func() { Discard(carried) }()
	if kept == nil {
		return nil
	}
	if len(kept.Workspaces) == 0 {
		return nil
	}
	// A terminal pane opened in this window is numbered after every carried one, so no two panes share a key.
	for _, card := range carried {
		if pane, ok := card.(*cards.Terminal); ok {
			m.kit.terminals = max(m.kit.terminals, pane.ID())
		}
	}
	var cmds []tea.Cmd
	// Map saved workspace indices to restored workspace indices.
	at := map[int]int{}
	first := true
	for i, saved := range kept.Workspaces {
		made := map[string]wm.Card{}
		renamed := map[string]string{}
		// Recreate each saved card key once via matching screen Reopen handlers.
		rename := func(key string) string {
			if to, done := renamed[key]; done {
				return to
			}
			renamed[key] = ""
			// Reusing a carried terminal pane directly while its shell is still running avoids creating a duplicate.
			// Panes with exited shells fall through to normal screen reopening.
			if pane, ok := carried[key].(*cards.Terminal); ok && pane.Carries() {
				delete(carried, key)
				pane.Adopt(m.kit.Env)
				made[key], renamed[key] = pane, key
				return key
			}
			for _, screen := range m.kit.screens {
				if screen.Reopen == nil {
					continue
				}
				card := screen.Reopen(m.kit, key, saved.Cards[key])
				if keyed, ok := card.(wm.Keyed); ok && keyed.Key() != "" {
					made[keyed.Key()], renamed[key] = card, keyed.Key()
					break
				}
			}
			return renamed[key]
		}
		laid := saved.Rekeyed("", rename)
		if len(laid.Tiles) == 0 && len(laid.Floats) == 0 {
			continue
		}
		space := m.kit.WM.Active()
		if !first || space == nil {
			var open tea.Cmd
			m.spaces++
			space, open = m.kit.WM.AddWorkspace(strconv.Itoa(m.spaces))
			cmds = append(cmds, open)
		}
		first = false
		laid.ID = space.ID
		at[i] = m.kit.WM.IndexOf(space)
		cmds = append(cmds, m.kit.WM.RestoreWorkspace(space, laid, func(key string) wm.Card { return made[key] }))
	}
	if shown, ok := at[kept.Active]; ok && shown != m.kit.WM.ActiveIndex() {
		cmds = append(cmds, m.kit.WM.Switch(shown))
	}
	return tea.Batch(cmds...)
}

// quit ends the program because the person asked to, clearing the pane's resume record so the terminal does not bring it back.
func (m *model) quit() tea.Cmd {
	return m.end(m.kit.presence.resumer.Clear())
}

// leave ends the program for a signal, a lost terminal or a reconnect, keeping the pane's resume record so the terminal can bring
// the window back.
func (m *model) leave() tea.Cmd {
	m.kit.presence.resumer.Keep()
	return m.end("")
}

// end releases terminal state and quits, writing last first when it is not empty.
func (m *model) end(last string) tea.Cmd {
	m.ended = true
	// Release terminal images and clear screen placements on exit.
	m.pictures.close()
	var cmds []tea.Cmd
	if last != "" {
		cmds = append(cmds, tea.Raw(last))
	}
	// Restore implicit terminal bidi reordering on exit.
	if lang.RightToLeft() {
		cmds = append(cmds, tea.Raw(implicitBidi))
	}
	// Notifying every card that the window ended lets embedded shells exit cleanly while skipping cards transferred on reconnect.
	cmds = append(cmds, m.kit.WM.End(func(card wm.Card) bool { return m.kit.handed[card] }))
	return tea.Sequence(append(cmds, tea.Quit)...)
}

// suspend suspends the TUI to the shell with resume instructions.
func (m *model) suspend() tea.Cmd {
	return tty.Suspend(m.suspended())
}

// suspended returns the resume notice printed on suspend.
func (m *model) suspended() string {
	line := "\n" + lang.T("icebath suspended. Run `fg` to resume.")
	if m.kit.own {
		line += " " + lang.T("Active replies are paused.")
	}
	return line
}

// suspendRefused returns why suspending is unsupported on this platform or shell.
func suspendRefused() string {
	if runtime.GOOS == "windows" {
		return lang.T("Suspending to the shell is not supported on Windows.")
	}
	return lang.T("The shell that started icebath does not support job control.")
}

// suspendTitle returns the palette title for suspend, or empty string on Windows.
func suspendTitle() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return "Suspend"
}

func (m *model) interrupt() tea.Cmd {
	// Copy active selection before treating interrupt as stop or quit.
	if cmd, copied := m.kit.WM.CopySelection(); copied {
		return cmd
	}
	if time.Since(m.interrupted) < again {
		return m.quit()
	}
	m.interrupted = time.Now()
	return tea.Batch(m.kit.WM.Fire("session.stop"), m.kit.WM.Toast(lang.T("Press %s again to quit.", m.kit.Env.Keys.Display("interrupt")), wm.Info, again))
}

// commands returns palette and keybind commands, cached per screen/area revision.
func (m *model) commands() []wm.Command {
	if m.listed.ok && m.listed.changes == m.kit.changes {
		return m.listed.commands
	}
	commands := m.list()
	m.listed.ok, m.listed.changes, m.listed.commands = true, m.kit.changes, commands
	return commands
}

// commandOf returns the action ID for opening screen.
func commandOf(screen Screen) string { return cmp.Or(screen.Command, "open."+screen.ID) }

// inside formats a settings area command title with the menu trail so it updates with language and theme.
func (m *model) inside(menu Screen, place wm.Command) wm.Command {
	home, own := wm.Command{ID: commandOf(menu), Title: menu.Title}, place
	if home.Title == "" || own.Title == "" {
		return place
	}
	place.Text = func() string {
		return home.TitleText() + " " + m.kit.Env.Theme.Glyphs.Forward + " " + own.TitleText()
	}
	return place
}

// list builds the sorted list of commands for screens, settings areas, and built-in actions.
func (m *model) list() []wm.Command {
	commands := []wm.Command{
		{ID: "interrupt", Run: m.interrupt},
	}
	// Sort screens by palette group and order; omit untitled screens from the palette.
	// Settings-only areas appear only in the Settings search.
	screens := slices.Clone(m.kit.screens)
	slices.SortStableFunc(screens, func(a, b Screen) int {
		return cmp.Or(cmp.Compare(place(a.Group), place(b.Group)), cmp.Compare(a.Order, b.Order))
	})
	menu, menued := m.kit.menu()
	for at, group := range groups {
		for _, screen := range screens {
			if screen.Title == "" || place(screen.Group) != at {
				continue
			}
			var ready func() bool
			if screen.Ready != nil {
				ready = func() bool { return screen.Ready(m.kit) }
			}
			command := wm.Command{ID: commandOf(screen), Title: screen.Title, Detail: screen.Short, Group: group, When: ready,
				Run: func() tea.Cmd { return m.kit.open(screen, "") }}
			if menued && screen.Area != "" {
				command = m.inside(menu, command)
			}
			commands = append(commands, command)
		}
	}
	return append(commands,
		wm.Command{ID: "workspace.new", Group: wm.GroupSpaces, Title: "New space", Run: m.space},
		wm.Command{
			ID:    "workspace.close",
			Group: wm.GroupSpaces,
			Title: "Close space",
			When:  func() bool { return len(m.kit.WM.Workspaces()) > 1 },
			Run:   func() tea.Cmd { return m.kit.WM.RemoveWorkspace(m.kit.WM.ActiveIndex()) },
		},
		wm.Command{ID: keys.SuspendID, Group: GroupApp, Title: suspendTitle(), Last: true, Run: m.suspend},
		wm.Command{ID: keys.QuitID, Group: GroupApp, Title: "Quit", Last: true, Run: m.quit},
	)
}
