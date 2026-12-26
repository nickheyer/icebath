package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

type topView string

const (
	viewChat      topView = "chat"
	viewWorkspace topView = "workspace"
	viewSystem    topView = "system"
	viewSettings  topView = "settings"
)

var (
	topBarFocused    atomic.Bool
	topBarFocusSeq   atomic.Uint64
	chatOpenQMounted atomic.Bool
)

// Run connects to icebath and runs the Matrix terminal UI until exit or ctx cancellation.
func Run(ctx context.Context) error {
	prefs := LoadPrefs()
	app := state.New(ctx)
	defer app.Close()

	dark, light := BuildThemes(prefs.Palette, prefs.Compact)
	opts := []m.Option{
		m.WithAltScreen(),
		m.WithMouse(m.MouseModeAll),
		m.WithTitle("icebath"),
	}
	switch prefs.Mode {
	case "dark":
		opts = append(opts, m.WithTheme(dark))
	case "light":
		opts = append(opts, m.WithTheme(light))
	default:
		opts = append(opts, m.WithAutoTheme(dark, light))
	}

	root := m.ErrorBoundary(
		func(err error, _ string, reset func()) m.Node {
			return errorFallbackComp(errorFallbackProps{err: err, reset: reset})
		},
		themeShellComp(themeShellProps{app: app, initialPrefs: prefs}),
	)
	return m.RunContext(ctx, root, opts...)
}

type errorFallbackProps struct {
	err   error
	reset func()
}

var errorFallbackComp = m.Component(func(c *m.Ctx, p errorFallbackProps) m.Node {
	th := m.UseTheme(c)
	return m.VStack(
		m.Text("UI render error: "+p.err.Error(), m.NewStyle().FGColor(th.Error).Bold().WrapMode(m.WrapWord)),
		uiBtn("err-recover", "Recover", m.ButtonSolid, m.RolePrimary, false, p.reset),
	).Gap(1).Padding(2)
})

type themeShellProps struct {
	app          *state.App
	initialPrefs Prefs
}

var themeShellComp = m.Component(func(c *m.Ctx, p themeShellProps) m.Node {
	rootTh := m.UseTheme(c)
	appHandle := m.UseApp(c)
	prefs, setPrefs := m.UseState(c, p.initialPrefs)
	manualLockedRef := m.UseRef(c, p.initialPrefs.Mode != "auto")

	themes := m.UseMemo(c, func() [2]m.Theme {
		dark, light := BuildThemes(prefs.Palette, prefs.Compact)
		return [2]m.Theme{dark, light}
	}, prefs.Palette, prefs.Compact)

	activeTheme := themes[0]
	switch prefs.Mode {
	case "dark":
		activeTheme = themes[0]
	case "light":
		activeTheme = themes[1]
	default:
		if rootTh.Mode == m.ModeLight {
			activeTheme = themes[1]
		}
	}

	applyPrefs := func(next Prefs) {
		setPrefs(next)
		next.Save()
		nextDark, nextLight := BuildThemes(next.Palette, next.Compact)
		switch next.Mode {
		case "dark":
			manualLockedRef.Current = true
			appHandle.SetTheme(nextDark)
		case "light":
			manualLockedRef.Current = true
			appHandle.SetTheme(nextLight)
		default:
			// Avoid calling Root.SetTheme while auto mode is still unlocked so OSC 11 and
			// DEC 2031 keep driving dark/light transitions live; ThemeContext.Provider applies
			// palette and density updates across the entire tree and portals.
			if manualLockedRef.Current {
				var caps m.Capabilities
				if appHandle.Capabilities != nil {
					caps = appHandle.Capabilities()
				}
				if caps.HasBackground && !caps.BackgroundIsDark {
					appHandle.SetTheme(nextLight)
				} else {
					appHandle.SetTheme(nextDark)
				}
			}
		}
	}

	return m.ThemeContext.Provider(activeTheme,
		shellComp(shellProps{
			app:           p.app,
			prefs:         prefs,
			onPrefsChange: applyPrefs,
		}),
	)
})

type scopedSubCtx struct {
	dest string
	ctx  string
}

type footerNotice struct {
	ID    uint64
	Level string
	Title string
	Body  string
}

type askInputDraft struct {
	key  string
	text string
}

type askSubmitState struct {
	submittingKey string
	submittingSeq uint64
	errKey        string
	errMsg        string
}

type shellProps struct {
	app           *state.App
	prefs         Prefs
	onPrefsChange func(Prefs)
}

var shellComp = m.Component(func(c *m.Ctx, p shellProps) m.Node {
	th := m.UseTheme(c)
	appHandle := m.UseApp(c)
	win := m.UseWindowSize(c)

	link := m.UseStore(c, p.app.Link)
	sessions := m.UseStore(c, p.app.Sessions)
	active := m.UseStore(c, p.app.Active)
	asks := m.UseStore(c, p.app.Asks)
	notices := m.UseStore(c, p.app.Notices)
	action := m.UseStore(c, p.app.Actions)
	widgets := m.UseStore(c, p.app.Widgets)
	voice := m.UseStore(c, p.app.Voice)

	prefs := p.prefs
	L := layoutForSize(prefs.Compact, win.W, win.H)
	canSide := win.W >= 96
	canInsp := win.W >= 100

	curView, setCurView := m.UseState(c, viewChat)
	curViewRef := m.UseRef(c, curView)
	curViewRef.Current = curView
	wsActiveID, setWsActiveID := m.UseState(c, "providers")
	wsActivateSeq, setWsActivateSeq := m.UseUpdater(c, uint64(0))
	wsSubCtx, setWsSubCtx := m.UseState(c, scopedSubCtx{})
	wsKbCanInspect, setWsKbCanInspect := m.UseState(c, false)
	wsKbFormOpen, setWsKbFormOpen := m.UseState(c, false)
	wsFormOpen, setWsFormOpen := m.UseState(c, false)
	sysActiveID, setSysActiveID := m.UseState(c, "setup")
	sysActivateSeq, setSysActivateSeq := m.UseUpdater(c, uint64(0))
	sysActiveIDRef := m.UseRef(c, sysActiveID)
	sysActiveIDRef.Current = sysActiveID
	sysSubCtx, setSysSubCtx := m.UseState(c, scopedSubCtx{})
	showNavRail, setShowNavRail := m.UseState(c, true)
	showNavRailRef := m.UseRef(c, showNavRail)
	showNavRailRef.Current = showNavRail
	topMenuExpandSeq, setTopMenuExpandSeq := m.UseUpdater(c, uint64(0))
	topMenuFocusedRef := m.UseRef(c, false)
	railFocusedBeforePaletteRef := m.UseRef(c, false)
	paletteExpandRailRef := m.UseRef(c, false)
	paletteCollapseActivateRef := m.UseRef(c, false)
	navDrawerOpen, setNavDrawerOpen := m.UseState(c, false)
	navDrawerOpenRef := m.UseRef(c, navDrawerOpen)
	navDrawerOpenRef.Current = navDrawerOpen
	chatInspTab, setChatInspTab := m.UseState(c, "info")
	chatInspSeq, setChatInspSeq := m.UseUpdater(c, uint64(0))
	chatDraftsRef := m.UseRef(c, map[string]string{})
	lastDraftProfileSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	if link.ProfileSwitchSeq != lastDraftProfileSeqRef.Current {
		clear(chatDraftsRef.Current)
		lastDraftProfileSeqRef.Current = link.ProfileSwitchSeq
	}
	narrowModal, setNarrowModal := m.UseState(c, "")
	openRenameSeq, setOpenRenameSeq := m.UseUpdater(c, uint64(0))
	openModelSeq, setOpenModelSeq := m.UseUpdater(c, uint64(0))
	settingsSection, setSettingsSection := m.UseState(c, "")
	settingsKey, setSettingsKey := m.UseState(c, "")
	settingsIsToggle, setSettingsIsToggle := m.UseState(c, false)
	settingsCanBack, setSettingsCanBack := m.UseState(c, false)
	settingsFilterFocused, setSettingsFilterFocused := m.UseState(c, false)
	settingsDrillHint, setSettingsDrillHint := m.UseState(c, "")
	settingsNavSeq, setSettingsNavSeq := m.UseUpdater(c, uint64(0))
	settingsSeqCounterRef := m.UseRef(c, uint64(0))
	selectedSvc, setSelectedSvc := m.UseState(c, "")
	rpcEscRef := m.UseRef(c, (func() bool)(nil))
	showSide, setShowSide := m.UseState(c, !prefs.HideSide)
	showRight, setShowRight := m.UseState(c, !prefs.HideRight && (win.W >= 140 || prefs.HideSide))
	paletteOpen, setPaletteOpen := m.UseState(c, false)
	askDialogOpen, setAskDialogOpen := m.UseState(c, false)
	askDraft, updateAskDraft := m.UseUpdater(c, askInputDraft{})
	askState, updateAskState := m.UseUpdater(c, askSubmitState{})
	askSubmitSeqRef := m.UseRef(c, uint64(0))
	askDeclineFocused, setAskDeclineFocused := m.UseState(c, false)
	askDetailScrollFocused, setAskDetailScrollFocused := m.UseState(c, false)
	confirmDelSessID, setConfirmDelSessID := m.UseState(c, "")
	confirmDelSessTitle, setConfirmDelSessTitle := m.UseState(c, "")
	delSessScrollFocused, setDelSessScrollFocused := m.UseState(c, false)
	latestNoticeID := uint64(0)
	if len(notices) > 0 {
		latestNoticeID = notices[len(notices)-1].ID
	}
	seenNoticeIDRef := m.UseRef(c, latestNoticeID)
	activeNotice, updateActiveNotice := m.UseUpdater(c, footerNotice{})
	lastActionSeq := m.UseRef(c, uint64(0))

	paletteOpenRef := m.UseRef(c, paletteOpen)
	paletteOpenRef.Current = paletteOpen
	narrowModalRef := m.UseRef(c, narrowModal)
	askDialogOpenRef := m.UseRef(c, askDialogOpen)
	askDialogOpenRef.Current = askDialogOpen
	hasAsksRef := m.UseRef(c, len(asks) > 0)
	hasAsksRef.Current = len(asks) > 0
	confirmDelSessIDRef := m.UseRef(c, confirmDelSessID)
	confirmDelSessIDRef.Current = confirmDelSessID
	winWRef := m.UseRef(c, win.W)
	winWRef.Current = win.W
	activeBusyRef := m.UseRef(c, active.Busy)
	activeBusyRef.Current = active.Busy
	showSideRef := m.UseRef(c, showSide)
	showSideRef.Current = showSide
	showRightRef := m.UseRef(c, showRight)
	showRightRef.Current = showRight

	effectiveRight := showRight && canInsp
	effectiveSide := showSide && canSide && !(effectiveRight && win.W < 140)
	effectiveNarrowModal := narrowModal
	if win.W >= 100 || (narrowModal == "sidebar" && canSide) {
		effectiveNarrowModal = ""
	}
	narrowModalRef.Current = effectiveNarrowModal
	wideNavRail := (win.W <= 0 || win.W >= navRailBreakpoint) && showNavRail
	wideNavRailRef := m.UseRef(c, wideNavRail)
	wideNavRailRef.Current = wideNavRail
	effectiveNavDrawer := navDrawerOpen && win.W > 0 && win.W < navRailBreakpoint && (curView == viewWorkspace || curView == viewSystem)
	navDrawerOpenRef.Current = effectiveNavDrawer

	services := m.UseMemo(c, func() []state.RPCService {
		return state.DiscoverServices()
	}, m.OnMount)

	// Surface new notices in the bottom footer strip without overlapping buttons or modals.
	m.UseEffect(c, func() m.Cleanup {
		if latestNoticeID == 0 || latestNoticeID <= seenNoticeIDRef.Current {
			return nil
		}
		var newest state.Notice
		found := false
		for _, n := range notices {
			if n.ID > seenNoticeIDRef.Current && (!found || n.ID >= newest.ID) {
				newest = n
				found = true
			}
		}
		if !found {
			return nil
		}
		seenNoticeIDRef.Current = newest.ID
		title, body := formatNoticeToast(newest.Title, newest.Text)
		if title == "" && body == "" {
			return nil
		}
		updateActiveNotice(func(footerNotice) footerNotice {
			return footerNotice{
				ID:    newest.ID,
				Level: newest.Level,
				Title: title,
				Body:  body,
			}
		})
		return nil
	}, latestNoticeID)

	uiModalOpen := useAnyUIModalOpen(c)
	modalOpen := uiModalOpen || paletteOpen || (askDialogOpen && len(asks) > 0) || confirmDelSessID != "" || effectiveNarrowModal != "" || effectiveNavDrawer

	// Auto-dismiss the active footer notice after a level-appropriate timeout,
	// pausing while any modal is open so notices remain visible after closing the modal.
	m.UseEffect(c, func() m.Cleanup {
		if activeNotice.ID == 0 || modalOpen {
			return nil
		}
		noticeID := activeNotice.ID
		dur := 4 * time.Second
		if activeNotice.Level == "warning" || activeNotice.Level == "error" {
			dur = 6 * time.Second
		}
		ctx, cancel := context.WithCancel(p.app.Context())
		go func() {
			timer := time.NewTimer(dur)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				updateActiveNotice(func(cur footerNotice) footerNotice {
					if cur.ID == noticeID {
						return footerNotice{}
					}
					return cur
				})
			}
		}()
		return cancel
	}, activeNotice.ID, modalOpen)

	// Open sessionless ask modal automatically when the active global prompt changes.
	topAskKey := ""
	topAskAgain := false
	if len(asks) > 0 {
		topAskKey = asks[0].Key
		topAskAgain = asks[0].Again
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		updateAskDraft(func(askInputDraft) askInputDraft { return askInputDraft{key: topAskKey} })
		askSubmitSeqRef.Current++
		updateAskState(func(askSubmitState) askSubmitState { return askSubmitState{} })
		setAskDeclineFocused(false)
		setAskDetailScrollFocused(false)
		if topAskKey != "" {
			setPaletteOpen(false)
			setAskDialogOpen(true)
		} else {
			setAskDialogOpen(false)
		}
		return nil
	}, topAskKey, topAskAgain, link.ProfileSwitchSeq)
	m.UseLayoutEffect(c, func() m.Cleanup {
		setAskDeclineFocused(false)
		setAskDetailScrollFocused(false)
		return nil
	}, askDialogOpen)

	prevWsIDRef := m.UseRef(c, wsActiveID)
	prevSysIDRef := m.UseRef(c, sysActiveID)
	// Clear one-shot chat modal triggers, narrow drawers, and view-scoped footer sub-contexts on route change.
	m.UseLayoutEffect(c, func() m.Cleanup {
		wsChanged := prevWsIDRef.Current != wsActiveID
		prevWsIDRef.Current = wsActiveID
		sysChanged := prevSysIDRef.Current != sysActiveID
		prevSysIDRef.Current = sysActiveID
		if curView != viewChat {
			setOpenRenameSeq(func(uint64) uint64 { return 0 })
			setOpenModelSeq(func(uint64) uint64 { return 0 })
			setNarrowModal("")
		}
		if curView != viewWorkspace && curView != viewSystem {
			setNavDrawerOpen(false)
		}
		if curView != viewWorkspace {
			setWsSubCtx(scopedSubCtx{})
			setWsActivateSeq(func(uint64) uint64 { return 0 })
		}
		if curView != viewWorkspace || wsChanged {
			setWsFormOpen(false)
			setWsKbFormOpen(false)
			setWsKbCanInspect(false)
		}
		if curView != viewSettings {
			setSettingsCanBack(false)
			setSettingsIsToggle(false)
			setSettingsFilterFocused(false)
			setSettingsDrillHint("")
		}
		if curView != viewSystem {
			setSysSubCtx(scopedSubCtx{})
			setSysActivateSeq(func(uint64) uint64 { return 0 })
		}
		if curView != viewSystem || sysChanged {
			if curView != viewSystem || sysActiveID != "rpc" {
				rpcEscRef.Current = nil
			}
		}
		return nil
	}, curView, wsActiveID, sysActiveID)

	// Dismiss any open Delete session confirmation modal and reset RPC Explorer service selection on profile switch.
	// Sessionless Ask state is already reset and re-evaluated on ProfileSwitchSeq in the ask layout effect above.
	lastDelModalProfileSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if link.ProfileSwitchSeq != lastDelModalProfileSeqRef.Current {
			lastDelModalProfileSeqRef.Current = link.ProfileSwitchSeq
			setConfirmDelSessID("")
			setConfirmDelSessTitle("")
			setDelSessScrollFocused(false)
			setSelectedSvc("")
		}
		return nil
	}, link.ProfileSwitchSeq)

	// Close narrow sidebar/inspector/nav drawers automatically when the terminal widens,
	// and hand focus from top-nav-menu or the closing narrow Nav Drawer onto the wide nav rail.
	anyShellModalOpen := paletteOpen || (askDialogOpen && len(asks) > 0) || confirmDelSessID != ""
	navMenuBeforeShellModalRef := m.UseRef(c, false)
	navRailBeforeShellModalRef := m.UseRef(c, false)
	prevShellModalLayoutRef := m.UseRef(c, anyShellModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		wasOpen := prevShellModalLayoutRef.Current
		prevShellModalLayoutRef.Current = anyShellModalOpen
		if !wasOpen && anyShellModalOpen {
			navMenuBeforeShellModalRef.Current = topMenuFocusedRef.Current || effectiveNavDrawer
			navRailBeforeShellModalRef.Current = (curView == viewWorkspace || curView == viewSystem) && isNavRailFocused()
		}
		return nil
	}, anyShellModalOpen, effectiveNavDrawer, curView)
	prevWideNavRailRef := m.UseRef(c, wideNavRail)
	prevEffectiveNavDrawerRef := m.UseRef(c, effectiveNavDrawer)
	m.UseEffect(c, func() m.Cleanup {
		wasWide := prevWideNavRailRef.Current
		prevWideNavRailRef.Current = wideNavRail
		wasDrawer := prevEffectiveNavDrawerRef.Current
		prevEffectiveNavDrawerRef.Current = effectiveNavDrawer
		if win.W >= 100 || (narrowModal == "sidebar" && canSide) {
			setNarrowModal("")
		}
		if win.W >= navRailBreakpoint && navDrawerOpen {
			setNavDrawerOpen(false)
		}
		if curView != viewWorkspace && curView != viewSystem {
			topMenuFocusedRef.Current = false
			return nil
		}
		if !wasWide && wideNavRail {
			paletteCollapseActivateRef.Current = false
			wasTopMenu := topMenuFocusedRef.Current
			topMenuFocusedRef.Current = false
			if wasTopMenu || wasDrawer || navMenuBeforeShellModalRef.Current {
				if anyShellModalOpen {
					paletteExpandRailRef.Current = true
				} else if !anyUIModalOpen() && appHandle.SetFocus != nil {
					if curView == viewWorkspace {
						appHandle.SetFocus("ws-nav-rail")
					} else if curView == viewSystem {
						appHandle.SetFocus("sys-nav-rail")
					}
				}
			}
		} else if wasWide && !wideNavRail {
			paletteExpandRailRef.Current = false
			if anyShellModalOpen && navRailBeforeShellModalRef.Current {
				paletteCollapseActivateRef.Current = true
			}
		}
		return nil
	}, win.W, canSide, narrowModal, navDrawerOpen, wideNavRail, effectiveNavDrawer, curView, anyShellModalOpen)

	// Restore keyboard focus after shell modals close (Chat composer/question,
	// or wide Workspace/System nav rail when jumping via Command Palette from a top-bar control).
	// Runs in passive UseEffect so it executes after Matrix's post-commit focusManager.repair()
	// pops the closing FocusTrap and cannot be clobbered back onto a still-mounted pre-modal target.
	prevShellModalOpenRef := m.UseRef(c, anyShellModalOpen)
	viewBeforeShellModalRef := m.UseRef(c, curView)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevShellModalOpenRef.Current
		prevShellModalOpenRef.Current = anyShellModalOpen
		if !wasOpen && anyShellModalOpen {
			viewBeforeShellModalRef.Current = curView
			return nil
		}
		if !anyShellModalOpen {
			expandRail := paletteExpandRailRef.Current
			collapseActivate := paletteCollapseActivateRef.Current
			navMenuBeforeShellModalRef.Current = false
			navRailBeforeShellModalRef.Current = false
			paletteExpandRailRef.Current = false
			paletteCollapseActivateRef.Current = false
			railFocusedBeforePaletteRef.Current = false
			if wasOpen && !anyUIModalOpen() {
				if collapseActivate && !wideNavRail && (curView == viewWorkspace || curView == viewSystem) {
					if curView == viewWorkspace {
						setWsActivateSeq(func(n uint64) uint64 { return n + 1 })
					} else if curView == viewSystem {
						setSysActivateSeq(func(n uint64) uint64 { return n + 1 })
					}
				} else if expandRail && wideNavRail && (curView == viewWorkspace || curView == viewSystem) && appHandle.SetFocus != nil {
					if curView == viewWorkspace {
						appHandle.SetFocus("ws-nav-rail")
					} else if curView == viewSystem {
						appHandle.SetFocus("sys-nav-rail")
					}
				} else if appHandle.SetFocus != nil {
					if curView == viewChat {
						if hasActiveOpenQuestion(active) && chatOpenQMounted.Load() {
							appHandle.SetFocus("q-input")
						} else {
							appHandle.SetFocus("chat-composer")
						}
					} else if curView != viewBeforeShellModalRef.Current && wideNavRail {
						if curView == viewWorkspace && wsActivateSeq == 0 {
							appHandle.SetFocus("ws-nav-rail")
						} else if curView == viewSystem && sysActivateSeq == 0 {
							appHandle.SetFocus("sys-nav-rail")
						}
					}
				}
			}
		}
		return nil
	}, anyShellModalOpen, curView, wideNavRail, wsActivateSeq, sysActivateSeq)

	// Focus the newly expanded nav rail synchronously when reopened via the top-bar menu
	// trigger, active space tab, or Ctrl+B from top-nav-menu (avoiding 1-frame focus bounce).
	lastTopMenuExpandSeqRef := m.UseRef(c, uint64(0))
	m.UseLayoutEffect(c, func() m.Cleanup {
		if curView != viewWorkspace && curView != viewSystem {
			lastTopMenuExpandSeqRef.Current = topMenuExpandSeq
			return nil
		}
		if topMenuExpandSeq == 0 || topMenuExpandSeq == lastTopMenuExpandSeqRef.Current {
			return nil
		}
		if !wideNavRail || anyShellModalOpen || anyUIModalOpen() {
			return nil
		}
		lastTopMenuExpandSeqRef.Current = topMenuExpandSeq
		if appHandle.SetFocus != nil {
			if curView == viewWorkspace {
				appHandle.SetFocus("ws-nav-rail")
			} else if curView == viewSystem {
				appHandle.SetFocus("sys-nav-rail")
			}
		}
		return nil
	}, topMenuExpandSeq, wideNavRail, curView, anyShellModalOpen)

	toggleSide := func() {
		setCurView(viewChat)
		w := winWRef.Current
		cSide := w >= 96
		cInsp := w >= 100
		if !cSide {
			if narrowModalRef.Current == "sidebar" {
				setNarrowModal("")
			} else {
				setNarrowModal("sidebar")
			}
			return
		}
		setNarrowModal("")
		effR := showRightRef.Current && cInsp
		effS := showSideRef.Current && cSide && !(effR && w < 140)
		next := !effS
		setShowSide(next)
		if next && w < 140 {
			setShowRight(false)
		}
	}

	toggleRight := func() {
		setCurView(viewChat)
		w := winWRef.Current
		cInsp := w >= 100
		if !cInsp {
			if narrowModalRef.Current == "inspector" {
				setNarrowModal("")
			} else {
				setNarrowModal("inspector")
			}
			return
		}
		setNarrowModal("")
		effR := showRightRef.Current && cInsp
		next := !effR
		setShowRight(next)
		if next && w < 140 {
			setShowSide(false)
		}
	}

	openInspectorTab := func(tab string) {
		if tab != "" {
			setChatInspTab(tab)
			setChatInspSeq(func(n uint64) uint64 { return n + 1 })
		}
		setCurView(viewChat)
		w := winWRef.Current
		if w < 100 {
			setNarrowModal("inspector")
			return
		}
		setNarrowModal("")
		setShowRight(true)
		if w < 140 {
			setShowSide(false)
		}
	}

	openSessionsSidebar := func() {
		setCurView(viewChat)
		w := winWRef.Current
		if w < 96 {
			setNarrowModal("sidebar")
			return
		}
		setNarrowModal("")
		setShowSide(true)
		if w < 140 {
			setShowRight(false)
		}
	}

	openWorkspace := func(id string) {
		paletteExpandRailRef.Current = false
		paletteCollapseActivateRef.Current = false
		if id != "" {
			setWsActiveID(id)
		}
		setNavDrawerOpen(false)
		setCurView(viewWorkspace)
		setWsActivateSeq(func(n uint64) uint64 { return n + 1 })
	}

	openSystem := func(id string) {
		paletteExpandRailRef.Current = false
		paletteCollapseActivateRef.Current = false
		if id != "" {
			setSysActiveID(id)
		}
		setNavDrawerOpen(false)
		setCurView(viewSystem)
		setSysActivateSeq(func(n uint64) uint64 { return n + 1 })
	}

	toggleNavSidebar := func() {
		w := winWRef.Current
		if w > 0 && w < navRailBreakpoint {
			setNavDrawerOpen(!navDrawerOpenRef.Current)
			return
		}
		next := !showNavRailRef.Current
		if next && topMenuFocusedRef.Current {
			topMenuFocusedRef.Current = false
			setTopMenuExpandSeq(func(n uint64) uint64 { return n + 1 })
		}
		setShowNavRail(next)
		if next {
			setNavDrawerOpen(false)
		}
	}

	openSettingsManual := func() {
		setSettingsSection("")
		setSettingsKey("")
		setSettingsNavSeq(func(uint64) uint64 { return 0 })
		setCurView(viewSettings)
	}

	openSettingsTarget := func(sec, key string) {
		setSettingsSection(sec)
		setSettingsKey(key)
		if sec == "" && key == "" {
			setSettingsNavSeq(func(uint64) uint64 { return 0 })
		} else {
			settingsSeqCounterRef.Current++
			next := settingsSeqCounterRef.Current
			setSettingsNavSeq(func(uint64) uint64 { return next })
		}
		setCurView(viewSettings)
	}

	openRPC := func(svc string) {
		if svc != "" {
			setSelectedSvc(svc)
		}
		openSystem("rpc")
	}

	openDomainView := func(target string) {
		t := strings.ToLower(strings.TrimSpace(target))
		switch t {
		case "providers", "models", "model", "provider", "relay", "signin_proxy", "codex":
			openWorkspace("providers")
		case "local-models", "local_models", "localmodels", "llamacpp", "local":
			openWorkspace("local")
		case "voice", "speech", "recognition", "wake", "speech.tts", "speech.stt", "speech.wake":
			openWorkspace("voice")
		case "cron":
			openWorkspace("cron")
		case "loops":
			openWorkspace("loops")
		case "batch", "batches":
			openWorkspace("batches")
		case "kanban":
			openWorkspace("kanban")
		case "webhooks":
			openWorkspace("webhooks")
		case "runner", "runs", "services", "trajectory", "teams-pipeline", "automation":
			openWorkspace("runs")
		case "chatapps", "channels", "gateway":
			openWorkspace("chatapps")
		case "pairing", "access":
			openWorkspace("pairing")
		case "rooms":
			openWorkspace("rooms")
		case "bots":
			openWorkspace("bots")
		case "mcp", "mcp-events", "connections":
			openWorkspace("mcp")
		case "skills", "curator", "design":
			openWorkspace("skills")
		case "ext", "extensions":
			openWorkspace("extensions")
		case "widgets", "pet", "pets", "hatch":
			openWorkspace("widgets")
		case "hooks", "hooks_lsp", "langfuse", "nemorelay":
			openWorkspace("hooks")
		case "lsp":
			openWorkspace("lsp")
		case "projects", "worktrees":
			openWorkspace("projects")
		case "memory", "journey", "learning", "memory-graph":
			openWorkspace("memory")
		case "browser":
			openWorkspace("browser")
		case "media", "images", "videos", "generate.images", "generate.videos":
			openWorkspace("media")
		case "settings", "config":
			openSettingsTarget("", "")
		case "setup", "language", "migrate":
			openSystem("setup")
		case "status", "monitoring", "insights", "storage", "disk-cleanup", "disk_cleanup", "autoprune", "debug", "system":
			openSystem("status")
		case "doctor":
			openSystem("doctor")
		case "profiles", "profile":
			openSystem("profiles")
		case "pause", "emergency", "emergency-stop":
			openSystem("pause")
		case "approvals":
			openSystem("approvals")
		case "sandbox", "terminal", "backends", "egress", "desktop":
			openSystem("sandbox")
		case "security", "security-guidance", "security_guidance", "audit":
			openSystem("audit")
		case "vault":
			openSystem("vault")
		case "secrets":
			openSystem("secrets")
		case "tools", "tools.places", "web", "meet", "googlemeet", "spotify", "verify", "computer":
			openSystem("tools")
		case "programs", "packages":
			openSystem("programs")
		case "service", "daemon":
			openSystem("service")
		case "update", "updates":
			openSystem("updates")
		case "backup", "backups", "snapshot":
			openSystem("backups")
		case "server", "remote":
			openSystem("server")
		case "peers":
			openSystem("peers")
		case "logs":
			openSystem("logs")
		case "rpc":
			openSystem("rpc")
		case "agents", "goals":
			openInspectorTab("tasks")
		case "agent.aliases", "agent.quick_commands", "agent.personalities":
			setSelectedSvc("icebath.plugins.agent.v1.AgentService")
			openSystem("rpc")
		case "rollback":
			openInspectorTab("snaps")
		case "processes":
			openInspectorTab("procs")
		case "size", "queue":
			openInspectorTab("info")
		case "resume", "search":
			openSessionsSidebar()
		default:
			if strings.HasPrefix(t, "speech.") || strings.HasPrefix(t, "voice.") {
				openWorkspace("voice")
			} else if strings.HasPrefix(t, "providers") || strings.HasPrefix(t, "model") {
				openWorkspace("providers")
			} else if strings.HasPrefix(t, "generate.") {
				openWorkspace("media")
			} else if strings.HasPrefix(t, "tools.") {
				openSystem("tools")
			} else if strings.HasPrefix(t, "terminal.") {
				openSystem("sandbox")
			} else if svc, ok := strings.CutPrefix(strings.TrimSpace(target), "rpc:"); ok && svc != "" {
				setSelectedSvc(svc)
				openSystem("rpc")
			} else {
				openSystem("setup")
			}
		}
	}

	// Route server slash UiActions cleanly to the right screen or widget.
	m.UseEffect(c, func() m.Cleanup {
		if action.Seq == 0 || action.Seq <= lastActionSeq.Current {
			return nil
		}
		lastActionSeq.Current = action.Seq
		if !p.app.CheckProfileSeq(action.ProfileSwitchSeq) {
			return nil
		}
		setPaletteOpen(false)
		switch action.Kind {
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA:
			openSettingsTarget(action.Target, "")
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING:
			openSettingsTarget("", action.Target)
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_WIDGET:
			for _, w := range widgets {
				if action.Extension != "" && w.GetExtension() != action.Extension {
					continue
				}
				if w.GetKey() == action.Target || w.GetSpec().GetId() == action.Target {
					widCols := max(20, L.InspectorW-1-L.PaneX-L.ScrollGap-1-2*L.CardX-2)
					if !canInsp && win.W > 0 {
						modalW := min(56, max(44, win.W-8))
						widCols = max(20, modalInnerW(modalW, win.W)-L.ScrollGap-1-2*L.CardX-2)
					}
					p.app.OpenWidgetSized(w, action.Argument, widCols)
					openInspectorTab("widgets")
					break
				}
			}
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW:
			openDomainView(action.Target)
		}
		return nil
	}, action.Seq)

	// Compute live modal state inside chord callbacks so portal modals and child modals never leave stale locks.
	handleChromeChord := func(ev *m.KeyEvent) {
		pOpen := paletteOpenRef.Current
		nModal := narrowModalRef.Current
		navDraw := navDrawerOpenRef.Current
		askOpen := askDialogOpenRef.Current && hasAsksRef.Current
		delOpen := confirmDelSessIDRef.Current != ""
		mCount := uiModalCount()
		otherModal := anyOtherUIModalOpen(pOpen) || askOpen || delOpen
		anyModal := mCount > 0 || pOpen || askOpen || delOpen
		onlyNarrowSide := nModal == "sidebar" && mCount == 1 && !pOpen && !askOpen && !delOpen
		onlyNarrowInsp := nModal == "inspector" && mCount == 1 && !pOpen && !askOpen && !delOpen
		onlyNavDrawer := navDraw && mCount == 1 && !pOpen && !askOpen && !delOpen
		view := curViewRef.Current

		switch {
		case ev.Matches("ctrl+k"):
			ev.StopPropagation()
			ev.PreventDefault()
			if !otherModal {
				if !pOpen {
					railFocusedBeforePaletteRef.Current = (view == viewWorkspace || view == viewSystem) && isNavRailFocused()
				}
				setPaletteOpen(!pOpen)
			}
		case ev.Matches("ctrl+b"):
			if (view == viewWorkspace || view == viewSystem) && onlyNavDrawer {
				ev.StopPropagation()
				ev.PreventDefault()
				setNavDrawerOpen(false)
				return
			}
			if view == viewChat && onlyNarrowSide {
				ev.StopPropagation()
				ev.PreventDefault()
				setNarrowModal("")
				return
			}
			if view == viewChat && onlyNarrowInsp {
				ev.StopPropagation()
				ev.PreventDefault()
				if winWRef.Current < 96 {
					setNarrowModal("sidebar")
				} else {
					setNarrowModal("")
					toggleSide()
				}
				return
			}
			if anyModal {
				ev.StopPropagation()
				ev.PreventDefault()
				return
			}
			if view == viewChat {
				ev.StopPropagation()
				ev.PreventDefault()
				toggleSide()
			} else if view == viewWorkspace || view == viewSystem {
				ev.StopPropagation()
				ev.PreventDefault()
				toggleNavSidebar()
			}
		case ev.Matches("ctrl+i"):
			if view == viewChat && onlyNarrowInsp {
				ev.StopPropagation()
				ev.PreventDefault()
				setNarrowModal("")
				return
			}
			if view == viewChat && onlyNarrowSide {
				ev.StopPropagation()
				ev.PreventDefault()
				setNarrowModal("inspector")
				return
			}
			if anyModal {
				ev.StopPropagation()
				ev.PreventDefault()
				return
			}
			if view == viewChat {
				ev.StopPropagation()
				ev.PreventDefault()
				toggleRight()
			}
		case ev.Matches("ctrl+n"),
			ev.Matches("alt+1"), ev.Matches("alt+2"), ev.Matches("alt+3"), ev.Matches("alt+4"):
			if anyModal {
				ev.StopPropagation()
				ev.PreventDefault()
			}
		}
	}

	chordHandlerRef := m.UseRef(c, handleChromeChord)
	chordHandlerRef.Current = handleChromeChord
	m.UseLayoutEffect(c, func() m.Cleanup {
		setPortalChordHandler(func(ev *m.KeyEvent) {
			if fn := chordHandlerRef.Current; fn != nil {
				fn(ev)
			}
		})
		return func() {
			setPortalChordHandler(nil)
		}
	}, m.OnMount)

	// Global keyboard shortcuts.
	m.UseKey(c, func(ev *m.KeyEvent) {
		handleChromeChord(ev)
		if ev.PropagationStopped() || ev.DefaultPrevented() {
			return
		}
		pOpen := paletteOpenRef.Current
		askOpen := askDialogOpenRef.Current && hasAsksRef.Current
		delOpen := confirmDelSessIDRef.Current != ""
		mCount := uiModalCount()
		anyModal := mCount > 0 || pOpen || askOpen || delOpen
		view := curViewRef.Current
		busy := activeBusyRef.Current

		switch {
		case ev.Matches("ctrl+c"):
			ev.StopPropagation()
			ev.PreventDefault()
			if view == viewChat && busy {
				p.app.Stop()
				return
			}
			appHandle.Quit()
		case ev.Matches("ctrl+n"):
			if anyModal {
				ev.StopPropagation()
				ev.PreventDefault()
				return
			}
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setNarrowModal("")
			delete(chatDraftsRef.Current, "")
			p.app.NewSession()
			setCurView(viewChat)
		case ev.Matches("alt+1"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setNavDrawerOpen(false)
			setCurView(viewChat)
		case ev.Matches("alt+2"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setNavDrawerOpen(false)
			setCurView(viewWorkspace)
			if !wideNavRailRef.Current {
				setWsActivateSeq(func(n uint64) uint64 { return n + 1 })
			}
		case ev.Matches("alt+3"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setNavDrawerOpen(false)
			setCurView(viewSystem)
			if !wideNavRailRef.Current {
				setSysActivateSeq(func(n uint64) uint64 { return n + 1 })
			}
		case ev.Matches("alt+4"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setNavDrawerOpen(false)
			openSettingsManual()
		case ev.Matches("escape"):
			if anyModal {
				return
			}
			if view == viewSystem && sysActiveIDRef.Current == "rpc" {
				if rpcEscRef.Current != nil && rpcEscRef.Current() {
					ev.StopPropagation()
					ev.PreventDefault()
					return
				}
			} else if view == viewChat && busy {
				ev.StopPropagation()
				ev.PreventDefault()
				p.app.Stop()
			}
		}
	})

	activePinned := false
	activeArchived := false
	for _, s := range sessions {
		if s.ID == active.ID {
			activePinned = s.Pinned
			activeArchived = s.Archived
			break
		}
	}

	sessSig := ""
	if paletteOpen {
		var sessSigBuf strings.Builder
		for _, s := range sessions[:min(20, len(sessions))] {
			sessSigBuf.WriteString(s.ID)
			sessSigBuf.WriteByte(0)
			sessSigBuf.WriteString(s.Title)
			sessSigBuf.WriteByte(0)
			if s.Pinned {
				sessSigBuf.WriteByte('1')
			} else {
				sessSigBuf.WriteByte('0')
			}
			if s.Archived {
				sessSigBuf.WriteByte('1')
			} else {
				sessSigBuf.WriteByte('0')
			}
			sessSigBuf.WriteByte('\n')
		}
		sessSig = sessSigBuf.String()
	}

	chatStopActive := curView == viewChat && active.Busy
	// Build Command Palette items only while the palette is open so streaming tokens never rebuild ~150 items while closed.
	paletteCmds := m.UseMemo(c, func() []paletteItem {
		if !paletteOpen {
			return nil
		}
		palSwitchSeq := link.ProfileSwitchSeq
		items := []paletteItem{
			{ID: "nav-chat", Title: "Chat", Category: "Navigate", Shortcut: "Alt+1", Action: func() { setCurView(viewChat) }},
			{ID: "nav-workspace", Title: "Workspace", Category: "Navigate", Shortcut: "Alt+2", Action: func() {
				setNavDrawerOpen(false)
				setCurView(viewWorkspace)
				if !wideNavRailRef.Current {
					setWsActivateSeq(func(n uint64) uint64 { return n + 1 })
				}
			}},
			{ID: "nav-system", Title: "System", Category: "Navigate", Shortcut: "Alt+3", Action: func() {
				setNavDrawerOpen(false)
				setCurView(viewSystem)
				if !wideNavRailRef.Current {
					setSysActivateSeq(func(n uint64) uint64 { return n + 1 })
				}
			}},
			{ID: "nav-settings", Title: "Settings", Category: "Navigate", Shortcut: "Alt+4", Action: openSettingsManual},
		}
		for _, d := range workspaceNavDefs {
			id := d.ID
			items = append(items, paletteItem{
				ID:       "ws-" + id,
				Title:    d.Label,
				Category: d.Group,
				Search:   d.Search,
				Action:   func() { openWorkspace(id) },
			})
		}
		for _, d := range systemNavDefs {
			id := d.ID
			items = append(items, paletteItem{
				ID:       "sys-" + id,
				Title:    d.Label,
				Category: d.Group,
				Search:   d.Search,
				Action:   func() { openSystem(id) },
			})
		}
		items = append(items,
			paletteItem{ID: "act-new", Title: "New Session", Category: "Actions", Shortcut: "^N", Action: func() { delete(chatDraftsRef.Current, ""); p.app.NewSession(); setCurView(viewChat) }},
			paletteItem{ID: "act-model", Title: "Select Model", Category: "Actions", Search: "model switch provider", Action: func() {
				setCurView(viewChat)
				setOpenModelSeq(func(n uint64) uint64 { return n + 1 })
			}},
			paletteItem{ID: "act-side", Title: "Toggle Sidebar", Category: "Actions", Shortcut: "^B", Search: "sidebar menu navigation drawer rail", Action: func() {
				if curViewRef.Current == viewWorkspace || curViewRef.Current == viewSystem {
					if winWRef.Current >= navRailBreakpoint {
						if !showNavRailRef.Current {
							paletteExpandRailRef.Current = true
						} else if railFocusedBeforePaletteRef.Current {
							paletteCollapseActivateRef.Current = true
						}
					}
					railFocusedBeforePaletteRef.Current = false
					toggleNavSidebar()
				} else {
					toggleSide()
				}
			}},
			paletteItem{ID: "act-insp", Title: "Toggle Inspector Panel", Category: "Actions", Shortcut: "^I", Action: toggleRight},
		)
		untitledNums := make(map[string]int)
		untitledTotal := 0
		for _, s := range sessions {
			if isUntitledSession(s.Title) {
				untitledTotal++
				untitledNums[s.ID] = untitledTotal
			}
		}
		untitledIdxFor := func(id string) int {
			if untitledTotal > 1 {
				return untitledNums[id]
			}
			return 0
		}
		if active.ID != "" {
			sid := active.ID
			delTitle := sessionDisplayTitle(active.Title, active.ID, active, untitledIdxFor(active.ID))
			pinTitle := "Pin Current Session"
			nextPin := !activePinned
			if activePinned {
				pinTitle = "Unpin Current Session"
			}
			archTitle := "Archive Current Session"
			wantArch := !activeArchived
			if activeArchived {
				archTitle = "Unarchive Current Session"
			}
			items = append(items,
				paletteItem{ID: "act-rename-sess", Title: "Rename Current Session", Category: "Actions", Search: "rename title session", Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					setCurView(viewChat)
					setOpenRenameSeq(func(n uint64) uint64 { return n + 1 })
				}},
				paletteItem{ID: "act-pin-sess", Title: pinTitle, Category: "Actions", Search: "pin unpin session", Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					p.app.MarkSession(sid, &nextPin, nil)
				}},
				paletteItem{ID: "act-arch-sess", Title: archTitle, Category: "Actions", Search: "archive unarchive session", Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					p.app.MarkSession(sid, nil, &wantArch)
				}},
				paletteItem{ID: "act-fork-sess", Title: "Fork Current Session", Category: "Actions", Search: "fork branch session", Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					p.app.BranchSession(sid)
					setCurView(viewChat)
				}},
				paletteItem{ID: "act-del-sess", Title: "Delete Current Session", Category: "Actions", Search: "delete remove session", Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					setConfirmDelSessID(sid)
					setConfirmDelSessTitle(delTitle)
				}},
			)
		}
		items = append(items,
			paletteItem{ID: "act-voice", Title: "Toggle Push-to-Talk Voice", Category: "Actions", Action: func() {
				if !p.app.CheckProfileSeq(palSwitchSeq) {
					return
				}
				p.app.ToggleVoiceFor(palSwitchSeq, false)
			}},
		)
		if chatStopActive {
			items = append(items, paletteItem{
				ID:       "act-stop-turn",
				Title:    "Stop Current Turn",
				Category: "Actions",
				Shortcut: "^C",
				Search:   "stop cancel abort interrupt turn",
				Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					p.app.Stop()
				},
			})
		}
		quitShortcut := "^C"
		if chatStopActive {
			quitShortcut = ""
		}
		items = append(items,
			paletteItem{ID: "act-quit", Title: "Quit icebath", Category: "Actions", Shortcut: quitShortcut, Action: func() { appHandle.Quit() }},
		)
		for i, s := range sessions {
			if i >= 20 {
				break
			}
			sid := s.ID
			items = append(items, paletteItem{
				ID:       "sess-" + sid,
				Title:    sessionDisplayTitle(s.Title, s.ID, active, untitledIdxFor(s.ID)),
				Category: "Sessions",
				Action: func() {
					if !p.app.CheckProfileSeq(palSwitchSeq) {
						return
					}
					p.app.OpenSession(sid)
					setCurView(viewChat)
				},
			})
		}
		for _, svc := range services {
			full := svc.FullName
			disp := cmp.Or(serviceDisplayName(svc.Short), svc.Short)
			items = append(items, paletteItem{
				ID:       "rpc-" + full,
				Title:    disp,
				Meta:     fmt.Sprintf("(%d RPCs)", len(svc.Methods)),
				Category: "RPC",
				Search:   disp + " " + svc.Short + " " + svc.FullName + " " + svc.Category,
				Action: func() {
					openRPC(full)
				},
			})
		}
		return items
	}, paletteOpen, link.ProfileSwitchSeq, sessSig, len(services), active.ID, active.Title, len(active.Entries), activePinned, activeArchived, chatStopActive, effectiveSide, effectiveRight, canSide, canInsp, effectiveNarrowModal, win.W < 140)

	// Count total waiting prompts across sessionless asks + active session approvals/questions.
	waitingCount := len(asks) + len(active.Approvals)
	if hasUnansweredQuestions(active.Questions) {
		waitingCount++
	}

	navBtn := func(id topView, label string) m.Node {
		return topNavBtnComp(topNavBtnProps{
			id:     "nav-" + string(id),
			label:  label,
			active: curView == id,
			onClick: func() {
				if id == viewSettings {
					openSettingsManual()
					return
				}
				if (id == viewWorkspace || id == viewSystem) && curView == id && !wideNavRail {
					if winWRef.Current >= navRailBreakpoint && !showNavRailRef.Current {
						setTopMenuExpandSeq(func(n uint64) uint64 { return n + 1 })
					}
					toggleNavSidebar()
					return
				}
				setNavDrawerOpen(false)
				setCurView(id)
				if id == viewWorkspace && !wideNavRailRef.Current {
					setWsActivateSeq(func(n uint64) uint64 { return n + 1 })
				} else if id == viewSystem && !wideNavRailRef.Current {
					setSysActivateSeq(func(n uint64) uint64 { return n + 1 })
				}
			},
		}).Key("nav-" + string(id))
	}

	connFG := th.Success
	if link.Phase == state.PhaseConnecting {
		connFG = th.Warning
	} else if link.Phase == state.PhaseFailed {
		connFG = th.Error
	}

	onSetupView := curView == viewSystem && sysActiveID == "setup"
	onEmptyChat := curView == viewChat && (active.ID == "" || len(active.Entries) == 0)

	topW := win.W
	if topW <= 0 {
		topW = 120
	}
	showMenuCluster := (curView == viewWorkspace || curView == viewSystem) && !wideNavRail
	navGap := L.GapCol
	if topW < 80 || (showMenuCluster && topW <= 92) {
		navGap = L.GapInline
	}

	// Measure exact left navigation width first so right-side indicators never clip navigation tabs.
	navDefs := []struct {
		id    topView
		label string
	}{
		{viewChat, "Chat"},
		{viewWorkspace, "Workspace"},
		{viewSystem, "System"},
		{viewSettings, "Settings"},
	}
	brandW := m.StringWidth("◈") + 1 + m.StringWidth("icebath")
	leftNavW := brandW + navGap
	navBtns := make([]m.Node, 0, len(navDefs)+2)
	for i, nd := range navDefs {
		navBtns = append(navBtns, navBtn(nd.id, nd.label))
		leftNavW += m.StringWidth(nd.label)
		if i > 0 {
			leftNavW += navGap
		}
	}
	rawWhere := humanizeWhere(link.Where())
	minConnReserve := 2 + min(m.StringWidth(rawWhere), 7)
	rightGap := L.GapInline
	sepW := 2*rightGap + 1
	if showMenuCluster {
		var curDef navItemDef
		if curView == viewWorkspace {
			curDef = findNavDef(workspaceNavDefs, wsActiveID)
		} else {
			curDef = findNavDef(systemNavDefs, sysActiveID)
		}
		// Compute actual right-chip budget dynamically so narrow 80x24 screens fit untruncated
		// destination labels alongside setup and local chips without wasting columns.
		rightReserve := minConnReserve + 2
		if link.SetupDue && !onSetupView && !onEmptyChat {
			setupReserve := sepW + 2 + m.StringWidth("setup")
			if topW-2*L.EdgeX-leftNavW-navGap-2-(rightReserve+setupReserve) >= 5 {
				rightReserve += setupReserve
			}
		}
		menuSepGap := 1
		if navGap > 1 {
			menuSepGap = navGap
		}
		remForMenu := max(0, topW-2*L.EdgeX-leftNavW-menuSepGap-1-menuSepGap-rightReserve)
		menuLbl := "≡"
		if remForMenu >= 5 {
			maxLblW := min(18, remForMenu-2)
			menuLbl = "≡ " + m.Truncate(curDef.Label, maxLblW, "…")
		}
		openMenuFromTop := func() {
			if winWRef.Current >= navRailBreakpoint && !showNavRailRef.Current {
				setTopMenuExpandSeq(func(n uint64) uint64 { return n + 1 })
			}
			toggleNavSidebar()
		}
		navBtns = append(navBtns,
			m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).BGColor(th.BG).Fixed()).Key("nav-menu-sep"),
			m.Box(m.Props{
				Key:   "top-nav-menu",
				Style: m.NewStyle().Fixed().BGColor(th.BG),
				OnFocusCapture: func(*m.FocusEvent) {
					topMenuFocusedRef.Current = true
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
						topMenuFocusedRef.Current = false
					}
				},
			},
				flushTextBtn("top-nav-menu", menuLbl, th.Primary, openMenuFromTop),
			),
		)
		leftNavW += navGap + 1 + navGap + m.StringWidth(menuLbl)
	}
	brand := m.HStack(
		m.Text("◈", m.NewStyle().FGColor(th.Primary).BGColor(th.BG).Bold().NoWrapText()).Key("brand-glyph"),
		m.Text("icebath", m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(th.BG).Bold().NoWrapText()).Key("brand-name"),
	).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()).Key("brand")
	leftNav := m.HStack(
		brand,
		m.HStack(navBtns...).Gap(navGap).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).MinW(0).Clip()).Key("nav-tabs"),
	).Gap(navGap).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).MinW(0).Clip())

	avail := max(0, topW-2*L.EdgeX-leftNavW-2)
	usedRightW := 0

	// Decide which right-side chips fit in strict priority order:
	// 1. Active voice chip, 2. Connection dot, 3. Waiting count, 4. Setup notice, 5. Profile.
	var voiceChip, connChip, waitChip, setupChip, profileChip m.Node

	voiceSep := true
	if voice.Active {
		stageShort := shortVoiceStage(voice.Stage)
		fullVoiceLbl := "● voice"
		if stageShort != "" {
			fullVoiceLbl = "● " + stageShort
		}
		voiceLbl := ""
		switch {
		case stageShort != "" && m.StringWidth(fullVoiceLbl)+sepW+minConnReserve <= avail:
			voiceLbl = fullVoiceLbl
		case m.StringWidth("● voice")+sepW+minConnReserve <= avail:
			voiceLbl = "● voice"
		case m.StringWidth("● mic")+sepW+1 <= avail:
			voiceLbl = "● mic"
		case 1+sepW+1 <= avail:
			voiceLbl = "●"
		case 1+rightGap+1 <= avail:
			voiceLbl = "●"
			voiceSep = false
		}
		if voiceLbl != "" {
			voiceChip = m.Box(m.Props{Key: "top-voice", Style: m.NewStyle().Fixed().BGColor(th.BG)},
				flushTextBtn("top-voice-btn", voiceLbl, th.Warning, func() { p.app.StopVoice() }),
			)
			usedRightW = m.StringWidth(voiceLbl)
		}
	}

	// Priority 2: Connection dot is kept whenever space permits, shrinking to a bare dot when tight.
	connSepW := sepW
	if voiceChip != nil && !voiceSep {
		connSepW = rightGap
	}
	connAvail := avail
	if voiceChip != nil {
		connAvail = max(0, avail-usedRightW-connSepW)
	}
	var connW int
	if connAvail >= 5 {
		maxWhere := min(28, connAvail-2)
		reserveForNext := 0
		if waitingCount > 0 {
			shortWaitW := m.StringWidth(fmt.Sprintf("● %d", waitingCount))
			if connAvail >= minConnReserve+sepW+shortWaitW {
				reserveForNext += sepW + shortWaitW
			}
		}
		if link.SetupDue && !onSetupView && !onEmptyChat {
			setupW := 2 + m.StringWidth("setup")
			if connAvail >= minConnReserve+reserveForNext+sepW+setupW {
				reserveForNext += sepW + setupW
			}
		}
		if reserveForNext > 0 {
			maxWhere = min(maxWhere, max(minConnReserve-2, connAvail-reserveForNext-2))
		}
		whereLabel := m.Truncate(rawWhere, maxWhere, "…")
		connChip = m.Box(m.Props{Key: "top-conn", Style: m.NewStyle().Fixed().BGColor(th.BG)},
			statusDot(th, "●", whereLabel, connFG, th.FGSecondary, th.BG),
		)
		connW = 2 + m.StringWidth(whereLabel)
	} else if connAvail >= 1 {
		connChip = m.Box(m.Props{Key: "top-conn", Style: m.NewStyle().Fixed().BGColor(th.BG)},
			m.Text("●", m.NewStyle().W(1).H(1).Fixed().FGColor(connFG).BGColor(th.BG).NoWrapText()),
		)
		connW = 1
	}
	if connChip != nil {
		if usedRightW > 0 {
			usedRightW += connSepW + connW
		} else {
			usedRightW = connW
		}
	}

	// Priority 3: Waiting count.
	if waitingCount > 0 {
		openWaiting := func() {
			if len(asks) > 0 {
				setAskDialogOpen(true)
			} else {
				setCurView(viewChat)
			}
		}
		fullWaitLbl := fmt.Sprintf("● %d waiting", waitingCount)
		shortWaitLbl := fmt.Sprintf("● %d", waitingCount)
		fullWaitW := m.StringWidth(fullWaitLbl) + 4
		shortWaitW := m.StringWidth(shortWaitLbl)
		if usedRightW+sepW+fullWaitW <= avail {
			waitChip = m.Box(m.Props{Key: "top-waiting", Style: m.NewStyle().Fixed().BGColor(th.BG)},
				uiBtn("top-waiting", fullWaitLbl, m.ButtonSolid, m.RoleWarning, false, openWaiting),
			)
			usedRightW += sepW + fullWaitW
		} else if usedRightW+sepW+shortWaitW <= avail {
			waitChip = m.Box(m.Props{Key: "top-waiting", Style: m.NewStyle().Fixed().BGColor(th.BG)},
				flushTextBtn("top-waiting", shortWaitLbl, th.Warning, openWaiting),
			)
			usedRightW += sepW + shortWaitW
		}
	}

	// Priority 4: Setup notice.
	if link.SetupDue && !onSetupView && !onEmptyChat {
		setupW := 2 + m.StringWidth("setup")
		if usedRightW+sepW+setupW <= avail {
			setupChip = m.Box(m.Props{Key: "top-setup-due", Style: m.NewStyle().Fixed().BGColor(th.BG)},
				topStatusBtnComp(topStatusBtnProps{
					id:      "top-setup-due",
					glyph:   "●",
					label:   "setup",
					glyphFG: th.Warning,
					onClick: func() { openSystem("setup") },
				}),
			)
			usedRightW += sepW + setupW
		}
	}

	// Priority 5: Profile label.
	if link.Profile != "" {
		profLbl := link.Profile
		if usedRightW+sepW+m.StringWidth(profLbl) <= avail {
			profileChip = m.Box(m.Props{Key: "top-profile", Style: m.NewStyle().Fixed().BGColor(th.BG)},
				flushTextBtn("top-profile", profLbl, th.FGSecondary, func() { openSystem("profiles") }),
			)
			usedRightW += sepW + m.StringWidth(profLbl)
		}
	}

	var rightChips []m.Node
	appendRightChip := func(sepKey string, chip m.Node) {
		if chip == nil {
			return
		}
		if len(rightChips) > 0 {
			rightChips = append(rightChips, m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).BGColor(th.BG)).Key(sepKey))
		}
		rightChips = append(rightChips, chip)
	}
	appendRightChip("top-sep-prof", profileChip)
	appendRightChip("top-sep-setup", setupChip)
	appendRightChip("top-sep-wait", waitChip)
	appendRightChip("top-sep-voice", voiceChip)
	if connChip != nil {
		if len(rightChips) > 0 && voiceSep {
			rightChips = append(rightChips, m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).BGColor(th.BG)).Key("top-sep-conn"))
		}
		rightChips = append(rightChips, connChip)
	}

	topBarChildren := []m.Node{leftNav}
	if len(rightChips) > 0 {
		topBarChildren = append(topBarChildren,
			m.HStack(rightChips...).Gap(rightGap).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()),
		)
	}
	topBar := m.VStack(
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).H(1).Fixed().Row().
				Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
				BGColor(th.BG).PadXY(L.EdgeX, 0).Clip(),
			OnFocusCapture: func(*m.FocusEvent) {
				topBarFocused.Store(true)
				topBarFocusSeq.Add(1)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
					topBarFocused.Store(false)
				}
			},
		},
			topBarChildren...,
		),
		m.Divider(),
	).Style(m.NewStyle().WPct(100).Fixed())

	// Main workspace content.
	var body m.Node
	switch curView {
	case viewWorkspace:
		curWsDest := wsActiveID
		body = workspaceComp(workspaceProps{
			app:           p.app,
			layout:        L,
			activeID:      wsActiveID,
			activateSeq:   wsActivateSeq,
			onSelect:      setWsActiveID,
			showRail:      showNavRail,
			drawerOpen:    effectiveNavDrawer,
			onCloseDrawer: func() { setNavDrawerOpen(false) },
			onSubContext:  func(v string) { setWsSubCtx(scopedSubCtx{dest: curWsDest, ctx: v}) },
			onFormOpen:    setWsFormOpen,
			onKanbanState: func(canInspect, formOpen bool) { setWsKbCanInspect(canInspect); setWsKbFormOpen(formOpen) },
			linkRev:       link.Revision,
			profile:       link.Profile,
			openChat:      func() { setCurView(viewChat) },
			openWidget:    func() { openInspectorTab("widgets") },
			openSettings:  openSettingsTarget,
		})
	case viewSettings:
		body = settingsComp(settingsProps{
			app:            p.app,
			layout:         L,
			prefs:          prefs,
			onPrefsChange:  p.onPrefsChange,
			initialSection: settingsSection,
			initialKey:     settingsKey,
			navSeq:         settingsNavSeq,
			onToggleFocus:  setSettingsIsToggle,
			onCanBack:      setSettingsCanBack,
			onFilterFocus:  setSettingsFilterFocused,
			onDrillHint:    setSettingsDrillHint,
			openView:       openDomainView,
			linkRev:        link.Revision,
			profile:        link.Profile,
		})
	case viewSystem:
		curSysDest := sysActiveID
		body = systemComp(systemProps{
			app:           p.app,
			layout:        L,
			activeID:      sysActiveID,
			activateSeq:   sysActivateSeq,
			onSelect:      setSysActiveID,
			showRail:      showNavRail,
			drawerOpen:    effectiveNavDrawer,
			onCloseDrawer: func() { setNavDrawerOpen(false) },
			setupDue:      link.SetupDue,
			onSubContext:  func(v string) { setSysSubCtx(scopedSubCtx{dest: curSysDest, ctx: v}) },
			services:      services,
			selectedSvc:   selectedSvc,
			onSelectSvc:   setSelectedSvc,
			setRPCEscape:  func(fn func() bool) { rpcEscRef.Current = fn },
			openWorkspace: openWorkspace,
			openSettings:  openSettingsTarget,
			openChat:      func() { setCurView(viewChat) },
			linkRev:       link.Revision,
			profile:       link.Profile,
		})
	default:
		body = chatComp(chatProps{
			app:                p.app,
			layout:             L,
			showSide:           effectiveSide,
			showRight:          effectiveRight,
			initialInspTab:     chatInspTab,
			inspTabSeq:         chatInspSeq,
			onInspTabChange:    setChatInspTab,
			draftsRef:          chatDraftsRef,
			narrowModal:        effectiveNarrowModal,
			onCloseNarrowModal: func() { setNarrowModal("") },
			onRequestDelete: func(id, title string) {
				setConfirmDelSessID(id)
				setConfirmDelSessTitle(title)
			},
			openRenameSeq: openRenameSeq,
			openModelSeq:  openModelSeq,
			openSetup:     func() { openSystem("setup") },
			openProviders: func() { openWorkspace("providers") },
			openDoctor:    func() { openSystem("doctor") },
		})
	}

	// Sessionless Ask Dialog (sudo, browser code, skill secret, MCP connection).
	var askModal m.Node
	askInfoScrolls := false
	if askDialogOpen && len(asks) > 0 {
		cur := asks[0]
		askSwitchSeq := link.ProfileSwitchSeq
		askSubmitting := askState.submittingKey != "" && askState.submittingKey == cur.Key
		curAskErr := ""
		if askState.errKey == cur.Key {
			curAskErr = askState.errMsg
		}
		curAskInput := ""
		if askDraft.key == cur.Key {
			curAskInput = askDraft.text
		}
		submitAsk := func(val string) {
			if askSubmitting {
				return
			}
			if !p.app.CheckProfileSeq(askSwitchSeq) {
				if cur.Secret || val == "" {
					updateAskDraft(func(askInputDraft) askInputDraft { return askInputDraft{} })
				}
				if p.app.Link == nil || p.app.Link.Get().ProfileSwitchSeq != askSwitchSeq {
					setAskDialogOpen(false)
					return
				}
				askSubmitSeqRef.Current++
				updateAskState(func(askSubmitState) askSubmitState {
					return askSubmitState{errKey: cur.Key, errMsg: "Submission interrupted by a profile switch. Try again."}
				})
				return
			}
			submittedKey := cur.Key
			if cur.Secret || val == "" {
				updateAskDraft(func(askInputDraft) askInputDraft { return askInputDraft{} })
			}
			setAskDeclineFocused(false)
			var onDone func(ok bool, errMsg string)
			if val == "" {
				askSubmitSeqRef.Current++
				updateAskState(func(askSubmitState) askSubmitState { return askSubmitState{} })
				setAskDialogOpen(false)
			} else {
				askSubmitSeqRef.Current++
				seq := askSubmitSeqRef.Current
				updateAskState(func(askSubmitState) askSubmitState {
					return askSubmitState{submittingKey: submittedKey, submittingSeq: seq}
				})
				onDone = func(ok bool, errMsg string) {
					sameProfileSeq := p.app.CheckProfileSeq(askSwitchSeq) || p.app.Link.Get().ProfileSwitchSeq == askSwitchSeq
					if !sameProfileSeq {
						return
					}
					if ok {
						updateAskDraft(func(prev askInputDraft) askInputDraft {
							if prev.key != submittedKey {
								return prev
							}
							return askInputDraft{}
						})
						return
					}
					if errMsg == "" {
						errMsg = "Submission interrupted by a profile switch. Try again."
					}
					updateAskState(func(prev askSubmitState) askSubmitState {
						if prev.submittingKey != submittedKey || prev.submittingSeq != seq {
							return prev
						}
						return askSubmitState{errKey: submittedKey, errMsg: errMsg}
					})
				}
			}
			switch cur.Kind {
			case state.AskSudo:
				p.app.AnswerSudo(cur.ID, val, onDone)
			case state.AskBrowserCode:
				p.app.AnswerBrowserCode(cur.ID, val, onDone)
			case state.AskSkillSecret:
				p.app.AnswerSkillSecret(cur.ID, val, onDone)
			}
		}
		askModalW := L.DialogFormW
		var mcpHint string
		if cur.Kind == state.AskMCPConnect {
			askModalW, mcpHint = confirmModalMetrics(L, win.W, "Skip", "Connect")
		}
		askInnerW := modalInnerW(askModalW, win.W)
		askBodyH := modalMaxBodyH(win.H, false, true)
		var infoNodes []m.Node
		infoEstH := 0
		if cur.Detail != "" {
			infoNodes = append(infoNodes, m.Text(cur.Detail, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
			infoEstH += wrappedLines(cur.Detail, askInnerW)
		}
		if cur.Again {
			const againMsg = "Previous password was rejected. Try again."
			infoNodes = append(infoNodes, m.Text(againMsg, m.NewStyle().FGColor(th.Error).BGColor(th.BG).WrapMode(m.WrapWord)))
			infoEstH += wrappedLines(againMsg, askInnerW)
		}
		if curAskErr != "" {
			infoNodes = append(infoNodes, m.Text(curAskErr, m.NewStyle().FGColor(th.Error).BGColor(th.BG).WrapMode(m.WrapWord)))
			infoEstH += wrappedLines(curAskErr, askInnerW)
		}
		if len(infoNodes) > 1 {
			infoEstH += len(infoNodes) - 1
		}
		inputReserve := 0
		tightInputStack := false
		if cur.Kind != state.AskMCPConnect {
			if askBodyH <= 2 {
				inputReserve = 1
				tightInputStack = true
			} else {
				inputReserve = 2
			}
		}
		maxInfoH := max(1, askBodyH-inputReserve)
		askInfoScrolls = len(infoNodes) > 0 && infoEstH > maxInfoH
		var infoSection m.Node
		if askInfoScrolls {
			infoSection = m.Box(m.Props{
				Key:   "global-ask-detail-scroll-wrap-" + cur.Key,
				Style: m.NewStyle().WPct(100).H(maxInfoH).MaxH(maxInfoH).Fixed(),
				OnFocusCapture: func(*m.FocusEvent) {
					setAskDeclineFocused(false)
					setAskDetailScrollFocused(true)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					setAskDetailScrollFocused(false)
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "global-ask-detail-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(maxInfoH).MaxH(maxInfoH).Fixed(),
			}, m.VStack(infoNodes...).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))))
		}
		var modalBody []m.Node
		if !tightInputStack {
			if askInfoScrolls {
				modalBody = append(modalBody, infoSection)
			} else {
				modalBody = append(modalBody, infoNodes...)
			}
		}
		var footer m.Node
		if cur.Kind == state.AskMCPConnect {
			mcpBtnsW := m.StringWidth("Skip") + 4 + L.GapInline + m.StringWidth("Connect") + 4
			mcpHintBudget := askInnerW - L.GapCol - mcpBtnsW
			if askInfoScrolls && askDetailScrollFocused {
				mcpHint = pickFitHint(mcpHintBudget, "↑↓ scroll · tab focus · esc close", "↑↓ scroll · tab · esc close", "↑↓ scroll · esc close", "↑↓ · esc close", "esc close", "esc")
			} else if askInfoScrolls {
				mcpHint = pickFitHint(mcpHintBudget, "tab focus · ⏎ select · esc close", "tab focus · ⏎ select · esc", "⏎ select · esc close", "esc close", "esc")
			}
			footer = modalFooter(L, th, mcpHint,
				uiBtnAutoFocus("ask-mcp-skip", "Skip", m.ButtonFlat, m.RoleDefault, false, func() {
					if !p.app.CheckProfileSeq(askSwitchSeq) {
						if p.app.Link == nil || p.app.Link.Get().ProfileSwitchSeq != askSwitchSeq {
							setAskDialogOpen(false)
							return
						}
						askSubmitSeqRef.Current++
						updateAskState(func(askSubmitState) askSubmitState {
							return askSubmitState{errKey: cur.Key, errMsg: "Submission interrupted by a profile switch. Try again."}
						})
						return
					}
					setAskDialogOpen(false)
					p.app.RespondMCP(cur.MCP, false)
				}),
				uiBtn("ask-mcp-conn", "Connect", m.ButtonSolid, m.RolePrimary, false, func() {
					if !p.app.CheckProfileSeq(askSwitchSeq) {
						if p.app.Link == nil || p.app.Link.Get().ProfileSwitchSeq != askSwitchSeq {
							setAskDialogOpen(false)
							return
						}
						askSubmitSeqRef.Current++
						updateAskState(func(askSubmitState) askSubmitState {
							return askSubmitState{errKey: cur.Key, errMsg: "Submission interrupted by a profile switch. Try again."}
						})
						return
					}
					setAskDialogOpen(false)
					p.app.RespondMCP(cur.MCP, true)
				}),
			)
		} else {
			askValid := func(val string) bool {
				if cur.Secret {
					return val != ""
				}
				return strings.TrimSpace(val) != ""
			}
			submitNonEmpty := func(val string) {
				if !askValid(val) {
					return
				}
				if !cur.Secret {
					val = strings.TrimSpace(val)
				}
				submitAsk(val)
			}
			inputWrap := m.Box(m.Props{
				Key:   "global-ask-input-wrap-" + cur.Key,
				Style: m.NewStyle().WPct(100).H(1).Fixed(),
				OnFocusCapture: func(*m.FocusEvent) {
					setAskDeclineFocused(false)
					setAskDetailScrollFocused(false)
				},
			}, m.Input(m.InputProps{
				ID:          "global-ask-input",
				Value:       &curAskInput,
				Password:    cur.Secret,
				Disabled:    askSubmitting,
				Placeholder: cmp.Or(cur.Hint, "Enter response…"),
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					if curAskErr != "" {
						updateAskState(func(prev askSubmitState) askSubmitState {
							if prev.errKey == cur.Key {
								prev.errKey = ""
								prev.errMsg = ""
							}
							return prev
						})
					}
					nextKey := cur.Key
					if v == "" {
						nextKey = ""
					}
					updateAskDraft(func(askInputDraft) askInputDraft {
						return askInputDraft{key: nextKey, text: v}
					})
				},
				OnSubmit: submitNonEmpty,
				Style:    formInputStyle(th).WPct(100),
			}).Key("global-ask-input-"+cur.Key))
			if tightInputStack && len(infoNodes) > 0 {
				topNode := infoSection
				if !askInfoScrolls {
					topNode = m.VStack(infoNodes...).Gap(0).Style(m.NewStyle().WPct(100))
				}
				modalBody = append(modalBody, m.VStack(topNode, inputWrap).Gap(0).Style(m.NewStyle().WPct(100)))
			} else {
				modalBody = append(modalBody, inputWrap)
			}
			declineLabel := "Decline"
			declineRole := m.RoleDanger
			declineAction := func() { submitAsk("") }
			if cur.Kind == state.AskBrowserCode {
				declineLabel = "Dismiss"
				declineRole = m.RoleDefault
				declineAction = func() {
					if askSubmitting {
						return
					}
					if !p.app.CheckProfileSeq(askSwitchSeq) {
						updateAskDraft(func(askInputDraft) askInputDraft { return askInputDraft{} })
						if p.app.Link == nil || p.app.Link.Get().ProfileSwitchSeq != askSwitchSeq {
							askSubmitSeqRef.Current++
							updateAskState(func(askSubmitState) askSubmitState { return askSubmitState{} })
							setAskDeclineFocused(false)
							setAskDetailScrollFocused(false)
							setAskDialogOpen(false)
							return
						}
						askSubmitSeqRef.Current++
						updateAskState(func(askSubmitState) askSubmitState {
							return askSubmitState{errKey: cur.Key, errMsg: "Submission interrupted by a profile switch. Try again."}
						})
						return
					}
					updateAskDraft(func(askInputDraft) askInputDraft { return askInputDraft{} })
					askSubmitSeqRef.Current++
					updateAskState(func(askSubmitState) askSubmitState { return askSubmitState{} })
					setAskDeclineFocused(false)
					setAskDetailScrollFocused(false)
					setAskDialogOpen(false)
					p.app.DismissBrowserCode(cur.ID)
				}
			}
			askBtnsW := m.StringWidth(declineLabel) + 4 + L.GapInline + m.StringWidth("Submit") + 4
			askHintBudget := modalInnerW(askModalW, win.W) - L.GapCol - askBtnsW
			canSubmitAsk := !askSubmitting && askValid(curAskInput)
			declineVerb := strings.ToLower(declineLabel)
			var askHint string
			switch {
			case askSubmitting:
				askHint = pickFitHint(askHintBudget, "Submitting… · esc close", "Submitting… · esc", "Submitting…", "esc close", "esc")
			case askInfoScrolls && askDetailScrollFocused:
				askHint = pickFitHint(askHintBudget, "↑↓ scroll · tab focus · esc close", "↑↓ scroll · tab · esc close", "↑↓ scroll · esc close", "↑↓ · esc close", "esc close", "esc")
			case askDeclineFocused:
				askHint = pickFitHint(
					askHintBudget,
					"⏎ "+declineVerb+" · tab focus · esc close",
					"⏎ "+declineVerb+" · tab focus · esc",
					"⏎ "+declineVerb+" · esc close",
					"⏎ "+declineVerb+" · esc",
					"esc close",
					"esc",
				)
			case canSubmitAsk:
				askHint = pickFitHint(
					askHintBudget,
					"⏎ submit · tab focus · esc close",
					"⏎ submit · tab focus · esc",
					"⏎ submit · esc close",
					"⏎ submit · esc",
					"esc close",
					"esc",
				)
			default:
				askHint = pickFitHint(
					askHintBudget,
					"tab focus · esc close",
					"tab focus · esc",
					"esc close",
					"esc",
				)
			}
			footer = modalFooter(L, th, askHint,
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed().BGColor(th.BG),
					OnFocusCapture: func(*m.FocusEvent) { setAskDeclineFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setAskDeclineFocused(false) },
				}, uiBtn("ask-decline", declineLabel, m.ButtonFlat, declineRole, askSubmitting, declineAction)),
				uiBtnLoading("ask-submit", "Submit", m.ButtonSolid, m.RolePrimary, !canSubmitAsk, askSubmitting, func() { submitNonEmpty(curAskInput) }),
			)
		}
		askModal = keyedNode("shell-ask-modal", uiModal(
			true,
			cur.Title,
			"",
			askModalW,
			win.W,
			win.H,
			footer,
			func() {
				updateAskDraft(func(askInputDraft) askInputDraft { return askInputDraft{} })
				askSubmitSeqRef.Current++
				updateAskState(func(askSubmitState) askSubmitState { return askSubmitState{} })
				setAskDeclineFocused(false)
				setAskDetailScrollFocused(false)
				setAskDialogOpen(false)
			},
			modalBody...,
		))
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !askInfoScrolls {
			setAskDetailScrollFocused(false)
		}
		return nil
	}, askInfoScrolls)

	var deleteSessModal m.Node
	delSessScrolls := false
	if confirmDelSessID != "" {
		delID := confirmDelSessID
		delSwitchSeq := link.ProfileSwitchSeq
		delName := cmp.Or(confirmDelSessTitle, "this session")
		closeDelSess := func() {
			setConfirmDelSessID("")
			setDelSessScrollFocused(false)
		}
		delDesc := fmt.Sprintf("Delete %q? This removes the session history permanently.", delName)
		delModalW, delHint := confirmModalMetrics(L, win.W, "Cancel", "Delete")
		delBodyH := modalMaxBodyH(win.H, false, true)
		delInnerW := modalInnerW(delModalW, win.W)
		delSessScrolls = wrappedLines(delDesc, delInnerW) > delBodyH
		var delBody m.Node = m.Text(
			delDesc,
			m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord),
		)
		if delSessScrolls {
			delBody = m.Box(m.Props{
				Key:            "shell-del-scroll-wrap",
				Style:          m.NewStyle().WPct(100).H(delBodyH).MaxH(delBodyH).Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { setDelSessScrollFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setDelSessScrollFocused(false) },
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "shell-del-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(delBodyH).MaxH(delBodyH).Fixed(),
			}, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0),
			}, m.Text(delDesc, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))))
			delBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth("Delete") + 4
			delHintBudget := delInnerW - L.GapCol - delBtnsW
			if delSessScrollFocused {
				delHint = pickFitHint(delHintBudget, "↑↓ scroll · tab focus · esc close", "↑↓ scroll · tab · esc close", "↑↓ scroll · esc close", "↑↓ · esc close", "esc close", "esc")
			} else {
				delHint = pickFitHint(delHintBudget, "tab focus · ⏎ select · esc close", "tab focus · ⏎ select · esc", "⏎ select · esc close", "esc close", "esc")
			}
		}
		deleteSessModal = keyedNode("shell-del-sess-modal", uiModal(
			true,
			"Delete session?",
			"",
			delModalW,
			win.W,
			win.H,
			modalFooter(L, th, delHint,
				uiBtnAutoFocus("shell-del-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeDelSess),
				uiBtn("shell-del-confirm", "Delete", m.ButtonSolid, m.RoleDanger, false, func() {
					closeDelSess()
					if !p.app.CheckProfileSeq(delSwitchSeq) {
						return
					}
					p.app.DeleteSession(delID)
				}),
			),
			closeDelSess,
			delBody,
		))
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if confirmDelSessID == "" || !delSessScrolls {
			setDelSessScrollFocused(false)
		}
		return nil
	}, confirmDelSessID != "", delSessScrolls)

	// Whisper-quiet context-essential footer shortcuts on seamless canvas.
	quitLabel := "quit"
	if curView == viewChat && active.Busy {
		quitLabel = "stop"
	}
	effWsSubCtx := ""
	if wsSubCtx.dest == wsActiveID {
		effWsSubCtx = wsSubCtx.ctx
	}
	effSysSubCtx := ""
	if sysSubCtx.dest == sysActiveID {
		effSysSubCtx = sysSubCtx.ctx
	}
	navToggleHint := footerHint{key: "^B", label: "sidebar"}
	if win.W > 0 && win.W < navRailBreakpoint {
		navToggleHint = footerHint{key: "^B", label: "menu"}
	}
	var hints []footerHint
	switch curView {
	case viewChat:
		if win.W > 0 && win.W < 62 {
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "^N", label: "new"},
				{key: "^B", label: "side"},
				{key: "^I", label: "insp"},
				{key: "^C", label: quitLabel},
			}
		} else {
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "^N", label: "new"},
				{key: "^B", label: "sidebar"},
				{key: "^I", label: "inspector"},
				{key: "^C", label: quitLabel},
			}
		}
	case viewWorkspace:
		anyWsFormOpen := wsFormOpen || (wsActiveID == "kanban" && wsKbFormOpen)
		hints = []footerHint{{key: "^K", label: "palette"}, navToggleHint}
		switch wsActiveID {
		case "providers":
			switch effWsSubCtx {
			case "cloud:addr":
				hints = append(hints, footerHint{key: "esc", label: "cancel"})
			case "cloud:detail":
				hints = append(hints, footerHint{key: "esc", label: "back"})
			case "cloud:detail:toggle":
				hints = append(hints, footerHint{key: "space", label: "toggle"}, footerHint{key: "esc", label: "back"})
			case "cloud:toggle":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "space", label: "toggle"})
			case "cloud:filter":
			case "cloud:models":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "enter", label: "set primary"})
			case "cloud:models:primary":
				hints = append(hints, footerHint{key: "/", label: "filter"})
			case "cloud:models:filtered":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "enter", label: "set primary"}, footerHint{key: "esc", label: "clear"})
			case "cloud:models:filtered:primary":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "esc", label: "clear"})
			case "cloud:detail:models":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "enter", label: "set primary"}, footerHint{key: "esc", label: "back"})
			case "cloud:detail:models:primary":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "esc", label: "back"})
			case "cloud:detail:models:filtered":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "enter", label: "set primary"}, footerHint{key: "esc", label: "clear"})
			case "cloud:detail:models:filtered:primary":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "esc", label: "clear"})
			case "cloud:narrow:list":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "enter", label: "details"})
			default:
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
		case "local":
			switch effWsSubCtx {
			case "local:hf":
				hints = append(hints, footerHint{key: "/", label: "search"})
			case "local:hf:focused", "local:filter", "":
			case "local:hf:input":
				hints = append(hints, footerHint{key: "enter", label: "search"})
			case "local:server":
				hints = append(hints, footerHint{key: "esc", label: "back"})
			case "local:dl", "local:cat":
				hints = append(hints, footerHint{key: "/", label: "filter"})
			default:
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
		case "voice":
			switch effWsSubCtx {
			case "voice:controls:toggle":
				hints = append(hints, footerHint{key: "space", label: "toggle"})
			case "voice:controls", "voice:devices:wide:readonly", "":
			case "voice:devices":
				hints = append(hints, footerHint{key: "enter", label: "use"}, footerHint{key: "esc", label: "back"})
			case "voice:devices:readonly":
				hints = append(hints, footerHint{key: "esc", label: "back"})
			case "voice:devices:wide":
				hints = append(hints, footerHint{key: "enter", label: "use"})
			default:
				hints = append(hints, footerHint{key: "space", label: "toggle"}, footerHint{key: "enter", label: "use"})
			}
		case "kanban":
			if !anyWsFormOpen && wsKbCanInspect {
				hints = append(hints, footerHint{key: "enter", label: "inspect"})
			}
		case "batches":
			if !anyWsFormOpen && effWsSubCtx == "batch:start" {
				hints = append(hints, footerHint{key: "enter", label: "start"})
			}
		case "chatapps":
			if effWsSubCtx != "apps:filter" {
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
		case "mcp":
			if effWsSubCtx == "mcp:toggle" {
				hints = append(hints, footerHint{key: "space", label: "toggle"})
			}
		case "skills":
			switch effWsSubCtx {
			case "skills:filter":
			case "skills:toggle":
				hints = append(hints, footerHint{key: "/", label: "filter"}, footerHint{key: "space", label: "toggle"})
			default:
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
		case "extensions":
			if effWsSubCtx == "ext:catalog" {
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
		case "hooks":
			if effWsSubCtx == "hooks:toggle" {
				hints = append(hints, footerHint{key: "space", label: "toggle"})
			}
		case "lsp":
			if effWsSubCtx == "lsp:toggle" {
				hints = append(hints, footerHint{key: "space", label: "toggle"})
			}
		}
		if anyWsFormOpen {
			hints = append(hints, footerHint{key: "esc", label: "cancel"})
		}
		hints = append(hints,
			footerHint{key: "tab", label: "focus"},
			footerHint{key: "^C", label: quitLabel},
		)
	case viewSettings:
		hints = []footerHint{{key: "^K", label: "palette"}}
		if !settingsFilterFocused {
			hints = append(hints, footerHint{key: "/", label: "filter"})
		}
		if settingsIsToggle {
			hints = append(hints, footerHint{key: "space", label: "toggle"})
		}
		if settingsDrillHint != "" {
			hints = append(hints, footerHint{key: "enter", label: settingsDrillHint})
		}
		if settingsCanBack {
			hints = append(hints, footerHint{key: "esc", label: "back"})
		}
		hints = append(hints,
			footerHint{key: "tab", label: "focus"},
			footerHint{key: "^C", label: quitLabel},
		)
	case viewSystem:
		hints = []footerHint{{key: "^K", label: "palette"}, navToggleHint}
		switch sysActiveID {
		case "logs":
			if effSysSubCtx != "logs:filter" {
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
		case "setup":
			if effSysSubCtx == "setup:picker" || effSysSubCtx == "setup:detail:picker" {
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
			if effSysSubCtx == "setup:detail" || effSysSubCtx == "setup:detail:picker" {
				hints = append(hints, footerHint{key: "esc", label: "back"})
			}
		case "sandbox":
			if effSysSubCtx == "sandbox:preparing" {
				hints = append(hints, footerHint{key: "esc", label: "cancel"})
			}
		case "tools":
			if effSysSubCtx != "tools:filter" {
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
			if effSysSubCtx == "tools:toggle" {
				hints = append(hints, footerHint{key: "space", label: "toggle"})
			}
		case "programs":
			if effSysSubCtx != "programs:filter" {
				hints = append(hints, footerHint{key: "/", label: "filter"})
			}
			switch effSysSubCtx {
			case "programs:install":
				hints = append(hints, footerHint{key: "enter", label: "install"})
			case "programs:update":
				hints = append(hints, footerHint{key: "enter", label: "update"})
			case "programs:check":
				hints = append(hints, footerHint{key: "enter", label: "check"})
			case "programs:remove":
				hints = append(hints, footerHint{key: "enter", label: "remove"})
			case "programs:reset":
				hints = append(hints, footerHint{key: "enter", label: "reset"})
			case "programs:skip":
				hints = append(hints, footerHint{key: "enter", label: "skip"})
			}
		case "profiles", "server", "peers":
			if effSysSubCtx == "form" {
				hints = append(hints, footerHint{key: "esc", label: "cancel"})
			}
		case "rpc":
			rpcCanBack := strings.HasSuffix(effSysSubCtx, ":back")
			rpcBase := strings.TrimSuffix(effSysSubCtx, ":back")
			switch rpcBase {
			case "":
			case "rpc:running", "rpc:input:running", "rpc:filter:running":
				hints = append(hints, footerHint{key: "esc", label: "cancel"})
			case "rpc:running:copy":
				hints = append(hints, footerHint{key: "y", label: "copy"}, footerHint{key: "esc", label: "cancel"})
			case "rpc:input:clientstr":
			case "rpc:clientstr":
				hints = append(hints, footerHint{key: "/", label: "filter"})
			case "rpc:clientstr:copy":
				hints = append(hints, footerHint{key: "y", label: "copy"}, footerHint{key: "/", label: "filter"})
			case "rpc:input:ready":
				hints = append(hints, footerHint{key: "^enter", label: "invoke"})
			case "rpc:ready":
				hints = append(hints, footerHint{key: "^enter", label: "invoke"}, footerHint{key: "y", label: "copy"}, footerHint{key: "/", label: "filter"})
			case "rpc:filter":
			case "rpc:services:narrow":
				hints = append(hints, footerHint{key: "enter", label: "request"}, footerHint{key: "/", label: "filter"})
			case "rpc:services:narrow:bar":
				hints = append(hints, footerHint{key: "/", label: "filter"})
			default:
				hints = append(hints, footerHint{key: "^enter", label: "invoke"}, footerHint{key: "/", label: "filter"})
			}
			if rpcCanBack {
				hints = append(hints, footerHint{key: "esc", label: "back"})
			}
		}
		hints = append(hints,
			footerHint{key: "tab", label: "focus"},
			footerHint{key: "^C", label: quitLabel},
		)
	}

	footerGap := L.GapCol
	if win.W > 0 && win.W < 96 {
		footerGap = min(footerGap, 2)
	}
	footerWinW := win.W
	if footerWinW <= 0 {
		footerWinW = 120
	}
	availW := max(0, footerWinW-L.EdgeX*2)

	hintWidth := func(h footerHint) int {
		return m.StringWidth(h.key) + 1 + m.StringWidth(h.label)
	}
	isEssentialHint := func(idx int, h footerHint) bool {
		return idx == 0 || idx == len(hints)-1 || h.key == "esc" || h.key == "tab"
	}
	essentialHintsW := 0
	essentialCount := 0
	for i, h := range hints {
		if !isEssentialHint(i, h) {
			continue
		}
		if essentialCount > 0 {
			essentialHintsW += footerGap
		}
		essentialHintsW += hintWidth(h)
		essentialCount++
	}

	var noticeNode m.Node
	noticeW := 0
	if activeNotice.ID != 0 {
		noticeMaxW := min(72, footerWinW*45/100)
		if win.W > 0 && win.W < 96 {
			noticeMaxW = footerWinW * 55 / 100
		}
		noticeMaxW = min(noticeMaxW, availW-essentialHintsW-footerGap)
		noticeMaxW = min(noticeMaxW, availW-10)
		if noticeMaxW >= 10 {
			textBudget := max(0, noticeMaxW-4)
			shownTitle := activeNotice.Title
			shownBody := activeNotice.Body
			if shownTitle != "" && shownBody != "" {
				titleW := m.StringWidth(shownTitle)
				bodyW := m.StringWidth(shownBody)
				const sepW = 3
				switch {
				case titleW+sepW+bodyW <= textBudget:
					// Full title and body fit inside the footer notice budget.
				case titleW+sepW+8 <= textBudget:
					shownBody = m.Truncate(shownBody, textBudget-titleW-sepW, "…")
				case titleW <= textBudget:
					shownBody = ""
				default:
					shownTitle = m.Truncate(shownTitle, textBudget, "…")
					shownBody = ""
				}
			} else if shownTitle != "" {
				shownTitle = m.Truncate(shownTitle, textBudget, "…")
			} else if shownBody != "" {
				shownBody = m.Truncate(shownBody, textBudget, "…")
			}
			if shownTitle != "" || shownBody != "" {
				glyph := "●"
				glyphCol := th.Primary
				switch activeNotice.Level {
				case "success":
					glyph = "✓"
					glyphCol = th.Success
				case "warning":
					glyph = "!"
					glyphCol = th.Warning
				case "error":
					glyph = "✕"
					glyphCol = th.Error
				}
				titleFG := th.FG
				if activeNotice.Level == "warning" || activeNotice.Level == "error" {
					titleFG = m.Mix(th.FGHighlightStrong, glyphCol, 0.78)
				}
				var textNode m.Node
				textW := 0
				switch {
				case shownTitle != "" && shownBody != "":
					textW = m.StringWidth(shownTitle) + 3 + m.StringWidth(shownBody)
					textNode = m.HStack(
						m.Text(shownTitle, m.NewStyle().FGColor(titleFG).BGColor(th.BG).Bold().NoWrapText().Fixed()),
						m.Text(" · ", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Fixed()),
						m.Text(shownBody, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Fixed()),
					).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed())
				case shownTitle != "":
					textW = m.StringWidth(shownTitle)
					textNode = m.Text(shownTitle, m.NewStyle().FGColor(titleFG).BGColor(th.BG).Bold().NoWrapText().Fixed())
				default:
					textW = m.StringWidth(shownBody)
					bodySt := m.NewStyle().FGColor(th.FG).BGColor(th.BG).NoWrapText().Fixed()
					if activeNotice.Level == "warning" || activeNotice.Level == "error" {
						bodySt = bodySt.FGColor(titleFG).Bold()
					}
					textNode = m.Text(shownBody, bodySt)
				}
				dismissSt := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).BGColor(th.BG)
				dismissSt.MouseShape = m.MouseShapePointer
				dismissBtn := m.Box(m.Props{
					ID:    "footer-notice-dismiss",
					Style: dismissSt,
					OnClick: func(ev *m.MouseEvent) {
						ev.StopPropagation()
						updateActiveNotice(func(footerNotice) footerNotice { return footerNotice{} })
					},
				}, m.Text("×", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText()))
				noticeNode = m.HStack(
					m.Text(glyph, m.NewStyle().FGColor(glyphCol).BGColor(th.BG).Bold().NoWrapText().Fixed()),
					textNode,
					dismissBtn,
				).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed())
				noticeW = textW + 4
			}
		}
	}

	hintsAvailW := availW
	if noticeNode != nil {
		hintsAvailW = max(0, availW-noticeW-footerGap)
	}
	var keptHints []footerHint
	if len(hints) > 0 {
		if win.W <= 0 {
			keptHints = hints
		} else if len(hints) == 1 {
			if hintWidth(hints[0]) <= hintsAvailW {
				keptHints = hints
			}
		} else {
			first := hints[0]
			last := hints[len(hints)-1]
			firstW := hintWidth(first)
			lastW := hintWidth(last)
			if firstW+footerGap+lastW <= hintsAvailW {
				// Always pin the first (^K palette) and last (^C quit/stop) hints,
				// reserving essential middle hints (esc, tab) before filling remaining hints in order.
				keep := make([]bool, len(hints))
				keep[0] = true
				keep[len(hints)-1] = true
				usedW := firstW + footerGap + lastW
				for i := 1; i < len(hints)-1; i++ {
					if !isEssentialHint(i, hints[i]) {
						continue
					}
					need := footerGap + hintWidth(hints[i])
					if usedW+need > hintsAvailW {
						continue
					}
					usedW += need
					keep[i] = true
				}
				for i := 1; i < len(hints)-1; i++ {
					if keep[i] {
						continue
					}
					need := footerGap + hintWidth(hints[i])
					if usedW+need > hintsAvailW {
						continue
					}
					usedW += need
					keep[i] = true
				}
				keptHints = make([]footerHint, 0, len(hints))
				for i, h := range hints {
					if keep[i] {
						keptHints = append(keptHints, h)
					}
				}
			} else if lastW <= hintsAvailW {
				keptHints = []footerHint{last}
			} else if firstW <= hintsAvailW {
				keptHints = []footerHint{first}
			}
		}
	}
	hintNodes := make([]m.Node, 0, len(keptHints))
	for _, h := range keptHints {
		hintNodes = append(hintNodes, m.HStack(
			m.Text(h.key, m.NewStyle().FGColor(th.FG).BGColor(th.BG).NoWrapText()),
			m.Text(h.label, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText()),
		).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()))
	}

	hintsRow := m.HStack(hintNodes...).Gap(footerGap).Style(
		m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).BGColor(th.BG).Clip(),
	)
	footerChildren := []m.Node{hintsRow}
	if noticeNode != nil {
		footerChildren = append(footerChildren, noticeNode)
	}
	footerBar := m.Box(m.Props{
		Style: m.NewStyle().WPct(100).H(1).Fixed().Row().
			Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
			GapAll(footerGap).BGColor(th.BG).PadXY(L.EdgeX, 0).Clip(),
	}, footerChildren...)
	helpBar := m.VStack(m.Divider(), footerBar).Style(m.NewStyle().WPct(100).Fixed())

	title := "icebath"
	if active.Title != "" && curView == viewChat {
		title = "icebath - " + active.Title
	}

	return m.Window(m.WindowProps{
		Title:    title,
		HasTitle: true,
		Keyboard: m.KeyboardEnhancements{Set: true, ReportEventTypes: true},
	},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().BGColor(th.BG).FGColor(th.FG),
			// Intercept global chrome chords in capture phase before focused text editors consume them.
			OnKeyDownCapture: handleChromeChord,
		},
			topBar,
			m.Box(m.Props{
				Style:          m.NewStyle().WPct(100).Grow(1).MinH(0).Clip(),
				OnFocusCapture: func(*m.FocusEvent) { topBarFocused.Store(false) },
			}, body),
			helpBar,
			paletteModalComp(paletteModalProps{
				open:    paletteOpen,
				cmds:    paletteCmds,
				layout:  L,
				winW:    win.W,
				winH:    win.H,
				onClose: func() { setPaletteOpen(false) },
			}).Key("shell-palette-modal"),
			askModal,
			deleteSessModal,
		),
	)
})

type topNavBtnProps struct {
	id      string
	label   string
	active  bool
	onClick func()
}

var topNavBtnComp = m.Component(func(c *m.Ctx, p topNavBtnProps) m.Node {
	th := m.UseTheme(c)
	modalOpen := useAnyUIModalOpen(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	hovered, setHovered := m.UseState(c, false)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0)
	st.MouseShape = m.MouseShapePointer
	fg := th.FGSecondary
	var tabBG m.Color
	labelSt := m.NewStyle().NoWrapText()
	if p.active {
		fg = th.FGHighlightStrong
		labelSt = labelSt.Bold().Underline()
		if !modalOpen {
			labelSt = labelSt.WithUnderlineColor(th.Primary)
		}
		if focus.Visible {
			fg = th.Primary
			if colorsClose(th.Primary, th.FGHighlightStrong) {
				if th.Mode == m.ModeLight {
					tabBG = th.BGInset
				} else {
					tabBG = th.BGSecondaryHover
				}
			}
		}
	} else if focus.Visible {
		// Match flushTabBtnComp: signal focus with bold Primary ink on a transparent background
		// so zero-pad top navigation tabs never draw a cramped filled brick, with monochrome fallback.
		fg = th.Primary
		labelSt = labelSt.Bold()
		if colorsClose(th.Primary, th.FGHighlightStrong) {
			if th.Mode == m.ModeLight {
				tabBG = th.BGInset
			} else {
				tabBG = th.BGSecondaryHover
			}
		}
	} else if hovered {
		fg = th.FGHighlight
	}
	st = st.FGColor(fg)
	labelSt = labelSt.FGColor(fg)
	if tabBG.IsSet() {
		st = st.BGColor(tabBG)
		labelSt = labelSt.BGColor(tabBG)
	}
	trigger := func() {
		if p.onClick != nil {
			p.onClick()
		}
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  true,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, m.Text(p.label, labelSt))
})

type topStatusBtnProps struct {
	id      string
	glyph   string
	label   string
	glyphFG m.Color
	onClick func()
}

var topStatusBtnComp = m.Component(func(c *m.Ctx, p topStatusBtnProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	hovered, setHovered := m.UseState(c, false)
	bg := th.BG
	textFG := th.FG
	if focus.Visible {
		// Match flushTextBtnComp: keep the base background and signal focus with bold underlined accent ink.
		textFG = p.glyphFG
		if !textFG.IsSet() || colorsClose(textFG, th.FGSecondary) || colorsClose(textFG, th.FG) {
			textFG = th.Primary
		}
	} else if hovered {
		textFG = th.FGHighlightStrong
	}
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).BGColor(bg).PadXY(0, 0)
	st.MouseShape = m.MouseShapePointer
	dotNode := statusDot(th, p.glyph, p.label, p.glyphFG, textFG, bg)
	if focus.Visible {
		gSt := m.NewStyle().W(2).H(1).Fixed().FGColor(p.glyphFG).BGColor(bg).Bold().NoWrapText()
		tSt := m.NewStyle().H(1).Fixed().FGColor(textFG).BGColor(bg).Bold().Underline().NoWrapText()
		dotNode = m.HStack(
			m.Text(p.glyph, gSt),
			m.Text(p.label, tSt),
		).Gap(0).Style(m.NewStyle().H(1).Fixed().Row().Align(m.AlignCenter).BGColor(bg))
	}
	trigger := func() {
		if p.onClick != nil {
			p.onClick()
		}
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  true,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, dotNode)
})

type footerHint struct {
	key   string
	label string
}

type paletteItem struct {
	ID       string
	Title    string
	Meta     string
	Category string
	Shortcut string
	Search   string
	Action   func()
}

type paletteModalProps struct {
	open    bool
	cmds    []paletteItem
	layout  Layout
	winW    int
	winH    int
	onClose func()
}

type scoredPaletteCmd struct {
	cmd   paletteItem
	rank  int
	score int
}

type paletteFilterResult struct {
	items     []paletteItem
	usedFuzzy bool
}

var paletteModalComp = m.Component(func(c *m.Ctx, p paletteModalProps) m.Node {
	th := m.UseTheme(c)
	appHandle := m.UseApp(c)
	query, setQuery := m.UseState(c, "")
	selIdx, setSelIdx := m.UseState(c, 0)
	queryFocused, setQueryFocused := m.UseState(c, true)
	clearFocused, setClearFocused := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		setQuery("")
		setSelIdx(0)
		setQueryFocused(true)
		setClearFocused(false)
		return nil
	}, p.open)

	filterRes := m.UseMemo(c, func() paletteFilterResult {
		if !p.open {
			return paletteFilterResult{}
		}
		q := strings.ToLower(strings.TrimSpace(query))
		if q == "" {
			return paletteFilterResult{items: p.cmds}
		}
		var substr []scoredPaletteCmd
		for _, cmd := range p.cmds {
			rank := -1
			titleLow := strings.ToLower(cmd.Title)
			if strings.HasPrefix(titleLow, q) {
				rank = 0
			} else if strings.Contains(titleLow, q) {
				rank = 1
			} else {
				catLow := strings.ToLower(cmd.Category)
				searchLow := strings.ToLower(cmd.Search)
				metaLow := strings.ToLower(cmd.Meta)
				if strings.Contains(catLow, q) || (searchLow != "" && strings.Contains(searchLow, q)) || (metaLow != "" && strings.Contains(metaLow, q)) {
					rank = 2
				}
			}
			if rank >= 0 {
				// Demote raw gRPC services so user views, actions, and sessions always outrank them.
				if strings.HasPrefix(cmd.ID, "rpc-") {
					rank += 3
				}
				substr = append(substr, scoredPaletteCmd{cmd: cmd, rank: rank})
			}
		}
		if len(substr) > 0 {
			slices.SortStableFunc(substr, func(a, b scoredPaletteCmd) int {
				return cmp.Compare(a.rank, b.rank)
			})
			out := make([]paletteItem, len(substr))
			for i, s := range substr {
				out[i] = s.cmd
			}
			return paletteFilterResult{items: out}
		}
		if len(q) < 2 {
			return paletteFilterResult{}
		}
		scored := make([]scoredPaletteCmd, 0)
		for _, cmd := range p.cmds {
			if strings.HasPrefix(cmd.ID, "rpc-") {
				continue
			}
			if sc, _, ok := m.FuzzyMatch(q, cmd.Title); ok {
				scored = append(scored, scoredPaletteCmd{cmd: cmd, rank: 2, score: sc})
				continue
			}
			haystack := cmd.Search
			if haystack == "" {
				haystack = cmd.Category + " " + cmd.Title
			}
			if cmd.Meta != "" {
				haystack += " " + cmd.Meta
			}
			if sc, _, ok := m.FuzzyMatch(q, haystack); ok {
				scored = append(scored, scoredPaletteCmd{cmd: cmd, rank: 1, score: sc})
			}
		}
		slices.SortStableFunc(scored, func(a, b scoredPaletteCmd) int {
			if r := cmp.Compare(b.rank, a.rank); r != 0 {
				return r
			}
			return cmp.Compare(b.score, a.score)
		})
		out := make([]paletteItem, len(scored))
		for i, s := range scored {
			out[i] = s.cmd
		}
		return paletteFilterResult{items: out, usedFuzzy: len(out) > 0}
	}, p.open, p.cmds, query)
	filtered := filterRes.items
	paletteUsedFuzzy := filterRes.usedFuzzy

	if !p.open {
		return nil
	}

	if len(filtered) == 0 {
		selIdx = 0
	} else if selIdx >= len(filtered) {
		selIdx = len(filtered) - 1
	} else if selIdx < 0 {
		selIdx = 0
	}

	paletteBodyH := modalMaxBodyH(p.winH, false, true)
	paletteGap := 1
	if paletteBodyH <= 2 {
		paletteGap = 0
	}
	// Non-list body rows: 1-row search bar plus gap before the list.
	maxListH := min(12, max(1, paletteBodyH-1-paletteGap))
	listH := min(maxListH, max(1, len(filtered)))

	scrolling := len(filtered) > listH
	rowRightPad := 0
	if scrolling {
		rowRightPad = p.layout.ScrollGap
	}

	shortcutColW := 0
	catColW := 0
	for _, it := range filtered {
		if it.Shortcut != "" {
			shortcutColW = max(shortcutColW, min(12, m.StringWidth(it.Shortcut)))
		}
		catColW = max(catColW, min(12, m.StringWidth(it.Category)))
	}
	hasShortcuts := shortcutColW > 0

	runIdx := func(idx int) {
		if idx < 0 || idx >= len(filtered) {
			return
		}
		cmd := filtered[idx]
		if p.onClose != nil {
			p.onClose()
		}
		if cmd.Action != nil {
			cmd.Action()
		}
	}

	clearQuery := func() {
		setQuery("")
		setSelIdx(0)
		setClearFocused(false)
		setQueryFocused(true)
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("palette-query")
		}
	}

	searchInput := m.Input(m.InputProps{
		ID:          "palette-query",
		Value:       &query,
		Prefix:      ">",
		Placeholder: "Search views, sessions, services…",
		AutoFocus:   true,
		Rounded:     m.RadiusNone,
		Style:       formInputStyle(th).WPct(100),
		OnChange: func(v string) {
			setQuery(v)
			setSelIdx(0)
			if v == "" {
				setClearFocused(false)
			}
		},
		OnSubmit: func(string) {
			runIdx(selIdx)
		},
	})
	searchBox := m.Box(m.Props{
		Style:          m.NewStyle().Grow(1).MinW(0).H(1),
		OnFocusCapture: func(*m.FocusEvent) { setQueryFocused(true) },
		OnBlurCapture:  func(*m.FocusEvent) { setQueryFocused(false) },
	}, searchInput)
	searchParts := []m.Node{searchBox}
	if query != "" {
		searchParts = append(searchParts, m.Box(m.Props{
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { setClearFocused(true) },
			OnBlurCapture:  func(*m.FocusEvent) { setClearFocused(false) },
		}, flushTextBtn("palette-clear", "Clear", th.FGSecondary, clearQuery)))
	}
	searchRow := m.HStack(searchParts...).Gap(p.layout.GapInline).Style(
		m.NewStyle().WPct(100).Align(m.AlignCenter),
	)

	trimmedQuery := strings.TrimSpace(query)
	var listNode m.Node
	if len(filtered) == 0 {
		listNode = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 0, 0, 2),
		}, m.Text("No matching commands", m.NewStyle().FGColor(th.FGSecondary).NoWrapText()))
	} else {
		listNode = m.VirtualList(m.VirtualListProps[paletteItem]{
			ID:         "palette-list",
			Items:      filtered,
			ItemHeight: 1,
			Selected:   &selIdx,
			ItemKey:    func(it paletteItem) string { return it.ID },
			Style:      m.NewStyle().WPct(100).H(listH).Fixed(),
			OnSelect: func(idx int, _ paletteItem) {
				setSelIdx(idx)
			},
			OnActivate: func(idx int, _ paletteItem) {
				runIdx(idx)
			},
			RenderItem: func(it paletteItem, _ int, selected, listFocused bool) m.Node {
				rowFocused := queryFocused || listFocused
				metaSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()
				catSt := m.NewStyle().W(catColW).Fixed().AlignText(m.TextRight).FGColor(th.FGSecondary).NoWrapText().Truncate()
				scSt := m.NewStyle().W(shortcutColW).Fixed().AlignText(m.TextRight).FGColor(th.FGSecondary).NoWrapText().Truncate()
				if selected && rowFocused {
					metaSt = metaSt.FGColor(th.FGHighlight)
					catSt = catSt.FGColor(th.FGHighlight)
					scSt = scSt.FGColor(th.FGHighlightStrong)
				} else if selected {
					metaSt = metaSt.FGColor(th.FGSecondaryHover)
					catSt = catSt.FGColor(th.FGSecondaryHover)
					scSt = scSt.FGColor(th.FGSecondaryHover)
				}
				titleParts := []m.Node{renderPaletteTitle(it.Title, trimmedQuery, paletteUsedFuzzy, selected, rowFocused, th)}
				if it.Meta != "" {
					titleParts = append(titleParts, m.Text(it.Meta, metaSt))
				}
				titleNode := m.HStack(titleParts...).Gap(1).Style(
					m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip(),
				)
				catNode := m.Text(it.Category, catSt)
				rowParts := []m.Node{titleNode, catNode}
				if hasShortcuts {
					scNode := m.Text(it.Shortcut, scSt)
					rowParts = append(rowParts, scNode)
				}
				return listRowFocusPad(p.layout, th, selected, rowFocused, 0, rowRightPad,
					m.HStack(rowParts...).Gap(p.layout.GapCol).Style(
						m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
					),
				)
			},
		}).Key("palette-list-" + trimmedQuery)
	}

	modalW := clampDialogW(min(92, max(76, p.winW*52/100)), p.winW)
	countLbl := fmt.Sprintf("%d of %d", len(filtered), len(p.cmds))
	paletteHintBudget := modalInnerW(modalW, p.winW) - p.layout.GapCol - m.StringWidth(countLbl)
	escHint := "esc close"
	if query != "" {
		escHint = "esc clear"
	}
	isClearFocused := clearFocused && query != ""
	var paletteHint string
	switch {
	case isClearFocused:
		paletteHint = pickFitHint(
			paletteHintBudget,
			"⏎ clear · tab focus · "+escHint,
			"⏎ clear · "+escHint,
			escHint,
			"esc",
		)
	case len(filtered) > 1:
		paletteHint = pickFitHint(
			paletteHintBudget,
			"↑↓ navigate · ⏎ open · "+escHint,
			"↑↓ · ⏎ open · "+escHint,
			"⏎ open · "+escHint,
			escHint,
			"esc",
		)
	case len(filtered) == 1:
		paletteHint = pickFitHint(
			paletteHintBudget,
			"⏎ open · "+escHint,
			escHint,
			"esc",
		)
	default:
		paletteHint = pickFitHint(paletteHintBudget, escHint, "esc")
	}
	footerRow := m.HStack(
		m.Text(paletteHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate().Grow(1).MinW(0)),
		m.Text(countLbl, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Fixed()),
	).Gap(p.layout.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG))

	focusPaletteQuery := func() {
		if !isClearFocused {
			return
		}
		setClearFocused(false)
		setQueryFocused(true)
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("palette-query")
		}
	}
	paletteBody := m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Col().GapAll(paletteGap).BGColor(th.BG),
		OnKeyDown: func(ev *m.KeyEvent) {
			if ev.Matches("ctrl+k") {
				ev.StopPropagation()
				ev.PreventDefault()
				if p.onClose != nil {
					p.onClose()
				}
				return
			}
			if ev.Target != nil && ev.Target.ID() == "palette-list" {
				return
			}
			switch {
			case ev.Key == m.KeyUp && ev.Mod == m.ModNone:
				ev.StopPropagation()
				ev.PreventDefault()
				if len(filtered) > 0 {
					setSelIdx(max(0, selIdx-1))
					focusPaletteQuery()
				}
			case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
				ev.StopPropagation()
				ev.PreventDefault()
				if len(filtered) > 0 {
					setSelIdx(min(len(filtered)-1, selIdx+1))
					focusPaletteQuery()
				}
			case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
				ev.StopPropagation()
				ev.PreventDefault()
				if len(filtered) > 0 {
					setSelIdx(max(0, selIdx-listH))
					focusPaletteQuery()
				}
			case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
				ev.StopPropagation()
				ev.PreventDefault()
				if len(filtered) > 0 {
					setSelIdx(min(len(filtered)-1, selIdx+listH))
					focusPaletteQuery()
				}
			}
		},
	}, searchRow, listNode)

	onPaletteEscape := func() {
		if query != "" {
			clearQuery()
			return
		}
		if p.onClose != nil {
			p.onClose()
		}
	}

	return uiModalWithEscape(
		p.open,
		"Command palette",
		"",
		modalW,
		p.winW,
		p.winH,
		footerRow,
		p.onClose,
		onPaletteEscape,
		paletteBody,
	)
})

// renderPaletteTitle renders a command palette title with matched query spans highlighted.
func renderPaletteTitle(title, query string, allowFuzzy, selected, rowFocused bool, th m.Theme) m.Node {
	baseSt := m.NewStyle().MinW(0).NoWrapText().Truncate()
	titleRunes := []rune(title)
	matched := matchLabelRunes(titleRunes, query, allowFuzzy)
	if len(matched) == 0 {
		st := baseSt.FGColor(th.FG)
		if selected && rowFocused {
			st = st.FGColor(th.FGHighlightStrong).Bold()
		} else if selected {
			st = st.FGColor(th.FGHighlight)
		}
		return m.Text(title, st)
	}
	restSt := m.NewStyle().FGColor(th.FG)
	matchSt := m.NewStyle().FGColor(matchHighlightFG(th, selected)).Bold().Underline()
	if selected && rowFocused {
		restSt = m.NewStyle().FGColor(th.FGHighlightStrong).Bold()
	} else if selected {
		restSt = m.NewStyle().FGColor(th.FGHighlight)
	}
	spans := make([]m.Span, 0, 4)
	runStart := 0
	for i := 1; i <= len(titleRunes); i++ {
		if i == len(titleRunes) || matched[i] != matched[runStart] {
			st := restSt
			if matched[runStart] {
				st = matchSt
			}
			spans = append(spans, m.S(string(titleRunes[runStart:i]), st))
			runStart = i
		}
	}
	return m.RichText(m.Props{Style: baseSt}, spans...)
}

// confirmModalMetrics computes a balanced width and responsive footer hint for two-button
// confirmation dialogs where Cancel or Skip is focused by default and Enter activates the focused button.
func confirmModalMetrics(l Layout, winW int, leftBtn, rightBtn string) (int, string) {
	modalW := max(l.DialogFormW, 68)
	btnsW := m.StringWidth(leftBtn) + 4 + l.GapInline + m.StringWidth(rightBtn) + 4
	hintBudget := modalInnerW(modalW, winW) - l.GapCol - btnsW
	for _, cand := range []string{
		"tab switch · ⏎ select · esc close",
		"tab focus · ⏎ select · esc",
		"tab focus · esc close",
		"tab focus · esc",
		"esc close",
	} {
		if m.StringWidth(cand) <= hintBudget {
			return modalW, cand
		}
	}
	return modalW, "esc"
}

func hasUnansweredQuestions(q *agentv1.Questions) bool {
	if q == nil {
		return false
	}
	answered := q.GetAnswers()
	for _, item := range q.GetQuestions() {
		if item == nil {
			continue
		}
		if _, ok := answered[item.GetId()]; !ok {
			return true
		}
	}
	return false
}

// hasActiveOpenQuestion reports whether the active session has an open text input in
// the clarifying questions dock (no pending approvals and first unanswered question is not closed).
func hasActiveOpenQuestion(active state.SessionView) bool {
	if len(active.Approvals) > 0 || active.Questions == nil {
		return false
	}
	answered := active.Questions.GetAnswers()
	for _, item := range active.Questions.GetQuestions() {
		if item == nil {
			continue
		}
		if _, ok := answered[item.GetId()]; !ok {
			return !item.GetClosed()
		}
	}
	return false
}

func shortVoiceStage(stage string) string {
	switch strings.TrimSpace(stage) {
	case "Listening":
		return "listen"
	case "Hearing speech":
		return "hearing"
	case "Waiting for wake word":
		return "wake"
	case "Transcribing":
		return "transcribing"
	case "Thinking":
		return "thinking"
	case "Speaking":
		return "speaking"
	case "Starting":
		return "starting"
	case "Paused":
		return "paused"
	case "Idle":
		return "idle"
	default:
		return strings.ToLower(strings.TrimSpace(stage))
	}
}

func humanizeWhere(where string) string {
	switch where {
	case "in-proc", "local":
		return "local"
	case "connecting":
		return "connecting…"
	case "offline":
		return "offline"
	default:
		return where
	}
}

func formatNoticeToast(title, text string) (string, string) {
	cleanTitle := oneLine(state.CleanText(title), 0)
	body := strings.TrimSpace(text)
	if strings.EqualFold(cleanTitle, "Command") {
		plain := stripNoticeMarkdown(body)
		if strings.HasPrefix(plain, "/") {
			cand := plain
			restPlain := ""
			if idx := strings.IndexAny(plain, " :\t\r\n"); idx > 1 {
				cand = plain[:idx]
				restPlain = strings.TrimSpace(strings.TrimPrefix(plain[idx:], ":"))
			}
			// Only promote single-segment slash commands (/foo), never POSIX paths (/providers/openai.yaml).
			if !strings.ContainsRune(cand[1:], '/') {
				cleanTitle = cand
				if restPlain == "" && cand == plain {
					body = ""
				} else {
					rawRest := strings.TrimLeft(body, "*_`# \t\r")
					if len(rawRest) >= len(cand) && strings.EqualFold(rawRest[:len(cand)], cand) {
						after := strings.TrimLeft(rawRest[len(cand):], "*_`")
						after = strings.TrimSpace(after)
						after = strings.TrimPrefix(after, ":")
						body = strings.TrimSpace(after)
					} else {
						body = restPlain
					}
				}
			} else {
				cleanTitle = ""
			}
		} else {
			cleanTitle = ""
		}
	}
	body = state.CleanCLIGuidance(body)
	body = stripNoticeMarkdown(body)
	if strings.EqualFold(cleanTitle, "Send") {
		lower := strings.ToLower(body)
		if strings.Contains(lower, "provider") || strings.Contains(lower, "connect") || strings.Contains(lower, "sign in") {
			cleanTitle = "Provider required"
		}
	}
	// Collapse multi-line notices into a concise single-line summary for the footer notice strip.
	if body != "" {
		lines := strings.Split(body, "\n")
		parts := make([]string, 0, 2)
		for _, ln := range lines {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			parts = append(parts, ln)
			if len(parts) == 2 {
				break
			}
		}
		if len(parts) == 2 {
			first := parts[0]
			last := first[len(first)-1]
			if last == '.' || last == '!' || last == '?' || last == ':' || last == ';' {
				body = first + " " + parts[1]
			} else {
				body = first + " · " + parts[1]
			}
		} else if len(parts) == 1 {
			body = parts[0]
		} else {
			body = ""
		}
		body = strings.Join(strings.Fields(body), " ")
		// Strip a trailing period from single-sentence notices so compact footer toasts fit cleanly on narrow terminals.
		if len(body) > 1 && strings.HasSuffix(body, ".") && !strings.HasSuffix(body, "..") &&
			!strings.Contains(body, ". ") && !strings.Contains(body, "! ") && !strings.Contains(body, "? ") {
			body = strings.TrimSuffix(body, ".")
		}
	}
	cleanTitle = m.Truncate(oneLine(cleanTitle, 0), 32, "…")
	bodyCap := 80
	if cleanTitle == "" {
		bodyCap = 96
	}
	body = m.Truncate(body, bodyCap, "…")
	return cleanTitle, body
}

func stripNoticeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "`", "")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		for strings.HasPrefix(ln, "#") {
			ln = strings.TrimPrefix(ln, "#")
		}
		ln = strings.TrimSpace(ln)
		ln = stripMarkdownLinks(ln)
		if ln != "" {
			out = append(out, ln)
		}
	}
	return strings.Join(out, "\n")
}

func stripMarkdownLinks(s string) string {
	pos := 0
	for pos < len(s) {
		relOpen := strings.IndexByte(s[pos:], '[')
		if relOpen < 0 {
			return s
		}
		open := pos + relOpen
		relMid := strings.Index(s[open:], "](")
		if relMid < 0 {
			return s
		}
		mid := open + relMid
		if last := strings.LastIndexByte(s[open:mid], '['); last > 0 {
			open += last
		}
		if strings.IndexByte(s[open+1:mid], ']') >= 0 {
			pos = mid + 2
			continue
		}
		relClose := strings.IndexByte(s[mid+2:], ')')
		if relClose < 0 {
			return s
		}
		closeIdx := mid + 2 + relClose
		label := s[open+1 : mid]
		s = s[:open] + label + s[closeIdx+1:]
		pos = open + len(label)
	}
	return s
}
