package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

type topView string

const (
	viewChat      topView = "chat"
	viewProviders topView = "providers"
	viewWorkspace topView = "workspace"
	viewSettings  topView = "settings"
	viewSystem    topView = "system"
	viewRPC       topView = "rpc"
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
		toastShellComp(toastShellProps{app: app, initialPrefs: prefs}),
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

type toastShellProps struct {
	app          *state.App
	initialPrefs Prefs
}

var toastShellComp = m.Component(func(c *m.Ctx, p toastShellProps) m.Node {
	rootTh := m.UseTheme(c)
	appHandle := m.UseApp(c)
	win := m.UseWindowSize(c)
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

	maxVis := 2
	if win.H > 0 && win.H < 30 {
		maxVis = 1
	}
	return m.ThemeContext.Provider(activeTheme,
		m.ToastProvider(m.ToastProviderProps{
			Position:   m.ToastBottomRight,
			MaxVisible: maxVis,
		}, shellComp(shellProps{
			app:           p.app,
			prefs:         prefs,
			onPrefsChange: applyPrefs,
		})),
	)
})

type shellProps struct {
	app           *state.App
	prefs         Prefs
	onPrefsChange func(Prefs)
}

var shellComp = m.Component(func(c *m.Ctx, p shellProps) m.Node {
	th := m.UseTheme(c)
	toast := m.UseToast(c)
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
	prevView, setPrevView := m.UseState(c, viewChat)
	curViewRef := m.UseRef(c, curView)
	curViewRef.Current = curView
	prevViewRef := m.UseRef(c, prevView)
	prevViewRef.Current = prevView
	provTab, setProvTab := m.UseState(c, "cloud")
	workTab, setWorkTab := m.UseState(c, "automation")
	workAutoSection, setWorkAutoSection := m.UseState(c, "cron")
	workExtSection, setWorkExtSection := m.UseState(c, "mcp")
	workNavSeq, setWorkNavSeq := m.UseUpdater(c, uint64(0))
	extSection, setExtSection := m.UseState(c, "mcp")
	channelsSection, setChannelsSection := m.UseState(c, "apps")
	sysTab, setSysTab := m.UseState(c, "setup")
	chatInspTab, setChatInspTab := m.UseState(c, "info")
	chatInspSeq, setChatInspSeq := m.UseUpdater(c, uint64(0))
	narrowModal, setNarrowModal := m.UseState(c, "")
	openRenameSeq, setOpenRenameSeq := m.UseUpdater(c, uint64(0))
	openModelSeq, setOpenModelSeq := m.UseUpdater(c, uint64(0))
	settingsSection, setSettingsSection := m.UseState(c, "")
	settingsKey, setSettingsKey := m.UseState(c, "")
	activeSettingsSec, setActiveSettingsSec := m.UseState(c, appearanceSectionKey)
	settingsNavSeq, setSettingsNavSeq := m.UseUpdater(c, uint64(0))
	settingsSeqCounterRef := m.UseRef(c, uint64(0))
	selectedSvc, setSelectedSvc := m.UseState(c, "")
	rpcEscRef := m.UseRef(c, (func() bool)(nil))
	showSide, setShowSide := m.UseState(c, !prefs.HideSide)
	showRight, setShowRight := m.UseState(c, !prefs.HideRight && (win.W >= 140 || prefs.HideSide))
	paletteOpen, setPaletteOpen := m.UseState(c, false)
	askDialogOpen, setAskDialogOpen := m.UseState(c, false)
	askInput, setAskInput := m.UseState(c, "")
	confirmDelSessID, setConfirmDelSessID := m.UseState(c, "")
	confirmDelSessTitle, setConfirmDelSessTitle := m.UseState(c, "")
	lastNoticeID := m.UseRef(c, uint64(0))
	lastActionSeq := m.UseRef(c, uint64(0))

	paletteOpenRef := m.UseRef(c, paletteOpen)
	paletteOpenRef.Current = paletteOpen
	narrowModalRef := m.UseRef(c, narrowModal)
	narrowModalRef.Current = narrowModal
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

	services := m.UseMemo(c, func() []state.RPCService {
		return state.DiscoverServices()
	}, m.OnMount)

	// Surface notices via Matrix ToastProvider.
	m.UseEffect(c, func() m.Cleanup {
		for _, n := range notices {
			if n.ID <= lastNoticeID.Current {
				continue
			}
			lastNoticeID.Current = n.ID
			title, body := formatNoticeToast(n.Title, n.Text)
			switch n.Level {
			case "success":
				toast.Success(title, body)
			case "warning":
				toast.Warning(title, body)
			case "error":
				toast.Error(title, body)
			default:
				toast.Info(title, body)
			}
		}
		return nil
	}, len(notices))

	// Open sessionless ask modal automatically when the active global prompt changes.
	topAskKey := ""
	if len(asks) > 0 {
		topAskKey = asks[0].Key
	}
	m.UseEffect(c, func() m.Cleanup {
		setAskInput("")
		if topAskKey != "" {
			setPaletteOpen(false)
			setAskDialogOpen(true)
		} else {
			setAskDialogOpen(false)
		}
		return nil
	}, topAskKey)

	// Clear one-shot chat modal triggers and narrow drawers when leaving Chat or RPC.
	m.UseEffect(c, func() m.Cleanup {
		if curView != viewChat {
			setOpenRenameSeq(func(uint64) uint64 { return 0 })
			setOpenModelSeq(func(uint64) uint64 { return 0 })
			setNarrowModal("")
		}
		if curView != viewRPC {
			rpcEscRef.Current = nil
		}
		return nil
	}, curView)

	// Close narrow sidebar/inspector modal drawers automatically when the terminal widens.
	m.UseEffect(c, func() m.Cleanup {
		if win.W >= 100 || (narrowModal == "sidebar" && canSide) {
			setNarrowModal("")
		}
		return nil
	}, win.W, canSide, narrowModal)

	// Restore keyboard focus to the chat composer whenever a shell modal closes on Chat.
	anyShellModalOpen := paletteOpen || (askDialogOpen && len(asks) > 0) || confirmDelSessID != ""
	prevShellModalOpenRef := m.UseRef(c, anyShellModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevShellModalOpenRef.Current
		prevShellModalOpenRef.Current = anyShellModalOpen
		if wasOpen && !anyShellModalOpen && curView == viewChat && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("chat-composer")
		}
		return nil
	}, anyShellModalOpen, curView)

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

	openProvidersTab := func(tab string) {
		if tab != "" {
			setProvTab(tab)
		}
		setCurView(viewProviders)
	}

	openWorkspaceTab := func(tab string) {
		if tab != "" {
			setWorkTab(tab)
		}
		setCurView(viewWorkspace)
	}

	openWorkspaceAuto := func(sec string) {
		setWorkAutoSection(sec)
		setWorkNavSeq(func(n uint64) uint64 { return n + 1 })
		openWorkspaceTab("automation")
	}

	openWorkspaceExt := func(sec string) {
		setWorkExtSection(sec)
		setWorkNavSeq(func(n uint64) uint64 { return n + 1 })
		openWorkspaceTab("extensions")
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

	openSystemTab := func(tab string) {
		setSysTab(tab)
		setCurView(viewSystem)
	}

	openDomainView := func(target string) {
		t := strings.ToLower(strings.TrimSpace(target))
		switch t {
		case "providers", "models", "model", "provider", "egress", "relay":
			openProvidersTab("cloud")
		case "local-models", "local_models", "localmodels", "llamacpp":
			openProvidersTab("local")
		case "voice", "speech", "recognition", "wake", "speech.tts", "speech.stt", "speech.wake":
			openProvidersTab("voice")
		case "cron":
			openWorkspaceAuto("cron")
		case "loops":
			openWorkspaceAuto("loops")
		case "batch":
			openWorkspaceAuto("batch")
		case "kanban":
			openWorkspaceAuto("kanban")
		case "webhooks":
			openWorkspaceAuto("webhooks")
		case "runner", "runs":
			openWorkspaceAuto("runner")
		case "services", "trajectory", "teams-pipeline", "automation":
			openWorkspaceTab("automation")
		case "chatapps", "pairing", "rooms", "bots", "meet", "spotify", "channels", "gateway", "access":
			openWorkspaceTab("channels")
		case "mcp", "mcp-events", "connections":
			openWorkspaceExt("mcp")
		case "skills":
			openWorkspaceExt("skills")
		case "ext", "extensions", "widgets":
			openWorkspaceExt("ext")
		case "hooks", "lsp", "hooks_lsp":
			openWorkspaceExt("hooks_lsp")
		case "curator", "design", "langfuse", "nemorelay":
			openWorkspaceTab("extensions")
		case "projects", "memory", "journey", "browser", "images", "videos", "web", "verify", "computer", "desktop", "pet", "hatch", "worktrees":
			openWorkspaceTab("projects")
		case "settings", "config":
			openSettingsTarget("", "")
		case "setup", "language", "migrate":
			openSystemTab("setup")
		case "approvals", "security", "security-guidance", "vault", "secrets", "sandbox", "pause":
			openSystemTab("security")
		case "tools", "programs", "packages":
			openSystemTab("tools")
		case "doctor", "system", "status", "update", "backup", "snapshot", "debug", "monitoring", "disk-cleanup", "storage", "insights", "autoprune":
			openSystemTab("doctor")
		case "profiles", "profile", "server", "peers":
			openSystemTab("profiles")
		case "logs":
			openSystemTab("logs")
		case "agents", "goals":
			openInspectorTab("tasks")
		case "rollback":
			openInspectorTab("snaps")
		case "processes":
			openInspectorTab("procs")
		case "size", "queue", "resume", "search":
			openInspectorTab("info")
		default:
			if strings.HasPrefix(t, "speech.") || strings.HasPrefix(t, "voice.") {
				openProvidersTab("voice")
			} else if strings.HasPrefix(t, "providers") || strings.HasPrefix(t, "model") {
				openProvidersTab("cloud")
			} else {
				openSystemTab("setup")
			}
		}
	}

	openRPC := func(svc string) {
		if curViewRef.Current != viewRPC {
			setPrevView(curViewRef.Current)
		}
		if svc != "" {
			setSelectedSvc(svc)
		}
		setCurView(viewRPC)
	}

	exitRPC := func() {
		back := prevViewRef.Current
		if back == "" || back == viewRPC {
			back = viewChat
		}
		setCurView(back)
	}

	// Route server slash UiActions cleanly to the right screen or widget.
	m.UseEffect(c, func() m.Cleanup {
		if action.Seq == 0 || action.Seq == lastActionSeq.Current {
			return nil
		}
		lastActionSeq.Current = action.Seq
		switch action.Kind {
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA:
			openSettingsTarget(action.Target, "")
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING:
			openSettingsTarget("", action.Target)
		case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_WIDGET:
			for _, w := range widgets {
				if w.GetKey() == action.Target || w.GetSpec().GetId() == action.Target {
					widCols := max(20, L.InspectorW-1-L.PaneX-L.ScrollGap-1-2*L.CardX-2)
					if !canInsp && win.W > 0 {
						modalW := clampDialogW(min(68, win.W-4), win.W)
						widCols = max(20, modalW-6-L.ScrollGap-1-2*L.CardX-2)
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
		askOpen := askDialogOpenRef.Current && hasAsksRef.Current
		delOpen := confirmDelSessIDRef.Current != ""
		mCount := uiModalCount()
		otherModal := anyOtherUIModalOpen(pOpen) || askOpen || delOpen
		anyModal := mCount > 0 || pOpen || askOpen || delOpen
		onlyNarrowSide := nModal == "sidebar" && mCount == 1 && !pOpen && !askOpen && !delOpen
		onlyNarrowInsp := nModal == "inspector" && mCount == 1 && !pOpen && !askOpen && !delOpen
		view := curViewRef.Current

		switch {
		case ev.Matches("ctrl+k"):
			ev.StopPropagation()
			ev.PreventDefault()
			if !otherModal {
				setPaletteOpen(!pOpen)
			}
		case ev.Matches("ctrl+b"):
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
			ev.Matches("alt+1"), ev.Matches("alt+2"), ev.Matches("alt+3"), ev.Matches("alt+4"), ev.Matches("alt+5"):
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
		nModal := narrowModalRef.Current
		askOpen := askDialogOpenRef.Current && hasAsksRef.Current
		delOpen := confirmDelSessIDRef.Current != ""
		mCount := uiModalCount()
		anyModal := mCount > 0 || pOpen || askOpen || delOpen
		onlyNarrowSide := nModal == "sidebar" && mCount == 1 && !pOpen && !askOpen && !delOpen
		onlyNarrowInsp := nModal == "inspector" && mCount == 1 && !pOpen && !askOpen && !delOpen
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
			p.app.NewSession()
			setCurView(viewChat)
		case ev.Matches("alt+1"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setCurView(viewChat)
		case ev.Matches("alt+2"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setCurView(viewProviders)
		case ev.Matches("alt+3"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setCurView(viewWorkspace)
		case ev.Matches("alt+4"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			openSettingsManual()
		case ev.Matches("alt+5"):
			ev.StopPropagation()
			ev.PreventDefault()
			setPaletteOpen(false)
			setCurView(viewSystem)
		case ev.Matches("escape"):
			if pOpen {
				ev.StopPropagation()
				ev.PreventDefault()
				setPaletteOpen(false)
			} else if askOpen {
				ev.StopPropagation()
				ev.PreventDefault()
				setAskDialogOpen(false)
			} else if delOpen {
				ev.StopPropagation()
				ev.PreventDefault()
				setConfirmDelSessID("")
			} else if onlyNarrowSide || onlyNarrowInsp {
				ev.StopPropagation()
				ev.PreventDefault()
				setNarrowModal("")
			} else if anyUIModalOpen() || askOpen || delOpen {
				return
			} else if view == viewRPC {
				ev.StopPropagation()
				ev.PreventDefault()
				if rpcEscRef.Current != nil && rpcEscRef.Current() {
					return
				}
				exitRPC()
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
	sessSig := sessSigBuf.String()

	// Build Command Palette items.
	paletteCmds := m.UseMemo(c, func() []paletteItem {
		items := []paletteItem{
			{ID: "nav-chat", Title: "Chat", Category: "Navigate", Shortcut: "Alt+1", Action: func() { setCurView(viewChat) }},
			{ID: "nav-providers", Title: "Providers & Sign-In", Category: "Navigate", Shortcut: "Alt+2", Action: func() { openProvidersTab("cloud") }},
			{ID: "nav-workspace", Title: "Workspace", Category: "Navigate", Shortcut: "Alt+3", Action: func() { setCurView(viewWorkspace) }},
			{ID: "nav-settings", Title: "Settings", Category: "Navigate", Shortcut: "Alt+4", Action: openSettingsManual},
			{ID: "nav-system", Title: "System", Category: "Navigate", Shortcut: "Alt+5", Action: func() { setCurView(viewSystem) }},
			{ID: "prov-local", Title: "Local Models (llama.cpp)", Category: "Providers", Action: func() { openProvidersTab("local") }},
			{ID: "prov-voice", Title: "Voice, Speech & Wake", Category: "Providers", Action: func() { openProvidersTab("voice") }},
			{ID: "work-auto", Title: "Automation", Category: "Workspace", Search: "automation cron loops batches kanban webhooks runner", Action: func() { openWorkspaceTab("automation") }},
			{ID: "work-chan", Title: "Channels", Category: "Workspace", Search: "channels chat apps pairing rooms bots", Action: func() { openWorkspaceTab("channels") }},
			{ID: "work-ext", Title: "Extensions", Category: "Workspace", Search: "extensions mcp skills widgets hooks lsp", Action: func() { openWorkspaceTab("extensions") }},
			{ID: "work-proj", Title: "Projects & Memory", Category: "Workspace", Search: "projects worktrees memory browser", Action: func() { openWorkspaceTab("projects") }},
			{ID: "sys-setup", Title: "Setup Wizard", Category: "System", Action: func() { openSystemTab("setup") }},
			{ID: "sys-sec", Title: "Security & Approvals", Category: "System", Search: "security approvals vault secrets emergency stop", Action: func() { openSystemTab("security") }},
			{ID: "sys-tools", Title: "Tools & Programs", Category: "System", Search: "tools managed programs packages", Action: func() { openSystemTab("tools") }},
			{ID: "sys-doctor", Title: "Doctor & Status", Category: "System", Search: "doctor status service updates backups", Action: func() { openSystemTab("doctor") }},
			{ID: "sys-profiles", Title: "Profiles & Peers", Category: "System", Search: "profiles remote server peers", Action: func() { openSystemTab("profiles") }},
			{ID: "sys-logs", Title: "Server Logs", Category: "System", Search: "server logs diagnostics", Action: func() { openSystemTab("logs") }},
			{ID: "nav-rpc", Title: "RPC Explorer", Category: "Developer", Action: func() { openRPC("") }},
			{ID: "act-new", Title: "New Session", Category: "Actions", Shortcut: "^N", Action: func() { p.app.NewSession(); setCurView(viewChat) }},
			{ID: "act-model", Title: "Select Model", Category: "Actions", Search: "model switch provider", Action: func() {
				setCurView(viewChat)
				setOpenModelSeq(func(n uint64) uint64 { return n + 1 })
			}},
			{ID: "act-side", Title: "Toggle Sessions Sidebar", Category: "Actions", Shortcut: "^B", Action: toggleSide},
			{ID: "act-insp", Title: "Toggle Inspector Panel", Category: "Actions", Shortcut: "^I", Action: toggleRight},
		}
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
					setCurView(viewChat)
					setOpenRenameSeq(func(n uint64) uint64 { return n + 1 })
				}},
				paletteItem{ID: "act-pin-sess", Title: pinTitle, Category: "Actions", Search: "pin unpin session", Action: func() { p.app.MarkSession(sid, &nextPin, nil) }},
				paletteItem{ID: "act-arch-sess", Title: archTitle, Category: "Actions", Search: "archive unarchive session", Action: func() { p.app.MarkSession(sid, nil, &wantArch) }},
				paletteItem{ID: "act-fork-sess", Title: "Fork Current Session", Category: "Actions", Search: "fork branch session", Action: func() { p.app.BranchSession(sid); setCurView(viewChat) }},
				paletteItem{ID: "act-del-sess", Title: "Delete Current Session", Category: "Actions", Search: "delete remove session", Action: func() {
					setConfirmDelSessID(sid)
					setConfirmDelSessTitle(delTitle)
				}},
			)
		}
		items = append(items,
			paletteItem{ID: "act-voice", Title: "Toggle Push-to-Talk Voice", Category: "Actions", Action: func() { p.app.ToggleVoice() }},
			paletteItem{ID: "act-quit", Title: "Quit icebath", Category: "Actions", Shortcut: "^C", Action: func() { appHandle.Quit() }},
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
					p.app.OpenSession(sid)
					setCurView(viewChat)
				},
			})
		}
		for _, svc := range services {
			full := svc.FullName
			items = append(items, paletteItem{
				ID:       "rpc-" + full,
				Title:    svc.Short,
				Meta:     fmt.Sprintf("(%d RPCs)", len(svc.Methods)),
				Category: svc.Category,
				Search:   svc.Short + " " + svc.FullName,
				Action: func() {
					openRPC(full)
				},
			})
		}
		return items
	}, sessSig, len(services), active.ID, active.Title, active.Revision, len(active.Entries), activePinned, activeArchived, effectiveSide, effectiveRight, canSide, canInsp, narrowModal, win.W < 140)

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
				setCurView(id)
			},
		}).Key("nav-" + string(id))
	}

	connFG := th.Success
	if link.Phase == state.PhaseConnecting {
		connFG = th.Warning
	} else if link.Phase == state.PhaseFailed {
		connFG = th.Error
	}

	onSetupView := curView == viewSystem && sysTab == "setup"
	onEmptyChat := curView == viewChat && (active.ID == "" || len(active.Entries) == 0)

	topW := win.W
	if topW <= 0 {
		topW = 120
	}
	navGap := L.GapCol
	if topW < 80 {
		navGap = L.GapInline
	}

	// Measure exact left navigation width first so right-side indicators never clip navigation tabs.
	navDefs := []struct {
		id    topView
		label string
	}{
		{viewChat, "Chat"},
		{viewProviders, "Providers"},
		{viewWorkspace, "Workspace"},
		{viewSettings, "Settings"},
		{viewSystem, "System"},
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
	if curView == viewRPC {
		navBtns = append(navBtns,
			m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).BGColor(th.BG).Fixed()).Key("nav-rpc-sep"),
			navBtn(viewRPC, "RPC"),
		)
		leftNavW += navGap + 1 + navGap + m.StringWidth("RPC")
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
	rightGap := L.GapInline
	sepW := 2*rightGap + 1
	usedRightW := 0

	// Decide which right-side chips fit in strict priority order:
	// 1. Active voice chip, 2. Connection dot, 3. Waiting count, 4. Setup notice, 5. Profile.
	var voiceChip, connChip, waitChip, setupChip, profileChip m.Node
	rawWhere := humanizeWhere(link.Where())
	minConnReserve := 2 + min(m.StringWidth(rawWhere), 7)

	if voice.Active {
		stageShort := shortVoiceStage(voice.Stage)
		fullVoiceLbl := "● voice"
		if stageShort != "" {
			fullVoiceLbl = "● " + stageShort
		}
		voiceLbl := "● voice"
		if stageShort != "" && m.StringWidth(fullVoiceLbl)+sepW+minConnReserve <= avail {
			voiceLbl = fullVoiceLbl
		} else if m.StringWidth("● voice")+sepW+minConnReserve > avail && avail >= m.StringWidth("● mic")+sepW+4 {
			voiceLbl = "● mic"
		}
		voiceChip = m.Box(m.Props{Key: "top-voice", Style: m.NewStyle().Fixed().BGColor(th.BG)},
			flushTextBtn("top-voice-btn", voiceLbl, th.Warning, func() { p.app.StopVoice() }),
		)
		usedRightW = m.StringWidth(voiceLbl)
	}

	// Priority 2: Connection dot is always kept with a clamped label width.
	connAvail := avail
	if voiceChip != nil {
		connAvail = max(0, avail-usedRightW-sepW)
	}
	maxWhere := min(28, max(3, connAvail-2))
	whereLabel := truncateRunes(rawWhere, maxWhere)
	connChip = m.Box(m.Props{Key: "top-conn", Style: m.NewStyle().Fixed().BGColor(th.BG)},
		statusDot(th, "●", whereLabel, connFG, th.FGSecondary, th.BG),
	)
	connW := 2 + m.StringWidth(whereLabel)
	if usedRightW > 0 {
		usedRightW += sepW + connW
	} else {
		usedRightW = connW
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
		setupLbl := "● setup"
		if usedRightW+sepW+m.StringWidth(setupLbl) <= avail {
			setupChip = m.Box(m.Props{Key: "top-setup-due", Style: m.NewStyle().Fixed().BGColor(th.BG)},
				flushTextBtn("top-setup-due", setupLbl, th.Warning, func() { openSystemTab("setup") }),
			)
			usedRightW += sepW + m.StringWidth(setupLbl)
		}
	}

	// Priority 5: Profile label.
	if link.Profile != "" {
		profLbl := link.Profile
		if usedRightW+sepW+m.StringWidth(profLbl) <= avail {
			profileChip = m.Text(profLbl, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText()).Key("top-profile")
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
	appendRightChip("top-sep-conn", connChip)

	topBar := m.VStack(
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).H(1).Fixed().Row().
				Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
				BGColor(th.BG).PadXY(L.EdgeX, 0).Clip(),
		},
			leftNav,
			m.HStack(rightChips...).Gap(rightGap).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()),
		),
		m.Divider(),
	).Style(m.NewStyle().WPct(100).Fixed())

	// Main workspace content.
	var body m.Node
	switch curView {
	case viewProviders:
		body = providersComp(providersProps{
			app:       p.app,
			layout:    L,
			activeTab: provTab,
			onTab:     setProvTab,
			linkRev:   link.Revision,
			profile:   link.Profile,
			openChat:  func() { setCurView(viewChat) },
		})
	case viewWorkspace:
		body = workspaceComp(workspaceProps{
			app:                p.app,
			layout:             L,
			activeTab:          workTab,
			onTab:              setWorkTab,
			onExtSection:       setExtSection,
			onChannelsSection:  setChannelsSection,
			initialAutoSection: workAutoSection,
			initialExtSection:  workExtSection,
			navSeq:             workNavSeq,
			linkRev:            link.Revision,
			profile:            link.Profile,
			openChat:           func() { setCurView(viewChat) },
			openWidget:         func() { openInspectorTab("widgets") },
			openSettings:       openSettingsTarget,
		})
	case viewSettings:
		body = settingsComp(settingsProps{
			app:             p.app,
			layout:          L,
			prefs:           prefs,
			onPrefsChange:   p.onPrefsChange,
			initialSection:  settingsSection,
			initialKey:      settingsKey,
			navSeq:          settingsNavSeq,
			onSectionChange: setActiveSettingsSec,
			openView:        openDomainView,
			linkRev:         link.Revision,
		})
	case viewSystem:
		body = systemComp(systemProps{
			app:           p.app,
			layout:        L,
			activeTab:     sysTab,
			onTab:         setSysTab,
			openProviders: func() { openProvidersTab("cloud") },
			openSettings:  openSettingsTarget,
			openChat:      func() { setCurView(viewChat) },
			openWorkspace: openWorkspaceTab,
			linkRev:       link.Revision,
			profile:       link.Profile,
		})
	case viewRPC:
		body = servicesComp(servicesProps{
			app:          p.app,
			layout:       L,
			services:     services,
			selected:     selectedSvc,
			onSelect:     setSelectedSvc,
			setRPCEscape: func(fn func() bool) { rpcEscRef.Current = fn },
		})
	default:
		body = chatComp(chatProps{
			app:                p.app,
			layout:             L,
			showSide:           effectiveSide,
			showRight:          effectiveRight,
			initialInspTab:     chatInspTab,
			inspTabSeq:         chatInspSeq,
			narrowModal:        narrowModal,
			onCloseNarrowModal: func() { setNarrowModal("") },
			onRequestDelete: func(id, title string) {
				setConfirmDelSessID(id)
				setConfirmDelSessTitle(title)
			},
			openRenameSeq: openRenameSeq,
			openModelSeq:  openModelSeq,
			openSetup:     func() { openSystemTab("setup") },
			openProviders: func() { openProvidersTab("cloud") },
			openDoctor:    func() { openSystemTab("doctor") },
		})
	}

	// Sessionless Ask Dialog (sudo, browser code, skill secret, MCP connection).
	var askModal m.Node
	if askDialogOpen && len(asks) > 0 {
		cur := asks[0]
		submitAsk := func(val string) {
			switch cur.Kind {
			case state.AskSudo:
				p.app.AnswerSudo(cur.ID, val)
			case state.AskBrowserCode:
				p.app.AnswerBrowserCode(cur.ID, val)
			case state.AskSkillSecret:
				p.app.AnswerSkillSecret(cur.ID, val)
			}
			setAskInput("")
		}
		var modalBody []m.Node
		if cur.Detail != "" {
			modalBody = append(modalBody, m.Text(cur.Detail, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
		}
		if cur.Again {
			modalBody = append(modalBody, m.Text("Previous password was rejected. Try again.", m.NewStyle().FGColor(th.Error).BGColor(th.BG)))
		}
		var footer m.Node
		if cur.Kind == state.AskMCPConnect {
			footer = m.HStack(
				uiBtnAutoFocus("ask-mcp-skip", "Skip", m.ButtonFlat, m.RoleDefault, false, func() { p.app.RespondMCP(cur.MCP, false); setAskDialogOpen(false) }),
				uiBtn("ask-mcp-conn", "Connect", m.ButtonSolid, m.RolePrimary, false, func() { p.app.RespondMCP(cur.MCP, true); setAskDialogOpen(false) }),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		} else {
			submitNonEmpty := func(val string) {
				if val == "" {
					return
				}
				submitAsk(val)
			}
			modalBody = append(modalBody, m.Input(m.InputProps{
				ID:          "global-ask-input",
				Value:       &askInput,
				Password:    cur.Secret,
				Placeholder: cmp.Or(cur.Hint, "Enter response…"),
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange:    setAskInput,
				OnSubmit:    submitNonEmpty,
				Style:       formInputStyle(th).WPct(100),
			}))
			declineLabel := "Decline"
			declineAction := func() { submitAsk("") }
			if cur.Kind == state.AskBrowserCode {
				declineLabel = "Dismiss"
				declineAction = func() {
					setAskInput("")
					setAskDialogOpen(false)
					p.app.DismissBrowserCode(cur.ID)
				}
			}
			footer = m.HStack(
				uiBtn("ask-decline", declineLabel, m.ButtonFlat, m.RoleDanger, false, declineAction),
				uiBtn("ask-submit", "Submit", m.ButtonSolid, m.RolePrimary, askInput == "", func() { submitNonEmpty(askInput) }),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		}
		askModal = uiModal(
			true,
			cur.Title,
			"",
			L.DialogFormW,
			win.W,
			win.H,
			footer,
			func() { setAskDialogOpen(false) },
			modalBody...,
		)
	}

	var deleteSessModal m.Node
	if confirmDelSessID != "" {
		delID := confirmDelSessID
		delName := cmp.Or(confirmDelSessTitle, "this conversation")
		deleteSessModal = uiModal(
			true,
			"Delete conversation?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			m.HStack(
				uiBtnAutoFocus("shell-del-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmDelSessID("") }),
				uiBtn("shell-del-confirm", "Delete", m.ButtonSolid, m.RoleDanger, false, func() {
					setConfirmDelSessID("")
					p.app.DeleteSession(delID)
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG)),
			func() { setConfirmDelSessID("") },
			m.Text(
				fmt.Sprintf("Delete %q? This removes the conversation history permanently.", delName),
				m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord),
			),
		)
	}

	// Whisper-quiet context-essential footer shortcuts on seamless canvas.
	quitLabel := "quit"
	if curView == viewChat && active.Busy {
		quitLabel = "stop"
	}
	var hints []footerHint
	switch curView {
	case viewChat:
		if win.W > 0 && win.W < 92 {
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
	case viewProviders:
		switch provTab {
		case "voice":
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "space", label: "toggle"},
				{key: "enter", label: "use"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		default:
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "/", label: "filter"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		}
	case viewWorkspace:
		switch workTab {
		case "extensions":
			if extSection == "skills" {
				hints = []footerHint{
					{key: "^K", label: "palette"},
					{key: "/", label: "filter"},
					{key: "space", label: "toggle"},
					{key: "tab", label: "focus"},
					{key: "^C", label: quitLabel},
				}
			} else if extSection == "ext:catalog" {
				hints = []footerHint{
					{key: "^K", label: "palette"},
					{key: "/", label: "filter"},
					{key: "tab", label: "focus"},
					{key: "^C", label: quitLabel},
				}
			} else {
				hints = []footerHint{
					{key: "^K", label: "palette"},
					{key: "^N", label: "new"},
					{key: "tab", label: "focus"},
					{key: "^C", label: quitLabel},
				}
			}
		case "channels":
			if !(win.W > 0 && win.W < wsWide3PaneBreakpoint && channelsSection != "apps") {
				hints = []footerHint{
					{key: "^K", label: "palette"},
					{key: "/", label: "filter"},
					{key: "tab", label: "focus"},
					{key: "^C", label: quitLabel},
				}
			} else {
				hints = []footerHint{
					{key: "^K", label: "palette"},
					{key: "^N", label: "new"},
					{key: "tab", label: "focus"},
					{key: "^C", label: quitLabel},
				}
			}
		default:
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "^N", label: "new"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		}
	case viewSettings:
		if activeSettingsSec == appearanceSectionKey || (activeSettingsSec == "" && settingsKey == "") {
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "/", label: "filter"},
				{key: "space", label: "toggle"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		} else {
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "/", label: "filter"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		}
	case viewSystem:
		switch sysTab {
		case "setup", "logs":
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "/", label: "filter"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		case "security":
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "space", label: "toggle"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		case "tools":
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "/", label: "filter"},
				{key: "space", label: "toggle"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		default:
			hints = []footerHint{
				{key: "^K", label: "palette"},
				{key: "tab", label: "focus"},
				{key: "^C", label: quitLabel},
			}
		}
	case viewRPC:
		hints = []footerHint{
			{key: "^K", label: "palette"},
			{key: "^enter", label: "invoke"},
			{key: "/", label: "filter"},
			{key: "esc", label: "back"},
			{key: "tab", label: "focus"},
			{key: "^C", label: quitLabel},
		}
	}

	footerGap := L.GapCol
	if win.W > 0 && win.W < 96 {
		footerGap = min(footerGap, 2)
	}
	availW := win.W - L.EdgeX*2
	usedW := 0
	hintNodes := make([]m.Node, 0, len(hints))
	for _, h := range hints {
		itemW := m.StringWidth(h.key) + 1 + m.StringWidth(h.label)
		need := itemW
		if len(hintNodes) > 0 {
			need += footerGap
		}
		if win.W > 0 && usedW+need > availW {
			break
		}
		usedW += need
		hintNodes = append(hintNodes, m.HStack(
			m.Text(h.key, m.NewStyle().FGColor(th.FG).BGColor(th.BG).NoWrapText()),
			m.Text(h.label, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText()),
		).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()))
	}

	footerBar := m.HStack(hintNodes...).Gap(footerGap).Style(
		m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).
			BGColor(th.BG).PadXY(L.EdgeX, 0).Clip(),
	)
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
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).Clip()}, body),
			helpBar,
			paletteModalComp(paletteModalProps{
				open:    paletteOpen,
				cmds:    paletteCmds,
				layout:  L,
				winW:    win.W,
				winH:    win.H,
				onClose: func() { setPaletteOpen(false) },
			}),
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
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	hovered, setHovered := m.UseState(c, false)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0)
	st.MouseShape = m.MouseShapePointer
	fg := th.FGSecondary
	bg := th.BG
	labelSt := m.NewStyle().NoWrapText()
	if p.active {
		fg = th.FGHighlightStrong
		labelSt = labelSt.Bold().Underline().WithUnderlineColor(th.Primary)
		if focus.Visible {
			bg = m.Mix(th.BG, th.Primary, 0.16)
		}
	} else if focus.Visible {
		fg = th.FGHighlightStrong
		bg = m.Mix(th.BGSecondary, th.Primary, 0.24)
		labelSt = labelSt.Bold()
	} else if hovered {
		fg = th.FG
	}
	st = st.FGColor(fg).BGColor(bg)
	labelSt = labelSt.FGColor(fg).BGColor(bg)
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

var paletteModalComp = m.Component(func(c *m.Ctx, p paletteModalProps) m.Node {
	th := m.UseTheme(c)
	appHandle := m.UseApp(c)
	query, setQuery := m.UseState(c, "")
	selIdx, setSelIdx := m.UseState(c, 0)
	queryFocused, setQueryFocused := m.UseState(c, true)
	m.UseEffect(c, func() m.Cleanup {
		setQuery("")
		setSelIdx(0)
		setQueryFocused(true)
		return nil
	}, p.open)

	filtered := m.UseMemo(c, func() []paletteItem {
		if !p.open {
			return nil
		}
		q := strings.ToLower(strings.TrimSpace(query))
		if q == "" {
			return p.cmds
		}
		var substr []scoredPaletteCmd
		for _, cmd := range p.cmds {
			titleLow := strings.ToLower(cmd.Title)
			if strings.HasPrefix(titleLow, q) {
				substr = append(substr, scoredPaletteCmd{cmd: cmd, rank: 0})
				continue
			}
			if strings.Contains(titleLow, q) {
				substr = append(substr, scoredPaletteCmd{cmd: cmd, rank: 1})
				continue
			}
			catLow := strings.ToLower(cmd.Category)
			searchLow := strings.ToLower(cmd.Search)
			metaLow := strings.ToLower(cmd.Meta)
			if strings.Contains(catLow, q) || (searchLow != "" && strings.Contains(searchLow, q)) || (metaLow != "" && strings.Contains(metaLow, q)) {
				substr = append(substr, scoredPaletteCmd{cmd: cmd, rank: 2})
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
			return out
		}
		if len(q) < 2 {
			return nil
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
		return out
	}, p.open, p.cmds, query)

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

	maxListH := 12
	if p.winH > 0 && p.winH < 30 {
		maxListH = max(5, min(12, p.winH-13))
	}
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

	handleInputKey := func(ev *m.KeyEvent) {
		switch {
		case ev.Matches("ctrl+k"):
			ev.StopPropagation()
			ev.PreventDefault()
			if p.onClose != nil {
				p.onClose()
			}
		case ev.Key == m.KeyEscape:
			ev.StopPropagation()
			ev.PreventDefault()
			if p.onClose != nil {
				p.onClose()
			}
		case ev.Key == m.KeyUp && ev.Mod == m.ModNone:
			ev.StopPropagation()
			ev.PreventDefault()
			if len(filtered) > 0 {
				setSelIdx(max(0, selIdx-1))
			}
		case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
			ev.StopPropagation()
			ev.PreventDefault()
			if len(filtered) > 0 {
				setSelIdx(min(len(filtered)-1, selIdx+1))
			}
		case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
			ev.StopPropagation()
			ev.PreventDefault()
			if len(filtered) > 0 {
				setSelIdx(max(0, selIdx-listH))
			}
		case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
			ev.StopPropagation()
			ev.PreventDefault()
			if len(filtered) > 0 {
				setSelIdx(min(len(filtered)-1, selIdx+listH))
			}
		case ev.Key == m.KeyEnter && ev.Mod == m.ModNone:
			ev.StopPropagation()
			ev.PreventDefault()
			runIdx(selIdx)
		}
	}

	queryBG := th.BGInset
	var queryRail m.Node = m.Box(m.Props{Style: m.NewStyle().W(1).H(1).Fixed().BGColor(queryBG)})
	if queryFocused {
		queryBG = m.Mix(th.BGInset, th.Primary, 0.10)
		queryRail = m.Text("▎", m.NewStyle().W(1).H(1).Fixed().FGColor(th.Primary).BGColor(queryBG))
	}
	searchInput := m.Input(m.InputProps{
		ID:          "palette-query",
		Value:       &query,
		Prefix:      ">",
		Placeholder: "Search views, sessions, services…",
		AutoFocus:   true,
		Rounded:     m.RadiusNone,
		Style:       formInputStyle(th).BGColor(queryBG).WPct(100),
		OnChange: func(v string) {
			setQuery(v)
			setSelIdx(0)
		},
		OnSubmit: func(string) {
			runIdx(selIdx)
		},
		OnKeyDown: handleInputKey,
	})
	searchBox := m.Box(m.Props{
		Style:          m.NewStyle().Grow(1).MinW(0).H(1).Row().Align(m.AlignCenter).BGColor(queryBG),
		OnFocusCapture: func(*m.FocusEvent) { setQueryFocused(true) },
		OnBlurCapture:  func(*m.FocusEvent) { setQueryFocused(false) },
	},
		queryRail,
		m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1)}, searchInput),
	)
	searchParts := []m.Node{searchBox}
	if query != "" {
		searchParts = append(searchParts, flushTextBtn("palette-clear", "Clear", th.FGSecondary, func() {
			setQuery("")
			setSelIdx(0)
			setQueryFocused(true)
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("palette-query")
			}
		}))
	}
	searchRow := m.HStack(searchParts...).Gap(p.layout.GapInline).Style(
		m.NewStyle().WPct(100).Align(m.AlignCenter),
	)

	var listNode m.Node
	if len(filtered) == 0 {
		listNode = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).H(2).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 0, 1, 1),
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
				titleSt := m.NewStyle().MinW(0).Truncate()
				metaSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText()
				catSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()
				scSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText()
				if selected && rowFocused {
					titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
					metaSt = metaSt.FGColor(th.FGHighlight)
					catSt = catSt.FGColor(th.FGHighlight)
					scSt = scSt.FGColor(th.FGHighlightStrong)
				} else if selected {
					titleSt = titleSt.FGColor(th.FG)
				}
				titleParts := []m.Node{m.Text(it.Title, titleSt)}
				if it.Meta != "" {
					titleParts = append(titleParts, m.Text(it.Meta, metaSt))
				}
				titleNode := m.HStack(titleParts...).Gap(1).Style(
					m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip(),
				)
				catNode := m.Box(m.Props{
					Style: m.NewStyle().W(catColW).Fixed().Row().Justify(m.JustifyEnd).Align(m.AlignCenter).Clip(),
				}, m.Text(it.Category, catSt))
				rowParts := []m.Node{titleNode, catNode}
				if hasShortcuts {
					scNode := m.Box(m.Props{
						Style: m.NewStyle().W(shortcutColW).Fixed().Row().Justify(m.JustifyEnd).Align(m.AlignCenter).Clip(),
					}, m.Text(it.Shortcut, scSt))
					rowParts = append(rowParts, scNode)
				}
				return listRowFocusPad(p.layout, th, selected, rowFocused, 0, rowRightPad,
					m.HStack(rowParts...).Gap(p.layout.GapCol).Style(
						m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
					),
				)
			},
		})
	}

	paletteHint := "↑↓ navigate · ⏎ open · esc close"
	if len(filtered) == 0 {
		paletteHint = "esc close"
	}
	footerRow := m.HStack(
		m.Text(paletteHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
		m.Text(fmt.Sprintf("%d of %d", len(filtered), len(p.cmds)), m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Fixed()),
	).Gap(p.layout.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG))

	modalW := clampDialogW(min(92, max(76, p.winW*52/100)), p.winW)
	return uiModal(
		p.open,
		"Command Palette",
		"",
		modalW,
		p.winW,
		p.winH,
		footerRow,
		p.onClose,
		searchRow,
		listNode,
	)
})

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

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

func formatNoticeToast(title, text string) (string, string) {
	cleanTitle := strings.TrimSpace(title)
	body := stripNoticeMarkdown(text)
	body = strings.ReplaceAll(body, "in /providers", "in Providers (Alt+2)")
	if strings.EqualFold(cleanTitle, "Command") {
		if strings.HasPrefix(body, "/") {
			if idx := strings.IndexAny(body, " :\n"); idx > 1 {
				cleanTitle = body[:idx]
				body = strings.TrimSpace(strings.TrimPrefix(body[idx:], ":"))
			} else {
				cleanTitle = body
				body = ""
			}
		} else {
			cleanTitle = ""
		}
	}
	if strings.EqualFold(cleanTitle, "Send") {
		lower := strings.ToLower(body)
		if strings.Contains(lower, "provider") || strings.Contains(lower, "connect") || strings.Contains(lower, "sign in") {
			cleanTitle = "Provider required"
		}
	}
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
	for {
		open := strings.IndexByte(s, '[')
		if open < 0 {
			return s
		}
		mid := strings.Index(s[open:], "](")
		if mid < 0 {
			return s
		}
		mid += open
		closeIdx := strings.IndexByte(s[mid+2:], ')')
		if closeIdx < 0 {
			return s
		}
		closeIdx += mid + 2
		label := s[open+1 : mid]
		s = s[:open] + label + s[closeIdx+1:]
	}
}
