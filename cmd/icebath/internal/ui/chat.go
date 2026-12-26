package ui

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	checkpointsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1/checkpointsv1connect"
	promptv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/prompt/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/prompt/v1/promptv1connect"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

type chatProps struct {
	app                *state.App
	layout             Layout
	showSide           bool
	showRight          bool
	initialInspTab     string // "info", "tasks", "snaps", "procs", "widgets"
	inspTabSeq         uint64
	onInspTabChange    func(string)
	draftsRef          *m.Ref[map[string]string]
	narrowModal        string // "", "sidebar", "inspector"
	onCloseNarrowModal func()
	onRequestDelete    func(id, title string)
	openRenameSeq      uint64
	openModelSeq       uint64
	openSetup          func()
	openProviders      func()
	openDoctor         func()
}

type chatItemKind uint8

const (
	itemWelcome chatItemKind = iota
	itemNotice
	itemHelpHeading
	itemHelpCmd
	itemPosted
	itemUser
	itemReasoning
	itemAssistantText
	itemExtensionCard
	itemToolCall
	itemStandaloneTool
	itemSide
	itemDraft
	itemFailure
	itemSignIn
	itemExhausted
)

type helpCmdEntry struct {
	Title string
	Sub   string
	Text  string
}

type chatItem struct {
	Key         string
	Kind        chatItemKind
	Text        string
	Title       string
	Sub         string
	IsMarkdown  bool
	NoBottomGap bool
	HasDivider  bool
	IsLast      bool
	HelpMaxCmdW int
	HelpGroup   []helpCmdEntry
	Call        *sessionsv1.ToolCall
	Result      *sessionsv1.Message
	Progress    *agentv1.Progress
	Risk        *agentv1.ToolRisk
	Injections  []*sessionsv1.Injection
	Side        *agentv1.SideResult
	Failure     *agentv1.Failure
	SignIn      *agentv1.SignIn
	Exhausted   *agentv1.AccountExhausted
	DraftText   string
	DraftReas   string
	Failed      bool
}

type mdChunk struct {
	Text        string
	NoBottomGap bool
}

type acItem struct {
	Key      string
	Insert   string
	Label    string
	Detail   string
	Badge    string
	NeedsArg bool
	TakesArg bool
}

type acResult struct {
	kind      string
	from      int
	items     []acItem
	forPrefix string
	idx       int
}

type tailModalState struct {
	open        bool
	title       string
	text        string
	childSessID string
	loading     bool
}

type slashCmdMeta struct {
	needsArg bool
	takesArg bool
}

type diffPreviewLine struct {
	Added bool
	Text  string
}

type widgetKeyAction struct {
	Label string
	Key   *protocolv1.Key
}

type denyReasonDraft struct {
	id   string
	text string
}

type questionInputDraft struct {
	key   string
	text  string
	multi map[string]bool
}

var chatComp = m.Component(func(c *m.Ctx, p chatProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	winW := win.W
	if winW <= 0 {
		winW = 120
	}
	winH := win.H
	if winH <= 0 {
		winH = 40
	}
	centerW := winW
	if p.showSide {
		centerW -= L.SidebarW
	}
	if p.showRight {
		centerW -= L.InspectorW
	}
	centerW = max(24, centerW)
	vpRightPad := L.PaneX
	if p.showRight {
		vpRightPad = 1
	}
	vpScrollGap := L.ScrollGap
	if L.PaneX >= 2 {
		vpScrollGap = L.ScrollGap + 1
	}
	vpInnerW := max(16, centerW-L.PaneX-vpRightPad-vpScrollGap-1)

	link := m.UseStore(c, p.app.Link)
	sessions := m.UseStore(c, p.app.Sessions)
	incArch := m.UseStore(c, p.app.IncludeArchived)
	active := m.UseStore(c, p.app.Active)
	procs := m.UseStore(c, p.app.Processes)
	widgets := m.UseStore(c, p.app.Widgets)
	openWids := m.UseStore(c, p.app.OpenWids)
	slashCmds := m.UseStore(c, p.app.SlashCmds)
	voice := m.UseStore(c, p.app.Voice)

	hasOpenQuestion := hasActiveOpenQuestion(active)
	uiModalOpen := useAnyUIModalOpen(c)
	stackedUIModal := m.UseStoreSelect(c, activeModalStore, func(n int32) bool { return n > 1 })
	topSeq := useTopModalSeq(c)
	narrowInspSeqRef := m.UseRef(c, int64(0))
	vpRangeRef := m.UseRef(c, chatVPRange{})
	lastProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	localDraftsRef := m.UseRef(c, map[string]string{})
	draftsRef := p.draftsRef
	if draftsRef == nil {
		draftsRef = localDraftsRef
	}
	initDraft := ""
	if draftsRef.Current != nil {
		initDraft = draftsRef.Current[active.ID]
	}
	draft, setDraft := m.UseState(c, initDraft)
	caretByte, setCaretByte := m.UseState(c, len(initDraft))
	composerFocused, setComposerFocused := m.UseState(c, !uiModalOpen && p.narrowModal == "" && !hasOpenQuestion)
	denyDraft, updateDenyDraft := m.UseUpdater(c, denyReasonDraft{})
	qDraft, updateQDraft := m.UseUpdater(c, questionInputDraft{})
	expandedTools, setExpandedTools := m.UseState(c, map[string]bool{})
	expandedReas, setExpandedReas := m.UseState(c, map[string]bool{})
	expandedRev, bumpExpandedRev := m.UseUpdater(c, uint64(0))
	inspTab, setInspTab := m.UseState(c, cmp.Or(p.initialInspTab, "info"))
	checkpoints, updateCheckpoints := m.UseUpdater(c, []*checkpointsv1.Checkpoint(nil))
	setCheckpoints := func(next []*checkpointsv1.Checkpoint) {
		updateCheckpoints(func([]*checkpointsv1.Checkpoint) []*checkpointsv1.Checkpoint { return next })
	}
	cpReloadSeq, setCpReloadSeq := m.UseUpdater(c, uint64(0))
	confirmRestoreHash, setConfirmRestoreHash := m.UseState(c, "")
	confirmRestoreShort, setConfirmRestoreShort := m.UseState(c, "")
	confirmRestoreReason, setConfirmRestoreReason := m.UseState(c, "")
	restoringHash, updateRestoringHash := m.UseUpdater(c, "")
	setRestoringHash := func(next string) {
		updateRestoringHash(func(string) string { return next })
	}
	restoreSeqRef := m.UseRef(c, &atomic.Uint64{})
	promptSize, updatePromptSize := m.UseUpdater(c, (*promptv1.SizeResponse)(nil))
	setPromptSize := func(next *promptv1.SizeResponse) {
		updatePromptSize(func(*promptv1.SizeResponse) *promptv1.SizeResponse { return next })
	}
	subagentsPaused, updateSubagentsPaused := m.UseUpdater(c, false)
	setSubagentsPaused := func(next bool) {
		updateSubagentsPaused(func(bool) bool { return next })
	}
	steerSubID, setSteerSubID := m.UseState(c, "")
	steerSubText, setSteerSubText := m.UseState(c, "")
	steerInputFocused, setSteerInputFocused := m.UseState(c, false)
	focusedWidgetKey, updateFocusedWidgetKey := m.UseUpdater(c, "")
	setWidgetFocused := func(key string, focused bool) {
		updateFocusedWidgetKey(func(cur string) string {
			if focused {
				return key
			}
			if cur == key {
				return ""
			}
			return cur
		})
	}
	tail, updateTail := m.UseUpdater(c, tailModalState{})
	setTail := func(next tailModalState) {
		updateTail(func(tailModalState) tailModalState { return next })
	}
	tailFocusBtn, setTailFocusBtn := m.UseState(c, "")
	tailSeqRef := m.UseRef(c, &atomic.Uint64{})
	tailSubIDRef := m.UseRef(c, "")
	modelDialogOpen, setModelDialogOpen := m.UseState(c, false)
	mgScrollFocused, setMgScrollFocused := m.UseState(c, false)
	restoreScrollFocused, setRestoreScrollFocused := m.UseState(c, false)
	modelErrScrollFocused, setModelErrScrollFocused := m.UseState(c, false)
	modelEmptyScrollFocused, setModelEmptyScrollFocused := m.UseState(c, false)
	modelFilter, setModelFilter := m.UseState(c, "")
	modelFilterFocused, setModelFilterFocused := m.UseState(c, true)
	modelClearFocused, setModelClearFocused := m.UseState(c, false)
	modelEffortFocused, setModelEffortFocused := m.UseState(c, false)
	modelManageFocused, setModelManageFocused := m.UseState(c, false)
	modelSelIdx, updateModelSelIdx := m.UseUpdater(c, 0)
	setModelSelIdx := func(next int) {
		updateModelSelIdx(func(int) int { return next })
	}
	modelLoad, updateModelLoad := m.UseUpdater(c, modelPickerLoadState{})
	modelLoading := modelLoad.loading
	modelErr := modelLoad.err
	modelList := modelLoad.list
	setModelLoading := func(loading bool) {
		updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
			cur.loading = loading
			return cur
		})
	}
	setModelErr := func(errMsg string) {
		updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
			cur.err = errMsg
			return cur
		})
	}
	setModelList := func(list []modelEntry) {
		updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
			cur.list = list
			return cur
		})
	}
	atBottom, setAtBottom := m.UseState(c, true)
	renameID, setRenameID := m.UseState(c, "")
	renameDraft, setRenameDraft := m.UseState(c, "")
	renameInitialTitle, setRenameInitialTitle := m.UseState(c, "")
	renameCancelFocused, setRenameCancelFocused := m.UseState(c, false)
	narrowSideIdx, setNarrowSideIdx := m.UseState(c, 0)
	narrowSideSelID, setNarrowSideSelID := m.UseState(c, "")
	narrowSideSearchFocused, setNarrowSideSearchFocused := m.UseState(c, true)
	narrowSideFocusKind, updateNarrowSideFocusKind := m.UseUpdater(c, "")
	setNarrowSideAction := func(kind string) {
		updateNarrowSideFocusKind(func(string) string { return kind })
	}
	clearNarrowSideAction := func(kind string) {
		updateNarrowSideFocusKind(func(cur string) string {
			if cur == kind {
				return ""
			}
			return cur
		})
	}

	// Sidebar session search state.
	sessQuery, setSessQuery := m.UseState(c, "")
	searchHits, updateSearchHits := m.UseUpdater(c, []*sessionsv1.Hit(nil))
	setSearchHits := func(next []*sessionsv1.Hit) {
		updateSearchHits(func([]*sessionsv1.Hit) []*sessionsv1.Hit { return next })
	}
	searchSeqRef := m.UseRef(c, &atomic.Uint64{})

	// Autocomplete popup state for '/' slash commands and '@' references.
	ac, updateAc := m.UseUpdater(c, acResult{idx: -1})
	acDismissedRef := m.UseRef(c, "")
	acDismissSeq, bumpAcDismissSeq := m.UseUpdater(c, uint64(0))
	setAcDismissed := func(prefix string) {
		if acDismissedRef.Current == prefix {
			return
		}
		acDismissedRef.Current = prefix
		if prefix != "" {
			bumpAcDismissSeq(func(n uint64) uint64 { return n + 1 })
		}
	}
	acSeqRef := m.UseRef(c, &atomic.Uint64{})
	acTopRef := m.UseRef(c, 0)
	setAc := func(next acResult) {
		updateAc(func(acResult) acResult { return next })
	}
	setAcIdx := func(next int) {
		updateAc(func(cur acResult) acResult {
			cur.idx = next
			return cur
		})
	}
	clearAc := func() {
		acSeqRef.Current.Add(1)
		setAc(acResult{idx: -1})
	}

	composerRef := m.UseRef(c, (*m.TextAreaHandle)(nil))
	vpRef := m.UseRef(c, (*m.ViewportHandle)(nil))
	firstVisRef := m.UseRef(c, 0)
	scrollOffsetRef := m.UseRef(c, 0)
	centeredItemRef := m.UseRef(c, -1)
	lastEndItemRef := m.UseRef(c, -1)
	atBottomRef := m.UseRef(c, true)
	atBottomRef.Current = atBottom
	preLayoutAtBottomRef := m.UseRef(c, true)
	preLayoutAtBottomRef.Current = atBottom
	prevDimsRef := m.UseRef(c, [4]int{winW, winH, centerW, -1})
	draftRef := m.UseRef(c, draft)
	draftRef.Current = draft
	committedDraftRef := m.UseRef(c, draft)
	caretByteRef := m.UseRef(c, caretByte)
	caretByteRef.Current = caretByte
	pendingCaretRef := m.UseRef(c, -1)
	pendingSetCaretRef := m.UseRef(c, -1)
	lastSessRef := m.UseRef(c, active.ID)
	lastNewRevRef := m.UseRef(c, active.NewSessionRev)
	lastManualSwitchSeqRef := m.UseRef(c, active.ManualSwitchSeq)
	lastTakenSeqRef := m.UseRef(c, active.TakenSeq)
	lastInitInspRef := m.UseRef(c, p.initialInspTab)
	lastInspSeqRef := m.UseRef(c, p.inspTabSeq)
	lastOpenRenameSeqRef := m.UseRef(c, uint64(0))
	lastOpenModelSeqRef := m.UseRef(c, uint64(0))
	cpSeqRef := m.UseRef(c, &atomic.Uint64{})
	lastCpSessRef := m.UseRef(c, active.ID)
	lastCpProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	modelSeqRef := m.UseRef(c, &atomic.Uint64{})
	modelGuardSeqRef := m.UseRef(c, &atomic.Uint64{})
	knownProvidersRef := m.UseRef(c, &atomic.Pointer[map[string]struct{}]{})
	mountedChatRef := m.UseRef(c, &atomic.Bool{})
	mountedChatRef.Current.Store(true)
	modelGuard, updateModelGuard := m.UseUpdater(c, (*chatModelGuardConfirm)(nil))
	lastModelLinkRevRef := m.UseRef(c, link.Revision)
	lastModelProfileRef := m.UseRef(c, link.Profile)
	modelFilterRef := m.UseRef(c, &atomic.Pointer[string]{})
	modelUserMovedRef := m.UseRef(c, &atomic.Bool{})
	mfVal := modelFilter
	modelFilterRef.Current.Store(&mfVal)
	modelDialogOpenRef := m.UseRef(c, modelDialogOpen)
	modelDialogOpenRef.Current = modelDialogOpen
	closeModelPicker := func() {
		modelSeqRef.Current.Add(1)
		modelDialogOpenRef.Current = false
		setModelDialogOpen(false)
		setModelClearFocused(false)
		setModelEffortFocused(false)
		setModelManageFocused(false)
		setModelErrScrollFocused(false)
		setModelEmptyScrollFocused(false)
		setModelLoading(false)
		setModelErr("")
	}
	narrowInspStaticRef := m.UseRef(c, false)
	pendingWidgetFocusRef := m.UseRef(c, "")
	promptSeqRef := m.UseRef(c, &atomic.Uint64{})
	lastPromptDirRef := m.UseRef(c, "")
	lastPromptProfileRef := m.UseRef(c, link.Profile)
	lastPromptRevRef := m.UseRef(c, link.Revision)
	lastPromptProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	subagentSeqRef := m.UseRef(c, &atomic.Uint64{})
	pauseReqSeqRef := m.UseRef(c, &atomic.Uint64{})
	subagentsPausedConfirmedRef := m.UseRef(c, &atomic.Bool{})

	openQMountedRef := m.UseRef(c, &atomic.Bool{})
	focusComposer := func() {
		if !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("chat-composer")
		}
	}
	focusPrimaryInput := func() {
		if !anyUIModalOpen() && appHandle.SetFocus != nil {
			if openQMountedRef.Current.Load() {
				appHandle.SetFocus("q-input")
			} else {
				appHandle.SetFocus("chat-composer")
			}
		}
	}

	// Restore keyboard focus to the active clarifying question input or chat composer
	// whenever a Chat modal or narrow drawer closes.
	anyChatModalOpen := modelDialogOpen || modelGuard != nil || renameID != "" || confirmRestoreHash != "" || tail.open || p.narrowModal != ""
	composerActive := composerFocused && !anyChatModalOpen && !uiModalOpen
	prevChatModalOpenRef := m.UseRef(c, anyChatModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevChatModalOpenRef.Current
		prevChatModalOpenRef.Current = anyChatModalOpen
		if wasOpen && !anyChatModalOpen {
			focusPrimaryInput()
		}
		return nil
	}, anyChatModalOpen)

	// Hand focus back to the active input when a focused docked sidebar or inspector collapses.
	sideFocusedRef := m.UseRef(c, &atomic.Bool{})
	inspFocusedRef := m.UseRef(c, &atomic.Bool{})
	centerFocusedRef := m.UseRef(c, &atomic.Bool{})
	askDockFocusedRef := m.UseRef(c, &atomic.Bool{})
	inspModalScrollFocusedRef := m.UseRef(c, &atomic.Bool{})
	inspDockedScrollFocusedRef := m.UseRef(c, &atomic.Bool{})
	sideFocusedIDRef := m.UseRef(c, "")
	inspFocusedIDRef := m.UseRef(c, "")
	narrowInspFocusedIDRef := m.UseRef(c, "")
	narrowInspPreStackIDRef := m.UseRef(c, "")
	askFocusedIDRef := m.UseRef(c, "")
	centerFocusedIDRef := m.UseRef(c, "")
	lastTopBarSeqRef := m.UseRef(c, &atomic.Uint64{})
	m.UseLayoutEffect(c, func() m.Cleanup {
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		return nil
	}, m.OnMount)
	syncTopBarFocus := func() {
		cur := topBarFocusSeq.Load()
		if topBarFocused.Load() || cur != lastTopBarSeqRef.Current.Load() {
			lastTopBarSeqRef.Current.Store(cur)
			sideFocusedRef.Current.Store(false)
			inspFocusedRef.Current.Store(false)
			centerFocusedRef.Current.Store(false)
			askDockFocusedRef.Current.Store(false)
			inspDockedScrollFocusedRef.Current.Store(false)
			sideFocusedIDRef.Current = ""
			inspFocusedIDRef.Current = ""
			askFocusedIDRef.Current = ""
			centerFocusedIDRef.Current = ""
		}
	}
	markChatPaneFocus := func() {
		topBarFocused.Store(false)
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
	}
	prevShowSideFocusRef := m.UseRef(c, p.showSide)
	prevShowRightFocusRef := m.UseRef(c, p.showRight)
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		wasSide := prevShowSideFocusRef.Current
		prevShowSideFocusRef.Current = p.showSide
		wasRight := prevShowRightFocusRef.Current
		prevShowRightFocusRef.Current = p.showRight
		var collapsedFocused bool
		if wasSide && !p.showSide {
			if sideFocusedRef.Current.Swap(false) {
				collapsedFocused = true
			}
		}
		if wasRight && !p.showRight {
			if inspFocusedRef.Current.Swap(false) {
				collapsedFocused = true
			}
		}
		if anyChatModalOpen || uiModalOpen {
			sideFocusedRef.Current.Store(false)
			inspFocusedRef.Current.Store(false)
			centerFocusedRef.Current.Store(false)
			askDockFocusedRef.Current.Store(false)
			sideFocusedIDRef.Current = ""
			inspFocusedIDRef.Current = ""
			centerFocusedIDRef.Current = ""
			askFocusedIDRef.Current = ""
		}
		if collapsedFocused && !anyChatModalOpen && !anyUIModalOpen() {
			focusPrimaryInput()
		}
		return nil
	}, p.showSide, p.showRight, anyChatModalOpen, uiModalOpen)

	// Cancel in-flight model picker, subagent tail, and checkpoint restore responses when chatComp unmounts.
	m.UseEffect(c, func() m.Cleanup {
		return func() {
			mountedChatRef.Current.Store(false)
			chatOpenQMounted.Store(false)
			modelSeqRef.Current.Add(1)
			modelGuardSeqRef.Current.Add(1)
			tailSeqRef.Current.Add(1)
			restoreSeqRef.Current.Add(1)
			pauseReqSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	// Tick once per second only while a live approval deadline or visible wait-until countdown is active.
	_, bumpDeadlineTick := m.UseUpdater(c, uint64(0))
	hasLiveDeadline := false
	if len(active.Approvals) > 0 && active.Approvals[0] != nil {
		if dl := active.Approvals[0].GetDeadline(); dl != nil && dl.IsValid() && !dl.AsTime().IsZero() && time.Until(dl.AsTime()) > 0 {
			hasLiveDeadline = true
		}
	}
	if !hasLiveDeadline && (p.showRight || p.narrowModal == "inspector") && inspTab == "tasks" {
		if wait := active.Control.GetWait(); wait != nil {
			if until := wait.GetUntil(); until != nil && until.IsValid() && !until.AsTime().IsZero() && time.Until(until.AsTime()) > 0 {
				hasLiveDeadline = true
			}
		}
	}
	deadlineInterval := time.Duration(0)
	if hasLiveDeadline {
		deadlineInterval = time.Second
	}
	m.UseInterval(c, deadlineInterval, func() {
		bumpDeadlineTick(func(n uint64) uint64 { return n + 1 })
	})

	setBottomState := func(v bool) {
		atBottomRef.Current = v
		setAtBottom(v)
	}

	scrollTranscriptEnd := func() {
		centeredItemRef.Current = -1
		lastEndItemRef.Current = -1
		setBottomState(true)
		if vpRef.Current != nil && vpRef.Current.ScrollToEnd != nil {
			vpRef.Current.ScrollToEnd()
		}
	}

	selectInspTab := func(tab string) {
		setInspTab(tab)
		if p.onInspTabChange != nil {
			p.onInspTabChange(tab)
		}
	}

	// Sync inspector tab whenever initialInspTab prop or navigation sequence changes.
	m.UseEffect(c, func() m.Cleanup {
		if p.initialInspTab != "" && (p.initialInspTab != lastInitInspRef.Current || p.inspTabSeq != lastInspSeqRef.Current) {
			lastInitInspRef.Current = p.initialInspTab
			lastInspSeqRef.Current = p.inspTabSeq
			setInspTab(p.initialInspTab)
		}
		return nil
	}, p.initialInspTab, p.inspTabSeq)

	// Index known slash commands for argument requirement and argument mode metadata.
	slashMetaMap := m.UseMemo(c, func() map[string]slashCmdMeta {
		out := make(map[string]slashCmdMeta, len(slashCmds)*2)
		for _, cmd := range slashCmds {
			if cmd == nil || cmd.GetName() == "" {
				continue
			}
			meta := slashCmdMeta{
				needsArg: cmd.GetArgumentRequired(),
				takesArg: strings.TrimSpace(cmd.GetArgumentMode()) != "",
			}
			out[strings.ToLower(cmd.GetName())] = meta
			for _, al := range cmd.GetAliases() {
				if al != "" {
					out[strings.ToLower(al)] = meta
				}
			}
		}
		return out
	}, slashCmds)

	updateDraft := func(next string) {
		pendingSetCaretRef.Current = -1
		prevLen := len(draftRef.Current)
		if draftsRef.Current == nil {
			draftsRef.Current = map[string]string{}
		}
		draftsRef.Current[active.ID] = next
		draftRef.Current = next
		nextCaret := caretByteRef.Current
		if pendingCaretRef.Current >= 0 {
			nextCaret = clampRuneStart(next, pendingCaretRef.Current)
			pendingCaretRef.Current = -1
			caretByteRef.Current = nextCaret
			setCaretByte(nextCaret)
		} else if caretByteRef.Current >= prevLen || caretByteRef.Current > len(next) {
			nextCaret = len(next)
			caretByteRef.Current = nextCaret
			setCaretByte(nextCaret)
		} else if delta := len(next) - prevLen; delta > 0 {
			nextCaret = clampRuneStart(next, caretByteRef.Current+delta)
			caretByteRef.Current = nextCaret
			setCaretByte(nextCaret)
		} else {
			clamped := clampRuneStart(next, nextCaret)
			if clamped != nextCaret {
				nextCaret = clamped
				caretByteRef.Current = nextCaret
				setCaretByte(nextCaret)
			}
		}
		nextCaret = clampRuneStart(next, nextCaret)
		if acDismissedRef.Current != "" && next[:nextCaret] != acDismissedRef.Current {
			acDismissedRef.Current = ""
		}
		setDraft(next)
	}

	composerEpoch, bumpComposerEpoch := m.UseUpdater(c, uint64(0))
	scheduleComposerCaret := func(next string, pos int) {
		pos = clampRuneStart(next, pos)
		if next == committedDraftRef.Current {
			pendingSetCaretRef.Current = -1
			if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
				composerRef.Current.SetCaret(pos)
			}
			return
		}
		pendingSetCaretRef.Current = pos
	}

	// Apply deferred programmatic caret moves after TextArea has committed the new draft buffer.
	m.UseLayoutEffect(c, func() m.Cleanup {
		committedDraftRef.Current = draft
		if pos := pendingSetCaretRef.Current; pos >= 0 {
			pendingSetCaretRef.Current = -1
			if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
				composerRef.Current.SetCaret(clampRuneStart(draft, pos))
			}
		}
		return nil
	}, draft, composerEpoch)

	// Restore composer caret to end of any lifted unsent draft on remount after a view switch.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if initDraft != "" {
			scheduleComposerCaret(initDraft, len(initDraft))
		}
		return nil
	}, m.OnMount)

	setDraftWithCaret := func(next string, nextCaret int) {
		nextCaret = clampRuneStart(next, nextCaret)
		pendingCaretRef.Current = nextCaret
		updateDraft(next)
		scheduleComposerCaret(next, nextCaret)
	}

	// Preserve unsent drafts across automatic session creation and compaction continuations,
	// swapping to per-session saved drafts on manual switches (sidebar, palette, fork) and clearing on Ctrl+N.
	m.UseEffect(c, func() m.Cleanup {
		newBumped := active.NewSessionRev != lastNewRevRef.Current
		manualSwitched := active.ManualSwitchSeq != lastManualSwitchSeqRef.Current
		prevSessID := lastSessRef.Current
		sessChanged := active.ID != prevSessID
		profileChanged := link.ProfileSwitchSeq != lastProfileSwitchSeqRef.Current
		lastProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
		lastNewRevRef.Current = active.NewSessionRev
		lastManualSwitchSeqRef.Current = active.ManualSwitchSeq
		lastSessRef.Current = active.ID
		if !newBumped && !sessChanged && !profileChanged {
			return nil
		}
		vpRangeRef.Current = chatVPRange{}
		firstVisRef.Current = 0
		scrollOffsetRef.Current = 0
		centeredItemRef.Current = -1
		lastEndItemRef.Current = -1
		pendingCaretRef.Current = -1
		pendingSetCaretRef.Current = -1
		setBottomState(true)
		setExpandedTools(map[string]bool{})
		setExpandedReas(map[string]bool{})
		bumpExpandedRev(func(n uint64) uint64 { return n + 1 })
		clearAc()
		setAcDismissed("")
		setRenameID("")
		setRenameDraft("")
		setRenameInitialTitle("")
		setRenameCancelFocused(false)
		closeModelPicker()
		modelGuardSeqRef.Current.Add(1)
		setMgScrollFocused(false)
		updateModelGuard(func(*chatModelGuardConfirm) *chatModelGuardConfirm { return nil })
		updateDenyDraft(func(denyReasonDraft) denyReasonDraft { return denyReasonDraft{} })
		updateQDraft(func(questionInputDraft) questionInputDraft { return questionInputDraft{} })
		setConfirmRestoreHash("")
		setConfirmRestoreShort("")
		setConfirmRestoreReason("")
		restoreSeqRef.Current.Add(1)
		setRestoringHash("")
		subagentSeqRef.Current.Add(1)
		pauseReqSeqRef.Current.Add(1)
		subagentsPausedConfirmedRef.Current.Store(false)
		setSubagentsPaused(false)
		setSteerSubID("")
		setSteerSubText("")
		setSteerInputFocused(false)
		updateFocusedWidgetKey(func(string) string { return "" })
		pendingWidgetFocusRef.Current = ""
		tailSeqRef.Current.Add(1)
		tailSubIDRef.Current = ""
		setTail(tailModalState{})
		setTailFocusBtn("")
		if draftsRef.Current == nil {
			draftsRef.Current = map[string]string{}
		}
		if profileChanged {
			modelSeqRef.Current.Add(1)
			knownProvidersRef.Current.Store(nil)
			setModelList(nil)
			setModelErr("")
			setModelLoading(false)
			clear(draftsRef.Current)
			setSessQuery("")
			searchSeqRef.Current.Add(1)
			setSearchHits(nil)
			draftRef.Current = ""
			caretByteRef.Current = 0
			setCaretByte(0)
			setDraft("")
			pendingSetCaretRef.Current = 0
			bumpComposerEpoch(func(n uint64) uint64 { return n + 1 })
			return nil
		}
		prevDraft := draftRef.Current
		draftsRef.Current[prevSessID] = prevDraft
		if newBumped {
			delete(draftsRef.Current, "")
			draftRef.Current = ""
			caretByteRef.Current = 0
			setCaretByte(0)
			setDraft("")
			pendingSetCaretRef.Current = 0
			bumpComposerEpoch(func(n uint64) uint64 { return n + 1 })
			focusComposer()
			return nil
		}
		if active.ID == "" {
			next := draftsRef.Current[""]
			draftRef.Current = next
			caretByteRef.Current = len(next)
			setCaretByte(len(next))
			setDraft(next)
			pendingSetCaretRef.Current = clampRuneStart(next, len(next))
			bumpComposerEpoch(func(n uint64) uint64 { return n + 1 })
			return nil
		}
		saved := draftsRef.Current[active.ID]
		next := saved
		if !manualSwitched && saved == "" && prevDraft != "" {
			next = prevDraft
			draftsRef.Current[active.ID] = next
			delete(draftsRef.Current, prevSessID)
		}
		draftRef.Current = next
		caretByteRef.Current = len(next)
		setCaretByte(len(next))
		setDraft(next)
		if manualSwitched || next != prevDraft {
			pendingSetCaretRef.Current = clampRuneStart(next, len(next))
			bumpComposerEpoch(func(n uint64) uint64 { return n + 1 })
		} else {
			scheduleComposerCaret(next, len(next))
		}
		return nil
	}, active.ID, active.NewSessionRev, active.ManualSwitchSeq, link.ProfileSwitchSeq)

	// Restore prompt text returned by rewind or undo into the composer.
	m.UseEffect(c, func() m.Cleanup {
		if active.TakenSeq != 0 && active.TakenSeq != lastTakenSeqRef.Current {
			lastTakenSeqRef.Current = active.TakenSeq
			if prompt := strings.TrimSpace(active.TakenPrompt); prompt != "" {
				setDraftWithCaret(prompt, len(prompt))
				focusComposer()
			}
		}
		return nil
	}, active.TakenSeq, active.TakenPrompt)

	// Report viewport dimensions to the active session whenever the session, connection, or window size changes.
	m.UseEffect(c, func() m.Cleanup {
		if active.ID != "" && win.W > 0 && win.H > 0 {
			p.app.ResizeSession(win.W, win.H)
		}
		return nil
	}, active.ID, win.W, win.H, link.Revision, link.ProfileSwitchSeq, link.SwitchRollbackSeq)

	// Reset question input and multi-select choices whenever the active question changes.
	topApprovalID := ""
	topApprovalFocusID := ""
	if len(active.Approvals) > 0 && active.Approvals[0] != nil {
		ap := active.Approvals[0]
		topApprovalID = ap.GetId()
		for ci, ch := range ap.GetChoices() {
			if ch == nil {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(ch.GetValue())) {
			case "once":
				topApprovalFocusID = fmt.Sprintf("ap-ch-%d-once", ci)
			case "session":
				topApprovalFocusID = fmt.Sprintf("ap-ch-%d-sess", ci)
			case "always":
				topApprovalFocusID = fmt.Sprintf("ap-ch-%d-always", ci)
			case "deny":
				topApprovalFocusID = fmt.Sprintf("ap-ch-%d-deny", ci)
			}
			if topApprovalFocusID != "" {
				break
			}
		}
		if topApprovalFocusID == "" {
			if ap.GetSmartDenied() {
				topApprovalFocusID = "ap-deny"
			} else {
				topApprovalFocusID = "ap-once"
			}
		}
	}
	curQuestionKey := ""
	curQuestionClosedFocusID := ""
	curQuestionNeedsFooter := false
	if active.Questions != nil {
		answered := active.Questions.GetAnswers()
		for _, q := range active.Questions.GetQuestions() {
			if q == nil {
				continue
			}
			if _, ok := answered[q.GetId()]; !ok {
				curQuestionKey = active.ID + ":" + active.Questions.GetId() + ":" + q.GetId()
				if q.GetClosed() {
					if len(q.GetChoices()) > 0 {
						curQuestionClosedFocusID = "qch-0"
						curQuestionNeedsFooter = q.GetMultiSelect()
					} else {
						curQuestionClosedFocusID = "q-dismiss"
					}
				} else {
					curQuestionNeedsFooter = true
				}
				break
			}
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		updateQDraft(func(questionInputDraft) questionInputDraft {
			return questionInputDraft{key: curQuestionKey}
		})
		return nil
	}, curQuestionKey)
	prevQuestionKeyRef := m.UseRef(c, curQuestionKey)
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		prev := prevQuestionKeyRef.Current
		prevQuestionKeyRef.Current = curQuestionKey
		if prev != "" && curQuestionKey == "" && topApprovalID == "" && !anyChatModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			if askDockFocusedRef.Current.Swap(false) && !sideFocusedRef.Current.Load() && !inspFocusedRef.Current.Load() {
				appHandle.SetFocus("chat-composer")
			}
		}
		return nil
	}, curQuestionKey, topApprovalID)

	// Reset denial reason whenever the front pending approval changes.
	m.UseLayoutEffect(c, func() m.Cleanup {
		updateDenyDraft(func(denyReasonDraft) denyReasonDraft {
			return denyReasonDraft{id: topApprovalID}
		})
		return nil
	}, topApprovalID)

	// Load live slash command and @-reference completions on composer draft or caret changes.
	m.UseEffect(c, func() m.Cleanup {
		effCaret := clampRuneStart(draft, caretByte)
		prefix := draft[:effCaret]
		if acDismissedRef.Current != "" && prefix != acDismissedRef.Current {
			acDismissedRef.Current = ""
		}
		kind, query, tokStart := detectCompletionQuery(prefix)
		if kind == "" || prefix == acDismissedRef.Current || p.app.Client() == nil {
			clearAc()
			return nil
		}
		reqSwitchSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || reqSwitchSeq != link.ProfileSwitchSeq {
			acSeqRef.Current.Add(1)
			return nil
		}
		seq := acSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 5*time.Second)
		go func() {
			defer cancel()
			// Respond immediately for bare '/' or '@'; debounce longer input slightly.
			if len(query) > 1 {
				timer := time.NewTimer(45 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			if ctx.Err() != nil || acSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			switch kind {
			case "slash":
				resp, err := p.app.CompleteSlash(ctx, query)
				if ctx.Err() != nil || acSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				var mapped []acItem
				from := 0
				if err == nil && resp != nil {
					from = int(resp.GetFrom())
					for i, o := range resp.GetOffers() {
						if o == nil {
							continue
						}
						ins := o.GetText()
						lbl := oneLine(state.CleanText(cmp.Or(o.GetShown(), ins)), 0)
						if lbl == "" {
							continue
						}
						var meta slashCmdMeta
						if ins != "" {
							replaced := computeCompletedText(query, "slash", from, ins)
							meta = lookupSlashCommandMeta(replaced, slashMetaMap)
						}
						mapped = append(mapped, acItem{
							Key:      fmt.Sprintf("sl-%d-%s", i, cmp.Or(ins, lbl)),
							Insert:   ins,
							Label:    lbl,
							Detail:   oneLine(state.CleanText(o.GetAbout()), 0),
							Badge:    oneLine(state.CleanText(o.GetGroup()), 0),
							NeedsArg: meta.needsArg,
							TakesArg: meta.takesArg,
						})
					}
				} else if err != nil && !strings.ContainsAny(query, " \t") {
					pfx := strings.ToLower(strings.TrimPrefix(query, "/"))
					for i, cmd := range slashCmds {
						if cmd == nil || cmd.GetName() == "" {
							continue
						}
						name := cmd.GetName()
						if pfx != "" && !strings.Contains(strings.ToLower(name), pfx) {
							continue
						}
						lbl := "/" + name
						if u := oneLine(state.CleanText(cmd.GetUsage()), 0); u != "" {
							lbl += " " + u
						}
						mapped = append(mapped, acItem{
							Key:      fmt.Sprintf("sl-fb-%d-%s", i, name),
							Insert:   "/" + name,
							Label:    lbl,
							Detail:   oneLine(state.CleanText(cmd.GetHelp()), 0),
							Badge:    oneLine(state.CleanText(cmd.GetGroup()), 0),
							NeedsArg: cmd.GetArgumentRequired(),
							TakesArg: strings.TrimSpace(cmd.GetArgumentMode()) != "",
						})
					}
				}
				nextAc := acResult{
					kind:      "slash",
					from:      from,
					items:     mapped,
					forPrefix: prefix,
					idx:       firstSelectableAcIdx(mapped),
				}
				updateAc(func(cur acResult) acResult {
					if !mountedChatRef.Current.Load() || ctx.Err() != nil || acSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return nextAc
				})

			case "ref":
				resp, err := p.app.CompleteReference(ctx, query)
				if ctx.Err() != nil || acSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				var mapped []acItem
				if err == nil && resp != nil {
					for i, o := range resp.GetOffers() {
						if o == nil {
							continue
						}
						ins := o.GetText()
						lbl := oneLine(state.CleanText(cmp.Or(o.GetDisplay(), ins)), 0)
						if lbl == "" {
							continue
						}
						det := oneLine(state.CleanText(o.GetMeta()), 0)
						if det == "" && strings.HasSuffix(lbl, "/") {
							det = "directory"
						}
						mapped = append(mapped, acItem{
							Key:    fmt.Sprintf("rf-%d-%s", i, cmp.Or(ins, lbl)),
							Insert: ins,
							Label:  lbl,
							Detail: det,
						})
					}
				}
				nextAc := acResult{
					kind:      "ref",
					from:      tokStart,
					items:     mapped,
					forPrefix: prefix,
					idx:       firstSelectableAcIdx(mapped),
				}
				updateAc(func(cur acResult) acResult {
					if !mountedChatRef.Current.Load() || ctx.Err() != nil || acSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return nextAc
				})
			}
		}()
		return cancel
	}, draft, caretByte, acDismissSeq, active.ID, link.Revision, link.ProfileSwitchSeq, link.SwitchRollbackSeq, slashMetaMap)

	// Search sessions on the server when the sidebar search query is non-empty.
	lastSearchLinkRevRef := m.UseRef(c, link.Revision)
	m.UseEffect(c, func() m.Cleanup {
		revChanged := link.Revision != lastSearchLinkRevRef.Current
		lastSearchLinkRevRef.Current = link.Revision
		q := strings.TrimSpace(sessQuery)
		if q == "" || p.app.Client() == nil {
			searchSeqRef.Current.Add(1)
			setSearchHits(nil)
			return nil
		}
		if revChanged {
			setSearchHits(nil)
		}
		reqSwitchSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || reqSwitchSeq != link.ProfileSwitchSeq {
			searchSeqRef.Current.Add(1)
			return nil
		}
		seq := searchSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 6*time.Second)
		go func() {
			defer cancel()
			timer := time.NewTimer(90 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if ctx.Err() != nil || searchSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			hits, err := p.app.SearchSessions(ctx, q)
			if ctx.Err() != nil || searchSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			if err != nil {
				updateSearchHits(func(cur []*sessionsv1.Hit) []*sessionsv1.Hit {
					if !mountedChatRef.Current.Load() || ctx.Err() != nil || searchSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return nil
				})
				return
			}
			updateSearchHits(func(cur []*sessionsv1.Hit) []*sessionsv1.Hit {
				if !mountedChatRef.Current.Load() || ctx.Err() != nil || searchSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return cur
				}
				return hits
			})
		}()
		return cancel
	}, sessQuery, link.Revision, link.ProfileSwitchSeq, link.SwitchRollbackSeq)

	// Load checkpoints on session, entry-count, turn-boundary, tab-open, reload, or reconnect changes.
	m.UseEffect(c, func() m.Cleanup {
		if active.ID != lastCpSessRef.Current || link.ProfileSwitchSeq != lastCpProfileSwitchSeqRef.Current {
			lastCpSessRef.Current = active.ID
			lastCpProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
			setCheckpoints(nil)
		}
		cli := p.app.Client()
		if cli == nil || active.ID == "" {
			cpSeqRef.Current.Add(1)
			setCheckpoints(nil)
			return nil
		}
		reqSwitchSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || reqSwitchSeq != link.ProfileSwitchSeq {
			cpSeqRef.Current.Add(1)
			return nil
		}
		sid := active.ID
		seq := cpSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
		go func() {
			defer cancel()
			if ctx.Err() != nil || cpSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			resp, err := checkpointsv1connect.NewCheckpointServiceClient(cli.Conn()).List(ctx, &checkpointsv1.ListRequest{
				SessionId: sid,
			})
			if ctx.Err() != nil || cpSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			if err == nil && resp != nil {
				cps := resp.GetCheckpoints()
				updateCheckpoints(func(cur []*checkpointsv1.Checkpoint) []*checkpointsv1.Checkpoint {
					if !mountedChatRef.Current.Load() || ctx.Err() != nil || cpSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return cps
				})
			}
		}()
		return cancel
	}, active.ID, len(active.Entries), active.Busy, inspTab == "snaps", cpReloadSeq, link.Revision, link.ProfileSwitchSeq, link.SwitchRollbackSeq)

	// Fetch PromptService.Size summary when active session, directory, profile, or connection changes.
	promptDir := ""
	if active.State != nil {
		promptDir = active.State.GetDirectory()
	}
	m.UseEffect(c, func() m.Cleanup {
		dir := promptDir
		if dir == "" {
			dir, _ = os.Getwd()
		}
		if dir != lastPromptDirRef.Current || link.Profile != lastPromptProfileRef.Current || link.Revision != lastPromptRevRef.Current || link.ProfileSwitchSeq != lastPromptProfileSwitchSeqRef.Current {
			lastPromptDirRef.Current = dir
			lastPromptProfileRef.Current = link.Profile
			lastPromptRevRef.Current = link.Revision
			lastPromptProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
			setPromptSize(nil)
		}
		cli := p.app.Client()
		if cli == nil {
			promptSeqRef.Current.Add(1)
			setPromptSize(nil)
			return nil
		}
		reqSwitchSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || reqSwitchSeq != link.ProfileSwitchSeq {
			promptSeqRef.Current.Add(1)
			return nil
		}
		seq := promptSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
		go func() {
			defer cancel()
			if ctx.Err() != nil || promptSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			resp, err := promptv1connect.NewPromptServiceClient(cli.Conn()).Size(ctx, &promptv1.SizeRequest{
				Directory: dir,
				Platform:  icebath.KindTUI,
			})
			if ctx.Err() != nil || promptSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			if err == nil && resp != nil {
				updatePromptSize(func(cur *promptv1.SizeResponse) *promptv1.SizeResponse {
					if !mountedChatRef.Current.Load() || ctx.Err() != nil || promptSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return resp
				})
			}
		}()
		return cancel
	}, active.ID, promptDir, link.Profile, link.Revision, link.ProfileSwitchSeq, link.SwitchRollbackSeq)

	// Fetch subagent pause state on session, subagent count, turn-boundary, pause toggle, tasks tab, or reconnect changes.
	m.UseEffect(c, func() m.Cleanup {
		cli := p.app.Client()
		if cli == nil || active.ID == "" {
			subagentSeqRef.Current.Add(1)
			subagentsPausedConfirmedRef.Current.Store(false)
			setSubagentsPaused(false)
			return nil
		}
		reqSwitchSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || reqSwitchSeq != link.ProfileSwitchSeq {
			subagentSeqRef.Current.Add(1)
			return nil
		}
		sid := active.ID
		seq := subagentSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 8*time.Second)
		go func() {
			defer cancel()
			if ctx.Err() != nil || subagentSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Subagents(ctx, &agentv1.SubagentsRequest{
				SessionId: sid,
			})
			if ctx.Err() != nil || subagentSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			if err == nil && resp != nil {
				paused := resp.GetPaused()
				updateSubagentsPaused(func(cur bool) bool {
					if !mountedChatRef.Current.Load() || ctx.Err() != nil || subagentSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					subagentsPausedConfirmedRef.Current.Store(paused)
					return paused
				})
			}
		}()
		return cancel
	}, active.ID, len(active.Subagents), active.Busy, active.SubagentRev, inspTab == "tasks", link.Revision, link.ProfileSwitchSeq, link.SwitchRollbackSeq)

	openModelPicker := func() {
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || tokSeq != reqSwitchSeq {
			if modelDialogOpenRef.Current && p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
				modelSeqRef.Current.Add(1)
				setModelLoading(false)
				setModelErr("Model refresh interrupted by a profile switch. Try again.")
			}
			return
		}
		curModel, curProvider, _, _ := effectiveChatConfig(active)
		modelDialogOpenRef.Current = true
		setModelDialogOpen(true)
		setModelFilter("")
		emptyFilter := ""
		modelFilterRef.Current.Store(&emptyFilter)
		modelUserMovedRef.Current.Store(false)
		setModelFilterFocused(true)
		setModelClearFocused(false)
		setModelEffortFocused(false)
		setModelManageFocused(false)
		setModelErrScrollFocused(false)
		setModelEmptyScrollFocused(false)
		setModelSelIdx(findActiveModelIdx(modelList, curModel, curProvider))
		setModelErr("")
		cli := p.app.Client()
		if cli == nil {
			modelSeqRef.Current.Add(1)
			setModelLoading(false)
			setModelErr("Not connected to server.")
			return
		}
		if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
			modelSeqRef.Current.Add(1)
			setModelLoading(false)
			if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
				setModelErr("Model refresh interrupted by a profile switch. Try again.")
			}
			return
		}
		setModelLoading(true)
		seq := modelSeqRef.Current.Add(1)
		go func() {
			committed := false
			defer func() {
				if !committed && modelSeqRef.Current.Load() == seq && p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
					updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
						if !mountedChatRef.Current.Load() || modelSeqRef.Current.Load() != seq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
							return cur
						}
						cur.loading = false
						cur.err = "Model refresh interrupted by a profile switch. Try again."
						return cur
					})
				}
			}()
			if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			provSvc := providerv1connect.NewProviderServiceClient(cli.Conn())
			agentSvc := agentv1connect.NewAgentServiceClient(cli.Conn())

			var (
				resp      *providerv1.ListResponse
				listErr   error
				aliasResp *agentv1.AliasesResponse
				initialWG sync.WaitGroup
			)
			initialWG.Add(2)
			go func() {
				defer initialWG.Done()
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				resp, listErr = provSvc.List(ctx, &providerv1.ListRequest{})
			}()
			go func() {
				defer initialWG.Done()
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				if ar, aerr := agentSvc.Aliases(ctx, &agentv1.AliasesRequest{}); aerr == nil {
					aliasResp = ar
				}
			}()
			initialWG.Wait()

			if modelSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			if listErr != nil {
				committed = true
				errMsg := state.CleanCLIGuidance(state.ErrorMessage(listErr))
				updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
					if !mountedChatRef.Current.Load() || modelSeqRef.Current.Load() != seq {
						return cur
					}
					if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
							cur.loading = false
							cur.err = "Model refresh interrupted by a profile switch. Try again."
						}
						return cur
					}
					cur.loading = false
					cur.err = errMsg
					return cur
				})
				return
			}
			if resp == nil {
				committed = true
				updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
					if !mountedChatRef.Current.Load() || modelSeqRef.Current.Load() != seq {
						return cur
					}
					if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
							cur.loading = false
							cur.err = "Model refresh interrupted by a profile switch. Try again."
						}
						return cur
					}
					cur.loading = false
					cur.err = "Empty provider response."
					return cur
				})
				return
			}

			var readyProvs []*providerv1.Provider
			provSet := make(map[string]struct{}, len(resp.GetProviders()))
			for _, pr := range resp.GetProviders() {
				if pr == nil {
					continue
				}
				if pKey := strings.ToLower(strings.TrimSpace(pr.GetName())); pKey != "" {
					provSet[pKey] = struct{}{}
				}
				if !pr.GetReady() || pr.GetDisabled() || pr.GetHidden() {
					continue
				}
				readyProvs = append(readyProvs, pr)
			}

			perProv := make([][]string, len(readyProvs))
			var fetchAborted atomic.Bool
			var fetchWG sync.WaitGroup
			for i, pr := range readyProvs {
				if len(pr.GetModels()) > 0 {
					perProv[i] = pr.GetModels()
					continue
				}
				idx := i
				prov := pr
				fetchWG.Add(1)
				go func() {
					defer fetchWG.Done()
					if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						fetchAborted.Store(true)
						return
					}
					mResp, mErr := provSvc.Models(ctx, &providerv1.ModelsRequest{
						Provider: prov.GetName(),
						Cached:   true,
					})
					if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						fetchAborted.Store(true)
						return
					}
					if mErr == nil && mResp != nil && len(mResp.GetModels()) > 0 {
						perProv[idx] = mResp.GetModels()
						return
					}
					if def := strings.TrimSpace(prov.GetDefaultModel()); def != "" {
						perProv[idx] = []string{def}
					}
				}()
			}
			fetchWG.Wait()

			if fetchAborted.Load() || modelSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}

			var out []modelEntry
			for i, pr := range readyProvs {
				pName := pr.GetName()
				pTitle := cmp.Or(pr.GetDisplayName(), pName)
				for _, mid := range perProv[i] {
					if mid == "" {
						continue
					}
					out = append(out, modelEntry{
						Key:           pName + "/" + mid,
						Provider:      pName,
						ProviderTitle: pTitle,
						Model:         mid,
						Search:        mid + " " + pTitle + " " + pName,
					})
				}
			}
			for _, al := range aliasResp.GetAliases() {
				if al == nil || strings.TrimSpace(al.GetName()) == "" {
					continue
				}
				name := strings.TrimSpace(al.GetName())
				alProv := state.CleanText(al.GetProvider())
				alModel := state.CleanText(al.GetModel())
				direct := strings.TrimSpace(al.GetBaseUrl()) != "" || strings.TrimSpace(al.GetKeyEnv()) != "" || al.GetHasApiKey()
				target := alModel
				if alProv != "" && target != "" {
					target = alProv + "/" + target
				}
				subtitle := "Alias"
				if target != "" {
					subtitle = "Alias · " + target
				}
				out = append(out, modelEntry{
					Key:            "alias:" + name,
					Provider:       "",
					ProviderTitle:  subtitle,
					Model:          name,
					TargetProvider: alProv,
					TargetModel:    alModel,
					IsAlias:        true,
					DirectEndpoint: direct,
					Search:         name + " alias " + target,
				})
			}
			if modelSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			committed = true
			updateModelLoad(func(cur modelPickerLoadState) modelPickerLoadState {
				if !mountedChatRef.Current.Load() || modelSeqRef.Current.Load() != seq {
					return cur
				}
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
						cur.loading = false
						cur.err = "Model refresh interrupted by a profile switch. Try again."
					}
					return cur
				}
				knownProvidersRef.Current.Store(&provSet)
				cur.list = out
				cur.loading = false
				cur.err = ""
				return cur
			})
			updateModelSelIdx(func(cur int) int {
				if !mountedChatRef.Current.Load() || modelSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return cur
				}
				curFilter := ""
				if fp := modelFilterRef.Current.Load(); fp != nil {
					curFilter = *fp
				}
				if !modelUserMovedRef.Current.Load() && curFilter == "" {
					return findActiveModelIdx(out, curModel, curProvider)
				}
				return cur
			})
		}()
	}

	// Clear cached model picker entries whenever the server connection or active profile changes,
	// reloading live models if the picker is open and connected or closing it when disconnected.
	lastModelProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	m.UseEffect(c, func() m.Cleanup {
		if link.Revision == lastModelLinkRevRef.Current && link.Profile == lastModelProfileRef.Current && link.ProfileSwitchSeq == lastModelProfileSwitchSeqRef.Current {
			return nil
		}
		lastModelLinkRevRef.Current = link.Revision
		lastModelProfileRef.Current = link.Profile
		lastModelProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
		modelSeqRef.Current.Add(1)
		modelGuardSeqRef.Current.Add(1)
		knownProvidersRef.Current.Store(nil)
		setMgScrollFocused(false)
		updateModelGuard(func(*chatModelGuardConfirm) *chatModelGuardConfirm { return nil })
		setModelList(nil)
		setModelErr("")
		setModelLoading(false)
		if modelDialogOpenRef.Current {
			if link.Phase == state.PhaseConnected && p.app.CheckProfileSeq(link.ProfileSwitchSeq) {
				openModelPicker()
			} else {
				closeModelPicker()
			}
		}
		return nil
	}, link.Revision, link.Profile, link.ProfileSwitchSeq, link.Phase, modelDialogOpen)

	// Dismiss any pending default-model guard prompt if an active session opens or another modal opens.
	// Check live post-commit uiModalCount() inside the passive effect so closeModelPicker()'s
	// same-frame leaveUIModal() has already run and never cancels an in-flight Guard RPC.
	otherChatModal := modelDialogOpen || renameID != "" || confirmRestoreHash != "" || tail.open || p.narrowModal != ""
	m.UseEffect(c, func() m.Cleanup {
		externalShellModal := (modelGuard != nil && uiModalCount() > 1) || (modelGuard == nil && !modelDialogOpen && uiModalCount() > 0)
		if active.ID != "" || otherChatModal || externalShellModal {
			modelGuardSeqRef.Current.Add(1)
			updateModelGuard(func(*chatModelGuardConfirm) *chatModelGuardConfirm { return nil })
		}
		return nil
	}, active.ID, otherChatModal, modelGuard != nil, modelDialogOpen, uiModalOpen, stackedUIModal)

	runRemedy := func(r *agentv1.Remedy) {
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if r == nil || !ok || tokSeq != reqSwitchSeq {
			return
		}
		reqProfile := link.Profile
		if reqProfile == "" {
			if curLink := p.app.Link.Get(); curLink.ProfileSwitchSeq == reqSwitchSeq {
				reqProfile = curLink.Profile
			}
		}
		sid := active.ID
		cli := p.app.Client()
		if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
			return
		}
		switch r.GetKind() {
		case agentv1.RemedyKind_REMEDY_KIND_PICK_MODEL:
			openModelPicker()
		case agentv1.RemedyKind_REMEDY_KIND_OPEN_PROVIDERS,
			agentv1.RemedyKind_REMEDY_KIND_SIGN_IN,
			agentv1.RemedyKind_REMEDY_KIND_CHANGE_KEY,
			agentv1.RemedyKind_REMEDY_KIND_ADD_CREDIT,
			agentv1.RemedyKind_REMEDY_KIND_CHECK_ENDPOINT,
			agentv1.RemedyKind_REMEDY_KIND_ADD_ACCOUNT,
			agentv1.RemedyKind_REMEDY_KIND_CONNECT_PROVIDER:
			if p.openProviders != nil {
				p.openProviders()
			}
		case agentv1.RemedyKind_REMEDY_KIND_RUN_DOCTOR:
			if p.openDoctor != nil {
				p.openDoctor()
			}
		case agentv1.RemedyKind_REMEDY_KIND_NEW_SESSION:
			p.app.NewSession()
			focusComposer()
		case agentv1.RemedyKind_REMEDY_KIND_WAIT_RESET,
			agentv1.RemedyKind_REMEDY_KIND_RETRY_AT,
			agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW:
			focusComposer()
			if cli == nil || sid == "" {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.SendForSeq(reqSwitchSeq, line)
				} else if cli == nil && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Retry", "Not connected to server.")
				}
				return
			}
			now := r.GetKind() == agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW ||
				(r.GetKind() == agentv1.RemedyKind_REMEDY_KIND_RETRY_AT && r.GetAt() != nil && r.GetAt().IsValid() && !time.Now().Before(r.GetAt().AsTime()))
			prov := r.GetProvider()
			go func() {
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).WaitAccount(ctx, &agentv1.WaitAccountRequest{
					SessionId: sid,
					Provider:  prov,
					Now:       now,
					Profile:   reqProfile,
				})
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				if err != nil {
					p.app.Notify("error", "Retry", state.ErrorMessage(err))
					return
				}
				if resp != nil && resp.GetState() != "" {
					p.app.Notify("info", "Retry", "Retry status: "+resp.GetState()+".")
				}
			}()
		case agentv1.RemedyKind_REMEDY_KIND_SWITCH_ACCOUNT:
			focusComposer()
			if cli == nil || sid == "" {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.SendForSeq(reqSwitchSeq, line)
				} else if cli == nil && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Account", "Not connected to server.")
				}
				return
			}
			prov := r.GetProvider()
			acct := r.GetAccount()
			go func() {
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).SetAccount(ctx, &agentv1.SetAccountRequest{
					SessionId: sid,
					Provider:  prov,
					Account:   acct,
					Retry:     true,
					Profile:   reqProfile,
				})
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				if err != nil {
					p.app.Notify("error", "Account", state.ErrorMessage(err))
					return
				}
				if resp != nil {
					if w := state.CleanText(resp.GetWarning()); w != "" {
						p.app.Notify("warning", "Account", w)
					} else if said := state.CleanText(resp.GetSaid()); said != "" {
						p.app.Notify("info", "Account", said)
					}
				}
			}()
		case agentv1.RemedyKind_REMEDY_KIND_ROTATE_SESSION:
			focusComposer()
			if cli == nil || sid == "" {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.SendForSeq(reqSwitchSeq, line)
				} else if cli == nil && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Account", "Not connected to server.")
				}
				return
			}
			prov := r.GetProvider()
			go func() {
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).SetAccount(ctx, &agentv1.SetAccountRequest{
					SessionId:   sid,
					Provider:    prov,
					OnExhausted: "rotate",
					Retry:       true,
					Profile:     reqProfile,
				})
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				if err != nil {
					p.app.Notify("error", "Account", state.ErrorMessage(err))
					return
				}
				if resp != nil {
					if w := state.CleanText(resp.GetWarning()); w != "" {
						p.app.Notify("warning", "Account", w)
					} else if said := state.CleanText(resp.GetSaid()); said != "" {
						p.app.Notify("info", "Account", said)
					}
				}
			}()
		case agentv1.RemedyKind_REMEDY_KIND_ROTATE_ALWAYS:
			focusComposer()
			if cli == nil {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.SendForSeq(reqSwitchSeq, line)
				} else if cli == nil && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Account", "Not connected to server.")
				}
				return
			}
			prov := r.GetProvider()
			go func() {
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				if _, err := providerv1connect.NewProviderServiceClient(cli.Conn()).SetOnExhausted(ctx, &providerv1.SetOnExhaustedRequest{
					Profile:  reqProfile,
					Provider: prov,
					Policy:   "rotate",
				}); err != nil {
					if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						p.app.Notify("error", "Account", state.ErrorMessage(err))
					}
					return
				}
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				if sid != "" {
					if _, err := agentv1connect.NewAgentServiceClient(cli.Conn()).WaitAccount(ctx, &agentv1.WaitAccountRequest{
						SessionId: sid,
						Provider:  prov,
						Now:       true,
						Profile:   reqProfile,
					}); err != nil {
						if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							p.app.Notify("error", "Retry", state.ErrorMessage(err))
						}
						return
					}
				}
				if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("success", "Account", "Enabled account rotation for "+cmp.Or(prov, "provider")+".")
				}
			}()
		default:
			if line := strings.TrimSpace(r.GetLine()); line != "" {
				p.app.SendForSeq(reqSwitchSeq, line)
				focusComposer()
			}
		}
	}

	openRenameSession := func(sid, rawTitle string) {
		if sid == "" || !p.app.CheckProfileSeq(link.ProfileSwitchSeq) {
			return
		}
		setRenameID(sid)
		setRenameCancelFocused(false)
		if isUntitledSession(rawTitle) {
			setRenameInitialTitle("")
			setRenameDraft("")
		} else {
			initial := oneLine(state.CleanText(rawTitle), 0)
			setRenameInitialTitle(initial)
			setRenameDraft(initial)
		}
	}

	openRenameModal := func() {
		if active.ID == "" {
			return
		}
		rawTitle := activeRawTitle(active, sessions)
		openRenameSession(active.ID, rawTitle)
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.openModelSeq != 0 && p.openModelSeq != lastOpenModelSeqRef.Current {
			lastOpenModelSeqRef.Current = p.openModelSeq
			openModelPicker()
		}
		return nil
	}, p.openModelSeq)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.openRenameSeq != 0 && p.openRenameSeq != lastOpenRenameSeqRef.Current {
			lastOpenRenameSeqRef.Current = p.openRenameSeq
			openRenameModal()
		}
		return nil
	}, p.openRenameSeq)

	submitDraft := func(text string) {
		reqSwitchSeq := link.ProfileSwitchSeq
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || !p.app.CheckProfileSeq(reqSwitchSeq) {
			return
		}
		if p.app.Client() == nil {
			p.app.SendForSeq(reqSwitchSeq, trimmed)
			focusComposer()
			return
		}
		if draftsRef.Current != nil {
			delete(draftsRef.Current, active.ID)
		}
		draftRef.Current = ""
		pendingCaretRef.Current = -1
		caretByteRef.Current = 0
		setCaretByte(0)
		clearAc()
		setAcDismissed("")
		setDraft("")
		pendingSetCaretRef.Current = 0
		bumpComposerEpoch(func(n uint64) uint64 { return n + 1 })
		scrollTranscriptEnd()
		p.app.SendForSeq(reqSwitchSeq, trimmed)
		focusComposer()
	}

	currentCaretPos := func() int {
		curDraft := draftRef.Current
		pos := caretByteRef.Current
		if curDraft == committedDraftRef.Current && composerRef.Current != nil && composerRef.Current.Caret != nil {
			pos = composerRef.Current.Caret().ByteOffset
		}
		return clampRuneStart(curDraft, pos)
	}

	acceptCompletion := func(item acItem, refocus bool) {
		if item.Insert == "" {
			return
		}
		curDraft := draftRef.Current
		caretPos := currentCaretPos()
		prefix := curDraft[:caretPos]
		endByte := caretPos
		for endByte < len(curDraft) {
			r, size := utf8.DecodeRuneInString(curDraft[endByte:])
			if unicode.IsSpace(r) {
				break
			}
			endByte += size
		}
		suffix := curDraft[endByte:]
		startByte := resolveCompletionStartByte(prefix, ac.kind, ac.from)
		replacedPrefix := prefix[:startByte] + item.Insert
		hasColonOrSlash := strings.HasSuffix(replacedPrefix, ":") || strings.HasSuffix(replacedPrefix, "/")
		wantArgPopup := ac.kind == "slash" && (item.NeedsArg || item.TakesArg)
		keepOpen := hasColonOrSlash || wantArgPopup
		ins := item.Insert
		nextPrefix := replacedPrefix
		if !hasColonOrSlash && !strings.HasSuffix(nextPrefix, " ") && !strings.HasPrefix(suffix, " ") {
			ins += " "
			nextPrefix += " "
		}
		if keepOpen {
			setAcDismissed("")
		} else {
			setAcDismissed(nextPrefix)
		}
		clearAc()
		nextCaret := startByte + len(ins)
		if curDraft == committedDraftRef.Current && composerRef.Current != nil && composerRef.Current.ReplaceRange != nil {
			pendingCaretRef.Current = nextCaret
			composerRef.Current.ReplaceRange(startByte, endByte, ins)
			if pendingCaretRef.Current >= 0 {
				pendingCaretRef.Current = -1
				caretByteRef.Current = nextCaret
				setCaretByte(nextCaret)
			}
		} else {
			setDraftWithCaret(prefix[:startByte]+ins+suffix, nextCaret)
		}
		if refocus {
			focusComposer()
		}
	}

	// Flatten historical session entries and sides once per structural update so live draft token
	// streaming never rescans or re-splits the entire conversation history.
	baseItems := m.UseMemo(c, func() []chatItem {
		var out []chatItem
		for i, entry := range active.Entries {
			if entry.Answered {
				continue
			}
			if entry.Notice != "" {
				txt := state.CleanText(entry.Notice)
				out = append(out, splitNoticeItems(fmt.Sprintf("n-%d", i), txt)...)
				continue
			}
			if entry.Posted != nil {
				out = append(out, chatItem{
					Key:   fmt.Sprintf("p-%d", i),
					Kind:  itemPosted,
					Title: state.CleanText(entry.Posted.Extension),
					Text:  state.CleanText(entry.Posted.Text),
				})
				continue
			}
			msg := entry.Message
			if msg == nil {
				continue
			}
			if msg.GetRemoved() || msg.GetModelOnly() || msg.GetDisplay() == "hidden" {
				continue
			}
			// Handle extension cards cleanly instead of dumping JSON.
			if msg.GetDisplay() == "extension_card" {
				title, body := parseExtensionCard(msg.GetShown(), msg.GetText())
				if body != "" {
					out = append(out, chatItem{
						Key:   fmt.Sprintf("ec-%d", i),
						Kind:  itemExtensionCard,
						Title: title,
						Text:  body,
					})
				}
				continue
			}
			switch msg.GetRole() {
			case sessionsv1.Role_ROLE_USER:
				txt := state.CleanText(cmp.Or(msg.GetShown(), msg.GetText()))
				if txt != "" {
					out = append(out, chatItem{
						Key:        fmt.Sprintf("u-%d", i),
						Kind:       itemUser,
						Text:       txt,
						Injections: msg.GetInjections(),
					})
				}

			case sessionsv1.Role_ROLE_ASSISTANT:
				if r := state.CleanText(cmp.Or(msg.GetShownReasoning(), msg.GetReasoning())); r != "" {
					out = append(out, chatItem{
						Key:  fmt.Sprintf("r-%d", i),
						Kind: itemReasoning,
						Text: r,
					})
				}
				if txt := state.CleanText(cmp.Or(msg.GetShown(), msg.GetText())); txt != "" {
					chunks := splitMarkdownChunks(txt)
					for ci, ch := range chunks {
						var inj []*sessionsv1.Injection
						if ci == 0 {
							inj = msg.GetInjections()
						}
						out = append(out, chatItem{
							Key:         fmt.Sprintf("a-%d-%d", i, ci),
							Kind:        itemAssistantText,
							Text:        ch.Text,
							IsMarkdown:  true,
							NoBottomGap: ch.NoBottomGap,
							Injections:  inj,
						})
					}
				}
				for tcIdx, tc := range msg.GetToolCalls() {
					var resMsg *sessionsv1.Message
					if tcIdx < len(entry.Results) && entry.Results[tcIdx] >= 0 && entry.Results[tcIdx] < len(active.Entries) {
						resMsg = active.Entries[entry.Results[tcIdx]].Message
					}
					risk := active.Risks[tc.GetId()]
					if risk == nil && tc.GetUid() != "" {
						risk = active.Risks[tc.GetUid()]
					}
					out = append(out, chatItem{
						Key:      fmt.Sprintf("tc-%d-%s", i, cmp.Or(tc.GetUid(), tc.GetId(), fmt.Sprintf("%d", tcIdx))),
						Kind:     itemToolCall,
						Call:     tc,
						Result:   resMsg,
						Progress: active.Progress[tc.GetId()],
						Risk:     risk,
					})
				}

			case sessionsv1.Role_ROLE_TOOL:
				risk := active.Risks[msg.GetToolCallId()]
				if risk == nil && msg.GetToolCallUid() != "" {
					risk = active.Risks[msg.GetToolCallUid()]
				}
				out = append(out, chatItem{
					Key:    fmt.Sprintf("tr-%d", i),
					Kind:   itemStandaloneTool,
					Title:  cmp.Or(msg.GetToolName(), "tool"),
					Result: msg,
					Risk:   risk,
					Failed: msg.GetFailed(),
				})

			default:
				if txt := state.CleanText(cmp.Or(msg.GetShown(), msg.GetText())); txt != "" {
					isMD := looksLikeMarkdown(txt)
					chunks := splitMarkdownChunks(txt)
					for ci, ch := range chunks {
						out = append(out, chatItem{
							Key:         fmt.Sprintf("o-%d-%d", i, ci),
							Kind:        itemNotice,
							Text:        ch.Text,
							IsMarkdown:  isMD,
							NoBottomGap: ch.NoBottomGap,
						})
					}
				}
			}
		}

		for si, side := range active.Sides {
			if side == nil {
				continue
			}
			out = append(out, chatItem{
				Key:  fmt.Sprintf("side-%d-%s", si, cmp.Or(side.GetTaskId(), fmt.Sprintf("%d", si))),
				Kind: itemSide,
				Side: side,
			})
		}
		if len(out) > 0 {
			out[len(out)-1].IsLast = true
		}
		return out
	}, active.ID, active.EntriesRev, len(active.Entries), len(active.Sides), len(active.Risks), len(active.Progress))

	hasEntriesOrSides := len(active.Entries) > 0 || len(active.Sides) > 0
	items := m.UseMemo(c, func() []chatItem {
		hasDraft := active.DraftText != "" || active.DraftReasoning != ""
		hasTail := hasDraft || active.Failure != nil || active.SignIn != nil || active.Exhausted != nil
		showWelcome := !hasEntriesOrSides && !hasDraft
		if !showWelcome && !hasTail {
			return baseItems
		}
		extra := 0
		if showWelcome {
			extra++
		}
		if hasDraft {
			extra++
		}
		if active.Failure != nil {
			extra++
		}
		if active.SignIn != nil {
			extra++
		}
		if active.Exhausted != nil {
			extra++
		}
		out := make([]chatItem, 0, len(baseItems)+extra)
		if showWelcome {
			out = append(out, chatItem{Key: "welcome", Kind: itemWelcome})
		}
		if len(baseItems) > 0 {
			out = append(out, baseItems...)
			out[len(out)-1].IsLast = false
		}
		if hasDraft {
			out = append(out, chatItem{
				Key:       "live-draft",
				Kind:      itemDraft,
				DraftText: state.CleanText(active.DraftText),
				DraftReas: state.CleanText(active.DraftReasoning),
			})
		}
		if active.Failure != nil {
			out = append(out, chatItem{Key: "failure", Kind: itemFailure, Failure: active.Failure})
		}
		if active.SignIn != nil {
			out = append(out, chatItem{Key: "signin", Kind: itemSignIn, SignIn: active.SignIn})
		}
		if active.Exhausted != nil {
			out = append(out, chatItem{Key: "exhausted", Kind: itemExhausted, Exhausted: active.Exhausted})
		}
		if len(out) > 0 {
			out[len(out)-1].IsLast = true
		}
		return out
	}, baseItems, hasEntriesOrSides, active.DraftText, active.DraftReasoning, active.Failure, active.SignIn, active.Exhausted)
	hasTranscript := len(items) > 0 && !(len(items) == 1 && items[0].Kind == itemWelcome)

	// Build session index and search results for sidebar and header actions.
	sessByID := make(map[string]state.SessionSummary, len(sessions))
	untitledNums := make(map[string]int)
	untitledTotal := 0
	for _, s := range sessions {
		sessByID[s.ID] = s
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

	trimmedSessQuery := strings.TrimSpace(sessQuery)
	hitSnippets := make(map[string]string)
	shownSessions := sessions
	if trimmedSessQuery != "" {
		qLower := strings.ToLower(trimmedSessQuery)
		seen := make(map[string]bool)
		var matched []state.SessionSummary
		for _, hit := range searchHits {
			if hit == nil || hit.GetSessionId() == "" || seen[hit.GetSessionId()] {
				continue
			}
			sid := hit.GetSessionId()
			seen[sid] = true
			if snip := cleanSearchSnippet(hit.GetSnippet()); snip != "" {
				hitSnippets[sid] = snip
			}
			if existing, ok := sessByID[sid]; ok {
				matched = append(matched, existing)
				continue
			}
			var upd time.Time
			if ts := hit.GetTime(); ts != nil {
				upd = ts.AsTime()
			} else if ts := hit.GetSessionStarted(); ts != nil {
				upd = ts.AsTime()
			}
			matched = append(matched, state.SessionSummary{
				ID:      sid,
				Title:   state.CleanText(cmp.Or(hit.GetTitle(), "Session")),
				Model:   hit.GetModel(),
				Updated: upd,
			})
		}
		for _, s := range sessions {
			if seen[s.ID] {
				continue
			}
			hay := strings.ToLower(s.Title + " " + s.Model + " " + s.Profile + " " + s.ID)
			if strings.Contains(hay, qLower) {
				seen[s.ID] = true
				matched = append(matched, s)
			}
		}
		shownSessions = matched
	}

	// Resolve narrow Sessions drawer selection synchronously on open (targeting active.ID) and
	// by session ID thereafter so re-sorting on Pin/Unpin keeps the cursor locked onto the same
	// session without a 1-frame highlight jump on row 0.
	prevNarrowModalRef := m.UseRef(c, "")
	openingNarrowSide := p.narrowModal == "sidebar" && prevNarrowModalRef.Current != "sidebar"
	narrowSideResolvedIdx := -1
	narrowSideResolvedID := ""
	if len(shownSessions) > 0 {
		targetID := narrowSideSelID
		if openingNarrowSide {
			targetID = active.ID
		}
		if targetID != "" {
			for i, s := range shownSessions {
				if s.ID == targetID {
					narrowSideResolvedIdx = i
					break
				}
			}
		}
		if narrowSideResolvedIdx < 0 {
			if openingNarrowSide {
				narrowSideResolvedIdx = 0
			} else {
				narrowSideResolvedIdx = max(0, min(narrowSideIdx, len(shownSessions)-1))
			}
		}
		narrowSideResolvedID = shownSessions[narrowSideResolvedIdx].ID
	}

	// Clear stale session search queries whenever the docked sidebar closes.
	prevShowSideRef := m.UseRef(c, p.showSide)
	m.UseEffect(c, func() m.Cleanup {
		wasSide := prevShowSideRef.Current
		prevShowSideRef.Current = p.showSide
		if wasSide && !p.showSide {
			setSessQuery("")
		}
		return nil
	}, p.showSide)

	// Reset narrow Sessions drawer selection and search focus on open, and clear stale
	// search queries whenever the narrow Sessions drawer opens or closes.
	m.UseEffect(c, func() m.Cleanup {
		prev := prevNarrowModalRef.Current
		prevNarrowModalRef.Current = p.narrowModal
		if prev == "sidebar" && p.narrowModal != "sidebar" {
			setSessQuery("")
			setNarrowSideIdx(0)
			setNarrowSideSelID("")
			setNarrowSideAction("")
		}
		if p.narrowModal != "sidebar" {
			return nil
		}
		if prev != "sidebar" {
			setSessQuery("")
		}
		setNarrowSideIdx(max(0, narrowSideResolvedIdx))
		setNarrowSideSelID(narrowSideResolvedID)
		setNarrowSideSearchFocused(true)
		setNarrowSideAction("")
		return nil
	}, p.narrowModal)

	// Keep narrow-sidebar index and ID synced with the currently resolved visible row so
	// unchecking Archived, deletion, re-sorts, or query changes never leave a stale ID.
	m.UseEffect(c, func() m.Cleanup {
		if p.narrowModal != "sidebar" || openingNarrowSide {
			return nil
		}
		if len(shownSessions) == 0 {
			if narrowSideIdx != 0 {
				setNarrowSideIdx(0)
			}
			if narrowSideSelID != "" {
				setNarrowSideSelID("")
			}
			return nil
		}
		if narrowSideIdx != narrowSideResolvedIdx {
			setNarrowSideIdx(narrowSideResolvedIdx)
		}
		if narrowSideSelID != narrowSideResolvedID {
			setNarrowSideSelID(narrowSideResolvedID)
		}
		return nil
	}, p.narrowModal, openingNarrowSide, len(shownSessions), narrowSideIdx, narrowSideSelID, narrowSideResolvedIdx, narrowSideResolvedID)

	selectNarrowSideIdx := func(idx int) {
		if len(shownSessions) == 0 {
			setNarrowSideIdx(0)
			setNarrowSideSelID("")
			return
		}
		clamped := max(0, min(idx, len(shownSessions)-1))
		setNarrowSideIdx(clamped)
		setNarrowSideSelID(shownSessions[clamped].ID)
	}

	clearNarrowSessQuery := func() {
		setSessQuery("")
		setNarrowSideIdx(0)
		if len(sessions) > 0 {
			setNarrowSideSelID(sessions[0].ID)
		} else {
			setNarrowSideSelID("")
		}
		setNarrowSideSearchFocused(true)
		setNarrowSideAction("")
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("sessions-modal-search")
		}
	}

	sideScrolling := len(shownSessions)*2 > max(2, winH-7-2*max(1, L.PaneY)-L.PaneY)
	sideLeftPad := max(0, L.PaneX-2)
	sideRightPad := max(1, L.ScrollGap)
	if !sideScrolling {
		sideRightPad = sideLeftPad
	}

	sideModalW := min(70, max(44, winW-6))
	sideModalInnerW := modalInnerW(sideModalW, winW)
	sideActionsInFooter := sideModalInnerW >= 52
	sideModalBodyH := modalMaxBodyH(winH, false, true)
	showSideActionRow := sideActionsInFooter || sideModalBodyH >= 3
	sideBodyHasActionRow := !sideActionsInFooter && showSideActionRow && len(shownSessions) > 0
	sideNonListWithGap := 2
	if sideBodyHasActionRow {
		sideNonListWithGap = 4
	}
	sideModalGap := 1
	sideNonListRows := sideNonListWithGap
	if sideModalBodyH < sideNonListWithGap+2 {
		sideModalGap = 0
		sideNonListRows = 1
		if sideBodyHasActionRow {
			sideNonListRows = 2
		}
	}
	sideModalAvailListH := max(1, min(12, sideModalBodyH-sideNonListRows))
	sideModalItemH := 2
	sideModalListRows := (sideModalAvailListH / 2) * 2
	if sideModalAvailListH < 2 {
		sideModalItemH = 1
		sideModalListRows = 1
	}
	sideModalPageStep := max(1, sideModalListRows/sideModalItemH)

	activateSession := func(sid string, closeModal bool) {
		if !p.app.CheckProfileSeq(link.ProfileSwitchSeq) {
			return
		}
		p.app.OpenSession(sid)
		setSessQuery("")
		if closeModal && p.onCloseNarrowModal != nil {
			p.onCloseNarrowModal()
		}
		if !closeModal {
			if sid != active.ID {
				focusComposer()
			} else {
				focusPrimaryInput()
			}
		}
	}

	wrapSideModalAction := func(kind string, child m.Node) m.Node {
		return m.Box(m.Props{
			Style:          m.NewStyle().Fixed().BGColor(th.BG),
			OnFocusCapture: func(*m.FocusEvent) { setNarrowSideAction(kind) },
			OnBlurCapture:  func(*m.FocusEvent) { clearNarrowSideAction(kind) },
		}, child)
	}

	buildSessionsBody := func(inModal bool) (m.Node, m.Node) {
		listID := "sessions-list"
		searchID := "sessions-search"
		if inModal {
			listID = "sessions-modal-list"
			searchID = "sessions-modal-search"
		}
		selIdx := -1
		for i, s := range shownSessions {
			if s.ID == active.ID {
				selIdx = i
				break
			}
		}
		modalSel := narrowSideResolvedIdx
		listSelPtr := &selIdx
		if inModal {
			listSelPtr = &modalSel
		}
		modalListRows := sideModalListRows

		handleSearchKey := func(ev *m.KeyEvent) {
			if !inModal && ev.Key == m.KeyEscape && ev.Mod == m.ModNone && sessQuery != "" {
				ev.StopPropagation()
				ev.PreventDefault()
				setSessQuery("")
			}
		}

		var searchRow m.Node
		if inModal {
			searchInput := m.Input(m.InputProps{
				ID:          searchID,
				Value:       &sessQuery,
				Placeholder: "Search sessions…",
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					setSessQuery(v)
					setNarrowSideIdx(0)
					setNarrowSideSelID("")
					if v == "" {
						clearNarrowSideAction("clear")
					}
				},
				OnSubmit: func(string) {
					if len(shownSessions) == 0 {
						return
					}
					idx := 0
					if modalSel >= 0 && modalSel < len(shownSessions) {
						idx = modalSel
					}
					activateSession(shownSessions[idx].ID, true)
				},
				Style: formInputStyle(th).PadTRBL(0, 1, 0, 2).WPct(100),
			})
			searchBox := m.Box(m.Props{
				Style: m.NewStyle().Grow(1).MinW(0).H(1),
				OnFocusCapture: func(*m.FocusEvent) {
					setNarrowSideSearchFocused(true)
					setNarrowSideAction("")
				},
				OnBlurCapture: func(*m.FocusEvent) { setNarrowSideSearchFocused(false) },
			}, searchInput)
			searchParts := []m.Node{searchBox}
			if sessQuery != "" {
				searchParts = append(searchParts, wrapSideModalAction("clear", flushTextBtn("modal-side-clear", "Clear", th.FGSecondary, clearNarrowSessQuery)))
			}
			searchRow = m.HStack(searchParts...).Gap(L.GapInline).Style(
				m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG),
			)
		} else {
			searchInputLPad := max(1, L.PaneX-sideLeftPad)
			searchRightPad := L.PaneX
			if sessQuery == "" {
				searchRightPad = sideRightPad
			}
			searchInputRPad := max(1, L.PaneX-searchRightPad)
			searchInput := m.Input(m.InputProps{
				ID:          searchID,
				Value:       &sessQuery,
				Placeholder: "Search sessions…",
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					setSessQuery(v)
					setNarrowSideIdx(0)
					setNarrowSideSelID("")
				},
				OnSubmit: func(string) {
					if len(shownSessions) == 0 {
						return
					}
					activateSession(shownSessions[0].ID, false)
				},
				OnKeyDown: handleSearchKey,
				Style:     formInputStyle(th).PadTRBL(0, searchInputRPad, 0, searchInputLPad).WPct(100),
			})
			searchParts := []m.Node{
				m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1)}, searchInput),
			}
			if sessQuery != "" {
				searchParts = append(searchParts, flushTextBtn("side-search-clear", "Clear", th.FGSecondary, func() {
					setSessQuery("")
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(searchID)
					}
				}))
			}
			searchRow = m.HStack(searchParts...).Gap(L.GapInline).Style(
				m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(max(1, L.PaneY), searchRightPad, 0, sideLeftPad),
			)
		}

		var sideBody m.Node
		if len(shownSessions) == 0 {
			emptyText := "No sessions"
			if trimmedSessQuery != "" {
				emptyText = "No matching sessions"
			}
			emptySt := m.NewStyle().WPct(100).Grow(1).Col().PadXY(L.PaneX, max(1, L.PaneY))
			if inModal {
				emptyH := min(2, max(1, modalListRows))
				emptySt = m.NewStyle().WPct(100).H(emptyH).Fixed().Col().Justify(m.JustifyCenter).PadTRBL(0, 0, 0, 2)
			}
			sideBody = m.Box(m.Props{Style: emptySt},
				m.Text(emptyText, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			)
		} else {
			rightInner := 1
			if !inModal && !sideScrolling && L.PaneX > 1 {
				rightInner = L.PaneX - sideRightPad
			}
			if rightInner < 1 {
				rightInner = 1
			}
			// Align session titles dead-flush with L.PaneX headers across narrow and wide layouts.
			rowLPad := sideLeftPad
			rowRPad := sideRightPad
			itemH := 2
			listSt := m.NewStyle().WPct(100).Grow(1)
			wrapSt := m.NewStyle().WPct(100).Grow(1).Col().PadTRBL(max(1, L.PaneY), 0, L.PaneY, 0)
			if inModal {
				itemH = sideModalItemH
				modalListH := min(modalListRows, max(itemH, len(shownSessions)*itemH))
				listSt = m.NewStyle().WPct(100).H(modalListH).Fixed()
				wrapSt = m.NewStyle().WPct(100).Col()
				rowLPad = 0
				if len(shownSessions)*itemH > modalListH {
					rowRPad = L.ScrollGap
				} else {
					rowRPad = 0
				}
			}
			sideBodyProps := m.Props{Style: wrapSt}
			if inModal {
				sideBodyProps.OnFocusCapture = func(*m.FocusEvent) { setNarrowSideAction("") }
			}
			listKey := fmt.Sprintf("sessions-list-%d-%d-%v-%s", link.ProfileSwitchSeq, active.NewSessionRev, incArch, trimmedSessQuery)
			if inModal {
				listKey = fmt.Sprintf("sessions-modal-list-%d-%v-%s", link.ProfileSwitchSeq, incArch, trimmedSessQuery)
			}
			sideBody = m.Box(sideBodyProps,
				m.VirtualList(m.VirtualListProps[state.SessionSummary]{
					ID:         listID,
					Items:      shownSessions,
					Selected:   listSelPtr,
					ItemHeight: itemH,
					ItemKey:    func(s state.SessionSummary) string { return s.ID },
					Style:      listSt,
					OnActivate: func(_ int, s state.SessionSummary) {
						activateSession(s.ID, inModal)
					},
					OnSelect: func(idx int, s state.SessionSummary) {
						if inModal {
							setNarrowSideIdx(idx)
							setNarrowSideSelID(s.ID)
							return
						}
						if !p.app.CheckProfileSeq(link.ProfileSwitchSeq) {
							return
						}
						p.app.OpenSession(s.ID)
					},
					RenderItem: func(s state.SessionSummary, _ int, selected, listFocused bool) m.Node {
						rowFocused := listFocused
						if inModal {
							rowFocused = narrowSideSearchFocused || openingNarrowSide || listFocused
						}
						dot := ""
						var dotCol m.Color
						switch {
						case s.Waiting:
							dot, dotCol = "●", selectedAccentFG(th, th.Warning, selected)
						case s.Busy:
							dot, dotCol = "●", selectedAccentFG(th, th.Primary, selected)
						case s.Failed:
							dot, dotCol = "✕", selectedAccentFG(th, th.Error, selected)
						}
						title := formatSessionTitle(s, active, untitledIdxFor(s.ID))
						msgLbl := formatSessionMeta(s, active)
						if snip, ok := hitSnippets[s.ID]; ok && trimmedSessQuery != "" {
							msgLbl = snip
						} else {
							if s.Archived {
								msgLbl += " · archived"
							}
							if !s.Updated.IsZero() {
								msgLbl += " · " + shortAge(s.Updated)
							}
						}
						titleSt := m.NewStyle().FGColor(th.FG).Truncate()
						if s.Archived {
							titleSt = titleSt.FGColor(th.FGSecondary)
						}
						metaSt := m.NewStyle().FGColor(th.FGSecondary).Truncate()
						innerSt := m.NewStyle().WPct(100).H(itemH).Fixed().Row()
						railGlyph := "▎ \n▎ "
						if itemH == 1 {
							railGlyph = "▎ "
						}
						var rail m.Node
						if selected && rowFocused {
							titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
							metaSt = metaSt.FGColor(th.FG)
							innerSt = innerSt.BGColor(th.FGHighlightBG)
							if s.Busy && !s.Waiting {
								dotCol = th.FGHighlightStrong
							}
							rail = m.Text(railGlyph, m.NewStyle().W(2).H(itemH).Fixed().FGColor(th.Primary).BGColor(th.FGHighlightBG))
						} else if selected {
							bg := unfocusedSelBG(th)
							titleSt = titleSt.FGColor(th.FGHighlight)
							metaSt = metaSt.FGColor(th.FGSecondaryHover)
							innerSt = innerSt.BGColor(bg)
							rail = m.Text(railGlyph, m.NewStyle().W(2).H(itemH).Fixed().FGColor(th.FGSecondary).BGColor(bg))
						} else {
							rail = m.Box(m.Props{Style: m.NewStyle().W(2).H(itemH).Fixed()})
						}
						indent := 0
						if trimmedSessQuery == "" && s.Depth > 0 {
							indent = min(int(s.Depth), 3) * 2
						}
						var titleNodes []m.Node
						if dot != "" {
							titleNodes = append(titleNodes, m.Text(dot, m.NewStyle().FGColor(dotCol).Bold().NoWrapText().Fixed()))
						}
						if s.Pinned {
							pinCol := selectedAccentFG(th, th.Warning, selected)
							if selected && rowFocused {
								pinCol = th.FGHighlightStrong
							}
							titleNodes = append(titleNodes, m.Text("*", m.NewStyle().FGColor(pinCol).Bold().NoWrapText().Fixed()))
						}
						titleNodes = append(titleNodes, m.Text(title, titleSt))
						var rowContent m.Node
						if itemH == 1 {
							rowContent = m.HStack(titleNodes...).Gap(1).Style(
								m.NewStyle().Grow(1).MinW(0).H(1).PadTRBL(0, rightInner, 0, indent).Clip(),
							)
						} else {
							rowContent = m.VStack(
								m.HStack(titleNodes...).Gap(1).Style(m.NewStyle().WPct(100).MinW(0).Clip()),
								m.Text(msgLbl, metaSt),
							).Style(m.NewStyle().Grow(1).MinW(0).H(2).PadTRBL(0, rightInner, 0, indent).Clip())
						}
						return m.Box(m.Props{
							Style: m.NewStyle().WPct(100).H(itemH).Fixed().PadTRBL(0, rowRPad, 0, rowLPad),
						}, m.Box(m.Props{Style: innerSt},
							rail,
							rowContent,
						))
					},
				}).Key(listKey),
			)
		}
		return searchRow, sideBody
	}

	// Left Sidebar: Sessions search and tree list with unified header and flush scrollbar.
	var sidebar m.Node
	if p.showSide {
		searchRow, sideBody := buildSessionsBody(false)
		archLbl := "Arch"
		if L.SidebarW >= 30 {
			archLbl = "Archived"
		}
		newLbl := "+ New"
		sideHdrRightGap := 2
		sideHdrPadL := L.PaneX
		sideHdrPadR := L.PaneX
		if L.SidebarW < 28 {
			newLbl = "+New"
			sideHdrRightGap = 1
		}
		sideHdrRight := m.HStack(
			flushTabBtn("side-arch", archLbl, incArch, false, func() {
				p.app.SetIncludeArchived(!incArch)
			}),
			flushTextBtn("side-new", newLbl, th.Primary, func() {
				p.app.NewSession()
				focusComposer()
			}),
		).Gap(sideHdrRightGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		sideHeader := m.VStack(
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).H(1).Fixed().Row().
					Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
					GapAll(1).PadTRBL(0, sideHdrPadR, 0, sideHdrPadL).Clip(),
			},
				m.Text("Sessions", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()),
				sideHdrRight,
			),
			m.Divider(),
		).Style(m.NewStyle().WPct(100).Fixed())
		sidebar = m.Box(m.Props{
			Key: "chat-side",
			Style: m.NewStyle().W(L.SidebarW).Fixed().HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border),
			OnFocusCapture: func(ev *m.FocusEvent) {
				markChatPaneFocus()
				sideFocusedRef.Current.Store(true)
				inspFocusedRef.Current.Store(false)
				centerFocusedRef.Current.Store(false)
				askDockFocusedRef.Current.Store(false)
				if ev != nil && ev.Target != nil {
					sideFocusedIDRef.Current = ev.Target.ID()
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
					sideFocusedRef.Current.Store(false)
					sideFocusedIDRef.Current = ""
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && sessQuery != "" {
					ev.StopPropagation()
					ev.PreventDefault()
					setSessQuery("")
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("sessions-search")
					}
				}
			},
		},
			sideHeader,
			searchRow,
			sideBody,
		)
	}
	// Rescue focus to sessions-search if sessions-list unmounts while focused in docked chat-side.
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		if p.showSide && sideFocusedRef.Current.Load() && sideFocusedIDRef.Current == "sessions-list" && len(shownSessions) == 0 && !anyChatModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			sideFocusedIDRef.Current = "sessions-search"
			appHandle.SetFocus("sessions-search")
		}
		return nil
	}, p.showSide, len(shownSessions) == 0, anyChatModalOpen, uiModalOpen)

	subtleActionFG := m.Mix(th.FG, th.FGSecondary, 0.38)

	// Narrow Sessions Sidebar drawer modal for viewports below 96 columns.
	var narrowSideModal m.Node
	if p.narrowModal == "sidebar" {
		searchRow, sideBody := buildSessionsBody(true)
		modalW := sideModalW
		modalTopBar := m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}, searchRow),
			m.HStack(
				wrapSideModalAction("archived", flushTabBtn("modal-side-arch", "Archived", incArch, false, func() {
					p.app.SetIncludeArchived(!incArch)
				})),
				wrapSideModalAction("new", flushTextBtn("modal-side-new", "+ New", th.Primary, func() {
					setSessQuery("")
					p.app.NewSession()
					if p.onCloseNarrowModal != nil {
						p.onCloseNarrowModal()
					}
				})),
			).Gap(L.GapTextBtn).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()),
		).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
		sideBodyParts := []m.Node{modalTopBar, sideBody}
		escHint := "esc close"
		if sessQuery != "" {
			escHint = "esc clear"
		}
		hasNarrowSideSel := len(shownSessions) > 0 && narrowSideResolvedIdx >= 0 && narrowSideResolvedIdx < len(shownSessions)
		hasNarrowSideActions := hasNarrowSideSel && showSideActionRow
		sideActionVerb := ""
		switch narrowSideFocusKind {
		case "clear":
			if sessQuery != "" {
				sideActionVerb = "clear"
			}
		case "archived":
			sideActionVerb = "toggle"
		case "new":
			sideActionVerb = "new"
		case "pin":
			if hasNarrowSideActions {
				if shownSessions[narrowSideResolvedIdx].Pinned {
					sideActionVerb = "unpin"
				} else {
					sideActionVerb = "pin"
				}
			}
		case "rename":
			if hasNarrowSideActions {
				sideActionVerb = "rename"
			}
		case "fork":
			if hasNarrowSideActions {
				sideActionVerb = "fork"
			}
		case "delete":
			if hasNarrowSideActions {
				sideActionVerb = "delete"
			}
		}
		sideActionHint := func(budget int) string {
			return pickFitHint(
				budget,
				"⏎ "+sideActionVerb+" · tab focus · "+escHint,
				"⏎ "+sideActionVerb+" · tab · "+escHint,
				"⏎ "+sideActionVerb+" · "+escHint,
				"⏎ "+sideActionVerb+" · esc",
				escHint,
				"esc",
			)
		}
		var modalFooterNode m.Node
		if hasNarrowSideSel {
			selIdx := narrowSideResolvedIdx
			selSess := shownSessions[selIdx]
			selTitle := formatSessionTitle(selSess, active, untitledIdxFor(selSess.ID))
			selPinLbl := "Pin"
			selPinFG := subtleActionFG
			if selSess.Pinned {
				selPinLbl = "Unpin"
				selPinFG = th.Warning
			}
			sideSwitchSeq := link.ProfileSwitchSeq
			selActionBtns := []m.Node{
				wrapSideModalAction("pin", flushTextBtn("modal-side-pin", selPinLbl, selPinFG, func() {
					if !p.app.CheckProfileSeq(sideSwitchSeq) {
						return
					}
					setNarrowSideSelID(selSess.ID)
					setNarrowSideIdx(selIdx)
					nextPin := !selSess.Pinned
					p.app.MarkSession(selSess.ID, &nextPin, nil)
				})),
				wrapSideModalAction("rename", flushTextBtn("modal-side-rename", "Rename", subtleActionFG, func() {
					if !p.app.CheckProfileSeq(sideSwitchSeq) {
						return
					}
					if p.onCloseNarrowModal != nil {
						p.onCloseNarrowModal()
					}
					rawTitle := selSess.Title
					if selSess.ID == active.ID {
						rawTitle = activeRawTitle(active, sessions)
					}
					openRenameSession(selSess.ID, rawTitle)
				})),
				wrapSideModalAction("fork", flushTextBtn("modal-side-fork", "Fork", subtleActionFG, func() {
					if !p.app.CheckProfileSeq(sideSwitchSeq) {
						return
					}
					if p.onCloseNarrowModal != nil {
						p.onCloseNarrowModal()
					}
					p.app.BranchSession(selSess.ID)
				})),
				wrapSideModalAction("delete", flushTextBtn("modal-side-delete", "Delete", th.Error, func() {
					if !p.app.CheckProfileSeq(sideSwitchSeq) {
						return
					}
					if p.onCloseNarrowModal != nil {
						p.onCloseNarrowModal()
					}
					if p.onRequestDelete != nil {
						p.onRequestDelete(selSess.ID, selTitle)
					}
				})),
			}
			if sideActionsInFooter {
				minClearance := max(L.GapCol, L.GapTextBtn+2)
				actionsW := m.StringWidth(selPinLbl) + m.StringWidth("Rename") + m.StringWidth("Fork") + m.StringWidth("Delete") + 3*L.GapTextBtn
				hintBudget := sideModalInnerW - minClearance - actionsW
				var sideModalHint string
				if sideActionVerb != "" {
					sideModalHint = sideActionHint(hintBudget)
				} else if len(shownSessions) > 1 {
					sideModalHint = pickFitHint(
						hintBudget,
						"↑↓ · ⏎ open · tab actions · "+escHint,
						"↑↓ · ⏎ open · tab focus · "+escHint,
						"↑↓ · ⏎ open · tab · "+escHint,
						"↑↓ · ⏎ open · "+escHint,
						"⏎ open · "+escHint,
						escHint,
						"esc",
					)
				} else {
					sideModalHint = pickFitHint(
						hintBudget,
						"⏎ open · tab actions · "+escHint,
						"⏎ open · tab focus · "+escHint,
						"⏎ open · tab · "+escHint,
						"⏎ open · "+escHint,
						escHint,
						"esc",
					)
				}
				modalFooterNode = m.HStack(
					m.Text(sideModalHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate().Grow(1).MinW(0)),
					m.HStack(selActionBtns...).Gap(L.GapTextBtn).Style(m.NewStyle().Fixed().Align(m.AlignCenter).BGColor(th.BG)),
				).Gap(minClearance).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG))
			} else {
				if showSideActionRow {
					selActionRow := m.HStack(selActionBtns...).Gap(L.GapTextBtn).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG).PadTRBL(0, 0, 0, 2),
					)
					sideBodyParts = append(sideBodyParts, selActionRow)
				}
				var sideModalHint string
				if sideActionVerb != "" {
					sideModalHint = sideActionHint(sideModalInnerW)
				} else if !showSideActionRow {
					if len(shownSessions) > 1 {
						sideModalHint = pickFitHint(
							sideModalInnerW,
							"↑↓ · ⏎ open · tab focus · "+escHint,
							"↑↓ · ⏎ open · "+escHint,
							"⏎ open · "+escHint,
							escHint,
							"esc",
						)
					} else {
						sideModalHint = pickFitHint(
							sideModalInnerW,
							"⏎ open · tab focus · "+escHint,
							"⏎ open · "+escHint,
							escHint,
							"esc",
						)
					}
				} else if len(shownSessions) > 1 {
					sideModalHint = pickFitHint(
						sideModalInnerW,
						"↑↓ · ⏎ open · tab actions · "+escHint,
						"↑↓ · ⏎ open · tab focus · "+escHint,
						"↑↓ · ⏎ open · "+escHint,
						"⏎ open · "+escHint,
						escHint,
						"esc",
					)
				} else {
					sideModalHint = pickFitHint(
						sideModalInnerW,
						"⏎ open · tab actions · "+escHint,
						"⏎ open · tab focus · "+escHint,
						"⏎ open · "+escHint,
						escHint,
						"esc",
					)
				}
				modalFooterNode = m.HStack(
					m.Text(sideModalHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
				).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
			}
		} else {
			emptyHint := pickFitHint(sideModalInnerW, "tab actions · "+escHint, "tab focus · "+escHint, "tab · "+escHint, escHint, "esc")
			if sideActionVerb != "" {
				emptyHint = sideActionHint(sideModalInnerW)
			}
			modalFooterNode = m.HStack(
				m.Text(emptyHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
			).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
		}
		sideModalBody := m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Col().GapAll(sideModalGap).BGColor(th.BG),
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.PropagationStopped() || ev.DefaultPrevented() || ev.Mod != m.ModNone || len(shownSessions) == 0 || sideActionVerb != "" {
					return
				}
				if ev.Target != nil && ev.Target.ID() == "sessions-modal-list" {
					return
				}
				modalSel := narrowSideResolvedIdx
				switch ev.Key {
				case m.KeyUp:
					ev.StopPropagation()
					ev.PreventDefault()
					selectNarrowSideIdx(modalSel - 1)
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					selectNarrowSideIdx(modalSel + 1)
				case m.KeyPageUp:
					ev.StopPropagation()
					ev.PreventDefault()
					selectNarrowSideIdx(modalSel - sideModalPageStep)
				case m.KeyPageDown:
					ev.StopPropagation()
					ev.PreventDefault()
					selectNarrowSideIdx(modalSel + sideModalPageStep)
				}
			},
		}, sideBodyParts...)
		onSideEscape := func() {
			if sessQuery != "" {
				clearNarrowSessQuery()
				return
			}
			if p.onCloseNarrowModal != nil {
				p.onCloseNarrowModal()
			}
		}
		narrowSideModal = keyedNode("chat-narrow-side-modal", uiModalWithEscape(
			true,
			"Sessions",
			"",
			modalW,
			winW,
			winH,
			modalFooterNode,
			p.onCloseNarrowModal,
			onSideEscape,
			sideModalBody,
		))
	}

	// Resolve effective model, provider, effort, and server-offered efforts from State + ChatInfo.
	effModel, effProvider, _, effEffort := effectiveChatConfig(active)
	efforts := active.ChatInfo.GetEfforts()
	hasModel := effModel != ""
	modelText := "Choose model"
	if hasModel {
		modelText = effModel
	}

	activeSummary, hasActiveSummary := sessByID[active.ID]
	fallbackTitle := ""
	if hasActiveSummary {
		fallbackTitle = activeSummary.Title
	}
	headerTitle := formatHeaderTitle(active, fallbackTitle, untitledIdxFor(active.ID))
	isPinned := hasActiveSummary && activeSummary.Pinned

	// Budget chat header actions using exact rendered widths while preserving room for title and busy spinner.
	minTitleReserve := 16
	if active.Busy {
		if centerW >= 100 {
			minTitleReserve = 26
		} else {
			minTitleReserve = 20
		}
	}
	const modelChevron = " ▾"
	textActionGap := max(2, L.GapInline)
	hdrGap := textActionGap
	availRightW := max(0, centerW-2*L.PaneX-minTitleReserve-L.GapCol)
	usedRightW := 0
	canAddRight := func(w int, hasExisting bool) bool {
		need := w
		if hasExisting {
			need += hdrGap
		}
		return usedRightW+need <= availRightW
	}
	consumeRight := func(w int, hasExisting bool) {
		if hasExisting {
			usedRightW += hdrGap
		}
		usedRightW += w
	}

	centerTrackedID := ""
	if isCenterDynamicID(centerFocusedIDRef.Current) {
		centerTrackedID = centerFocusedIDRef.Current
	}
	centerTracker := &chatFocusTracker{target: centerTrackedID}

	hdrSwitchSeq := link.ProfileSwitchSeq
	var stopNode m.Node
	if active.Busy {
		stopAction := func() {
			if !p.app.CheckProfileSeq(hdrSwitchSeq) {
				return
			}
			p.app.Stop()
			focusPrimaryInput()
		}
		if m.StringWidth("Stop")+4 <= availRightW {
			stopNode = uiBtn("chat-stop-btn", "Stop", m.ButtonSolid, m.RoleDanger, false, stopAction)
			consumeRight(m.StringWidth("Stop")+4, false)
		} else if m.StringWidth("Stop") <= availRightW {
			stopNode = flushTextBtn("chat-stop-btn", "Stop", th.Error, stopAction)
			consumeRight(m.StringWidth("Stop"), false)
		} else if availRightW >= 1 {
			stopNode = flushTextBtn("chat-stop-btn", "■", th.Error, stopAction)
			consumeRight(1, false)
		}
		if stopNode != nil {
			centerTracker.seen("chat-stop-btn")
		}
	}

	// Reserve minimum model switcher width before placing active voice or optional jump controls
	// so usedRightW <= availRightW holds on every viewport width.
	remAfterStop := availRightW - usedRightW
	if usedRightW > 0 {
		remAfterStop -= hdrGap
	}
	minModelW := 10
	if remAfterStop < 10 {
		if remAfterStop >= m.StringWidth("▾")+4 {
			minModelW = m.StringWidth("▾") + 4
		} else if remAfterStop >= m.StringWidth("▾") {
			minModelW = m.StringWidth("▾")
		} else {
			minModelW = 0
		}
	}
	canAddRightWithModel := func(w int) bool {
		if minModelW <= 0 {
			return canAddRight(w, usedRightW > 0)
		}
		need := w + hdrGap + minModelW
		if usedRightW > 0 {
			need += hdrGap
		}
		return usedRightW+need <= availRightW
	}

	var voiceNodes []m.Node
	voiceIsStoppingStage := voice.Stage == "Transcribing" || voice.Stage == "Starting"
	if voice.Active {
		vLbl := formatHeaderVoiceLabel(voice.Stage, centerW < 100)
		vClick := func() {
			if !p.app.CheckProfileSeq(hdrSwitchSeq) {
				return
			}
			p.app.ToggleVoiceFor(hdrSwitchSeq, true)
			focusPrimaryInput()
		}
		if voiceIsStoppingStage {
			vClick = func() {
				if !p.app.CheckProfileSeq(hdrSwitchSeq) {
					return
				}
				p.app.StopVoice()
				focusPrimaryInput()
			}
		}
		vW := m.StringWidth(vLbl)
		if !voiceIsStoppingStage && canAddRightWithModel(vW+2) {
			voiceNodes = []m.Node{
				m.HStack(
					keyedNode("hdr-voice-btn", flushTextBtn("chat-voice-btn", vLbl, th.Warning, vClick)),
					keyedNode("hdr-voice-stop", flushTextBtn("chat-voice-stop", "×", th.Error, func() {
						if !p.app.CheckProfileSeq(hdrSwitchSeq) {
							return
						}
						p.app.StopVoice()
						focusPrimaryInput()
					})),
				).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			}
			centerTracker.seen("chat-voice-btn")
			centerTracker.seen("chat-voice-stop")
			consumeRight(vW+2, usedRightW > 0)
		} else if canAddRightWithModel(vW) {
			voiceNodes = []m.Node{flushTextBtn("chat-voice-btn", vLbl, th.Warning, vClick)}
			centerTracker.seen("chat-voice-btn")
			consumeRight(vW, usedRightW > 0)
		} else if shortLbl := formatHeaderVoiceLabel(voice.Stage, true); shortLbl != vLbl && canAddRightWithModel(m.StringWidth(shortLbl)) {
			voiceNodes = []m.Node{flushTextBtn("chat-voice-btn", shortLbl, th.Warning, vClick)}
			centerTracker.seen("chat-voice-btn")
			consumeRight(m.StringWidth(shortLbl), usedRightW > 0)
		} else if canAddRightWithModel(m.StringWidth("●")) {
			voiceNodes = []m.Node{flushTextBtn("chat-voice-btn", "●", th.Warning, vClick)}
			centerTracker.seen("chat-voice-btn")
			consumeRight(m.StringWidth("●"), usedRightW > 0)
		}
	}

	var jumpNode m.Node
	if !atBottom && hasTranscript {
		jumpAction := func() {
			scrollTranscriptEnd()
			focusPrimaryInput()
		}
		if canAddRightWithModel(m.StringWidth("↓ Latest") + 4) {
			jumpNode = uiBtn("chat-jump-bottom", "↓ Latest", m.ButtonFlat, m.RolePrimary, false, jumpAction)
			consumeRight(m.StringWidth("↓ Latest")+4, usedRightW > 0)
		} else if canAddRightWithModel(m.StringWidth("↓") + 4) {
			jumpNode = uiBtn("chat-jump-bottom", "↓", m.ButtonFlat, m.RolePrimary, false, jumpAction)
			consumeRight(m.StringWidth("↓")+4, usedRightW > 0)
		}
		if jumpNode != nil {
			centerTracker.seen("chat-jump-bottom")
		}
	}

	// Reserve model switcher width dynamically so long model names truncate cleanly without clipping peers.
	minModelBtnW := 14
	wantSessActions := active.ID != "" && !active.Busy
	pinLbl := "Pin"
	pinFG := subtleActionFG
	if isPinned {
		pinLbl = "Unpin"
		pinFG = th.Warning
	}
	wantCompactNew := !p.showSide && active.ID != ""
	newBtnW := m.StringWidth("+ New")
	sessBtnsW := m.StringWidth(pinLbl) + textActionGap + m.StringWidth("Rename") + textActionGap + m.StringWidth("Fork") + textActionGap + m.StringWidth("Delete")
	sessClusterW := 1 + hdrGap + sessBtnsW
	combinedSessW := 1 + hdrGap + newBtnW + textActionGap + sessBtnsW

	// Estimate optional controls to size model button harmoniously before greedy placement.
	estExtra := 0
	if len(efforts) > 0 {
		estExtra += hdrGap + m.StringWidth(formatEffortLabel(effEffort, centerW < 110))
	}
	if !voice.Active {
		estExtra += hdrGap + m.StringWidth("Voice")
	}
	if wantCompactNew && wantSessActions {
		estExtra += hdrGap + combinedSessW
	} else if wantCompactNew {
		estExtra += hdrGap + 1 + hdrGap + newBtnW
	} else if wantSessActions {
		estExtra += hdrGap + sessClusterW
	}
	modelGap := 0
	if usedRightW > 0 {
		modelGap = hdrGap
	}
	modelBudget := availRightW - usedRightW - modelGap
	var modelNode m.Node
	if modelBudget >= 10 {
		if !hasModel && (centerW <= 84 || modelBudget-estExtra < m.StringWidth("Choose model ▾")+4) {
			modelText = "Model"
			minModelBtnW = m.StringWidth("Model ▾") + 4
		}
		modelCap := 28
		if wantSessActions {
			modelCap = 24
		}
		modelBtnTargetW := min(modelCap+4, max(minModelBtnW, modelBudget-estExtra))
		modelBtnTargetW = max(10, min(modelBtnTargetW, modelBudget))
		modelMaxTextW := max(1, modelBtnTargetW-4-m.StringWidth(modelChevron))
		modelLabel := m.Truncate(modelText, modelMaxTextW, "…") + modelChevron
		modelBtnW := m.StringWidth(modelLabel) + 4
		modelNode = uiBtn("chat-model-btn", modelLabel, m.ButtonFlat, m.RoleDefault, false, openModelPicker)
		consumeRight(modelBtnW, usedRightW > 0)
	} else if modelBudget >= m.StringWidth("▾")+4 {
		modelNode = uiBtn("chat-model-btn", "▾", m.ButtonFlat, m.RoleDefault, false, openModelPicker)
		consumeRight(m.StringWidth("▾")+4, usedRightW > 0)
	} else if modelBudget >= m.StringWidth("▾") {
		modelNode = flushTextBtn("chat-model-btn", "▾", subtleActionFG, openModelPicker)
		consumeRight(m.StringWidth("▾"), usedRightW > 0)
	}

	if modelNode != nil {
		centerTracker.seen("chat-model-btn")
	}

	var effortNode m.Node
	if len(efforts) > 0 {
		fullEffLbl := formatEffortLabel(effEffort, false)
		shortEffLbl := formatEffortLabel(effEffort, true)
		chosenEffLbl := ""
		if centerW >= 110 && canAddRight(m.StringWidth(fullEffLbl), usedRightW > 0) {
			chosenEffLbl = fullEffLbl
		} else if canAddRight(m.StringWidth(shortEffLbl), usedRightW > 0) {
			chosenEffLbl = shortEffLbl
		}
		if chosenEffLbl != "" {
			effList := efforts
			curEff := effEffort
			reqSID := active.ID
			effortNode = flushTextBtn("chat-effort-btn", chosenEffLbl, subtleActionFG, func() {
				if !p.app.CheckProfileSeq(hdrSwitchSeq) {
					return
				}
				next := effList[0]
				for i, e := range effList {
					if strings.EqualFold(e, curEff) {
						if i+1 < len(effList) {
							next = effList[i+1]
						} else {
							next = ""
						}
						break
					}
				}
				p.app.SetEffortFor(hdrSwitchSeq, reqSID, next)
			})
			centerTracker.seen("chat-effort-btn")
			consumeRight(m.StringWidth(chosenEffLbl), usedRightW > 0)
		}
	}

	if !voice.Active && canAddRight(m.StringWidth("Voice"), usedRightW > 0) {
		voiceNodes = []m.Node{
			flushTextBtn("chat-voice-btn", "Voice", subtleActionFG, func() {
				if !p.app.CheckProfileSeq(hdrSwitchSeq) {
					return
				}
				p.app.ToggleVoiceFor(hdrSwitchSeq, false)
				focusPrimaryInput()
			}),
		}
		centerTracker.seen("chat-voice-btn")
		consumeRight(m.StringWidth("Voice"), usedRightW > 0)
	}

	newBtnNode := keyedNode("hdr-new-btn", flushTextBtn("chat-new-btn", "+ New", th.Primary, func() {
		p.app.NewSession()
		focusComposer()
	}))
	buildSessActionBtns := func(includeNew bool) []m.Node {
		btns := make([]m.Node, 0, 5)
		if includeNew {
			btns = append(btns, newBtnNode)
		}
		btns = append(btns,
			keyedNode("hdr-pin-btn", flushTextBtn("chat-pin-btn", pinLbl, pinFG, func() {
				if !p.app.CheckProfileSeq(hdrSwitchSeq) {
					return
				}
				next := !isPinned
				p.app.MarkSession(active.ID, &next, nil)
				focusPrimaryInput()
			})),
			keyedNode("hdr-rename-btn", flushTextBtn("chat-rename-btn", "Rename", subtleActionFG, openRenameModal)),
			keyedNode("hdr-fork-btn", flushTextBtn("chat-fork-btn", "Fork", subtleActionFG, func() {
				if !p.app.CheckProfileSeq(hdrSwitchSeq) {
					return
				}
				p.app.BranchSession(active.ID)
				focusComposer()
			})),
			keyedNode("hdr-del-btn", flushTextBtn("chat-del-btn", "Delete", th.Error, func() {
				if !p.app.CheckProfileSeq(hdrSwitchSeq) {
					return
				}
				if p.onRequestDelete != nil {
					p.onRequestDelete(active.ID, headerTitle)
				}
			})),
		)
		return btns
	}

	var newNodes []m.Node
	var sessActionsNodes []m.Node
	if wantCompactNew && wantSessActions && canAddRight(combinedSessW, usedRightW > 0) {
		consumeRight(combinedSessW, usedRightW > 0)
		centerTracker.seen("chat-new-btn")
		centerTracker.seen("chat-pin-btn")
		centerTracker.seen("chat-rename-btn")
		centerTracker.seen("chat-fork-btn")
		centerTracker.seen("chat-del-btn")
		sessActionsNodes = []m.Node{
			keyedNode("hdr-sess-sep", m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).NoWrapText().Fixed())),
			m.HStack(buildSessActionBtns(true)...).Gap(textActionGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key("hdr-sess-acts"),
		}
	} else {
		if wantCompactNew {
			needNewW := newBtnW
			addNewSep := len(voiceNodes) > 0 || effortNode != nil
			if addNewSep {
				needNewW += 1 + hdrGap
			}
			if canAddRight(needNewW, usedRightW > 0) {
				if addNewSep {
					newNodes = append(newNodes, keyedNode("hdr-new-sep", m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).NoWrapText().Fixed())))
				}
				newNodes = append(newNodes, newBtnNode)
				centerTracker.seen("chat-new-btn")
				consumeRight(needNewW, usedRightW > 0)
			}
		}
		if wantSessActions && canAddRight(sessClusterW, usedRightW > 0) {
			consumeRight(sessClusterW, usedRightW > 0)
			centerTracker.seen("chat-pin-btn")
			centerTracker.seen("chat-rename-btn")
			centerTracker.seen("chat-fork-btn")
			centerTracker.seen("chat-del-btn")
			sessActionsNodes = []m.Node{
				keyedNode("hdr-sess-sep", m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).NoWrapText().Fixed())),
				m.HStack(buildSessActionBtns(false)...).Gap(textActionGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key("hdr-sess-acts"),
			}
		}
	}

	var hdrActions []m.Node
	if jumpNode != nil {
		hdrActions = append(hdrActions, keyedNode("hdr-jump", jumpNode))
	}
	if modelNode != nil {
		hdrActions = append(hdrActions, keyedNode("hdr-model", modelNode))
	}
	if effortNode != nil {
		hdrActions = append(hdrActions, keyedNode("hdr-effort", effortNode))
	}
	for i, vn := range voiceNodes {
		hdrActions = append(hdrActions, keyedNode(fmt.Sprintf("hdr-voice-%d", i), vn))
	}
	if len(newNodes) > 0 {
		hdrActions = append(hdrActions, newNodes...)
	}
	if len(sessActionsNodes) > 0 {
		hdrActions = append(hdrActions, sessActionsNodes...)
	}
	if stopNode != nil {
		hdrActions = append(hdrActions, keyedNode("hdr-stop", stopNode))
	}

	var titleParts []m.Node
	if isPinned {
		titleParts = append(titleParts, keyedNode("hdr-pin-star", m.Text("*", m.NewStyle().FGColor(th.Warning).Bold().NoWrapText().Fixed())))
	}
	titleParts = append(titleParts, keyedNode("hdr-title", m.Text(headerTitle, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate())))
	if active.Busy {
		leftBudget := centerW - 2*L.PaneX
		if usedRightW > 0 {
			leftBudget -= usedRightW + L.GapCol
		}
		pinW := 0
		if isPinned {
			pinW = 1 + L.GapInline
		}
		titleNeed := min(m.StringWidth(headerTitle), 14)
		if centerW < 100 {
			titleNeed = min(m.StringWidth(headerTitle), 10)
		}
		maxActW := 16
		if centerW < 100 {
			maxActW = 10
		}
		spinBudget := leftBudget - pinW - titleNeed - L.GapInline - 2
		maxActW = min(maxActW, spinBudget)
		if maxActW >= 3 {
			actLbl := m.Truncate(cmp.Or(oneLine(state.CleanText(active.Activity), 0), "thinking"), maxActW, "…")
			titleParts = append(titleParts, keyedNode("hdr-spinner", m.Spinner(m.SpinnerProps{Label: actLbl, Role: m.RolePrimary, Style: m.NewStyle().Fixed()})))
		} else if leftBudget-pinW-L.GapInline >= 6 {
			titleParts = append(titleParts, keyedNode("hdr-spinner", m.Spinner(m.SpinnerProps{Role: m.RolePrimary, Style: m.NewStyle().Fixed()})))
		}
	}

	chatHeader := keyedNode("chat-hdr", paneHeader(L, th,
		m.HStack(titleParts...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
		m.HStack(hdrActions...).Gap(hdrGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
	))

	// Composer sizing is budgeted first so the composer is never clipped off short viewports (80x24).
	sendLabel := "Send"
	if active.Busy {
		sendLabel = "Steer"
	}
	sendDisabled := strings.TrimSpace(draft) == ""
	sendBtnW := max(7, m.StringWidth(sendLabel)+4)
	composerBoxW := max(16, centerW-2*L.PaneX-sendBtnW-L.GapInline)
	// Account for outer rounded border (2) and horizontal inset padding (2).
	taAvailW := max(8, composerBoxW-4)
	composerBottomPad := 0
	if winH >= 30 {
		composerBottomPad = 1
	}
	maxComposerRows := 6
	if winH <= 30 {
		maxComposerRows = 4
	}
	composerBudget := max(3, (winH-6)/3)
	maxComposerRows = max(1, min(maxComposerRows, composerBudget-2-composerBottomPad))
	totalDraftLines := wrappedLines(draft, taAvailW)
	taRows := max(1, min(maxComposerRows, totalDraftLines))
	framedRows := taRows
	sendPadBottom := 1

	topPad := max(1, L.PaneY)
	bottomPad := max(1, L.PaneY)
	composerBoxH := framedRows + 2

	// Budget secondary composer strips against the vertical space above the composer (leaving at
	// least 1 row for the transcript). When an interactive Approval or Questions dock is active on
	// compact heights (winH <= 26), suppress secondary strips so the Ask dock and composer never clip.
	hasApproval := len(active.Approvals) > 0
	hasQuestions := !hasApproval && hasUnansweredQuestions(active.Questions)
	hasAsk := hasApproval || hasQuestions
	totalAboveComposer := max(0, winH-6-composerBoxH-composerBottomPad-1)
	stripBudget := totalAboveComposer
	if hasAsk {
		if winH <= 26 {
			stripBudget = 0
		} else {
			askReserve := min(totalAboveComposer, 2+L.GapBlock+5)
			stripBudget = max(0, totalAboveComposer-askReserve)
		}
	}
	remStripBudget := stripBudget

	// Live voice partial transcription preview strip above the composer.
	var voicePartialStrip m.Node
	voicePartialH := 0
	if partial := strings.TrimSpace(state.CleanText(voice.Partial)); partial != "" && remStripBudget > 0 {
		voicePartialStrip, voicePartialH = renderVoicePartialStrip(voice.Stage, partial, centerW, remStripBudget, L, th, p.app, focusPrimaryInput, centerTracker)
		remStripBudget = max(0, remStripBudget-voicePartialH)
	}

	// Compact queued messages strip above the composer.
	var queueStrip m.Node
	queueH := 0
	if active.Queue != nil && len(active.Queue.GetMessages()) > 0 && remStripBudget > 0 {
		queueStrip, queueH = renderQueueStrip(active.Queue, centerW, winH, remStripBudget, L, th, p.app, link.ProfileSwitchSeq, focusPrimaryInput, centerTracker)
		remStripBudget = max(0, remStripBudget-queueH)
	}

	// Staged attachments strip above the composer with per-item detach buttons.
	var attachedStrip m.Node
	attachedH := 0
	if len(active.Attached) > 0 && remStripBudget > 0 {
		attachedStrip, attachedH = renderAttachedStrip(active.Attached, centerW, remStripBudget, L, th, p.app, link.ProfileSwitchSeq, focusPrimaryInput, centerTracker)
	}

	// Docked interactive Ask panel (tool approvals or clarifying questions), bounded against
	// actual remaining rows after transcript padding, composer, and strips without hard-flooring
	// past remaining height. Collapse transcript vertical padding when tight so pending approvals
	// retain Allow/Deny button rows without clipping the composer off 80x24.
	remBeforeAsk := max(0, winH-6-topPad-bottomPad-composerBoxH-composerBottomPad-queueH-attachedH-voicePartialH)
	if remBeforeAsk < 6 || (hasAsk && remBeforeAsk < 7) {
		topPad = 0
		bottomPad = 0
		remBeforeAsk = max(0, winH-6-composerBoxH-composerBottomPad-queueH-attachedH-voicePartialH)
	}
	askMaxH := 0
	if hasAsk && remBeforeAsk > 0 {
		minAskNeed := 2 + L.GapBlock + 2
		askMaxH = min(remBeforeAsk, max(minAskNeed, remBeforeAsk-2))
		if remBeforeAsk > 1 && askMaxH >= remBeforeAsk {
			askMaxH = remBeforeAsk - 1
		}
		minAskH := 4
		if hasQuestions && curQuestionNeedsFooter {
			minAskH = 5
		}
		if askMaxH < minAskH {
			askMaxH = 0
		}
	}
	var askDock m.Node
	askH := 0
	askTracker := &chatFocusTracker{target: askFocusedIDRef.Current}
	onAskDockFocus := func(focused bool, id string) {
		if focused {
			markChatPaneFocus()
			askFocusedIDRef.Current = id
		} else {
			askFocusedIDRef.Current = ""
		}
		askDockFocusedRef.Current.Store(focused)
	}
	if askMaxH > 0 {
		if hasApproval {
			curDenyID := active.Approvals[0].GetId()
			curDenyReason := ""
			if denyDraft.id == curDenyID {
				curDenyReason = denyDraft.text
			}
			setCurDenyReason := func(v string) {
				updateDenyDraft(func(denyReasonDraft) denyReasonDraft {
					return denyReasonDraft{id: curDenyID, text: v}
				})
			}
			clearDenyIfCurrent := func(apID string) {
				updateDenyDraft(func(prev denyReasonDraft) denyReasonDraft {
					if prev.id != apID {
						return prev
					}
					return denyReasonDraft{id: apID}
				})
			}
			askDock, askH = renderApprovalDock(active.Approvals[0], len(active.Approvals), centerW, askMaxH, L, th, curDenyReason, setCurDenyReason, clearDenyIfCurrent, onAskDockFocus, askTracker, p.app, link.ProfileSwitchSeq)
		} else if hasQuestions {
			curQInput := ""
			var curQMulti map[string]bool
			if curQuestionKey != "" && qDraft.key == curQuestionKey {
				curQInput = qDraft.text
				curQMulti = qDraft.multi
			}
			setCurQInput := func(v string) {
				updateQDraft(func(prev questionInputDraft) questionInputDraft {
					if prev.key != curQuestionKey {
						return questionInputDraft{key: curQuestionKey, text: v}
					}
					prev.text = v
					return prev
				})
			}
			setCurQMulti := func(next map[string]bool) {
				updateQDraft(func(prev questionInputDraft) questionInputDraft {
					if prev.key != curQuestionKey {
						return questionInputDraft{key: curQuestionKey, multi: next}
					}
					prev.multi = next
					return prev
				})
			}
			clearQuestionIfCurrent := func(qKey string) {
				updateQDraft(func(prev questionInputDraft) questionInputDraft {
					if prev.key != qKey {
						return prev
					}
					return questionInputDraft{key: qKey}
				})
			}
			askDock, askH = renderQuestionsDock(active.Questions, curQuestionKey, centerW, askMaxH, L, th, curQInput, setCurQInput, clearQuestionIfCurrent, curQMulti, setCurQMulti, onAskDockFocus, askTracker, p.app, link.ProfileSwitchSeq)
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		if askMaxH <= 0 && askDockFocusedRef.Current.Swap(false) {
			askFocusedIDRef.Current = ""
			if !anyChatModalOpen && !anyUIModalOpen() && !sideFocusedRef.Current.Load() && !inspFocusedRef.Current.Load() && appHandle.SetFocus != nil {
				appHandle.SetFocus("chat-composer")
			}
		}
		return nil
	}, askMaxH <= 0)
	openQKey := ""
	if hasOpenQuestion && askMaxH > 0 {
		openQKey = curQuestionKey
	}
	openQMountedRef.Current.Store(openQKey != "")
	chatOpenQMounted.Store(openQKey != "")
	// Hand focus cleanly across approval arrivals preempting a focused clarifying question,
	// multi-approval transitions (ap1 -> ap2), and when the final pending approval finishes
	// (to any underlying question dock or composer) before focus.repair() can wrap to nav-chat.
	prevApprovalIDRef := m.UseRef(c, topApprovalID)
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		prev := prevApprovalIDRef.Current
		prevApprovalIDRef.Current = topApprovalID
		if prev == topApprovalID || (prev == "" && !askDockFocusedRef.Current.Load()) || anyChatModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if sideFocusedRef.Current.Load() || inspFocusedRef.Current.Load() {
			return nil
		}
		if topApprovalID != "" {
			if askDockFocusedRef.Current.Load() && askMaxH > 0 && topApprovalFocusID != "" {
				askFocusedIDRef.Current = topApprovalFocusID
				appHandle.SetFocus(topApprovalFocusID)
			}
		} else if askDockFocusedRef.Current.Swap(false) {
			if curQuestionKey != "" && curQuestionClosedFocusID != "" && askMaxH > 0 {
				askDockFocusedRef.Current.Store(true)
				askFocusedIDRef.Current = curQuestionClosedFocusID
				appHandle.SetFocus(curQuestionClosedFocusID)
			} else {
				askFocusedIDRef.Current = ""
				focusPrimaryInput()
			}
		}
		return nil
	}, topApprovalID, topApprovalFocusID, askMaxH > 0, curQuestionKey, curQuestionClosedFocusID)
	// Rescue focus before focus.repair() if any dynamic askDock subcontrol (preview/question
	// scrollview, deny reason input, or disabling submit button) unmounts while focused.
	askNeedsRescue := askTracker.target != "" && !askTracker.found
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		if !askNeedsRescue || !askDockFocusedRef.Current.Load() || askFocusedIDRef.Current == "" || anyChatModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if sideFocusedRef.Current.Load() || inspFocusedRef.Current.Load() {
			return nil
		}
		askFocusedIDRef.Current = ""
		if askMaxH > 0 && hasApproval && topApprovalFocusID != "" {
			askFocusedIDRef.Current = topApprovalFocusID
			appHandle.SetFocus(topApprovalFocusID)
		} else if askMaxH > 0 && hasQuestions {
			if openQKey != "" {
				askFocusedIDRef.Current = "q-input"
				appHandle.SetFocus("q-input")
			} else if curQuestionClosedFocusID != "" {
				askFocusedIDRef.Current = curQuestionClosedFocusID
				appHandle.SetFocus(curQuestionClosedFocusID)
			} else {
				askDockFocusedRef.Current.Store(false)
				appHandle.SetFocus("chat-composer")
			}
		} else {
			askDockFocusedRef.Current.Store(false)
			appHandle.SetFocus("chat-composer")
		}
		return nil
	}, askNeedsRescue, askTracker.target, topApprovalID, topApprovalFocusID, askMaxH > 0, openQKey, curQuestionClosedFocusID)
	// Focus q-input once when an open question mounts or arrives while the chat center owns focus,
	// and hand focus off cleanly when a focused question dock advances to a closed choices question.
	didInitQFocusRef := m.UseRef(c, false)
	prevOpenQKeyRef := m.UseRef(c, openQKey)
	prevQKeyForFocusRef := m.UseRef(c, curQuestionKey)
	prevAskMaxHRef := m.UseRef(c, askMaxH)
	prevHasApprForQRef := m.UseRef(c, topApprovalID != "")
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		didInit := didInitQFocusRef.Current
		didInitQFocusRef.Current = true
		prevOpen := prevOpenQKeyRef.Current
		prevOpenQKeyRef.Current = openQKey
		prevQKey := prevQKeyForFocusRef.Current
		prevQKeyForFocusRef.Current = curQuestionKey
		prevMaxH := prevAskMaxHRef.Current
		prevAskMaxHRef.Current = askMaxH
		prevHasAppr := prevHasApprForQRef.Current
		prevHasApprForQRef.Current = topApprovalID != ""
		if anyChatModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if sideFocusedRef.Current.Load() || inspFocusedRef.Current.Load() {
			return nil
		}
		wasResizeReveal := didInit && prevMaxH <= 0 && askMaxH > 0 && prevQKey == curQuestionKey && prevHasAppr == (topApprovalID != "")
		centerOwnsFocus := !didInit || centerFocusedRef.Current.Load() || askDockFocusedRef.Current.Load()
		if openQKey != "" {
			if (!didInit || (prevOpen != openQKey && !wasResizeReveal)) && centerOwnsFocus {
				appHandle.SetFocus("q-input")
			}
		} else if !didInit {
			appHandle.SetFocus("chat-composer")
		} else if (prevOpen != "" || (prevQKey != "" && prevQKey != curQuestionKey)) && curQuestionKey != "" && topApprovalID == "" && askMaxH > 0 && curQuestionClosedFocusID != "" && askDockFocusedRef.Current.Load() {
			appHandle.SetFocus(curQuestionClosedFocusID)
		}
		return nil
	}, openQKey, curQuestionKey, topApprovalID == "", curQuestionClosedFocusID)

	// Live '/' slash command and '@' reference autocomplete popup strictly above the composer,
	// budgeted after composer, strips, and any active Ask dock so composer is never clipped.
	effCaret := clampRuneStart(draft, caretByte)
	acPrefix := draft[:effCaret]
	curAcKind, _, _ := detectCompletionQuery(acPrefix)
	acFresh := ac.forPrefix == acPrefix
	acOpen := composerActive && len(ac.items) > 0 && ac.kind != "" && curAcKind != "" && curAcKind == ac.kind && acPrefix != acDismissedRef.Current
	clampedAcIdx := -1
	if len(ac.items) > 0 {
		if ac.idx >= 0 && ac.idx < len(ac.items) && ac.items[ac.idx].Insert != "" {
			clampedAcIdx = ac.idx
		} else {
			clampedAcIdx = firstSelectableAcIdx(ac.items)
		}
	}
	exactSubmit := false
	if acOpen && effCaret == len(draft) {
		if !acFresh {
			if curAcKind == "slash" {
				exactSubmit = canFastSubmitSlash(draft, ac, clampedAcIdx, slashMetaMap)
			}
		} else if clampedAcIdx >= 0 && clampedAcIdx < len(ac.items) {
			sel := ac.items[clampedAcIdx]
			if sel.Insert != "" {
				switch ac.kind {
				case "slash":
					if !sel.NeedsArg {
						replaced := computeCompletedText(acPrefix, ac.kind, ac.from, sel.Insert)
						exactSubmit = strings.EqualFold(strings.TrimSpace(acPrefix), strings.TrimSpace(replaced))
					}
				case "ref":
					replaced := computeCompletedText(acPrefix, ac.kind, ac.from, sel.Insert)
					keepOpen := strings.HasSuffix(replaced, ":") || strings.HasSuffix(replaced, "/")
					exactSubmit = !keepOpen && strings.EqualFold(strings.TrimSpace(acPrefix), strings.TrimSpace(replaced))
				}
			}
		}
	}
	var acPopup m.Node
	acH := 0
	acVisRows := 0
	if acOpen {
		maxAcRows := 6
		if winH <= 24 {
			maxAcRows = 3
		} else if winH <= 28 {
			maxAcRows = 4
		}
		acBudgetRows := max(0, winH-6-topPad-bottomPad-1-composerBoxH-composerBottomPad-queueH-attachedH-voicePartialH-askH-5)
		maxAcRows = min(maxAcRows, acBudgetRows)
		if maxAcRows < 1 {
			acOpen = false
			acTopRef.Current = 0
		} else {
			acVisRows = min(maxAcRows, len(ac.items))
			acHasScroll := len(ac.items) > acVisRows && acVisRows >= 2
			acRightPad := 0
			if acHasScroll {
				acRightPad = L.ScrollGap
			}
			acInnerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
			acQuery := completionHighlightQuery(ac.forPrefix, ac.kind, ac.from)
			maxLblW := 0
			for _, it := range ac.items {
				if w := m.StringWidth(it.Label); w > maxLblW {
					maxLblW = w
				}
			}
			labelCap := 24
			if ac.kind == "ref" {
				labelCap = min(28, max(18, acInnerW*30/100))
			}
			labelW := max(12, min(labelCap, maxLblW))
			if acInnerW > 0 {
				labelW = min(labelW, max(12, acInnerW*40/100))
			}
			hdrTitle := "Commands"
			if ac.kind == "ref" {
				hdrTitle = "References"
			}
			selectableCount := 0
			for _, it := range ac.items {
				if it.Insert != "" {
					selectableCount++
				}
			}
			acHintBudget := acInnerW - m.StringWidth(hdrTitle) - L.GapCol
			var hdrHint string
			if selectableCount == 0 {
				hdrHint = pickFitHint(acHintBudget, "hint · esc close", "hint · esc", "esc")
			} else {
				matchLbl := fmt.Sprintf("%d matches", selectableCount)
				if selectableCount == 1 {
					matchLbl = "1 match"
				}
				if exactSubmit {
					enterVerb := "run"
					if ac.kind == "ref" {
						enterVerb = "send"
					}
					if selectableCount > 1 {
						hdrHint = pickFitHint(
							acHintBudget,
							matchLbl+" · ↑↓ · tab insert · ⏎ "+enterVerb+" · esc",
							matchLbl+" · tab insert · ⏎ "+enterVerb+" · esc",
							"tab insert · ⏎ "+enterVerb+" · esc",
							matchLbl+" · ⏎ "+enterVerb+" · esc",
							"⏎ "+enterVerb+" · esc",
							matchLbl,
						)
					} else {
						hdrHint = pickFitHint(
							acHintBudget,
							matchLbl+" · tab insert · ⏎ "+enterVerb+" · esc",
							"tab insert · ⏎ "+enterVerb+" · esc",
							matchLbl+" · ⏎ "+enterVerb+" · esc",
							"⏎ "+enterVerb+" · esc",
							matchLbl,
						)
					}
				} else if selectableCount > 1 {
					hdrHint = pickFitHint(
						acHintBudget,
						matchLbl+" · ↑↓ · tab / ⏎ insert · esc",
						matchLbl+" · ↑↓ · ⏎ insert · esc",
						"↑↓ · tab / ⏎ insert · esc",
						matchLbl+" · ⏎ insert · esc",
						"⏎ insert · esc",
						matchLbl,
					)
				} else {
					hdrHint = pickFitHint(
						acHintBudget,
						matchLbl+" · tab / ⏎ insert · esc",
						"tab / ⏎ insert · esc",
						matchLbl+" · ⏎ insert · esc",
						"⏎ insert · esc",
						matchLbl,
					)
				}
			}
			maxAcTop := max(0, len(ac.items)-acVisRows)
			acStart := max(0, min(acTopRef.Current, maxAcTop))
			if clampedAcIdx < 0 {
				acStart = 0
			} else if clampedAcIdx < acStart {
				acStart = clampedAcIdx
			} else if clampedAcIdx >= acStart+acVisRows {
				acStart = clampedAcIdx - acVisRows + 1
			}
			acStart = max(0, min(acStart, maxAcTop))
			acTopRef.Current = acStart
			acEnd := min(len(ac.items), acStart+acVisRows)

			acRows := make([]m.Node, 0, acEnd-acStart)
			for idx := acStart; idx < acEnd; idx++ {
				rowItem := ac.items[idx]
				isHint := rowItem.Insert == ""
				if isHint {
					hintCols := []m.Node{
						m.Text(rowItem.Label, m.NewStyle().W(labelW).Fixed().FGColor(th.FGSecondary).Italic().NoWrapText().Truncate()),
						m.Text(rowItem.Detail, m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Italic().NoWrapText().Truncate()),
					}
					acRows = append(acRows, m.Box(m.Props{
						Key:   rowItem.Key,
						Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, acRightPad+1, 0, 2),
						OnClick: func(ev *m.MouseEvent) {
							ev.StopPropagation()
							focusComposer()
						},
					}, m.HStack(hintCols...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))))
					continue
				}
				selected := idx == clampedAcIdx
				bdgSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()
				if selected {
					bdgSt = bdgSt.FGColor(th.FGHighlight)
				}
				labelAllowFuzzy := false
				detailAllowFuzzy := false
				if acQuery != "" {
					labelQ := acMatchQuery(rowItem.Label, acQuery, ac.kind)
					labelRunes := []rune(rowItem.Label)
					labelExact := len(matchLabelRunes(labelRunes, labelQ, false)) > 0
					detailExact := false
					var detailQ string
					var detailRunes []rune
					if ac.kind == "ref" && rowItem.Detail != "" {
						detailQ = acMatchQuery(rowItem.Detail, acQuery, ac.kind)
						detailRunes = []rune(rowItem.Detail)
						detailExact = len(matchLabelRunes(detailRunes, detailQ, false)) > 0
					}
					if !labelExact && !detailExact {
						if len(matchLabelRunes(labelRunes, labelQ, true)) > 0 {
							labelAllowFuzzy = true
						} else if len(detailRunes) > 0 && len(matchLabelRunes(detailRunes, detailQ, true)) > 0 {
							detailAllowFuzzy = true
						}
					}
				}
				cols := []m.Node{
					renderAcLabel(rowItem.Label, acQuery, ac.kind, labelW, true, labelAllowFuzzy, selected, th),
					renderAcDetail(rowItem.Detail, acQuery, ac.kind, detailAllowFuzzy, selected, th),
				}
				if rowItem.Badge != "" && !strings.EqualFold(rowItem.Badge, hdrTitle) && acInnerW >= 54 {
					cols = append(cols, m.Text(rowItem.Badge, bdgSt))
				}
				rowSt := m.NewStyle().WPct(100).H(1).Fixed()
				rowSt.MouseShape = m.MouseShapePointer
				acRows = append(acRows, m.Box(m.Props{
					Key:   rowItem.Key,
					Style: rowSt,
					OnClick: func(ev *m.MouseEvent) {
						ev.StopPropagation()
						curDraft := draftRef.Current
						if acFresh && ac.forPrefix == curDraft[:currentCaretPos()] {
							acceptCompletion(rowItem, true)
						} else {
							focusComposer()
						}
					},
				}, listRowFocusPad(L, th, selected, true, 0, acRightPad,
					m.HStack(cols...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				)))
			}

			// Render autocomplete rows in a plain non-focusable stack so the popup never enters
			// the keyboard Tab ring while chat-composer remains the sole keyboard owner.
			acRowCol := m.VStack(acRows...).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).H(acVisRows).Clip())
			var acListParts []m.Node
			acListParts = append(acListParts, acRowCol)
			if acHasScroll {
				total := len(ac.items)
				limit := total - acVisRows
				thumbH := min(acVisRows-1, max(1, (acVisRows*acVisRows+total/2)/total))
				travel := acVisRows - thumbH
				thumbStart := max(0, min(travel, (acStart*travel+limit/2)/limit))
				if travel >= 2 && acStart > 0 && acStart < limit {
					thumbStart = max(1, min(travel-1, thumbStart))
				}
				colMarks := func(rows int) string {
					if rows <= 1 {
						return "▎"
					}
					return strings.Repeat("▎\n", rows-1) + "▎"
				}
				runSt := m.NewStyle().W(1).NoWrapText().IgnorePointer().Fixed()
				acListParts = append(acListParts, m.Box(m.Props{
					Style: m.NewStyle().W(1).H(acVisRows).Fixed().Clip().IgnorePointer(),
				},
					m.Text(colMarks(acVisRows), runSt.H(acVisRows).FGColor(th.BorderDisabled)),
					m.Text(colMarks(thumbH), runSt.H(thumbH).Absolute().TopOffset(thumbStart).LeftOffset(0).FGColor(th.Primary)),
				))
			}
			acList := m.Box(m.Props{
				Style: m.NewStyle().WPct(100).H(acVisRows).Fixed().Row(),
				OnWheel: func(ev *m.MouseEvent) {
					switch ev.Action {
					case m.MouseWheelUp:
						ev.StopPropagation()
						ev.PreventDefault()
						if next := nextSelectableAcIdx(ac.items, clampedAcIdx, -1); next >= 0 {
							setAcIdx(next)
						}
					case m.MouseWheelDown:
						ev.StopPropagation()
						ev.PreventDefault()
						if next := nextSelectableAcIdx(ac.items, clampedAcIdx, 1); next >= 0 {
							setAcIdx(next)
						}
					}
				},
			}, acListParts...)
			acPopup = m.Box(m.Props{
				Key:   "chat-ac",
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
			}, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Col().GapAll(0).
					WithBorder(m.BorderRounded).WithBorderColor(th.Border),
			},
				m.HStack(
					m.Text(hdrTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()),
					m.Text(hdrHint, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
				).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).PadXY(L.CardX, 0)),
				m.Divider(),
				m.Box(m.Props{
					Style: m.NewStyle().WPct(100).PadXY(L.CardX, 0),
				}, acList),
			))
			acH = acVisRows + 5
		}
	} else {
		acTopRef.Current = 0
	}

	acNeedsArgBlock := lookupSlashCommandMeta(draft, slashMetaMap).needsArg
	sendVariant := m.ButtonSolid
	sendRole := m.RolePrimary
	if sendDisabled || acNeedsArgBlock || (acOpen && (clampedAcIdx >= 0 || !acFresh) && !exactSubmit) {
		sendVariant = m.ButtonFlat
		sendRole = m.RoleDefault
	}

	// Fixed chrome is topBar (2) + chatHeader (2) + footer (2) = 6 rows.
	vpH := max(1, winH-6-composerBoxH-composerBottomPad-topPad-bottomPad-askH-queueH-attachedH-voicePartialH-acH)
	pageRows := max(2, vpH-2)

	// Memoize VirtualViewport's EstimateHeight callback on layout and expansion deps so composer
	// typing, hover, caret movement, and spinner ticks never re-index the transcript every frame.
	estimateHeight := m.UseMemo(c, func() func(chatItem, int) int {
		totalItems := len(items)
		return func(it chatItem, width int) int {
			w := vpInnerW
			if it.Kind == itemWelcome && totalItems == 1 {
				w = max(16, width-L.PaneX)
			} else if width > 0 {
				w = min(vpInnerW, max(16, width-vpScrollGap))
			}
			return estimateChatItemHeight(it, w, L, link, winW, vpH, true, expandedReas, expandedTools, totalItems)
		}
	}, vpInnerW, vpScrollGap, L, link.Phase, link.SetupDue, vpH, expandedRev, len(items))

	itemEstH := func(idx int) int {
		if idx < 0 || idx >= len(items) {
			return 1
		}
		return estimateHeight(items[idx], 0)
	}

	scrollTranscriptPageUp := func() {
		if vpRef.Current == nil || len(items) == 0 {
			return
		}
		lastEndItemRef.Current = -1
		curIdx := max(0, min(firstVisRef.Current, len(items)-1))
		curOff := max(0, scrollOffsetRef.Current)
		isAtBottom := atBottomRef.Current
		if vpRef.Current.AtBottom != nil {
			isAtBottom = vpRef.Current.AtBottom()
		}
		if isAtBottom {
			rem := vpH
			idx := len(items) - 1
			off := 0
			for idx >= 0 {
				h := max(1, itemEstH(idx))
				if h >= rem {
					off = h - rem
					break
				}
				rem -= h
				if idx == 0 {
					off = 0
					break
				}
				idx--
			}
			curIdx = max(0, idx)
			curOff = max(0, off)
		}
		curH := itemEstH(curIdx)
		prevIdx, prevOff := firstVisRef.Current, scrollOffsetRef.Current
		wasBottom := isAtBottom
		didMoveUp := func() bool {
			nowAtBottom := vpRef.Current.AtBottom != nil && vpRef.Current.AtBottom()
			if wasBottom {
				return !nowAtBottom
			}
			return firstVisRef.Current < prevIdx || (firstVisRef.Current == prevIdx && scrollOffsetRef.Current < prevOff)
		}
		if curOff > 0 {
			centerOff := max(0, (curH-vpH)/2)
			if centeredItemRef.Current != curIdx && curOff > centerOff+1 && curOff > pageRows && curH > vpH*2 {
				centeredItemRef.Current = curIdx
				vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignCenter)
				if didMoveUp() {
					return
				}
				centeredItemRef.Current = -1
			}
			centeredItemRef.Current = -1
			if curOff >= max(2, pageRows/2) {
				vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignStart)
				if didMoveUp() || curIdx == 0 {
					return
				}
				// ScrollAlignStart did not move up (e.g. overestimated tall item height at bottom);
				// discard curOff so the backward walk covers a full page instead of stalling on 1 item.
				curOff = 0
			}
		}
		centeredItemRef.Current = -1
		sum := curOff
		target := curIdx
		for target > 0 {
			target--
			sum += itemEstH(target)
			if sum >= pageRows {
				break
			}
		}
		for {
			vpRef.Current.ScrollToIndex(target, m.ScrollAlignStart)
			if didMoveUp() || target == 0 {
				return
			}
			target--
		}
	}

	scrollTranscriptPageDown := func() {
		if vpRef.Current == nil || len(items) == 0 {
			return
		}
		isAtBottom := atBottomRef.Current
		if vpRef.Current.AtBottom != nil {
			isAtBottom = vpRef.Current.AtBottom()
		}
		if isAtBottom {
			scrollTranscriptEnd()
			return
		}
		curIdx := max(0, min(firstVisRef.Current, len(items)-1))
		curOff := max(0, scrollOffsetRef.Current)
		curH := itemEstH(curIdx)
		remCur := max(0, curH-curOff)
		prevIdx, prevOff := firstVisRef.Current, scrollOffsetRef.Current
		if remCur > vpH && lastEndItemRef.Current != curIdx {
			centerOff := max(0, (curH-vpH)/2)
			if centeredItemRef.Current != curIdx && curOff < centerOff-1 && curH > vpH*2 {
				centeredItemRef.Current = curIdx
				vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignCenter)
				if firstVisRef.Current > prevIdx || (firstVisRef.Current == prevIdx && scrollOffsetRef.Current > prevOff) {
					return
				}
				centeredItemRef.Current = -1
			}
			centeredItemRef.Current = -1
			if curIdx == len(items)-1 {
				scrollTranscriptEnd()
				return
			}
			lastEndItemRef.Current = curIdx
			vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignEnd)
			if firstVisRef.Current > prevIdx || (firstVisRef.Current == prevIdx && scrollOffsetRef.Current > prevOff) {
				return
			}
			lastEndItemRef.Current = -1
			vpRef.Current.ScrollToIndex(curIdx+1, m.ScrollAlignStart)
			return
		}
		centeredItemRef.Current = -1
		lastEndItemRef.Current = -1
		if curIdx >= len(items)-1 {
			scrollTranscriptEnd()
			return
		}
		sum := max(1, remCur)
		target := curIdx + 1
		for target < len(items)-1 && sum < pageRows {
			h := itemEstH(target)
			if sum+h > pageRows && target > curIdx+1 {
				break
			}
			sum += h
			target++
		}
		if target >= len(items)-1 {
			lastH := itemEstH(len(items) - 1)
			if lastH > vpH && curIdx < len(items)-1 {
				vpRef.Current.ScrollToIndex(len(items)-1, m.ScrollAlignStart)
				return
			}
			scrollTranscriptEnd()
			return
		}
		vpRef.Current.ScrollToIndex(target, m.ScrollAlignStart)
	}

	lastItemVisible := func(first, offset int) bool {
		if len(items) <= 1 || first >= len(items)-1 {
			if len(items) == 0 {
				return true
			}
			lastH := itemEstH(len(items) - 1)
			return max(0, lastH-max(0, offset)) <= vpH
		}
		rem := -max(0, offset)
		for i := max(0, first); i < len(items); i++ {
			rem += itemEstH(i)
			if rem > vpH {
				return false
			}
		}
		return true
	}

	// Keep the transcript pinned to the bottom across terminal resizes and pane toggles when it was at bottom
	// or when the last item is already within the visible range. Run in UseLayoutEffect using the pre-layout
	// bottom snapshot so child viewport OnAtBottom(false) layout callbacks cannot clobber wasAtBottom.
	m.UseLayoutEffect(c, func() m.Cleanup {
		prev := prevDimsRef.Current
		if prev[3] < 0 {
			prevDimsRef.Current = [4]int{winW, winH, centerW, vpH}
			return nil
		}
		if prev[0] == winW && prev[1] == winH && prev[2] == centerW && prev[3] == vpH {
			return nil
		}
		wasAtBottom := preLayoutAtBottomRef.Current || atBottomRef.Current
		prevDimsRef.Current = [4]int{winW, winH, centerW, vpH}
		if vpRef.Current == nil || !hasTranscript {
			setBottomState(true)
			return nil
		}
		nowAtBottom := false
		if vpRef.Current.AtBottom != nil {
			nowAtBottom = vpRef.Current.AtBottom()
		} else {
			nowAtBottom = lastItemVisible(firstVisRef.Current, scrollOffsetRef.Current)
		}
		if wasAtBottom || nowAtBottom {
			scrollTranscriptEnd()
		}
		return nil
	}, winW, winH, centerW, vpH)

	// Virtualized transcript viewport (anchored scroll, zero bleed).
	toggleMap := func(cur map[string]bool, set func(map[string]bool), k string) {
		next := make(map[string]bool, len(cur)+1)
		for key, v := range cur {
			next[key] = v
		}
		next[k] = !cur[k]
		set(next)
	}

	if vpRangeRef.Current.valid && vpRangeRef.Current.sessID != active.ID {
		vpRangeRef.Current = chatVPRange{}
	}
	transcript := m.VirtualViewport(m.VirtualViewportProps[chatItem]{
		ID:        "chat-vp-" + cmp.Or(active.ID, "new"),
		Items:     items,
		ItemKey:   func(it chatItem) string { return it.Key },
		FollowEnd: true,
		Overscan:  6,
		HandleRef: vpRef,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Clip(),
		OnScroll: func(first, offset int) {
			firstVisRef.Current = first
			scrollOffsetRef.Current = offset
			if first != centeredItemRef.Current || offset == 0 {
				centeredItemRef.Current = -1
			}
			if first != lastEndItemRef.Current || offset == 0 {
				lastEndItemRef.Current = -1
			}
			atEnd := false
			if vpRef.Current != nil && vpRef.Current.AtBottom != nil {
				atEnd = vpRef.Current.AtBottom()
			} else {
				atEnd = lastItemVisible(first, offset)
			}
			if atEnd {
				centeredItemRef.Current = -1
				setBottomState(true)
			} else if atBottomRef.Current {
				setBottomState(false)
			}
		},
		OnRangeChange: func(start, end int) {
			s := max(0, min(start, len(items)))
			e := max(s, min(end, len(items)))
			vpRangeRef.Current = chatVPRange{
				sessID: active.ID,
				start:  s,
				end:    e,
				valid:  true,
			}
			if tid := centerFocusedIDRef.Current; isTranscriptItemButtonID(tid) &&
				centerFocusedRef.Current.Load() &&
				!anyChatModalOpen && !anyUIModalOpen() &&
				!sideFocusedRef.Current.Load() && !inspFocusedRef.Current.Load() && !askDockFocusedRef.Current.Load() {
				present := false
				for i := s; i < e && !present; i++ {
					markTranscriptItemButtons(items[i], link, len(items), func(id string) {
						if id == tid {
							present = true
						}
					})
				}
				if !present {
					centerFocusedIDRef.Current = ""
					focusPrimaryInput()
				}
			}
			if len(items) > 0 && (firstVisRef.Current < start || firstVisRef.Current >= end) {
				if start == 0 {
					firstVisRef.Current = 0
				} else {
					firstVisRef.Current = min(len(items)-1, start+6)
				}
				scrollOffsetRef.Current = 0
				centeredItemRef.Current = -1
				lastEndItemRef.Current = -1
			}
			if vpRef.Current != nil && vpRef.Current.AtBottom != nil {
				if vpRef.Current.AtBottom() && !atBottomRef.Current {
					setBottomState(true)
				}
				return
			}
			if len(items) > 0 && end >= len(items) && lastItemVisible(firstVisRef.Current, scrollOffsetRef.Current) {
				if !atBottomRef.Current {
					setBottomState(true)
				}
			}
		},
		OnAtBottom: func(b bool) {
			if !b && vpRef.Current != nil && vpRef.Current.AtBottom != nil && vpRef.Current.AtBottom() {
				b = true
			}
			setBottomState(b)
		},
		EstimateHeight: estimateHeight,
		RenderItem: func(it chatItem, idx int) m.Node {
			var body m.Node
			switch it.Kind {
			case itemWelcome:
				body = renderWelcome(L, th, link, effModel, winW, vpH, p.openSetup, p.openProviders, nil)
			case itemNotice:
				if it.IsMarkdown {
					body = m.Markdown(m.MarkdownProps{Content: it.Text})
				} else {
					body = m.Box(m.Props{
						Style: m.NewStyle().WPct(100).
							WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border).
							PadTRBL(0, 0, 0, 1),
					}, m.Text(it.Text, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
			case itemHelpHeading:
				hd := m.Text(it.Title, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText())
				if it.HasDivider {
					body = m.VStack(m.Divider(), hd).Gap(0).Style(m.NewStyle().WPct(100))
				} else {
					body = hd
				}
			case itemHelpCmd:
				body = renderHelpCmdRow(it, vpInnerW, L, th)
			case itemPosted, itemExtensionCard:
				body = cardBox(L, th, true,
					m.Text(cmp.Or(it.Title, "Extension"), m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()),
					m.Markdown(m.MarkdownProps{Content: it.Text}),
				)
			case itemUser:
				// Keep BorderLeft on an uncolored outer wrapper so BGSecondary never bleeds onto the border.
				userBox := m.Box(m.Props{
					Style: m.NewStyle().WPct(100).
						WithBorder(m.BorderHeavy, m.BorderLeft).WithBorderColor(th.Primary),
				}, m.Box(m.Props{
					Style: m.NewStyle().WPct(100).Col().BGColor(th.BGSecondary).PadXY(L.CardX, 0),
				},
					m.Text("You", m.NewStyle().FGColor(th.Primary).Bold().NoWrapText()),
					m.Text(it.Text, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
				))
				if warn := renderInjectionBanner(it.Injections, th); warn != nil {
					body = m.VStack(userBox, warn).Gap(0).Style(m.NewStyle().WPct(100))
				} else {
					body = userBox
				}
			case itemReasoning:
				open := expandedReas[it.Key]
				caret := "▸"
				if open {
					caret = "▾"
				}
				lbl := fmt.Sprintf("%s Thought · %s", caret, humanChars(len(it.Text)))
				toggleRow := m.HStack(
					flushTextBtn("reas-"+it.Key, lbl, th.FGSecondary, func() {
						toggleMap(expandedReas, setExpandedReas, it.Key)
						bumpExpandedRev(func(n uint64) uint64 { return n + 1 })
					}),
				).Style(m.NewStyle().WPct(100))
				if !open {
					body = toggleRow
				} else {
					body = m.VStack(
						toggleRow,
						m.Box(m.Props{
							Style: m.NewStyle().WPct(100).WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border).PadTRBL(0, 0, 0, 2),
						}, m.Text(it.Text, m.NewStyle().FGColor(th.FGSecondary).Italic().WrapMode(m.WrapWord))),
					).Gap(0)
				}
			case itemAssistantText:
				md := m.Markdown(m.MarkdownProps{Content: it.Text})
				if warn := renderInjectionBanner(it.Injections, th); warn != nil {
					body = m.VStack(warn, md).Gap(0).Style(m.NewStyle().WPct(100))
				} else {
					body = md
				}
			case itemToolCall:
				body = renderToolCallRow(it.Key, it.Call, it.Result, it.Progress, it.Risk, L, th, expandedTools[it.Key], func() {
					toggleMap(expandedTools, setExpandedTools, it.Key)
					bumpExpandedRev(func(n uint64) uint64 { return n + 1 })
				})
			case itemStandaloneTool:
				body = renderStandaloneToolRow(it.Key, it.Title, it.Result, it.Risk, it.Failed, L, th, expandedTools[it.Key], func() {
					toggleMap(expandedTools, setExpandedTools, it.Key)
					bumpExpandedRev(func(n uint64) uint64 { return n + 1 })
				})
			case itemSide:
				body = renderSideResultCard(it.Side, L, th, func(sid string) {
					activateSession(sid, false)
				})
			case itemDraft:
				var parts []m.Node
				if it.DraftReas != "" {
					parts = append(parts, m.Box(m.Props{
						Style: m.NewStyle().WPct(100).WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border).PadTRBL(0, 0, 0, 2),
					}, m.Text(it.DraftReas, m.NewStyle().FGColor(th.FGSecondary).Italic().WrapMode(m.WrapWord))))
				}
				if it.DraftText != "" {
					parts = append(parts, m.Markdown(m.MarkdownProps{Content: it.DraftText, Streaming: true}))
				}
				body = m.VStack(parts...).Gap(L.GapBlock)
			case itemFailure:
				body = renderFailureCard(it.Failure, L, th, runRemedy)
			case itemSignIn:
				remedyBtns := renderRemedyButtons("signin-rem", it.SignIn.GetRemedies(), m.RolePrimary, runRemedy, L)
				if remedyBtns == nil {
					remedyBtns = m.HStack(
						uiBtn("signin-open-prov", "Open Providers", m.ButtonSolid, m.RolePrimary, false, p.openProviders),
					)
				}
				body = cardBoxColored(L, th, th.Warning, true,
					m.Text("Sign-in required", m.NewStyle().FGColor(th.Warning).Bold().NoWrapText()),
					m.Text(state.CleanCLIGuidance(cmp.Or(it.SignIn.GetWords(), it.SignIn.GetRelogin(), it.SignIn.GetWhy())), m.NewStyle().WrapMode(m.WrapWord)),
					remedyBtns,
				)
			case itemExhausted:
				remedyBtns := renderRemedyButtons("exhausted-rem", it.Exhausted.GetRemedies(), m.RoleWarning, runRemedy, L)
				if remedyBtns == nil {
					remedyBtns = m.HStack(
						uiBtn("exhausted-manage-prov", "Manage Providers", m.ButtonFlat, m.RolePrimary, false, p.openProviders),
					)
				}
				body = cardBoxColored(L, th, th.Warning, true,
					m.Text("Account quota reached", m.NewStyle().FGColor(th.Warning).Bold().NoWrapText()),
					m.Text(state.CleanCLIGuidance(cmp.Or(it.Exhausted.GetWords(), it.Exhausted.GetReason())), m.NewStyle().WrapMode(m.WrapWord)),
					remedyBtns,
				)
			}
			rightPad := vpScrollGap
			if it.Kind == itemWelcome && len(items) == 1 {
				rightPad = L.PaneX
			}
			bottomGap := L.GapBlock
			if it.Kind == itemHelpCmd {
				bottomGap = helpCmdBottomGap(it, vpInnerW, L)
			} else if it.NoBottomGap {
				bottomGap = 0
			}
			if it.IsLast || idx == len(items)-1 || (it.Kind == itemWelcome && len(items) == 1) {
				bottomGap = 0
			}
			return m.Box(m.Props{
				Style: m.NewStyle().WPct(100).PadTRBL(0, rightPad, bottomGap, 0),
			}, body)
		},
	}).Key("vp-" + cmp.Or(active.ID, "new"))

	var transcriptArea m.Node
	if len(items) == 1 && items[0].Kind == itemWelcome {
		padY := L.PaneY
		if acOpen {
			padY = 0
		}
		welcomeAvailH := max(2, winH-6-composerBoxH-composerBottomPad-askH-queueH-attachedH-voicePartialH-acH-2*padY)
		var balanceSpacer m.Node
		if winH >= 30 && !acOpen {
			balanceSpacer = m.Box(m.Props{Style: m.NewStyle().H(max(0, winH/8)).Fixed()})
		}
		transcriptArea = m.Box(m.Props{
			Key: "chat-welcome",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().
				Justify(m.JustifyCenter).Align(m.AlignCenter).
				PadTRBL(padY, L.PaneX, padY, L.PaneX).Clip(),
		}, renderWelcome(L, th, link, effModel, winW, welcomeAvailH, p.openSetup, p.openProviders, centerTracker), balanceSpacer)
	} else {
		centerTracker.seen("chat-vp-" + cmp.Or(active.ID, "new"))
		if isTranscriptItemButtonID(centerTracker.target) {
			scanStart, scanEnd := 0, len(items)
			if r := vpRangeRef.Current; r.valid && r.sessID == active.ID {
				scanStart = max(0, min(r.start, len(items)))
				scanEnd = max(scanStart, min(r.end, len(items)))
			}
			for i := scanStart; i < scanEnd; i++ {
				markTranscriptItemButtons(items[i], link, len(items), centerTracker.seen)
			}
		}
		transcriptArea = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().PadTRBL(topPad, vpRightPad, bottomPad, L.PaneX),
		}, transcript)
	}

	sendBtnDisabled := sendDisabled || acNeedsArgBlock
	if !sendBtnDisabled {
		centerTracker.seen("chat-send-btn")
	}
	sendBtn := uiBtn("chat-send-btn", sendLabel, sendVariant, sendRole, sendBtnDisabled, func() {
		submitDraft(draft)
	})
	var sendColChild m.Node = sendBtn
	if totalDraftLines > maxComposerRows && framedRows >= 2 {
		overflowCue := m.Text(
			fmt.Sprintf("↑ %d+", totalDraftLines-maxComposerRows),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed(),
		)
		overflowGap := 1
		if framedRows == 2 {
			overflowGap = 0
		}
		sendColChild = m.VStack(overflowCue, sendBtn).Gap(overflowGap).Style(m.NewStyle().Align(m.AlignEnd))
	}

	composer := m.Box(m.Props{
		Key:   "chat-composer-bar",
		Style: m.NewStyle().WPct(100).Fixed().BGColor(th.BG).Row().Align(m.AlignEnd).GapAll(L.GapInline).PadTRBL(0, L.PaneX, composerBottomPad, L.PaneX),
	},
		m.Box(m.Props{
			Key:            fmt.Sprintf("chat-composer-%d", composerEpoch),
			Style:          m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) { setComposerFocused(true) },
			OnBlurCapture:  func(*m.FocusEvent) { setComposerFocused(false) },
		},
			framedTextArea(th, composerActive, framedRows, m.TextAreaProps{
				ID:            "chat-composer",
				Value:         &draft,
				HandleRef:     composerRef,
				Placeholder:   "Ask anything, / command, @ ref…",
				MinRows:       1,
				MaxRows:       maxComposerRows,
				SoftWrap:      true,
				SubmitOnEnter: true,
				AutoFocus:     false,
				Style:         m.NewStyle(),
				OnChange:      updateDraft,
				OnSubmit:      submitDraft,
				OnCaretChange: func(tc m.TextCaret) {
					if pendingSetCaretRef.Current >= 0 {
						return
					}
					off := clampRuneStart(draftRef.Current, tc.ByteOffset)
					if acDismissedRef.Current != "" && draftRef.Current[:off] != acDismissedRef.Current {
						acDismissedRef.Current = ""
					}
					if caretByteRef.Current != off {
						caretByteRef.Current = off
						setCaretByte(off)
					}
				},
				OnKeyDown: func(ev *m.KeyEvent) {
					// Autocomplete navigation and acceptance take priority when popup is visible.
					if acOpen {
						curDraft := draftRef.Current
						caretPos := currentCaretPos()
						livePrefix := curDraft[:caretPos]
						liveKind, _, _ := detectCompletionQuery(livePrefix)
						liveAcFresh := ac.forPrefix == livePrefix
						liveDismissed := acDismissedRef.Current != "" && livePrefix == acDismissedRef.Current
						if !liveDismissed {
							switch {
							case ev.Key == m.KeyUp && ev.Mod == m.ModNone && clampedAcIdx >= 0 && liveKind == ac.kind:
								ev.StopPropagation()
								ev.PreventDefault()
								if next := nextSelectableAcIdx(ac.items, clampedAcIdx, -1); next >= 0 {
									setAcIdx(next)
								}
								return
							case ev.Key == m.KeyDown && ev.Mod == m.ModNone && clampedAcIdx >= 0 && liveKind == ac.kind:
								ev.StopPropagation()
								ev.PreventDefault()
								if next := nextSelectableAcIdx(ac.items, clampedAcIdx, 1); next >= 0 {
									setAcIdx(next)
								}
								return
							case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone && clampedAcIdx >= 0 && liveKind == ac.kind:
								ev.StopPropagation()
								ev.PreventDefault()
								if next := pageSelectableAcIdx(ac.items, clampedAcIdx, -max(1, acVisRows)); next >= 0 {
									setAcIdx(next)
								}
								return
							case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone && clampedAcIdx >= 0 && liveKind == ac.kind:
								ev.StopPropagation()
								ev.PreventDefault()
								if next := pageSelectableAcIdx(ac.items, clampedAcIdx, max(1, acVisRows)); next >= 0 {
									setAcIdx(next)
								}
								return
							case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
								ev.StopPropagation()
								ev.PreventDefault()
								setAcDismissed(livePrefix)
								clearAc()
								return
							case ev.Key == m.KeyTab && ev.Mod == m.ModNone && clampedAcIdx >= 0:
								if !liveAcFresh || ac.kind != liveKind {
									if liveKind != "" {
										ev.StopPropagation()
										ev.PreventDefault()
										return
									}
									break
								}
								ev.StopPropagation()
								ev.PreventDefault()
								if clampedAcIdx < len(ac.items) && ac.items[clampedAcIdx].Insert != "" {
									acceptCompletion(ac.items[clampedAcIdx], false)
								}
								return
							case ev.Key == m.KeyEnter && ev.Mod == m.ModNone:
								if !liveAcFresh || ac.kind != liveKind {
									canFastSubmit := liveKind == "slash" && caretPos == len(curDraft) &&
										canFastSubmitSlash(curDraft, ac, clampedAcIdx, slashMetaMap)
									if liveKind != "" && !canFastSubmit {
										ev.StopPropagation()
										ev.PreventDefault()
										return
									}
									break
								}
								if clampedAcIdx < 0 || clampedAcIdx >= len(ac.items) || ac.items[clampedAcIdx].Insert == "" {
									// Allow Enter to submit hint-only slash lines unless a required argument is still missing.
									if ac.kind == "slash" && lookupSlashCommandMeta(curDraft, slashMetaMap).needsArg {
										ev.StopPropagation()
										ev.PreventDefault()
										return
									}
									break
								}
								sel := ac.items[clampedAcIdx]
								replaced := computeCompletedText(livePrefix, ac.kind, ac.from, sel.Insert)
								keepOpen := strings.HasSuffix(replaced, ":") || strings.HasSuffix(replaced, "/")
								atEnd := caretPos == len(curDraft)
								exactCmd := liveAcFresh && atEnd && ac.kind == "slash" && !sel.NeedsArg && strings.EqualFold(strings.TrimSpace(livePrefix), strings.TrimSpace(replaced))
								exactRef := liveAcFresh && atEnd && ac.kind == "ref" && !keepOpen && strings.EqualFold(strings.TrimSpace(livePrefix), strings.TrimSpace(replaced))
								if !exactCmd && !exactRef {
									ev.StopPropagation()
									ev.PreventDefault()
									acceptCompletion(sel, false)
									return
								}
							}
						}
					}
					// Enforce Send vs Enter parity on slash commands that require an argument,
					// clearing any Esc dismissal so the usage hint popup reappears.
					if ev.Key == m.KeyEnter && ev.Mod == m.ModNone && lookupSlashCommandMeta(draftRef.Current, slashMetaMap).needsArg {
						ev.StopPropagation()
						ev.PreventDefault()
						if acDismissedRef.Current != "" {
							setAcDismissed("")
							bumpAcDismissSeq(func(n uint64) uint64 { return n + 1 })
						}
						return
					}
					// Backslash + Enter inserts a real newline in every terminal (including tmux/SSH/legacy).
					if ev.Key == m.KeyEnter && ev.Mod == m.ModNone {
						curDraft := draftRef.Current
						pos := currentCaretPos()
						if pos > 0 && pos <= len(curDraft) && curDraft[pos-1] == '\\' {
							ev.StopPropagation()
							ev.PreventDefault()
							if curDraft == committedDraftRef.Current && composerRef.Current != nil && composerRef.Current.ReplaceRange != nil {
								pendingCaretRef.Current = pos
								composerRef.Current.ReplaceRange(pos-1, pos, "\n")
								if pendingCaretRef.Current >= 0 {
									pendingCaretRef.Current = -1
									caretByteRef.Current = pos
									setCaretByte(pos)
								}
							} else {
								setDraftWithCaret(curDraft[:pos-1]+"\n"+curDraft[pos:], pos)
							}
							return
						}
					}
					// Ctrl+End / Alt+End jumps directly to the latest transcript message.
					if (ev.Matches("ctrl+end") || ev.Matches("alt+end")) && vpRef.Current != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						scrollTranscriptEnd()
						return
					}
					// PageUp / PageDown scroll the transcript cleanly by viewport height without leaving the composer.
					if ev.Key == m.KeyPageUp && ev.Mod == m.ModNone && vpRef.Current != nil && len(items) > 0 {
						ev.StopPropagation()
						ev.PreventDefault()
						scrollTranscriptPageUp()
						return
					}
					if ev.Key == m.KeyPageDown && ev.Mod == m.ModNone && vpRef.Current != nil && len(items) > 0 {
						ev.StopPropagation()
						ev.PreventDefault()
						scrollTranscriptPageDown()
						return
					}
				},
			}),
		),
		m.Box(m.Props{Style: m.NewStyle().Fixed().PadTRBL(0, 0, sendPadBottom, 0)}, sendColChild),
	)

	center := m.Box(m.Props{
		Key:   "chat-center",
		Style: m.NewStyle().Grow(1).MinW(0).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			markChatPaneFocus()
			centerFocusedRef.Current.Store(true)
			sideFocusedRef.Current.Store(false)
			inspFocusedRef.Current.Store(false)
			if ev != nil && ev.Target != nil {
				centerFocusedIDRef.Current = ev.Target.ID()
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				centerFocusedRef.Current.Store(false)
				centerFocusedIDRef.Current = ""
			}
		},
		OnKeyDown: func(ev *m.KeyEvent) {
			if vpRef.Current == nil || len(items) == 0 {
				return
			}
			switch {
			case ev.Matches("ctrl+end") || ev.Matches("alt+end"):
				ev.StopPropagation()
				ev.PreventDefault()
				scrollTranscriptEnd()
			case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
				ev.StopPropagation()
				ev.PreventDefault()
				scrollTranscriptPageUp()
			case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
				ev.StopPropagation()
				ev.PreventDefault()
				scrollTranscriptPageDown()
			}
		},
	},
		chatHeader,
		transcriptArea,
		askDock,
		queueStrip,
		attachedStrip,
		voicePartialStrip,
		acPopup,
		composer,
	)
	// Rescue focus before focus.repair() if a focused dynamic chat-center control (Stop,
	// Jump-bottom, Voice, Queue/Attached strip, Welcome CTA, or Send) unmounts/disables.
	centerNeedsRescue := centerTracker.target != "" && !centerTracker.found
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		if !centerNeedsRescue || !centerFocusedRef.Current.Load() || centerFocusedIDRef.Current == "" || anyChatModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if sideFocusedRef.Current.Load() || inspFocusedRef.Current.Load() || askDockFocusedRef.Current.Load() {
			return nil
		}
		centerFocusedIDRef.Current = ""
		focusPrimaryInput()
		return nil
	}, centerNeedsRescue, centerTracker.target, anyChatModalOpen, uiModalOpen)

	openSubagentTail := func(saID, saName string) {
		reqSwitchSeq := link.ProfileSwitchSeq
		sid := active.ID
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if sid == "" || saID == "" || !ok || tokSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Subagent", "Not connected to server.")
			return
		}
		if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
			return
		}
		title := oneLine(cmp.Or(saName, saID), 0)
		tailSubIDRef.Current = saID
		setTailFocusBtn("")
		setTail(tailModalState{
			open:    true,
			title:   title,
			loading: true,
		})
		seq := tailSeqRef.Current.Add(1)
		go func() {
			committed := false
			defer func() {
				if !committed && tailSeqRef.Current.Load() == seq && p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
					updateTail(func(cur tailModalState) tailModalState {
						if !mountedChatRef.Current.Load() || tailSeqRef.Current.Load() != seq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
							return cur
						}
						return tailModalState{
							open:  true,
							title: title,
							text:  "Transcript load interrupted by a profile switch.",
						}
					})
				}
			}()
			if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Tail(ctx, &agentv1.TailRequest{
				SessionId:  sid,
				SubagentId: saID,
			})
			if tailSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			var nextTail tailModalState
			if err != nil {
				nextTail = tailModalState{
					open:  true,
					title: title,
					text:  "Failed to load transcript: " + state.CleanCLIGuidance(state.ErrorMessage(err)),
				}
			} else if resp == nil || !resp.GetAvailable() {
				nextTail = tailModalState{
					open:  true,
					title: title,
					text:  "No transcript available for this subagent yet.",
				}
			} else {
				txt := state.CleanText(resp.GetText())
				if txt == "" {
					txt = "(empty transcript)"
				} else if resp.GetTruncated() {
					txt = "… (showing trailing output)\n\n" + txt
				}
				nextTail = tailModalState{
					open:        true,
					title:       title,
					text:        txt,
					childSessID: resp.GetChildSessionId(),
				}
			}
			committed = true
			updateTail(func(cur tailModalState) tailModalState {
				if !mountedChatRef.Current.Load() || tailSeqRef.Current.Load() != seq {
					return cur
				}
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
						return tailModalState{
							open:  true,
							title: title,
							text:  "Transcript load interrupted by a profile switch.",
						}
					}
					return cur
				}
				return nextTail
			})
		}()
	}

	inspOpts := inspectorOpts{
		layout:           L,
		theme:            th,
		active:           active,
		profile:          link.Profile,
		profileSwitchSeq: link.ProfileSwitchSeq,
		procs:            procs,
		checkpoints:      checkpoints,
		restoringHash:    restoringHash,
		onRequestRestore: func(hash, short, reason string) {
			setConfirmRestoreHash(hash)
			setConfirmRestoreShort(short)
			setConfirmRestoreReason(reason)
		},
		widgets:         widgets,
		openWids:        openWids,
		promptSize:      promptSize,
		subagentsPaused: subagentsPaused,
		onTogglePause: func(paused bool) {
			reqSwitchSeq := link.ProfileSwitchSeq
			tokSeq, startRollbackSeq, okTok := p.app.ProfileSwitchToken()
			if !okTok || tokSeq != reqSwitchSeq {
				return
			}
			if p.app.Client() == nil {
				p.app.Notify("error", "Subagents", "Not connected to server.")
				return
			}
			if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				return
			}
			subagentSeqRef.Current.Add(1)
			seq := pauseReqSeqRef.Current.Add(1)
			setSubagentsPaused(paused)
			p.app.PauseSubagents(paused, func(ok bool, actual bool) {
				if pauseReqSeqRef.Current.Load() != seq {
					return
				}
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
						updateSubagentsPaused(func(cur bool) bool {
							if !mountedChatRef.Current.Load() || pauseReqSeqRef.Current.Load() != seq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
								return cur
							}
							return subagentsPausedConfirmedRef.Current.Load()
						})
					}
					return
				}
				if !ok {
					updateSubagentsPaused(func(cur bool) bool {
						if !mountedChatRef.Current.Load() || pauseReqSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return subagentsPausedConfirmedRef.Current.Load()
					})
					return
				}
				subagentSeqRef.Current.Add(1)
				updateSubagentsPaused(func(cur bool) bool {
					if !mountedChatRef.Current.Load() || pauseReqSeqRef.Current.Load() != seq {
						return cur
					}
					if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						if p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
							return subagentsPausedConfirmedRef.Current.Load()
						}
						return cur
					}
					subagentsPausedConfirmedRef.Current.Store(actual)
					return actual
				})
			})
		},
		steerSubID:       steerSubID,
		setSteerSubID:    setSteerSubID,
		steerSubText:     steerSubText,
		setSteerSubText:  setSteerSubText,
		setSteerFocused:  setSteerInputFocused,
		setWidgetFocused: setWidgetFocused,
		onOpenTail:       openSubagentTail,
		onOpenInteractiveWidget: func(key string) {
			pendingWidgetFocusRef.Current = key
		},
		tab:    inspTab,
		setTab: selectInspTab,
		app:    p.app,
	}

	// Right Inspector panel (5 compact tabs on 1 row).
	var inspector m.Node
	dockedInspOverflows := false
	dockedInspTracker := &chatFocusTracker{target: inspFocusedIDRef.Current}
	if p.showRight {
		dockedOpts := inspOpts
		dockedOpts.docked = true
		dockedOpts.focusTracker = dockedInspTracker
		dockedOpts.onActionDone = focusPrimaryInput
		dockedOpts.onPaneFocus = func(focused bool, id string) {
			inspFocusedRef.Current.Store(focused)
			if focused {
				markChatPaneFocus()
				inspFocusedIDRef.Current = id
				sideFocusedRef.Current.Store(false)
				centerFocusedRef.Current.Store(false)
				askDockFocusedRef.Current.Store(false)
			} else {
				inspFocusedIDRef.Current = ""
			}
		}
		dockedOpts.onScrollFocus = func(focused bool) {
			inspDockedScrollFocusedRef.Current.Store(focused)
		}
		inspector, dockedInspOverflows = renderInspector(dockedOpts, winH)
	}

	// Narrow Inspector drawer modal for viewports below 100 columns.
	narrowInspStatic := false
	narrowInspOverlay := tail.open || confirmRestoreHash != ""
	steerActive := false
	if inspTab == "tasks" && steerSubID != "" && active.ID != "" {
		for _, sa := range active.Subagents {
			if sa == nil || sa.GetId() != steerSubID {
				continue
			}
			switch cmp.Or(sa.GetStatus(), sa.GetKind(), "active") {
			case "completed", "complete", "failed", "error", "timeout", "interrupted", "dismissed", "stopped":
			default:
				steerActive = true
			}
			break
		}
	}
	m.UseEffect(c, func() m.Cleanup {
		if !steerActive || (!p.showRight && p.narrowModal != "inspector") {
			setSteerInputFocused(false)
		}
		return nil
	}, steerActive, p.showRight, p.narrowModal)
	prevSteerSubIDRef := m.UseRef(c, "")
	m.UseLayoutEffect(c, func() m.Cleanup {
		prev := prevSteerSubIDRef.Current
		prevSteerSubIDRef.Current = steerSubID
		if steerActive && steerSubID != "" && steerSubID != prev && appHandle.SetFocus != nil {
			inNarrowInsp := p.narrowModal == "inspector"
			if inNarrowInsp || !anyUIModalOpen() {
				appHandle.SetFocus("sa-steer-in-" + steerSubID)
			}
		}
		return nil
	}, steerActive, steerSubID, p.narrowModal)
	widgetFocused := false
	if inspTab == "widgets" && focusedWidgetKey != "" {
		for _, ow := range openWids {
			if ow == nil || ow.Key != focusedWidgetKey || ow.Run == nil {
				continue
			}
			for _, w := range widgets {
				if w != nil && state.WidgetKey(w) == focusedWidgetKey && w.GetSpec().GetInput() {
					widgetFocused = true
					break
				}
			}
			break
		}
	}
	m.UseEffect(c, func() m.Cleanup {
		if !widgetFocused || (!p.showRight && p.narrowModal != "inspector") {
			updateFocusedWidgetKey(func(string) string { return "" })
		}
		return nil
	}, widgetFocused, p.showRight, p.narrowModal)
	narrowInspBuried := narrowInspSeqRef.Current != 0 && topSeq != narrowInspSeqRef.Current
	narrowInspIsBuried := func() bool {
		seq := narrowInspSeqRef.Current
		return seq != 0 && topModalSeq() != seq
	}
	var narrowInspModal m.Node
	narrowInspTracker := &chatFocusTracker{
		target:    narrowInspFocusedIDRef.Current,
		altTarget: narrowInspPreStackIDRef.Current,
	}
	if p.narrowModal == "inspector" {
		curInspTab := inspTab
		narrowOpts := inspOpts
		narrowOpts.focusTracker = narrowInspTracker
		narrowOpts.onActionDone = func() {
			if appHandle.SetFocus == nil || narrowInspIsBuried() {
				return
			}
			if narrowInspStaticRef.Current {
				appHandle.SetFocus("insp-" + curInspTab)
			} else {
				appHandle.SetFocus("insp-modal-scroll-" + curInspTab)
			}
		}
		modalW := min(56, max(44, winW-8))
		innerW := modalInnerW(modalW, winW)
		modalTabAvailW := max(16, innerW-3)
		contentW := max(16, innerW)
		tabRow, content, emptyNode, estH, hasBodyActions := buildInspectorContent(narrowOpts, modalTabAvailW, contentW)
		_, _, maxBodyH := narrowInspMetrics(winH)
		drawerH := min(maxBodyH, 14)
		overflows := estH > drawerH
		if overflows {
			scrollContentW := max(16, innerW-L.ScrollGap-1)
			if scrollContentW != contentW {
				narrowInspTracker.found = false
				narrowInspTracker.altFound = false
				tabRow, content, emptyNode, estH, hasBodyActions = buildInspectorContent(narrowOpts, modalTabAvailW, scrollContentW)
				overflows = estH > drawerH
			}
		}
		if p.onCloseNarrowModal != nil {
			narrowInspTracker.seen("modal-close-Inspector")
		}
		narrowInspStatic = !overflows
		var modalBody m.Node
		if !overflows {
			var staticInner m.Node
			if emptyNode != nil {
				staticInner = emptyNode
			} else {
				staticInner = m.VStack(content...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			}
			modalBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(drawerH).Fixed().Col().Clip()}, staticInner)
		} else {
			scrollID := "insp-modal-scroll-" + inspTab
			scrollScope := inspScrollScopeKey(inspTab, link.ProfileSwitchSeq, active.ID)
			narrowInspTracker.seen(scrollID)
			var scrollInner m.Node
			if emptyNode != nil {
				scrollInner = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)}, emptyNode)
			} else {
				scrollInner = m.VStack(content...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))
			}
			modalBody = m.Box(m.Props{
				Key:   "insp-modal-scroll-wrap-" + scrollScope,
				Style: m.NewStyle().WPct(100).H(drawerH).Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					inspModalScrollFocusedRef.Current.Store(ev != nil && ev.Target != nil && ev.Target.ID() == scrollID)
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == scrollID {
						inspModalScrollFocusedRef.Current.Store(false)
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        scrollID,
				Focusable: true,
				AutoFocus: false,
				Style:     m.NewStyle().WPct(100).H(drawerH).Fixed(),
			}, scrollInner).Key("insp-modal-scroll-"+scrollScope))
		}
		steerFocused := steerActive && steerInputFocused
		escActionHint := "esc close"
		if steerActive {
			escActionHint = "esc cancel"
		}
		var inspFooterHint string
		switch {
		case steerFocused && strings.TrimSpace(steerSubText) == "":
			inspFooterHint = pickFitHint(innerW, "esc cancel", "esc")
		case steerFocused:
			inspFooterHint = pickFitHint(innerW, "⏎ send · esc cancel", "⏎ send · esc", "esc cancel", "esc")
		case widgetFocused:
			inspFooterHint = pickFitHint(innerW, "tab actions · esc close", "tab actions · esc", "esc close", "esc")
		case overflows && hasBodyActions:
			inspFooterHint = pickFitHint(
				innerW,
				"←→ tabs · ↑↓ scroll · tab actions · "+escActionHint,
				"←→ tabs · ↑↓ scroll · tab actions · esc",
				"←→ tabs · ↑↓ scroll · "+escActionHint,
				"←→ tabs · ↑↓ · "+escActionHint,
				"↑↓ scroll · "+escActionHint,
				"←→ tabs · "+escActionHint,
				escActionHint,
				"esc",
			)
		case overflows:
			inspFooterHint = pickFitHint(innerW, "←→ tabs · ↑↓ scroll · "+escActionHint, "←→ tabs · ↑↓ · "+escActionHint, "↑↓ scroll · "+escActionHint, "←→ tabs · "+escActionHint, escActionHint, "esc")
		case hasBodyActions:
			inspFooterHint = pickFitHint(innerW, "←→ tabs · tab actions · "+escActionHint, "←→ tabs · tab actions · esc", "←→ tabs · "+escActionHint, escActionHint, "esc")
		default:
			inspFooterHint = pickFitHint(innerW, "←→ tabs · "+escActionHint, escActionHint, "esc")
		}
		inspFooter := m.HStack(
			m.Text(inspFooterHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
		).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
		narrowInspModal = narrowInspModalComp(narrowInspModalProps{
			open:         true,
			tabRow:       tabRow,
			tab:          inspTab,
			setTab:       selectInspTab,
			width:        modalW,
			winW:         winW,
			winH:         winH,
			inputActive:  steerFocused,
			cancelActive: steerActive,
			onCancelInput: func() {
				setSteerSubID("")
				setSteerSubText("")
				setSteerInputFocused(false)
				if narrowOpts.onActionDone != nil {
					narrowOpts.onActionDone()
				}
			},
			footer:  inspFooter,
			onClose: p.onCloseNarrowModal,
			onFocusID: func(id string) {
				narrowInspFocusedIDRef.Current = id
			},
			seqOutRef: narrowInspSeqRef,
			body:      modalBody,
		}).Key("chat-narrow-insp-modal")
	}
	narrowInspStaticRef.Current = narrowInspStatic

	// Focus the active inspector tab button or scroll container synchronously before paint
	// on narrow Inspector open, tab switches, static/scrolling transitions, steer exits, and
	// async dynamic control unmounts without stealing focus while a stacked modal overlay is open.
	narrowInspOpen := p.narrowModal == "inspector"
	narrowInspAnyStacked := narrowInspOverlay || narrowInspBuried
	dockedInspNeedsRescue := p.showRight && !narrowInspOpen && dockedInspTracker.target != "" && !dockedInspTracker.found
	narrowInspNeedsRescue := narrowInspOpen && narrowInspTracker.target != "" && !narrowInspTracker.found
	narrowInspPreStackFound := narrowInspTracker.altFound
	prevNarrowInspOpenRef := m.UseRef(c, false)
	prevNarrowInspTabRef := m.UseRef(c, inspTab)
	prevSteerActiveRef := m.UseRef(c, steerActive)
	prevNarrowInspStaticRef := m.UseRef(c, narrowInspStatic)
	prevDockedInspOverflowsRef := m.UseRef(c, dockedInspOverflows)
	prevNarrowInspStackedLayoutRef := m.UseRef(c, narrowInspAnyStacked)
	narrowInspTabChangedWhileStackedRef := m.UseRef(c, false)
	latchedNarrowInspOverlayRef := m.UseRef(c, false)
	latchedConfirmRestoreRef := m.UseRef(c, "")
	latchedTailSubIDRef := m.UseRef(c, "")
	m.UseLayoutEffect(c, func() m.Cleanup {
		syncTopBarFocus()
		wasOpen := prevNarrowInspOpenRef.Current
		prevNarrowInspOpenRef.Current = narrowInspOpen
		prevTab := prevNarrowInspTabRef.Current
		prevNarrowInspTabRef.Current = inspTab
		wasSteerActive := prevSteerActiveRef.Current
		prevSteerActiveRef.Current = steerActive
		wasStatic := prevNarrowInspStaticRef.Current
		prevNarrowInspStaticRef.Current = narrowInspStatic
		wasDockedOverflows := prevDockedInspOverflowsRef.Current
		prevDockedInspOverflowsRef.Current = dockedInspOverflows
		wasStackedLayout := prevNarrowInspStackedLayoutRef.Current
		prevNarrowInspStackedLayoutRef.Current = narrowInspAnyStacked
		if !narrowInspOpen {
			narrowInspPreStackIDRef.Current = ""
			narrowInspTabChangedWhileStackedRef.Current = false
			latchedNarrowInspOverlayRef.Current = false
			latchedConfirmRestoreRef.Current = ""
			latchedTailSubIDRef.Current = ""
		} else {
			if !wasStackedLayout && narrowInspAnyStacked {
				narrowInspPreStackIDRef.Current = narrowInspFocusedIDRef.Current
			}
			if narrowInspOverlay {
				latchedNarrowInspOverlayRef.Current = true
				latchedConfirmRestoreRef.Current = confirmRestoreHash
				if tail.open {
					latchedTailSubIDRef.Current = tailSubIDRef.Current
				} else {
					latchedTailSubIDRef.Current = ""
				}
			}
			if prevTab != inspTab {
				if narrowInspAnyStacked || narrowInspIsBuried() {
					narrowInspTabChangedWhileStackedRef.Current = true
				} else {
					narrowInspPreStackIDRef.Current = ""
					narrowInspTabChangedWhileStackedRef.Current = false
				}
			}
		}
		if wasSteerActive && !steerActive && steerSubID != "" {
			setSteerSubID("")
			setSteerSubText("")
			setSteerInputFocused(false)
		}
		wasScrollFocused := false
		if !narrowInspOpen || prevTab != inspTab {
			inspModalScrollFocusedRef.Current.Store(false)
			narrowInspFocusedIDRef.Current = ""
		} else if narrowInspStatic {
			wasScrollFocused = inspModalScrollFocusedRef.Current.Swap(false)
		}
		wasDockedScrollFocused := false
		if !p.showRight || narrowInspOpen || prevTab != inspTab {
			inspDockedScrollFocusedRef.Current.Store(false)
			if !p.showRight || narrowInspOpen {
				inspFocusedIDRef.Current = ""
			}
		} else if !dockedInspOverflows {
			wasDockedScrollFocused = inspDockedScrollFocusedRef.Current.Swap(false)
		}
		if p.showRight && !narrowInspOpen && !anyChatModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			if (wasSteerActive && !steerActive && prevTab == inspTab && inspFocusedRef.Current.Load()) ||
				(wasDockedOverflows && !dockedInspOverflows && wasDockedScrollFocused && !widgetFocused && prevTab == inspTab) ||
				(dockedInspNeedsRescue && inspFocusedRef.Current.Load()) {
				inspFocusedIDRef.Current = "insp-" + inspTab
				appHandle.SetFocus("insp-" + inspTab)
				return nil
			}
		}
		if !narrowInspOpen || narrowInspOverlay || narrowInspIsBuried() || appHandle.SetFocus == nil {
			return nil
		}
		if narrowInspStatic {
			if (!steerActive && (!wasOpen || prevTab != inspTab || wasSteerActive)) || (!wasStatic && !widgetFocused && wasScrollFocused) || narrowInspNeedsRescue {
				narrowInspFocusedIDRef.Current = "insp-" + inspTab
				appHandle.SetFocus("insp-" + inspTab)
				return nil
			}
		} else {
			if (!steerActive && (!wasOpen || prevTab != inspTab || wasSteerActive)) || narrowInspNeedsRescue {
				narrowInspFocusedIDRef.Current = "insp-modal-scroll-" + inspTab
				appHandle.SetFocus("insp-modal-scroll-" + inspTab)
				return nil
			}
		}
		return nil
	}, p.narrowModal, p.showRight, inspTab, narrowInspStatic, narrowInspOverlay, confirmRestoreHash, tail.open, narrowInspBuried, steerActive, dockedInspOverflows, dockedInspNeedsRescue, dockedInspTracker.target, narrowInspNeedsRescue, narrowInspTracker.target)

	// Restore narrow Inspector focus after any stacked overlay or external modal closes when its
	// pre-stack focused control or opener is gone (passive UseEffect runs after Matrix's
	// post-commit focusManager.repair() pops the overlay FocusTrap).
	prevNarrowInspAnyStackedRef := m.UseRef(c, narrowInspAnyStacked)
	m.UseEffect(c, func() m.Cleanup {
		wasStacked := prevNarrowInspAnyStackedRef.Current
		prevNarrowInspAnyStackedRef.Current = narrowInspAnyStacked
		if !narrowInspOpen {
			narrowInspPreStackIDRef.Current = ""
			narrowInspTabChangedWhileStackedRef.Current = false
			latchedNarrowInspOverlayRef.Current = false
			latchedConfirmRestoreRef.Current = ""
			latchedTailSubIDRef.Current = ""
			return nil
		}
		if !wasStacked || narrowInspAnyStacked || narrowInspIsBuried() || appHandle.SetFocus == nil {
			return nil
		}
		preStackID := narrowInspPreStackIDRef.Current
		narrowInspPreStackIDRef.Current = ""
		tabChangedWhileStacked := narrowInspTabChangedWhileStackedRef.Current
		narrowInspTabChangedWhileStackedRef.Current = false
		wasOverlay := latchedNarrowInspOverlayRef.Current
		latchedNarrowInspOverlayRef.Current = false
		prevRestoreHash := latchedConfirmRestoreRef.Current
		latchedConfirmRestoreRef.Current = ""
		prevTailID := latchedTailSubIDRef.Current
		latchedTailSubIDRef.Current = ""
		openerPresent := true
		if wasOverlay {
			openerPresent = false
			if prevRestoreHash != "" {
				if restoringHash == "" {
					for _, cp := range checkpoints {
						if cp != nil && cp.GetHash() == prevRestoreHash {
							openerPresent = true
							break
						}
					}
				}
			} else if prevTailID != "" && active.ID != "" {
				for _, sa := range active.Subagents {
					if sa != nil && sa.GetId() == prevTailID {
						openerPresent = true
						break
					}
				}
			}
		}
		if (preStackID != "" && !narrowInspPreStackFound) || (wasOverlay && !openerPresent) || tabChangedWhileStacked {
			if narrowInspStatic {
				narrowInspFocusedIDRef.Current = "insp-" + inspTab
				appHandle.SetFocus("insp-" + inspTab)
			} else {
				narrowInspFocusedIDRef.Current = "insp-modal-scroll-" + inspTab
				appHandle.SetFocus("insp-modal-scroll-" + inspTab)
			}
		}
		return nil
	}, p.narrowModal, inspTab, narrowInspStatic, narrowInspOverlay, narrowInspBuried, narrowInspPreStackFound)

	// Focus newly opened interactive widgets as soon as their runtime handle becomes ready
	// instead of leaving focus on the flipped Close button.
	m.UseEffect(c, func() m.Cleanup {
		target := pendingWidgetFocusRef.Current
		if target == "" {
			return nil
		}
		if inspTab != "widgets" || (!p.showRight && p.narrowModal != "inspector") {
			pendingWidgetFocusRef.Current = ""
			return nil
		}
		modalBlocked := narrowInspOverlay || (p.narrowModal == "inspector" && narrowInspIsBuried()) || (p.narrowModal != "inspector" && (uiModalOpen || anyUIModalOpen()))
		if modalBlocked {
			pendingWidgetFocusRef.Current = ""
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		found := false
		failed := false
		ready := false
		for _, ow := range openWids {
			if ow != nil && ow.Key == target {
				found = true
				if ow.Error != "" {
					failed = true
				} else if ow.Run != nil {
					ready = true
				}
				break
			}
		}
		if !found || failed {
			pendingWidgetFocusRef.Current = ""
			if p.narrowModal == "inspector" {
				if narrowInspStaticRef.Current {
					appHandle.SetFocus("insp-widgets")
				} else {
					appHandle.SetFocus("insp-modal-scroll-widgets")
				}
			}
			return nil
		}
		if ready {
			pendingWidgetFocusRef.Current = ""
			appHandle.SetFocus("wid-focus-" + target)
		}
		return nil
	}, openWids, inspTab, p.showRight, p.narrowModal, narrowInspOverlay, uiModalOpen, narrowInspBuried)

	// Clear stale subagent steer form state whenever leaving the Tasks tab or closing the Inspector.
	inspVisible := p.showRight || p.narrowModal == "inspector"
	m.UseEffect(c, func() m.Cleanup {
		if inspTab != "tasks" || !inspVisible {
			if steerSubID != "" {
				setSteerSubID("")
			}
			if steerSubText != "" {
				setSteerSubText("")
			}
		}
		return nil
	}, inspTab, inspVisible)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if !tail.open {
			setTailFocusBtn("")
		}
		return nil
	}, tail.open)

	// Subagent transcript tail modal.
	var tailModal m.Node
	if tail.open {
		closeTailModal := func() {
			tailSeqRef.Current.Add(1)
			tailSubIDRef.Current = ""
			setTail(tailModalState{})
			setTailFocusBtn("")
		}
		modalW := min(84, max(42, winW-4))
		bodyH := modalMaxBodyH(winH, tail.title != "", true)
		tailInnerW := modalInnerW(modalW, winW)
		tailScrolls := !tail.loading && wrappedLines(tail.text, max(16, tailInnerW-L.ScrollGap-1)) > bodyH
		var tailBody m.Node
		if tail.loading {
			loadSt := m.NewStyle().WPct(100).H(bodyH).Fixed()
			if bodyH > 3 {
				loadSt = loadSt.PadXY(0, 1)
			}
			tailBody = m.Box(m.Props{Style: loadSt},
				m.Spinner(m.SpinnerProps{Label: "Loading subagent output…", Role: m.RolePrimary}),
			)
		} else if tailScrolls {
			tailBody = m.ScrollView(m.ScrollViewProps{
				ID:        "subagent-tail-scroll",
				Focusable: true,
				AutoFocus: true,
				Style:     m.NewStyle().WPct(100).H(bodyH).Fixed(),
			}, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)},
				m.Text(tail.text, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			))
		} else {
			tailBody = m.Box(m.Props{
				Style: m.NewStyle().WPct(100).MaxH(bodyH).Clip(),
			}, m.Text(tail.text, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)))
		}
		autoFocusOpen := !tail.loading && !tailScrolls && tail.childSessID != ""
		autoFocusClose := !tail.loading && !tailScrolls && tail.childSessID == ""
		var footerBtns []m.Node
		btnsW := m.StringWidth("Close") + 4
		if tail.childSessID != "" {
			csid := tail.childSessID
			tailSwitchSeq := link.ProfileSwitchSeq
			openBtn := uiBtn("tail-open-sess", "Open Session", m.ButtonFlat, m.RolePrimary, false, func() {
				closeTailModal()
				if !p.app.CheckProfileSeq(tailSwitchSeq) {
					return
				}
				activateSession(csid, p.narrowModal != "")
			})
			if autoFocusOpen {
				openBtn = uiBtnAutoFocus("tail-open-sess", "Open Session", m.ButtonFlat, m.RolePrimary, false, func() {
					closeTailModal()
					if !p.app.CheckProfileSeq(tailSwitchSeq) {
						return
					}
					activateSession(csid, p.narrowModal != "")
				})
			}
			footerBtns = append(footerBtns, m.Box(m.Props{
				Key:            "tail-open-sess",
				Style:          m.NewStyle().Fixed().BGColor(th.BG),
				OnFocusCapture: func(*m.FocusEvent) { setTailFocusBtn("open") },
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
						setTailFocusBtn("")
					}
				},
			}, openBtn))
			btnsW += m.StringWidth("Open Session") + 4 + L.GapInline
		}
		closeBtn := uiBtn("tail-close", "Close", m.ButtonFlat, m.RoleDefault, false, closeTailModal)
		if autoFocusClose {
			closeBtn = uiBtnAutoFocus("tail-close", "Close", m.ButtonFlat, m.RoleDefault, false, closeTailModal)
		}
		footerBtns = append(footerBtns, m.Box(m.Props{
			Key:            "tail-close",
			Style:          m.NewStyle().Fixed().BGColor(th.BG),
			OnFocusCapture: func(*m.FocusEvent) { setTailFocusBtn("close") },
			OnBlurCapture: func(ev *m.FocusEvent) {
				if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
					setTailFocusBtn("")
				}
			},
		}, closeBtn))
		tailHintBudget := tailInnerW - L.GapCol - btnsW
		hasMultiFocus := tailScrolls || tail.childSessID != ""
		var tailHint string
		switch {
		case tailFocusBtn == "open":
			tailHint = pickFitHint(tailHintBudget, "⏎ open session · tab focus · esc close", "⏎ open · tab · esc close", "⏎ open · esc close", "esc close", "esc")
		case tailFocusBtn == "close" && hasMultiFocus:
			tailHint = pickFitHint(tailHintBudget, "⏎ close · tab focus · esc close", "⏎ close · tab · esc", "⏎ close · esc", "esc close", "esc")
		case tailFocusBtn == "close":
			tailHint = pickFitHint(tailHintBudget, "⏎ close · esc close", "⏎ close · esc", "esc close", "esc")
		case tail.loading && tail.childSessID != "":
			tailHint = pickFitHint(tailHintBudget, "tab focus · esc close", "tab · esc close", "esc close", "esc")
		case tail.loading:
			tailHint = pickFitHint(tailHintBudget, "esc close", "esc")
		case tailScrolls && tail.childSessID != "":
			tailHint = pickFitHint(
				tailHintBudget,
				"↑↓ scroll · tab focus · esc close",
				"↑↓ scroll · tab · esc close",
				"↑↓ · tab · esc close",
				"↑↓ scroll · esc close",
				"↑↓ · esc close",
				"esc close",
				"esc",
			)
		case tailScrolls:
			tailHint = pickFitHint(tailHintBudget, "↑↓ scroll · tab focus · esc close", "↑↓ scroll · esc close", "↑↓ · esc close", "esc close", "esc")
		case tail.childSessID != "":
			tailHint = pickFitHint(tailHintBudget, "tab focus · esc close", "tab · esc close", "esc close", "esc")
		default:
			tailHint = pickFitHint(tailHintBudget, "esc close", "esc")
		}
		tailModal = keyedNode("chat-tail-modal", uiModal(
			true,
			"Subagent output",
			tail.title,
			modalW,
			winW,
			winH,
			modalFooter(L, th, tailHint, footerBtns...),
			closeTailModal,
			tailBody,
		))
	}

	// Quick Model Switcher modal.
	var modelModal m.Node
	modelErrScrolls := false
	modelEmptyScrolls := false
	if modelDialogOpen {
		noModels := len(modelList) == 0 && !modelLoading && modelErr == ""
		manageProvidersClick := func() {
			closeModelPicker()
			if p.openProviders != nil {
				p.openProviders()
			}
		}
		if noModels {
			const emptyDesc = "Connect a provider or add a local model to begin."
			emptyModalW := max(L.DialogFormW, 56)
			emptyBodyH := modalMaxBodyH(winH, false, true)
			emptyInnerW := modalInnerW(emptyModalW, winW)
			modelEmptyScrolls = 1+wrappedLines(emptyDesc, emptyInnerW) > emptyBodyH
			var emptyBody m.Node = m.VStack(
				m.Text("No models available", m.NewStyle().FGColor(th.FGHighlight).BGColor(th.BG).Bold().NoWrapText()),
				m.Text(emptyDesc, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100).BGColor(th.BG))
			emptyHintBudget := emptyInnerW - L.GapCol - (m.StringWidth("Manage providers") + 4)
			emptyModelHint := pickFitHint(
				emptyHintBudget,
				"⏎ open providers · esc close",
				"⏎ open · esc close",
				"⏎ open · esc",
				"esc close",
				"esc",
			)
			if modelEmptyScrolls {
				emptyBody = m.Box(m.Props{
					Key:            "model-empty-scroll-wrap",
					Style:          m.NewStyle().WPct(100).H(emptyBodyH).MaxH(emptyBodyH).Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setModelEmptyScrollFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setModelEmptyScrollFocused(false) },
				}, m.ScrollView(m.ScrollViewProps{
					ID:        "model-empty-scroll",
					Focusable: true,
					Style:     m.NewStyle().WPct(100).H(emptyBodyH).MaxH(emptyBodyH).Fixed(),
				}, m.Box(m.Props{
					Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0),
				}, emptyBody)))
				if modelEmptyScrollFocused {
					emptyModelHint = pickFitHint(
						emptyHintBudget,
						"↑↓ scroll · tab focus · esc close",
						"↑↓ scroll · tab · esc close",
						"↑↓ scroll · esc close",
						"↑↓ · esc close",
						"esc close",
						"esc",
					)
				} else {
					emptyModelHint = pickFitHint(
						emptyHintBudget,
						"⏎ open providers · tab focus · esc close",
						"⏎ open · tab focus · esc close",
						"⏎ open · esc close",
						"esc close",
						"esc",
					)
				}
			}
			modelModal = keyedNode("chat-model-modal", uiModal(
				true,
				"Select model",
				"",
				emptyModalW,
				winW,
				winH,
				modalFooter(L, th, emptyModelHint,
					uiBtnAutoFocus("model-manage-providers", "Manage providers", m.ButtonSolid, m.RolePrimary, false, manageProvidersClick),
				),
				closeModelPicker,
				emptyBody,
			))
		} else {
			activeModelKey := activeModelEntryKey(modelList, effModel, effProvider)
			var filteredModels []modelEntry
			modelUsedFuzzy := false
			q := strings.ToLower(strings.TrimSpace(modelFilter))
			if q == "" {
				filteredModels = modelList
			} else {
				type rankedModel struct {
					entry modelEntry
					rank  int
					score int
				}
				var ranked []rankedModel
				for _, item := range modelList {
					modelLow := strings.ToLower(strings.TrimSpace(item.Model))
					if modelLow == q {
						ranked = append(ranked, rankedModel{entry: item, rank: 0})
						continue
					}
					if strings.HasPrefix(modelLow, q) {
						ranked = append(ranked, rankedModel{entry: item, rank: 1})
						continue
					}
					if strings.Contains(modelLow, q) {
						ranked = append(ranked, rankedModel{entry: item, rank: 2})
						continue
					}
					hay := cmp.Or(item.Search, item.Model+" "+item.ProviderTitle+" "+item.Provider)
					if strings.Contains(strings.ToLower(hay), q) {
						ranked = append(ranked, rankedModel{entry: item, rank: 3})
					}
				}
				if len(ranked) > 0 {
					slices.SortStableFunc(ranked, func(a, b rankedModel) int {
						return cmp.Compare(a.rank, b.rank)
					})
					filteredModels = make([]modelEntry, len(ranked))
					for i, r := range ranked {
						filteredModels[i] = r.entry
					}
				} else if len(q) >= 2 {
					var fuzzy []rankedModel
					for _, item := range modelList {
						if sc, _, ok := m.FuzzyMatch(q, item.Model); ok {
							fuzzy = append(fuzzy, rankedModel{entry: item, rank: 2, score: sc})
							continue
						}
						if sc, _, ok := m.FuzzyMatch(q, item.ProviderTitle); ok {
							fuzzy = append(fuzzy, rankedModel{entry: item, rank: 1, score: sc})
							continue
						}
						hay := cmp.Or(item.Search, item.Model+" "+item.ProviderTitle+" "+item.Provider)
						if sc, _, ok := m.FuzzyMatch(q, hay); ok {
							fuzzy = append(fuzzy, rankedModel{entry: item, rank: 0, score: sc})
						}
					}
					if len(fuzzy) > 0 {
						modelUsedFuzzy = true
						slices.SortStableFunc(fuzzy, func(a, b rankedModel) int {
							if r := cmp.Compare(b.rank, a.rank); r != 0 {
								return r
							}
							return cmp.Compare(b.score, a.score)
						})
						filteredModels = make([]modelEntry, len(fuzzy))
						for i, r := range fuzzy {
							filteredModels[i] = r.entry
						}
					}
				}
			}
			clampedModelIdx := 0
			if len(filteredModels) > 0 {
				clampedModelIdx = max(0, min(modelSelIdx, len(filteredModels)-1))
			}
			showModelList := len(modelList) > 0 && modelErr == ""
			modelModalW := L.DialogAuthW
			if !showModelList {
				modelModalW = L.DialogFormW
				if modelErr != "" {
					modelModalW = max(L.DialogFormW, 68)
				}
			}
			modelInnerW := modalInnerW(modelModalW, winW)
			modelBodyH := modalMaxBodyH(winH, false, true)
			effRows := 0
			if showModelList && len(efforts) > 0 {
				effWidths := make([]int, 0, len(efforts))
				for _, ev := range efforts {
					effWidths = append(effWidths, m.StringWidth(ev)+2)
				}
				effAvailW := max(8, modelInnerW-m.StringWidth("Effort")-L.GapInline)
				effRows = estimateWrapRows(effWidths, effAvailW, 1, 1)
			}
			// Show effort row when filter + at least 1 model row + effort row fit inside modelBodyH.
			showEffortRow := showModelList && effRows > 0 && modelBodyH >= 2+effRows
			modelGap := 1
			if showEffortRow {
				if modelBodyH < 4+effRows {
					modelGap = 0
				}
			} else if modelBodyH <= 2 {
				modelGap = 0
			}
			// Non-list body rows: 1-row filter input + gap before list, plus gap + effort row if shown.
			nonListRows := 1 + modelGap
			if showEffortRow {
				nonListRows += modelGap + effRows
			}
			maxListH := min(12, max(1, modelBodyH-nonListRows))
			listH := min(maxListH, max(1, len(filteredModels)))
			modelScrolling := len(filteredModels) > listH
			modelRowRightPad := 0
			if modelScrolling {
				modelRowRightPad = L.ScrollGap
			}
			maxProvW := max(12, modelInnerW*40/100)
			selectModelIdx := func(idx int) {
				reqSwitchSeq := link.ProfileSwitchSeq
				reqSID := active.ID
				if !showModelList || idx < 0 || idx >= len(filteredModels) {
					return
				}
				e := filteredModels[idx]
				closeModelPicker()
				tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
				if !ok || tokSeq != reqSwitchSeq {
					return
				}
				reqProfile := link.Profile
				if reqProfile == "" {
					if curLink := p.app.Link.Get(); curLink.ProfileSwitchSeq == reqSwitchSeq {
						reqProfile = curLink.Profile
					}
				}
				if reqSID != "" {
					p.app.SetModelFor(reqSwitchSeq, reqSID, e.Provider, e.Model, "")
					return
				}
				if e.IsAlias && e.DirectEndpoint {
					p.app.Notify("warning", "Model", "Direct-endpoint aliases can only be selected after starting a conversation.")
					return
				}
				prov := cmp.Or(e.Provider, e.TargetProvider)
				mid := cmp.Or(e.TargetModel, e.Model)
				if prov == "" && !strings.Contains(mid, "://") {
					if pPart, mPart, ok := strings.Cut(mid, ":"); ok && pPart != "" && mPart != "" {
						if ps := knownProvidersRef.Current.Load(); ps != nil {
							if _, known := (*ps)[strings.ToLower(strings.TrimSpace(pPart))]; known {
								prov, mid = pPart, mPart
							}
						}
					}
				}
				if prov == "" {
					prov = strings.TrimSpace(effProvider)
				}
				if prov == "" {
					p.app.Notify("error", "Model", "Choose a provider-backed model to set as the default for new conversations.")
					return
				}
				cli := p.app.Client()
				if cli == nil {
					p.app.Notify("error", "Model", "Not connected to server.")
					return
				}
				if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					return
				}
				gseq := modelGuardSeqRef.Current.Add(1)
				go func() {
					if !mountedChatRef.Current.Load() || modelGuardSeqRef.Current.Load() != gseq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return
					}
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					gr, err := providerv1connect.NewProviderServiceClient(cli.Conn()).Guard(ctx, &providerv1.GuardRequest{
						Provider: prov,
						Model:    mid,
						Profile:  reqProfile,
						Setting:  "model",
					})
					if !mountedChatRef.Current.Load() || modelGuardSeqRef.Current.Load() != gseq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return
					}
					if err != nil {
						if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							return
						}
						p.app.Notify("error", "Model", state.CleanCLIGuidance(state.ErrorMessage(err)))
						return
					}
					if gr != nil && gr.GetNever() {
						refusal := cmp.Or(state.CleanCLIGuidance(gr.GetText()), fmt.Sprintf("%s cannot be set as the default model.", mid))
						if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							return
						}
						p.app.Notify("error", cmp.Or(state.CleanText(gr.GetTitle()), "Model blocked"), refusal)
						return
					}
					if gr != nil && len(gr.GetWarnings()) > 0 {
						warnMsg := state.CleanCLIGuidance(gr.GetText())
						if warnMsg == "" {
							var lines []string
							for _, w := range gr.GetWarnings() {
								if txt := state.CleanCLIGuidance(w.GetText()); txt != "" {
									lines = append(lines, txt)
								}
							}
							warnMsg = cmp.Or(strings.Join(lines, "\n"), fmt.Sprintf("Allow %s as the default model?", mid))
						}
						nextGuard := &chatModelGuardConfirm{
							title:            cmp.Or(oneLine(state.CleanText(gr.GetTitle()), 0), "Confirm default model"),
							message:          warnMsg,
							provider:         prov,
							model:            mid,
							token:            gr.GetToken(),
							profileSwitchSeq: reqSwitchSeq,
						}
						updateModelGuard(func(prev *chatModelGuardConfirm) *chatModelGuardConfirm {
							if prev != nil || !mountedChatRef.Current.Load() || modelGuardSeqRef.Current.Load() != gseq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								return prev
							}
							return nextGuard
						})
						return
					}
					token := ""
					if gr != nil {
						token = gr.GetToken()
					}
					if !mountedChatRef.Current.Load() || modelGuardSeqRef.Current.Load() != gseq || !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return
					}
					p.app.SetModelFor(reqSwitchSeq, "", prov, mid, token)
				}()
			}
			var pickerBody m.Node
			switch {
			case modelErr != "":
				errText := "Failed to load models: " + modelErr
				modelErrScrolls = wrappedLines(errText, modelInnerW) > modelBodyH
				if modelErrScrolls {
					pickerBody = m.Box(m.Props{
						Key:   "model-err-scroll-wrap",
						Style: m.NewStyle().WPct(100).H(modelBodyH).MaxH(modelBodyH).Fixed(),
						OnFocusCapture: func(*m.FocusEvent) {
							setModelErrScrollFocused(true)
							setModelManageFocused(false)
						},
						OnBlurCapture: func(*m.FocusEvent) { setModelErrScrollFocused(false) },
					}, m.ScrollView(m.ScrollViewProps{
						ID:        "model-err-scroll",
						Focusable: true,
						Style:     m.NewStyle().WPct(100).H(modelBodyH).MaxH(modelBodyH).Fixed(),
					}, m.Box(m.Props{
						Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0),
					}, m.Text(errText, m.NewStyle().FGColor(th.Error).BGColor(th.BG).WrapMode(m.WrapWord)))))
				} else {
					pickerBody = m.Box(m.Props{Style: m.NewStyle().WPct(100)},
						m.Text(errText, m.NewStyle().FGColor(th.Error).BGColor(th.BG).WrapMode(m.WrapWord)),
					)
				}
			case !showModelList:
				pickerBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter)},
					m.Spinner(m.SpinnerProps{Label: "Loading models…", Role: m.RolePrimary}),
				)
			case len(filteredModels) == 0:
				pickerBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 0, 0, 2)},
					m.Text("No matching models", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText()),
				)
			default:
				pickerBody = m.VirtualList(m.VirtualListProps[modelEntry]{
					ID:         "model-picker-list",
					Items:      filteredModels,
					Selected:   &clampedModelIdx,
					ItemHeight: 1,
					ItemKey:    func(e modelEntry) string { return cmp.Or(e.Key, e.Provider+"/"+e.Model) },
					Style:      m.NewStyle().WPct(100).H(listH).Fixed(),
					OnSelect: func(idx int, _ modelEntry) {
						modelUserMovedRef.Current.Store(true)
						setModelSelIdx(idx)
					},
					OnActivate: func(idx int, _ modelEntry) {
						selectModelIdx(idx)
					},
					RenderItem: func(e modelEntry, _ int, selected, listFocused bool) m.Node {
						rowFocused := modelFilterFocused || listFocused
						isActive := activeModelKey != "" && cmp.Or(e.Key, e.Provider+"/"+e.Model) == activeModelKey
						mark := " "
						markSt := m.NewStyle().W(2).Fixed().NoWrapText()
						if isActive {
							mark = "●"
							markSt = markSt.FGColor(selectedAccentFG(th, th.Primary, selected)).Bold()
						}
						if selected && rowFocused && isActive {
							markSt = markSt.FGColor(th.FGHighlightStrong)
						}
						modelAllowFuzzy := false
						provAllowFuzzy := false
						if q != "" && modelUsedFuzzy {
							modelRunes := []rune(e.Model)
							provRunes := []rune(e.ProviderTitle)
							modelExact := len(matchLabelRunes(modelRunes, q, false)) > 0
							provExact := len(matchLabelRunes(provRunes, q, false)) > 0
							if !modelExact && !provExact {
								if len(matchLabelRunes(modelRunes, q, true)) > 0 {
									modelAllowFuzzy = true
								} else if len(matchLabelRunes(provRunes, q, true)) > 0 {
									provAllowFuzzy = true
								}
							}
						}
						leftModel := m.HStack(
							m.Text(mark, markSt),
							renderModelLabel(e.Model, q, modelAllowFuzzy, selected, rowFocused, th),
						).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
						return listRowFocusPad(L, th, selected, rowFocused, 0, modelRowRightPad,
							m.HStack(
								leftModel,
								renderModelProvider(e.ProviderTitle, q, provAllowFuzzy, maxProvW, selected, rowFocused, th),
							).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
						)
					},
				}).Key(fmt.Sprintf("model-picker-list-%d-%s", link.ProfileSwitchSeq, q))
			}
			clearModelFilter := func() {
				empty := ""
				modelFilterRef.Current.Store(&empty)
				modelUserMovedRef.Current.Store(false)
				setModelFilter("")
				setModelSelIdx(findActiveModelIdx(modelList, effModel, effProvider))
				setModelClearFocused(false)
				setModelEffortFocused(false)
				setModelManageFocused(false)
				setModelFilterFocused(true)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("model-filter")
				}
			}
			var modelBodyParts []m.Node
			if showModelList {
				modelFilterBox := m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0).H(1),
					OnFocusCapture: func(*m.FocusEvent) {
						setModelFilterFocused(true)
						setModelClearFocused(false)
						setModelEffortFocused(false)
						setModelManageFocused(false)
					},
					OnBlurCapture: func(*m.FocusEvent) { setModelFilterFocused(false) },
				},
					m.Input(m.InputProps{
						ID:          "model-filter",
						Value:       &modelFilter,
						Prefix:      ">",
						Placeholder: "Filter models…",
						AutoFocus:   true,
						Rounded:     m.RadiusNone,
						OnChange: func(v string) {
							modelUserMovedRef.Current.Store(true)
							nv := v
							modelFilterRef.Current.Store(&nv)
							setModelFilter(v)
							setModelSelIdx(0)
							if v == "" {
								setModelClearFocused(false)
							}
						},
						OnSubmit: func(string) {
							selectModelIdx(clampedModelIdx)
						},
						Style: formInputStyle(th).WPct(100),
					}),
				)
				modelFilterParts := []m.Node{modelFilterBox}
				if modelFilter != "" {
					modelFilterParts = append(modelFilterParts, m.Box(m.Props{
						Style: m.NewStyle().Fixed().BGColor(th.BG),
						OnFocusCapture: func(*m.FocusEvent) {
							setModelClearFocused(true)
							setModelFilterFocused(false)
							setModelEffortFocused(false)
							setModelManageFocused(false)
						},
						OnBlurCapture: func(*m.FocusEvent) { setModelClearFocused(false) },
					}, flushTextBtn("model-filter-clear", "Clear", th.FGSecondary, clearModelFilter)))
				} else if modelLoading {
					modelFilterParts = append(modelFilterParts, m.Spinner(m.SpinnerProps{Label: "Refreshing…", Role: m.RoleDefault, Style: m.NewStyle().BGColor(th.BG).Fixed()}))
				}
				modelFilterRow := m.HStack(modelFilterParts...).Gap(L.GapInline).Style(
					m.NewStyle().WPct(100).Align(m.AlignCenter),
				)
				modelBodyParts = append(modelBodyParts, modelFilterRow)
			}
			modelBodyParts = append(modelBodyParts, pickerBody)
			if showEffortRow {
				effChips := make([]m.Node, 0, len(efforts))
				effSwitchSeq := link.ProfileSwitchSeq
				effSID := active.ID
				for _, ev := range efforts {
					val := ev
					isActiveEff := strings.EqualFold(strings.TrimSpace(effEffort), strings.TrimSpace(val))
					effChips = append(effChips, segmentedChip("model-effort-"+val, val, m.Color{}, isActiveEff, func() {
						if !p.app.CheckProfileSeq(effSwitchSeq) {
							return
						}
						if isActiveEff {
							p.app.SetEffortFor(effSwitchSeq, effSID, "")
						} else {
							p.app.SetEffortFor(effSwitchSeq, effSID, val)
						}
					}))
				}
				effortRow := m.Box(m.Props{
					Style: m.NewStyle().WPct(100).BGColor(th.BG),
					OnFocusCapture: func(*m.FocusEvent) {
						setModelEffortFocused(true)
						setModelFilterFocused(false)
						setModelClearFocused(false)
						setModelManageFocused(false)
					},
					OnBlurCapture: func(ev *m.FocusEvent) {
						if ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
							return
						}
						setModelEffortFocused(false)
					},
				}, m.HStack(
					m.Text("Effort", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Fixed()),
					m.HStack(effChips...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).WrapItems().BGColor(th.BG)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart).BGColor(th.BG)))
				modelBodyParts = append(modelBodyParts, effortRow)
			}
			escHint := "esc close"
			if showModelList && modelFilter != "" {
				escHint = "esc clear"
			}
			isModelClearFocused := showModelList && modelFilter != "" && modelClearFocused
			isModelEffortFocused := showEffortRow && modelEffortFocused
			isModelManageFocused := modelManageFocused
			var modelFooterHint string
			if modelErr != "" {
				errBtnsW := m.StringWidth("Manage providers") + 4 + L.GapInline + m.StringWidth("Retry") + 4
				errHintBudget := modelInnerW - L.GapCol - errBtnsW
				if modelErrScrolls && modelErrScrollFocused {
					modelFooterHint = pickFitHint(
						errHintBudget,
						"↑↓ scroll · tab focus · esc close",
						"↑↓ scroll · tab · esc close",
						"↑↓ scroll · esc close",
						"↑↓ · esc close",
						"esc close",
						"esc",
					)
				} else if isModelManageFocused {
					modelFooterHint = pickFitHint(
						errHintBudget,
						"⏎ providers · tab focus · esc close",
						"⏎ providers · tab focus · esc",
						"⏎ open · tab focus · esc",
						"tab focus · esc close",
						"esc close",
						"esc",
					)
				} else {
					modelFooterHint = pickFitHint(
						errHintBudget,
						"⏎ retry · tab focus · esc close",
						"⏎ retry · tab focus · esc",
						"tab switch · ⏎ select · esc close",
						"tab focus · esc close",
						"esc close",
						"esc",
					)
				}
			} else {
				modelHintBudget := modelInnerW - L.GapCol - (m.StringWidth("Manage providers") + 4)
				switch {
				case isModelClearFocused:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"⏎ clear · tab focus · "+escHint,
						"⏎ clear · tab · "+escHint,
						"⏎ clear · "+escHint,
						escHint,
						"esc",
					)
				case isModelEffortFocused:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"⏎ set effort · tab focus · "+escHint,
						"⏎ apply · tab focus · "+escHint,
						"⏎ set effort · "+escHint,
						"tab focus · "+escHint,
						escHint,
						"esc",
					)
				case isModelManageFocused && showModelList:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"⏎ open providers · tab focus · "+escHint,
						"⏎ providers · tab focus · "+escHint,
						"⏎ open · tab focus · "+escHint,
						"⏎ open · "+escHint,
						escHint,
						"esc",
					)
				case !showModelList:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"⏎ open providers · "+escHint,
						"⏎ providers · "+escHint,
						"⏎ open · "+escHint,
						escHint,
						"esc",
					)
				case len(filteredModels) == 0:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"tab focus · "+escHint,
						"tab · "+escHint,
						escHint,
						"esc",
					)
				case len(filteredModels) == 1:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"⏎ select · tab focus · "+escHint,
						"⏎ select · tab · "+escHint,
						"⏎ select · "+escHint,
						escHint,
						"esc",
					)
				default:
					modelFooterHint = pickFitHint(
						modelHintBudget,
						"↑↓ navigate · ⏎ select · tab focus · "+escHint,
						"↑↓ · ⏎ select · tab focus · "+escHint,
						"↑↓ navigate · ⏎ select · "+escHint,
						"↑↓ · ⏎ select · "+escHint,
						"⏎ select · "+escHint,
						escHint,
						"esc",
					)
				}
			}
			focusModelFilter := func() {
				if !isModelClearFocused {
					return
				}
				setModelClearFocused(false)
				setModelFilterFocused(true)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("model-filter")
				}
			}
			modelBody := m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Col().GapAll(modelGap).BGColor(th.BG),
				OnKeyDown: func(ev *m.KeyEvent) {
					if !showModelList || len(filteredModels) == 0 || ev.Mod != m.ModNone || isModelEffortFocused {
						return
					}
					if ev.Target != nil && ev.Target.ID() == "model-picker-list" {
						return
					}
					switch ev.Key {
					case m.KeyUp:
						ev.StopPropagation()
						ev.PreventDefault()
						modelUserMovedRef.Current.Store(true)
						setModelSelIdx(max(0, clampedModelIdx-1))
						focusModelFilter()
					case m.KeyDown:
						ev.StopPropagation()
						ev.PreventDefault()
						modelUserMovedRef.Current.Store(true)
						setModelSelIdx(min(len(filteredModels)-1, clampedModelIdx+1))
						focusModelFilter()
					case m.KeyPageUp:
						ev.StopPropagation()
						ev.PreventDefault()
						modelUserMovedRef.Current.Store(true)
						setModelSelIdx(max(0, clampedModelIdx-listH))
						focusModelFilter()
					case m.KeyPageDown:
						ev.StopPropagation()
						ev.PreventDefault()
						modelUserMovedRef.Current.Store(true)
						setModelSelIdx(min(len(filteredModels)-1, clampedModelIdx+listH))
						focusModelFilter()
					}
				},
			}, modelBodyParts...)
			modelFooterBtns := []m.Node{
				m.Box(m.Props{
					Style: m.NewStyle().Fixed().BGColor(th.BG),
					OnFocusCapture: func(*m.FocusEvent) {
						setModelManageFocused(true)
						setModelFilterFocused(false)
						setModelClearFocused(false)
						setModelEffortFocused(false)
						setModelErrScrollFocused(false)
					},
					OnBlurCapture: func(*m.FocusEvent) { setModelManageFocused(false) },
				}, uiBtn("model-manage-providers", "Manage providers", m.ButtonFlat, m.RoleDefault, false, manageProvidersClick)),
			}
			if modelErr != "" {
				modelFooterBtns = append(modelFooterBtns,
					uiBtnAutoFocus("model-retry", "Retry", m.ButtonSolid, m.RolePrimary, false, openModelPicker),
				)
			}
			onModelEscape := func() {
				if showModelList && modelFilter != "" {
					clearModelFilter()
					return
				}
				closeModelPicker()
			}
			modelModal = keyedNode("chat-model-modal", uiModalWithEscape(
				true,
				"Select model",
				"",
				modelModalW,
				winW,
				winH,
				modalFooter(L, th, modelFooterHint, modelFooterBtns...),
				closeModelPicker,
				onModelEscape,
				modelBody,
			))
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !modelDialogOpen || !modelErrScrolls {
			setModelErrScrollFocused(false)
		}
		if !modelDialogOpen || !modelEmptyScrolls {
			setModelEmptyScrollFocused(false)
		}
		return nil
	}, modelDialogOpen, modelErrScrolls, modelEmptyScrolls)

	// Rename session modal.
	var renameModal m.Node
	if renameID != "" {
		renID := renameID
		renSwitchSeq := link.ProfileSwitchSeq
		closeRename := func() {
			setRenameID("")
			setRenameDraft("")
			setRenameInitialTitle("")
			setRenameCancelFocused(false)
		}
		trimmedRename := strings.TrimSpace(renameDraft)
		canSaveRename := trimmedRename != "" && trimmedRename != renameInitialTitle
		submitRename := func(val string) {
			trimmed := strings.TrimSpace(val)
			if trimmed == "" || trimmed == renameInitialTitle {
				return
			}
			closeRename()
			if !p.app.CheckProfileSeq(renSwitchSeq) {
				return
			}
			p.app.RenameSession(renID, trimmed)
		}
		var renHeader m.Node
		switch {
		case renameInitialTitle == "":
			renHeader = m.Text("New session title", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate())
		case trimmedRename != renameInitialTitle:
			renHeader = m.RichText(
				m.Props{Style: m.NewStyle().WPct(100).BGColor(th.BG).NoWrapText().Truncate()},
				m.S("Current: ", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG)),
				m.S(renameInitialTitle, m.NewStyle().FGColor(th.FGHighlight).BGColor(th.BG).Bold()),
			)
		default:
			renHeader = m.Text("Session title", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate())
		}
		renBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth("Save") + 4
		renHintBudget := modalInnerW(L.DialogFormW, winW) - L.GapCol - renBtnsW
		var renHint string
		switch {
		case renameCancelFocused:
			renHint = pickFitHint(
				renHintBudget,
				"⏎ cancel · tab focus · esc close",
				"⏎ cancel · tab focus · esc",
				"⏎ cancel · esc close",
				"⏎ cancel · esc",
				"esc close",
				"esc",
			)
		case canSaveRename:
			renHint = pickFitHint(
				renHintBudget,
				"⏎ save · tab focus · esc close",
				"⏎ save · tab focus · esc",
				"⏎ save · esc close",
				"⏎ save · esc",
				"esc close",
				"esc",
			)
		default:
			renHint = pickFitHint(
				renHintBudget,
				"tab focus · esc close",
				"tab focus · esc",
				"esc close",
				"esc",
			)
		}
		renameInput := m.Input(m.InputProps{
			ID:          "rename-session-input",
			Value:       &renameDraft,
			Placeholder: "Session title…",
			AutoFocus:   true,
			Rounded:     m.RadiusNone,
			OnChange:    setRenameDraft,
			OnSubmit:    submitRename,
			Style:       formInputStyle(th).WPct(100),
		})
		renameModal = keyedNode("chat-rename-modal", uiModal(
			true,
			"Rename session",
			"",
			L.DialogFormW,
			winW,
			winH,
			modalFooter(L, th, renHint,
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed().BGColor(th.BG),
					OnFocusCapture: func(*m.FocusEvent) { setRenameCancelFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setRenameCancelFocused(false) },
				}, uiBtn("ren-cancel-btn", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeRename)),
				uiBtn("ren-save-btn", "Save", m.ButtonSolid, m.RolePrimary, !canSaveRename, func() { submitRename(renameDraft) }),
			),
			closeRename,
			m.VStack(renHeader, renameInput).Gap(0).Style(m.NewStyle().WPct(100).BGColor(th.BG)),
		))
	}

	// Restore checkpoint confirmation modal.
	var restoreModal m.Node
	restoreScrolls := false
	if confirmRestoreHash != "" {
		rHash := confirmRestoreHash
		rShort := cmp.Or(confirmRestoreShort, rHash)
		rReason := confirmRestoreReason
		rSessID := active.ID
		rProfile := link.Profile
		rSwitchSeq := link.ProfileSwitchSeq
		rBusy := restoringHash != ""
		closeRestore := func() {
			setConfirmRestoreHash("")
			setConfirmRestoreShort("")
			setConfirmRestoreReason("")
			setRestoreScrollFocused(false)
		}
		desc := fmt.Sprintf("Restore checkpoint %s? This rewinds workspace files and conversation state to this snapshot.", rShort)
		if rReason != "" {
			desc = fmt.Sprintf("Restore checkpoint %s (%s)? This rewinds workspace files and conversation state to this snapshot.", rShort, rReason)
		}
		restoreModalW, restoreHint := confirmModalMetrics(L, winW, "Cancel", "Restore")
		restoreBodyH := modalMaxBodyH(winH, false, true)
		restoreInnerW := modalInnerW(restoreModalW, winW)
		restoreScrolls = wrappedLines(desc, restoreInnerW) > restoreBodyH
		var restoreBody m.Node = m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord))
		if restoreScrolls {
			restoreBody = m.Box(m.Props{
				Key:            "cp-restore-scroll-wrap",
				Style:          m.NewStyle().WPct(100).H(restoreBodyH).MaxH(restoreBodyH).Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { setRestoreScrollFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setRestoreScrollFocused(false) },
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "cp-restore-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(restoreBodyH).MaxH(restoreBodyH).Fixed(),
			}, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0),
			}, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))))
			restoreBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth("Restore") + 4
			restoreHintBudget := restoreInnerW - L.GapCol - restoreBtnsW
			if restoreScrollFocused {
				restoreHint = pickFitHint(restoreHintBudget, "↑↓ scroll · tab focus · esc close", "↑↓ scroll · tab · esc close", "↑↓ scroll · esc close", "↑↓ · esc close", "esc close", "esc")
			} else {
				restoreHint = pickFitHint(restoreHintBudget, "tab focus · ⏎ select · esc close", "tab focus · ⏎ select · esc", "⏎ select · esc close", "esc close", "esc")
			}
		}
		restoreModal = keyedNode("chat-restore-modal", uiModal(
			true,
			"Restore checkpoint?",
			"",
			restoreModalW,
			winW,
			winH,
			modalFooter(L, th, restoreHint,
				uiBtnAutoFocus("cp-restore-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeRestore),
				uiBtn("cp-restore-confirm", "Restore", m.ButtonSolid, m.RoleWarning, rBusy, func() {
					if rBusy || rSessID == "" {
						return
					}
					tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
					if !ok || tokSeq != rSwitchSeq {
						closeRestore()
						return
					}
					reqProfile := rProfile
					if reqProfile == "" {
						if curLink := p.app.Link.Get(); curLink.ProfileSwitchSeq == rSwitchSeq {
							reqProfile = curLink.Profile
						}
					}
					cli := p.app.Client()
					if cli == nil {
						closeRestore()
						if p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) {
							p.app.Notify("error", "Restore", "Not connected to server.")
						}
						return
					}
					if !p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) {
						closeRestore()
						return
					}
					closeRestore()
					seq := restoreSeqRef.Current.Add(1)
					setRestoringHash(rHash)
					go func() {
						defer func() {
							if !mountedChatRef.Current.Load() || restoreSeqRef.Current.Load() != seq {
								return
							}
							if !p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) && p.app.Link.Get().ProfileSwitchSeq != rSwitchSeq {
								return
							}
							updateRestoringHash(func(cur string) string {
								if !mountedChatRef.Current.Load() || restoreSeqRef.Current.Load() != seq {
									return cur
								}
								if !p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) && p.app.Link.Get().ProfileSwitchSeq != rSwitchSeq {
									return cur
								}
								return ""
							})
						}()
						if !p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) {
							return
						}
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						_, err := checkpointsv1connect.NewCheckpointServiceClient(cli.Conn()).Restore(ctx, &checkpointsv1.RestoreRequest{
							SessionId:  rSessID,
							Checkpoint: rHash,
							All:        true,
							Profile:    reqProfile,
						})
						if !p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) {
							return
						}
						if err != nil {
							p.app.Notify("error", "Restore", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "Checkpoint", "Restored "+rShort+".")
						if mountedChatRef.Current.Load() && restoreSeqRef.Current.Load() == seq && p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) {
							setCpReloadSeq(func(n uint64) uint64 {
								if !mountedChatRef.Current.Load() || restoreSeqRef.Current.Load() != seq || !p.app.CheckProfileStable(rSwitchSeq, startRollbackSeq) {
									return n
								}
								return n + 1
							})
						}
					}()
				}),
			),
			closeRestore,
			restoreBody,
		))
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if confirmRestoreHash == "" || !restoreScrolls {
			setRestoreScrollFocused(false)
		}
		return nil
	}, confirmRestoreHash != "", restoreScrolls)

	// Default model safeguard confirmation modal (when picking a guarded model on New conversation).
	var modelGuardModal m.Node
	mgScrolls := false
	if modelGuard != nil {
		mg := modelGuard
		closeModelGuard := func() {
			modelGuardSeqRef.Current.Add(1)
			setMgScrollFocused(false)
			updateModelGuard(func(*chatModelGuardConfirm) *chatModelGuardConfirm { return nil })
		}
		mgW, mgHint := confirmModalMetrics(L, winW, "Cancel", "Allow and set default")
		mgBodyH := modalMaxBodyH(winH, false, true)
		mgInnerW := modalInnerW(mgW, winW)
		mgScrolls = wrappedLines(mg.message, mgInnerW) > mgBodyH
		var mgBody m.Node = m.Text(mg.message, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord))
		if mgScrolls {
			mgBody = m.Box(m.Props{
				Key:            "chat-mguard-scroll-wrap",
				Style:          m.NewStyle().WPct(100).H(mgBodyH).MaxH(mgBodyH).Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { setMgScrollFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setMgScrollFocused(false) },
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "chat-mguard-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(mgBodyH).MaxH(mgBodyH).Fixed(),
			}, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0),
			}, m.Text(mg.message, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))))
			mgBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth("Allow and set default") + 4
			mgHintBudget := mgInnerW - L.GapCol - mgBtnsW
			if mgScrollFocused {
				mgHint = pickFitHint(mgHintBudget, "↑↓ scroll · tab focus · esc close", "↑↓ scroll · tab · esc close", "↑↓ scroll · esc close", "↑↓ · esc close", "esc close", "esc")
			} else {
				mgHint = pickFitHint(mgHintBudget, "tab focus · ⏎ select · esc close", "tab focus · ⏎ select · esc", "⏎ select · esc close", "esc close", "esc")
			}
		}
		modelGuardModal = keyedNode("chat-mguard-modal", uiModal(
			true,
			mg.title,
			"",
			mgW,
			winW,
			winH,
			modalFooter(L, th, mgHint,
				uiBtnAutoFocus("chat-mguard-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeModelGuard),
				uiBtn("chat-mguard-ok", "Allow and set default", m.ButtonSolid, m.RoleWarning, false, func() {
					closeModelGuard()
					if !p.app.CheckProfileSeq(mg.profileSwitchSeq) {
						return
					}
					p.app.SetModelFor(mg.profileSwitchSeq, "", mg.provider, mg.model, mg.token)
				}),
			),
			closeModelGuard,
			mgBody,
		))
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if modelGuard == nil || !mgScrolls {
			setMgScrollFocused(false)
		}
		return nil
	}, modelGuard != nil, mgScrolls)

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()},
		sidebar,
		center,
		inspector,
		narrowSideModal,
		narrowInspModal,
		tailModal,
		modelModal,
		modelGuardModal,
		renameModal,
		restoreModal,
	)
})

type chatModelGuardConfirm struct {
	title            string
	message          string
	provider         string
	model            string
	token            string
	profileSwitchSeq uint64
}

type modelPickerLoadState struct {
	loading bool
	err     string
	list    []modelEntry
}

type modelEntry struct {
	Key            string
	Provider       string
	ProviderTitle  string
	Model          string
	TargetProvider string
	TargetModel    string
	IsAlias        bool
	DirectEndpoint bool
	Search         string
}

func activeModelEntryKey(models []modelEntry, effModel, effProvider string) string {
	em := strings.TrimSpace(effModel)
	if em == "" {
		return ""
	}
	ep := strings.TrimSpace(effProvider)
	fallbackKey := ""
	for _, e := range models {
		if !strings.EqualFold(strings.TrimSpace(e.Model), em) {
			continue
		}
		key := cmp.Or(e.Key, e.Provider+"/"+e.Model)
		if ep != "" && strings.EqualFold(strings.TrimSpace(e.Provider), ep) {
			return key
		}
		if fallbackKey == "" {
			fallbackKey = key
		}
	}
	return fallbackKey
}

func findActiveModelIdx(models []modelEntry, effModel, effProvider string) int {
	key := activeModelEntryKey(models, effModel, effProvider)
	if key == "" {
		return 0
	}
	for i, e := range models {
		if cmp.Or(e.Key, e.Provider+"/"+e.Model) == key {
			return i
		}
	}
	return 0
}

func effectiveChatConfig(active state.SessionView) (model, provider, providerTitle, effort string) {
	st := active.State
	ci := active.ChatInfo
	model = cmp.Or(st.GetModel(), ci.GetModel())
	provider = cmp.Or(st.GetProvider(), ci.GetProvider())
	providerTitle = cmp.Or(st.GetProviderTitle(), ci.GetProviderTitle(), provider)
	effort = cmp.Or(st.GetReasoningEffort(), ci.GetEffort())
	return model, provider, providerTitle, effort
}

func formatEffortLabel(effort string, compact bool) string {
	e := strings.TrimSpace(effort)
	if e == "" {
		if compact {
			return "Eff: auto"
		}
		return "Effort: default"
	}
	if compact {
		switch strings.ToLower(e) {
		case "medium":
			return "Eff: med"
		case "minimal":
			return "Eff: min"
		default:
			return "Eff: " + e
		}
	}
	return "Effort: " + e
}

func formatHeaderVoiceLabel(stage string, compact bool) string {
	stage = strings.TrimSpace(stage)
	if compact {
		switch stage {
		case "Listening":
			return "● Mic"
		case "Hearing speech":
			return "● Hear"
		case "Waiting for wake word":
			return "● Wake"
		case "Recording":
			return "● Rec"
		case "Transcribing":
			return "● STT"
		case "Thinking":
			return "● Think"
		case "Speaking":
			return "● Talk"
		case "Starting":
			return "● Start"
		case "Paused":
			return "● Paused"
		case "Idle":
			return "● Idle"
		default:
			return "● Voice"
		}
	}
	if stage != "" {
		return "● " + stage
	}
	return "● Voice"
}

type chatFocusTracker struct {
	target    string
	found     bool
	altTarget string
	altFound  bool
}

func (t *chatFocusTracker) seen(id string) {
	if t == nil {
		return
	}
	if t.target != "" && id == t.target {
		t.found = true
	}
	if t.altTarget != "" && id == t.altTarget {
		t.altFound = true
	}
}

type chatVPRange struct {
	sessID string
	start  int
	end    int
	valid  bool
}

func isTranscriptItemButtonID(id string) bool {
	switch id {
	case "welcome-open-setup", "welcome-open-providers", "signin-open-prov", "exhausted-manage-prov":
		return true
	}
	return strings.HasPrefix(id, "fail-rem-") || strings.HasPrefix(id, "signin-rem-") || strings.HasPrefix(id, "exhausted-rem-") ||
		strings.HasPrefix(id, "side-open-") || strings.HasPrefix(id, "reas-") || strings.HasPrefix(id, "tc-") || strings.HasPrefix(id, "tr-")
}

func markTranscriptItemButtons(it chatItem, link state.Link, itemsLen int, seen func(string)) {
	markRemedies := func(prefix string, remedies []*agentv1.Remedy, fallbackID string) {
		anyBtn := false
		for i, rem := range remedies {
			if rem == nil {
				continue
			}
			anyBtn = true
			seen(fmt.Sprintf("%s-%d", prefix, i))
		}
		if !anyBtn && fallbackID != "" {
			seen(fallbackID)
		}
	}
	switch it.Kind {
	case itemWelcome:
		if itemsLen > 1 && link.Phase != state.PhaseFailed && link.SetupDue {
			seen("welcome-open-setup")
			seen("welcome-open-providers")
		}
	case itemSide:
		if it.Side != nil {
			if sid := it.Side.GetSessionId(); sid != "" {
				seen("side-open-" + cmp.Or(it.Side.GetTaskId(), sid))
			}
		}
	case itemReasoning:
		seen("reas-" + it.Key)
	case itemToolCall:
		seen("tc-" + it.Key)
	case itemStandaloneTool:
		seen("tr-" + it.Key)
	case itemFailure:
		if it.Failure != nil {
			markRemedies("fail-rem", it.Failure.GetRemedies(), "")
		}
	case itemSignIn:
		if it.SignIn != nil {
			markRemedies("signin-rem", it.SignIn.GetRemedies(), "signin-open-prov")
		}
	case itemExhausted:
		if it.Exhausted != nil {
			markRemedies("exhausted-rem", it.Exhausted.GetRemedies(), "exhausted-manage-prov")
		}
	}
}

func isCenterDynamicID(id string) bool {
	switch id {
	case "chat-stop-btn", "chat-voice-stop", "chat-voice-btn", "chat-jump-bottom",
		"chat-effort-btn", "chat-model-btn", "chat-new-btn", "chat-pin-btn",
		"chat-rename-btn", "chat-fork-btn", "chat-del-btn", "chat-send-btn",
		"q-release", "q-clear", "voice-partial-stop",
		"welcome-open-setup", "welcome-open-providers",
		"signin-open-prov", "exhausted-manage-prov":
		return true
	}
	return strings.HasPrefix(id, "chat-vp-") || strings.HasPrefix(id, "q-steer-") || strings.HasPrefix(id, "q-rm-") || strings.HasPrefix(id, "att-rm-") ||
		strings.HasPrefix(id, "fail-rem-") || strings.HasPrefix(id, "signin-rem-") || strings.HasPrefix(id, "exhausted-rem-") ||
		strings.HasPrefix(id, "side-open-") || strings.HasPrefix(id, "reas-") || strings.HasPrefix(id, "tc-") || strings.HasPrefix(id, "tr-")
}

func renderQueueStrip(q *agentv1.Queue, centerW, winH, maxH int, L Layout, th m.Theme, app *state.App, profileSwitchSeq uint64, onActionDone func(), tracker *chatFocusTracker) (m.Node, int) {
	msgs := q.GetMessages()
	if len(msgs) == 0 || maxH <= 0 {
		return nil, 0
	}
	done := func() {
		if onActionDone != nil {
			onActionDone()
		}
	}
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
	pendingBadge := func(st agentv1.PendingState) (string, m.Color) {
		switch st {
		case agentv1.PendingState_PENDING_STATE_STEERING:
			return "Steer", th.Primary
		case agentv1.PendingState_PENDING_STATE_HELD:
			return "Held", th.Warning
		default:
			return "Queued", th.FGSecondary
		}
	}
	isHeld := strings.TrimSpace(q.GetHeld()) != ""
	if !isHeld {
		for _, qm := range msgs {
			if qm.GetState() == agentv1.PendingState_PENDING_STATE_HELD {
				isHeld = true
				break
			}
		}
	}

	if maxH < 4 {
		compactParts := []m.Node{
			keyedNode("q-compact-cnt", m.Text(fmt.Sprintf("Queued (%d)", len(msgs)), m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed())),
			keyedNode("q-compact-txt", m.Text(oneLine(state.CleanText(msgs[0].GetText()), max(10, innerW-20)), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).NoWrapText().Truncate())),
		}
		if isHeld {
			tracker.seen("q-release")
			compactParts = append(compactParts, keyedNode("q-release", flushTextBtn("q-release", "Release", th.Warning, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				app.ReleaseQueue()
				done()
			})))
		}
		tracker.seen("q-clear")
		compactParts = append(compactParts, keyedNode("q-clear", flushTextBtn("q-clear", "Clear", th.Error, func() {
			if !app.CheckProfileSeq(profileSwitchSeq) {
				return
			}
			app.ClearQueue()
			done()
		})))
		return m.Box(m.Props{
			Key:   "chat-queue",
			Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
		}, m.HStack(compactParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))), 1
	}

	if len(msgs) == 1 && !isHeld {
		qm := msgs[0]
		id := qm.GetId()
		tag, col := pendingBadge(qm.GetState())
		canSteer := id != "" && !qm.GetResult() && qm.GetState() != agentv1.PendingState_PENDING_STATE_STEERING
		btnReserve := 18
		if canSteer {
			btnReserve += 7
		}
		textW := max(10, innerW-m.StringWidth(tag)-btnReserve)
		rowParts := []m.Node{
			keyedNode("q-tag", statusTag(th, tag, col)),
			keyedNode("q-txt", m.Text(oneLine(state.CleanText(qm.GetText()), textW), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).NoWrapText().Truncate())),
		}
		if canSteer {
			tracker.seen("q-steer-" + id)
			rowParts = append(rowParts, keyedNode("q-steer-"+id, flushTextBtn("q-steer-"+id, "Steer", th.Primary, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				app.SteerQueued(id)
				done()
			})))
		}
		tracker.seen("q-rm-" + id)
		tracker.seen("q-clear")
		rowParts = append(rowParts,
			keyedNode("q-rm-"+id, flushTextBtn("q-rm-"+id, "Remove", th.Error, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				app.RemoveQueued(id)
				done()
			})),
			keyedNode("q-clear", flushTextBtn("q-clear", "Clear", th.Error, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				app.ClearQueue()
				done()
			})),
		)
		row := m.HStack(rowParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		return m.Box(m.Props{
			Key:   "chat-queue",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
		}, cardBox(L, th, true, row)), 4
	}

	maxInner := max(1, maxH-3)
	maxVis := 2
	if winH <= 24 {
		maxVis = 1
	}
	maxVis = min(maxVis, max(0, maxInner-1))
	hdrText := fmt.Sprintf("Queued (%d)", len(msgs))
	if held := state.CleanText(q.GetHeld()); held != "" {
		hdrText += " · " + oneLine(held, max(12, innerW/2))
	}
	hdrParts := []m.Node{
		keyedNode("q-hdr-txt", m.Text(hdrText, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).NoWrapText().Truncate())),
	}
	if isHeld {
		tracker.seen("q-release")
		hdrParts = append(hdrParts, keyedNode("q-release", flushTextBtn("q-release", "Release", th.Warning, func() {
			if !app.CheckProfileSeq(profileSwitchSeq) {
				return
			}
			app.ReleaseQueue()
			done()
		})))
	}
	tracker.seen("q-clear")
	hdrParts = append(hdrParts, keyedNode("q-clear", flushTextBtn("q-clear", "Clear all", th.Error, func() {
		if !app.CheckProfileSeq(profileSwitchSeq) {
			return
		}
		app.ClearQueue()
		done()
	})))
	rows := []m.Node{
		m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("q-hdr-row"),
	}
	for i, qm := range msgs {
		if i >= maxVis {
			if len(rows) < maxInner {
				rows = append(rows, keyedNode("q-more-row", m.Text(
					fmt.Sprintf("+ %d more queued", len(msgs)-maxVis),
					m.NewStyle().FGColor(th.FGSecondary).NoWrapText(),
				)))
			}
			break
		}
		id := qm.GetId()
		tag, col := pendingBadge(qm.GetState())
		canSteer := id != "" && !qm.GetResult() && qm.GetState() != agentv1.PendingState_PENDING_STATE_STEERING
		btnReserve := 12
		if canSteer {
			btnReserve += 7
		}
		textW := max(10, innerW-m.StringWidth(tag)-btnReserve)
		itemParts := []m.Node{
			keyedNode("q-tag", statusTag(th, tag, col)),
			keyedNode("q-txt", m.Text(oneLine(state.CleanText(qm.GetText()), textW), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).NoWrapText().Truncate())),
		}
		if canSteer {
			tracker.seen("q-steer-" + id)
			itemParts = append(itemParts, keyedNode("q-steer-"+id, flushTextBtn("q-steer-"+id, "Steer", th.Primary, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				app.SteerQueued(id)
				done()
			})))
		}
		tracker.seen("q-rm-" + id)
		itemParts = append(itemParts, keyedNode("q-rm-"+id, flushTextBtn("q-rm-"+id, "Remove", th.Error, func() {
			if !app.CheckProfileSeq(profileSwitchSeq) {
				return
			}
			app.RemoveQueued(id)
			done()
		})))
		rows = append(rows, m.HStack(itemParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("q-row-"+id))
	}
	return m.Box(m.Props{
		Key:   "chat-queue",
		Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
	}, cardBox(L, th, true, rows...)), len(rows) + 3
}

func renderAttachedStrip(attached []*agentv1.Staged, centerW, maxH int, L Layout, th m.Theme, app *state.App, profileSwitchSeq uint64, onActionDone func(), tracker *chatFocusTracker) (m.Node, int) {
	if len(attached) == 0 || maxH <= 0 {
		return nil, 0
	}
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
	type chipEntry struct {
		btnID string
		node  m.Node
		w     int
	}
	chips := make([]chipEntry, 0, len(attached))
	for i, att := range attached {
		if att == nil {
			continue
		}
		id := att.GetId()
		name := cmp.Or(state.CleanText(att.GetName()), state.CleanText(att.GetReference()), id, "file")
		if att.GetDocument() != "" && att.GetPage() > 0 {
			name = fmt.Sprintf("%s p.%d", state.CleanText(att.GetDocument()), att.GetPage())
		}
		name = oneLine(name, min(28, max(10, innerW/2)))
		meta := ""
		if att.GetSize() > 0 {
			meta = " (" + humanBytes(att.GetSize()) + ")"
		}
		label := name + meta
		attID := id
		btnID := fmt.Sprintf("att-rm-%d-%s", i, attID)
		itemW := m.StringWidth(label) + 2
		itemNode := m.HStack(
			m.Text(label, m.NewStyle().FGColor(th.FG).NoWrapText()),
			flushTextBtn(btnID, "×", th.Error, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				if attID != "" {
					app.DetachAttachment(attID)
				}
				if onActionDone != nil {
					onActionDone()
				}
			}),
		).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key(fmt.Sprintf("att-%d-%s", i, attID))
		chips = append(chips, chipEntry{btnID: btnID, node: itemNode, w: itemW})
	}
	if len(chips) == 0 {
		return nil, 0
	}

	if maxH < 4 {
		tracker.seen(chips[0].btnID)
		compactParts := []m.Node{
			m.Text(fmt.Sprintf("Attached (%d)", len(chips)), m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()),
			chips[0].node,
		}
		if len(chips) > 1 {
			compactParts = append(compactParts, m.Text(fmt.Sprintf("+%d", len(chips)-1), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
		}
		return m.Box(m.Props{
			Key:   "chat-attached",
			Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
		}, m.HStack(compactParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip())), 1
	}

	maxRows := min(2, max(1, maxH-3))
	hdrText := "Attached"
	hdrW := m.StringWidth(hdrText)
	var rows []m.Node
	var curNodes []m.Node
	var curWidths []int
	curNodes = append(curNodes, m.Text(hdrText, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()))
	curWidths = append(curWidths, hdrW)
	curW := hdrW
	placed := 0
	for i, ch := range chips {
		need := ch.w
		if len(curNodes) > 0 {
			need += L.GapCol
		}
		if curW+need > innerW && len(curNodes) > 0 {
			if len(rows)+1 >= maxRows {
				rem := len(chips) - placed
				if rem > 0 {
					minKeep := 0
					if len(rows) == 0 {
						minKeep = 1
					}
					badge := fmt.Sprintf("+%d", rem)
					for len(curNodes) > minKeep && curW+L.GapCol+m.StringWidth(badge) > innerW {
						lastIdx := len(curNodes) - 1
						curW -= curWidths[lastIdx]
						if lastIdx > 0 {
							curW -= L.GapCol
						}
						curNodes = curNodes[:lastIdx]
						curWidths = curWidths[:lastIdx]
						placed--
						rem = len(chips) - placed
						badge = fmt.Sprintf("+%d", rem)
					}
					curNodes = append(curNodes, m.Text(badge, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
				}
				break
			}
			rows = append(rows, m.HStack(curNodes...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip()))
			curNodes = nil
			curWidths = nil
			curW = 0
		}
		if len(curNodes) > 0 {
			curW += L.GapCol
		}
		curNodes = append(curNodes, ch.node)
		curWidths = append(curWidths, ch.w)
		curW += ch.w
		placed = i + 1
	}
	for j := 0; j < placed && j < len(chips); j++ {
		tracker.seen(chips[j].btnID)
	}
	if len(curNodes) > 0 {
		rows = append(rows, m.HStack(curNodes...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip()))
	}
	return m.Box(m.Props{
		Key:   "chat-attached",
		Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
	}, cardBox(L, th, true, rows...)), len(rows) + 3
}

func renderVoicePartialStrip(stage, partial string, centerW, maxH int, L Layout, th m.Theme, app *state.App, onActionDone func(), tracker *chatFocusTracker) (m.Node, int) {
	if partial == "" || maxH <= 0 {
		return nil, 0
	}
	tracker.seen("voice-partial-stop")
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
	lbl := "● " + cmp.Or(stage, "Voice")
	textW := max(10, innerW-m.StringWidth(lbl)-8)
	row := m.HStack(
		m.Text(lbl, m.NewStyle().FGColor(th.Warning).Bold().NoWrapText().Fixed()),
		m.Text(oneLine(partial, textW), m.NewStyle().FGColor(th.FG).Italic().Grow(1).MinW(0).NoWrapText().Truncate()),
		flushTextBtn("voice-partial-stop", "Stop", th.Error, func() {
			app.StopVoice()
			if onActionDone != nil {
				onActionDone()
			}
		}),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
	if maxH < 4 {
		return m.Box(m.Props{
			Key:   "chat-voice-partial",
			Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
		}, row), 1
	}
	return m.Box(m.Props{
		Key:   "chat-voice-partial",
		Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
	}, cardBoxColored(L, th, th.Warning, true, row)), 4
}

func renderWelcome(L Layout, th m.Theme, link state.Link, effModel string, winW, availH int, openSetup, openProviders func(), tracker *chatFocusTracker) m.Node {
	_ = winW
	glyphCol := th.Primary
	if link.Phase == state.PhaseFailed {
		glyphCol = th.Error
	}
	hero := m.HStack(
		m.Text("◈", m.NewStyle().FGColor(glyphCol).Bold().NoWrapText()),
		m.Text("icebath", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()),
	).Gap(1).Style(m.NewStyle().Align(m.AlignCenter))

	subText := "Ready"
	subCol := th.FGSecondary
	switch {
	case link.Phase == state.PhaseFailed:
		subText = "Connection failed · " + cmp.Or(strings.TrimSpace(link.Error), "Unable to reach server")
		subCol = th.Error
	case link.SetupDue:
		subText = formatSetupSubtitle(link.SetupSaid)
	case link.Phase == state.PhaseConnecting:
		subText = "Connecting…"
	case effModel != "":
		subText = effModel
	}

	subTopPad := 0
	if availH >= 9 {
		subTopPad = 1
	}
	parts := []m.Node{
		hero,
		m.Box(m.Props{Style: m.NewStyle().PadTRBL(subTopPad, 0, 0, 0).Align(m.AlignCenter)},
			m.Text(subText, m.NewStyle().FGColor(subCol).WrapMode(m.WrapWord)),
		),
	}
	if link.Phase != state.PhaseFailed && link.SetupDue {
		tracker.seen("welcome-open-setup")
		tracker.seen("welcome-open-providers")
		actTopPad := 1
		if availH < 5 {
			actTopPad = 0
		}
		parts = append(parts, m.Box(m.Props{Style: m.NewStyle().PadTRBL(actTopPad, 0, 0, 0)},
			m.HStack(
				uiBtn("welcome-open-setup", "Setup", m.ButtonSolid, m.RolePrimary, false, openSetup),
				uiBtn("welcome-open-providers", "Providers", m.ButtonFlat, m.RoleDefault, false, openProviders),
			).Gap(2).Style(m.NewStyle().Align(m.AlignCenter)),
		))
	}
	return m.VStack(parts...).Gap(0).Style(
		m.NewStyle().WPct(100).MaxW(min(60, L.MaxFormW)).Align(m.AlignCenter),
	)
}

func formatSetupSubtitle(step string) string {
	s := strings.TrimSpace(step)
	switch strings.ToLower(s) {
	case "language":
		return "Setup incomplete · choose a language to begin"
	case "provider", "providers":
		return "Setup incomplete · connect a provider to begin"
	case "", "model", "models":
		return "Setup incomplete · pick a model to begin"
	default:
		clean := strings.TrimSuffix(s, ".")
		if len(clean) <= 32 {
			return "Setup incomplete · " + clean
		}
		return "Setup incomplete · pick a model to begin"
	}
}

func renderInjectionBanner(injs []*sessionsv1.Injection, th m.Theme) m.Node {
	if len(injs) == 0 {
		return nil
	}
	var lines []m.Node
	for i, inj := range injs {
		if inj == nil {
			continue
		}
		threats := strings.Join(inj.GetThreats(), ", ")
		if threats == "" {
			threats = "untrusted content"
		}
		src := state.CleanText(inj.GetFrom())
		did := state.CleanText(inj.GetDid())
		msg := "! Security notice: " + threats
		if src != "" {
			msg += " in " + src
		}
		if did != "" {
			msg += " (" + did + ")"
		}
		lines = append(lines, m.Text(msg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key(fmt.Sprintf("inj-%d", i)))
	}
	if len(lines) == 0 {
		return nil
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).
			WithBorder(m.BorderHeavy, m.BorderLeft).WithBorderColor(th.Warning).
			PadTRBL(0, 0, 0, 1),
	}, m.VStack(lines...).Gap(0).Style(m.NewStyle().WPct(100)))
}

func renderToolRiskBanner(risk *agentv1.ToolRisk, th m.Theme) m.Node {
	if risk == nil {
		return nil
	}
	findings := strings.Join(risk.GetFindings(), ", ")
	if findings == "" {
		findings = "risky output"
	}
	action := "fenced as untrusted"
	if risk.GetRedacted() {
		action = "redacted before model delivery"
	}
	lvl := cmp.Or(state.CleanText(risk.GetRisk()), "flagged")
	col := th.Warning
	if strings.EqualFold(lvl, "high") {
		col = th.Error
	}
	msg := fmt.Sprintf("! Risk (%s): %s (%s)", lvl, findings, action)
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).
			WithBorder(m.BorderHeavy, m.BorderLeft).WithBorderColor(col).
			PadTRBL(0, 0, 0, 1),
	}, m.Text(msg, m.NewStyle().FGColor(col).WrapMode(m.WrapWord)))
}

func renderSideResultCard(side *agentv1.SideResult, L Layout, th m.Theme, openSession func(string)) m.Node {
	if side == nil {
		return nil
	}
	title := "Side answer"
	if strings.EqualFold(side.GetKind(), "background") {
		title = "Background task"
	}
	titleCol := th.Primary
	if side.GetFailed() {
		titleCol = th.Error
	}
	hdrParts := []m.Node{
		m.Text(title, m.NewStyle().FGColor(titleCol).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
	}
	if sid := side.GetSessionId(); sid != "" && openSession != nil {
		hdrParts = append(hdrParts, flushTextBtn("side-open-"+cmp.Or(side.GetTaskId(), sid), "Open session", th.Primary, func() {
			openSession(sid)
		}))
	}
	rows := []m.Node{
		m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	if q := state.CleanText(side.GetQuestion()); q != "" {
		rows = append(rows, m.Text("Q: "+oneLine(q, 140), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	}
	bodyText := state.CleanText(side.GetText())
	if side.GetFailed() {
		bodyText = state.CleanCLIGuidance(side.GetText())
	}
	if bodyText != "" {
		if side.GetFailed() {
			rows = append(rows, m.Text(bodyText, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		} else {
			rows = append(rows, m.Markdown(m.MarkdownProps{Content: bodyText}))
		}
	}
	if side.GetFailed() {
		return cardBoxColored(L, th, th.Error, true, rows...)
	}
	return cardBox(L, th, true, rows...)
}

func renderToolCallRow(
	itemKey string,
	tc *sessionsv1.ToolCall,
	res *sessionsv1.Message,
	prog *agentv1.Progress,
	risk *agentv1.ToolRisk,
	L Layout,
	th m.Theme,
	isOpen bool,
	toggle func(),
) m.Node {
	// Prefer server-computed ToolLabel so raw JSON arguments stay hidden when collapsed.
	labelName := oneLine(state.CleanText(tc.GetName()), 0)
	preview := ""
	if lbls := tc.GetLabels(); len(lbls) > 0 && lbls[0] != nil {
		labelName = cmp.Or(oneLine(state.CleanText(lbls[0].GetText()), 0), oneLine(state.CleanText(lbls[0].GetApp()), 0), labelName)
		preview = oneLine(state.CleanText(lbls[0].GetPreview()), 96)
	}
	if preview == "" {
		preview = oneLine(summarizeToolArgs(tc.GetShown(), tc.GetArguments()), 96)
	}

	statusText := "running"
	statusCol := th.Primary
	if res != nil {
		if res.GetFailed() {
			statusText = "failed"
			statusCol = th.Error
		} else {
			statusText = "done"
			statusCol = th.Success
		}
	}
	flagged := risk != nil || (res != nil && len(res.GetInjections()) > 0)
	caret := "▸"
	if isOpen {
		caret = "▾"
	}

	hdrParts := []m.Node{
		flushTextBtn("tc-"+itemKey, fmt.Sprintf("%s %s", caret, labelName), th.FGHighlight, toggle),
		m.Text(preview, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
	}
	if flagged {
		hdrParts = append(hdrParts, statusTag(th, "Flagged", th.Warning))
	}
	hdrParts = append(hdrParts, m.Text(statusText, m.NewStyle().FGColor(statusCol).NoWrapText().Fixed()))
	header := m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))

	var rows []m.Node
	rows = append(rows, header)

	if rb := renderToolRiskBanner(risk, th); rb != nil {
		rows = append(rows, rb)
	}
	if res != nil {
		if ib := renderInjectionBanner(res.GetInjections(), th); ib != nil {
			rows = append(rows, ib)
		}
	}

	if res == nil && prog != nil {
		total := prog.GetTotal()
		progMsg := oneLine(state.CleanText(prog.GetMessage()), 0)
		if total > 0 {
			rows = append(rows, m.Progress(m.ProgressProps{
				Value:       prog.GetProgress() / total,
				ShowPercent: true,
				Label:       m.Truncate(progMsg, 24, "…"),
			}))
		} else if progMsg != "" {
			rows = append(rows, m.HStack(
				m.Spinner(m.SpinnerProps{Role: m.RolePrimary}),
				m.Text(progMsg, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).NoWrapText().Truncate()),
			).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip()))
		}
	}

	if isOpen {
		var detail []m.Node
		if args := formatToolArgsDetail(tc.GetShown(), tc.GetArguments()); args != "" {
			detail = append(detail, framedCodeBox(th, "", args))
		}
		if res != nil {
			detail = append(detail, renderFormattedToolResult(res, th))
		}
		if len(detail) > 0 {
			rows = append(rows, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border).PadTRBL(0, 0, 0, 2),
			}, m.VStack(detail...).Gap(L.GapBlock)))
		}
	}

	return m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100))
}

func renderStandaloneToolRow(
	itemKey string,
	name string,
	res *sessionsv1.Message,
	risk *agentv1.ToolRisk,
	failed bool,
	L Layout,
	th m.Theme,
	isOpen bool,
	toggle func(),
) m.Node {
	caret := "▸"
	if isOpen {
		caret = "▾"
	}
	statusText, statusCol := "done", th.Success
	if failed {
		statusText, statusCol = "failed", th.Error
	}
	flagged := risk != nil || (res != nil && len(res.GetInjections()) > 0)
	preview := toolResultPreview(res)
	hdrParts := []m.Node{
		flushTextBtn("tr-"+itemKey, fmt.Sprintf("%s %s", caret, name), th.FGSecondary, toggle),
		m.Text(preview, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
	}
	if flagged {
		hdrParts = append(hdrParts, statusTag(th, "Flagged", th.Warning))
	}
	hdrParts = append(hdrParts, m.Text(statusText, m.NewStyle().FGColor(statusCol).NoWrapText().Fixed()))
	header := m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))

	rows := []m.Node{header}
	if rb := renderToolRiskBanner(risk, th); rb != nil {
		rows = append(rows, rb)
	}
	if res != nil {
		if ib := renderInjectionBanner(res.GetInjections(), th); ib != nil {
			rows = append(rows, ib)
		}
	}
	if isOpen {
		rows = append(rows, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border).PadTRBL(0, 0, 0, 2),
		}, renderFormattedToolResult(res, th)))
	}
	if len(rows) == 1 {
		return header
	}
	return m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100))
}

// framedDiffBox wraps DiffView inside an uncolored rounded border with flat inset interior and zero bleed.
func framedDiffBox(th m.Theme, props m.DiffViewProps) m.Node {
	st := props.Style
	st.Width = m.Pct(100)
	st.BG = th.BGInset
	st.FG = th.FG
	st.SurfaceBorderless = true
	st.SurfaceRadius = m.RadiusNone
	st.SurfaceFilled = true
	if st.Padding == (m.Edges{}) {
		st.Padding = m.PadXY(1, 0)
	}
	props.Style = st
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).
			WithBorder(m.BorderRounded).WithBorderColor(th.Border),
	}, m.DiffView(props))
}

// renderFormattedToolResult extracts human-readable output from Message.Result (ToolResult),
// Message.Shown, or structured terminal JSON envelopes so raw escaped JSON is never dumped.
func renderFormattedToolResult(res *sessionsv1.Message, th m.Theme) m.Node {
	if res == nil {
		return nil
	}
	tr := res.GetResult()
	if tr != nil {
		if tr.GetKind() == toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF {
			diffText := state.CleanText(res.GetShown())
			if diffText == "" && len(tr.GetDiff()) > 0 {
				var b strings.Builder
				for _, dl := range tr.GetDiff() {
					b.WriteString(dl.GetText())
					b.WriteByte('\n')
				}
				diffText = state.CleanText(b.String())
			}
			if diffText != "" {
				return framedDiffBox(th, m.DiffViewProps{Unified: diffText, WordDiff: true})
			}
		}
		if tr.GetError() != "" {
			return m.Text(state.CleanText(tr.GetError()), m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))
		}
		if len(tr.GetBlocks()) > 0 {
			var parts []string
			for _, blk := range tr.GetBlocks() {
				if t := state.CleanText(blk.GetText()); t != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				return framedCodeBox(th, "", clipText(strings.Join(parts, "\n"), 6000))
			}
		}
		if tr.GetData() != nil {
			if s := unwrapToolJSON(tr.GetData().AsInterface()); s != "" {
				return framedCodeBox(th, "", clipText(state.CleanText(s), 6000))
			}
		}
		if tr.GetText() != "" {
			return framedCodeBox(th, "", clipText(state.CleanText(tr.GetText()), 6000))
		}
	}

	raw := cmp.Or(res.GetShown(), res.GetText())
	if raw == "" {
		return nil
	}
	var obj any
	if strings.HasPrefix(strings.TrimSpace(raw), "{") && json.Unmarshal([]byte(raw), &obj) == nil {
		if unwrapped := unwrapToolJSON(obj); unwrapped != "" {
			raw = unwrapped
		}
	}
	clean := clipText(state.CleanText(raw), 6000)
	if strings.Contains(clean, "\n@@ ") || strings.HasPrefix(clean, "--- ") {
		return framedDiffBox(th, m.DiffViewProps{Unified: clean, WordDiff: true})
	}
	return framedCodeBox(th, "", clean)
}

func unwrapToolJSON(v any) string {
	mp, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, key := range []string{"output", "stdout", "content", "text", "result"} {
		if s, ok := mp[key].(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, strings.ReplaceAll(s, "\r\n", "\n"))
		}
	}
	if s, ok := mp["stderr"].(string); ok && strings.TrimSpace(s) != "" {
		parts = append(parts, "stderr:\n"+strings.ReplaceAll(s, "\r\n", "\n"))
	}
	if s, ok := mp["error"].(string); ok && strings.TrimSpace(s) != "" {
		parts = append(parts, "error: "+s)
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	b, err := json.MarshalIndent(mp, "", "  ")
	if err != nil {
		return ""
	}
	return string(b)
}

func summarizeToolArgs(shown, raw string) string {
	if s := strings.TrimSpace(state.CleanText(shown)); s != "" && !strings.HasPrefix(s, "{") {
		return oneLine(s, 96)
	}
	src := cmp.Or(shown, raw)
	var mp map[string]any
	if json.Unmarshal([]byte(src), &mp) == nil {
		for _, k := range []string{"command", "cmd", "path", "file", "file_path", "query", "pattern", "url", "prompt", "name"} {
			if s, ok := mp[k].(string); ok && strings.TrimSpace(s) != "" {
				return oneLine(state.CleanText(s), 96)
			}
		}
	}
	return oneLine(state.CleanText(src), 96)
}

func formatToolArgsDetail(shown, raw string) string {
	src := cmp.Or(shown, raw)
	if src == "" {
		return ""
	}
	var mp map[string]any
	if json.Unmarshal([]byte(src), &mp) == nil {
		if cmd, ok := mp["command"].(string); ok && len(mp) == 1 {
			return state.CleanText(cmd)
		}
		if b, err := json.MarshalIndent(mp, "", "  "); err == nil {
			return state.CleanText(string(b))
		}
	}
	return state.CleanText(src)
}

func toolResultPreview(res *sessionsv1.Message) string {
	if res == nil {
		return ""
	}
	if tr := res.GetResult(); tr != nil {
		if tr.GetError() != "" {
			return oneLine(state.CleanText(tr.GetError()), 88)
		}
		if tr.GetData() != nil {
			if s := unwrapToolJSON(tr.GetData().AsInterface()); s != "" {
				return oneLine(state.CleanText(s), 88)
			}
		}
		if tr.GetText() != "" {
			return oneLine(state.CleanText(tr.GetText()), 88)
		}
	}
	raw := cmp.Or(res.GetShown(), res.GetText())
	var obj any
	if strings.HasPrefix(strings.TrimSpace(raw), "{") && json.Unmarshal([]byte(raw), &obj) == nil {
		if u := unwrapToolJSON(obj); u != "" {
			return oneLine(state.CleanText(u), 88)
		}
	}
	return oneLine(state.CleanText(raw), 88)
}

func parseExtensionCard(shown, fallback string) (string, string) {
	var card struct {
		Extension string `json:"extension"`
		Title     string `json:"title"`
		Text      string `json:"text"`
	}
	if json.Unmarshal([]byte(shown), &card) == nil && (card.Text != "" || card.Title != "") {
		return cmp.Or(state.CleanText(card.Title), state.CleanText(card.Extension), "Extension"), state.CleanText(card.Text)
	}
	return "Extension", state.CleanText(cmp.Or(shown, fallback))
}

func renderRemedyButtons(idPrefix string, remedies []*agentv1.Remedy, role m.ColorRole, runRemedy func(*agentv1.Remedy), L Layout) m.Node {
	if len(remedies) == 0 || runRemedy == nil {
		return nil
	}
	var btns []m.Node
	for i, rem := range remedies {
		if rem == nil {
			continue
		}
		r := rem
		variant := m.ButtonFlat
		if i == 0 && role == m.RolePrimary {
			variant = m.ButtonSolid
		}
		btns = append(btns, uiBtn(
			fmt.Sprintf("%s-%d", idPrefix, i),
			cmp.Or(state.CleanText(r.GetLabel()), "Action"),
			variant,
			role,
			false,
			func() { runRemedy(r) },
		))
	}
	if len(btns) == 0 {
		return nil
	}
	return wrapActionRow(L, btns...)
}

func renderFailureCard(f *agentv1.Failure, L Layout, th m.Theme, runRemedy func(*agentv1.Remedy)) m.Node {
	rows := []m.Node{
		m.Text("Turn failed", m.NewStyle().FGColor(th.Error).Bold().NoWrapText()),
		m.Text(state.CleanCLIGuidance(f.GetMessage()), m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
	}
	if btns := renderRemedyButtons("fail-rem", f.GetRemedies(), m.RoleWarning, runRemedy, L); btns != nil {
		rows = append(rows, btns)
	}
	return cardBoxColored(L, th, th.Error, true, rows...)
}

func estimateWrapRows(widths []int, availW, gap, gapY int) int {
	if len(widths) == 0 {
		return 0
	}
	rows := 1
	if availW <= 0 {
		rows = len(widths)
	} else {
		cur := 0
		for _, w := range widths {
			need := w
			if cur > 0 {
				need += gap
			}
			if cur > 0 && cur+need > availW {
				rows++
				cur = w
			} else {
				cur += need
			}
		}
	}
	if rows > 1 && gapY > 0 {
		return rows + (rows-1)*gapY
	}
	return rows
}

func formatDeadlineHint(deadline time.Time) string {
	rem := time.Until(deadline)
	switch {
	case rem <= 0:
		return "expired"
	case rem < time.Minute:
		return fmt.Sprintf("%ds left", max(1, int(rem.Seconds())))
	case rem < time.Hour:
		return fmt.Sprintf("%dm left", max(1, int(rem.Minutes())))
	default:
		return "until " + deadline.Local().Format("15:04")
	}
}

func renderApprovalDock(
	ap *agentv1.Approval,
	totalPending, centerW, maxH int,
	L Layout,
	th m.Theme,
	denyReason string,
	setDenyReason func(string),
	clearDenyIfCurrent func(string),
	onFocus func(bool, string),
	tracker *chatFocusTracker,
	app *state.App,
	profileSwitchSeq uint64,
) (m.Node, int) {
	id := ap.GetId()
	dangerous := ap.GetSmartDenied()
	borderCol := th.Warning
	if dangerous {
		borderCol = th.Error
	}
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)

	title := cmp.Or(oneLine(state.CleanText(ap.GetTitle()), 0), "Approval required")
	hdrLeft := []m.Node{
		m.Text(title, m.NewStyle().FGColor(borderCol).Bold().MinW(0).NoWrapText().Truncate()),
	}
	if dangerous {
		hdrLeft = append(hdrLeft, statusTag(th, "Flagged", th.Error))
	}
	var hdrRightParts []m.Node
	if dl := ap.GetDeadline(); dl != nil && dl.IsValid() {
		hdrRightParts = append(hdrRightParts, m.Text(formatDeadlineHint(dl.AsTime()), m.NewStyle().FGColor(th.Warning).NoWrapText().Fixed()))
	}
	if totalPending > 1 {
		hdrRightParts = append(hdrRightParts, m.Text(fmt.Sprintf("1 of %d", totalPending), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
	}
	var hdrRow m.Node
	if len(hdrRightParts) > 0 {
		hdrRow = m.HStack(
			m.HStack(hdrLeft...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter)),
			m.HStack(hdrRightParts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
	} else {
		hdrRow = m.HStack(hdrLeft...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
	}

	// Build middle preview nodes and track exact estimated height so tall previews scroll cleanly inside maxH.
	var midNodes []m.Node
	midEstH := 0
	if reason := state.CleanText(ap.GetReason()); reason != "" {
		midNodes = append(midNodes, m.Text(reason, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		midEstH += wrappedLines(reason, innerW)
	}
	if keys := ap.GetKeys(); len(keys) > 0 {
		cleanKeys := make([]string, 0, len(keys))
		for _, k := range keys {
			if ck := state.CleanText(k); ck != "" {
				cleanKeys = append(cleanKeys, ck)
			}
		}
		if len(cleanKeys) > 0 {
			keyLine := "Rules: " + strings.Join(cleanKeys, ", ")
			midNodes = append(midNodes, m.Text(keyLine, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			midEstH += wrappedLines(keyLine, innerW)
		}
	}
	if cmd := state.CleanText(ap.GetCommand()); cmd != "" {
		norm := strings.TrimSuffix(strings.ReplaceAll(cmd, "\r\n", "\n"), "\n")
		cmdLines := strings.Split(norm, "\n")
		const hardCap = 40
		codeW := max(12, innerW-4)
		shown := cmdLines[:min(len(cmdLines), hardCap)]
		wrappedCodeRows := 0
		for _, ln := range shown {
			w := m.StringWidth(ln)
			if w <= 0 {
				wrappedCodeRows++
			} else {
				wrappedCodeRows += (w + codeW - 1) / codeW
			}
		}
		wrappedCodeRows = max(1, wrappedCodeRows)
		if len(cmdLines) > hardCap {
			omitted := len(cmdLines) - hardCap
			moreLbl := fmt.Sprintf("… %d more lines", omitted)
			if omitted == 1 {
				moreLbl = "… 1 more line"
			}
			midNodes = append(midNodes,
				framedCodeBox(th, "bash", strings.Join(shown, "\n")),
				m.Text(moreLbl, m.NewStyle().FGColor(th.FGSecondary).NoWrapText()),
			)
			midEstH += wrappedCodeRows + 3
		} else {
			midNodes = append(midNodes, framedCodeBox(th, "bash", norm))
			midEstH += wrappedCodeRows + 2
		}
	}
	edits := ap.GetEdits()
	if len(edits) > 0 {
		const maxEdits = 4
		const maxDiffLines = 12
		for i, ed := range edits {
			if i >= maxEdits {
				break
			}
			midNodes = append(midNodes, renderCompactEditDiff(ed, L, th, maxDiffLines))
			prev, _, _, omitted := compactEditDiff(ed.GetBefore(), ed.GetAfter(), maxDiffLines)
			h := 3 + len(prev)
			if omitted > 0 {
				h++
			}
			midEstH += h
		}
		if len(edits) > maxEdits {
			midNodes = append(midNodes, m.Text(
				fmt.Sprintf("+ %d more file edit(s)", len(edits)-maxEdits),
				m.NewStyle().FGColor(th.FGSecondary).NoWrapText(),
			))
			midEstH++
		}
	}

	denyVariant := m.ButtonFlat
	onceVariant := m.ButtonSolid
	if dangerous {
		denyVariant = m.ButtonSolid
		onceVariant = m.ButtonFlat
	}
	onApprovalDone := func(ok bool) {
		if ok && clearDenyIfCurrent != nil && app.CheckProfileSeq(profileSwitchSeq) {
			clearDenyIfCurrent(id)
		}
	}
	approveScope := func(scope agentv1.ApprovalScope) {
		if !app.CheckProfileSeq(profileSwitchSeq) {
			return
		}
		app.Approve(id, scope, onApprovalDone)
	}
	denySubmit := func(reason string) {
		if !app.CheckProfileSeq(profileSwitchSeq) {
			return
		}
		app.Deny(id, reason, onApprovalDone)
	}

	var actions []m.Node
	var actionWidths []int
	hasDenyChoice := true
	if choices := ap.GetChoices(); len(choices) > 0 {
		hasDenyChoice = false
		for ci, ch := range choices {
			if ch == nil {
				continue
			}
			val := strings.ToLower(strings.TrimSpace(ch.GetValue()))
			var (
				btnID   string
				defLbl  string
				variant m.ButtonVariant
				role    m.ColorRole
				onClick func()
			)
			switch val {
			case "once":
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-once", ci), "Allow once", onceVariant, m.RolePrimary
				onClick = func() { approveScope(agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE) }
			case "session":
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-sess", ci), "Allow session", m.ButtonFlat, m.RoleDefault
				onClick = func() { approveScope(agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION) }
			case "always":
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-always", ci), "Always", m.ButtonText, m.RoleDefault
				onClick = func() { approveScope(agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS) }
			case "deny":
				hasDenyChoice = true
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-deny", ci), "Deny", denyVariant, m.RoleDanger
				onClick = func() { denySubmit(denyReason) }
			default:
				continue
			}
			lbl := cmp.Or(state.CleanText(ch.GetLabel()), defLbl)
			tracker.seen(btnID)
			actions = append(actions, keyedNode(btnID, uiBtn(btnID, lbl, variant, role, false, onClick)))
			btnW := m.StringWidth(lbl)
			if variant != m.ButtonText {
				btnW += 4
			}
			actionWidths = append(actionWidths, btnW)
		}
	}
	if len(actions) == 0 {
		hasDenyChoice = true
		denyBtn := keyedNode("ap-deny", uiBtn("ap-deny", "Deny", denyVariant, m.RoleDanger, false, func() { denySubmit(denyReason) }))
		onceBtn := keyedNode("ap-once", uiBtn("ap-once", "Allow once", onceVariant, m.RolePrimary, false, func() {
			approveScope(agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE)
		}))
		sessBtn := keyedNode("ap-sess", uiBtn("ap-sess", "Allow session", m.ButtonFlat, m.RoleDefault, false, func() {
			approveScope(agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION)
		}))
		alwaysBtn := keyedNode("ap-always", uiBtn("ap-always", "Always", m.ButtonText, m.RoleDefault, false, func() {
			approveScope(agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS)
		}))
		tracker.seen("ap-deny")
		tracker.seen("ap-once")
		tracker.seen("ap-sess")
		if dangerous {
			actions = []m.Node{denyBtn, onceBtn, sessBtn}
			actionWidths = []int{8, 14, 17}
		} else {
			tracker.seen("ap-always")
			actions = []m.Node{onceBtn, sessBtn, alwaysBtn, denyBtn}
			actionWidths = []int{14, 17, 6, 8}
		}
	}

	actionRows := estimateWrapRows(actionWidths, innerW, L.GapInline, L.GapWrapY)
	minMid := 0
	if len(midNodes) > 0 {
		minMid = 1
	}
	padBottom := L.GapBlock
	chromeH := 2 + padBottom
	if maxH < chromeH+3+minMid || maxH-chromeH < 1+minMid+actionRows {
		padBottom = 0
		chromeH = 2
	}
	innerMaxH := max(1, maxH-chromeH)
	actionRow := keyedNode("ap-actions", wrapActionRow(L, actions...))
	var footerNode m.Node
	var footerH int
	if hasDenyChoice {
		footerGap := 1
		if innerMaxH <= 6 || innerMaxH < 1+minMid+1+footerGap+actionRows {
			footerGap = 0
		}
		if innerMaxH >= 1+minMid+1+footerGap+actionRows {
			footerH = 1 + footerGap + actionRows
			tracker.seen("ap-deny-reason")
			footerNode = m.VStack(
				m.Input(m.InputProps{
					ID:          "ap-deny-reason",
					Value:       &denyReason,
					Placeholder: "Optional reason for denying…",
					Rounded:     m.RadiusNone,
					OnChange:    setDenyReason,
					OnSubmit:    denySubmit,
					Style:       formInputStyle(th).WPct(100).MinW(0),
				}).Key("ap-deny-reason-"+id),
				actionRow,
			).Gap(footerGap).Style(m.NewStyle().WPct(100).Fixed()).Key("ap-footer")
		} else {
			footerH = actionRows
			footerNode = keyedNode("ap-footer", actionRow)
		}
	} else {
		footerH = actionRows
		footerNode = keyedNode("ap-footer", actionRow)
	}

	body := []m.Node{keyedNode("ap-hdr", hdrRow)}
	var totalH int
	if 1+minMid+footerH > innerMaxH {
		scrollAvailH := max(1, innerMaxH-1)
		scrollChildren := make([]m.Node, 0, len(midNodes)+1)
		if len(midNodes) > 0 {
			scrollChildren = append(scrollChildren, m.VStack(midNodes...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ap-mid"))
		}
		scrollChildren = append(scrollChildren, footerNode)
		scrollID := "ap-preview-scroll-" + id
		tracker.seen(scrollID)
		body = append(body, m.ScrollView(m.ScrollViewProps{
			ID:        scrollID,
			Focusable: true,
			Style:     m.NewStyle().WPct(100).H(scrollAvailH).Fixed(),
		}, m.VStack(scrollChildren...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))).Key("ap-body-"+scrollID))
		totalH = min(maxH, chromeH+1+scrollAvailH)
	} else {
		midAvailH := max(0, innerMaxH-1-footerH)
		midActualH := 0
		if len(midNodes) > 0 && midAvailH > 0 {
			if midEstH > midAvailH {
				scrollID := "ap-preview-scroll-" + id
				tracker.seen(scrollID)
				body = append(body, m.ScrollView(m.ScrollViewProps{
					ID:        scrollID,
					Focusable: true,
					Style:     m.NewStyle().WPct(100).H(midAvailH).Fixed(),
				}, m.VStack(midNodes...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))).Key("ap-mid-"+scrollID))
				midActualH = midAvailH
			} else {
				body = append(body, m.VStack(midNodes...).Gap(0).Style(m.NewStyle().WPct(100).MaxH(midAvailH).Clip()).Key("ap-mid"))
				midActualH = midEstH
			}
		}
		body = append(body, footerNode)
		totalH = min(maxH, chromeH+1+midActualH+footerH)
	}

	return m.Box(m.Props{
		Key:   "chat-ask",
		Style: m.NewStyle().WPct(100).MaxH(maxH).Fixed().Clip().PadTRBL(0, L.PaneX, padBottom, L.PaneX),
		OnFocusCapture: func(ev *m.FocusEvent) {
			if onFocus != nil {
				tid := ""
				if ev != nil && ev.Target != nil {
					tid = ev.Target.ID()
				}
				onFocus(true, tid)
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if onFocus != nil && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				onFocus(false, "")
			}
		},
	}, cardBoxColored(L, th, borderCol, true, m.VStack(body...).Gap(0).Style(m.NewStyle().WPct(100)))), totalH
}

func renderCompactEditDiff(ed *agentv1.Edit, L Layout, th m.Theme, maxLines int) m.Node {
	path := cmp.Or(state.CleanText(ed.GetPath()), "(file)")
	lines, added, deleted, omitted := compactEditDiff(ed.GetBefore(), ed.GetAfter(), maxLines)

	var statNodes []m.Node
	switch {
	case ed.Before == nil:
		statNodes = append(statNodes, statusTag(th, "new", th.Success))
	case ed.After == nil:
		statNodes = append(statNodes, statusTag(th, "deleted", th.Error))
	}
	if added > 0 {
		statNodes = append(statNodes, m.Text(fmt.Sprintf("+%d", added), m.NewStyle().FGColor(th.Success).NoWrapText().Fixed()))
	}
	if deleted > 0 {
		statNodes = append(statNodes, m.Text(fmt.Sprintf("-%d", deleted), m.NewStyle().FGColor(th.Error).NoWrapText().Fixed()))
	}

	rows := []m.Node{
		m.HStack(
			m.Text(path, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
			m.HStack(statNodes...).Gap(L.GapInline).Style(m.NewStyle().Fixed()),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	for i, dl := range lines {
		prefix := "- "
		col := th.Error
		if dl.Added {
			prefix = "+ "
			col = th.Success
		}
		rows = append(rows, m.Text(
			prefix+state.CleanText(dl.Text),
			m.NewStyle().WPct(100).FGColor(col).NoWrapText().Truncate(),
		).Key(fmt.Sprintf("ed-%d", i)))
	}
	if omitted > 0 {
		rows = append(rows, m.Text(
			fmt.Sprintf("… %d more line(s)", omitted),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText(),
		))
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).
			WithBorder(m.BorderRounded).WithBorderColor(th.Border),
	}, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Col().BGColor(th.BGInset).PadXY(1, 0),
	}, rows...))
}

func compactEditDiff(before, after string, maxLines int) (preview []diffPreviewLine, added, deleted, omitted int) {
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.TrimSuffix(s, "\n")
		return strings.Split(s, "\n")
	}
	oldLines := split(before)
	newLines := split(after)

	p := 0
	for p < len(oldLines) && p < len(newLines) && oldLines[p] == newLines[p] {
		p++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > p && newEnd > p && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	delSlice := oldLines[p:oldEnd]
	addSlice := newLines[p:newEnd]
	deleted = len(delSlice)
	added = len(addSlice)

	if maxLines <= 0 {
		return nil, added, deleted, added + deleted
	}
	total := deleted + added
	if total <= maxLines {
		for _, ln := range delSlice {
			preview = append(preview, diffPreviewLine{Added: false, Text: ln})
		}
		for _, ln := range addSlice {
			preview = append(preview, diffPreviewLine{Added: true, Text: ln})
		}
		return preview, added, deleted, 0
	}

	// Balance removed and added lines so both sides remain visible in compact previews.
	delCap := min(deleted, max(1, maxLines/2))
	addCap := min(added, maxLines-delCap)
	if delCap+addCap < maxLines {
		if deleted > delCap {
			delCap = min(deleted, maxLines-addCap)
		} else if added > addCap {
			addCap = min(added, maxLines-delCap)
		}
	}
	for i := 0; i < delCap; i++ {
		preview = append(preview, diffPreviewLine{Added: false, Text: delSlice[i]})
	}
	for i := 0; i < addCap; i++ {
		preview = append(preview, diffPreviewLine{Added: true, Text: addSlice[i]})
	}
	return preview, added, deleted, total - len(preview)
}

func renderQuestionsDock(
	qs *agentv1.Questions,
	questionKey string,
	centerW, maxH int,
	L Layout,
	th m.Theme,
	input string,
	setInput func(string),
	clearIfCurrent func(string),
	multiSel map[string]bool,
	setMultiSel func(map[string]bool),
	onFocus func(bool, string),
	tracker *chatFocusTracker,
	app *state.App,
	profileSwitchSeq uint64,
) (m.Node, int) {
	allQs := qs.GetQuestions()
	answered := qs.GetAnswers()
	var cur *agentv1.Question
	curIdx := 0
	for i, q := range allQs {
		if q == nil {
			continue
		}
		if _, ok := answered[q.GetId()]; !ok {
			cur = q
			curIdx = i + 1
			break
		}
	}
	if cur == nil {
		return nil, 0
	}
	padBottom := L.GapBlock
	chromeH := 2 + padBottom
	if maxH < chromeH+3 {
		padBottom = 0
		chromeH = 2
	}
	innerMaxH := max(1, maxH-chromeH)
	midGap := L.GapBlock
	if innerMaxH <= 4 {
		midGap = 0
	}
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)

	batchID := qs.GetId()
	qid := cur.GetId()
	hdrTitle := cmp.Or(oneLine(state.CleanText(qs.GetFrom()), 0), "Question")
	var hdrRight []m.Node
	if len(allQs) > 1 {
		hdrRight = append(hdrRight, keyedNode("q-count", m.Text(
			fmt.Sprintf("Question %d of %d", curIdx, len(allQs)),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed(),
		)))
	}
	onQuestionDone := func(ok bool) {
		if ok && clearIfCurrent != nil && app.CheckProfileSeq(profileSwitchSeq) {
			clearIfCurrent(questionKey)
		}
	}
	tracker.seen("q-dismiss")
	hdrRight = append(hdrRight, keyedNode("q-dismiss", uiBtn("q-dismiss", "Dismiss", m.ButtonText, m.RoleDanger, false, func() {
		if !app.CheckProfileSeq(profileSwitchSeq) {
			return
		}
		if cur.GetSecret() {
			setInput("")
		}
		app.DismissQuestions(batchID, onQuestionDone)
	})))
	hdrRow := m.HStack(
		m.Text(hdrTitle, m.NewStyle().FGColor(th.Primary).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
		m.HStack(hdrRight...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("q-hdr")

	qText := state.CleanText(cur.GetText())
	midNodes := []m.Node{
		m.Text(qText, m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)),
	}
	midEstH := wrappedLines(qText, innerW)

	choices := cur.GetChoices()
	selectedCount := 0
	if len(choices) > 0 {
		var btns []m.Node
		var btnWidths []int
		if cur.GetMultiSelect() {
			for i, ch := range choices {
				val := ch
				picked := multiSel[val]
				if picked {
					selectedCount++
				}
				lbl := state.CleanText(val)
				variant := m.ButtonFlat
				if picked {
					lbl = "✓ " + lbl
					variant = m.ButtonSolid
				}
				qchID := fmt.Sprintf("qch-%d", i)
				btns = append(btns, uiBtn(qchID, lbl, variant, m.RolePrimary, false, func() {
					next := make(map[string]bool, len(multiSel)+1)
					for k, v := range multiSel {
						next[k] = v
					}
					next[val] = !multiSel[val]
					setMultiSel(next)
				}))
				btnWidths = append(btnWidths, m.StringWidth(lbl)+4)
			}
		} else {
			for i, ch := range choices {
				val := ch
				lbl := state.CleanText(val)
				variant := m.ButtonFlat
				if i == 0 {
					variant = m.ButtonSolid
				}
				qchID := fmt.Sprintf("qch-%d", i)
				btns = append(btns, uiBtn(qchID, lbl, variant, m.RolePrimary, false, func() {
					if !app.CheckProfileSeq(profileSwitchSeq) {
						return
					}
					if cur.GetSecret() {
						setInput("")
					}
					app.AnswerQuestion(batchID, qid, []string{val}, onQuestionDone)
				}))
				btnWidths = append(btnWidths, m.StringWidth(lbl)+4)
			}
		}
		midNodes = append(midNodes, wrapActionRow(L, btns...))
		midEstH += midGap + estimateWrapRows(btnWidths, innerW, L.GapInline, L.GapWrapY)
	}

	var footerRows []m.Node
	if cur.GetMultiSelect() && len(choices) > 0 && cur.GetClosed() {
		if selectedCount > 0 {
			tracker.seen("q-submit-multi")
		}
		footerRows = append(footerRows, m.HStack(
			uiBtn("q-submit-multi", "Submit selection", m.ButtonSolid, m.RolePrimary, selectedCount == 0, func() {
				if !app.CheckProfileSeq(profileSwitchSeq) {
					return
				}
				var vals []string
				for _, ch := range choices {
					if multiSel[ch] {
						vals = append(vals, ch)
					}
				}
				if len(vals) == 0 {
					return
				}
				if cur.GetSecret() {
					setInput("")
				}
				app.AnswerQuestion(batchID, qid, vals, onQuestionDone)
			}),
		).Style(m.NewStyle().WPct(100)).Key("q-submit-multi-row"))
	}
	if !cur.GetClosed() {
		isMulti := cur.GetMultiSelect()
		isSecret := cur.GetSecret()
		normalizeVal := func(v string) string {
			if isSecret {
				return v
			}
			return strings.TrimSpace(v)
		}
		submit := func(v string) {
			if !app.CheckProfileSeq(profileSwitchSeq) {
				return
			}
			val := normalizeVal(v)
			var vals []string
			if isMulti {
				for _, ch := range choices {
					if multiSel[ch] {
						vals = append(vals, ch)
					}
				}
				if val != "" {
					vals = append(vals, val)
				}
			} else if val != "" {
				vals = []string{val}
			}
			if len(vals) == 0 {
				return
			}
			if isSecret {
				setInput("")
			}
			app.AnswerQuestion(batchID, qid, vals, onQuestionDone)
		}
		answerDisabled := normalizeVal(input) == ""
		btnLabel := "Answer"
		placeholder := "Type your answer…"
		if isMulti {
			answerDisabled = selectedCount == 0 && normalizeVal(input) == ""
			btnLabel = "Submit"
			if len(choices) > 0 {
				placeholder = "Optional custom answer…"
			}
		}
		tracker.seen("q-input")
		if !answerDisabled {
			tracker.seen("q-answer")
		}
		footerRows = append(footerRows, m.HStack(
			m.Input(m.InputProps{
				ID:          "q-input",
				Value:       &input,
				Password:    isSecret,
				Placeholder: placeholder,
				AutoFocus:   false,
				Rounded:     m.RadiusNone,
				OnChange:    setInput,
				OnSubmit:    submit,
				Style:       formInputStyle(th).Grow(1).MinW(0),
			}).Key("q-input-"+batchID+"-"+qid),
			uiBtn("q-answer", btnLabel, m.ButtonSolid, m.RolePrimary, answerDisabled, func() { submit(input) }),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("q-input-row"))
	}
	footerH := len(footerRows)

	body := []m.Node{hdrRow}
	midAvailH := max(0, innerMaxH-1-footerH)
	midActualH := 0
	if len(midNodes) > 0 && midAvailH > 0 {
		for i := range choices {
			tracker.seen(fmt.Sprintf("qch-%d", i))
		}
		if midEstH > midAvailH {
			scrollID := "q-body-scroll-" + batchID + "-" + qid
			tracker.seen(scrollID)
			body = append(body, m.ScrollView(m.ScrollViewProps{
				ID:        scrollID,
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(midAvailH).Fixed(),
			}, m.VStack(midNodes...).Gap(midGap).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))).Key(scrollID))
			midActualH = midAvailH
		} else {
			body = append(body, m.VStack(midNodes...).Gap(midGap).Style(m.NewStyle().WPct(100).MaxH(midAvailH).Clip()).Key("q-mid"))
			midActualH = midEstH
		}
	}
	if len(footerRows) > 0 {
		body = append(body, m.VStack(footerRows...).Gap(0).Style(m.NewStyle().WPct(100).Fixed()).Key("q-footer"))
	}

	totalH := min(maxH, chromeH+1+midActualH+footerH)
	return m.Box(m.Props{
		Key:   "chat-ask",
		Style: m.NewStyle().WPct(100).MaxH(maxH).Fixed().Clip().PadTRBL(0, L.PaneX, padBottom, L.PaneX),
		OnFocusCapture: func(ev *m.FocusEvent) {
			if onFocus != nil {
				tid := ""
				if ev != nil && ev.Target != nil {
					tid = ev.Target.ID()
				}
				onFocus(true, tid)
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if onFocus != nil && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				onFocus(false, "")
			}
		},
	}, cardBoxColored(L, th, th.Primary, true, m.VStack(body...).Gap(0).Style(m.NewStyle().WPct(100)))), totalH
}

func inspScrollScopeKey(tab string, profileSwitchSeq uint64, sessID string) string {
	switch tab {
	case "procs", "widgets":
		return fmt.Sprintf("%s-%d", tab, profileSwitchSeq)
	default:
		return fmt.Sprintf("%s-%d-%s", tab, profileSwitchSeq, sessID)
	}
}

type inspectorOpts struct {
	layout                  Layout
	theme                   m.Theme
	active                  state.SessionView
	profile                 string
	profileSwitchSeq        uint64
	procs                   []*terminalv1.Process
	checkpoints             []*checkpointsv1.Checkpoint
	restoringHash           string
	onRequestRestore        func(hash, short, reason string)
	widgets                 []*extensionsv1.Widget
	openWids                []*state.ActiveWidget
	promptSize              *promptv1.SizeResponse
	subagentsPaused         bool
	onTogglePause           func(bool)
	steerSubID              string
	setSteerSubID           func(string)
	steerSubText            string
	setSteerSubText         func(string)
	setSteerFocused         func(bool)
	setWidgetFocused        func(string, bool)
	onOpenTail              func(saID, saName string)
	onOpenInteractiveWidget func(key string)
	onActionDone            func()
	onPaneFocus             func(bool, string)
	onScrollFocus           func(bool)
	focusTracker            *chatFocusTracker
	docked                  bool
	tab                     string
	setTab                  func(string)
	app                     *state.App
}

type widgetCardProps struct {
	layout           Layout
	theme            m.Theme
	ow               *state.ActiveWidget
	interactive      bool
	cols             int
	profileSwitchSeq uint64
	onFocusChange    func(string, bool)
	onCloseDone      func()
	app              *state.App
}

var widgetCardComp = m.Component(func(c *m.Ctx, p widgetCardProps) m.Node {
	th := p.theme
	inModal := m.UseContext(c, modalLayerCtx)
	L := p.layout
	ow := p.ow
	key := ow.Key
	focus := m.UseFocus(c, m.FocusOpts{
		ID:       "wid-focus-" + key,
		Disabled: !p.interactive,
	})

	m.UseEffect(c, func() m.Cleanup {
		if p.cols > 0 && p.app != nil {
			p.app.ResizeWidget(key, p.cols, 12)
		}
		return nil
	}, key, p.cols)

	var lines []m.Node
	if ow.Error != "" {
		lines = append(lines, m.Text(ow.Error, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
	} else if ow.View != nil {
		for li, ln := range ow.View.GetLines() {
			var spans []m.Span
			for _, sp := range ln.GetSpans() {
				st := m.NewStyle().FGColor(widgetSpanColor(sp.GetRole(), th))
				if sp.GetBold() {
					st = st.Bold()
				}
				if sp.GetItalic() {
					st = st.Italic()
				}
				if sp.GetUnderline() {
					st = st.Underline()
				}
				spans = append(spans, m.S(state.CleanText(sp.GetText()), st))
			}
			lines = append(lines, m.RichText(m.Props{Key: fmt.Sprintf("wl-%d", li), Style: m.NewStyle().NoWrapText().Truncate()}, spans...))
		}
	} else {
		lines = append(lines, m.Spinner(m.SpinnerProps{Label: "loading"}))
	}

	var bodyNode m.Node = m.VStack(lines...).Gap(0).Style(m.NewStyle().WPct(100))
	if p.interactive {
		run := ow.Run
		bodyNode = m.Box(m.Props{
			ID:        focus.ID,
			Focusable: true,
			Style:     m.NewStyle().WPct(100).Col(),
			OnFocusCapture: func(*m.FocusEvent) {
				if p.onFocusChange != nil {
					p.onFocusChange(key, true)
				}
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if p.onFocusChange != nil {
					p.onFocusChange(key, false)
				}
			},
			OnClick: func(*m.MouseEvent) {
				if focus.Focus != nil {
					focus.Focus()
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Key == m.KeyTab || ev.Key == m.KeyBackTab {
					return
				}
				if ev.Matches("ctrl+c") || ev.Matches("ctrl+z") || ev.Matches("ctrl+k") ||
					ev.Matches("ctrl+b") || ev.Matches("ctrl+i") || ev.Matches("ctrl+n") ||
					(ev.Mod == m.ModAlt && ev.Key == m.KeyRune && ev.Rune >= '1' && ev.Rune <= '5') {
					return
				}
				if inModal && ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
					return
				}
				if wk := matrixKeyToWidgetKey(ev); wk != nil {
					ev.StopPropagation()
					ev.PreventDefault()
					if p.app != nil && !p.app.CheckProfileSeq(p.profileSwitchSeq) {
						return
					}
					go func() { _ = run.Press(wk) }()
				}
			},
		}, bodyNode)
	}

	titleCol := th.FGHighlight
	borderCol := th.Border
	if p.interactive && focus.Focused {
		borderCol = th.Primary
		titleCol = th.Primary
	}

	cardRows := []m.Node{
		m.HStack(
			m.Text(humanizeWidgetName(ow.Title), m.NewStyle().FGColor(titleCol).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
			flushTextBtn("close-w-"+key, "Close", th.FGSecondary, func() {
				if p.app != nil && !p.app.CheckProfileSeq(p.profileSwitchSeq) {
					return
				}
				p.app.CloseWidget(key)
				if p.onCloseDone != nil {
					p.onCloseDone()
				}
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		bodyNode,
	}

	if p.interactive && ow.View != nil {
		actions := extractWidgetKeyActions(ow.View)
		if len(actions) > 0 {
			run := ow.Run
			var actBtns []m.Node
			for ai, act := range actions {
				k := act.Key
				actBtns = append(actBtns, uiBtn(fmt.Sprintf("wid-%s-act-%d", key, ai), act.Label, m.ButtonFlat, m.RoleDefault, false, func() {
					if p.app != nil && !p.app.CheckProfileSeq(p.profileSwitchSeq) {
						return
					}
					if focus.Focus != nil {
						focus.Focus()
					}
					go func() { _ = run.Press(k) }()
				}))
			}
			cardRows = append(cardRows, wrapActionRow(L, actBtns...))
		}
	}

	cardNode := cardBoxColored(L, th, borderCol, true, cardRows...)
	if p.interactive {
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100),
			OnClick: func(*m.MouseEvent) {
				if focus.Focus != nil {
					focus.Focus()
				}
			},
		}, cardNode)
	}
	return cardNode
})

type narrowInspModalProps struct {
	open          bool
	tabRow        m.Node
	tab           string
	setTab        func(string)
	width         int
	winW          int
	winH          int
	inputActive   bool
	cancelActive  bool
	onCancelInput func()
	footer        m.Node
	onClose       func()
	onFocusID     func(string)
	seqOutRef     *m.Ref[int64]
	body          m.Node
}

var inspectorTabOrder = []string{"info", "tasks", "snaps", "procs", "widgets"}

// narrowInspMetrics computes the outer max height, vertical body padding, and usable body
// height for the narrow Inspector modal, matching uiModalComp scrim clearance and symmetric
// 1-row vertical padding for winH >= 22 so switching tabs never jumps vertically.
func narrowInspMetrics(winH int) (maxH, bodyPadY, maxBodyH int) {
	maxH = 24
	if winH > 0 {
		if winH >= 32 {
			maxH = max(10, winH-6)
		} else {
			maxH = max(8, winH-4)
		}
	}
	bodyPadY = 1
	if winH > 0 && winH < 22 {
		bodyPadY = 0
	}
	// Outer border (2) + tab header and divider (2) + footer divider and hint (2) = 6 chrome rows.
	maxBodyH = max(2, maxH-6-2*bodyPadY)
	return maxH, bodyPadY, maxBodyH
}

// narrowInspModalComp renders the narrow Inspector drawer with the tab strip integrated
// directly into the modal header to eliminate redundant double headers and keep scrim
// margins consistent with uiModalComp.
var narrowInspModalComp = m.Component(func(c *m.Ctx, p narrowInspModalProps) m.Node {
	th := m.UseTheme(c)
	seqRef := m.UseRef(c, int64(0))
	// Allocate a strictly increasing portal z-index on open so same-frame handoffs
	// and stacked prompts always layer in exact open order.
	portalZ := m.UseMemo(c, func() int {
		if !p.open {
			return 900
		}
		return allocPortalZ()
	}, p.open)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !p.open {
			return nil
		}
		enterUIModal()
		mySeq := nextModalSeq.Add(1)
		pushModalSeq(mySeq)
		seqRef.Current = mySeq
		if p.seqOutRef != nil {
			p.seqOutRef.Current = mySeq
		}
		return func() {
			leaveUIModal()
			removeModalSeq(mySeq)
			seqRef.Current = 0
			if p.seqOutRef != nil && p.seqOutRef.Current == mySeq {
				p.seqOutRef.Current = 0
			}
		}
	}, p.open)
	isTopModal := func() bool {
		return isTopModalSeq(seqRef.Current)
	}
	stepTab := func(delta int) {
		if p.setTab == nil {
			return
		}
		idx := 0
		for i, id := range inspectorTabOrder {
			if id == p.tab {
				idx = i
				break
			}
		}
		next := (idx + delta + len(inspectorTabOrder)) % len(inspectorTabOrder)
		p.setTab(inspectorTabOrder[next])
	}
	handleModalKey := func(ev *m.KeyEvent) {
		if !p.open || !isTopModal() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Mod != m.ModNone {
			return
		}
		switch ev.Key {
		case m.KeyEscape:
			if (p.inputActive || p.cancelActive) && p.onCancelInput != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				p.onCancelInput()
				return
			}
			if p.onClose != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				p.onClose()
			}
		case m.KeyLeft:
			if p.inputActive {
				return
			}
			ev.StopPropagation()
			ev.PreventDefault()
			stepTab(-1)
		case m.KeyRight:
			if p.inputActive {
				return
			}
			ev.StopPropagation()
			ev.PreventDefault()
			stepTab(1)
		case m.KeyRune:
			if p.inputActive {
				return
			}
			if ev.Rune >= '1' && ev.Rune <= '5' && p.setTab != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				p.setTab(inspectorTabOrder[int(ev.Rune-'1')])
			}
		}
	}
	m.UseKey(c, handleModalKey)
	if !p.open {
		return nil
	}
	w := clampDialogW(p.width, p.winW)
	maxH, bodyPadY, _ := narrowInspMetrics(p.winH)
	modalPadX := 3
	if p.winW > 0 && p.winW < 100 {
		modalPadX = 2
	}
	bg := th.BG
	headerParts := []m.Node{p.tabRow}
	if p.onClose != nil {
		closeSt := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).BGColor(bg)
		closeSt.MouseShape = m.MouseShapePointer
		headerParts = append(headerParts, m.Box(m.Props{
			ID:    "modal-close-Inspector",
			Style: closeSt,
			OnClick: func(ev *m.MouseEvent) {
				ev.StopPropagation()
				p.onClose()
			},
		}, m.Text("×", m.NewStyle().FGColor(th.FGSecondary).BGColor(bg).NoWrapText())))
	}
	headerRow := m.HStack(headerParts...).Gap(2).Style(
		m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
			BGColor(bg).PadXY(modalPadX, 0).Fixed(),
	)
	headerBlock := m.VStack(headerRow, m.Divider()).Gap(0).Style(m.NewStyle().WPct(100).BGColor(bg).Fixed())
	innerParts := []m.Node{headerBlock}
	if p.body != nil {
		innerParts = append(innerParts, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().BGColor(bg).PadTRBL(bodyPadY, modalPadX, bodyPadY, modalPadX),
		}, p.body))
	}
	if p.footer != nil {
		footerPadded := m.Box(m.Props{
			Style: m.NewStyle().WPct(100).BGColor(bg).PadXY(modalPadX, 0),
		}, p.footer)
		innerParts = append(innerParts, m.VStack(m.Divider(), footerPadded).Gap(0).Style(m.NewStyle().WPct(100).BGColor(bg).Fixed()))
	}
	// Paint the opaque scrim-matched backdrop color on the rounded modal border frame so underlying
	// filled buttons never bleed through translucent border cells and rounded corners show zero overhang.
	frameBG, frameBorder := modalFrameColors(th)
	card := m.Box(m.Props{
		FocusTrap: true,
		Style: m.NewStyle().W(w).MaxH(maxH).Fixed().Col().BGColor(frameBG).
			WithBorder(m.BorderRounded).WithBorderColor(frameBorder),
		OnFocusCapture: func(ev *m.FocusEvent) {
			topBarFocused.Store(false)
			if p.onFocusID != nil && ev != nil && ev.Target != nil {
				p.onFocusID(ev.Target.ID())
			}
		},
		OnClick: func(ev *m.MouseEvent) { ev.StopPropagation() },
		OnKeyDownCapture: func(ev *m.KeyEvent) {
			if h := portalChordHandler.Load(); h != nil && *h != nil {
				(*h)(ev)
			}
		},
		OnKeyDown: handleModalKey,
	}, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().GapAll(0).BGColor(bg),
	}, innerParts...))

	return m.Portal(portalZ, modalLayerCtx.Provider(true, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).
			BGColor(th.Backdrop).
			Justify(m.JustifyCenter).Align(m.AlignCenter),
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if p.onClose != nil {
				p.onClose()
			}
		},
	}, card)))
})

func renderInspector(opts inspectorOpts, winH int) (m.Node, bool) {
	L := opts.layout
	th := opts.theme
	inspInnerW := max(16, L.InspectorW-1-L.PaneX-L.ScrollGap-1)
	tabAvailW := max(16, L.InspectorW-1-2*L.PaneX)
	topPad := max(1, L.PaneY)
	tabRow, content, emptyNode, estH, _ := buildInspectorContent(opts, tabAvailW, inspInnerW)

	var onInspFocusCapture func(*m.FocusEvent)
	var onInspBlurCapture func(*m.FocusEvent)
	if opts.onPaneFocus != nil {
		onInspFocusCapture = func(ev *m.FocusEvent) {
			tid := ""
			if ev != nil && ev.Target != nil {
				tid = ev.Target.ID()
			}
			opts.onPaneFocus(true, tid)
		}
		onInspBlurCapture = func(ev *m.FocusEvent) {
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				opts.onPaneFocus(false, "")
			}
		}
	}

	inspAvailH := 20
	if winH > 0 {
		inspAvailH = max(1, winH-6-topPad-L.PaneY)
	}
	overflows := estH > inspAvailH
	if emptyNode != nil && !overflows {
		// Skip ScrollView wrapper for static empty message to avoid stray scrollbar artifacts.
		return m.Box(m.Props{
			Key: "chat-insp",
			Style: m.NewStyle().W(L.InspectorW).Fixed().HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border),
			OnFocusCapture: onInspFocusCapture,
			OnBlurCapture:  onInspBlurCapture,
		},
			paneHeader(L, th, tabRow, nil),
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().PadTRBL(topPad, L.PaneX, L.PaneY, L.PaneX).Clip()}, emptyNode),
		), false
	}

	var bodyNode m.Node
	if !overflows {
		// Render static content inside a plain non-focusable box so non-scrolling tabs do not add a phantom Tab stop.
		bodyNode = m.VStack(content...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.PaneX, 0, 0))
	} else {
		scrollID := "insp-scroll-" + opts.tab
		scrollScope := inspScrollScopeKey(opts.tab, opts.profileSwitchSeq, opts.active.ID)
		opts.focusTracker.seen(scrollID)
		var scrollInner m.Node
		if emptyNode != nil {
			scrollInner = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)}, emptyNode)
		} else {
			scrollInner = m.VStack(content...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))
		}
		scrollNode := m.ScrollView(m.ScrollViewProps{
			ID:        scrollID,
			Focusable: true,
			Style:     m.NewStyle().WPct(100).Grow(1),
		}, scrollInner).Key("insp-scroll-" + scrollScope)
		if opts.onScrollFocus != nil {
			bodyNode = m.Box(m.Props{
				Key:   "insp-scroll-wrap-" + scrollScope,
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					opts.onScrollFocus(ev != nil && ev.Target != nil && ev.Target.ID() == scrollID)
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == scrollID {
						opts.onScrollFocus(false)
					}
				},
			}, scrollNode)
		} else {
			bodyNode = scrollNode
		}
	}

	return m.Box(m.Props{
		Key: "chat-insp",
		Style: m.NewStyle().W(L.InspectorW).Fixed().HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border),
		OnFocusCapture: onInspFocusCapture,
		OnBlurCapture:  onInspBlurCapture,
	},
		paneHeader(L, th, tabRow, nil),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().PadTRBL(topPad, 0, L.PaneY, L.PaneX).Clip()},
			bodyNode,
		),
	), overflows
}

func buildInspectorContent(opts inspectorOpts, tabAvailW, inspInnerW int) (tabRow m.Node, content []m.Node, emptyNode m.Node, estH int, hasBodyActions bool) {
	L := opts.layout
	th := opts.theme
	active := opts.active
	procs := opts.procs
	checkpoints := opts.checkpoints
	restoringHash := opts.restoringHash
	onRequestRestore := opts.onRequestRestore
	widgets := opts.widgets
	openWids := opts.openWids
	promptSize := opts.promptSize
	subagentsPaused := opts.subagentsPaused
	onTogglePause := opts.onTogglePause
	tab := opts.tab
	setTab := opts.setTab
	app := opts.app
	resolveProfile := func(reqSwitchSeq uint64) string {
		if opts.profile != "" {
			return opts.profile
		}
		if curLink := app.Link.Get(); curLink.ProfileSwitchSeq == reqSwitchSeq {
			return curLink.Profile
		}
		return ""
	}
	labelW := 9 // Width of "Directory".

	todoCount := 0
	if active.Todos != nil {
		todoCount = len(active.Todos.GetTodos())
	}
	goal := active.Control.GetGoal()
	if goal == nil && active.State != nil {
		goal = active.State.GetGoal()
	}
	goalCount := 0
	if goal != nil && strings.TrimSpace(goal.GetText()) != "" && !strings.EqualFold(goal.GetStatus(), "cleared") {
		goalCount = 1
	}
	taskCount := todoCount + len(active.Subagents) + goalCount + len(active.Control.GetAutomations())

	tabs := buildInspectorTabs(tabAvailW, taskCount, len(checkpoints), len(procs), len(openWids))
	tabBtns := make([]m.Node, 0, len(tabs))
	for _, t := range tabs {
		tb := t
		opts.focusTracker.seen("insp-" + tb.id)
		tabBtns = append(tabBtns, flushTabBtn("insp-"+tb.id, tb.lbl, tab == tb.id, false, func() {
			setTab(tb.id)
			if opts.docked && opts.onActionDone != nil {
				opts.onActionDone()
			}
		}))
	}
	tabGap := 2
	if tabsWidth(tabs, 2) > tabAvailW {
		tabGap = 1
	}
	tabRowSt := m.NewStyle().WPct(100).Grow(1).MinW(0).Align(m.AlignCenter).Clip()
	tabRow = m.HStack(tabBtns...).Gap(tabGap).Style(tabRowSt)

	switch tab {
	case "tasks":
		// Unify empty Tasks focus behavior with Snaps and Procs when all sections are empty.
		hasGoal := goal != nil && strings.TrimSpace(goal.GetText()) != ""
		autos := active.Control.GetAutomations()
		todos := active.Todos.GetTodos()
		if !hasGoal && len(autos) == 0 && len(todos) == 0 && len(active.Subagents) == 0 && !subagentsPaused {
			emptyNode = m.VStack(
				m.VStack(
					microLabel(th, "Checklist"),
					m.Text("No tasks", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().WPct(100)),
				m.VStack(
					microLabel(th, "Subagents"),
					m.Text("No subagents", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().WPct(100)),
			).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			estH = 2 + wrappedLines("No tasks", inspInnerW) + wrappedLines("No subagents", inspInnerW) + L.GapBlock
			break
		}

		// Standing goal and wait barrier from SessionControl (falling back to State.Goal).
		wait := active.Control.GetWait()
		if hasGoal {
			gCol := th.Primary
			switch goal.GetStatus() {
			case "done":
				gCol = th.Success
			case "paused":
				gCol = th.Warning
			case "cleared":
				gCol = th.FGSecondary
			}
			goalMeta := cmp.Or(goal.GetStatus(), "active")
			if goal.GetMaxTurns() > 0 {
				goalMeta = fmt.Sprintf("%s · %d/%d turns", goalMeta, goal.GetTurnsUsed(), goal.GetMaxTurns())
			}
			goalText := state.CleanText(goal.GetText())
			goalH := 1 + wrappedLines(goalText, inspInnerW)
			goalRows := []m.Node{
				m.HStack(
					microLabel(th, "Goal"),
					statusTag(th, goalMeta, gCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)).Key("insp-goal-hdr"),
				keyedNode("insp-goal-text", m.Text(goalText, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord))),
			}
			if pr := state.CleanText(goal.GetPausedReason()); pr != "" {
				prLine := "Paused: " + pr
				goalRows = append(goalRows, keyedNode("insp-goal-paused", m.Text(prLine, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord))))
				goalH += wrappedLines(prLine, inspInnerW)
			}
			waitingText := ""
			if wait != nil {
				waitingText = cmp.Or(state.CleanText(wait.GetReason()), state.CleanText(wait.GetTarget()), state.CleanText(wait.GetType()))
				if until := wait.GetUntil(); until != nil && until.IsValid() {
					if waitingText != "" {
						waitingText += " (" + formatDeadlineHint(until.AsTime()) + ")"
					} else {
						waitingText = formatDeadlineHint(until.AsTime())
					}
				}
			} else if w := state.CleanText(goal.GetWaiting()); w != "" {
				waitingText = w
			}
			if waitingText != "" {
				waitLine := "Waiting: " + waitingText
				goalRows = append(goalRows, keyedNode("insp-goal-wait", m.Text(waitLine, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord))))
				goalH += wrappedLines(waitLine, inspInnerW)
			}
			if active.ID != "" {
				sid := active.ID
				reqSwitchSeq := opts.profileSwitchSeq
				runGoalRPC := func(title string, fn func(context.Context, agentv1connect.AgentServiceClient, string) (string, error)) {
					tokSeq, startRollbackSeq, ok := app.ProfileSwitchToken()
					if !ok || tokSeq != reqSwitchSeq {
						return
					}
					reqProfile := resolveProfile(reqSwitchSeq)
					if opts.onActionDone != nil {
						opts.onActionDone()
					}
					cli := app.Client()
					if cli == nil {
						if app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							app.Notify("error", title, "Not connected to server.")
						}
						return
					}
					if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
						return
					}
					go func() {
						if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							return
						}
						ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
						defer cancel()
						said, err := fn(ctx, agentv1connect.NewAgentServiceClient(cli.Conn()), reqProfile)
						if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							return
						}
						if err != nil {
							app.Notify("error", title, state.ErrorMessage(err))
							return
						}
						if s := state.CleanText(said); s != "" {
							app.Notify("info", title, s)
						}
					}()
				}
				var gBtns []m.Node
				var gBtnWidths []int
				switch strings.ToLower(goal.GetStatus()) {
				case "paused":
					opts.focusTracker.seen("goal-resume")
					gBtns = append(gBtns, keyedNode("goal-resume", uiBtn("goal-resume", "Resume", m.ButtonFlat, m.RolePrimary, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient, reqProfile string) (string, error) {
							resp, err := svc.ResumeGoal(ctx, &agentv1.ResumeGoalRequest{SessionId: sid, Profile: reqProfile})
							return resp.GetSaid(), err
						})
					})))
					gBtnWidths = append(gBtnWidths, m.StringWidth("Resume")+4)
				case "active", "":
					opts.focusTracker.seen("goal-pause")
					gBtns = append(gBtns, keyedNode("goal-pause", uiBtn("goal-pause", "Pause", m.ButtonFlat, m.RoleWarning, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient, reqProfile string) (string, error) {
							resp, err := svc.PauseGoal(ctx, &agentv1.PauseGoalRequest{SessionId: sid, Profile: reqProfile})
							return resp.GetSaid(), err
						})
					})))
					gBtnWidths = append(gBtnWidths, m.StringWidth("Pause")+4)
				}
				if waitingText != "" {
					opts.focusTracker.seen("goal-unwait")
					gBtns = append(gBtns, keyedNode("goal-unwait", uiBtn("goal-unwait", "Unwait", m.ButtonFlat, m.RolePrimary, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient, reqProfile string) (string, error) {
							resp, err := svc.UnwaitGoal(ctx, &agentv1.UnwaitGoalRequest{SessionId: sid, Profile: reqProfile})
							return resp.GetSaid(), err
						})
					})))
					gBtnWidths = append(gBtnWidths, m.StringWidth("Unwait")+4)
				}
				if !strings.EqualFold(goal.GetStatus(), "cleared") {
					opts.focusTracker.seen("goal-clear")
					gBtns = append(gBtns, keyedNode("goal-clear", uiBtn("goal-clear", "Clear", m.ButtonText, m.RoleDanger, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient, reqProfile string) (string, error) {
							resp, err := svc.ClearGoal(ctx, &agentv1.ClearGoalRequest{SessionId: sid, Profile: reqProfile})
							return resp.GetSaid(), err
						})
					})))
					gBtnWidths = append(gBtnWidths, m.StringWidth("Clear"))
				}
				if len(gBtns) > 0 {
					hasBodyActions = true
					goalRows = append(goalRows, keyedNode("insp-goal-btns", wrapActionRow(L, gBtns...)))
					goalH += estimateWrapRows(gBtnWidths, inspInnerW, L.GapInline, L.GapWrapY)
				}
			}
			content = append(content, m.VStack(goalRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("insp-tasks-goal"))
			estH += goalH
		}

		// Session automations (loops / heartbeats) from SessionControl.
		if len(autos) > 0 {
			autoHdr := m.HStack(
				microLabel(th, "Automations"),
				m.Text(fmt.Sprintf("%d", len(autos)), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter))
			var autoItems []m.Node
			ctrlRev := active.Control.GetRevision()
			for ai, au := range autos {
				if au == nil {
					continue
				}
				aKind := cmp.Or(state.CleanText(au.GetKind()), "automation")
				aSt := cmp.Or(state.CleanText(au.GetStatus()), "active")
				aCol := th.Primary
				switch aSt {
				case "paused":
					aCol = th.Warning
				case "done":
					aCol = th.Success
				}
				aMeta := aSt
				if cad := state.CleanText(au.GetCadence()); cad != "" {
					aMeta += " · " + cad
				}
				if au.GetTimes() > 0 {
					aMeta += fmt.Sprintf(" · %d/%d", au.GetRuns(), au.GetTimes())
				} else if au.GetRuns() > 0 {
					aMeta += fmt.Sprintf(" · %d runs", au.GetRuns())
				}
				autoH := 1
				itemRows := []m.Node{
					m.HStack(
						m.Text(capitalizeASCII(aKind), m.NewStyle().FGColor(th.FG).Bold().NoWrapText().Fixed()),
						statusTag(th, aMeta, aCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)).Key("auto-hdr"),
				}
				if prompt := state.CleanText(au.GetPrompt()); prompt != "" {
					promptText := oneLine(prompt, max(16, inspInnerW*2))
					itemRows = append(itemRows, keyedNode("auto-prompt", m.Text(promptText, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
					autoH += wrappedLines(promptText, inspInnerW)
				}
				if active.ID != "" && len(au.GetActions()) > 0 {
					sid := active.ID
					var aBtns []m.Node
					var aBtnWidths []int
					for _, act := range au.GetActions() {
						actName := strings.TrimSpace(act)
						if actName == "" {
							continue
						}
						role := m.RoleDefault
						switch actName {
						case "stop", "clear":
							role = m.RoleDanger
						case "pause":
							role = m.RoleWarning
						case "resume":
							role = m.RolePrimary
						}
						actionKey := aKind + "." + actName
						btnLbl := capitalizeASCII(actName)
						autoBtnID := fmt.Sprintf("auto-%d-%s", ai, actName)
						opts.focusTracker.seen(autoBtnID)
						aBtns = append(aBtns, keyedNode(autoBtnID, flushTextBtn(autoBtnID, btnLbl, roleColor(th, role), func() {
							reqSwitchSeq := opts.profileSwitchSeq
							tokSeq, startRollbackSeq, ok := app.ProfileSwitchToken()
							if !ok || tokSeq != reqSwitchSeq {
								return
							}
							reqProfile := resolveProfile(reqSwitchSeq)
							if opts.onActionDone != nil {
								opts.onActionDone()
							}
							cli := app.Client()
							if cli == nil {
								if app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									app.Notify("error", "Automation", "Not connected to server.")
								}
								return
							}
							if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								return
							}
							go func() {
								if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									return
								}
								ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
								defer cancel()
								resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Control(ctx, &agentv1.ControlRequest{
									SessionId:        sid,
									Profile:          reqProfile,
									Action:           actionKey,
									ExpectedRevision: ctrlRev,
								})
								if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									return
								}
								if err != nil {
									app.Notify("error", "Automation", state.ErrorMessage(err))
									return
								}
								if resp != nil && state.CleanText(resp.GetSaid()) != "" {
									app.Notify("info", "Automation", state.CleanText(resp.GetSaid()))
								}
							}()
						})))
						aBtnWidths = append(aBtnWidths, m.StringWidth(btnLbl))
					}
					if len(aBtns) > 0 {
						hasBodyActions = true
						itemRows = append(itemRows, m.HStack(aBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems()).Key(fmt.Sprintf("auto-btns-%d-%s", ai, aKind)))
						autoH += estimateWrapRows(aBtnWidths, inspInnerW, L.GapCol, 0)
					}
				}
				autoItems = append(autoItems, keyedNode(fmt.Sprintf("auto-%d-%s", ai, aKind), m.VStack(itemRows...).Gap(0)))
				estH += autoH
			}
			content = append(content, m.VStack(autoHdr, m.VStack(autoItems...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))).Gap(0).Style(m.NewStyle().WPct(100)).Key("insp-tasks-autos"))
			estH += 1 + max(0, len(autoItems)-1)*L.GapBlock
		}

		// Todo checklist section.
		var todoRows []m.Node
		if len(todos) > 0 {
			doneCount := 0
			for _, td := range todos {
				if td.GetStatus() == "completed" || td.GetStatus() == "done" {
					doneCount++
				}
			}
			todoRows = append(todoRows, m.HStack(
				microLabel(th, "Checklist"),
				m.Text(fmt.Sprintf("%d/%d", doneCount, len(todos)), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)))
			estH++
			for i, td := range todos {
				mark, col := "◦", th.FGSecondary
				bold := false
				switch td.GetStatus() {
				case "completed", "done":
					mark, col = "✓", th.Success
				case "in_progress", "running":
					mark, col = "●", th.Primary
					bold = true
				case "cancelled", "canceled":
					mark, col = "✕", th.FGSecondary
				}
				txtSt := m.NewStyle().FGColor(col).WrapMode(m.WrapWord)
				if bold {
					txtSt = txtSt.Bold()
				}
				txt := mark + " " + state.CleanText(td.GetContent())
				row := m.Text(txt, txtSt)
				rowW := inspInnerW
				if td.GetParent() != "" {
					row = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2)}, row)
					rowW = max(10, inspInnerW-2)
				}
				todoRows = append(todoRows, keyedNode(fmt.Sprintf("td-%d", i), row))
				estH += wrappedLines(txt, rowW)
			}
		} else {
			todoRows = append(todoRows,
				microLabel(th, "Checklist"),
				m.Text("No tasks", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			)
			estH += 2
		}
		content = append(content, m.VStack(todoRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("insp-tasks-todos"))

		// Subagents section with inline Pause / Resume toggle and per-subagent Tail, Steer, Interrupt.
		saHdrLeftParts := []m.Node{microLabel(th, "Subagents")}
		if subagentsPaused {
			saHdrLeftParts = append(saHdrLeftParts, statusTag(th, "Paused", th.Warning))
		} else if len(active.Subagents) > 0 {
			saHdrLeftParts = append(saHdrLeftParts, m.Text(fmt.Sprintf("%d", len(active.Subagents)), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
		}
		var saHdr m.Node = m.HStack(saHdrLeftParts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter))
		if active.ID != "" && (len(active.Subagents) > 0 || subagentsPaused) {
			hasBodyActions = true
			pauseLbl := "Pause"
			pauseFG := th.Warning
			if subagentsPaused {
				pauseLbl = "Resume"
				pauseFG = th.Primary
			}
			opts.focusTracker.seen("subagent-pause-btn")
			saHdr = m.HStack(
				m.HStack(saHdrLeftParts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0)),
				flushTextBtn("subagent-pause-btn", pauseLbl, pauseFG, func() {
					onTogglePause(!subagentsPaused)
					if opts.onActionDone != nil {
						opts.onActionDone()
					}
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter))
		}
		estH++

		var saBody m.Node
		if len(active.Subagents) == 0 {
			saBody = m.Text("No subagents", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
			estH++
		} else {
			var saItems []m.Node
			for _, sa := range active.Subagents {
				if sa == nil {
					continue
				}
				saID := sa.GetId()
				glyph, stCol := "◦", th.FGSecondary
				stName := cmp.Or(sa.GetStatus(), sa.GetKind(), "active")
				saActive := true
				switch stName {
				case "running", "thinking", "tool", "progress", "start":
					glyph, stCol = "●", th.Primary
				case "completed", "complete":
					glyph, stCol = "✓", th.Success
					saActive = false
				case "failed", "error", "timeout", "interrupted", "dismissed", "stopped":
					glyph, stCol = "✕", th.Error
					saActive = false
				}
				name := cmp.Or(state.CleanText(sa.GetGoal()), state.CleanText(sa.GetRole()), state.CleanText(saID), "Subagent")
				var itemNodes []m.Node
				itemNodes = append(itemNodes, m.HStack(
					m.Text(glyph, m.NewStyle().FGColor(stCol).Bold().NoWrapText().Fixed()),
					m.Text(oneLine(name, max(10, inspInnerW-10)), m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
					m.Text(stName, m.NewStyle().FGColor(stCol).NoWrapText().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				estH++

				var metaParts []string
				if sa.GetModel() != "" {
					metaParts = append(metaParts, sa.GetModel())
				}
				if sa.GetToolCount() > 0 {
					metaParts = append(metaParts, fmt.Sprintf("%d tools", sa.GetToolCount()))
				}
				if sa.GetDurationSeconds() > 0 {
					metaParts = append(metaParts, fmt.Sprintf("%.1fs", sa.GetDurationSeconds()))
				}
				if len(metaParts) > 0 {
					itemNodes = append(itemNodes, m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()))
					estH++
				}
				indent := min(max(0, int(sa.GetDepth())), 3) * 2
				saInnerW := max(10, inspInnerW-indent)
				failWords := state.CleanCLIGuidance(sa.GetFailureWords())
				if detail := cmp.Or(failWords, state.CleanText(sa.GetSummary()), state.CleanText(sa.GetText())); detail != "" {
					detCol := th.FGSecondary
					if failWords != "" {
						detCol = th.Error
					}
					detText := oneLine(detail, max(16, inspInnerW*2))
					itemNodes = append(itemNodes, m.Text(detText, m.NewStyle().FGColor(detCol).WrapMode(m.WrapWord)))
					estH += wrappedLines(detText, saInnerW)
				} else if sa.GetTool() != "" {
					toolLine := state.CleanText(sa.GetTool())
					if prev := state.CleanText(sa.GetPreview()); prev != "" {
						toolLine += ": " + oneLine(prev, max(10, inspInnerW-m.StringWidth(toolLine)-2))
					}
					itemNodes = append(itemNodes, m.Text(toolLine, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()))
					estH++
				}
				tail := sa.GetOutputTail()
				if len(tail) > 0 {
					start := max(0, len(tail)-2)
					for _, out := range tail[start:] {
						if out == nil {
							continue
						}
						tLine := cmp.Or(state.CleanText(out.GetTool()), "tool")
						if prev := state.CleanText(out.GetPreview()); prev != "" {
							tLine += ": " + oneLine(prev, max(10, inspInnerW-4))
						}
						tCol := th.FGSecondary
						if out.GetError() {
							tCol = th.Error
						}
						itemNodes = append(itemNodes, m.Text("  "+tLine, m.NewStyle().FGColor(tCol).NoWrapText().Truncate()))
						estH++
					}
				}
				var cancelSteerKey func(*m.KeyEvent)
				if active.ID != "" && saID != "" {
					sid := active.ID
					saLabel := name
					steeringThis := saActive && opts.steerSubID == saID && opts.setSteerSubText != nil
					if steeringThis {
						cancelSteerKey = func(ev *m.KeyEvent) {
							if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
								ev.StopPropagation()
								ev.PreventDefault()
								if opts.setSteerSubID != nil {
									opts.setSteerSubID("")
								}
								opts.setSteerSubText("")
								if opts.setSteerFocused != nil {
									opts.setSteerFocused(false)
								}
								if opts.onActionDone != nil {
									opts.onActionDone()
								}
							}
						}
					}
					var saBtns []m.Node
					var saBtnWidths []int
					if opts.onOpenTail != nil {
						opts.focusTracker.seen("sa-tail-" + saID)
						saBtns = append(saBtns, flushTextBtn("sa-tail-"+saID, "Tail", th.FGSecondary, func() {
							opts.onOpenTail(saID, saLabel)
						}))
						saBtnWidths = append(saBtnWidths, m.StringWidth("Tail"))
					}
					if saActive {
						if opts.setSteerSubID != nil {
							steerLbl := "Steer"
							if opts.steerSubID == saID {
								steerLbl = "Cancel"
							}
							opts.focusTracker.seen("sa-steer-btn-" + saID)
							saBtns = append(saBtns, flushTextBtn("sa-steer-btn-"+saID, steerLbl, th.Primary, func() {
								if opts.steerSubID == saID {
									opts.setSteerSubID("")
									if opts.setSteerSubText != nil {
										opts.setSteerSubText("")
									}
									if opts.onActionDone != nil {
										opts.onActionDone()
									}
								} else {
									opts.setSteerSubID(saID)
									if opts.setSteerSubText != nil {
										opts.setSteerSubText("")
									}
								}
							}))
							saBtnWidths = append(saBtnWidths, m.StringWidth(steerLbl))
						}
						opts.focusTracker.seen("sa-int-" + saID)
						saBtns = append(saBtns, flushTextBtn("sa-int-"+saID, "Interrupt", th.Error, func() {
							reqSwitchSeq := opts.profileSwitchSeq
							tokSeq, startRollbackSeq, ok := app.ProfileSwitchToken()
							if !ok || tokSeq != reqSwitchSeq {
								return
							}
							reqProfile := resolveProfile(reqSwitchSeq)
							if opts.onActionDone != nil {
								opts.onActionDone()
							}
							cli := app.Client()
							if cli == nil {
								if app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									app.Notify("error", "Subagent", "Not connected to server.")
								}
								return
							}
							if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								return
							}
							go func() {
								if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									return
								}
								ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
								defer cancel()
								resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Interrupt(ctx, &agentv1.InterruptRequest{
									SessionId:  sid,
									SubagentId: saID,
									Profile:    reqProfile,
								})
								if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									return
								}
								if err != nil {
									app.Notify("error", "Subagent", state.ErrorMessage(err))
									return
								}
								if resp != nil && !resp.GetFound() {
									app.Notify("info", "Subagent", "Subagent already finished.")
								} else {
									app.Notify("info", "Subagent", "Interrupt requested.")
								}
							}()
						}))
						saBtnWidths = append(saBtnWidths, m.StringWidth("Interrupt"))
					}
					if len(saBtns) > 0 {
						hasBodyActions = true
						itemNodes = append(itemNodes, m.HStack(saBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems()).Key("sa-btns-"+saID))
						estH += estimateWrapRows(saBtnWidths, saInnerW, L.GapCol, 0)
					}
					if steeringThis {
						hasBodyActions = true
						curText := opts.steerSubText
						submitSteer := func(val string) {
							reqSwitchSeq := opts.profileSwitchSeq
							trimmed := strings.TrimSpace(val)
							if trimmed == "" {
								return
							}
							tokSeq, startRollbackSeq, ok := app.ProfileSwitchToken()
							if !ok || tokSeq != reqSwitchSeq {
								return
							}
							reqProfile := resolveProfile(reqSwitchSeq)
							cli := app.Client()
							if cli == nil {
								if app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									app.Notify("error", "Steer", "Not connected to server.")
								}
								return
							}
							if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								return
							}
							opts.setSteerSubID("")
							opts.setSteerSubText("")
							if opts.onActionDone != nil {
								opts.onActionDone()
							}
							go func() {
								if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									return
								}
								ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
								defer cancel()
								resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Steer(ctx, &agentv1.SteerRequest{
									SessionId:  sid,
									SubagentId: saID,
									Text:       trimmed,
									Profile:    reqProfile,
								})
								if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
									return
								}
								if err != nil {
									app.Notify("error", "Steer", state.ErrorMessage(err))
									return
								}
								if !resp.GetQueued() {
									app.Notify("warning", "Subagent", cmp.Or(state.CleanText(resp.GetReason()), "Steering message was not queued."))
									return
								}
								app.Notify("info", "Subagent", "Steering message sent.")
							}()
						}
						opts.focusTracker.seen("sa-steer-in-" + saID)
						steerSendDisabled := strings.TrimSpace(curText) == ""
						if !steerSendDisabled {
							opts.focusTracker.seen("sa-steer-go-" + saID)
						}
						itemNodes = append(itemNodes, m.Box(m.Props{
							Key:       "sa-steer-box-" + saID,
							Style:     m.NewStyle().WPct(100),
							OnKeyDown: cancelSteerKey,
						}, m.HStack(
							m.Box(m.Props{
								Style: m.NewStyle().Grow(1).MinW(0).H(1),
								OnFocusCapture: func(*m.FocusEvent) {
									if opts.setSteerFocused != nil {
										opts.setSteerFocused(true)
									}
								},
								OnBlurCapture: func(*m.FocusEvent) {
									if opts.setSteerFocused != nil {
										opts.setSteerFocused(false)
									}
								},
							}, m.Input(m.InputProps{
								ID:          "sa-steer-in-" + saID,
								Value:       &curText,
								Placeholder: "Steer subagent…",
								Rounded:     m.RadiusNone,
								OnChange:    opts.setSteerSubText,
								OnSubmit:    submitSteer,
								Style:       formInputStyle(th).WPct(100),
							})),
							uiBtn("sa-steer-go-"+saID, "Send", m.ButtonText, m.RolePrimary, steerSendDisabled, func() { submitSteer(curText) }),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))))
						estH++
					}
				}
				saItems = append(saItems, keyedNode(
					"sa-"+saID,
					m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, indent), OnKeyDown: cancelSteerKey}, m.VStack(itemNodes...).Gap(0)),
				))
			}
			saBody = m.VStack(saItems...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			estH += max(0, len(saItems)-1) * L.GapBlock
		}
		content = append(content, m.VStack(saHdr, saBody).Gap(0).Style(m.NewStyle().WPct(100)).Key("insp-tasks-subagents"))
		estH += max(0, len(content)-1) * L.GapBlock

	case "snaps":
		if len(checkpoints) == 0 {
			const emptySnapsMsg = "No checkpoints yet. Created automatically before edits."
			emptyNode = m.VStack(
				microLabel(th, "Checkpoints"),
				m.Text(emptySnapsMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100))
			estH = 1 + wrappedLines(emptySnapsMsg, inspInnerW)
		} else {
			var cpRows []m.Node
			for _, cp := range checkpoints {
				if cp == nil {
					continue
				}
				hash := cp.GetHash()
				short := cmp.Or(cp.GetShort(), hash)
				reason := state.CleanText(cp.GetReason())
				reasonW := max(8, inspInnerW-m.StringWidth(short)-10)
				var actionNode m.Node
				switch {
				case restoringHash == hash:
					actionNode = m.Spinner(m.SpinnerProps{Label: "Restoring", Role: m.RoleWarning})
				case restoringHash != "":
					actionNode = m.Text("Restore", m.NewStyle().FGColor(th.FGDisabled).NoWrapText().Fixed())
				default:
					hasBodyActions = true
					opts.focusTracker.seen("cp-" + hash)
					actionNode = flushTextBtn("cp-"+hash, "Restore", th.Warning, func() {
						if !app.CheckProfileSeq(opts.profileSwitchSeq) {
							return
						}
						if onRequestRestore != nil {
							onRequestRestore(hash, short, reason)
						}
					})
				}
				cpRows = append(cpRows, m.HStack(
					m.Text(fmt.Sprintf("%s %s", short, m.Truncate(oneLine(reason, 0), reasonW, "…")), m.NewStyle().Grow(1).MinW(0).NoWrapText().Truncate()),
					actionNode,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("cp-row-"+hash))
			}
			content = append(content, m.VStack(
				microLabel(th, "Checkpoints"),
				m.VStack(cpRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estH = 1 + len(cpRows) + max(0, len(cpRows)-1)*L.GapBlock
		}

	case "procs":
		if len(procs) == 0 {
			emptyNode = m.VStack(
				microLabel(th, "Processes"),
				m.Text("No background processes running in this session.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100))
			estH = 1 + wrappedLines("No background processes running in this session.", inspInnerW)
		} else {
			var procRows []m.Node
			for _, pr := range procs {
				if pr == nil {
					continue
				}
				pid := pr.GetId()
				running := strings.EqualFold(pr.GetStatus(), "running")
				cmdMaxW := max(10, inspInnerW)
				if running {
					cmdMaxW = max(10, inspInnerW-7)
				}
				hdrParts := []m.Node{
					m.Text(m.Truncate(oneLine(state.CleanText(pr.GetCommand()), 0), cmdMaxW, "…"), m.NewStyle().Grow(1).MinW(0).NoWrapText().Truncate()),
				}
				if running {
					hasBodyActions = true
					opts.focusTracker.seen("kill-" + pid)
					hdrParts = append(hdrParts, flushTextBtn("kill-"+pid, "Kill", th.Error, func() {
						reqSwitchSeq := opts.profileSwitchSeq
						tokSeq, startRollbackSeq, ok := app.ProfileSwitchToken()
						if !ok || tokSeq != reqSwitchSeq {
							return
						}
						reqProfile := resolveProfile(reqSwitchSeq)
						if opts.onActionDone != nil {
							opts.onActionDone()
						}
						cli := app.Client()
						if cli == nil {
							if app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								app.Notify("error", "Process", "Not connected to server.")
							}
							return
						}
						if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
							return
						}
						go func() {
							if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								return
							}
							ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
							defer cancel()
							resp, err := terminalv1connect.NewProcessServiceClient(cli.Conn()).Kill(ctx, &terminalv1.KillRequest{
								Id:      pid,
								Profile: reqProfile,
							})
							if !app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
								return
							}
							if err != nil {
								app.Notify("error", "Process", state.ErrorMessage(err))
								return
							}
							if resp != nil && strings.TrimSpace(resp.GetError()) != "" {
								app.Notify("error", "Process", state.CleanText(resp.GetError()))
							}
						}()
					}))
				}
				statusLbl := state.CleanText(cmp.Or(pr.GetStatus(), "unknown"))
				if reason := state.CleanText(pr.GetCompletionReason()); reason != "" && !strings.EqualFold(reason, statusLbl) {
					statusLbl = fmt.Sprintf("%s (%s)", statusLbl, reason)
				}
				if pr.GetHasExitCode() {
					statusLbl = fmt.Sprintf("%s · exit %d", statusLbl, pr.GetExitCode())
				}
				statusCol := th.FGSecondary
				if running {
					statusCol = th.Primary
				} else if pr.GetHasExitCode() && pr.GetExitCode() != 0 {
					statusCol = th.Error
				}
				procRows = append(procRows, m.VStack(
					m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					m.Text(statusLbl, m.NewStyle().FGColor(statusCol).WrapMode(m.WrapWord)),
				).Key("proc-"+pid))
				estH += 1 + wrappedLines(statusLbl, inspInnerW)
			}
			content = append(content, m.VStack(
				microLabel(th, "Processes"),
				m.VStack(procRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estH += 1 + max(0, len(procRows)-1)*L.GapBlock
		}

	case "widgets":
		widCols := max(20, inspInnerW-2*L.CardX-2)
		widgetByKey := make(map[string]*extensionsv1.Widget, len(widgets))
		for _, w := range widgets {
			if k := state.WidgetKey(w); k != "" {
				widgetByKey[k] = w
			}
		}
		openKeySet := make(map[string]bool, len(openWids))
		for _, ow := range openWids {
			hasBodyActions = true
			key := ow.Key
			openKeySet[key] = true
			specWidget := widgetByKey[key]
			interactive := ow.Run != nil && specWidget != nil && specWidget.GetSpec().GetInput()
			opts.focusTracker.seen("close-w-" + key)
			if interactive {
				opts.focusTracker.seen("wid-focus-" + key)
			}
			content = append(content, widgetCardComp(widgetCardProps{
				layout:           L,
				theme:            th,
				ow:               ow,
				interactive:      interactive,
				cols:             widCols,
				profileSwitchSeq: opts.profileSwitchSeq,
				onFocusChange:    opts.setWidgetFocused,
				onCloseDone:      opts.onActionDone,
				app:              app,
			}).Key("ow-"+key))
			linesN := 1
			if ow.Error != "" {
				linesN = wrappedLines(ow.Error, widCols)
			} else if ow.View != nil && len(ow.View.GetLines()) > 0 {
				linesN = len(ow.View.GetLines())
			}
			actionH := 0
			if interactive && ow.View != nil {
				if actions := extractWidgetKeyActions(ow.View); len(actions) > 0 {
					actWidths := make([]int, 0, len(actions))
					for ai, act := range actions {
						opts.focusTracker.seen(fmt.Sprintf("wid-%s-act-%d", key, ai))
						actWidths = append(actWidths, m.StringWidth(act.Label)+4)
					}
					actionH = estimateWrapRows(actWidths, widCols, L.GapInline, L.GapWrapY)
				}
			}
			estH += 3 + linesN + actionH
		}
		if len(widgets) > 0 {
			hasBodyActions = true
			var availHdr m.Node
			if len(openWids) == 0 {
				availHdr = microLabel(th, "Widgets")
			} else {
				availHdr = m.Divider(m.DividerProps{Label: "Available"})
			}
			estH++
			var availItems []m.Node
			for _, w := range widgets {
				widget := w
				wKey := state.WidgetKey(widget)
				wName := humanizeWidgetName(cmp.Or(state.CleanText(widget.GetSpec().GetId()), widget.GetKey()))
				isOpen := openKeySet[wKey]
				isInteractive := widget.GetSpec().GetInput()
				btnLabel := "Open"
				btnFG := th.Primary
				btnClick := func() {
					if !app.CheckProfileSeq(opts.profileSwitchSeq) {
						return
					}
					app.OpenWidgetSized(widget, "", widCols)
					if isInteractive && app.Client() != nil {
						if opts.onOpenInteractiveWidget != nil {
							opts.onOpenInteractiveWidget(wKey)
						}
					} else if opts.onActionDone != nil {
						opts.onActionDone()
					}
				}
				if isOpen {
					btnLabel = "Close"
					btnFG = th.FGSecondary
					btnClick = func() {
						if !app.CheckProfileSeq(opts.profileSwitchSeq) {
							return
						}
						app.CloseWidget(wKey)
						if opts.onActionDone != nil {
							opts.onActionDone()
						}
					}
				}
				opts.focusTracker.seen("toggle-w-" + wKey)
				var rowNodes []m.Node
				rowNodes = append(rowNodes, m.HStack(
					m.Text(wName, m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
					flushTextBtn("toggle-w-"+wKey, btnLabel, btnFG, btnClick),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				estH++
				if help := state.CleanText(widget.GetSpec().GetHelp()); help != "" {
					helpText := oneLine(help, max(16, inspInnerW*2))
					rowNodes = append(rowNodes, m.Text(helpText, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
					estH += wrappedLines(helpText, inspInnerW)
				}
				availItems = append(availItems, keyedNode("avail-w-"+wKey, m.VStack(rowNodes...).Gap(0).Style(m.NewStyle().WPct(100))))
			}
			content = append(content, m.VStack(
				availHdr,
				m.VStack(availItems...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("insp-widgets-avail"))
			estH += max(0, len(availItems)-1) * L.GapBlock
		} else if len(openWids) == 0 {
			emptyNode = m.VStack(
				microLabel(th, "Widgets"),
				m.Text("No widgets available from enabled extensions.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100))
			estH = 1 + wrappedLines("No widgets available from enabled extensions.", inspInnerW)
		}
		if emptyNode == nil {
			estH += max(0, len(content)-1) * L.GapBlock
		}

	default:
		infoGap := max(2, L.GapInline)
		valAvailW := max(10, inspInnerW-labelW-infoGap)
		infoKV := func(label, value string, valCol m.Color, singleLine bool) m.Node {
			valSt := m.NewStyle().Grow(1).MinW(0).FGColor(valCol)
			if singleLine {
				valSt = valSt.NoWrapText().Truncate()
				estH++
			} else {
				valSt = valSt.WrapMode(m.WrapWord)
				estH += wrappedLines(value, valAvailW)
			}
			return m.HStack(
				m.Text(label, m.NewStyle().W(labelW).Fixed().FGColor(th.FGSecondary).NoWrapText().Truncate()),
				m.Text(value, valSt),
			).Gap(infoGap).Style(m.NewStyle().WPct(100))
		}
		st := active.State
		effModel, _, effProvTitle, effEffort := effectiveChatConfig(active)
		if active.ID != "" || st != nil || effModel != "" {
			visibleMsgs, cmdBlocks := countVisibleEntries(active)
			statusText, statusCol := "Idle", th.FG
			switch {
			case active.Failure != nil:
				statusText, statusCol = "Failed", th.Error
			case len(active.Approvals) > 0:
				statusText, statusCol = "Waiting for approval", th.Warning
			case hasUnansweredQuestions(active.Questions):
				statusText, statusCol = "Waiting for answer", th.Warning
			case active.SignIn != nil:
				statusText, statusCol = "Sign-in required", th.Warning
			case active.Exhausted != nil:
				statusText, statusCol = "Quota reached", th.Warning
			case active.Busy:
				statusText, statusCol = "Busy", th.Primary
				if active.Activity != "" {
					statusText = "Busy · " + active.Activity
				}
			case active.ID == "":
				statusText, statusCol = "New session", th.FGSecondary
			}
			var metaRows []m.Node
			metaRows = append(metaRows, microLabel(th, "Session"))
			estH++
			if st != nil && st.GetDirectory() != "" {
				metaRows = append(metaRows, infoKV("Directory", truncateMiddle(abbreviateHome(st.GetDirectory()), valAvailW), th.FG, true))
			}
			if effModel != "" {
				modelVal := effModel
				if effProvTitle != "" {
					modelVal += " (" + effProvTitle + ")"
				}
				metaRows = append(metaRows, infoKV("Model", modelVal, th.FG, false))
			} else {
				metaRows = append(metaRows, infoKV("Model", "Not selected", th.FGSecondary, true))
			}
			if effEffort != "" {
				metaRows = append(metaRows, infoKV("Effort", effEffort, th.FG, true))
			}
			if prof := cmp.Or(st.GetProfile(), active.ChatInfo.GetProfile()); prof != "" || st != nil {
				metaRows = append(metaRows, infoKV("Profile", cmp.Or(prof, "default"), th.FG, false))
			}
			if active.ID != "" || len(active.Entries) > 0 {
				if visibleMsgs == 0 && len(active.Entries) > 0 {
					contentVal := "Command output"
					if cmdBlocks == 1 {
						contentVal = "1 command"
					} else if cmdBlocks > 1 {
						contentVal = fmt.Sprintf("%d commands", cmdBlocks)
					}
					sessTitle := sessionDisplayTitle(active.Title, active.ID, active, 0)
					if !strings.EqualFold(sessTitle, contentVal) {
						metaRows = append(metaRows, infoKV("Content", contentVal, th.FG, true))
					}
				} else {
					metaRows = append(metaRows, infoKV("Messages", fmt.Sprintf("%d", visibleMsgs), th.FG, true))
				}
			}
			metaRows = append(metaRows, infoKV("Status", statusText, statusCol, false))
			content = append(content, m.VStack(metaRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		}
		if st != nil && (st.GetContextMax() > 0 || active.Rate > 0) {
			var ctxRows []m.Node
			ctxRows = append(ctxRows, microLabel(th, "Context"))
			estH++
			if st.GetContextMax() > 0 {
				frac := float64(st.GetContextUsed()) / float64(st.GetContextMax())
				ctxLine := fmt.Sprintf("%dk / %dk · $%.4f", st.GetContextUsed()/1000, st.GetContextMax()/1000, st.GetCost())
				if st.GetCacheHit() > 0 {
					ctxLine += fmt.Sprintf(" · %d%% cache", st.GetCacheHit())
				}
				ctxRows = append(ctxRows,
					m.Progress(m.ProgressProps{Value: frac, ShowPercent: true, SyncWindow: active.Busy}),
					m.Text(ctxLine, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				)
				estH += 1 + wrappedLines(ctxLine, inspInnerW)
			}
			if active.Rate > 0 {
				ctxRows = append(ctxRows, m.Text(fmt.Sprintf("%.1f tok/s · %.2fs", active.Rate, active.Latency), m.NewStyle().FGColor(th.FGSecondary)))
				estH++
			}
			content = append(content, m.VStack(ctxRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		}
		if promptSize != nil && (promptSize.GetBytes() > 0 || promptSize.GetTools() > 0) {
			var psRows []m.Node
			psRows = append(psRows, microLabel(th, "Prompt"))
			estH++
			estTokens := (promptSize.GetChars() + 3) / 4
			psRows = append(psRows, infoKV("System", fmt.Sprintf("~%s tok (%s)", humanCount(estTokens), humanBytes(promptSize.GetBytes())), th.FG, true))
			if promptSize.GetTools() > 0 {
				psRows = append(psRows, infoKV("Tools", fmt.Sprintf("%d (%s)", promptSize.GetTools(), humanBytes(promptSize.GetToolBytes())), th.FG, true))
			}
			loadedFiles := 0
			for _, cf := range promptSize.GetContextFiles() {
				if cf.GetLoaded() {
					loadedFiles++
				}
			}
			if loadedFiles > 0 {
				fileLbl := fmt.Sprintf("%d files", loadedFiles)
				if loadedFiles == 1 {
					fileLbl = "1 file"
				}
				psRows = append(psRows, infoKV("Context", fileLbl, th.FG, true))
			}
			for ti, tier := range promptSize.GetTiers() {
				if ti >= 3 || tier == nil || tier.GetBytes() == 0 {
					continue
				}
				tierName := cmp.Or(tier.GetName(), tier.GetTier(), "tier")
				psRows = append(psRows, infoKV(capitalizeASCII(tierName), humanBytes(tier.GetBytes()), th.FG, true))
			}
			content = append(content, m.VStack(psRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		}
		if len(content) == 0 {
			emptyNode = m.VStack(
				microLabel(th, "Session"),
				m.Text("No active session yet.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100))
			estH = 1 + wrappedLines("No active session yet.", inspInnerW)
		} else {
			estH += max(0, len(content)-1) * L.GapBlock
		}
	}

	return tabRow, content, emptyNode, estH, hasBodyActions
}

func humanizeWidgetName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	repl := strings.NewReplacer("_", " ", "-", " ")
	words := strings.Fields(repl.Replace(s))
	if len(words) == 0 {
		return s
	}
	acronyms := map[string]string{
		"cpu": "CPU", "gpu": "GPU", "rpc": "RPC", "mcp": "MCP",
		"lsp": "LSP", "api": "API", "url": "URL", "pr": "PR",
	}
	for i, w := range words {
		if acr, ok := acronyms[strings.ToLower(w)]; ok {
			words[i] = acr
			continue
		}
		rs := []rune(w)
		if len(rs) > 0 && unicode.IsLower(rs[0]) {
			rs[0] = unicode.ToUpper(rs[0])
			words[i] = string(rs)
		}
	}
	return strings.Join(words, " ")
}

func roleColor(th m.Theme, role m.ColorRole) m.Color {
	switch role {
	case m.RolePrimary:
		return th.Primary
	case m.RoleWarning:
		return th.Warning
	case m.RoleDanger:
		return th.Error
	case m.RoleSuccess:
		return th.Success
	default:
		return th.FGSecondary
	}
}

type inspTabDef struct {
	id  string
	lbl string
}

// buildInspectorTabs keeps all 5 tabs on a single row inside InspectorW, adding counts only when they fit.
func buildInspectorTabs(availW, tasksN, snapsN, procsN, widsN int) []inspTabDef {
	withCounts := []inspTabDef{
		{id: "info", lbl: "Info"},
		{id: "tasks", lbl: countLabel("Tasks", tasksN)},
		{id: "snaps", lbl: countLabel("Snaps", snapsN)},
		{id: "procs", lbl: countLabel("Procs", procsN)},
		{id: "widgets", lbl: countLabel("Widgets", widsN)},
	}
	if tabsWidth(withCounts, 1) <= availW {
		return withCounts
	}
	compactCounts := []inspTabDef{
		{id: "info", lbl: "Info"},
		{id: "tasks", lbl: countLabel("Tasks", tasksN)},
		{id: "snaps", lbl: countLabel("Snaps", snapsN)},
		{id: "procs", lbl: countLabel("Procs", procsN)},
		{id: "widgets", lbl: countLabel("Wids", widsN)},
	}
	if tabsWidth(compactCounts, 1) <= availW {
		return compactCounts
	}
	plain := []inspTabDef{
		{id: "info", lbl: "Info"},
		{id: "tasks", lbl: "Tasks"},
		{id: "snaps", lbl: "Snaps"},
		{id: "procs", lbl: "Procs"},
		{id: "widgets", lbl: "Widgets"},
	}
	if tabsWidth(plain, 1) <= availW {
		return plain
	}
	return []inspTabDef{
		{id: "info", lbl: "Info"},
		{id: "tasks", lbl: "Tasks"},
		{id: "snaps", lbl: "Snaps"},
		{id: "procs", lbl: "Procs"},
		{id: "widgets", lbl: "Wids"},
	}
}

func countLabel(base string, n int) string {
	if n > 0 {
		return fmt.Sprintf("%s·%d", base, n)
	}
	return base
}

func tabsWidth(tabs []inspTabDef, gap int) int {
	total := 0
	for i, t := range tabs {
		if i > 0 {
			total += gap
		}
		total += m.StringWidth(t.lbl)
	}
	return total
}

// resolveCompletionStartByte validates and clamps the active completion token start byte inside draft.
func resolveCompletionStartByte(draft, kind string, from int) int {
	if kind == "slash" {
		return max(0, min(runeOffsetToByte(draft, from), len(draft)))
	}
	if curKind, _, tokStart := detectCompletionQuery(draft); curKind == "ref" {
		return max(0, min(tokStart, len(draft)))
	}
	return max(0, min(from, len(draft)))
}

// completionHighlightQuery returns the active query token to highlight inside autocomplete labels.
func completionHighlightQuery(draft, kind string, from int) string {
	startByte := resolveCompletionStartByte(draft, kind, from)
	tok := strings.TrimSpace(draft[startByte:])
	if kind == "slash" {
		tok = strings.TrimPrefix(tok, "/")
	} else if kind == "ref" {
		tok = strings.TrimPrefix(tok, "@")
	}
	return tok
}

// matchLabelRunes marks the rune indices in label matching query, preferring a contiguous
// case-insensitive substring match and optionally falling back to fuzzy subsequence positions.
func matchLabelRunes(labelRunes []rune, query string, allowFuzzy bool) []bool {
	if len(labelRunes) == 0 || query == "" {
		return nil
	}
	qRunes := []rune(strings.ToLower(query))
	qn := len(qRunes)
	if qn > 0 && qn <= len(labelRunes) {
		for i := 0; i <= len(labelRunes)-qn; i++ {
			ok := true
			for j := 0; j < qn; j++ {
				if unicode.ToLower(labelRunes[i+j]) != qRunes[j] {
					ok = false
					break
				}
			}
			if ok {
				matched := make([]bool, len(labelRunes))
				for j := 0; j < qn; j++ {
					matched[i+j] = true
				}
				return matched
			}
		}
	}
	if !allowFuzzy {
		return nil
	}
	if _, positions, ok := m.FuzzyMatch(query, string(labelRunes)); ok && len(positions) > 0 {
		matched := make([]bool, len(labelRunes))
		anyMatched := false
		for _, pos := range positions {
			if pos >= 0 && pos < len(labelRunes) {
				matched[pos] = true
				anyMatched = true
			}
		}
		if anyMatched {
			return matched
		}
	}
	return nil
}

// renderModelLabel renders a model picker row name with matched filter runes highlighted.
func renderModelLabel(model, query string, allowFuzzy, selected, rowFocused bool, th m.Theme) m.Node {
	baseSt := m.NewStyle().Grow(1).MinW(0).NoWrapText().Truncate()
	modelRunes := []rune(model)
	matched := matchLabelRunes(modelRunes, query, allowFuzzy)
	if len(matched) == 0 {
		st := baseSt.FGColor(th.FG)
		if selected && rowFocused {
			st = st.FGColor(th.FGHighlightStrong).Bold()
		} else if selected {
			st = st.FGColor(th.FGHighlight)
		}
		return m.Text(model, st)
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
	for i := 1; i <= len(modelRunes); i++ {
		if i == len(modelRunes) || matched[i] != matched[runStart] {
			st := restSt
			if matched[runStart] {
				st = matchSt
			}
			spans = append(spans, m.S(string(modelRunes[runStart:i]), st))
			runStart = i
		}
	}
	return m.RichText(m.Props{Style: baseSt}, spans...)
}

// renderModelProvider renders a model picker provider label with matched filter runes highlighted.
func renderModelProvider(provider, query string, allowFuzzy bool, maxW int, selected, rowFocused bool, th m.Theme) m.Node {
	baseFG := th.FGSecondary
	if selected && rowFocused {
		baseFG = th.FGHighlight
	} else if selected {
		baseFG = th.FGSecondaryHover
	}
	baseSt := m.NewStyle().MaxW(maxW).Fixed().AlignText(m.TextRight).NoWrapText().Truncate()
	provRunes := []rune(provider)
	matched := matchLabelRunes(provRunes, query, allowFuzzy)
	if len(matched) == 0 {
		return m.Text(provider, baseSt.FGColor(baseFG))
	}
	restSt := m.NewStyle().FGColor(baseFG)
	matchSt := m.NewStyle().FGColor(matchHighlightFG(th, selected)).Bold().Underline()
	spans := make([]m.Span, 0, 4)
	runStart := 0
	for i := 1; i <= len(provRunes); i++ {
		if i == len(provRunes) || matched[i] != matched[runStart] {
			st := restSt
			if matched[runStart] {
				st = matchSt
			}
			spans = append(spans, m.S(string(provRunes[runStart:i]), st))
			runStart = i
		}
	}
	return m.RichText(m.Props{Style: baseSt}, spans...)
}

// pickFitHint selects the first hint candidate that fits inside budget, falling back to the shortest candidate.
func pickFitHint(budget int, cands ...string) string {
	if len(cands) == 0 {
		return ""
	}
	for _, cand := range cands {
		if m.StringWidth(cand) <= budget {
			return cand
		}
	}
	return cands[len(cands)-1]
}

// acMatchQuery strips a leading reference type prefix (such as "file:") when text omits that prefix.
func acMatchQuery(text, query, kind string) string {
	if kind == "ref" {
		if colon := strings.IndexByte(query, ':'); colon >= 0 {
			prefix := query[:colon+1]
			if !strings.Contains(strings.ToLower(text), strings.ToLower(prefix)) {
				return query[colon+1:]
			}
		}
	}
	return query
}

// renderAcLabel renders an autocomplete item label with matched query spans highlighted in RichText.
func renderAcLabel(label, query, kind string, labelW int, insertable, allowFuzzy, selected bool, th m.Theme) m.Node {
	boxSt := m.NewStyle().W(labelW).Fixed().NoWrapText().Truncate()
	query = acMatchQuery(label, query, kind)
	labelRunes := []rune(label)
	matched := matchLabelRunes(labelRunes, query, allowFuzzy)
	if len(matched) == 0 {
		st := boxSt.FGColor(th.FG)
		if query == "" {
			st = boxSt.FGColor(th.Primary).Bold()
		}
		if !insertable {
			st = boxSt.FGColor(th.FGSecondary)
		}
		if selected {
			st = boxSt.FGColor(th.FGHighlightStrong).Bold()
		}
		return m.Text(label, st)
	}
	restSt := m.NewStyle().FGColor(th.FG)
	if !insertable && !selected {
		restSt = m.NewStyle().FGColor(th.FGSecondary)
	}
	matchSt := m.NewStyle().FGColor(matchHighlightFG(th, selected)).Bold().Underline()
	if selected {
		restSt = m.NewStyle().FGColor(th.FGHighlightStrong).Bold()
	}
	spans := make([]m.Span, 0, 4)
	runStart := 0
	for i := 1; i <= len(labelRunes); i++ {
		if i == len(labelRunes) || matched[i] != matched[runStart] {
			st := restSt
			if matched[runStart] {
				st = matchSt
			}
			spans = append(spans, m.S(string(labelRunes[runStart:i]), st))
			runStart = i
		}
	}
	return m.RichText(m.Props{Style: boxSt}, spans...)
}

// renderAcDetail renders an autocomplete item detail column, highlighting matched query spans
// for '@' references so users can see why a path matched.
func renderAcDetail(detail, query, kind string, allowFuzzy, selected bool, th m.Theme) m.Node {
	baseFG := th.FGSecondary
	if selected {
		baseFG = th.FGHighlight
	}
	boxSt := m.NewStyle().Grow(1).MinW(0).NoWrapText().Truncate()
	if kind != "ref" || detail == "" || query == "" {
		return m.Text(detail, boxSt.FGColor(baseFG))
	}
	query = acMatchQuery(detail, query, kind)
	detailRunes := []rune(detail)
	matched := matchLabelRunes(detailRunes, query, allowFuzzy)
	if len(matched) == 0 {
		return m.Text(detail, boxSt.FGColor(baseFG))
	}
	restSt := m.NewStyle().FGColor(baseFG)
	matchSt := m.NewStyle().FGColor(matchHighlightFG(th, selected)).Bold().Underline()
	spans := make([]m.Span, 0, 4)
	runStart := 0
	for i := 1; i <= len(detailRunes); i++ {
		if i == len(detailRunes) || matched[i] != matched[runStart] {
			st := restSt
			if matched[runStart] {
				st = matchSt
			}
			spans = append(spans, m.S(string(detailRunes[runStart:i]), st))
			runStart = i
		}
	}
	return m.RichText(m.Props{Style: boxSt}, spans...)
}

func detectCompletionQuery(draft string) (kind, query string, tokStart int) {
	if draft == "" {
		return "", "", 0
	}
	if strings.HasPrefix(draft, "/") && !strings.ContainsRune(draft, '\n') {
		return "slash", draft, 0
	}
	lastCh := draft[len(draft)-1]
	if lastCh == ' ' || lastCh == '\t' || lastCh == '\n' {
		return "", "", 0
	}
	ws := strings.LastIndexAny(draft, " \t\n")
	start := ws + 1
	tok := draft[start:]
	if strings.HasPrefix(tok, "@") {
		return "ref", tok, start
	}
	return "", "", 0
}

func runeOffsetToByte(s string, runeOff int) int {
	if runeOff <= 0 {
		return 0
	}
	r := 0
	for i := range s {
		if r == runeOff {
			return i
		}
		r++
	}
	return len(s)
}

func clampRuneStart(s string, off int) int {
	if off < 0 {
		return 0
	}
	if off > len(s) {
		return len(s)
	}
	for off > 0 && off < len(s) && !utf8.RuneStart(s[off]) {
		off--
	}
	return off
}

func computeCompletedText(draft, kind string, from int, insert string) string {
	b := resolveCompletionStartByte(draft, kind, from)
	return draft[:b] + insert
}

func lookupSlashCommandMeta(line string, metaMap map[string]slashCmdMeta) slashCmdMeta {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return slashCmdMeta{}
	}
	if strings.ContainsAny(trimmed, " \t\n") {
		return slashCmdMeta{}
	}
	name := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	return metaMap[name]
}

func isExactNoArgSlashCommand(line string, metaMap map[string]slashCmdMeta) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\n") {
		return false
	}
	name := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	meta, ok := metaMap[name]
	return ok && !meta.needsArg
}

func canFastSubmitSlash(draft string, ac acResult, clampedAcIdx int, metaMap map[string]slashCmdMeta) bool {
	if isExactNoArgSlashCommand(draft, metaMap) {
		return true
	}
	trimmed := strings.TrimSpace(draft)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsRune(trimmed, '\n') {
		return false
	}
	sp := strings.IndexAny(trimmed, " \t")
	if sp < 0 {
		return false
	}
	firstToken := trimmed[:sp]
	firstName := strings.ToLower(strings.TrimPrefix(firstToken, "/"))
	if !metaMap[firstName].takesArg {
		return true
	}
	if clampedAcIdx < 0 && ac.kind == "slash" {
		forPfx := strings.TrimLeft(ac.forPrefix, " \t")
		if len(forPfx) > len(firstToken) && strings.EqualFold(forPfx[:len(firstToken)], firstToken) && (forPfx[len(firstToken)] == ' ' || forPfx[len(firstToken)] == '\t') {
			return true
		}
	}
	return false
}

func firstSelectableAcIdx(items []acItem) int {
	for i, it := range items {
		if it.Insert != "" {
			return i
		}
	}
	return -1
}

func nextSelectableAcIdx(items []acItem, cur, dir int) int {
	if len(items) == 0 || dir == 0 {
		return -1
	}
	if cur < 0 || cur >= len(items) {
		if dir > 0 {
			return firstSelectableAcIdx(items)
		}
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].Insert != "" {
				return i
			}
		}
		return -1
	}
	for i := cur + dir; i >= 0 && i < len(items); i += dir {
		if items[i].Insert != "" {
			return i
		}
	}
	return cur
}

func pageSelectableAcIdx(items []acItem, cur, delta int) int {
	if len(items) == 0 || delta == 0 {
		return -1
	}
	if cur < 0 || cur >= len(items) {
		return firstSelectableAcIdx(items)
	}
	target := max(0, min(len(items)-1, cur+delta))
	if items[target].Insert != "" {
		return target
	}
	dir := 1
	if delta < 0 {
		dir = -1
	}
	for i := target; i >= 0 && i < len(items); i += dir {
		if items[i].Insert != "" {
			return i
		}
	}
	for i := target; i >= 0 && i < len(items); i -= dir {
		if items[i].Insert != "" {
			return i
		}
	}
	return cur
}

func cleanSearchSnippet(raw string) string {
	s := state.CleanText(raw)
	s = strings.ReplaceAll(s, ">>>", "")
	s = strings.ReplaceAll(s, "<<<", "")
	return oneLine(s, 80)
}

func widgetSpanColor(role protocolv1.Role, th m.Theme) m.Color {
	switch role {
	case protocolv1.Role_ROLE_PRIMARY:
		return th.Primary
	case protocolv1.Role_ROLE_ACCENT, protocolv1.Role_ROLE_LABEL:
		return th.FGHighlight
	case protocolv1.Role_ROLE_MUTED:
		return th.FGSecondary
	case protocolv1.Role_ROLE_OK:
		return th.Success
	case protocolv1.Role_ROLE_ERROR:
		return th.Error
	case protocolv1.Role_ROLE_WARN:
		return th.Warning
	default:
		return th.FG
	}
}

func matrixKeyToWidgetKey(ev *m.KeyEvent) *protocolv1.Key {
	if ev == nil {
		return nil
	}
	k := &protocolv1.Key{
		Ctrl:  ev.Mod.Has(m.ModCtrl),
		Alt:   ev.Mod.Has(m.ModAlt),
		Shift: ev.Mod.Has(m.ModShift),
	}
	switch ev.Key {
	case m.KeyEnter:
		k.Name = "enter"
	case m.KeyEscape:
		k.Name = "esc"
	case m.KeyTab:
		k.Name = "tab"
	case m.KeyBackspace:
		k.Name = "backspace"
	case m.KeyDelete:
		k.Name = "delete"
	case m.KeyInsert:
		k.Name = "insert"
	case m.KeySpace:
		k.Name = "space"
		if !k.Ctrl && !k.Alt {
			k.Text = " "
		}
	case m.KeyUp:
		k.Name = "up"
	case m.KeyDown:
		k.Name = "down"
	case m.KeyLeft:
		k.Name = "left"
	case m.KeyRight:
		k.Name = "right"
	case m.KeyHome:
		k.Name = "home"
	case m.KeyEnd:
		k.Name = "end"
	case m.KeyPageUp:
		k.Name = "pgup"
	case m.KeyPageDown:
		k.Name = "pgdn"
	case m.KeyRune:
		if ev.Rune == 0 {
			return nil
		}
		if unicode.IsUpper(ev.Rune) {
			k.Shift = true
			k.Name = string(unicode.ToLower(ev.Rune))
		} else {
			k.Name = string(ev.Rune)
		}
		if !k.Ctrl && !k.Alt {
			k.Text = string(ev.Rune)
		}
	default:
		if ev.Key >= m.KeyF1 && ev.Key <= m.KeyF24 {
			k.Name = fmt.Sprintf("f%d", int(ev.Key-m.KeyF1)+1)
		} else {
			return nil
		}
	}
	return k
}

// extractWidgetKeyActions parses concise bracketed key hints (such as "[r] Refresh" or "[space]")
// from rendered widget lines so mouse and keyboard users can trigger them via flat buttons.
func extractWidgetKeyActions(view *protocolv1.WidgetView) []widgetKeyAction {
	if view == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []widgetKeyAction
	for _, ln := range view.GetLines() {
		var b strings.Builder
		for _, sp := range ln.GetSpans() {
			b.WriteString(sp.GetText())
		}
		text := state.CleanText(b.String())
		for i := 0; i < len(text) && len(out) < 6; i++ {
			if text[i] != '[' {
				continue
			}
			end := strings.IndexByte(text[i+1:], ']')
			if end <= 0 || end > 10 {
				continue
			}
			raw := strings.TrimSpace(text[i+1 : i+1+end])
			pk := parseWidgetKeyToken(raw)
			if pk == nil {
				continue
			}
			kID := pk.GetName()
			if seen[kID] {
				i += end + 1
				continue
			}
			seen[kID] = true
			label := raw
			rest := strings.TrimSpace(text[i+1+end+1:])
			if rest != "" {
				word := rest
				if sp := strings.IndexAny(rest, " \t·|,"); sp > 0 {
					word = rest[:sp]
				}
				word = strings.Trim(word, ":;-")
				if len(word) >= 2 && len(word) <= 14 && !strings.HasPrefix(word, "[") {
					label = raw + " " + word
				}
			}
			out = append(out, widgetKeyAction{Label: label, Key: pk})
			i += end + 1
		}
	}
	return out
}

func parseWidgetKeyToken(tok string) *protocolv1.Key {
	low := strings.ToLower(strings.TrimSpace(tok))
	switch low {
	case "enter", "return":
		return &protocolv1.Key{Name: "enter"}
	case "space":
		return &protocolv1.Key{Name: "space", Text: " "}
	case "esc", "escape":
		return &protocolv1.Key{Name: "esc"}
	case "tab":
		return &protocolv1.Key{Name: "tab"}
	case "up", "↑":
		return &protocolv1.Key{Name: "up"}
	case "down", "↓":
		return &protocolv1.Key{Name: "down"}
	case "left", "←":
		return &protocolv1.Key{Name: "left"}
	case "right", "→":
		return &protocolv1.Key{Name: "right"}
	}
	rs := []rune(tok)
	if len(rs) == 1 && (unicode.IsLetter(rs[0]) || unicode.IsDigit(rs[0]) || strings.ContainsRune("+-/?", rs[0])) {
		r := rs[0]
		return &protocolv1.Key{
			Name:  string(unicode.ToLower(r)),
			Text:  string(r),
			Shift: unicode.IsUpper(r),
		}
	}
	return nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func humanCount(n int64) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d", n)
}

func capitalizeASCII(s string) string {
	if s == "" {
		return ""
	}
	if s[0] >= 'a' && s[0] <= 'z' {
		return string(s[0]-('a'-'A')) + s[1:]
	}
	return s
}

func shortAge(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return t.Format("Jan 2")
	}
}

func oneLine(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxChars > 1 && utf8.RuneCountInString(s) > maxChars {
		rs := []rune(s)
		return string(rs[:maxChars-1]) + "…"
	}
	return s
}

func clipText(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n… (truncated)"
}

func humanChars(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk chars", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d chars", n)
}

func untitledIndexInSessions(sessions []state.SessionSummary, id string) int {
	total := 0
	idx := 0
	for _, s := range sessions {
		if isUntitledSession(s.Title) {
			total++
			if s.ID == id {
				idx = total
			}
		}
	}
	if total > 1 {
		return idx
	}
	return 0
}

func isUntitledSession(title string) bool {
	t := strings.TrimSpace(title)
	return t == "" || t == "Untitled" || t == "Untitled session" || t == "Empty session" || t == "Active session"
}

func countVisibleEntries(active state.SessionView) (msgs, cmds int) {
	for _, entry := range active.Entries {
		if entry.Answered {
			continue
		}
		if strings.TrimSpace(entry.Notice) != "" || entry.Posted != nil {
			cmds++
			continue
		}
		msg := entry.Message
		if msg == nil || msg.GetRemoved() || msg.GetModelOnly() || msg.GetDisplay() == "hidden" {
			continue
		}
		switch msg.GetRole() {
		case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			msgs++
		default:
			if strings.TrimSpace(cmp.Or(msg.GetShown(), msg.GetText())) != "" {
				cmds++
			}
		}
	}
	return msgs, cmds
}

func sessionDisplayTitle(title, id string, active state.SessionView, untitledIndex int) string {
	if !isUntitledSession(title) {
		if clean := oneLine(state.CleanText(title), 0); clean != "" {
			return clean
		}
	}
	if id != "" && id == active.ID && len(active.Entries) > 0 {
		if msgs, _ := countVisibleEntries(active); msgs == 0 {
			return "Command output"
		}
	}
	if untitledIndex > 0 {
		return fmt.Sprintf("Session %d", untitledIndex)
	}
	return "New conversation"
}

func formatSessionTitle(s state.SessionSummary, active state.SessionView, untitledIndex int) string {
	return sessionDisplayTitle(s.Title, s.ID, active, untitledIndex)
}

func formatSessionMeta(s state.SessionSummary, active state.SessionView) string {
	if s.Messages == 0 && s.ID == active.ID && len(active.Entries) > 0 {
		_, cmds := countVisibleEntries(active)
		if cmds == 1 {
			return "1 command"
		}
		if cmds > 1 {
			return fmt.Sprintf("%d commands", cmds)
		}
		return "Command output"
	}
	switch s.Messages {
	case 0:
		return "No messages"
	case 1:
		return "1 msg"
	default:
		return fmt.Sprintf("%d msgs", s.Messages)
	}
}

func activeRawTitle(active state.SessionView, sessions []state.SessionSummary) string {
	if !isUntitledSession(active.Title) {
		return strings.TrimSpace(active.Title)
	}
	if active.ID != "" {
		for _, s := range sessions {
			if s.ID == active.ID && !isUntitledSession(s.Title) {
				return strings.TrimSpace(s.Title)
			}
		}
	}
	return active.Title
}

func formatHeaderTitle(active state.SessionView, fallbackTitle string, untitledIndex int) string {
	title := active.Title
	if isUntitledSession(title) && !isUntitledSession(fallbackTitle) {
		title = fallbackTitle
	}
	return sessionDisplayTitle(title, active.ID, active, untitledIndex)
}

func abbreviateHome(dir string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return dir
	}
	home = strings.TrimRight(home, "/")
	if dir == home {
		return "~"
	}
	if strings.HasPrefix(dir, home+"/") {
		return "~" + dir[len(home):]
	}
	return dir
}

func truncateMiddle(s string, maxW int) string {
	if maxW <= 0 || m.StringWidth(s) <= maxW {
		return s
	}
	if maxW <= 4 {
		return m.Truncate(s, maxW, "…")
	}
	rs := []rune(s)
	head := 2
	if strings.HasPrefix(s, "~/") {
		head = 2
	} else if strings.HasPrefix(s, "/") {
		head = max(2, maxW/3)
	} else {
		head = max(1, (maxW-1)/2)
	}
	tailBudget := maxW - head - 1
	if tailBudget < 1 {
		return m.Truncate(s, maxW, "…")
	}
	tailStart := len(rs)
	tailW := 0
	for tailStart > head {
		rw := m.StringWidth(string(rs[tailStart-1]))
		if tailW+rw > tailBudget {
			break
		}
		tailW += rw
		tailStart--
	}
	if tailStart <= head {
		return s
	}
	return string(rs[:head]) + "…" + string(rs[tailStart:])
}

const helpTwoColMinW = 84

func helpCmdLabelWidth(title, sub string) int {
	w := m.StringWidth(title)
	if sub != "" {
		w += 1 + m.StringWidth(sub)
	}
	return w
}

func helpCmdColWidth(vpInnerW, measuredMax int) int {
	if vpInnerW < helpTwoColMinW {
		return vpInnerW
	}
	maxW := max(18, min(28, vpInnerW*26/100))
	if measuredMax <= 0 {
		return maxW
	}
	return max(18, min(maxW, measuredMax))
}

func helpCmdDescW(vpInnerW, measuredMax int, L Layout) int {
	if vpInnerW < helpTwoColMinW {
		return max(12, vpInnerW-L.GapCol)
	}
	cmdColW := helpCmdColWidth(vpInnerW, measuredMax)
	return max(16, vpInnerW-cmdColW-L.GapCol)
}

func helpCmdBottomGap(it chatItem, vpInnerW int, L Layout) int {
	if !it.NoBottomGap {
		return L.GapBlock
	}
	if vpInnerW < helpTwoColMinW {
		return 1
	}
	if len(it.HelpGroup) > 0 {
		for _, entry := range it.HelpGroup {
			probe := chatItem{
				Title:       entry.Title,
				Sub:         entry.Sub,
				Text:        entry.Text,
				HelpMaxCmdW: it.HelpMaxCmdW,
			}
			if helpCmdBlockHeight(probe, vpInnerW, L) >= 2 {
				return 1
			}
		}
		return 0
	}
	if helpCmdBlockHeight(it, vpInnerW, L) >= 2 {
		return 1
	}
	return 0
}

func helpCmdBlockHeight(it chatItem, vpInnerW int, L Layout) int {
	_, plainDesc := parseInlineCodeSpans(it.Text)
	if vpInnerW < helpTwoColMinW {
		cmdH := 1
		if it.Sub != "" {
			if m.StringWidth(it.Title)+1+m.StringWidth(it.Sub) > vpInnerW {
				cmdH = 1 + wrappedLines(it.Sub, max(8, vpInnerW-L.GapCol))
			}
		}
		if plainDesc == "" {
			return cmdH
		}
		return cmdH + wrappedLines(plainDesc, helpCmdDescW(vpInnerW, it.HelpMaxCmdW, L))
	}
	cmdColW := helpCmdColWidth(vpInnerW, it.HelpMaxCmdW)
	cmdH := 1
	if it.Sub != "" && m.StringWidth(it.Title)+1+m.StringWidth(it.Sub) > cmdColW {
		cmdH = 1 + wrappedLines(it.Sub, max(8, cmdColW-L.GapCol))
	}
	return max(cmdH, wrappedLines(plainDesc, helpCmdDescW(vpInnerW, it.HelpMaxCmdW, L)))
}

type inlineCodeRun struct {
	text string
	code bool
}

// parseInlineCodeSpans splits s into plain and inline code runs, stripping matched backticks.
// Unmatched backticks are preserved verbatim so partial text never loses characters.
func parseInlineCodeSpans(s string) ([]inlineCodeRun, string) {
	if !strings.ContainsRune(s, '`') {
		return nil, s
	}
	var runs []inlineCodeRun
	var plain strings.Builder
	plain.Grow(len(s))
	hasCode := false
	pos := 0
	for pos < len(s) {
		open := strings.IndexByte(s[pos:], '`')
		if open < 0 {
			tail := s[pos:]
			runs = append(runs, inlineCodeRun{text: tail})
			plain.WriteString(tail)
			break
		}
		open += pos
		closeIdx := strings.IndexByte(s[open+1:], '`')
		if closeIdx < 0 {
			tail := s[pos:]
			runs = append(runs, inlineCodeRun{text: tail})
			plain.WriteString(tail)
			break
		}
		closeIdx += open + 1
		if closeIdx == open+1 {
			seg := s[pos : closeIdx+1]
			runs = append(runs, inlineCodeRun{text: seg})
			plain.WriteString(seg)
			pos = closeIdx + 1
			continue
		}
		if open > pos {
			seg := s[pos:open]
			runs = append(runs, inlineCodeRun{text: seg})
			plain.WriteString(seg)
		}
		codeText := s[open+1 : closeIdx]
		runs = append(runs, inlineCodeRun{text: codeText, code: true})
		plain.WriteString(codeText)
		hasCode = true
		pos = closeIdx + 1
	}
	if !hasCode {
		return nil, s
	}
	return runs, plain.String()
}

func renderHelpDescText(text string, baseSt m.Style, th m.Theme) m.Node {
	runs, _ := parseInlineCodeSpans(text)
	if len(runs) == 0 {
		return m.Text(text, baseSt.FGColor(th.FG).WrapMode(m.WrapWord))
	}
	plainSt := m.NewStyle().FGColor(th.FG)
	codeSt := m.NewStyle().FGColor(th.FGHighlight)
	spans := make([]m.Span, 0, len(runs))
	for _, r := range runs {
		if r.code {
			spans = append(spans, m.S(r.text, codeSt))
		} else {
			spans = append(spans, m.S(r.text, plainSt))
		}
	}
	return m.RichText(m.Props{Style: baseSt.FGColor(th.FG).WrapMode(m.WrapWord)}, spans...)
}

func cleanHelpCmdArg(arg string) string {
	trimmed := strings.TrimSpace(arg)
	if strings.EqualFold(trimmed, "[instruction]") {
		return ""
	}
	return trimmed
}

func renderHelpCmdHeader(it chatItem, colW int, L Layout, th m.Theme, fixedCol bool) m.Node {
	baseSt := m.NewStyle().WPct(100)
	if fixedCol {
		baseSt = m.NewStyle().W(colW).Fixed().Clip()
	}
	if it.Sub == "" {
		return m.Text(it.Title, baseSt.FGColor(th.Primary).NoWrapText().Truncate())
	}
	if m.StringWidth(it.Title)+1+m.StringWidth(it.Sub) <= colW {
		return m.RichText(
			m.Props{Style: baseSt.NoWrapText().Truncate()},
			m.S(it.Title, m.NewStyle().FGColor(th.Primary)),
			m.S(" "+it.Sub, m.NewStyle().FGColor(th.FGSecondary)),
		)
	}
	return m.VStack(
		m.Text(it.Title, m.NewStyle().WPct(100).FGColor(th.Primary).NoWrapText().Truncate()),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, L.GapCol)},
			m.Text(it.Sub, m.NewStyle().WPct(100).FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		),
	).Gap(0).Style(baseSt)
}

func renderHelpCmdRow(it chatItem, vpInnerW int, L Layout, th m.Theme) m.Node {
	if vpInnerW < helpTwoColMinW {
		cmdLine := renderHelpCmdHeader(it, vpInnerW, L, th, false)
		if it.Text == "" {
			return cmdLine
		}
		return m.VStack(
			cmdLine,
			m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, L.GapCol)},
				renderHelpDescText(it.Text, m.NewStyle(), th),
			),
		).Gap(0).Style(m.NewStyle().WPct(100))
	}
	cmdColW := helpCmdColWidth(vpInnerW, it.HelpMaxCmdW)
	return m.HStack(
		renderHelpCmdHeader(it, cmdColW, L, th, true),
		renderHelpDescText(it.Text, m.NewStyle().Grow(1).MinW(0), th),
	).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignStart))
}

func parseHelpCmdLine(line string) (cmd, arg, desc string, ok bool) {
	s := strings.TrimSpace(line)
	for _, bullet := range []string{"- ", "* ", "\u2022 "} {
		if strings.HasPrefix(s, bullet) {
			s = strings.TrimSpace(s[len(bullet):])
			break
		}
	}
	if s == strings.TrimSpace(line) {
		return "", "", "", false
	}
	if strings.HasPrefix(s, "`") {
		end := strings.IndexByte(s[1:], '`')
		if end <= 0 {
			return "", "", "", false
		}
		inside := strings.TrimSpace(s[1 : 1+end])
		rest := strings.TrimSpace(s[1+end+1:])
		if !strings.HasPrefix(inside, "/") {
			return "", "", "", false
		}
		if sp := strings.IndexAny(inside, " \t"); sp > 0 {
			cmd = inside[:sp]
			arg = strings.TrimSpace(inside[sp+1:])
		} else {
			cmd = inside
		}
		if len(cmd) <= 1 || strings.ContainsRune(cmd[1:], '/') {
			return "", "", "", false
		}
		return cmd, cleanHelpCmdArg(arg), trimHelpDescSep(rest), true
	}
	if !strings.HasPrefix(s, "/") {
		return "", "", "", false
	}
	sp := strings.IndexAny(s, " \t")
	if sp < 0 {
		cmd = s
		if len(cmd) <= 1 || strings.ContainsRune(cmd[1:], '/') {
			return "", "", "", false
		}
		return cmd, "", "", true
	}
	cmd = s[:sp]
	if len(cmd) <= 1 || strings.ContainsRune(cmd[1:], '/') {
		return "", "", "", false
	}
	rest := strings.TrimSpace(s[sp+1:])
	var args []string
	for len(rest) > 0 && (rest[0] == '[' || rest[0] == '<') {
		closeCh := byte(']')
		if rest[0] == '<' {
			closeCh = '>'
		}
		closeIdx := strings.IndexByte(rest, closeCh)
		if closeIdx <= 0 {
			break
		}
		args = append(args, rest[:closeIdx+1])
		rest = strings.TrimSpace(rest[closeIdx+1:])
	}
	return cmd, cleanHelpCmdArg(strings.Join(args, " ")), trimHelpDescSep(rest), true
}

func trimHelpDescSep(s string) string {
	s = strings.TrimSpace(s)
	for _, sep := range []string{"\u2014 ", "\u2013 ", "- ", ": "} {
		if strings.HasPrefix(s, sep) {
			return strings.TrimSpace(s[len(sep):])
		}
	}
	return s
}

func splitNoticeItems(keyPrefix, txt string) []chatItem {
	norm := strings.ReplaceAll(txt, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	cmdCount := 0
	for _, ln := range lines {
		if _, _, _, ok := parseHelpCmdLine(ln); ok {
			cmdCount++
		}
	}
	if cmdCount == 0 {
		isMD := looksLikeMarkdown(txt)
		chunks := splitMarkdownChunks(txt)
		out := make([]chatItem, 0, len(chunks))
		for ci, ch := range chunks {
			out = append(out, chatItem{
				Key:         fmt.Sprintf("%s-%d", keyPrefix, ci),
				Kind:        itemNotice,
				Text:        ch.Text,
				IsMarkdown:  isMD,
				NoBottomGap: ch.NoBottomGap,
			})
		}
		return out
	}

	var out []chatItem
	var mdBuf []string
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	seq := 0
	flushMD := func() {
		if len(mdBuf) == 0 {
			return
		}
		block := strings.Join(mdBuf, "\n")
		mdBuf = nil
		isMD := looksLikeMarkdown(block)
		for _, ch := range splitMarkdownChunks(block) {
			out = append(out, chatItem{
				Key:         fmt.Sprintf("%s-%d", keyPrefix, seq),
				Kind:        itemNotice,
				Text:        ch.Text,
				IsMarkdown:  isMD,
				NoBottomGap: ch.NoBottomGap,
			})
			seq++
		}
	}

	for _, ln := range lines {
		trim := strings.TrimLeft(ln, " ")
		if len(trim) >= 3 && (trim[0] == '`' || trim[0] == '~') {
			ch := trim[0]
			run := 0
			for run < len(trim) && trim[run] == ch {
				run++
			}
			if run >= 3 {
				if !inFence {
					inFence = true
					fenceChar = ch
					fenceLen = run
				} else if ch == fenceChar && run >= fenceLen {
					inFence = false
					fenceChar = 0
					fenceLen = 0
				}
				mdBuf = append(mdBuf, ln)
				continue
			}
		}
		if inFence {
			mdBuf = append(mdBuf, ln)
			continue
		}
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" {
			flushMD()
			continue
		}
		if heading, ok := parseHelpHeading(trimmed); ok {
			flushMD()
			out = append(out, chatItem{
				Key:         fmt.Sprintf("%s-h-%d", keyPrefix, seq),
				Kind:        itemHelpHeading,
				Title:       heading,
				HasDivider:  len(out) > 0,
				NoBottomGap: true,
			})
			seq++
			continue
		}
		if cmd, arg, desc, ok := parseHelpCmdLine(ln); ok {
			flushMD()
			out = append(out, chatItem{
				Key:         fmt.Sprintf("%s-c-%d", keyPrefix, seq),
				Kind:        itemHelpCmd,
				Title:       cmd,
				Sub:         arg,
				Text:        desc,
				NoBottomGap: true,
			})
			seq++
			continue
		}
		if len(mdBuf) == 0 && len(out) > 0 && out[len(out)-1].Kind == itemHelpCmd && (strings.HasPrefix(ln, "  ") || strings.HasPrefix(ln, "\t")) {
			if out[len(out)-1].Text != "" {
				out[len(out)-1].Text += " " + trimmed
			} else {
				out[len(out)-1].Text = trimmed
			}
			continue
		}
		mdBuf = append(mdBuf, ln)
	}
	flushMD()

	maxHelpCmdW := 0
	for i := range out {
		if out[i].Kind == itemHelpCmd {
			if w := helpCmdLabelWidth(out[i].Title, out[i].Sub); w > maxHelpCmdW {
				maxHelpCmdW = w
			}
		}
		if out[i].Kind == itemHelpCmd && i+1 < len(out) && out[i+1].Kind != itemHelpCmd {
			out[i].NoBottomGap = false
		}
		if out[i].Kind == itemHelpHeading && i+1 < len(out) && out[i+1].Kind != itemHelpCmd {
			out[i].NoBottomGap = false
		}
	}
	for i := 0; i < len(out); {
		if out[i].Kind != itemHelpCmd {
			i++
			continue
		}
		j := i
		for j < len(out) && out[j].Kind == itemHelpCmd {
			j++
		}
		grp := make([]helpCmdEntry, 0, j-i)
		for k := i; k < j; k++ {
			grp = append(grp, helpCmdEntry{
				Title: out[k].Title,
				Sub:   out[k].Sub,
				Text:  out[k].Text,
			})
		}
		for k := i; k < j; k++ {
			out[k].HelpMaxCmdW = maxHelpCmdW
			out[k].HelpGroup = grp
		}
		i = j
	}
	return out
}

func parseHelpHeading(trimmed string) (string, bool) {
	if strings.HasPrefix(trimmed, "#") {
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		if hashes >= 1 && hashes <= 6 && hashes < len(trimmed) && trimmed[hashes] == ' ' {
			return strings.TrimSpace(trimmed[hashes+1:]), true
		}
	}
	if len(trimmed) > 4 && strings.HasPrefix(trimmed, "**") && strings.HasSuffix(trimmed, "**") && !strings.Contains(trimmed[2:len(trimmed)-2], "**") {
		return strings.TrimSpace(trimmed[2 : len(trimmed)-2]), true
	}
	return "", false
}

func looksLikeMarkdown(s string) bool {
	if strings.Contains(s, "\n") {
		return true
	}
	trimmed := strings.TrimSpace(s)
	for _, pfx := range []string{"# ", "- ", "* ", "> "} {
		if strings.HasPrefix(trimmed, pfx) {
			return true
		}
	}
	for _, tok := range []string{"**", "__", "`", "| ", "](", "```", "~~~"} {
		if strings.Contains(s, tok) {
			return true
		}
	}
	return false
}

// splitMarkdownChunks splits long Markdown text into bounded virtualized chunks
// without breaking fenced code blocks or tables.
func splitMarkdownChunks(text string) []mdChunk {
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.Trim(norm, "\n")
	if norm == "" {
		return nil
	}
	lines := strings.Split(norm, "\n")
	if len(lines) <= 8 && !strings.Contains(norm, "\n\n") {
		return []mdChunk{{Text: norm}}
	}
	const maxBlockLines = 8
	var out []mdChunk
	var cur []string
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	flush := func(noBottomGap bool) {
		if len(cur) == 0 {
			return
		}
		out = append(out, mdChunk{
			Text:        strings.Join(cur, "\n"),
			NoBottomGap: noBottomGap,
		})
		cur = nil
	}

	for i, ln := range lines {
		trim := strings.TrimLeft(ln, " ")
		if len(trim) >= 3 && (trim[0] == '`' || trim[0] == '~') {
			ch := trim[0]
			run := 0
			for run < len(trim) && trim[run] == ch {
				run++
			}
			if run >= 3 {
				if !inFence {
					inFence = true
					fenceChar = ch
					fenceLen = run
				} else if ch == fenceChar && run >= fenceLen {
					inFence = false
					fenceChar = 0
					fenceLen = 0
				}
			}
		}
		if !inFence && strings.TrimSpace(ln) == "" {
			flush(false)
			continue
		}
		cur = append(cur, ln)
		if !inFence && len(cur) >= maxBlockLines && i+1 < len(lines) {
			next := lines[i+1]
			nextTrim := strings.TrimSpace(next)
			if nextTrim != "" && !strings.HasPrefix(trim, "|") && !strings.HasPrefix(strings.TrimLeft(next, " "), "|") &&
				!strings.HasPrefix(next, " ") && !strings.HasPrefix(next, "\t") &&
				!strings.HasPrefix(nextTrim, "```") && !strings.HasPrefix(nextTrim, "~~~") {
				flush(true)
			}
		}
	}
	flush(false)
	return out
}

func estimateChatItemHeight(
	it chatItem,
	w int,
	L Layout,
	link state.Link,
	winW, availH int,
	showWelcomeTip bool,
	expandedReas, expandedTools map[string]bool,
	totalItems int,
) int {
	_ = winW
	bottomGap := L.GapBlock
	if it.Kind == itemHelpCmd {
		bottomGap = helpCmdBottomGap(it, w, L)
	} else if it.NoBottomGap {
		bottomGap = 0
	}
	if it.IsLast || (it.Kind == itemWelcome && totalItems == 1) {
		bottomGap = 0
	}
	switch it.Kind {
	case itemWelcome:
		_ = showWelcomeTip
		h := 2
		if availH >= 9 {
			h++
		}
		if link.Phase != state.PhaseFailed && link.SetupDue {
			h++
			if availH >= 5 {
				h++
			}
		}
		return h + bottomGap
	case itemNotice:
		if it.IsMarkdown {
			h := wrappedLines(it.Text, w)
			if strings.Contains(it.Text, "```") {
				h += 2
			}
			return h + bottomGap
		}
		return wrappedLines(it.Text, max(16, w-2)) + bottomGap
	case itemHelpHeading:
		h := 1
		if it.HasDivider {
			h++
		}
		return h + bottomGap
	case itemHelpCmd:
		return helpCmdBlockHeight(it, w, L) + bottomGap
	case itemUser:
		h := wrappedLines(it.Text, max(16, w-2*L.CardX-1)) + 1
		if len(it.Injections) > 0 {
			h += len(it.Injections)
		}
		return h + bottomGap
	case itemReasoning:
		if expandedReas[it.Key] {
			return min(120, wrappedLines(it.Text, max(16, w-3))+1+bottomGap)
		}
		return 1 + bottomGap
	case itemAssistantText:
		h := wrappedLines(it.Text, w)
		if strings.Contains(it.Text, "```") {
			h += 2
		}
		if len(it.Injections) > 0 {
			h += len(it.Injections)
		}
		return h + bottomGap
	case itemPosted, itemExtensionCard:
		return wrappedLines(it.Text, max(16, w-2*L.CardX-2)) + 3 + bottomGap
	case itemSide:
		h := 3
		if it.Side != nil {
			innerW := max(16, w-2*L.CardX-2)
			if q := state.CleanText(it.Side.GetQuestion()); q != "" {
				h += wrappedLines("Q: "+oneLine(q, 140), innerW)
			}
			if txt := func() string {
				if it.Side.GetFailed() {
					return state.CleanCLIGuidance(it.Side.GetText())
				}
				return state.CleanText(it.Side.GetText())
			}(); txt != "" {
				h += wrappedLines(txt, innerW)
			}
		}
		return h + bottomGap
	case itemToolCall, itemStandaloneTool:
		h := 1
		if it.Risk != nil {
			h++
		}
		if it.Result != nil && len(it.Result.GetInjections()) > 0 {
			h += len(it.Result.GetInjections())
		}
		if it.Result == nil && it.Progress != nil && (it.Progress.GetTotal() > 0 || oneLine(state.CleanText(it.Progress.GetMessage()), 0) != "") {
			h++
		}
		if expandedTools[it.Key] {
			h += estimateExpandedToolHeight(it, max(16, w-5))
		}
		return h + bottomGap
	case itemDraft:
		return wrappedLines(it.DraftText+it.DraftReas, w) + 2 + bottomGap
	case itemFailure:
		innerW := max(16, w-2*L.CardX-2)
		h := 3
		if it.Failure != nil {
			h += wrappedLines(state.CleanCLIGuidance(it.Failure.GetMessage()), innerW)
			h += estimateRemedyButtonRows(it.Failure.GetRemedies(), innerW, L.GapInline, L.GapWrapY)
		}
		return h + bottomGap
	case itemSignIn:
		innerW := max(16, w-2*L.CardX-2)
		h := 3
		if it.SignIn != nil {
			txt := state.CleanCLIGuidance(cmp.Or(it.SignIn.GetWords(), it.SignIn.GetRelogin(), it.SignIn.GetWhy()))
			h += wrappedLines(txt, innerW)
			if remRows := estimateRemedyButtonRows(it.SignIn.GetRemedies(), innerW, L.GapInline, L.GapWrapY); remRows > 0 {
				h += remRows
			} else {
				h++
			}
		} else {
			h++
		}
		return h + bottomGap
	case itemExhausted:
		innerW := max(16, w-2*L.CardX-2)
		h := 3
		if it.Exhausted != nil {
			txt := state.CleanCLIGuidance(cmp.Or(it.Exhausted.GetWords(), it.Exhausted.GetReason()))
			h += wrappedLines(txt, innerW)
			if remRows := estimateRemedyButtonRows(it.Exhausted.GetRemedies(), innerW, L.GapInline, L.GapWrapY); remRows > 0 {
				h += remRows
			} else {
				h++
			}
		} else {
			h++
		}
		return h + bottomGap
	default:
		return 5 + bottomGap
	}
}

func estimateRemedyButtonRows(remedies []*agentv1.Remedy, availW, gap, gapY int) int {
	var widths []int
	for _, rem := range remedies {
		if rem == nil {
			continue
		}
		lbl := cmp.Or(state.CleanText(rem.GetLabel()), "Action")
		widths = append(widths, m.StringWidth(lbl)+4)
	}
	return estimateWrapRows(widths, availW, gap, gapY)
}

func estimateExpandedToolHeight(it chatItem, innerW int) int {
	h := 0
	if it.Kind == itemToolCall && it.Call != nil {
		if args := formatToolArgsDetail(it.Call.GetShown(), it.Call.GetArguments()); args != "" {
			h += wrappedLines(args, innerW) + 2
		}
	}
	if it.Result != nil {
		if h > 0 {
			h++
		}
		resText := toolResultFullText(it.Result)
		if resText != "" {
			h += wrappedLines(resText, innerW) + 2
		} else {
			h += 3
		}
	}
	return max(3, min(120, h))
}

func toolResultFullText(res *sessionsv1.Message) string {
	if res == nil {
		return ""
	}
	if tr := res.GetResult(); tr != nil {
		if tr.GetKind() == toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF {
			if s := state.CleanText(res.GetShown()); s != "" {
				return s
			}
			if len(tr.GetDiff()) > 0 {
				var b strings.Builder
				for _, dl := range tr.GetDiff() {
					b.WriteString(dl.GetText())
					b.WriteByte('\n')
				}
				return state.CleanText(b.String())
			}
		}
		if tr.GetError() != "" {
			return state.CleanText(tr.GetError())
		}
		if len(tr.GetBlocks()) > 0 {
			var parts []string
			for _, blk := range tr.GetBlocks() {
				if t := state.CleanText(blk.GetText()); t != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				return clipText(strings.Join(parts, "\n"), 6000)
			}
		}
		if tr.GetData() != nil {
			if s := unwrapToolJSON(tr.GetData().AsInterface()); s != "" {
				return clipText(state.CleanText(s), 6000)
			}
		}
		if tr.GetText() != "" {
			return clipText(state.CleanText(tr.GetText()), 6000)
		}
	}
	raw := cmp.Or(res.GetShown(), res.GetText())
	if raw == "" {
		return ""
	}
	var obj any
	if strings.HasPrefix(strings.TrimSpace(raw), "{") && json.Unmarshal([]byte(raw), &obj) == nil {
		if unwrapped := unwrapToolJSON(obj); unwrapped != "" {
			raw = unwrapped
		}
	}
	return clipText(state.CleanText(raw), 6000)
}

func wrappedLines(s string, width int) int {
	if s == "" || width <= 0 {
		return 1
	}
	return max(1, len(m.WrapText(s, width, m.WrapWord)))
}
