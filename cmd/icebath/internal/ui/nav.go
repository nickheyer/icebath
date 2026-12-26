package ui

import (
	"cmp"
	"strings"
	"sync/atomic"

	m "github.com/lotekrelay/matrix"
)

const navRailBreakpoint = 100

var activeNavRailFocused atomic.Bool

func isNavRailFocused() bool {
	return activeNavRailFocused.Load()
}

// navItemDef describes one single-purpose destination inside a grouped navigation rail.
type navItemDef struct {
	ID     string
	Label  string
	Group  string
	Search string
}

// workspaceNavDefs lists every Workspace destination in display order.
// Every item represents one distinct domain with zero ampersand mashups.
var workspaceNavDefs = []navItemDef{
	// Models
	{ID: "providers", Label: "Providers", Group: "Models", Search: "providers models cloud api keys sign in accounts oauth"},
	{ID: "local", Label: "Local Models", Group: "Models", Search: "local models llamacpp llama.cpp gguf hugging face hardware"},
	{ID: "voice", Label: "Voice", Group: "Models", Search: "voice speech tts stt wake word push to talk microphone speaker audio devices"},
	// Automation
	{ID: "cron", Label: "Cron", Group: "Automation", Search: "cron scheduled jobs timer schedule"},
	{ID: "loops", Label: "Loops", Group: "Automation", Search: "loops heartbeats autonomous background"},
	{ID: "batches", Label: "Batches", Group: "Automation", Search: "batches distributions parallel runs"},
	{ID: "kanban", Label: "Kanban", Group: "Automation", Search: "kanban boards tasks cards"},
	{ID: "webhooks", Label: "Webhooks", Group: "Automation", Search: "webhooks triggers endpoints deliveries"},
	{ID: "runs", Label: "Runs", Group: "Automation", Search: "runs runner services active deliveries"},
	// Channels
	{ID: "chatapps", Label: "Chat Apps", Group: "Channels", Search: "chat apps channels gateways telegram discord slack signal"},
	{ID: "pairing", Label: "Pairing", Group: "Channels", Search: "pairing access codes allowlist inbound"},
	{ID: "rooms", Label: "Rooms", Group: "Channels", Search: "rooms multi agent group chats"},
	{ID: "bots", Label: "Bots", Group: "Channels", Search: "bots handles presence peers"},
	// Extensions
	{ID: "mcp", Label: "MCP", Group: "Extensions", Search: "mcp servers connections model context protocol tools"},
	{ID: "skills", Label: "Skills", Group: "Extensions", Search: "skills instructions capabilities"},
	{ID: "extensions", Label: "Extensions", Group: "Extensions", Search: "extensions plugins catalog installed"},
	{ID: "widgets", Label: "Widgets", Group: "Extensions", Search: "widgets interactive sidebar panels weather ticker pet pets companions"},
	{ID: "hooks", Label: "Hooks", Group: "Extensions", Search: "hooks lifecycle folders approvals"},
	{ID: "lsp", Label: "LSP", Group: "Extensions", Search: "lsp language servers gopls diagnostics"},
	// Resources
	{ID: "projects", Label: "Projects", Group: "Resources", Search: "projects repos folders git worktrees"},
	{ID: "memory", Label: "Memory", Group: "Resources", Search: "memory notes context approvals"},
	{ID: "browser", Label: "Browser", Group: "Resources", Search: "browser chromium cdp profile automation"},
	{ID: "media", Label: "Media", Group: "Resources", Search: "media image video generation"},
}

// systemNavDefs lists every System destination in display order.
// Every item represents one distinct domain with zero ampersand mashups.
var systemNavDefs = []navItemDef{
	// Overview
	{ID: "setup", Label: "Setup", Group: "Overview", Search: "setup wizard checklist onboarding language"},
	{ID: "status", Label: "Status", Group: "Overview", Search: "status report summary health overview"},
	{ID: "doctor", Label: "Doctor", Group: "Overview", Search: "doctor diagnostics checks repair fix"},
	{ID: "profiles", Label: "Profiles", Group: "Overview", Search: "profiles switch create rename delete"},
	// Security
	{ID: "pause", Label: "Emergency Stop", Group: "Security", Search: "emergency stop pause resume halt safety"},
	{ID: "approvals", Label: "Approvals", Group: "Security", Search: "approvals mode always smart never allowlist prompts"},
	{ID: "audit", Label: "Audit", Group: "Security", Search: "security audit scan findings repair"},
	{ID: "vault", Label: "Vault", Group: "Security", Search: "vault browser passwords keychain unlock lock"},
	{ID: "secrets", Label: "Secrets", Group: "Security", Search: "secret stores 1password bitwarden custom credentials"},
	// Runtime
	{ID: "sandbox", Label: "Sandbox", Group: "Runtime", Search: "sandbox terminal backend docker podman ssh local commands place"},
	{ID: "tools", Label: "Tools", Group: "Runtime", Search: "tools agent builtin toggle enable disable"},
	{ID: "programs", Label: "Programs", Group: "Runtime", Search: "programs packages cli binaries install update verify"},
	{ID: "service", Label: "Service", Group: "Runtime", Search: "service daemon background install start stop restart"},
	{ID: "updates", Label: "Updates", Group: "Runtime", Search: "updates version build channel upgrade check"},
	{ID: "backups", Label: "Backups", Group: "Runtime", Search: "backups snapshots archives restore safety"},
	// Network
	{ID: "server", Label: "Server", Group: "Network", Search: "server remote local endpoint url token connection"},
	{ID: "peers", Label: "Peers", Group: "Network", Search: "peers agents remote nodes check"},
	// Diagnostics
	{ID: "logs", Label: "Logs", Group: "Diagnostics", Search: "logs stream tail errors warnings search"},
	{ID: "rpc", Label: "RPC Explorer", Group: "Diagnostics", Search: "rpc explorer connect grpc services methods developer"},
}

func findNavDef(defs []navItemDef, id string) navItemDef {
	for _, d := range defs {
		if d.ID == id {
			return d
		}
	}
	if len(defs) > 0 {
		return defs[0]
	}
	return navItemDef{}
}

func navEffectivePaneW(winW int, showRail bool, railW int) int {
	if winW <= 0 {
		return 0
	}
	if winW >= navRailBreakpoint && showRail {
		return max(1, winW-railW)
	}
	return winW
}

type navRailRow struct {
	Key      string
	ID       string
	Label    string
	Group    string
	IsHeader bool
	IsSpacer bool
}

func buildNavRailRows(defs []navItemDef) []navRailRow {
	rows := make([]navRailRow, 0, len(defs)+12)
	lastGroup := ""
	for _, d := range defs {
		if d.Group != lastGroup {
			if lastGroup != "" {
				rows = append(rows, navRailRow{
					Key:      "__spc__:" + d.Group,
					Group:    d.Group,
					IsSpacer: true,
				})
			}
			rows = append(rows, navRailRow{
				Key:      "__grp__:" + d.Group,
				Label:    d.Group,
				Group:    d.Group,
				IsHeader: true,
			})
			lastGroup = d.Group
		}
		rows = append(rows, navRailRow{
			Key:   d.ID,
			ID:    d.ID,
			Label: d.Label,
			Group: d.Group,
		})
	}
	return rows
}

type groupedNavListProps struct {
	id         string
	defs       []navItemDef
	activeID   string
	dots       map[string]m.Color
	layout     Layout
	autoFocus  bool
	visH       int
	inModal    bool
	onSelect   func(string)
	onActivate func(string)
}

var groupedNavListComp = m.Component(func(c *m.Ctx, p groupedNavListProps) m.Node {
	th := m.UseTheme(c)
	appHandle := m.UseApp(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	L := p.layout
	scrollTop, setScrollTop := m.UseState(c, 0)
	barHover, setBarHover := m.UseState(c, false)
	barGrabRef := m.UseRef(c, 0)
	revealSeq, setRevealSeq := m.UseUpdater(c, uint64(0))
	prevSelIdxRef := m.UseRef(c, -1)
	prevVisHRef := m.UseRef(c, -1)
	prevRevealSeqRef := m.UseRef(c, uint64(0))

	rows := m.UseMemo(c, func() []navRailRow {
		return buildNavRailRows(p.defs)
	}, p.id, len(p.defs))

	// Claim one-shot mount focus in UseLayoutEffect to avoid a 1-frame focus flash on nav-chat,
	// and re-assert in UseEffect when mounting outside a modal so a concurrently closing FocusTrap's
	// post-commit repair() cannot clobber focus back to a still-mounted top-bar control.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.autoFocus && (p.inModal || !anyUIModalOpen()) && appHandle.SetFocus != nil {
			appHandle.SetFocus(p.id)
		}
		return nil
	}, m.OnMount)
	m.UseEffect(c, func() m.Cleanup {
		if p.autoFocus && !p.inModal && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus(p.id)
		}
		return nil
	}, m.OnMount)

	isNonSel := func(r navRailRow) bool { return r.IsHeader || r.IsSpacer }
	selIdx := -1
	firstSel := -1
	lastSel := -1
	for i, r := range rows {
		if isNonSel(r) {
			continue
		}
		if firstSel < 0 {
			firstSel = i
		}
		lastSel = i
		if r.ID == p.activeID {
			selIdx = i
		}
	}
	if selIdx < 0 && firstSel >= 0 {
		selIdx = firstSel
	}

	visH := max(1, p.visH)
	maxScroll := max(0, len(rows)-visH)

	// Always reveal the group header directly above the selected item on mount, selection
	// movement, keyboard reveal, or viewport resize - never fighting OnWheel scrolling.
	revealIdx := selIdx
	if visH >= 2 && selIdx > 0 && rows[selIdx-1].IsHeader {
		revealIdx = selIdx - 1
	}
	shouldReveal := selIdx != prevSelIdxRef.Current || visH != prevVisHRef.Current || revealSeq != prevRevealSeqRef.Current
	effTop := min(max(0, scrollTop), maxScroll)
	if shouldReveal && selIdx >= 0 {
		if revealIdx < effTop {
			effTop = revealIdx
		} else if selIdx >= effTop+visH {
			effTop = min(maxScroll, selIdx-visH+1)
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		prevSelIdxRef.Current = selIdx
		prevVisHRef.Current = visH
		prevRevealSeqRef.Current = revealSeq
		if scrollTop != effTop {
			setScrollTop(effTop)
		}
		return nil
	}, selIdx, visH, maxScroll, effTop, revealSeq)

	selectRow := func(idx int) {
		if idx < 0 || idx >= len(rows) || isNonSel(rows[idx]) {
			return
		}
		id := rows[idx].ID
		if id != "" && id != p.activeID && p.onSelect != nil {
			p.onSelect(id)
		}
	}

	stepSel := func(delta int) {
		if selIdx < 0 {
			return
		}
		step := 1
		if delta < 0 {
			step = -1
		}
		for j := selIdx + step; j >= 0 && j < len(rows); j += step {
			if !isNonSel(rows[j]) {
				selectRow(j)
				return
			}
		}
	}

	jumpSel := func(target int) {
		if len(rows) == 0 {
			return
		}
		target = min(max(0, target), len(rows)-1)
		if !isNonSel(rows[target]) {
			selectRow(target)
			return
		}
		step := 1
		if target < selIdx {
			step = -1
		}
		for j := target + step; j >= 0 && j < len(rows); j += step {
			if !isNonSel(rows[j]) {
				selectRow(j)
				return
			}
		}
		for j := target - step; j >= 0 && j < len(rows); j -= step {
			if !isNonSel(rows[j]) {
				selectRow(j)
				return
			}
		}
	}

	scrolls := maxScroll > 0
	rightPad := 1
	if scrolls {
		rightPad = L.ScrollGap
	}
	// Align sidebar labels dead-flush with EdgeX (col 3 on wide, col 2 on narrow) so the rail
	// shares the exact left typographic grid of the top bar and footer; keep modal drawers tight.
	headerLeftPad := L.EdgeX
	rowLeftPad := max(0, L.EdgeX-2)
	if p.inModal {
		headerLeftPad = 2
		rowLeftPad = 0
	}

	endIdx := min(len(rows), effTop+visH)
	visibleNodes := make([]m.Node, 0, endIdx-effTop)
	for i := effTop; i < endIdx; i++ {
		r := rows[i]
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
				Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, rightPad, 0, headerLeftPad),
			}, m.Text(strings.ToUpper(r.Label), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate())))
			continue
		}

		selected := i == selIdx
		lblSt := m.NewStyle().Grow(1).MinW(0).NoWrapText().Truncate()
		if selected {
			if focus.Focused {
				lblSt = lblSt.FGColor(th.FGHighlightStrong).Bold()
			} else {
				lblSt = lblSt.FGColor(th.FGHighlight).Bold()
			}
		} else {
			lblSt = lblSt.FGColor(th.FGSecondary)
		}

		parts := []m.Node{m.Text(r.Label, lblSt)}
		if dotCol, ok := p.dots[r.ID]; ok && dotCol.IsSet() {
			dSt := m.NewStyle().W(1).H(1).Fixed().FGColor(selectedAccentFG(th, dotCol, selected)).NoWrapText()
			parts = append(parts, m.Text("●", dSt))
		}
		rowID := r.ID
		rowWrapSt := m.NewStyle().WPct(100).H(1).Fixed()
		rowWrapSt.MouseShape = m.MouseShapePointer
		visibleNodes = append(visibleNodes, m.Box(m.Props{
			Key:   r.Key,
			Style: rowWrapSt,
			OnClick: func(ev *m.MouseEvent) {
				ev.StopPropagation()
				if rowID != p.activeID && p.onSelect != nil {
					p.onSelect(rowID)
				}
				if p.onActivate != nil {
					p.onActivate(rowID)
				}
			},
		}, listRowFocusPad(L, th, selected, focus.Focused, rowLeftPad, rightPad,
			m.HStack(parts...).Gap(1).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)),
		)))
	}

	var barNode m.Node
	if scrolls && visH >= 2 {
		thumbH := min(visH-1, max(1, (visH*visH+len(rows)/2)/max(1, len(rows))))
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
		colMarks := func(glyph string, count int) string {
			if count <= 1 {
				return glyph
			}
			return strings.Repeat(glyph+"\n", count-1) + glyph
		}
		thumbGlyph := "▎"
		if barHover {
			thumbGlyph = "▌"
		}
		thumbCol := th.FGSecondary
		if focus.Focused || barHover {
			thumbCol = th.Primary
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
			m.Text(colMarks(thumbGlyph, thumbH), runSt.H(thumbH).Absolute().TopOffset(thumbStart).LeftOffset(0).FGColor(thumbCol)),
		)
	}

	listCol := m.VStack(visibleNodes...).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).HPct(100).Clip())
	children := []m.Node{listCol}
	if barNode != nil {
		children = append(children, barNode)
	}

	return m.Box(m.Props{
		ID:        focus.ID,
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
				jumpSel(selIdx + max(1, visH/2))
			case m.KeyPageUp:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				jumpSel(selIdx - max(1, visH/2))
			case m.KeyEnter, m.KeySpace:
				if selIdx >= 0 && selIdx < len(rows) && !isNonSel(rows[selIdx]) {
					ev.StopPropagation()
					ev.PreventDefault()
					if p.onActivate != nil {
						p.onActivate(rows[selIdx].ID)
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
			var delta int
			switch ev.Action {
			case m.MouseWheelUp:
				delta = -3
			case m.MouseWheelDown:
				delta = 3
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

type navShellProps struct {
	idPrefix              string
	title                 string
	defs                  []navItemDef
	activeID              string
	dots                  map[string]m.Color
	layout                Layout
	showRail              bool
	drawerOpen            bool
	suppressRailAutoFocus bool
	onCloseDrawer         func()
	onSelect              func(string)
	onActivate            func(string)
	renderBody            func(paneW int) m.Node
}

var navShellComp = m.Component(func(c *m.Ctx, p navShellProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	L := p.layout

	wideRail := (win.W <= 0 || win.W >= navRailBreakpoint) && p.showRail
	paneW := navEffectivePaneW(win.W, p.showRail, L.NavRailW)

	drawerSel, setDrawerSel := m.UseState(c, p.activeID)
	drawerCloseFocused, setDrawerCloseFocused := m.UseState(c, false)
	prevDrawerOpenRef := m.UseRef(c, false)
	didMountRef := m.UseRef(c, false)
	railFocusedRef := m.UseRef(c, &atomic.Bool{})
	prevWideRailRef := m.UseRef(c, wideRail)

	m.UseEffect(c, func() m.Cleanup {
		didMountRef.Current = true
		return nil
	}, m.OnMount)

	// Derive drawer selection cleanly on opening edge so reopening never flashes a stale item.
	drawerActiveID := drawerSel
	if p.drawerOpen && !prevDrawerOpenRef.Current {
		drawerActiveID = p.activeID
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		wasOpen := prevDrawerOpenRef.Current
		prevDrawerOpenRef.Current = p.drawerOpen
		if p.drawerOpen && !wasOpen {
			setDrawerSel(p.activeID)
			setDrawerCloseFocused(false)
		} else if !p.drawerOpen && wasOpen {
			setDrawerCloseFocused(false)
		}
		return nil
	}, p.drawerOpen, p.activeID)

	m.UseLayoutEffect(c, func() m.Cleanup {
		return func() {
			activeNavRailFocused.Store(false)
		}
	}, m.OnMount)

	// When Ctrl+B collapses the wide rail while the rail held focus, hand off focus directly
	// to the active destination's primary control instead of stranding focus on the top bar.
	m.UseLayoutEffect(c, func() m.Cleanup {
		wasWide := prevWideRailRef.Current
		prevWideRailRef.Current = wideRail
		if wasWide && !wideRail {
			activeNavRailFocused.Store(false)
			wasFocused := railFocusedRef.Current.Swap(false)
			if !p.drawerOpen && !anyUIModalOpen() && wasFocused && p.onActivate != nil {
				p.onActivate(p.activeID)
			}
		}
		return nil
	}, wideRail, p.drawerOpen, p.activeID)

	// Measure visible rows inside the sidebar body (excluding top bar, help bar, and vertical padding).
	bodyH := win.H - 4
	if bodyH <= 0 {
		bodyH = 38
	}
	railTopPad := 1
	railBotPad := 1
	if bodyH <= 26 {
		railTopPad = 0
		railBotPad = 0
	}
	railVisH := max(1, bodyH-railTopPad-railBotPad)
	rows := m.UseMemo(c, func() []navRailRow {
		return buildNavRailRows(p.defs)
	}, p.idPrefix, len(p.defs))
	railRightPad := 0
	if len(rows) > railVisH {
		railRightPad = 1
	}

	// Always key content consistently inside one stable outer Box so toggling wideRail or the
	// narrow drawer NEVER unmounts or resets the active destination component.
	content := m.Box(m.Props{
		Key:   p.idPrefix + "-content",
		Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().Clip(),
	}, p.renderBody(paneW))

	var drawerModal m.Node
	if p.drawerOpen && !wideRail {
		closeDrawer := func() {
			setDrawerSel(p.activeID)
			setDrawerCloseFocused(false)
			if p.onCloseDrawer != nil {
				p.onCloseDrawer()
			}
		}
		maxListH := max(1, modalMaxBodyH(win.H, false, true))
		listH := min(maxListH, len(rows))
		drawerW := clampDialogW(min(46, max(40, win.W*52/100)), win.W)
		closeBtnW := m.StringWidth("Close") + 4
		hintBudget := modalInnerW(drawerW, win.W) - L.GapCol - closeBtnW
		var hint string
		if drawerCloseFocused {
			hint = pickFitHint(
				hintBudget,
				"⏎ close · tab focus · esc close",
				"⏎ close · esc close",
				"⏎ close · esc",
				"esc close",
				"esc",
			)
		} else {
			hint = pickFitHint(
				hintBudget,
				"↑↓ navigate · ⏎ open · esc close",
				"↑↓ · ⏎ open · esc close",
				"⏎ open · esc close",
				"esc close",
				"esc",
			)
		}
		footer := modalFooter(L, th, hint,
			m.Box(m.Props{
				Style:          m.NewStyle().Fixed().BGColor(th.BG),
				OnFocusCapture: func(*m.FocusEvent) { setDrawerCloseFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setDrawerCloseFocused(false) },
			}, uiBtn(p.idPrefix+"-drawer-close", "Close", m.ButtonFlat, m.RoleDefault, false, closeDrawer)),
		)
		drawerModal = m.Box(m.Props{Key: p.idPrefix + "-drawer", Style: m.NewStyle().Fixed()},
			uiModal(
				true,
				cmp.Or(p.title, "Navigate"),
				"",
				drawerW,
				win.W,
				win.H,
				footer,
				closeDrawer,
				m.Box(m.Props{Style: m.NewStyle().WPct(100).H(listH).Fixed()},
					groupedNavListComp(groupedNavListProps{
						id:        p.idPrefix + "-nav-drawer",
						defs:      p.defs,
						activeID:  cmp.Or(drawerActiveID, p.activeID),
						dots:      p.dots,
						layout:    L,
						autoFocus: true,
						visH:      listH,
						inModal:   true,
						onSelect: func(id string) {
							setDrawerSel(id)
						},
						onActivate: func(id string) {
							setDrawerSel(id)
							if p.onSelect != nil {
								p.onSelect(id)
							}
							closeDrawer()
							if p.onActivate != nil {
								p.onActivate(id)
							}
						},
					}),
				),
			),
		)
	}

	var rail m.Node
	if wideRail {
		rail = m.Box(m.Props{
			Key: p.idPrefix + "-rail",
			Style: m.NewStyle().W(L.NavRailW).Fixed().HPct(100).Col().
				BGColor(th.BG).
				WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border).
				PadTRBL(railTopPad, railRightPad, railBotPad, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				railFocusedRef.Current.Store(true)
				activeNavRailFocused.Store(true)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
					railFocusedRef.Current.Store(false)
					activeNavRailFocused.Store(false)
				}
			},
		},
			groupedNavListComp(groupedNavListProps{
				id:         p.idPrefix + "-nav-rail",
				defs:       p.defs,
				activeID:   p.activeID,
				dots:       p.dots,
				layout:     L,
				autoFocus:  !didMountRef.Current && !p.suppressRailAutoFocus,
				visH:       railVisH,
				inModal:    false,
				onSelect:   p.onSelect,
				onActivate: p.onActivate,
			}),
		)
	}

	shellChildren := make([]m.Node, 0, 3)
	if rail != nil {
		shellChildren = append(shellChildren, rail)
	}
	shellChildren = append(shellChildren, content)
	if drawerModal != nil {
		shellChildren = append(shellChildren, drawerModal)
	}

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Row().Clip(),
	}, shellChildren...)
})
