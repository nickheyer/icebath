package cards

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// MaxStashed limits the number of prompts retained per session stash; pushing past it drops the oldest.
	MaxStashed = 20
	// stashChipBytes limits total chip text bytes loaded from a stash file; newer prompts take priority.
	stashChipBytes = 4 << 20
	// stashKept is how long unused session stash files remain on disk.
	stashKept = 90 * 24 * time.Hour
)

// Stashed represents a stashed prompt with its text, cursor offset, paste chips, attached images, and timestamp.
type Stashed struct {
	Text   string        `json:"text"`
	Cursor int           `json:"cursor"`
	Chips  []Chip        `json:"chips,omitempty"`
	Files  []StashedFile `json:"files,omitempty"`
	// At is the stash timestamp in Unix milliseconds.
	At int64 `json:"at"`
}

// StashedFile represents an image attached to a stashed prompt, reloaded from Path when data is nil.
type StashedFile struct {
	Path  string `json:"path"`
	Media string `json:"media"`
	data  []byte
}

// blank reports whether the stashed entry has neither non-whitespace text nor attached images.
func (s Stashed) blank() bool {
	return strings.TrimSpace(s.Text) == "" && len(s.Files) == 0
}

// Stash stores stashed prompts (newest first) and tracks stash browser panel state.
type Stash struct {
	entries []Stashed
	open    bool
	at      int
	rev     int
}

// StashStep describes the outcome of pressing the stash shortcut.
type StashStep int

const (
	// Nothing typed and stash is empty.
	StashNothing StashStep = iota
	// Current prompt was stashed.
	StashKept
	// Single stashed prompt was restored.
	StashBack
	// Stash browser panel opened.
	StashBrowse
	// Open stash browser panel closed.
	StashClosed
)

// Len returns the number of stashed prompts.
func (s *Stash) Len() int { return len(s.entries) }

// Items returns a copy of stashed prompts, newest first.
func (s *Stash) Items() []Stashed { return slices.Clone(s.entries) }

// Push prepends entry and closes the panel, returning false if blank and dropping the oldest beyond MaxStashed.
func (s *Stash) Push(entry Stashed) bool {
	if entry.blank() {
		return false
	}
	entry.Chips, entry.Files = slices.Clone(entry.Chips), slices.Clone(entry.Files)
	s.entries, s.rev = append([]Stashed{entry}, s.entries...), s.rev+1
	if len(s.entries) > MaxStashed {
		clear(s.entries[MaxStashed:])
		s.entries = s.entries[:MaxStashed]
	}
	s.Close()
	return true
}

// Pop removes and returns the prompt at index i (0 is newest), closing the panel when empty.
func (s *Stash) Pop(i int) (Stashed, bool) {
	if i < 0 || i >= len(s.entries) {
		return Stashed{}, false
	}
	entry := s.entries[i]
	s.entries, s.rev = slices.Delete(s.entries, i, i+1), s.rev+1
	if len(s.entries) == 0 {
		s.open = false
	}
	s.at = s.clamp(s.at)
	return entry, true
}

// Clear removes all stashed prompts and closes the panel.
func (s *Stash) Clear() {
	s.entries, s.rev = nil, s.rev+1
	s.Close()
}

// under appends persisted prompts below in-memory prompts up to MaxStashed, skipping blank entries.
func (s *Stash) under(older []Stashed) {
	for _, entry := range older {
		if len(s.entries) >= MaxStashed {
			return
		}
		if !entry.blank() {
			s.entries, s.rev = append(s.entries, entry), s.rev+1
		}
	}
}

// clamp restricts index at to valid stash bounds, or 0 when empty.
func (s *Stash) clamp(at int) int {
	if len(s.entries) == 0 {
		return 0
	}
	return max(0, min(at, len(s.entries)-1))
}

// Open opens the stash browser panel on the newest prompt, returning false when empty.
func (s *Stash) Open() bool {
	if len(s.entries) == 0 {
		return false
	}
	s.open, s.at = true, 0
	return true
}

// Opened reports whether the stash browser panel is open with at least one entry.
func (s *Stash) Opened() bool { return s.open && len(s.entries) > 0 }

// Close closes the stash browser panel and resets the highlight to index 0.
func (s *Stash) Close() {
	s.open, s.at = false, 0
}

// Move shifts the panel highlight by delta within valid bounds and returns the new index.
func (s *Stash) Move(delta int) int {
	s.at = s.clamp(s.at + delta)
	return s.at
}

// Highlighted returns the currently highlighted prompt index (0 is newest).
func (s *Stash) Highlighted() int { return s.at }

// Delete removes the highlighted prompt and closes the panel if the stash becomes empty.
func (s *Stash) Delete() bool {
	if len(s.entries) == 0 {
		return false
	}
	at := s.clamp(s.at)
	s.entries, s.rev = slices.Delete(s.entries, at, at+1), s.rev+1
	if len(s.entries) == 0 {
		s.Close()
		return true
	}
	s.at = s.clamp(at)
	return true
}

// Take removes and returns the highlighted prompt and closes the panel.
func (s *Stash) Take() (Stashed, bool) {
	if len(s.entries) == 0 {
		return Stashed{}, false
	}
	entry, ok := s.Pop(s.clamp(s.at))
	s.Close()
	return entry, ok
}

// Step applies one stash key press: closes an open panel, stashes non-blank drafts, restores a single entry, or opens the browser.
func (s *Stash) Step(draft Stashed) (StashStep, Stashed) {
	if s.open {
		s.Close()
		return StashClosed, Stashed{}
	}
	if !draft.blank() {
		s.Push(draft)
		return StashKept, Stashed{}
	}
	switch len(s.entries) {
	case 0:
		return StashNothing, Stashed{}
	case 1:
		entry, _ := s.Pop(0)
		return StashBack, entry
	}
	s.Open()
	return StashBrowse, Stashed{}
}

// stashedAgo formats the elapsed time since at in the active window locale.
func stashedAgo(at int64, now time.Time) string {
	seconds := int(now.Sub(time.UnixMilli(at)) / time.Second)
	number := lang.Window().Number
	switch {
	case seconds < 10:
		return lang.T("just now")
	case seconds < 90:
		return lang.T("%ss ago", number(seconds))
	}
	minutes := seconds / 60
	switch {
	case minutes < 60:
		return lang.T("%s min ago", number(minutes))
	case minutes < 48*60:
		return lang.T("%sh ago", number(minutes/60))
	}
	days := minutes / (24 * 60)
	return lang.N(days, "%s day ago", "%s days ago", number(days))
}

// StashPath returns the stash file path for session under dir, sanitizing path separators and colons.
func StashPath(dir, session string) string {
	name := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, session)
	return filepath.Join(dir, name+".json")
}

// readStash loads valid stashed prompts from path up to MaxStashed, capping chip text at stashChipBytes.
func readStash(path string) ([]Stashed, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var read []Stashed
	if err := json.Unmarshal(data, &read); err != nil {
		return nil, err
	}
	var kept []Stashed
	budget := stashChipBytes
	for _, entry := range read {
		if entry.blank() || len(kept) == MaxStashed {
			continue
		}
		var chips []Chip
		for _, chip := range entry.Chips {
			if budget -= len(chip.Text); budget >= 0 {
				chips = append(chips, chip)
			}
		}
		entry.Chips = chips
		entry.Cursor = max(entry.Cursor, 0)
		kept = append(kept, entry)
	}
	return kept, nil
}

// stashData marshals entries to JSON, or returns nil to delete the file when empty or unencodable.
func stashData(entries []Stashed) []byte {
	if len(entries) == 0 {
		return nil
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return nil
	}
	return data
}

// draftStashed snapshots the active prompt text, cursor, paste chips, and attachments as a Stashed entry.
func (c *Composer) draftStashed() Stashed {
	text := c.ta.Value()
	entry := Stashed{Text: text, Cursor: c.snap().cursor, Chips: c.pastesIn(text), At: time.Now().UnixMilli()}
	for _, a := range c.attachments {
		entry.Files = append(entry.Files, StashedFile{Path: a.Path, Media: a.Media, data: a.Data})
	}
	return entry
}

// StashIn binds the stash to session under dir, loading persisted entries asynchronously and sweeping expired files.
func (c *Composer) StashIn(dir, session string) tea.Cmd {
	path := ""
	if dir != "" && session != "" {
		path = StashPath(dir, session)
	}
	if path == c.stashPath {
		return nil
	}
	moving := c.stashPath == ""
	c.stashPath = path
	c.stashRead++
	if !moving {
		// Previous session entries are already persisted in its stash file.
		c.stash.Clear()
	}
	if path == "" {
		return nil
	}
	read, ghost := c.stashRead, c.ghost()
	return func() tea.Msg {
		var older []Stashed
		var err error
		if !ghost {
			older, err = readStash(path)
			// The subsequent write refreshes the file's mtime so Sweep preserves this session.
			fsx.Sweep(dir, stashKept)
		}
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			if read != c.stashRead {
				return nil
			}
			if err != nil {
				return wm.Notify(lang.T("Could not load this session's drafts. %s", strs.Full(lang.Error(err))), wm.Warn)
			}
			c.stash.under(older)
			return c.keepStash()
		}}
	}
}

// keepStash persists the stash to the bound session file off the UI loop.
func (c *Composer) keepStash() tea.Cmd {
	if c.stashPath == "" || c.ghost() {
		return nil
	}
	return c.drafts.keep(c.stashPath, stashData(c.stash.entries))
}

// Stashing reports whether the stash browser panel is currently open.
func (c *Composer) Stashing() bool { return c.stash.Opened() }

// PutAside returns a copy of all stashed prompts, newest first.
func (c *Composer) PutAside() []Stashed { return c.stash.Items() }

// keyOr returns the display shortcut for action id, or command if unbound.
func (c *Composer) keyOr(id, command string) string {
	if key := c.keys.Display(id); key != "" {
		return key
	}
	return command
}

// emptied clears the prompt and resets undo/redo and history ring state.
func (c *Composer) emptied() {
	c.revision++
	c.forget()
	c.leaveRing()
	c.ta.Reset()
	c.comp, c.quiet = nil, ""
}

// pressStash handles the stash shortcut: stashes the prompt, restores a lone entry, or toggles the browser panel.
func (c *Composer) pressStash() tea.Cmd {
	if c.search != nil {
		return nil
	}
	c.comp = nil
	step, back := c.stash.Step(c.draftStashed())
	switch step {
	case StashKept:
		return c.putAside()
	case StashBack:
		return c.bringBack(back)
	}
	return nil
}

// putAside clears the stashed prompt and attachments and notifies the user with the restore shortcut.
func (c *Composer) putAside() tea.Cmd {
	c.attachments = nil
	c.emptied()
	said := lang.T("Draft saved. %s restores it.", c.keyOr("composer.stash", "/stash"))
	return tea.Batch(c.persist(), c.keepStash(), wm.Notify(said, wm.Info))
}

// StashPrompt stashes the current prompt or notifies the user if blank.
func (c *Composer) StashPrompt() tea.Cmd {
	if c.search != nil {
		return nil
	}
	if !c.stash.Push(c.draftStashed()) {
		return wm.Notify(lang.T("No text to save as a draft."), wm.Info)
	}
	return c.putAside()
}

// Unstash restores the stashed prompt at index i, or notifies the user if out of range.
func (c *Composer) Unstash(i int) tea.Cmd {
	entry, ok := c.stash.Pop(i)
	if !ok {
		return c.missing(i)
	}
	return c.bringBack(entry)
}

// DropStashed deletes the stashed prompt at index i, or notifies the user if out of range.
func (c *Composer) DropStashed(i int) tea.Cmd {
	entry, ok := c.stash.Pop(i)
	if !ok {
		return c.missing(i)
	}
	said := lang.T("Deleted draft: %s", entry.Text)
	return tea.Batch(c.keepStash(), wm.Notify(said, wm.Info))
}

// ClearStash deletes all stashed prompts and reports the count.
func (c *Composer) ClearStash() tea.Cmd {
	n := c.stash.Len()
	if n == 0 {
		return wm.Notify(lang.T("No saved drafts."), wm.Info)
	}
	c.stash.Clear()
	said := lang.N(n, "Deleted %s draft.", "Deleted %s drafts.", lang.Window().Number(n))
	return tea.Batch(c.keepStash(), wm.Notify(said, wm.Info))
}

// BrowseStash opens the stash browser panel, or notifies the user if empty.
func (c *Composer) BrowseStash() tea.Cmd {
	if !c.stash.Open() {
		return wm.Notify(lang.T("No saved drafts. %s saves the current message.", c.keyOr("composer.stash", "/stash")), wm.Info)
	}
	c.comp = nil
	return nil
}

// missing returns a warning notification when stash index i does not exist.
func (c *Composer) missing(i int) tea.Cmd {
	if n := c.stash.Len(); n > 0 {
		number := lang.Window().Number
		return wm.Notify(lang.N(n, "Draft %[1]s does not exist. There is only %[2]s saved draft.",
			"Draft %[1]s does not exist. There are only %[2]s saved drafts.", number(i+1), number(n)), wm.Warn)
	}
	return wm.Notify(lang.T("No saved drafts."), wm.Info)
}

// stashKey handles navigation, deletion, restoration, and closing within the stash browser panel.
func (c *Composer) stashKey(id string) tea.Cmd {
	switch id {
	case "stash.up":
		c.stash.Move(-1)
	case "stash.down":
		c.stash.Move(1)
	case "stash.close":
		c.stash.Close()
	case "stash.delete":
		if c.stash.Delete() {
			return c.keepStash()
		}
	case "stash.restore":
		if entry, ok := c.stash.Take(); ok {
			return c.bringBack(entry)
		}
	}
	return nil
}

// bringBack replaces the prompt with entry, stashing any current draft and reloading uncached image files.
func (c *Composer) bringBack(entry Stashed) tea.Cmd {
	var cmds []tea.Cmd
	if c.stash.Push(c.draftStashed()) {
		cmds = append(cmds, wm.Notify(lang.T("Saved your current text as a draft."), wm.Info))
	}
	c.attachments = nil
	c.revision++
	c.forget()
	c.leaveRing()
	c.comp, c.quiet = nil, ""
	c.restore(composerSnap{value: entry.Text, cursor: entry.Cursor})
	c.retake(entry.Chips)
	for _, file := range entry.Files {
		if file.data != nil {
			c.attachments = append(c.attachments, attachment{Path: file.Path, Media: file.Media, Data: file.data})
			continue
		}
		cmds = append(cmds, c.attach(file.Path))
	}
	return tea.Batch(append(cmds, c.persist(), c.keepStash())...)
}

// returning reports whether StashReturn is enabled in Composer.Settings.
func (c *Composer) returning() bool {
	if c.Settings == nil {
		return false
	}
	on, err := strconv.ParseBool(c.Settings()[StashReturn])
	return err == nil && on
}

// stashHint returns the empty-prompt hint for restoring or browsing stashed drafts when idle.
func (c *Composer) stashHint() string {
	if c.busy {
		return ""
	}
	key := c.keyOr("composer.stash", "/stash")
	switch n := c.stash.Len(); n {
	case 0:
		return ""
	case 1:
		return lang.T("Restore draft: %s", key)
	default:
		return lang.N(n, "Browse %[2]s draft: %[1]s", "Browse %[2]s drafts: %[1]s", key, lang.Window().Number(n))
	}
}

// stashShot caches the rendered stash panel and all inputs it depends on.
type stashShot struct {
	ok           bool
	rev, at, top int
	w, h         int
	themed, keys uint64
	language     uint64
	second       int64
	grip         Grip
	rows         []string
	items        []int
	bar          panelBar
}

// stashLines is the maximum draft body lines shown before scrolling in the stash panel.
const stashLines = 2 * popupRows

// stashRows renders the stash browser panel (header, wrapped entries, footer shortcuts, and scrollbar), reusing cached output when unchanged.
func (c *Composer) stashRows(w, h int) ([]string, []int) {
	now := time.Now()
	key := stashShot{ok: true, rev: c.stash.rev, at: c.stash.Highlighted(), top: c.stashTop, w: w, h: h, themed: c.themed, keys: c.keys.Version(),
		language: lang.Version(), second: now.Unix(), grip: c.popGrip}
	if s := c.stashed; s.ok && s.rev == key.rev && s.at == key.at && s.top == key.top && s.w == key.w && s.h == key.h && s.themed == key.themed &&
		s.keys == key.keys && s.language == key.language && s.second == key.second && s.grip == key.grip {
		return s.rows, s.items
	}
	key.rows, key.items, key.bar = c.stashDrawn(w, h, now)
	key.top = c.stashTop
	c.stashed = key
	return key.rows, key.items
}

// stashDrawn lays out and renders the stash browser panel and its scrollbar.
func (c *Composer) stashDrawn(w, h int, now time.Time) ([]string, []int, panelBar) {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	dim := lipgloss.NewStyle().Foreground(t.TextDim).Background(t.Surface)
	items := c.stash.entries
	at := c.stash.Highlighted()
	lead, text := panelText(w)
	room := max(text-len(lead), 1)
	fill := func(row string) string { return render.Fit(row, w) }
	heading := lang.N(len(items), "%[1]s draft · %[2]s closes", "%[1]s drafts · %[2]s closes",
		lang.Window().Number(len(items)), c.keyOr("composer.stash", "/stash"))
	var head []string
	for _, line := range strings.Split(render.Wrap(heading, room), "\n") {
		head = append(head, dim.Bold(true).Render(fill(lead+line)))
	}
	for range space.Gap {
		head = append(head, base.Render(strings.Repeat(" ", w)))
	}
	// Size index and age columns to their widest values so prompt text aligns.
	agos := make([]string, len(items))
	places, times := 0, 0
	for i, entry := range items {
		agos[i] = stashedAgo(entry.At, now)
		places = max(places, lipgloss.Width(lang.Window().Number(i+1)))
		times = max(times, lipgloss.Width(agos[i]))
	}
	gap := strings.Repeat(" ", render.ColumnGap)
	indent := places + render.ColumnGap + times + render.ColumnGap
	var body []panelLine
	first, last := 0, 0
	for i, entry := range items {
		// Draw the cursor glyph in the mark column when width permits.
		mark := lead
		if i == at && mark != "" {
			mark = t.Glyphs.Cursor + strings.Repeat(" ", max(space.Lead-lipgloss.Width(t.Glyphs.Cursor), 1))
		}
		place := lang.Window().Number(i + 1)
		said := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(render.Untab(entry.Text))
		if strings.TrimSpace(said) == "" {
			said = lang.T("(images only)")
		}
		// Wrap prompt text beside index and age columns, or below them on narrow panels.
		wrapAt, under := room-indent, strings.Repeat(" ", indent)
		if wrapAt < textLeast {
			wrapAt, under = room, ""
		}
		var lines []string
		for _, line := range strings.Split(said, "\n") {
			lines = append(lines, strings.Split(render.Wrap(line, wrapAt), "\n")...)
		}
		stamp := strings.Repeat(" ", places-lipgloss.Width(place)) + place + gap + agos[i] + strings.Repeat(" ", times-lipgloss.Width(agos[i])) + gap
		rows := []string{mark + stamp + lines[0]}
		if under == "" {
			rows = []string{mark + strings.TrimRight(stamp, " ")}
			for _, line := range lines {
				rows = append(rows, lead+line)
			}
		} else {
			for _, line := range lines[1:] {
				rows = append(rows, lead+under+line)
			}
		}
		if i == at {
			first = len(body)
		}
		for _, row := range rows {
			body = append(body, panelLine{text: base.Render(row), plain: row, item: i, lit: i == at})
		}
		if i == at {
			last = len(body) - 1
		}
		// Separate stashed entries with a blank line.
		if i < len(items)-1 {
			body = append(body, panelLine{item: -1})
		}
	}
	var legend []string
	for _, id := range []string{"stash.up", "stash.down", "stash.restore", "stash.delete", "stash.close"} {
		if key := c.keys.Display(id); key != "" {
			legend = append(legend, stashStep(id, key))
		}
	}
	var foot []string
	if len(legend) > 0 {
		for range space.Gap {
			foot = append(foot, base.Render(strings.Repeat(" ", w)))
		}
		for _, line := range strings.Split(render.Wrap(strings.Join(legend, " · "), room), "\n") {
			foot = append(foot, dim.Render(fill(lead+line)))
		}
	}
	// Scroll the highlighted entry into view when selection or stash contents change.
	if seen := [2]int{c.stash.rev, at}; seen != c.stashSeen {
		c.stashSeen = seen
		rows := min(len(body), stashLines, max(h-space.Gap-2*space.InsetY-len(head)-len(foot), 1))
		if last >= c.stashTop+rows {
			c.stashTop = last - rows + 1
		}
		if first < c.stashTop {
			c.stashTop = first
		}
	}
	out, shows, top, bar := c.panel(head, body, foot, w, h, stashLines, c.stashTop)
	c.stashTop = top
	return out, shows, bar
}

// stashStep returns the localized legend string for stash panel action id.
func stashStep(id, key string) string {
	switch id {
	case "stash.up":
		return lang.T("%s up", key)
	case "stash.down":
		return lang.T("%s down", key)
	case "stash.restore":
		return lang.T("%s restores", key)
	case "stash.delete":
		return lang.T("%s deletes", key)
	}
	return lang.T("%s closes", key)
}
