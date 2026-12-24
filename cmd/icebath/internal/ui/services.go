package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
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
	services     []state.RPCService
	selected     string
	onSelect     func(string)
	setRPCEscape func(func() bool)
}

type svcRow struct {
	Key      string
	Label    string
	Category string
	Service  state.RPCService
	IsHeader bool
	IsSpacer bool
}

type rpcCallState struct {
	mu     sync.Mutex
	seq    uint64
	cancel context.CancelFunc
}

var servicesComp = m.Component(func(c *m.Ctx, p servicesProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	clip := m.UseClipboard(c)
	L := p.layout

	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	singlePane := winW < rpcSinglePaneW
	twoPane := !singlePane && winW < rpcCompactPaneW

	filter, setFilter := m.UseState(c, "")
	narrowPane, setNarrowPane := m.UseState(c, "services")
	methodIdx, setMethodIdx := m.UseState(c, 0)
	reqJSON, setReqJSON := m.UseState(c, "{}")
	respText, setRespText := m.UseState(c, "")
	respMeta, setRespMeta := m.UseState(c, "")
	respHeader, setRespHeader := m.UseState(c, "")
	respErr, setRespErr := m.UseState(c, "")
	running, setRunning := m.UseState(c, false)
	reqFocused, setReqFocused := m.UseState(c, false)
	respFocused, setRespFocused := m.UseState(c, false)
	svcListFocused, setSvcListFocused := m.UseState(c, false)
	methListFocused, setMethListFocused := m.UseState(c, false)
	svcListAutoFocus, setSvcListAutoFocus := m.UseState(c, true)
	respFocusSeq, setRespFocusSeq := m.UseState(c, uint64(0))
	callRef := m.UseRef(c, &rpcCallState{})
	runningRef := m.UseRef(c, false)
	respTextRef := m.UseRef(c, "")
	cancelFocusedRef := m.UseRef(c, false)
	setRPCEscapeRef := m.UseRef(c, p.setRPCEscape)
	singlePaneRef := m.UseRef(c, singlePane)
	twoPaneRef := m.UseRef(c, twoPane)
	narrowPaneRef := m.UseRef(c, narrowPane)
	curSvcFullNameRef := m.UseRef(c, "")
	pendingFocusIDRef := m.UseRef(c, "")
	runningRef.Current = running
	respTextRef.Current = respText
	setRPCEscapeRef.Current = p.setRPCEscape
	singlePaneRef.Current = singlePane
	twoPaneRef.Current = twoPane
	narrowPaneRef.Current = narrowPane
	if !running {
		cancelFocusedRef.Current = false
	}
	filterFocusedRef := m.UseRef(c, false)
	reqFocusedRef := m.UseRef(c, false)
	respFocusedRef := m.UseRef(c, false)
	focusChangeSeqRef := m.UseRef(c, uint64(0))
	invokedFocusSeqRef := m.UseRef(c, uint64(0))
	appliedRespFocusSeqRef := m.UseRef(c, uint64(0))

	cancelCall := func(invalidate bool) {
		cs := callRef.Current
		cs.mu.Lock()
		fn := cs.cancel
		cs.cancel = nil
		if invalidate {
			cs.seq++
		}
		cs.mu.Unlock()
		runningRef.Current = false
		if fn != nil {
			fn()
		}
		if invalidate {
			setRunning(false)
		}
	}

	tryCancelActiveCall := func() bool {
		cs := callRef.Current
		cs.mu.Lock()
		active := cs.cancel != nil
		cs.mu.Unlock()
		if !runningRef.Current || !active {
			return false
		}
		if cancelFocusedRef.Current && appHandle.SetFocus != nil {
			if respTextRef.Current != "" {
				if singlePaneRef.Current || twoPaneRef.Current {
					pendingFocusIDRef.Current = "rpc-resp-scroll"
					setNarrowPane("response")
				} else {
					appHandle.SetFocus("rpc-resp-scroll")
				}
			} else {
				appHandle.SetFocus("rpc-invoke-btn")
			}
		}
		cancelCall(false)
		return true
	}

	handleRPCEscape := func() bool {
		if tryCancelActiveCall() {
			return true
		}
		if singlePaneRef.Current {
			switch narrowPaneRef.Current {
			case "response":
				if curSvcFullNameRef.Current != "" {
					pendingFocusIDRef.Current = "rpc-methods-" + curSvcFullNameRef.Current
				} else {
					pendingFocusIDRef.Current = "rpc-invoke-btn"
				}
				setNarrowPane("request")
				return true
			case "request":
				pendingFocusIDRef.Current = "rpc-services-list"
				setNarrowPane("services")
				return true
			}
		} else if twoPaneRef.Current {
			if narrowPaneRef.Current == "response" {
				if curSvcFullNameRef.Current != "" {
					pendingFocusIDRef.Current = "rpc-methods-" + curSvcFullNameRef.Current
				} else {
					pendingFocusIDRef.Current = "rpc-invoke-btn"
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
			if strings.Contains(strings.ToLower(s.Short+" "+s.FullName+" "+s.Category), q) {
				out = append(out, s)
			}
		}
		return out
	}, p.services, filter)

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
		if idx < 0 || idx >= len(svcRows) {
			return
		}
		pick := func(r svcRow) {
			if p.selected != r.Service.FullName && p.onSelect != nil {
				p.onSelect(r.Service.FullName)
			}
			if curSvc != nil && r.Service.FullName == curSvc.FullName {
				return
			}
			setMethodIdx(0)
			setMethListFocused(false)
			if twoPane && narrowPane == "response" {
				setNarrowPane("request")
			}
		}
		if !isNonSelectable(svcRows[idx]) {
			pick(svcRows[idx])
			return
		}
		// Skip non-selectable spacer and category header rows in the direction of movement.
		step := 1
		if idx < selIdx {
			step = -1
		}
		for j := idx + step; j >= 0 && j < len(svcRows); j += step {
			if !isNonSelectable(svcRows[j]) {
				pick(svcRows[j])
				return
			}
		}
		for j := idx - step; j >= 0 && j < len(svcRows); j -= step {
			if !isNonSelectable(svcRows[j]) {
				pick(svcRows[j])
				return
			}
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
	curSvcFullNameRef.Current = curSvcName

	// Resolve deferred pane focus after narrow pane transitions mount the target widget.
	m.UseEffect(c, func() m.Cleanup {
		target := pendingFocusIDRef.Current
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		if singlePane {
			if (target == "rpc-services-list" || target == "svc-filter") && narrowPane != "services" {
				return nil
			}
			if (strings.HasPrefix(target, "rpc-methods-") || target == "rpc-req-json" || target == "rpc-invoke-btn") && narrowPane != "request" {
				return nil
			}
			if (target == "rpc-resp-scroll" || target == "rpc-resp-empty") && narrowPane != "response" {
				return nil
			}
		} else if twoPane {
			if (strings.HasPrefix(target, "rpc-methods-") || target == "rpc-req-json" || target == "rpc-invoke-btn") && narrowPane == "response" {
				return nil
			}
			if (target == "rpc-resp-scroll" || target == "rpc-resp-empty") && narrowPane != "response" {
				return nil
			}
		}
		if strings.HasPrefix(target, "rpc-methods-") && target != "rpc-methods-"+curSvcName {
			return nil
		}
		pendingFocusIDRef.Current = ""
		appHandle.SetFocus(target)
		return nil
	}, singlePane, twoPane, narrowPane, curSvcName)

	m.UseEffect(c, func() m.Cleanup {
		setMethodIdx(0)
		return nil
	}, curSvcName)

	m.UseEffect(c, func() m.Cleanup {
		cancelCall(true)
		if curMethod != nil {
			setReqJSON(state.SampleRequestJSON(curMethod.Desc))
		} else {
			setReqJSON("{}")
		}
		setRespText("")
		setRespMeta("")
		setRespHeader("")
		setRespErr("")
		respFocusedRef.Current = false
		setRespFocused(false)
		setRespFocusSeq(0)
		return nil
	}, curSvcName, clampedMethodIdx)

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
	m.UseEffect(c, func() m.Cleanup {
		if respText != "" && respFocusSeq > 0 && respFocusSeq != appliedRespFocusSeqRef.Current {
			if (singlePane || twoPane) && narrowPane != "response" {
				return nil
			}
			appliedRespFocusSeqRef.Current = respFocusSeq
			if !filterFocusedRef.Current &&
				!reqFocusedRef.Current &&
				focusChangeSeqRef.Current == invokedFocusSeqRef.Current &&
				appHandle.SetFocus != nil {
				appHandle.SetFocus("rpc-resp-scroll")
			}
		}
		return nil
	}, respText != "", respFocusSeq, singlePane, twoPane, narrowPane)

	invoke := func() {
		if curMethod == nil || curMethod.ClientStr || running {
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
		cs.cancel = cancel
		cs.mu.Unlock()

		isCurrent := func() bool {
			cs.mu.Lock()
			ok := cs.seq == mySeq
			cs.mu.Unlock()
			return ok
		}

		// Move focus off the response viewport before clearing respText unmounts it,
		// preventing focus repair from jumping to svc-filter when re-invoking via keyboard.
		if respFocusedRef.Current && appHandle.SetFocus != nil {
			appHandle.SetFocus("rpc-invoke-btn")
		}
		invokedFocusSeqRef.Current = focusChangeSeqRef.Current
		runningRef.Current = true
		setRunning(true)
		setRespText("")
		setRespErr("")
		respFocusedRef.Current = false
		setRespFocused(false)
		setRespFocusSeq(0)
		setRespMeta("Calling " + method.Procedure + "…")
		setRespHeader("Calling…")

		go func() {
			defer func() {
				cancel()
				cs.mu.Lock()
				stillCurrent := cs.seq == mySeq
				if stillCurrent {
					cs.cancel = nil
				}
				cs.mu.Unlock()
				if stillCurrent {
					setRunning(false)
				}
			}()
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
				setRespText(b.String())
				if count == 1 && (singlePaneRef.Current || twoPaneRef.Current) {
					setNarrowPane("response")
				}
				if method.Streaming {
					setRespHeader(fmt.Sprintf("Streaming (%d)…", count))
				}
			})
			if !isCurrent() {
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
					setRespMeta(msg)
					setRespHeader(msg)
					if count > 0 && b.Len() > 0 && isCurrent() {
						if singlePaneRef.Current || twoPaneRef.Current {
							setNarrowPane("response")
						}
						setRespFocusSeq(mySeq)
					}
					return
				}
				if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) || connect.CodeOf(err) == connect.CodeCanceled {
					if count > 0 {
						setRespHeader(fmt.Sprintf("%d %s · Canceled", count, word))
						setRespMeta(fmt.Sprintf("%d %s · Canceled after %s", count, word, elapsed))
						if b.Len() > 0 && isCurrent() {
							setRespFocusSeq(mySeq)
						}
					} else {
						setRespHeader("Canceled")
						setRespMeta(fmt.Sprintf("Canceled after %s", elapsed))
					}
					return
				}
				setRespErr(state.ErrorMessage(err))
				msg := fmt.Sprintf("Failed in %s", elapsed)
				setRespMeta(msg)
				setRespHeader(msg)
				if singlePaneRef.Current || twoPaneRef.Current {
					setNarrowPane("response")
				}
				return
			}
			msg := fmt.Sprintf("%d %s in %s", count, word, elapsed)
			setRespMeta(msg)
			setRespHeader(msg)
			if singlePaneRef.Current || twoPaneRef.Current {
				setNarrowPane("response")
			}
			if count > 0 && b.Len() > 0 && isCurrent() {
				setRespFocusSeq(mySeq)
			}
		}()
	}

	copyResp := func() {
		payload := cmp.Or(respText, respErr)
		if payload == "" {
			return
		}
		clip.Copy(payload)
		p.app.Notify("success", "RPC", "Copied response")
	}

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() {
			return
		}
		if ev.Matches("ctrl+enter") {
			ev.StopPropagation()
			ev.PreventDefault()
			invoke()
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone &&
			!filterFocusedRef.Current && !reqFocusedRef.Current {
			ev.StopPropagation()
			ev.PreventDefault()
			if singlePane && narrowPane != "services" {
				pendingFocusIDRef.Current = "svc-filter"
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
			OnFocusCapture: func(*m.FocusEvent) {
				filterFocusedRef.Current = true
				focusChangeSeqRef.Current++
				setSvcListAutoFocus(false)
			},
			OnBlurCapture: func(*m.FocusEvent) { filterFocusedRef.Current = false },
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
	svcScrolls := len(filtered) > 0 && len(svcRows) > svcVisH
	svcRightPad := max(0, L.PaneX-1)
	filterRightPad := max(0, L.PaneX-1)
	if svcScrolls {
		svcRightPad = L.ScrollGap
		filterRightPad = L.ScrollGap + 1
	}

	var leftBody m.Node
	if len(filtered) == 0 {
		msg := "No RPC services."
		if strings.TrimSpace(filter) != "" {
			msg = fmt.Sprintf("No services match %q.", strings.TrimSpace(filter))
		}
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(paneTopPad, L.PaneX, paneBotPad, L.PaneX),
		}, m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	} else {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(0, 0, paneBotPad, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				focusChangeSeqRef.Current++
				setSvcListFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) { setSvcListFocused(false) },
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if ev.Key != m.KeyEnter || ev.Mod != m.ModNone || filterFocusedRef.Current {
					return
				}
				if curSvc == nil {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				setSvcListAutoFocus(false)
				if singlePane {
					if len(curSvc.Methods) > 0 {
						pendingFocusIDRef.Current = "rpc-methods-" + curSvc.FullName
					} else {
						pendingFocusIDRef.Current = "rpc-req-json"
					}
					setNarrowPane("request")
					return
				}
				if twoPane && narrowPane == "response" {
					if len(curSvc.Methods) > 0 {
						pendingFocusIDRef.Current = "rpc-methods-" + curSvc.FullName
					}
					setNarrowPane("request")
					return
				}
				if len(curSvc.Methods) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("rpc-methods-" + curSvc.FullName)
				}
			},
		}, m.VirtualList(m.VirtualListProps[svcRow]{
			ID:         "rpc-services-list",
			AutoFocus:  svcListAutoFocus,
			Items:      svcRows,
			Selected:   &selIdx,
			ItemHeight: 1,
			ItemKey:    func(r svcRow) string { return r.Key },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect:   func(i int, _ svcRow) { selectServiceAt(i) },
			OnActivate: func(i int, r svcRow) {
				if isNonSelectable(r) {
					return
				}
				selectServiceAt(i)
				if singlePane {
					setSvcListAutoFocus(false)
					if len(r.Service.Methods) > 0 {
						pendingFocusIDRef.Current = "rpc-methods-" + r.Service.FullName
					} else {
						pendingFocusIDRef.Current = "rpc-req-json"
					}
					setNarrowPane("request")
				} else if twoPane && narrowPane == "response" {
					setNarrowPane("request")
				}
			},
			RenderItem: func(r svcRow, _ int, selected, focused bool) m.Node {
				if r.IsSpacer {
					return m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed()})
				}
				if r.IsHeader {
					return listGroupHeader(L, th, r.Label)
				}
				rowFocused := focused || svcListFocused
				nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
				if selected && rowFocused {
					nameSt = nameSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
				} else if selected {
					nameSt = nameSt.FGColor(th.FGHighlight).BGColor(selBG)
				}
				return listRowFocus(L, th, selected, rowFocused, svcRightPad,
					m.HStack(
						m.Text(r.Label, nameSt),
					).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				)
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
	narrowActions := !singlePane && !twoPane && winW < rpcNarrowActionsW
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
		actionW += L.GapInline + m.StringWidth(resetLabel)
	}
	actionRows := 1
	if actionW > midContentW {
		actionRows = 2
	}

	fullNameTopPad := paneTopPad
	fullNameBotPad := L.PaneY
	if wsH >= 20 {
		fullNameBotPad = max(1, L.PaneY)
	}

	var midHeaderRight m.Node
	var midBody []m.Node
	if curSvc == nil {
		midBody = append(midBody, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(paneTopPad, L.PaneX, paneBotPad, L.PaneX),
		}, m.Text("Select a service to inspect.",
			m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
	} else {
		midHeaderTitle = curSvc.Short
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
		fixedH := 2 + fullNameH + methodBottomGap + dividerH + taBorderH + actionTopPad + actionRows + actionBotPad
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
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(fullNameTopPad, L.PaneX, fullNameBotPad, L.PaneX),
		}, m.Text(curSvc.FullName, m.NewStyle().FGColor(th.FGSecondary).Truncate())))

		if len(curSvc.Methods) == 0 {
			midBody = append(midBody, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, L.PaneY),
			}, m.Text("No methods registered.",
				m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
		} else {
			methRightPad := max(0, L.PaneX-1)
			if methodsScroll {
				methRightPad = L.ScrollGap
			}
			midBody = append(midBody, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).H(methodH+methodBottomGap).Fixed().PadTRBL(0, 0, methodBottomGap, 0),
				OnFocusCapture: func(*m.FocusEvent) {
					focusChangeSeqRef.Current++
					setMethListFocused(true)
					setSvcListAutoFocus(false)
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
					tagColor := m.Mix(th.BG, th.FGSecondary, 0.85)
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
						tagSt = tagSt.FGColor(tagColor).BGColor(selBG)
					}
					content := m.HStack(
						m.Text(rm.Name, nameSt),
						m.Text(tag, tagSt),
					).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
					return listRowFocus(L, th, selected, rowFocused, methRightPad, content)
				},
			})))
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
				Style: m.NewStyle().WPct(100).H(1).Fixed().PadXY(L.PaneX, 0).Clip(),
			}, reqHeaderNode),
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0),
				OnFocusCapture: func(*m.FocusEvent) {
					reqFocusedRef.Current = true
					focusChangeSeqRef.Current++
					setReqFocused(true)
					setSvcListAutoFocus(false)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					reqFocusedRef.Current = false
					setReqFocused(false)
				},
			}, framedTextArea(th, reqFocused, taBoxH, m.TextAreaProps{
				ID:       "rpc-req-json",
				Value:    &reqJSON,
				MinRows:  taVisRows,
				MaxRows:  taVisRows,
				SoftWrap: true,
				ReadOnly: curMethod != nil && curMethod.ClientStr,
				OnChange: setReqJSON,
				OnSubmit: func(string) { invoke() },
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
							pendingFocusIDRef.Current = "rpc-services-list"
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
			uiBtnLoading("rpc-invoke-btn", invokeLabel, m.ButtonSolid, m.RolePrimary, curMethod == nil || curMethod.ClientStr, running, invoke),
		}
		if running {
			actionBtns = append(actionBtns, m.Box(m.Props{
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { cancelFocusedRef.Current = true },
				OnBlurCapture:  func(*m.FocusEvent) { cancelFocusedRef.Current = false },
			}, uiBtn("rpc-cancel-btn", "Cancel", m.ButtonFlat, m.RoleDanger, false, func() {
				if appHandle.SetFocus != nil {
					if respText != "" {
						if singlePane || twoPane {
							pendingFocusIDRef.Current = "rpc-resp-scroll"
							setNarrowPane("response")
						} else {
							appHandle.SetFocus("rpc-resp-scroll")
						}
					} else {
						appHandle.SetFocus("rpc-invoke-btn")
					}
				}
				cancelCall(false)
			})))
		}
		if !(running && narrowActions) {
			actionBtns = append(actionBtns, uiBtn("rpc-reset-btn", resetLabel, m.ButtonText, m.RoleDefault, curMethod == nil || curMethod.ClientStr, func() {
				if curMethod != nil {
					setReqJSON(state.SampleRequestJSON(curMethod.Desc))
				}
			}))
		}

		midBody = append(midBody, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(actionTopPad, L.PaneX, actionBotPad, L.PaneX),
		}, m.HStack(actionBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter))))
	}

	midChildren := make([]m.Node, 0, 1+len(midBody))
	midChildren = append(midChildren, paneHeader(L, th,
		m.Text(midHeaderTitle, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Truncate()),
		midHeaderRight,
	))
	midChildren = append(midChildren, midBody...)

	mid := m.Box(m.Props{
		Style:          midStyle,
		OnFocusCapture: func(*m.FocusEvent) { setSvcListAutoFocus(false) },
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
		respHeaderParts = append(respHeaderParts, flushTextBtn("rpc-resp-copy", "Copy", th.FGSecondary, copyResp))
	}
	var respHeaderRight m.Node
	if len(respHeaderParts) == 1 {
		respHeaderRight = respHeaderParts[0]
	} else if len(respHeaderParts) > 1 {
		respHeaderRight = m.HStack(respHeaderParts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	}

	var rightBody []m.Node

	if respText != "" {
		if curMethod != nil {
			rightBody = append(rightBody, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(paneTopPad, L.PaneX, fullNameBotPad, L.PaneX),
			}, m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGSecondary).Truncate())))
		}
		if respErr != "" {
			rightBody = append(rightBody, m.Box(m.Props{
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
			frameTopPad = paneTopPad
		}
		rightBody = append(rightBody, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col().
				PadTRBL(frameTopPad, L.PaneX, paneBotPad, L.PaneX),
			OnFocusCapture: func(*m.FocusEvent) {
				respFocusedRef.Current = true
				setSvcListAutoFocus(false)
				setRespFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				respFocusedRef.Current = false
				setRespFocused(false)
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
				WithBorder(m.BorderRounded).WithBorderColor(respBorderCol),
		}, m.ScrollView(m.ScrollViewProps{
			ID:        "rpc-resp-scroll",
			Focusable: true,
			Style:     m.NewStyle().WPct(100).HPct(100).BGColor(th.BG),
		}, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Col().BGColor(th.BG).PadTRBL(0, L.ScrollGap, 0, L.CardX),
		}, codeRows...)))))
	} else {
		var respNodes []m.Node
		estSchemaH := paneTopPad + paneBotPad
		respInnerW := max(12, rightPaneW-L.PaneX*2)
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
			respNodes = append(respNodes, m.Spinner(m.SpinnerProps{Label: respMeta}))
			estSchemaH += max(1, wrapLines(respInnerW, respMeta))
		}
		if respErr != "" {
			if curMethod != nil {
				respNodes = append(respNodes, m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGSecondary).Truncate()))
				estSchemaH++
			}
			respNodes = append(respNodes, m.Text(respErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estSchemaH += wrapLines(respInnerW, respErr)
		}
		if !running && respErr == "" {
			if respHeader == "Canceled" {
				respNodes = append(respNodes, m.Text(respMeta, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				estSchemaH += wrapLines(respInnerW, respMeta)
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
							m.Text(label, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
							m.Text(value, m.NewStyle().FGColor(valFG).WPct(100).WrapMode(m.WrapWord)),
						).Gap(0).Style(m.NewStyle().WPct(100))
					}
					metaH += vLines
					return m.HStack(
						m.Text(label, m.NewStyle().W(rpcMetaLabelW).Fixed().FGColor(th.FGSecondary).NoWrapText()),
						m.Text(value, m.NewStyle().FGColor(valFG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					).Style(m.NewStyle().WPct(100).Align(m.AlignStart))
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
				}
				respNodes = append(respNodes,
					m.Text(curMethod.Procedure, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().WrapMode(m.WrapWord)),
					m.Divider(),
					m.VStack(metaRows...).Gap(0).Style(m.NewStyle().WPct(100)),
					m.Text(hintText, m.NewStyle().FGColor(hintFG).WrapMode(m.WrapWord)),
				)
				estSchemaH += wrapLines(respInnerW, curMethod.Procedure) + 1 + metaH + wrapLines(respInnerW, hintText)
			} else {
				emptyHint := "Select a method to inspect."
				respNodes = append(respNodes, m.Text(emptyHint,
					m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				estSchemaH += wrapLines(respInnerW, emptyHint)
			}
		}
		estSchemaH += max(0, len(respNodes)-1) * L.GapBlock
		respEmptyScrolls := estSchemaH > wsH-2
		respPadR := L.PaneX
		if respEmptyScrolls {
			respPadR = L.ScrollGap
		}

		respBody := m.VStack(respNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).PadTRBL(paneTopPad, respPadR, paneBotPad, L.PaneX),
		)
		rightBody = append(rightBody, m.ScrollView(m.ScrollViewProps{
			ID:        "rpc-resp-empty",
			Focusable: respErr != "" || respEmptyScrolls,
			Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, respBody))
	}

	var compactReqHeaderRight m.Node
	if curSvc != nil && midHeaderRight != nil {
		compactReqHeaderRight = m.HStack(
			m.Text(curSvc.Short, m.NewStyle().FGColor(th.FGSecondary).MinW(0).Truncate()),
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
				setNarrowPane("services")
			}),
			segmentedChip("rpc-pane-request", "Request", m.Color{}, activePane == "request", func() {
				setSvcListAutoFocus(false)
				setNarrowPane("request")
			}),
			segmentedChip("rpc-pane-response", "Response", m.Color{}, activePane == "response", func() {
				setSvcListAutoFocus(false)
				setNarrowPane("response")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		var hdrRight m.Node
		var paneContent m.Node
		switch activePane {
		case "request":
			hdrRight = compactReqHeaderRight
			paneContent = m.Box(m.Props{
				Key:            "rpc-narrow-request",
				Style:          m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(*m.FocusEvent) { setSvcListAutoFocus(false) },
			}, midBody...)
		case "response":
			hdrRight = respHeaderRight
			paneContent = m.Box(m.Props{
				Key:            "rpc-narrow-response",
				Style:          m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(*m.FocusEvent) { setSvcListAutoFocus(false) },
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
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, switcher, hdrRight),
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
				setSvcListAutoFocus(false)
				setNarrowPane("request")
			}),
			segmentedChip("rpc-pane-response", "Response", m.Color{}, activeRight == "response", func() {
				setSvcListAutoFocus(false)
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
			}, midBody...)
		}
		tabbedRight := m.Box(m.Props{
			Style:          m.NewStyle().Grow(1).MinW(0).HPct(100).Col(),
			OnFocusCapture: func(*m.FocusEvent) { setSvcListAutoFocus(false) },
		},
			paneHeader(L, th, switcher, hdrRight),
			rightTabBody,
		)
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()}, left, tabbedRight)
	}

	rightChildren := make([]m.Node, 0, 1+len(rightBody))
	rightChildren = append(rightChildren, paneHeader(L, th,
		m.Text("Response", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()),
		respHeaderRight,
	))
	rightChildren = append(rightChildren, rightBody...)

	right := m.Box(m.Props{
		Style:          rightStyle,
		OnFocusCapture: func(*m.FocusEvent) { setSvcListAutoFocus(false) },
	}, rightChildren...)

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()}, left, mid, right)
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
		"Lsp":   "LSP",
		"Mcp":   "MCP",
		"Api":   "API",
		"Http":  "HTTP",
		"Sql":   "SQL",
		"Oauth": "OAuth",
	}
	runes := []rune(label)
	var out strings.Builder
	out.Grow(len(label))
	start := 0
	flush := func(end int) {
		if end <= start {
			return
		}
		tok := string(runes[start:end])
		if repl, ok := acronyms[tok]; ok {
			out.WriteString(repl)
		} else {
			out.WriteString(tok)
		}
		start = end
	}
	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) && !unicode.IsUpper(runes[i-1]) {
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
