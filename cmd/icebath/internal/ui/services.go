package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
)

const (
	rpcMetaLabelW      = 11  // Fits "Procedure" and "Call type" with breathing room.
	rpcNarrowSplitW    = 124 // Below this width, split mid and right columns evenly.
	rpcNarrowActionsW  = 110 // Below this width, shorten invoke/reset labels and hide reset while running.
	rpcCompactPaneW    = 105 // Below this width, collapse Request and Response into a tabbed right pane.
	rpcSinglePaneW     = 88  // Below this width, collapse Services, Request, and Response into a single pane.
	rpcCompactListColW = 24  // Compact Services column width for 88 <= winW < 105.
	rpcSchemaStackW    = 38  // Below this right-pane width, stack schema labels above values.
)

type servicesProps struct {
	app          *state.App
	layout       Layout
	paneW        int
	embedded     bool
	focusSeq     uint64
	linkRev      uint64
	profile      string
	services     []state.RPCService
	selected     string
	onSelect     func(string)
	setRPCEscape func(func() bool)
	onSubContext func(string)
}

type svcRow struct {
	Key      string
	Label    string
	Category string
	Service  state.RPCService
	IsHeader bool
	IsSpacer bool
}

type rpcServicesListProps struct {
	id          string
	items       []svcRow
	selectedIdx int
	selectedKey string
	filterText  string
	resetSeq    uint64
	layout      Layout
	autoFocus   bool
	singlePane  bool
	visH        int
	onSelect    func(int, svcRow)
	onActivate  func(int, svcRow)
}

var rpcServicesListComp = m.Component(func(c *m.Ctx, p rpcServicesListProps) m.Node {
	th := m.UseTheme(c)
	appHandle := m.UseApp(c)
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

	// Claim one-shot mount focus in UseLayoutEffect to avoid a 1-frame focus flash.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.autoFocus && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus(focus.ID)
		}
		return nil
	}, m.OnMount)

	isNonSel := func(r svcRow) bool { return r.IsHeader || r.IsSpacer }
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
	if selIdx < 0 || selIdx >= len(p.items) || isNonSel(p.items[selIdx]) {
		selIdx = firstSel
	}
	selKey := p.selectedKey
	if selKey == "" && selIdx >= 0 && selIdx < len(p.items) {
		selKey = p.items[selIdx].Key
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
	// movement, keyboard reveal, filter change, or viewport resize - never fighting OnWheel scrolling.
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

	jumpSel := func(target int) {
		if len(p.items) == 0 {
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
	selBG := unfocusedSelBG(th)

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
			}, listGroupHeader(L, th, r.Label)))
			continue
		}

		selected := i == selIdx
		nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
		if selected && rowFocused {
			nameSt = nameSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
		} else if selected {
			nameSt = nameSt.FGColor(th.FGHighlight).BGColor(selBG)
		}
		parts := []m.Node{m.Text(r.Label, nameSt)}
		if p.singlePane {
			chevSt := m.NewStyle().Fixed().FGColor(th.FGSecondary).NoWrapText()
			if selected && rowFocused {
				chevSt = chevSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
			} else if selected {
				chevSt = chevSt.FGColor(th.FGSecondaryHover).BGColor(selBG)
			}
			parts = append(parts, m.Text("›", chevSt))
		}
		rowContent := listRowFocus(L, th, selected, rowFocused, rowRightPad,
			m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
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
				jumpSel(selIdx + max(1, visH/2))
			case m.KeyPageUp:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				jumpSel(selIdx - max(1, visH/2))
			case m.KeyEnter, m.KeySpace:
				if selIdx >= 0 && selIdx < len(p.items) && !isNonSel(p.items[selIdx]) {
					ev.StopPropagation()
					ev.PreventDefault()
					if p.onActivate != nil {
						p.onActivate(selIdx, p.items[selIdx])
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

type rpcCallState struct {
	mu          sync.Mutex
	seq         uint64
	seqAtomic   atomic.Uint64
	rollbackSeq uint64
	cancel      context.CancelFunc
	startedAt   time.Time
}

type rpcRespState struct {
	seq       uint64
	invokeSeq uint64
	text      string
	meta      string
	header    string
	err       string
	count     int
	running   bool
	focusSeq  uint64
	switchSeq uint64
}

func clearInterruptedRPCResp(prev rpcRespState) rpcRespState {
	next := prev
	next.running = false
	if next.text == "" && next.err == "" {
		return rpcRespState{seq: prev.seq}
	}
	if next.count > 0 {
		word := "msgs"
		if next.count == 1 {
			word = "msg"
		}
		summary := fmt.Sprintf("%d %s · Interrupted", next.count, word)
		next.header = summary
		next.meta = summary
	} else {
		next.header = "Interrupted"
		next.meta = "Interrupted"
	}
	return next
}

var servicesComp = m.Component(func(c *m.Ctx, p servicesProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	clip := m.UseClipboard(c)
	globalModalOpen := useAnyUIModalOpen(c)
	anyModalOpen := globalModalOpen || anyUIModalOpen()
	modalClosing, postModalTick := useSysModalCloseDelay(c, anyModalOpen)
	L := p.layout
	link := m.UseStore(c, p.app.Link)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	offline := p.app.Client() == nil && link.Phase != state.PhaseConnecting

	winW := p.paneW
	if winW <= 0 {
		winW = win.W
	}
	if winW <= 0 {
		winW = 180
	}
	singlePane := winW < rpcSinglePaneW
	twoPane := !singlePane && winW < rpcCompactPaneW
	narrowActions := !singlePane && !twoPane && winW < rpcNarrowActionsW
	layoutMode := "wide"
	if singlePane {
		layoutMode = "single"
	} else if twoPane {
		layoutMode = "two"
	}

	filter, setFilter := m.UseState(c, "")
	narrowPane, setNarrowPane := m.UseState(c, "services")
	methodIdx, setMethodIdx := m.UseState(c, 0)
	reqJSON, setReqJSON := m.UseState(c, "{}")
	resp, updateResp := m.UseUpdater(c, rpcRespState{})
	respText := resp.text
	respMeta := resp.meta
	respHeader := resp.header
	respErr := resp.err
	running := resp.running
	respFocusSeq := resp.focusSeq
	pendingRespSwitchSeq := resp.switchSeq
	filterFocused, setFilterFocused := m.UseState(c, false)
	reqFocused, setReqFocused := m.UseState(c, false)
	respFocused, setRespFocused := m.UseState(c, false)
	svcListFocused, setSvcListFocused := m.UseState(c, false)
	methListFocused, setMethListFocused := m.UseState(c, false)
	svcListAutoFocus, setSvcListAutoFocus := m.UseState(c, !anyModalOpen && !p.embedded)
	focusTick, bumpFocusTick := m.UseUpdater(c, uint64(0))
	profileResetSeq, bumpProfileResetSeq := m.UseUpdater(c, uint64(0))
	reqResetSeq, bumpReqResetSeq := m.UseUpdater(c, uint64(0))
	callRef := m.UseRef(c, &rpcCallState{})
	runningRef := m.UseRef(c, false)
	prevRunningRef := m.UseRef(c, running)
	prevRespNonEmptyRef := m.UseRef(c, respText != "")
	prevRespErrRef := m.UseRef(c, respErr != "")
	prevLayoutModeRef := m.UseRef(c, layoutMode)
	respTextRef := m.UseRef(c, "")
	cancelFocusedRef := m.UseRef(c, false)
	copyFocusedRef := m.UseRef(c, false)
	resetFocusedRef := m.UseRef(c, false)
	invokeFocusedRef := m.UseRef(c, &atomic.Bool{})
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	respScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	respErrScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	respSchemaScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	linkInvokeFocusedRef := m.UseRef(c, false)
	linkPaneFocusedRef := m.UseRef(c, false)
	prevCurSvcNameRef := m.UseRef(c, "")
	setRPCEscapeRef := m.UseRef(c, p.setRPCEscape)
	onSubContextRef := m.UseRef(c, p.onSubContext)
	singlePaneRef := m.UseRef(c, &atomic.Bool{})
	twoPaneRef := m.UseRef(c, &atomic.Bool{})
	inRespPaneRef := m.UseRef(c, &atomic.Bool{})
	narrowPaneRef := m.UseRef(c, &uiAtomicString{})
	requestPaneFocusIDRef := m.UseRef(c, func() string { return "rpc-pane-request" })
	pendingFocusIDRef := m.UseRef(c, &uiAtomicString{})
	forceRefocusRef := m.UseRef(c, false)
	clearPendingFocus := func() {
		pendingFocusIDRef.Current.Store("")
		forceRefocusRef.Current = false
	}
	offlineRef := m.UseRef(c, false)
	canInvokeRef := m.UseRef(c, false)
	offlineRef.Current = offline
	runningRef.Current = running
	respTextRef.Current = respText
	setRPCEscapeRef.Current = p.setRPCEscape
	onSubContextRef.Current = p.onSubContext
	singlePaneRef.Current.Store(singlePane)
	twoPaneRef.Current.Store(twoPane)
	inRespPaneRef.Current.Store(narrowPane == "response")
	narrowPaneRef.Current.Store(narrowPane)
	filterFocusedRef := m.UseRef(c, &atomic.Bool{})
	svcListFocusedRef := m.UseRef(c, &atomic.Bool{})
	reqPaneFocusedRef := m.UseRef(c, &atomic.Bool{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	initFocusedRef := m.UseRef(c, p.embedded)
	markInitFocused := func() {
		initFocusedRef.Current = true
		if svcListAutoFocus {
			setSvcListAutoFocus(false)
		}
	}
	reqFocusedRef := m.UseRef(c, false)
	respFocusedRef := m.UseRef(c, false)
	focusChangeSeqRef := m.UseRef(c, &atomic.Uint64{})
	invokedFocusSeqRef := m.UseRef(c, &atomic.Uint64{})
	autoInvokeFocusRef := m.UseRef(c, &atomic.Bool{})
	skipNextSvcListClearRef := m.UseRef(c, &atomic.Bool{})
	bumpFocusChangeSeq := func() {
		autoInvokeFocusRef.Current.Store(false)
		focusChangeSeqRef.Current.Add(1)
	}
	appliedRespFocusSeqRef := m.UseRef(c, uint64(0))
	appliedRespSwitchSeqRef := m.UseRef(c, uint64(0))

	filterVisible := !singlePane || (narrowPane != "request" && narrowPane != "response")
	svcVisible := filterVisible
	reqVisible := !(singlePane && narrowPane != "request") && !(twoPane && narrowPane == "response")
	respVisible := !(singlePane && narrowPane != "response") && !(twoPane && narrowPane != "response")

	// Hand off focus before focus repair when rpc-cancel-btn unmounts as an active RPC finishes.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() || modalClosing {
			return nil
		}
		wasRunning := prevRunningRef.Current
		prevRunningRef.Current = running
		if wasRunning && !running && cancelFocusedRef.Current {
			cancelFocusedRef.Current = false
			if appHandle.SetFocus != nil {
				if respText != "" {
					if (singlePane || twoPane) && narrowPane != "response" {
						pendingFocusIDRef.Current.Store("rpc-resp-scroll")
						appHandle.SetFocus("rpc-pane-response")
						setNarrowPane("response")
					} else {
						appHandle.SetFocus("rpc-resp-scroll")
					}
				} else if reqVisible {
					if canInvokeRef.Current {
						appHandle.SetFocus("rpc-invoke-btn")
					} else {
						appHandle.SetFocus(requestPaneFocusIDRef.Current())
					}
				} else if respVisible {
					appHandle.SetFocus("rpc-resp-empty")
				}
			}
			return nil
		}
		if !running {
			autoInvokeFocusRef.Current.Store(false)
			cancelFocusedRef.Current = false
		}
		return nil
	}, running, respText != "", singlePane, twoPane, narrowPane, reqVisible, respVisible, offline, anyModalOpen, modalClosing, postModalTick)

	cancelCall := func(invalidate bool) {
		cs := callRef.Current
		cs.mu.Lock()
		fn := cs.cancel
		cs.cancel = nil
		var nextSeq uint64
		if invalidate {
			cs.seq++
			nextSeq = cs.seq
			cs.seqAtomic.Store(nextSeq)
		}
		cs.mu.Unlock()
		runningRef.Current = false
		autoInvokeFocusRef.Current.Store(false)
		if fn != nil {
			fn()
		}
		if invalidate {
			updateResp(func(prev rpcRespState) rpcRespState {
				if prev.seq > nextSeq {
					return prev
				}
				prev.seq = nextSeq
				prev.running = false
				return prev
			})
		}
	}

	cancelActiveCall := func() {
		cs := callRef.Current
		cs.mu.Lock()
		fn := cs.cancel
		cs.cancel = nil
		startedAt := cs.startedAt
		cs.seq++
		cancelSeq := cs.seq
		cs.seqAtomic.Store(cancelSeq)
		cs.mu.Unlock()
		runningRef.Current = false
		autoInvokeFocusRef.Current.Store(false)
		if fn != nil {
			fn()
		}
		var took time.Duration
		if !startedAt.IsZero() {
			took = time.Since(startedAt)
		}
		elapsed := formatRPCDuration(took)
		updateResp(func(prev rpcRespState) rpcRespState {
			if prev.seq > cancelSeq || !prev.running {
				return prev
			}
			prev.seq = cancelSeq
			prev.running = false
			if prev.count > 0 {
				word := "msgs"
				if prev.count == 1 {
					word = "msg"
				}
				prev.header = fmt.Sprintf("%d %s · Canceled", prev.count, word)
				prev.meta = fmt.Sprintf("%d %s · Canceled after %s", prev.count, word, elapsed)
				if prev.text != "" {
					prev.focusSeq = cancelSeq
				}
			} else {
				prev.header = "Canceled"
				prev.meta = fmt.Sprintf("Canceled after %s", elapsed)
			}
			return prev
		})
	}

	tryCancelActiveCall := func() bool {
		cs := callRef.Current
		cs.mu.Lock()
		active := cs.cancel != nil
		cs.mu.Unlock()
		if !active {
			runningRef.Current = false
			return false
		}
		if cancelFocusedRef.Current && appHandle.SetFocus != nil {
			cancelFocusedRef.Current = false
			if respTextRef.Current != "" {
				if singlePaneRef.Current.Load() || twoPaneRef.Current.Load() {
					pendingFocusIDRef.Current.Store("rpc-resp-scroll")
					appHandle.SetFocus("rpc-pane-response")
					setNarrowPane("response")
				} else {
					appHandle.SetFocus("rpc-resp-scroll")
				}
			} else if !offlineRef.Current && canInvokeRef.Current {
				appHandle.SetFocus("rpc-invoke-btn")
			} else {
				appHandle.SetFocus(requestPaneFocusIDRef.Current())
			}
		}
		cancelActiveCall()
		return true
	}

	handleRPCEscape := func() bool {
		if tryCancelActiveCall() {
			return true
		}
		if !paneFocusedRef.Current.Load() {
			return false
		}
		if singlePaneRef.Current.Load() {
			switch narrowPaneRef.Current.Load() {
			case "response":
				pendingFocusIDRef.Current.Store(requestPaneFocusIDRef.Current())
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-request")
				}
				setNarrowPane("request")
				return true
			case "request":
				pendingFocusIDRef.Current.Store("rpc-services-list")
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-services")
				}
				setNarrowPane("services")
				return true
			}
		} else if twoPaneRef.Current.Load() {
			if narrowPaneRef.Current.Load() == "response" {
				pendingFocusIDRef.Current.Store(requestPaneFocusIDRef.Current())
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-request")
				}
				setNarrowPane("request")
				return true
			}
		}
		return false
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			cancelCall(true)
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if setRPCEscapeRef.Current == nil {
			return nil
		}
		setRPCEscapeRef.Current(handleRPCEscape)
		return func() {
			if setRPCEscapeRef.Current != nil {
				setRPCEscapeRef.Current(nil)
			}
		}
	}, p.setRPCEscape != nil)

	filtered := m.UseMemo(c, func() []state.RPCService {
		q := strings.ToLower(strings.TrimSpace(filter))
		if q == "" {
			return p.services
		}
		var out []state.RPCService
		for _, s := range p.services {
			if strings.Contains(strings.ToLower(s.Short+" "+serviceDisplayName(s.Short)+" "+s.FullName+" "+s.Category), q) {
				out = append(out, s)
			}
		}
		return out
	}, p.services, filter)

	// Clear an active filter when an external selection (such as Command Palette) picks a hidden service.
	m.UseEffect(c, func() m.Cleanup {
		if p.selected == "" || strings.TrimSpace(filter) == "" {
			return nil
		}
		inAll := false
		for _, s := range p.services {
			if s.FullName == p.selected {
				inAll = true
				break
			}
		}
		if !inAll {
			return nil
		}
		for _, s := range filtered {
			if s.FullName == p.selected {
				return nil
			}
		}
		setFilter("")
		return nil
	}, p.selected)

	// Clear stale focus flags when compact pane switches or empty filters unmount controls.
	layoutTransition := layoutMode != prevLayoutModeRef.Current
	m.UseEffect(c, func() m.Cleanup {
		if layoutTransition || anyModalOpen || anyUIModalOpen() {
			return nil
		}
		if !svcVisible {
			filterFocusedRef.Current.Store(false)
			setFilterFocused(false)
			svcListFocusedRef.Current.Store(false)
			setSvcListFocused(false)
		} else if len(filtered) == 0 {
			svcListFocusedRef.Current.Store(false)
			setSvcListFocused(false)
		}
		if !reqVisible {
			reqPaneFocusedRef.Current.Store(false)
			reqFocusedRef.Current = false
			setReqFocused(false)
			setMethListFocused(false)
			cancelFocusedRef.Current = false
			resetFocusedRef.Current = false
			invokeFocusedRef.Current.Store(false)
		}
		if !respVisible || (respText == "" && respErr == "") {
			copyFocusedRef.Current = false
		}
		if !respVisible {
			respFocusedRef.Current = false
			setRespFocused(false)
		}
		return nil
	}, singlePane, twoPane, narrowPane, len(filtered) == 0, respText == "" && respErr == "", anyModalOpen, layoutTransition)

	svcRows := m.UseMemo(c, func() []svcRow {
		var grouped [][]svcRow
		groupIdx := make(map[string]int)
		for _, s := range filtered {
			cat := cmp.Or(s.Category, "Other")
			idx, ok := groupIdx[cat]
			if !ok {
				idx = len(grouped)
				groupIdx[cat] = idx
				grouped = append(grouped, []svcRow{{
					Key:      "__grp__:" + cat,
					Label:    cat,
					Category: cat,
					IsHeader: true,
				}})
			}
			grouped[idx] = append(grouped[idx], svcRow{
				Key:      s.FullName,
				Label:    serviceDisplayName(s.Short),
				Category: cat,
				Service:  s,
			})
		}
		var rows []svcRow
		for i, items := range grouped {
			if i > 0 && len(items) > 0 {
				rows = append(rows, svcRow{
					Key:      "__spc__:" + items[0].Category,
					Category: items[0].Category,
					IsSpacer: true,
				})
			}
			rows = append(rows, items...)
		}
		return rows
	}, filtered)

	var curSvc *state.RPCService
	for i := range filtered {
		if filtered[i].FullName == p.selected {
			curSvc = &filtered[i]
			break
		}
	}
	if curSvc == nil && len(filtered) > 0 {
		curSvc = &filtered[0]
	}

	isNonSelectable := func(r svcRow) bool { return r.IsHeader || r.IsSpacer }
	selIdx := -1
	firstSelectable := -1
	for i, r := range svcRows {
		if isNonSelectable(r) {
			continue
		}
		if firstSelectable < 0 {
			firstSelectable = i
		}
		if curSvc != nil && r.Service.FullName == curSvc.FullName {
			selIdx = i
			break
		}
	}
	if selIdx < 0 && firstSelectable >= 0 {
		selIdx = firstSelectable
	}
	selectServiceAt := func(idx int) {
		if idx < 0 || idx >= len(svcRows) || isNonSelectable(svcRows[idx]) {
			return
		}
		r := svcRows[idx]
		switching := curSvc == nil || r.Service.FullName != curSvc.FullName
		if p.selected != r.Service.FullName {
			clearPendingFocus()
			if p.onSelect != nil {
				p.onSelect(r.Service.FullName)
			}
		}
		if !switching {
			return
		}
		clearPendingFocus()
		setMethodIdx(0)
		setMethListFocused(false)
		if twoPane && narrowPane == "response" {
			setNarrowPane("request")
		}
	}

	clampedMethodIdx := 0
	var curMethod *state.RPCMethod
	if curSvc != nil && len(curSvc.Methods) > 0 {
		clampedMethodIdx = min(max(0, methodIdx), len(curSvc.Methods)-1)
		curMethod = &curSvc.Methods[clampedMethodIdx]
	}

	curSvcName := ""
	if curSvc != nil {
		curSvcName = curSvc.FullName
	}

	servicesPaneFocusID := func() string {
		if len(filtered) > 0 {
			return "rpc-services-list"
		}
		return "svc-filter"
	}
	requestPaneFocusID := func() string {
		if curSvcName != "" && curSvc != nil && len(curSvc.Methods) > 0 {
			return "rpc-methods-" + curSvcName
		}
		if curSvc != nil {
			return "rpc-req-json"
		}
		if singlePane || twoPane {
			return "rpc-pane-request"
		}
		return servicesPaneFocusID()
	}
	requestPaneFocusIDRef.Current = requestPaneFocusID
	responsePaneFocusID := func() string {
		if respText != "" {
			return "rpc-resp-scroll"
		}
		return "rpc-resp-empty"
	}

	// Resolve deferred pane focus after narrow pane or breakpoint layout transitions mount the target widget,
	// and apply one-shot initial focus if the view mounted while a modal overlay was open.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if narrowPane != "services" {
			skipNextSvcListClearRef.Current.Store(false)
		}
		layoutChanged := layoutMode != prevLayoutModeRef.Current
		prevLayoutModeRef.Current = layoutMode
		if layoutChanged {
			wasFilter := filterFocusedRef.Current.Load()
			wasSvcList := svcListFocusedRef.Current.Load()
			wasReq := reqPaneFocusedRef.Current.Load() || reqFocusedRef.Current || invokeFocusedRef.Current.Load() || cancelFocusedRef.Current || resetFocusedRef.Current
			wasResp := respFocusedRef.Current || copyFocusedRef.Current
			wasPaneFocused := paneFocusedRef.Current.Load() || wasFilter || wasSvcList || wasReq || wasResp
			if wasPaneFocused {
				targetPane := narrowPane
				switch {
				case wasResp:
					targetPane = "response"
				case wasReq:
					targetPane = "request"
				case wasFilter || wasSvcList:
					targetPane = "services"
				}
				if singlePane {
					if targetPane != "request" && targetPane != "response" {
						targetPane = "services"
					}
					if narrowPane != targetPane {
						setNarrowPane(targetPane)
					}
				} else if twoPane {
					if (targetPane == "response" || targetPane == "request") && narrowPane != targetPane {
						setNarrowPane(targetPane)
					}
				}
				if pendingFocusIDRef.Current.Load() == "" {
					switch targetPane {
					case "response":
						if respText != "" {
							pendingFocusIDRef.Current.Store("rpc-resp-scroll")
						} else if respErr != "" || singlePane || twoPane {
							pendingFocusIDRef.Current.Store("rpc-resp-empty")
						} else if curSvc != nil {
							pendingFocusIDRef.Current.Store(requestPaneFocusID())
						} else {
							pendingFocusIDRef.Current.Store(servicesPaneFocusID())
						}
					case "request":
						if curSvc != nil {
							if reqFocusedRef.Current {
								pendingFocusIDRef.Current.Store("rpc-req-json")
							} else if invokeFocusedRef.Current.Load() {
								pendingFocusIDRef.Current.Store("rpc-invoke-btn")
							} else {
								pendingFocusIDRef.Current.Store(requestPaneFocusID())
							}
						} else if singlePane || twoPane {
							pendingFocusIDRef.Current.Store("rpc-pane-request")
						} else {
							pendingFocusIDRef.Current.Store(servicesPaneFocusID())
						}
					default:
						if wasFilter {
							pendingFocusIDRef.Current.Store("svc-filter")
						} else {
							pendingFocusIDRef.Current.Store(servicesPaneFocusID())
						}
					}
				}
			}
		}
		if anyModalOpen || anyUIModalOpen() || modalClosing {
			if svcListAutoFocus {
				setSvcListAutoFocus(false)
			}
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			lastFocusSeqRef.Current = p.focusSeq
			initFocusedRef.Current = true
			clearPendingFocus()
			if svcListAutoFocus {
				setSvcListAutoFocus(false)
			}
			if appHandle.SetFocus != nil {
				switch {
				case singlePane && narrowPane == "response":
					appHandle.SetFocus(responsePaneFocusID())
				case singlePane && narrowPane == "request":
					if curSvc != nil {
						appHandle.SetFocus(requestPaneFocusID())
					} else {
						appHandle.SetFocus("rpc-pane-request")
					}
				case twoPane && narrowPane == "response":
					appHandle.SetFocus(responsePaneFocusID())
				default:
					appHandle.SetFocus(servicesPaneFocusID())
				}
			}
			return nil
		}
		if !initFocusedRef.Current {
			initFocusedRef.Current = true
			if svcListAutoFocus {
				setSvcListAutoFocus(false)
			}
			if !p.embedded && !layoutChanged && pendingFocusIDRef.Current.Load() == "" && appHandle.SetFocus != nil && (!singlePane || narrowPane == "services") {
				appHandle.SetFocus(servicesPaneFocusID())
				return nil
			}
		}
		target := pendingFocusIDRef.Current.Load()
		if target == "" {
			forceRefocusRef.Current = false
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		if singlePane {
			if (target == "rpc-services-list" || target == "svc-filter") && narrowPane != "services" {
				return nil
			}
			if (strings.HasPrefix(target, "rpc-methods-") || target == "rpc-req-json" || target == "rpc-invoke-btn" || target == "rpc-pane-request") && narrowPane != "request" {
				return nil
			}
			if (target == "rpc-resp-scroll" || target == "rpc-resp-empty") && narrowPane != "response" {
				return nil
			}
		} else if twoPane {
			if (strings.HasPrefix(target, "rpc-methods-") || target == "rpc-req-json" || target == "rpc-invoke-btn" || target == "rpc-pane-request") && narrowPane == "response" {
				return nil
			}
			if (target == "rpc-resp-scroll" || target == "rpc-resp-empty") && narrowPane != "response" {
				return nil
			}
		}
		origTarget := target
		if strings.HasPrefix(target, "rpc-methods-") {
			target = requestPaneFocusID()
		} else if target == "rpc-req-json" && curSvc == nil {
			target = requestPaneFocusID()
		} else if target == "rpc-resp-empty" || target == "rpc-resp-scroll" {
			target = responsePaneFocusID()
			if target == "rpc-resp-empty" && !singlePane && !twoPane && respErr == "" {
				if curSvc != nil {
					target = requestPaneFocusID()
				} else {
					target = servicesPaneFocusID()
				}
			}
		} else if target == "rpc-invoke-btn" && (offline || curSvc == nil || curMethod == nil || curMethod.ClientStr) {
			if singlePane {
				target = requestPaneFocusID()
			} else {
				target = servicesPaneFocusID()
			}
		}
		pendingFocusIDRef.Current.ClearIf(origTarget)
		if target == "rpc-services-list" && len(filtered) == 0 {
			target = "svc-filter"
		}
		if forceRefocusRef.Current {
			forceRefocusRef.Current = false
			if appHandle.Blur != nil {
				appHandle.Blur()
			}
		}
		appHandle.SetFocus(target)
		return nil
	}, singlePane, twoPane, narrowPane, curSvcName, respText != "", respErr != "", len(filtered), offline, anyModalOpen, modalClosing, postModalTick, focusTick, p.focusSeq)

	m.UseEffect(c, func() m.Cleanup {
		prevSvc := prevCurSvcNameRef.Current
		prevCurSvcNameRef.Current = curSvcName
		setMethodIdx(0)
		setMethListFocused(false)
		if prevSvc != "" && prevSvc != curSvcName {
			wasRespPane := (singlePane || twoPane) && narrowPane == "response"
			if wasRespPane {
				if paneFocusedRef.Current.Load() && !anyModalOpen && !anyUIModalOpen() && !filterFocusedRef.Current.Load() && !svcListFocusedRef.Current.Load() && appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-request")
				}
				setNarrowPane("request")
			}
			if paneFocusedRef.Current.Load() && (reqPaneFocusedRef.Current.Load() || (wasRespPane && !filterFocusedRef.Current.Load() && !svcListFocusedRef.Current.Load())) {
				pendingFocusIDRef.Current.Store(requestPaneFocusID())
				bumpFocusTick(func(n uint64) uint64 { return n + 1 })
			}
		}
		return nil
	}, curSvcName)

	m.UseEffect(c, func() m.Cleanup {
		if !singlePane && !twoPane && (respFocusedRef.Current || copyFocusedRef.Current) {
			pendingFocusIDRef.Current.Store(requestPaneFocusID())
			bumpFocusTick(func(n uint64) uint64 { return n + 1 })
		}
		cancelCall(true)
		if curMethod != nil {
			setReqJSON(state.SampleRequestJSON(curMethod.Desc))
		} else {
			setReqJSON("{}")
		}
		updateResp(func(prev rpcRespState) rpcRespState { return rpcRespState{seq: prev.seq} })
		respFocusedRef.Current = false
		copyFocusedRef.Current = false
		setRespFocused(false)
		pendingFocusIDRef.Current.ClearIf("rpc-resp-scroll", "rpc-resp-empty")
		return nil
	}, curSvcName, clampedMethodIdx, profileResetSeq)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if prevLayoutLinkRevRef.Current != p.linkRev || prevLayoutProfileRef.Current != p.profile || prevLayoutProfileSwitchSeqRef.Current != profileSwitchSeq {
			prevLayoutLinkRevRef.Current = p.linkRev
			prevLayoutProfileRef.Current = p.profile
			prevLayoutProfileSwitchSeqRef.Current = profileSwitchSeq
			linkInvokeFocusedRef.Current = linkInvokeFocusedRef.Current || invokeFocusedRef.Current.Load()
			linkPaneFocusedRef.Current = linkPaneFocusedRef.Current || paneFocusedRef.Current.Load()
		}
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	// Hand off focus before focus repair when rpc-invoke-btn becomes hard-disabled while focused
	// (e.g. PhaseConnecting to PhaseFailed, or switching to a nil/client-streaming method).
	m.UseLayoutEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() || modalClosing {
			return nil
		}
		if !running && (offline || curMethod == nil || curMethod.ClientStr) && invokeFocusedRef.Current.Load() {
			invokeFocusedRef.Current.Store(false)
			linkInvokeFocusedRef.Current = false
			fallback := servicesPaneFocusID()
			if reqVisible {
				fallback = requestPaneFocusID()
			} else if (singlePane || twoPane) && narrowPane == "response" {
				fallback = responsePaneFocusID()
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(fallback)
			}
		}
		return nil
	}, offline, running, curMethod == nil, curMethod != nil && curMethod.ClientStr, reqVisible, singlePane, twoPane, narrowPane, anyModalOpen, modalClosing, postModalTick)

	// Hand off focus before focus repair when rpc-reset-btn unmounts on narrow resize
	// during an active RPC or disables on a nil/client-streaming method.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() || modalClosing {
			return nil
		}
		if !reqVisible {
			resetFocusedRef.Current = false
			return nil
		}
		if resetFocusedRef.Current && ((running && narrowActions) || curMethod == nil || curMethod.ClientStr) {
			resetFocusedRef.Current = false
			if appHandle.SetFocus != nil {
				if !offline && curMethod != nil && !curMethod.ClientStr {
					appHandle.SetFocus("rpc-invoke-btn")
				} else {
					appHandle.SetFocus(requestPaneFocusID())
				}
			}
		}
		return nil
	}, running, narrowActions, curMethod == nil || curMethod.ClientStr, reqVisible, offline, anyModalOpen, modalClosing, postModalTick)

	// Cancel in-flight RPCs and clear stale state when the daemon link or active profile changes.
	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		if prevLinkRevRef.Current == p.linkRev && prevProfileRef.Current == p.profile && prevProfileSwitchSeqRef.Current == profileSwitchSeq {
			return nil
		}
		resetPendingThisCommit = true
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		wasInvokeFocused := invokeFocusedRef.Current.Load() || linkInvokeFocusedRef.Current
		wasPaneFocused := paneFocusedRef.Current.Load() || linkPaneFocusedRef.Current
		linkInvokeFocusedRef.Current = false
		linkPaneFocusedRef.Current = false
		pendingFocusIDRef.Current.ClearIf("rpc-resp-scroll", "rpc-resp-empty")
		if profileChanged {
			if p.onSelect != nil {
				p.onSelect("")
			}
			setFilter("")
			setMethodIdx(0)
			setMethListFocused(false)
			setNarrowPane("services")
			if curSvc != nil && filter == "" && len(curSvc.Methods) > 0 {
				setReqJSON(state.SampleRequestJSON(curSvc.Methods[0].Desc))
			} else {
				setReqJSON("{}")
			}
			reqFocusedRef.Current = false
			setReqFocused(false)
			reqPaneFocusedRef.Current.Store(false)
			cancelFocusedRef.Current = false
			resetFocusedRef.Current = false
			invokeFocusedRef.Current.Store(false)
			filterFocusedRef.Current.Store(false)
			setFilterFocused(false)
			svcListFocusedRef.Current.Store(false)
			setSvcListFocused(false)
			bumpProfileResetSeq(func(n uint64) uint64 { return n + 1 })
			if wasPaneFocused {
				forceRefocusRef.Current = true
				pendingFocusIDRef.Current.Store("rpc-services-list")
				bumpFocusTick(func(n uint64) uint64 { return n + 1 })
			} else {
				forceRefocusRef.Current = false
			}
		} else if respFocusedRef.Current || copyFocusedRef.Current {
			modalOpen := anyModalOpen || anyUIModalOpen()
			if singlePaneRef.Current.Load() || twoPaneRef.Current.Load() {
				if inRespPaneRef.Current.Load() {
					pendingFocusIDRef.Current.Store("rpc-resp-empty")
					bumpFocusTick(func(n uint64) uint64 { return n + 1 })
					if !modalOpen && appHandle.SetFocus != nil {
						appHandle.SetFocus("rpc-pane-response")
					}
				}
			} else {
				fallback := servicesPaneFocusID()
				if !offline && p.app.Client() != nil && curSvc != nil && curMethod != nil && !curMethod.ClientStr {
					fallback = "rpc-invoke-btn"
				}
				if modalOpen {
					pendingFocusIDRef.Current.Store(fallback)
					bumpFocusTick(func(n uint64) uint64 { return n + 1 })
				} else if appHandle.SetFocus != nil {
					appHandle.SetFocus(fallback)
				}
			}
		} else if p.app.Client() == nil && wasInvokeFocused {
			modalOpen := anyModalOpen || anyUIModalOpen()
			fallback := servicesPaneFocusID()
			if reqVisible {
				fallback = requestPaneFocusID()
			} else if singlePaneRef.Current.Load() && inRespPaneRef.Current.Load() {
				fallback = responsePaneFocusID()
			}
			if modalOpen {
				pendingFocusIDRef.Current.Store(fallback)
				bumpFocusTick(func(n uint64) uint64 { return n + 1 })
			} else if appHandle.SetFocus != nil {
				appHandle.SetFocus(fallback)
			}
		}
		cancelCall(true)
		updateResp(func(prev rpcRespState) rpcRespState { return rpcRespState{seq: prev.seq} })
		respFocusedRef.Current = false
		copyFocusedRef.Current = false
		if p.app.Client() == nil {
			invokeFocusedRef.Current.Store(false)
		}
		setRespFocused(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if running || runningRef.Current {
			cs := callRef.Current
			cs.mu.Lock()
			startedAtRollback := cs.rollbackSeq
			cs.mu.Unlock()
			if startedAtRollback != rollbackSeq {
				cancelCall(true)
				updateResp(clearInterruptedRPCResp)
			}
		}
		return nil
	}, rollbackSeq)

	highlightedChunks := m.UseMemo(c, func() [][][]m.Span {
		if respText == "" {
			return nil
		}
		chunks := strings.Split(respText, "\n---\n")
		out := make([][][]m.Span, len(chunks))
		for i, chunk := range chunks {
			out[i] = m.Highlight(strings.TrimSuffix(chunk, "\n"), "json", th)
		}
		return out
	}, respText, th)

	// Focus the response viewport only after the focusable ScrollView commits,
	// avoiding races against the empty placeholder and focus theft during long streams.
	hasRespOutput := respText != "" || respErr != ""
	cannotInvoke := curMethod == nil || curMethod.ClientStr || offline
	canInvokeRef.Current = !cannotInvoke
	rpcSubCtx := "rpc:empty"
	switch {
	case filterVisible && filterFocused:
		if running && filter == "" {
			rpcSubCtx = "rpc:filter:running"
		} else {
			rpcSubCtx = "rpc:filter"
		}
	case reqVisible && reqFocused:
		switch {
		case running:
			rpcSubCtx = "rpc:input:running"
		case cannotInvoke:
			rpcSubCtx = "rpc:input:clientstr"
		default:
			rpcSubCtx = "rpc:input:ready"
		}
	case running && hasRespOutput && !(singlePane && narrowPane == "services"):
		rpcSubCtx = "rpc:running:copy"
	case running:
		rpcSubCtx = "rpc:running"
	case singlePane && narrowPane == "services":
		if svcListFocused && len(filtered) > 0 {
			rpcSubCtx = "rpc:services:narrow"
		} else {
			rpcSubCtx = "rpc:services:narrow:bar"
		}
	case cannotInvoke && hasRespOutput:
		rpcSubCtx = "rpc:clientstr:copy"
	case cannotInvoke:
		rpcSubCtx = "rpc:clientstr"
	case hasRespOutput:
		rpcSubCtx = "rpc:ready"
	}
	if !running && ((singlePane && narrowPane != "services") || (twoPane && narrowPane == "response")) {
		rpcSubCtx += ":back"
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if onSubContextRef.Current != nil {
			onSubContextRef.Current(rpcSubCtx)
		}
		return nil
	}, rpcSubCtx, p.onSubContext != nil)
	// Auto-switch narrow Request view to Response once an RPC produces output or completes,
	// unless the user is on Services in singlePane, moved focus after invoking, or has a modal open.
	m.UseEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() {
			return nil
		}
		if pendingRespSwitchSeq == 0 || pendingRespSwitchSeq == appliedRespSwitchSeqRef.Current {
			return nil
		}
		appliedRespSwitchSeqRef.Current = pendingRespSwitchSeq
		if !(singlePane || twoPane) || narrowPane == "response" {
			return nil
		}
		if singlePane && narrowPane != "request" {
			return nil
		}
		if !paneFocusedRef.Current.Load() ||
			focusChangeSeqRef.Current.Load() != invokedFocusSeqRef.Current.Load() ||
			cancelFocusedRef.Current || resetFocusedRef.Current || copyFocusedRef.Current {
			return nil
		}
		if !filterFocusedRef.Current.Load() && !svcListFocusedRef.Current.Load() {
			if !hasRespOutput {
				pendingFocusIDRef.Current.Store("rpc-resp-empty")
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("rpc-pane-response")
			}
		}
		setNarrowPane("response")
		return nil
	}, pendingRespSwitchSeq, singlePane, twoPane, narrowPane, hasRespOutput, anyModalOpen)

	// Hand off focus synchronously when response text or error mounts and unmounts the empty placeholder,
	// regardless of focusChangeSeqRef.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() || modalClosing {
			return nil
		}
		wasNonEmpty := prevRespNonEmptyRef.Current
		isNonEmpty := respText != ""
		prevRespNonEmptyRef.Current = isNonEmpty
		wasErr := prevRespErrRef.Current
		isErr := respText == "" && respErr != ""
		prevRespErrRef.Current = isErr
		if !wasNonEmpty && isNonEmpty && respVisible && respFocusedRef.Current && appHandle.SetFocus != nil {
			pendingFocusIDRef.Current.ClearIf("rpc-resp-empty", "rpc-resp-scroll")
			appHandle.SetFocus("rpc-resp-scroll")
		} else if !wasErr && isErr && respVisible && respFocusedRef.Current && appHandle.SetFocus != nil {
			pendingFocusIDRef.Current.ClearIf("rpc-resp-empty", "rpc-resp-scroll")
			appHandle.SetFocus("rpc-resp-empty")
		}
		return nil
	}, respText != "", respErr != "", respVisible, anyModalOpen, modalClosing, postModalTick)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() || modalClosing {
			return nil
		}
		if hasRespOutput && respFocusSeq > 0 && respFocusSeq != appliedRespFocusSeqRef.Current {
			if (singlePane || twoPane) && narrowPane != "response" {
				return nil
			}
			appliedRespFocusSeqRef.Current = respFocusSeq
			pendingFocusIDRef.Current.ClearIf("rpc-resp-empty", "rpc-resp-scroll")
			inNarrowResp := (singlePane || twoPane) && narrowPane == "response"
			reqActive := reqFocusedRef.Current && !inNarrowResp
			filterActive := filterFocusedRef.Current.Load() && !(singlePane && narrowPane == "response")
			svcListActive := svcListFocusedRef.Current.Load() && !(singlePane && narrowPane == "response")
			if paneFocusedRef.Current.Load() &&
				!filterActive &&
				!svcListActive &&
				!reqActive &&
				!cancelFocusedRef.Current &&
				!resetFocusedRef.Current &&
				!copyFocusedRef.Current &&
				focusChangeSeqRef.Current.Load() == invokedFocusSeqRef.Current.Load() &&
				appHandle.SetFocus != nil {
				if respText != "" {
					appHandle.SetFocus("rpc-resp-scroll")
				} else {
					appHandle.SetFocus("rpc-resp-empty")
				}
			}
		}
		return nil
	}, hasRespOutput, respText != "", respFocusSeq, singlePane, twoPane, narrowPane, anyModalOpen, modalClosing, postModalTick)

	invoke := func(fromInvokeBtn bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		if curMethod == nil || curMethod.ClientStr || runningRef.Current {
			return
		}
		if p.app.Client() == nil {
			p.app.Notify("error", "RPC", "Not connected to server.")
			return
		}
		method := *curMethod
		body := reqJSON

		cs := callRef.Current
		cs.mu.Lock()
		if cs.cancel != nil {
			cs.mu.Unlock()
			return
		}
		var ctx context.Context
		var cancel context.CancelFunc
		if method.Streaming {
			ctx, cancel = context.WithCancel(p.app.Context())
		} else {
			ctx, cancel = context.WithTimeout(p.app.Context(), 30*time.Second)
		}
		cs.seq++
		mySeq := cs.seq
		cs.seqAtomic.Store(mySeq)
		cs.rollbackSeq = startRollbackSeq
		cs.cancel = cancel
		cs.startedAt = time.Now()
		cs.mu.Unlock()

		isCurrent := func() bool {
			return cs.seqAtomic.Load() == mySeq && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
		}

		// Move focus off the response viewport, copy button, or reset button before clearing response state
		// or entering running mode unmounts them, preventing focus repair from jumping to svc-filter.
		// In narrow Response view, rpc-invoke-btn is unmounted, so keep focus on the Response pane.
		inNarrowResp := (singlePane || twoPane) && narrowPane == "response"
		autoInvokeFocusRef.Current.Store(false)
		if fromInvokeBtn && !invokeFocusedRef.Current.Load() {
			autoInvokeFocusRef.Current.Store(true)
		}
		keptRespEmptyFocus := false
		if appHandle.SetFocus != nil {
			if inNarrowResp {
				if singlePane || respFocusedRef.Current || copyFocusedRef.Current || resetFocusedRef.Current {
					if respText != "" || respErr != "" || copyFocusedRef.Current || resetFocusedRef.Current {
						pendingFocusIDRef.Current.Store("rpc-resp-empty")
						appHandle.SetFocus("rpc-pane-response")
					} else {
						appHandle.SetFocus("rpc-resp-empty")
						keptRespEmptyFocus = true
					}
				}
			} else if respFocusedRef.Current || copyFocusedRef.Current || resetFocusedRef.Current {
				autoInvokeFocusRef.Current.Store(true)
				appHandle.SetFocus("rpc-invoke-btn")
			}
		}
		invokedFocusSeqRef.Current.Store(focusChangeSeqRef.Current.Load())
		runningRef.Current = true
		updateResp(func(prev rpcRespState) rpcRespState {
			if prev.seq > mySeq {
				return prev
			}
			return rpcRespState{
				seq:       mySeq,
				invokeSeq: mySeq,
				running:   true,
				meta:      "Calling " + method.Procedure + "…",
				header:    "Calling…",
			}
		})
		respFocusedRef.Current = keptRespEmptyFocus
		copyFocusedRef.Current = false
		resetFocusedRef.Current = false
		setRespFocused(keptRespEmptyFocus)

		// Guard every async response update using seq checks without locking cs.mu inside UseUpdater.
		updateRespIfCurrent := func(fn func(*rpcRespState)) {
			if !isCurrent() {
				return
			}
			updateResp(func(prev rpcRespState) rpcRespState {
				if prev.seq != mySeq || !isCurrent() {
					return prev
				}
				next := prev
				fn(&next)
				return next
			})
		}

		go func() {
			committed := false
			commitRespFinal := func(fn func(*rpcRespState)) {
				committed = true
				updateResp(func(prev rpcRespState) rpcRespState {
					if prev.seq != mySeq {
						return prev
					}
					if !isCurrent() {
						return clearInterruptedRPCResp(prev)
					}
					next := prev
					fn(&next)
					return next
				})
			}
			defer func() {
				cancel()
				cs.mu.Lock()
				stillCurrent := cs.seq == mySeq
				if stillCurrent {
					cs.cancel = nil
				}
				cs.mu.Unlock()
				if !committed && stillCurrent {
					updateResp(func(prev rpcRespState) rpcRespState {
						if prev.seq != mySeq {
							return prev
						}
						return clearInterruptedRPCResp(prev)
					})
				}
			}()
			if !isCurrent() {
				return
			}
			var b strings.Builder
			count := 0
			took, err := p.app.InvokeRPC(ctx, method, body, func(formatted string) {
				if !isCurrent() {
					return
				}
				count++
				if count > 1 {
					b.WriteString("\n---\n")
				}
				b.WriteString(formatted)
				text := b.String()
				curCount := count
				updateRespIfCurrent(func(st *rpcRespState) {
					st.text = text
					st.count = curCount
					if curCount == 1 {
						st.switchSeq = mySeq
						if method.Streaming {
							st.focusSeq = mySeq
						}
					}
					if method.Streaming {
						st.header = fmt.Sprintf("Streaming (%d)…", curCount)
					}
				})
			})
			cs.mu.Lock()
			stillCurrent := cs.seq == mySeq
			if stillCurrent {
				cs.cancel = nil
			}
			cs.mu.Unlock()
			if !stillCurrent || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				return
			}
			elapsed := formatRPCDuration(took)
			word := "msgs"
			if count == 1 {
				word = "msg"
			}
			if err != nil {
				if errors.Is(err, state.ErrRPCStreamCapped) {
					msg := fmt.Sprintf("%d %s (capped) in %s", count, word, elapsed)
					hasOut := count > 0 && b.Len() > 0
					commitRespFinal(func(st *rpcRespState) {
						st.running = false
						st.meta = msg
						st.header = msg
						if hasOut {
							st.switchSeq = mySeq
							st.focusSeq = mySeq
						}
					})
					return
				}
				if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) || connect.CodeOf(err) == connect.CodeCanceled {
					if count > 0 {
						hdr := fmt.Sprintf("%d %s · Canceled", count, word)
						meta := fmt.Sprintf("%d %s · Canceled after %s", count, word, elapsed)
						hasOut := b.Len() > 0
						commitRespFinal(func(st *rpcRespState) {
							st.running = false
							st.header = hdr
							st.meta = meta
							if hasOut {
								st.focusSeq = mySeq
							}
						})
					} else {
						meta := fmt.Sprintf("Canceled after %s", elapsed)
						commitRespFinal(func(st *rpcRespState) {
							st.running = false
							st.header = "Canceled"
							st.meta = meta
						})
					}
					return
				}
				errMsg := state.ErrorMessage(err)
				msg := fmt.Sprintf("Failed in %s", elapsed)
				commitRespFinal(func(st *rpcRespState) {
					st.running = false
					st.err = errMsg
					st.meta = msg
					st.header = msg
					st.switchSeq = mySeq
					st.focusSeq = mySeq
				})
				return
			}
			msg := fmt.Sprintf("%d %s in %s", count, word, elapsed)
			meta := msg
			if count == 0 {
				meta = fmt.Sprintf("Completed with 0 messages in %s.", elapsed)
			}
			hasOut := count > 0 && b.Len() > 0
			commitRespFinal(func(st *rpcRespState) {
				st.running = false
				st.meta = meta
				st.header = msg
				st.switchSeq = mySeq
				if hasOut {
					st.focusSeq = mySeq
				}
			})
		}()
	}

	copyResp := func() {
		payload := cmp.Or(respText, respErr)
		if respText != "" && respErr != "" {
			payload = respText + "\n---\nError: " + respErr
		}
		if payload == "" {
			return
		}
		clip.Copy(payload)
		p.app.Notify("success", "RPC", "Copied response")
	}

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		if !(singlePane && narrowPane == "services") && ev.Matches("ctrl+enter") {
			ev.StopPropagation()
			ev.PreventDefault()
			invoke(false)
			return
		}
		if (filterVisible && filterFocusedRef.Current.Load()) || (reqVisible && reqFocusedRef.Current) {
			return
		}
		if !(singlePane && narrowPane == "services") && ev.Key == m.KeyRune && ev.Rune == 'y' && ev.Mod == m.ModNone &&
			(respText != "" || respErr != "") {
			ev.StopPropagation()
			ev.PreventDefault()
			copyResp()
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if singlePane && narrowPane != "services" {
				pendingFocusIDRef.Current.Store("svc-filter")
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-services")
				}
				setNarrowPane("services")
				return
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("svc-filter")
			}
		}
	})

	// Left column: services browser.
	filterControls := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(ev *m.FocusEvent) {
				filterFocusedRef.Current.Store(true)
				svcListFocusedRef.Current.Store(false)
				reqPaneFocusedRef.Current.Store(false)
				reqFocusedRef.Current = false
				respFocusedRef.Current = false
				copyFocusedRef.Current = false
				invokeFocusedRef.Current.Store(false)
				cancelFocusedRef.Current = false
				resetFocusedRef.Current = false
				setFilterFocused(true)
				if ev != nil && ev.RelatedTarget != nil {
					bumpFocusChangeSeq()
					clearPendingFocus()
				}
				markInitFocused()
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setFilterFocused(false)
				if anyUIModalOpen() {
					return
				}
				filterFocusedRef.Current.Store(false)
			},
		}, m.Input(m.InputProps{
			ID:          "svc-filter",
			Value:       &filter,
			Placeholder: "Filter services…",
			Rounded:     m.RadiusNone,
			OnChange:    setFilter,
			OnSubmit: func(string) {
				if len(filtered) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-services-list")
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
					if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("rpc-services-list")
					}
				case m.KeyEscape:
					if filter != "" {
						ev.StopPropagation()
						ev.PreventDefault()
						setFilter("")
						return
					}
					if tryCancelActiveCall() {
						ev.StopPropagation()
						ev.PreventDefault()
						return
					}
					if len(filtered) > 0 && appHandle.SetFocus != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						appHandle.SetFocus("rpc-services-list")
						return
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if filter != "" {
		filterControls = append(filterControls, uiBtn("svc-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			setFilter("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("svc-filter")
			}
		}))
	}

	wsH := 24
	if win.H > 0 {
		wsH = max(12, win.H-4)
	}
	paneTopPad := L.PaneY
	if L.PaneX >= 2 {
		paneTopPad = max(1, L.PaneY)
	}
	paneBotPad := max(1, L.PaneY)
	selBG := unfocusedSelBG(th)

	svcVisH := max(1, wsH-4-paneTopPad-paneBotPad)
	svcScrolls := len(filtered) > 0 && len(svcRows) > svcVisH && svcVisH >= 2
	leftBodyRightPad := 1
	if singlePane {
		leftBodyRightPad = 0
	}
	filterRightPad := max(0, L.PaneX-1) + leftBodyRightPad
	if svcScrolls {
		filterRightPad = L.ScrollGap + 1 + leftBodyRightPad
	}

	var leftBody m.Node
	if len(filtered) == 0 {
		msg := "No RPC services."
		if strings.TrimSpace(filter) != "" {
			msg = fmt.Sprintf("No services match %q.", strings.TrimSpace(filter))
		}
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, paneBotPad, L.PaneX),
		}, m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	} else {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(0, leftBodyRightPad, paneBotPad, 0),
			OnFocusCapture: func(ev *m.FocusEvent) {
				svcListFocusedRef.Current.Store(true)
				filterFocusedRef.Current.Store(false)
				reqPaneFocusedRef.Current.Store(false)
				reqFocusedRef.Current = false
				respFocusedRef.Current = false
				copyFocusedRef.Current = false
				invokeFocusedRef.Current.Store(false)
				cancelFocusedRef.Current = false
				resetFocusedRef.Current = false
				if ev != nil && ev.RelatedTarget != nil {
					bumpFocusChangeSeq()
					if !skipNextSvcListClearRef.Current.Swap(false) {
						clearPendingFocus()
					}
				}
				setSvcListFocused(true)
				markInitFocused()
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
					return
				}
				setSvcListFocused(false)
				if anyUIModalOpen() {
					return
				}
				svcListFocusedRef.Current.Store(false)
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if ev.Key != m.KeyEnter || ev.Mod != m.ModNone || filterFocusedRef.Current.Load() {
					return
				}
				if curSvc == nil {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				if p.selected != curSvc.FullName && p.onSelect != nil {
					p.onSelect(curSvc.FullName)
				}
				markInitFocused()
				if singlePane {
					if len(curSvc.Methods) > 0 {
						pendingFocusIDRef.Current.Store("rpc-methods-" + curSvc.FullName)
					} else {
						pendingFocusIDRef.Current.Store("rpc-req-json")
					}
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("rpc-pane-request")
					}
					setNarrowPane("request")
					return
				}
				if twoPane && narrowPane == "response" {
					if len(curSvc.Methods) > 0 {
						pendingFocusIDRef.Current.Store("rpc-methods-" + curSvc.FullName)
					} else {
						pendingFocusIDRef.Current.Store("rpc-req-json")
					}
					setNarrowPane("request")
					return
				}
				if len(curSvc.Methods) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-methods-" + curSvc.FullName)
				} else if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-req-json")
				}
			},
		}, rpcServicesListComp(rpcServicesListProps{
			id:          "rpc-services-list",
			items:       svcRows,
			selectedIdx: selIdx,
			selectedKey: curSvcName,
			filterText:  filter,
			resetSeq:    profileSwitchSeq + profileResetSeq,
			layout:      L,
			autoFocus:   svcListAutoFocus,
			singlePane:  singlePane,
			visH:        svcVisH,
			onSelect:    func(i int, _ svcRow) { selectServiceAt(i) },
			onActivate: func(i int, r svcRow) {
				if isNonSelectable(r) {
					return
				}
				selectServiceAt(i)
				if singlePane {
					markInitFocused()
					if !svcListFocusedRef.Current.Load() {
						skipNextSvcListClearRef.Current.Store(true)
					}
					if len(r.Service.Methods) > 0 {
						pendingFocusIDRef.Current.Store("rpc-methods-" + r.Service.FullName)
					} else {
						pendingFocusIDRef.Current.Store("rpc-req-json")
					}
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("rpc-pane-request")
					}
					setNarrowPane("request")
				} else if twoPane && narrowPane == "response" {
					setNarrowPane("request")
				}
			},
		}))
	}

	svcFilterRow := m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(paneTopPad, filterRightPad, 1, max(0, L.PaneX-1))},
		m.HStack(filterControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	)
	leftColStyle := L.listColStyle(th)
	leftTitle := fmt.Sprintf("RPC Services (%d)", len(filtered))
	if twoPane {
		leftColStyle = m.NewStyle().
			W(rpcCompactListColW).Fixed().HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
		leftTitle = fmt.Sprintf("Services (%d)", len(filtered))
	}
	left := m.Box(m.Props{Style: leftColStyle},
		paneHeader(L, th,
			m.Text(leftTitle, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Truncate()),
			nil,
		),
		svcFilterRow,
		leftBody,
	)

	// Responsive middle and right column widths locked via Basis(0) so JSON length never shifts the divider.
	narrowSplit := !singlePane && !twoPane && winW < rpcNarrowSplitW
	remW := max(0, winW-L.ListColW)
	midPaneW := max(44, remW*2/5)
	rightPaneW := max(44, remW-midPaneW)
	if singlePane {
		midPaneW = winW
		rightPaneW = winW
	} else if twoPane {
		remW = max(0, winW-rpcCompactListColW)
		midPaneW = remW
		rightPaneW = remW
	} else if narrowSplit {
		midPaneW = remW / 2
		rightPaneW = remW - midPaneW
	}
	midStyle := m.NewStyle().Grow(2).Basis(m.Cells(0)).MinW(44).HPct(100).Col().
		WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
	rightStyle := m.NewStyle().Grow(3).Basis(m.Cells(0)).MinW(44).HPct(100).Col()
	if narrowSplit {
		midStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
		rightStyle = m.NewStyle().Grow(1).Basis(m.Cells(0)).MinW(0).HPct(100).Col()
	}

	// Middle column: methods list, bounded JSON request editor, and anchored action bar.
	midHeaderTitle := "No service"
	invokeLabel := "Invoke"
	resetLabel := "Reset"

	midBorderW := 1
	if singlePane || twoPane {
		midBorderW = 0
	}
	midContentW := max(12, midPaneW-midBorderW-2*L.PaneX)
	invokeBtnW := m.StringWidth(invokeLabel) + 4
	if running {
		invokeBtnW += 2
	}
	actionW := invokeBtnW
	if running {
		actionW += L.GapInline + m.StringWidth("Cancel") + 4
	}
	if !(running && narrowActions) {
		actionW += L.GapInline + m.StringWidth(resetLabel) + 4
	}
	actionRows := 1
	if actionW > midContentW {
		actionRows = 2
	}
	actionBlockH := actionRows
	if actionRows > 1 {
		actionBlockH += L.GapWrapY
	}

	fullNameTopPad := paneTopPad
	fullNameBotPad := L.PaneY
	if wsH >= 20 {
		fullNameBotPad = max(1, L.PaneY)
	}
	reqHeaderBotPad := 0
	if win.H > 28 {
		reqHeaderBotPad = 1
	}

	var midHeaderRight m.Node
	var midBody []m.Node
	if curSvc == nil {
		midBody = append(midBody, m.Box(m.Props{
			Key:   "rpc-mid-empty",
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(paneTopPad, L.PaneX, paneBotPad, L.PaneX),
		}, m.Text("Select a service to inspect.",
			m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
	} else {
		midHeaderTitle = cmp.Or(serviceDisplayName(curSvc.Short), curSvc.Short)
		// Budget vertical rows for paneHeader(2), FullName, method gap, Request JSON label,
		// framedTextArea border(2), and wrapped action rows so nothing clips on 80x24 or 180x28 terminals.
		fullNameH := 1 + fullNameTopPad + fullNameBotPad
		methodBottomGap := 1
		if wsH <= 14 {
			methodBottomGap = 0
		}
		dividerH := 1
		taBorderH := 2
		actionTopPad := 1
		if wsH <= 18 {
			actionTopPad = 0
		}
		actionBotPad := paneBotPad
		if wsH < 20 {
			actionBotPad = L.PaneY
		}
		fixedH := 2 + fullNameH + methodBottomGap + dividerH + reqHeaderBotPad + taBorderH + actionTopPad + actionBlockH + actionBotPad
		availFlex := max(3, wsH-fixedH)
		if len(curSvc.Methods) == 0 {
			availFlex = max(2, availFlex-(1+2*L.PaneY))
		}
		minTARows := 3
		if availFlex < 7 {
			minTARows = 2
		}
		// framedTextArea renders rows text lines inside rows+2 total rows with zero dead insets.
		minTABox := minTARows
		minMethodsH := 0
		if len(curSvc.Methods) > 0 {
			minMethodsH = min(len(curSvc.Methods), 3)
		}
		wantTARows := max(minTARows, min(10, strings.Count(reqJSON, "\n")+1))
		wantTABox := wantTARows
		methodH := 0
		if len(curSvc.Methods) > 0 {
			targetTABox := min(wantTABox, max(minTABox, availFlex/2))
			maxMethodH := max(minMethodsH, availFlex-targetTABox)
			methodH = min(12, min(len(curSvc.Methods), maxMethodH))
		}
		effectiveMaxTA := max(1, min(12, availFlex-methodH))
		taBoxH := min(effectiveMaxTA, max(minTABox, wantTABox))
		taVisRows := taBoxH
		methodsScroll := len(curSvc.Methods) > methodH

		unit := "methods"
		if len(curSvc.Methods) == 1 {
			unit = "method"
		}
		midHeaderRight = m.Text(fmt.Sprintf("%d %s", len(curSvc.Methods), unit), m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText())

		midBody = append(midBody, m.Box(m.Props{
			Key:   "rpc-mid-fullname",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(fullNameTopPad, L.PaneX, fullNameBotPad, L.PaneX),
		}, m.Text(curSvc.FullName, m.NewStyle().FGColor(th.FGSecondary).Truncate())))

		if len(curSvc.Methods) == 0 {
			midBody = append(midBody, m.Box(m.Props{
				Key:   "rpc-methods-empty",
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Text("No methods registered.",
				m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
		} else {
			methRightPad := max(0, L.PaneX-1)
			methBoxPadR := 0
			if methodsScroll {
				methRightPad = L.ScrollGap
				if !singlePane && !twoPane {
					methBoxPadR = 1
				}
			}
			midBody = append(midBody, m.Box(m.Props{
				Key:   "rpc-methods-wrap",
				Style: m.NewStyle().WPct(100).H(methodH+methodBottomGap).Fixed().PadTRBL(0, methBoxPadR, methodBottomGap, 0),
				OnFocusCapture: func(ev *m.FocusEvent) {
					reqFocusedRef.Current = false
					invokeFocusedRef.Current.Store(false)
					cancelFocusedRef.Current = false
					resetFocusedRef.Current = false
					if ev != nil && ev.RelatedTarget != nil {
						bumpFocusChangeSeq()
					}
					setMethListFocused(true)
					markInitFocused()
				},
				OnBlurCapture: func(*m.FocusEvent) { setMethListFocused(false) },
				OnKeyDownCapture: func(ev *m.KeyEvent) {
					if ev.Key != m.KeyEnter || ev.Mod != m.ModNone || curMethod == nil || curMethod.ClientStr || appHandle.SetFocus == nil {
						return
					}
					ev.StopPropagation()
					ev.PreventDefault()
					appHandle.SetFocus("rpc-req-json")
				},
			}, m.VirtualList(m.VirtualListProps[state.RPCMethod]{
				ID:         "rpc-methods-" + curSvc.FullName,
				Items:      curSvc.Methods,
				Selected:   &clampedMethodIdx,
				ItemHeight: 1,
				ItemKey:    func(rm state.RPCMethod) string { return rm.Name },
				Style:      m.NewStyle().WPct(100).HPct(100),
				OnSelect:   func(i int, _ state.RPCMethod) { setMethodIdx(i) },
				OnActivate: func(i int, _ state.RPCMethod) { setMethodIdx(i) },
				RenderItem: func(rm state.RPCMethod, _ int, selected, focused bool) m.Node {
					rowFocused := focused || methListFocused
					tag := rpcMethodTag(rm)
					tagColor := th.FGSecondary
					if tag == "stream" || tag == "bidi" {
						tagColor = th.Primary
					} else if tag == "upload" {
						tagColor = th.Warning
					}
					nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					tagSt := m.NewStyle().Fixed().NoWrapText().FGColor(tagColor).PadTRBL(0, 0, 0, L.GapInline)
					if selected && rowFocused {
						nameSt = nameSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
						if tag == "upload" {
							tagSt = tagSt.FGColor(m.Mix(th.Warning, th.FGHighlightStrong, 0.35)).BGColor(th.FGHighlightBG).Bold()
						} else if tag == "stream" || tag == "bidi" {
							tagSt = tagSt.FGColor(m.Mix(th.Primary, th.FGHighlightStrong, 0.45)).BGColor(th.FGHighlightBG).Bold()
						} else {
							tagSt = tagSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
						}
					} else if selected {
						nameSt = nameSt.FGColor(th.FGHighlight).BGColor(selBG)
						if tag == "upload" || tag == "stream" || tag == "bidi" {
							tagSt = tagSt.FGColor(selectedAccentFG(th, tagColor, true)).BGColor(selBG)
						} else {
							tagSt = tagSt.FGColor(th.FGSecondaryHover).BGColor(selBG)
						}
					}
					content := m.HStack(
						m.Text(rm.Name, nameSt),
						m.Text(tag, tagSt),
					).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
					return listRowFocus(L, th, selected, rowFocused, methRightPad, content)
				},
			}).Key("rpc-methods-"+curSvc.FullName+"\x00"+strconv.FormatUint(profileResetSeq, 10))))
		}

		var reqHeaderNode m.Node = microLabel(th, "Request")
		if curMethod != nil && curMethod.Desc != nil {
			inName := string(curMethod.Desc.Input().Name())
			reqHeaderNode = m.HStack(
				microLabel(th, "Request"),
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text(inName, m.NewStyle().FGColor(th.FGSecondary).MinW(0).NoWrapText().Truncate()),
			).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip())
		}

		// Render Request JSON inside a rounded border frame with zero background bleed.
		midBody = append(midBody,
			m.Box(m.Props{
				Key:   "rpc-req-hdr",
				Style: m.NewStyle().WPct(100).H(1+reqHeaderBotPad).Fixed().PadTRBL(0, L.PaneX, reqHeaderBotPad, L.PaneX).Clip(),
			}, reqHeaderNode),
			m.Box(m.Props{
				Key:   "rpc-req-wrap-" + p.profile + "\x00" + strconv.FormatUint(profileResetSeq, 10) + "\x00" + curSvcName + "\x00" + strconv.Itoa(clampedMethodIdx) + "\x00" + strconv.FormatUint(reqResetSeq, 10),
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0),
				OnFocusCapture: func(ev *m.FocusEvent) {
					reqFocusedRef.Current = true
					invokeFocusedRef.Current.Store(false)
					cancelFocusedRef.Current = false
					resetFocusedRef.Current = false
					if ev != nil && ev.RelatedTarget != nil {
						bumpFocusChangeSeq()
					}
					setReqFocused(true)
					markInitFocused()
				},
				OnBlurCapture: func(*m.FocusEvent) {
					setReqFocused(false)
					if anyUIModalOpen() {
						return
					}
					reqFocusedRef.Current = false
				},
			}, framedTextArea(th, reqFocused, taBoxH, m.TextAreaProps{
				ID:       "rpc-req-json",
				Value:    &reqJSON,
				MinRows:  taVisRows,
				MaxRows:  taVisRows,
				SoftWrap: true,
				ReadOnly: curMethod != nil && curMethod.ClientStr,
				OnChange: setReqJSON,
				OnSubmit: func(string) { invoke(false) },
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
						if tryCancelActiveCall() {
							ev.StopPropagation()
							ev.PreventDefault()
							return
						}
						ev.StopPropagation()
						ev.PreventDefault()
						if len(curSvc.Methods) > 0 && appHandle.SetFocus != nil {
							appHandle.SetFocus("rpc-methods-" + curSvc.FullName)
						} else if singlePane {
							pendingFocusIDRef.Current.Store("rpc-services-list")
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("rpc-pane-services")
							}
							setNarrowPane("services")
						} else if len(filtered) > 0 && appHandle.SetFocus != nil {
							appHandle.SetFocus("rpc-services-list")
						}
					}
				},
				Style: m.NewStyle().WPct(100),
			})),
		)

		actionBtns := []m.Node{
			m.Box(m.Props{
				Key:   "rpc-act-invoke",
				Style: m.NewStyle().Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					invokeFocusedRef.Current.Store(true)
					reqFocusedRef.Current = false
					cancelFocusedRef.Current = false
					resetFocusedRef.Current = false
					if !autoInvokeFocusRef.Current.Swap(false) && ev != nil && ev.RelatedTarget != nil {
						focusChangeSeqRef.Current.Add(1)
					}
				},
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					invokeFocusedRef.Current.Store(false)
				},
			}, uiBtnLoading("rpc-invoke-btn", invokeLabel, m.ButtonSolid, m.RolePrimary, curMethod == nil || curMethod.ClientStr || offline, running, func() { invoke(true) })),
		}
		if running {
			actionBtns = append(actionBtns, m.Box(m.Props{
				Key:   "rpc-act-cancel",
				Style: m.NewStyle().Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					cancelFocusedRef.Current = true
					reqFocusedRef.Current = false
					invokeFocusedRef.Current.Store(false)
					resetFocusedRef.Current = false
					if ev != nil && ev.RelatedTarget != nil {
						bumpFocusChangeSeq()
					}
				},
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					cancelFocusedRef.Current = false
				},
			}, uiBtn("rpc-cancel-btn", "Cancel", m.ButtonFlat, m.RoleDanger, false, func() {
				cancelFocusedRef.Current = false
				if appHandle.SetFocus != nil {
					if respText != "" {
						if singlePane || twoPane {
							pendingFocusIDRef.Current.Store("rpc-resp-scroll")
							appHandle.SetFocus("rpc-pane-response")
							setNarrowPane("response")
						} else {
							appHandle.SetFocus("rpc-resp-scroll")
						}
					} else if !offline && curMethod != nil && !curMethod.ClientStr {
						appHandle.SetFocus("rpc-invoke-btn")
					} else {
						appHandle.SetFocus(requestPaneFocusID())
					}
				}
				cancelActiveCall()
			})))
		}
		if !(running && narrowActions) {
			actionBtns = append(actionBtns, m.Box(m.Props{
				Key:   "rpc-act-reset",
				Style: m.NewStyle().Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					resetFocusedRef.Current = true
					reqFocusedRef.Current = false
					invokeFocusedRef.Current.Store(false)
					cancelFocusedRef.Current = false
					if ev != nil && ev.RelatedTarget != nil {
						bumpFocusChangeSeq()
					}
				},
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					resetFocusedRef.Current = false
				},
			}, uiBtn("rpc-reset-btn", resetLabel, m.ButtonFlat, m.RoleDefault, curMethod == nil || curMethod.ClientStr, func() {
				if curMethod != nil {
					setReqJSON(state.SampleRequestJSON(curMethod.Desc))
					bumpReqResetSeq(func(n uint64) uint64 { return n + 1 })
				}
			})))
		}

		midBody = append(midBody, m.Box(m.Props{
			Key:   "rpc-acts-wrap",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(actionTopPad, L.PaneX, actionBotPad, L.PaneX),
		}, wrapActionRow(L, actionBtns...)))
	}

	midChildren := make([]m.Node, 0, 1+len(midBody))
	midChildren = append(midChildren, keyedNode("rpc-mid-hdr", paneHeader(L, th,
		m.Text(midHeaderTitle, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Truncate()),
		midHeaderRight,
	)))
	midChildren = append(midChildren, midBody...)

	mid := m.Box(m.Props{
		Style: midStyle,
		OnFocusCapture: func(*m.FocusEvent) {
			reqPaneFocusedRef.Current.Store(true)
			filterFocusedRef.Current.Store(false)
			svcListFocusedRef.Current.Store(false)
			respFocusedRef.Current = false
			copyFocusedRef.Current = false
			markInitFocused()
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if anyUIModalOpen() || (ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				return
			}
			reqPaneFocusedRef.Current.Store(false)
		},
	}, midChildren...)

	// Right column: pinned Response header above scrollable output.
	var respHeaderParts []m.Node
	if respHeader != "" {
		metaColor := th.FGSecondary
		if respErr != "" {
			metaColor = th.Error
		} else if running {
			metaColor = th.Primary
		}
		respHeaderParts = append(respHeaderParts, m.Text(respHeader, m.NewStyle().FGColor(metaColor).Truncate().MinW(0)))
	}
	if respText != "" || respErr != "" {
		if len(respHeaderParts) > 0 {
			respHeaderParts = append(respHeaderParts, m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()))
		}
		respHeaderParts = append(respHeaderParts, m.Box(m.Props{
			Style: m.NewStyle().Fixed(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				copyFocusedRef.Current = true
				respFocusedRef.Current = false
				filterFocusedRef.Current.Store(false)
				svcListFocusedRef.Current.Store(false)
				reqPaneFocusedRef.Current.Store(false)
				reqFocusedRef.Current = false
				invokeFocusedRef.Current.Store(false)
				cancelFocusedRef.Current = false
				resetFocusedRef.Current = false
				if ev != nil && ev.RelatedTarget != nil {
					bumpFocusChangeSeq()
				}
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				copyFocusedRef.Current = false
			},
		}, flushTextBtn("rpc-resp-copy", "Copy", th.Primary, copyResp)))
	}
	var respHeaderRight m.Node
	if len(respHeaderParts) == 1 {
		respHeaderRight = respHeaderParts[0]
	} else if len(respHeaderParts) > 1 {
		respHeaderRight = m.HStack(respHeaderParts...).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	}

	var rightBody []m.Node
	respEmptyFocusable := false

	if respText != "" {
		respProcTopPad := paneTopPad
		respProcBotPad := fullNameBotPad
		if singlePane && (win.H <= 0 || win.H <= 26) {
			respProcBotPad = 0
		}
		if curMethod != nil {
			rightBody = append(rightBody, m.Box(m.Props{
				Key:   "rpc-resp-proc",
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(respProcTopPad, L.PaneX, respProcBotPad, L.PaneX),
			}, m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGSecondary).Truncate())))
		}
		if respErr != "" {
			rightBody = append(rightBody, m.Box(m.Props{
				Key:   "rpc-resp-err",
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
			}, m.Text(respErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))))
		}

		var codeRows []m.Node
		for ci, hlLines := range highlightedChunks {
			if ci > 0 {
				codeRows = append(codeRows, m.Divider(m.DividerProps{Style: m.NewStyle().BGColor(th.BG)}))
			}
			for _, spans := range hlLines {
				if len(spans) == 0 {
					codeRows = append(codeRows, m.Text(" ", m.NewStyle().WPct(100).BGColor(th.BG)))
					continue
				}
				codeRows = append(codeRows, m.RichText(m.Props{
					Style: m.NewStyle().WPct(100).BGColor(th.BG).WrapMode(m.WrapChar),
				}, spans...))
			}
		}
		if len(codeRows) == 0 {
			codeRows = append(codeRows, m.Text(" ", m.NewStyle().WPct(100).BGColor(th.BG)))
		}

		respBorderCol := th.Border
		if respFocused {
			respBorderCol = th.Primary
		}
		frameTopPad := 0
		if curMethod == nil {
			frameTopPad = respProcTopPad
		}
		rightBody = append(rightBody, m.Box(m.Props{
			Key: "rpc-resp-scroll-wrap",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col().
				PadTRBL(frameTopPad, L.PaneX, paneBotPad, L.PaneX),
			OnFocusCapture: func(*m.FocusEvent) {
				autoInvokeFocusRef.Current.Store(false)
				respFocusedRef.Current = true
				copyFocusedRef.Current = false
				filterFocusedRef.Current.Store(false)
				svcListFocusedRef.Current.Store(false)
				reqPaneFocusedRef.Current.Store(false)
				reqFocusedRef.Current = false
				invokeFocusedRef.Current.Store(false)
				cancelFocusedRef.Current = false
				resetFocusedRef.Current = false
				markInitFocused()
				setRespFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setRespFocused(false)
				if anyUIModalOpen() {
					return
				}
				respFocusedRef.Current = false
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod == m.ModNone && ev.Key == m.KeyRune && (ev.Rune == 'y' || ev.Rune == 'c') {
					ev.StopPropagation()
					ev.PreventDefault()
					copyResp()
				}
			},
		}, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().
				WithBorder(m.BorderRounded).WithBorderColor(respBorderCol).
				PadTRBL(0, 1, 0, 0),
		}, m.ScrollView(m.ScrollViewProps{
			ID:        "rpc-resp-scroll",
			Focusable: true,
			HandleRef: respScrollRef,
			Style:     m.NewStyle().WPct(100).HPct(100).BGColor(th.BG),
		}, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Col().BGColor(th.BG).PadTRBL(0, L.ScrollGap, 0, L.CardX),
		}, codeRows...)))))
	} else if respErr != "" {
		respEmptyFocusable = true
		respProcTopPad := paneTopPad
		respProcBotPad := fullNameBotPad
		if singlePane && (win.H <= 0 || win.H <= 26) {
			respProcBotPad = 0
		}
		if curMethod != nil {
			rightBody = append(rightBody, m.Box(m.Props{
				Key:   "rpc-resp-proc",
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(respProcTopPad, L.PaneX, respProcBotPad, L.PaneX),
			}, m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGSecondary).Truncate())))
		}
		errBorderCol := th.Border
		if respFocused {
			errBorderCol = th.Primary
		}
		frameTopPad := 0
		if curMethod == nil {
			frameTopPad = respProcTopPad
		}
		rightBody = append(rightBody, m.Box(m.Props{
			Key: "rpc-resp-err-wrap",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col().
				PadTRBL(frameTopPad, L.PaneX, paneBotPad, L.PaneX),
			OnFocusCapture: func(*m.FocusEvent) {
				autoInvokeFocusRef.Current.Store(false)
				respFocusedRef.Current = true
				copyFocusedRef.Current = false
				filterFocusedRef.Current.Store(false)
				svcListFocusedRef.Current.Store(false)
				reqPaneFocusedRef.Current.Store(false)
				reqFocusedRef.Current = false
				invokeFocusedRef.Current.Store(false)
				cancelFocusedRef.Current = false
				resetFocusedRef.Current = false
				markInitFocused()
				setRespFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setRespFocused(false)
				if anyUIModalOpen() {
					return
				}
				respFocusedRef.Current = false
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod == m.ModNone && ev.Key == m.KeyRune && (ev.Rune == 'y' || ev.Rune == 'c') {
					ev.StopPropagation()
					ev.PreventDefault()
					copyResp()
				}
			},
		}, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().
				WithBorder(m.BorderRounded).WithBorderColor(errBorderCol).
				PadTRBL(0, 1, 0, 0),
		}, m.ScrollView(m.ScrollViewProps{
			ID:        "rpc-resp-empty",
			Focusable: true,
			HandleRef: respErrScrollRef,
			Style:     m.NewStyle().WPct(100).HPct(100).BGColor(th.BG),
		}, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Col().BGColor(th.BG).PadTRBL(0, L.ScrollGap, 0, L.CardX),
		}, m.Text(respErr, m.NewStyle().FGColor(th.Error).BGColor(th.BG).WrapMode(m.WrapWord)))))))
	} else {
		var respNodes []m.Node
		estSchemaH := 2 * L.CardY
		respInnerW := max(12, rightPaneW-L.PaneX*2-2-1-L.CardX-L.ScrollGap)
		wrapLines := func(width int, s string) int {
			if s == "" {
				return 0
			}
			lines := m.WrapText(s, max(8, width), m.WrapWord)
			if len(lines) == 0 {
				return 1
			}
			return len(lines)
		}
		if running {
			respNodes = append(respNodes, m.HStack(
				m.Spinner(m.SpinnerProps{}),
				m.Text(respMeta, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			).Gap(1).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignStart).BGColor(th.BG)))
			estSchemaH += max(1, wrapLines(max(8, respInnerW-2), respMeta))
		}
		if !running {
			if respHeader == "Canceled" {
				if curMethod != nil {
					respNodes = append(respNodes, m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(th.BG).Bold().WrapMode(m.WrapWord)))
					estSchemaH += wrapLines(respInnerW, curMethod.Procedure)
				}
				respNodes = append(respNodes, m.Text(respMeta, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
				estSchemaH += wrapLines(respInnerW, respMeta)
			} else if respHeader != "" {
				if curMethod != nil {
					respNodes = append(respNodes, m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(th.BG).Bold().WrapMode(m.WrapWord)))
					estSchemaH += wrapLines(respInnerW, curMethod.Procedure)
				}
				doneMsg := cmp.Or(respMeta, "Completed with 0 messages.")
				respNodes = append(respNodes, m.Text(doneMsg, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
				estSchemaH += wrapLines(respInnerW, doneMsg)
			} else if curMethod != nil {
				stackSchema := rightPaneW < rpcSchemaStackW
				valW := respInnerW
				if !stackSchema {
					valW = max(8, respInnerW-rpcMetaLabelW)
				}
				metaH := 0
				schemaRow := func(label, value string, valFG m.Color) m.Node {
					if !valFG.IsSet() {
						valFG = th.FG
					}
					vLines := max(1, wrapLines(valW, value))
					if stackSchema {
						metaH += 1 + vLines
						return m.VStack(
							m.Text(label, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
							m.Text(value, m.NewStyle().FGColor(valFG).BGColor(th.BG).WPct(100).WrapMode(m.WrapWord)),
						).Gap(0).Style(m.NewStyle().WPct(100).BGColor(th.BG))
					}
					metaH += vLines
					return m.HStack(
						m.Text(label, m.NewStyle().W(rpcMetaLabelW).Fixed().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText()),
						m.Text(value, m.NewStyle().FGColor(valFG).BGColor(th.BG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					).Style(m.NewStyle().WPct(100).Align(m.AlignStart).BGColor(th.BG))
				}
				callTypeFG := th.FG
				if curMethod.Streaming {
					callTypeFG = th.Primary
				} else if curMethod.ClientStr {
					callTypeFG = th.Warning
				}
				metaRows := []m.Node{
					schemaRow("Call type", rpcCallTypeLabel(*curMethod), callTypeFG),
				}
				if curMethod.Desc != nil {
					metaRows = append(metaRows,
						schemaRow("Request", string(curMethod.Desc.Input().FullName()), m.Color{}),
						schemaRow("Response", string(curMethod.Desc.Output().FullName()), m.Color{}),
					)
				}
				hintText := "Press Ctrl+Enter or click " + invokeLabel + "."
				hintFG := th.FGSecondary
				if curMethod.ClientStr {
					hintText = "Client-streaming RPCs cannot be invoked here."
					hintFG = th.Warning
				} else if offline {
					hintText = "Not connected to server."
				}
				respNodes = append(respNodes,
					m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(th.BG).Bold().WrapMode(m.WrapWord)),
					m.Divider(m.DividerProps{Style: m.NewStyle().BGColor(th.BG)}),
					m.VStack(metaRows...).Gap(0).Style(m.NewStyle().WPct(100).BGColor(th.BG)),
					m.Text(hintText, m.NewStyle().FGColor(hintFG).BGColor(th.BG).WrapMode(m.WrapWord)),
				)
				estSchemaH += wrapLines(respInnerW, curMethod.Procedure) + 1 + metaH + wrapLines(respInnerW, hintText)
			} else {
				emptyHint := "Select a method to inspect."
				respNodes = append(respNodes, m.Text(emptyHint,
					m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
				estSchemaH += wrapLines(respInnerW, emptyHint)
			}
		}
		estSchemaH += max(0, len(respNodes)-1) * L.GapBlock
		respEmptyScrolls := estSchemaH > max(2, wsH-4-paneTopPad-paneBotPad)
		respPadR := max(0, L.CardX-1)
		if respEmptyScrolls {
			respPadR = L.ScrollGap
		}

		respBody := m.VStack(respNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).BGColor(th.BG).PadTRBL(L.CardY, respPadR, L.CardY, L.CardX),
		)
		inNarrowResp := (singlePane || twoPane) && narrowPane == "response"
		respEmptyFocusable = respEmptyScrolls || inNarrowResp
		emptyBorderCol := th.Border
		if respFocused {
			emptyBorderCol = th.Primary
		}
		rightBody = append(rightBody, m.Box(m.Props{
			Key: "rpc-resp-empty-wrap",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col().
				PadTRBL(paneTopPad, L.PaneX, paneBotPad, L.PaneX),
			OnFocusCapture: func(*m.FocusEvent) {
				autoInvokeFocusRef.Current.Store(false)
				respFocusedRef.Current = true
				copyFocusedRef.Current = false
				filterFocusedRef.Current.Store(false)
				svcListFocusedRef.Current.Store(false)
				reqPaneFocusedRef.Current.Store(false)
				reqFocusedRef.Current = false
				invokeFocusedRef.Current.Store(false)
				cancelFocusedRef.Current = false
				resetFocusedRef.Current = false
				markInitFocused()
				setRespFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setRespFocused(false)
				if anyUIModalOpen() {
					return
				}
				respFocusedRef.Current = false
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod == m.ModNone && ev.Key == m.KeyRune && (ev.Rune == 'y' || ev.Rune == 'c') && (respText != "" || respErr != "") {
					ev.StopPropagation()
					ev.PreventDefault()
					copyResp()
				}
			},
		}, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().
				WithBorder(m.BorderRounded).WithBorderColor(emptyBorderCol).
				PadTRBL(0, 1, 0, 0),
		}, m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("rpc-resp-empty", respEmptyFocusable),
			Focusable: respEmptyFocusable,
			HandleRef: respSchemaScrollRef,
			Style:     m.NewStyle().WPct(100).HPct(100).BGColor(th.BG),
		}, respBody).Key("rpc-resp-schema-"+curSvcName+"\x00"+strconv.Itoa(clampedMethodIdx)))))
	}

	useSysScrollReset(c, respScrollRef, resp.invokeSeq, p.profile, profileSwitchSeq)
	useSysScrollReset(c, respErrScrollRef, resp.invokeSeq, p.profile, profileSwitchSeq)
	useSysScrollReset(c, respSchemaScrollRef, p.profile, profileSwitchSeq, curSvcName, clampedMethodIdx)

	respEmptyMounted := (!singlePane && !twoPane) || narrowPane == "response"
	respEmptyID := ""
	respEmptyActive := false
	if respEmptyMounted && respText == "" {
		respEmptyID = "rpc-resp-empty"
		respEmptyActive = respEmptyFocusable
	}
	respEmptyScrollRescue := useSysScrollFocusRescue(c, respEmptyID, respEmptyActive, func() string {
		respFocusedRef.Current = false
		setRespFocused(false)
		if !offline && curSvc != nil && curMethod != nil && !curMethod.ClientStr {
			return "rpc-invoke-btn"
		}
		if len(filtered) > 0 {
			return "rpc-services-list"
		}
		return "svc-filter"
	})

	rpcHeaderWithOffline := func(right m.Node) m.Node {
		if !offline {
			return right
		}
		tag := statusTag(th, "Disconnected", th.FGSecondary)
		if right == nil {
			return tag
		}
		return m.HStack(
			tag,
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			right,
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	}

	var compactReqHeaderRight m.Node
	if curSvc != nil && midHeaderRight != nil {
		compactReqHeaderRight = m.HStack(
			m.Text(cmp.Or(serviceDisplayName(curSvc.Short), curSvc.Short), m.NewStyle().FGColor(th.FGSecondary).MinW(0).Truncate()),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
			midHeaderRight,
		).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	} else {
		compactReqHeaderRight = midHeaderRight
	}

	if singlePane {
		activePane := narrowPane
		if activePane != "request" && activePane != "response" {
			activePane = "services"
		}
		switcher := m.HStack(
			segmentedChip("rpc-pane-services", "Services", m.Color{}, activePane == "services", func() {
				bumpFocusChangeSeq()
				target := servicesPaneFocusID()
				if activePane == "services" {
					clearPendingFocus()
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				pendingFocusIDRef.Current.Store(target)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-services")
				}
				setNarrowPane("services")
			}),
			segmentedChip("rpc-pane-request", "Request", m.Color{}, activePane == "request", func() {
				bumpFocusChangeSeq()
				markInitFocused()
				target := requestPaneFocusID()
				if activePane == "request" {
					clearPendingFocus()
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				pendingFocusIDRef.Current.Store(target)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-request")
				}
				setNarrowPane("request")
			}),
			segmentedChip("rpc-pane-response", "Response", m.Color{}, activePane == "response", func() {
				bumpFocusChangeSeq()
				markInitFocused()
				target := responsePaneFocusID()
				if activePane == "response" {
					clearPendingFocus()
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				pendingFocusIDRef.Current.Store(target)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-response")
				}
				setNarrowPane("response")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		var hdrRight m.Node
		var paneContent m.Node
		switch activePane {
		case "request":
			hdrRight = compactReqHeaderRight
			paneContent = m.Box(m.Props{
				Key:   "rpc-narrow-request",
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(*m.FocusEvent) {
					reqPaneFocusedRef.Current.Store(true)
					filterFocusedRef.Current.Store(false)
					svcListFocusedRef.Current.Store(false)
					respFocusedRef.Current = false
					copyFocusedRef.Current = false
					markInitFocused()
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if anyUIModalOpen() || (ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
						return
					}
					reqPaneFocusedRef.Current.Store(false)
				},
			}, midBody...)
		case "response":
			hdrRight = respHeaderRight
			paneContent = m.Box(m.Props{
				Key:            "rpc-narrow-response",
				Style:          m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(*m.FocusEvent) { markInitFocused() },
			}, rightBody...)
		default:
			svcUnit := "services"
			if len(filtered) == 1 {
				svcUnit = "service"
			}
			hdrRight = m.Text(fmt.Sprintf("%d %s", len(filtered), svcUnit), m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText())
			paneContent = m.Box(m.Props{
				Key:   "rpc-narrow-services",
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
			}, svcFilterRow, leftBody)
		}
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				respEmptyScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				respEmptyScrollRescue.onBlurCapture(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					autoInvokeFocusRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						focusChangeSeqRef.Current.Add(1)
					}
				}
			},
		},
			paneHeader(L, th, switcher, rpcHeaderWithOffline(hdrRight)),
			paneContent,
		)
	}

	if twoPane {
		activeRight := "request"
		if narrowPane == "response" {
			activeRight = "response"
		}
		switcher := m.HStack(
			segmentedChip("rpc-pane-request", "Request", m.Color{}, activeRight == "request", func() {
				bumpFocusChangeSeq()
				markInitFocused()
				target := requestPaneFocusID()
				if activeRight == "request" {
					clearPendingFocus()
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				pendingFocusIDRef.Current.Store(target)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-request")
				}
				setNarrowPane("request")
			}),
			segmentedChip("rpc-pane-response", "Response", m.Color{}, activeRight == "response", func() {
				bumpFocusChangeSeq()
				markInitFocused()
				target := responsePaneFocusID()
				if activeRight == "response" {
					clearPendingFocus()
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(target)
					}
					return
				}
				pendingFocusIDRef.Current.Store(target)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-pane-response")
				}
				setNarrowPane("response")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		var hdrRight m.Node
		var rightTabBody m.Node
		if activeRight == "response" {
			hdrRight = respHeaderRight
			rightTabBody = m.Box(m.Props{
				Key:   "rpc-tab-response",
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
			}, rightBody...)
		} else {
			hdrRight = compactReqHeaderRight
			rightTabBody = m.Box(m.Props{
				Key:   "rpc-tab-request",
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(*m.FocusEvent) {
					reqPaneFocusedRef.Current.Store(true)
					filterFocusedRef.Current.Store(false)
					svcListFocusedRef.Current.Store(false)
					respFocusedRef.Current = false
					copyFocusedRef.Current = false
					markInitFocused()
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if anyUIModalOpen() || (ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
						return
					}
					reqPaneFocusedRef.Current.Store(false)
				},
			}, midBody...)
		}
		tabbedRight := m.Box(m.Props{
			Style:          m.NewStyle().Grow(1).MinW(0).HPct(100).Col(),
			OnFocusCapture: func(*m.FocusEvent) { markInitFocused() },
		},
			paneHeader(L, th, switcher, rpcHeaderWithOffline(hdrRight)),
			rightTabBody,
		)
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Row(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				respEmptyScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				respEmptyScrollRescue.onBlurCapture(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					autoInvokeFocusRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						focusChangeSeqRef.Current.Add(1)
					}
				}
			},
		}, left, tabbedRight)
	}

	rightChildren := make([]m.Node, 0, 1+len(rightBody))
	rightChildren = append(rightChildren, keyedNode("rpc-resp-header", paneHeader(L, th,
		m.Text("Response", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()),
		rpcHeaderWithOffline(respHeaderRight),
	)))
	rightChildren = append(rightChildren, rightBody...)

	right := m.Box(m.Props{
		Style:          rightStyle,
		OnFocusCapture: func(*m.FocusEvent) { markInitFocused() },
	}, rightChildren...)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Row(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			respEmptyScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			respEmptyScrollRescue.onBlurCapture(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				autoInvokeFocusRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil {
					focusChangeSeqRef.Current.Add(1)
				}
			}
		},
	}, left, mid, right)
})

func serviceDisplayName(short string) string {
	label := strings.TrimSuffix(short, "Service")
	if label == "" {
		label = short
	}
	if label == "" {
		return ""
	}
	acronyms := map[string]string{
		"Rpc":   "RPC",
		"Lsp":   "LSP",
		"Mcp":   "MCP",
		"Api":   "API",
		"Http":  "HTTP",
		"Sql":   "SQL",
		"Url":   "URL",
		"Id":    "ID",
		"Oauth": "OAuth",
	}
	runes := []rune(label)
	var out strings.Builder
	out.Grow(len(label) + 4)
	start := 0
	flush := func(end int) {
		if end <= start {
			return
		}
		tok := string(runes[start:end])
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		if repl, ok := acronyms[tok]; ok {
			out.WriteString(repl)
		} else {
			out.WriteString(tok)
		}
		start = end
	}
	for i := 1; i < len(runes); i++ {
		if !unicode.IsUpper(runes[i]) {
			continue
		}
		prevUpper := unicode.IsUpper(runes[i-1])
		nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
		if !prevUpper || (i >= 2 && unicode.IsUpper(runes[i-2]) && nextLower) {
			flush(i)
		}
	}
	flush(len(runes))
	return out.String()
}

func formatRPCDuration(d time.Duration) string {
	if d < time.Millisecond {
		return "<1ms"
	}
	return d.Round(time.Millisecond).String()
}

func rpcMethodTag(rm state.RPCMethod) string {
	switch {
	case rm.Streaming && rm.ClientStr:
		return "bidi"
	case rm.Streaming:
		return "stream"
	case rm.ClientStr:
		return "upload"
	default:
		return "unary"
	}
}

func rpcCallTypeLabel(rm state.RPCMethod) string {
	switch {
	case rm.Streaming && rm.ClientStr:
		return "bidi"
	case rm.Streaming:
		return "server stream"
	case rm.ClientStr:
		return "client stream"
	default:
		return "unary"
	}
}
