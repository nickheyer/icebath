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
		vpRightPad = 0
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

	draft, setDraft := m.UseState(c, "")
	caretByte, setCaretByte := m.UseState(c, 0)
	composerFocused, setComposerFocused := m.UseState(c, true)
	denyReason, setDenyReason := m.UseState(c, "")
	questionInput, setQuestionInput := m.UseState(c, "")
	qMultiSel, setQMultiSel := m.UseState(c, map[string]bool{})
	expandedTools, setExpandedTools := m.UseState(c, map[string]bool{})
	expandedReas, setExpandedReas := m.UseState(c, map[string]bool{})
	inspTab, setInspTab := m.UseState(c, cmp.Or(p.initialInspTab, "info"))
	checkpoints, setCheckpoints := m.UseState(c, []*checkpointsv1.Checkpoint(nil))
	cpReloadSeq, setCpReloadSeq := m.UseUpdater(c, uint64(0))
	confirmRestoreHash, setConfirmRestoreHash := m.UseState(c, "")
	confirmRestoreShort, setConfirmRestoreShort := m.UseState(c, "")
	confirmRestoreReason, setConfirmRestoreReason := m.UseState(c, "")
	restoringHash, setRestoringHash := m.UseState(c, "")
	promptSize, setPromptSize := m.UseState(c, (*promptv1.SizeResponse)(nil))
	subagentsPaused, setSubagentsPaused := m.UseState(c, false)
	steerSubID, setSteerSubID := m.UseState(c, "")
	steerSubText, setSteerSubText := m.UseState(c, "")
	tailOpen, setTailOpen := m.UseState(c, false)
	tailTitle, setTailTitle := m.UseState(c, "")
	tailText, setTailText := m.UseState(c, "")
	tailChildSessID, setTailChildSessID := m.UseState(c, "")
	tailLoading, setTailLoading := m.UseState(c, false)
	tailSeqRef := m.UseRef(c, &atomic.Uint64{})
	modelDialogOpen, setModelDialogOpen := m.UseState(c, false)
	modelFilter, setModelFilter := m.UseState(c, "")
	modelFilterFocused, setModelFilterFocused := m.UseState(c, true)
	modelSelIdx, setModelSelIdx := m.UseState(c, 0)
	modelLoading, setModelLoading := m.UseState(c, false)
	modelErr, setModelErr := m.UseState(c, "")
	modelList, setModelList := m.UseState(c, []modelEntry(nil))
	atBottom, setAtBottom := m.UseState(c, true)
	renameID, setRenameID := m.UseState(c, "")
	renameDraft, setRenameDraft := m.UseState(c, "")
	narrowSideIdx, setNarrowSideIdx := m.UseState(c, 0)

	// Sidebar session search state.
	sessQuery, setSessQuery := m.UseState(c, "")
	searchHits, setSearchHits := m.UseState(c, []*sessionsv1.Hit(nil))
	searchSeqRef := m.UseRef(c, &atomic.Uint64{})

	// Autocomplete popup state for '/' slash commands and '@' references.
	acKind, setAcKind := m.UseState(c, "")
	acFrom, setAcFrom := m.UseState(c, 0)
	acItems, setAcItems := m.UseState(c, []acItem(nil))
	acIdx, setAcIdx := m.UseState(c, 0)
	acDismissed, setAcDismissed := m.UseState(c, "")
	acSeqRef := m.UseRef(c, &atomic.Uint64{})

	composerRef := m.UseRef(c, (*m.TextAreaHandle)(nil))
	vpRef := m.UseRef(c, (*m.ViewportHandle)(nil))
	firstVisRef := m.UseRef(c, 0)
	scrollOffsetRef := m.UseRef(c, 0)
	centeredItemRef := m.UseRef(c, -1)
	lastEndItemRef := m.UseRef(c, -1)
	atBottomRef := m.UseRef(c, true)
	atBottomRef.Current = atBottom
	prevDimsRef := m.UseRef(c, [2]int{winW, winH})
	draftRef := m.UseRef(c, draft)
	draftRef.Current = draft
	caretByteRef := m.UseRef(c, caretByte)
	caretByteRef.Current = caretByte
	pendingCaretRef := m.UseRef(c, -1)
	draftsRef := m.UseRef(c, map[string]string{})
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
	modelSeqRef := m.UseRef(c, &atomic.Uint64{})
	modelFilterRef := m.UseRef(c, modelFilter)
	modelFilterRef.Current = modelFilter
	narrowInspEmptyRef := m.UseRef(c, false)
	promptSeqRef := m.UseRef(c, &atomic.Uint64{})
	subagentSeqRef := m.UseRef(c, &atomic.Uint64{})

	// Restore keyboard focus to the chat composer whenever a Chat modal or narrow drawer closes.
	anyChatModalOpen := modelDialogOpen || renameID != "" || confirmRestoreHash != "" || tailOpen || p.narrowModal != ""
	prevChatModalOpenRef := m.UseRef(c, anyChatModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevChatModalOpenRef.Current
		prevChatModalOpenRef.Current = anyChatModalOpen
		if wasOpen && !anyChatModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("chat-composer")
		}
		return nil
	}, anyChatModalOpen)

	// Focus the active inspector tab button when the narrow Inspector drawer opens onto an empty tab.
	m.UseEffect(c, func() m.Cleanup {
		if p.narrowModal == "inspector" && narrowInspEmptyRef.Current && appHandle.SetFocus != nil {
			appHandle.SetFocus("insp-" + inspTab)
		}
		return nil
	}, p.narrowModal, inspTab)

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
		prevLen := len(draftRef.Current)
		if draftsRef.Current == nil {
			draftsRef.Current = map[string]string{}
		}
		draftsRef.Current[active.ID] = next
		draftRef.Current = next
		if pendingCaretRef.Current >= 0 {
			nextCaret := max(0, min(pendingCaretRef.Current, len(next)))
			pendingCaretRef.Current = -1
			caretByteRef.Current = nextCaret
			setCaretByte(nextCaret)
		} else if caretByteRef.Current >= prevLen || caretByteRef.Current > len(next) {
			caretByteRef.Current = len(next)
			setCaretByte(len(next))
		}
		setDraft(next)
	}

	setDraftWithCaret := func(next string, nextCaret int) {
		nextCaret = max(0, min(nextCaret, len(next)))
		pendingCaretRef.Current = nextCaret
		updateDraft(next)
		if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
			composerRef.Current.SetCaret(nextCaret)
		}
	}

	// Preserve unsent drafts across automatic session creation and compaction continuations,
	// swapping to per-session saved drafts on manual switches (sidebar, palette, fork) and clearing on Ctrl+N.
	m.UseEffect(c, func() m.Cleanup {
		newBumped := active.NewSessionRev != lastNewRevRef.Current
		manualSwitched := active.ManualSwitchSeq != lastManualSwitchSeqRef.Current
		prevSessID := lastSessRef.Current
		sessChanged := active.ID != prevSessID
		lastNewRevRef.Current = active.NewSessionRev
		lastManualSwitchSeqRef.Current = active.ManualSwitchSeq
		lastSessRef.Current = active.ID
		if !newBumped && !sessChanged {
			return nil
		}
		firstVisRef.Current = 0
		scrollOffsetRef.Current = 0
		centeredItemRef.Current = -1
		lastEndItemRef.Current = -1
		pendingCaretRef.Current = -1
		setBottomState(true)
		setAcKind("")
		setAcItems(nil)
		setAcIdx(-1)
		setAcDismissed("")
		setRenameID("")
		setRenameDraft("")
		setModelDialogOpen(false)
		setDenyReason("")
		setQuestionInput("")
		setQMultiSel(map[string]bool{})
		setConfirmRestoreHash("")
		setConfirmRestoreShort("")
		setConfirmRestoreReason("")
		setRestoringHash("")
		setSteerSubID("")
		setSteerSubText("")
		setTailOpen(false)
		if draftsRef.Current == nil {
			draftsRef.Current = map[string]string{}
		}
		prevDraft := draftRef.Current
		draftsRef.Current[prevSessID] = prevDraft
		if newBumped {
			delete(draftsRef.Current, "")
			draftRef.Current = ""
			caretByteRef.Current = 0
			setCaretByte(0)
			setDraft("")
			if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
				composerRef.Current.SetCaret(0)
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("chat-composer")
			}
			return nil
		}
		if active.ID == "" {
			next := draftsRef.Current[""]
			draftRef.Current = next
			caretByteRef.Current = len(next)
			setCaretByte(len(next))
			setDraft(next)
			if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
				composerRef.Current.SetCaret(len(next))
			}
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
		if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
			composerRef.Current.SetCaret(len(next))
		}
		return nil
	}, active.ID, active.NewSessionRev, active.ManualSwitchSeq)

	// Restore prompt text returned by rewind or undo into the composer.
	m.UseEffect(c, func() m.Cleanup {
		if active.TakenSeq != 0 && active.TakenSeq != lastTakenSeqRef.Current {
			lastTakenSeqRef.Current = active.TakenSeq
			if prompt := strings.TrimSpace(active.TakenPrompt); prompt != "" {
				setDraftWithCaret(prompt, len(prompt))
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("chat-composer")
				}
			}
		}
		return nil
	}, active.TakenSeq, active.TakenPrompt)

	// Report viewport dimensions to the active session whenever the session or window size changes.
	m.UseEffect(c, func() m.Cleanup {
		if active.ID != "" && win.W > 0 && win.H > 0 {
			p.app.ResizeSession(win.W, win.H)
		}
		return nil
	}, active.ID, win.W, win.H)

	// Reset question input and multi-select choices whenever the active question changes.
	curQuestionKey := ""
	if active.Questions != nil {
		answered := active.Questions.GetAnswers()
		for _, q := range active.Questions.GetQuestions() {
			if q == nil {
				continue
			}
			if _, ok := answered[q.GetId()]; !ok {
				curQuestionKey = active.Questions.GetId() + ":" + q.GetId()
				break
			}
		}
	}
	prevQuestionKeyRef := m.UseRef(c, curQuestionKey)
	m.UseEffect(c, func() m.Cleanup {
		prev := prevQuestionKeyRef.Current
		prevQuestionKeyRef.Current = curQuestionKey
		setQuestionInput("")
		setQMultiSel(map[string]bool{})
		if prev != "" && curQuestionKey == "" && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("chat-composer")
		}
		return nil
	}, curQuestionKey)

	// Reset denial reason whenever the front pending approval changes.
	topApprovalID := ""
	if len(active.Approvals) > 0 && active.Approvals[0] != nil {
		topApprovalID = active.Approvals[0].GetId()
	}
	m.UseEffect(c, func() m.Cleanup {
		setDenyReason("")
		return nil
	}, topApprovalID)

	// Load live slash command and @-reference completions on composer draft or caret changes.
	m.UseEffect(c, func() m.Cleanup {
		effCaret := max(0, min(caretByte, len(draft)))
		prefix := draft[:effCaret]
		kind, query, tokStart := detectCompletionQuery(prefix)
		if kind == "" || prefix == acDismissed || p.app.Client() == nil {
			acSeqRef.Current.Add(1)
			setAcKind("")
			setAcItems(nil)
			setAcIdx(-1)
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
			if ctx.Err() != nil || acSeqRef.Current.Load() != seq {
				return
			}
			switch kind {
			case "slash":
				resp, err := p.app.CompleteSlash(ctx, query)
				if ctx.Err() != nil || acSeqRef.Current.Load() != seq {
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
						lbl := state.CleanText(cmp.Or(o.GetShown(), ins))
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
							Detail:   state.CleanText(o.GetAbout()),
							Badge:    state.CleanText(o.GetGroup()),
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
						if u := state.CleanText(cmd.GetUsage()); u != "" {
							lbl += " " + u
						}
						mapped = append(mapped, acItem{
							Key:      fmt.Sprintf("sl-fb-%d-%s", i, name),
							Insert:   "/" + name,
							Label:    lbl,
							Detail:   state.CleanText(cmd.GetHelp()),
							Badge:    state.CleanText(cmd.GetGroup()),
							NeedsArg: cmd.GetArgumentRequired(),
							TakesArg: strings.TrimSpace(cmd.GetArgumentMode()) != "",
						})
					}
				}
				setAcKind("slash")
				setAcFrom(from)
				setAcItems(mapped)
				setAcIdx(firstSelectableAcIdx(mapped))

			case "ref":
				resp, err := p.app.CompleteReference(ctx, query)
				if ctx.Err() != nil || acSeqRef.Current.Load() != seq {
					return
				}
				var mapped []acItem
				if err == nil && resp != nil {
					for i, o := range resp.GetOffers() {
						if o == nil {
							continue
						}
						ins := o.GetText()
						lbl := state.CleanText(cmp.Or(o.GetDisplay(), ins))
						if lbl == "" {
							continue
						}
						mapped = append(mapped, acItem{
							Key:    fmt.Sprintf("rf-%d-%s", i, cmp.Or(ins, lbl)),
							Insert: ins,
							Label:  lbl,
							Detail: state.CleanText(o.GetMeta()),
						})
					}
				}
				setAcKind("ref")
				setAcFrom(tokStart)
				setAcItems(mapped)
				setAcIdx(firstSelectableAcIdx(mapped))
			}
		}()
		return cancel
	}, draft, caretByte, acDismissed, active.ID, link.Revision, slashMetaMap)

	// Search sessions on the server when the sidebar search query is non-empty.
	m.UseEffect(c, func() m.Cleanup {
		q := strings.TrimSpace(sessQuery)
		if q == "" || p.app.Client() == nil {
			searchSeqRef.Current.Add(1)
			setSearchHits(nil)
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
			if ctx.Err() != nil || searchSeqRef.Current.Load() != seq {
				return
			}
			hits, err := p.app.SearchSessions(ctx, q)
			if ctx.Err() != nil || searchSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				setSearchHits(nil)
				return
			}
			setSearchHits(hits)
		}()
		return cancel
	}, sessQuery, link.Revision)

	// Load checkpoints when active session, revision, or reload sequence changes.
	m.UseEffect(c, func() m.Cleanup {
		if active.ID != lastCpSessRef.Current {
			lastCpSessRef.Current = active.ID
			setCheckpoints(nil)
		}
		cli := p.app.Client()
		if cli == nil || active.ID == "" {
			cpSeqRef.Current.Add(1)
			setCheckpoints(nil)
			return nil
		}
		sid := active.ID
		seq := cpSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
		go func() {
			defer cancel()
			resp, err := checkpointsv1connect.NewCheckpointServiceClient(cli.Conn()).List(ctx, &checkpointsv1.ListRequest{
				SessionId: sid,
			})
			if ctx.Err() != nil || cpSeqRef.Current.Load() != seq {
				return
			}
			if err == nil && resp != nil {
				setCheckpoints(resp.GetCheckpoints())
			}
		}()
		return cancel
	}, active.ID, active.Revision, cpReloadSeq)

	// Fetch PromptService.Size summary when active session, directory, or connection changes.
	promptDir := ""
	if active.State != nil {
		promptDir = active.State.GetDirectory()
	}
	m.UseEffect(c, func() m.Cleanup {
		cli := p.app.Client()
		if cli == nil {
			setPromptSize(nil)
			return nil
		}
		dir := promptDir
		if dir == "" {
			dir, _ = os.Getwd()
		}
		seq := promptSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
		go func() {
			defer cancel()
			resp, err := promptv1connect.NewPromptServiceClient(cli.Conn()).Size(ctx, &promptv1.SizeRequest{
				Directory: dir,
				Platform:  icebath.KindTUI,
			})
			if ctx.Err() != nil || promptSeqRef.Current.Load() != seq {
				return
			}
			if err == nil && resp != nil {
				setPromptSize(resp)
			}
		}()
		return cancel
	}, active.ID, promptDir, link.Revision)

	// Fetch subagent pause state when active session changes or tasks tab is active.
	m.UseEffect(c, func() m.Cleanup {
		cli := p.app.Client()
		if cli == nil || active.ID == "" {
			setSubagentsPaused(false)
			return nil
		}
		sid := active.ID
		seq := subagentSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 8*time.Second)
		go func() {
			defer cancel()
			resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Subagents(ctx, &agentv1.SubagentsRequest{
				SessionId: sid,
			})
			if ctx.Err() != nil || subagentSeqRef.Current.Load() != seq {
				return
			}
			if err == nil && resp != nil {
				setSubagentsPaused(resp.GetPaused())
			}
		}()
		return cancel
	}, active.ID, active.Revision, inspTab == "tasks")

	openModelPicker := func() {
		curModel, curProvider, _, _ := effectiveChatConfig(active)
		setModelDialogOpen(true)
		setModelFilter("")
		modelFilterRef.Current = ""
		setModelFilterFocused(true)
		setModelSelIdx(findActiveModelIdx(modelList, curModel, curProvider))
		setModelErr("")
		cli := p.app.Client()
		if cli == nil {
			setModelLoading(false)
			setModelErr("Not connected to server.")
			return
		}
		setModelLoading(true)
		seq := modelSeqRef.Current.Add(1)
		go func() {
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
				resp, listErr = provSvc.List(ctx, &providerv1.ListRequest{})
			}()
			go func() {
				defer initialWG.Done()
				if ar, aerr := agentSvc.Aliases(ctx, &agentv1.AliasesRequest{}); aerr == nil {
					aliasResp = ar
				}
			}()
			initialWG.Wait()

			if modelSeqRef.Current.Load() != seq {
				return
			}
			if listErr != nil {
				setModelLoading(false)
				setModelErr(state.ErrorMessage(listErr))
				return
			}
			if resp == nil {
				setModelLoading(false)
				setModelErr("Empty provider response.")
				return
			}

			var readyProvs []*providerv1.Provider
			for _, pr := range resp.GetProviders() {
				if pr == nil || !pr.GetReady() || pr.GetDisabled() || pr.GetHidden() {
					continue
				}
				readyProvs = append(readyProvs, pr)
			}

			perProv := make([][]string, len(readyProvs))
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
					mResp, mErr := provSvc.Models(ctx, &providerv1.ModelsRequest{
						Provider: prov.GetName(),
						Cached:   true,
					})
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

			if modelSeqRef.Current.Load() != seq {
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
				target := state.CleanText(al.GetModel())
				if prov := state.CleanText(al.GetProvider()); prov != "" && target != "" {
					target = prov + "/" + target
				}
				subtitle := "Alias"
				if target != "" {
					subtitle = "Alias · " + target
				}
				out = append(out, modelEntry{
					Key:           "alias:" + name,
					Provider:      "",
					ProviderTitle: subtitle,
					Model:         name,
					Search:        name + " alias " + target,
				})
			}
			setModelList(out)
			if modelFilterRef.Current == "" {
				setModelSelIdx(findActiveModelIdx(out, curModel, curProvider))
			}
			setModelLoading(false)
		}()
	}

	runRemedy := func(r *agentv1.Remedy) {
		if r == nil {
			return
		}
		sid := active.ID
		cli := p.app.Client()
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
		case agentv1.RemedyKind_REMEDY_KIND_WAIT_RESET,
			agentv1.RemedyKind_REMEDY_KIND_RETRY_AT,
			agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW:
			if cli == nil || sid == "" {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.Send(line)
				}
				return
			}
			now := r.GetKind() == agentv1.RemedyKind_REMEDY_KIND_RETRY_NOW ||
				(r.GetKind() == agentv1.RemedyKind_REMEDY_KIND_RETRY_AT && r.GetAt() != nil && r.GetAt().IsValid() && !time.Now().Before(r.GetAt().AsTime()))
			prov := r.GetProvider()
			go func() {
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).WaitAccount(ctx, &agentv1.WaitAccountRequest{
					SessionId: sid,
					Provider:  prov,
					Now:       now,
				})
				if err != nil {
					p.app.Notify("error", "Retry", state.ErrorMessage(err))
					return
				}
				if resp != nil && resp.GetState() != "" {
					p.app.Notify("info", "Retry", "Retry status: "+resp.GetState()+".")
				}
			}()
		case agentv1.RemedyKind_REMEDY_KIND_SWITCH_ACCOUNT:
			if cli == nil || sid == "" {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.Send(line)
				}
				return
			}
			prov := r.GetProvider()
			acct := r.GetAccount()
			go func() {
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).SetAccount(ctx, &agentv1.SetAccountRequest{
					SessionId: sid,
					Provider:  prov,
					Account:   acct,
					Retry:     true,
				})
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
			if cli == nil || sid == "" {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.Send(line)
				}
				return
			}
			prov := r.GetProvider()
			go func() {
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).SetAccount(ctx, &agentv1.SetAccountRequest{
					SessionId:   sid,
					Provider:    prov,
					OnExhausted: "rotate",
					Retry:       true,
				})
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
			if cli == nil {
				if line := strings.TrimSpace(r.GetLine()); line != "" {
					p.app.Send(line)
				}
				return
			}
			prov := r.GetProvider()
			go func() {
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				if _, err := providerv1connect.NewProviderServiceClient(cli.Conn()).SetOnExhausted(ctx, &providerv1.SetOnExhaustedRequest{
					Provider: prov,
					Policy:   "rotate",
				}); err != nil {
					p.app.Notify("error", "Account", state.ErrorMessage(err))
					return
				}
				if sid != "" {
					if _, err := agentv1connect.NewAgentServiceClient(cli.Conn()).WaitAccount(ctx, &agentv1.WaitAccountRequest{
						SessionId: sid,
						Provider:  prov,
						Now:       true,
					}); err != nil {
						p.app.Notify("error", "Retry", state.ErrorMessage(err))
						return
					}
				}
				p.app.Notify("success", "Account", "Enabled account rotation for "+cmp.Or(prov, "provider")+".")
			}()
		default:
			if line := strings.TrimSpace(r.GetLine()); line != "" {
				p.app.Send(line)
			}
		}
	}

	openRenameSession := func(sid, rawTitle string) {
		if sid == "" {
			return
		}
		setRenameID(sid)
		if isUntitledSession(rawTitle) {
			setRenameDraft("")
		} else {
			setRenameDraft(rawTitle)
		}
	}

	openRenameModal := func() {
		if active.ID == "" {
			return
		}
		openRenameSession(active.ID, activeRawTitle(active, sessions))
	}

	m.UseEffect(c, func() m.Cleanup {
		if p.openModelSeq != 0 && p.openModelSeq != lastOpenModelSeqRef.Current {
			lastOpenModelSeqRef.Current = p.openModelSeq
			openModelPicker()
		}
		return nil
	}, p.openModelSeq)

	m.UseEffect(c, func() m.Cleanup {
		if p.openRenameSeq != 0 && p.openRenameSeq != lastOpenRenameSeqRef.Current {
			lastOpenRenameSeqRef.Current = p.openRenameSeq
			openRenameModal()
		}
		return nil
	}, p.openRenameSeq)

	submitDraft := func(text string) {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return
		}
		if draftsRef.Current != nil {
			delete(draftsRef.Current, active.ID)
		}
		draftRef.Current = ""
		pendingCaretRef.Current = -1
		caretByteRef.Current = 0
		setCaretByte(0)
		setAcKind("")
		setAcItems(nil)
		setAcIdx(-1)
		setAcDismissed("")
		setDraft("")
		if composerRef.Current != nil && composerRef.Current.SetCaret != nil {
			composerRef.Current.SetCaret(0)
		}
		p.app.Send(trimmed)
	}

	currentCaretPos := func() int {
		pos := caretByteRef.Current
		if composerRef.Current != nil && composerRef.Current.Caret != nil {
			pos = composerRef.Current.Caret().ByteOffset
		}
		return max(0, min(pos, len(draft)))
	}

	acceptCompletion := func(item acItem, refocus bool) {
		if item.Insert == "" {
			return
		}
		caretPos := currentCaretPos()
		prefix := draft[:caretPos]
		endByte := caretPos
		for endByte < len(draft) {
			r, size := utf8.DecodeRuneInString(draft[endByte:])
			if unicode.IsSpace(r) {
				break
			}
			endByte += size
		}
		suffix := draft[endByte:]
		startByte := resolveCompletionStartByte(prefix, acKind, acFrom)
		replacedPrefix := prefix[:startByte] + item.Insert
		hasColonOrSlash := strings.HasSuffix(replacedPrefix, ":") || strings.HasSuffix(replacedPrefix, "/")
		wantArgPopup := acKind == "slash" && (item.NeedsArg || item.TakesArg)
		keepOpen := hasColonOrSlash || wantArgPopup
		ins := item.Insert
		nextPrefix := replacedPrefix
		if !hasColonOrSlash && !strings.HasSuffix(nextPrefix, " ") && !strings.HasPrefix(suffix, " ") {
			ins += " "
			nextPrefix += " "
		}
		if keepOpen {
			setAcDismissed("")
			setAcItems(nil)
			setAcIdx(-1)
		} else {
			setAcDismissed(nextPrefix)
			setAcKind("")
			setAcItems(nil)
			setAcIdx(-1)
		}
		nextCaret := startByte + len(ins)
		if composerRef.Current != nil && composerRef.Current.ReplaceRange != nil {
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
		if refocus && appHandle.SetFocus != nil {
			appHandle.SetFocus("chat-composer")
		}
	}

	// Flatten session entries into clean virtualized rows (filtering hidden/removed/model-only messages).
	items := m.UseMemo(c, func() []chatItem {
		var out []chatItem
		if len(active.Entries) == 0 && len(active.Sides) == 0 && active.DraftText == "" && active.DraftReasoning == "" {
			out = append(out, chatItem{Key: "welcome", Kind: itemWelcome})
		}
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

		if active.DraftText != "" || active.DraftReasoning != "" {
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
	}, active.ID, active.Revision, len(active.Entries), len(active.Sides), len(active.Risks), active.DraftText, active.DraftReasoning, active.Failure != nil, active.SignIn != nil, active.Exhausted != nil)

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

	// Reset narrow Sessions drawer selection to the active session whenever the drawer opens.
	m.UseEffect(c, func() m.Cleanup {
		if p.narrowModal != "sidebar" {
			return nil
		}
		idx := 0
		for i, s := range shownSessions {
			if s.ID == active.ID {
				idx = i
				break
			}
		}
		setNarrowSideIdx(idx)
		return nil
	}, p.narrowModal)

	sideScrolling := len(shownSessions)*2 > max(2, winH-7-2*max(1, L.PaneY)-L.PaneY)
	sideLeftPad := max(0, L.PaneX-1)
	sideRightPad := max(1, L.ScrollGap)

	activateSession := func(sid string, closeModal bool) {
		p.app.OpenSession(sid)
		if closeModal && p.onCloseNarrowModal != nil {
			p.onCloseNarrowModal()
		}
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("chat-composer")
		}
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
		modalSel := narrowSideIdx
		if len(shownSessions) == 0 {
			modalSel = -1
		} else if modalSel < 0 || modalSel >= len(shownSessions) {
			if selIdx >= 0 {
				modalSel = selIdx
			} else {
				modalSel = 0
			}
		}
		listSelPtr := &selIdx
		if inModal {
			listSelPtr = &modalSel
		}
		modalListRows := max(4, min(12, winH-12))
		modalPageStep := max(1, modalListRows/2)

		searchRow := m.Box(m.Props{
			Style: func() m.Style {
				if inModal {
					return m.NewStyle().WPct(100).Fixed()
				}
				return m.NewStyle().WPct(100).Fixed().PadTRBL(max(1, L.PaneY), sideRightPad, 0, sideLeftPad)
			}(),
		}, m.Input(m.InputProps{
			ID:          searchID,
			Value:       &sessQuery,
			Placeholder: "Search sessions…",
			AutoFocus:   inModal,
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				setSessQuery(v)
				setNarrowSideIdx(0)
			},
			OnSubmit: func(string) {
				if len(shownSessions) == 0 {
					return
				}
				idx := 0
				if inModal && modalSel >= 0 && modalSel < len(shownSessions) {
					idx = modalSel
				}
				activateSession(shownSessions[idx].ID, inModal)
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if inModal {
					switch {
					case ev.Key == m.KeyUp && ev.Mod == m.ModNone && len(shownSessions) > 0:
						ev.StopPropagation()
						ev.PreventDefault()
						setNarrowSideIdx(max(0, modalSel-1))
						return
					case ev.Key == m.KeyDown && ev.Mod == m.ModNone && len(shownSessions) > 0:
						ev.StopPropagation()
						ev.PreventDefault()
						setNarrowSideIdx(min(len(shownSessions)-1, modalSel+1))
						return
					case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone && len(shownSessions) > 0:
						ev.StopPropagation()
						ev.PreventDefault()
						setNarrowSideIdx(max(0, modalSel-modalPageStep))
						return
					case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone && len(shownSessions) > 0:
						ev.StopPropagation()
						ev.PreventDefault()
						setNarrowSideIdx(min(len(shownSessions)-1, modalSel+modalPageStep))
						return
					}
				}
				if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && sessQuery != "" {
					ev.StopPropagation()
					ev.PreventDefault()
					setSessQuery("")
				}
			},
			Style: formInputStyle(th).WPct(100),
		}))

		var sideBody m.Node
		if len(shownSessions) == 0 {
			emptyText := "No sessions"
			if trimmedSessQuery != "" {
				emptyText = "No matching sessions"
			}
			emptySt := m.NewStyle().WPct(100).Grow(1).Col().PadXY(L.PaneX, max(1, L.PaneY))
			if inModal {
				emptySt = m.NewStyle().WPct(100).H(4).Col().PadXY(0, 1)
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
			rowLPad := sideLeftPad
			rowRPad := sideRightPad
			listSt := m.NewStyle().WPct(100).Grow(1)
			wrapSt := m.NewStyle().WPct(100).Grow(1).Col().PadTRBL(max(1, L.PaneY), 0, L.PaneY, 0)
			if inModal {
				modalListH := min(modalListRows, max(2, len(shownSessions)*2))
				listSt = m.NewStyle().WPct(100).H(modalListH).Fixed()
				wrapSt = m.NewStyle().WPct(100).Col()
				rowLPad = 0
				if len(shownSessions)*2 > modalListH {
					rowRPad = L.ScrollGap
				} else {
					rowRPad = 0
				}
			}
			sideBody = m.Box(m.Props{Style: wrapSt},
				m.VirtualList(m.VirtualListProps[state.SessionSummary]{
					ID:         listID,
					Items:      shownSessions,
					Selected:   listSelPtr,
					ItemHeight: 2,
					ItemKey:    func(s state.SessionSummary) string { return s.ID },
					Style:      listSt,
					OnActivate: func(_ int, s state.SessionSummary) {
						activateSession(s.ID, inModal)
					},
					OnSelect: func(idx int, s state.SessionSummary) {
						if inModal {
							setNarrowSideIdx(idx)
							return
						}
						p.app.OpenSession(s.ID)
					},
					RenderItem: func(s state.SessionSummary, _ int, selected, focused bool) m.Node {
						if inModal {
							focused = true
						}
						dot := ""
						var dotCol m.Color
						switch {
						case s.Waiting:
							dot, dotCol = "●", th.Warning
						case s.Busy:
							dot, dotCol = "●", th.Primary
						case s.Failed:
							dot, dotCol = "✕", th.Error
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
						innerSt := m.NewStyle().WPct(100).H(2).Fixed().Row()
						var rail m.Node
						if selected && focused {
							titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
							metaSt = metaSt.FGColor(th.FG)
							innerSt = innerSt.BGColor(th.FGHighlightBG)
							if s.Busy && !s.Waiting {
								dotCol = th.FGHighlightStrong
							}
							railFG := m.Mix(th.Primary, th.FGHighlightStrong, 0.45)
							rail = m.Text("▎\n▎", m.NewStyle().W(1).H(2).Fixed().FGColor(railFG).BGColor(th.FGHighlightBG))
						} else if selected {
							bg := unfocusedSelBG(th)
							titleSt = titleSt.FGColor(th.FG)
							innerSt = innerSt.BGColor(bg)
							rail = m.Text("▎\n▎", m.NewStyle().W(1).H(2).Fixed().FGColor(m.Mix(th.Border, th.FGSecondary, 0.40)).BGColor(bg))
						} else {
							rail = m.Box(m.Props{Style: m.NewStyle().W(1).H(2).Fixed()})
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
							pinCol := th.Warning
							if selected && focused {
								pinCol = th.FGHighlightStrong
							}
							titleNodes = append(titleNodes, m.Text("*", m.NewStyle().FGColor(pinCol).Bold().NoWrapText().Fixed()))
						}
						titleNodes = append(titleNodes, m.Text(title, titleSt))
						return m.Box(m.Props{
							Style: m.NewStyle().WPct(100).H(2).Fixed().PadTRBL(0, rowRPad, 0, rowLPad),
						}, m.Box(m.Props{Style: innerSt},
							rail,
							m.VStack(
								m.HStack(titleNodes...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Clip()),
								m.Text(msgLbl, metaSt),
							).Style(m.NewStyle().Grow(1).MinW(0).H(2).PadTRBL(0, rightInner, 0, indent).Clip()),
						))
					},
				}),
			)
		}
		return searchRow, sideBody
	}

	// Left Sidebar: Sessions search and tree list with unified header and flush scrollbar.
	var sidebar m.Node
	if p.showSide {
		searchRow, sideBody := buildSessionsBody(false)
		newLbl := "+ New"
		sideHdrPadL := L.PaneX
		sideHdrPadR := L.PaneX
		if L.SidebarW < 28 {
			newLbl = "+New"
			sideHdrPadR = sideRightPad
		}
		sideHdrRight := m.HStack(
			flushTabBtn("side-arch", "Arch", incArch, false, func() {
				p.app.SetIncludeArchived(!incArch)
			}),
			flushTextBtn("side-new", newLbl, th.Primary, func() {
				p.app.NewSession()
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("chat-composer")
				}
			}),
		).Gap(2).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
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
		},
			sideHeader,
			searchRow,
			sideBody,
		)
	}

	// Narrow Sessions Sidebar drawer modal for viewports below 96 columns.
	var narrowSideModal m.Node
	if p.narrowModal == "sidebar" {
		searchRow, sideBody := buildSessionsBody(true)
		modalW := min(56, max(36, winW-4))
		modalTopBar := m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}, searchRow),
			flushTabBtn("modal-side-arch", "Arch", incArch, false, func() {
				p.app.SetIncludeArchived(!incArch)
			}),
			uiBtn("modal-side-new", "+ New", m.ButtonFlat, m.RolePrimary, false, func() {
				p.app.NewSession()
				if p.onCloseNarrowModal != nil {
					p.onCloseNarrowModal()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("chat-composer")
				}
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
		sideBodyParts := []m.Node{modalTopBar, sideBody}
		if len(shownSessions) > 0 {
			selIdx := narrowSideIdx
			if selIdx < 0 || selIdx >= len(shownSessions) {
				selIdx = 0
				for i, s := range shownSessions {
					if s.ID == active.ID {
						selIdx = i
						break
					}
				}
			}
			selSess := shownSessions[selIdx]
			selTitle := formatSessionTitle(selSess, active, untitledIdxFor(selSess.ID))
			selPinLbl := "Pin"
			selPinFG := th.FGSecondary
			if selSess.Pinned {
				selPinLbl = "Unpin"
				selPinFG = th.Warning
			}
			selActionRow := m.HStack(
				m.Text(selTitle, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).Grow(1).MinW(0).NoWrapText().Truncate()),
				m.HStack(
					flushTextBtn("modal-side-pin", selPinLbl, selPinFG, func() {
						nextPin := !selSess.Pinned
						p.app.MarkSession(selSess.ID, &nextPin, nil)
					}),
					flushTextBtn("modal-side-rename", "Rename", th.FGSecondary, func() {
						if p.onCloseNarrowModal != nil {
							p.onCloseNarrowModal()
						}
						openRenameSession(selSess.ID, selSess.Title)
					}),
					flushTextBtn("modal-side-delete", "Delete", th.Error, func() {
						if p.onCloseNarrowModal != nil {
							p.onCloseNarrowModal()
						}
						if p.onRequestDelete != nil {
							p.onRequestDelete(selSess.ID, selTitle)
						}
					}),
				).Gap(max(2, L.GapInline)).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed()),
			).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG))
			sideBodyParts = append(sideBodyParts, selActionRow)
		}
		sideModalHint := "↑↓ navigate · ⏎ open · esc close"
		if len(shownSessions) == 0 {
			sideModalHint = "esc close"
		}
		modalFooter := m.HStack(
			m.Text(sideModalHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
		).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
		narrowSideModal = uiModal(
			true,
			"Sessions",
			"",
			modalW,
			winW,
			winH,
			modalFooter,
			p.onCloseNarrowModal,
			sideBodyParts...,
		)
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

	// Budget chat header actions using exact rendered widths while always preserving >= 16 cols for title+spinner.
	const minTitleReserve = 16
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

	var stopNode m.Node
	if active.Busy {
		stopNode = uiBtn("chat-stop-btn", "Stop", m.ButtonSolid, m.RoleDanger, false, func() { p.app.Stop() })
		consumeRight(m.StringWidth("Stop")+4, false)
	}

	var jumpNode m.Node
	if !atBottom && len(items) > 1 {
		jumpAction := func() {
			setBottomState(true)
			if vpRef.Current != nil {
				vpRef.Current.ScrollToEnd()
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("chat-composer")
			}
		}
		if canAddRight(m.StringWidth("↓ Latest")+4, usedRightW > 0) {
			jumpNode = uiBtn("chat-jump-bottom", "↓ Latest", m.ButtonFlat, m.RolePrimary, false, jumpAction)
			consumeRight(m.StringWidth("↓ Latest")+4, usedRightW > 0)
		} else if canAddRight(m.StringWidth("↓")+4, usedRightW > 0) {
			jumpNode = uiBtn("chat-jump-bottom", "↓", m.ButtonFlat, m.RolePrimary, false, jumpAction)
			consumeRight(m.StringWidth("↓")+4, usedRightW > 0)
		}
	}

	var voiceNodes []m.Node
	voiceNodeW := 0
	voiceIsStoppingStage := voice.Stage == "Speaking" || voice.Stage == "Thinking" || voice.Stage == "Transcribing" || voice.Stage == "Starting"
	if voice.Active {
		vLbl := formatHeaderVoiceLabel(voice.Stage, centerW < 100)
		vClick := func() { p.app.ToggleVoice() }
		if voiceIsStoppingStage {
			vClick = func() { p.app.StopVoice() }
		}
		vBtn := flushTextBtn("chat-voice-btn", vLbl, th.Warning, vClick)
		vW := m.StringWidth(vLbl)
		if !voiceIsStoppingStage && canAddRight(vW+2, usedRightW > 0) {
			voiceNodes = []m.Node{
				m.HStack(
					vBtn,
					flushTextBtn("chat-voice-stop", "×", th.Error, func() { p.app.StopVoice() }),
				).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			}
			voiceNodeW = vW + 2
		} else {
			voiceNodes = []m.Node{vBtn}
			voiceNodeW = vW
		}
		consumeRight(voiceNodeW, usedRightW > 0)
	}

	// Reserve model switcher width dynamically so long model names truncate cleanly without clipping peers.
	minModelBtnW := 14
	wantSessActions := active.ID != "" && !active.Busy
	pinLbl := "Pin"
	pinFG := th.FGSecondary
	if isPinned {
		pinLbl = "Unpin"
		pinFG = th.Warning
	}
	wantCompactNew := !p.showSide && active.ID != ""
	newBtnW := m.StringWidth("+ New")
	sessClusterW := 1 + hdrGap + m.StringWidth(pinLbl) + textActionGap + m.StringWidth("Rename") + textActionGap + m.StringWidth("Fork") + textActionGap + m.StringWidth("Delete")

	// Estimate optional controls to size model button harmoniously before greedy placement.
	estExtra := 0
	if len(efforts) > 0 {
		estExtra += hdrGap + m.StringWidth(formatEffortLabel(effEffort, centerW < 110))
	}
	if !voice.Active {
		estExtra += hdrGap + m.StringWidth("Voice")
	}
	if wantCompactNew {
		estExtra += hdrGap + newBtnW
	}
	if wantSessActions {
		estExtra += hdrGap + sessClusterW
	}
	modelGap := 0
	if usedRightW > 0 {
		modelGap = hdrGap
	}
	modelBudget := availRightW - usedRightW - modelGap
	if !hasModel && (centerW <= 84 || modelBudget-estExtra < m.StringWidth("Choose model ▾")+4) {
		modelText = "Model"
		minModelBtnW = m.StringWidth("Model ▾") + 4
	}
	modelCap := 28
	if wantSessActions {
		modelCap = 24
	}
	modelBtnTargetW := min(modelCap+4, max(minModelBtnW, modelBudget-estExtra))
	modelBtnTargetW = max(8, min(modelBtnTargetW, max(8, modelBudget)))
	modelMaxTextW := max(4, modelBtnTargetW-4-m.StringWidth(modelChevron))
	modelLabel := m.Truncate(modelText, modelMaxTextW, "…") + modelChevron
	modelBtnW := m.StringWidth(modelLabel) + 4
	modelNode := uiBtn("chat-model-btn", modelLabel, m.ButtonFlat, m.RoleDefault, false, openModelPicker)
	consumeRight(modelBtnW, usedRightW > 0)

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
			effortNode = flushTextBtn("chat-effort-btn", chosenEffLbl, th.FGSecondary, func() {
				next := effList[0]
				for i, e := range effList {
					if strings.EqualFold(e, curEff) {
						next = effList[(i+1)%len(effList)]
						break
					}
				}
				p.app.SetEffort(next)
			})
			consumeRight(m.StringWidth(chosenEffLbl), usedRightW > 0)
		}
	}

	if !voice.Active && canAddRight(m.StringWidth("Voice"), usedRightW > 0) {
		voiceNodes = []m.Node{
			flushTextBtn("chat-voice-btn", "Voice", th.FGSecondary, func() { p.app.ToggleVoice() }),
		}
		consumeRight(m.StringWidth("Voice"), usedRightW > 0)
	}

	var newNode m.Node
	if wantCompactNew && canAddRight(newBtnW, usedRightW > 0) {
		newNode = flushTextBtn("chat-new-btn", "+ New", th.Primary, func() {
			p.app.NewSession()
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("chat-composer")
			}
		})
		consumeRight(newBtnW, usedRightW > 0)
	}

	var sessActionsNodes []m.Node
	if wantSessActions && canAddRight(sessClusterW, usedRightW > 0) {
		consumeRight(sessClusterW, usedRightW > 0)
		sessActionBtns := []m.Node{
			flushTextBtn("chat-pin-btn", pinLbl, pinFG, func() {
				next := !isPinned
				p.app.MarkSession(active.ID, &next, nil)
			}),
			flushTextBtn("chat-rename-btn", "Rename", th.FGSecondary, openRenameModal),
			flushTextBtn("chat-fork-btn", "Fork", th.FGSecondary, func() {
				p.app.BranchSession(active.ID)
			}),
			flushTextBtn("chat-del-btn", "Delete", th.Error, func() {
				if p.onRequestDelete != nil {
					p.onRequestDelete(active.ID, headerTitle)
				}
			}),
		}
		sessActionsNodes = []m.Node{
			m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).NoWrapText().Fixed()),
			m.HStack(sessActionBtns...).Gap(textActionGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
		}
	}

	var hdrActions []m.Node
	if jumpNode != nil {
		hdrActions = append(hdrActions, jumpNode)
	}
	hdrActions = append(hdrActions, modelNode)
	if effortNode != nil {
		hdrActions = append(hdrActions, effortNode)
	}
	if len(voiceNodes) > 0 {
		hdrActions = append(hdrActions, voiceNodes...)
	}
	if newNode != nil {
		hdrActions = append(hdrActions, newNode)
	}
	if len(sessActionsNodes) > 0 {
		hdrActions = append(hdrActions, sessActionsNodes...)
	}
	if stopNode != nil {
		hdrActions = append(hdrActions, stopNode)
	}

	var titleParts []m.Node
	if isPinned {
		titleParts = append(titleParts, m.Text("*", m.NewStyle().FGColor(th.Warning).Bold().NoWrapText().Fixed()))
	}
	titleParts = append(titleParts, m.Text(headerTitle, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()))
	if active.Busy {
		titleParts = append(titleParts, m.Spinner(m.SpinnerProps{Label: cmp.Or(active.Activity, "thinking"), Role: m.RolePrimary}))
	}

	chatHeader := keyedNode("chat-hdr", paneHeader(L, th,
		m.HStack(titleParts...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
		m.HStack(hdrActions...).Gap(hdrGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
	))

	// Compact queued messages strip above the composer.
	var queueStrip m.Node
	queueH := 0
	if active.Queue != nil && len(active.Queue.GetMessages()) > 0 {
		queueStrip, queueH = renderQueueStrip(active.Queue, centerW, winH, L, th, p.app)
	}

	// Staged attachments strip above the composer with per-item detach buttons.
	var attachedStrip m.Node
	attachedH := 0
	if len(active.Attached) > 0 {
		attachedStrip, attachedH = renderAttachedStrip(active.Attached, centerW, L, th, p.app)
	}

	// Live voice partial transcription preview strip above the composer.
	var voicePartialStrip m.Node
	voicePartialH := 0
	if partial := strings.TrimSpace(state.CleanText(voice.Partial)); partial != "" {
		voicePartialStrip, voicePartialH = renderVoicePartialStrip(voice.Stage, partial, centerW, L, th, p.app)
	}

	// Live '/' slash command and '@' reference autocomplete popup strictly above the composer.
	effCaret := max(0, min(caretByte, len(draft)))
	acPrefix := draft[:effCaret]
	acOpen := len(acItems) > 0 && acKind != "" && acPrefix != acDismissed
	clampedAcIdx := -1
	if len(acItems) > 0 {
		if acIdx >= 0 && acIdx < len(acItems) && acItems[acIdx].Insert != "" {
			clampedAcIdx = acIdx
		} else {
			clampedAcIdx = firstSelectableAcIdx(acItems)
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
		acVisRows = min(maxAcRows, len(acItems))
		acRightPad := 0
		if len(acItems) > acVisRows {
			acRightPad = L.ScrollGap
		}
		acInnerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
		acQuery := completionHighlightQuery(acPrefix, acKind, acFrom)
		maxLblW := 0
		for _, it := range acItems {
			if w := m.StringWidth(it.Label); w > maxLblW {
				maxLblW = w
			}
		}
		labelW := max(12, min(24, maxLblW))
		if acInnerW > 0 {
			labelW = min(labelW, max(12, acInnerW*40/100))
		}
		hdrTitle := "Commands"
		if acKind == "ref" {
			hdrTitle = "References"
		}
		selectableCount := 0
		for _, it := range acItems {
			if it.Insert != "" {
				selectableCount++
			}
		}
		var hdrHint string
		if selectableCount == 0 {
			hdrHint = "hint · esc close"
		} else {
			matchLbl := fmt.Sprintf("%d matches", selectableCount)
			if selectableCount == 1 {
				matchLbl = "1 match"
			}
			hdrHint = matchLbl
			if acInnerW >= 54 {
				hdrHint = matchLbl + " · ↑↓ · tab/⏎ insert · esc"
			} else if acInnerW >= 42 {
				hdrHint = matchLbl + " · ⏎ insert · esc"
			}
		}
		acList := m.VirtualList(m.VirtualListProps[acItem]{
			ID:         "chat-ac-list",
			Items:      acItems,
			Selected:   &clampedAcIdx,
			ItemHeight: 1,
			ItemKey:    func(it acItem) string { return it.Key },
			Style:      m.NewStyle().WPct(100).H(acVisRows),
			OnSelect: func(idx int, it acItem) {
				if it.Insert != "" {
					setAcIdx(idx)
				}
			},
			OnActivate: func(_ int, it acItem) {
				if it.Insert != "" {
					acceptCompletion(it, true)
				}
			},
			RenderItem: func(it acItem, _ int, selected, _ bool) m.Node {
				isHint := it.Insert == ""
				if isHint {
					hintCols := []m.Node{
						m.Text(it.Label, m.NewStyle().W(labelW).Fixed().FGColor(th.FGSecondary).Italic().NoWrapText().Truncate()),
						m.Text(it.Detail, m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Italic().NoWrapText().Truncate()),
					}
					return m.Box(m.Props{
						Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, acRightPad+1, 0, 1),
					}, m.HStack(hintCols...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				}
				detSt := m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).NoWrapText().Truncate()
				bdgSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()
				if selected {
					detSt = detSt.FGColor(th.FGHighlight)
					bdgSt = bdgSt.FGColor(th.FGHighlight)
				}
				cols := []m.Node{
					renderAcLabel(it.Label, acQuery, acKind, labelW, true, selected, th),
					m.Text(it.Detail, detSt),
				}
				if it.Badge != "" && !strings.EqualFold(it.Badge, hdrTitle) && acInnerW >= 54 {
					cols = append(cols, m.Text(it.Badge, bdgSt))
				}
				return listRowFocusPad(L, th, selected, true, 0, acRightPad,
					m.HStack(cols...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				)
			},
		})
		acPopup = m.Box(m.Props{
			Key:   "chat-ac",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
			OnKeyDown: func(ev *m.KeyEvent) {
				switch {
				case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					setAcDismissed(acPrefix)
					setAcKind("")
					setAcItems(nil)
					setAcIdx(-1)
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("chat-composer")
					}
				case ev.Key == m.KeyTab && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if clampedAcIdx >= 0 && clampedAcIdx < len(acItems) && acItems[clampedAcIdx].Insert != "" {
						acceptCompletion(acItems[clampedAcIdx], true)
					}
				}
			},
		}, cardBox(L, th, true,
			m.HStack(
				m.Text(hdrTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()),
				m.Text(hdrHint, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
			).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			m.Divider(),
			acList,
		))
		acH = acVisRows + 4
	}

	// Composer sizing computed before transcript so welcome cards and scrolling know exact vpH.
	sendLabel := "Send"
	if active.Busy {
		sendLabel = "Steer"
	}
	sendDisabled := strings.TrimSpace(draft) == ""
	sendVariant := m.ButtonSolid
	sendRole := m.RolePrimary
	if sendDisabled {
		sendVariant = m.ButtonFlat
		sendRole = m.RoleDefault
	}
	sendBtnW := max(7, m.StringWidth(sendLabel)+4)
	composerBoxW := max(16, centerW-2*L.PaneX-sendBtnW-L.GapInline)
	// Account for outer rounded border (2) and horizontal inset padding (2).
	taAvailW := max(8, composerBoxW-4)
	maxComposerRows := 6
	if winH <= 30 {
		maxComposerRows = 4
	}
	totalDraftLines := wrappedLines(draft, taAvailW)
	taRows := max(1, min(maxComposerRows, totalDraftLines))
	framedRows := taRows
	sendPadBottom := 1
	composerBottomPad := 0
	if winH >= 30 {
		composerBottomPad = 1
	}

	topPad := max(1, L.PaneY)
	bottomPad := max(1, L.PaneY)
	composerBoxH := framedRows + 2
	// Docked interactive Ask panel (tool approvals or clarifying questions), bounded after composer and strips.
	askMaxH := max(7, winH-6-composerBoxH-composerBottomPad-queueH-attachedH-voicePartialH-acH-3)
	var askDock m.Node
	askH := 0
	if len(active.Approvals) > 0 {
		askDock, askH = renderApprovalDock(active.Approvals[0], len(active.Approvals), centerW, askMaxH, L, th, denyReason, setDenyReason, p.app)
	} else if hasUnansweredQuestions(active.Questions) {
		askDock, askH = renderQuestionsDock(active.Questions, centerW, askMaxH, L, th, questionInput, setQuestionInput, qMultiSel, setQMultiSel, p.app)
	}
	// Fixed chrome is topBar (2) + chatHeader (2) + footer (2) = 6 rows.
	vpH := max(6, winH-6-composerBoxH-composerBottomPad-topPad-bottomPad-askH-queueH-attachedH-voicePartialH-acH)
	pageRows := max(4, vpH-2)

	itemEstH := func(idx int) int {
		if idx < 0 || idx >= len(items) {
			return 1
		}
		return estimateChatItemHeight(items[idx], vpInnerW, L, link, winW, vpH, !acOpen, expandedReas, expandedTools, len(items))
	}

	scrollTranscriptEnd := func() {
		if vpRef.Current == nil {
			return
		}
		centeredItemRef.Current = -1
		lastEndItemRef.Current = -1
		setBottomState(true)
		vpRef.Current.ScrollToEnd()
	}

	scrollTranscriptPageUp := func() {
		if vpRef.Current == nil || len(items) == 0 {
			return
		}
		lastEndItemRef.Current = -1
		curIdx := max(0, min(firstVisRef.Current, len(items)-1))
		curOff := max(0, scrollOffsetRef.Current)
		curH := itemEstH(curIdx)
		if curOff > 0 {
			centerOff := max(0, (curH-vpH)/2)
			if centeredItemRef.Current != curIdx && curOff > centerOff+1 && curOff > pageRows && curH > vpH*2 {
				centeredItemRef.Current = curIdx
				vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignCenter)
				return
			}
			centeredItemRef.Current = -1
			if curOff >= max(2, pageRows/2) {
				vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignStart)
				return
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
		vpRef.Current.ScrollToIndex(target, m.ScrollAlignStart)
	}

	scrollTranscriptPageDown := func() {
		if vpRef.Current == nil || len(items) == 0 {
			return
		}
		curIdx := max(0, min(firstVisRef.Current, len(items)-1))
		curOff := max(0, scrollOffsetRef.Current)
		curH := itemEstH(curIdx)
		remCur := max(0, curH-curOff)
		if remCur > vpH && lastEndItemRef.Current != curIdx {
			centerOff := max(0, (curH-vpH)/2)
			if centeredItemRef.Current != curIdx && curOff < centerOff-1 && curH > vpH*2 {
				centeredItemRef.Current = curIdx
				vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignCenter)
				return
			}
			centeredItemRef.Current = -1
			if curIdx == len(items)-1 {
				scrollTranscriptEnd()
				return
			}
			lastEndItemRef.Current = curIdx
			vpRef.Current.ScrollToIndex(curIdx, m.ScrollAlignEnd)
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

	// Keep the transcript pinned to the bottom across terminal resizes when it was at bottom
	// or when the last item is already within the visible range.
	m.UseEffect(c, func() m.Cleanup {
		prev := prevDimsRef.Current
		if prev[0] == winW && prev[1] == winH {
			return nil
		}
		wasAtBottom := atBottomRef.Current
		prevDimsRef.Current = [2]int{winW, winH}
		if vpRef.Current == nil || len(items) <= 1 {
			setBottomState(true)
			return nil
		}
		nowAtBottom := vpRef.Current.AtBottom != nil && vpRef.Current.AtBottom()
		if wasAtBottom || nowAtBottom || lastItemVisible(firstVisRef.Current, scrollOffsetRef.Current) {
			setBottomState(true)
			if vpRef.Current.ScrollToEnd != nil {
				vpRef.Current.ScrollToEnd()
			}
		}
		return nil
	}, winW, winH, centerW)

	// Virtualized transcript viewport (anchored scroll, zero bleed).
	toggleMap := func(cur map[string]bool, set func(map[string]bool), k string) {
		next := make(map[string]bool, len(cur)+1)
		for key, v := range cur {
			next[key] = v
		}
		next[k] = !cur[k]
		set(next)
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
			if (vpRef.Current != nil && vpRef.Current.AtBottom != nil && vpRef.Current.AtBottom()) || lastItemVisible(first, offset) {
				centeredItemRef.Current = -1
				setBottomState(true)
			}
		},
		OnRangeChange: func(start, end int) {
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
			if vpRef.Current != nil && vpRef.Current.AtBottom != nil && vpRef.Current.AtBottom() {
				if !atBottomRef.Current {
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
		EstimateHeight: func(it chatItem, width int) int {
			w := vpInnerW
			if it.Kind == itemWelcome && len(items) == 1 {
				w = max(16, width-L.PaneX)
			} else if width > 0 {
				w = min(vpInnerW, max(16, width-vpScrollGap))
			}
			return estimateChatItemHeight(it, w, L, link, winW, vpH, !acOpen, expandedReas, expandedTools, len(items))
		},
		RenderItem: func(it chatItem, idx int) m.Node {
			var body m.Node
			switch it.Kind {
			case itemWelcome:
				body = renderWelcome(L, th, link, effModel, winW, vpH, p.openSetup, p.openProviders)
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
					flushTextBtn("reas-"+it.Key, lbl, th.FGSecondary, func() { toggleMap(expandedReas, setExpandedReas, it.Key) }),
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
				})
			case itemStandaloneTool:
				body = renderStandaloneToolRow(it.Key, it.Title, it.Result, it.Risk, it.Failed, L, th, expandedTools[it.Key], func() {
					toggleMap(expandedTools, setExpandedTools, it.Key)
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
					m.Text(state.CleanText(cmp.Or(it.SignIn.GetWords(), it.SignIn.GetRelogin(), it.SignIn.GetWhy())), m.NewStyle().WrapMode(m.WrapWord)),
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
					m.Text(state.CleanText(cmp.Or(it.Exhausted.GetWords(), it.Exhausted.GetReason())), m.NewStyle().WrapMode(m.WrapWord)),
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
		welcomeAvailH := max(6, winH-6-composerBoxH-composerBottomPad-askH-queueH-attachedH-voicePartialH-acH-2*padY)
		var balanceSpacer m.Node
		if winH >= 30 && !acOpen {
			balanceSpacer = m.Box(m.Props{Style: m.NewStyle().H(max(0, winH/8)).Fixed()})
		}
		transcriptArea = m.Box(m.Props{
			Key: "chat-welcome",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().
				Justify(m.JustifyCenter).Align(m.AlignCenter).
				PadTRBL(padY, L.PaneX, padY, L.PaneX),
		}, renderWelcome(L, th, link, effModel, winW, welcomeAvailH, p.openSetup, p.openProviders), balanceSpacer)
	} else {
		transcriptArea = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().PadTRBL(topPad, vpRightPad, bottomPad, L.PaneX),
		}, transcript)
	}

	sendBtn := uiBtn("chat-send-btn", sendLabel, sendVariant, sendRole, sendDisabled, func() { submitDraft(draft) })
	var sendColChild m.Node = sendBtn
	if totalDraftLines > maxComposerRows {
		overflowCue := m.Text(
			fmt.Sprintf("↑ %d+", totalDraftLines-maxComposerRows),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed(),
		)
		sendColChild = m.VStack(overflowCue, sendBtn).Gap(0).Style(m.NewStyle().Align(m.AlignEnd))
	}

	composer := m.Box(m.Props{
		Key:   "chat-composer-bar",
		Style: m.NewStyle().WPct(100).Fixed().BGColor(th.BG).Row().Align(m.AlignEnd).GapAll(L.GapInline).PadTRBL(0, L.PaneX, composerBottomPad, L.PaneX),
	},
		m.Box(m.Props{
			Style:          m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) { setComposerFocused(true) },
			OnBlurCapture:  func(*m.FocusEvent) { setComposerFocused(false) },
		},
			framedTextArea(th, composerFocused, framedRows, m.TextAreaProps{
				ID:            "chat-composer",
				Value:         &draft,
				HandleRef:     composerRef,
				Placeholder:   "Ask anything, / command, @ ref…",
				MinRows:       1,
				MaxRows:       maxComposerRows,
				SoftWrap:      true,
				SubmitOnEnter: true,
				AutoFocus:     true,
				Style:         m.NewStyle(),
				OnChange:      updateDraft,
				OnSubmit:      submitDraft,
				OnCaretChange: func(tc m.TextCaret) {
					off := max(0, min(tc.ByteOffset, len(draftRef.Current)))
					if caretByteRef.Current != off {
						caretByteRef.Current = off
						setCaretByte(off)
					}
				},
				OnKeyDown: func(ev *m.KeyEvent) {
					// Autocomplete navigation and acceptance take priority when popup is visible.
					if acOpen {
						switch {
						case ev.Key == m.KeyUp && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if next := nextSelectableAcIdx(acItems, clampedAcIdx, -1); next >= 0 {
								setAcIdx(next)
							}
							return
						case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if next := nextSelectableAcIdx(acItems, clampedAcIdx, 1); next >= 0 {
								setAcIdx(next)
							}
							return
						case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if next := pageSelectableAcIdx(acItems, clampedAcIdx, -max(1, acVisRows)); next >= 0 {
								setAcIdx(next)
							}
							return
						case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if next := pageSelectableAcIdx(acItems, clampedAcIdx, max(1, acVisRows)); next >= 0 {
								setAcIdx(next)
							}
							return
						case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							setAcDismissed(acPrefix)
							setAcKind("")
							setAcItems(nil)
							setAcIdx(-1)
							return
						case ev.Key == m.KeyTab && ev.Mod == m.ModNone:
							ev.StopPropagation()
							ev.PreventDefault()
							if clampedAcIdx >= 0 && clampedAcIdx < len(acItems) && acItems[clampedAcIdx].Insert != "" {
								acceptCompletion(acItems[clampedAcIdx], false)
							}
							return
						case ev.Key == m.KeyEnter && ev.Mod == m.ModNone:
							if clampedAcIdx < 0 || clampedAcIdx >= len(acItems) || acItems[clampedAcIdx].Insert == "" {
								// Allow Enter to submit hint-only slash lines unless a required argument is still missing.
								if acKind == "slash" && lookupSlashCommandMeta(draft, slashMetaMap).needsArg {
									ev.StopPropagation()
									ev.PreventDefault()
									return
								}
								break
							}
							sel := acItems[clampedAcIdx]
							caretPos := currentCaretPos()
							pfx := draft[:caretPos]
							replaced := computeCompletedText(pfx, acKind, acFrom, sel.Insert)
							keepOpen := strings.HasSuffix(replaced, ":") || strings.HasSuffix(replaced, "/")
							atEnd := caretPos == len(draft)
							exactCmd := atEnd && acKind == "slash" && !sel.NeedsArg && strings.EqualFold(strings.TrimSpace(pfx), strings.TrimSpace(replaced))
							exactRef := atEnd && acKind == "ref" && !keepOpen && strings.EqualFold(strings.TrimSpace(pfx), strings.TrimSpace(replaced))
							if !exactCmd && !exactRef {
								ev.StopPropagation()
								ev.PreventDefault()
								acceptCompletion(sel, false)
								return
							}
						}
					}
					// Backslash + Enter inserts a real newline in every terminal (including tmux/SSH/legacy).
					if ev.Key == m.KeyEnter && ev.Mod == m.ModNone {
						if h := composerRef.Current; h != nil {
							pos := h.Caret().ByteOffset
							if pos > 0 && pos <= len(draft) && draft[pos-1] == '\\' {
								ev.StopPropagation()
								ev.PreventDefault()
								pendingCaretRef.Current = pos
								h.ReplaceRange(pos-1, pos, "\n")
								if pendingCaretRef.Current >= 0 {
									pendingCaretRef.Current = -1
									caretByteRef.Current = pos
									setCaretByte(pos)
								}
								return
							}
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

	openSubagentTail := func(saID, saName string) {
		cli := p.app.Client()
		sid := active.ID
		if cli == nil || sid == "" || saID == "" {
			return
		}
		setTailTitle(cmp.Or(saName, saID))
		setTailText("")
		setTailChildSessID("")
		setTailLoading(true)
		setTailOpen(true)
		seq := tailSeqRef.Current.Add(1)
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Tail(ctx, &agentv1.TailRequest{
				SessionId:  sid,
				SubagentId: saID,
			})
			if tailSeqRef.Current.Load() != seq {
				return
			}
			setTailLoading(false)
			if err != nil {
				setTailText("Failed to load transcript: " + state.ErrorMessage(err))
				return
			}
			if resp == nil || !resp.GetAvailable() {
				setTailText("No transcript available for this subagent yet.")
				return
			}
			setTailChildSessID(resp.GetChildSessionId())
			txt := state.CleanText(resp.GetText())
			if txt == "" {
				txt = "(empty transcript)"
			} else if resp.GetTruncated() {
				txt = "… (showing trailing output)\n\n" + txt
			}
			setTailText(txt)
		}()
	}

	inspOpts := inspectorOpts{
		layout:        L,
		theme:         th,
		active:        active,
		procs:         procs,
		checkpoints:   checkpoints,
		restoringHash: restoringHash,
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
			setSubagentsPaused(paused)
			p.app.PauseSubagents(paused)
		},
		steerSubID:      steerSubID,
		setSteerSubID:   setSteerSubID,
		steerSubText:    steerSubText,
		setSteerSubText: setSteerSubText,
		onOpenTail:      openSubagentTail,
		tab:             inspTab,
		setTab:          setInspTab,
		app:             p.app,
	}

	// Right Inspector panel (5 compact tabs on 1 row).
	var inspector m.Node
	if p.showRight {
		inspector = renderInspector(inspOpts)
	}

	// Narrow Inspector drawer modal for viewports below 100 columns.
	var narrowInspModal m.Node
	if p.narrowModal == "inspector" {
		modalW := min(68, max(36, winW-4))
		actualModalW := clampDialogW(modalW, winW)
		modalTabAvailW := max(16, actualModalW-6)
		modalInnerW := max(16, actualModalW-6-L.ScrollGap-1)
		tabRow, content, emptyNode := buildInspectorContent(inspOpts, modalTabAvailW, modalInnerW)
		narrowInspEmptyRef.Current = emptyNode != nil
		scrollH := max(5, winH-11)
		var modalBody m.Node
		if emptyNode != nil {
			modalBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(scrollH).Fixed().Col().PadXY(0, 1)}, emptyNode)
		} else {
			modalBody = m.ScrollView(m.ScrollViewProps{
				ID:        "insp-modal-scroll-" + inspTab,
				Focusable: true,
				AutoFocus: true,
				Style:     m.NewStyle().WPct(100).H(scrollH).Fixed(),
			}, m.VStack(content...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)))
		}
		inspFooter := m.HStack(
			m.Text("tab switch · esc close", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate()),
		).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
		narrowInspModal = uiModal(
			true,
			"Inspector",
			"",
			modalW,
			winW,
			winH,
			inspFooter,
			p.onCloseNarrowModal,
			m.VStack(tabRow, m.Divider()).Gap(0).Style(m.NewStyle().WPct(100).Fixed()),
			modalBody,
		)
	} else {
		narrowInspEmptyRef.Current = false
	}

	// Subagent transcript tail modal.
	var tailModal m.Node
	if tailOpen {
		modalW := min(84, max(42, winW-4))
		bodyH := max(6, winH-10)
		var tailBody m.Node
		if tailLoading {
			tailBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(bodyH).Fixed().PadXY(0, 1)},
				m.Spinner(m.SpinnerProps{Label: "Loading subagent output…", Role: m.RolePrimary}),
			)
		} else {
			tailBody = m.ScrollView(m.ScrollViewProps{
				ID:        "subagent-tail-scroll",
				Focusable: true,
				AutoFocus: true,
				Style:     m.NewStyle().WPct(100).H(bodyH).Fixed(),
			}, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)},
				m.Text(tailText, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			))
		}
		var footerBtns []m.Node
		if tailChildSessID != "" {
			csid := tailChildSessID
			footerBtns = append(footerBtns, uiBtn("tail-open-sess", "Open Session", m.ButtonFlat, m.RolePrimary, false, func() {
				setTailOpen(false)
				activateSession(csid, p.narrowModal != "")
			}))
		}
		footerBtns = append(footerBtns, uiBtn("tail-close", "Close", m.ButtonSolid, m.RoleDefault, false, func() { setTailOpen(false) }))
		tailModal = uiModal(
			true,
			"Subagent Output",
			tailTitle,
			modalW,
			winW,
			winH,
			m.HStack(footerBtns...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG)),
			func() { setTailOpen(false) },
			tailBody,
		)
	}

	// Quick Model Switcher modal.
	var modelModal m.Node
	if modelDialogOpen {
		noModels := len(modelList) == 0 && !modelLoading && modelErr == ""
		manageProvidersClick := func() {
			setModelDialogOpen(false)
			if p.openProviders != nil {
				p.openProviders()
			}
		}
		if noModels {
			emptyBody := m.VStack(
				m.Text("No models available", m.NewStyle().FGColor(th.FGHighlight).BGColor(th.BG).Bold().NoWrapText()),
				m.Text("Connect a provider or add a local model to start chatting.", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100).BGColor(th.BG))
			modelModal = uiModal(
				true,
				"Select Model",
				"",
				L.DialogFormW,
				winW,
				winH,
				m.HStack(
					uiBtnAutoFocus("model-manage-providers", "Manage Providers…", m.ButtonSolid, m.RolePrimary, false, manageProvidersClick),
					m.Text("enter providers · esc close", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).MinW(0).Truncate()),
				).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG)),
				func() { setModelDialogOpen(false) },
				emptyBody,
			)
		} else {
			activeModelKey := activeModelEntryKey(modelList, effModel, effProvider)
			var filteredModels []modelEntry
			q := strings.ToLower(strings.TrimSpace(modelFilter))
			if q == "" {
				filteredModels = modelList
			} else {
				type rankedModel struct {
					entry modelEntry
					rank  int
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
				slices.SortStableFunc(ranked, func(a, b rankedModel) int {
					return cmp.Compare(a.rank, b.rank)
				})
				filteredModels = make([]modelEntry, len(ranked))
				for i, r := range ranked {
					filteredModels[i] = r.entry
				}
			}
			clampedModelIdx := 0
			if len(filteredModels) > 0 {
				clampedModelIdx = max(0, min(modelSelIdx, len(filteredModels)-1))
			}
			listOverhead := 15
			if len(efforts) > 0 {
				listOverhead = 17
			}
			maxListH := min(12, max(3, winH-listOverhead))
			listH := min(maxListH, max(1, len(filteredModels)))
			modelScrolling := len(filteredModels) > listH
			modelRowRightPad := 0
			if modelScrolling {
				modelRowRightPad = L.ScrollGap
			}
			maxProvW := max(12, modalInnerW(L.DialogAuthW, winW)*40/100)
			selectModelIdx := func(idx int) {
				if idx < 0 || idx >= len(filteredModels) {
					return
				}
				e := filteredModels[idx]
				p.app.SetModel(e.Provider, e.Model)
				setModelDialogOpen(false)
			}
			var pickerBody m.Node
			switch {
			case modelLoading:
				pickerBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(2).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 0, 1, 0)},
					m.Spinner(m.SpinnerProps{Label: "Loading models…", Role: m.RolePrimary}),
				)
			case modelErr != "":
				pickerBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).MinH(2).PadTRBL(0, 0, 1, 0)},
					m.Text("Failed to load models: "+modelErr, m.NewStyle().FGColor(th.Error).BGColor(th.BG).WrapMode(m.WrapWord)),
				)
			case len(filteredModels) == 0:
				pickerBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).H(2).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 0, 1, 0)},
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
							markSt = markSt.FGColor(th.Primary).Bold()
						}
						modelSt := m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()
						provSt := m.NewStyle().FGColor(th.FGSecondary).MaxW(maxProvW).Truncate()
						if selected && rowFocused {
							if isActive {
								markSt = markSt.FGColor(th.FGHighlightStrong)
							}
							modelSt = modelSt.FGColor(th.FGHighlightStrong).Bold()
							provSt = provSt.FGColor(th.FGHighlight)
						} else if selected {
							modelSt = modelSt.FGColor(th.FG)
						}
						leftModel := m.HStack(
							m.Text(mark, markSt),
							m.Text(e.Model, modelSt),
						).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
						return listRowFocusPad(L, th, selected, rowFocused, 0, modelRowRightPad,
							m.HStack(
								leftModel,
								m.Text(e.ProviderTitle, provSt),
							).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
						)
					},
				})
			}
			handleModelFilterKey := func(ev *m.KeyEvent) {
				switch {
				case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if modelFilter != "" {
						setModelFilter("")
						setModelSelIdx(findActiveModelIdx(modelList, effModel, effProvider))
						return
					}
					setModelDialogOpen(false)
				case ev.Key == m.KeyUp && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filteredModels) > 0 {
						setModelSelIdx(max(0, clampedModelIdx-1))
					}
				case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filteredModels) > 0 {
						setModelSelIdx(min(len(filteredModels)-1, clampedModelIdx+1))
					}
				case ev.Key == m.KeyPageUp && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filteredModels) > 0 {
						setModelSelIdx(max(0, clampedModelIdx-listH))
					}
				case ev.Key == m.KeyPageDown && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filteredModels) > 0 {
						setModelSelIdx(min(len(filteredModels)-1, clampedModelIdx+listH))
					}
				case ev.Key == m.KeyEnter && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					selectModelIdx(clampedModelIdx)
				}
			}
			modelFilterBG := th.BGInset
			var modelFilterRail m.Node = m.Box(m.Props{Style: m.NewStyle().W(1).H(1).Fixed().BGColor(modelFilterBG)})
			if modelFilterFocused {
				modelFilterBG = m.Mix(th.BGInset, th.Primary, 0.10)
				modelFilterRail = m.Text("▎", m.NewStyle().W(1).H(1).Fixed().FGColor(th.Primary).BGColor(modelFilterBG))
			}
			modelFilterBox := m.Box(m.Props{
				Style:          m.NewStyle().Grow(1).MinW(0).H(1).Row().Align(m.AlignCenter).BGColor(modelFilterBG),
				OnFocusCapture: func(*m.FocusEvent) { setModelFilterFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setModelFilterFocused(false) },
			},
				modelFilterRail,
				m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1)},
					m.Input(m.InputProps{
						ID:          "model-filter",
						Value:       &modelFilter,
						Prefix:      ">",
						Placeholder: "Filter models…",
						AutoFocus:   true,
						Rounded:     m.RadiusNone,
						OnChange: func(v string) {
							setModelFilter(v)
							setModelSelIdx(0)
						},
						OnSubmit: func(string) {
							selectModelIdx(clampedModelIdx)
						},
						OnKeyDown: handleModelFilterKey,
						Style:     formInputStyle(th).BGColor(modelFilterBG).WPct(100),
					}),
				),
			)
			modelFilterParts := []m.Node{modelFilterBox}
			if modelFilter != "" {
				modelFilterParts = append(modelFilterParts, flushTextBtn("model-filter-clear", "Clear", th.FGSecondary, func() {
					setModelFilter("")
					setModelSelIdx(findActiveModelIdx(modelList, effModel, effProvider))
					setModelFilterFocused(true)
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("model-filter")
					}
				}))
			}
			modelFilterRow := m.HStack(modelFilterParts...).Gap(L.GapInline).Style(
				m.NewStyle().WPct(100).Align(m.AlignCenter),
			)
			modelBodyParts := []m.Node{modelFilterRow, pickerBody}
			if len(efforts) > 0 {
				effChips := make([]m.Node, 0, len(efforts))
				for _, ev := range efforts {
					val := ev
					isActiveEff := strings.EqualFold(strings.TrimSpace(effEffort), strings.TrimSpace(val))
					effChips = append(effChips, segmentedChip("model-effort-"+val, val, m.Color{}, isActiveEff, func() {
						p.app.SetEffort(val)
					}))
				}
				effortRow := m.HStack(
					m.Text("Effort", m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Fixed()),
					m.HStack(effChips...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).WrapItems().BGColor(th.BG)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).BGColor(th.BG))
				modelBodyParts = append(modelBodyParts, effortRow)
			}
			modelFooterHint := "↑↓ navigate · ⏎ select · esc close"
			if modelLoading || modelErr != "" || len(filteredModels) == 0 {
				modelFooterHint = "esc close"
			}
			modelModal = uiModal(
				true,
				"Select Model",
				"",
				L.DialogAuthW,
				winW,
				winH,
				m.HStack(
					uiBtn("model-manage-providers", "Manage Providers…", m.ButtonFlat, m.RoleDefault, false, manageProvidersClick),
					m.Text(modelFooterHint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).MinW(0).Truncate()),
				).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG)),
				func() { setModelDialogOpen(false) },
				modelBodyParts...,
			)
		}
	}

	// Rename session modal.
	var renameModal m.Node
	if renameID != "" {
		renID := renameID
		submitRename := func(val string) {
			trimmed := strings.TrimSpace(val)
			if trimmed == "" {
				return
			}
			setRenameID("")
			p.app.RenameSession(renID, trimmed)
		}
		renameModal = uiModal(
			true,
			"Rename session",
			"",
			L.DialogFormW,
			winW,
			winH,
			m.HStack(
				uiBtn("ren-cancel-btn", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setRenameID("") }),
				uiBtn("ren-save-btn", "Save", m.ButtonSolid, m.RolePrimary, strings.TrimSpace(renameDraft) == "", func() { submitRename(renameDraft) }),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG)),
			func() { setRenameID("") },
			m.Input(m.InputProps{
				ID:          "rename-session-input",
				Value:       &renameDraft,
				Placeholder: "Session title…",
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange:    setRenameDraft,
				OnSubmit:    submitRename,
				Style:       formInputStyle(th).WPct(100),
			}),
		)
	}

	// Restore checkpoint confirmation modal.
	var restoreModal m.Node
	if confirmRestoreHash != "" {
		rHash := confirmRestoreHash
		rShort := cmp.Or(confirmRestoreShort, rHash)
		rReason := confirmRestoreReason
		rSessID := active.ID
		rBusy := restoringHash != ""
		closeRestore := func() {
			setConfirmRestoreHash("")
			setConfirmRestoreShort("")
			setConfirmRestoreReason("")
		}
		desc := fmt.Sprintf("Restore checkpoint %s? This rewinds workspace files and conversation state to this snapshot.", rShort)
		if rReason != "" {
			desc = fmt.Sprintf("Restore checkpoint %s (%s)? This rewinds workspace files and conversation state to this snapshot.", rShort, rReason)
		}
		restoreModal = uiModal(
			true,
			"Restore checkpoint?",
			"",
			L.DialogFormW,
			winW,
			winH,
			m.HStack(
				uiBtnAutoFocus("cp-restore-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeRestore),
				uiBtn("cp-restore-confirm", "Restore", m.ButtonSolid, m.RoleWarning, rBusy, func() {
					if rBusy || rSessID == "" {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						return
					}
					closeRestore()
					setRestoringHash(rHash)
					go func() {
						defer setRestoringHash("")
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						_, err := checkpointsv1connect.NewCheckpointServiceClient(cli.Conn()).Restore(ctx, &checkpointsv1.RestoreRequest{
							SessionId:  rSessID,
							Checkpoint: rHash,
							All:        true,
						})
						if err != nil {
							p.app.Notify("error", "Restore", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "Checkpoint", "Restored "+rShort+".")
						setCpReloadSeq(func(n uint64) uint64 { return n + 1 })
					}()
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG)),
			closeRestore,
			m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()},
		sidebar,
		center,
		inspector,
		narrowSideModal,
		narrowInspModal,
		tailModal,
		modelModal,
		renameModal,
		restoreModal,
	)
})

type modelEntry struct {
	Key           string
	Provider      string
	ProviderTitle string
	Model         string
	Search        string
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

func renderQueueStrip(q *agentv1.Queue, centerW, winH int, L Layout, th m.Theme, app *state.App) (m.Node, int) {
	msgs := q.GetMessages()
	if len(msgs) == 0 {
		return nil, 0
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
			statusTag(th, tag, col),
			m.Text(oneLine(state.CleanText(qm.GetText()), textW), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).NoWrapText().Truncate()),
		}
		if canSteer {
			rowParts = append(rowParts, flushTextBtn("q-steer-"+id, "Steer", th.Primary, func() { app.SteerQueued(id) }))
		}
		rowParts = append(rowParts,
			flushTextBtn("q-rm-"+id, "Remove", th.Error, func() { app.RemoveQueued(id) }),
			flushTextBtn("q-clear", "Clear", th.Error, func() { app.ClearQueue() }),
		)
		row := m.HStack(rowParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		return m.Box(m.Props{
			Key:   "chat-queue",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
		}, cardBox(L, th, true, row)), 3
	}

	maxVis := 2
	if winH <= 24 {
		maxVis = 1
	}
	hdrText := fmt.Sprintf("Queued (%d)", len(msgs))
	if held := state.CleanText(q.GetHeld()); held != "" {
		hdrText += " · " + oneLine(held, max(12, innerW/2))
	}
	hdrParts := []m.Node{
		m.Text(hdrText, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
	}
	if isHeld {
		hdrParts = append(hdrParts, flushTextBtn("q-release", "Release", th.Warning, func() { app.ReleaseQueue() }))
	}
	hdrParts = append(hdrParts, flushTextBtn("q-clear", "Clear all", th.Error, func() { app.ClearQueue() }))
	rows := []m.Node{
		m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	for i, qm := range msgs {
		if i >= maxVis {
			rows = append(rows, m.Text(
				fmt.Sprintf("+ %d more queued", len(msgs)-maxVis),
				m.NewStyle().FGColor(th.FGSecondary).NoWrapText(),
			))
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
			statusTag(th, tag, col),
			m.Text(oneLine(state.CleanText(qm.GetText()), textW), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).NoWrapText().Truncate()),
		}
		if canSteer {
			itemParts = append(itemParts, flushTextBtn("q-steer-"+id, "Steer", th.Primary, func() { app.SteerQueued(id) }))
		}
		itemParts = append(itemParts, flushTextBtn("q-rm-"+id, "Remove", th.Error, func() { app.RemoveQueued(id) }))
		rows = append(rows, m.HStack(itemParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("q-row-"+id))
	}
	return m.Box(m.Props{
		Key:   "chat-queue",
		Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
	}, cardBox(L, th, true, rows...)), len(rows) + 2
}

func renderAttachedStrip(attached []*agentv1.Staged, centerW int, L Layout, th m.Theme, app *state.App) (m.Node, int) {
	if len(attached) == 0 {
		return nil, 0
	}
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
	type chipEntry struct {
		node m.Node
		w    int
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
		itemW := m.StringWidth(label) + 2
		itemNode := m.HStack(
			m.Text(label, m.NewStyle().FGColor(th.FG).NoWrapText()),
			flushTextBtn(fmt.Sprintf("att-rm-%d-%s", i, attID), "×", th.Error, func() {
				if attID != "" {
					app.DetachAttachment(attID)
				}
			}),
		).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key(fmt.Sprintf("att-%d-%s", i, attID))
		chips = append(chips, chipEntry{node: itemNode, w: itemW})
	}
	if len(chips) == 0 {
		return nil, 0
	}

	const maxRows = 2
	hdrText := "Attached"
	hdrW := m.StringWidth(hdrText)
	var rows []m.Node
	var curNodes []m.Node
	curNodes = append(curNodes, m.Text(hdrText, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()))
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
					curNodes = append(curNodes, m.Text(fmt.Sprintf("+%d", rem), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
				}
				break
			}
			rows = append(rows, m.HStack(curNodes...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip()))
			curNodes = nil
			curW = 0
		}
		if len(curNodes) > 0 {
			curW += L.GapCol
		}
		curNodes = append(curNodes, ch.node)
		curW += ch.w
		placed = i + 1
	}
	if len(curNodes) > 0 {
		rows = append(rows, m.HStack(curNodes...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip()))
	}
	return m.Box(m.Props{
		Key:   "chat-attached",
		Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
	}, cardBox(L, th, true, rows...)), len(rows) + 2
}

func renderVoicePartialStrip(stage, partial string, centerW int, L Layout, th m.Theme, app *state.App) (m.Node, int) {
	if partial == "" {
		return nil, 0
	}
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)
	lbl := "● " + cmp.Or(stage, "Voice")
	textW := max(10, innerW-m.StringWidth(lbl)-8)
	row := m.HStack(
		m.Text(lbl, m.NewStyle().FGColor(th.Warning).Bold().NoWrapText().Fixed()),
		m.Text(oneLine(partial, textW), m.NewStyle().FGColor(th.FG).Italic().Grow(1).MinW(0).NoWrapText().Truncate()),
		flushTextBtn("voice-partial-stop", "Stop", th.Error, func() { app.StopVoice() }),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
	return m.Box(m.Props{
		Key:   "chat-voice-partial",
		Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 0, L.PaneX),
	}, cardBoxColored(L, th, th.Warning, true, row)), 3
}

func renderWelcome(L Layout, th m.Theme, link state.Link, effModel string, winW, availH int, openSetup, openProviders func()) m.Node {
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
	labelName := tc.GetName()
	preview := ""
	if lbls := tc.GetLabels(); len(lbls) > 0 && lbls[0] != nil {
		labelName = cmp.Or(state.CleanText(lbls[0].GetText()), state.CleanText(lbls[0].GetApp()), tc.GetName())
		preview = state.CleanText(lbls[0].GetPreview())
	}
	if preview == "" {
		preview = summarizeToolArgs(tc.GetShown(), tc.GetArguments())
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
		if total > 0 {
			rows = append(rows, m.Progress(m.ProgressProps{
				Value:       prog.GetProgress() / total,
				ShowPercent: true,
				Label:       state.CleanText(prog.GetMessage()),
			}))
		} else if prog.GetMessage() != "" {
			rows = append(rows, m.Spinner(m.SpinnerProps{Label: state.CleanText(prog.GetMessage())}))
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
	return m.HStack(btns...).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, 0).WrapItems())
}

func renderFailureCard(f *agentv1.Failure, L Layout, th m.Theme, runRemedy func(*agentv1.Remedy)) m.Node {
	rows := []m.Node{
		m.Text("Turn failed", m.NewStyle().FGColor(th.Error).Bold().NoWrapText()),
		m.Text(state.CleanText(f.GetMessage()), m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
	}
	if btns := renderRemedyButtons("fail-rem", f.GetRemedies(), m.RoleWarning, runRemedy, L); btns != nil {
		rows = append(rows, btns)
	}
	return cardBoxColored(L, th, th.Error, true, rows...)
}

func estimateWrapRows(widths []int, availW, gap int) int {
	if len(widths) == 0 {
		return 0
	}
	if availW <= 0 {
		return len(widths)
	}
	rows := 1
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
	app *state.App,
) (m.Node, int) {
	id := ap.GetId()
	dangerous := ap.GetSmartDenied()
	borderCol := th.Warning
	if dangerous {
		borderCol = th.Error
	}

	chromeH := 2 + L.GapBlock
	innerMaxH := max(4, maxH-chromeH)
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)

	title := cmp.Or(state.CleanText(ap.GetTitle()), "Approval required")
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
	denySubmit := func(reason string) {
		app.Deny(id, reason)
		setDenyReason("")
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
				onClick = func() {
					setDenyReason("")
					app.Approve(id, agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE)
				}
			case "session":
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-sess", ci), "Allow session", m.ButtonFlat, m.RoleDefault
				onClick = func() {
					setDenyReason("")
					app.Approve(id, agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION)
				}
			case "always":
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-always", ci), "Always", m.ButtonText, m.RoleDefault
				onClick = func() {
					setDenyReason("")
					app.Approve(id, agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS)
				}
			case "deny":
				hasDenyChoice = true
				btnID, defLbl, variant, role = fmt.Sprintf("ap-ch-%d-deny", ci), "Deny", denyVariant, m.RoleDanger
				onClick = func() { denySubmit(denyReason) }
			default:
				continue
			}
			lbl := cmp.Or(state.CleanText(ch.GetLabel()), defLbl)
			actions = append(actions, uiBtn(btnID, lbl, variant, role, false, onClick))
			actionWidths = append(actionWidths, m.StringWidth(lbl)+4)
		}
	}
	if len(actions) == 0 {
		hasDenyChoice = true
		denyBtn := uiBtn("ap-deny", "Deny", denyVariant, m.RoleDanger, false, func() { denySubmit(denyReason) })
		onceBtn := uiBtn("ap-once", "Allow once", onceVariant, m.RolePrimary, false, func() {
			setDenyReason("")
			app.Approve(id, agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE)
		})
		sessBtn := uiBtn("ap-sess", "Allow session", m.ButtonFlat, m.RoleDefault, false, func() {
			setDenyReason("")
			app.Approve(id, agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION)
		})
		alwaysBtn := uiBtn("ap-always", "Always", m.ButtonText, m.RoleDefault, false, func() {
			setDenyReason("")
			app.Approve(id, agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS)
		})
		if dangerous {
			actions = []m.Node{denyBtn, onceBtn, sessBtn}
			actionWidths = []int{8, 14, 17}
		} else {
			actions = []m.Node{onceBtn, sessBtn, alwaysBtn, denyBtn}
			actionWidths = []int{14, 17, 10, 8}
		}
	}

	actionRows := estimateWrapRows(actionWidths, innerW, L.GapInline)
	actionRow := m.HStack(actions...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems())
	var footerNode m.Node
	var footerH int
	if hasDenyChoice {
		footerGap := 1
		if innerMaxH <= 6 {
			footerGap = 0
		}
		footerH = 1 + footerGap + actionRows
		footerNode = m.VStack(
			m.Input(m.InputProps{
				ID:          "ap-deny-reason",
				Value:       &denyReason,
				Placeholder: "Optional reason for denying…",
				Rounded:     m.RadiusNone,
				OnChange:    setDenyReason,
				OnSubmit:    denySubmit,
				Style:       formInputStyle(th).WPct(100).MinW(0),
			}),
			actionRow,
		).Gap(footerGap).Style(m.NewStyle().WPct(100).Fixed())
	} else {
		footerH = actionRows
		footerNode = actionRow
	}

	body := []m.Node{hdrRow}
	midAvailH := max(0, innerMaxH-1-footerH)
	midActualH := 0
	if len(midNodes) > 0 && midAvailH > 0 {
		if midEstH > midAvailH {
			body = append(body, m.ScrollView(m.ScrollViewProps{
				ID:        "ap-preview-scroll-" + id,
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(midAvailH).Fixed(),
			}, m.VStack(midNodes...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))))
			midActualH = midAvailH
		} else {
			body = append(body, m.VStack(midNodes...).Gap(0).Style(m.NewStyle().WPct(100).MaxH(midAvailH).Clip()))
			midActualH = midEstH
		}
	}
	body = append(body, footerNode)

	totalH := min(maxH, chromeH+1+midActualH+footerH)
	return m.Box(m.Props{
		Key:   "chat-ask",
		Style: m.NewStyle().WPct(100).MaxH(maxH).Fixed().PadTRBL(0, L.PaneX, L.GapBlock, L.PaneX),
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
	centerW, maxH int,
	L Layout,
	th m.Theme,
	input string,
	setInput func(string),
	multiSel map[string]bool,
	setMultiSel func(map[string]bool),
	app *state.App,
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
	chromeH := 2 + L.GapBlock
	innerMaxH := max(4, maxH-chromeH)
	innerW := max(20, centerW-2*L.PaneX-2*L.CardX-2)

	batchID := qs.GetId()
	qid := cur.GetId()
	hdrTitle := cmp.Or(state.CleanText(qs.GetFrom()), "Question")
	var hdrRight []m.Node
	if len(allQs) > 1 {
		hdrRight = append(hdrRight, m.Text(
			fmt.Sprintf("Question %d of %d", curIdx, len(allQs)),
			m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed(),
		))
	}
	hdrRight = append(hdrRight, uiBtn("q-dismiss", "Dismiss", m.ButtonText, m.RoleDanger, false, func() {
		setInput("")
		setMultiSel(map[string]bool{})
		app.DismissQuestions(batchID)
	}))
	hdrRow := m.HStack(
		m.Text(hdrTitle, m.NewStyle().FGColor(th.Primary).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
		m.HStack(hdrRight...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))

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
				btns = append(btns, uiBtn(fmt.Sprintf("qch-%d", i), lbl, variant, m.RolePrimary, false, func() {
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
				btns = append(btns, uiBtn(fmt.Sprintf("qch-%d", i), lbl, variant, m.RolePrimary, false, func() {
					setInput("")
					setMultiSel(map[string]bool{})
					app.AnswerQuestion(batchID, qid, []string{val})
				}))
				btnWidths = append(btnWidths, m.StringWidth(lbl)+4)
			}
		}
		midNodes = append(midNodes, m.HStack(btns...).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, 0).WrapItems()))
		midEstH += 1 + estimateWrapRows(btnWidths, innerW, L.GapInline)
	}

	var footerRows []m.Node
	if cur.GetMultiSelect() && len(choices) > 0 && cur.GetClosed() {
		footerRows = append(footerRows, m.HStack(
			uiBtn("q-submit-multi", "Submit selection", m.ButtonSolid, m.RolePrimary, selectedCount == 0, func() {
				var vals []string
				for _, ch := range choices {
					if multiSel[ch] {
						vals = append(vals, ch)
					}
				}
				if len(vals) == 0 {
					return
				}
				setInput("")
				setMultiSel(map[string]bool{})
				app.AnswerQuestion(batchID, qid, vals)
			}),
		).Style(m.NewStyle().WPct(100)))
	}
	if !cur.GetClosed() {
		isMulti := cur.GetMultiSelect()
		submit := func(v string) {
			trimmed := strings.TrimSpace(v)
			var vals []string
			if isMulti {
				for _, ch := range choices {
					if multiSel[ch] {
						vals = append(vals, ch)
					}
				}
				if trimmed != "" {
					vals = append(vals, trimmed)
				}
			} else if trimmed != "" {
				vals = []string{trimmed}
			}
			if len(vals) == 0 {
				return
			}
			setInput("")
			setMultiSel(map[string]bool{})
			app.AnswerQuestion(batchID, qid, vals)
		}
		answerDisabled := strings.TrimSpace(input) == ""
		btnLabel := "Answer"
		placeholder := "Type your answer…"
		if isMulti {
			answerDisabled = selectedCount == 0 && strings.TrimSpace(input) == ""
			btnLabel = "Submit"
			if len(choices) > 0 {
				placeholder = "Optional custom answer…"
			}
		}
		footerRows = append(footerRows, m.HStack(
			m.Input(m.InputProps{
				ID:          "q-input",
				Value:       &input,
				Password:    cur.GetSecret(),
				Placeholder: placeholder,
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange:    setInput,
				OnSubmit:    submit,
				Style:       formInputStyle(th).Grow(1).MinW(0),
			}).Key("q-input-"+batchID+"-"+qid),
			uiBtn("q-answer", btnLabel, m.ButtonSolid, m.RolePrimary, answerDisabled, func() { submit(input) }),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
	}
	footerH := len(footerRows)

	body := []m.Node{hdrRow}
	midAvailH := max(0, innerMaxH-1-footerH)
	midActualH := 0
	if len(midNodes) > 0 && midAvailH > 0 {
		if midEstH > midAvailH {
			body = append(body, m.ScrollView(m.ScrollViewProps{
				ID:        "q-body-scroll-" + batchID + "-" + qid,
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(midAvailH).Fixed(),
			}, m.VStack(midNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))))
			midActualH = midAvailH
		} else {
			body = append(body, m.VStack(midNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).MaxH(midAvailH).Clip()))
			midActualH = midEstH
		}
	}
	if len(footerRows) > 0 {
		body = append(body, m.VStack(footerRows...).Gap(0).Style(m.NewStyle().WPct(100).Fixed()))
	}

	totalH := min(maxH, chromeH+1+midActualH+footerH)
	return m.Box(m.Props{
		Key:   "chat-ask",
		Style: m.NewStyle().WPct(100).MaxH(maxH).Fixed().PadTRBL(0, L.PaneX, L.GapBlock, L.PaneX),
	}, cardBoxColored(L, th, th.Primary, true, m.VStack(body...).Gap(0).Style(m.NewStyle().WPct(100)))), totalH
}

type inspectorOpts struct {
	layout           Layout
	theme            m.Theme
	active           state.SessionView
	procs            []*terminalv1.Process
	checkpoints      []*checkpointsv1.Checkpoint
	restoringHash    string
	onRequestRestore func(hash, short, reason string)
	widgets          []*extensionsv1.Widget
	openWids         []*state.ActiveWidget
	promptSize       *promptv1.SizeResponse
	subagentsPaused  bool
	onTogglePause    func(bool)
	steerSubID       string
	setSteerSubID    func(string)
	steerSubText     string
	setSteerSubText  func(string)
	onOpenTail       func(saID, saName string)
	tab              string
	setTab           func(string)
	app              *state.App
}

type widgetCardProps struct {
	layout      Layout
	theme       m.Theme
	ow          *state.ActiveWidget
	interactive bool
	cols        int
	app         *state.App
}

var widgetCardComp = m.Component(func(c *m.Ctx, p widgetCardProps) m.Node {
	th := p.theme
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
			OnClick: func(*m.MouseEvent) {
				if focus.Focus != nil {
					focus.Focus()
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Key == m.KeyTab || ev.Key == m.KeyBackTab {
					return
				}
				if wk := matrixKeyToWidgetKey(ev); wk != nil {
					ev.StopPropagation()
					ev.PreventDefault()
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
			m.Text(ow.Title, m.NewStyle().FGColor(titleCol).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
			flushTextBtn("close-w-"+key, "Close", th.FGSecondary, func() { p.app.CloseWidget(key) }),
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
					if focus.Focus != nil {
						focus.Focus()
					}
					go func() { _ = run.Press(k) }()
				}))
			}
			cardRows = append(cardRows, m.HStack(actBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, 0).WrapItems()))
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

func renderInspector(opts inspectorOpts) m.Node {
	L := opts.layout
	th := opts.theme
	inspInnerW := max(16, L.InspectorW-1-L.PaneX-L.ScrollGap-1)
	tabAvailW := max(16, L.InspectorW-1-2*L.PaneX)
	topPad := max(1, L.PaneY)
	tabRow, content, emptyNode := buildInspectorContent(opts, tabAvailW, inspInnerW)

	if emptyNode != nil {
		// Skip ScrollView wrapper for static empty message to avoid stray scrollbar artifacts.
		return m.Box(m.Props{
			Key: "chat-insp",
			Style: m.NewStyle().W(L.InspectorW).Fixed().HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border),
		},
			paneHeader(L, th, tabRow, nil),
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).Col().PadTRBL(topPad, L.PaneX, L.PaneY, L.PaneX)}, emptyNode),
		)
	}

	return m.Box(m.Props{
		Key: "chat-insp",
		Style: m.NewStyle().W(L.InspectorW).Fixed().HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderLeft).WithBorderColor(th.Border),
	},
		paneHeader(L, th, tabRow, nil),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).Col().PadTRBL(topPad, 0, L.PaneY, L.PaneX)},
			m.ScrollView(m.ScrollViewProps{
				ID:        "insp-scroll-" + opts.tab,
				Focusable: true,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, m.VStack(content...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))),
		),
	)
}

func buildInspectorContent(opts inspectorOpts, tabAvailW, inspInnerW int) (tabRow m.Node, content []m.Node, emptyNode m.Node) {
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
		tabBtns = append(tabBtns, flushTabBtn("insp-"+tb.id, tb.lbl, tab == tb.id, false, func() { setTab(tb.id) }))
	}
	tabGap := 2
	if tabsWidth(tabs, 2) > tabAvailW {
		tabGap = 1
	}
	tabRowSt := m.NewStyle().WPct(100).Grow(1).MinW(0).Align(m.AlignCenter).Clip()
	tabRow = m.HStack(tabBtns...).Gap(tabGap).Style(tabRowSt)

	switch tab {
	case "tasks":
		// Standing goal and wait barrier from SessionControl (falling back to State.Goal).
		wait := active.Control.GetWait()
		if goal != nil && goal.GetText() != "" {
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
			goalRows := []m.Node{
				m.HStack(
					microLabel(th, "Goal"),
					statusTag(th, goalMeta, gCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
				m.Text(state.CleanText(goal.GetText()), m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			}
			if pr := state.CleanText(goal.GetPausedReason()); pr != "" {
				goalRows = append(goalRows, m.Text("Paused: "+pr, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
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
				goalRows = append(goalRows, m.Text("Waiting: "+waitingText, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			if active.ID != "" {
				sid := active.ID
				runGoalRPC := func(title string, fn func(context.Context, agentv1connect.AgentServiceClient) (string, error)) {
					cli := app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
						defer cancel()
						said, err := fn(ctx, agentv1connect.NewAgentServiceClient(cli.Conn()))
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
				switch strings.ToLower(goal.GetStatus()) {
				case "paused":
					gBtns = append(gBtns, uiBtn("goal-resume", "Resume", m.ButtonFlat, m.RolePrimary, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient) (string, error) {
							resp, err := svc.ResumeGoal(ctx, &agentv1.ResumeGoalRequest{SessionId: sid})
							return resp.GetSaid(), err
						})
					}))
				case "active", "":
					gBtns = append(gBtns, uiBtn("goal-pause", "Pause", m.ButtonFlat, m.RoleWarning, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient) (string, error) {
							resp, err := svc.PauseGoal(ctx, &agentv1.PauseGoalRequest{SessionId: sid})
							return resp.GetSaid(), err
						})
					}))
				}
				if waitingText != "" {
					gBtns = append(gBtns, uiBtn("goal-unwait", "Unwait", m.ButtonFlat, m.RolePrimary, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient) (string, error) {
							resp, err := svc.UnwaitGoal(ctx, &agentv1.UnwaitGoalRequest{SessionId: sid})
							return resp.GetSaid(), err
						})
					}))
				}
				if !strings.EqualFold(goal.GetStatus(), "cleared") {
					gBtns = append(gBtns, uiBtn("goal-clear", "Clear", m.ButtonText, m.RoleDanger, false, func() {
						runGoalRPC("Goal", func(ctx context.Context, svc agentv1connect.AgentServiceClient) (string, error) {
							resp, err := svc.ClearGoal(ctx, &agentv1.ClearGoalRequest{SessionId: sid})
							return resp.GetSaid(), err
						})
					}))
				}
				if len(gBtns) > 0 {
					goalRows = append(goalRows, m.HStack(gBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, 0).WrapItems()))
				}
			}
			content = append(content, m.VStack(goalRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		}

		// Session automations (loops / heartbeats) from SessionControl.
		if autos := active.Control.GetAutomations(); len(autos) > 0 {
			autoRows := []m.Node{
				m.HStack(
					microLabel(th, "Automations"),
					m.Text(fmt.Sprintf("%d", len(autos)), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			}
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
				itemRows := []m.Node{
					m.HStack(
						m.Text(capitalizeASCII(aKind), m.NewStyle().FGColor(th.FG).Bold().NoWrapText().Fixed()),
						statusTag(th, aMeta, aCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
				}
				if prompt := state.CleanText(au.GetPrompt()); prompt != "" {
					itemRows = append(itemRows, m.Text(oneLine(prompt, max(16, inspInnerW*2)), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
				if active.ID != "" && len(au.GetActions()) > 0 {
					sid := active.ID
					var aBtns []m.Node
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
						aBtns = append(aBtns, flushTextBtn(fmt.Sprintf("auto-%d-%s", ai, actName), capitalizeASCII(actName), roleColor(th, role), func() {
							cli := app.Client()
							if cli == nil {
								return
							}
							go func() {
								ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
								defer cancel()
								resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Control(ctx, &agentv1.ControlRequest{
									SessionId:        sid,
									Action:           actionKey,
									ExpectedRevision: ctrlRev,
								})
								if err != nil {
									app.Notify("error", "Automation", state.ErrorMessage(err))
									return
								}
								if resp != nil && state.CleanText(resp.GetSaid()) != "" {
									app.Notify("info", "Automation", state.CleanText(resp.GetSaid()))
								}
							}()
						}))
					}
					if len(aBtns) > 0 {
						itemRows = append(itemRows, m.HStack(aBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems()))
					}
				}
				autoRows = append(autoRows, keyedNode(fmt.Sprintf("auto-%d-%s", ai, aKind), m.VStack(itemRows...).Gap(0)))
			}
			content = append(content, m.VStack(autoRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
		}

		// Todo checklist section.
		var todoRows []m.Node
		todos := active.Todos.GetTodos()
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
				row := m.Text(mark+" "+state.CleanText(td.GetContent()), txtSt)
				if td.GetParent() != "" {
					row = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2)}, row)
				}
				todoRows = append(todoRows, keyedNode(fmt.Sprintf("td-%d", i), row))
			}
		} else {
			todoRows = append(todoRows,
				microLabel(th, "Checklist"),
				m.Text("No tasks", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			)
		}
		content = append(content, m.VStack(todoRows...).Gap(0).Style(m.NewStyle().WPct(100)))

		// Subagents section with Pause / Resume Spawning and per-subagent Tail, Steer, Interrupt.
		var saRows []m.Node
		saHdrRight := m.Node(nil)
		if active.ID != "" {
			pauseLbl := "Pause Spawning"
			pauseRole := m.RoleWarning
			if subagentsPaused {
				pauseLbl = "Resume Spawning"
				pauseRole = m.RolePrimary
			}
			saHdrRight = uiBtn("subagent-pause-btn", pauseLbl, m.ButtonFlat, pauseRole, false, func() {
				onTogglePause(!subagentsPaused)
			})
		}
		if saHdrRight != nil {
			saRows = append(saRows, m.VStack(
				m.HStack(
					microLabel(th, "Subagents"),
					func() m.Node {
						if subagentsPaused {
							return statusTag(th, "Paused", th.Warning)
						}
						if len(active.Subagents) > 0 {
							return m.Text(fmt.Sprintf("%d", len(active.Subagents)), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
						}
						return nil
					}(),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
				saHdrRight,
			).Gap(0).Style(m.NewStyle().WPct(100)))
		} else {
			saRows = append(saRows, microLabel(th, "Subagents"))
		}

		if len(active.Subagents) == 0 {
			saRows = append(saRows, m.Text("No subagents", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		} else {
			for i, sa := range active.Subagents {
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
				}
				if detail := cmp.Or(state.CleanText(sa.GetFailureWords()), state.CleanText(sa.GetSummary()), state.CleanText(sa.GetText())); detail != "" {
					detCol := th.FGSecondary
					if sa.GetFailureWords() != "" {
						detCol = th.Error
					}
					itemNodes = append(itemNodes, m.Text(oneLine(detail, max(16, inspInnerW*2)), m.NewStyle().FGColor(detCol).WrapMode(m.WrapWord)))
				} else if sa.GetTool() != "" {
					toolLine := state.CleanText(sa.GetTool())
					if prev := state.CleanText(sa.GetPreview()); prev != "" {
						toolLine += ": " + oneLine(prev, max(10, inspInnerW-m.StringWidth(toolLine)-2))
					}
					itemNodes = append(itemNodes, m.Text(toolLine, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()))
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
					}
				}
				if active.ID != "" && saID != "" {
					sid := active.ID
					saLabel := name
					var saBtns []m.Node
					if opts.onOpenTail != nil {
						saBtns = append(saBtns, flushTextBtn("sa-tail-"+saID, "Tail", th.FGSecondary, func() {
							opts.onOpenTail(saID, saLabel)
						}))
					}
					if saActive {
						if opts.setSteerSubID != nil {
							steerLbl := "Steer"
							if opts.steerSubID == saID {
								steerLbl = "Cancel"
							}
							saBtns = append(saBtns, flushTextBtn("sa-steer-btn-"+saID, steerLbl, th.Primary, func() {
								if opts.steerSubID == saID {
									opts.setSteerSubID("")
									if opts.setSteerSubText != nil {
										opts.setSteerSubText("")
									}
								} else {
									opts.setSteerSubID(saID)
									if opts.setSteerSubText != nil {
										opts.setSteerSubText("")
									}
								}
							}))
						}
						saBtns = append(saBtns, flushTextBtn("sa-int-"+saID, "Interrupt", th.Error, func() {
							cli := app.Client()
							if cli == nil {
								return
							}
							go func() {
								ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
								defer cancel()
								resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Interrupt(ctx, &agentv1.InterruptRequest{
									SessionId:  sid,
									SubagentId: saID,
								})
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
					}
					if len(saBtns) > 0 {
						itemNodes = append(itemNodes, m.HStack(saBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems()))
					}
					if saActive && opts.steerSubID == saID && opts.setSteerSubText != nil {
						curText := opts.steerSubText
						submitSteer := func(val string) {
							trimmed := strings.TrimSpace(val)
							if trimmed == "" {
								return
							}
							opts.setSteerSubID("")
							opts.setSteerSubText("")
							cli := app.Client()
							if cli == nil {
								return
							}
							go func() {
								ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
								defer cancel()
								resp, err := agentv1connect.NewAgentServiceClient(cli.Conn()).Steer(ctx, &agentv1.SteerRequest{
									SessionId:  sid,
									SubagentId: saID,
									Text:       trimmed,
								})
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
						itemNodes = append(itemNodes, m.HStack(
							m.Input(m.InputProps{
								ID:          "sa-steer-in-" + saID,
								Value:       &curText,
								Placeholder: "Steer subagent…",
								AutoFocus:   true,
								Rounded:     m.RadiusNone,
								OnChange:    opts.setSteerSubText,
								OnSubmit:    submitSteer,
								Style:       formInputStyle(th).Grow(1).MinW(0),
							}),
							flushTextBtn("sa-steer-go-"+saID, "Send", th.Primary, func() { submitSteer(curText) }),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
					}
				}
				indent := min(max(0, int(sa.GetDepth())), 3) * 2
				saRows = append(saRows, keyedNode(
					fmt.Sprintf("sa-%d-%s", i, saID),
					m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, indent)}, m.VStack(itemNodes...).Gap(0)),
				))
			}
		}
		content = append(content, m.VStack(saRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))

	case "snaps":
		if len(checkpoints) == 0 {
			content = append(content, m.Text("No checkpoints", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		}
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
				actionNode = flushTextBtn("cp-"+hash, "Restore", th.Warning, func() {
					if onRequestRestore != nil {
						onRequestRestore(hash, short, reason)
					}
				})
			}
			content = append(content, m.HStack(
				m.Text(fmt.Sprintf("%s %s", short, m.Truncate(reason, reasonW, "…")), m.NewStyle().Grow(1).MinW(0).Truncate()),
				actionNode,
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("cp-row-"+hash))
		}

	case "procs":
		if len(procs) == 0 {
			content = append(content, m.Text("No background processes", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		}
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
				m.Text(m.Truncate(state.CleanText(pr.GetCommand()), cmdMaxW, "…"), m.NewStyle().Grow(1).MinW(0).Truncate()),
			}
			if running {
				hdrParts = append(hdrParts, flushTextBtn("kill-"+pid, "Kill", th.Error, func() {
					cli := app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
						defer cancel()
						resp, err := terminalv1connect.NewProcessServiceClient(cli.Conn()).Kill(ctx, &terminalv1.KillRequest{Id: pid})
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
			content = append(content, m.VStack(
				m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(statusLbl, m.NewStyle().FGColor(statusCol).WrapMode(m.WrapWord)),
			).Key("proc-"+pid))
		}

	case "widgets":
		widCols := max(20, inspInnerW-2*L.CardX-2)
		widgetByKey := make(map[string]*extensionsv1.Widget, len(widgets))
		for _, w := range widgets {
			if w != nil && w.GetKey() != "" {
				widgetByKey[w.GetKey()] = w
			}
		}
		openKeySet := make(map[string]bool, len(openWids))
		for _, ow := range openWids {
			key := ow.Key
			openKeySet[key] = true
			specWidget := widgetByKey[key]
			interactive := ow.Run != nil && specWidget != nil && specWidget.GetSpec().GetInput()
			content = append(content, widgetCardComp(widgetCardProps{
				layout:      L,
				theme:       th,
				ow:          ow,
				interactive: interactive,
				cols:        widCols,
				app:         app,
			}).Key("ow-"+key))
		}
		if len(widgets) > 0 {
			if len(openWids) == 0 {
				content = append(content, microLabel(th, "Available"))
			} else {
				content = append(content, m.Divider(m.DividerProps{Label: "Available"}))
			}
			for _, w := range widgets {
				widget := w
				wKey := widget.GetKey()
				wName := cmp.Or(state.CleanText(widget.GetSpec().GetId()), wKey)
				isOpen := openKeySet[wKey]
				btnLabel := "Open"
				btnClick := func() { app.OpenWidgetSized(widget, "", widCols) }
				if isOpen {
					btnLabel = "Close"
					btnClick = func() { app.CloseWidget(wKey) }
				}
				var rowNodes []m.Node
				rowNodes = append(rowNodes, m.HStack(
					m.Text(wName, m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
					uiBtn("toggle-w-"+wKey, btnLabel, m.ButtonFlat, m.RoleDefault, false, btnClick),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				if help := state.CleanText(widget.GetSpec().GetHelp()); help != "" {
					rowNodes = append(rowNodes, m.Text(oneLine(help, max(16, inspInnerW*2)), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
				content = append(content, keyedNode("avail-w-"+wKey, m.VStack(rowNodes...).Gap(0).Style(m.NewStyle().WPct(100))))
			}
		} else if len(openWids) == 0 {
			content = append(content, m.Text("No widgets", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		}

	default:
		infoGap := max(2, L.GapInline)
		infoKV := func(label, value string, valCol m.Color, singleLine bool) m.Node {
			valSt := m.NewStyle().Grow(1).MinW(0).FGColor(valCol)
			if singleLine {
				valSt = valSt.NoWrapText().Truncate()
			} else {
				valSt = valSt.WrapMode(m.WrapWord)
			}
			return m.HStack(
				m.Text(label, m.NewStyle().W(labelW).Fixed().FGColor(th.FGSecondary).NoWrapText()),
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
			if st != nil && st.GetDirectory() != "" {
				valMaxW := max(10, inspInnerW-labelW-infoGap)
				metaRows = append(metaRows, infoKV("Directory", truncateMiddle(abbreviateHome(st.GetDirectory()), valMaxW), th.FG, true))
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
			}
			if active.Rate > 0 {
				ctxRows = append(ctxRows, m.Text(fmt.Sprintf("%.1f tok/s · %.2fs", active.Rate, active.Latency), m.NewStyle().FGColor(th.FGSecondary)))
			}
			content = append(content, m.VStack(ctxRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		}
		if promptSize != nil && (promptSize.GetBytes() > 0 || promptSize.GetTools() > 0) {
			var psRows []m.Node
			psRows = append(psRows, microLabel(th, "Prompt"))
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
			emptyNode = m.Text("No active session", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
		}
	}

	return tabRow, content, emptyNode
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
// case-insensitive substring match and falling back to fuzzy subsequence positions.
func matchLabelRunes(labelRunes []rune, query string) []bool {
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

// renderAcLabel renders an autocomplete item label with matched query spans highlighted in RichText.
func renderAcLabel(label, query, kind string, labelW int, insertable, selected bool, th m.Theme) m.Node {
	boxSt := m.NewStyle().W(labelW).Fixed().NoWrapText().Truncate()
	if kind == "ref" {
		if colon := strings.IndexByte(query, ':'); colon >= 0 {
			prefix := query[:colon+1]
			if !strings.Contains(strings.ToLower(label), strings.ToLower(prefix)) {
				query = query[colon+1:]
			}
		}
	}
	labelRunes := []rune(label)
	matched := matchLabelRunes(labelRunes, query)
	if len(matched) == 0 {
		st := boxSt.FGColor(th.Primary).Bold()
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
	matchSt := m.NewStyle().FGColor(th.Primary).Bold().Underline()
	if selected {
		restSt = m.NewStyle().FGColor(th.FGHighlightStrong).Bold()
		matchSt = m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Underline()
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

func computeCompletedText(draft, kind string, from int, insert string) string {
	b := resolveCompletionStartByte(draft, kind, from)
	return draft[:b] + insert
}

func lookupSlashCommandMeta(line string, metaMap map[string]slashCmdMeta) slashCmdMeta {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return slashCmdMeta{}
	}
	if strings.ContainsAny(trimmed, " \t") {
		return slashCmdMeta{}
	}
	name := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
	return metaMap[name]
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
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	if maxChars > 1 && utf8.RuneCountInString(s) > maxChars {
		rs := []rune(s)
		return string(rs[:maxChars-1]) + "…"
	}
	return s
}

func clipText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "\n… (truncated)"
}

func humanChars(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk chars", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d chars", n)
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
		return strings.TrimSpace(title)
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

func helpCmdColWidth(vpInnerW int) int {
	if vpInnerW < helpTwoColMinW {
		return vpInnerW
	}
	if vpInnerW >= 96 {
		return min(36, max(24, vpInnerW*32/100))
	}
	return min(28, max(24, vpInnerW*32/100))
}

func helpCmdDescW(vpInnerW int, L Layout) int {
	if vpInnerW < helpTwoColMinW {
		return max(12, vpInnerW-L.GapCol)
	}
	cmdColW := helpCmdColWidth(vpInnerW)
	return max(16, vpInnerW-cmdColW-L.GapCol)
}

func helpCmdBottomGap(it chatItem, vpInnerW int, L Layout) int {
	if !it.NoBottomGap {
		return L.GapBlock
	}
	h := helpCmdBlockHeight(it, vpInnerW, L)
	if h >= 2 {
		return 1
	}
	return 0
}

func helpCmdBlockHeight(it chatItem, vpInnerW int, L Layout) int {
	if vpInnerW < helpTwoColMinW {
		cmdH := 1
		if it.Sub != "" {
			if m.StringWidth(it.Title)+1+m.StringWidth(it.Sub) > vpInnerW {
				cmdH = 1 + wrappedLines(it.Sub, max(8, vpInnerW-L.GapCol))
			}
		}
		if it.Text == "" {
			return cmdH
		}
		return cmdH + wrappedLines(it.Text, helpCmdDescW(vpInnerW, L))
	}
	cmdColW := helpCmdColWidth(vpInnerW)
	cmdH := 1
	if it.Sub != "" && m.StringWidth(it.Title)+1+m.StringWidth(it.Sub) > cmdColW {
		cmdH = 1 + wrappedLines(it.Sub, max(8, cmdColW-L.GapCol))
	}
	return max(cmdH, wrappedLines(it.Text, helpCmdDescW(vpInnerW, L)))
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
				m.Text(it.Text, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			),
		).Gap(0).Style(m.NewStyle().WPct(100))
	}
	cmdColW := helpCmdColWidth(vpInnerW)
	return m.HStack(
		renderHelpCmdHeader(it, cmdColW, L, th, true),
		m.Text(it.Text, m.NewStyle().Grow(1).MinW(0).FGColor(th.FG).WrapMode(m.WrapWord)),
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

	for i := range out {
		if out[i].Kind == itemHelpCmd && i+1 < len(out) && out[i+1].Kind != itemHelpCmd {
			out[i].NoBottomGap = false
		}
		if out[i].Kind == itemHelpHeading && i+1 < len(out) && out[i+1].Kind != itemHelpCmd {
			out[i].NoBottomGap = false
		}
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
			return min(30, wrappedLines(it.Text, max(16, w-3))+1+bottomGap)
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
			if txt := state.CleanText(it.Side.GetText()); txt != "" {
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
			h += wrappedLines(state.CleanText(it.Failure.GetMessage()), innerW)
			h += estimateRemedyButtonRows(it.Failure.GetRemedies(), innerW, L.GapInline)
		}
		return h + bottomGap
	case itemSignIn:
		innerW := max(16, w-2*L.CardX-2)
		h := 3
		if it.SignIn != nil {
			txt := state.CleanText(cmp.Or(it.SignIn.GetWords(), it.SignIn.GetRelogin(), it.SignIn.GetWhy()))
			h += wrappedLines(txt, innerW)
			if remRows := estimateRemedyButtonRows(it.SignIn.GetRemedies(), innerW, L.GapInline); remRows > 0 {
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
			txt := state.CleanText(cmp.Or(it.Exhausted.GetWords(), it.Exhausted.GetReason()))
			h += wrappedLines(txt, innerW)
			if remRows := estimateRemedyButtonRows(it.Exhausted.GetRemedies(), innerW, L.GapInline); remRows > 0 {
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

func estimateRemedyButtonRows(remedies []*agentv1.Remedy, availW, gap int) int {
	var widths []int
	for _, rem := range remedies {
		if rem == nil {
			continue
		}
		lbl := cmp.Or(state.CleanText(rem.GetLabel()), "Action")
		widths = append(widths, m.StringWidth(lbl)+4)
	}
	return estimateWrapRows(widths, availW, gap)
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
