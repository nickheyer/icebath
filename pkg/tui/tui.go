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
	// Command is the ID for the command that opens the screen from the palette, the keys and the bar. Empty uses open.<ID>
	Command string
	Title   string
	Short   string
	// Group is the palette heading for the screen, one of the Group constants, and Order sorts the screens under that heading, lower
	// first. A screen with an empty Group is listed under More
	Group string
	Order int
	Slash []string
	// Aliases lists more slash command names for the screen. The slash list, /help and the palette leave them out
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
	// Follows maps each followed setting key to a function that runs with the setting value as YAML when the app starts and again
	// whenever the value changes
	Follows map[string]func(kit *Kit, value string) tea.Cmd
	// Area is the settings section key when the screen is the page for an area. The screen is then one area in the settings menu: the
	// palette, its slash commands, Kit.Open and the menu itself show it there, and the palette lists it under the menu name followed by
	// the screen title
	Area string
	// Menu opens the settings menu on the area with the section key and passes the argument to that area page. Only the settings menu
	// screen sets Menu
	Menu func(kit *Kit, area, argument string) tea.Cmd
	// Pickers maps each kind of thing to a picker that this screen offers to every other screen
	Pickers map[string]Picker
	// Pages lists the pages inside the screen area for a Settings search to find. A search calls it each time it starts, off the UI
	// thread on a snapshot kit from Still taken when the search started, so Pages may ask a service. profile identifies the profile with
	// the settings on screen
	Pages func(kit *Kit, profile string) []Page
	// Runs once as the app starts, for what a screen learns before anyone opens it
	Start func(kit *Kit) tea.Cmd
	// Values offers the values for one hole in the Usage line while a user completes the slash line, such as the styles for [name]. It
	// runs off the UI loop on a snapshot kit from Still, with the hole text from Usage and the words typed before the hole. Values is
	// nil when every hole takes any text
	Values func(kit *Kit, hole string, words []string) []cards.Offer
	// Reopen makes a new card to replace a card that the screen made under the key in the last run, when the window reopens the windows
	// that the last run kept. The new card receives the saved state (wm.Stateful) before it starts, so its key may differ from the saved
	// key. Reopen returns nil when the key belongs to another screen or the screen stopped making that kind of card, such as a window
	// without a session. state is the state that the old card saved, or nil when the old card has no saved state
	Reopen func(kit *Kit, key string, state json.RawMessage) wm.Card
}

// A page inside an area that a search of Settings finds and opens: the area on that page, the keys on it
type Page struct {
	// Title is the page title, and Trail lists the page titles above it inside the area, outermost first
	Title string
	Trail []string
	// One line saying what is there
	About string
	// More words a search reads, such as the names of what the page shows
	Words string
	// Argument is the text that the screen Open receives after the profile to show this page. An empty Argument shows the main area page
	Argument string
	// Keys lists the keys for the settings with rows or controls on the page, so a setting that a search finds opens this page with its
	// control in focus. A key that ends in a dot covers every key below that prefix
	Keys []string
}

// Pages maps area keys to the Pages lists from every screen that is an area page. It runs off the UI thread on a snapshot kit from Still
func (k *Kit) Pages(profile string) map[string][]Page {
	pages := map[string][]Page{}
	for _, screen := range k.screens {
		if screen.Area != "" && screen.Pages != nil {
			pages[screen.Area] = append(pages[screen.Area], screen.Pages(k, profile)...)
		}
	}
	return pages
}

// Still returns a copy of the kit with its current state on the UI loop, for work off the UI loop such as reading Pages. The copy fixes
// the working folder for the current session, the settings and the screens at their current values, so another thread never reads a
// change that the UI loop makes meanwhile, such as a session that moves into a worktree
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

// Remembered returns the pages last read under the key and reads them again in the background, so the next answer is fresh. A screen with
// pages that take time to find, such as places found by probing this computer, uses it to answer Pages at once. The first call for a key
// waits for its reading. A read function that returns nil keeps the pages from the last reading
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

// Area is one settings menu area in the palette list. ID is its section key, Title is its name, which the palette shows after the menu
// name in the trail to the area, Group is its palette heading and About describes the settings there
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

// groups lists the screen headings in palette order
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
	// Mouse setting that picks the tracking the terminal reports: display.MouseAll, display.MouseClicks or display.MouseOff, and every move
	// when empty
	Mouse string
	// Settings maps each followed setting key to its value in use, as YAML
	Settings map[string]string
	// Read returns the YAML value in use for a setting. The kit calls Read for a setting that a screen added at run time follows when the
	// app did not read that setting at start, and for a changed setting when Shown reports that the changed value is only the form that
	// the settings service shows
	Read func(key string) (string, error)
	// Shown reports whether a YAML value that the settings service shows for a setting differs from the value in use, such as text that
	// refers to a variable like ${NAME} or a masked secret. The kit reads a change with such a value again through Read before the
	// screens that follow the setting receive it
	Shown func(value string) bool
	// ShellEnv returns extra variables, as KEY=value, for the shells in terminal windows. They override this process environment, and
	// each shell reads them when it starts
	ShellEnv func() []string
	// Styles maps each style source, such as the profile styles folder, to the styles it adds beside the kit styles
	Styles map[string][]theme.Theme
	// Background is the terminal background from the last run, LookLight, LookDark or empty, and the first frame uses it until the
	// terminal answers. Remember keeps what the window learns about the background for the next run and runs off the UI loop. A nil
	// Remember keeps nothing
	Background string
	Remember   func(dark bool)
	// Graphics receives the terminal drawing abilities and the picture drawing method each time they change, off the UI loop, so the
	// doctor and the installation report can show them. A nil Graphics receives nothing
	Graphics func(report gfx.Report)
	// Own reports whether the window's server runs in this process, so the replies on that server wait while the window is suspended to
	// the shell
	Own bool
	// Layout has the windows that the last run kept, to reopen when the terminal starts, or nil when there is no saved layout. Keep saves
	// the windows for the next run, off the UI loop a moment after they change and once more when the program ends. A nil Keep saves
	// nothing
	Layout *wm.Layout
	Keep   func(layout wm.Layout)
}

type Kit struct {
	Env     *cards.Env
	WM      *wm.Model
	History cards.History

	*shared
	// mount is the screen that this kit copy mounts as an area page, or nil when the kit shows each screen in a separate dialog
	mount *mount
}

// shared is the state that every kit copy shares
type shared struct {
	// opened keeps the screen that opened the current overlay, the argument the screen received and the overlay itself, so a language
	// change can open the overlay again
	opened struct {
		screen   Screen
		argument string
		card     wm.Card
	}
	screens []Screen
	// reports lists the bar report from each screen, status keeps the status they made last, and restatus is set when a screen asks for
	// the reports to run again
	reports   []func(status *wm.Status)
	status    wm.Status
	restatus  bool
	terminals int
	// own reports whether the window's server runs in this process
	own bool
	// Why the window can't move to the server a profile uses, nil while nothing says (Refuses)
	refuses func(profile, backend, then string) string
	// desk opens and clones sessions and reports their owners. It is nil while no screen shows sessions in windows
	desk SessionDesk
	// settings maps the kit settings by the names that its cards use
	settings map[string]string
	// areas lists the settings menu areas from the last reading, and is nil before the first reading
	areas []Area
	// saved maps action IDs to their saved keys, values maps each followed setting key to its last known value as YAML, and read reads
	// a setting value that is missing from values
	saved  map[string][]string
	values map[string]string
	read   func(key string) (string, error)
	// shown reports whether a changed value is only the form that the settings service shows and not the value in use. It is nil when
	// every value is the value in use
	shown func(value string) bool
	// changes counts the changes to the screens and the areas, and the cached command list is keyed by this count
	changes uint64
	// indicator is the busy indicator for every spinner. Empty uses the wheel from the current style
	indicator string
	// notify is the desktop notification mode, notes counts the notifications sent, and notifying is the notifier for this terminal, nil
	// until read (attention.go)
	notify    string
	notes     int
	notifying *tty.Notifier
	// picked caches the screen pickers by kind from the last gathering, with the change count from that gathering. A gathering never
	// changes after it is made, so a kit copy made for work off the UI loop reads the gathering that existed when the copy was made
	picked struct {
		ok      bool
		changes uint64
		byKind  map[string]Picker
	}
	// looking keeps the style on the window and what the terminal reported about its background
	looking looking
	// background tracks how the window learns whether the terminal background is light or dark (background.go)
	background background
	// graphics keeps the function that receives the terminal drawing report and the last report that it received
	graphics struct {
		tell func(report gfx.Report)
		told string
	}
}

// mount tracks a screen that mounts as an area page: the hub that received its first view, and whether its Open returned. After Open
// returns, its kit shows later views in separate dialogs again
type mount struct {
	hub  *cards.Hub
	done bool
}

// Followed returns the sorted keys for every setting that the screens follow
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

// Changed sends the new YAML value to every screen that follows the setting and notifies every card about the change. When the value is
// only the form that the settings service shows, such as text that refers to a variable like ${NAME}, Changed first reads the value in
// use again off the UI loop, so every follower acts on the resolved value and never on the reference. A value that cannot be read is
// logged and does not reach any follower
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

// Set sets a kit setting under the name that its cards use and notifies every card about the change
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

// endMsg ends the app from outside the window when its context is cancelled. The window closes the same way it closes when the user quits
type endMsg struct{}

func Theme(name string) tea.Cmd {
	return func() tea.Msg {
		return ThemeMsg{Name: name}
	}
}

// Applies the saved style again after a source replaces the app styles, using the current version from the sources. While the sources
// lack the saved style, the current style stays as long as they still have it, otherwise the default style applies. A kit style is left
// to the code that follows the saved setting. The light style replaces the saved style when the look calls for the light style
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

// Async runs work off the UI loop, then runs the function that work returns on the UI loop, and every card then draws again because its
// content may have changed. Work that found nothing to apply returns nil. Then nothing reaches the UI loop and no card draws again, so a
// frequent rereading costs the app nothing while the data stays the same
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

// applyToMsg carries work from AsyncTo and ApplyTo to the UI loop: the function to run there and the card that shows its result
type applyToMsg struct {
	card  wm.Card
	apply func() tea.Cmd
}

// AsyncTo is Async for work with a result that only one card shows, such as a view that rereads its data often. The function that the work
// returns runs on the UI loop. Then the card, or the hub or menu that contains it, reads its content again and draws again, while every
// other card keeps its last drawing, however many windows are open. Work that found nothing to apply returns nil, and then nothing reaches
// the UI loop. Work with a result that other cards show too, such as a saved setting, goes through Async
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

// rereadMsg carries a Reread result to the UI loop: the function that checks the reading result there, and the card that shows it
type rereadMsg struct {
	card wm.Card
	take func() bool
}

// Reread is AsyncTo for a reading that mostly finds the content its card already shows, such as the data that a card reads when it opens
// or rereads after a followed value changed. The function that the work returns runs on the UI loop, where the current card content is
// known, and reports whether it changed anything the card shows. The card draws again only when that function returns true. A reading
// that matches the current card content, or that a later reading overtook, draws nothing and does not wake any frame. The check runs on
// the UI loop and not where the work ran, so it compares the result with the card content at arrival and not with the content when the
// reading began
func Reread(card wm.Card, work func() func() bool) tea.Cmd {
	return func() tea.Msg {
		take := work()
		if take == nil {
			return nil
		}
		return rereadMsg{card: card, take: take}
	}
}

// behindMsg carries the function that Behind returns to the UI loop, where it runs without a redraw
type behindMsg func() tea.Cmd

// Behind is Async for work that does not change any card content directly, such as the wait between two readings. The function that the
// work returns runs on the UI loop without a redraw, so it only reads app state and returns the next step. Any later step that changes
// card content reaches the card as separate work, through Async or AsyncTo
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

// ApplyBehind is Apply for a change that no card shows directly, such as the data for a list kept off screen. It runs on the UI loop
// without a redraw, so any visible change that it makes draws through its own call, such as Restatus or a Touch
func (k *Kit) ApplyBehind(apply func() tea.Cmd) {
	k.Env.Send(behindMsg(apply))
}

// ApplyTo is Apply for a change that only one card shows. Only that card draws again, and every other card keeps its last drawing
func (k *Kit) ApplyTo(card wm.Card, apply func() tea.Cmd) {
	if card == nil {
		k.Apply(apply)
		return
	}
	k.Env.Send(applyToMsg{card: card, apply: apply})
}

// While returns a function that gives the context for the data that a view reads on the hub. The context ends when the hub leaves the
// screen, so an active reading for a page that the user left stops and does not keep running in the background. The next request after
// that makes a new context. The view asks for the context on the UI loop when a reading starts. The code that takes the reading discards
// its result after the context ended and reads again when the page returns, because a stopped reading has no valid answer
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

// Hub makes the hub for a separate dialog with root as its first view
func (k *Kit) Hub(key string, root wm.Card) *cards.Hub {
	return cards.NewHub(k.Env, key, root, k.WM.Size)
}

// Show shows the first view for a screen: as its area page when the settings menu opens it, otherwise in a separate dialog. Open calls it
// before it returns
func (k *Kit) Show(key string, root wm.Card) (*cards.Hub, tea.Cmd) {
	hub := k.Hub(key, root)
	if k.mount != nil && !k.mount.done && k.mount.hub == nil {
		k.mount.hub = hub
		return hub, nil
	}
	return hub, k.WM.ShowOverlay(hub)
}

// Mount opens the screen with the given Area as that area page and passes it the argument. It returns the hub that received the first view
// and the command that Open returned. It returns false when no screen has that Area, and a nil hub when the screen showed nothing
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
	if k == nil || k.shared == nil {
		return
	}
	k.areas = slices.Clone(areas)
	k.changes++
}

// menu returns the settings menu screen, or false while no screen sets Menu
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

// Count of the changes to the screens and the areas so far, so what is worked out of the screens, such as which areas have a page or which
// settings a picker keeps together, is worked out again only once it moved
func (k *Kit) Changes() uint64 {
	if k == nil || k.shared == nil {
		return 0
	}
	return k.changes
}

// Add adds screens while the app runs, such as plugin widgets, after the screens from app start so their slash commands win. An added
// screen replaces a screen with the same ID. Each screen is readied like a startup screen: its keys, the keys saved for them, its keymap
// contexts and actions, the settings it follows and its Start work
func (k *Kit) Add(screens ...Screen) (tea.Cmd, error) {
	var cmds []tea.Cmd
	var errs []error
	for _, screen := range screens {
		// An action that was dropped with its own keys comes back with those keys, which are newer than the keys saved at app start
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

// actionsOf returns the IDs for the actions that a screen adds to the keymap: the action that opens it, then the screen actions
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

// ready registers a screen in the keymap: the action that opens it, its Where contexts and its actions. It returns the IDs for those
// actions, or the error when a context cannot be added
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

// follow sends the screen the value for each setting that it follows: the known value, otherwise a value read off the UI thread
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

// open opens a screen. An area page opens through the settings menu on that area, and any other screen opens through its own Open. The
// kit keeps the overlay that the screen put up together with the screen and the argument, so a language change opens the overlay again
// in the new language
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

// Picker returns the picker for the kind in a setting's Picks and leaves the argument after the kind to the picker. It returns false when
// no screen offers that kind. Every setting row with a kind asks for a picker, so the pickers are gathered by kind once and again only
// after the screens change. For each kind, the first screen in screen order wins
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

// Choose opens the picker for the kind in picks over the hub. When picks has an argument after the kind and ask.Of is empty, the picker
// receives that argument as the subset to list. It returns false when no screen offers that kind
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

// PickOf splits a setting's Picks, written kind:argument, into the kind of thing to pick and the subset that the picker lists, such as
// model:openrouter for only the OpenRouter models. Only the picker reads the argument. An empty argument lists every item for the kind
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

// TerminalProgram makes a terminal window that runs a program with its arguments in the window working folder without a shell, such as
// the user's editor on a file. The window closes when the program succeeds and stays open with the program output when it fails. done
// runs once with the program result: how it ended and the text it left on the screen, or the fact that it did not start or that its
// window closed while it ran
func (k *Kit) TerminalProgram(argv []string, done func(cards.TerminalEnd) tea.Cmd) *cards.Terminal {
	k.terminals++
	t := cards.NewTerminalArgv(k.Env, k.terminals, k.Env.WorkDir(), argv)
	t.OnEnd = done
	return t
}

// Move sets the working folder for the terminal views and the sessions it starts, which every reader takes from Env.WorkDir. The process
// working folder never changes. When the move fails, the terminal stays in its old folder and the error explains why. The caller checks
// the folder off the UI loop first, so the check here finds it in the disk cache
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

// Restatus makes the bar run every report again before its next drawing, for a screen with a changed part of the bar
func (k *Kit) Restatus() {
	k.restatus = true
	k.WM.BarChanged()
}

// Owner describes the process that runs a session, in the session store terms: its key, empty while no process runs the session, its
// pid, its purpose (window, server or command), its computer, and whether it is the process that answers this terminal
type Owner struct {
	Process, Purpose, Host string
	Pid                    int32
	Here                   bool
}

// SessionDesk is the session window service for every screen that lists or opens sessions
type SessionDesk interface {
	// Open opens the profile session in a new window, or focuses the window that shows it. An empty profile selects the current profile
	Open(profile, id string) tea.Cmd
	// Clone clones the profile session into a new session for this terminal and shows it in a new window
	Clone(profile, id string) tea.Cmd
	// RunBy returns one line about the process that runs the session when this terminal may not write the session, or an empty string
	// when this terminal is allowed to write it. owner is nil when the screen has not read an owner
	RunBy(id string, owner *Owner) string
	// Runner returns the same information in a few words for a list column
	Runner(id string, owner *Owner) string
	// Whether another terminal holds the session the server runs, so what it asks is that terminal's to answer
	HeldElsewhere(id string) bool
	// Watch calls tell on the UI loop each time the set of sessions on the server changes, until the returned function is called
	Watch(tell func() tea.Cmd) func()
	// Count that moves each time what the server runs or what the windows here show changes
	Version() uint64
	// Name returns what this terminal calls the session everywhere, from the title and the first message that a screen read for it and from
	// the windows' knowledge. It is never empty and never the session's id.
	Name(id, title, first string) string
}

// Sets what opens, clones and tells the owner of sessions for every screen
func (k *Kit) SetSessionDesk(desk SessionDesk) { k.desk = desk }

// OpenSession opens the profile session in a new window, or focuses the window that shows it. An empty profile selects the current
// profile
func (k *Kit) OpenSession(profile, id string) tea.Cmd {
	if k.desk == nil || id == "" {
		return nil
	}
	return k.desk.Open(profile, id)
}

// CloneSession clones the profile session into a new session for this terminal and shows it in a new window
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

// OwnServer reports whether the window's server runs in this process
func (k *Kit) OwnServer() bool { return k.shared != nil && k.own }

// Sets what says why the window can't move to the server a profile uses
func (k *Kit) SetRefusing(refuses func(profile, backend, then string) string) { k.refuses = refuses }

// Refuses explains why the window cannot move to the profile with the server at backend, or to the profile's saved server when backend
// is empty. It returns one line that identifies the active work on this terminal's own server that the move would abandon, ending with
// "then " and the next step. It returns an empty string when the move is possible. It asks the server, so callers run it off the UI loop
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

// WatchSessions calls tell on the UI loop each time the set of sessions on the server changes, until the returned function is called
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

// Sessioned is a card that shows one agent session, such as a session window
type Sessioned interface {
	// Session returns the ID for the session on screen, or an empty string before the card has a session
	Session() string
	// Profile returns the profile for the session on screen. Requests about the session include this profile
	Profile() string
}

// Sessions lists the sessions that windows in every space show, with the focused session first
func (k *Kit) Sessions() []string {
	var out []string
	for _, shown := range k.Shown() {
		out = append(out, shown.ID)
	}
	return out
}

// A session a window shows and the profile it runs on
type Shown struct{ ID, Profile string }

// Shown lists the sessions that windows in every space show, with their profiles, each session once and the focused session first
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

// historyKept is the maximum number of prompts that the app remembers, so the history of a long run never grows without end. The app
// drops the oldest prompts past that number
const historyKept = 1000

func (h *history) Add(entry cards.Entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = append(slices.DeleteFunc(h.entries, func(e cards.Entry) bool { return e.Text == entry.Text }), entry)
	if over := len(h.entries) - historyKept; over > 0 {
		// The kept entries move into a new slice of the right size, so the memory for the dropped entries is freed
		h.entries = slices.Clone(h.entries[over:])
	}
}

// Window is the window for the screens. New makes it, and its Run method runs it on a terminal
type Window struct {
	model   *model
	options Options
}

// New makes the window for the screens: its keymap with the action that opens each screen, the contexts and actions that each screen
// adds, the saved keys over them, and the result of each screen's first followed setting values. When the keymap refuses a screen, New
// returns that error and no window
func New(ctx context.Context, screens []Screen, options Options) (*Window, error) {
	m, err := newModel(ctx, screens, options)
	if err != nil {
		return nil, err
	}
	return &Window{model: m, options: options}, nil
}

// Run makes the window for the screens and runs it on the terminal until the user quits or the context ends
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
	// Picture data for the terminal is written ahead of the next frame in write order, and the program learns when the pictures are ready
	m.kit.Env.Graphics.Writing(program, program.Send)
	// Each picture placed by position is drawn together with the frame that shows it (pictures.go), and the images the pictures gave the
	// terminal are deleted before the session is given back
	m.pictures.hand = program.Pictures
	program.OnRelease(m.kit.Env.Graphics.Forget, m.kit.Env.Graphics.Wipe)
	// The shared memory that drawn images used on this machine is released after the program ends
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
	// A window panic goes into the log with its stack trace before Bubble Tea gives the terminal back and prints the panic only to the terminal
	program.OnPanic(func(value any) {
		log.Error().Str("panic", fmt.Sprint(value)).Str("stack", string(debug.Stack())).Msg("The icebath terminal crashed")
	})
	// A stop signal from outside suspends the window to the shell with the line the key that suspends it writes
	program.SuspendLine(m.suspended)
	frames.start(program.Send)
	defer context.AfterFunc(ctx, func() { program.Send(endMsg{}) })()
	_, err := program.Run()
	// The window layout at quit is saved for the next run. A window that ended on a failure does not save its layout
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
	// kept has the windows that the last run kept, to reopen when the window starts. It is nil after reopening or when no layout was
	// saved
	kept *wm.Layout
	// keep saves the windows for the next run and is nil when the windows are not saved, and keeping reports whether a save waits to run
	keep    func(layout wm.Layout)
	keeping bool
	// followed batches the commands that the following screens made from their first setting values
	followed tea.Cmd
	// Frame rate readout and frame log, nil while neither is on
	frames *meter
	// pictures tracks the pictures that the terminal places by screen position (pictures.go)
	pictures *stage
	// listed caches the commands from the last listing of screens and areas, with the change count from that listing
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
	// The style sources from app start go first, sorted by name, so their styles win over sources that arrive later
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
	// The first frame uses the background from the last run until the terminal reports its current background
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
	// A saved key for an action that no screen has added waits for the screen that brings the action, and Add then applies the key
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

// Init starts the window: the screens, their Start work, and the questions in the single terminal handshake beside the renderer
// handshake, which ask whether the terminal background is light or dark and which images the terminal draws
func (m *model) Init() tea.Cmd {
	return tea.Batch(m.kit.WM.Init(), m.followed, m.space(), m.startup(), m.kit.askLook(), m.kit.Env.Graphics.Probe())
}

// layoutRest is how long the windows stay unchanged before the kit saves a layout change, so a burst of changes is written once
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
		// Without job control, the window cannot suspend to the shell, so icebath shows the user a message instead
		return m, m.kit.WM.Toast(suspendRefused(), wm.Warn, wm.DefaultToastTTL)
	case tea.ResumeMsg:
		// Back from the shell, after which the terminal may have other colors, as one left suspended overnight turns dark with the system
		_, cmd := m.kit.WM.Update(msg)
		return m, tea.Batch(cmd, m.kit.askLook())
	case uv.KittyGraphicsEvent, uv.CellSizeEvent, uv.PixelSizeEvent, uv.PrimaryDeviceAttributesEvent, uv.UnknownCsiEvent:
		// The terminal answered about the images it draws. When that answer changes, every card that draws an image draws again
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
		// The terminal releases picture memory together with the cards, and the visible pictures are laid out again when they show
		m.kit.Env.Graphics.Shed(msg.All)
	case tty.ColorAnswerMsg:
		// The terminal answer to a color query, unchanged and read in full (background.go)
		return m, m.kit.colorAnswer(msg)
	case tea.BackgroundColorMsg:
		// Where the program cannot read the full answer, such as on the Windows console, the answer comes from the Bubble Tea parser
		return m, m.kit.answered(msg.Color, false)
	case tea.ForegroundColorMsg:
		return m, m.kit.answered(msg.Color, true)
	case uv.DarkColorSchemeEvent:
		// The terminal reports a change in its color scheme, where it supports that report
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
		// No visible content changed, so the window manager receives nothing and keeps its last drawn screen
		return m, msg()
	case applyToMsg:
		cmd := msg.apply()
		// The cards read their content again at their next drawing, and only the card for this work draws now
		cards.Stir()
		return m, tea.Batch(cmd, m.kit.WM.Touch(msg.card))
	case rereadMsg:
		// A reading that changed nothing does not reach any card, like work from Behind. A reading that changed something draws its card,
		// like work from AsyncTo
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

// DirectLines passes the composed ultraviolet cell grid to tty.Program without ANSI text serialization.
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
	// No picture stays on the screen or in terminal memory after the window closes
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

// suspended returns the line that the window writes to the terminal when it suspends to the shell: how to resume it and, when the window's
// server runs in this process, a note that active replies wait meanwhile
func (m *model) suspended() string {
	line := "\n" + lang.T("icebath suspended. Run `fg` to resume.")
	if m.kit.own {
		line += " " + lang.T("Active replies are paused.")
	}
	return line
}

// suspendRefused explains why the window could not suspend to the shell: Windows has no job control, and elsewhere the shell that started
// icebath lacks job control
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

// commandOf returns the ID for the command that opens the screen: its Command, otherwise open. followed by its ID
func commandOf(screen Screen) string { return cmp.Or(screen.Command, "open."+screen.ID) }

// inside titles a command that opens a place inside the settings menu with the trail to that place, the same trail that the menu frame
// shows when the place is open: the menu name, the theme forward mark, then the place name. The trail is built each time it shows, so it
// follows the language and the theme. A menu without a name leaves the place under its own name.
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

// list returns the commands for the screens under their headings, the settings menu areas and the app commands
func (m *model) list() []wm.Command {
	commands := []wm.Command{
		{ID: "interrupt", Run: m.interrupt},
	}
	// Screens go under their headings, in heading order and then screen order. A screen without a Title stays out of the palette, so
	// settings-only areas appear only in the Settings search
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
