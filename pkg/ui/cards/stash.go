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
	// Prompts the stash of a session keeps, the oldest let go of past them, as alpha kept
	MaxStashed = 20
	// Characters the one line preview of a prompt put aside takes at most
	stashPreview = 60
	// Bytes of the text of the chips the stash keeps over its prompts as it is read, the newest prompts first, older chips going back to
	// their labels alone
	stashChipBytes = 4 << 20
	// How long the stash of a session no window bound since is kept on disk
	stashKept = 90 * 24 * time.Hour
)

// A prompt put aside: its text, where its cursor stood, the chips its labels stand for, the images attached to it and when it was put aside
type Stashed struct {
	Text   string        `json:"text"`
	Cursor int           `json:"cursor"`
	Chips  []Chip        `json:"chips,omitempty"`
	Files  []StashedFile `json:"files,omitempty"`
	// When it was put aside, in milliseconds since 1970
	At int64 `json:"at"`
}

// An image attached to a prompt put aside: its file and type, and its bytes while they are at hand, read from the file again once not
type StashedFile struct {
	Path  string `json:"path"`
	Media string `json:"media"`
	data  []byte
}

// Whether the prompt holds nothing worth putting aside: no text but white space, and no image
func (s Stashed) blank() bool {
	return strings.TrimSpace(s.Text) == "" && len(s.Files) == 0
}

// Prompts put aside, the newest first, and the panel that browses them with the one it highlights
type Stash struct {
	entries []Stashed
	open    bool
	at      int
}

// What one press of the stash key did
type StashStep int

const (
	// Nothing was typed and nothing was put aside
	StashNothing StashStep = iota
	// The prompt was put aside
	StashKept
	// The one prompt put aside came back
	StashBack
	// The panel opened over the prompts put aside
	StashBrowse
	// The open panel closed
	StashClosed
)

// Prompts put aside
func (s *Stash) Len() int { return len(s.entries) }

// Prompts put aside, the newest first
func (s *Stash) Items() []Stashed { return slices.Clone(s.entries) }

// Puts a prompt aside on top, false for one with neither text nor images. The oldest past MaxStashed is let go of, and the panel closes
func (s *Stash) Push(entry Stashed) bool {
	if entry.blank() {
		return false
	}
	entry.Chips, entry.Files = slices.Clone(entry.Chips), slices.Clone(entry.Files)
	s.entries = append([]Stashed{entry}, s.entries...)
	if len(s.entries) > MaxStashed {
		clear(s.entries[MaxStashed:])
		s.entries = s.entries[:MaxStashed]
	}
	s.Close()
	return true
}

// Takes the prompt at the place, 0 the newest, false for none there. The panel closes once nothing is left
func (s *Stash) Pop(i int) (Stashed, bool) {
	if i < 0 || i >= len(s.entries) {
		return Stashed{}, false
	}
	entry := s.entries[i]
	s.entries = slices.Delete(s.entries, i, i+1)
	if len(s.entries) == 0 {
		s.open = false
	}
	s.at = s.clamp(s.at)
	return entry, true
}

// Lets go of every prompt put aside, the panel closed
func (s *Stash) Clear() {
	s.entries = nil
	s.Close()
}

// Puts prompts read from where the stash is kept under those put aside here, the newest first, as many as the stash keeps
func (s *Stash) under(older []Stashed) {
	for _, entry := range older {
		if len(s.entries) >= MaxStashed {
			return
		}
		if !entry.blank() {
			s.entries = append(s.entries, entry)
		}
	}
}

// Place among the prompts, kept among them
func (s *Stash) clamp(at int) int {
	if len(s.entries) == 0 {
		return 0
	}
	return max(0, min(at, len(s.entries)-1))
}

// Opens the panel on the newest prompt, false while nothing is put aside
func (s *Stash) Open() bool {
	if len(s.entries) == 0 {
		return false
	}
	s.open, s.at = true, 0
	return true
}

// Whether the panel shows the prompts put aside
func (s *Stash) Opened() bool { return s.open && len(s.entries) > 0 }

// Closes the panel, its highlight back on the newest
func (s *Stash) Close() {
	s.open, s.at = false, 0
}

// Moves the highlight of the panel by delta, kept among the prompts, and answers where it is
func (s *Stash) Move(delta int) int {
	s.at = s.clamp(s.at + delta)
	return s.at
}

// Place of the prompt the panel highlights, 0 the newest
func (s *Stash) Highlighted() int { return s.at }

// Lets go of the prompt the panel highlights, the panel closing once nothing is left. false while nothing is put aside
func (s *Stash) Delete() bool {
	if len(s.entries) == 0 {
		return false
	}
	at := s.clamp(s.at)
	s.entries = slices.Delete(s.entries, at, at+1)
	if len(s.entries) == 0 {
		s.Close()
		return true
	}
	s.at = s.clamp(at)
	return true
}

// Takes the prompt the panel highlights and closes the panel. false while nothing is put aside
func (s *Stash) Take() (Stashed, bool) {
	if len(s.entries) == 0 {
		return Stashed{}, false
	}
	entry, ok := s.Pop(s.clamp(s.at))
	s.Close()
	return entry, ok
}

// What one press of the stash key does with the prompt as it stands, alpha's table: an open panel closes. A prompt with text or images is
// put aside. An empty one brings back the only prompt put aside, handed back, or opens the panel over several. Nothing while nothing was
// typed or put aside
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

// Prompt as one line of at most width characters: its line breaks shown as ⏎, tabs and runs of white space one space, an ellipsis where
// it is cut
func StashPreview(text string, width int) string {
	if text == "" {
		return ""
	}
	flat := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	flat = strings.NewReplacer("\n", " ⏎ ", "\t", " ").Replace(flat)
	flat = strings.Join(strings.Fields(flat), " ")
	if runes := []rune(flat); width > 3 && len(runes) > width {
		return string(runes[:width-3]) + "..."
	}
	return flat
}

// How long ago a prompt was put aside, in alpha's words said in the window's language, days past two of them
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

// File the prompts a session put aside are kept in under dir, the session's id with no separator of a path in it
func StashPath(dir, session string) string {
	name := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, session)
	return filepath.Join(dir, name+".json")
}

// Prompts kept in the file, the newest first: none for a file that is not there, each with neither text nor images left out, as many as
// the stash keeps, and the text of chips past what the stash keeps of it left to their labels alone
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

// What the file of a stash holds, nil for a stash with nothing in it, which takes the file away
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

// The prompt as it stands, as it is put aside: its text, the cursor, the chips its labels stand for and the images attached to it
func (c *Composer) draftStashed() Stashed {
	text := c.ta.Value()
	entry := Stashed{Text: text, Cursor: c.snap().cursor, Chips: c.pastesIn(text), At: time.Now().UnixMilli()}
	for _, a := range c.attachments {
		entry.Files = append(entry.Files, StashedFile{Path: a.Path, Media: a.Media, data: a.Data})
	}
	return entry
}

// Binds the stash to the file of the session under dir, either empty keeping it in memory alone. What was put aside while no file was
// bound moves to the session. The session's own prompts are read off the UI loop and put under them, and the stashes of sessions no window
// bound for three months are let go of. A ghost session keeps its stash in memory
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
		// The prompts of the session left are kept in its file already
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
			// The file of the session read is touched by its write right after, so the sweep lets it be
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

// Writes the stash to the file of the bound session off the UI loop, nothing for one kept in memory
func (c *Composer) keepStash() tea.Cmd {
	if c.stashPath == "" || c.ghost() {
		return nil
	}
	return c.drafts.keep(c.stashPath, stashData(c.stash.entries))
}

// Whether the panel of the prompts put aside is open, its keys going ahead of those of the prompt
func (c *Composer) Stashing() bool { return c.stash.Opened() }

// Prompts put aside, the newest first
func (c *Composer) PutAside() []Stashed { return c.stash.Items() }

// The key of an action as a notice names it, otherwise the command given
func (c *Composer) keyOr(id, command string) string {
	if key := c.keys.Display(id); key != "" {
		return key
	}
	return command
}

// Empties the prompt as a whole, undo not reaching back past it
func (c *Composer) emptied() {
	c.revision++
	c.forget()
	c.leaveRing()
	c.ta.Reset()
	c.comp, c.quiet = nil, ""
}

// One press of the stash key: the prompt is put aside, the one prompt put aside comes back, or the panel opens over several or closes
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

// Empties the prompt that went into the stash, its images with it, and says how it comes back
func (c *Composer) putAside() tea.Cmd {
	c.attachments = nil
	c.emptied()
	said := lang.T("Draft saved. %s restores it.", c.keyOr("composer.stash", "/stash"))
	return tea.Batch(c.persist(), c.keepStash(), wm.Notify(said, wm.Info))
}

// Puts the prompt aside as the stash key does with something typed. A notice when nothing is typed
func (c *Composer) StashPrompt() tea.Cmd {
	if c.search != nil {
		return nil
	}
	if !c.stash.Push(c.draftStashed()) {
		return wm.Notify(lang.T("No text to save as a draft."), wm.Info)
	}
	return c.putAside()
}

// Brings back the prompt put aside at the place, 0 the newest, a notice when there is none there
func (c *Composer) Unstash(i int) tea.Cmd {
	entry, ok := c.stash.Pop(i)
	if !ok {
		return c.missing(i)
	}
	return c.bringBack(entry)
}

// Lets go of the prompt put aside at the place, 0 the newest, a notice when there is none there
func (c *Composer) DropStashed(i int) tea.Cmd {
	entry, ok := c.stash.Pop(i)
	if !ok {
		return c.missing(i)
	}
	said := lang.T("Deleted the stashed message: %s", StashPreview(entry.Text, stashPreview))
	return tea.Batch(c.keepStash(), wm.Notify(said, wm.Info))
}

// Lets go of every prompt put aside
func (c *Composer) ClearStash() tea.Cmd {
	n := c.stash.Len()
	if n == 0 {
		return wm.Notify(lang.T("No stashed messages."), wm.Info)
	}
	c.stash.Clear()
	said := lang.N(n, "Deleted %s stashed message.", "Deleted %s stashed messages.", lang.Window().Number(n))
	return tea.Batch(c.keepStash(), wm.Notify(said, wm.Info))
}

// Opens the panel of the prompts put aside, a notice when nothing is put aside
func (c *Composer) BrowseStash() tea.Cmd {
	if !c.stash.Open() {
		return wm.Notify(lang.T("No saved drafts. %s saves the current message.", c.keyOr("composer.stash", "/stash")), wm.Info)
	}
	c.comp = nil
	return nil
}

// What is said of a place among the prompts put aside that holds none
func (c *Composer) missing(i int) tea.Cmd {
	if n := c.stash.Len(); n > 0 {
		number := lang.Window().Number
		return wm.Notify(lang.N(n, "Draft %[1]s does not exist. There is only %[2]s saved draft.",
			"Draft %[1]s does not exist. There are only %[2]s saved drafts.", number(i+1), number(n)), wm.Warn)
	}
	return wm.Notify(lang.T("No stashed messages."), wm.Info)
}

// Takes a key of the open panel: the highlight moves, the highlighted prompt comes back or goes, the panel closes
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

// Puts a prompt that was put aside in place of the prompt as one replacement undo does not reach back past, the cursor where it stood; a
// prompt typed meanwhile is put aside in its turn, so nothing is lost. Its chips come back with it, and its images, read from their files
// again where their bytes are no longer at hand
func (c *Composer) bringBack(entry Stashed) tea.Cmd {
	var cmds []tea.Cmd
	if c.stash.Push(c.draftStashed()) {
		cmds = append(cmds, wm.Notify(lang.T("Your current text was saved as a draft."), wm.Info))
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

// Whether the prompt put aside last comes back once a line is sent, as the setting of the kit says
func (c *Composer) returning() bool {
	if c.Settings == nil {
		return false
	}
	on, err := strconv.ParseBool(c.Settings()[StashReturn])
	return err == nil && on
}

// What the empty prompt says of the prompts put aside while nothing runs: the key that brings the only one back with its preview, or that
// it browses several. Empty while nothing is put aside or a reply runs
func (c *Composer) stashHint() string {
	if c.busy {
		return ""
	}
	key := c.keyOr("composer.stash", "/stash")
	switch n := c.stash.Len(); n {
	case 0:
		return ""
	case 1:
		return lang.T("%s brings back: %s", key, StashPreview(c.stash.entries[0].Text, stashPreview))
	default:
		return lang.N(n, "%[1]s browses %[2]s stashed message", "%[1]s browses %[2]s stashed messages", key, lang.Window().Number(n))
	}
}

// Rows of the panel of the prompts put aside at the width: a heading, each prompt with its place, how long ago it was put aside and its
// preview, the highlighted one lit, then the keys of the panel. The rows around the highlighted one where there are more than it shows
func (c *Composer) stashRows(w int) []string {
	t := c.theme
	base := lipgloss.NewStyle().Foreground(t.Text).Background(t.Surface)
	dim := lipgloss.NewStyle().Foreground(t.TextDim).Background(t.Surface)
	lit := lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	items := c.stash.entries
	at := c.stash.Highlighted()
	lead := strings.Repeat(" ", space.Lead)
	heading := lang.N(len(items), "%[1]s draft · %[2]s closes", "%[1]s drafts · %[2]s closes",
		lang.Window().Number(len(items)), c.keyOr("composer.stash", "/stash"))
	var rows []string
	for _, line := range strings.Split(render.Wrap(heading, max(w-space.Lead, 1)), "\n") {
		rows = append(rows, dim.Bold(true).Render(render.Fit(lead+line, w, t)))
	}
	from := 0
	if at >= popupRows {
		from = at - popupRows + 1
	}
	now := time.Now()
	// The place and time columns are as wide as their widest shown value, so every preview starts on one column
	shown := items[from:min(from+popupRows, len(items))]
	agos := make([]string, len(shown))
	places, times := 0, 0
	for k, entry := range shown {
		agos[k] = stashedAgo(entry.At, now)
		places = max(places, lipgloss.Width(lang.Window().Number(from+k+1)))
		times = max(times, lipgloss.Width(agos[k]))
	}
	for k, entry := range shown {
		i := from + k
		mark := ""
		if i == at {
			mark = t.Glyphs.Cursor
		}
		preview := StashPreview(entry.Text, stashPreview)
		if preview == "" {
			preview = lang.T("(images only)")
		}
		place := lang.Window().Number(i + 1)
		row := render.Fit(mark+strings.Repeat(" ", max(space.Lead-lipgloss.Width(mark), 1))+strings.Repeat(" ", places-lipgloss.Width(place))+place+"  "+
			agos[k]+strings.Repeat(" ", times-lipgloss.Width(agos[k])+2)+preview, w, t)
		if i == at {
			rows = append(rows, lit.Render(row))
			continue
		}
		rows = append(rows, base.Render(row))
	}
	var legend []string
	for _, id := range []string{"stash.up", "stash.down", "stash.restore", "stash.delete", "stash.close"} {
		if key := c.keys.Display(id); key != "" {
			legend = append(legend, stashStep(id, key))
		}
	}
	for _, line := range strings.Split(render.Wrap(strings.Join(legend, " · "), max(w-space.Lead, 1)), "\n") {
		rows = append(rows, dim.Render(render.Fit(lead+line, w, t)))
	}
	return rows
}

// What a key of the panel of the prompts put aside does, said with the key in the window's language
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
