package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

const (
	appearanceSectionKey  = "__tui_appearance__"
	pickerFilterThreshold = 8 // Shows the inline filter input above picker lists larger than this count.
	switchLabelIndent     = 3 // Matches uiSwitch track width (2) plus label gap (1).
)

type settingsProps struct {
	app             *state.App
	layout          Layout
	prefs           Prefs
	onPrefsChange   func(Prefs)
	initialSection  string
	initialKey      string
	navSeq          uint64
	onSectionChange func(string)
	onToggleFocus   func(bool)
	onFilterFocus   func(bool)
	onCanBack       func(bool)
	onDrillHint     func(string)
	openView        func(target string)
	linkRev         uint64
	profile         string
}

func normalizeSectionMatch(raw string) string {
	parts := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(raw)), func(r rune) bool {
		return r == ' ' || r == '_' || r == '-' || r == '\t'
	})
	return strings.Join(parts, "_")
}

var settingsSystemAreaKeys = map[string]bool{
	"server":      true,
	"api":         true,
	"peers":       true,
	"backup":      true,
	"packages":    true,
	"doctor":      true,
	"launch":      true,
	"status":      true,
	"logging":     true,
	"updates":     true,
	"debug":       true,
	"lifecycle":   true,
	"monitoring":  true,
	"diagnostics": true,
	"uninstall":   true,
}

func settingsSectionMap(resp *configv1.ListResponse) map[string]*configv1.Section {
	if resp == nil {
		return nil
	}
	out := make(map[string]*configv1.Section, len(resp.GetSections()))
	for _, sec := range resp.GetSections() {
		if sec != nil && sec.GetKey() != "" {
			out[sec.GetKey()] = sec
		}
	}
	return out
}

// settingsResolveArea maps any section key (including Into sections, nested non-Area
// subsections, and companion Pet sections) to its owning top-level Settings menu area.
func settingsResolveArea(secByKey map[string]*configv1.Section, key string) string {
	if key == "" || len(secByKey) == 0 {
		return key
	}
	curKey := key
	seen := map[string]bool{}
	for left := len(secByKey) + 1; curKey != "" && left > 0; left-- {
		if seen[curKey] {
			break
		}
		seen[curKey] = true
		sec := secByKey[curKey]
		if sec == nil {
			break
		}
		if into := sec.GetInto(); into != "" {
			curKey = into
			continue
		}
		if sec.GetArea() {
			break
		}
		if areaOf := sec.GetAreaOf(); areaOf != "" && areaOf != curKey {
			curKey = areaOf
			continue
		}
		if parent := sec.GetParent(); parent != "" {
			curKey = parent
			continue
		}
		break
	}
	// Companion pet settings belong inside Widgets rather than as a standalone top-level section.
	if curKey == "pet" && secByKey["widgets"] != nil {
		return "widgets"
	}
	return curKey
}

func settingsSettingArea(secByKey map[string]*configv1.Section, s *configv1.Setting) string {
	if s == nil {
		return ""
	}
	return settingsResolveArea(secByKey, cmp.Or(s.GetPlace(), s.GetSection()))
}

func settingsIsMenuArea(secByKey map[string]*configv1.Section, sec *configv1.Section) bool {
	if sec == nil || sec.GetInto() != "" {
		return false
	}
	if !sec.GetArea() && sec.GetParent() != "" {
		return false
	}
	if sec.GetKey() == "pet" && secByKey["widgets"] != nil {
		return false
	}
	return true
}

func settingsSectionBelongsTo(secByKey map[string]*configv1.Section, secKey, targetSubKey string) bool {
	if secKey == "" || targetSubKey == "" {
		return false
	}
	curKey := secKey
	seen := map[string]bool{}
	for left := len(secByKey) + 1; curKey != "" && left > 0; left-- {
		if curKey == targetSubKey {
			return true
		}
		if seen[curKey] {
			break
		}
		seen[curKey] = true
		sec := secByKey[curKey]
		if sec == nil {
			break
		}
		curKey = sec.GetParent()
	}
	return false
}

func settingsSubsectionTitle(secByKey map[string]*configv1.Section, areaKey string, s *configv1.Setting) string {
	if s == nil || len(secByKey) == 0 {
		return ""
	}
	curKey := cmp.Or(s.GetSection(), s.GetPlace())
	if curKey == "" || curKey == areaKey {
		return ""
	}
	var parts []string
	seen := map[string]bool{}
	seenTitles := map[string]bool{}
	for left := len(secByKey) + 1; curKey != "" && curKey != areaKey && left > 0; left-- {
		if seen[curKey] {
			break
		}
		seen[curKey] = true
		sec := secByKey[curKey]
		if sec == nil {
			break
		}
		if title := state.CleanText(cmp.Or(sec.GetTitle(), sec.GetKey())); title != "" {
			low := strings.ToLower(title)
			if !seenTitles[low] {
				seenTitles[low] = true
				parts = append(parts, title)
			}
		}
		if areaKey == "widgets" && curKey == "pet" {
			break
		}
		next := sec.GetParent()
		if next == "" || settingsResolveArea(secByKey, next) != areaKey {
			next = sec.GetInto()
		}
		if next == "" || next == areaKey || settingsResolveArea(secByKey, next) != areaKey {
			break
		}
		curKey = next
	}
	if len(parts) == 0 {
		return ""
	}
	slices.Reverse(parts)
	settingTitle := state.CleanText(s.GetTitle())
	if settingTitle != "" {
		last := parts[len(parts)-1]
		if strings.EqualFold(settingTitle, last) || strings.HasPrefix(strings.ToLower(settingTitle), strings.ToLower(last)+" ") {
			parts = parts[:len(parts)-1]
		}
	}
	return strings.Join(parts, " · ")
}

type secRow struct {
	Key      string
	Title    string
	Group    string
	Changed  int
	IsHeader bool
	IsSpacer bool
}

type settingsSectionsListProps struct {
	id           string
	items        []secRow
	selectedIdx  int
	selectedKey  string
	filterText   string
	resetSeq     uint64
	layout       Layout
	isSinglePane bool
	visH         int
	onSelect     func(int, secRow)
	onActivate   func(int, secRow)
}

var settingsSectionsListComp = m.Component(func(c *m.Ctx, p settingsSectionsListProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	measureRef, vpRect := m.UseMeasure(c)
	L := p.layout

	scrollTop, setScrollTop := m.UseState(c, 0)
	revealSeq, setRevealSeq := m.UseUpdater(c, uint64(0))
	prevSelIdxRef := m.UseRef(c, -1)
	prevSelKeyRef := m.UseRef(c, "")
	prevFilterRef := m.UseRef(c, p.filterText)
	prevResetSeqRef := m.UseRef(c, p.resetSeq)
	prevVisHRef := m.UseRef(c, -1)
	prevRevealSeqRef := m.UseRef(c, uint64(0))
	barHover, setBarHover := m.UseState(c, false)
	barGrabRef := m.UseRef(c, 0)

	isNonSel := func(r secRow) bool { return r.IsHeader || r.IsSpacer }
	firstSel := -1
	lastSel := -1
	for i, r := range p.items {
		if isNonSel(r) {
			continue
		}
		if firstSel < 0 {
			firstSel = i
		}
		lastSel = i
	}
	selIdx := p.selectedIdx
	if selIdx >= len(p.items) || (selIdx >= 0 && isNonSel(p.items[selIdx])) {
		selIdx = -1
	}
	selKey := ""
	if selIdx >= 0 && selIdx < len(p.items) {
		selKey = cmp.Or(p.selectedKey, p.items[selIdx].Key)
	}

	visH := max(1, p.visH)
	if vpRect.H > 0 {
		visH = vpRect.H
	}
	maxScroll := max(0, len(p.items)-visH)
	scrolls := maxScroll > 0
	showBar := scrolls && visH >= 2

	m.UseEffect(c, func() m.Cleanup {
		if !showBar && barHover {
			setBarHover(false)
		}
		return nil
	}, showBar, barHover)

	// Always reveal the group header directly above the selected item on mount, selection
	// movement, keyboard reveal, filter change, or viewport resize - never fighting OnWheel.
	revealIdx := selIdx
	if visH >= 2 && selIdx > 0 && p.items[selIdx-1].IsHeader {
		revealIdx = selIdx - 1
	}
	filterChanged := p.filterText != prevFilterRef.Current
	resetChanged := p.resetSeq != prevResetSeqRef.Current
	shouldReveal := resetChanged ||
		selIdx != prevSelIdxRef.Current ||
		selKey != prevSelKeyRef.Current ||
		visH != prevVisHRef.Current ||
		revealSeq != prevRevealSeqRef.Current ||
		filterChanged
	effTop := min(max(0, scrollTop), maxScroll)
	if resetChanged {
		effTop = 0
	}
	if shouldReveal {
		if selIdx >= 0 {
			if revealIdx < effTop {
				effTop = revealIdx
			} else if selIdx >= effTop+visH {
				effTop = min(maxScroll, selIdx-visH+1)
			}
		} else if filterChanged {
			effTop = 0
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		prevSelIdxRef.Current = selIdx
		prevSelKeyRef.Current = selKey
		prevFilterRef.Current = p.filterText
		prevResetSeqRef.Current = p.resetSeq
		prevVisHRef.Current = visH
		prevRevealSeqRef.Current = revealSeq
		if scrollTop != effTop {
			setScrollTop(effTop)
		}
		return nil
	}, selIdx, selKey, p.filterText, p.resetSeq, visH, maxScroll, effTop, revealSeq)

	selectRow := func(idx int) {
		if idx < 0 || idx >= len(p.items) || isNonSel(p.items[idx]) {
			return
		}
		if idx != selIdx && p.onSelect != nil {
			p.onSelect(idx, p.items[idx])
		}
	}

	stepSel := func(delta int) {
		if selIdx < 0 {
			if delta < 0 && lastSel >= 0 {
				selectRow(lastSel)
			} else if firstSel >= 0 {
				selectRow(firstSel)
			}
			return
		}
		step := 1
		if delta < 0 {
			step = -1
		}
		for j := selIdx + step; j >= 0 && j < len(p.items); j += step {
			if !isNonSel(p.items[j]) {
				selectRow(j)
				return
			}
		}
	}

	jumpSel := func(target int, preferEnd bool) {
		if len(p.items) == 0 {
			return
		}
		if selIdx < 0 {
			if preferEnd && lastSel >= 0 {
				selectRow(lastSel)
			} else if firstSel >= 0 {
				selectRow(firstSel)
			}
			return
		}
		target = min(max(0, target), len(p.items)-1)
		if !isNonSel(p.items[target]) {
			selectRow(target)
			return
		}
		step := 1
		if target < selIdx {
			step = -1
		}
		for j := target + step; j >= 0 && j < len(p.items); j += step {
			if !isNonSel(p.items[j]) {
				selectRow(j)
				return
			}
		}
		for j := target - step; j >= 0 && j < len(p.items); j -= step {
			if !isNonSel(p.items[j]) {
				selectRow(j)
				return
			}
		}
	}

	rowRightPad := max(0, L.PaneX-1)
	if showBar {
		rowRightPad = L.ScrollGap
	}
	rowFocused := focus.Focused
	dimSelBG := unfocusedSelBG(th)

	endIdx := min(len(p.items), effTop+visH)
	visibleNodes := make([]m.Node, 0, max(0, endIdx-effTop))
	for i := effTop; i < endIdx; i++ {
		r := p.items[i]
		if r.IsSpacer {
			visibleNodes = append(visibleNodes, m.Box(m.Props{
				Key:   r.Key,
				Style: m.NewStyle().WPct(100).H(1).Fixed(),
			}))
			continue
		}
		if r.IsHeader {
			visibleNodes = append(visibleNodes, m.Box(m.Props{
				Key:   r.Key,
				Style: m.NewStyle().WPct(100).H(1).Fixed().Clip(),
			}, listGroupHeader(L, th, r.Title)))
			continue
		}

		selected := i == selIdx
		titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
		if selected && rowFocused {
			titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
		} else if selected {
			titleSt = titleSt.FGColor(th.FG).BGColor(dimSelBG)
		}
		rowItems := []m.Node{m.Text(r.Title, titleSt)}
		if r.Changed > 0 {
			badgeSt := m.NewStyle().Fixed().NoWrapText().FGColor(selectedAccentFG(th, th.Warning, selected)).PadTRBL(0, 0, 0, 1)
			if selected && rowFocused {
				badgeSt = badgeSt.BGColor(th.FGHighlightBG).Bold()
			} else if selected {
				badgeSt = badgeSt.BGColor(dimSelBG)
			}
			rowItems = append(rowItems, m.Text(fmt.Sprintf("(%d)", r.Changed), badgeSt))
		}
		if p.isSinglePane {
			chevSt := m.NewStyle().Fixed().NoWrapText().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 1)
			if selected && rowFocused {
				chevSt = chevSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
			} else if selected {
				chevSt = chevSt.FGColor(th.FGSecondaryHover).BGColor(dimSelBG)
			}
			rowItems = append(rowItems, m.Text("›", chevSt))
		}
		rowContent := listRowFocus(L, th, selected, rowFocused, rowRightPad,
			m.HStack(rowItems...).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)

		rowIdx := i
		rowEntry := r
		rowWrapSt := m.NewStyle().WPct(100).H(1).Fixed().Clip()
		rowWrapSt.MouseShape = m.MouseShapePointer
		visibleNodes = append(visibleNodes, m.Box(m.Props{
			Key:   r.Key,
			Style: rowWrapSt,
			OnClick: func(ev *m.MouseEvent) {
				ev.StopPropagation()
				if focus.Focus != nil {
					focus.Focus()
				}
				if p.onSelect != nil {
					p.onSelect(rowIdx, rowEntry)
				}
				if p.onActivate != nil {
					p.onActivate(rowIdx, rowEntry)
				}
			},
		}, rowContent))
	}

	var barNode m.Node
	if showBar {
		thumbH := min(visH-1, max(1, (visH*visH+len(p.items)/2)/max(1, len(p.items))))
		travel := visH - thumbH
		thumbStart := 0
		if maxScroll > 0 && travel > 0 {
			thumbStart = max(0, min(travel, (effTop*travel+maxScroll/2)/maxScroll))
			if travel >= 2 && effTop > 0 && effTop < maxScroll {
				thumbStart = max(1, min(travel-1, thumbStart))
			}
		}
		seek := func(y int) {
			if travel <= 0 {
				return
			}
			offset := max(0, min(travel, y-barGrabRef.Current))
			next := max(0, min(maxScroll, (offset*maxScroll+travel/2)/travel))
			if next != scrollTop {
				setScrollTop(next)
			}
		}
		colMarks := func(glyph string, rows int) string {
			if rows <= 1 {
				return glyph
			}
			return strings.Repeat(glyph+"\n", rows-1) + glyph
		}
		thumbGlyph := "▎"
		if barHover {
			thumbGlyph = "▌"
		}
		runSt := m.NewStyle().W(1).NoWrapText().IgnorePointer().Fixed()
		barNode = m.Box(m.Props{
			Style:        m.NewStyle().W(1).H(visH).Fixed().CursorShape(m.MouseShapeGrab).Clip(),
			OnMouseEnter: func(*m.MouseEvent) { setBarHover(true) },
			OnMouseLeave: func(*m.MouseEvent) { setBarHover(false) },
			OnMouseDown: func(ev *m.MouseEvent) {
				if ev.Button != m.MouseLeft {
					return
				}
				ev.StopPropagation()
				barGrabRef.Current = ev.LocalY - thumbStart
				if barGrabRef.Current < 0 || barGrabRef.Current >= thumbH {
					barGrabRef.Current = thumbH / 2
					seek(ev.LocalY)
				}
			},
			OnClick: func(ev *m.MouseEvent) { ev.StopPropagation() },
			OnMouseMove: func(ev *m.MouseEvent) {
				if ev.Action == m.MouseDrag {
					ev.StopPropagation()
					seek(ev.LocalY)
				}
			},
		},
			m.Text(colMarks("▎", visH), runSt.H(visH).FGColor(th.BorderDisabled)),
			m.Text(colMarks(thumbGlyph, thumbH), runSt.H(thumbH).Absolute().TopOffset(thumbStart).LeftOffset(0).FGColor(th.Primary)),
		)
	}

	listCol := m.VStack(visibleNodes...).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).HPct(100).Clip())
	children := []m.Node{listCol}
	if barNode != nil {
		children = append(children, barNode)
	}

	return m.Box(m.Props{
		ID:        focus.ID,
		Ref:       measureRef,
		Focusable: true,
		Style:     m.NewStyle().WPct(100).HPct(100).Row().Clip(),
		OnKeyDown: func(ev *m.KeyEvent) {
			if ev.Matches("shift+g") {
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				if lastSel >= 0 {
					selectRow(lastSel)
				}
				return
			}
			if ev.Mod != m.ModNone {
				return
			}
			switch ev.Key {
			case m.KeyDown:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				stepSel(1)
			case m.KeyUp:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				stepSel(-1)
			case m.KeyHome:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				if firstSel >= 0 {
					selectRow(firstSel)
				}
			case m.KeyEnd:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				if lastSel >= 0 {
					selectRow(lastSel)
				}
			case m.KeyPageDown:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				jumpSel(selIdx+max(1, visH/2), false)
			case m.KeyPageUp:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				jumpSel(selIdx-max(1, visH/2), true)
			case m.KeyEnter, m.KeySpace:
				actIdx := selIdx
				if actIdx < 0 {
					actIdx = firstSel
				}
				if actIdx >= 0 && actIdx < len(p.items) && !isNonSel(p.items[actIdx]) {
					ev.StopPropagation()
					ev.PreventDefault()
					if p.onActivate != nil {
						p.onActivate(actIdx, p.items[actIdx])
					}
				}
			case m.KeyRune:
				switch ev.Rune {
				case 'j':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					stepSel(1)
				case 'k':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					stepSel(-1)
				case 'g':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					if firstSel >= 0 {
						selectRow(firstSel)
					}
				case 'G':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					if lastSel >= 0 {
						selectRow(lastSel)
					}
				}
			}
		},
		OnWheel: func(ev *m.MouseEvent) {
			if !scrolls {
				return
			}
			delta := 3
			switch ev.Action {
			case m.MouseWheelUp:
				delta = -3
			case m.MouseWheelDown:
			default:
				return
			}
			ev.StopPropagation()
			ev.PreventDefault()
			next := min(max(0, effTop+delta), maxScroll)
			if next != scrollTop {
				setScrollTop(next)
			}
		},
	}, children...)
})

type pickerRow struct {
	opt    *configv1.Option
	key    string
	title  string
	detail string
}

type tableEntryRow struct {
	key     string
	summary string
}

type pendingConsentSave struct {
	title        string
	action       string
	clearDraft   bool
	clearListAdd bool
	values       []*configv1.KeyValue
	msg          string
}

type keyDraft struct {
	key string
	val string
}

type settingValErr struct {
	key string
	msg string
}

type settingsSaveFocus struct {
	key    string
	action string
	seq    uint64
}

type cfgListState struct {
	gen              uint64
	loadSeq          uint64
	resp             *configv1.ListResponse
	rev              uint64
	loading          bool
	loaded           bool
	rollbackResync   bool
	err              string
	savingKeys       map[string]string
	pendingSaveFocus settingsSaveFocus
	valErr           settingValErr
	pendingConsent   *pendingConsentSave
	editDraft        keyDraft
	listAddDraft     keyDraft
}

type cfgOptState struct {
	seq            uint64
	resp           *configv1.OptionsResponse
	respKey        string
	respListRev    uint64
	settledKey     string
	settledListRev uint64
	loading        bool
	waitingForList bool
	rollbackResync bool
	fromServer     bool
	selIdx         int
	selIdxKey      string
}

var settingsComp = m.Component(func(c *m.Ctx, p settingsProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	shortH := winH <= 32

	listState, updateListState := m.UseUpdater(c, cfgListState{})
	listResp := listState.resp
	listRev := listState.rev
	loading := listState.loading
	listLoaded := listState.loaded
	loadErr := listState.err
	savingKeys := listState.savingKeys
	pendingSaveFocus := listState.pendingSaveFocus
	valErrState := listState.valErr
	pendingConsent := listState.pendingConsent
	editBuf, editBufKey := listState.editDraft.val, listState.editDraft.key
	listAddBuf, listAddBufKey := listState.listAddDraft.val, listState.listAddDraft.key
	offline := p.app.Client() == nil
	secFilter, setSecFilter := m.UseState(c, "")
	secFilterFocused, setSecFilterFocused := m.UseState(c, false)
	secListFocused, setSecListFocused := m.UseState(c, false)
	secListFocusedRef := m.UseRef(c, false)
	settingsListFocused, setSettingsListFocused := m.UseState(c, false)
	settingsListFocusedRef := m.UseRef(c, false)
	boolControlFocused, setBoolControlFocused := m.UseState(c, false)
	selectedSec, setSelectedSec := m.UseState(c, appearanceSectionKey)
	selectedKey, setSelectedKey := m.UseState(c, "")
	narrowPane, setNarrowPane := m.UseState(c, "sections")
	setPendingConsent := func(next *pendingConsentSave) {
		updateListState(func(prev cfgListState) cfgListState {
			prev.pendingConsent = next
			return prev
		})
	}
	setEditDraft := func(k, v string) {
		updateListState(func(prev cfgListState) cfgListState {
			prev.editDraft = keyDraft{key: k, val: v}
			return prev
		})
	}
	clearEditDraftFor := func(k string) {
		updateListState(func(prev cfgListState) cfgListState {
			if k == "" || prev.editDraft.key == k {
				prev.editDraft = keyDraft{}
			}
			return prev
		})
	}
	setKeyValErr := func(k, msg string) {
		updateListState(func(prev cfgListState) cfgListState {
			prev.valErr = settingValErr{key: k, msg: msg}
			return prev
		})
	}
	clearKeyValErr := func(k string) {
		updateListState(func(prev cfgListState) cfgListState {
			if k == "" || prev.valErr.key == k {
				prev.valErr = settingValErr{}
			}
			return prev
		})
	}
	optState, updateOptState := m.UseUpdater(c, cfgOptState{})
	optResp := optState.resp
	optRespKey := optState.respKey
	optRespListRev := optState.respListRev
	optSettledKey := optState.settledKey
	optSettledListRev := optState.settledListRev
	optLoading := optState.loading
	optFromServer := optState.fromServer
	optSelIdx := optState.selIdx
	optSelIdxKey := optState.selIdxKey
	optFilter, setOptFilter := m.UseState(c, "")
	optFilterKey, setOptFilterKey := m.UseState(c, "")
	optFilterFocused, setOptFilterFocused := m.UseState(c, false)
	editorInputFocused, setEditorInputFocused := m.UseState(c, false)
	optListFocused, setOptListFocused := m.UseState(c, false)
	optListFocusedRef := m.UseRef(c, false)
	setListAddDraft := func(k, v string) {
		updateListState(func(prev cfgListState) cfgListState {
			prev.listAddDraft = keyDraft{key: k, val: v}
			return prev
		})
	}
	clearListAddDraftFor := func(k string) {
		updateListState(func(prev cfgListState) cfgListState {
			if k == "" || prev.listAddDraft.key == k {
				prev.listAddDraft = keyDraft{}
			}
			return prev
		})
	}
	tableEditOpen, setTableEditOpen := m.UseState(c, false)
	tableEditOpenKey, setTableEditOpenKey := m.UseState(c, "")
	loadSeqRef := m.UseRef(c, &atomic.Uint64{})
	optSeqRef := m.UseRef(c, &atomic.Uint64{})
	saveInFlightRef := m.UseRef(c, &inFlightSet{})
	settingsGenRef := m.UseRef(c, &atomic.Uint64{})
	listRevRef := m.UseRef(c, &atomic.Uint64{})
	prevOptKeyRef := m.UseRef(c, "")
	prevActiveValRef := m.UseRef(c, "")
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	optionsRetryTick, bumpOptionsRetry := m.UseUpdater(c, uint64(0))
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	profileResetSeq, bumpProfileResetSeq := m.UseUpdater(c, uint64(0))
	appearanceScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	linkSettingsFocusedRef := m.UseRef(c, false)
	linkEditorFocusedRef := m.UseRef(c, false)
	activeKeyRef := m.UseRef(c, &atomic.Value{})
	getActiveKey := func() string {
		if v, ok := activeKeyRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}
	activeSettingRef := m.UseRef(c, (*configv1.Setting)(nil))
	pendingFocusKeyRef := m.UseRef(c, "")
	pendingFocusIDRef := m.UseRef(c, "")
	focusTick, bumpFocusTick := m.UseUpdater(c, uint64(0))
	queuePendingFocusKey := func(key string) {
		pendingFocusIDRef.Current = ""
		pendingFocusKeyRef.Current = key
		if key != "" {
			bumpFocusTick(func(n uint64) uint64 { return n + 1 })
		}
	}
	queuePendingFocusID := func(id string) {
		pendingFocusKeyRef.Current = ""
		pendingFocusIDRef.Current = id
		if id != "" {
			bumpFocusTick(func(n uint64) uint64 { return n + 1 })
		}
	}
	forceRefocusRef := m.UseRef(c, false)
	appliedNavSeqRef := m.UseRef(c, uint64(0))
	appliedInitRef := m.UseRef(c, false)
	editorScrollsRef := m.UseRef(c, false)
	settingsFocusedRef := m.UseRef(c, &atomic.Bool{})
	editorFocusedRef := m.UseRef(c, &atomic.Bool{})
	secFilterFocusedRef := m.UseRef(c, false)
	secPaneFocusedRef := m.UseRef(c, false)
	didSecInitialFocusRef := m.UseRef(c, false)
	onFilterFocusRef := m.UseRef(c, p.onFilterFocus)
	onFilterFocusRef.Current = p.onFilterFocus
	onDrillHintRef := m.UseRef(c, p.onDrillHint)
	onDrillHintRef.Current = p.onDrillHint
	m.UseEffect(c, func() m.Cleanup {
		return func() {
			settingsGenRef.Current.Add(1)
			loadSeqRef.Current.Add(1)
			optSeqRef.Current.Add(1)
			saveInFlightRef.Current.reset()
			if onFilterFocusRef.Current != nil {
				onFilterFocusRef.Current(false)
			}
			if onDrillHintRef.Current != nil {
				onDrillHintRef.Current("")
			}
		}
	}, m.OnMount)
	canQueueSaveFocus := func(action string) bool {
		return action == "save" || action == "add" || action == "reset" || action == "apply" || strings.HasPrefix(action, "rm:")
	}
	deleteSavingKey := func(prev map[string]string, key string) map[string]string {
		if _, ok := prev[key]; !ok {
			return prev
		}
		if len(prev) <= 1 {
			return nil
		}
		next := make(map[string]string, len(prev)-1)
		for k, v := range prev {
			if k != key {
				next[k] = v
			}
		}
		return next
	}
	clearPendingSaveFocusSeq := func(seq uint64) {
		updateListState(func(prev cfgListState) cfgListState {
			if prev.pendingSaveFocus.seq == seq {
				prev.pendingSaveFocus = settingsSaveFocus{seq: prev.pendingSaveFocus.seq}
			}
			return prev
		})
	}
	narrowTwoPane := win.W > 0 && win.W < 112
	narrowSingle := win.W > 0 && win.W < 96

	settingKeyIsSecret := func(resp *configv1.ListResponse, key string) bool {
		if resp == nil || key == "" {
			return false
		}
		for _, s := range resp.GetSettings() {
			if s.GetKey() == key {
				return s.GetSecret()
			}
		}
		return false
	}

	clearSavedDrafts := func(next *cfgListState, saveKey string, clearDraft, clearListAdd bool, clearSecretKeys []string) {
		if saveKey != "" && next.valErr.key == saveKey {
			next.valErr = settingValErr{}
		}
		if next.editDraft.key != "" && ((clearDraft && next.editDraft.key == saveKey) || slices.Contains(clearSecretKeys, next.editDraft.key)) {
			next.editDraft = keyDraft{}
		}
		if clearListAdd && saveKey != "" && next.listAddDraft.key == saveKey {
			next.listAddDraft = keyDraft{}
		}
	}

	markSettingsRollbackResync := func(gen, reqSwitchSeq uint64, saveKey string, clearDraft, clearListAdd bool, clearSecretKeys []string) {
		if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			return
		}
		updateListState(func(prev cfgListState) cfgListState {
			if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				return prev
			}
			next := prev
			next.rollbackResync = true
			clearSavedDrafts(&next, saveKey, clearDraft, clearListAdd, clearSecretKeys)
			return next
		})
		updateOptState(func(prev cfgOptState) cfgOptState {
			if settingsGenRef.Current.Load() != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				return prev
			}
			prev.rollbackResync = true
			return prev
		})
	}

	syncListAndFinishSave := func(cli *icebath.Client, reqSwitchSeq, startRollbackSeq, gen uint64, saveKey string, tok uint64, action string, clearDraft, clearListAdd bool, clearSecretKeys []string) bool {
		if cli == nil || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen {
			if settingsGenRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				markSettingsRollbackResync(gen, reqSwitchSeq, saveKey, clearDraft, clearListAdd, clearSecretKeys)
			}
			return false
		}
		seq := loadSeqRef.Current.Add(1)
		optSeq := optSeqRef.Current.Load()
		committed := false
		defer func() {
			if !committed && settingsGenRef.Current.Load() == gen {
				abortedSwitch := !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
				seqCurrent := loadSeqRef.Current.Load() == seq
				if !seqCurrent && !abortedSwitch {
					return
				}
				if abortedSwitch && !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return
				}
				updateListState(func(prev cfgListState) cfgListState {
					if prev.gen != gen {
						return prev
					}
					if abortedSwitch && !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					next := prev
					changed := false
					if seqCurrent && prev.loadSeq <= seq {
						next.loadSeq = seq
						next.loading = false
						if !abortedSwitch {
							next.loaded = true
							next.rollbackResync = false
						}
						changed = true
					}
					if abortedSwitch {
						next.rollbackResync = true
						clearSavedDrafts(&next, saveKey, clearDraft, clearListAdd, clearSecretKeys)
						changed = true
					}
					if !changed {
						return prev
					}
					return next
				})
				if abortedSwitch || optSeqRef.Current.Load() == optSeq {
					curKey := getActiveKey()
					curRev := listRevRef.Current.Load()
					updateOptState(func(prev cfgOptState) cfgOptState {
						if settingsGenRef.Current.Load() != gen {
							return prev
						}
						if abortedSwitch {
							if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								return prev
							}
							if prev.seq == optSeq && prev.waitingForList {
								prev.loading = false
								prev.waitingForList = false
							}
							prev.rollbackResync = true
							return prev
						}
						if prev.seq != optSeq || !prev.waitingForList {
							return prev
						}
						prev.loading = false
						prev.waitingForList = false
						prev.rollbackResync = false
						prev.settledKey = curKey
						prev.settledListRev = curRev
						return prev
					})
				}
			}
		}()
		ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
		defer cancel()
		resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).List(ctx, &configv1.ListRequest{})
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen {
			return false
		}
		wantFocus := editorFocusedRef.Current.Load() && canQueueSaveFocus(action)
		seqMatch := loadSeqRef.Current.Load() == seq
		var errMsg string
		var nextRev uint64
		if seqMatch {
			if err != nil {
				errMsg = rewriteSlashFindingText(state.ErrorMessage(err), nil)
			} else {
				nextRev = listRevRef.Current.Add(1)
			}
		}
		saveInFlightRef.Current.leave(saveKey, tok)
		updateListState(func(prev cfgListState) cfgListState {
			if prev.gen != gen {
				return prev
			}
			next := prev
			next.savingKeys = deleteSavingKey(prev.savingKeys, saveKey)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if seqMatch && prev.loadSeq <= seq {
					next.loadSeq = seq
					next.loading = false
				}
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					next.rollbackResync = true
					clearSavedDrafts(&next, saveKey, clearDraft, clearListAdd, clearSecretKeys)
				}
				return next
			}
			clearSavedDrafts(&next, saveKey, clearDraft, clearListAdd, clearSecretKeys)
			if wantFocus {
				next.pendingSaveFocus = settingsSaveFocus{
					key:    saveKey,
					action: action,
					seq:    prev.pendingSaveFocus.seq + 1,
				}
			}
			if seqMatch && prev.loadSeq <= seq {
				next.loadSeq = seq
				next.loading = false
				next.loaded = true
				next.rollbackResync = false
				if err != nil {
					next.err = errMsg
				} else {
					next.err = ""
					next.resp = resp
					next.rev = nextRev
				}
			}
			return next
		})
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateOptState(func(prev cfgOptState) cfgOptState {
					if settingsGenRef.Current.Load() != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					if prev.seq == optSeq && prev.waitingForList {
						prev.loading = false
						prev.waitingForList = false
					}
					prev.rollbackResync = true
					return prev
				})
			}
		} else if err != nil && seqMatch && optSeqRef.Current.Load() == optSeq {
			curKey := getActiveKey()
			curRev := listRevRef.Current.Load()
			updateOptState(func(prev cfgOptState) cfgOptState {
				if prev.seq != optSeq || !prev.waitingForList {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					prev.waitingForList = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.loading = false
				prev.waitingForList = false
				prev.rollbackResync = false
				prev.settledKey = curKey
				prev.settledListRev = curRev
				return prev
			})
		}
		committed = true
		return true
	}

	settingUsesDynamicOptions := func(s *configv1.Setting) bool {
		return s != nil &&
			s.GetPicks() != "" &&
			s.GetKind() != configv1.Kind_KIND_TOGGLE &&
			!s.GetCustom() &&
			s.GetCoveredBy() == ""
	}

	reload := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		markReloadAborted := func(gen, seq, optSeq uint64) {
			if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				return
			}
			updateListState(func(prev cfgListState) cfgListState {
				if prev.gen != gen || prev.loadSeq > seq {
					return prev
				}
				if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				prev.loadSeq = seq
				prev.loading = false
				prev.rollbackResync = true
				return prev
			})
			if optSeqRef.Current.Load() == optSeq {
				updateOptState(func(prev cfgOptState) cfgOptState {
					if prev.seq != optSeq || !prev.waitingForList {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.loading = false
					prev.waitingForList = false
					prev.rollbackResync = true
					return prev
				})
			}
		}
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := settingsGenRef.Current.Load()
			seq := loadSeqRef.Current.Add(1)
			optSeq := optSeqRef.Current.Load()
			markReloadAborted(gen, seq, optSeq)
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := settingsGenRef.Current.Load()
			loadSeq := loadSeqRef.Current.Add(1)
			optSeq := optSeqRef.Current.Load()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markReloadAborted(gen, loadSeq, optSeq)
				return
			}
			optSeq = optSeqRef.Current.Add(1)
			curKey := getActiveKey()
			curRev := listRevRef.Current.Load()
			updateListState(func(prev cfgListState) cfgListState {
				if prev.gen != gen || prev.loadSeq > loadSeq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.loadSeq = loadSeq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.loadSeq = loadSeq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			updateOptState(func(prev cfgOptState) cfgOptState {
				if settingsGenRef.Current.Load() != gen {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					prev.waitingForList = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = optSeq
				prev.loading = false
				prev.waitingForList = false
				prev.rollbackResync = false
				prev.settledKey = curKey
				prev.settledListRev = curRev
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Settings", "Not connected to server.")
			}
			return
		}
		gen := settingsGenRef.Current.Load()
		seq := loadSeqRef.Current.Add(1)
		optSeq := optSeqRef.Current.Load()
		optKey := getActiveKey()
		updateListState(func(prev cfgListState) cfgListState {
			if prev.gen != gen || prev.loadSeq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.loadSeq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.loadSeq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.err = ""
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || settingsGenRef.Current.Load() != gen || loadSeqRef.Current.Load() != seq {
					return
				}
				updateListState(func(prev cfgListState) cfgListState {
					if prev.gen != gen || prev.loadSeq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
				if optSeqRef.Current.Load() == optSeq {
					updateOptState(func(prev cfgOptState) cfgOptState {
						if prev.seq != optSeq || !prev.waitingForList {
							return prev
						}
						prev.loading = false
						prev.waitingForList = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen || loadSeqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).List(ctx, &configv1.ListRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen || loadSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateListState(func(prev cfgListState) cfgListState {
					if prev.gen != gen || prev.loadSeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.err = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
				if optSeqRef.Current.Load() == optSeq {
					curRev := listRevRef.Current.Load()
					updateOptState(func(prev cfgOptState) cfgOptState {
						if prev.seq != optSeq || !prev.waitingForList {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.loading = false
							prev.waitingForList = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
							}
							return prev
						}
						prev.loading = false
						prev.waitingForList = false
						prev.rollbackResync = false
						prev.settledKey = optKey
						prev.settledListRev = curRev
						return prev
					})
				}
				return
			}
			nextRev := listRevRef.Current.Add(1)
			committed = true
			updateListState(func(prev cfgListState) cfgListState {
				if prev.gen != gen || prev.loadSeq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = ""
				prev.resp = resp
				prev.rev = nextRev
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if prevLayoutProfileRef.Current != p.profile || prevLayoutProfileSwitchSeqRef.Current != profileSwitchSeq || prevLayoutLinkRevRef.Current != p.linkRev {
			prevLayoutProfileRef.Current = p.profile
			prevLayoutProfileSwitchSeqRef.Current = profileSwitchSeq
			prevLayoutLinkRevRef.Current = p.linkRev
			linkSettingsFocusedRef.Current = linkSettingsFocusedRef.Current || settingsFocusedRef.Current.Load()
			linkEditorFocusedRef.Current = linkEditorFocusedRef.Current || editorFocusedRef.Current.Load()
		}
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		resetPendingThisCommit = true
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		wasSettingsFocused := settingsFocusedRef.Current.Load() || linkSettingsFocusedRef.Current
		wasEditorFocused := editorFocusedRef.Current.Load() || linkEditorFocusedRef.Current
		linkSettingsFocusedRef.Current = false
		linkEditorFocusedRef.Current = false
		hadConsent := pendingConsent != nil
		newGen := settingsGenRef.Current.Add(1)
		newLoadSeq := loadSeqRef.Current.Add(1)
		newOptSeq := optSeqRef.Current.Add(1)
		saveInFlightRef.Current.reset()
		editorFocusedRef.Current.Store(false)
		prevActiveValRef.Current = ""
		curActive := activeSettingRef.Current
		curActiveKey := getActiveKey()
		if profileChanged {
			curActive = nil
			curActiveKey = ""
			activeKeyRef.Current.Store("")
			activeSettingRef.Current = nil
		}
		nextOpt := cfgOptState{seq: newOptSeq}
		if p.app.Client() != nil && settingUsesDynamicOptions(curActive) {
			// Keep loading state active while List and Options refresh so dynamic Picks
			// settings do not flash a raw text input across a reconnect.
			nextOpt.loading = true
			nextOpt.waitingForList = true
		} else {
			nextOpt.settledKey = curActiveKey
			nextOpt.settledListRev = listRevRef.Current.Load()
		}
		updateOptState(func(cfgOptState) cfgOptState { return nextOpt })
		updateListState(func(prev cfgListState) cfgListState {
			next := prev
			next.gen = newGen
			next.loadSeq = newLoadSeq
			next.rollbackResync = false
			next.savingKeys = nil
			next.pendingSaveFocus = settingsSaveFocus{seq: prev.pendingSaveFocus.seq}
			next.valErr = settingValErr{}
			next.pendingConsent = nil
			next.editDraft = keyDraft{}
			next.listAddDraft = keyDraft{}
			if profileChanged {
				next.resp = nil
				next.loading = false
				next.loaded = false
				next.err = ""
			}
			return next
		})
		setOptFilter("")
		setOptFilterKey("")
		setOptFilterFocused(false)
		setEditorInputFocused(false)
		setTableEditOpen(false)
		setTableEditOpenKey("")
		if linkChanged && (wasEditorFocused || hadConsent) && curActiveKey != "" && (!narrowTwoPane || narrowPane == "editor") {
			queuePendingFocusKey(curActiveKey)
			forceRefocusRef.Current = true
		}
		if profileChanged {
			bumpProfileResetSeq(func(n uint64) uint64 { return n + 1 })
			secFilterFocusedRef.Current = false
			setSecFilterFocused(false)
			setSecFilter("")
			setSelectedSec(appearanceSectionKey)
			setSelectedKey("")
			setNarrowPane("sections")
			prevOptKeyRef.Current = ""
			if wasSettingsFocused || hadConsent {
				queuePendingFocusID("settings-sections")
			} else {
				pendingFocusKeyRef.Current = ""
				pendingFocusIDRef.Current = ""
			}
		}
		reload(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	secByKey := m.UseMemo(c, func() map[string]*configv1.Section {
		return settingsSectionMap(listResp)
	}, listResp)

	hasDeepLinkTarget := p.initialSection != "" || p.initialKey != ""
	pendingDeepLink := hasDeepLinkTarget && ((p.navSeq != 0 && p.navSeq != appliedNavSeqRef.Current) ||
		(p.navSeq == 0 && appliedNavSeqRef.Current == 0 && !appliedInitRef.Current))

	// Deep-link from Setup Wizard or /settings UiAction to an exact section or setting key.
	// Apply each navigation sequence once so later manual section changes never snap back.
	m.UseEffect(c, func() m.Cleanup {
		if listResp == nil {
			return nil
		}
		if p.navSeq != 0 {
			if p.navSeq == appliedNavSeqRef.Current {
				return nil
			}
			appliedNavSeqRef.Current = p.navSeq
			appliedInitRef.Current = true
		} else {
			if appliedNavSeqRef.Current != 0 || appliedInitRef.Current {
				return nil
			}
			appliedInitRef.Current = true
			if p.initialSection == "" && p.initialKey == "" {
				return nil
			}
		}
		targetSec := selectedSec
		targetKey := ""
		matched := false
		matchedKey := false
		if p.initialKey != "" {
			for _, s := range listResp.GetSettings() {
				if s.GetInternal() || s.GetEntryOf() != "" {
					continue
				}
				if s.GetKey() == p.initialKey {
					targetSec = settingsSettingArea(secByKey, s)
					targetKey = s.GetKey()
					setSelectedSec(targetSec)
					setSelectedKey(targetKey)
					matched = true
					matchedKey = true
					break
				}
			}
		}
		if !matched && p.initialSection != "" {
			wantSec := normalizeSectionMatch(p.initialSection)
			var matchedSec *configv1.Section
			for _, sec := range listResp.GetSections() {
				if sec != nil && sec.GetKey() == p.initialSection {
					matchedSec = sec
					break
				}
			}
			if matchedSec == nil {
				for _, sec := range listResp.GetSections() {
					if sec == nil {
						continue
					}
					if strings.EqualFold(sec.GetTitle(), p.initialSection) ||
						(wantSec != "" && (normalizeSectionMatch(sec.GetKey()) == wantSec || normalizeSectionMatch(state.CleanText(sec.GetTitle())) == wantSec)) {
						matchedSec = sec
						break
					}
				}
			}
			if matchedSec != nil {
				matchedSubKey := matchedSec.GetKey()
				targetSec = settingsResolveArea(secByKey, matchedSubKey)
				firstSubKey := ""
				if matchedSubKey != targetSec {
					for _, s := range listResp.GetSettings() {
						if s.GetInternal() || s.GetEntryOf() != "" {
							continue
						}
						if settingsSettingArea(secByKey, s) != targetSec {
							continue
						}
						if settingsSectionBelongsTo(secByKey, cmp.Or(s.GetSection(), s.GetPlace()), matchedSubKey) {
							firstSubKey = s.GetKey()
							break
						}
					}
				}
				setSelectedSec(targetSec)
				setSelectedKey(firstSubKey)
				matched = true
			}
			if !matched && (p.initialSection == appearanceSectionKey || wantSec == "appearance") {
				targetSec = appearanceSectionKey
				setSelectedSec(targetSec)
				setSelectedKey("")
				matched = true
			}
		}
		if matched {
			setSecFilter("")
			forceRefocusRef.Current = true
			if targetSec == appearanceSectionKey {
				queuePendingFocusID("pref-mode-auto")
				setNarrowPane("sections")
			} else if matchedKey {
				queuePendingFocusKey(targetKey)
				setNarrowPane("editor")
			} else {
				queuePendingFocusID("settings-list-" + targetSec)
				if !narrowSingle {
					setNarrowPane("editor")
				} else {
					setNarrowPane("list")
				}
			}
		}
		if p.onSectionChange != nil && targetSec == selectedSec {
			p.onSectionChange(targetSec)
		}
		return nil
	}, listResp != nil, p.navSeq)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSectionChange != nil && !pendingDeepLink {
			p.onSectionChange(selectedSec)
		}
		return nil
	}, selectedSec)

	secRows := m.UseMemo(c, func() []secRow {
		q := strings.ToLower(strings.TrimSpace(secFilter))
		groupedByName := make(map[string][]secRow)
		var extraGroupOrder []string
		addItem := func(item secRow) {
			grp := cmp.Or(item.Group, "More")
			if _, ok := groupedByName[grp]; !ok {
				groupedByName[grp] = []secRow{{
					Key:      "__grp__:" + grp,
					Title:    grp,
					Group:    grp,
					IsHeader: true,
				}}
				extraGroupOrder = append(extraGroupOrder, grp)
			}
			item.Group = grp
			groupedByName[grp] = append(groupedByName[grp], item)
		}

		if q == "" || strings.Contains("appearance theme palette compact tui local", q) {
			addItem(secRow{Key: appearanceSectionKey, Title: "Appearance", Group: "Local"})
		}
		var groupOrder []string
		groupOrder = append(groupOrder, "Local")
		abilitiesGroup := "Abilities"
		if listResp != nil {
			groupTitle := make(map[string]string, len(listResp.GetGroups()))
			for _, g := range listResp.GetGroups() {
				title := state.CleanText(g.GetTitle())
				groupTitle[g.GetId()] = title
				if g.GetId() == "" {
					// Insert System before the More fallback group.
					groupOrder = append(groupOrder, "System")
				}
				if title != "" {
					groupOrder = append(groupOrder, title)
				}
			}
			abilitiesGroup = cmp.Or(groupTitle["abilities"], "Abilities")
			if !slices.Contains(groupOrder, "System") {
				groupOrder = append(groupOrder, "System")
			}
			resolveGroupID := func(sec *configv1.Section) string {
				seen := map[string]bool{}
				for cur := sec; cur != nil; {
					if g := cur.GetGroup(); g != "" {
						return g
					}
					if seen[cur.GetKey()] {
						break
					}
					seen[cur.GetKey()] = true
					nextKey := cmp.Or(cur.GetAreaOf(), cur.GetParent())
					if nextKey == "" {
						break
					}
					cur = secByKey[nextKey]
				}
				return ""
			}
			displayGroup := func(sec *configv1.Section) string {
				key := sec.GetKey()
				if key == "widgets" {
					return abilitiesGroup
				}
				if settingsSystemAreaKeys[key] {
					return "System"
				}
				grpID := resolveGroupID(sec)
				if grpID == "" {
					return cmp.Or(groupTitle[""], "More")
				}
				return cmp.Or(groupTitle[grpID], state.CleanText(grpID), "General")
			}
			changedByArea := make(map[string]int)
			for _, s := range listResp.GetSettings() {
				if s.GetInternal() || s.GetEntryOf() != "" || s.GetCustom() || s.GetCoveredBy() != "" {
					continue
				}
				if s.GetChanged() {
					changedByArea[settingsSettingArea(secByKey, s)]++
				}
			}
			areaSearch := make(map[string]*strings.Builder)
			for _, sec := range listResp.GetSections() {
				if sec == nil {
					continue
				}
				areaKey := settingsResolveArea(secByKey, sec.GetKey())
				if areaKey == "" {
					continue
				}
				b := areaSearch[areaKey]
				if b == nil {
					b = &strings.Builder{}
					areaSearch[areaKey] = b
				}
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(state.CleanText(cmp.Or(sec.GetTitle(), sec.GetKey())))
				b.WriteByte(' ')
				b.WriteString(sec.GetKey())
			}
			for _, sec := range listResp.GetSections() {
				if !settingsIsMenuArea(secByKey, sec) {
					continue
				}
				title := state.CleanText(cmp.Or(sec.GetTitle(), sec.GetKey()))
				grp := displayGroup(sec)
				searchBlob := strings.ToLower(title + " " + sec.GetKey() + " " + grp)
				if extra, ok := areaSearch[sec.GetKey()]; ok && extra != nil {
					searchBlob += " " + strings.ToLower(extra.String())
				}
				if q != "" && !strings.Contains(searchBlob, q) {
					continue
				}
				changed := changedByArea[sec.GetKey()]
				if changed == 0 && sec.GetKey() != "widgets" {
					changed = int(sec.GetChanged())
				}
				addItem(secRow{
					Key:     sec.GetKey(),
					Title:   title,
					Group:   grp,
					Changed: changed,
				})
			}
		}

		// Keep Widgets directly after Extensions inside Abilities instead of floating above Tools.
		if items, ok := groupedByName[abilitiesGroup]; ok && len(items) > 2 {
			wIdx := slices.IndexFunc(items, func(r secRow) bool { return !r.IsHeader && r.Key == "widgets" })
			eIdx := slices.IndexFunc(items, func(r secRow) bool { return !r.IsHeader && r.Key == "extensions" })
			if wIdx > 0 && eIdx > 0 && wIdx != eIdx+1 {
				w := items[wIdx]
				reordered := make([]secRow, 0, len(items))
				for i, r := range items {
					if i == wIdx {
						continue
					}
					reordered = append(reordered, r)
					if i == eIdx {
						reordered = append(reordered, w)
					}
				}
				groupedByName[abilitiesGroup] = reordered
			}
		}

		emitted := make(map[string]bool, len(groupedByName))
		var orderedGroups [][]secRow
		for _, grp := range groupOrder {
			if items, ok := groupedByName[grp]; ok && len(items) > 1 && !emitted[grp] {
				emitted[grp] = true
				orderedGroups = append(orderedGroups, items)
			}
		}
		for _, grp := range extraGroupOrder {
			if items, ok := groupedByName[grp]; ok && len(items) > 1 && !emitted[grp] {
				emitted[grp] = true
				orderedGroups = append(orderedGroups, items)
			}
		}

		var rows []secRow
		for i, items := range orderedGroups {
			if i > 0 && len(items) > 0 {
				rows = append(rows, secRow{
					Key:      "__spc__:" + items[0].Group,
					Group:    items[0].Group,
					IsSpacer: true,
				})
			}
			rows = append(rows, items...)
		}
		return rows
	}, listResp, secByKey, secFilter)

	sectionsPaneFocusID := func() string {
		if len(secRows) > 0 {
			return "settings-sections"
		}
		return "sec-filter"
	}

	activeSectionTitle := "Settings"
	if selectedSec == appearanceSectionKey {
		activeSectionTitle = "Appearance"
	} else if listResp != nil {
		for _, sec := range listResp.GetSections() {
			if sec.GetKey() == selectedSec {
				activeSectionTitle = state.CleanText(cmp.Or(sec.GetTitle(), sec.GetKey()))
				break
			}
		}
	}

	secSettings := m.UseMemo(c, func() []*configv1.Setting {
		if listResp == nil || selectedSec == appearanceSectionKey {
			return nil
		}
		var direct, nested []*configv1.Setting
		for _, s := range listResp.GetSettings() {
			if s.GetInternal() || s.GetEntryOf() != "" {
				continue
			}
			if settingsSettingArea(secByKey, s) != selectedSec {
				continue
			}
			if cmp.Or(s.GetSection(), s.GetPlace()) == selectedSec {
				direct = append(direct, s)
			} else {
				nested = append(nested, s)
			}
		}
		return append(direct, nested...)
	}, listResp, secByKey, selectedSec)

	var activeSetting *configv1.Setting
	for _, s := range secSettings {
		if s.GetKey() == selectedKey {
			activeSetting = s
			break
		}
	}
	if activeSetting == nil && len(secSettings) > 0 {
		activeSetting = secSettings[0]
	}

	activeKey, activeVal := "", ""
	if activeSetting != nil {
		activeKey = activeSetting.GetKey()
		activeVal = activeSetting.GetValue()
	}
	activeKeyRef.Current.Store(activeKey)
	activeSettingRef.Current = activeSetting

	curOptFilter := ""
	if activeKey != "" && optFilterKey == activeKey {
		curOptFilter = optFilter
	}
	curOptSelIdx := 0
	if activeKey != "" && optSelIdxKey == activeKey {
		curOptSelIdx = optSelIdx
	}
	curListAddBuf := ""
	if activeKey != "" && listAddBufKey == activeKey {
		curListAddBuf = listAddBuf
	}
	curTableEditOpen := activeKey != "" && tableEditOpen && tableEditOpenKey == activeKey

	var curOptResp *configv1.OptionsResponse
	curOptFromServer := false
	if activeKey != "" && optRespKey == activeKey {
		curOptResp = optResp
		curOptFromServer = optFromServer
	}
	optRespFresh := curOptFromServer && optRespListRev == listRev

	var activeOpts []*configv1.Option
	if selectedSec != appearanceSectionKey && activeSetting != nil && !activeSetting.GetCustom() && activeSetting.GetCoveredBy() == "" && activeSetting.GetKind() != configv1.Kind_KIND_TOGGLE {
		if curOptResp != nil {
			activeOpts = curOptResp.GetOptions()
		}
		if len(activeOpts) == 0 && !curOptFromServer {
			if len(activeSetting.GetOptions()) > 0 {
				activeOpts = activeSetting.GetOptions()
			} else if len(activeSetting.GetNames()) > 0 {
				activeOpts = activeSetting.GetNames()
			}
		}
	}
	allowCustomOpt := false
	if curOptResp != nil {
		allowCustomOpt = curOptResp.GetAllowCustom()
	} else if activeSetting != nil {
		if activeSetting.GetPicker() != nil {
			allowCustomOpt = activeSetting.GetPicker().GetAllowCustom()
		} else if len(activeSetting.GetOptions()) == 0 && len(activeSetting.GetNames()) > 0 {
			allowCustomOpt = true
		}
	}
	activeIsMulti := activeSetting != nil && ((curOptResp != nil && curOptResp.GetMulti()) || activeSetting.GetKind() == configv1.Kind_KIND_LIST || activeSetting.GetPicker().GetMulti())
	activeDisabled := activeSetting == nil || offline || activeSetting.GetLocked() != "" || strings.TrimSpace(activeSetting.GetCoveredBy()) != ""
	skipTrivialPicker := false
	if activeSetting != nil && allowCustomOpt && len(activeOpts) == 1 {
		sole := activeOpts[0]
		if !activeIsMulti {
			curScalar := cmp.Or(decodeSettingYAML(activeSetting.GetValue()), decodeSettingYAML(activeSetting.GetDefaultValue()))
			if (optRespFresh && sole.GetCurrent()) || sole.GetValue() == curScalar {
				skipTrivialPicker = true
			}
		} else {
			curListVals := icebath.ValueList(effectiveRawSettingValue(activeSetting))
			if (optRespFresh && sole.GetCurrent()) || (len(curListVals) == 1 && curListVals[0] == sole.GetValue()) {
				skipTrivialPicker = true
			}
		}
	}
	usePicker := len(activeOpts) > 0 && !skipTrivialPicker
	activeOptRetryPending := !curOptFromServer && p.app.Client() != nil &&
		(optSettledKey != activeKey || optSettledListRev != listRev || optState.rollbackResync)
	activePendingPicks := settingUsesDynamicOptions(activeSetting) &&
		!usePicker &&
		!curOptFromServer &&
		(optLoading || activeOptRetryPending)

	showNarrowSwitcher := narrowTwoPane && selectedSec != appearanceSectionKey
	isSinglePane := narrowSingle && selectedSec != appearanceSectionKey
	layoutMode := "wide"
	if narrowSingle {
		layoutMode = "single"
	} else if narrowTwoPane {
		layoutMode = "twoPane"
	}
	leftColVisible := (!isSinglePane && !(showNarrowSwitcher && narrowPane == "editor")) || (isSinglePane && narrowPane != "list" && narrowPane != "editor")
	settingsListVisible := selectedSec != appearanceSectionKey && len(secSettings) > 0 && (!isSinglePane || narrowPane == "list")
	editorVisible := selectedSec != appearanceSectionKey && (!showNarrowSwitcher || narrowPane == "editor")
	optFilterVisible := editorVisible && usePicker && len(activeOpts) > pickerFilterThreshold
	editorInputVisible := editorVisible && activeSetting != nil && !activeSetting.GetCustom() && activeSetting.GetCoveredBy() == "" && activeSetting.GetKind() != configv1.Kind_KIND_TOGGLE &&
		((usePicker && allowCustomOpt && !activeDisabled) ||
			(!usePicker && !activePendingPicks &&
				!(curOptFromServer && curOptResp != nil && !curOptResp.GetAllowCustom() && activeSetting.GetPicks() != "") &&
				((activeSetting.GetKind() == configv1.Kind_KIND_TABLE && curTableEditOpen) ||
					(activeSetting.GetKind() != configv1.Kind_KIND_TABLE && !activeDisabled))))
	selIsUnlockedToggle := selectedSec != appearanceSectionKey && !offline && activeSetting != nil && activeSetting.GetLocked() == "" && !activeSetting.GetCustom() && activeSetting.GetCoveredBy() == "" && activeSetting.GetKind() == configv1.Kind_KIND_TOGGLE
	boolControlVisible := selectedSec == appearanceSectionKey || (editorVisible && selIsUnlockedToggle)
	prevListSecRef := m.UseRef(c, selectedSec)
	prevBoolScopeRef := m.UseRef(c, selectedSec+"\x00"+activeKey)
	prevLayoutModeRef := m.UseRef(c, layoutMode)
	profileTransition := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
	linkTransition := !profileTransition && prevLinkRevRef.Current != p.linkRev
	scopePendingReset := profileTransition || linkTransition
	layoutTransition := prevLayoutModeRef.Current != layoutMode
	pendingFocusTransition := pendingDeepLink || layoutTransition || profileTransition || linkTransition
	m.UseLayoutEffect(c, func() m.Cleanup {
		if selectedSec == appearanceSectionKey && narrowPane != "sections" {
			setNarrowPane("sections")
		}
		prevMode := prevLayoutModeRef.Current
		modeChanged := prevMode != layoutMode
		prevLayoutModeRef.Current = layoutMode

		if modeChanged && selectedSec != appearanceSectionKey {
			wasEditor := editorFocusedRef.Current.Load() || optFilterFocused || optListFocused || optListFocusedRef.Current || boolControlFocused || editorInputFocused
			wasList := settingsListFocused || settingsListFocusedRef.Current
			wasSec := secListFocused || secListFocusedRef.Current
			wasSecFilter := secFilterFocusedRef.Current || secFilterFocused
			wasSecPane := secPaneFocusedRef.Current
			wasSettings := settingsFocusedRef.Current.Load() || wasEditor || wasList || wasSec || wasSecFilter || wasSecPane
			editorFocusedRef.Current.Store(false)
			secFilterFocusedRef.Current = false
			if !leftColVisible {
				secPaneFocusedRef.Current = false
			}
			if secFilterFocused {
				setSecFilterFocused(false)
			}
			if optFilterFocused {
				setOptFilterFocused(false)
			}
			if editorInputFocused {
				setEditorInputFocused(false)
			}
			if optListFocused || optListFocusedRef.Current {
				optListFocusedRef.Current = false
				setOptListFocused(false)
			}
			if settingsListFocused || settingsListFocusedRef.Current {
				settingsListFocusedRef.Current = false
				setSettingsListFocused(false)
			}
			if boolControlFocused {
				setBoolControlFocused(false)
			}
			if (!leftColVisible || len(secRows) == 0) && (secListFocused || secListFocusedRef.Current) {
				secListFocusedRef.Current = false
				setSecListFocused(false)
			}
			if !wasSettings {
				if layoutMode == "twoPane" && narrowPane == "list" {
					setNarrowPane("sections")
				}
			} else {
				switch layoutMode {
				case "single":
					if wasEditor || (narrowPane == "editor" && !wasList && !wasSec && !wasSecFilter && !wasSecPane) {
						if narrowPane != "editor" {
							setNarrowPane("editor")
						}
						forceRefocusRef.Current = true
						if activeSetting != nil {
							queuePendingFocusKey(activeSetting.GetKey())
						} else {
							queuePendingFocusID("settings-narrow-ed")
						}
					} else if wasList || (narrowPane == "list" && !wasSec && !wasSecFilter && !wasSecPane) {
						if narrowPane != "list" {
							setNarrowPane("list")
						}
						forceRefocusRef.Current = true
						if len(secSettings) > 0 {
							queuePendingFocusID("settings-list-" + selectedSec)
						} else {
							queuePendingFocusID("settings-narrow-list")
						}
					} else if wasSecFilter {
						if narrowPane != "sections" {
							setNarrowPane("sections")
						}
						forceRefocusRef.Current = true
						queuePendingFocusID("sec-filter")
					} else {
						if narrowPane != "sections" {
							setNarrowPane("sections")
						}
						if !wasSec || !leftColVisible {
							forceRefocusRef.Current = true
							queuePendingFocusID(sectionsPaneFocusID())
						}
					}
				case "twoPane":
					if wasEditor || (narrowPane == "editor" && !wasList && !wasSec && !wasSecFilter && !wasSecPane) {
						if narrowPane != "editor" {
							setNarrowPane("editor")
						}
						forceRefocusRef.Current = true
						if activeSetting != nil {
							queuePendingFocusKey(activeSetting.GetKey())
						} else if len(secSettings) > 0 {
							queuePendingFocusID("settings-list-" + selectedSec)
						} else {
							queuePendingFocusID("settings-narrow-sec")
						}
					} else if wasList || (narrowPane == "list" && !wasSec && !wasSecFilter && !wasSecPane) {
						if narrowPane != "sections" {
							setNarrowPane("sections")
						}
						forceRefocusRef.Current = true
						if len(secSettings) > 0 {
							queuePendingFocusID("settings-list-" + selectedSec)
						} else {
							queuePendingFocusID(sectionsPaneFocusID())
						}
					} else if wasSecFilter {
						if narrowPane != "sections" {
							setNarrowPane("sections")
						}
						forceRefocusRef.Current = true
						queuePendingFocusID("sec-filter")
					} else {
						if narrowPane != "sections" {
							setNarrowPane("sections")
						}
						if !wasSec || !leftColVisible {
							forceRefocusRef.Current = true
							queuePendingFocusID(sectionsPaneFocusID())
						}
					}
				default:
					if wasEditor || (prevMode != "wide" && narrowPane == "editor" && !wasList && !wasSec && !wasSecFilter && !wasSecPane) {
						forceRefocusRef.Current = true
						if activeSetting != nil {
							queuePendingFocusKey(activeSetting.GetKey())
						} else if len(secSettings) > 0 {
							queuePendingFocusID("settings-list-" + selectedSec)
						} else {
							queuePendingFocusID(sectionsPaneFocusID())
						}
					} else if wasList || (prevMode == "single" && narrowPane == "list" && !wasSec && !wasSecFilter && !wasSecPane) {
						forceRefocusRef.Current = true
						if len(secSettings) > 0 {
							queuePendingFocusID("settings-list-" + selectedSec)
						} else {
							queuePendingFocusID(sectionsPaneFocusID())
						}
					} else if wasSecFilter {
						forceRefocusRef.Current = true
						queuePendingFocusID("sec-filter")
					} else if !wasSec {
						forceRefocusRef.Current = true
						queuePendingFocusID(sectionsPaneFocusID())
					}
				}
			}
			prevListSecRef.Current = selectedSec
			prevBoolScopeRef.Current = selectedSec + "\x00" + activeKey
			return nil
		}

		if !leftColVisible {
			secPaneFocusedRef.Current = false
			secFilterFocusedRef.Current = false
			if secFilterFocused {
				setSecFilterFocused(false)
			}
		}
		if (!leftColVisible || len(secRows) == 0) && (secListFocused || secListFocusedRef.Current) {
			secListFocusedRef.Current = false
			setSecListFocused(false)
		}
		if !editorVisible {
			editorFocusedRef.Current.Store(false)
		}
		secChanged := prevListSecRef.Current != selectedSec
		prevListSecRef.Current = selectedSec
		if (!settingsListVisible || secChanged) && (settingsListFocused || settingsListFocusedRef.Current) {
			settingsListFocusedRef.Current = false
			setSettingsListFocused(false)
		}
		boolScope := selectedSec + "\x00" + activeKey
		boolScopeChanged := prevBoolScopeRef.Current != boolScope
		prevBoolScopeRef.Current = boolScope
		if (!boolControlVisible || boolScopeChanged) && boolControlFocused {
			setBoolControlFocused(false)
		}
		if (!optFilterVisible || boolScopeChanged) && optFilterFocused {
			setOptFilterFocused(false)
		}
		if (!editorInputVisible || boolScopeChanged) && editorInputFocused {
			setEditorInputFocused(false)
		}
		if (!editorVisible || !usePicker || boolScopeChanged) && (optListFocused || optListFocusedRef.Current) {
			optListFocusedRef.Current = false
			setOptListFocused(false)
		}
		return nil
	}, layoutMode, narrowPane, leftColVisible, len(secRows) == 0, secFilterFocused, secListFocused, settingsListVisible, settingsListFocused, boolControlVisible, boolControlFocused, editorVisible, usePicker, optFilterVisible, optFilterFocused, editorInputVisible, editorInputFocused, optListFocused, selectedSec, activeKey)

	effSettingsListFocused := settingsListFocused && settingsListVisible
	effBoolControlFocused := boolControlFocused && boolControlVisible
	effOptListFocused := optListFocused && editorVisible && usePicker
	activeIsToggle := (effSettingsListFocused && selIsUnlockedToggle) ||
		effBoolControlFocused ||
		(effOptListFocused && activeIsMulti && !activeDisabled)
	m.UseEffect(c, func() m.Cleanup {
		if p.onToggleFocus != nil {
			p.onToggleFocus(activeIsToggle)
		}
		return nil
	}, activeIsToggle)

	anyInputFocused := (secFilterFocused && leftColVisible) ||
		(optFilterFocused && optFilterVisible) ||
		(editorInputFocused && editorInputVisible)
	m.UseEffect(c, func() m.Cleanup {
		if p.onFilterFocus != nil {
			p.onFilterFocus(anyInputFocused)
		}
		return nil
	}, anyInputFocused)

	effSecListFocused := secListFocused && leftColVisible && len(secRows) > 0
	drillHint := ""
	switch {
	case isSinglePane && effSettingsListFocused && len(secSettings) > 0:
		drillHint = "edit"
	case isSinglePane && effSecListFocused && len(secRows) > 0:
		drillHint = "open"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onDrillHint != nil {
			p.onDrillHint(drillHint)
		}
		return nil
	}, drillHint)

	// Focus the visible option picker filter or sections filter on '/', and handle narrow-pane Escape back.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if pendingConsent != nil || anyUIModalOpen() || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			if !settingsFocusedRef.Current.Load() {
				return
			}
			if optFilterFocused && curOptFilter != "" {
				return
			}
			if isSinglePane && narrowPane == "editor" {
				ev.StopPropagation()
				ev.PreventDefault()
				if len(secSettings) > 0 {
					queuePendingFocusID("settings-list-" + selectedSec)
				} else {
					queuePendingFocusID("settings-narrow-list")
				}
				setNarrowPane("list")
				return
			}
			if (isSinglePane && narrowPane == "list") || (showNarrowSwitcher && !isSinglePane && narrowPane == "editor") {
				ev.StopPropagation()
				ev.PreventDefault()
				queuePendingFocusID(sectionsPaneFocusID())
				setNarrowPane("sections")
				return
			}
			return
		}
		if ev.Matches("/") && !anyInputFocused {
			ev.StopPropagation()
			ev.PreventDefault()
			pendingFocusKeyRef.Current = ""
			if appHandle.SetFocus == nil {
				return
			}
			if !secListFocusedRef.Current && (!narrowTwoPane || narrowPane == "editor") && selectedSec != appearanceSectionKey && activeSetting != nil && usePicker && len(activeOpts) > pickerFilterThreshold {
				pendingFocusIDRef.Current = ""
				appHandle.SetFocus("cfg-opt-filter-" + activeKey)
				return
			}
			if narrowTwoPane && selectedSec != appearanceSectionKey && ((narrowSingle && narrowPane != "sections") || (!narrowSingle && narrowPane == "editor")) {
				queuePendingFocusID("sec-filter")
				setNarrowPane("sections")
				return
			}
			pendingFocusIDRef.Current = ""
			appHandle.SetFocus("sec-filter")
		}
	})

	// Query ConfigService.Options for every non-toggle, non-custom setting on selection or reload.
	optReloadedThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		keyChanged := activeKey != prevOptKeyRef.Current
		valChanged := activeVal != prevActiveValRef.Current
		prevOptKeyRef.Current = activeKey
		prevActiveValRef.Current = activeVal
		seq := optSeqRef.Current.Add(1)

		if keyChanged {
			clearKeyValErr("")
			setOptFilter("")
			setOptFilterKey("")
			setOptFilterFocused(false)
			setEditorInputFocused(false)
			setOptListFocused(false)
			optListFocusedRef.Current = false
			clearListAddDraftFor("")
			setTableEditOpen(false)
			setTableEditOpenKey("")
		}

		if activeSetting == nil {
			clearEditDraftFor("")
			updateOptState(func(cfgOptState) cfgOptState {
				return cfgOptState{seq: seq}
			})
			return nil
		}
		if keyChanged || valChanged || editBufKey != activeKey {
			setEditDraft(activeKey, decodeEditValue(activeSetting))
		}

		if activeSetting.GetKind() == configv1.Kind_KIND_TOGGLE || activeSetting.GetCustom() || activeSetting.GetCoveredBy() != "" {
			updateOptState(func(cfgOptState) cfgOptState {
				return cfgOptState{
					seq:            seq,
					settledKey:     activeKey,
					settledListRev: listRev,
				}
			})
			return nil
		}

		seedOpts := activeSetting.GetOptions()
		allowCustomSeed := false
		if len(seedOpts) == 0 && len(activeSetting.GetNames()) > 0 {
			seedOpts = activeSetting.GetNames()
			allowCustomSeed = true
		}
		if activeSetting.GetPicker() != nil {
			allowCustomSeed = activeSetting.GetPicker().GetAllowCustom()
		}
		multiSeed := activeSetting.GetKind() == configv1.Kind_KIND_LIST || activeSetting.GetPicker().GetMulti()

		var seedResp *configv1.OptionsResponse
		seedKey := ""
		if len(seedOpts) > 0 {
			seedResp = &configv1.OptionsResponse{
				Options:     seedOpts,
				AllowCustom: allowCustomSeed,
				Multi:       multiSeed,
				Picks:       activeSetting.GetPicks(),
			}
			seedKey = activeKey
		}

		reqSwitchSeq := profileSwitchSeq
		gen := settingsGenRef.Current.Load()
		markOptAborted := func() {
			if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				return
			}
			updateOptState(func(prev cfgOptState) cfgOptState {
				if settingsGenRef.Current.Load() != gen || prev.seq > seq {
					return prev
				}
				if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				next := prev
				next.seq = seq
				if keyChanged {
					next.resp = seedResp
					next.respKey = seedKey
					next.respListRev = 0
					next.settledKey = ""
					next.settledListRev = 0
					next.fromServer = false
					next.selIdx = 0
					next.selIdxKey = ""
				}
				next.loading = false
				next.waitingForList = false
				next.rollbackResync = true
				return next
			})
		}
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			markOptAborted()
			return nil
		}

		cli := p.app.Client()
		if cli == nil {
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markOptAborted()
				return nil
			}
			updateOptState(func(prev cfgOptState) cfgOptState {
				if settingsGenRef.Current.Load() != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					next := prev
					next.loading = false
					next.waitingForList = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						next.seq = seq
						if keyChanged {
							next.resp = seedResp
							next.respKey = seedKey
							next.respListRev = 0
							next.settledKey = ""
							next.settledListRev = 0
							next.fromServer = false
							next.selIdx = 0
							next.selIdxKey = ""
						}
						next.rollbackResync = true
					}
					return next
				}
				next := prev
				next.seq = seq
				if keyChanged {
					next.resp = seedResp
					next.respKey = seedKey
					next.respListRev = 0
					next.fromServer = false
					next.selIdx = 0
					next.selIdxKey = ""
				}
				next.loading = false
				next.waitingForList = false
				next.rollbackResync = false
				next.settledKey = activeKey
				next.settledListRev = listRev
				return next
			})
			return nil
		}
		optReloadedThisCommit = true
		setLoad := keyChanged || !curOptFromServer
		updateOptState(func(prev cfgOptState) cfgOptState {
			if settingsGenRef.Current.Load() != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				next := prev
				next.loading = false
				next.waitingForList = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					next.seq = seq
					if keyChanged {
						next.resp = seedResp
						next.respKey = seedKey
						next.respListRev = 0
						next.settledKey = ""
						next.settledListRev = 0
						next.fromServer = false
						next.selIdx = 0
						next.selIdxKey = ""
					}
					next.rollbackResync = true
				}
				return next
			}
			next := prev
			next.seq = seq
			next.waitingForList = false
			next.rollbackResync = false
			if keyChanged {
				next.resp = seedResp
				next.respKey = seedKey
				next.respListRev = 0
				next.settledKey = ""
				next.settledListRev = 0
				next.fromServer = false
				next.selIdx = 0
				next.selIdxKey = ""
			}
			if setLoad {
				next.loading = true
			}
			return next
		})
		key := activeSetting.GetKey()
		reqListRev := listRev
		go func() {
			committed := false
			defer func() {
				if committed || settingsGenRef.Current.Load() != gen || optSeqRef.Current.Load() != seq {
					return
				}
				updateOptState(func(prev cfgOptState) cfgOptState {
					if prev.seq != seq || settingsGenRef.Current.Load() != gen {
						return prev
					}
					next := prev
					next.loading = false
					next.waitingForList = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						next.rollbackResync = true
					}
					return next
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen || optSeqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Options(ctx, &configv1.OptionsRequest{Key: key})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen || optSeqRef.Current.Load() != seq {
				return
			}
			initIdx := -1
			if err == nil && resp != nil && len(resp.GetOptions()) > 0 {
				for i, o := range resp.GetOptions() {
					if o.GetCurrent() && !o.GetUnavailable() {
						initIdx = i
						break
					}
				}
				if initIdx < 0 {
					for i, o := range resp.GetOptions() {
						if !o.GetUnavailable() {
							initIdx = i
							break
						}
					}
				}
			}
			hasResp := err == nil && resp != nil
			committed = true
			updateOptState(func(prev cfgOptState) cfgOptState {
				if prev.seq != seq || settingsGenRef.Current.Load() != gen {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					next := prev
					next.loading = false
					next.waitingForList = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						next.rollbackResync = true
					}
					return next
				}
				next := prev
				next.loading = false
				next.waitingForList = false
				next.rollbackResync = false
				next.settledKey = key
				next.settledListRev = reqListRev
				if hasResp {
					next.resp = resp
					next.respKey = key
					next.respListRev = reqListRev
					next.fromServer = true
					if initIdx >= 0 && prev.selIdxKey != key {
						next.selIdx = initIdx
						next.selIdxKey = key
					}
				}
				return next
			})
		}()
		return nil
	}, activeKey, activeVal, listRev, optionsRetryTick)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		anyResync := listState.rollbackResync || optState.rollbackResync
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !anyResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !listState.loaded || listState.rollbackResync || (rollbackChanged && listState.loading) {
			if listState.rollbackResync {
				gen := settingsGenRef.Current.Load()
				updateListState(func(prev cfgListState) cfgListState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			reload(false)
		}
		optUnsettled := !optState.loading && !optState.waitingForList && (optState.settledKey != activeKey || optState.settledListRev != listRev)
		needsOptResync := activeSetting != nil &&
			activeSetting.GetKind() != configv1.Kind_KIND_TOGGLE &&
			!activeSetting.GetCustom() &&
			activeSetting.GetCoveredBy() == "" &&
			!optReloadedThisCommit &&
			(optState.rollbackResync || optUnsettled || (rollbackChanged && (optState.loading || optState.waitingForList)))
		if needsOptResync {
			if optState.rollbackResync {
				gen := settingsGenRef.Current.Load()
				updateOptState(func(prev cfgOptState) cfgOptState {
					if settingsGenRef.Current.Load() != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			bumpOptionsRetry(func(n uint64) uint64 { return n + 1 })
		} else if optState.rollbackResync {
			gen := settingsGenRef.Current.Load()
			updateOptState(func(prev cfgOptState) cfgOptState {
				if settingsGenRef.Current.Load() != gen {
					return prev
				}
				prev.rollbackResync = false
				return prev
			})
		}
		return nil
	}, rollbackSeq, listState.rollbackResync, optState.rollbackResync)

	lockedEditorFallback := func() string {
		if editorScrollsRef.Current {
			return "settings-editor-scroll"
		}
		if isSinglePane {
			return "settings-narrow-ed"
		}
		return ""
	}

	editorFocusTarget := func(s *configv1.Setting) string {
		if s == nil {
			if isSinglePane {
				return "settings-narrow-ed"
			}
			return ""
		}
		wantKey := s.GetKey()
		if s.GetCustom() {
			return "cfg-open-domain-" + wantKey
		}
		if s.GetCoveredBy() != "" {
			return "cfg-jump-owner-" + wantKey
		}
		if usePicker && len(activeOpts) > pickerFilterThreshold {
			return "cfg-opt-filter-" + wantKey
		}
		if usePicker {
			return "cfg-opt-list-" + wantKey
		}
		if s.GetKey() == activeKey && activePendingPicks {
			return lockedEditorFallback()
		}
		if offline || s.GetLocked() != "" {
			if s.GetKind() == configv1.Kind_KIND_TABLE {
				if curTableEditOpen {
					return "cfg-in-" + wantKey
				}
				return "cfg-table-yaml-" + wantKey
			}
			return lockedEditorFallback()
		}
		if s.GetPicks() != "" && curOptFromServer && (curOptResp == nil || !curOptResp.GetAllowCustom()) {
			return lockedEditorFallback()
		}
		switch s.GetKind() {
		case configv1.Kind_KIND_TOGGLE:
			return "cfg-bool-" + wantKey
		case configv1.Kind_KIND_LIST:
			return "cfg-list-add-" + wantKey
		case configv1.Kind_KIND_TABLE:
			if curTableEditOpen {
				return "cfg-in-" + wantKey
			}
			return "cfg-table-yaml-" + wantKey
		default:
			return "cfg-in-" + wantKey
		}
	}

	// Resolve deferred right-pane focus once async picker options or narrow editor pane finish mounting.
	settingsModalOpen := uiModalOpen || anyUIModalOpen() || pendingConsent != nil
	settingsModalClosing, settingsPostModalTick := useSysModalCloseDelay(c, settingsModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if scopePendingReset || settingsModalOpen || settingsModalClosing {
			return nil
		}
		wantKey := pendingFocusKeyRef.Current
		if wantKey == "" || appHandle.SetFocus == nil {
			return nil
		}
		focusImmediateFallback := func() {
			var target string
			if selectedSec == appearanceSectionKey {
				target = "pref-mode-auto"
			} else if !narrowTwoPane || narrowPane == "editor" {
				target = editorFocusTarget(activeSetting)
				if target == "" {
					target = lockedEditorFallback()
				}
			}
			if target == "" {
				if isSinglePane {
					switch narrowPane {
					case "editor":
						target = "settings-narrow-ed"
					case "list":
						if len(secSettings) > 0 {
							target = "settings-list-" + selectedSec
						} else {
							target = "settings-narrow-list"
						}
					default:
						target = sectionsPaneFocusID()
					}
				} else {
					editorFocusedRef.Current.Store(false)
					if len(secSettings) > 0 {
						target = "settings-list-" + selectedSec
					} else if showNarrowSwitcher {
						target = "settings-narrow-sec"
					} else {
						target = sectionsPaneFocusID()
					}
				}
			}
			if target != "" {
				if appHandle.Blur != nil {
					appHandle.Blur()
				}
				appHandle.SetFocus(target)
			}
		}
		if selectedSec == appearanceSectionKey || activeSetting == nil || activeKey != wantKey {
			if !pendingFocusTransition {
				force := forceRefocusRef.Current
				pendingFocusKeyRef.Current = ""
				forceRefocusRef.Current = false
				if force {
					focusImmediateFallback()
				}
			}
			return nil
		}
		if narrowTwoPane && narrowPane != "editor" {
			if !pendingFocusTransition {
				pendingFocusKeyRef.Current = ""
				forceRefocusRef.Current = false
			}
			return nil
		}
		s := activeSetting
		if settingUsesDynamicOptions(s) && (optLoading || (optSettledKey != activeKey && !usePicker) || activeOptRetryPending) {
			if forceRefocusRef.Current {
				forceRefocusRef.Current = false
				focusImmediateFallback()
			}
			return nil
		}
		pendingFocusKeyRef.Current = ""
		target := editorFocusTarget(s)
		force := forceRefocusRef.Current
		forceRefocusRef.Current = false
		if target == "" && force {
			editorFocusedRef.Current.Store(false)
			if len(secSettings) > 0 {
				target = "settings-list-" + selectedSec
			} else if showNarrowSwitcher {
				target = "settings-narrow-sec"
			} else {
				target = sectionsPaneFocusID()
			}
		}
		if target != "" {
			if force && appHandle.Blur != nil {
				appHandle.Blur()
			}
			appHandle.SetFocus(target)
		}
		return nil
	}, selectedKey, activeKey, optLoading, optSettledKey, optSettledListRev, optRespListRev, listRev, optFromServer, curOptFromServer, optRespKey, len(activeOpts), usePicker, activePendingPicks, activeOptRetryPending, curTableEditOpen, narrowTwoPane, narrowSingle, narrowPane, selectedSec, len(secSettings) > 0, len(secRows) == 0, uiModalOpen, pendingConsent != nil, settingsModalClosing, settingsPostModalTick, pendingFocusTransition, scopePendingReset, focusTick, offline, p.navSeq, p.profile, profileSwitchSeq, p.linkRev)

	// Resolve deferred pane focus targets after narrow pane or section transitions mount them.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if scopePendingReset || settingsModalOpen || settingsModalClosing {
			return nil
		}
		target := pendingFocusIDRef.Current
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		clearOrWait := func() m.Cleanup {
			if !pendingFocusTransition {
				pendingFocusIDRef.Current = ""
				forceRefocusRef.Current = false
			}
			return nil
		}
		single := narrowSingle && selectedSec != appearanceSectionKey
		if target == "pref-mode-auto" && selectedSec != appearanceSectionKey {
			return clearOrWait()
		}
		if (target == "sec-filter" || target == "settings-sections") && narrowTwoPane && selectedSec != appearanceSectionKey {
			if (single && narrowPane != "sections") || (!single && narrowPane == "editor") {
				return clearOrWait()
			}
		}
		if target == "settings-narrow-sec" && (!showNarrowSwitcher || (!single && narrowPane != "editor")) {
			return clearOrWait()
		}
		if strings.HasPrefix(target, "settings-list-") {
			if selectedSec == appearanceSectionKey || target != "settings-list-"+selectedSec {
				return clearOrWait()
			}
			if single && narrowPane != "list" {
				return clearOrWait()
			}
			if len(secSettings) == 0 {
				if single {
					target = "settings-narrow-list"
				} else if showNarrowSwitcher && narrowPane == "editor" {
					target = "settings-narrow-sec"
				} else {
					pendingFocusIDRef.Current = ""
					forceRefocusRef.Current = false
					return nil
				}
			}
		}
		if strings.HasPrefix(target, "cfg-in-") {
			wantKey := strings.TrimPrefix(target, "cfg-in-")
			if selectedSec == appearanceSectionKey || activeKey != wantKey || (narrowTwoPane && narrowPane != "editor") ||
				(activeSetting != nil && activeSetting.GetKind() == configv1.Kind_KIND_TABLE && !curTableEditOpen) {
				return clearOrWait()
			}
		}
		if target == "settings-narrow-list" && (!single || narrowPane != "list") {
			return clearOrWait()
		}
		if target == "settings-narrow-ed" && (!single || narrowPane != "editor") {
			return clearOrWait()
		}
		if target == "settings-sections" && len(secRows) == 0 {
			target = "sec-filter"
		}
		pendingFocusIDRef.Current = ""
		force := forceRefocusRef.Current
		forceRefocusRef.Current = false
		if force && appHandle.Blur != nil {
			appHandle.Blur()
		}
		appHandle.SetFocus(target)
		return nil
	}, narrowTwoPane, narrowSingle, narrowPane, selectedSec, activeKey, len(secSettings), len(secRows) == 0, curTableEditOpen, uiModalOpen, pendingConsent != nil, settingsModalClosing, settingsPostModalTick, pendingFocusTransition, scopePendingReset, focusTick, p.navSeq, p.profile, profileSwitchSeq, p.linkRev)

	var activePickerRows []pickerRow
	applyBtnDisabled := false
	if usePicker {
		activePickerRows = filterPickerOptions(activeOpts, curOptFilter)
		var selectedOpt *configv1.Option
		if len(activePickerRows) > 0 {
			idx := min(max(0, curOptSelIdx), len(activePickerRows)-1)
			selectedOpt = activePickerRows[idx].opt
		}
		if len(activeOpts) > pickerFilterThreshold {
			applyBtnDisabled = activeDisabled || selectedOpt == nil || selectedOpt.GetUnavailable()
		}
	}

	// Restore focus inside the editor after save, add, remove, apply, or reset disables or unmounts the triggering control.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if scopePendingReset || settingsModalOpen || settingsModalClosing {
			return nil
		}
		if pendingSaveFocus.key == "" || appHandle.SetFocus == nil {
			return nil
		}
		if !editorFocusedRef.Current.Load() {
			clearPendingSaveFocusSeq(pendingSaveFocus.seq)
			return nil
		}
		if savingKeys[pendingSaveFocus.key] != "" {
			return nil
		}
		if selectedSec == appearanceSectionKey || activeSetting == nil || activeKey != pendingSaveFocus.key || (narrowTwoPane && narrowPane != "editor") {
			clearPendingSaveFocusSeq(pendingSaveFocus.seq)
			return nil
		}
		leaveEditorFocus := func() string {
			if isSinglePane {
				return "settings-narrow-ed"
			}
			editorFocusedRef.Current.Store(false)
			if len(secSettings) > 0 {
				return "settings-list-" + selectedSec
			}
			if showNarrowSwitcher {
				return "settings-narrow-sec"
			}
			return sectionsPaneFocusID()
		}
		if activePendingPicks {
			if fb := lockedEditorFallback(); fb != "" {
				appHandle.SetFocus(fb)
			} else {
				clearPendingSaveFocusSeq(pendingSaveFocus.seq)
				appHandle.SetFocus(leaveEditorFocus())
			}
			return nil
		}
		if settingUsesDynamicOptions(activeSetting) && !curOptFromServer && (optLoading || activeOptRetryPending) {
			if pendingSaveFocus.action != "apply" || activeDisabled || applyBtnDisabled || len(activeOpts) <= pickerFilterThreshold {
				if fb := editorFocusTarget(activeSetting); fb != "" {
					appHandle.SetFocus(fb)
				} else if fb := lockedEditorFallback(); fb != "" {
					appHandle.SetFocus(fb)
				} else {
					clearPendingSaveFocusSeq(pendingSaveFocus.seq)
					appHandle.SetFocus(leaveEditorFocus())
				}
			}
			return nil
		}
		if pendingSaveFocus.action == "apply" && usePicker && p.app.Client() != nil && (optSettledKey != activeKey || optSettledListRev != listRev) {
			if len(activeOpts) > pickerFilterThreshold && (activeDisabled || applyBtnDisabled) {
				if fb := editorFocusTarget(activeSetting); fb != "" {
					appHandle.SetFocus(fb)
				}
			}
			return nil
		}
		var target string
		keepCurrentFocus := false
		if pendingSaveFocus.action == "apply" {
			if !usePicker || len(activeOpts) <= pickerFilterThreshold || activeDisabled || applyBtnDisabled {
				target = editorFocusTarget(activeSetting)
			} else {
				keepCurrentFocus = true
			}
		} else if pendingSaveFocus.action == "add" || strings.HasPrefix(pendingSaveFocus.action, "rm:") {
			if usePicker && allowCustomOpt && activeIsMulti && !activeDisabled {
				target = "cfg-custom-" + activeKey
			} else if !usePicker && activeSetting.GetKind() == configv1.Kind_KIND_LIST && !activeDisabled && !(activeSetting.GetPicks() != "" && curOptFromServer && (curOptResp == nil || !curOptResp.GetAllowCustom())) {
				target = "cfg-list-add-" + activeKey
			} else {
				target = editorFocusTarget(activeSetting)
			}
		} else {
			target = editorFocusTarget(activeSetting)
		}
		clearPendingSaveFocusSeq(pendingSaveFocus.seq)
		if target == "" && !keepCurrentFocus {
			target = leaveEditorFocus()
		}
		if target != "" {
			appHandle.SetFocus(target)
		}
		return nil
	}, pendingSaveFocus, savingKeys[pendingSaveFocus.key], activeKey, selectedSec, narrowTwoPane, narrowPane, isSinglePane, showNarrowSwitcher, len(secSettings) > 0, len(secRows) == 0, usePicker, allowCustomOpt, activeIsMulti, activeDisabled, applyBtnDisabled, activePendingPicks, activeOptRetryPending, curTableEditOpen, len(activeOpts), optLoading, optSettledKey, optSettledListRev, optRespListRev, listRev, curOptFromServer, offline, uiModalOpen, pendingConsent != nil, settingsModalClosing, settingsPostModalTick, scopePendingReset)

	setSavingAction := func(key, action string) {
		if action == "" {
			action = "save"
		}
		updateListState(func(prev cfgListState) cfgListState {
			next := prev
			next.savingKeys = make(map[string]string, len(prev.savingKeys)+1)
			for k, v := range prev.savingKeys {
				next.savingKeys[k] = v
			}
			next.savingKeys[key] = action
			return next
		})
	}

	clearSavingAction := func(key string, gen uint64) {
		if settingsGenRef.Current.Load() != gen {
			return
		}
		updateListState(func(prev cfgListState) cfgListState {
			if prev.gen != gen {
				return prev
			}
			if _, ok := prev.savingKeys[key]; !ok {
				return prev
			}
			next := prev
			next.savingKeys = deleteSavingKey(prev.savingKeys, key)
			return next
		})
	}

	// Focus the sections list once on initial mount without hijacking filter inputs on 0->N transitions.
	m.UseEffect(c, func() m.Cleanup {
		if didSecInitialFocusRef.Current || len(secRows) == 0 || uiModalOpen || anyUIModalOpen() || pendingConsent != nil {
			return nil
		}
		didSecInitialFocusRef.Current = true
		if narrowPane == "sections" && leftColVisible && !secFilterFocusedRef.Current && pendingFocusIDRef.Current == "" && pendingFocusKeyRef.Current == "" && appHandle.SetFocus != nil {
			appHandle.SetFocus("settings-sections")
		}
		return nil
	}, len(secRows) > 0, uiModalOpen, pendingConsent != nil)

	saveSetting := func(key, value, tag, action string, consented, clearDraftOnSuccess, clearListAddOnSuccess bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(key, "Settings"), "Not connected to server.")
			return
		}
		tok, ok := saveInFlightRef.Current.tryEnter(key)
		if !ok {
			return
		}
		if canQueueSaveFocus(action) {
			editorFocusedRef.Current.Store(true)
		}
		gen := settingsGenRef.Current.Load()
		setSavingAction(key, action)
		go func() {
			finished := false
			finishSave := func() {
				if finished {
					return
				}
				finished = true
				saveInFlightRef.Current.leave(key, tok)
				clearSavingAction(key, gen)
			}
			defer finishSave()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Set(ctx, &configv1.SetRequest{
				Key:       key,
				Value:     value,
				Tag:       tag,
				Consented: consented,
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen {
				if err == nil && settingsGenRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					markSettingsRollbackResync(gen, reqSwitchSeq, key, clearDraftOnSuccess, clearListAddOnSuccess, nil)
				}
				return
			}
			if err != nil {
				if r, ok := icebath.RefusalOf(err); ok && r.Marked(icebath.DetailConfigConsent) {
					consent := &pendingConsentSave{
						title:        key,
						action:       action,
						clearDraft:   clearDraftOnSuccess,
						clearListAdd: clearListAddOnSuccess,
						values:       []*configv1.KeyValue{{Key: key, Value: value, Tag: tag}},
						msg:          rewriteSlashFindingText(r.Message, nil),
					}
					finished = true
					saveInFlightRef.Current.leave(key, tok)
					updateListState(func(prev cfgListState) cfgListState {
						if prev.gen != gen {
							return prev
						}
						next := prev
						next.savingKeys = deleteSavingKey(prev.savingKeys, key)
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								next.rollbackResync = true
							}
							return next
						}
						next.pendingConsent = consent
						return next
					})
					return
				}
				msg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				finished = true
				saveInFlightRef.Current.leave(key, tok)
				updateListState(func(prev cfgListState) cfgListState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					next.savingKeys = deleteSavingKey(prev.savingKeys, key)
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							next.rollbackResync = true
						}
						return next
					}
					next.valErr = settingValErr{key: key, msg: msg}
					return next
				})
				p.app.Notify("error", key, msg)
				return
			}
			note := "Saved."
			if resp != nil && resp.GetNote() != "" {
				note = rewriteSlashFindingText(resp.GetNote(), nil)
			}
			p.app.Notify("success", key, note)
			if syncListAndFinishSave(cli, reqSwitchSeq, startRollbackSeq, gen, key, tok, action, clearDraftOnSuccess, clearListAddOnSuccess, nil) {
				finished = true
			}
		}()
	}

	saveAllSettings := func(title, action string, values []*configv1.KeyValue, consented bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		if len(values) == 0 {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(title, "Settings"), "Not connected to server.")
			return
		}
		tok, ok := saveInFlightRef.Current.tryEnter(title)
		if !ok {
			return
		}
		if canQueueSaveFocus(action) {
			editorFocusedRef.Current.Store(true)
		}
		gen := settingsGenRef.Current.Load()
		var secretKeys []string
		if listResp != nil {
			for _, kv := range values {
				if k := kv.GetKey(); k != "" && settingKeyIsSecret(listResp, k) {
					secretKeys = append(secretKeys, k)
				}
			}
		}
		setSavingAction(title, action)
		go func() {
			finished := false
			finishSave := func() {
				if finished {
					return
				}
				finished = true
				saveInFlightRef.Current.leave(title, tok)
				clearSavingAction(title, gen)
			}
			defer finishSave()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).SetAll(ctx, &configv1.SetAllRequest{
				Values:    values,
				Consented: consented,
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || settingsGenRef.Current.Load() != gen {
				if err == nil && settingsGenRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					markSettingsRollbackResync(gen, reqSwitchSeq, title, false, false, secretKeys)
				}
				return
			}
			if err != nil {
				if r, ok := icebath.RefusalOf(err); ok && r.Marked(icebath.DetailConfigConsent) {
					consent := &pendingConsentSave{
						title:  title,
						action: action,
						values: values,
						msg:    rewriteSlashFindingText(r.Message, nil),
					}
					finished = true
					saveInFlightRef.Current.leave(title, tok)
					updateListState(func(prev cfgListState) cfgListState {
						if prev.gen != gen {
							return prev
						}
						next := prev
						next.savingKeys = deleteSavingKey(prev.savingKeys, title)
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								next.rollbackResync = true
							}
							return next
						}
						next.pendingConsent = consent
						return next
					})
					return
				}
				msg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				finished = true
				saveInFlightRef.Current.leave(title, tok)
				updateListState(func(prev cfgListState) cfgListState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					next.savingKeys = deleteSavingKey(prev.savingKeys, title)
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							next.rollbackResync = true
						}
						return next
					}
					next.valErr = settingValErr{key: title, msg: msg}
					return next
				})
				p.app.Notify("error", title, msg)
				return
			}
			note := "Saved."
			if resp != nil && resp.GetNote() != "" {
				note = rewriteSlashFindingText(resp.GetNote(), nil)
			}
			p.app.Notify("success", title, note)
			if syncListAndFinishSave(cli, reqSwitchSeq, startRollbackSeq, gen, title, tok, action, false, false, secretKeys) {
				finished = true
			}
		}()
	}

	resetSetting := func(s *configv1.Setting) {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		if s == nil {
			return
		}
		key := s.GetKey()
		beside := s.GetPicker().GetBeside()
		if len(beside) == 0 {
			saveSetting(key, icebath.ResetValue, "", "reset", false, s.GetSecret(), false)
			return
		}
		seen := map[string]bool{strings.ToLower(key): true}
		kvs := []*configv1.KeyValue{{Key: key, Value: icebath.ResetValue}}
		for _, bk := range beside {
			bk = strings.TrimSpace(bk)
			if bk == "" {
				continue
			}
			low := strings.ToLower(bk)
			if seen[low] {
				continue
			}
			seen[low] = true
			kvs = append(kvs, &configv1.KeyValue{Key: bk, Value: icebath.ResetValue})
		}
		saveAllSettings(key, "reset", kvs, false)
	}

	// Left column: sections browser.
	canBack := (isSinglePane && (narrowPane == "list" || narrowPane == "editor")) ||
		(showNarrowSwitcher && !isSinglePane && narrowPane == "editor")
	m.UseEffect(c, func() m.Cleanup {
		if p.onCanBack != nil {
			p.onCanBack(canBack)
		}
		return nil
	}, canBack)
	var singleStageSwitcher m.Node
	if isSinglePane {
		secChipActive := narrowPane == "sections" || (narrowPane != "list" && narrowPane != "editor")
		singleStageSwitcher = m.HStack(
			segmentedChip("settings-narrow-sec", "Sections", m.Color{}, secChipActive, func() {
				if secChipActive {
					pendingFocusKeyRef.Current = ""
					pendingFocusIDRef.Current = ""
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(sectionsPaneFocusID())
					}
					return
				}
				queuePendingFocusID(sectionsPaneFocusID())
				setNarrowPane("sections")
			}),
			segmentedChip("settings-narrow-list", "Settings", m.Color{}, narrowPane == "list", func() {
				target := "settings-list-" + selectedSec
				if len(secSettings) == 0 {
					target = "settings-narrow-list"
				}
				if narrowPane == "list" {
					pendingFocusKeyRef.Current = ""
					pendingFocusIDRef.Current = ""
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				queuePendingFocusID(target)
				setNarrowPane("list")
			}),
			segmentedChip("settings-narrow-ed", "Editor", m.Color{}, narrowPane == "editor", func() {
				if narrowPane == "editor" {
					pendingFocusKeyRef.Current = ""
					pendingFocusIDRef.Current = ""
					if target := editorFocusTarget(activeSetting); target != "" && appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				if activeSetting != nil {
					queuePendingFocusKey(activeSetting.GetKey())
				} else {
					queuePendingFocusID("settings-narrow-ed")
				}
				setNarrowPane("editor")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	}
	isNonSelectable := func(r secRow) bool { return r.IsHeader || r.IsSpacer }
	secIdx := -1
	firstSelectable := -1
	for i, r := range secRows {
		if isNonSelectable(r) {
			continue
		}
		if firstSelectable < 0 {
			firstSelectable = i
		}
		if r.Key == selectedSec {
			secIdx = i
			break
		}
	}
	if secIdx < 0 && strings.TrimSpace(secFilter) == "" && firstSelectable >= 0 {
		secIdx = firstSelectable
	}
	selectSectionAt := func(idx int) {
		if idx < 0 || idx >= len(secRows) || isNonSelectable(secRows[idx]) {
			return
		}
		nextKey := secRows[idx].Key
		if nextKey != selectedSec {
			pendingFocusKeyRef.Current = ""
			pendingFocusIDRef.Current = ""
			forceRefocusRef.Current = false
			if nextKey == appearanceSectionKey || selectedSec == appearanceSectionKey {
				setNarrowPane("sections")
			}
			setSelectedSec(nextKey)
			setSelectedKey("")
		}
	}

	dimSelBG := unfocusedSelBG(th)

	filterControls := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(ev *m.FocusEvent) {
				didSecInitialFocusRef.Current = true
				secFilterFocusedRef.Current = true
				secListFocusedRef.Current = false
				settingsListFocusedRef.Current = false
				setSecFilterFocused(true)
				if ev != nil && ev.RelatedTarget != nil {
					pendingFocusKeyRef.Current = ""
				}
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setSecFilterFocused(false)
				if !anyUIModalOpen() {
					secFilterFocusedRef.Current = false
				}
			},
		}, m.Input(m.InputProps{
			ID:          "sec-filter",
			Value:       &secFilter,
			Placeholder: "Filter sections…",
			Rounded:     m.RadiusNone,
			OnChange:    setSecFilter,
			OnSubmit: func(string) {
				if secIdx < 0 && firstSelectable >= 0 {
					selectSectionAt(firstSelectable)
				}
				if len(secRows) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("settings-sections")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					if secIdx < 0 && firstSelectable >= 0 {
						selectSectionAt(firstSelectable)
					}
					if len(secRows) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("settings-sections")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if secFilter != "" {
						setSecFilter("")
					} else if len(secRows) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("settings-sections")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if secFilter != "" {
		filterControls = append(filterControls, uiBtn("sec-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			setSecFilter("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("sec-filter")
			}
		}))
	}

	secVisH := max(1, winH-10)
	secScrolls := len(secRows) > secVisH && secVisH >= 2
	filterRightPad := max(0, L.PaneX-1)
	if secScrolls {
		filterRightPad = L.ScrollGap + 1
	}

	var leftBody m.Node
	if len(secRows) == 0 {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, 1, L.PaneX),
		}, m.Text(fmt.Sprintf("No sections match %q.", strings.TrimSpace(secFilter)),
			m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	} else {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(0, 0, 1, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				didSecInitialFocusRef.Current = true
				secListFocusedRef.Current = true
				secFilterFocusedRef.Current = false
				settingsListFocusedRef.Current = false
				setSecListFocused(true)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
					return
				}
				setSecListFocused(false)
				if !anyUIModalOpen() {
					secListFocusedRef.Current = false
				}
			},
			// Intercept Enter and Right in capture phase before the section list handles Enter,
			// while keeping single left-click selection-only on settings-sections.
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !secListFocusedRef.Current || ev.Mod != m.ModNone {
					return
				}
				if ev.Key != m.KeyEnter && ev.Key != m.KeyRight {
					return
				}
				targetIdx := secIdx
				if targetIdx < 0 {
					targetIdx = firstSelectable
				}
				if targetIdx < 0 || targetIdx >= len(secRows) || isNonSelectable(secRows[targetIdx]) {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				curSecKey := secRows[targetIdx].Key
				secChanged := curSecKey != selectedSec
				if secChanged {
					selectSectionAt(targetIdx)
				}
				if appHandle.SetFocus == nil {
					return
				}
				if curSecKey == appearanceSectionKey {
					if secChanged {
						queuePendingFocusID("pref-mode-auto")
					} else {
						pendingFocusKeyRef.Current = ""
						appHandle.SetFocus("pref-mode-auto")
					}
					return
				}
				if listResp != nil {
					for _, s := range listResp.GetSettings() {
						if !s.GetInternal() && s.GetEntryOf() == "" && settingsSettingArea(secByKey, s) == curSecKey {
							paneChanged := false
							if narrowSingle {
								paneChanged = narrowPane != "list"
								setNarrowPane("list")
							}
							if secChanged || paneChanged {
								queuePendingFocusID("settings-list-" + curSecKey)
							} else {
								pendingFocusKeyRef.Current = ""
								appHandle.SetFocus("settings-list-" + curSecKey)
							}
							return
						}
					}
				}
				if narrowSingle {
					queuePendingFocusID("settings-narrow-list")
					setNarrowPane("list")
				}
			},
		}, settingsSectionsListComp(settingsSectionsListProps{
			id:           "settings-sections",
			items:        secRows,
			selectedIdx:  secIdx,
			selectedKey:  selectedSec,
			filterText:   secFilter,
			resetSeq:     profileSwitchSeq + profileResetSeq,
			layout:       L,
			isSinglePane: isSinglePane,
			visH:         secVisH,
			onSelect:     func(i int, _ secRow) { selectSectionAt(i) },
			onActivate: func(i int, r secRow) {
				if isNonSelectable(r) {
					return
				}
				selectSectionAt(i)
				if narrowSingle {
					if r.Key == appearanceSectionKey {
						setNarrowPane("sections")
					} else {
						queuePendingFocusID("settings-list-" + r.Key)
						setNarrowPane("list")
					}
				}
			},
		}))
	}

	leftHeaderLeft := m.Node(m.Text("Sections", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()))
	if isSinglePane {
		leftHeaderLeft = singleStageSwitcher
	}
	leftColSt := L.listColStyle(th)
	if isSinglePane {
		leftColSt = m.NewStyle().Grow(1).MinW(0).HPct(100).Col()
	} else if selectedSec == appearanceSectionKey {
		if w := appearanceLeftColW(L, win.W); w != L.ListColW {
			leftColSt = leftColSt.W(w)
		}
	}
	leftColChildren := []m.Node{
		paneHeader(L, th,
			leftHeaderLeft,
			refreshBtn("sec-reload", "Refresh", func() { reload(true) }),
		),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, filterRightPad, 1, max(0, L.PaneX-1))},
			m.HStack(filterControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		),
		leftBody,
	}
	if offline && listResp == nil {
		leftColChildren = append(leftColChildren, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
		}, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
	}
	leftCol := m.Box(m.Props{
		Style: leftColSt,
		OnFocusCapture: func(*m.FocusEvent) {
			secPaneFocusedRef.Current = true
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				secPaneFocusedRef.Current = false
			}
		},
	}, leftColChildren...)

	// Center and right pane.
	var rightPane m.Node
	var narrowSettingsList *m.Element
	var narrowEditorCol *m.Element
	appearanceScrolls := false
	editorScrolls := false
	cfgListScrollID := ""
	cfgListScrolls := false
	cfgTableScrollID := ""
	cfgTableScrolls := false
	if selectedSec == appearanceSectionKey {
		editorScrollsRef.Current = false
		appearanceViewH := max(1, winH-6)
		appearanceScrolls = appearanceContentHeight(L, win.W, winH, shortH, p.prefs, th.Mode.String()) > appearanceViewH
		rightPane = m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0).HPct(100).Col(),
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if pendingConsent != nil || anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				pendingFocusKeyRef.Current = ""
				pendingFocusIDRef.Current = ""
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(sectionsPaneFocusID())
				}
			},
		},
			paneHeader(L, th,
				m.Text("Appearance", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()),
				m.Text("Local preferences", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("settings-appearance-scroll", appearanceScrolls),
				Focusable: appearanceScrolls,
				HandleRef: appearanceScrollRef,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, renderAppearancePane(L, th, winH, shortH, appearanceScrolls, p.prefs, p.onPrefsChange, setBoolControlFocused)),
		)
	} else {
		winW := win.W
		if winW <= 0 {
			winW = 180
		}
		listColStyle := m.NewStyle().Grow(2).Basis(m.Cells(0)).MinW(32).HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
		editorColStyle := m.NewStyle().Grow(3).Basis(m.Cells(0)).MinW(44).HPct(100).Col()
		availW := winW - L.ListColW
		listW := max(32, (availW*2)/5)
		editorW := max(44, availW-listW)
		if isSinglePane {
			listColStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col()
			editorColStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col()
			editorW = winW
		} else if showNarrowSwitcher {
			if narrowPane == "editor" {
				listColStyle = L.listColStyle(th)
				editorColStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col()
				editorW = max(20, winW-L.ListColW)
			} else {
				listColStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col()
				editorColStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col()
				editorW = max(20, winW-L.ListColW)
			}
		}
		stackSave := win.W > 0 && editorW < 56
		editorContentW := max(20, editorW-L.PaneX*2)
		editorViewH := max(1, winH-6)

		midTitle := activeSectionTitle
		if listResp != nil {
			midTitle = fmt.Sprintf("%s (%d)", activeSectionTitle, len(secSettings))
		}

		sIdx := 0
		for i, s := range secSettings {
			if activeSetting != nil && s.GetKey() == activeSetting.GetKey() {
				sIdx = i
				break
			}
		}

		var midHeader m.Node
		if isSinglePane {
			midHeader = paneHeader(L, th,
				singleStageSwitcher,
				m.Text(midTitle, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
			)
		} else if showNarrowSwitcher {
			var midSwitchBtn m.Node
			if narrowPane == "editor" {
				midSwitchBtn = segmentedChip("settings-narrow-sec", "Sections", m.Color{}, false, func() {
					queuePendingFocusID(sectionsPaneFocusID())
					setNarrowPane("sections")
				})
			} else {
				midSwitchBtn = segmentedChip("settings-narrow-ed", "Editor", m.Color{}, false, func() {
					forceRefocusRef.Current = true
					if activeSetting != nil {
						queuePendingFocusKey(activeSetting.GetKey())
					} else {
						queuePendingFocusID("settings-narrow-sec")
					}
					setNarrowPane("editor")
				})
			}
			midHeader = paneHeader(L, th,
				m.Text(midTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
				midSwitchBtn,
			)
		} else {
			midHeader = paneHeader(L, th,
				m.Text(midTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
				nil,
			)
		}
		listInitialPending := !offline && !listLoaded && listResp == nil && loadErr == ""
		listPending := loading || listInitialPending
		midChildren := []m.Node{keyedNode("settings-mid-header", midHeader)}
		if listPending && listResp == nil {
			midChildren = append(midChildren, m.Box(m.Props{
				Key:   "settings-mid-banner",
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Spinner(m.SpinnerProps{Label: "Loading settings…"})))
		} else if offline && listResp != nil {
			midChildren = append(midChildren, m.Box(m.Props{
				Key:   "settings-mid-banner",
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
		} else if !offline && loadErr != "" {
			midChildren = append(midChildren, m.Box(m.Props{
				Key:   "settings-mid-banner",
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Text(loadErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))))
		}

		if len(secSettings) == 0 {
			if !(listPending && listResp == nil) {
				if offline && listResp == nil {
					midChildren = append(midChildren, m.Box(m.Props{
						Key:   "settings-mid-empty",
						Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, L.PaneY),
					}, m.Text("Not connected to server.",
						m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
				} else if loadErr == "" {
					midChildren = append(midChildren, m.Box(m.Props{
						Key:   "settings-mid-empty",
						Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, L.PaneY),
					}, m.Text("No editable settings in this section.",
						m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
				}
			}
		} else {
			hasChanged := false
			for _, s := range secSettings {
				if s.GetChanged() {
					hasChanged = true
					break
				}
			}
			midScrolls := len(secSettings) > max(1, winH-8)
			focusSettingControl := func(s *configv1.Setting) {
				if s == nil || appHandle.SetFocus == nil {
					return
				}
				key := s.GetKey()
				if showNarrowSwitcher && narrowPane != "editor" {
					forceRefocusRef.Current = true
					queuePendingFocusKey(key)
					setNarrowPane("editor")
					return
				}
				if s.GetCustom() {
					appHandle.SetFocus("cfg-open-domain-" + key)
					return
				}
				if s.GetCoveredBy() != "" {
					appHandle.SetFocus("cfg-jump-owner-" + key)
					return
				}
				optsCount := len(s.GetOptions())
				if optsCount == 0 {
					optsCount = len(s.GetNames())
				}
				if key == activeKey {
					if !usePicker {
						optsCount = 0
					} else if len(activeOpts) > 0 {
						optsCount = len(activeOpts)
					}
				}
				if offline || s.GetLocked() != "" {
					if optsCount > pickerFilterThreshold {
						appHandle.SetFocus("cfg-opt-filter-" + key)
						return
					}
					if optsCount > 0 {
						appHandle.SetFocus("cfg-opt-list-" + key)
						return
					}
					if settingUsesDynamicOptions(s) && (key != activeKey || optLoading || optSettledKey != key || activeOptRetryPending) {
						queuePendingFocusKey(key)
						return
					}
					if s.GetKind() == configv1.Kind_KIND_TABLE {
						if key == activeKey && curTableEditOpen {
							appHandle.SetFocus("cfg-in-" + key)
						} else {
							appHandle.SetFocus("cfg-table-yaml-" + key)
						}
						return
					}
					if editorScrollsRef.Current {
						appHandle.SetFocus("settings-editor-scroll")
					}
					return
				}
				if s.GetKind() == configv1.Kind_KIND_TOGGLE {
					appHandle.SetFocus("cfg-bool-" + key)
					return
				}
				if optsCount > pickerFilterThreshold {
					appHandle.SetFocus("cfg-opt-filter-" + key)
					return
				}
				if optsCount > 0 {
					appHandle.SetFocus("cfg-opt-list-" + key)
					return
				}
				if settingUsesDynamicOptions(s) {
					if key != activeKey || optLoading || optSettledKey != key || activeOptRetryPending {
						queuePendingFocusKey(key)
						return
					}
					if curOptFromServer && (curOptResp == nil || !curOptResp.GetAllowCustom()) {
						if editorScrollsRef.Current {
							appHandle.SetFocus("settings-editor-scroll")
						}
						return
					}
				}
				switch s.GetKind() {
				case configv1.Kind_KIND_LIST:
					appHandle.SetFocus("cfg-list-add-" + key)
				case configv1.Kind_KIND_TABLE:
					if key == activeKey && curTableEditOpen {
						appHandle.SetFocus("cfg-in-" + key)
					} else {
						appHandle.SetFocus("cfg-table-yaml-" + key)
					}
				default:
					appHandle.SetFocus("cfg-in-" + key)
				}
			}
			midChildren = append(midChildren, m.Box(m.Props{
				Key:   "settings-mid-list",
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(1, 0, 1, 0),
				OnFocusCapture: func(*m.FocusEvent) {
					settingsListFocusedRef.Current = true
					secFilterFocusedRef.Current = false
					secListFocusedRef.Current = false
					setSettingsListFocused(true)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					setSettingsListFocused(false)
					if !anyUIModalOpen() {
						settingsListFocusedRef.Current = false
					}
				},
				// Move focus to the right editor pane strictly on Enter or Right, keeping single-click selection-only,
				// and allow Space to toggle unlocked boolean settings directly from the list.
				OnKeyDownCapture: func(ev *m.KeyEvent) {
					if !settingsListFocusedRef.Current || pendingConsent != nil || anyUIModalOpen() || ev.Mod != m.ModNone {
						return
					}
					if ev.Key == m.KeyLeft {
						ev.StopPropagation()
						ev.PreventDefault()
						if showNarrowSwitcher && (isSinglePane || narrowPane == "editor") {
							queuePendingFocusID(sectionsPaneFocusID())
							setNarrowPane("sections")
							return
						}
						pendingFocusKeyRef.Current = ""
						pendingFocusIDRef.Current = ""
						if appHandle.SetFocus != nil {
							appHandle.SetFocus(sectionsPaneFocusID())
						}
						return
					}
					if ev.Key == m.KeySpace {
						if sIdx < 0 || sIdx >= len(secSettings) {
							return
						}
						s := secSettings[sIdx]
						if s.GetKind() == configv1.Kind_KIND_TOGGLE && s.GetLocked() == "" && !s.GetCustom() && s.GetCoveredBy() == "" {
							ev.StopPropagation()
							ev.PreventDefault()
							if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
								return
							}
							key := s.GetKey()
							setSelectedKey(key)
							if p.app.Client() == nil {
								p.app.Notify("error", key, "Not connected to server.")
								return
							}
							if savingKeys[key] != "" {
								return
							}
							curBool := settingBoolValue(s)
							enc, _ := icebath.EncodeValue(!curBool)
							saveSetting(key, enc, "", "toggle", false, false, false)
						}
						return
					}
					if ev.Key != m.KeyEnter && ev.Key != m.KeyRight {
						return
					}
					if sIdx < 0 || sIdx >= len(secSettings) {
						return
					}
					ev.StopPropagation()
					ev.PreventDefault()
					s := secSettings[sIdx]
					setSelectedKey(s.GetKey())
					focusSettingControl(s)
				},
			}, m.VirtualList(m.VirtualListProps[*configv1.Setting]{
				ID:         "settings-list-" + selectedSec,
				Items:      secSettings,
				Selected:   &sIdx,
				ItemHeight: 1,
				ItemKey:    func(s *configv1.Setting) string { return s.GetKey() },
				Style:      m.NewStyle().WPct(100).HPct(100),
				OnSelect: func(_ int, s *configv1.Setting) {
					if s.GetKey() != selectedKey || s.GetKey() != activeKey {
						pendingFocusKeyRef.Current = ""
					}
					setSelectedKey(s.GetKey())
				},
				OnActivate: func(_ int, s *configv1.Setting) {
					setSelectedKey(s.GetKey())
					if showNarrowSwitcher && narrowPane != "editor" {
						forceRefocusRef.Current = true
						queuePendingFocusKey(s.GetKey())
						setNarrowPane("editor")
					}
				},
				RenderItem: func(s *configv1.Setting, _ int, selected, focused bool) m.Node {
					titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					valText := decodeDisplayValue(s)
					isEmptyVal := valText == "Default" || valText == "(unset)" || valText == "None"
					valSt := m.NewStyle().MaxWPct(60).Fixed().Truncate().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 1)
					if isEmptyVal {
						valSt = valSt.Italic()
					}
					if selected && focused {
						titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
						if isEmptyVal {
							valSt = valSt.FGColor(m.Mix(th.FGHighlightBG, th.FGHighlight, 0.72)).BGColor(th.FGHighlightBG)
						} else {
							valSt = valSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
						}
					} else if selected {
						titleSt = titleSt.FGColor(th.FG).BGColor(dimSelBG)
						valSt = valSt.FGColor(th.FG).BGColor(dimSelBG)
					}
					rowItems := make([]m.Node, 0, 4)
					if hasChanged {
						markText := " "
						markSt := m.NewStyle().W(2).Fixed().NoWrapText()
						if s.GetChanged() {
							markText = "·"
							markSt = markSt.FGColor(selectedAccentFG(th, th.Warning, selected))
						}
						if selected && focused {
							markSt = markSt.BGColor(th.FGHighlightBG)
						} else if selected {
							markSt = markSt.BGColor(dimSelBG)
						}
						rowItems = append(rowItems, m.Text(markText, markSt))
					}
					rowTitle := state.CleanText(cmp.Or(s.GetTitle(), s.GetKey()))
					if subTitle := settingsSubsectionTitle(secByKey, selectedSec, s); subTitle != "" {
						rowTitle = subTitle + " · " + rowTitle
					}
					rowItems = append(rowItems,
						m.Text(rowTitle, titleSt),
						m.Text(valText, valSt),
					)
					if isSinglePane {
						chevSt := m.NewStyle().Fixed().NoWrapText().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 1)
						if selected && focused {
							chevSt = chevSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
						} else if selected {
							chevSt = chevSt.FGColor(th.FGSecondaryHover).BGColor(dimSelBG)
						}
						rowItems = append(rowItems, m.Text("›", chevSt))
					}
					content := m.HStack(rowItems...).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
					rightPad := max(0, L.PaneX-1)
					if midScrolls {
						rightPad = L.ScrollGap
					}
					return listRowFocus(L, th, selected, focused, rightPad, content)
				},
			}).Key("settings-list-"+selectedSec)))
		}

		settingsList := m.Box(m.Props{
			Style: listColStyle,
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if pendingConsent != nil || anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
					return
				}
				if isSinglePane || (showNarrowSwitcher && narrowPane == "editor") {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				pendingFocusKeyRef.Current = ""
				pendingFocusIDRef.Current = ""
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(sectionsPaneFocusID())
				}
			},
		}, midChildren...)

		editorHeaderTitle := "Setting Details"
		var editorHeaderRight m.Node
		var editorNodes []m.Node
		outerPadY := max(1, L.PaneY) * 2
		editorContentH := outerPadY + 1
		if activeSetting != nil {
			s := activeSetting
			key := s.GetKey()
			editorHeaderTitle = cmp.Or(state.CleanText(s.GetTitle()), key)
			if subTitle := settingsSubsectionTitle(secByKey, selectedSec, s); subTitle != "" {
				editorHeaderTitle = subTitle + " · " + editorHeaderTitle
			}
			coveredBy := strings.TrimSpace(s.GetCoveredBy())
			var ownerSetting *configv1.Setting
			ownerTitle := coveredBy
			ownerTargetSec := ""
			if coveredBy != "" && listResp != nil {
				for _, cand := range listResp.GetSettings() {
					if cand.GetKey() == coveredBy {
						ownerTitle = cmp.Or(state.CleanText(cand.GetTitle()), coveredBy)
						targetSec := settingsSettingArea(secByKey, cand)
						if !cand.GetInternal() && cand.GetEntryOf() == "" && targetSec != "" {
							ownerSetting = cand
							ownerTargetSec = targetSec
						}
						break
					}
				}
			}
			disabled := offline || s.GetLocked() != "" || coveredBy != ""
			keySavingAction := savingKeys[key]
			keySaving := keySavingAction != ""
			hasReset := !s.GetCustom() && coveredBy == "" && s.GetChanged() && s.GetLocked() == ""
			kindLabel := settingKindLabel(s.GetKind())
			if usePicker {
				kindLabel = "Picker"
			}
			if offline {
				editorHeaderRight = statusTag(th, "Disconnected", th.FGSecondary)
			} else {
				editorHeaderRight = statusTag(th, kindLabel, th.FGSecondary)
			}

			unitTag := ""
			if s.GetKind() == configv1.Kind_KIND_NUMBER || s.GetKind() == configv1.Kind_KIND_DURATION {
				unitTag = s.GetInputTag()
			}

			curEditBuf := editBuf
			if editBufKey != key {
				curEditBuf = decodeEditValue(s)
			}
			onEditBufChange := func(v string) {
				if disabled || keySaving {
					return
				}
				setEditDraft(key, v)
			}
			dirty := (s.GetSecret() && curEditBuf != "") || (!s.GetSecret() && curEditBuf != decodeEditValue(s))

			submitEdited := func(raw string) {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				if disabled || keySaving || s.GetCustom() {
					return
				}
				if s.GetSecret() && raw == "" {
					return
				}
				if !s.GetSecret() && raw == decodeEditValue(s) {
					return
				}
				enc, err := encodeEditValue(s, raw)
				if err != nil {
					setKeyValErr(key, err.Error())
					return
				}
				saveSetting(key, enc, unitTag, "save", false, s.GetSecret(), false)
			}

			// Compact 1-2 line header metadata so wide-short terminals keep the picker above the fold.
			var topBlock []m.Node
			topBlockH := 0
			if isSinglePane {
				topBlock = append(topBlock, m.Text(editorHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(editorHeaderTitle, editorContentW)
			}
			hasDesc := false
			desc := rewriteSlashFindingText(s.GetDescription(), nil)
			help := rewriteSlashFindingText(s.GetHelp(), nil)
			if desc != "" {
				topBlock = append(topBlock, m.Text(desc, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(desc, editorContentW)
				hasDesc = true
			}
			if help != "" && !strings.EqualFold(strings.TrimSpace(help), strings.TrimSpace(desc)) {
				topBlock = append(topBlock, m.Text(help, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(help, editorContentW)
				hasDesc = true
			}

			metaPair := func(widths *[]int, label, value string, labelFG m.Color, valSt m.Style) m.Node {
				if !labelFG.IsSet() {
					labelFG = th.FGSecondary
				}
				*widths = append(*widths, m.StringWidth(label)+1+m.StringWidth(value))
				return m.HStack(
					m.Text(label, m.NewStyle().FGColor(labelFG).NoWrapText().Fixed()),
					m.Text(value, valSt.MinW(0).Truncate()),
				).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).MaxWPct(100).MinW(0).Clip())
			}

			curVal := decodeDisplayValue(s)
			curDefault := curVal == "Default"
			curUnset := curVal == "(unset)" || curVal == "None"
			defVal := ""
			if !s.GetSecret() {
				defVal = decodeDefaultDisplay(s)
			}
			defEmpty := defVal == "" || defVal == "(empty)" || defVal == "None"

			metaLine1 := make([]m.Node, 0, 3)
			metaLine1Widths := make([]int, 0, 3)
			if curDefault || curUnset {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Current:", curVal, th.FGSecondary, m.NewStyle().FGColor(th.FGSecondary).Italic()))
			} else {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Current:", curVal, th.FGSecondary, m.NewStyle().FGColor(th.FG)))
			}
			if !s.GetSecret() && defVal != "" && !(curDefault && defEmpty) && defVal != curVal {
				defSt := m.NewStyle().FGColor(th.FG)
				if defEmpty {
					defSt = m.NewStyle().FGColor(th.FGSecondary).Italic()
				}
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Default:", defVal, th.FGSecondary, defSt))
			}
			if s.GetSource() == configv1.Source_SOURCE_ENVIRONMENT && s.GetVariable() != "" {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Source:", s.GetVariable(), th.FGSecondary, m.NewStyle().FGColor(th.Primary)))
			} else if s.GetSource() == configv1.Source_SOURCE_MANAGED {
				metaLine1 = append(metaLine1, metaPair(&metaLine1Widths, "Source:", "Managed", th.FGSecondary, m.NewStyle().FGColor(th.Warning)))
			}

			metaParts2 := []string{key}
			if env := s.GetEnv(); len(env) > 0 {
				metaParts2 = append(metaParts2, strings.Join(env, ", "))
			}
			if b := state.CleanText(s.GetBounds()); b != "" {
				if s.GetKind() == configv1.Kind_KIND_NUMBER || s.GetKind() == configv1.Kind_KIND_DURATION {
					metaParts2 = append(metaParts2, "Range: "+b)
				} else {
					metaParts2 = append(metaParts2, b)
				}
			}
			if cb := state.CleanText(s.GetCoveredBy()); cb != "" {
				metaParts2 = append(metaParts2, "Set by: "+cb)
			}
			metaLine2Text := strings.Join(metaParts2, " · ")

			metaBlockSt := m.NewStyle().WPct(100)
			if hasDesc {
				metaBlockSt = metaBlockSt.PadTRBL(1, 0, 0, 0)
				topBlockH++
			}
			topBlock = append(topBlock,
				m.VStack(
					m.HStack(metaLine1...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapCol, 0).WrapItems().Align(m.AlignCenter)),
					m.Text(metaLine2Text, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				).Gap(0).Style(metaBlockSt),
			)
			topBlockH += settingsWrapRowLines(metaLine1Widths, L.GapCol, editorContentW)
			topBlockH += settingsWrappedLines(metaLine2Text, editorContentW)
			if offline {
				offMsg := "Not connected to server."
				topBlock = append(topBlock, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(offMsg, editorContentW)
			}
			if locked := rewriteSlashFindingText(s.GetLocked(), nil); locked != "" {
				topBlock = append(topBlock, m.HStack(
					m.Text("Locked:", m.NewStyle().FGColor(th.Warning).NoWrapText().Fixed()),
					m.Text(locked, m.NewStyle().FGColor(th.Warning).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
				topBlockH += settingsWrappedLines(locked, max(1, editorContentW-m.StringWidth("Locked:")-1))
			}
			if valErrState.msg != "" && valErrState.key == key {
				topBlock = append(topBlock, m.Text(valErrState.msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				topBlockH += settingsWrappedLines(valErrState.msg, editorContentW)
			}
			if !usePicker && curOptResp != nil && !(curOptFromServer && !curOptResp.GetAllowCustom() && s.GetPicks() != "") {
				if note := rewriteSlashFindingText(curOptResp.GetNote(), nil); note != "" {
					topBlock = append(topBlock, m.Text(note, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
					topBlockH += settingsWrappedLines(note, editorContentW)
				}
			}

			// Build the setting editor control based on custom flag, kind, and server options.
			var control m.Node
			controlH := 1
			switch {
			case s.GetCustom():
				dom := s.GetDomain()
				target := cmp.Or(dom.GetDomain(), s.GetSection())
				domainLabel := cmp.Or(state.CleanText(dom.GetLabel()), state.CleanText(dom.GetDomain()), activeSectionTitle, "Settings")
				customMsg := fmt.Sprintf("Managed through %s. Open the dedicated view to make changes.", domainLabel)
				customBtnLabel := "Open in " + domainLabel
				switch strings.ToLower(strings.TrimSpace(dom.GetDomain())) {
				case "agent.aliases", "agent.quick_commands", "agent.personalities":
					svcShort := "AgentService"
					if svc := state.CleanText(dom.GetService()); svc != "" {
						if idx := strings.LastIndexByte(svc, '.'); idx >= 0 && idx+1 < len(svc) {
							svcShort = svc[idx+1:]
						} else {
							svcShort = svc
						}
					}
					if rpcs := dom.GetRpcs(); len(rpcs) > 0 {
						customMsg = fmt.Sprintf("Managed via %s RPCs (%s). Open in RPC Explorer to make changes.", svcShort, strings.Join(rpcs, ", "))
					} else {
						customMsg = fmt.Sprintf("Managed via %s RPCs. Open in RPC Explorer to make changes.", svcShort)
					}
					customBtnLabel = "Open in RPC Explorer"
				}
				customRows := []m.Node{
					m.Text(customMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
					m.HStack(
						uiBtn("cfg-open-domain-"+key, customBtnLabel, m.ButtonSolid, m.RolePrimary, false, func() {
							if p.openView != nil {
								p.openView(target)
							}
						}),
					).Gap(L.GapInline),
				}
				control = m.VStack(customRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
				controlH = settingsWrappedLines(customMsg, editorContentW) + L.GapBlock + 1

			case coveredBy != "":
				coveredMsg := fmt.Sprintf("Set automatically by %s. Edit that setting to change this value.", ownerTitle)
				ownerKey := coveredBy
				control = m.VStack(
					m.Text(coveredMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
					m.HStack(
						uiBtn("cfg-jump-owner-"+key, "Jump to "+ownerTitle, m.ButtonSolid, m.RolePrimary, false, func() {
							if ownerSetting == nil || ownerTargetSec == "" {
								p.app.Notify("info", "Settings", ownerTitle+" is not editable here.")
								return
							}
							setSecFilter("")
							setSelectedSec(ownerTargetSec)
							setSelectedKey(ownerKey)
							if narrowTwoPane {
								setNarrowPane("editor")
							}
							queuePendingFocusKey(ownerKey)
							forceRefocusRef.Current = true
						}),
					).Gap(L.GapInline),
				).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
				controlH = settingsWrappedLines(coveredMsg, editorContentW) + L.GapBlock + 1

			case s.GetKind() == configv1.Kind_KIND_TOGGLE:
				checked := settingBoolValue(s)
				swLabel := "Off"
				if checked {
					swLabel = "On"
				}
				control = m.Box(m.Props{
					Style: m.NewStyle().WPct(100).Col(),
					OnFocusCapture: func(*m.FocusEvent) {
						setBoolControlFocused(true)
					},
					OnBlurCapture: func(*m.FocusEvent) {
						setBoolControlFocused(false)
					},
				}, uiSwitchBusy("cfg-bool-"+key, checked, disabled, keySaving, swLabel, func(v bool) {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					enc, _ := icebath.EncodeValue(v)
					saveSetting(key, enc, "", "toggle", false, false, false)
				}))
				controlH = 1

			case usePicker:
				isMulti := (curOptResp != nil && curOptResp.GetMulti()) || s.GetKind() == configv1.Kind_KIND_LIST || s.GetPicker().GetMulti()
				allowCustom := allowCustomOpt
				optNote := ""
				if curOptResp != nil {
					optNote = rewriteSlashFindingText(curOptResp.GetNote(), nil)
				}

				curListVals := icebath.ValueList(effectiveRawSettingValue(s))
				curScalarVal := cmp.Or(decodeSettingYAML(s.GetValue()), decodeSettingYAML(s.GetDefaultValue()))

				isOptionCurrent := func(o *configv1.Option) bool {
					if optRespFresh {
						return o.GetCurrent()
					}
					if isMulti {
						return (!curOptFromServer && o.GetCurrent()) || slices.Contains(curListVals, o.GetValue())
					}
					return (!curOptFromServer && o.GetCurrent()) || o.GetValue() == curScalarVal
				}

				setCurOptFilter := func(v string) {
					setOptFilter(v)
					setOptFilterKey(key)
				}
				setCurOptSelIdx := func(i int) {
					updateOptState(func(prev cfgOptState) cfgOptState {
						prev.selIdx = i
						prev.selIdxKey = key
						return prev
					})
				}
				setCurListAddBuf := func(v string) {
					if disabled || keySaving {
						return
					}
					setListAddDraft(key, v)
				}

				filteredRows := activePickerRows
				curOptIdx := curOptSelIdx
				if len(filteredRows) == 0 {
					curOptIdx = -1
				} else if curOptIdx < 0 {
					curOptIdx = 0
				} else if curOptIdx >= len(filteredRows) {
					curOptIdx = len(filteredRows) - 1
				}

				activateOption := func(opt *configv1.Option) {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if opt == nil || keySaving || opt.GetUnavailable() {
						return
					}
					if p.app.Client() == nil {
						p.app.Notify("error", key, "Not connected to server.")
						return
					}
					if disabled {
						return
					}
					editorFocusedRef.Current.Store(true)
					if isMulti {
						val := opt.GetValue()
						var next []string
						if slices.Contains(curListVals, val) {
							next = slices.DeleteFunc(slices.Clone(curListVals), func(x string) bool { return x == val })
						} else {
							next = append(slices.Clone(curListVals), val)
						}
						enc, err := icebath.EncodeValue(next)
						if err != nil {
							setKeyValErr(key, err.Error())
							return
						}
						if len(opt.GetSets()) > 0 {
							kvs := buildOptionSetAll(key, enc, "", opt.GetSets())
							saveAllSettings(key, "apply", kvs, false)
							return
						}
						saveSetting(key, enc, "", "apply", false, false, false)
						return
					}
					enc, err := encodeEditValue(s, opt.GetValue())
					if err != nil {
						setKeyValErr(key, err.Error())
						return
					}
					if len(opt.GetSets()) > 0 {
						kvs := buildOptionSetAll(key, enc, "", opt.GetSets())
						saveAllSettings(key, "apply", kvs, false)
						return
					}
					saveSetting(key, enc, "", "apply", false, false, false)
				}

				hasFilter := len(activeOpts) > pickerFilterThreshold
				hasCustom := allowCustom && !disabled
				applyLabel := "Apply"
				if isMulti {
					applyLabel = "Toggle"
				}
				applyBtnW := m.StringWidth(applyLabel) + 4
				if keySavingAction == "apply" {
					applyBtnW += 2
				}
				showOptCount := editorContentW >= 34
				stackOptFilter := editorContentW < 34
				filterRowH := 1
				if hasFilter {
					if stackOptFilter {
						trailingWidths := make([]int, 0, 3)
						trailingWidths = append(trailingWidths, m.StringWidth(fmt.Sprintf("%d/%d", len(filteredRows), len(activeOpts))))
						if curOptFilter != "" {
							trailingWidths = append(trailingWidths, m.StringWidth("Clear"))
						}
						trailingWidths = append(trailingWidths, applyBtnW)
						trailingLines := settingsWrapRowLines(trailingWidths, L.GapInline, editorContentW)
						filterRowH = 1 + L.GapBlock + trailingLines + max(0, trailingLines-1)*L.GapWrapY
					} else {
						filterWidths := []int{16}
						if showOptCount {
							filterWidths = append(filterWidths, m.StringWidth(fmt.Sprintf("%d/%d", len(filteredRows), len(activeOpts))))
						}
						if curOptFilter != "" {
							filterWidths = append(filterWidths, m.StringWidth("Clear"))
						}
						filterWidths = append(filterWidths, applyBtnW)
						filterLines := settingsWrapRowLines(filterWidths, L.GapInline, editorContentW)
						filterRowH = filterLines + max(0, filterLines-1)*L.GapWrapY
					}
				}
				customRowH := 1
				if stackSave {
					customRowH = 2 + L.GapBlock
				}
				optNoteLines := settingsWrappedLines(optNote, editorContentW)
				// Base 14 accounts for app/pane chrome (6), outer vertical padding (2),
				// divider with gaps (3), and 1-line help plus 2 metadata lines (3).
				pickerOverhead := topBlockH - 3
				if optNote != "" {
					pickerOverhead += optNoteLines + L.GapBlock
				}
				if hasFilter {
					pickerOverhead += filterRowH + L.GapBlock
				}
				if hasCustom {
					pickerOverhead += customRowH + L.GapBlock
				}
				if hasReset {
					pickerOverhead += 1 + L.GapBlock
				}
				pickerMaxH := max(4, min(12, winH-14-pickerOverhead))
				pickerH := min(max(1, len(filteredRows)), pickerMaxH)
				pickerScrolls := len(filteredRows) > pickerH
				optRightPad := 0
				scrollW := 0
				if pickerScrolls {
					optRightPad = L.ScrollGap
					scrollW = 1
				}

				hasCurrentOpt := false
				pickerTitleColW := 0
				for _, r := range filteredRows {
					if isOptionCurrent(r.opt) {
						hasCurrentOpt = true
					}
					if r.detail != "" {
						if w := m.StringWidth(r.title); w > pickerTitleColW {
							pickerTitleColW = w
						}
					}
				}
				showMark := isMulti || hasCurrentOpt
				rowAvailW := max(20, editorW-L.PaneX*2-optRightPad-scrollW-4)
				maxTitleCap := max(12, min(38, rowAvailW*55/100))
				if pickerTitleColW > maxTitleCap {
					pickerTitleColW = maxTitleCap
				}

				var selectedOpt *configv1.Option
				if curOptIdx >= 0 && curOptIdx < len(filteredRows) {
					selectedOpt = filteredRows[curOptIdx].opt
				}

				pickerParts := make([]m.Node, 0, 4)
				if optNote != "" {
					pickerParts = append(pickerParts, m.Text(optNote, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("cfg-opt-note"))
				}
				if len(activeOpts) > pickerFilterThreshold {
					handleFilterKey := func(ev *m.KeyEvent) {
						switch {
						case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
							if curOptFilter != "" {
								ev.StopPropagation()
								ev.PreventDefault()
								setCurOptFilter("")
								setCurOptSelIdx(0)
							}
						case ev.Key == m.KeyUp && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setCurOptSelIdx(max(0, curOptIdx-1))
							}
						case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setCurOptSelIdx(min(len(filteredRows)-1, curOptIdx+1))
							}
						case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setCurOptSelIdx(max(0, curOptIdx-pickerH))
							}
						case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if len(filteredRows) > 0 {
								setCurOptSelIdx(min(len(filteredRows)-1, curOptIdx+pickerH))
							}
						}
					}
					applyDisabled := disabled || keySaving || selectedOpt == nil || selectedOpt.GetUnavailable()
					filterInputWrapStyle := m.NewStyle().Grow(1).MinW(16)
					if stackOptFilter {
						filterInputWrapStyle = m.NewStyle().WPct(100)
					}
					filterInputBox := m.Box(m.Props{
						Key:            "cfg-opt-filter-wrap",
						Style:          filterInputWrapStyle,
						OnFocusCapture: func(*m.FocusEvent) { setOptFilterFocused(true) },
						OnBlurCapture:  func(*m.FocusEvent) { setOptFilterFocused(false) },
					}, m.Input(m.InputProps{
						ID:          "cfg-opt-filter-" + key,
						Value:       &curOptFilter,
						Placeholder: "Filter options…",
						Rounded:     m.RadiusNone,
						OnChange: func(v string) {
							setCurOptFilter(v)
							setCurOptSelIdx(0)
						},
						OnSubmit: func(string) {
							if selectedOpt != nil {
								activateOption(selectedOpt)
							}
						},
						OnKeyDown: handleFilterKey,
						Style:     formInputStyle(th).WPct(100),
					}))
					var filterTrailing []m.Node
					if showOptCount || stackOptFilter {
						filterTrailing = append(filterTrailing, m.Text(fmt.Sprintf("%d/%d", len(filteredRows), len(activeOpts)),
							m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()).Key("cfg-opt-count"))
					}
					if curOptFilter != "" {
						filterTrailing = append(filterTrailing, keyedNode("cfg-opt-clear", uiBtn("cfg-opt-filter-clear-"+key, "Clear", m.ButtonText, m.RoleDefault, false, func() {
							setCurOptFilter("")
							setCurOptSelIdx(0)
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("cfg-opt-filter-" + key)
							}
						})))
					}
					applyVariant := m.ButtonFlat
					applyRole := m.RoleDefault
					if optFilterFocused || optListFocused {
						applyVariant = m.ButtonSolid
						applyRole = m.RolePrimary
					}
					filterTrailing = append(filterTrailing, keyedNode("cfg-opt-apply", uiBtnLoading("cfg-opt-apply-"+key, applyLabel, applyVariant, applyRole, applyDisabled, keySavingAction == "apply", func() {
						activateOption(selectedOpt)
					})))
					if stackOptFilter {
						pickerParts = append(pickerParts, m.VStack(
							filterInputBox,
							m.HStack(filterTrailing...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Justify(m.JustifyEnd).GapXY(L.GapInline, L.GapWrapY).WrapItems()).Key("cfg-opt-trailing"),
						).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("cfg-opt-filter-row"))
					} else {
						filterRowParts := append([]m.Node{filterInputBox}, filterTrailing...)
						pickerParts = append(pickerParts, m.HStack(filterRowParts...).Gap(0).Style(
							m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, L.GapWrapY).WrapItems(),
						).Key("cfg-opt-filter-row"))
					}
				}

				if len(filteredRows) == 0 {
					pickerParts = append(pickerParts, m.Text("No matching options.",
						m.NewStyle().FGColor(th.FGSecondary).Italic()).Key("cfg-opt-empty"))
				} else {
					optListNode := m.VirtualList(m.VirtualListProps[pickerRow]{
						ID:         "cfg-opt-list-" + key,
						Items:      filteredRows,
						Selected:   &curOptIdx,
						ItemHeight: 1,
						ItemKey:    func(r pickerRow) string { return r.key },
						Style:      m.NewStyle().WPct(100).HPct(100),
						OnSelect:   func(idx int, _ pickerRow) { setCurOptSelIdx(idx) },
						OnActivate: func(_ int, r pickerRow) { activateOption(r.opt) },
						RenderItem: func(r pickerRow, _ int, selected, focused bool) m.Node {
							pickerFocused := focused || (hasFilter && optFilterFocused)
							o := r.opt
							unavail := o.GetUnavailable()
							isCur := isOptionCurrent(o)
							markText := " "
							markSt := m.NewStyle().W(2).Fixed().NoWrapText()
							if isMulti {
								if isCur {
									markText = "✓"
									markSt = markSt.FGColor(th.Primary).Bold()
								} else {
									markText = "◦"
									markSt = markSt.FGColor(th.FGSecondary)
								}
							} else if isCur {
								markText = "●"
								markSt = markSt.FGColor(th.Primary).Bold()
							}
							badge := state.CleanText(o.GetBadge())
							if unavail && badge == "" {
								badge = "Unavailable"
							}
							titleSt := m.NewStyle().NoWrapText().Truncate()
							detailSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate().PadTRBL(0, 0, 0, L.GapCol)
							badgeSt := m.NewStyle().Fixed().NoWrapText().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, L.GapInline)
							if unavail {
								markSt = markSt.FGColor(th.FGDisabled)
								titleSt = titleSt.FGColor(th.FGDisabled)
								detailSt = detailSt.FGColor(th.FGDisabled)
								badgeSt = badgeSt.FGColor(th.FGDisabled)
								if selected && pickerFocused {
									markSt = markSt.BGColor(th.FGHighlightBG)
									titleSt = titleSt.BGColor(th.FGHighlightBG)
									detailSt = detailSt.BGColor(th.FGHighlightBG)
									badgeSt = badgeSt.BGColor(th.FGHighlightBG)
								} else if selected {
									markSt = markSt.BGColor(dimSelBG)
									titleSt = titleSt.BGColor(dimSelBG)
									detailSt = detailSt.BGColor(dimSelBG)
									badgeSt = badgeSt.BGColor(dimSelBG)
								}
							} else if selected && pickerFocused {
								if isCur {
									markSt = markSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
								} else {
									markSt = markSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
								}
								titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
								detailSt = detailSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
								badgeSt = badgeSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
							} else if selected {
								if isCur {
									selPrimary := selectedAccentFG(th, th.Primary, true)
									markSt = markSt.FGColor(selPrimary).BGColor(dimSelBG).Bold()
									badgeSt = badgeSt.FGColor(selPrimary).BGColor(dimSelBG)
								} else {
									markSt = markSt.FGColor(th.FGSecondaryHover).BGColor(dimSelBG)
									badgeSt = badgeSt.FGColor(th.FGSecondaryHover).BGColor(dimSelBG)
								}
								titleSt = titleSt.FGColor(th.FG).BGColor(dimSelBG)
								detailSt = detailSt.FGColor(th.FGSecondaryHover).BGColor(dimSelBG)
							} else if isCur {
								titleSt = titleSt.FGColor(th.FGHighlight).Bold()
								badgeSt = badgeSt.FGColor(th.Primary).Bold()
							}
							parts := make([]m.Node, 0, 4)
							if showMark {
								parts = append(parts, m.Text(markText, markSt))
							}
							if r.detail != "" && pickerTitleColW > 0 {
								parts = append(parts,
									m.Text(r.title, titleSt.W(pickerTitleColW).Fixed()),
									m.Text(r.detail, detailSt),
								)
							} else if r.detail != "" {
								parts = append(parts,
									m.Text(r.title, titleSt.MaxWPct(55).Fixed()),
									m.Text(r.detail, detailSt),
								)
							} else {
								parts = append(parts, m.Text(r.title, titleSt.Grow(1).MinW(0)))
							}
							if badge != "" {
								parts = append(parts, m.Text(badge, badgeSt))
							}
							rowContent := m.HStack(parts...).Gap(0).Style(
								m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
							)
							return listRowFocusPad(L, th, selected, pickerFocused, 0, optRightPad, rowContent)
						},
					}).Key("cfg-opt-list-" + key + "\x00" + strings.ToLower(strings.TrimSpace(curOptFilter)))
					optListWrap := m.Box(m.Props{
						Key:   "cfg-opt-list-wrap",
						Style: m.NewStyle().WPct(100).H(pickerH).Fixed(),
						OnFocusCapture: func(*m.FocusEvent) {
							optListFocusedRef.Current = true
							setOptListFocused(true)
						},
						OnBlurCapture: func(*m.FocusEvent) {
							optListFocusedRef.Current = false
							setOptListFocused(false)
						},
						OnKeyDownCapture: func(ev *m.KeyEvent) {
							if isMulti && optListFocusedRef.Current && ev.Key == m.KeySpace && ev.Mod == m.ModNone && curOptIdx >= 0 && curOptIdx < len(filteredRows) {
								ev.StopPropagation()
								ev.PreventDefault()
								activateOption(filteredRows[curOptIdx].opt)
							}
						},
					}, optListNode)
					pickerParts = append(pickerParts, optListWrap)
				}

				if allowCustom && !disabled {
					if isMulti {
						addCustomMulti := func(raw string) {
							if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
								return
							}
							item := strings.TrimSpace(raw)
							if item == "" || disabled || keySaving {
								return
							}
							next := slices.Clone(curListVals)
							if !slices.Contains(next, item) {
								next = append(next, item)
							}
							enc, err := icebath.EncodeValue(next)
							if err != nil {
								setKeyValErr(key, err.Error())
								return
							}
							saveSetting(key, enc, "", "add", false, false, true)
						}
						hasAdd := strings.TrimSpace(curListAddBuf) != ""
						addVariant := m.ButtonFlat
						addRole := m.RoleDefault
						if hasAdd || keySavingAction == "add" {
							addVariant = m.ButtonSolid
							addRole = m.RolePrimary
						}
						customMultiWrapSt := m.NewStyle().Grow(1).MinW(0)
						if stackSave {
							customMultiWrapSt = m.NewStyle().WPct(100)
						}
						customMultiIn := m.Box(m.Props{
							Style:          customMultiWrapSt,
							OnFocusCapture: func(*m.FocusEvent) { setEditorInputFocused(true) },
							OnBlurCapture:  func(*m.FocusEvent) { setEditorInputFocused(false) },
						}, m.Input(m.InputProps{
							ID:          "cfg-custom-" + key,
							Value:       &curListAddBuf,
							Placeholder: "Add custom value…",
							ReadOnly:    disabled || keySaving,
							Disabled:    disabled,
							Rounded:     m.RadiusNone,
							OnChange:    setCurListAddBuf,
							OnSubmit:    addCustomMulti,
							Style:       formInputStyle(th).WPct(100),
						}))
						customMultiBtn := uiBtnLoading("cfg-custom-add-"+key, "Add", addVariant, addRole, disabled || keySaving || !hasAdd, keySavingAction == "add", func() {
							addCustomMulti(curListAddBuf)
						})
						if stackSave {
							pickerParts = append(pickerParts, m.VStack(
								customMultiIn,
								m.HStack(customMultiBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
							).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("cfg-opt-custom-row"))
						} else {
							pickerParts = append(pickerParts, m.HStack(customMultiIn, customMultiBtn).Gap(L.GapInline).Style(
								m.NewStyle().WPct(100).Align(m.AlignCenter),
							).Key("cfg-opt-custom-row"))
						}
					} else {
						saveVariant := m.ButtonFlat
						saveRole := m.RoleDefault
						if dirty {
							saveVariant = m.ButtonSolid
							saveRole = m.RolePrimary
						}
						customInWrapSt := m.NewStyle().Grow(1).MinW(0)
						if stackSave {
							customInWrapSt = m.NewStyle().WPct(100)
						}
						customInput := m.Box(m.Props{
							Style:          customInWrapSt,
							OnFocusCapture: func(*m.FocusEvent) { setEditorInputFocused(true) },
							OnBlurCapture:  func(*m.FocusEvent) { setEditorInputFocused(false) },
						}, m.Input(m.InputProps{
							ID:          "cfg-custom-" + key,
							Value:       &curEditBuf,
							Placeholder: "Custom value…",
							ReadOnly:    disabled || keySaving,
							Disabled:    disabled,
							Rounded:     m.RadiusNone,
							OnChange:    onEditBufChange,
							OnSubmit:    submitEdited,
							Style:       formInputStyle(th).WPct(100),
						}))
						saveBtn := uiBtnLoading("cfg-save-"+key, "Save", saveVariant, saveRole, disabled || keySaving || !dirty, keySavingAction == "save", func() {
							submitEdited(curEditBuf)
						})
						if stackSave {
							pickerParts = append(pickerParts, m.VStack(
								customInput,
								m.HStack(saveBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
							).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("cfg-opt-custom-row"))
						} else {
							pickerParts = append(pickerParts, m.HStack(customInput, saveBtn).Gap(L.GapInline).Style(
								m.NewStyle().WPct(100).Align(m.AlignCenter),
							).Key("cfg-opt-custom-row"))
						}
					}
				}

				pickerGap := L.GapBlock
				control = m.VStack(pickerParts...).Gap(pickerGap).Style(m.NewStyle().WPct(100))
				controlH = 1
				if len(filteredRows) > 0 {
					controlH = pickerH
				}
				if optNote != "" {
					controlH += optNoteLines + pickerGap
				}
				if hasFilter {
					controlH += filterRowH + pickerGap
				}
				if hasCustom {
					controlH += customRowH + pickerGap
				}

			case activePendingPicks:
				control = m.Spinner(m.SpinnerProps{Label: "Loading options…"})
				controlH = 1

			case curOptFromServer && curOptResp != nil && !curOptResp.GetAllowCustom() && s.GetPicks() != "":
				emptyNote := rewriteSlashFindingText(curOptResp.GetNote(), nil)
				if emptyNote == "" {
					emptyNote = "No options currently available."
				}
				control = m.Text(emptyNote, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
				controlH = settingsWrappedLines(emptyNote, editorContentW)

			case s.GetKind() == configv1.Kind_KIND_LIST:
				cfgListScrollID = "cfg-list-scroll-" + key
				items, scalarOnly := decodeListItems(effectiveRawSettingValue(s))
				scalarOnly = scalarOnly && s.GetEntry() == nil
				setCurListAddBuf := func(v string) {
					if disabled || keySaving {
						return
					}
					setListAddDraft(key, v)
				}

				removeAt := func(rmIdx int) {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if disabled || keySaving || rmIdx < 0 || rmIdx >= len(items) {
						return
					}
					next := make([]any, 0, len(items)-1)
					for i, item := range items {
						if i != rmIdx {
							next = append(next, item)
						}
					}
					enc, err := icebath.EncodeValue(next)
					if err != nil {
						setKeyValErr(key, err.Error())
						return
					}
					saveSetting(key, enc, "", "rm:"+strconv.Itoa(rmIdx), false, false, false)
				}

				addListItem := func(raw string) {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					trimmed := strings.TrimSpace(raw)
					if disabled || keySaving || trimmed == "" {
						return
					}
					var nextElem any = trimmed
					if !scalarOnly {
						if parsed, err := icebath.DecodeValue(trimmed); err == nil && parsed != nil {
							nextElem = parsed
						}
					}
					next := append(slices.Clone(items), nextElem)
					enc, err := icebath.EncodeValue(next)
					if err != nil {
						setKeyValErr(key, err.Error())
						return
					}
					saveSetting(key, enc, "", "add", false, false, true)
				}

				listParts := make([]m.Node, 0, 3)
				listBodyH := 1
				if len(items) == 0 {
					listParts = append(listParts, m.Text("No items configured.",
						m.NewStyle().FGColor(th.FGSecondary).Italic()).Key("cfg-list-empty"))
				} else {
					itemRows := make([]m.Node, 0, len(items))
					for i, elem := range items {
						idx := i
						rmAction := "rm:" + strconv.Itoa(idx)
						label := formatListItem(elem)
						itemRows = append(itemRows, m.HStack(
							m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed()),
							m.Text(label, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
							uiBtnLoading("cfg-list-rm-"+key+"-"+strconv.Itoa(idx), "Remove", m.ButtonText, m.RoleDanger, disabled || keySaving, keySavingAction == rmAction, func() {
								removeAt(idx)
							}),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("cfg-li-%d-%s", idx, label)))
					}
					maxListH := max(3, min(8, winH-17))
					listBodyH = min(len(itemRows), maxListH)
					listScrolls := len(itemRows) > maxListH
					cfgListScrolls = listScrolls
					listInnerSt := m.NewStyle().WPct(100)
					if listScrolls {
						listInnerSt = listInnerSt.PadTRBL(0, L.ScrollGap, 0, 0)
					}
					listParts = append(listParts, m.ScrollView(m.ScrollViewProps{
						ID:        focusableID(cfgListScrollID, listScrolls),
						Focusable: listScrolls,
						Style:     m.NewStyle().WPct(100).H(listBodyH).Fixed(),
					}, m.VStack(itemRows...).Gap(0).Style(listInnerSt)).Key("cfg-list-items-"+key))
				}

				hasAdd := strings.TrimSpace(curListAddBuf) != ""
				addVariant := m.ButtonFlat
				addRole := m.RoleDefault
				if hasAdd || keySavingAction == "add" {
					addVariant = m.ButtonSolid
					addRole = m.RolePrimary
				}
				addInWrapSt := m.NewStyle().Grow(1).MinW(0)
				if stackSave {
					addInWrapSt = m.NewStyle().WPct(100)
				}
				addInput := m.Box(m.Props{
					Style:          addInWrapSt,
					OnFocusCapture: func(*m.FocusEvent) { setEditorInputFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setEditorInputFocused(false) },
				}, m.Input(m.InputProps{
					ID:          "cfg-list-add-" + key,
					Value:       &curListAddBuf,
					Placeholder: "Add item…",
					ReadOnly:    disabled || keySaving,
					Disabled:    disabled,
					Rounded:     m.RadiusNone,
					OnChange:    setCurListAddBuf,
					OnSubmit:    addListItem,
					Style:       formInputStyle(th).WPct(100),
				}))
				addBtn := uiBtnLoading("cfg-list-add-btn-"+key, "Add", addVariant, addRole, disabled || keySaving || !hasAdd, keySavingAction == "add", func() {
					addListItem(curListAddBuf)
				})
				if stackSave {
					listParts = append(listParts, m.VStack(
						addInput,
						m.HStack(addBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
					).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("cfg-list-add"))
					controlH = listBodyH + L.GapBlock + 2 + L.GapBlock
				} else {
					listParts = append(listParts, m.HStack(addInput, addBtn).Gap(L.GapInline).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter),
					).Key("cfg-list-add"))
					controlH = listBodyH + L.GapBlock + 1
				}
				control = m.VStack(listParts...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))

			case s.GetKind() == configv1.Kind_KIND_TABLE:
				cfgTableScrollID = "cfg-table-scroll-" + key
				entries := decodeTableEntries(effectiveRawSettingValue(s))
				countLabel := fmt.Sprintf("%d entries", len(entries))
				if len(entries) == 1 {
					countLabel = "1 entry"
				} else if len(entries) == 0 {
					countLabel = "No entries configured"
				}

				yamlBtnLabel := "Edit raw YAML"
				if disabled {
					yamlBtnLabel = "Inspect raw YAML"
				}
				if curTableEditOpen {
					yamlBtnLabel = "Hide raw YAML"
				}
				tableHdrWidths := []int{m.StringWidth(countLabel), m.StringWidth(yamlBtnLabel) + 4}
				tableActions := []m.Node{
					keyedNode("cfg-table-yaml-"+key, uiBtn("cfg-table-yaml-"+key, yamlBtnLabel, m.ButtonFlat, m.RoleDefault, false, func() {
						nextOpen := !curTableEditOpen
						setTableEditOpen(nextOpen)
						if nextOpen {
							setTableEditOpenKey(key)
							queuePendingFocusID("cfg-in-" + key)
						} else {
							setTableEditOpenKey("")
						}
					})),
				}
				if dom := s.GetDomain(); dom != nil {
					domLabel := cmp.Or(state.CleanText(dom.GetLabel()), state.CleanText(dom.GetDomain()), activeSectionTitle, "Settings")
					domTarget := cmp.Or(dom.GetDomain(), s.GetSection())
					domBtnLabel := "Open in " + domLabel
					tableHdrWidths = append(tableHdrWidths, m.StringWidth(domBtnLabel)+4)
					tableActions = append(tableActions, keyedNode("cfg-table-domain-"+key, uiBtn("cfg-table-domain-"+key, domBtnLabel, m.ButtonSolid, m.RolePrimary, false, func() {
						if p.openView != nil {
							p.openView(domTarget)
						}
					})))
				}

				tableParts := []m.Node{
					m.HStack(
						m.Text(countLabel, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Grow(1).MinW(0)),
						m.HStack(tableActions...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, L.GapWrapY).WrapItems()),
					).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, L.GapWrapY).WrapItems()).Key("cfg-table-hdr"),
				}
				tableHdrLines := settingsWrapRowLines(tableHdrWidths, L.GapInline, editorContentW)
				controlH = tableHdrLines + max(0, tableHdrLines-1)*L.GapWrapY

				if len(entries) > 0 {
					entryRows := make([]m.Node, 0, len(entries))
					for idx, e := range entries {
						rowCols := []m.Node{
							m.Text(e.key, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().MaxWPct(45).Truncate()),
						}
						if e.summary != "" {
							rowCols = append(rowCols, m.Text(e.summary, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()))
						}
						entryRows = append(entryRows, m.HStack(rowCols...).Gap(L.GapCol).Style(
							m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter),
						).Key(fmt.Sprintf("cfg-te-%d-%s", idx, e.key)))
					}
					maxEntriesH := max(3, min(7, winH-18))
					if curTableEditOpen {
						maxEntriesH = min(4, maxEntriesH)
					}
					tableBodyH := min(len(entryRows), maxEntriesH)
					controlH += L.GapBlock + tableBodyH
					tableScrolls := len(entryRows) > maxEntriesH
					cfgTableScrolls = tableScrolls
					tableInnerSt := m.NewStyle().WPct(100)
					if tableScrolls {
						tableInnerSt = tableInnerSt.PadTRBL(0, L.ScrollGap, 0, 0)
					}
					tableParts = append(tableParts, m.ScrollView(m.ScrollViewProps{
						ID:        focusableID(cfgTableScrollID, tableScrolls),
						Focusable: tableScrolls,
						Style:     m.NewStyle().WPct(100).H(tableBodyH).Fixed(),
					}, m.VStack(entryRows...).Gap(0).Style(tableInnerSt)).Key("cfg-table-entries-"+key))
				}

				if curTableEditOpen {
					saveVariant := m.ButtonFlat
					saveRole := m.RoleDefault
					if dirty {
						saveVariant = m.ButtonSolid
						saveRole = m.RolePrimary
					}
					rawInputWrapSt := m.NewStyle().Grow(1).MinW(0)
					if disabled || stackSave {
						rawInputWrapSt = m.NewStyle().WPct(100)
					}
					rawInput := m.Box(m.Props{
						Style:          rawInputWrapSt,
						OnFocusCapture: func(*m.FocusEvent) { setEditorInputFocused(true) },
						OnBlurCapture:  func(*m.FocusEvent) { setEditorInputFocused(false) },
					}, m.Input(m.InputProps{
						ID:          "cfg-in-" + key,
						Value:       &curEditBuf,
						Placeholder: "{key: value}",
						ReadOnly:    disabled || keySaving,
						Disabled:    false,
						Rounded:     m.RadiusNone,
						OnChange:    onEditBufChange,
						OnSubmit:    submitEdited,
						Style:       formInputStyle(th).WPct(100),
					}))
					if disabled {
						controlH += L.GapBlock + 1
						tableParts = append(tableParts, keyedNode("cfg-table-edit", rawInput))
					} else {
						saveBtn := uiBtnLoading("cfg-save-"+key, "Save", saveVariant, saveRole, disabled || keySaving || !dirty, keySavingAction == "save", func() {
							submitEdited(curEditBuf)
						})
						if stackSave {
							controlH += L.GapBlock + 2 + L.GapBlock
							tableParts = append(tableParts, m.VStack(
								rawInput,
								m.HStack(saveBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
							).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("cfg-table-edit"))
						} else {
							controlH += L.GapBlock + 1
							tableParts = append(tableParts, m.HStack(rawInput, saveBtn).Gap(L.GapInline).Style(
								m.NewStyle().WPct(100).Align(m.AlignCenter),
							).Key("cfg-table-edit"))
						}
					}
				}
				control = m.VStack(tableParts...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))

			default:
				placeholder := "Enter value…"
				if s.GetSecret() {
					placeholder = "Enter new secret (leave blank to keep current)…"
				} else if def := decodeDefaultDisplay(s); def != "" && def != "(empty)" && def != "None" {
					placeholder = def
				}
				suffix := ""
				if unitTag != "" {
					suffix = " " + unitTag
				}
				inputWrapSt := m.NewStyle().Grow(1).MinW(0)
				if stackSave {
					inputWrapSt = m.NewStyle().WPct(100)
				}
				inputNode := m.Box(m.Props{
					Style:          inputWrapSt,
					OnFocusCapture: func(*m.FocusEvent) { setEditorInputFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setEditorInputFocused(false) },
				}, m.Input(m.InputProps{
					ID:          "cfg-in-" + key,
					Value:       &curEditBuf,
					Password:    s.GetSecret(),
					Placeholder: placeholder,
					Suffix:      suffix,
					ReadOnly:    disabled || keySaving,
					Disabled:    disabled,
					Rounded:     m.RadiusNone,
					OnChange:    onEditBufChange,
					OnSubmit:    submitEdited,
					Style:       formInputStyle(th).WPct(100),
				}))
				saveVariant := m.ButtonFlat
				saveRole := m.RoleDefault
				if dirty {
					saveVariant = m.ButtonSolid
					saveRole = m.RolePrimary
				}
				saveBtn := uiBtnLoading("cfg-save-"+key, "Save", saveVariant, saveRole, disabled || keySaving || !dirty, keySavingAction == "save", func() {
					submitEdited(curEditBuf)
				})
				if stackSave {
					control = m.VStack(
						inputNode,
						m.HStack(saveBtn).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd)),
					).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
					controlH = 2 + L.GapBlock
				} else {
					control = m.HStack(inputNode, saveBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
					controlH = 1
				}
			}

			editorNodes = append(editorNodes, m.VStack(topBlock...).Gap(0), m.Divider(), control)
			editorContentH = outerPadY + topBlockH + L.GapBlock + 1 + L.GapBlock + controlH
			if hasReset {
				editorNodes = append(editorNodes, m.HStack(
					uiBtnLoading("cfg-reset-"+key, "Reset to default", m.ButtonFlat, m.RoleWarning, disabled || keySaving, keySavingAction == "reset", func() {
						resetSetting(s)
					}),
				).Gap(L.GapInline))
				editorContentH += L.GapBlock + 1
			}
		} else {
			if offline && listResp == nil {
				editorNodes = append(editorNodes, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			} else {
				editorNodes = append(editorNodes, m.Text("Select a setting to edit.", m.NewStyle().FGColor(th.FGSecondary)))
			}
		}

		editorScrolls = editorContentH > editorViewH
		editorScrollsRef.Current = editorScrolls
		editorExtraPadTop, editorExtraPadBottom := detailExtraPadY(L)
		if editorScrolls {
			editorExtraPadBottom = 0
		}
		editorInner := m.VStack(editorNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).PadTRBL(editorExtraPadTop, 0, editorExtraPadBottom, 0),
		)
		editorWrapped := L.paneWrapStatic(editorInner)
		if editorScrolls {
			editorWrapped = L.paneWrap(editorInner)
		}
		editorHeaderLeft := m.Node(m.Text(editorHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()))
		if isSinglePane {
			editorHeaderLeft = singleStageSwitcher
		}
		editorCol := m.Box(m.Props{
			Style: editorColStyle,
			OnFocusCapture: func(*m.FocusEvent) {
				editorFocusedRef.Current.Store(true)
				secFilterFocusedRef.Current = false
				secListFocusedRef.Current = false
				settingsListFocusedRef.Current = false
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					editorFocusedRef.Current.Store(false)
					if pendingConsent == nil && ev != nil && ev.RelatedTarget != nil {
						updateListState(func(prev cfgListState) cfgListState {
							if prev.pendingSaveFocus.key == "" && prev.pendingSaveFocus.action == "" {
								return prev
							}
							prev.pendingSaveFocus = settingsSaveFocus{seq: prev.pendingSaveFocus.seq}
							return prev
						})
					}
				}
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if pendingConsent != nil || anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
					return
				}
				if isSinglePane || len(secSettings) == 0 {
					return
				}
				if optFilterFocused && curOptFilter != "" {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				pendingFocusKeyRef.Current = ""
				pendingFocusIDRef.Current = ""
				updateListState(func(prev cfgListState) cfgListState {
					if prev.pendingSaveFocus.key == "" && prev.pendingSaveFocus.action == "" {
						return prev
					}
					prev.pendingSaveFocus = settingsSaveFocus{seq: prev.pendingSaveFocus.seq}
					return prev
				})
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("settings-list-" + selectedSec)
				}
			},
		},
			paneHeader(L, th,
				editorHeaderLeft,
				editorHeaderRight,
			),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("settings-editor-scroll", editorScrolls),
				Focusable: editorScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, editorWrapped).Key("settings-editor-scroll-"+activeKey),
		)

		narrowSettingsList = settingsList
		narrowEditorCol = editorCol
	}

	// Config consent confirmation modal.
	var consentModal m.Node
	if pendingConsent != nil {
		pending := pendingConsent
		consentModalW, consentHint := confirmModalMetrics(L, win.W, "Cancel", "Agree & Save")
		footer := modalFooter(L, th, consentHint,
			uiBtnAutoFocus("cfg-consent-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
				setPendingConsent(nil)
			}),
			uiBtn("cfg-consent-agree", "Agree & Save", m.ButtonSolid, m.RoleWarning, false, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setPendingConsent(nil)
					return
				}
				if pending.action == "save" || pending.action == "add" || pending.action == "reset" || pending.action == "apply" || strings.HasPrefix(pending.action, "rm:") {
					editorFocusedRef.Current.Store(true)
				}
				setPendingConsent(nil)
				if len(pending.values) == 1 {
					kv := pending.values[0]
					saveSetting(kv.GetKey(), kv.GetValue(), kv.GetTag(), pending.action, true, pending.clearDraft, pending.clearListAdd)
					return
				}
				saveAllSettings(pending.title, pending.action, pending.values, true)
			}),
		)
		consentModal = keyedNode("cfg-consent-modal", uiModal(
			true,
			"Confirm setting change",
			pending.title,
			consentModalW,
			win.W,
			win.H,
			footer,
			func() { setPendingConsent(nil) },
			m.Text(pending.msg, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		))
	}

	var bodyRowChildren []m.Node
	if isSinglePane {
		switch narrowPane {
		case "editor":
			bodyRowChildren = []m.Node{narrowEditorCol.Key("narrow-editor")}
		case "list":
			bodyRowChildren = []m.Node{narrowSettingsList.Key("narrow-list")}
		default:
			bodyRowChildren = []m.Node{leftCol.Key("settings-left-col")}
		}
	} else if showNarrowSwitcher {
		if narrowPane == "editor" {
			bodyRowChildren = []m.Node{
				narrowSettingsList.Key("narrow-list"),
				narrowEditorCol.Key("narrow-editor"),
			}
		} else {
			bodyRowChildren = []m.Node{
				leftCol.Key("settings-left-col"),
				narrowSettingsList.Key("narrow-list"),
			}
		}
	} else if selectedSec != appearanceSectionKey {
		bodyRowChildren = []m.Node{
			leftCol.Key("settings-left-col"),
			narrowSettingsList.Key("narrow-list"),
			narrowEditorCol.Key("narrow-editor"),
		}
	} else {
		bodyRowChildren = []m.Node{
			leftCol.Key("settings-left-col"),
			keyedNode("settings-right-pane", rightPane),
		}
	}

	appearanceScrollID := ""
	if selectedSec == appearanceSectionKey {
		appearanceScrollID = "settings-appearance-scroll"
	}
	editorMounted := selectedSec != appearanceSectionKey && ((!isSinglePane && !showNarrowSwitcher) || narrowPane == "editor")
	editorScrollID := ""
	if editorMounted {
		editorScrollID = "settings-editor-scroll"
	} else {
		editorScrolls = false
		cfgListScrollID = ""
		cfgListScrolls = false
		cfgTableScrollID = ""
		cfgTableScrolls = false
	}
	editorScrollFallback := func(allowEditorScroll bool) string {
		if target := editorFocusTarget(activeSetting); target != "" && (allowEditorScroll || target != "settings-editor-scroll") {
			return target
		}
		if isSinglePane {
			return "settings-narrow-ed"
		}
		editorFocusedRef.Current.Store(false)
		if len(secSettings) > 0 {
			return "settings-list-" + selectedSec
		}
		if showNarrowSwitcher {
			return "settings-narrow-sec"
		}
		return sectionsPaneFocusID()
	}
	prevSettingsOfflineRef := m.UseRef(c, offline)
	m.UseLayoutEffect(c, func() m.Cleanup {
		wentOffline := !prevSettingsOfflineRef.Current && offline
		prevSettingsOfflineRef.Current = offline
		if !wentOffline || !editorMounted || (!editorFocusedRef.Current.Load() && !linkEditorFocusedRef.Current) || settingsModalOpen || settingsModalClosing || appHandle.SetFocus == nil {
			return nil
		}
		if target := editorScrollFallback(editorScrolls); target != "" {
			pendingFocusKeyRef.Current = ""
			pendingFocusIDRef.Current = ""
			forceRefocusRef.Current = false
			appHandle.SetFocus(target)
		}
		return nil
	}, offline, editorMounted, editorScrolls, selectedSec, activeKey, len(secSettings) > 0, len(secRows) == 0, usePicker, len(activeOpts), curTableEditOpen, isSinglePane, showNarrowSwitcher, uiModalOpen, pendingConsent != nil, settingsModalClosing)
	useSysScrollReset(c, appearanceScrollRef, p.profile, profileSwitchSeq)
	appearanceScrollRescue := useSysScrollFocusRescue(c, appearanceScrollID, appearanceScrolls, func() string {
		return "pref-mode-auto"
	})
	editorScrollRescue := useSysScrollFocusRescue(c, editorScrollID, editorScrolls, func() string {
		return editorScrollFallback(false)
	})
	listScrollRescue := useSysScrollFocusRescue(c, cfgListScrollID, cfgListScrolls, func() string {
		return editorScrollFallback(editorScrolls)
	})
	tableScrollRescue := useSysScrollFocusRescue(c, cfgTableScrollID, cfgTableScrolls, func() string {
		return editorScrollFallback(editorScrolls)
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			appearanceScrollRescue.onFocusCapture(ev)
			editorScrollRescue.onFocusCapture(ev)
			listScrollRescue.onFocusCapture(ev)
			tableScrollRescue.onFocusCapture(ev)
			settingsFocusedRef.Current.Store(true)
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			appearanceScrollRescue.onBlurCapture(ev)
			editorScrollRescue.onBlurCapture(ev)
			listScrollRescue.onBlurCapture(ev)
			tableScrollRescue.onBlurCapture(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				settingsFocusedRef.Current.Store(false)
			}
		},
	},
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Row()}, bodyRowChildren...).Key("settings-body-row"),
		consentModal,
	)
})

type segmentedChipProps struct {
	id       string
	label    string
	swatch   m.Color
	active   bool
	disabled bool
	loading  bool
	onClick  func()
}

var segmentedChipComp = m.Component(func(c *m.Ctx, p segmentedChipProps) m.Node {
	th := m.UseTheme(c)
	hardDisabled := p.disabled && !p.loading
	inactive := p.disabled || p.loading
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: hardDisabled})
	hovered, setHovered := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if inactive {
			setHovered(false)
		}
		return nil
	}, inactive)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).Justify(m.JustifyCenter).
		GapAll(1).PadXY(1, 0)
	if inactive {
		st.MouseShape = m.MouseShapeDefault
	} else {
		st.MouseShape = m.MouseShapePointer
	}
	bg := m.Mix(th.BG, th.BGSecondary, 0.50)
	fg := m.Mix(th.FG, th.FGSecondary, 0.30)
	labelSt := m.NewStyle().NoWrapText()
	if hardDisabled {
		if p.active {
			bg = m.Mix(th.BG, th.BGSecondary, 0.65)
			fg = m.Mix(th.FG, th.FGSecondary, 0.55)
			labelSt = labelSt.Bold()
		} else {
			bg = m.Mix(th.BG, th.BGSecondary, 0.35)
			fg = th.FGSecondary
		}
	} else if focus.Visible {
		bg = th.Primary
		fg = th.BG
		labelSt = labelSt.Bold()
	} else if p.active || p.loading {
		bg = m.Mix(th.BGSecondary, th.Primary, 0.18)
		fg = th.FGHighlightStrong
		labelSt = labelSt.Bold()
		if hovered && !inactive {
			bg = m.Mix(th.BGSecondary, th.Primary, 0.25)
		}
	} else if hovered && !inactive {
		bg = m.Mix(th.BGSecondary, th.Primary, 0.10)
		fg = th.FGHighlight
	}
	st = st.BGColor(bg).FGColor(fg)
	labelSt = labelSt.FGColor(fg).BGColor(bg)
	trigger := func() {
		if !inactive && p.onClick != nil {
			p.onClick()
		}
	}
	children := make([]m.Node, 0, 2)
	if p.swatch.IsSet() {
		if p.active {
			markFG := selectedAccentFG(th, th.Primary, true)
			if hardDisabled {
				markFG = fg
			} else if focus.Visible {
				markFG = th.BG
			}
			children = append(children, m.Text("✓", m.NewStyle().FGColor(markFG).BGColor(bg).Bold().NoWrapText()))
		} else {
			swatchFG := p.swatch
			if hardDisabled {
				swatchFG = th.FGSecondary
			} else if focus.Visible {
				swatchFG = th.BG
			}
			children = append(children, m.Text("●", m.NewStyle().FGColor(swatchFG).BGColor(bg).NoWrapText()))
		}
	}
	children = append(children, m.Text(p.label, labelSt))
	chipID := focus.ID
	if hardDisabled {
		chipID = ""
	}
	return m.Surface(m.SurfaceProps{
		ID:         chipID,
		Focusable:  !hardDisabled,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !inactive,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			if inactive {
				if p.loading {
					ev.StopPropagation()
				}
				return
			}
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) {
			if !inactive {
				setHovered(true)
			}
		},
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				if inactive {
					if !hardDisabled {
						ev.StopPropagation()
						ev.PreventDefault()
					}
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, children...)
})

func segmentedChip(id, label string, swatch m.Color, active bool, onClick func()) m.Node {
	return segmentedChipLoading(id, label, swatch, active, false, false, onClick)
}

func segmentedChipDisabled(id, label string, swatch m.Color, active, disabled bool, onClick func()) m.Node {
	return segmentedChipLoading(id, label, swatch, active, disabled, false, onClick)
}

func segmentedChipLoading(id, label string, swatch m.Color, active, disabled, loading bool, onClick func()) m.Node {
	return segmentedChipComp(segmentedChipProps{
		id:       id,
		label:    label,
		swatch:   swatch,
		active:   active,
		disabled: disabled,
		loading:  loading,
		onClick:  onClick,
	})
}

func renderAppearancePane(L Layout, th m.Theme, winH int, shortH, scrolls bool, prefs Prefs, onChange func(Prefs), onSwitchFocus func(bool)) m.Node {
	_ = winH
	_ = shortH
	modeBtn := func(mode, label string) m.Node {
		return segmentedChip(
			"pref-mode-"+mode,
			label,
			m.Color{},
			prefs.Mode == mode,
			func() { next := prefs; next.Mode = mode; onChange(next) },
		)
	}
	palBtn := func(pal, label string, swatch m.Color) m.Node {
		return segmentedChip(
			"pref-pal-"+pal,
			label,
			swatch,
			prefs.Palette == pal,
			func() { next := prefs; next.Palette = pal; onChange(next) },
		)
	}

	modeRowItems := []m.Node{
		modeBtn("auto", "Auto"),
		modeBtn("dark", "Dark"),
		modeBtn("light", "Light"),
	}
	if prefs.Mode == "auto" {
		modeRowItems = append(modeRowItems, m.Text("Using "+th.Mode.String(),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText().PadTRBL(0, 0, 0, 1)))
	}

	// Keep uniform 1-row rhythm between Appearance sections and preserve switch spacing on 80x24.
	switchGap := L.GapBlock
	chipRowGap := L.GapWrapY
	extraPadTop, extraPadBottom := detailExtraPadY(L)
	if scrolls {
		extraPadBottom = 0
	}

	defSwatch := m.Hex("#7dd3fc")
	emSwatch := m.Hex("#34d399")
	ambSwatch := m.Hex("#fbbf24")
	vioSwatch := m.Hex("#c084fc")
	monoSwatch := m.Hex("#e4e4e7")
	if th.Mode == m.ModeLight {
		defSwatch = m.Hex("#0369a1")
		emSwatch = m.Hex("#047857")
		ambSwatch = m.Hex("#b45309")
		vioSwatch = m.Hex("#6d28d9")
		monoSwatch = m.Hex("#18181b")
	}

	items := []m.Node{
		m.VStack(
			microLabel(th, "Color Mode"),
			m.HStack(modeRowItems...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, chipRowGap).WrapItems()),
		).Gap(0),
		m.VStack(
			microLabel(th, "Accent"),
			m.HStack(
				palBtn("default", "Default", defSwatch),
				palBtn("emerald", "Emerald", emSwatch),
				palBtn("amber", "Amber", ambSwatch),
				palBtn("violet", "Violet", vioSwatch),
				palBtn("mono", "Mono", monoSwatch),
			).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, chipRowGap).WrapItems()),
		).Gap(0),
		m.Divider(),
		m.VStack(
			microLabel(th, "Layout"),
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Col(),
				OnFocusCapture: func(*m.FocusEvent) {
					if onSwitchFocus != nil {
						onSwitchFocus(true)
					}
				},
				OnBlurCapture: func(*m.FocusEvent) {
					if onSwitchFocus != nil {
						onSwitchFocus(false)
					}
				},
			}, m.VStack(
				m.VStack(
					uiSwitch("pref-compact", prefs.Compact, false, "Compact density", func(v bool) {
						next := prefs
						next.Compact = v
						onChange(next)
					}),
					m.Text("Tighter layout for small terminals", m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, switchLabelIndent).WrapMode(m.WrapWord)),
				).Gap(0),
				uiSwitch("pref-hideside", prefs.HideSide, false, "Hide sidebar on startup", func(v bool) {
					next := prefs
					next.HideSide = v
					onChange(next)
				}),
				uiSwitch("pref-hideright", prefs.HideRight, false, "Hide inspector on startup", func(v bool) {
					next := prefs
					next.HideRight = v
					onChange(next)
				}),
			).Gap(switchGap).Style(m.NewStyle().WPct(100))),
		).Gap(0),
	}

	inner := m.VStack(items...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(extraPadTop, 0, extraPadBottom, 0),
	)
	if scrolls {
		return L.paneWrap(inner)
	}
	return L.paneWrapStatic(inner)
}

// appearanceLeftColW clamps the Sections list column on ultra-narrow terminals viewing Appearance
// so all five Accent chips fit cleanly on a single row at 80 columns.
func appearanceLeftColW(L Layout, winW int) int {
	if winW > 0 && winW < 88 {
		return min(L.ListColW, 22)
	}
	return L.ListColW
}

// appearanceContentHeight estimates total rendered height of the Appearance pane in terminal rows.
func appearanceContentHeight(L Layout, winW, winH int, shortH bool, prefs Prefs, modeLabel string) int {
	_ = winH
	_ = shortH
	paneW := winW - appearanceLeftColW(L, winW)
	if winW <= 0 {
		paneW = 180 - L.ListColW
	}
	contentW := max(20, paneW-L.PaneX*2)
	switchGap := L.GapBlock
	chipRowGap := L.GapWrapY

	modeWidths := []int{6, 6, 7}
	if prefs.Mode == "auto" {
		modeWidths = append(modeWidths, 1+m.StringWidth("Using "+modeLabel))
	}
	modeLines := settingsWrapRowLines(modeWidths, L.GapInline, contentW)
	modeH := modeLines + max(0, modeLines-1)*chipRowGap

	palWidths := []int{11, 11, 9, 10, 8}
	palLines := settingsWrapRowLines(palWidths, L.GapInline, contentW)
	palH := palLines + max(0, palLines-1)*chipRowGap

	switchSubW := max(1, contentW-switchLabelIndent)
	sw1 := 1 + settingsWrappedLines("Tighter layout for small terminals", switchSubW)
	switchesH := sw1 + 1 + 1 + 2*switchGap

	itemHeights := []int{
		1 + modeH,
		1 + palH,
		1,
		1 + switchesH,
	}

	total := max(1, L.PaneY) * 2
	for i, h := range itemHeights {
		if i > 0 {
			total += L.GapBlock
		}
		total += h
	}
	return total
}

// settingsWrappedLines estimates how many rows word-wrapped text occupies inside width cells.
func settingsWrappedLines(text string, width int) int {
	if text == "" {
		return 0
	}
	w := max(1, width)
	total := 0
	for _, para := range strings.Split(text, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			total++
			continue
		}
		lines := 1
		col := 0
		for _, word := range words {
			ww := m.StringWidth(word)
			if col == 0 {
				if ww > w {
					lines += (ww - 1) / w
					col = ww % w
					if col == 0 {
						col = w
					}
				} else {
					col = ww
				}
			} else if col+1+ww <= w {
				col += 1 + ww
			} else {
				lines++
				if ww > w {
					lines += (ww - 1) / w
					col = ww % w
					if col == 0 {
						col = w
					}
				} else {
					col = ww
				}
			}
		}
		total += lines
	}
	return max(1, total)
}

// settingsWrapRowLines estimates how many wrapped rows a horizontal flex-wrap strip occupies.
func settingsWrapRowLines(widths []int, gap, availW int) int {
	if len(widths) == 0 {
		return 0
	}
	w := max(1, availW)
	lines := 1
	col := 0
	for _, iw := range widths {
		iw = min(iw, w)
		if col == 0 {
			col = iw
		} else if col+gap+iw <= w {
			col += gap + iw
		} else {
			lines++
			col = iw
		}
	}
	return lines
}

// detailExtraPadY returns top and bottom padding needed inside detailWrap to guarantee 1 row of vertical clearance.
func detailExtraPadY(L Layout) (top, bottom int) {
	detailTop := L.PaneY
	if L.PaneX >= 2 {
		detailTop = max(1, L.PaneY)
	}
	detailBot := max(1, L.PaneY)
	return max(0, 1-detailTop), max(0, 1-detailBot)
}

// filterPickerOptions filters server options by multi-word case-insensitive query across all option text fields.
func filterPickerOptions(opts []*configv1.Option, query string) []pickerRow {
	words := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	out := make([]pickerRow, 0, len(opts))
	for i, o := range opts {
		rawTitle := state.CleanText(o.GetTitle())
		rawDesc := rewriteSlashFindingText(o.GetDescription(), nil)
		rawVal := state.CleanText(o.GetValue())
		displayTitle := safePickerTitle(rawTitle, rawDesc, rawVal)
		if displayTitle == "" {
			displayTitle = "(default)"
		}
		detail := optionDetailText(o, displayTitle)
		if len(words) > 0 {
			hay := strings.ToLower(strings.Join([]string{
				o.GetTitle(),
				displayTitle,
				o.GetValue(),
				o.GetDescription(),
				rawDesc,
				detail,
				o.GetGroup(),
				o.GetBadge(),
			}, "\n"))
			matched := true
			for _, w := range words {
				if !strings.Contains(hay, w) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, pickerRow{
			opt:    o,
			key:    strconv.Itoa(i) + ":" + o.GetValue(),
			title:  displayTitle,
			detail: detail,
		})
	}
	return out
}

// optionDetailText builds the muted secondary text shown beside an option title,
// dropping duplicate segments equal to displayTitle and scripts that render as tofu boxes.
func optionDetailText(o *configv1.Option, displayTitle string) string {
	cleanField := func(raw string) string {
		raw = state.CleanText(raw)
		if raw == "" {
			return ""
		}
		if strings.Contains(raw, " · ") {
			parts := strings.Split(raw, " · ")
			kept := make([]string, 0, len(parts))
			for _, part := range parts {
				part = strings.TrimSpace(part)
				if part == "" || hasUnsupportedTerminalScript(part) || strings.EqualFold(part, displayTitle) {
					continue
				}
				kept = append(kept, part)
			}
			return strings.Join(kept, " · ")
		}
		if hasUnsupportedTerminalScript(raw) || strings.EqualFold(raw, displayTitle) {
			return ""
		}
		return raw
	}
	badge := state.CleanText(o.GetBadge())
	desc := cleanField(rewriteSlashFindingText(o.GetDescription(), nil))
	grp := cleanField(o.GetGroup())
	if badge != "" && strings.EqualFold(grp, badge) {
		grp = ""
	}
	if badge != "" && strings.EqualFold(desc, badge) {
		desc = ""
	}
	if grp != "" && desc != "" {
		lowGrp := strings.ToLower(grp)
		lowDesc := strings.ToLower(desc)
		if lowDesc == lowGrp || (strings.HasPrefix(lowDesc, lowGrp) && !isASCIIWordByte(lowDesc[len(lowGrp)])) {
			grp = ""
		}
	}
	switch {
	case grp != "" && desc != "" && !strings.EqualFold(grp, desc):
		return grp + " · " + desc
	case desc != "":
		return desc
	case grp != "":
		return grp
	}
	val := state.CleanText(o.GetValue())
	if displayTitle != "" && val != "" && !strings.EqualFold(displayTitle, val) && !hasUnsupportedTerminalScript(val) {
		return val
	}
	return ""
}

// buildOptionSetAll builds a deduplicated atomic SetAll payload combining the primary key with Option.Sets.
func buildOptionSetAll(mainKey, mainVal, mainTag string, sets map[string]string) []*configv1.KeyValue {
	keys := make([]string, 0, len(sets))
	for k := range sets {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	seen := map[string]bool{strings.ToLower(mainKey): true}
	kvs := make([]*configv1.KeyValue, 0, 1+len(keys))
	kvs = append(kvs, &configv1.KeyValue{Key: mainKey, Value: mainVal, Tag: mainTag})
	for _, k := range keys {
		low := strings.ToLower(k)
		if seen[low] {
			continue
		}
		seen[low] = true
		kvs = append(kvs, &configv1.KeyValue{Key: k, Value: sets[k]})
	}
	return kvs
}

// decodeListItems parses a YAML list value via icebath.DecodeValue into elements and reports whether all items are scalar.
func decodeListItems(raw string) ([]any, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "~" || trimmed == icebath.ResetValue || trimmed == "[]" {
		return nil, true
	}
	v, err := icebath.DecodeValue(trimmed)
	if err != nil {
		return nil, false
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	scalarOnly := true
	for _, elem := range arr {
		switch elem.(type) {
		case string, bool, int, int64, uint64, float64:
		default:
			scalarOnly = false
		}
	}
	return arr, scalarOnly
}

// formatListItem renders a single decoded list element as clean single-line text.
func formatListItem(elem any) string {
	switch v := elem.(type) {
	case nil:
		return "(empty)"
	case string:
		return state.CleanText(v)
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(v)
	default:
		if enc, err := icebath.EncodeValue(elem); err == nil {
			return state.CleanText(enc)
		}
		return state.CleanText(fmt.Sprint(elem))
	}
}

// decodeTableEntries parses a YAML mapping value via icebath.DecodeValue into sorted entry rows.
func decodeTableEntries(raw string) []tableEntryRow {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "~" || trimmed == icebath.ResetValue || trimmed == "{}" {
		return nil
	}
	v, err := icebath.DecodeValue(trimmed)
	if err != nil {
		return nil
	}
	mp, ok := v.(map[string]any)
	if !ok || len(mp) == 0 {
		return nil
	}
	keys := make([]string, 0, len(mp))
	for k := range mp {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]tableEntryRow, 0, len(keys))
	for _, k := range keys {
		out = append(out, tableEntryRow{
			key:     state.CleanText(k),
			summary: formatTableValueSummary(mp[k]),
		})
	}
	return out
}

// formatTableValueSummary produces a concise single-line summary for a decoded table entry value.
func formatTableValueSummary(val any) string {
	switch v := val.(type) {
	case nil:
		return "(empty)"
	case string:
		if v == "" {
			return "(empty)"
		}
		return state.CleanText(v)
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(v)
	case []any:
		if len(v) == 1 {
			return "1 item"
		}
		return fmt.Sprintf("%d items", len(v))
	case map[string]any:
		if len(v) == 0 {
			return "(empty)"
		}
		if len(v) == 1 {
			for k, sub := range v {
				return state.CleanText(k) + ": " + formatListItem(sub)
			}
		}
		return fmt.Sprintf("%d fields", len(v))
	default:
		if enc, err := icebath.EncodeValue(val); err == nil {
			return state.CleanText(enc)
		}
		return state.CleanText(fmt.Sprint(val))
	}
}

func settingKindLabel(k configv1.Kind) string {
	switch k {
	case configv1.Kind_KIND_TEXT:
		return "Text"
	case configv1.Kind_KIND_NUMBER:
		return "Number"
	case configv1.Kind_KIND_TOGGLE:
		return "Toggle"
	case configv1.Kind_KIND_CHOICE:
		return "Choice"
	case configv1.Kind_KIND_LIST:
		return "List"
	case configv1.Kind_KIND_TABLE:
		return "Table"
	case configv1.Kind_KIND_DURATION:
		return "Duration"
	default:
		return "Setting"
	}
}

// decodeSettingYAML unwraps a single-line YAML string scalar into plain text.
// Non-string scalars and collections are returned trimmed as written.
func decodeSettingYAML(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == `""` || raw == "''" || raw == "null" || raw == "~" || raw == icebath.ResetValue {
		return ""
	}
	v, err := icebath.DecodeValue(raw)
	if err != nil {
		return raw
	}
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return raw
	}
}

// settingBoolValue evaluates the effective boolean value of a toggle setting,
// falling back to its default value when Value is unset.
func settingBoolValue(s *configv1.Setting) bool {
	if s == nil {
		return false
	}
	return strings.EqualFold(cmp.Or(decodeSettingYAML(s.GetValue()), decodeSettingYAML(s.GetDefaultValue())), "true")
}

// effectiveRawSettingValue returns a setting's raw YAML value, falling back to
// its default value when Value is empty, null, tilde, or the reset sentinel.
func effectiveRawSettingValue(s *configv1.Setting) string {
	if s == nil {
		return ""
	}
	raw := strings.TrimSpace(s.GetValue())
	if raw == "" || raw == "null" || raw == "~" || raw == icebath.ResetValue {
		def := strings.TrimSpace(s.GetDefaultValue())
		if def == "" || def == "null" || def == "~" || def == icebath.ResetValue {
			return ""
		}
		return def
	}
	return raw
}

// decodeDisplayValue formats a setting's current value for list rows without leaking YAML quotes.
func decodeDisplayValue(s *configv1.Setting) string {
	if s.GetSecret() {
		if s.GetShown() != "" || s.GetValue() != "" {
			return "········"
		}
		return "(unset)"
	}
	val := state.CleanText(cmp.Or(s.GetShown(), s.GetDefaultShown()))
	if val == "" || hasUnsupportedTerminalScript(val) {
		raw := state.CleanText(cmp.Or(decodeSettingYAML(s.GetValue()), decodeSettingYAML(s.GetDefaultValue())))
		if raw != "" && !hasUnsupportedTerminalScript(raw) {
			val = raw
		}
	}
	if val == "[]" || val == "{}" {
		return "None"
	}
	if val == "" || val == `""` || val == "''" || val == icebath.ResetValue {
		return "Default"
	}
	return val
}

// isASCIIWordByte reports whether b is an ASCII letter or digit for word-boundary prefix checks.
func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// decodeDefaultDisplay formats a setting's default value for editor metadata without leaking YAML quotes.
func decodeDefaultDisplay(s *configv1.Setting) string {
	if s.GetDefaultShown() != "" {
		d := state.CleanText(s.GetDefaultShown())
		if d == "[]" || d == "{}" {
			return "None"
		}
		if d != "" && d != `""` && d != "''" && d != icebath.ResetValue {
			return d
		}
	}
	if s.GetDefaultValue() == "" {
		return ""
	}
	d := state.CleanText(decodeSettingYAML(s.GetDefaultValue()))
	if d == "[]" || d == "{}" {
		return "None"
	}
	if d == "" {
		return "(empty)"
	}
	return d
}

// decodeEditValue converts a setting's stored YAML value into clean editable text.
func decodeEditValue(s *configv1.Setting) string {
	if s == nil || s.GetSecret() {
		return ""
	}
	if (s.GetKind() == configv1.Kind_KIND_NUMBER || s.GetKind() == configv1.Kind_KIND_DURATION) && s.GetInput() != "" {
		return s.GetInput()
	}
	if s.GetKind() == configv1.Kind_KIND_TABLE {
		raw := strings.TrimSpace(s.GetValue())
		if raw == "" || raw == `""` || raw == "''" || raw == "null" || raw == "~" || raw == icebath.ResetValue {
			def := strings.TrimSpace(s.GetDefaultValue())
			if def == "" || def == `""` || def == "''" || def == "null" || def == "~" || def == icebath.ResetValue {
				return ""
			}
			return def
		}
		return s.GetValue()
	}
	raw := s.GetValue()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == `""` || trimmed == "''" || trimmed == "null" || trimmed == "~" || trimmed == icebath.ResetValue {
		return ""
	}
	if s.GetKind() == configv1.Kind_KIND_TEXT || s.GetKind() == configv1.Kind_KIND_CHOICE {
		return decodeSettingYAML(raw)
	}
	return raw
}

// encodeEditValue encodes user-edited text back into the single-line YAML grammar expected by ConfigService.Set.
func encodeEditValue(s *configv1.Setting, raw string) (string, error) {
	if s == nil {
		return raw, nil
	}
	switch s.GetKind() {
	case configv1.Kind_KIND_TEXT, configv1.Kind_KIND_CHOICE:
		return icebath.EncodeValue(raw)
	case configv1.Kind_KIND_TOGGLE:
		return icebath.EncodeValue(strings.EqualFold(strings.TrimSpace(raw), "true"))
	case configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if s.GetNullable() {
				return icebath.ResetValue, nil
			}
			return icebath.BlankValue, nil
		}
		return trimmed, nil
	case configv1.Kind_KIND_TABLE:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if s.GetNullable() {
				return icebath.ResetValue, nil
			}
			return "{}", nil
		}
		return trimmed, nil
	default:
		if strings.TrimSpace(raw) == "" {
			return icebath.BlankValue, nil
		}
		return raw, nil
	}
}
