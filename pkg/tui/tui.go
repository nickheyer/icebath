package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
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
	// ID of the command that opens the screen from the palette, the keys and the bar, open.<ID> when empty
	Command string
	Title   string
	Short   string
	// Heading the command palette lists the screen under, one of the Group names, and its place among the screens of that heading,
	// lower first. A screen that names no heading is listed under More
	Group string
	Order int
	Slash []string
	// More names the screen answers as a slash command, which the slash list, /help and the palette leave out
	Aliases []string
	Usage   string
	Keys    []string
	Actions []keys.Action
	Where   map[string]string
	// Opened once when the app starts
	Startup bool
	// Listed with its key on an empty screen
	Suggest bool
	Ready   func(kit *Kit) bool
	Open    func(kit *Kit, argument string) tea.Cmd
	// Settings the screen follows by key, each run with the value as YAML once the app starts and again whenever it changes
	Follows map[string]func(kit *Kit, value string) tea.Cmd
	// Key of the settings section the screen is the page of. The screen is then one area of the settings menu: the palette, its slash
	// commands, Kit.Open and the menu itself all show it there, and the palette names it by the trail to it, the menu's name before its own
	Area string
	// Opens the settings menu on the area with the section key and hands the argument to the page of that area. Only the screen of the
	// menu itself has one
	Menu func(kit *Kit, area, argument string) tea.Cmd
	// Pickers the screen offers every other screen, by the kind of thing each picks
	Pickers map[string]Picker
	// Pages inside the area the screen is the page of, as a search of Settings finds them: read each time a search starts, off the UI
	// thread on a kit Still made as it started, so it may ask a service. The profile is the one whose settings are shown
	Pages func(kit *Kit, profile string) []Page
	// Runs once as the app starts, for what a screen learns before anyone opens it
	Start func(kit *Kit) tea.Cmd
	// Values a hole of its usage takes as a user completes its slash line, such as the styles for [name]: called off the UI loop on a kit
	// Still made on it, with the hole as the usage names it and the words typed before it. nil for a screen whose holes take anything
	Values func(kit *Kit, hole string, words []string) []cards.Offer
	// Card of the screen made again for one it made the run before under the key, as the window opens the windows the last run kept: a new
	// card, which is handed the state the old one kept (wm.Stateful) before it starts, so the key it has now may differ. nil for a key that
	// is not the screen's or a card it makes no more of, such as a window that showed no session. The state is what the old card kept, nil
	// for none
	Reopen func(kit *Kit, key string, state json.RawMessage) wm.Card
}

// A page inside an area that a search of Settings finds and opens: the area on that page, the keys on it
type Page struct {
	// What the page is called, and the titles of the pages above it inside the area, outermost first
	Title string
	Trail []string
	// One line saying what is there
	About string
	// More words a search reads, such as the names of what the page shows
	Words string
	// Argument the screen opens the area with to show the page, as its Open takes it after the profile. Empty for the area's own page
	Argument string
	// Keys of the settings the page shows rows or controls of, so a setting found by a search opens the page with its control over it; a
	// key ending in a dot stands for every key under it
	Keys []string
}

// Pages of the areas the screens are the pages of, by the key of each area, read from every screen that has some: off the UI thread, on a
// kit Still made on it
func (k *Kit) Pages(profile string) map[string][]Page {
	pages := map[string][]Page{}
	for _, screen := range k.screens {
		if screen.Area != "" && screen.Pages != nil {
			pages[screen.Area] = append(pages[screen.Area], screen.Pages(k, profile)...)
		}
	}
	return pages
}

// The kit as it stands on the UI loop now, for work off it such as reading Pages: the folder of the session in view, the settings and the
// screens as they are now, so what the UI loop changes meanwhile, such as a session moving into a worktree, is never read from another
// thread
func (k *Kit) Still() *Kit {
	env := *k.Env
	if env.WorkDir != nil {
		dir := env.WorkDir()
		env.WorkDir = func() string { return dir }
	}
	if env.Settings != nil {
		values := env.Settings()
		env.Settings = func() map[string]string { return maps.Clone(values) }
	}
	// The pickers are gathered here, on the UI loop, so the copy only reads them from whatever thread it works on
	k.pickers()
	common := *k.shared
	common.screens = slices.Clone(k.screens)
	still := *k
	still.Env, still.shared = &env, &common
	return &still
}

// Pages read before by the key a screen keeps them under, and the keys being read again now
var remembered struct {
	sync.Mutex
	pages   map[string][]Page
	reading map[string]bool
}

// Pages as last read under the key, read again behind so the next answer is fresh: how Pages answers at once for a screen whose things take
// time to find, such as places found by probing this computer. The first call for a key waits for its reading. A reading that fails, nil,
// keeps what was read before
func Remembered(key string, read func() []Page) []Page {
	remembered.Lock()
	if remembered.pages == nil {
		remembered.pages, remembered.reading = map[string][]Page{}, map[string]bool{}
	}
	known, ok := remembered.pages[key]
	busy := remembered.reading[key]
	remembered.reading[key] = true
	remembered.Unlock()
	switch {
	case ok && !busy:
		go remember(key, read)
		return known
	case ok, busy:
		return known
	}
	return remember(key, read)
}

// Reads the pages under the key and keeps them for the next answer
func remember(key string, read func() []Page) []Page {
	pages := read()
	remembered.Lock()
	defer remembered.Unlock()
	remembered.reading[key] = false
	if pages == nil {
		return remembered.pages[key]
	}
	remembered.pages[key] = pages
	return pages
}

// Whether the page shows the setting at the key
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

// One area of the settings menu as the palette lists it: the key of its section, its name, which the palette shows after the menu's as the
// trail to the area, the heading of its group and what is set there
type Area struct {
	ID, Title, Group, About string
}

// Headings the command palette lists screens under, in the order they show: what a user reaches for first comes first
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

// Headings of the screens in the order the palette shows them
var groups = []string{GroupSessions, GroupModels, GroupAbilities, GroupAutomation, GroupSafety, GroupMedia, GroupVoice, GroupSecrets, GroupApp,
	GroupMore}

// Place of a heading among the headings, a heading that is none of them counted as More
func place(group string) int {
	if at := slices.Index(groups, group); at >= 0 {
		return at
	}
	return slices.Index(groups, GroupMore)
}

type Options struct {
	Style string
	Keys  map[string][]string
	// FrameRate shows the frame rate readout on the bar, and FrameLog logs frames slower than FrameLogFloor to FrameLogFile
	FrameRate, FrameLog bool
	FrameLogFloor       time.Duration
	FrameLogFile        string
	// Mouse tracking asked of the terminal, as the setting of the mouse names it: wm.MouseAll, wm.MouseClicks or wm.MouseOff, every move
	// when empty
	Mouse string
	// Value as YAML of every setting a screen follows, by key, as it is read for use
	Settings map[string]string
	// Reads the value as YAML of a setting as it is read for use: of one that a screen added while the app runs follows, when the app did
	// not read it as it started, and of one whose change was told as Shown says the settings service shows it
	Read func(key string) (string, error)
	// Whether a value as YAML that the settings service shows of a setting is not the value in use, such as text that names a variable as
	// ${NAME} or a secret masked: a change told with such a value is read again with Read before the screens that follow the setting hear
	// it
	Shown func(value string) bool
	// Variables the shells of terminal windows run with over this process's own, as KEY=value, read as each shell starts
	ShellEnv func() []string
	// Styles beside those of the kit by where they come from, such as the styles folder of the profile
	Styles map[string][]theme.Theme
	// What the terminal's background was the run before, LookLight, LookDark or empty, which the first frame is worn for until the terminal
	// answers. And how what the window learns of it is kept for the next run, called off the UI loop, nil for not at all
	Background string
	Remember   func(dark bool)
	// Told what the terminal was found to draw and the way pictures are drawn in it each time that changed, off the UI loop, so the doctor
	// and the report of the installation can say it. nil for no one
	Graphics func(report gfx.Report)
	// The server the window runs on is this process's own, so the replies it runs wait while the window is suspended to the shell
	Own bool
	// Windows the last run kept, opened again as the terminal starts, nil for none. And what keeps the windows for the next run, called off
	// the UI loop a moment after they change and once the program ended, nil for nothing
	Layout *wm.Layout
	Keep   func(layout wm.Layout)
}

type Kit struct {
	Env     *cards.Env
	WM      *wm.Model
	History cards.History

	*shared
	// Screen being mounted as the page of an area through this copy of the kit, nil for a kit that shows dialogs of their own
	mount *mount
}

// What every copy of a kit shares
type shared struct {
	// Screen the overlay up was last opened from, the argument it was given and the overlay, which a change of language opens again
	opened struct {
		screen   Screen
		argument string
		card     wm.Card
	}
	screens []Screen
	// What each screen adds to the bar, the status they made last, and whether one of them asked to be asked again
	reports   []func(status *wm.Status)
	status    wm.Status
	restatus  bool
	terminals int
	// The server the window runs on is this process's own
	own bool
	// Why the window can't move to the server a profile uses, nil while nothing says (Refuses)
	refuses func(profile, backend, then string) string
	// What opens, clones and tells the owner of sessions, nil while no screen shows sessions in windows
	desk SessionDesk
	// Settings of the kit by the names its cards read them by
	settings map[string]string
	// Areas of the settings menu as it read them, nil before it did
	areas []Area
	// Keys saved for actions by their id, the last known value as YAML of every setting a screen follows by its key, and how to read
	// one not known yet
	saved  map[string][]string
	values map[string]string
	read   func(key string) (string, error)
	// Whether a value told of a change is only what the settings service shows rather than the value in use, nil when every value is
	shown func(value string) bool
	// Count of the changes to the screens and the areas, which the commands listed from them are kept by
	changes uint64
	// Busy indicator every spinner turns as, the wheel of the style worn when empty
	indicator string
	// What sends a notification of the desktop, how many were sent, and the terminal as its notifications go, nil until read (attention.go)
	notify    string
	notes     int
	notifying *tty.Notifier
	// Pickers the screens offer by the kind of thing each picks, as last gathered and the count of changes they were gathered at. A
	// gathering is never changed once made, so a copy of the kit made for work off the UI loop reads the one it was made with
	picked struct {
		ok      bool
		changes uint64
		byKind  map[string]Picker
	}
	// Which style the window wears and what the terminal said of its background
	looking looking
	// How the window learns the light or dark of the terminal's background (background.go)
	background background
	// Who is told what the terminal draws, and what was told last
	graphics struct {
		tell func(report gfx.Report)
		told string
	}
}

// A screen being mounted as the page of an area: the hub its first view went into, and whether its Open returned, after which its kit shows
// dialogs of their own again
type mount struct {
	hub  *cards.Hub
	done bool
}

// Keys of every setting the screens follow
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

// Tells every screen that follows the setting its new value, as YAML, and every card that it changed. A value as the settings service shows
// it that is not the value in use, such as text that names a variable as ${NAME}, is read again for use first, off the UI loop, so what
// follows the setting acts on what it comes to and never on the reference. One that could not be read is said in the log and told to none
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

// Tells every screen that follows the setting the value in use, as YAML, and every card that it changed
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

// Sets a setting of the kit by the name its cards read it by, telling every card it changed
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

// The app ends from outside the window, as its context is cancelled: the window is left as quitting leaves it
type endMsg struct{}

func Theme(name string) tea.Cmd {
	return func() tea.Msg {
		return ThemeMsg{Name: name}
	}
}

// Wears the saved style again once a source handed the app's styles again, as one of a source has it now. While they lack it the one worn
// stays as long as they still have that, otherwise the default one is worn. A style of the kit is left to whatever follows the saved one.
// The light style stands in for the saved one where the look says the window wears it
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
	return Theme(theme.DefaultName)
}

// Runs work off the UI loop, then what it hands back on the UI loop, after which every card draws again as what it shows may have
// changed. Work that found nothing to apply hands back nil: then nothing reaches the UI loop and no card is drawn again, so reading
// something again every little while costs the app nothing while what is read stays the same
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

// What AsyncTo and ApplyTo hand the UI loop: what to run there and the card that shows what came of it
type applyToMsg struct {
	card  wm.Card
	apply func() tea.Cmd
}

// Async for work whose outcome one card alone shows, such as what a view reads again every little while: what the work hands back runs
// on the UI loop, after which the card, or the hub or menu holding it, reads what it shows again and draws again while every other card
// stays as it is drawn, however many windows are open. Work that found nothing to apply hands back nil, and then nothing reaches the UI
// loop. Work whose outcome other cards show too, such as a setting kept, goes through Async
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

// What Reread hands the UI loop: what looks there at what the reading found, and the card that shows it
type rereadMsg struct {
	card wm.Card
	take func() bool
}

// AsyncTo for a reading that mostly finds what its card shows already, such as what a card reads as it opens or reads again when
// something it follows changed: what the work hands back runs on the UI loop, where what the card holds now is known, and answers whether
// it changed anything the card shows. The card is drawn again only when it did. A reading that found what the card holds already, or
// that a later reading overtook, draws nothing at all and does not wake any frames. Looking on the UI loop rather than where the work ran means the
// answer is held against what the card holds as it arrives, not against what the card held as the reading began
func Reread(card wm.Card, work func() func() bool) tea.Cmd {
	return func() tea.Msg {
		take := work()
		if take == nil {
			return nil
		}
		return rereadMsg{card: card, take: take}
	}
}

// What Behind hands the UI loop: what to run there, for which nothing is drawn again
type behindMsg func() tea.Cmd

// Async for work that changes nothing a card shows by itself, such as the wait between two readings: what the work hands back runs on
// the UI loop and nothing is drawn again for it, so it only looks at what the app holds and hands back what to do next. Whatever that
// does next that a card shows reaches the card as work of its own, through Async or AsyncTo
func Behind(work func() func() tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		apply := work()
		if apply == nil {
			return nil
		}
		return behindMsg(apply)
	}
}

// Runs what to do next once the time passed, on the UI loop and with nothing drawn again for it, or never when the context ends first:
// the wait between two readings of something read again every little while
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

// Apply for a change no card shows by itself, such as what a list kept off the screen reads: it runs on the UI loop and nothing is
// drawn again for it, so what it changes that shows is drawn by what it does, such as Restatus or a Touch
func (k *Kit) ApplyBehind(apply func() tea.Cmd) {
	k.Env.Send(behindMsg(apply))
}

// Apply for a change one card alone shows, which draws again while every other card stays as it is drawn
func (k *Kit) ApplyTo(card wm.Card, apply func() tea.Cmd) {
	if card == nil {
		k.Apply(apply)
		return
	}
	k.Env.Send(applyToMsg{card: card, apply: apply})
}

// Context for what a view reads to show itself, by the hub it shows on: it ends once the hub leaves the screen, so a reading still under
// way for a page a person left stops rather than running on behind, and it is made again the next time it is asked for after that. Asked
// for on the UI loop as a reading starts. Whoever takes the reading in drops what it found once the context ended and reads again when
// the page is back, as what a stopped reading answers is no answer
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

// Hub of a dialog of its own over its first view
func (k *Kit) Hub(key string, root wm.Card) *cards.Hub {
	return cards.NewHub(k.Env, key, root, k.WM.Size)
}

// Shows the first view of a screen: as the page of its area when the settings menu is opening it, otherwise in a dialog of its own. Called
// by Open before it returns
func (k *Kit) Show(key string, root wm.Card) (*cards.Hub, tea.Cmd) {
	hub := k.Hub(key, root)
	if k.mount != nil && !k.mount.done && k.mount.hub == nil {
		k.mount.hub = hub
		return hub, nil
	}
	return hub, k.WM.ShowOverlay(hub)
}

// Opens the screen that names the area as the page of that area, handing it the argument: the hub its first view went into, with what
// its Open returned. False when no screen names the area. A nil hub when the screen showed nothing
func (k *Kit) Mount(area, argument string) (*cards.Hub, tea.Cmd, bool) {
	for _, screen := range k.screens {
		if screen.Area != area || area == "" {
			continue
		}
		mounted := *k
		mounted.mount = &mount{}
		cmd := screen.Open(&mounted, argument)
		mounted.mount.done = true
		return mounted.mount.hub, cmd, true
	}
	return nil, nil, false
}

// Tells the kit the areas of the settings menu, which the palette then lists in place of the screens that are their pages
func (k *Kit) Areas(areas []Area) {
	k.areas = slices.Clone(areas)
	k.changes++
}

// Screen of the settings menu, false while there is none
func (k *Kit) menu() (Screen, bool) {
	for _, screen := range k.screens {
		if screen.Menu != nil {
			return screen, true
		}
	}
	return Screen{}, false
}

func (k *Kit) Screens() []Screen {
	return slices.Clone(k.screens)
}

// Count of the changes to the screens and the areas so far, so what is worked out of the screens, such as which areas have a page or which
// settings a picker keeps together, is worked out again only once it moved
func (k *Kit) Changes() uint64 { return k.changes }

// Adds screens while the app runs, such as the widgets of plugins, after those the app started with so a slash command of theirs wins;
// one with the ID of an added screen takes its place. Each is readied as a screen the app starts with is: its keys, the keys saved for
// them, its keymap contexts and actions, the settings it follows and what it learns before anyone opens it
func (k *Kit) Add(screens ...Screen) (tea.Cmd, error) {
	var cmds []tea.Cmd
	var errs []error
	for _, screen := range screens {
		// An action dropped with keys of its own comes back with them, which are newer than those saved as the app started
		parked := k.Env.Keys.Parked()
		ids, err := k.ready(screen)
		if err != nil {
			errs = append(errs, fmt.Errorf("the screen %s was left out: %w", screen.ID, err))
			continue
		}
		for _, id := range ids {
			if _, back := parked[id]; back {
				continue
			}
			if chords, ok := k.saved[id]; ok {
				if err := k.Env.Keys.Set(id, chords); err != nil {
					log.Warn().Str("action", id).Err(err).Msg("Could not apply a saved shortcut")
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
	k.changes++
	k.suggest()
	return tea.Batch(cmds...), errors.Join(errs...)
}

// Drop removes the screens added under IDs that start with the prefix, with their opening keys and the actions that only they add.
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

// Ids of the actions a screen adds to the keymap: the one that opens it, then its own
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

// Readies a screen in the keymap: the action that opens it, the contexts it names and the actions it adds. The ids of those actions, or
// why a context could not be added
func (k *Kit) ready(screen Screen) ([]string, error) {
	for context, where := range screen.Where {
		if keys.ContextDocs[context] != "" {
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
	// A context has a key on one action only, so a default key that another action has is left out and logged
	for _, refused := range left {
		log.Warn().Str("screen", screen.ID).Str("action", refused.Action).Str("key", keys.Format(refused.Chord)).Str("why", refused.Why).
			Msg("Could not apply a default screen shortcut")
	}
	return actionsOf(screen), nil
}

// Hands each setting the screen follows its value: the one known, otherwise the one read off the UI thread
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
					log.Warn().Str("key", key).Err(err).Msg("Could not load a screen setting")
					return nil
				}
				k.values[key] = value
				return follow(k, value)
			}
		}))
	}
	return tea.Batch(cmds...)
}

// Lists the screens that are suggested with their keys on an empty screen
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

// Opens a screen: one that is the page of an area through the settings menu on that area, any other by its own Open. The overlay it put
// up is kept with the screen and the argument, so a change of language opens it again in the new one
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

// Picker of the kind a setting's Picks names, the argument after the kind left to the picker. false when no screen offers that kind. Every row of
// a setting that names a kind asks, so the pickers are gathered by kind once and again only when the screens changed, the first screen
// that offers a kind winning as the screens are ordered
func (k *Kit) Picker(picks string) (Picker, bool) {
	kind, _ := PickOf(picks)
	if kind == "" {
		return Picker{}, false
	}
	picker, ok := k.pickers()[kind]
	return picker, ok
}

// Pickers the screens offer by the kind of thing each picks, gathered again only once the screens changed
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

// Opens the picker of a kind of thing over the hub, handed what of the kind to list when picks names it after the kind and the ask does
// not. false when no screen offers one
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

// Kind of thing a setting's Picks names and what of that kind the picker lists, written kind:argument, such as model:openrouter for the
// models of OpenRouter alone. The argument is the picker's own to read. Empty for every thing of the kind
func PickOf(picks string) (kind, of string) {
	kind, of, _ = strings.Cut(picks, ":")
	return kind, of
}

func (k *Kit) Terminal() *cards.Terminal {
	k.terminals++
	return cards.NewTerminal(k.Env, k.terminals, k.Env.WorkDir())
}

// Terminal window that runs one command line through the shell in the folder the window works in, closing once it ends
func (k *Kit) TerminalCommand(line string) *cards.Terminal {
	k.terminals++
	return cards.NewTerminalCommand(k.Env, k.terminals, k.Env.WorkDir(), line)
}

// Terminal window that runs a program with its arguments in the folder the window works in, with no shell between, such as the user's
// editor on a file: it closes once the program ends well and stays open with what the program printed when it fails. done is told once how
// the program ended and what it left on the screen, or that it did not start or its window was closed while it ran
func (k *Kit) TerminalProgram(argv []string, done func(cards.TerminalEnd) tea.Cmd) *cards.Terminal {
	k.terminals++
	t := cards.NewTerminalArgv(k.Env, k.terminals, k.Env.WorkDir(), argv)
	t.OnEnd = done
	return t
}

// Moves the terminal into the folder its views and the sessions it starts work in, which every reader takes from Env.WorkDir; the
// process's own folder never changes. An error says why it could not, the terminal staying where it was. Whoever asks looks at the folder
// off the UI loop first, so the look here finds it in the disk cache
func (k *Kit) Move(folder string) error {
	info, err := os.Stat(folder)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New(folder + " is not a folder.")
	}
	k.Env.WorkDir = func() string { return folder }
	k.Env.ProjectDir, k.Env.Root = folder, folder
	return nil
}

// Adds what a screen shows on the bar. The report runs only after Restatus, never on every frame
func (k *Kit) Report(report func(status *wm.Status)) {
	k.reports = append(k.reports, report)
	k.Restatus()
}

// Has the bar ask every report again before it is next drawn, for a screen whose part of the bar changed
func (k *Kit) Restatus() {
	k.restatus = true
	k.WM.BarChanged()
}

// Process that runs a session, as the session store names it: its key, empty while none runs it, its pid, its purpose (window, server
// or command), its computer, and whether it is the process that answers this terminal
type Owner struct {
	Process, Purpose, Host string
	Pid                    int32
	Here                   bool
}

// What the windows of sessions do for every screen that lists or opens sessions
type SessionDesk interface {
	// Opens the session of the profile, the one in use for none, in a window of its own, or focuses the window that shows it
	Open(profile, id string) tea.Cmd
	// Clones the session of the profile into a new session of this terminal, shown in a window of its own
	Clone(profile, id string) tea.Cmd
	// One line that says who runs the session when this terminal may not write it, empty when it may. nil owner when the screen read none
	RunBy(id string, owner *Owner) string
	// The same in a few words, as a list's column says it
	Runner(id string, owner *Owner) string
	// Whether another terminal holds the session the server runs, so what it asks is that terminal's to answer
	HeldElsewhere(id string) bool
	// Calls tell on the UI loop each time what the server runs changes, until the function handed back is called
	Watch(tell func() tea.Cmd) func()
	// Count that moves each time what the server runs or what the windows here show changes
	Version() uint64
	// Name returns what this terminal calls the session everywhere, from the title and the first message that a screen read for it and from
	// the windows' knowledge. It is never empty and never the session's id.
	Name(id, title, first string) string
}

// Sets what opens, clones and tells the owner of sessions for every screen
func (k *Kit) SetSessionDesk(desk SessionDesk) { k.desk = desk }

// Opens the session of the profile, the one in use for none, in a window of its own, or focuses the window that shows it
func (k *Kit) OpenSession(profile, id string) tea.Cmd {
	if k.desk == nil || id == "" {
		return nil
	}
	return k.desk.Open(profile, id)
}

// Clones the session of the profile into a new session of this terminal, shown in a window of its own
func (k *Kit) CloneSession(profile, id string) tea.Cmd {
	if k.desk == nil || id == "" {
		return nil
	}
	return k.desk.Clone(profile, id)
}

// One line that says who runs the session when this terminal may not write it, empty when it may or when no screen shows sessions
func (k *Kit) RunBy(id string, owner *Owner) string {
	if k.desk == nil || id == "" {
		return ""
	}
	return k.desk.RunBy(id, owner)
}

// Few words for who runs the session when this terminal may not write it, empty when it may or when no screen shows sessions
func (k *Kit) Runner(id string, owner *Owner) string {
	if k.desk == nil || id == "" {
		return ""
	}
	return k.desk.Runner(id, owner)
}

// Whether the server the window runs on is this process's own
func (k *Kit) OwnServer() bool { return k.shared != nil && k.own }

// Sets what says why the window can't move to the server a profile uses
func (k *Kit) SetRefusing(refuses func(profile, backend, then string) string) { k.refuses = refuses }

// Why the window can't go to the profile with the server at backend, the profile's saved one when empty: one line naming the work under
// way on this terminal's own server that the move would leave, ending "then " and what to do then. Empty when it can. Asks the server,
// so it is called off the UI loop
func (k *Kit) Refuses(profile, backend, then string) string {
	if k.shared == nil || k.refuses == nil {
		return ""
	}
	return k.refuses(profile, backend, then)
}

// SessionName returns what this terminal calls the session everywhere (SessionDesk.Name), from the title and the first message that a
// screen read for it. Without a screen that shows sessions it returns the title, and then no screen shows it.
func (k *Kit) SessionName(id, title, first string) string {
	if k.desk == nil {
		return title
	}
	return k.desk.Name(id, title, first)
}

// Whether another terminal holds the session the server runs, false when no screen shows sessions
func (k *Kit) HeldElsewhere(id string) bool {
	return k.desk != nil && id != "" && k.desk.HeldElsewhere(id)
}

// Calls tell on the UI loop each time what the server runs changes, until the function handed back is called
func (k *Kit) WatchSessions(tell func() tea.Cmd) func() {
	if k.desk == nil {
		return func() {}
	}
	return k.desk.Watch(tell)
}

// Count that moves each time what the server runs or what the windows here show changes, which rows that say who runs a session follow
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

// Card that shows one session of the agent, such as a session window
type Sessioned interface {
	// Id of the session shown, empty before it has one
	Session() string
	// Profile the session shown runs on, which requests about it name
	Profile() string
}

// Sessions the windows of every space show, the focused one first
func (k *Kit) Sessions() []string {
	var out []string
	for _, shown := range k.Shown() {
		out = append(out, shown.ID)
	}
	return out
}

// A session a window shows and the profile it runs on
type Shown struct{ ID, Profile string }

// Sessions the windows of every space show with their profiles, each once, the focused one first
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

// Most prompts the app remembers at once, the oldest let go of past that, so what a long run remembers never grows without end
const historyKept = 1000

func (h *history) Add(entry cards.Entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = append(slices.DeleteFunc(h.entries, func(e cards.Entry) bool { return e.Text == entry.Text }), entry)
	if over := len(h.entries) - historyKept; over > 0 {
		// The oldest are let go of into a slice of their own size, so what they held is freed with them
		h.entries = slices.Clone(h.entries[over:])
	}
}

// The window of the screens, made and not yet run on a terminal
type Window struct {
	model   *model
	options Options
}

// Makes the window of the screens: its keymap with the action that opens each screen, the places a screen names and the actions it adds,
// the saved keys over them, and what each screen makes of the first values of the settings it follows. What the keymap refuses of a
// screen is the error, and no window is made
func New(ctx context.Context, screens []Screen, options Options) (*Window, error) {
	m, err := newModel(ctx, screens, options)
	if err != nil {
		return nil, err
	}
	return &Window{model: m, options: options}, nil
}

// Makes the window of the screens and runs it on the terminal until the user quits or the context ends
func Run(ctx context.Context, screens []Screen, options Options) error {
	window, err := New(ctx, screens, options)
	if err != nil {
		return err
	}
	return window.Run()
}

// Runs the window on the terminal until the user quits or the context it was made with ends
func (w *Window) Run() error {
	m, options, ctx := w.model, w.options, w.model.kit.Env.Ctx
	program := tty.NewProgram(context.WithoutCancel(ctx), m)
	m.kit.Env.Send = program.Send
	// What pictures hand the terminal is written ahead of the next frame in the order written, and the program hears when they came ready
	m.kit.Env.Graphics.Writing(program, program.Send)
	// Each picture placed by position is drawn together with the frame that shows it (pictures.go), and the images the pictures gave the
	// terminal are deleted before the session is given back
	m.pictures.hand = program.Pictures
	program.OnRelease(m.kit.Env.Graphics.Forget, m.kit.Env.Graphics.Wipe)
	// What the images drawn left in the shared memory of this machine goes once the program ended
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
	// A panic of the window goes into the log with where it happened, before Bubble Tea gives the terminal back and prints it there alone
	program.OnPanic(func(value any) {
		log.Error().Str("panic", fmt.Sprint(value)).Str("stack", string(debug.Stack())).Msg("The icebath terminal crashed")
	})
	// A stop signal from outside suspends the window to the shell with the line the key that suspends it writes
	program.SuspendLine(m.suspended)
	frames.start(program.Send)
	defer context.AfterFunc(ctx, func() { program.Send(endMsg{}) })()
	_, err := program.Run()
	// The windows as the user quit are kept for the next run, never those of a window that ended on a failure
	if m.ended && options.Keep != nil {
		options.Keep(m.kit.WM.Layout())
	}
	if m.ended || ctx.Err() != nil {
		return nil
	}
	return err
}

type model struct {
	kit         *Kit
	spaces      int
	interrupted time.Time
	ended       bool
	// Windows the last run kept, opened again as the window starts, nil once opened or for none
	kept *wm.Layout
	// What keeps the windows for the next run, nil for nothing, and whether a keeping of a change waits to run
	keep    func(layout wm.Layout)
	keeping bool
	// What the screens that follow the settings made of their first values
	followed tea.Cmd
	// Frame rate readout and frame log, nil while neither is on
	frames *meter
	// Pictures the terminal places by screen position (pictures.go)
	pictures *stage
	// Commands as last listed from the screens and areas, and the count of their changes they were listed at
	listed struct {
		ok       bool
		changes  uint64
		commands []wm.Command
	}
}

func newModel(ctx context.Context, screens []Screen, options Options) (*model, error) {
	directory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	bindings := keys.Default()
	cards.RegisterHubKeys(bindings)
	if err := registerJobKeys(bindings); err != nil {
		return nil, err
	}
	if err := registerFlowKeys(bindings); err != nil {
		return nil, err
	}
	// The sources handed as the app starts go first, in the order of their names, so their styles win over those handed later
	styles := theme.NewSet()
	for _, source := range slices.Sorted(maps.Keys(options.Styles)) {
		styles.Replace(source, options.Styles[source])
	}
	look, known := styles.Named(options.Style)
	if !known {
		look, _ = theme.Named(theme.DefaultName)
	}
	values := maps.Clone(options.Settings)
	if values == nil {
		values = map[string]string{}
	}
	m := &model{kept: options.Layout, keep: options.Keep, kit: &Kit{
		shared: &shared{screens: screens, settings: map[string]string{}, saved: maps.Clone(options.Keys), values: values,
			read: options.Read, shown: options.Shown, own: options.Own},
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
		},
		WM: wm.New(wm.WithTheme(look), wm.WithKeys(bindings), wm.WithWindowTitle("icebath"), wm.WithMouse(options.Mouse)),
	}}
	m.kit.WM.SetDirect(true)
	m.kit.Env.Settings = func() map[string]string { return maps.Clone(m.kit.settings) }
	m.kit.Env.Screen = m.kit.WM.Size
	// The first frame is worn for the background this terminal had the run before, until it answers what it has now
	m.kit.background.before, m.kit.background.remember = options.Background, options.Remember
	if options.Background == LookLight || options.Background == LookDark {
		m.kit.looking.told, m.kit.looking.dark = true, options.Background == LookDark
	}
	m.pictures = &stage{kit: m.kit}
	m.kit.graphics.tell = options.Graphics
	for _, screen := range screens {
		if _, err := m.kit.ready(screen); err != nil {
			return nil, err
		}
	}
	// A saved key of an action no screen has yet waits for the screen that brings it, which Add hands it
	for id, chords := range options.Keys {
		if _, known := bindings.Action(id); !known {
			continue
		}
		if err := bindings.Set(id, chords); err != nil {
			log.Warn().Str("action", id).Err(err).Msg("Could not apply a saved shortcut")
		}
	}
	lang.InstallKeys(bindings.Display)
	var follows []tea.Cmd
	for _, screen := range screens {
		follows = append(follows, m.kit.follow(screen))
	}
	m.followed = tea.Batch(follows...)
	m.kit.WM.SetCommandSource(m.commands)
	m.kit.suggest()
	// The bar gets the status the reports made last. They are asked again only once one of them called Restatus
	m.kit.status.Cards = map[wm.Card]wm.Signal{}
	m.kit.WM.SetBar(func() wm.Status {
		if m.kit.restatus {
			m.kit.restatus = false
			clear(m.kit.status.Cards)
			m.kit.status.Notice, m.kit.status.Dials = wm.Notice{}, m.kit.status.Dials[:0]
			m.kit.status.Sessions, m.kit.status.Open, m.kit.status.More = nil, nil, ""
			for _, report := range m.kit.reports {
				report(&m.kit.status)
			}
		}
		return m.kit.status
	})
	return m, nil
}

// Starts the window: the screens, what each does as the app starts, and the questions of the one handshake with the terminal beside the
// renderer's own: the light or dark of its background, and what images it draws
func (m *model) Init() tea.Cmd {
	return tea.Batch(m.kit.WM.Init(), m.followed, m.space(), m.startup(), m.kit.askLook(), m.kit.Env.Graphics.Probe())
}

// How long the windows stay unchanged before a change of them is kept, so a burst of changes is written once
const layoutRest = 500 * time.Millisecond

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := m.update(msg)
	return m, tea.Batch(cmd, m.keepLayout())
}

// Keeps the windows for the next run a moment after they changed, written off the UI loop
func (m *model) keepLayout() tea.Cmd {
	if m.keep == nil || m.keeping || m.ended || !m.kit.WM.Reshaped() {
		return nil
	}
	m.keeping = true
	return After(m.kit.Env.Ctx, layoutRest, func() tea.Cmd {
		m.keeping = false
		if m.ended {
			return nil
		}
		m.kit.WM.Reshaped()
		layout, keep := m.kit.WM.Layout(), m.keep
		return Behind(func() func() tea.Cmd {
			keep(layout)
			return nil
		})
	})
}

func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, own := msg.(readoutMsg); own {
		// Only draws again, so the readout shows the frames since it was drawn
		m.kit.WM.Redraw()
		return m, nil
	}
	m.frames.stir()
	switch msg := msg.(type) {
	case tty.TerminateMsg, tty.GoneMsg, endMsg:
		return m, m.quit()
	case tty.SuspendRefusedMsg:
		// Nothing takes the window to the shell without job control, which the user is told in words
		return m, m.kit.WM.Toast(suspendRefused(), wm.Warn, wm.DefaultToastTTL)
	case tea.ResumeMsg:
		// Back from the shell, after which the terminal may have other colors, as one left suspended overnight turns dark with the system
		_, cmd := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, m.kit.askLook())
	case uv.KittyGraphicsEvent, uv.CellSizeEvent, uv.PixelSizeEvent, uv.PrimaryDeviceAttributesEvent, uv.UnknownCsiEvent:
		// What the terminal answered of the images it draws, which every card that draws one is drawn again for when it changed
		if m.kit.Env.Graphics.Update(msg) {
			cards.Stir()
			m.kit.WM.Repaint()
		}
		m.kit.toldGraphics()
		return m, nil
	case gfx.ReadyMsg:
		// Pictures laid out off the UI loop came ready, or the way they are drawn changed: every card is drawn again with them
		cards.Stir()
		m.kit.WM.Repaint()
		m.kit.toldGraphics()
		return m, nil
	case cards.ShedMsg:
		// What the terminal holds of pictures goes with what the cards keep, the pictures shown laid out again as they show
		m.kit.Env.Graphics.Shed(msg.All)
	case tty.ColorAnswerMsg:
		// The terminal's answer of a color as it sent it, read whole (background.go)
		return m, m.kit.colorAnswer(msg)
	case tea.BackgroundColorMsg:
		// Where the program reads no answer whole, as on the console of Windows, Bubble Tea's reading of it
		return m, m.kit.answered(msg.Color, false)
	case tea.ForegroundColorMsg:
		return m, m.kit.answered(msg.Color, true)
	case uv.DarkColorSchemeEvent:
		// The terminal tells of its look as it changes, where it reports it
		return m, m.kit.reported(true)
	case uv.LightColorSchemeEvent:
		return m, m.kit.reported(false)
	case tea.FocusMsg:
		// A terminal brought to the front may have changed its colors meanwhile, as a system that turns dark at night has it do
		_, cmd := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, m.kit.askLook())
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
		// Nothing that shows changed, so nothing is handed to the window manager, which hands back the screen it drew last
		return m, msg()
	case applyToMsg:
		cmd := msg.apply()
		// The cards read what they show again the next time they are drawn, and only the one the work was for is drawn now
		cards.Stir()
		return m, tea.Batch(cmd, m.kit.WM.Touch(msg.card))
	case rereadMsg:
		// A reading that changed nothing is handed to no one, as work done behind is. One that did is drawn as work for its card is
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
	// The pictures placed by position are found where the frame composed them (pictures.go)
	m.pictures.frame(m.kit.WM.Composed())
	return view
}

// DirectLines hands the composed ultraviolet cell grid to tty.Program without ANSI text serialization.
func (m *model) DirectLines() ([]uv.Line, uint64) {
	return m.kit.WM.Composed()
}

// Adds an empty space and shows it
func (m *model) space() tea.Cmd {
	m.spaces++
	workspace, open := m.kit.WM.AddWorkspace(strconv.Itoa(m.spaces))
	return tea.Batch(open, m.kit.WM.Switch(m.kit.WM.IndexOf(workspace)))
}

// Opens the screens that open when the app starts, after running what each does as the app starts
func (m *model) startup() tea.Cmd {
	var cmds []tea.Cmd
	for _, screen := range m.kit.screens {
		if screen.Start != nil {
			cmds = append(cmds, screen.Start(m.kit))
		}
	}
	// The windows the last run kept come back before the screens that open as the app starts, which see what came back
	cmds = append(cmds, m.reopen())
	for _, screen := range m.kit.screens {
		if screen.Startup {
			cmds = append(cmds, m.kit.open(screen, ""))
		}
	}
	return tea.Batch(cmds...)
}

// reopen restores the saved layout's preferences and reopens the windows from the last run. Each saved space with a remaining window opens
// in one of this window's spaces, the first in the opening space. Each window is recreated by its screen under its current key, and the
// front space is restored. A window without a screen to recreate it is left out.
func (m *model) reopen() tea.Cmd {
	kept := m.kept
	m.kept = nil
	if kept == nil {
		return nil
	}
	// The arrangement, the commands run lately and the silenced toasts come back with or without the windows
	m.kit.WM.Restore(*kept)
	if len(kept.Workspaces) == 0 {
		return nil
	}
	var cmds []tea.Cmd
	// The space each saved one came back in, by their places
	at := map[int]int{}
	first := true
	for i, saved := range kept.Workspaces {
		made := map[string]wm.Card{}
		renamed := map[string]string{}
		// The layout asks for a key at each place it appears, and each saved window is made again once
		rename := func(key string) string {
			if to, done := renamed[key]; done {
				return to
			}
			renamed[key] = ""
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

func (m *model) quit() tea.Cmd {
	m.ended = true
	// Nothing of a picture stays on the screen or in the terminal's memory once the window is left
	m.pictures.close()
	// A terminal that orders right to left text itself, told not to while the window drew it, does so again
	if lang.RightToLeft() {
		return tea.Sequence(tea.Raw(implicitBidi), tea.Quit)
	}
	return tea.Quit
}

// Suspends the window to the shell, the line written to the terminal given back saying how it comes back
func (m *model) suspend() tea.Cmd {
	return tty.Suspend(m.suspended())
}

// Line written to the terminal given back as the window is suspended to the shell: how to bring it back and, where the server the window
// runs on is this process's own, that the replies under way wait meanwhile
func (m *model) suspended() string {
	line := "\n" + lang.T("icebath suspended. Run `fg` to resume.")
	if m.kit.own {
		line += " " + lang.T("Active replies are paused.")
	}
	return line
}

// Why the window could not be suspended to the shell: Windows has no job control, and elsewhere the shell that started icebath has none
func suspendRefused() string {
	if runtime.GOOS == "windows" {
		return lang.T("Suspending to the shell is not supported on Windows.")
	}
	return lang.T("The shell that started icebath does not support job control.")
}

// Title of the command that suspends the window to the shell, none on Windows: no job control takes it there, so the palette leaves it
// out, and a key a user gave it still says why
func suspendTitle() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return "Suspend"
}

func (m *model) interrupt() tea.Cmd {
	// The key copies a selection first, so a stop or a quit needs nothing selected
	if cmd, copied := m.kit.WM.CopySelection(); copied {
		return cmd
	}
	if time.Since(m.interrupted) < again {
		return m.quit()
	}
	m.interrupted = time.Now()
	return tea.Batch(m.kit.WM.Fire("session.stop"), m.kit.WM.Toast(lang.T("Press %s again to quit.", m.kit.Env.Keys.Display("interrupt")), wm.Info, again))
}

// Commands the palette and the keys run, listed again only once the screens or the areas changed: each command reads the kit as it is
// when it is asked or run
func (m *model) commands() []wm.Command {
	if m.listed.ok && m.listed.changes == m.kit.changes {
		return m.listed.commands
	}
	commands := m.list()
	m.listed.ok, m.listed.changes, m.listed.commands = true, m.kit.changes, commands
	return commands
}

// ID of the command that opens the screen: the one it names, otherwise open. and its id
func commandOf(screen Screen) string { return cmp.Or(screen.Command, "open."+screen.ID) }

// inside names a command that opens a place inside the settings menu by the trail to that place, the one the menu's frame shows once the
// place is open: the menu's name, the theme's forward mark, then the place's own name. The trail is put together each time it is shown, so
// it follows the language and the theme. A menu without a name leaves the place under its own name.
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

// Commands of the screens under their headings, the areas of the settings menu and those of the app itself
func (m *model) list() []wm.Command {
	commands := []wm.Command{
		{ID: "interrupt", Run: m.interrupt},
	}
	// Screens under their headings, in the order of the headings and then their own, each heading's areas of the settings menu after its
	// screens. An area is listed once, by the trail to it: the screen that is its page is not listed beside it
	screens := slices.Clone(m.kit.screens)
	slices.SortStableFunc(screens, func(a, b Screen) int {
		return cmp.Or(cmp.Compare(place(a.Group), place(b.Group)), cmp.Compare(a.Order, b.Order))
	})
	menu, menued := m.kit.menu()
	areas := m.kit.areas
	if !menued {
		areas = nil
	}
	listed := func(screen Screen) bool {
		return screen.Area != "" && slices.ContainsFunc(areas, func(area Area) bool { return area.ID == screen.Area })
	}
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
			switch {
			// Kept untitled, so the screen's own keys still open it without a second row for its area
			case listed(screen):
				command.Title, command.Detail = "", ""
			// The page of an area the menu has not listed yet opens inside the menu all the same
			case menued && screen.Area != "":
				command = m.inside(menu, command)
			}
			commands = append(commands, command)
		}
		for _, area := range areas {
			if place(area.Group) == at {
				commands = append(commands, m.inside(menu, wm.Command{ID: "area." + area.ID, Title: area.Title, Detail: area.About, Group: group,
					Run: func() tea.Cmd { return menu.Menu(m.kit, area.ID, "") }}))
			}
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
