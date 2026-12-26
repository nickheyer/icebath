package ui

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	lspv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
)

const (
	wsSkillNameColW         = 30
	wsSkillNameCompactW     = 22
	wsSkillTrustColW        = 12
	wsToggleColW            = 3
	wsKanbanStatusColW      = 12
	wsKanbanPrioColW        = 8
	wsKanbanAssigneeColW    = 14
	wsKanbanPrioInputW      = 7
	wsBatchWorkersW         = 12
	wsBatchRowIdxW          = 5
	wsBatchRowStateW        = 12
	wsBatchRowToolsW        = 9
	wsBatchRowToolsCompactW = 5
	wsCronNameInputW        = 26
	wsMcpToolNameColW       = 24
	wsLspNameMaxW           = 26
	wsLspNameMedW           = 22
	wsLspStatusColW         = 14
	wsBrowserStatusColW     = 13
	wsBrowserActionColW     = 9
	wsCompactLabelColW      = 14
	wsProviderLabelColW     = 12
	wsProviderLabelWideColW = 14
	wsGenStatusColW         = 13
	wsGenActionColW         = wsBrowserActionColW
	wsChatTurnColW          = 6
	wsChatCfgColW           = wsBrowserActionColW
	wsFormStackBreakpoint   = 92
	wsCompactInnerPaneW     = 68
	wsProjHdrCompactW       = 74
	wsProjHdrMedW           = 82
	wsMemStackRightW        = 84
	wsMemHdrStackRightW     = 58
	wsMemPathMaxRunes       = 44
	wsProvLabelWideRightW   = 90
)

type workspaceProps struct {
	app           *state.App
	layout        Layout
	activeID      string
	onSelect      func(string)
	showRail      bool
	drawerOpen    bool
	onCloseDrawer func()
	activateSeq   uint64
	onSubContext  func(string)
	onFormOpen    func(bool)
	onKanbanState func(canInspect, formOpen bool)
	linkRev       uint64
	profile       string
	openChat      func()
	openWidget    func()
	openSettings  func(sec, key string)
}

type wsDestProps struct {
	app           *state.App
	layout        Layout
	paneW         int
	focusSeq      uint64
	linkRev       uint64
	profile       string
	openChat      func()
	openWidget    func()
	openSettings  func(sec, key string)
	onSubContext  func(string)
	onFormOpen    func(bool)
	onKanbanState func(canInspect, formOpen bool)
}

func wsEmitsSubContext(id string) bool {
	switch id {
	case "providers", "local", "voice", "batches", "chatapps", "mcp", "skills", "extensions", "hooks", "lsp":
		return true
	default:
		return false
	}
}

var workspaceComp = m.Component(func(c *m.Ctx, p workspaceProps) m.Node {
	win := m.UseWindowSize(c)
	L := p.layout
	activeID := findNavDef(workspaceNavDefs, cmp.Or(p.activeID, "providers")).ID
	wideRail := (win.W <= 0 || win.W >= navRailBreakpoint) && p.showRail

	focusTargetID, setFocusTargetID := m.UseState(c, "")
	focusSeq, updateFocusSeq := m.UseUpdater(c, uint64(0))
	lastActivateSeqRef := m.UseRef(c, uint64(0))

	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen
	onSubContextRef := m.UseRef(c, p.onSubContext)
	onSubContextRef.Current = p.onSubContext
	onKanbanStateRef := m.UseRef(c, p.onKanbanState)
	onKanbanStateRef.Current = p.onKanbanState

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
			if onSubContextRef.Current != nil {
				onSubContextRef.Current("")
			}
			if onKanbanStateRef.Current != nil {
				onKanbanStateRef.Current(false, false)
			}
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if activeID != "kanban" && onKanbanStateRef.Current != nil {
			onKanbanStateRef.Current(false, false)
		}
		if !wsEmitsSubContext(activeID) && onSubContextRef.Current != nil {
			onSubContextRef.Current("")
		}
		return func() {
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, activeID)

	handleSelect := func(id string) {
		setFocusTargetID("")
		if p.onSelect != nil {
			p.onSelect(id)
		}
	}
	handleActivate := func(id string) {
		target := findNavDef(workspaceNavDefs, id).ID
		setFocusTargetID(target)
		updateFocusSeq(func(n uint64) uint64 { return n + 1 })
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.activateSeq > 0 && p.activateSeq != lastActivateSeqRef.Current {
			lastActivateSeqRef.Current = p.activateSeq
			handleActivate(activeID)
		}
		return nil
	}, p.activateSeq, activeID)

	destFocusSeq := uint64(0)
	if !p.drawerOpen && focusTargetID == activeID {
		destFocusSeq = focusSeq
	}

	return navShellComp(navShellProps{
		idPrefix:              "ws",
		title:                 "Workspace",
		defs:                  workspaceNavDefs,
		activeID:              activeID,
		layout:                L,
		showRail:              p.showRail,
		drawerOpen:            p.drawerOpen,
		suppressRailAutoFocus: p.activateSeq > 0,
		onCloseDrawer:         p.onCloseDrawer,
		onSelect:              handleSelect,
		onActivate:            handleActivate,
		renderBody: func(paneW int) m.Node {
			provProps := provSubProps{
				app:          p.app,
				layout:       L,
				paneW:        paneW,
				embedded:     wideRail,
				focusSeq:     destFocusSeq,
				linkRev:      p.linkRev,
				profile:      p.profile,
				openChat:     p.openChat,
				onSubContext: p.onSubContext,
			}
			dp := wsDestProps{
				app:           p.app,
				layout:        L,
				paneW:         paneW,
				focusSeq:      destFocusSeq,
				linkRev:       p.linkRev,
				profile:       p.profile,
				openChat:      p.openChat,
				openWidget:    p.openWidget,
				openSettings:  p.openSettings,
				onSubContext:  p.onSubContext,
				onFormOpen:    p.onFormOpen,
				onKanbanState: p.onKanbanState,
			}
			switch activeID {
			// Models
			case "providers":
				return cloudProvidersComp(provProps).Key("ws-dest-providers")
			case "local":
				return localModelsComp(provProps).Key("ws-dest-local")
			case "voice":
				return voiceSpeechComp(provProps).Key("ws-dest-voice")
			// Automation
			case "cron":
				return wsCronComp(dp).Key("ws-dest-cron")
			case "loops":
				return wsLoopsComp(dp).Key("ws-dest-loops")
			case "batches":
				return wsBatchesComp(dp).Key("ws-dest-batches")
			case "kanban":
				return wsKanbanComp(dp).Key("ws-dest-kanban")
			case "webhooks":
				return wsWebhooksComp(dp).Key("ws-dest-webhooks")
			case "runs":
				return wsRunsComp(dp).Key("ws-dest-runs")
			// Channels
			case "chatapps":
				return wsChatAppsComp(dp).Key("ws-dest-chatapps")
			case "pairing":
				return wsPairingComp(dp).Key("ws-dest-pairing")
			case "rooms":
				return wsRoomsComp(dp).Key("ws-dest-rooms")
			case "bots":
				return wsBotsComp(dp).Key("ws-dest-bots")
			// Extensions
			case "mcp":
				return wsMcpComp(dp).Key("ws-dest-mcp")
			case "skills":
				return wsSkillsComp(dp).Key("ws-dest-skills")
			case "extensions":
				return wsExtensionsOnlyComp(dp).Key("ws-dest-extensions")
			case "widgets":
				return wsWidgetsComp(dp).Key("ws-dest-widgets")
			case "hooks":
				return wsHooksComp(dp).Key("ws-dest-hooks")
			case "lsp":
				return wsLspComp(dp).Key("ws-dest-lsp")
			// Resources
			case "projects":
				return wsProjectsOnlyComp(dp).Key("ws-dest-projects")
			case "memory":
				return wsMemoryComp(dp).Key("ws-dest-memory")
			case "browser":
				return wsBrowserComp(dp).Key("ws-dest-browser")
			case "media":
				return wsMediaComp(dp).Key("ws-dest-media")
			default:
				return cloudProvidersComp(provProps).Key("ws-dest-providers")
			}
		},
	})
})

// -----------------------------------------------------------------------------
// Shared workspace helpers
// -----------------------------------------------------------------------------

type wsBusyEntry struct {
	op    string
	token uint64
}

type wsBusySnap struct {
	ops  map[string]string
	tick uint64
}

// wsBusyTracker serializes per-scope async mutations so rapid clicks or key repeats
// cannot fire duplicate RPCs before a re-render disables the triggering button.
type wsBusyTracker struct {
	mu      sync.Mutex
	gen     uint64
	nextTok uint64
	tick    uint64
	ops     map[string]wsBusyEntry
}

func newWsBusyTracker() *wsBusyTracker {
	return &wsBusyTracker{ops: make(map[string]wsBusyEntry)}
}

func (b *wsBusyTracker) snapshotLocked() *wsBusySnap {
	b.tick++
	if len(b.ops) == 0 {
		return &wsBusySnap{tick: b.tick}
	}
	snap := make(map[string]string, len(b.ops))
	for k, v := range b.ops {
		snap[k] = v.op
	}
	return &wsBusySnap{ops: snap, tick: b.tick}
}

func (b *wsBusyTracker) acquireUnless(scope, op string, blocked func(existingScope string) bool) (*wsBusySnap, uint64, uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.ops[scope]; exists {
		return nil, 0, 0, false
	}
	if blocked != nil {
		for k := range b.ops {
			if blocked(k) {
				return nil, 0, 0, false
			}
		}
	}
	op = cmp.Or(op, "_")
	b.nextTok++
	tok := b.nextTok
	b.ops[scope] = wsBusyEntry{op: op, token: tok}
	return b.snapshotLocked(), b.gen, tok, true
}

func (b *wsBusyTracker) release(scope string, g, tok uint64) (*wsBusySnap, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.gen != g {
		return nil, false
	}
	entry, ok := b.ops[scope]
	if !ok || entry.token != tok {
		return nil, false
	}
	delete(b.ops, scope)
	return b.snapshotLocked(), true
}

func (b *wsBusyTracker) clearAll() {
	b.mu.Lock()
	b.gen++
	clear(b.ops)
	b.mu.Unlock()
}

func (b *wsBusyTracker) resetSnap() *wsBusySnap {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gen++
	clear(b.ops)
	return b.snapshotLocked()
}

func (b *wsBusyTracker) has(scope string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, exists := b.ops[scope]
	return exists
}

func (b *wsBusyTracker) hasAny(pred func(scope string) bool) bool {
	if b == nil || pred == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.ops {
		if pred(k) {
			return true
		}
	}
	return false
}

type wsBusyHandle struct {
	tracker *wsBusyTracker
	active  map[string]string
	tick    uint64
	update  func(*wsBusySnap)
}

func useWsBusy(c *m.Ctx) wsBusyHandle {
	ref := m.UseRef(c, (*wsBusyTracker)(nil))
	if ref.Current == nil {
		ref.Current = newWsBusyTracker()
	}
	snap, updateSnap := m.UseUpdater(c, (*wsBusySnap)(nil))
	var active map[string]string
	var tick uint64
	if snap != nil {
		active = snap.ops
		tick = snap.tick
	}
	return wsBusyHandle{
		tracker: ref.Current,
		active:  active,
		tick:    tick,
		update: func(next *wsBusySnap) {
			updateSnap(func(cur *wsBusySnap) *wsBusySnap {
				if cur != nil && next != nil && next.tick <= cur.tick {
					return cur
				}
				return next
			})
		},
	}
}

func (h wsBusyHandle) has(scope string) bool {
	return h.active[scope] != ""
}

func (h wsBusyHandle) hasPrefix(prefix string) bool {
	for k, v := range h.active {
		if v != "" && strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (h wsBusyHandle) hasLive(scope string) bool {
	return h.active[scope] != "" || (h.tracker != nil && h.tracker.has(scope))
}

func (h wsBusyHandle) hasAny(pred func(scope string) bool) bool {
	if pred == nil {
		return false
	}
	for k, v := range h.active {
		if v != "" && pred(k) {
			return true
		}
	}
	return false
}

func (h wsBusyHandle) hasAnyLive(pred func(scope string) bool) bool {
	return h.hasAny(pred) || (h.tracker != nil && h.tracker.hasAny(pred))
}

func (h wsBusyHandle) is(scope, op string) bool {
	return h.active[scope] == op
}

func (h wsBusyHandle) tryLock(scope, op string) (func(), bool) {
	return h.tryLockUnless(scope, op, nil)
}

func (h wsBusyHandle) tryLockUnless(scope, op string, blocked func(existingScope string) bool) (func(), bool) {
	snap, g, tok, ok := h.tracker.acquireUnless(scope, op, blocked)
	if !ok {
		return nil, false
	}
	h.update(snap)
	var once sync.Once
	return func() {
		once.Do(func() {
			if next, changed := h.tracker.release(scope, g, tok); changed {
				h.update(next)
			}
		})
	}, true
}

func (h wsBusyHandle) reset() {
	h.update(h.tracker.resetSnap())
}

// wsNodeContains reports whether node is root or a descendant of root in the mounted host tree.
func wsNodeContains(root, node *m.HostNode) bool {
	if root == nil || node == nil {
		return false
	}
	for cur := node; cur != nil; cur = cur.Parent() {
		if cur == root {
			return true
		}
	}
	return false
}

// wsParseUntilTime parses relative durations (such as "+2h", "30m", "1d", "in 45m")
// or absolute dates/times into a future timestamp for scheduled kanban moves.
func wsParseUntilTime(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("Enter a future time (e.g. +2h, +1d, or 2026-05-01 09:00).")
	}
	low := strings.ToLower(s)
	rel := low
	if strings.HasPrefix(rel, "in ") {
		rel = strings.TrimSpace(strings.TrimPrefix(rel, "in "))
	}
	rel = strings.TrimPrefix(rel, "+")
	if strings.HasSuffix(rel, "d") && len(rel) > 1 {
		const maxDays = int(math.MaxInt64 / int64(24*time.Hour))
		rawDays := strings.TrimSuffix(rel, "d")
		if days, err := strconv.Atoi(rawDays); err == nil {
			if days > maxDays {
				return time.Time{}, errors.New("Relative duration is out of range.")
			}
			if days > 0 {
				res := now.Add(time.Duration(days) * 24 * time.Hour)
				if !res.After(now) {
					return time.Time{}, errors.New("Relative duration is out of range.")
				}
				return res, nil
			}
		} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(rawDays, "-") {
			return time.Time{}, errors.New("Relative duration is out of range.")
		}
	}
	if strings.HasSuffix(rel, "w") && len(rel) > 1 {
		const maxWeeks = int(math.MaxInt64 / int64(7*24*time.Hour))
		rawWeeks := strings.TrimSuffix(rel, "w")
		if weeks, err := strconv.Atoi(rawWeeks); err == nil {
			if weeks > maxWeeks {
				return time.Time{}, errors.New("Relative duration is out of range.")
			}
			if weeks > 0 {
				res := now.Add(time.Duration(weeks) * 7 * 24 * time.Hour)
				if !res.After(now) {
					return time.Time{}, errors.New("Relative duration is out of range.")
				}
				return res, nil
			}
		} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(rawWeeks, "-") {
			return time.Time{}, errors.New("Relative duration is out of range.")
		}
	}
	if dur, err := time.ParseDuration(rel); err == nil && dur > 0 {
		res := now.Add(dur)
		if !res.After(now) {
			return time.Time{}, errors.New("Relative duration is out of range.")
		}
		return res, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		if !t.After(now) {
			return time.Time{}, errors.New("Scheduled time must be in the future.")
		}
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			if layout == "2006-01-02" {
				t = time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, now.Location())
			}
			if !t.After(now) {
				return time.Time{}, errors.New("Scheduled time must be in the future.")
			}
			return t, nil
		}
	}
	if t, err := time.ParseInLocation("15:04", s, now.Location()); err == nil {
		cand := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if !cand.After(now) {
			cand = cand.Add(24 * time.Hour)
		}
		return cand, nil
	}
	return time.Time{}, errors.New("Use a relative duration (+30m, +2h, +1d) or date/time (2026-05-01 09:00).")
}

func wsPaneTitle(th m.Theme, title string) m.Node {
	return m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate().PadTRBL(0, 1, 0, 0))
}

func wsScrollRightPad(L Layout, scrolling bool, borderGap int) int {
	if scrolling {
		return L.ScrollGap
	}
	return max(0, L.PaneX-borderGap)
}

// wsWrapChipRows returns the exact terminal row height occupied by a wrapping row
// of flat or solid button chips (each having 2 columns of horizontal padding on both sides).
func wsWrapChipRows(innerW int, labels []string, gapX, gapY int) int {
	if len(labels) == 0 {
		return 0
	}
	if innerW <= 0 {
		return 1
	}
	lines := 1
	lineW := 0
	for _, lbl := range labels {
		w := len([]rune(lbl)) + 4
		if lineW == 0 {
			lineW = w
			continue
		}
		if lineW+gapX+w > innerW {
			lines++
			lineW = w
		} else {
			lineW += gapX + w
		}
	}
	return lines + max(0, lines-1)*gapY
}

// wsWrapTextLines returns the exact number of wrapped lines occupied by a wrapping row
// of zero-padding borderless text tabs or links.
func wsWrapTextLines(innerW int, labels []string, gapX int) int {
	if len(labels) == 0 {
		return 0
	}
	if innerW <= 0 {
		return 1
	}
	lines := 1
	lineW := 0
	for _, lbl := range labels {
		w := len([]rune(lbl))
		if lineW == 0 {
			lineW = w
			continue
		}
		if lineW+gapX+w > innerW {
			lines++
			lineW = w
		} else {
			lineW += gapX + w
		}
	}
	return lines
}

// wsFitTokenSummary joins whole tokens with ", " within maxCols and appends a "+N"
// overflow count instead of cutting mid-token.
func wsFitTokenSummary(tokens []string, maxCols int) string {
	if len(tokens) == 0 {
		return ""
	}
	all := strings.Join(tokens, ", ")
	if maxCols <= 0 || len([]rune(all)) <= maxCols {
		return all
	}
	for k := len(tokens) - 1; k >= 1; k-- {
		cand := fmt.Sprintf("%s +%d", strings.Join(tokens[:k], ", "), len(tokens)-k)
		if len([]rune(cand)) <= maxCols {
			return cand
		}
	}
	if len(tokens) == 1 {
		return tokens[0]
	}
	return fmt.Sprintf("+%d", len(tokens))
}

func wsWillScroll(winH, chrome, estRows int) bool {
	if winH <= 0 {
		return estRows > 20
	}
	return estRows > max(1, winH-chrome)
}

func wsPaneWrapScroll(L Layout, scrolling bool, borderGap int, children ...m.Node) m.Node {
	return m.VStack(children...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(1, wsScrollRightPad(L, scrolling, borderGap), 1, L.PaneX),
	)
}

// wsEditorialWrapScroll constrains single-column editorial destinations to MaxFormW
// on wide terminals while remaining full-width responsive on narrow terminals.
func wsEditorialWrapScroll(L Layout, scrolling bool, borderGap int, children ...m.Node) m.Node {
	return m.VStack(children...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(1, wsScrollRightPad(L, scrolling, borderGap), 1, L.PaneX),
	)
}

func wsCompactCardWrap(L Layout, scrolling bool, borderGap int, children ...m.Node) m.Node {
	return m.VStack(children...).Gap(0).Style(
		m.NewStyle().WPct(100).PadTRBL(0, wsScrollRightPad(L, scrolling, borderGap), 1, L.PaneX),
	)
}

// wsCardActionRow renders a wrapping card action row with 1-row top breathing room
// so action buttons inside compact cards never touch text lines above them.
func wsCardActionRow(L Layout, btns ...m.Node) m.Node {
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
	}, wrapActionRow(L, btns...))
}

// wsCardTextActionRow renders a wrapping row of borderless text actions inside a card
// with 1-row top breathing room and GapTextBtn horizontal separation so links never fuse.
func wsCardTextActionRow(L Layout, btns ...m.Node) m.Node {
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
	}, wrapTextActionRow(L, btns...))
}

// wsColoredCardPadY renders a rounded-border colored card with explicit vertical padding and inner gap.
func wsColoredCardPadY(L Layout, th m.Theme, borderColor m.Color, padY, gap int, children ...m.Node) m.Node {
	if !borderColor.IsSet() {
		borderColor = th.Border
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Col().GapAll(gap).
			WithBorder(m.BorderRounded).WithBorderColor(borderColor).
			PadXY(L.CardX, padY),
	}, children...)
}

// wsScrollWrapPad wraps a ScrollView with outer right and bottom padding so scrollbars stay
// clear of adjacent pane borders and footers without padding the ScrollView container directly.
func wsScrollWrapPad(right, bottom int, child m.Node) m.Node {
	if right <= 0 && bottom <= 0 {
		return child
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col().PadTRBL(0, right, bottom, 0),
	}, child)
}

// wsScrollBorderWrap offsets a ScrollView 1 column away from a right pane border
// and reserves 1 bottom breathing row above the footer divider.
func wsScrollBorderWrap(child m.Node) m.Node {
	return wsScrollWrapPad(1, 1, child)
}

// wsAtomicString stores a string safely across Matrix render and RPC goroutines.
type wsAtomicString struct {
	p atomic.Pointer[string]
}

func (s *wsAtomicString) Load() string {
	if s == nil {
		return ""
	}
	if v := s.p.Load(); v != nil {
		return *v
	}
	return ""
}

func (s *wsAtomicString) Store(v string) {
	if s == nil {
		return
	}
	if v == "" {
		s.p.Store(nil)
		return
	}
	val := v
	s.p.Store(&val)
}

func (s *wsAtomicString) Swap(v string) string {
	if s == nil {
		return ""
	}
	var next *string
	if v != "" {
		val := v
		next = &val
	}
	if prev := s.p.Swap(next); prev != nil {
		return *prev
	}
	return ""
}

func (s *wsAtomicString) CompareAndSwap(oldVal, newVal string) bool {
	if s == nil {
		return false
	}
	var next *string
	if newVal != "" {
		val := newVal
		next = &val
	}
	for {
		cur := s.p.Load()
		curVal := ""
		if cur != nil {
			curVal = *cur
		}
		if curVal != oldVal {
			return false
		}
		if s.p.CompareAndSwap(cur, next) {
			return true
		}
	}
}

// wsConfirmTarget pairs an active inline confirmation target with its return-focus button ID.
type wsConfirmTarget struct {
	target   string
	returnID string
}

// wsPendingConfirmFocus pairs a queued post-confirm focus target with the confirmation key
// that armed it so async completion handlers can clear only their own stale handoff outside
// UseUpdater closures.
type wsPendingConfirmFocus struct {
	forKey  string
	focusID string
}

func wsSetPendingConfirmFocus(ref *atomic.Pointer[wsPendingConfirmFocus], forKey, focusID string) {
	if ref == nil {
		return
	}
	if focusID == "" {
		ref.Store(nil)
		return
	}
	ref.Store(&wsPendingConfirmFocus{forKey: forKey, focusID: focusID})
}

func wsClearPendingConfirmFor(ref *atomic.Pointer[wsPendingConfirmFocus], forKey string) {
	if ref == nil || forKey == "" {
		return
	}
	if pf := ref.Load(); pf != nil && pf.forKey == forKey {
		ref.CompareAndSwap(pf, nil)
	}
}

func wsClearPendingConfirmPrefix(ref *atomic.Pointer[wsPendingConfirmFocus], prefix string) {
	if ref == nil || prefix == "" {
		return
	}
	if pf := ref.Load(); pf != nil && strings.HasPrefix(pf.forKey, prefix) {
		ref.CompareAndSwap(pf, nil)
	}
}

// wsPendingFocus describes a post-render focus handoff after a self-unmounting action button
// completes its mutation or reload.
type wsPendingFocus struct {
	originID      string
	fromModal     bool
	target        string
	fallback      string
	waitKey       string
	waitSeq       uint64
	waitSeq2      uint64
	waitBusyScope string
}

// wsCancelPendingFocusOnCapture clears a pending action focus handoff when focus moves to
// another control, while preserving handoffs triggered by a pointer click on originID or
// synthetic focus repair where RelatedTarget is nil.
func wsCancelPendingFocusOnCapture(ref *atomic.Pointer[wsPendingFocus], ev *m.FocusEvent) {
	if ref == nil || ev == nil || ev.RelatedTarget == nil {
		return
	}
	pf := ref.Load()
	if pf == nil {
		return
	}
	if pf.originID != "" && ev.Target != nil && ev.Target.ID() == pf.originID {
		return
	}
	ref.CompareAndSwap(pf, nil)
}

// wsClearPendingFocusOnBlur clears pending action focus handoffs when keyboard focus
// leaves the workspace pane, preserving fromModal handoffs only while a modal is open.
func wsClearPendingFocusOnBlur(ref *atomic.Pointer[wsPendingFocus], ev *m.FocusEvent) {
	if ref == nil {
		return
	}
	if ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
		return
	}
	if pf := ref.Load(); pf != nil && (!pf.fromModal || !anyUIModalOpen()) {
		ref.CompareAndSwap(pf, nil)
	}
}

// wsFocusEpoch tracks whether keyboard focus is inside a workspace pane and bumps a monotonic
// epoch whenever focus moves elsewhere, preventing async mutations and stale-confirm auto-clears
// from stealing focus after the user has navigated away.
type wsFocusEpoch struct {
	mu          sync.Mutex
	inPaneFlag  bool
	epoch       uint64
	clickOrigin string
	focusedID   string
}

func useWsFocusEpoch(c *m.Ctx) *wsFocusEpoch {
	return m.UseRef(c, &wsFocusEpoch{}).Current
}

func (e *wsFocusEpoch) inPane() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	v := e.inPaneFlag
	e.mu.Unlock()
	return v
}

func (e *wsFocusEpoch) focused() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	id := e.focusedID
	e.mu.Unlock()
	return id
}

func (e *wsFocusEpoch) clearFocused(id string) bool {
	if e == nil || id == "" {
		return false
	}
	e.mu.Lock()
	matched := e.focusedID == id
	if matched {
		e.focusedID = ""
	}
	e.mu.Unlock()
	return matched
}

func (e *wsFocusEpoch) capture(originID string) uint64 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	e.inPaneFlag = true
	e.epoch++
	e.clickOrigin = originID
	ep := e.epoch
	e.mu.Unlock()
	return ep
}

// allowTarget exempts the next programmatic focus transition to targetID from bumping the epoch.
func (e *wsFocusEpoch) allowTarget(targetID string) {
	if e == nil || targetID == "" {
		return
	}
	e.mu.Lock()
	e.clickOrigin = targetID
	e.mu.Unlock()
}

func (e *wsFocusEpoch) canFocus(startEpoch uint64) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	ok := e.inPaneFlag && e.epoch == startEpoch
	e.mu.Unlock()
	return ok
}

func (e *wsFocusEpoch) invalidate() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.clickOrigin = ""
	e.epoch++
	e.mu.Unlock()
}

// wsHandleFocusCapture updates focusEpoch and cancels pendingActionFocus unless the
// focus transition matches pendingActionFocus.originID or synthetic focus repair. It returns
// whether focusEpoch exempted the transition from bumping its epoch.
func wsHandleFocusCapture(e *wsFocusEpoch, ref *atomic.Pointer[wsPendingFocus], ev *m.FocusEvent) bool {
	exempt := e != nil && e.onFocusCapture(ev)
	wsCancelPendingFocusOnCapture(ref, ev)
	return exempt
}

func (e *wsFocusEpoch) onFocusCapture(ev *m.FocusEvent) bool {
	if e == nil {
		return false
	}
	targetID := ""
	hasRelated := false
	if ev != nil {
		if ev.Target != nil {
			targetID = ev.Target.ID()
		}
		if ev.RelatedTarget != nil {
			hasRelated = true
		}
	}
	e.mu.Lock()
	wasInPane := e.inPaneFlag
	e.inPaneFlag = true
	e.focusedID = targetID
	if targetID != "" && e.clickOrigin == targetID {
		e.clickOrigin = ""
		e.mu.Unlock()
		return true
	}
	if hasRelated || !wasInPane {
		e.clickOrigin = ""
		e.epoch++
		e.mu.Unlock()
		return false
	}
	e.clickOrigin = ""
	e.mu.Unlock()
	return true
}

func (e *wsFocusEpoch) onBlurCapture(ev *m.FocusEvent) {
	if e == nil {
		return
	}
	if ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
		return
	}
	keepFocused := anyUIModalOpen()
	e.mu.Lock()
	e.inPaneFlag = false
	e.clickOrigin = ""
	if !keepFocused {
		e.focusedID = ""
	}
	e.epoch++
	e.mu.Unlock()
}

// useWsScrollFocusRescue hands keyboard focus to fallback synchronously during commit
// before Matrix focus.repair() runs whenever a focused conditional ScrollView stops
// being focusable or unmounts.
func useWsScrollFocusRescue(c *m.Ctx, focusEpoch *wsFocusEpoch, id string, scrolls, blocked bool, fallback func() string, deps ...any) {
	appHandle := m.UseApp(c)
	prevScrollsRef := m.UseRef(c, false)
	prevBlockedRef := m.UseRef(c, false)
	effectDeps := make([]any, 0, len(deps)+3)
	effectDeps = append(effectDeps, id, scrolls, blocked)
	effectDeps = append(effectDeps, deps...)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if blocked || anyUIModalOpen() {
			prevBlockedRef.Current = true
			return nil
		}
		wasScrolls := prevScrollsRef.Current
		wasBlocked := prevBlockedRef.Current
		prevScrollsRef.Current = scrolls
		prevBlockedRef.Current = false
		if wasScrolls && !scrolls && focusEpoch != nil {
			canRescue := wasBlocked || focusEpoch.inPane()
			if focusEpoch.clearFocused(id) && canRescue && appHandle.SetFocus != nil && fallback != nil {
				if fb := fallback(); fb != "" {
					focusEpoch.allowTarget(fb)
					appHandle.SetFocus(fb)
				}
			}
		} else if !scrolls && focusEpoch != nil && !wasBlocked && !focusEpoch.inPane() {
			focusEpoch.clearFocused(id)
		}
		return nil
	}, effectDeps...)
}

// wsPendingModalFocus describes a post-render focus handoff inside an active local modal.
type wsPendingModalFocus struct {
	seq   uint64
	gen   uint64
	epoch uint64
	id    string
}

// wsTabGate coordinates destination unmount and profile generation switches atomically with reload sequence bumps.
type wsTabGate struct {
	mu      sync.RWMutex
	mounted bool
	gen     uint64
}

func (g *wsTabGate) begin(expectedGen uint64, seqRef *atomic.Uint64) (gen, seq uint64, ok bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.mounted || (expectedGen != 0 && g.gen != expectedGen) {
		return 0, 0, false
	}
	if seqRef != nil {
		seq = seqRef.Add(1)
	}
	return g.gen, seq, true
}

func (g *wsTabGate) valid(expectedGen uint64) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.mounted && g.gen == expectedGen
}

func (g *wsTabGate) validProfile(expectedGen uint64, app *state.App, profile string, switchSeq uint64) bool {
	return g.valid(expectedGen) && wsProfileSeqCurrent(app, profile, switchSeq)
}

func (g *wsTabGate) current() (gen uint64, mounted bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.gen, g.mounted
}

func (g *wsTabGate) bumpGen() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gen++
	return g.gen
}

func (g *wsTabGate) unmount() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mounted = false
	g.gen++
	return g.gen
}

// wsLoadDoneSeq tracks the latest completed reload sequence for a standalone destination.
type wsLoadDoneSeq struct {
	ok   uint64
	err  uint64
	tick uint64
}

type wsSeqUnlock struct {
	seq uint64
	fn  func()
}

// wsSeqUnlockQueue holds post-mutation unlock callbacks until a reload of at least
// the registered sequence finishes, preventing stale pre-mutation buttons from
// re-enabling before fresh data commits.
type wsSeqUnlockQueue struct {
	mu      sync.Mutex
	doneSeq uint64
	items   []wsSeqUnlock
}

func (q *wsSeqUnlockQueue) add(seq uint64, fn func()) {
	if q == nil || fn == nil {
		return
	}
	q.mu.Lock()
	if seq <= q.doneSeq {
		q.mu.Unlock()
		fn()
		return
	}
	q.items = append(q.items, wsSeqUnlock{seq: seq, fn: fn})
	q.mu.Unlock()
}

func (q *wsSeqUnlockQueue) runUpTo(seq uint64) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if seq > q.doneSeq {
		q.doneSeq = seq
	}
	var due []func()
	kept := q.items[:0]
	for _, it := range q.items {
		if it.seq <= q.doneSeq {
			due = append(due, it.fn)
		} else {
			kept = append(kept, it)
		}
	}
	for i := len(kept); i < len(q.items); i++ {
		q.items[i] = wsSeqUnlock{}
	}
	q.items = kept
	q.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}

func (q *wsSeqUnlockQueue) clear() {
	if q == nil {
		return
	}
	q.mu.Lock()
	clear(q.items)
	q.items = q.items[:0]
	q.mu.Unlock()
}

func wsStoreMaxU64(a *atomic.Uint64, v uint64) {
	if a == nil || v == 0 {
		return
	}
	for {
		cur := a.Load()
		if cur >= v {
			return
		}
		if a.CompareAndSwap(cur, v) {
			return
		}
	}
}

func wsClearPendingFocusWait(ref *atomic.Pointer[wsPendingFocus], waitKey string, seq uint64, second bool) {
	if ref == nil || seq == 0 {
		return
	}
	pf := ref.Load()
	if pf == nil || pf.fromModal || pf.waitKey != waitKey {
		return
	}
	want := pf.waitSeq
	if second {
		want = pf.waitSeq2
	}
	if want > 0 && want <= seq {
		ref.CompareAndSwap(pf, nil)
	}
}

// wsKanbanPriorityLabel formats ascending Kanban integer priorities without inverted "P0" prefixes.
func wsKanbanPriorityLabel(p int32) string {
	switch {
	case p <= 0:
		return "Normal"
	case p == 1:
		return "High"
	case p == 2:
		return "High 2"
	case p == 3:
		return "Urgent"
	default:
		return fmt.Sprintf("Pri %d", p)
	}
}

// wsKanbanPriorityHint returns the live scale label and semantic color for a priority input string.
func wsKanbanPriorityHint(th m.Theme, raw string) (string, m.Color) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return wsKanbanPriorityLabel(0), th.FGSecondary
	}
	v, err := strconv.ParseInt(s, 10, 32)
	if err != nil || v < 0 {
		return "Invalid", th.Error
	}
	switch {
	case v >= 3:
		return wsKanbanPriorityLabel(int32(v)), th.Error
	case v >= 1:
		return wsKanbanPriorityLabel(int32(v)), th.Warning
	default:
		return wsKanbanPriorityLabel(int32(v)), th.FGSecondary
	}
}

// wsLspServerUninstalled reports whether a language server state indicates a missing binary.
func wsLspServerUninstalled(st string) bool {
	low := strings.ToLower(strings.TrimSpace(st))
	return low == "not installed" || low == "not_installed" || low == "missing"
}

// wsLspServerInstalled reports whether a language server is currently running or installed locally.
func wsLspServerInstalled(sv *lspv1.Server) bool {
	if sv == nil {
		return false
	}
	if len(sv.GetRunning()) > 0 {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(sv.GetState()))
	return low == "running" || low == "installed"
}

// wsGenDescNeedsAPIKey reports whether a media provider description specifies API-key-only setup.
func wsGenDescNeedsAPIKey(desc string) bool {
	low := strings.ToLower(state.CleanText(desc))
	return strings.Contains(low, "api key") && !strings.Contains(low, "sign-in") && !strings.Contains(low, "sign in")
}

func wsStatusCell(th m.Theme, label string, fg m.Color, width int) m.Node {
	if !fg.IsSet() {
		fg = th.FGSecondary
	}
	return m.Text(label, m.NewStyle().FGColor(fg).Bold().W(width).Fixed().Truncate())
}

func wsHeaderWithRefresh(L Layout, th m.Theme, refresh m.Node, leading ...m.Node) m.Node {
	parts := make([]m.Node, 0, len(leading)+2)
	for _, n := range leading {
		if n != nil {
			parts = append(parts, n)
		}
	}
	if len(parts) > 0 && refresh != nil {
		parts = append(parts, wsKeyNode("ws-hdr-sep", m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed())))
	}
	if refresh != nil {
		parts = append(parts, wsKeyNode("ws-hdr-ref", refresh))
	}
	return m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
}

func useWsProfileSwitchSeq(c *m.Ctx, app *state.App) uint64 {
	if app == nil {
		return 0
	}
	return m.UseStoreSelect(c, app.Link, func(l state.Link) uint64 { return l.ProfileSwitchSeq })
}

func useWsSwitchRollbackSeq(c *m.Ctx, app *state.App) uint64 {
	if app == nil {
		return 0
	}
	return m.UseStoreSelect(c, app.Link, func(l state.Link) uint64 { return l.SwitchRollbackSeq })
}

// wsCommittedProfileMatches reports whether the app's committed profile and switch
// sequence still match, ignoring transient mid-switch profileSwitching state.
func wsCommittedProfileMatches(app *state.App, profile string, switchSeq uint64) bool {
	if app == nil || app.Context().Err() != nil {
		return false
	}
	if app.Link != nil {
		link := app.Link.Get()
		if link.ProfileSwitchSeq != switchSeq {
			return false
		}
		if profile != "" && link.Profile != profile {
			return false
		}
	}
	return true
}

// wsLoadProfileToken captures the current switchRollbackSeq when no profile switch is in flight
// and the app matches the expected profile and switchSeq.
func wsLoadProfileToken(app *state.App, profile string, switchSeq uint64) (uint64, bool) {
	if app == nil {
		return 0, false
	}
	tokSwitchSeq, rollbackSeq, ok := app.ProfileSwitchToken()
	if !ok || tokSwitchSeq != switchSeq {
		return 0, false
	}
	if !wsCommittedProfileMatches(app, profile, switchSeq) {
		return 0, false
	}
	return rollbackSeq, true
}

// wsLoadProfileCurrent reports whether no committed or rolled-back profile switch occurred
// since startRollbackSeq was captured for (profile, switchSeq).
func wsLoadProfileCurrent(app *state.App, profile string, switchSeq, startRollbackSeq uint64) bool {
	if app == nil || !app.CheckProfileStable(switchSeq, startRollbackSeq) {
		return false
	}
	return wsCommittedProfileMatches(app, profile, switchSeq)
}

// wsProfileCurrent reports whether a destination's rendered profile scope still matches
// the app's live active profile and switch sequence, and no profile switch is in flight.
func wsProfileCurrent(app *state.App, profile string, switchSeq uint64, lastProfile string, lastSwitchSeq uint64) bool {
	if app == nil || !app.CheckProfileSeq(switchSeq) || profile != lastProfile || switchSeq != lastSwitchSeq {
		return false
	}
	if app.Link != nil {
		link := app.Link.Get()
		if link.ProfileSwitchSeq != switchSeq {
			return false
		}
		if profile != "" && link.Profile != profile {
			return false
		}
	}
	return true
}

// wsProfileSeqCurrent reports whether the app is still active, not mid-profile-switch,
// and still on the captured profile and switch sequence. Safe to call from goroutines.
func wsProfileSeqCurrent(app *state.App, profile string, switchSeq uint64) bool {
	if app == nil || !app.CheckProfileSeq(switchSeq) {
		return false
	}
	if app.Link != nil {
		link := app.Link.Get()
		if link.ProfileSwitchSeq != switchSeq {
			return false
		}
		if profile != "" && link.Profile != profile {
			return false
		}
	}
	return true
}

func useWsScrollReset(c *m.Ctx, ref *m.Ref[*m.ScrollHandle], deps ...any) {
	m.UseLayoutEffect(c, func() m.Cleanup {
		if h := ref.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		return nil
	}, deps...)
}

func useWsListResetGen(c *m.Ctx, deps ...any) uint64 {
	gen, updateGen := m.UseUpdater(c, uint64(0))
	mountedRef := m.UseRef(c, false)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !mountedRef.Current {
			mountedRef.Current = true
			return nil
		}
		updateGen(func(v uint64) uint64 { return v + 1 })
		return nil
	}, deps...)
	return gen
}

func wsMicroCountLabel(title string, count int) string {
	if count > 0 {
		return fmt.Sprintf("%s (%d)", title, count)
	}
	return title
}

// wsFormFieldGroup binds a field micro-label directly above its controls (Gap 0) so sibling
// field groups inside a GapBlock form card stay visually grouped with their inputs.
func wsFormFieldGroup(label m.Node, body ...m.Node) m.Node {
	parts := make([]m.Node, 0, len(body)+1)
	if label != nil {
		parts = append(parts, label)
	}
	parts = append(parts, body...)
	return m.VStack(parts...).Gap(0).Style(m.NewStyle().WPct(100))
}

func wsMicroHeaderRow(L Layout, th m.Theme, label string, trailing ...m.Node) m.Node {
	parts := make([]m.Node, 0, 1+len(trailing))
	parts = append(parts, m.Box(m.Props{
		Style: m.NewStyle().Grow(1).MinW(0).Row().Align(m.AlignCenter).Clip(),
	}, microLabel(th, label)))
	for _, n := range trailing {
		if n != nil {
			parts = append(parts, n)
		}
	}
	return m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter))
}

func wsIsTrailingStopWord(w string) bool {
	switch w {
	case "and", "or", "with", "your", "the", "a", "an", "of", "to", "for", "in", "on", "by", "its", "via", "from", "requires", "needs":
		return true
	default:
		return false
	}
}

func wsTruncateClean(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 2 {
		return string(r[:maxRunes])
	}
	cut := string(r[:maxRunes-1])
	snappedClause := false
	// Prefer a clause boundary (comma or semicolon) in the second half before the cutoff.
	for i := maxRunes - 1; i >= maxRunes/2; i-- {
		if (r[i] == ',' || r[i] == ';') && (i+1 >= len(r) || !unicode.IsDigit(r[i+1])) {
			cut = string(r[:i])
			snappedClause = true
			break
		}
	}
	// Otherwise snap back to the prior word boundary when the cutoff splits a word.
	if !snappedClause && !unicode.IsSpace(r[maxRunes-1]) {
		if sp := strings.LastIndexFunc(cut, unicode.IsSpace); sp > 0 && len([]rune(cut[:sp])) >= maxRunes/2 {
			cut = cut[:sp]
		}
	}
	// Strip trailing punctuation and dangling stop words so descriptions never end mid-phrase.
	for {
		cut = strings.TrimRight(cut, " \t,.;:-/")
		sp := strings.LastIndexFunc(cut, unicode.IsSpace)
		if sp <= 0 {
			break
		}
		lastWord := strings.ToLower(strings.Trim(cut[sp+1:], ",.;:-/"))
		if !wsIsTrailingStopWord(lastWord) {
			break
		}
		cut = cut[:sp]
	}
	cut = strings.TrimRight(cut, " \t,.;:-/")
	if cut == "" {
		return string(r[:maxRunes-1]) + "…"
	}
	return cut + "…"
}

func wsKeyed(key string, node m.Node) m.Node {
	if el, ok := node.(*m.Element); ok {
		return el.Key(key)
	}
	return m.Box(m.Props{Style: m.NewStyle().WPct(100)}, node).Key(key)
}

func wsModalWrappedRows(text string, innerW int) int {
	if text == "" {
		return 0
	}
	w := max(1, innerW)
	total := 0
	for _, line := range strings.Split(text, "\n") {
		n := len([]rune(line))
		total += max(1, (n+w-1)/w)
	}
	return max(1, total)
}

func wsModalScrollBody(L Layout, id string, winH, estRows int, lines []m.Node) m.Node {
	availH := modalMaxBodyH(winH, true, true)
	scrollH := availH
	scrolls := estRows > availH
	rightPad := 0
	if scrolls {
		rightPad = L.ScrollGap
	}
	return m.ScrollView(m.ScrollViewProps{
		ID:        focusableID(id, scrolls),
		Focusable: scrolls,
		Style:     m.NewStyle().WPct(100).MaxH(scrollH).Grow(1).MinH(0),
	}, m.VStack(lines...).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(0, rightPad, 0, 0)))
}

func wsPlural(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func wsIsUnimplemented(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "unimplemented") || strings.Contains(low, "not implemented")
}

func wsIsFailedPrecondition(err error) bool {
	if err == nil {
		return false
	}
	var ce *connect.Error
	return errors.As(err, &ce) && ce.Code() == connect.CodeFailedPrecondition
}

func wsEscapeKey(fn func()) func(*m.KeyEvent) {
	return func(ev *m.KeyEvent) {
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if fn != nil {
				fn()
			}
		}
	}
}

func wsLastNonEmptyLine(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if clean := state.CleanText(lines[i]); clean != "" {
			return clean
		}
	}
	return ""
}

func wsErrMessage(err error) (msg string, unimpl bool) {
	if err == nil {
		return "", false
	}
	if wsIsUnimplemented(err) {
		return "Not enabled on this server.", true
	}
	return state.ErrorMessage(err), false
}

const wsNotConnectedMsg = "Not connected to server."

func wsOffline(app *state.App) bool {
	return app == nil || app.Client() == nil
}

func wsOfflineEmpty(app *state.App, empty string) string {
	if wsOffline(app) {
		return wsNotConnectedMsg
	}
	return empty
}

func wsNotifyOffline(app *state.App, title string) {
	if app != nil {
		app.Notify("error", title, wsNotConnectedMsg)
	}
}

func wsEmptyOrErr(th m.Theme, loading bool, loadLabel, errMsg string, unimpl bool, emptyMsg string) m.Node {
	if loading {
		return m.Spinner(m.SpinnerProps{Label: loadLabel})
	}
	if errMsg != "" {
		col := th.Error
		if unimpl {
			col = th.FGSecondary
		}
		return m.Text(errMsg, m.NewStyle().FGColor(col).WrapMode(m.WrapWord))
	}
	return m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
}

func wsCleanLabel(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	s = strings.NewReplacer("_", " ", "-", " ").Replace(s)
	fields := strings.Fields(s)
	for i, f := range fields {
		r := []rune(f)
		if len(r) > 0 {
			r[0] = unicode.ToUpper(r[0])
			fields[i] = string(r)
		}
	}
	return strings.Join(fields, " ")
}

func wsSkillDisplayName(raw string) string {
	if pfx, rest, ok := strings.Cut(raw, ":"); ok && strings.HasPrefix(rest, pfx+"-") {
		return pfx + ":" + strings.TrimPrefix(rest, pfx+"-")
	}
	return raw
}

func wsOneLineSummary(s string) string {
	s = state.CleanText(s)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.TrimLeft(line, "# ")
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = strings.TrimSpace(line[2:])
		}
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "__", "")
		line = strings.ReplaceAll(line, "`", "")
		if fields := strings.Fields(line); len(fields) > 0 {
			return strings.Join(fields, " ")
		}
	}
	return ""
}

// wsCleanCatalogSummary strips trailing parenthetical glosses containing scripts
// that render as tofu boxes in monospace fonts when readable text precedes them.
// It is used only for built-in Skills catalog table summaries.
func wsCleanCatalogSummary(s string) string {
	s = wsOneLineSummary(s)
	if s == "" || !hasUnsupportedTerminalScript(s) {
		return s
	}
	trail := ""
	body := strings.TrimSpace(s)
	if n := len(body); n > 0 && (body[n-1] == '.' || body[n-1] == '!' || body[n-1] == '?') {
		trail = body[n-1:]
		body = strings.TrimSpace(body[:n-1])
	}
	for {
		var openTok, closeTok string
		switch {
		case strings.HasSuffix(body, ")"):
			openTok, closeTok = "(", ")"
		case strings.HasSuffix(body, "）"):
			openTok, closeTok = "（", "）"
		default:
			goto done
		}
		openIdx := strings.LastIndex(body, openTok)
		if openIdx <= 0 {
			break
		}
		inner := body[openIdx+len(openTok) : len(body)-len(closeTok)]
		if !hasUnsupportedTerminalScript(inner) {
			break
		}
		prefix := strings.TrimSpace(body[:openIdx])
		if prefix == "" {
			break
		}
		body = prefix
	}
done:
	if trail != "" && body != "" {
		last := body[len(body)-1]
		if last != '.' && last != '!' && last != '?' {
			body += trail
		}
	}
	return body
}

func wsSkillDisplayPath(rawPath, skillsDir string) string {
	cleanPath := wsCleanPath(rawPath)
	if cleanPath == "" {
		return ""
	}
	if cleanBase := wsCleanPath(skillsDir); cleanBase != "" {
		if rel, err := filepath.Rel(cleanBase, cleanPath); err == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return wsMiddleTruncatePath(wsShortHomePath(cleanPath), 48)
}

func wsMiddleTruncatePath(path string, maxRunes int) string {
	r := []rune(path)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return path
	}
	parts := strings.Split(path, "/")
	if len(parts) >= 4 {
		tail := strings.Join(parts[len(parts)-2:], "/")
		head := parts[0]
		if head == "" && len(parts) > 1 {
			head = "/" + parts[1]
		}
		cand := head + "/…/" + tail
		if len([]rune(cand)) <= maxRunes {
			return cand
		}
		shortTail := "…/" + tail
		if len([]rune(shortTail)) <= maxRunes {
			return shortTail
		}
	}
	if maxRunes <= 4 {
		return string(r[len(r)-maxRunes:])
	}
	keepHead := (maxRunes - 1) / 3
	keepTail := maxRunes - 1 - keepHead
	return string(r[:keepHead]) + "…" + string(r[len(r)-keepTail:])
}

func wsEnsurePeriod(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	last := s[len(s)-1]
	if last == '.' || last == '!' || last == '?' {
		return s
	}
	return s + "."
}

func wsFormatTime(ts interface {
	IsValid() bool
	AsTime() time.Time
}) string {
	if ts == nil || !ts.IsValid() {
		return ""
	}
	t := ts.AsTime()
	if t.IsZero() {
		return ""
	}
	now := time.Now()
	d := t.Sub(now)
	if d < 0 {
		ago := -d
		switch {
		case ago < time.Minute:
			return "just now"
		case ago < time.Hour:
			return fmt.Sprintf("%dm ago", int(ago.Minutes()))
		case ago < 24*time.Hour:
			return fmt.Sprintf("%dh ago", int(ago.Hours()))
		default:
			return t.Local().Format("Jan 2 15:04")
		}
	}
	switch {
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("in %dh", int(d.Hours()))
	default:
		return t.Local().Format("Jan 2 15:04")
	}
}

func wsStateColor(th m.Theme, st string) m.Color {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "ok", "scheduled", "active", "connected", "running", "ready", "complete", "completed", "done", "allowed", "on", "delivered", "succeeded", "installed", "accepted", "received":
		return th.Success
	case "paused", "pending", "waiting", "connecting", "starting", "queued", "deferred", "blocked", "warning", "changed", "held", "stale", "outdated", "interrupted", "unknown", "left":
		return th.Warning
	case "error", "failed", "failing", "broken", "denied", "refused", "stopped", "dead", "missing":
		return th.Error
	case "working", "in_progress", "in progress", "live", "sending", "coalesced":
		return th.Primary
	default:
		return th.FGSecondary
	}
}

// wsHumanizeCron converts common 5-field cron expressions into short readable labels
// and returns the cleaned raw expression for complex schedules.
func wsHumanizeCron(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	switch strings.ToLower(s) {
	case "@hourly":
		return "Hourly"
	case "@daily", "@midnight":
		return "Daily 00:00"
	case "@weekly":
		return "Weekly"
	case "@monthly":
		return "Monthly"
	case "@yearly", "@annually":
		return "Yearly"
	}
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return s
	}
	minF, hourF, domF, monF, dowF := fields[0], fields[1], fields[2], fields[3], fields[4]

	if minF == "*" && hourF == "*" && domF == "*" && monF == "*" && dowF == "*" {
		return "Every minute"
	}
	if strings.HasPrefix(minF, "*/") && hourF == "*" && domF == "*" && monF == "*" && dowF == "*" {
		if n, err := strconv.Atoi(strings.TrimPrefix(minF, "*/")); err == nil && n > 0 {
			if n == 1 {
				return "Every minute"
			}
			return fmt.Sprintf("Every %dm", n)
		}
	}
	if strings.HasPrefix(hourF, "*/") && domF == "*" && monF == "*" && dowF == "*" {
		if mVal, merr := strconv.Atoi(minF); merr == nil && mVal == 0 {
			if hVal, herr := strconv.Atoi(strings.TrimPrefix(hourF, "*/")); herr == nil && hVal > 0 {
				if hVal == 1 {
					return "Hourly"
				}
				return fmt.Sprintf("Every %dh", hVal)
			}
		}
	}
	if hourF == "*" && domF == "*" && monF == "*" && dowF == "*" {
		if mVal, err := strconv.Atoi(minF); err == nil && mVal >= 0 && mVal <= 59 {
			if mVal == 0 {
				return "Hourly"
			}
			return fmt.Sprintf("Hourly :%02d", mVal)
		}
	}

	mVal, merr := strconv.Atoi(minF)
	hVal, herr := strconv.Atoi(hourF)
	if merr != nil || herr != nil || mVal < 0 || mVal > 59 || hVal < 0 || hVal > 23 {
		return s
	}
	hm := fmt.Sprintf("%02d:%02d", hVal, mVal)

	if domF == "*" && monF == "*" {
		lowDow := strings.ToLower(dowF)
		switch lowDow {
		case "*":
			return "Daily " + hm
		case "1-5", "mon-fri":
			return "Weekdays " + hm
		case "0,6", "6,0", "sat,sun", "sun,sat":
			return "Weekends " + hm
		}
		if day, ok := wsCronDayName(lowDow); ok {
			return day + " " + hm
		}
		if parts := strings.Split(lowDow, ","); len(parts) >= 2 && len(parts) <= 3 {
			days := make([]string, 0, len(parts))
			allOK := true
			for _, pt := range parts {
				if d, ok := wsCronDayName(strings.TrimSpace(pt)); ok {
					days = append(days, d)
				} else {
					allOK = false
					break
				}
			}
			if allOK {
				return strings.Join(days, "/") + " " + hm
			}
		}
	}
	if domF != "*" && monF == "*" && dowF == "*" {
		if dom, err := strconv.Atoi(domF); err == nil && dom >= 1 && dom <= 31 {
			return fmt.Sprintf("Day %d %s", dom, hm)
		}
	}
	return s
}

func wsCronDayName(tok string) (string, bool) {
	switch tok {
	case "0", "7", "sun":
		return "Sun", true
	case "1", "mon":
		return "Mon", true
	case "2", "tue":
		return "Tue", true
	case "3", "wed":
		return "Wed", true
	case "4", "thu":
		return "Thu", true
	case "5", "fri":
		return "Fri", true
	case "6", "sat":
		return "Sat", true
	default:
		return "", false
	}
}

func wsLooksLikeHexSHA(s string) bool {
	if len(s) < 6 || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// wsParseWorktreeLine parses one line of git worktree list output into path, short commit, and branch.
func wsParseWorktreeLine(raw string) (path, commit, branch string) {
	line := strings.TrimSpace(state.CleanText(raw))
	if line == "" {
		return "", "", ""
	}
	splitPrefix := func(prefix string) (string, string) {
		prefix = strings.TrimSpace(prefix)
		if sp := strings.LastIndexAny(prefix, " \t"); sp > 0 {
			cand := strings.TrimSpace(prefix[sp+1:])
			if wsLooksLikeHexSHA(cand) {
				if len(cand) > 8 {
					cand = cand[:8]
				}
				return strings.TrimSpace(prefix[:sp]), cand
			}
		}
		return prefix, ""
	}
	if lb, rb := strings.LastIndexByte(line, '['), strings.LastIndexByte(line, ']'); lb > 0 && rb > lb {
		branch = strings.TrimSpace(line[lb+1 : rb])
		path, commit = splitPrefix(line[:lb])
		return path, commit, branch
	}
	if lp, rp := strings.LastIndexByte(line, '('), strings.LastIndexByte(line, ')'); lp > 0 && rp > lp {
		tag := strings.TrimSpace(line[lp+1 : rp])
		if strings.EqualFold(tag, "detached head") {
			branch = "detached"
		} else {
			branch = tag
		}
		path, commit = splitPrefix(line[:lp])
		return path, commit, branch
	}
	fields := strings.Fields(line)
	if len(fields) >= 3 && wsLooksLikeHexSHA(fields[1]) {
		sha := fields[1]
		if len(sha) > 8 {
			sha = sha[:8]
		}
		return fields[0], sha, strings.Trim(strings.Join(fields[2:], " "), "[]()")
	}
	if len(fields) == 2 && wsLooksLikeHexSHA(fields[1]) {
		sha := fields[1]
		if len(sha) > 8 {
			sha = sha[:8]
		}
		return fields[0], sha, ""
	}
	return line, "", ""
}

// wsShortHomePath replaces the current user's home directory prefix with "~".
func wsShortHomePath(path string) string {
	cleanPath := strings.TrimRight(strings.TrimSpace(path), "/")
	if cleanPath == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = strings.TrimRight(home, "/")
		if cleanPath == home {
			return "~"
		}
		if strings.HasPrefix(cleanPath, home+"/") {
			return "~" + strings.TrimPrefix(cleanPath, home)
		}
	}
	return cleanPath
}

// wsShortWorktreePath returns "Main" when path matches repo, a relative path inside repo,
// or a home-shortened path.
func wsShortWorktreePath(path, repo string) string {
	cleanPath := strings.TrimRight(strings.TrimSpace(path), "/")
	cleanRepo := strings.TrimRight(strings.TrimSpace(repo), "/")
	if cleanPath == "" {
		return ""
	}
	if cleanRepo != "" {
		if cleanPath == cleanRepo {
			return "Main"
		}
		if strings.HasPrefix(cleanPath, cleanRepo+"/") {
			return "./" + strings.TrimPrefix(cleanPath, cleanRepo+"/")
		}
	}
	return wsShortHomePath(cleanPath)
}

func wsCleanPath(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	return filepath.Clean(s)
}

func wsWorktreeState(th m.Theme, raw string) (string, m.Color) {
	low := strings.ToLower(strings.TrimSpace(state.CleanText(raw)))
	switch {
	case low == "keep":
		return "Keep", th.Success
	case strings.HasPrefix(low, "reap"):
		return wsCleanLabel(low), th.Warning
	case low == "dirty":
		return "Dirty", th.Warning
	case low == "unpushed":
		return "Unpushed", th.Warning
	case low == "archived", low == "discarded", low == "removed":
		return wsCleanLabel(low), th.FGSecondary
	case low == "missing":
		return "Missing", th.Error
	case low == "locked":
		return "Locked", th.Warning
	case low == "":
		return "Active", th.FGSecondary
	default:
		return wsCleanLabel(low), wsStateColor(th, low)
	}
}

func wsSelectBtnVariant(selected bool) m.ButtonVariant {
	_ = selected
	return m.ButtonFlat
}

func wsSelectBtnRole(selected bool) m.ColorRole {
	if selected {
		return m.RolePrimary
	}
	return m.RoleDefault
}

func wsSelectBtnLabel(label string, selected bool) string {
	if selected {
		return "● " + label
	}
	return label
}

type wsRowLinkProps struct {
	id       string
	label    string
	fg       m.Color
	disabled bool
	onClick  func()
}

// wsRowLinkComp renders a mouse-clickable non-focusable text action for use inside VirtualList rows
// so pressing Tab exits the list cleanly while keyboard shortcuts and mouse clicks both operate on rows.
var wsRowLinkComp = m.Component(func(c *m.Ctx, p wsRowLinkProps) m.Node {
	th := m.UseTheme(c)
	hovered, setHovered := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if p.disabled {
			setHovered(false)
		}
		return nil
	}, p.disabled)
	fg := p.fg
	if p.disabled {
		fg = th.FGDisabled
	} else {
		if !fg.IsSet() {
			fg = th.FGSecondary
		}
		if hovered {
			fg = th.FGHighlightStrong
		}
	}
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0).FGColor(fg)
	if !p.disabled {
		st.MouseShape = m.MouseShapePointer
	}
	lblSt := m.NewStyle().FGColor(fg).NoWrapText()
	if hovered && !p.disabled {
		lblSt = lblSt.Underline()
	}
	return m.Box(m.Props{
		ID:        p.id,
		Focusable: false,
		Style:     st,
		OnClick: func(ev *m.MouseEvent) {
			if p.disabled {
				return
			}
			ev.StopPropagation()
			if p.onClick != nil {
				p.onClick()
			}
		},
		OnMouseEnter: func(*m.MouseEvent) {
			if !p.disabled {
				setHovered(true)
			}
		},
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
	}, m.Text(p.label, lblSt))
})

func wsRowLink(id, label string, fg m.Color, disabled bool, onClick func()) m.Node {
	return wsRowLinkComp(wsRowLinkProps{
		id:       id,
		label:    label,
		fg:       fg,
		disabled: disabled,
		onClick:  onClick,
	}).Key(id)
}
