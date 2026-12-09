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
	// MaxStashed is the maximum number of prompts that a session stash keeps, matching alpha. A push past the limit drops the oldest prompt
	MaxStashed = 20
	// stashChipBytes caps the chip text, in bytes, that readStash keeps across the prompts in a stash file. Newer prompts claim the budget
	// first, and a chip past the cap is dropped, so only its label remains in the prompt text
	stashChipBytes = 4 << 20
	// stashKept is how long a session stash file stays on disk after a window last bound the session
	stashKept = 90 * 24 * time.Hour
)

// Stashed is a stashed prompt: its text, its cursor position, the chips that its labels represent, the attached images and the time it
// was stashed
type Stashed struct {
	Text   string        `json:"text"`
	Cursor int           `json:"cursor"`
	Chips  []Chip        `json:"chips,omitempty"`
	Files  []StashedFile `json:"files,omitempty"`
	// At is the stash time in Unix milliseconds
	At int64 `json:"at"`
}

// StashedFile is an image attached to a stashed prompt: its file path and media type, and its bytes while they are in memory. Without the
// bytes, the image is read from its file again
type StashedFile struct {
	Path  string `json:"path"`
	Media string `json:"media"`
	data  []byte
}

// blank reports whether the prompt has nothing worth stashing: no text other than white space, and no image
func (s Stashed) blank() bool {
	return strings.TrimSpace(s.Text) == "" && len(s.Files) == 0
}

// Stash has the stashed prompts, newest first, and the panel that browses them with its highlighted prompt. rev counts the entry changes,
// so the panel is laid out again only after a change.
type Stash struct {
	entries []Stashed
	open    bool
	at      int
	rev     int
}

// StashStep reports what a single press on the stash key did
type StashStep int

const (
	// Nothing was typed and nothing was stashed
	StashNothing StashStep = iota
	// The prompt was stashed
	StashKept
	// The only stashed prompt came back
	StashBack
	// The panel opened over the stashed prompts
	StashBrowse
	// The open panel closed
	StashClosed
)

// Len returns the number of stashed prompts
func (s *Stash) Len() int { return len(s.entries) }

// Items returns a copy of the stashed prompts, newest first
func (s *Stash) Items() []Stashed { return slices.Clone(s.entries) }

// Push stashes entry on top and closes the panel, or returns false when entry has neither text nor images. A push past MaxStashed drops
// the oldest prompt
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

// Pop removes and returns the prompt at index i, where 0 is the newest, or returns false when no prompt has that index. The panel closes
// when the stash becomes empty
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

// Clear drops every stashed prompt and closes the panel
func (s *Stash) Clear() {
	s.entries, s.rev = nil, s.rev+1
	s.Close()
}

// under appends prompts read from the stash file below the prompts stashed in memory, newest first and up to MaxStashed prompts, and skips
// blank prompts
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

// clamp limits at to a valid prompt index, or returns 0 when the stash is empty
func (s *Stash) clamp(at int) int {
	if len(s.entries) == 0 {
		return 0
	}
	return max(0, min(at, len(s.entries)-1))
}

// Open opens the panel on the newest prompt, or returns false while the stash is empty
func (s *Stash) Open() bool {
	if len(s.entries) == 0 {
		return false
	}
	s.open, s.at = true, 0
	return true
}

// Opened reports whether the panel shows the stashed prompts
func (s *Stash) Opened() bool { return s.open && len(s.entries) > 0 }

// Close closes the panel and moves its highlight back to the newest prompt
func (s *Stash) Close() {
	s.open, s.at = false, 0
}

// Move moves the panel highlight by delta within the prompts and returns the new highlight index
func (s *Stash) Move(delta int) int {
	s.at = s.clamp(s.at + delta)
	return s.at
}

// Highlighted returns the highlighted prompt index, where 0 is the newest
func (s *Stash) Highlighted() int { return s.at }

// Delete drops the highlighted prompt and closes the panel when the stash becomes empty. It returns false while the stash is empty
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

// Take removes and returns the highlighted prompt and closes the panel. It returns false while the stash is empty
func (s *Stash) Take() (Stashed, bool) {
	if len(s.entries) == 0 {
		return Stashed{}, false
	}
	entry, ok := s.Pop(s.clamp(s.at))
	s.Close()
	return entry, ok
}

// Step applies one stash key press to the current draft, following the alpha table. An open panel closes. A draft with text or images goes
// into the stash. An empty draft brings back the only stashed prompt, which Step returns, or opens the panel over several stashed prompts.
// Step does nothing while nothing was typed and the stash is empty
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

// stashedAgo returns how long ago a prompt was stashed, worded like alpha in the window language. An age of two days or more shows in days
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

// StashPath returns the stash file for session under dir. The file name is the session ID with each slash, backslash and colon replaced by
// an underscore
func StashPath(dir, session string) string {
	name := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, session)
	return filepath.Join(dir, name+".json")
}

// readStash returns the prompts in the stash file at path, newest first, or nil when the file does not exist. It skips each prompt with
// neither text nor images, keeps up to MaxStashed prompts, drops the chips past the stashChipBytes budget so that only their labels remain,
// and raises a negative cursor to 0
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

// stashData returns the stash file contents for entries. It returns nil when entries is empty or cannot be encoded, and nil content deletes
// the file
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

// draftStashed returns the current prompt as a stash entry: its text, the cursor, the chips that its labels represent and the attached
// images
func (c *Composer) draftStashed() Stashed {
	text := c.ta.Value()
	entry := Stashed{Text: text, Cursor: c.snap().cursor, Chips: c.pastesIn(text), At: time.Now().UnixMilli()}
	for _, a := range c.attachments {
		entry.Files = append(entry.Files, StashedFile{Path: a.Path, Media: a.Media, data: a.Data})
	}
	return entry
}

// StashIn binds the stash to the session's file under dir, or keeps it only in memory when either is empty. Prompts stashed while no file
// was bound move to the session. The session's own prompts are read off the UI loop and added under them, and the stash files for sessions
// without a window binding in three months are deleted. A ghost session keeps its stash in memory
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
		// The old session's prompts are already saved in its stash file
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
			// The write right after this read saves the loaded prompts again, so the sweep may remove an old stash file for this session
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

// keepStash writes the stash to the bound session file off the UI loop. It does nothing when the stash lives only in memory
func (c *Composer) keepStash() tea.Cmd {
	if c.stashPath == "" || c.ghost() {
		return nil
	}
	return c.drafts.keep(c.stashPath, stashData(c.stash.entries))
}

// Stashing reports whether the stash panel is open. While the panel is open, its keys take priority over the prompt keys
func (c *Composer) Stashing() bool { return c.stash.Opened() }

// PutAside returns the stashed prompts, newest first
func (c *Composer) PutAside() []Stashed { return c.stash.Items() }

// keyOr returns the key display text for action id, which notices show, or command when the action has no key
func (c *Composer) keyOr(id, command string) string {
	if key := c.keys.Display(id); key != "" {
		return key
	}
	return command
}

// emptied clears the whole prompt and drops the undo and redo trails, so undo cannot bring the text back
func (c *Composer) emptied() {
	c.revision++
	c.forget()
	c.leaveRing()
	c.ta.Reset()
	c.comp, c.quiet = nil, ""
}

// pressStash handles one press on the stash key. It stashes the prompt, brings back the only stashed prompt, opens the panel over several
// stashed prompts, or closes the panel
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

// putAside empties the prompt that went into the stash, along with its images, and shows the key that restores the prompt
func (c *Composer) putAside() tea.Cmd {
	c.attachments = nil
	c.emptied()
	said := lang.T("Draft saved. %s restores it.", c.keyOr("composer.stash", "/stash"))
	return tea.Batch(c.persist(), c.keepStash(), wm.Notify(said, wm.Info))
}

// StashPrompt stashes the typed prompt like the stash key, or shows a notice when nothing is typed
func (c *Composer) StashPrompt() tea.Cmd {
	if c.search != nil {
		return nil
	}
	if !c.stash.Push(c.draftStashed()) {
		return wm.Notify(lang.T("No text to save as a draft."), wm.Info)
	}
	return c.putAside()
}

// Unstash brings back the stashed prompt at index i, where 0 is the newest, or shows a notice when no prompt has that index
func (c *Composer) Unstash(i int) tea.Cmd {
	entry, ok := c.stash.Pop(i)
	if !ok {
		return c.missing(i)
	}
	return c.bringBack(entry)
}

// DropStashed deletes the stashed prompt at index i, where 0 is the newest, or shows a notice when no prompt has that index
func (c *Composer) DropStashed(i int) tea.Cmd {
	entry, ok := c.stash.Pop(i)
	if !ok {
		return c.missing(i)
	}
	said := lang.T("Deleted draft: %s", entry.Text)
	return tea.Batch(c.keepStash(), wm.Notify(said, wm.Info))
}

// ClearStash deletes every stashed prompt and shows how many it deleted
func (c *Composer) ClearStash() tea.Cmd {
	n := c.stash.Len()
	if n == 0 {
		return wm.Notify(lang.T("No saved drafts."), wm.Info)
	}
	c.stash.Clear()
	said := lang.N(n, "Deleted %s draft.", "Deleted %s drafts.", lang.Window().Number(n))
	return tea.Batch(c.keepStash(), wm.Notify(said, wm.Info))
}

// BrowseStash opens the stash panel, or shows a notice when the stash is empty
func (c *Composer) BrowseStash() tea.Cmd {
	if !c.stash.Open() {
		return wm.Notify(lang.T("No saved drafts. %s saves the current message.", c.keyOr("composer.stash", "/stash")), wm.Info)
	}
	c.comp = nil
	return nil
}

// missing returns the notice shown when no stashed prompt has index i
func (c *Composer) missing(i int) tea.Cmd {
	if n := c.stash.Len(); n > 0 {
		number := lang.Window().Number
		return wm.Notify(lang.N(n, "Draft %[1]s does not exist. There is only %[2]s saved draft.",
			"Draft %[1]s does not exist. There are only %[2]s saved drafts.", number(i+1), number(n)), wm.Warn)
	}
	return wm.Notify(lang.T("No saved drafts."), wm.Info)
}

// stashKey handles a key in the open panel. It moves the highlight, restores or deletes the highlighted prompt, or closes the panel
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

// bringBack replaces the prompt with a stashed prompt in one change that undo cannot reach back past, and puts the cursor back where it
// was. A prompt typed meanwhile goes into the stash in turn, so nothing is lost. The stashed chips and images come back too. An image with
// no bytes in memory is read from its file again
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

// returning reports whether the last stashed prompt comes back after a line is sent, which the StashReturn kit setting controls
func (c *Composer) returning() bool {
	if c.Settings == nil {
		return false
	}
	on, err := strconv.ParseBool(c.Settings()[StashReturn])
	return err == nil && on
}

// stashHint returns the empty prompt's hint about the stashed prompts while nothing runs: the key that restores the only stashed prompt, or
// that browses several. The prompt's text shows in full in the stash panel and once it is restored, so the hint leaves it out. It is
// empty while the stash is empty or a reply runs.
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

// stashShot is the stash panel's last drawing with its inputs: the stash revision and highlight, the first visible line, the size, the
// theme, the keys, the language, the clock second for its ages, and the pointer on its scrollbar.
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

// stashLines is the most lines of drafts that the stash panel shows at once before they scroll.
const stashLines = 2 * popupRows

// stashRows returns the stash panel's rows in a panel w columns wide and at most h rows tall, and the prompt that each row shows (-1 for
// any other row): a heading, every prompt in full with its place and its stash age and its text wrapped, with the highlighted prompt lit,
// then the panel's keys. The blocks are space.Gap rows apart on the panel's surface, in the panel that panelled sets off from the window's
// rows. The prompts scroll beside the shared scrollbar when they run past the panel's rows, and a highlight that moved brings its prompt
// into sight.
// The panel is laid out again only once what it shows changed.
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

// stashDrawn lays the stash panel's rows out again, and the scrollbar beside the prompts.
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
	// The place and time columns are as wide as their widest value, so every prompt's text starts on one column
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
		// The highlighted prompt's mark sits in the mark column, which a panel too narrow for it leaves out with its blank
		mark := lead
		if i == at && mark != "" {
			mark = t.Glyphs.Cursor + strings.Repeat(" ", max(space.Lead-lipgloss.Width(t.Glyphs.Cursor), 1))
		}
		place := lang.Window().Number(i + 1)
		said := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(render.Untab(entry.Text))
		if strings.TrimSpace(said) == "" {
			said = lang.T("(images only)")
		}
		// The text wraps beside the place and time columns, and a panel too narrow for them puts it under them at the text column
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
		// Prompts are set apart by a blank line, so where one prompt's lines end shows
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
	// A highlight that moved, or a stash that changed, scrolls the highlighted prompt into sight: all of its lines, or its first lines when
	// it is taller than the visible lines. Any other drawing keeps the scroll position from the wheel or the scrollbar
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

// stashStep returns the legend text for the stash panel action id, with key, in the window language
func stashStep(id, key string) string {
	switch id {
	case "stash.up":
		return lang.T("%s up", key)
	case "stash.down":
		return lang.T("%s down", key)
	case "stash.restore":
		return lang.T("%s brings back", key)
	case "stash.delete":
		return lang.T("%s deletes", key)
	}
	return lang.T("%s closes", key)
}
