package ui

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	memoryv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1/projectsv1connect"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

type wsProjectsDoneSeqs struct {
	projOK, projErr       uint64
	wtListOK, wtListErr   uint64
	wtAuditOK, wtAuditErr uint64
	wtOwnedOK, wtOwnedErr uint64
	tick                  uint64
}

type wsWtAuditState struct {
	dir    string
	resp   *worktreesv1.AuditResponse
	err    string
	unimpl bool
}

type wsWtListState struct {
	dir    string
	resp   *worktreesv1.ListResponse
	err    string
	unimpl bool
}

// =============================================================================
// Resources: Projects (Projects, Folders, and repo-scoped Git Worktrees)
// =============================================================================

var wsProjectsOnlyComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	activeSess := m.UseStore(c, p.app.Active)
	activeSessIDRef := m.UseRef(c, &wsAtomicString{})
	activeSessIDRef.Current.Store(activeSess.ID)
	projDone, updateProjDone := m.UseUpdater(c, wsProjectsDoneSeqs{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	projList, updateProjList := m.UseUpdater(c, (*projectsv1.ListResponse)(nil))
	setProjList := func(v *projectsv1.ListResponse) {
		updateProjList(func(*projectsv1.ListResponse) *projectsv1.ListResponse { return v })
	}
	projTree, updateProjTree := m.UseUpdater(c, (*projectsv1.TreeResponse)(nil))
	setProjTree := func(v *projectsv1.TreeResponse) {
		updateProjTree(func(*projectsv1.TreeResponse) *projectsv1.TreeResponse { return v })
	}
	projLoadingState, updateProjLoading := m.UseUpdater(c, wsBoolState{})
	projLoading := projLoadingState.val
	setProjLoading := func(v bool) { wsUpdateBool(updateProjLoading, nil, v) }
	projErrState, updateProjErr := m.UseUpdater(c, wsErrState{})
	projErr, projUnimpl := projErrState.err, projErrState.unimpl
	projSeqRef := m.UseRef(c, &atomic.Uint64{})
	projDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	projUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current

	cwd := ""
	if wd, err := os.Getwd(); err == nil {
		cwd = wd
	}
	wtDirState, updateWtDir := m.UseUpdater(c, wsStrState{})
	wtDir := wtDirState.val
	setWtDir := func(v string) { wsUpdateStr(updateWtDir, nil, v) }
	wtDirRef := m.UseRef(c, &wsAtomicString{})
	wtDirSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtDirMu := m.UseRef(c, &sync.Mutex{}).Current
	wtManualDirRef := m.UseRef(c, &atomic.Bool{})
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	projRollbackResyncState, updateProjRollbackResync := m.UseUpdater(c, wsBoolState{})
	projRollbackResync := projRollbackResyncState.val
	setProjRollbackResync := func(v bool) { wsUpdateBool(updateProjRollbackResync, nil, v) }
	treeRollbackResyncState, updateTreeRollbackResync := m.UseUpdater(c, wsBoolState{})
	treeRollbackResync := treeRollbackResyncState.val
	setTreeRollbackResync := func(v bool) { wsUpdateBool(updateTreeRollbackResync, nil, v) }
	wtRollbackResyncState, updateWtRollbackResync := m.UseUpdater(c, wsBoolState{})
	wtRollbackResync := wtRollbackResyncState.val
	setWtRollbackResync := func(v bool) { wsUpdateBool(updateWtRollbackResync, nil, v) }
	wtOwnedRollbackResyncState, updateWtOwnedRollbackResync := m.UseUpdater(c, wsBoolState{})
	wtOwnedRollbackResync := wtOwnedRollbackResyncState.val
	setWtOwnedRollbackResync := func(v bool) { wsUpdateBool(updateWtOwnedRollbackResync, nil, v) }
	projScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, projScrollRef, p.profile, profileSwitchSeq)
	wtAuditState, updateWtAudit := m.UseUpdater(c, wsWtAuditState{})
	setWtAudit := func(v wsWtAuditState) {
		updateWtAudit(func(wsWtAuditState) wsWtAuditState { return v })
	}
	wtListState, updateWtList := m.UseUpdater(c, wsWtListState{})
	setWtList := func(v wsWtListState) {
		updateWtList(func(wsWtListState) wsWtListState { return v })
	}
	wtOwned, updateWtOwned := m.UseUpdater(c, []*worktreesv1.OwnedTree(nil))
	setWtOwned := func(v []*worktreesv1.OwnedTree) {
		updateWtOwned(func([]*worktreesv1.OwnedTree) []*worktreesv1.OwnedTree { return v })
	}
	wtLoadingState, updateWtLoading := m.UseUpdater(c, wsBoolState{})
	wtLoading := wtLoadingState.val
	setWtLoading := func(v bool) { wsUpdateBool(updateWtLoading, nil, v) }
	wtAuditLoadingState, updateWtAuditLoading := m.UseUpdater(c, wsBoolState{})
	wtAuditLoading := wtAuditLoadingState.val
	setWtAuditLoading := func(v bool) { wsUpdateBool(updateWtAuditLoading, nil, v) }
	wtOwnedLoadingState, updateWtOwnedLoading := m.UseUpdater(c, wsBoolState{})
	wtOwnedLoading := wtOwnedLoadingState.val
	setWtOwnedLoading := func(v bool) { wsUpdateBool(updateWtOwnedLoading, nil, v) }
	wtSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtListDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtAuditDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtOwnedSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtOwnedDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	wtOwnedUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	type wsNewWtFormState struct {
		open     bool
		name     string
		creating bool
	}
	newWtForm, updateNewWtForm := m.UseUpdater(c, wsNewWtFormState{})
	newWtOpen := newWtForm.open
	newWtName := newWtForm.name
	newWtCreating := newWtForm.creating
	setNewWtOpen := func(v bool) {
		updateNewWtForm(func(cur wsNewWtFormState) wsNewWtFormState { cur.open = v; return cur })
	}
	setNewWtName := func(v string) {
		updateNewWtForm(func(cur wsNewWtFormState) wsNewWtFormState { cur.name = v; return cur })
	}
	setNewWtCreating := func(v bool) {
		updateNewWtForm(func(cur wsNewWtFormState) wsNewWtFormState { cur.creating = v; return cur })
	}
	wtFormInstRef := m.UseRef(c, &atomic.Uint64{})
	confirmDiscardWtState, updateConfirmDiscardWt := m.UseUpdater(c, wsConfirmTarget{})
	confirmDiscardWt := confirmDiscardWtState.target
	setConfirmDiscardWt := func(target, returnID string) {
		updateConfirmDiscardWt(func(wsConfirmTarget) wsConfirmTarget {
			return wsConfirmTarget{target: target, returnID: returnID}
		})
	}

	needWtFocusRef := m.UseRef(c, &atomic.Bool{})
	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	projPrimaryFocusRef := m.UseRef(c, &wsAtomicString{})
	focusedParsedWtBtnRef := m.UseRef(c, &wsAtomicString{})
	prevWtAuditRef := m.UseRef(c, (*worktreesv1.AuditResponse)(nil))
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
			d.tick++
			return d
		})
	}

	wtCreating := newWtCreating || busy.has("wt:create")
	closeNewWtWithFocus := func(wantFocus bool) {
		wtFormInstRef.Current.Add(1)
		if wantFocus {
			needWtFocusRef.Current.Store(true)
		}
		setNewWtOpen(false)
	}
	closeNewWt := func() { closeNewWtWithFocus(true) }
	cancelNewWt := func() {
		if newWtCreating || busy.hasLive("wt:create") {
			return
		}
		closeNewWt()
	}

	var wtAudit *worktreesv1.AuditResponse
	var wtAuditErr string
	var wtAuditUnimpl bool
	if wtAuditState.dir == wtDir {
		wtAudit = wtAuditState.resp
		wtAuditErr = wtAuditState.err
		wtAuditUnimpl = wtAuditState.unimpl
	}
	var wtList *worktreesv1.ListResponse
	var wtErr string
	var wtUnimpl bool
	if wtListState.dir == wtDir {
		wtList = wtListState.resp
		wtErr = wtListState.err
		wtUnimpl = wtListState.unimpl
	}
	wtRepo := cmp.Or(state.CleanText(wtAudit.GetRepo()), state.CleanText(wtList.GetRepo()), state.CleanText(wtDir))
	cleanWtRepo := wsCleanPath(wtRepo)
	wtTrees := wtAudit.GetTrees()
	wtExt := wtAudit.GetExternal()
	wtArchives := wtAudit.GetArchives()

	ownedByPath := make(map[string]*worktreesv1.OwnedTree, len(wtOwned))
	for _, ow := range wtOwned {
		if tr := ow.GetTree(); tr != nil {
			if cp := wsCleanPath(tr.GetPath()); cp != "" {
				ownedByPath[cp] = ow
			}
		}
	}
	seenWtPaths := make(map[string]bool)
	for _, tr := range wtTrees {
		if cp := wsCleanPath(tr.GetPath()); cp != "" {
			seenWtPaths[cp] = true
		}
	}
	for _, ex := range wtExt {
		if cp := wsCleanPath(ex.GetPath()); cp != "" {
			seenWtPaths[cp] = true
		}
	}
	var extraOwned []*worktreesv1.OwnedTree
	for _, ow := range wtOwned {
		tr := ow.GetTree()
		if tr == nil {
			continue
		}
		if cleanWtRepo != "" && wsCleanPath(tr.GetRepo()) != cleanWtRepo {
			continue
		}
		cp := wsCleanPath(tr.GetPath())
		if cp != "" && seenWtPaths[cp] {
			continue
		}
		if cp != "" {
			seenWtPaths[cp] = true
		}
		extraOwned = append(extraOwned, ow)
	}
	var parsedWtLines [][3]string
	for _, ln := range wtList.GetLines() {
		wPath, wCommit, wBranch := wsParseWorktreeLine(ln)
		if wPath == "" && wCommit == "" && wBranch == "" {
			continue
		}
		if cp := wsCleanPath(wPath); cp != "" {
			if seenWtPaths[cp] {
				continue
			}
			seenWtPaths[cp] = true
		}
		parsedWtLines = append(parsedWtLines, [3]string{wPath, wCommit, wBranch})
	}
	wtCount := len(wtTrees) + len(wtExt) + len(extraOwned) + len(parsedWtLines)

	activeConfirmDiscardWt := false
	if confirmDiscardWt != "" {
		for _, tr := range wtTrees {
			if cp := wsCleanPath(tr.GetPath()); cp != "" && cp == confirmDiscardWt {
				activeConfirmDiscardWt = true
				break
			}
		}
		if !activeConfirmDiscardWt {
			for _, ow := range extraOwned {
				if tr := ow.GetTree(); tr != nil && ow.GetPresent() {
					if cp := wsCleanPath(tr.GetPath()); cp != "" && cp == confirmDiscardWt {
						activeConfirmDiscardWt = true
						break
					}
				}
			}
		}
	}

	confirmDiscardBusy := activeConfirmDiscardWt && busy.hasLive("wt:"+confirmDiscardWt)

	m.UseEffect(c, func() m.Cleanup {
		if confirmDiscardWt != "" && !activeConfirmDiscardWt {
			stale := confirmDiscardWt
			updateConfirmDiscardWt(func(cur wsConfirmTarget) wsConfirmTarget {
				if cur.target == stale {
					return wsConfirmTarget{}
				}
				return cur
			})
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, stale, "__proj_scroll__")
			}
		}
		return nil
	}, wtAudit, wtList, wtDir, wtOwned, confirmDiscardWt, activeConfirmDiscardWt, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			needWtFocusRef.Current.Store(false)
			return nil
		}
		if !newWtOpen && needWtFocusRef.Current.Swap(false) {
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(cmp.Or(projPrimaryFocusRef.Current.Load(), "ws-proj-ref"))
			}
		}
		return nil
	}, newWtOpen, uiModalOpen)

	projFormOpen := newWtOpen || activeConfirmDiscardWt
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(projFormOpen)
		}
		return nil
	}, projFormOpen)

	prevNewWtOpenRef := m.UseRef(c, false)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevNewWtOpenRef.Current
		prevNewWtOpenRef.Current = newWtOpen
		if newWtOpen && !wasOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-wt-new-name")
		}
		return nil
	}, newWtOpen)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		switch {
		case activeConfirmDiscardWt:
			if !busy.hasLive("wt:" + confirmDiscardWt) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, confirmDiscardWt, cmp.Or(confirmDiscardWtState.returnID, "__proj_scroll__"))
				}
				setConfirmDiscardWt("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		case newWtOpen:
			if !newWtCreating && !busy.hasLive("wt:create") {
				closeNewWtWithFocus(focusEpoch.inPane())
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			projUnlocks.clear()
			wtUnlocks.clear()
			wtOwnedUnlocks.clear()
			projSeqRef.Current.Add(1)
			wtDirMu.Lock()
			wtSeqRef.Current.Add(1)
			wtDirSeqRef.Current.Add(1)
			wtDirRef.Current.Store("")
			wtDirMu.Unlock()
			wtOwnedSeqRef.Current.Add(1)
			wtFormInstRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	reloadOwnedWorktrees := func(sessID string, expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, wtOwnedSeqRef.Current)
		if !ok {
			return 0
		}
		keepOwned := func() bool {
			return wtOwnedSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		if sessID == "" {
			if !gate.valid(profGen) {
				for _, fn := range onDone {
					if fn != nil {
						fn()
					}
				}
				return 0
			}
			if keepOwned() {
				updateWtOwned(func(cur []*worktreesv1.OwnedTree) []*worktreesv1.OwnedTree {
					if !keepOwned() {
						return cur
					}
					return nil
				})
				wtOwnedUnlocks.runUpTo(seq)
			}
			for _, fn := range onDone {
				if fn != nil {
					fn()
				}
			}
			wsUpdateBool(updateWtOwnedLoading, keepOwned, false)
			wsUpdateBool(updateWtOwnedRollbackResync, keepOwned, false)
			if keepOwned() {
				wsStoreMaxU64(wtOwnedDoneSeqRef.Current, seq)
				updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
					if seq > d.wtOwnedOK {
						d.wtOwnedOK = seq
					}
					d.tick++
					return d
				})
			}
			return seq
		}
		cli := p.app.Client()
		if cli == nil {
			if keepOwned() {
				wtOwnedUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateWtOwnedLoading, keepOwned, false)
			wsUpdateBool(updateWtOwnedRollbackResync, keepOwned, false)
			if keepOwned() {
				wsStoreMaxU64(wtOwnedDoneSeqRef.Current, seq)
				updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
					if seq > d.wtOwnedErr {
						d.wtOwnedErr = seq
					}
					d.tick++
					return d
				})
			}
			return 0
		}
		if !gate.valid(profGen) {
			for _, fn := range onDone {
				if fn != nil {
					fn()
				}
			}
			return 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepOwned() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				wtOwnedUnlocks.runUpTo(seq)
				wsUpdateBool(updateWtOwnedLoading, keepOwned, false)
				wsUpdateBool(updateWtOwnedRollbackResync, func() bool {
					return keepOwned() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		var runOwnedDone func()
		if len(onDone) > 0 {
			var runOnce sync.Once
			runOwnedDone = func() {
				runOnce.Do(func() {
					for _, fn := range onDone {
						if fn != nil {
							fn()
						}
					}
				})
			}
			if gate.valid(profGen) {
				wtOwnedUnlocks.add(seq, runOwnedDone)
			} else {
				runOwnedDone()
			}
		}
		if !gate.valid(profGen) {
			if runOwnedDone != nil {
				runOwnedDone()
			}
			return 0
		}
		keepOwnedLoad := func() bool {
			return keepOwned() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateWtOwnedLoading, keepOwned, true)
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepOwned() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wtOwnedUnlocks.runUpTo(seq)
						wsUpdateBool(updateWtOwnedLoading, keepOwned, false)
						wsUpdateBool(updateWtOwnedRollbackResync, func() bool {
							return keepOwned() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepOwned() {
					wtOwnedUnlocks.runUpTo(seq)
					wsUpdateBool(updateWtOwnedLoading, keepOwned, false)
					if loadOK {
						wsStoreMaxU64(wtOwnedDoneSeqRef.Current, seq)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepOwnedLoad() {
								return d
							}
							if seq > d.wtOwnedOK {
								d.wtOwnedOK = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(wtOwnedDoneSeqRef.Current, seq)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepOwnedLoad() {
								return d
							}
							if seq > d.wtOwnedErr {
								d.wtOwnedErr = seq
							}
							d.tick++
							return d
						})
					}
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepOwned() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			or, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Owned(ctx, &worktreesv1.OwnedRequest{
				SessionId: sessID, Profile: reqProfile,
			})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepOwned() {
				return
			}
			if err != nil || or == nil {
				updateWtOwnedRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepOwned() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						return cur
					}
					if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
				loadFailed = true
				return
			}
			trees := or.GetTrees()
			updateWtOwned(func(cur []*worktreesv1.OwnedTree) []*worktreesv1.OwnedTree {
				if !keepOwnedLoad() {
					return cur
				}
				return trees
			})
			updateWtOwnedRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepOwned() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
					return cur
				}
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
				}
				return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
			})
			loadOK = true
		}()
		return seq
	}

	loadWorktrees := func(dir string, expectedGen uint64, onDone ...func()) (uint64, uint64) {
		wtDirMu.Lock()
		if wtDirRef.Current.Load() != dir {
			wtDirMu.Unlock()
			return 0, 0
		}
		profGen, seq, ok := gate.begin(expectedGen, wtSeqRef.Current)
		wtDirMu.Unlock()
		if !ok {
			return 0, 0
		}
		ownedSeq := reloadOwnedWorktrees(activeSessIDRef.Current.Load(), profGen)
		keepWt := func() bool {
			return wtSeqRef.Current.Load() == seq && gate.valid(profGen) && wtDirRef.Current.Load() == dir
		}
		cli := p.app.Client()
		if cli == nil {
			if keepWt() {
				wtUnlocks.runUpTo(seq)
			}
			updateWtList(func(cur wsWtListState) wsWtListState {
				if !keepWt() {
					return cur
				}
				if cur.dir != dir {
					return wsWtListState{dir: dir}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			updateWtAudit(func(cur wsWtAuditState) wsWtAuditState {
				if !keepWt() {
					return cur
				}
				if cur.dir != dir {
					return wsWtAuditState{dir: dir}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			wsUpdateBool(updateWtLoading, keepWt, false)
			wsUpdateBool(updateWtAuditLoading, keepWt, false)
			wsUpdateBool(updateWtRollbackResync, keepWt, false)
			if wtSeqRef.Current.Load() == seq && gate.valid(profGen) {
				wsStoreMaxU64(wtListDoneSeqRef.Current, seq)
				wsStoreMaxU64(wtAuditDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "wt", seq, false)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "wt_audit", seq, false)
				updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
					if seq > d.wtListErr {
						d.wtListErr = seq
					}
					if seq > d.wtAuditErr {
						d.wtAuditErr = seq
					}
					d.tick++
					return d
				})
			}
			return 0, ownedSeq
		}
		if !gate.valid(profGen) {
			for _, fn := range onDone {
				if fn != nil {
					fn()
				}
			}
			return 0, 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepWt() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				wtUnlocks.runUpTo(seq)
				wsUpdateBool(updateWtLoading, keepWt, false)
				wsUpdateBool(updateWtAuditLoading, keepWt, false)
				wsUpdateBool(updateWtRollbackResync, func() bool {
					return keepWt() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0, ownedSeq
		}
		var runAll func()
		if len(onDone) > 0 {
			var runOnce sync.Once
			runAll = func() {
				runOnce.Do(func() {
					for _, fn := range onDone {
						if fn != nil {
							fn()
						}
					}
				})
			}
			if ownedSeq > 0 {
				var rem atomic.Int32
				rem.Store(2)
				stepDone := func() {
					if rem.Add(-1) == 0 {
						runAll()
					}
				}
				if gate.valid(profGen) {
					wtUnlocks.add(seq, stepDone)
					if gate.valid(profGen) {
						wtOwnedUnlocks.add(ownedSeq, stepDone)
					} else {
						runAll()
					}
				} else {
					runAll()
				}
			} else {
				if gate.valid(profGen) {
					wtUnlocks.add(seq, runAll)
				} else {
					runAll()
				}
			}
		}
		if !gate.valid(profGen) {
			if runAll != nil {
				runAll()
			}
			return 0, 0
		}
		keepWtLoad := func() bool {
			return keepWt() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateWtLoading, keepWt, true)
		wsUpdateBool(updateWtAuditLoading, keepWt, true)
		if keepWtLoad() {
			updateWtList(func(cur wsWtListState) wsWtListState {
				if !keepWtLoad() {
					return cur
				}
				if cur.dir != dir {
					return wsWtListState{dir: dir}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			updateWtAudit(func(cur wsWtAuditState) wsWtAuditState {
				if !keepWtLoad() {
					return cur
				}
				if cur.dir != dir {
					return wsWtAuditState{dir: dir}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
		}

		conn := cli.Conn()
		appCtx := p.app.Context()
		var pairRem atomic.Int32
		pairRem.Store(2)
		var pairAborted atomic.Bool

		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					pairAborted.Store(true)
				}
				pairDone := pairRem.Add(-1) == 0
				if abortedForSwitch {
					if keepWt() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						if pairDone {
							wtUnlocks.runUpTo(seq)
						}
						wsUpdateBool(updateWtLoading, keepWt, false)
						wsUpdateBool(updateWtRollbackResync, func() bool {
							return keepWt() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if wtSeqRef.Current.Load() == seq && gate.valid(profGen) {
					if pairDone {
						wtUnlocks.runUpTo(seq)
					}
					wsUpdateBool(updateWtLoading, keepWt, false)
					if loadOK {
						wsStoreMaxU64(wtListDoneSeqRef.Current, seq)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepWtLoad() {
								return d
							}
							if seq > d.wtListOK {
								d.wtListOK = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(wtListDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "wt", seq, false)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepWtLoad() {
								return d
							}
							if seq > d.wtListErr {
								d.wtListErr = seq
							}
							d.tick++
							return d
						})
					}
					if pairDone && !pairAborted.Load() {
						updateWtRollbackResync(func(cur wsBoolState) wsBoolState {
							if !keepWt() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
								return cur
							}
							if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
								return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
							}
							return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
						})
					}
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepWt() {
				return
			}
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			listResp, listErr := worktreesv1connect.NewWorktreeServiceClient(conn).List(ctx, &worktreesv1.ListRequest{Directory: dir})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepWt() {
				return
			}
			if listErr != nil {
				msg, unimpl := wsErrMessage(listErr)
				updateWtList(func(cur wsWtListState) wsWtListState {
					if !keepWtLoad() {
						return cur
					}
					var prevResp *worktreesv1.ListResponse
					if cur.dir == dir {
						prevResp = cur.resp
					}
					return wsWtListState{dir: dir, resp: prevResp, err: msg, unimpl: unimpl}
				})
				loadFailed = true
				return
			}
			updateWtList(func(cur wsWtListState) wsWtListState {
				if !keepWtLoad() {
					return cur
				}
				return wsWtListState{dir: dir, resp: listResp}
			})
			loadOK = true
		}()

		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					pairAborted.Store(true)
				}
				pairDone := pairRem.Add(-1) == 0
				if abortedForSwitch {
					if keepWt() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						if pairDone {
							wtUnlocks.runUpTo(seq)
						}
						wsUpdateBool(updateWtAuditLoading, keepWt, false)
						wsUpdateBool(updateWtRollbackResync, func() bool {
							return keepWt() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if wtSeqRef.Current.Load() == seq && gate.valid(profGen) {
					if pairDone {
						wtUnlocks.runUpTo(seq)
					}
					wsUpdateBool(updateWtAuditLoading, keepWt, false)
					if loadOK {
						wsStoreMaxU64(wtAuditDoneSeqRef.Current, seq)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepWtLoad() {
								return d
							}
							if seq > d.wtAuditOK {
								d.wtAuditOK = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(wtAuditDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "wt_audit", seq, false)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepWtLoad() {
								return d
							}
							if seq > d.wtAuditErr {
								d.wtAuditErr = seq
							}
							d.tick++
							return d
						})
					}
					if pairDone && !pairAborted.Load() {
						updateWtRollbackResync(func(cur wsBoolState) wsBoolState {
							if !keepWt() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
								return cur
							}
							if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
								return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
							}
							return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
						})
					}
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepWt() {
				return
			}
			ctx, cancel := context.WithTimeout(appCtx, 25*time.Second)
			defer cancel()
			auditResp, auditErr := worktreesv1connect.NewWorktreeServiceClient(conn).Audit(ctx, &worktreesv1.AuditRequest{
				Directory: dir,
				Profile:   reqProfile,
			})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepWt() {
				return
			}
			if auditErr != nil {
				msg, unimpl := wsErrMessage(auditErr)
				updateWtAudit(func(cur wsWtAuditState) wsWtAuditState {
					if !keepWtLoad() {
						return cur
					}
					var prevResp *worktreesv1.AuditResponse
					if cur.dir == dir {
						prevResp = cur.resp
					}
					return wsWtAuditState{dir: dir, resp: prevResp, err: msg, unimpl: unimpl}
				})
				loadFailed = true
				return
			}
			updateWtAudit(func(cur wsWtAuditState) wsWtAuditState {
				if !keepWtLoad() {
					return cur
				}
				return wsWtAuditState{dir: dir, resp: auditResp}
			})
			loadOK = true
		}()
		return seq, ownedSeq
	}

	switchWtDir := func(dir string, manual bool, expectedGen uint64) {
		profGen, _, ok := gate.begin(expectedGen, nil)
		if !ok || !gate.valid(profGen) {
			return
		}
		wtDirMu.Lock()
		if !gate.valid(profGen) || (!manual && wtManualDirRef.Current.Load()) {
			wtDirMu.Unlock()
			return
		}
		if manual {
			wtManualDirRef.Current.Store(true)
		}
		dirSeq := wtDirSeqRef.Current.Add(1)
		wtSeq := wtSeqRef.Current.Add(1)
		wtDirRef.Current.Store(dir)
		wtDirMu.Unlock()
		if wtSeqRef.Current.Load() == wtSeq && gate.valid(profGen) {
			wtUnlocks.runUpTo(wtSeq)
		}
		dirValid := func() bool {
			return wtDirSeqRef.Current.Load() == dirSeq && gate.valid(profGen) && (manual || !wtManualDirRef.Current.Load())
		}
		if !dirValid() {
			return
		}
		wsUpdateStr(updateWtDir, dirValid, dir)
		updateWtAudit(func(cur wsWtAuditState) wsWtAuditState {
			if !dirValid() {
				return cur
			}
			if dir != "" && cur.dir == dir {
				cur.err = ""
				cur.unimpl = false
				return cur
			}
			return wsWtAuditState{dir: dir}
		})
		updateWtList(func(cur wsWtListState) wsWtListState {
			if !dirValid() {
				return cur
			}
			if dir != "" && cur.dir == dir {
				cur.err = ""
				cur.unimpl = false
				return cur
			}
			return wsWtListState{dir: dir}
		})
		updateConfirmDiscardWt(func(cur wsConfirmTarget) wsConfirmTarget {
			if !dirValid() {
				return cur
			}
			return wsConfirmTarget{}
		})
		if dirValid() {
			loadWorktrees(dir, profGen)
		}
	}

	reloadProjects := func(triggerWorktrees bool, expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, projSeqRef.Current)
		if !ok {
			return 0
		}
		keepProj := func() bool {
			return projSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepProj() {
				projUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateProjLoading, keepProj, false)
			wsUpdateBool(updateProjRollbackResync, keepProj, false)
			wsUpdateBool(updateTreeRollbackResync, keepProj, false)
			if keepProj() {
				wsUpdateErr(updateProjErr, keepProj, "", false)
				wsStoreMaxU64(projDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "proj", seq, false)
				updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
					if seq > d.projErr {
						d.projErr = seq
					}
					d.tick++
					return d
				})
			}
			if triggerWorktrees && gate.valid(profGen) {
				loadWorktrees(wtDirRef.Current.Load(), profGen)
			}
			return 0
		}
		if !gate.valid(profGen) {
			return 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				projUnlocks.runUpTo(seq)
				wsUpdateBool(updateProjLoading, keepProj, false)
				wsUpdateBool(updateProjRollbackResync, func() bool {
					return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
				wsUpdateBool(updateTreeRollbackResync, func() bool {
					return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
				if triggerWorktrees {
					wsUpdateBool(updateWtRollbackResync, func() bool {
						return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
					}, true)
				}
			}
			return 0
		}
		for _, fn := range onDone {
			projUnlocks.add(seq, fn)
		}
		keepProjLoad := func() bool {
			return keepProj() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		reqSess := activeSessIDRef.Current.Load()
		wsUpdateBool(updateProjLoading, keepProj, true)
		if keepProjLoad() {
			wsUpdateErr(updateProjErr, keepProjLoad, "", false)
		}
		go func() {
			var listOK atomic.Bool
			var listFailed atomic.Bool
			var switchAborted atomic.Bool
			var treeSwitchAborted atomic.Bool
			defer func() {
				abortedForSwitch := switchAborted.Load() || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				treeAborted := treeSwitchAborted.Load() || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						projUnlocks.runUpTo(seq)
						wsUpdateBool(updateProjLoading, keepProj, false)
						wsUpdateBool(updateProjRollbackResync, func() bool {
							return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
						if treeAborted {
							wsUpdateBool(updateTreeRollbackResync, func() bool {
								return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
							}, true)
						}
						if triggerWorktrees {
							wsUpdateBool(updateWtRollbackResync, func() bool {
								return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
							}, true)
						}
					}
					return
				}
				if keepProj() {
					projUnlocks.runUpTo(seq)
					wsUpdateBool(updateProjLoading, keepProj, false)
					if listOK.Load() {
						wsStoreMaxU64(projDoneSeqRef.Current, seq)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepProjLoad() {
								return d
							}
							if seq > d.projOK {
								d.projOK = seq
							}
							d.tick++
							return d
						})
					} else if listFailed.Load() {
						wsStoreMaxU64(projDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "proj", seq, false)
						updateProjDone(func(d wsProjectsDoneSeqs) wsProjectsDoneSeqs {
							if !keepProjLoad() {
								return d
							}
							if seq > d.projErr {
								d.projErr = seq
							}
							d.tick++
							return d
						})
					}
					updateProjRollbackResync(func(cur wsBoolState) wsBoolState {
						if !keepProj() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
							return cur
						}
						if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
						}
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
					})
					if treeAborted {
						wsUpdateBool(updateTreeRollbackResync, func() bool {
							return keepProj() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					} else {
						updateTreeRollbackResync(func(cur wsBoolState) wsBoolState {
							if !keepProj() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
								return cur
							}
							if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
								return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
							}
							return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
						})
					}
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted.Store(true)
				treeSwitchAborted.Store(true)
				return
			}
			if !keepProj() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := projectsv1connect.NewProjectServiceClient(cli.Conn())
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if !keepProj() {
					return
				}
				lr, err := svc.List(ctx, &projectsv1.ListRequest{Profile: reqProfile, Session: reqSess})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if !keepProj() {
					return
				}
				if err != nil {
					msg, unimpl := wsErrMessage(err)
					wsUpdateErr(updateProjErr, keepProjLoad, msg, unimpl)
					listFailed.Store(true)
					if triggerWorktrees && keepProjLoad() {
						curDir := wtDirRef.Current.Load()
						dir := cmp.Or(curDir, cwd)
						if dir != "" {
							if dir != curDir {
								if !wtManualDirRef.Current.Load() && wtDirRef.Current.Load() == curDir && keepProjLoad() {
									switchWtDir(dir, false, profGen)
								}
							} else if wtDirRef.Current.Load() == dir && keepProjLoad() {
								loadWorktrees(dir, profGen)
							}
						}
					}
					return
				}
				updateProjList(func(cur *projectsv1.ListResponse) *projectsv1.ListResponse {
					if !keepProjLoad() {
						return cur
					}
					return lr
				})
				wsUpdateErr(updateProjErr, keepProjLoad, "", false)
				listOK.Store(true)
				curDir := wtDirRef.Current.Load()
				dir := curDir
				if curDir == "" || !wtManualDirRef.Current.Load() {
					if lr != nil {
						if folder := lr.GetFolder(); folder != "" {
							dir = folder
						} else if curDir == "" && len(lr.GetProjects()) > 0 && len(lr.GetProjects()[0].GetFolders()) > 0 {
							dir = lr.GetProjects()[0].GetFolders()[0].GetPath()
						}
					}
					if dir == "" {
						dir = cwd
					}
				}
				if dir != "" && keepProjLoad() {
					if dir != curDir {
						if !wtManualDirRef.Current.Load() && wtDirRef.Current.Load() == curDir && keepProjLoad() {
							switchWtDir(dir, false, profGen)
						}
					} else if triggerWorktrees && wtDirRef.Current.Load() == dir && keepProjLoad() {
						loadWorktrees(dir, profGen)
					}
				}
			}()
			go func() {
				defer wg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					treeSwitchAborted.Store(true)
					return
				}
				if !keepProj() {
					return
				}
				tr, terr := svc.Tree(ctx, &projectsv1.TreeRequest{Profile: reqProfile})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					treeSwitchAborted.Store(true)
					return
				}
				if terr == nil && keepProjLoad() {
					updateProjTree(func(cur *projectsv1.TreeResponse) *projectsv1.TreeResponse {
						if !keepProjLoad() {
							return cur
						}
						return tr
					})
				}
			}()
			wg.Wait()
		}()
		return seq
	}

	projScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			projUnlocks.clear()
			wtUnlocks.clear()
			wtOwnedUnlocks.clear()
			projSeqRef.Current.Add(1)
			wtOwnedSeqRef.Current.Add(1)
			wtDirMu.Lock()
			wtSeqRef.Current.Add(1)
			wtDirSeqRef.Current.Add(1)
			wtManualDirRef.Current.Store(false)
			wtDirRef.Current.Store("")
			wtDirMu.Unlock()
			setWtDir("")
			setProjList(nil)
			setProjTree(nil)
			wsUpdateErr(updateProjErr, nil, "", false)
			setProjLoading(false)
			setWtAudit(wsWtAuditState{})
			setWtList(wsWtListState{})
			setWtOwned(nil)
			setWtLoading(false)
			setWtAuditLoading(false)
			setWtOwnedLoading(false)
			needWtFocusRef.Current.Store(false)
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			focusedParsedWtBtnRef.Current.Store("")
			prevWtAuditRef.Current = nil
			wtFormInstRef.Current.Add(1)
			updateNewWtForm(func(wsNewWtFormState) wsNewWtFormState { return wsNewWtFormState{} })
			setConfirmDiscardWt("", "")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setProjRollbackResync(false)
		setTreeRollbackResync(false)
		setWtRollbackResync(false)
		setWtOwnedRollbackResync(false)
		reloadProjects(true, 0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		reloadOwnedWorktrees(activeSess.ID, 0)
		return nil
	}, activeSess.ID)

	m.UseEffect(c, func() m.Cleanup {
		if projScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		anyResync := projRollbackResync || treeRollbackResync || wtRollbackResync || wtOwnedRollbackResync
		if !rollbackChanged && !anyResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		projUnloaded := projSeqRef.Current.Load() == 0 || projDoneSeqRef.Current.Load() < projSeqRef.Current.Load() || projTree == nil
		needProj := projRollbackResync || treeRollbackResync || (rollbackChanged && (projUnloaded || projLoading))
		curWtDir := wtDirRef.Current.Load()
		wtUnloaded := curWtDir != "" && (wtSeqRef.Current.Load() == 0 || wtListDoneSeqRef.Current.Load() < wtSeqRef.Current.Load() || wtAuditDoneSeqRef.Current.Load() < wtSeqRef.Current.Load())
		needWt := curWtDir != "" && (wtRollbackResync || (rollbackChanged && (wtUnloaded || wtLoading || wtAuditLoading)))
		curSess := activeSessIDRef.Current.Load()
		ownedUnloaded := curSess != "" && (wtOwnedSeqRef.Current.Load() == 0 || wtOwnedDoneSeqRef.Current.Load() < wtOwnedSeqRef.Current.Load())
		needOwned := curSess != "" && (wtOwnedRollbackResync || (rollbackChanged && (ownedUnloaded || wtOwnedLoading)))
		if needProj {
			setProjRollbackResync(false)
			setTreeRollbackResync(false)
			triggerWt := needWt || curWtDir == ""
			if triggerWt || wtRollbackResync {
				setWtRollbackResync(false)
			}
			if triggerWt || needOwned || wtOwnedRollbackResync {
				setWtOwnedRollbackResync(false)
			}
			reloadProjects(triggerWt, 0)
			if needOwned && !triggerWt {
				reloadOwnedWorktrees(curSess, 0)
			}
		} else if needWt {
			setWtRollbackResync(false)
			setWtOwnedRollbackResync(false)
			loadWorktrees(curWtDir, 0)
		} else if needOwned {
			if wtRollbackResync {
				setWtRollbackResync(false)
			}
			setWtOwnedRollbackResync(false)
			reloadOwnedWorktrees(curSess, 0)
		} else {
			if wtRollbackResync {
				setWtRollbackResync(false)
			}
			if wtOwnedRollbackResync {
				setWtOwnedRollbackResync(false)
			}
		}
		return nil
	}, rollbackSeq, projRollbackResync, treeRollbackResync, wtRollbackResync, wtOwnedRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	sessCounts := make(map[string]int32)
	listedIDs := make(map[string]bool)
	for _, tn := range projTree.GetProjects() {
		if tn.GetId() != "" {
			sessCounts[tn.GetId()] = tn.GetCount()
		}
		if tn.GetPath() != "" {
			sessCounts[tn.GetPath()] = tn.GetCount()
		}
		if tn.GetLabel() != "" {
			sessCounts[strings.ToLower(tn.GetLabel())] = tn.GetCount()
		}
	}

	contentW := effW
	if contentW <= 0 || contentW > L.MaxFormW {
		contentW = L.MaxFormW
	}
	wsRowGap := L.GapCol
	if contentW > 0 && contentW < 60 {
		wsRowGap = L.GapInline
	}

	projects := projList.GetProjects()
	activeProj := projList.GetActive()
	firstProjBtn := ""
	mountedProjBtns := make(map[string]bool)
	projCardInnerW := max(24, contentW-2*L.PaneX-2*L.CardX-2)
	projCardsH := 0
	var bodyNodes []m.Node
	var projCards []m.Node
	for _, item := range projects {
		pr := item
		slug := cmp.Or(pr.GetSlug(), pr.GetId())
		listedIDs[pr.GetId()] = true
		listedIDs[slug] = true
		isActive := activeProj != "" && (activeProj == slug || activeProj == pr.GetId())
		cnt := sessCounts[pr.GetId()]
		if cnt == 0 {
			cnt = sessCounts[slug]
		}
		if cnt == 0 {
			cnt = sessCounts[strings.ToLower(pr.GetName())]
		}
		mainPath := ""
		var folderLines []m.Node
		for idx, fd := range pr.GetFolders() {
			if idx == 0 {
				mainPath = fd.GetPath()
			}
			if cnt == 0 && fd.GetPath() != "" {
				cnt = sessCounts[fd.GetPath()]
			}
			fTxt := wsShortHomePath(state.CleanText(fd.GetPath()))
			if fd.GetLabel() != "" {
				fTxt = state.CleanText(fd.GetLabel()) + ": " + fTxt
			}
			fCol := th.FGSecondary
			if fd.GetMissing() {
				fTxt += " (missing)"
				fCol = th.Warning
			}
			folderLines = append(folderLines, m.Text(fTxt, m.NewStyle().FGColor(fCol).Truncate()).Key(fmt.Sprintf("proj-dir-%d", idx)))
		}

		var pActs []m.Node
		var pActLabels []string
		if !isActive {
			projScope := "proj:" + slug
			projBusy := busy.has(projScope)
			projUseLoading := busy.is(projScope, "use")
			if !projBusy || projUseLoading {
				mountedProjBtns["ws-proj-use-"+slug] = true
			}
			if !projBusy && firstProjBtn == "" {
				firstProjBtn = "ws-proj-use-" + slug
			}
			pActLabels = append(pActLabels, "Use")
			pActs = append(pActs, wsKeyNode("proj-use", uiBtnLoading("ws-proj-use-"+slug, "Use", m.ButtonFlat, m.RolePrimary, projBusy, projUseLoading, func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, "Projects")
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock(projScope, "use")
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-proj-use-" + slug)
				reqProfile := p.profile
				reqSwitchSeq := profileSwitchSeq
				reqSess := activeSess.ID
				go func() {
					handedOff := false
					defer func() {
						if !handedOff {
							unlock()
						}
					}()
					if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						return
					}
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := projectsv1connect.NewProjectServiceClient(cli.Conn()).Use(ctx, &projectsv1.UseRequest{
						Profile: reqProfile, Project: slug, Session: reqSess,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", "Projects", state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", "Projects", cmp.Or(state.CleanText(resp.GetMessage()), "Active project updated."))
						waitSeq := reloadProjects(true, profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "__proj_scroll__",
									waitKey:       "proj",
									waitSeq:       waitSeq,
									waitBusyScope: projScope,
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateProjRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						wsMarkMutationRollbackResync(updateWtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if mainPath != "" {
			mp := mainPath
			if cleanWtRepo != "" && wsCleanPath(mp) == cleanWtRepo {
				pActLabels = append(pActLabels, "Showing")
				pActs = append(pActs, m.Text("Showing", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()).Key("proj-wt-showing"))
			} else {
				if !confirmDiscardBusy {
					mountedProjBtns["ws-proj-wt-"+slug] = true
					if firstProjBtn == "" {
						firstProjBtn = "ws-proj-wt-" + slug
					}
				}
				pActLabels = append(pActLabels, "Worktrees")
				pActs = append(pActs, wsKeyNode("proj-wt", uiBtn("ws-proj-wt-"+slug, "Worktrees", m.ButtonFlat, m.RoleDefault, confirmDiscardBusy, func() {
					if activeConfirmDiscardWt && busy.hasLive("wt:"+confirmDiscardWt) {
						return
					}
					if wsOffline(p.app) {
						wsNotifyOffline(p.app, "Worktrees")
						return
					}
					setPendingFocus(&wsPendingFocus{
						originID: "ws-proj-wt-" + slug,
						target:   "__proj_scroll__",
					})
					switchWtDir(mp, true, 0)
				})))
			}
		}

		pLines := []m.Node{
			m.HStack(
				m.Text(cmp.Or(state.CleanText(pr.GetName()), slug), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				m.Text(wsPlural(int(cnt), "session", "sessions"), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				func() m.Node {
					if isActive {
						return statusTag(th, "Active", th.Success)
					}
					return nil
				}(),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("proj-hdr"),
		}
		cardH := 2 + 1 + len(folderLines)
		pLines = append(pLines, folderLines...)
		if len(pr.GetBoards()) > 0 {
			cardH++
			pLines = append(pLines, m.Text("Boards: "+strings.Join(pr.GetBoards(), ", "), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("proj-boards"))
		}
		if len(pActs) > 0 {
			cardH += 1 + wsWrapChipRows(projCardInnerW, pActLabels, L.GapInline, L.GapWrapY)
			pLines = append(pLines, wsKeyNode("proj-acts", wsCardActionRow(L, pActs...)))
		}
		projCardsH += cardH
		bCol := th.Border
		if isActive {
			bCol = th.Success
		}
		projCards = append(projCards, wsKeyed("proj-"+slug, cardBoxColored(L, th, bCol, true, pLines...)))
	}

	var autoNodes []*projectsv1.TreeNode
	for _, tn := range projTree.GetProjects() {
		if !listedIDs[tn.GetId()] && tn.GetPath() != "" {
			autoNodes = append(autoNodes, tn)
		}
	}

	projEmptyMsg := wsOfflineEmpty(p.app, "No folders")
	if projErr != "" && (len(projCards) > 0 || len(autoNodes) > 0) {
		bodyNodes = append(bodyNodes, wsKeyNode("ws-proj-err", wsEmptyOrErr(th, false, "", projErr, projUnimpl, "")))
	}
	if len(projCards) > 0 {
		bodyNodes = append(bodyNodes, wsKeyNode("ws-proj-list", editorialSection(L,
			microLabel(th, wsMicroCountLabel("Projects", len(projects))),
			m.VStack(projCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)))
	} else if len(autoNodes) == 0 {
		bodyNodes = append(bodyNodes, m.VStack(
			microLabel(th, "Folders"),
			wsEmptyOrErr(th, projLoading, "Loading projects…", projErr, projUnimpl, projEmptyMsg),
		).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-proj-empty"))
	}

	if len(autoNodes) > 0 {
		if len(bodyNodes) > 0 {
			bodyNodes = append(bodyNodes, m.Divider().Key("ws-proj-folders-div"))
		}
		wsRows := []m.Node{wsKeyNode("ws-proj-folders-lbl", microLabel(th, wsMicroCountLabel("Folders", len(autoNodes))))}
		for _, item := range autoNodes {
			tn := item
			path := tn.GetPath()
			shortPath := wsShortHomePath(state.CleanText(path))
			var wtAction m.Node
			if cleanWtRepo != "" && wsCleanPath(path) == cleanWtRepo {
				if len(autoNodes)+len(projCards) > 1 {
					wtAction = m.Text("Showing", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
				}
			} else {
				if !confirmDiscardBusy {
					mountedProjBtns["ws-auto-wt-"+tn.GetId()] = true
					if firstProjBtn == "" {
						firstProjBtn = "ws-auto-wt-" + tn.GetId()
					}
				}
				wtAction = uiBtn("ws-auto-wt-"+tn.GetId(), "Worktrees", m.ButtonText, m.RolePrimary, confirmDiscardBusy, func() {
					if activeConfirmDiscardWt && busy.hasLive("wt:"+confirmDiscardWt) {
						return
					}
					if wsOffline(p.app) {
						wsNotifyOffline(p.app, "Worktrees")
						return
					}
					setPendingFocus(&wsPendingFocus{
						originID: "ws-auto-wt-" + tn.GetId(),
						target:   "__proj_scroll__",
					})
					switchWtDir(path, true, 0)
				})
			}
			rowCells := []m.Node{
				m.Text(cmp.Or(state.CleanText(tn.GetLabel()), shortPath), m.NewStyle().FGColor(th.FG).Bold().W(wsCompactLabelColW).Fixed().NoWrapText().Truncate()),
				m.Text(shortPath, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				m.Text(wsPlural(int(tn.GetCount()), "session", "sessions"), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			}
			if wtAction != nil {
				rowCells = append(rowCells, wtAction)
			}
			wsRows = append(wsRows, m.HStack(rowCells...).Gap(wsRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("tn-"+tn.GetId()))
		}
		bodyNodes = append(bodyNodes, m.VStack(wsRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-proj-folders"))
	}

	isWtItemScope := func(s string) bool {
		return (strings.HasPrefix(s, "wt:") && s != "wt:prune") || strings.HasPrefix(s, "wta:")
	}
	isWtPruneScope := func(s string) bool {
		return s == "wt:prune"
	}
	wtPruneBusy := busy.has("wt:prune")
	anyWtItemBusy := busy.hasAny(isWtItemScope)

	renderFormInst := wtFormInstRef.Current.Load()
	createWorktree := func(originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		if newWtCreating || busy.hasLive("wt:create") || busy.hasLive("wt:prune") || wtFormInstRef.Current.Load() != renderFormInst {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Worktrees")
			return
		}
		dir := strings.TrimSpace(wtDir)
		if dir == "" {
			p.app.Notify("warning", "Worktrees", "Select a repository folder first.")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLockUnless("wt:create", dir, isWtPruneScope)
		if !ok {
			return
		}
		if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || wtFormInstRef.Current.Load() != renderFormInst {
			unlock()
			return
		}
		startEpoch := focusEpoch.capture(originID)
		formInst := renderFormInst
		name := strings.TrimSpace(newWtName)
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		reqSess := activeSess.ID
		setNewWtCreating(true)
		go func() {
			handedOff := false
			clearCreating := func() {
				if gate.valid(profGen) {
					updateNewWtForm(func(cur wsNewWtFormState) wsNewWtFormState {
						if !gate.valid(profGen) || wtFormInstRef.Current.Load() != formInst {
							return cur
						}
						cur.creating = false
						return cur
					})
				}
			}
			var finishOnce sync.Once
			finish := func() {
				finishOnce.Do(func() {
					clearCreating()
					unlock()
				})
			}
			defer func() {
				if !handedOff {
					finish()
				}
			}()
			if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Create(ctx, &worktreesv1.CreateRequest{
				Directory: dir,
				Name:      name,
				Profile:   reqProfile,
				SessionId: reqSess,
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Worktrees", state.ErrorMessage(err))
				}
				return
			}
			finalLine := wsLastNonEmptyLine(resp.GetLines())
			if resp.GetTree() == nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Worktrees", cmp.Or(finalLine, "Could not create worktree."))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Worktrees", cmp.Or(finalLine, "Worktree created."))
				if wtFormInstRef.Current.Load() == formInst {
					closeForm := func() {
						if gate.valid(profGen) {
							if wtFormInstRef.Current.CompareAndSwap(formInst, formInst+1) {
								closeInst := formInst + 1
								if focusEpoch.canFocus(startEpoch) {
									needWtFocusRef.Current.Store(true)
								}
								updateNewWtForm(func(cur wsNewWtFormState) wsNewWtFormState {
									if !gate.valid(profGen) || wtFormInstRef.Current.Load() != closeInst {
										return cur
									}
									return wsNewWtFormState{}
								})
							} else {
								clearCreating()
							}
						}
					}
					finishClose := func() {
						finishOnce.Do(func() {
							closeForm()
							unlock()
						})
					}
					if curDir := cmp.Or(wtDirRef.Current.Load(), wtDir); curDir != "" {
						if waitSeq, _ := loadWorktrees(curDir, profGen, finishClose); waitSeq > 0 {
							handedOff = true
						} else {
							finishClose()
							handedOff = true
						}
					} else {
						finishClose()
						handedOff = true
					}
				} else if curDir := cmp.Or(wtDirRef.Current.Load(), wtDir); curDir != "" {
					if waitSeq, _ := loadWorktrees(curDir, profGen, finish); waitSeq > 0 {
						handedOff = true
					}
				}
			} else {
				wsMarkMutationRollbackResync(updateWtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				wsMarkMutationRollbackResync(updateWtOwnedRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	enterWorktree := func(tree *worktreesv1.Tree) {
		if tree == nil {
			return
		}
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Worktree")
			return
		}
		sessID := activeSess.ID
		if sessID == "" {
			p.app.Notify("warning", "Worktree", "Open or create a chat session first.")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		cp := cmp.Or(wsCleanPath(tree.GetPath()), tree.GetBranch())
		unlock, ok := busy.tryLockUnless("wt:"+cp, "enter", isWtPruneScope)
		if !ok {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		go func() {
			defer unlock()
			if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Enter(ctx, &worktreesv1.EnterRequest{
				SessionId: sessID,
				Tree:      tree,
				Profile:   reqProfile,
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Worktree", state.ErrorMessage(err))
				}
				return
			}
			finalLine := wsLastNonEmptyLine(resp.GetLines())
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Worktree", cmp.Or(finalLine, "Switched chat session to worktree."))
				if curDir := cmp.Or(wtDirRef.Current.Load(), wtDir); curDir != "" {
					loadWorktrees(curDir, profGen)
				}
				if p.openChat != nil {
					p.openChat()
				}
			} else {
				wsMarkMutationRollbackResync(updateWtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				wsMarkMutationRollbackResync(updateWtOwnedRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	settleWorktree := func(tree *worktreesv1.Tree, choice, originID string) {
		if tree == nil {
			return
		}
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Worktree")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		cp := cmp.Or(wsCleanPath(tree.GetPath()), tree.GetBranch())
		wtScope := "wt:" + cp
		unlock, ok := busy.tryLockUnless(wtScope, choice, isWtPruneScope)
		if !ok {
			return
		}
		startEpoch := focusEpoch.capture(originID)
		dir := wtDir
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		reqSess := activeSess.ID
		go func() {
			handedOff := false
			defer func() {
				if !handedOff {
					unlock()
				}
			}()
			if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Settle(ctx, &worktreesv1.SettleRequest{
				Tree:      tree,
				Choice:    choice,
				Profile:   reqProfile,
				SessionId: reqSess,
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Worktree", state.ErrorMessage(err))
				}
				return
			}
			if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				wsMarkMutationRollbackResync(updateWtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				wsMarkMutationRollbackResync(updateWtOwnedRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				return
			}
			finalLine := wsLastNonEmptyLine(resp.GetLines())
			if strings.HasPrefix(strings.ToLower(finalLine), "archiving ") && strings.Contains(strings.ToLower(finalLine), "may take a moment") {
				finalLine = ""
			}
			gone := resp.GetGone()
			outcome := strings.ToLower(strings.TrimSpace(resp.GetSettled().GetOutcome()))
			reason := state.CleanText(resp.GetSettled().GetReason())
			if (choice == "archive" || choice == "discard") && (!gone || outcome == "kept") {
				level := "error"
				if outcome == "kept" {
					level = "warning"
				}
				fallback := "Worktree could not be removed."
				if choice == "archive" {
					fallback = "Worktree could not be archived."
				}
				p.app.Notify(level, "Worktree", cmp.Or(reason, finalLine, fallback))
			} else {
				p.app.Notify("success", "Worktree", cmp.Or(finalLine, reason, "Worktree settled ("+choice+")."))
			}
			if gate.valid(profGen) {
				clearDiscardConfirm := func() {
					if choice == "discard" && gate.valid(profGen) {
						wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, cp)
						updateConfirmDiscardWt(func(cur wsConfirmTarget) wsConfirmTarget {
							if !gate.valid(profGen) || cur.target != cp {
								return cur
							}
							return wsConfirmTarget{}
						})
					}
				}
				var finishOnce sync.Once
				finish := func() {
					finishOnce.Do(func() {
						clearDiscardConfirm()
						unlock()
					})
				}
				var waitSeq, ownedWaitSeq uint64
				curDir := cmp.Or(wtDirRef.Current.Load(), wtDir)
				if curDir != "" {
					waitSeq, ownedWaitSeq = loadWorktrees(curDir, profGen, finish)
					if waitSeq > 0 {
						handedOff = true
					}
				} else {
					ownedWaitSeq = reloadOwnedWorktrees(activeSessIDRef.Current.Load(), profGen, finish)
					if ownedWaitSeq > 0 {
						handedOff = true
					}
				}
				if !handedOff {
					clearDiscardConfirm()
				}
				if curDir == dir && focusEpoch.canFocus(startEpoch) {
					if choice == "discard" {
						setPendingFocus(&wsPendingFocus{
							originID:      originID,
							target:        "__proj_scroll__",
							waitKey:       "wt_settle",
							waitSeq:       waitSeq,
							waitSeq2:      ownedWaitSeq,
							waitBusyScope: wtScope,
						})
					} else if choice == "keep" && ownedWaitSeq > 0 {
						setPendingFocus(&wsPendingFocus{
							originID:      originID,
							target:        "__proj_scroll__",
							waitKey:       "wt_owned",
							waitSeq:       ownedWaitSeq,
							waitBusyScope: wtScope,
						})
					} else if choice == "archive" && gone && outcome != "kept" && (waitSeq > 0 || ownedWaitSeq > 0) {
						setPendingFocus(&wsPendingFocus{
							originID:      originID,
							target:        "__proj_scroll__",
							waitKey:       "wt_settle",
							waitSeq:       waitSeq,
							waitSeq2:      ownedWaitSeq,
							waitBusyScope: wtScope,
						})
					}
				}
			}
		}()
	}

	wtNewLbl := "+ New Worktree"
	if effW > 0 && effW < wsProjHdrCompactW {
		wtNewLbl = "+ New"
	} else if effW > 0 && len(wtTrees) > 0 && effW < wsProjHdrMedW {
		wtNewLbl = "+ Worktree"
	}
	var wtHdrBtns []m.Node
	if len(wtTrees) > 0 {
		pruneDir := cmp.Or(wtAuditState.dir, wtDir)
		pruneLbl := "Prune Stale"
		if effW > 0 && effW < wsProjHdrCompactW {
			pruneLbl = "Prune"
		}
		pruneDisabled := wtPruneBusy || anyWtItemBusy
		pruneLoading := busy.is("wt:prune", "prune")
		if !pruneDisabled || pruneLoading {
			mountedProjBtns["ws-wt-prune"] = true
		}
		wtHdrBtns = append(wtHdrBtns, wsKeyNode("ws-wt-prune", uiBtnLoading("ws-wt-prune", pruneLbl, m.ButtonText, m.RoleWarning, pruneDisabled, pruneLoading, func() {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Worktrees")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless("wt:prune", "prune", isWtItemScope)
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture("ws-wt-prune")
			dir := pruneDir
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			go func() {
				handedOff := false
				defer func() {
					if !handedOff {
						unlock()
					}
				}()
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Prune(ctx, &worktreesv1.PruneRequest{
					Directory: dir, Profile: reqProfile, Sweep: true,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Worktrees", state.ErrorMessage(err))
					}
					return
				}
				msg := "Prune complete."
				if len(resp.GetActions()) > 0 {
					msg = state.CleanText(resp.GetActions()[0])
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("success", "Worktrees", msg)
					if curDir := cmp.Or(wtDirRef.Current.Load(), wtDir); curDir != "" {
						waitSeq, ownedWaitSeq := loadWorktrees(curDir, profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
						}
						if curDir == dir && (waitSeq > 0 || ownedWaitSeq > 0) && focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								originID:      "ws-wt-prune",
								target:        "__proj_scroll__",
								waitKey:       "wt_settle",
								waitSeq:       waitSeq,
								waitSeq2:      ownedWaitSeq,
								waitBusyScope: "wt:prune",
							})
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateWtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					wsMarkMutationRollbackResync(updateWtOwnedRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		})))
	}
	if !newWtOpen {
		if strings.TrimSpace(wtDir) != "" && !confirmDiscardBusy && !wtPruneBusy {
			mountedProjBtns["ws-wt-new-toggle"] = true
		}
		wtHdrBtns = append(wtHdrBtns, wsKeyNode("ws-wt-new-toggle", uiBtn("ws-wt-new-toggle", wtNewLbl, m.ButtonSolid, m.RolePrimary, strings.TrimSpace(wtDir) == "" || confirmDiscardBusy || wtPruneBusy, func() {
			if (activeConfirmDiscardWt && busy.hasLive("wt:"+confirmDiscardWt)) || busy.hasLive("wt:prune") {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			needWtFocusRef.Current.Store(false)
			pendingConfirmFocusRef.Current.Store(nil)
			setConfirmDiscardWt("", "")
			wtFormInstRef.Current.Add(1)
			setNewWtOpen(true)
		})))
	}

	var wtAuditNode m.Node
	if wtAuditLoading && !wtLoading {
		wtAuditNode = m.Spinner(m.SpinnerProps{Label: "Auditing…"}).Key("ws-wt-audit-spin")
	}
	wtHeadRows := []m.Node{
		wsKeyNode("ws-wt-head-hdr", wsMicroHeaderRow(L, th, wsMicroCountLabel("Worktrees", wtCount), wtAuditNode)),
	}
	showWtRepo := wtRepo != ""
	if showWtRepo && len(projCards) == 0 && len(autoNodes) == 1 {
		if singlePath := wsCleanPath(autoNodes[0].GetPath()); singlePath != "" && singlePath == cleanWtRepo {
			showWtRepo = false
		}
	}
	if showWtRepo {
		wtHeadRows = append(wtHeadRows, m.Text("Repository: "+wsShortHomePath(wtRepo), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("ws-wt-head-repo"))
	}
	wtCombinedErr := wtErr
	wtCombinedUnimpl := wtUnimpl
	if wtCombinedErr == "" {
		wtCombinedErr = wtAuditErr
		wtCombinedUnimpl = wtAuditUnimpl
	}
	wtEmptyMsg := wsOfflineEmpty(p.app, "No worktrees")
	if wtCount == 0 && len(wtArchives) == 0 && !newWtOpen {
		wtHeadRows = append(wtHeadRows, wsKeyNode("ws-wt-head-status", wsEmptyOrErr(th, wtLoading, "Inspecting worktrees…", wtCombinedErr, wtCombinedUnimpl, wtEmptyMsg)))
	}
	attachFlatWt := !newWtOpen && len(wtTrees) == 0 && len(extraOwned) == 0 && wtErr == "" && wtAuditErr == ""
	var wtTailChildren []m.Node
	if newWtOpen {
		mountedProjBtns["ws-wt-new-name"] = true
		wtCreateDisabled := wtCreating || wtPruneBusy || strings.TrimSpace(wtDir) == ""
		if !wtCreateDisabled || wtCreating {
			mountedProjBtns["ws-wt-new-go"] = true
		}
		if !wtCreating {
			mountedProjBtns["ws-wt-new-cancel"] = true
		}
		wtTailChildren = append(wtTailChildren, wsKeyNode("ws-wt-new-form", wsColoredCardPadY(L, th, th.Primary, 0, 1,
			m.HStack(
				m.Input(m.InputProps{
					ID:          "ws-wt-new-name",
					Value:       &newWtName,
					Placeholder: "Worktree name (optional)",
					Rounded:     m.RadiusNone,
					OnChange:    setNewWtName,
					OnKeyDown:   wsEscapeKey(cancelNewWt),
					OnSubmit:    func(string) { createWorktree("ws-wt-new-name") },
					Style:       formInputStyle(th).Grow(1).MinW(0),
				}),
				uiBtnLoading("ws-wt-new-go", "Create", m.ButtonSolid, m.RolePrimary, wtCreateDisabled, wtCreating, func() { createWorktree("ws-wt-new-go") }),
				uiBtn("ws-wt-new-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, wtCreating, cancelNewWt),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)))
	}
	wtAuditBanner := ""
	if wtAuditErr != "" {
		wtAuditBanner = "Audit unavailable (" + wtAuditErr + "); showing git worktree list."
	}
	if wtCount == 0 && len(wtArchives) == 0 {
		if newWtOpen {
			wtTailChildren = append(wtTailChildren, wsKeyNode("ws-wt-status", wsEmptyOrErr(th, wtLoading, "Inspecting worktrees…", wtCombinedErr, wtCombinedUnimpl, wtEmptyMsg)))
		}
	} else if wtErr != "" {
		wtTailChildren = append(wtTailChildren, wsKeyNode("ws-wt-status", wsEmptyOrErr(th, false, "", wtErr, wtUnimpl, "")))
	} else if wtAuditBanner != "" {
		wtTailChildren = append(wtTailChildren, m.Text(wtAuditBanner, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-wt-audit-banner"))
	}
	wtTreesH := 0
	for _, item := range wtTrees {
		tr := item
		cp := wsCleanPath(tr.GetPath())
		ow := ownedByPath[cp]
		verdictLbl, verdictCol := wsWorktreeState(th, tr.GetVerdict())
		treeObj := &worktreesv1.Tree{Path: tr.GetPath(), Branch: tr.GetBranch(), Repo: wtRepo}
		if ow != nil && ow.GetTree() != nil {
			treeObj = ow.GetTree()
		}
		var tTags []m.Node
		tTags = append(tTags, m.Text(cmp.Or(tr.GetName(), tr.GetBranch()), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()).Key("wt-name"))
		if ow != nil {
			tTags = append(tTags, wsKeyNode("wt-sess", statusTag(th, "Session", th.Primary)))
			if owSt := state.CleanText(ow.GetState()); owSt != "" {
				owLbl, owCol := wsWorktreeState(th, owSt)
				tTags = append(tTags, wsKeyNode("wt-owst", statusTag(th, owLbl, owCol)))
			}
		}
		tTags = append(tTags, wsKeyNode("wt-verdict", statusTag(th, verdictLbl, verdictCol)))

		wtScope := "wt:" + cmp.Or(cp, tr.GetBranch())
		wtScopeBusy := busy.has(wtScope)
		wtBusy := wtScopeBusy || wtPruneBusy
		var tActs []m.Node
		var tActLabels []string
		wtChatDisabled := wtBusy || activeSess.ID == ""
		wtChatLoading := busy.is(wtScope, "enter")
		if !wtChatDisabled || wtChatLoading {
			mountedProjBtns["ws-wt-chat-"+cp] = true
		}
		if !wtChatDisabled && firstProjBtn == "" {
			firstProjBtn = "ws-wt-chat-" + cp
		}
		tActLabels = append(tActLabels, "Open in Chat")
		tActs = append(tActs, wsKeyNode("wt-chat", uiBtnLoading("ws-wt-chat-"+cp, "Open in Chat", m.ButtonText, m.RolePrimary, wtChatDisabled, wtChatLoading, func() {
			enterWorktree(treeObj)
		})))
		if ow != nil {
			wtKeepLoading := busy.is(wtScope, "keep")
			if !wtBusy || wtKeepLoading {
				mountedProjBtns["ws-wt-keep-"+cp] = true
			}
			if !wtBusy && firstProjBtn == "" {
				firstProjBtn = "ws-wt-keep-" + cp
			}
			tActLabels = append(tActLabels, "Keep")
			tActs = append(tActs, wsKeyNode("wt-keep", uiBtnLoading("ws-wt-keep-"+cp, "Keep", m.ButtonText, m.RolePrimary, wtBusy, wtKeepLoading, func() {
				settleWorktree(treeObj, "keep", "ws-wt-keep-"+cp)
			})))
		}
		wtArchLoading := busy.is(wtScope, "archive")
		if !wtBusy || wtArchLoading {
			mountedProjBtns["ws-wt-arch-"+cp] = true
		}
		if !wtBusy && firstProjBtn == "" {
			firstProjBtn = "ws-wt-arch-" + cp
		}
		tActLabels = append(tActLabels, "Archive")
		tActs = append(tActs, wsKeyNode("wt-arch", uiBtnLoading("ws-wt-arch-"+cp, "Archive", m.ButtonText, m.RoleDefault, wtBusy, wtArchLoading, func() {
			settleWorktree(treeObj, "archive", "ws-wt-arch-"+cp)
		})))
		if activeConfirmDiscardWt && confirmDiscardWt == cp {
			wtDiscLoading := busy.is(wtScope, "discard")
			if !wtBusy || wtDiscLoading {
				mountedProjBtns["ws-wt-discok-"+cp] = true
			}
			if !wtScopeBusy {
				mountedProjBtns["ws-wt-discno-"+cp] = true
			}
			tActLabels = append(tActLabels, "  Confirm Discard  ", "Cancel")
			tActs = append(tActs,
				wsKeyNode("wt-discok", uiBtnLoading("ws-wt-discok-"+cp, "Confirm Discard", m.ButtonSolid, m.RoleDanger, wtBusy, wtDiscLoading, func() {
					settleWorktree(treeObj, "discard", "ws-wt-discok-"+cp)
				})),
				wsKeyNode("wt-discno", uiBtnAutoFocus("ws-wt-discno-"+cp, "Cancel", m.ButtonText, m.RoleDefault, wtScopeBusy, func() {
					if wtScopeBusy || busy.hasLive(wtScope) {
						return
					}
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, cp, "ws-wt-disc-"+cp)
					setConfirmDiscardWt("", "")
				})),
			)
		} else {
			if !wtBusy && !(newWtOpen && wtCreating) && !confirmDiscardBusy {
				mountedProjBtns["ws-wt-disc-"+cp] = true
			}
			tActLabels = append(tActLabels, "Discard")
			tActs = append(tActs, wsKeyNode("wt-disc", uiBtn("ws-wt-disc-"+cp, "Discard", m.ButtonText, m.RoleDanger, wtBusy || (newWtOpen && wtCreating) || confirmDiscardBusy, func() {
				if wtBusy || busy.hasLive(wtScope) || busy.hasLive("wt:prune") || (newWtOpen && (wtCreating || busy.hasLive("wt:create"))) || (activeConfirmDiscardWt && busy.hasLive("wt:"+confirmDiscardWt)) {
					return
				}
				pendingActionFocusRef.Current.Store(nil)
				pendingConfirmFocusRef.Current.Store(nil)
				wtFormInstRef.Current.Add(1)
				setNewWtOpen(false)
				setConfirmDiscardWt(cp, "ws-wt-disc-"+cp)
			})))
		}

		tCardLines := []m.Node{
			m.HStack(tTags...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("wt-hdr"),
			m.Text(fmt.Sprintf("%s · branch %s · %.1fd old", wsShortWorktreePath(state.CleanText(tr.GetPath()), wtRepo), cmp.Or(tr.GetBranch(), "detached"), tr.GetAgeDays()),
				m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("wt-meta"),
		}
		tCardH := 2 + 1 + 1
		if rsn := state.CleanText(tr.GetReason()); rsn != "" {
			tCardH++
			tCardLines = append(tCardLines, m.Text(rsn, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("wt-reason"))
		}
		tActLines := max(1, wsWrapTextLines(projCardInnerW, tActLabels, L.GapTextBtn))
		tCardH += 1 + tActLines + max(0, tActLines-1)*L.GapWrapY
		wtTreesH += tCardH
		tCardLines = append(tCardLines, wsKeyNode("wt-acts", wsCardTextActionRow(L, tActs...)))
		wtTailChildren = append(wtTailChildren, wsKeyed("wt-"+cp, cardBox(L, th, true, tCardLines...)))
	}
	if len(wtExt) > 0 {
		wtExtRows := make([]m.Node, 0, len(wtExt))
		for _, item := range wtExt {
			ex := item
			st := "External"
			if ex.GetMissing() {
				st = "Missing"
			} else if ex.GetLocked() {
				st = "Locked"
			}
			stLbl, stCol := wsWorktreeState(th, st)
			cp := cmp.Or(wsCleanPath(ex.GetPath()), ex.GetBranch())
			exScope := "wt:" + cp
			exRow := []m.Node{
				m.Text(cmp.Or(ex.GetBranch(), "detached"), m.NewStyle().W(wsCompactLabelColW).Fixed().FGColor(th.FG).Bold().NoWrapText().Truncate()),
				m.Text(wsShortWorktreePath(ex.GetPath(), wtRepo), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				statusTag(th, stLbl, stCol),
			}
			if !ex.GetMissing() && ex.GetPath() != "" {
				exBusy := busy.has(exScope) || wtPruneBusy
				exChatDisabled := exBusy || activeSess.ID == ""
				exChatLoading := busy.is(exScope, "enter")
				if !exChatDisabled || exChatLoading {
					mountedProjBtns["ws-wte-chat-"+cp] = true
				}
				if !exChatDisabled && firstProjBtn == "" {
					firstProjBtn = "ws-wte-chat-" + cp
				}
				exTree := &worktreesv1.Tree{Path: ex.GetPath(), Branch: ex.GetBranch(), Repo: wtRepo}
				exRow = append(exRow, uiBtnLoading("ws-wte-chat-"+cp, "Open in Chat", m.ButtonText, m.RolePrimary, exChatDisabled, exChatLoading, func() {
					enterWorktree(exTree)
				}))
			}
			wtExtRows = append(wtExtRows, m.HStack(exRow...).Gap(wsRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("wte-"+ex.GetPath()))
		}
		if attachFlatWt {
			wtHeadRows = append(wtHeadRows, wtExtRows...)
		} else {
			wtTailChildren = append(wtTailChildren, m.VStack(wtExtRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-wt-ext"))
		}
	}
	extraOwnedH := 0
	for _, item := range extraOwned {
		ow := item
		tr := ow.GetTree()
		if tr == nil {
			continue
		}
		cp := wsCleanPath(tr.GetPath())
		owScope := "wt:" + cmp.Or(cp, tr.GetBranch())
		owScopeBusy := busy.has(owScope)
		owBusy := owScopeBusy || wtPruneBusy
		stLbl, stCol := "Owned", th.Success
		if owSt := state.CleanText(ow.GetState()); owSt != "" {
			stLbl, stCol = wsWorktreeState(th, owSt)
		} else if !ow.GetPresent() && ow.GetSettled() != nil && ow.GetSettled().GetOutcome() != "" {
			stLbl, stCol = wsWorktreeState(th, ow.GetSettled().GetOutcome())
		}
		oLines := []m.Node{
			m.HStack(
				m.Text("Session worktree: "+cmp.Or(tr.GetBranch(), tr.GetPath()), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLbl, stCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("wto-hdr"),
			m.Text(wsShortWorktreePath(state.CleanText(tr.GetPath()), wtRepo), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("wto-meta"),
		}
		oCardH := 2 + 1 + 1
		if ow.GetPresent() {
			owChatDisabled := owBusy || activeSess.ID == ""
			owChatLoading := busy.is(owScope, "enter")
			owKeepLoading := busy.is(owScope, "keep")
			owArchLoading := busy.is(owScope, "archive")
			if !owChatDisabled || owChatLoading {
				mountedProjBtns["ws-wto-chat-"+cp] = true
			}
			if !owBusy || owKeepLoading {
				mountedProjBtns["ws-wto-keep-"+cp] = true
			}
			if !owBusy || owArchLoading {
				mountedProjBtns["ws-wto-arch-"+cp] = true
			}
			if !owBusy && firstProjBtn == "" {
				if activeSess.ID != "" {
					firstProjBtn = "ws-wto-chat-" + cp
				} else {
					firstProjBtn = "ws-wto-keep-" + cp
				}
			}
			var oActs []m.Node
			oActLabels := []string{"Open in Chat", "Keep", "Archive"}
			oActs = append(oActs,
				wsKeyNode("wto-chat", uiBtnLoading("ws-wto-chat-"+cp, "Open in Chat", m.ButtonText, m.RolePrimary, owChatDisabled, owChatLoading, func() { enterWorktree(tr) })),
				wsKeyNode("wto-keep", uiBtnLoading("ws-wto-keep-"+cp, "Keep", m.ButtonText, m.RolePrimary, owBusy, owKeepLoading, func() { settleWorktree(tr, "keep", "ws-wto-keep-"+cp) })),
				wsKeyNode("wto-arch", uiBtnLoading("ws-wto-arch-"+cp, "Archive", m.ButtonText, m.RoleDefault, owBusy, owArchLoading, func() { settleWorktree(tr, "archive", "ws-wto-arch-"+cp) })),
			)
			if activeConfirmDiscardWt && confirmDiscardWt == cp {
				owDiscLoading := busy.is(owScope, "discard")
				if !owBusy || owDiscLoading {
					mountedProjBtns["ws-wto-discok-"+cp] = true
				}
				if !owScopeBusy {
					mountedProjBtns["ws-wto-discno-"+cp] = true
				}
				oActLabels = append(oActLabels, "  Confirm Discard  ", "Cancel")
				oActs = append(oActs,
					wsKeyNode("wto-discok", uiBtnLoading("ws-wto-discok-"+cp, "Confirm Discard", m.ButtonSolid, m.RoleDanger, owBusy, owDiscLoading, func() { settleWorktree(tr, "discard", "ws-wto-discok-"+cp) })),
					wsKeyNode("wto-discno", uiBtnAutoFocus("ws-wto-discno-"+cp, "Cancel", m.ButtonText, m.RoleDefault, owScopeBusy, func() {
						if owScopeBusy || busy.hasLive(owScope) {
							return
						}
						wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, cp, "ws-wto-disc-"+cp)
						setConfirmDiscardWt("", "")
					})),
				)
			} else {
				if !owBusy && !(newWtOpen && wtCreating) && !confirmDiscardBusy {
					mountedProjBtns["ws-wto-disc-"+cp] = true
				}
				oActLabels = append(oActLabels, "Discard")
				oActs = append(oActs, wsKeyNode("wto-disc", uiBtn("ws-wto-disc-"+cp, "Discard", m.ButtonText, m.RoleDanger, owBusy || (newWtOpen && wtCreating) || confirmDiscardBusy, func() {
					if owBusy || busy.hasLive(owScope) || busy.hasLive("wt:prune") || (newWtOpen && (wtCreating || busy.hasLive("wt:create"))) || (activeConfirmDiscardWt && busy.hasLive("wt:"+confirmDiscardWt)) {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					pendingConfirmFocusRef.Current.Store(nil)
					wtFormInstRef.Current.Add(1)
					setNewWtOpen(false)
					setConfirmDiscardWt(cp, "ws-wto-disc-"+cp)
				})))
			}
			oActLines := max(1, wsWrapTextLines(projCardInnerW, oActLabels, L.GapTextBtn))
			oCardH += 1 + oActLines + max(0, oActLines-1)*L.GapWrapY
			oLines = append(oLines, wsKeyNode("wto-acts", wsCardTextActionRow(L, oActs...)))
		} else if stld := ow.GetSettled(); stld != nil && state.CleanText(stld.GetReason()) != "" {
			oCardH++
			oLines = append(oLines, m.Text(state.CleanText(stld.GetReason()), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("wto-reason"))
		}
		extraOwnedH += oCardH
		wtTailChildren = append(wtTailChildren, wsKeyed("wto-"+cp, cardBox(L, th, true, oLines...)))
	}
	if len(parsedWtLines) > 0 {
		parsedRows := make([]m.Node, 0, len(parsedWtLines))
		for i, entry := range parsedWtLines {
			wPath, wCommit, wBranch := entry[0], entry[1], entry[2]
			branchLbl := cmp.Or(wBranch, "detached")
			detail := wsShortWorktreePath(wPath, wtRepo)
			if wCommit != "" {
				if detail != "" {
					detail += " · " + wCommit
				} else {
					detail = wCommit
				}
			}
			lnRow := []m.Node{
				m.Text(branchLbl, m.NewStyle().W(wsCompactLabelColW).Fixed().FGColor(th.FG).Bold().NoWrapText().Truncate()),
				m.Text(detail, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
			}
			if wPath != "" {
				cp := cmp.Or(wsCleanPath(wPath), wBranch)
				lnScope := "wt:" + cp
				lnBusy := busy.has(lnScope) || wtPruneBusy
				lnID := fmt.Sprintf("ws-wtl-chat-%d", i)
				lnChatDisabled := lnBusy || activeSess.ID == ""
				lnChatLoading := busy.is(lnScope, "enter")
				if !lnChatDisabled || lnChatLoading {
					mountedProjBtns[lnID] = true
				}
				if !lnChatDisabled && firstProjBtn == "" {
					firstProjBtn = lnID
				}
				lnTree := &worktreesv1.Tree{Path: wPath, Branch: wBranch, Repo: wtRepo}
				lnRow = append(lnRow, uiBtnLoading(lnID, "Open in Chat", m.ButtonText, m.RolePrimary, lnChatDisabled, lnChatLoading, func() {
					enterWorktree(lnTree)
				}))
			}
			parsedRows = append(parsedRows, m.HStack(lnRow...).Gap(wsRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("wtl-%d", i)))
		}
		if attachFlatWt {
			wtHeadRows = append(wtHeadRows, parsedRows...)
		} else {
			wtTailChildren = append(wtTailChildren, m.VStack(parsedRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-wt-parsed"))
		}
	}
	if len(wtArchives) > 0 {
		archiveDir := cmp.Or(wtAuditState.dir, wtDir)
		wtArchCards := make([]m.Node, 0, len(wtArchives))
		for _, item := range wtArchives {
			ar := item
			aName := ar.GetName()
			if aName == "" {
				ref := strings.TrimRight(ar.GetRef(), "/")
				if slash := strings.LastIndexByte(ref, '/'); slash >= 0 {
					aName = ref[slash+1:]
				} else {
					aName = ref
				}
			}
			var metaParts []string
			if br := state.CleanText(ar.GetBranch()); br != "" {
				metaParts = append(metaParts, "branch "+br)
			}
			if cr := wsFormatTime(ar.GetCreated()); cr != "" {
				metaParts = append(metaParts, cr)
			}
			if rsn := state.CleanText(ar.GetReason()); rsn != "" {
				metaParts = append(metaParts, rsn)
			}
			if ap := wsShortWorktreePath(ar.GetPath(), wtRepo); ap != "" {
				metaParts = append(metaParts, ap)
			}
			if len(ar.GetSkipped()) > 0 {
				metaParts = append(metaParts, fmt.Sprintf("%d skipped", len(ar.GetSkipped())))
			}
			wtaScope := "wta:" + aName
			wtaBusy := busy.has(wtaScope) || wtPruneBusy
			restDisabled := aName == "" || wtaBusy
			restLoading := busy.is(wtaScope, "restore")
			if !restDisabled || restLoading {
				mountedProjBtns["ws-wta-rest-"+aName] = true
			}
			if !restDisabled && firstProjBtn == "" {
				firstProjBtn = "ws-wta-rest-" + aName
			}
			wtArchCards = append(wtArchCards, wsKeyed("wta-"+cmp.Or(ar.GetRef(), aName), cardBox(L, th, true,
				m.HStack(
					m.Text(cmp.Or(aName, "archive"), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					uiBtnLoading("ws-wta-rest-"+aName, "Restore", m.ButtonText, m.RolePrimary, restDisabled, restLoading, func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, "Worktrees")
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLockUnless(wtaScope, "restore", isWtPruneScope)
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-wta-rest-" + aName)
						dir := archiveDir
						reqProfile := p.profile
						reqSwitchSeq := profileSwitchSeq
						go func() {
							handedOff := false
							defer func() {
								if !handedOff {
									unlock()
								}
							}()
							if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								return
							}
							ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
							defer cancel()
							resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Restore(ctx, &worktreesv1.RestoreRequest{
								Directory: dir,
								Name:      aName,
								Profile:   reqProfile,
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", "Worktrees", state.ErrorMessage(err))
								}
								return
							}
							if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								if resp == nil || state.CleanText(resp.GetError()) == "" {
									wsMarkMutationRollbackResync(updateWtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
									wsMarkMutationRollbackResync(updateWtOwnedRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
								return
							}
							if resp != nil && state.CleanText(resp.GetError()) != "" {
								p.app.Notify("error", "Worktrees", state.CleanText(resp.GetError()))
								return
							}
							msg := "Restored " + aName + "."
							if resp != nil && resp.GetPath() != "" {
								msg = "Restored to " + wsShortWorktreePath(resp.GetPath(), wtRepo)
								if resp.GetDetached() {
									msg += " (detached HEAD)"
								}
							}
							p.app.Notify("success", "Worktrees", msg)
							if gate.valid(profGen) {
								if curDir := cmp.Or(wtDirRef.Current.Load(), wtDir); curDir != "" {
									waitSeq, ownedWaitSeq := loadWorktrees(curDir, profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
									}
									if curDir == dir && (waitSeq > 0 || ownedWaitSeq > 0) && focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											originID:      "ws-wta-rest-" + aName,
											target:        "__proj_scroll__",
											waitKey:       "wt_settle",
											waitSeq:       waitSeq,
											waitSeq2:      ownedWaitSeq,
											waitBusyScope: wtaScope,
										})
									}
								}
							}
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(strings.Join(metaParts, " · "), state.CleanText(ar.GetRef())), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			)))
		}
		wtTailChildren = append(wtTailChildren, wsKeyNode("ws-wt-archived", editorialSection(L,
			microLabel(th, fmt.Sprintf("Archived worktrees (%d)", len(wtArchives))),
			m.VStack(wtArchCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)))
	}
	wtSectionChildren := append([]m.Node{
		m.VStack(wtHeadRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-wt-head"),
	}, wtTailChildren...)
	if len(bodyNodes) > 0 {
		bodyNodes = append(bodyNodes, m.Divider().Key("ws-proj-wt-div"))
	}
	bodyNodes = append(bodyNodes, m.VStack(wtSectionChildren...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("ws-proj-wt-sec"))

	bodyErrW := max(24, contentW-2*L.PaneX)
	bodyEst := 2
	if projErr != "" && (len(projCards) > 0 || len(autoNodes) > 0) {
		bodyEst += wsModalWrappedRows(projErr, bodyErrW) + L.GapBlock
	}
	if len(projCards) > 0 {
		bodyEst += 2 + projCardsH + (len(projCards)-1)*L.GapBlock
	} else if len(autoNodes) == 0 {
		if !projLoading && projErr != "" {
			bodyEst += 1 + wsModalWrappedRows(projErr, bodyErrW)
		} else if !projLoading {
			bodyEst += 1 + wsModalWrappedRows(projEmptyMsg, bodyErrW)
		} else {
			bodyEst += 2
		}
	}
	if len(autoNodes) > 0 {
		bodyEst += 1 + len(autoNodes)
		if len(projCards) > 0 {
			bodyEst += 1 + L.GapBlock*2
		} else if projErr != "" {
			bodyEst += 1 + L.GapBlock
		}
	}
	bodyEst += 1 + L.GapBlock*2 + 1
	if showWtRepo {
		bodyEst++
	}
	if newWtOpen {
		bodyEst += 3
	}
	if wtCount == 0 && len(wtArchives) == 0 {
		if msg := cmp.Or(wtErr, wtAuditErr); !wtLoading && msg != "" {
			bodyEst += wsModalWrappedRows(msg, bodyErrW)
		} else if !wtLoading {
			bodyEst += wsModalWrappedRows(wtEmptyMsg, bodyErrW)
		} else {
			bodyEst++
		}
	} else {
		bodyEst += wtTreesH + len(wtExt) + extraOwnedH + len(parsedWtLines)
		if wtErr != "" {
			bodyEst += wsModalWrappedRows(wtErr, bodyErrW)
		} else if wtAuditBanner != "" {
			bodyEst += wsModalWrappedRows(wtAuditBanner, bodyErrW)
		}
	}
	if len(wtArchives) > 0 {
		bodyEst += 2 + len(wtArchives)*4 + (len(wtArchives)-1)*L.GapBlock
	}
	bodyEst += max(0, len(wtSectionChildren)-1) * L.GapBlock
	scrolls := wsWillScroll(win.H, 7, bodyEst)
	if scrolls {
		mountedProjBtns["ws-proj-scroll"] = true
	}
	mountedProjBtns["ws-proj-ref"] = true
	projPrimaryFocus := func() string {
		if newWtOpen {
			return "ws-wt-new-name"
		}
		if scrolls {
			return "ws-proj-scroll"
		}
		if firstProjBtn != "" {
			return firstProjBtn
		}
		if !newWtOpen && strings.TrimSpace(wtDir) != "" && !confirmDiscardBusy && !wtPruneBusy {
			return "ws-wt-new-toggle"
		}
		return "ws-proj-ref"
	}
	projPrimaryFocusRef.Current.Store(projPrimaryFocus())
	useWsScrollFocusRescue(c, focusEpoch, "ws-proj-scroll", scrolls, uiModalOpen, projPrimaryFocus)

	focusedParsedWtID := focusedParsedWtBtnRef.Current.Load()
	focusedParsedWtMissing := false
	if focusedParsedWtID != "" {
		foundParsedBtn := false
		for i, entry := range parsedWtLines {
			if entry[0] != "" && fmt.Sprintf("ws-wtl-chat-%d", i) == focusedParsedWtID {
				foundParsedBtn = true
				break
			}
		}
		focusedParsedWtMissing = !foundParsedBtn
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() {
			return nil
		}
		prevAudit := prevWtAuditRef.Current
		prevWtAuditRef.Current = wtAudit
		curFocused := focusedParsedWtBtnRef.Current.Load()
		if curFocused == "" {
			return nil
		}
		auditReplaced := wtAudit != nil && wtAudit != prevAudit && (len(wtTrees) > 0 || len(wtExt) > 0)
		if !focusedParsedWtMissing && !auditReplaced {
			return nil
		}
		focusedParsedWtBtnRef.Current.Store("")
		if pendingActionFocusRef.Current.Load() != nil {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus != nil && mounted {
			target := projPrimaryFocus()
			if strings.HasPrefix(target, "ws-wtl-chat-") {
				focusedParsedWtBtnRef.Current.Store(target)
			}
			focusEpoch.allowTarget(target)
			appHandle.SetFocus(target)
		}
		return nil
	}, wtAudit, wtAuditLoading, len(wtTrees), len(wtExt), len(parsedWtLines), focusedParsedWtMissing, scrolls, firstProjBtn, newWtOpen, wtDir, confirmDiscardBusy, wtPruneBusy, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if projLoading || wtLoading || (p.app.Client() != nil && projList == nil && projErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		target := projPrimaryFocus()
		if strings.HasPrefix(target, "ws-wtl-chat-") {
			focusedParsedWtBtnRef.Current.Store(target)
		} else {
			focusedParsedWtBtnRef.Current.Store("")
		}
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(target)
		}
		return nil
	}, p.focusSeq, projLoading, wtLoading, projList, projErr, wtDir, newWtOpen, scrolls, firstProjBtn, confirmDiscardBusy, wtPruneBusy, projDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		rescueWtSettleMidFlight := func() {
			if (pf.waitKey != "wt_settle" && pf.waitKey != "wt_owned") || pf.originID == "" || mountedProjBtns[pf.originID] || !focusEpoch.inPane() {
				return
			}
			if _, mounted := gate.current(); !mounted || appHandle.SetFocus == nil {
				return
			}
			fallback := "ws-proj-ref"
			if mountedProjBtns["ws-wt-new-toggle"] {
				fallback = "ws-wt-new-toggle"
			} else if scrolls {
				fallback = "ws-proj-scroll"
			}
			if fallback != "" && fallback != pf.originID {
				nextPF := *pf
				nextPF.originID = fallback
				if pendingActionFocusRef.Current.CompareAndSwap(pf, &nextPF) {
					focusEpoch.allowTarget(fallback)
					appHandle.SetFocus(fallback)
				}
			}
		}
		switch pf.waitKey {
		case "proj":
			if pf.waitSeq > 0 {
				if projDone.projOK < pf.waitSeq {
					if projDone.projErr >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if projDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if projLoading {
				return nil
			}
		case "wt":
			if pf.waitSeq > 0 {
				if projDone.wtListOK < pf.waitSeq {
					if projDone.wtListErr >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if wtListDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if wtLoading {
				return nil
			}
		case "wt_audit":
			if pf.waitSeq > 0 {
				if projDone.wtAuditOK < pf.waitSeq {
					if projDone.wtAuditErr >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if wtAuditDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if wtAuditLoading {
				return nil
			}
		case "wt_settle":
			waitPending := false
			if pf.waitSeq > 0 {
				if (projDone.wtListOK < pf.waitSeq && projDone.wtListErr < pf.waitSeq) || wtListDoneSeqRef.Current.Load() < pf.waitSeq {
					waitPending = true
				}
				if (projDone.wtAuditOK < pf.waitSeq && projDone.wtAuditErr < pf.waitSeq) || wtAuditDoneSeqRef.Current.Load() < pf.waitSeq {
					waitPending = true
				}
			}
			if pf.waitSeq2 > 0 {
				if (projDone.wtOwnedOK < pf.waitSeq2 && projDone.wtOwnedErr < pf.waitSeq2) || wtOwnedDoneSeqRef.Current.Load() < pf.waitSeq2 {
					waitPending = true
				}
			}
			if wtLoading || wtAuditLoading || wtOwnedLoading {
				waitPending = true
			}
			if waitPending {
				rescueWtSettleMidFlight()
				return nil
			}
		case "wt_owned":
			if pf.waitSeq > 0 {
				if projDone.wtOwnedOK < pf.waitSeq {
					if projDone.wtOwnedErr >= pf.waitSeq {
						if pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
							rescueWtSettleMidFlight()
							return nil
						}
						if pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
							if pf.originID != "" && !mountedProjBtns[pf.originID] && focusEpoch.inPane() {
								if _, mounted := gate.current(); mounted && appHandle.SetFocus != nil {
									fallback := "ws-proj-ref"
									if mountedProjBtns["ws-wt-new-toggle"] {
										fallback = "ws-wt-new-toggle"
									} else if scrolls {
										fallback = "ws-proj-scroll"
									}
									focusEpoch.allowTarget(fallback)
									appHandle.SetFocus(fallback)
								}
							}
						}
						return nil
					}
					rescueWtSettleMidFlight()
					return nil
				}
				if wtOwnedDoneSeqRef.Current.Load() < pf.waitSeq {
					rescueWtSettleMidFlight()
					return nil
				}
			}
			if wtOwnedLoading {
				rescueWtSettleMidFlight()
				return nil
			}
		}
		if pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
			rescueWtSettleMidFlight()
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		target := pf.target
		if target == "__proj_scroll__" {
			target = projPrimaryFocus()
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, projLoading, wtLoading, wtAuditLoading, wtOwnedLoading, wtList, wtAudit, wtOwned, confirmDiscardWt, wtDir, newWtOpen, scrolls, firstProjBtn, confirmDiscardBusy, wtPruneBusy, busy.tick, projDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		pf := pendingConfirmFocusRef.Current.Load()
		if pf == nil || pf.focusID == "" || activeConfirmDiscardWt {
			return nil
		}
		if !pendingConfirmFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		target := pf.focusID
		if target == "__proj_scroll__" || wtPruneBusy || !mountedProjBtns[target] {
			target = cmp.Or(projPrimaryFocusRef.Current.Load(), "ws-proj-ref")
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, confirmDiscardWt, activeConfirmDiscardWt, wtPruneBusy, scrolls, firstProjBtn, newWtOpen, wtDir, confirmDiscardBusy, busy.tick, uiModalOpen)

	hdrRight := wsHeaderWithRefresh(L, th,
		refreshBtn("ws-proj-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Projects")
				return
			}
			reloadProjects(true, 0)
		}),
		wtHdrBtns...,
	)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.Target != nil && strings.HasPrefix(ev.Target.ID(), "ws-wtl-chat-") {
				focusedParsedWtBtnRef.Current.Store(ev.Target.ID())
			} else {
				focusedParsedWtBtnRef.Current.Store("")
			}
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				focusedParsedWtBtnRef.Current.Store("")
			}
		},
	},
		paneHeader(L, th, wsPaneTitle(th, "Projects"), hdrRight),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-proj-scroll", scrolls), Focusable: scrolls,
			HandleRef: projScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, scrolls, 0, bodyNodes...))),
	)
})

// =============================================================================
// Resources: Memory
// =============================================================================

var wsMemoryComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	memDone, updateMemDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	memScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, memScrollRef, p.profile, profileSwitchSeq)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	memState, updateMemState := m.UseUpdater(c, (*memoryv1.StateResponse)(nil))
	setMemState := func(v *memoryv1.StateResponse) {
		updateMemState(func(*memoryv1.StateResponse) *memoryv1.StateResponse { return v })
	}
	memLoadingState, updateMemLoading := m.UseUpdater(c, wsBoolState{})
	memLoading := memLoadingState.val
	setMemLoading := func(v bool) { wsUpdateBool(updateMemLoading, nil, v) }
	memErrState, updateMemErr := m.UseUpdater(c, wsErrState{})
	memErr, memUnimpl := memErrState.err, memErrState.unimpl
	expMemTarget, setExpMemTarget := m.UseState(c, "")
	type wsMemAddState struct {
		open bool
		text string
	}
	memAdd, updateMemAdd := m.UseUpdater(c, wsMemAddState{})
	memAddOpen := memAdd.open
	memAddText := memAdd.text
	setMemAddOpen := func(v bool) { updateMemAdd(func(cur wsMemAddState) wsMemAddState { cur.open = v; return cur }) }
	setMemAddText := func(v string) { updateMemAdd(func(cur wsMemAddState) wsMemAddState { cur.text = v; return cur }) }
	type wsMemEditState struct {
		target string
		idx    int
		orig   string
		text   string
	}
	memEdit, updateMemEdit := m.UseUpdater(c, wsMemEditState{idx: -1})
	memEditTarget := memEdit.target
	memEditIdx := memEdit.idx
	memEditOrig := memEdit.orig
	memEditText := memEdit.text
	setMemEditTarget := func(v string) { updateMemEdit(func(cur wsMemEditState) wsMemEditState { cur.target = v; return cur }) }
	setMemEditIdx := func(v int) { updateMemEdit(func(cur wsMemEditState) wsMemEditState { cur.idx = v; return cur }) }
	setMemEditOrig := func(v string) { updateMemEdit(func(cur wsMemEditState) wsMemEditState { cur.orig = v; return cur }) }
	setMemEditText := func(v string) { updateMemEdit(func(cur wsMemEditState) wsMemEditState { cur.text = v; return cur }) }
	type wsMemDelState struct {
		target string
		idx    int
		entry  string
	}
	memDel, updateMemDel := m.UseUpdater(c, wsMemDelState{idx: -1})
	memDelTarget := memDel.target
	memDelIdx := memDel.idx
	memDelEntry := memDel.entry
	setMemDelTarget := func(v string) { updateMemDel(func(cur wsMemDelState) wsMemDelState { cur.target = v; return cur }) }
	setMemDelIdx := func(v int) { updateMemDel(func(cur wsMemDelState) wsMemDelState { cur.idx = v; return cur }) }
	setMemDelEntry := func(v string) { updateMemDel(func(cur wsMemDelState) wsMemDelState { cur.entry = v; return cur }) }
	memResetConfirm, updateMemResetConfirm := m.UseUpdater(c, "")
	setMemResetConfirm := func(v string) { updateMemResetConfirm(func(string) string { return v }) }
	isMemPendScope := func(s string) bool { return s == "mem:pend" }
	isMemOpScope := func(s string) bool { return s == "mem:op" }
	memOpBusy := busy.has("mem:op")
	memPendBusy := busy.has("mem:pend")
	memBusy := memOpBusy || memPendBusy
	memAddInstRef := m.UseRef(c, &atomic.Uint64{})
	memEditInstRef := m.UseRef(c, &atomic.Uint64{})
	renderMemAddInst := memAddInstRef.Current.Load()
	renderMemEditInst := memEditInstRef.Current.Load()
	memPendExpand, setMemPendExpand := m.UseState(c, "")
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	memUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	lastProfileRef := m.UseRef(c, p.profile)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	memRollbackResyncState, updateMemRollbackResync := m.UseUpdater(c, wsBoolState{})
	memRollbackResync := memRollbackResyncState.val
	setMemRollbackResync := func(v bool) { wsUpdateBool(updateMemRollbackResync, nil, v) }

	needMemFocusTargetRef := m.UseRef(c, &wsAtomicString{})
	pendingConfirmFocusRef := m.UseRef(c, &wsAtomicString{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	confirmMemDelReturnIDRef := m.UseRef(c, &wsAtomicString{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateMemDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	closeMemAddWithFocus := func(wantFocus bool) {
		memAddInstRef.Current.Add(1)
		if wantFocus {
			if expMemTarget != "" {
				needMemFocusTargetRef.Current.Store("ws-mem-add-tog-" + expMemTarget)
			} else {
				needMemFocusTargetRef.Current.Store("__mem_primary__")
			}
		}
		setMemAddOpen(false)
		setMemAddText("")
	}
	closeMemAdd := func() { closeMemAddWithFocus(true) }
	cancelMemAdd := func() {
		if memOpBusy || busy.hasLive("mem:op") {
			return
		}
		closeMemAdd()
	}
	closeMemEditWithFocus := func(wantFocus bool) {
		memEditInstRef.Current.Add(1)
		if wantFocus {
			if memEditTarget != "" && memEditIdx >= 0 {
				needMemFocusTargetRef.Current.Store(fmt.Sprintf("ws-mem-ed-%s-%d", memEditTarget, memEditIdx))
			} else if expMemTarget != "" {
				needMemFocusTargetRef.Current.Store("ws-mem-add-tog-" + expMemTarget)
			} else {
				needMemFocusTargetRef.Current.Store("__mem_primary__")
			}
		}
		setMemEditTarget("")
		setMemEditIdx(-1)
		setMemEditOrig("")
		setMemEditText("")
	}
	closeMemEdit := func() { closeMemEditWithFocus(true) }
	cancelMemEdit := func() {
		if memOpBusy || busy.hasLive("mem:op") {
			return
		}
		closeMemEdit()
	}

	var expMemTargetObj *memoryv1.Target
	if expMemTarget != "" && memState != nil {
		for _, t := range memState.GetTargets() {
			if t.GetName() == expMemTarget {
				expMemTargetObj = t
				break
			}
		}
	}
	var expMemEntries []string
	if expMemTargetObj != nil {
		expMemEntries = expMemTargetObj.GetEntries()
	}
	expMemHasEntries := len(expMemEntries) > 0

	activeMemAdd := memAddOpen && expMemTargetObj != nil
	activeMemResetConfirm := expMemTargetObj != nil &&
		memResetConfirm != "" &&
		memResetConfirm == expMemTarget &&
		expMemHasEntries
	activeMemEdit := expMemTargetObj != nil &&
		memEditTarget == expMemTarget &&
		memEditOrig != "" &&
		memEditIdx >= 0 &&
		memEditIdx < len(expMemEntries) &&
		expMemEntries[memEditIdx] == memEditOrig
	activeMemDel := expMemTargetObj != nil &&
		memDelTarget == expMemTarget &&
		memDelEntry != "" &&
		memDelIdx >= 0 &&
		memDelIdx < len(expMemEntries) &&
		expMemEntries[memDelIdx] == memDelEntry

	m.UseEffect(c, func() m.Cleanup {
		cleared := false
		if memResetConfirm != "" && !activeMemResetConfirm {
			setMemResetConfirm("")
			cleared = true
		}
		if (memEditTarget != "" || memEditOrig != "" || memEditIdx >= 0) && !activeMemEdit {
			memEditInstRef.Current.Add(1)
			setMemEditTarget("")
			setMemEditIdx(-1)
			setMemEditOrig("")
			setMemEditText("")
			cleared = true
		}
		if (memDelTarget != "" || memDelEntry != "" || memDelIdx >= 0) && !activeMemDel {
			confirmMemDelReturnIDRef.Current.Store("")
			setMemDelTarget("")
			setMemDelIdx(-1)
			setMemDelEntry("")
			cleared = true
		}
		if memAddOpen && !activeMemAdd {
			memAddInstRef.Current.Add(1)
			setMemAddOpen(false)
			setMemAddText("")
			cleared = true
		}
		if cleared && !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == "" {
			pendingConfirmFocusRef.Current.Store("ws-mem-scroll")
		}
		return nil
	}, memState, expMemTarget, memResetConfirm, activeMemResetConfirm, memEditTarget, memEditIdx, memEditOrig, activeMemEdit, memDelTarget, memDelIdx, memDelEntry, activeMemDel, memAddOpen, activeMemAdd, uiModalOpen)

	memFormOpen := activeMemAdd || activeMemEdit || activeMemDel || activeMemResetConfirm
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(memFormOpen)
		}
		return nil
	}, memFormOpen)

	memAddKey := ""
	if activeMemAdd {
		memAddKey = expMemTarget
	}
	prevMemAddKeyRef := m.UseRef(c, "")
	m.UseEffect(c, func() m.Cleanup {
		prev := prevMemAddKeyRef.Current
		prevMemAddKeyRef.Current = memAddKey
		if memAddKey != "" && memAddKey != prev && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-mem-add-in-" + memAddKey)
		}
		return nil
	}, memAddKey)

	memEditKey := ""
	if activeMemEdit {
		memEditKey = fmt.Sprintf("%s-%d", memEditTarget, memEditIdx)
	}
	prevMemEditKeyRef := m.UseRef(c, "")
	m.UseEffect(c, func() m.Cleanup {
		prev := prevMemEditKeyRef.Current
		prevMemEditKeyRef.Current = memEditKey
		if memEditKey != "" && memEditKey != prev && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-mem-edit-in-" + memEditKey)
		}
		return nil
	}, memEditKey)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		dismissed := false
		switch {
		case activeMemDel:
			if !memOpBusy && !busy.hasLive("mem:op") {
				retID := confirmMemDelReturnIDRef.Current.Swap("")
				if focusEpoch.inPane() {
					pendingConfirmFocusRef.Current.Store(cmp.Or(retID, "ws-mem-scroll"))
				}
				setMemDelTarget("")
				setMemDelIdx(-1)
				setMemDelEntry("")
			}
			dismissed = true
		case activeMemResetConfirm:
			if !memOpBusy && !busy.hasLive("mem:op") {
				if focusEpoch.inPane() {
					pendingConfirmFocusRef.Current.Store("ws-mem-rst-" + memResetConfirm)
				}
				setMemResetConfirm("")
			}
			dismissed = true
		case activeMemEdit:
			if !memOpBusy && !busy.hasLive("mem:op") {
				closeMemEditWithFocus(focusEpoch.inPane())
			}
			dismissed = true
		case activeMemAdd:
			if !memOpBusy && !busy.hasLive("mem:op") {
				closeMemAddWithFocus(focusEpoch.inPane())
			}
			dismissed = true
		}
		if dismissed {
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			memUnlocks.clear()
			seqRef.Current.Add(1)
			memAddInstRef.Current.Add(1)
			memEditInstRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	reloadMemoryWithSeq := func(expectedGen uint64, onDone func(uint64)) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepMem := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepMem() {
				memUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateMemLoading, keepMem, false)
			wsUpdateBool(updateMemRollbackResync, keepMem, false)
			if keepMem() {
				wsUpdateErr(updateMemErr, keepMem, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "mem", seq, false)
				updateMemDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
					if seq > d.err {
						d.err = seq
					}
					d.tick++
					return d
				})
			}
			return 0
		}
		if !gate.valid(profGen) {
			return 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepMem() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				memUnlocks.runUpTo(seq)
				wsUpdateBool(updateMemLoading, keepMem, false)
				wsUpdateBool(updateMemRollbackResync, func() bool {
					return keepMem() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		if onDone != nil {
			doneSeq := seq
			memUnlocks.add(seq, func() { onDone(doneSeq) })
		}
		keepMemLoad := func() bool {
			return keepMem() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateMemLoading, keepMem, true)
		if keepMemLoad() {
			wsUpdateErr(updateMemErr, keepMemLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepMem() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						memUnlocks.runUpTo(seq)
						wsUpdateBool(updateMemLoading, keepMem, false)
						wsUpdateBool(updateMemRollbackResync, func() bool {
							return keepMem() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepMem() {
					memUnlocks.runUpTo(seq)
					wsUpdateBool(updateMemLoading, keepMem, false)
					if loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateMemDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepMemLoad() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "mem", seq, false)
						updateMemDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepMemLoad() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepMem() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			mr, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).State(ctx, &memoryv1.StateRequest{Profile: reqProfile})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepMem() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateMemErr, keepMemLoad, msg, unimpl)
				updateMemRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepMem() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						return cur
					}
					if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
				loadFailed = true
				return
			}
			updateMemState(func(cur *memoryv1.StateResponse) *memoryv1.StateResponse {
				if !keepMemLoad() {
					return cur
				}
				return mr
			})
			wsUpdateErr(updateMemErr, keepMemLoad, "", false)
			updateMemRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepMem() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
					return cur
				}
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
				}
				return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
			})
			loadOK = true
		}()
		return seq
	}
	reloadMemory := func(expectedGen uint64, onDone ...func()) uint64 {
		if len(onDone) == 0 {
			return reloadMemoryWithSeq(expectedGen, nil)
		}
		return reloadMemoryWithSeq(expectedGen, func(uint64) {
			for _, fn := range onDone {
				if fn != nil {
					fn()
				}
			}
		})
	}

	memScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			memUnlocks.clear()
			seqRef.Current.Add(1)
			setMemState(nil)
			wsUpdateErr(updateMemErr, nil, "", false)
			setMemLoading(false)
			needMemFocusTargetRef.Current.Store("")
			pendingConfirmFocusRef.Current.Store("")
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			confirmMemDelReturnIDRef.Current.Store("")
			memAddInstRef.Current.Add(1)
			memEditInstRef.Current.Add(1)
			setExpMemTarget("")
			updateMemAdd(func(wsMemAddState) wsMemAddState { return wsMemAddState{} })
			updateMemEdit(func(wsMemEditState) wsMemEditState { return wsMemEditState{idx: -1} })
			updateMemDel(func(wsMemDelState) wsMemDelState { return wsMemDelState{idx: -1} })
			setMemResetConfirm("")
			setMemPendExpand("")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setMemRollbackResync(false)
		reloadMemory(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if memScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !memRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		memUnloaded := seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load()
		if memRollbackResync || (rollbackChanged && (memUnloaded || memLoading)) {
			setMemRollbackResync(false)
			reloadMemory(0)
		}
		return nil
	}, rollbackSeq, memRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	contentW := effW
	if contentW <= 0 || contentW > L.MaxFormW {
		contentW = L.MaxFormW
	}
	estInnerW := max(20, contentW-2*L.PaneX)
	estStackMemHdr := estInnerW < wsMemHdrStackRightW
	estStackMemActs := estInnerW < wsMemStackRightW

	memEmptyMsg := wsOfflineEmpty(p.app, "No memory state")
	memEst := 1
	if memState == nil {
		if !memLoading && memErr != "" {
			memEst += 1 + wsModalWrappedRows(memErr, estInnerW)
		} else if !memLoading {
			memEst += 1 + wsModalWrappedRows(memEmptyMsg, estInnerW)
		} else {
			memEst += 2
		}
	} else {
		if memErr != "" {
			memEst += wsModalWrappedRows(memErr, estInnerW) + 1
		}
		memTargets := memState.GetTargets()
		memEst += 1 + len(memTargets)
		cardInnerW := max(16, estInnerW-2*L.CardX-2)
		if expMemTarget != "" {
			for tIdx, t := range memTargets {
				if t.GetName() == expMemTarget {
					var topBtnLabels []string
					if !activeMemAdd {
						topBtnLabels = append(topBtnLabels, "+ Add note")
					}
					if activeMemResetConfirm && memResetConfirm == expMemTarget {
						topBtnLabels = append(topBtnLabels, "Confirm Reset", "Cancel")
					} else {
						topBtnLabels = append(topBtnLabels, "Reset")
					}
					memPathLbl := wsMiddleTruncatePath(wsShortHomePath(state.CleanText(t.GetPath())), wsMemPathMaxRunes)
					hdrRows := 1
					if memPathLbl == "" {
						hdrRows = wsWrapChipRows(cardInnerW, topBtnLabels, L.GapInline, L.GapWrapY)
					} else if estStackMemHdr || (activeMemResetConfirm && memResetConfirm == expMemTarget) {
						hdrRows = 1 + wsWrapChipRows(cardInnerW, topBtnLabels, L.GapInline, L.GapWrapY)
					}
					cardRows := 2 + hdrRows + 1
					if activeMemAdd {
						cardRows += 2
					}
					entries := t.GetEntries()
					if len(entries) == 0 {
						cardRows++
					} else {
						for entIdx, rawEnt := range entries {
							if activeMemEdit && memEditTarget == expMemTarget && entIdx == memEditIdx && memEditOrig == rawEnt {
								cardRows++
								continue
							}
							isConfirmDel := activeMemDel && memDelTarget == expMemTarget && entIdx == memDelIdx && memDelEntry == rawEnt
							entryTextW := cardInnerW
							if !estStackMemActs && !isConfirmDel {
								entryTextW = max(16, cardInnerW-14)
							}
							summary := "· " + wsOneLineSummary(rawEnt)
							cardRows += wsModalWrappedRows(summary, entryTextW)
							if isConfirmDel {
								cardRows += wsWrapChipRows(cardInnerW, []string{"Confirm Delete", "Cancel"}, L.GapInline, L.GapWrapY)
							} else if estStackMemActs {
								actLines := max(1, wsWrapTextLines(cardInnerW, []string{"Edit", "Delete"}, L.GapTextBtn))
								cardRows += actLines + max(0, actLines-1)*L.GapWrapY
							}
						}
					}
					if tIdx < len(memTargets)-1 || len(memState.GetPending()) > 0 || memState.GetApproval() {
						cardRows++
					}
					memEst += cardRows
					break
				}
			}
		}
		if pend := memState.GetPending(); len(pend) > 0 {
			memEst += 2
			if len(memTargets) > 0 && (expMemTarget == "" || memTargets[len(memTargets)-1].GetName() != expMemTarget) {
				memEst++
			}
			pendActRows := 1 + wsWrapChipRows(cardInnerW, []string{"Approve", "Reject"}, L.GapInline, L.GapWrapY)
			for _, st := range pend {
				changes := st.GetChanges()
				lim := len(changes)
				if memPendExpand != st.GetId() && lim > 3 {
					lim = 3
				}
				diffRows := 0
				for idx := 0; idx < lim; idx++ {
					if bef := wsOneLineSummary(changes[idx].GetBefore()); bef != "" {
						diffRows += wsModalWrappedRows("- "+bef, cardInnerW)
					}
					if aft := wsOneLineSummary(changes[idx].GetAfter()); aft != "" {
						diffRows += wsModalWrappedRows("+ "+aft, cardInnerW)
					}
				}
				if len(changes) > 3 {
					diffRows++
				}
				memEst += 2 + 1 + diffRows + pendActRows
			}
			memEst += max(0, len(pend)-1) * L.GapBlock
		} else if memState.GetApproval() {
			memEst++
		}
	}

	memScrolls := wsWillScroll(win.H, 7, memEst)
	memRightPad := wsScrollRightPad(L, memScrolls, 0)
	memRightOuter := memRightPad
	if memScrolls {
		memRightOuter++
	}
	innerW := max(20, contentW-L.PaneX-memRightOuter)
	memRowGap := L.GapCol
	if innerW < wsMemStackRightW {
		memRowGap = L.GapInline
	}
	provLabelColW := wsProviderLabelColW
	if innerW >= wsProvLabelWideRightW {
		provLabelColW = wsProviderLabelWideColW
	}

	memSvcName := cmp.Or(state.CleanText(memState.GetService()), "Built-in notes")
	memMode := "Auto-save"
	if memState != nil && memState.GetApproval() {
		memMode = "Approval required"
	}
	mountedMemBtns := make(map[string]bool)
	firstMemBtn := ""
	memRows := []m.Node{
		wsKeyNode("ws-mem-hdr", wsMicroHeaderRow(L, th, "Targets",
			m.Text(memSvcName+" · "+memMode, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
		)),
	}
	if memState == nil {
		memRows = append(memRows, wsKeyNode("ws-mem-status", wsEmptyOrErr(th, memLoading, "Loading memory state…", memErr, memUnimpl, memEmptyMsg)))
	} else {
		if memErr != "" {
			memRows = append(memRows, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
			}, wsEmptyOrErr(th, false, "", memErr, memUnimpl, "")).Key("ws-mem-err"))
		}
		memTargets := memState.GetTargets()
		for tIdx, item := range memTargets {
			t := item
			tName := t.GetName()
			if !memBusy {
				if firstMemBtn == "" {
					firstMemBtn = "ws-mem-mng-" + tName
				}
				mountedMemBtns["ws-mem-mng-"+tName] = true
			}
			tTitle := cmp.Or(state.CleanText(t.GetTitle()), tName)
			tCol := th.FGSecondary
			tLbl := "Off"
			tDot := "◦"
			if t.GetEnabled() {
				tCol = th.Success
				tLbl = "On"
				tDot = "●"
			}
			entries := t.GetEntries()
			usage := wsPlural(len(entries), "entry", "entries")
			if t.GetLimit() > 0 {
				usage += fmt.Sprintf(" · %d/%d chars", t.GetUsed(), t.GetLimit())
			}
			expanded := expMemTarget == tName
			manageLbl := "Manage"
			if expanded {
				manageLbl = "Done"
			}
			actionSt := m.NewStyle().W(wsBrowserActionColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
			memRows = append(memRows, m.HStack(
				m.HStack(
					m.Text(tDot, m.NewStyle().W(2).H(1).Fixed().FGColor(tCol).NoWrapText()),
					m.Text(tTitle, m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
				).Gap(0).Style(m.NewStyle().W(provLabelColW).H(1).Fixed().Align(m.AlignCenter).Clip()),
				m.Text(usage, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				wsStatusCell(th, tLbl, tCol, wsBrowserStatusColW),
				m.Box(m.Props{Style: actionSt}, uiBtn("ws-mem-mng-"+tName, manageLbl, m.ButtonText, m.RolePrimary, memBusy, func() {
					if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					if expMemTarget == tName {
						setExpMemTarget("")
					} else {
						setExpMemTarget(tName)
					}
					pendingConfirmFocusRef.Current.Store("")
					confirmMemDelReturnIDRef.Current.Store("")
					memAddInstRef.Current.Add(1)
					memEditInstRef.Current.Add(1)
					setMemAddOpen(false)
					setMemAddText("")
					setMemEditTarget("")
					setMemEditIdx(-1)
					setMemEditOrig("")
					setMemEditText("")
					setMemDelTarget("")
					setMemDelIdx(-1)
					setMemDelEntry("")
					setMemResetConfirm("")
				})),
			).Gap(memRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("memt-"+tName))

			if expanded {
				addNote := func(originID string) {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") || memAddInstRef.Current.Load() != renderMemAddInst {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Memory")
						return
					}
					txt := strings.TrimSpace(memAddText)
					if txt == "" {
						p.app.Notify("warning", "Memory", "Note text is required.")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLockUnless("mem:op", "add", isMemPendScope)
					if !ok {
						return
					}
					if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || memAddInstRef.Current.Load() != renderMemAddInst {
						unlock()
						return
					}
					startEpoch := focusEpoch.capture(originID)
					addInst := renderMemAddInst
					reqProfile := p.profile
					reqSwitchSeq := profileSwitchSeq
					go func() {
						handedOff := false
						defer func() {
							if !handedOff {
								unlock()
							}
						}()
						if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							return
						}
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Add(ctx, &memoryv1.AddRequest{
							Profile: reqProfile,
							Target:  tName,
							Text:    txt,
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Memory", state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Note added."))
							if memAddInstRef.Current.Load() == addInst {
								closeAddForm := func(waitSeq uint64) {
									if gate.valid(profGen) && memAddInstRef.Current.CompareAndSwap(addInst, addInst+1) {
										closeInst := addInst + 1
										needMemFocusTargetRef.Current.Store("")
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-mem-add-tog-" + tName,
												waitKey:       "mem_settle",
												waitSeq:       waitSeq,
												waitBusyScope: "mem:op",
											})
										}
										updateMemAdd(func(cur wsMemAddState) wsMemAddState {
											if !gate.valid(profGen) || memAddInstRef.Current.Load() != closeInst {
												return cur
											}
											return wsMemAddState{}
										})
									}
								}
								var finishOnce sync.Once
								finish := func(waitSeq uint64) {
									finishOnce.Do(func() {
										closeAddForm(waitSeq)
										unlock()
									})
								}
								waitSeq := reloadMemoryWithSeq(profGen, finish)
								if waitSeq > 0 {
									handedOff = true
								} else {
									finish(0)
									handedOff = true
								}
							} else {
								if reloadMemory(profGen, unlock) > 0 {
									handedOff = true
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateMemRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				}

				var topBtns []m.Node
				if !activeMemAdd {
					if !memBusy {
						mountedMemBtns["ws-mem-add-tog-"+tName] = true
					}
					topBtns = append(topBtns, wsKeyNode("mem-add-tog", uiBtn("ws-mem-add-tog-"+tName, "+ Add note", m.ButtonFlat, m.RolePrimary, memBusy, func() {
						if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
							return
						}
						pendingActionFocusRef.Current.Store(nil)
						needMemFocusTargetRef.Current.Store("")
						pendingConfirmFocusRef.Current.Store("")
						confirmMemDelReturnIDRef.Current.Store("")
						memAddInstRef.Current.Add(1)
						memEditInstRef.Current.Add(1)
						setMemEditTarget("")
						setMemEditIdx(-1)
						setMemEditOrig("")
						setMemEditText("")
						setMemDelTarget("")
						setMemDelIdx(-1)
						setMemDelEntry("")
						setMemResetConfirm("")
						setMemAddOpen(true)
					})))
				}
				if tName != "" && activeMemResetConfirm && memResetConfirm == tName {
					topBtns = append(topBtns,
						wsKeyNode("mem-rstok", uiBtnLoading("ws-mem-rstok-"+tName, "Confirm Reset", m.ButtonSolid, m.RoleDanger, memBusy, busy.is("mem:op", "reset"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Memory")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLockUnless("mem:op", "reset", isMemPendScope)
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-mem-rstok-" + tName)
							reqProfile := p.profile
							reqSwitchSeq := profileSwitchSeq
							go func() {
								handedOff := false
								defer func() {
									if !handedOff {
										unlock()
									}
								}()
								if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									return
								}
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Reset(ctx, &memoryv1.ResetRequest{
									Profile: reqProfile,
									Target:  tName,
								})
								if err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Memory", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), tTitle+" reset."))
									clearResetConfirm := func() {
										if gate.valid(profGen) {
											pendingConfirmFocusRef.Current.Store("")
											updateMemResetConfirm(func(cur string) string {
												if !gate.valid(profGen) || cur != tName {
													return cur
												}
												return ""
											})
										}
									}
									var finishOnce sync.Once
									finish := func() {
										finishOnce.Do(func() {
											clearResetConfirm()
											unlock()
										})
									}
									waitSeq := reloadMemory(profGen, finish)
									if waitSeq > 0 {
										handedOff = true
									} else {
										clearResetConfirm()
									}
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "ws-mem-add-tog-" + tName,
											waitKey:       "mem_settle",
											waitSeq:       waitSeq,
											waitBusyScope: "mem:op",
										})
									}
								} else {
									wsMarkMutationRollbackResync(updateMemRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						})),
						wsKeyNode("mem-rstno", uiBtnAutoFocus("ws-mem-rstno-"+tName, "Cancel", m.ButtonFlat, m.RoleDefault, memOpBusy, func() {
							if memOpBusy || busy.hasLive("mem:op") {
								return
							}
							pendingConfirmFocusRef.Current.Store("ws-mem-rst-" + tName)
							setMemResetConfirm("")
						})),
					)
				} else {
					if !memBusy && len(entries) > 0 {
						mountedMemBtns["ws-mem-rst-"+tName] = true
					}
					topBtns = append(topBtns, wsKeyNode("mem-rst", uiBtn("ws-mem-rst-"+tName, "Reset", m.ButtonFlat, m.RoleDanger, memBusy || len(entries) == 0, func() {
						if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
							return
						}
						pendingActionFocusRef.Current.Store(nil)
						needMemFocusTargetRef.Current.Store("")
						pendingConfirmFocusRef.Current.Store("")
						confirmMemDelReturnIDRef.Current.Store("")
						memAddInstRef.Current.Add(1)
						memEditInstRef.Current.Add(1)
						setMemAddOpen(false)
						setMemAddText("")
						setMemEditTarget("")
						setMemEditIdx(-1)
						setMemEditOrig("")
						setMemEditText("")
						setMemDelTarget("")
						setMemDelIdx(-1)
						setMemDelEntry("")
						setMemResetConfirm(tName)
					})))
				}

				stackMemHdr := innerW < wsMemHdrStackRightW
				stackMemActs := innerW < wsMemStackRightW
				memPathLbl := wsMiddleTruncatePath(wsShortHomePath(state.CleanText(t.GetPath())), wsMemPathMaxRunes)
				var mgrLines []m.Node
				if memPathLbl == "" {
					mgrLines = append(mgrLines, wsKeyNode("ws-mem-mgr-hdr", wrapActionRow(L, topBtns...)))
				} else if stackMemHdr || (activeMemResetConfirm && memResetConfirm == tName) {
					mgrLines = append(mgrLines, m.VStack(
						m.Text(memPathLbl, m.NewStyle().WPct(100).FGColor(th.FGSecondary).Truncate()),
						wrapActionRow(L, topBtns...),
					).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-mem-mgr-hdr"))
				} else {
					mgrLines = append(mgrLines, m.HStack(
						m.Text(memPathLbl, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
						m.HStack(topBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed()),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ws-mem-mgr-hdr"))
				}
				if activeMemAdd {
					mgrLines = append(mgrLines, m.HStack(
						m.Input(m.InputProps{
							ID:          "ws-mem-add-in-" + tName,
							Value:       &memAddText,
							Placeholder: "Add a note entry…",
							Rounded:     m.RadiusNone,
							OnChange:    setMemAddText,
							OnKeyDown:   wsEscapeKey(cancelMemAdd),
							OnSubmit:    func(string) { addNote("ws-mem-add-in-" + tName) },
							Style:       formInputStyle(th).Grow(1).MinW(0),
						}),
						uiBtnLoading("ws-mem-add-go-"+tName, "Save", m.ButtonSolid, m.RolePrimary, memBusy || strings.TrimSpace(memAddText) == "", busy.is("mem:op", "add"), func() { addNote("ws-mem-add-go-" + tName) }),
						uiBtn("ws-mem-add-can-"+tName, "Cancel", m.ButtonFlat, m.RoleDefault, memOpBusy, cancelMemAdd),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ws-mem-mgr-add"))
				}
				var entryLines []m.Node
				if len(entries) == 0 {
					entryLines = append(entryLines, m.Text("No entries", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-mem-entries-empty"))
				}
				for idx, rawEntry := range entries {
					ent := rawEntry
					entIdx := idx
					isEditing := tName != "" && activeMemEdit && memEditTarget == tName && entIdx == memEditIdx && memEditOrig == ent
					isConfirmDel := tName != "" && activeMemDel && memDelTarget == tName && entIdx == memDelIdx && memDelEntry == ent
					if isEditing {
						editInID := fmt.Sprintf("ws-mem-edit-in-%s-%d", tName, entIdx)
						editSaveID := fmt.Sprintf("ws-mem-edit-sv-%s-%d", tName, entIdx)
						saveEdit := func(originID string) {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") || memEditInstRef.Current.Load() != renderMemEditInst {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Memory")
								return
							}
							nextTxt := strings.TrimSpace(memEditText)
							if nextTxt == "" {
								p.app.Notify("warning", "Memory", "Entry text cannot be empty; use Delete to remove it.")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLockUnless("mem:op", "edit", isMemPendScope)
							if !ok {
								return
							}
							if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || memEditInstRef.Current.Load() != renderMemEditInst {
								unlock()
								return
							}
							startEpoch := focusEpoch.capture(originID)
							editInst := renderMemEditInst
							reqProfile := p.profile
							reqSwitchSeq := profileSwitchSeq
							go func() {
								handedOff := false
								defer func() {
									if !handedOff {
										unlock()
									}
								}()
								if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									return
								}
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Edit(ctx, &memoryv1.EditRequest{
									Profile: reqProfile,
									Target:  tName,
									Entry:   ent,
									Text:    nextTxt,
								})
								if err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Memory", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Entry updated."))
									if memEditInstRef.Current.Load() == editInst {
										closeEditForm := func(waitSeq uint64) {
											if gate.valid(profGen) && memEditInstRef.Current.CompareAndSwap(editInst, editInst+1) {
												closeInst := editInst + 1
												needMemFocusTargetRef.Current.Store("")
												if focusEpoch.canFocus(startEpoch) {
													setPendingFocus(&wsPendingFocus{
														target:        fmt.Sprintf("ws-mem-ed-%s-%d", tName, entIdx),
														waitKey:       "mem_settle",
														waitSeq:       waitSeq,
														waitBusyScope: "mem:op",
													})
												}
												updateMemEdit(func(cur wsMemEditState) wsMemEditState {
													if !gate.valid(profGen) || memEditInstRef.Current.Load() != closeInst {
														return cur
													}
													return wsMemEditState{idx: -1}
												})
											}
										}
										var finishOnce sync.Once
										finish := func(waitSeq uint64) {
											finishOnce.Do(func() {
												closeEditForm(waitSeq)
												unlock()
											})
										}
										waitSeq := reloadMemoryWithSeq(profGen, finish)
										if waitSeq > 0 {
											handedOff = true
										} else {
											finish(0)
											handedOff = true
										}
									} else {
										if reloadMemory(profGen, unlock) > 0 {
											handedOff = true
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateMemRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						}
						entryLines = append(entryLines, m.HStack(
							m.Input(m.InputProps{
								ID:        editInID,
								Value:     &memEditText,
								Rounded:   m.RadiusNone,
								OnChange:  setMemEditText,
								OnKeyDown: wsEscapeKey(cancelMemEdit),
								OnSubmit:  func(string) { saveEdit(editInID) },
								Style:     formInputStyle(th).Grow(1).MinW(0),
							}),
							uiBtnLoading(editSaveID, "Save", m.ButtonSolid, m.RolePrimary, memBusy || strings.TrimSpace(memEditText) == "", busy.is("mem:op", "edit"), func() { saveEdit(editSaveID) }),
							uiBtn(fmt.Sprintf("ws-mem-edit-no-%s-%d", tName, entIdx), "Cancel", m.ButtonFlat, m.RoleDefault, memOpBusy, cancelMemEdit),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("meme-%s-%d", tName, entIdx)))
						continue
					}
					var entActs []m.Node
					if isConfirmDel {
						delOkID := fmt.Sprintf("ws-mem-delok-%s-%d", tName, entIdx)
						entActs = append(entActs,
							wsKeyNode("mem-delok", uiBtnLoading(delOkID, "Confirm Delete", m.ButtonSolid, m.RoleDanger, memBusy, busy.is("mem:op", "remove"), func() {
								if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
									return
								}
								if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
									return
								}
								cli := p.app.Client()
								if cli == nil {
									wsNotifyOffline(p.app, "Memory")
									return
								}
								profGen, mounted := gate.current()
								if !mounted {
									return
								}
								unlock, ok := busy.tryLockUnless("mem:op", "remove", isMemPendScope)
								if !ok {
									return
								}
								startEpoch := focusEpoch.capture(delOkID)
								reqProfile := p.profile
								reqSwitchSeq := profileSwitchSeq
								go func() {
									handedOff := false
									defer func() {
										if !handedOff {
											unlock()
										}
									}()
									if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										return
									}
									ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
									defer cancel()
									resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Remove(ctx, &memoryv1.RemoveRequest{
										Profile: reqProfile,
										Target:  tName,
										Entry:   ent,
									})
									if err != nil {
										if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
											p.app.Notify("error", "Memory", state.ErrorMessage(err))
										}
										return
									}
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Entry deleted."))
										clearDelConfirm := func() {
											if gate.valid(profGen) {
												confirmMemDelReturnIDRef.Current.Store("")
												pendingConfirmFocusRef.Current.Store("")
												updateMemDel(func(cur wsMemDelState) wsMemDelState {
													if !gate.valid(profGen) || cur.target != tName || cur.idx != entIdx || cur.entry != ent {
														return cur
													}
													return wsMemDelState{idx: -1}
												})
											}
										}
										var finishOnce sync.Once
										finish := func() {
											finishOnce.Do(func() {
												clearDelConfirm()
												unlock()
											})
										}
										waitSeq := reloadMemory(profGen, finish)
										if waitSeq > 0 {
											handedOff = true
										} else {
											clearDelConfirm()
										}
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-mem-scroll",
												waitKey:       "mem_settle",
												waitSeq:       waitSeq,
												waitBusyScope: "mem:op",
											})
										}
									} else {
										wsMarkMutationRollbackResync(updateMemRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
									}
								}()
							})),
							wsKeyNode("mem-delno", uiBtnAutoFocus(fmt.Sprintf("ws-mem-delno-%s-%d", tName, entIdx), "Cancel", m.ButtonFlat, m.RoleDefault, memOpBusy, func() {
								if memOpBusy || busy.hasLive("mem:op") {
									return
								}
								confirmMemDelReturnIDRef.Current.Store("")
								pendingConfirmFocusRef.Current.Store(fmt.Sprintf("ws-mem-del-%s-%d", tName, entIdx))
								setMemDelTarget("")
								setMemDelIdx(-1)
								setMemDelEntry("")
							})),
						)
					} else {
						edID := fmt.Sprintf("ws-mem-ed-%s-%d", tName, entIdx)
						delID := fmt.Sprintf("ws-mem-del-%s-%d", tName, entIdx)
						if !memBusy {
							mountedMemBtns[edID] = true
							mountedMemBtns[delID] = true
						}
						entActs = append(entActs,
							wsKeyNode("mem-ed", uiBtn(edID, "Edit", m.ButtonText, m.RolePrimary, memBusy, func() {
								if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
									return
								}
								pendingActionFocusRef.Current.Store(nil)
								needMemFocusTargetRef.Current.Store("")
								pendingConfirmFocusRef.Current.Store("")
								confirmMemDelReturnIDRef.Current.Store("")
								memAddInstRef.Current.Add(1)
								memEditInstRef.Current.Add(1)
								setMemAddOpen(false)
								setMemAddText("")
								setMemEditTarget(tName)
								setMemEditIdx(entIdx)
								setMemEditOrig(ent)
								setMemEditText(ent)
								setMemDelTarget("")
								setMemDelIdx(-1)
								setMemDelEntry("")
								setMemResetConfirm("")
							})),
							wsKeyNode("mem-del", uiBtn(delID, "Delete", m.ButtonText, m.RoleDanger, memBusy, func() {
								if memBusy || busy.hasLive("mem:op") || busy.hasLive("mem:pend") {
									return
								}
								pendingActionFocusRef.Current.Store(nil)
								needMemFocusTargetRef.Current.Store("")
								pendingConfirmFocusRef.Current.Store("")
								confirmMemDelReturnIDRef.Current.Store(fmt.Sprintf("ws-mem-del-%s-%d", tName, entIdx))
								memAddInstRef.Current.Add(1)
								memEditInstRef.Current.Add(1)
								setMemAddOpen(false)
								setMemAddText("")
								setMemEditTarget("")
								setMemEditIdx(-1)
								setMemEditOrig("")
								setMemEditText("")
								setMemResetConfirm("")
								setMemDelTarget(tName)
								setMemDelIdx(entIdx)
								setMemDelEntry(ent)
							})),
						)
					}
					entSummary := "· " + wsOneLineSummary(ent)
					if stackMemActs || isConfirmDel {
						var actRow m.Node
						if isConfirmDel {
							actRow = wrapActionRow(L, entActs...)
						} else {
							actRow = wrapTextActionRow(L, entActs...)
						}
						entryLines = append(entryLines, m.VStack(
							m.Text(entSummary, m.NewStyle().WPct(100).FGColor(th.FG).WrapMode(m.WrapWord)),
							actRow,
						).Gap(0).Style(m.NewStyle().WPct(100)).Key(fmt.Sprintf("meme-%s-%d", tName, entIdx)))
					} else {
						entryLines = append(entryLines, m.HStack(
							m.Text(entSummary, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
							m.HStack(entActs...).Gap(L.GapTextBtn).Style(m.NewStyle().Fixed()),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("meme-%s-%d", tName, entIdx)))
					}
				}
				mgrLines = append(mgrLines, m.VStack(entryLines...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-mem-mgr-entries"))
				cardBotPad := 0
				if tIdx < len(memTargets)-1 || len(memState.GetPending()) > 0 || memState.GetApproval() {
					cardBotPad = 1
				}
				memCardBorder := th.Border
				if activeMemAdd || (activeMemEdit && memEditTarget == tName) {
					memCardBorder = th.Primary
				}
				memRows = append(memRows, m.Box(m.Props{
					Style: m.NewStyle().WPct(100).PadTRBL(0, 0, cardBotPad, 0),
				}, wsColoredCardPadY(L, th, memCardBorder, 0, 1, mgrLines...)).Key("memm-"+tName))
			}
		}

		pendingMem := memState.GetPending()
		if len(pendingMem) > 0 {
			anyPendBusy := memPendBusy || memOpBusy
			pendCards := make([]m.Node, 0, len(pendingMem))
			for _, item := range pendingMem {
				st := item
				sid := st.GetId()
				appLoading := sid != "" && busy.is("mem:pend", "app:"+sid)
				rejLoading := sid != "" && busy.is("mem:pend", "rej:"+sid)
				if !anyPendBusy && firstMemBtn == "" {
					firstMemBtn = "ws-mem-app-" + sid
				}
				hdrParts := []m.Node{
					m.Text(cmp.Or(wsCleanLabel(st.GetTarget()), "Notes"), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				}
				if orig := wsCleanLabel(st.GetOrigin()); orig != "" {
					hdrParts = append(hdrParts, statusTag(th, orig, th.Primary))
				}
				if created := wsFormatTime(st.GetCreated()); created != "" {
					hdrParts = append(hdrParts, m.Text(created, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
				}
				var diffLines []m.Node
				diffLines = append(diffLines, m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("memp-hdr"))
				changes := st.GetChanges()
				showAll := sid != "" && memPendExpand == sid
				limit := len(changes)
				if !showAll && limit > 3 {
					limit = 3
				}
				for idx := 0; idx < limit; idx++ {
					ch := changes[idx]
					if bef := wsOneLineSummary(ch.GetBefore()); bef != "" {
						diffLines = append(diffLines, m.Text("- "+bef, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key(fmt.Sprintf("memp-b-%d", idx)))
					}
					if aft := wsOneLineSummary(ch.GetAfter()); aft != "" {
						diffLines = append(diffLines, m.Text("+ "+aft, m.NewStyle().FGColor(th.Success).WrapMode(m.WrapWord)).Key(fmt.Sprintf("memp-a-%d", idx)))
					}
				}
				if len(changes) > 3 {
					moreLbl := fmt.Sprintf("+%d more %s", len(changes)-3, func() string {
						if len(changes)-3 == 1 {
							return "change"
						}
						return "changes"
					}())
					if showAll {
						moreLbl = "Show fewer changes"
					}
					diffLines = append(diffLines, m.HStack(
						flushTextBtn("ws-mem-more-"+sid, moreLbl, th.Primary, func() {
							if memPendExpand == sid {
								setMemPendExpand("")
							} else {
								setMemPendExpand(sid)
							}
						}),
					).Key("memp-more"))
				}
				diffLines = append(diffLines, wsKeyNode("memp-acts", wsCardActionRow(L,
					uiBtnLoading("ws-mem-app-"+sid, "Approve", m.ButtonSolid, m.RolePrimary, anyPendBusy, appLoading, func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						if anyPendBusy || busy.hasLive("mem:pend") || busy.hasLive("mem:op") {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, "Memory")
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLockUnless("mem:pend", "app:"+sid, isMemOpScope)
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-mem-app-" + sid)
						reqProfile := p.profile
						reqSwitchSeq := profileSwitchSeq
						go func() {
							handedOff := false
							defer func() {
								if !handedOff {
									unlock()
								}
							}()
							if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								return
							}
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Approve(ctx, &memoryv1.PendingRequest{
								Profile: reqProfile, Id: sid,
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", "Memory", state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Memory change approved."))
								waitSeq := reloadMemory(profGen, unlock)
								if waitSeq > 0 {
									handedOff = true
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "ws-mem-scroll",
											waitKey:       "mem",
											waitSeq:       waitSeq,
											waitBusyScope: "mem:pend",
										})
									}
								}
							} else {
								wsMarkMutationRollbackResync(updateMemRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					}),
					uiBtnLoading("ws-mem-rej-"+sid, "Reject", m.ButtonFlat, m.RoleDanger, anyPendBusy, rejLoading, func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						if anyPendBusy || busy.hasLive("mem:pend") || busy.hasLive("mem:op") {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, "Memory")
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLockUnless("mem:pend", "rej:"+sid, isMemOpScope)
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-mem-rej-" + sid)
						reqProfile := p.profile
						reqSwitchSeq := profileSwitchSeq
						go func() {
							handedOff := false
							defer func() {
								if !handedOff {
									unlock()
								}
							}()
							if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								return
							}
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Reject(ctx, &memoryv1.PendingRequest{
								Profile: reqProfile, Id: sid,
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", "Memory", state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Memory change rejected."))
								waitSeq := reloadMemory(profGen, unlock)
								if waitSeq > 0 {
									handedOff = true
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "ws-mem-scroll",
											waitKey:       "mem",
											waitSeq:       waitSeq,
											waitBusyScope: "mem:pend",
										})
									}
								}
							} else {
								wsMarkMutationRollbackResync(updateMemRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					}),
				)))
				pendCards = append(pendCards, wsKeyed("memp-"+sid, cardBoxColored(L, th, th.Warning, true, diffLines...)))
			}
			pendSec := editorialSection(L,
				microLabel(th, fmt.Sprintf("Pending approvals (%d)", len(pendingMem))),
				m.VStack(pendCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			)
			topPad := 0
			if len(memTargets) > 0 && (expMemTarget == "" || memTargets[len(memTargets)-1].GetName() != expMemTarget) {
				topPad = 1
			}
			memRows = append(memRows, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).PadTRBL(topPad, 0, 0, 0),
			}, pendSec).Key("ws-mem-pend"))
		} else if memState.GetApproval() {
			memRows = append(memRows, m.Text("None pending", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-mem-pend-empty"))
		}
	}

	memPrimaryFocus := func() string {
		if activeMemAdd && memAddKey != "" {
			return "ws-mem-add-in-" + memAddKey
		}
		if activeMemEdit && memEditKey != "" {
			return "ws-mem-edit-in-" + memEditKey
		}
		if memScrolls {
			return "ws-mem-scroll"
		}
		if firstMemBtn != "" {
			return firstMemBtn
		}
		return "ws-mem-ref"
	}
	resolveMemTarget := func(target string) string {
		if target == "__mem_primary__" {
			return memPrimaryFocus()
		}
		if target == "ws-mem-scroll" {
			if memScrolls {
				return "ws-mem-scroll"
			}
			if expMemTarget != "" && mountedMemBtns["ws-mem-add-tog-"+expMemTarget] {
				return "ws-mem-add-tog-" + expMemTarget
			}
			return memPrimaryFocus()
		}
		if strings.HasPrefix(target, "ws-mem-") && !mountedMemBtns[target] {
			if expMemTarget != "" && mountedMemBtns["ws-mem-add-tog-"+expMemTarget] {
				return "ws-mem-add-tog-" + expMemTarget
			}
			return memPrimaryFocus()
		}
		return target
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-mem-scroll", memScrolls, uiModalOpen, memPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			needMemFocusTargetRef.Current.Store("")
			return nil
		}
		if !activeMemAdd && !activeMemEdit && !memBusy {
			if target := needMemFocusTargetRef.Current.Swap(""); target != "" && appHandle.SetFocus != nil {
				resolved := resolveMemTarget(target)
				focusEpoch.allowTarget(resolved)
				appHandle.SetFocus(resolved)
			}
		}
		return nil
	}, activeMemAdd, activeMemEdit, memBusy, memScrolls, firstMemBtn, expMemTarget, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store("")
			return nil
		}
		target := pendingConfirmFocusRef.Current.Load()
		if target == "" || activeMemDel || activeMemResetConfirm {
			return nil
		}
		if strings.HasPrefix(target, "ws-mem-") && memBusy {
			return nil
		}
		pendingConfirmFocusRef.Current.Store("")
		if appHandle.SetFocus == nil {
			return nil
		}
		if strings.HasPrefix(target, "ws-mem-") && target != "ws-mem-scroll" {
			switch {
			case expMemTarget == "":
				target = "ws-mem-scroll"
			case strings.HasPrefix(target, "ws-mem-add-tog-"):
				if expMemTarget != strings.TrimPrefix(target, "ws-mem-add-tog-") || activeMemAdd {
					target = "ws-mem-scroll"
				}
			case strings.HasPrefix(target, "ws-mem-rst-"):
				rstTarget := strings.TrimPrefix(target, "ws-mem-rst-")
				if expMemTarget != rstTarget {
					target = "ws-mem-scroll"
				} else if !expMemHasEntries {
					if !activeMemAdd {
						target = "ws-mem-add-tog-" + rstTarget
					} else {
						target = "ws-mem-scroll"
					}
				}
			case strings.HasPrefix(target, "ws-mem-del-"):
				if !expMemHasEntries {
					target = "ws-mem-scroll"
				}
			}
		}
		resolved := resolveMemTarget(target)
		focusEpoch.allowTarget(resolved)
		appHandle.SetFocus(resolved)
		return nil
	}, memDelEntry, activeMemDel, memResetConfirm, activeMemResetConfirm, memEditOrig, activeMemEdit, memAddOpen, activeMemAdd, memBusy, expMemTarget, expMemHasEntries, memScrolls, firstMemBtn, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if memLoading || (p.app.Client() != nil && memState == nil && memErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(memPrimaryFocus())
		}
		return nil
	}, p.focusSeq, memLoading, memState, memErr, memScrolls, firstMemBtn, activeMemAdd, memAddKey, activeMemEdit, memEditKey, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		switch pf.waitKey {
		case "mem":
			if pf.waitSeq > 0 {
				if memDone.ok < pf.waitSeq {
					if memDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if memLoading {
				return nil
			}
		case "mem_settle":
			if pf.waitSeq > 0 {
				if (memDone.ok < pf.waitSeq && memDone.err < pf.waitSeq) || doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if memLoading {
				return nil
			}
		}
		if pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		appHandle.SetFocus(resolveMemTarget(pf.target))
		return nil
	}, memLoading, memBusy, memState, memScrolls, firstMemBtn, expMemTarget, activeMemAdd, activeMemEdit, busy.tick, memDone.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
		},
	},
		paneHeader(L, th, wsPaneTitle(th, "Memory"), refreshBtn("ws-mem-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Memory")
				return
			}
			reloadMemory(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-mem-scroll", memScrolls), Focusable: memScrolls,
			HandleRef: memScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(memRows...).Gap(0).Style(
			m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(1, memRightPad, 0, L.PaneX),
		))),
	)
})

// =============================================================================
// Resources: Browser
// =============================================================================

var wsBrowserComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	brDone, updateBrDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateBrDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	brStatus, updateBrStatus := m.UseUpdater(c, (*browserv1.StatusResponse)(nil))
	setBrStatus := func(v *browserv1.StatusResponse) {
		updateBrStatus(func(*browserv1.StatusResponse) *browserv1.StatusResponse { return v })
	}
	brServices, updateBrServices := m.UseUpdater(c, (*browserv1.ServicesResponse)(nil))
	setBrServices := func(v *browserv1.ServicesResponse) {
		updateBrServices(func(*browserv1.ServicesResponse) *browserv1.ServicesResponse { return v })
	}
	brLoadingState, updateBrLoading := m.UseUpdater(c, wsBoolState{})
	brLoading := brLoadingState.val
	setBrLoading := func(v bool) { wsUpdateBool(updateBrLoading, nil, v) }
	brErrState, updateBrErr := m.UseUpdater(c, wsErrState{})
	brErr, brUnimpl := brErrState.err, brErrState.unimpl
	brServicesErrState, updateBrServicesErr := m.UseUpdater(c, wsErrState{})
	brServicesErr, brServicesUnimpl := brServicesErrState.err, brServicesErrState.unimpl
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	brUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	brRollbackResyncState, updateBrRollbackResync := m.UseUpdater(c, wsBoolState{})
	brRollbackResync := brRollbackResyncState.val
	setBrRollbackResync := func(v bool) { wsUpdateBool(updateBrRollbackResync, nil, v) }
	brScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, brScrollRef, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			brUnlocks.clear()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadBrowser := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepBr := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepBr() {
				brUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateBrLoading, keepBr, false)
			wsUpdateBool(updateBrRollbackResync, keepBr, false)
			if keepBr() {
				wsUpdateErr(updateBrErr, keepBr, "", false)
				wsUpdateErr(updateBrServicesErr, keepBr, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "br", seq, false)
				updateBrDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
					if seq > d.err {
						d.err = seq
					}
					d.tick++
					return d
				})
			}
			return 0
		}
		if !gate.valid(profGen) {
			return 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepBr() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				brUnlocks.runUpTo(seq)
				wsUpdateBool(updateBrLoading, keepBr, false)
				wsUpdateBool(updateBrRollbackResync, func() bool {
					return keepBr() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			brUnlocks.add(seq, fn)
		}
		keepBrLoad := func() bool {
			return keepBr() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateBrLoading, keepBr, true)
		if keepBrLoad() {
			wsUpdateErr(updateBrErr, keepBrLoad, "", false)
			wsUpdateErr(updateBrServicesErr, keepBrLoad, "", false)
		}
		conn := cli.Conn()
		appCtx := p.app.Context()

		go func() {
			var statusOK atomic.Bool
			var statusFailed atomic.Bool
			var servicesOK atomic.Bool
			var servicesFailed atomic.Bool
			var switchAborted atomic.Bool
			defer func() {
				abortedForSwitch := switchAborted.Load() || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepBr() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						brUnlocks.runUpTo(seq)
						wsUpdateBool(updateBrLoading, keepBr, false)
						wsUpdateBool(updateBrRollbackResync, func() bool {
							return keepBr() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepBr() {
					brUnlocks.runUpTo(seq)
					wsUpdateBool(updateBrLoading, keepBr, false)
					if statusOK.Load() || servicesOK.Load() {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateBrDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepBrLoad() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if statusFailed.Load() || servicesFailed.Load() {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "br", seq, false)
						updateBrDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepBrLoad() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					updateBrRollbackResync(func(cur wsBoolState) wsBoolState {
						if !keepBr() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
							return cur
						}
						if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
						}
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
					})
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted.Store(true)
				return
			}
			if !keepBr() {
				return
			}
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			brSvc := browserv1connect.NewBrowserServiceClient(conn)
			var bwg sync.WaitGroup
			bwg.Add(2)
			go func() {
				defer bwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if !keepBr() {
					return
				}
				bs, err := brSvc.Status(ctx, &browserv1.StatusRequest{Profile: reqProfile})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if !keepBr() {
					return
				}
				if err != nil {
					msg, unimpl := wsErrMessage(err)
					wsUpdateErr(updateBrErr, keepBrLoad, msg, unimpl)
					statusFailed.Store(true)
				} else {
					updateBrStatus(func(cur *browserv1.StatusResponse) *browserv1.StatusResponse {
						if !keepBrLoad() {
							return cur
						}
						return bs
					})
					wsUpdateErr(updateBrErr, keepBrLoad, "", false)
					statusOK.Store(true)
				}
			}()
			go func() {
				defer bwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if !keepBr() {
					return
				}
				bsv, serr := brSvc.Services(ctx, &browserv1.ServicesRequest{Profile: reqProfile})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if !keepBr() {
					return
				}
				if serr != nil {
					msg, unimpl := wsErrMessage(serr)
					wsUpdateErr(updateBrServicesErr, keepBrLoad, msg, unimpl)
					servicesFailed.Store(true)
				} else {
					updateBrServices(func(cur *browserv1.ServicesResponse) *browserv1.ServicesResponse {
						if !keepBrLoad() {
							return cur
						}
						return bsv
					})
					wsUpdateErr(updateBrServicesErr, keepBrLoad, "", false)
					servicesOK.Store(true)
				}
			}()
			bwg.Wait()
		}()
		return seq
	}

	brScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			brUnlocks.clear()
			seqRef.Current.Add(1)
			setBrStatus(nil)
			setBrServices(nil)
			wsUpdateErr(updateBrErr, nil, "", false)
			wsUpdateErr(updateBrServicesErr, nil, "", false)
			setBrLoading(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setBrRollbackResync(false)
		reloadBrowser(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if brScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !brRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		brUnloaded := seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load()
		if brRollbackResync || (rollbackChanged && (brUnloaded || brLoading)) {
			setBrRollbackResync(false)
			reloadBrowser(0)
		}
		return nil
	}, rollbackSeq, brRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	brDisplayErr := brErr
	brDisplayUnimpl := brUnimpl
	if brServicesErr != "" {
		switch {
		case brDisplayErr == "":
			brDisplayErr = brServicesErr
			brDisplayUnimpl = brServicesUnimpl
		case brServicesErr != brDisplayErr:
			brDisplayErr = brDisplayErr + "\n" + brServicesErr
			brDisplayUnimpl = brDisplayUnimpl && brServicesUnimpl
		default:
			brDisplayUnimpl = brDisplayUnimpl && brServicesUnimpl
		}
	}

	contentW := effW
	if contentW <= 0 || contentW > L.MaxFormW {
		contentW = L.MaxFormW
	}
	brEmptyMsg := wsOfflineEmpty(p.app, "No browser providers")
	brConnected := brStatus != nil && brStatus.GetConnected()
	hasBrData := brStatus != nil || len(brServices.GetServices()) > 0
	brErrW := max(20, contentW-2*L.PaneX)
	brEst := 2
	if !hasBrData {
		if !brLoading && brDisplayErr != "" {
			brEst += wsModalWrappedRows(brDisplayErr, brErrW)
		} else if !brLoading {
			brEst += wsModalWrappedRows(brEmptyMsg, brErrW)
		} else {
			brEst++
		}
	} else {
		if brDisplayErr != "" {
			brEst += wsModalWrappedRows(brDisplayErr, brErrW) + 1
		}
		if brConnected && brStatus.GetUrl() != "" {
			brEst++
		}
		if n := len(brServices.GetServices()); n > 0 {
			brEst += n
		} else if brLoading || (!brConnected && brDisplayErr == "") {
			brEst++
		}
	}
	scrolls := wsWillScroll(win.H, 7, brEst)
	rightPad := wsScrollRightPad(L, scrolls, 0)
	rightOuter := rightPad
	if scrolls {
		rightOuter++
	}
	innerW := max(20, contentW-L.PaneX-rightOuter)
	rowGap := L.GapCol
	if innerW < wsMemStackRightW {
		rowGap = L.GapInline
	}
	provLabelColW := wsProviderLabelColW
	if innerW >= wsProvLabelWideRightW {
		provLabelColW = wsProviderLabelWideColW
	}
	brDescBudget := innerW - provLabelColW - wsBrowserStatusColW - wsBrowserActionColW - (rowGap * 3)

	brDotGlyph, brDotCol, brDotLbl := "◦", th.FGSecondary, "Disconnected"
	if brConnected {
		brDotGlyph, brDotCol, brDotLbl = "●", th.Success, "Connected"
	}
	firstBrBtn := ""
	brDiscBusy := busy.has("br:disc")
	var brDiscBtn m.Node
	if brConnected {
		brDiscBtn = uiBtnLoading("ws-br-disc", "Disconnect", m.ButtonText, m.RoleDanger, brDiscBusy, busy.is("br:disc", "disconnect"), func() {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Browser")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock("br:disc", "disconnect")
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture("ws-br-disc")
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			go func() {
				handedOff := false
				defer func() {
					if !handedOff {
						unlock()
					}
				}()
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				resp, err := browserv1connect.NewBrowserServiceClient(cli.Conn()).Disconnect(ctx, &browserv1.DisconnectRequest{
					Profile: reqProfile,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Browser", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if resp.GetHeld() {
						p.app.Notify("warning", "Browser", cmp.Or(state.CleanText(resp.GetNote()), "Browser remains attached via environment variable."))
					} else {
						p.app.Notify("success", "Browser", cmp.Or(state.CleanText(resp.GetNote()), "Browser disconnected."))
					}
					waitSeq := reloadBrowser(profGen, unlock)
					if waitSeq > 0 {
						handedOff = true
						if !resp.GetHeld() && focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "ws-br-scroll",
								waitKey:       "br",
								waitSeq:       waitSeq,
								waitBusyScope: "br:disc",
							})
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateBrRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		})
	}

	brRows := []m.Node{
		wsKeyNode("ws-br-hdr", wsMicroHeaderRow(L, th, "Backends",
			wsKeyNode("ws-br-dot", statusDot(th, brDotGlyph, brDotLbl, brDotCol, brDotCol, m.Color{})),
			wsKeyNode("ws-br-disc", brDiscBtn),
		)),
	}
	if !hasBrData {
		brRows = append(brRows, wsKeyNode("ws-br-status", wsEmptyOrErr(th, brLoading, "Loading browser providers…", brDisplayErr, brDisplayUnimpl, brEmptyMsg)))
	} else {
		if brDisplayErr != "" {
			brRows = append(brRows, m.Box(m.Props{
				Key:   "ws-br-err",
				Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
			}, wsEmptyOrErr(th, false, "", brDisplayErr, brDisplayUnimpl, "")))
		}
		if brConnected && brStatus.GetUrl() != "" {
			brRows = append(brRows, m.Text("Endpoint: "+state.CleanText(brStatus.GetUrl()), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("ws-br-endpoint"))
		}
		if len(brServices.GetServices()) == 0 {
			if brLoading {
				brRows = append(brRows, m.Spinner(m.SpinnerProps{Label: "Loading browser providers…"}).Key("ws-br-status"))
			} else if !brConnected && brDisplayErr == "" {
				brRows = append(brRows, m.Text("No browser providers", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-br-status"))
			}
		}
		for _, item := range brServices.GetServices() {
			bs := item
			bName := bs.GetName()
			bKey := cmp.Or(bName, "local")
			bTitle := cmp.Or(state.CleanText(bs.GetTitle()), bName, "Local")
			stLbl, stCol, needsCfg := wsBrowserState(th, bs, brConnected)
			var actBtn m.Node
			if !needsCfg && bs.GetReady() && !bs.GetChosen() {
				brUseBusy := busy.has("br:use")
				if !brUseBusy && firstBrBtn == "" {
					firstBrBtn = "ws-br-use-" + bKey
				}
				setVal := bName
				if strings.EqualFold(strings.TrimSpace(bName), "local") {
					setVal = ""
				}
				actBtn = uiBtnLoading("ws-br-use-"+bKey, "Use", m.ButtonText, m.RolePrimary, brUseBusy, busy.is("br:use", bKey), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Browser")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock("br:use", bKey)
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-br-use-" + bKey)
					reqProfile := p.profile
					reqSwitchSeq := profileSwitchSeq
					go func() {
						handedOff := false
						defer func() {
							if !handedOff {
								unlock()
							}
						}()
						if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							return
						}
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Set(ctx, &configv1.SetRequest{
							Profile: reqProfile,
							Key:     "browser.cloud_provider",
							Value:   setVal,
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Browser", state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("success", "Browser", cmp.Or(state.CleanText(resp.GetNote()), "Browser set to "+bTitle+"."))
							waitSeq := reloadBrowser(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "ws-br-scroll",
										waitKey:       "br",
										waitSeq:       waitSeq,
										waitBusyScope: "br:use",
									})
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateBrRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				})
			} else if needsCfg && p.openSettings != nil {
				if firstBrBtn == "" {
					firstBrBtn = "ws-br-cfg-" + bKey
				}
				sec := cmp.Or(bs.GetSection(), "browser")
				firstKey := ""
				if keys := bs.GetKeys(); len(keys) > 0 {
					firstKey = keys[0]
				}
				actBtn = flushTextBtn("ws-br-cfg-"+bKey, "Configure", th.Primary, func() {
					p.openSettings(sec, firstKey)
				})
			}
			about := wsOneLineSummary(cmp.Or(bs.GetAbout(), bs.GetGroup()))
			if brDescBudget > 0 {
				about = wsTruncateClean(about, brDescBudget)
			}
			actionSt := m.NewStyle().W(wsBrowserActionColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
			var actionSlot m.Node
			if actBtn != nil {
				actionSlot = m.Box(m.Props{Style: actionSt}, actBtn)
			} else {
				actionSlot = m.Box(m.Props{Style: actionSt})
			}
			brRows = append(brRows, m.HStack(
				m.Text(bTitle, m.NewStyle().FGColor(th.FG).Bold().W(provLabelColW).Fixed().NoWrapText().Truncate()),
				m.Text(about, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				wsStatusCell(th, stLbl, stCol, wsBrowserStatusColW),
				actionSlot,
			).Gap(rowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("brs-"+bKey))
		}
	}

	if firstBrBtn == "" && brConnected && !brDiscBusy {
		firstBrBtn = "ws-br-disc"
	}
	brPrimaryFocus := func() string {
		if scrolls {
			return "ws-br-scroll"
		}
		if firstBrBtn != "" {
			return firstBrBtn
		}
		return "ws-br-ref"
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-br-scroll", scrolls, uiModalOpen, brPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if brLoading || (p.app.Client() != nil && brStatus == nil && brDisplayErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(brPrimaryFocus())
		}
		return nil
	}, p.focusSeq, brLoading, brStatus, brServices, brErr, brServicesErr, scrolls, firstBrBtn, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "br" {
			if pf.waitSeq > 0 {
				if brDone.ok < pf.waitSeq {
					if brDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if brLoading {
				return nil
			}
		}
		if pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		target := pf.target
		if target == "ws-br-scroll" && !scrolls {
			target = brPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, brLoading, scrolls, firstBrBtn, busy.tick, brDone.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
		},
	},
		paneHeader(L, th, wsPaneTitle(th, "Browser"), refreshBtn("ws-br-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Browser")
				return
			}
			reloadBrowser(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-br-scroll", scrolls), Focusable: scrolls,
			HandleRef: brScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(brRows...).Gap(0).Style(
			m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(1, rightPad, 0, L.PaneX),
		))),
	)
})

// =============================================================================
// Resources: Media (Image & Video Generation)
// =============================================================================

var wsMediaComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	genDone, updateGenDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	mediaScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, mediaScrollRef, p.profile, profileSwitchSeq)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateGenDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	imgGen, updateImgGen := m.UseUpdater(c, (*generatev1.ListResponse)(nil))
	setImgGen := func(v *generatev1.ListResponse) {
		updateImgGen(func(*generatev1.ListResponse) *generatev1.ListResponse { return v })
	}
	imgLoadingState, updateImgLoading := m.UseUpdater(c, wsBoolState{})
	imgLoading := imgLoadingState.val
	setImgLoading := func(v bool) { wsUpdateBool(updateImgLoading, nil, v) }
	imgGenErrState, updateImgGenErr := m.UseUpdater(c, wsErrState{})
	imgGenErr, imgGenUnimpl := imgGenErrState.err, imgGenErrState.unimpl
	vidGen, updateVidGen := m.UseUpdater(c, (*generatev1.ListResponse)(nil))
	setVidGen := func(v *generatev1.ListResponse) {
		updateVidGen(func(*generatev1.ListResponse) *generatev1.ListResponse { return v })
	}
	vidLoadingState, updateVidLoading := m.UseUpdater(c, wsBoolState{})
	vidLoading := vidLoadingState.val
	setVidLoading := func(v bool) { wsUpdateBool(updateVidLoading, nil, v) }
	vidGenErrState, updateVidGenErr := m.UseUpdater(c, wsErrState{})
	vidGenErr, vidGenUnimpl := vidGenErrState.err, vidGenErrState.unimpl
	mediaStatusErrState, updateMediaStatusErr := m.UseUpdater(c, wsErrState{})
	mediaStatusErr := mediaStatusErrState.err
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	mediaUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	lastProfileRef := m.UseRef(c, p.profile)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	mediaRollbackResyncState, updateMediaRollbackResync := m.UseUpdater(c, wsBoolState{})
	mediaRollbackResync := mediaRollbackResyncState.val
	setMediaRollbackResync := func(v bool) { wsUpdateBool(updateMediaRollbackResync, nil, v) }

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			mediaUnlocks.clear()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadMedia := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepMedia := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepMedia() {
				mediaUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateImgLoading, keepMedia, false)
			wsUpdateBool(updateVidLoading, keepMedia, false)
			wsUpdateBool(updateMediaRollbackResync, keepMedia, false)
			if keepMedia() {
				wsUpdateErr(updateImgGenErr, keepMedia, "", false)
				wsUpdateErr(updateVidGenErr, keepMedia, "", false)
				wsUpdateErr(updateMediaStatusErr, keepMedia, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "gen", seq, false)
				updateGenDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
					if seq > d.err {
						d.err = seq
					}
					d.tick++
					return d
				})
			}
			return 0
		}
		if !gate.valid(profGen) {
			return 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepMedia() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				mediaUnlocks.runUpTo(seq)
				wsUpdateBool(updateImgLoading, keepMedia, false)
				wsUpdateBool(updateVidLoading, keepMedia, false)
				wsUpdateBool(updateMediaRollbackResync, func() bool {
					return keepMedia() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			mediaUnlocks.add(seq, fn)
		}
		keepMediaLoad := func() bool {
			return keepMedia() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateImgLoading, keepMedia, true)
		wsUpdateBool(updateVidLoading, keepMedia, true)
		if keepMediaLoad() {
			wsUpdateErr(updateImgGenErr, keepMediaLoad, "", false)
			wsUpdateErr(updateVidGenErr, keepMediaLoad, "", false)
			wsUpdateErr(updateMediaStatusErr, keepMediaLoad, "", false)
		}

		conn := cli.Conn()
		appCtx := p.app.Context()

		go func() {
			loadOK := false
			loadFailed := false
			var switchAborted atomic.Bool
			defer func() {
				abortedForSwitch := switchAborted.Load() || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepMedia() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						mediaUnlocks.runUpTo(seq)
						wsUpdateBool(updateImgLoading, keepMedia, false)
						wsUpdateBool(updateVidLoading, keepMedia, false)
						wsUpdateBool(updateMediaRollbackResync, func() bool {
							return keepMedia() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepMedia() {
					mediaUnlocks.runUpTo(seq)
					wsUpdateBool(updateImgLoading, keepMedia, false)
					wsUpdateBool(updateVidLoading, keepMedia, false)
					if loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateGenDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepMediaLoad() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "gen", seq, false)
						updateGenDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepMediaLoad() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted.Store(true)
				return
			}
			if !keepMedia() {
				return
			}
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			genSvc := generatev1connect.NewGenerateServiceClient(conn)
			statusSvc := statusv1connect.NewStatusServiceClient(conn)
			cfgSvc := configv1connect.NewConfigServiceClient(conn)

			var (
				gwg       sync.WaitGroup
				imgRes    *generatev1.ListResponse
				imgErr    error
				vidRes    *generatev1.ListResponse
				vidErr    error
				medRep    *statusv1.ReportResponse
				medRepErr error
				imgCfgRes *configv1.GetResponse
				vidCfgRes *configv1.GetResponse
			)
			gwg.Add(5)
			go func() {
				defer gwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				imgRes, imgErr = genSvc.List(ctx, &generatev1.ListRequest{
					Profile: reqProfile,
					Kind:    generatev1.Kind_KIND_IMAGE,
					Bare:    true,
				})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
				}
			}()
			go func() {
				defer gwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				vidRes, vidErr = genSvc.List(ctx, &generatev1.ListRequest{
					Profile: reqProfile,
					Kind:    generatev1.Kind_KIND_VIDEO,
					Bare:    true,
				})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
				}
			}()
			go func() {
				defer gwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				medRep, medRepErr = statusSvc.Report(ctx, &statusv1.ReportRequest{
					Profile: reqProfile,
					Depth:   statusv1.Depth_DEPTH_FULL,
					Section: "media",
				})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
				}
			}()
			go func() {
				defer gwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				res, err := cfgSvc.Get(ctx, &configv1.GetRequest{
					Profile: reqProfile,
					Key:     "image_gen.provider",
				})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if err == nil {
					imgCfgRes = res
				}
			}()
			go func() {
				defer gwg.Done()
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				res, err := cfgSvc.Get(ctx, &configv1.GetRequest{
					Profile: reqProfile,
					Key:     "video_gen.provider",
				})
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					switchAborted.Store(true)
					return
				}
				if err == nil {
					vidCfgRes = res
				}
			}()
			gwg.Wait()

			if switchAborted.Load() || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted.Store(true)
				return
			}
			if !keepMedia() {
				return
			}
			statusUnavailable := medRepErr != nil && medRep == nil
			nextStatusErr := ""
			if statusUnavailable {
				nextStatusErr = state.ErrorMessage(medRepErr)
			}
			wsUpdateErr(updateMediaStatusErr, keepMediaLoad, nextStatusErr, false)
			imgRow, vidRow := wsMediaStatusRows(medRep)
			imgChosen := wsExtractChosenProvider(imgCfgRes)
			vidChosen := wsExtractChosenProvider(vidCfgRes)
			if imgErr != nil {
				msg, unimpl := wsErrMessage(imgErr)
				wsUpdateErr(updateImgGenErr, keepMediaLoad, msg, unimpl)
			} else {
				mergedImg := wsMergeGenStatus(imgRes, generatev1.Kind_KIND_IMAGE, imgRow, imgChosen, statusUnavailable)
				updateImgGen(func(cur *generatev1.ListResponse) *generatev1.ListResponse {
					if !keepMediaLoad() {
						return cur
					}
					return mergedImg
				})
				wsUpdateErr(updateImgGenErr, keepMediaLoad, "", false)
			}
			if vidErr != nil {
				msg, unimpl := wsErrMessage(vidErr)
				wsUpdateErr(updateVidGenErr, keepMediaLoad, msg, unimpl)
			} else {
				mergedVid := wsMergeGenStatus(vidRes, generatev1.Kind_KIND_VIDEO, vidRow, vidChosen, statusUnavailable)
				updateVidGen(func(cur *generatev1.ListResponse) *generatev1.ListResponse {
					if !keepMediaLoad() {
						return cur
					}
					return mergedVid
				})
				wsUpdateErr(updateVidGenErr, keepMediaLoad, "", false)
			}
			updateMediaRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepMedia() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
					return cur
				}
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
				}
				return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
			})
			if imgErr != nil && vidErr != nil {
				loadFailed = true
			} else {
				loadOK = true
			}
		}()
		return seq
	}

	mediaScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			mediaUnlocks.clear()
			seqRef.Current.Add(1)
			setImgGen(nil)
			wsUpdateErr(updateImgGenErr, nil, "", false)
			setImgLoading(false)
			setVidGen(nil)
			wsUpdateErr(updateVidGenErr, nil, "", false)
			setVidLoading(false)
			wsUpdateErr(updateMediaStatusErr, nil, "", false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setMediaRollbackResync(false)
		reloadMedia(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if mediaScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !mediaRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		mediaUnloaded := seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load()
		if mediaRollbackResync || (rollbackChanged && (mediaUnloaded || imgLoading || vidLoading)) {
			setMediaRollbackResync(false)
			reloadMedia(0)
		}
		return nil
	}, rollbackSeq, mediaRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	contentW := effW
	if contentW <= 0 || contentW > L.MaxFormW {
		contentW = L.MaxFormW
	}
	estInnerW := max(20, contentW-2*L.PaneX)

	imgEmptyMsg := wsOfflineEmpty(p.app, "No image providers")
	vidEmptyMsg := wsOfflineEmpty(p.app, "No video providers")
	mediaStatusUnavailable := mediaStatusErr != ""
	mediaStatusNote := ""
	if mediaStatusUnavailable && (imgGen != nil || vidGen != nil || (imgGenErr != mediaStatusErr && vidGenErr != mediaStatusErr)) {
		mediaStatusNote = "Could not load media status: " + mediaStatusErr
	}
	estRows := 1 + 1 + L.GapBlock*2
	if mediaStatusNote != "" {
		estRows += wsModalWrappedRows(mediaStatusNote, estInnerW) + L.GapBlock
	}
	estGenGroup := func(resp *generatev1.ListResponse, loading bool, errMsg, emptyMsg string) int {
		rows := 1 // group header
		if resp == nil {
			if !loading && errMsg != "" {
				return rows + wsModalWrappedRows(errMsg, estInnerW)
			}
			if !loading {
				return rows + wsModalWrappedRows(emptyMsg, estInnerW)
			}
			return rows + 1
		}
		if h := wsVisibleGenHindrance(resp); h != "" {
			rows += wsModalWrappedRows(h, estInnerW)
		}
		if n := len(resp.GetServices()); n == 0 {
			if errMsg != "" {
				rows += wsModalWrappedRows(errMsg, estInnerW)
			} else {
				rows += wsModalWrappedRows(emptyMsg, estInnerW)
			}
		} else {
			if errMsg != "" {
				rows += wsModalWrappedRows(errMsg, estInnerW) + 1
			}
			rows += n
		}
		return rows
	}
	estRows += estGenGroup(imgGen, imgLoading, imgGenErr, imgEmptyMsg)
	estRows += estGenGroup(vidGen, vidLoading, vidGenErr, vidEmptyMsg)

	scrolls := wsWillScroll(win.H, 7, estRows)
	rightPad := wsScrollRightPad(L, scrolls, 0)
	rightOuter := rightPad
	if scrolls {
		rightOuter++
	}
	innerW := max(20, contentW-L.PaneX-rightOuter)
	rowGap := L.GapCol
	if innerW < wsMemStackRightW {
		rowGap = L.GapInline
	}
	provLabelColW := wsProviderLabelColW
	if innerW >= wsProvLabelWideRightW {
		provLabelColW = wsProviderLabelWideColW
	}
	genDescBudget := innerW - provLabelColW - wsGenStatusColW - wsGenActionColW - (rowGap * 3)

	firstMediaBtn := ""
	renderGenGroup := func(title string, kind generatev1.Kind, resp *generatev1.ListResponse, loading bool, errMsg string, unimpl bool, emptyMsg string, extraBtnID string, extraBtn m.Node) m.Node {
		var hdrTrailing []m.Node
		if resp != nil {
			anyReady := false
			for _, sv := range resp.GetServices() {
				switch sv.GetState() {
				case generatev1.State_STATE_IN_USE, generatev1.State_STATE_READY, generatev1.State_STATE_FREE:
					anyReady = true
				}
				if anyReady {
					break
				}
			}
			var hdrStatus m.Node
			if mediaStatusUnavailable {
				hdrStatus = m.Text("Status unavailable", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
			} else if !resp.GetOn() && kind == generatev1.Kind_KIND_VIDEO {
				hdrStatus = m.Text("Disabled", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
			} else if serving := state.CleanText(resp.GetServing()); serving != "" {
				hdrStatus = m.Text("Serving: "+serving, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
			} else if chosen := state.CleanText(resp.GetChosen()); chosen != "" {
				hdrStatus = m.Text("Selected: "+chosen+" (not ready)", m.NewStyle().FGColor(th.Warning).NoWrapText().Fixed())
			} else if len(resp.GetServices()) > 0 {
				if anyReady && state.CleanText(resp.GetHindrance()) == "" {
					hdrStatus = m.Text("Serving: Auto", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
				} else if !anyReady {
					hdrStatus = m.Text("None ready", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
				}
			}
			if hdrStatus != nil {
				hdrTrailing = append(hdrTrailing, wsKeyNode("ws-gen-hdr-st", hdrStatus))
			}
		}
		if extraBtn != nil {
			if firstMediaBtn == "" && extraBtnID != "" {
				firstMediaBtn = extraBtnID
			}
			hdrTrailing = append(hdrTrailing, wsKeyNode("ws-gen-hdr-btn", extraBtn))
		}
		grpRows := []m.Node{
			wsKeyNode("ws-gen-hdr", wsMicroHeaderRow(L, th, title, hdrTrailing...)),
		}
		if resp == nil {
			grpRows = append(grpRows, wsKeyNode("ws-gen-status", wsEmptyOrErr(th, loading, "Loading "+strings.ToLower(title)+"…", errMsg, unimpl, emptyMsg)))
		} else {
			if h := wsVisibleGenHindrance(resp); h != "" {
				grpRows = append(grpRows, m.Text(h, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ws-gen-hindrance"))
			}
			services := resp.GetServices()
			if len(services) == 0 {
				grpRows = append(grpRows, wsKeyNode("ws-gen-status", wsEmptyOrErr(th, false, "", errMsg, unimpl, emptyMsg)))
			} else if errMsg != "" {
				grpRows = append(grpRows, m.Box(m.Props{
					Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
				}, wsEmptyOrErr(th, false, "", errMsg, unimpl, "")).Key("ws-gen-err"))
			}
			for _, item := range services {
				sv := item
				sName := sv.GetName()
				chosen := sv.GetChosen() || (resp.GetChosen() != "" && strings.EqualFold(resp.GetChosen(), sName))
				stLbl, stCol, ready := wsGenState(th, sv.GetState(), sv.GetWords(), chosen)
				canChoose := ready && !chosen && sv.GetState() != generatev1.State_STATE_IN_USE
				genDesc := wsOneLineSummary(cmp.Or(sv.GetDescription(), sv.GetProviderTitle()))
				if genDescBudget > 0 {
					genDesc = wsTruncateClean(genDesc, genDescBudget)
				}
				var actBtn m.Node
				if canChoose {
					btnID := fmt.Sprintf("ws-gen-%d-%s", kind, sName)
					genScope := fmt.Sprintf("gen:%d", kind)
					genBusy := busy.has(genScope)
					if !genBusy && firstMediaBtn == "" {
						firstMediaBtn = btnID
					}
					actBtn = uiBtnLoading(btnID, "Use", m.ButtonText, m.RolePrimary, genBusy, busy.is(genScope, sName), func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, title)
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLock(genScope, sName)
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture(btnID)
						reqProfile := p.profile
						reqSwitchSeq := profileSwitchSeq
						go func() {
							handedOff := false
							defer func() {
								if !handedOff {
									unlock()
								}
							}()
							if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								return
							}
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := generatev1connect.NewGenerateServiceClient(cli.Conn()).Choose(ctx, &generatev1.ChooseRequest{
								Profile: reqProfile, Kind: kind, Service: sName,
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", title, state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("success", title, cmp.Or(state.CleanText(resp.GetNote()), "Selected "+sName+"."))
								waitSeq := reloadMedia(profGen, unlock)
								if waitSeq > 0 {
									handedOff = true
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "ws-media-scroll",
											waitKey:       "gen",
											waitSeq:       waitSeq,
											waitBusyScope: genScope,
										})
									}
								}
							} else {
								wsMarkMutationRollbackResync(updateMediaRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					})
				} else if !ready && sv.GetSection() != "" && p.openSettings != nil {
					cfgBtnID := fmt.Sprintf("ws-gen-cfg-%d-%s", kind, sName)
					if firstMediaBtn == "" {
						firstMediaBtn = cfgBtnID
					}
					sec, key := sv.GetSection(), sv.GetKey()
					actBtn = flushTextBtn(cfgBtnID, "Configure", th.Primary, func() {
						p.openSettings(sec, key)
					})
				}
				actionSt := m.NewStyle().W(wsGenActionColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
				var actionSlot m.Node
				if actBtn != nil {
					actionSlot = m.Box(m.Props{Style: actionSt}, actBtn)
				} else {
					actionSlot = m.Box(m.Props{Style: actionSt})
				}
				grpRows = append(grpRows, m.HStack(
					m.Text(cmp.Or(state.CleanText(sv.GetTitle()), sName), m.NewStyle().FGColor(th.FG).Bold().W(provLabelColW).Fixed().NoWrapText().Truncate()),
					m.Text(genDesc, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					wsStatusCell(th, stLbl, stCol, wsGenStatusColW),
					actionSlot,
				).Gap(rowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("gen-%d-%s", kind, sName)))
			}
		}
		return m.VStack(grpRows...).Gap(0).Style(m.NewStyle().WPct(100))
	}

	vidBusy := busy.has("gen:vid-tog")
	var vidToggle m.Node
	vidToggleID := ""
	if vidGen != nil && !mediaStatusUnavailable {
		vOn := vidGen.GetOn()
		vLbl := "Enable"
		vRole := m.RolePrimary
		if vOn {
			vLbl = "Disable"
			vRole = m.RoleDefault
		}
		if !vidBusy {
			vidToggleID = "ws-vid-tog"
		}
		vidToggle = uiBtnLoading("ws-vid-tog", vLbl, m.ButtonText, vRole, vidBusy, busy.is("gen:vid-tog", "toggle"), func() {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Video Generation")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock("gen:vid-tog", "toggle")
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture("ws-vid-tog")
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			go func() {
				handedOff := false
				defer func() {
					if !handedOff {
						unlock()
					}
				}()
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				if _, err := generatev1connect.NewGenerateServiceClient(cli.Conn()).Videos(ctx, &generatev1.VideosRequest{
					Profile: reqProfile, On: !vOn,
				}); err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Video Generation", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					waitSeq := reloadMedia(profGen, unlock)
					if waitSeq > 0 {
						handedOff = true
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "ws-vid-tog",
								fallback:      "ws-media-scroll",
								waitKey:       "gen",
								waitSeq:       waitSeq,
								waitBusyScope: "gen:vid-tog",
							})
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateMediaRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		})
	}

	var mediaNodes []m.Node
	if mediaStatusNote != "" {
		mediaNodes = append(mediaNodes, m.Text(mediaStatusNote, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ws-media-note"))
	}
	mediaNodes = append(mediaNodes,
		wsKeyNode("ws-media-img", renderGenGroup("Image", generatev1.Kind_KIND_IMAGE, imgGen, imgLoading, imgGenErr, imgGenUnimpl, imgEmptyMsg, "", nil)),
		m.Divider().Key("ws-media-div"),
		wsKeyNode("ws-media-vid", renderGenGroup("Video", generatev1.Kind_KIND_VIDEO, vidGen, vidLoading, vidGenErr, vidGenUnimpl, vidEmptyMsg, vidToggleID, vidToggle)),
	)

	mediaPrimaryFocus := func() string {
		if scrolls {
			return "ws-media-scroll"
		}
		if firstMediaBtn != "" {
			return firstMediaBtn
		}
		return "ws-media-ref"
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-media-scroll", scrolls, uiModalOpen, mediaPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if imgLoading || vidLoading || (p.app.Client() != nil && imgGen == nil && vidGen == nil && imgGenErr == "" && vidGenErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(mediaPrimaryFocus())
		}
		return nil
	}, p.focusSeq, imgLoading, vidLoading, imgGen, vidGen, imgGenErr, vidGenErr, scrolls, firstMediaBtn, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "gen" {
			if pf.waitSeq > 0 {
				if genDone.ok < pf.waitSeq {
					if genDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if imgLoading || vidLoading {
				return nil
			}
		}
		if pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		target := pf.target
		if pf.fallback != "" && target == "ws-vid-tog" && (vidToggle == nil || vidBusy) {
			target = pf.fallback
		}
		if target == "ws-media-scroll" && !scrolls {
			target = mediaPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, imgLoading, vidLoading, scrolls, firstMediaBtn, vidBusy, mediaStatusErr, busy.tick, genDone.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
		},
	},
		paneHeader(L, th, wsPaneTitle(th, "Media"), refreshBtn("ws-media-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Media")
				return
			}
			reloadMedia(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-media-scroll", scrolls), Focusable: scrolls,
			HandleRef: mediaScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(mediaNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(1, rightPad, 0, L.PaneX),
		))),
	)
})

// wsVisibleGenHindrance filters out redundant "none ready" boilerplate already shown in the section header.
func wsVisibleGenHindrance(resp *generatev1.ListResponse) string {
	if resp == nil {
		return ""
	}
	h := state.CleanText(resp.GetHindrance())
	if h == "" {
		return ""
	}
	low := strings.ToLower(h)
	if strings.Contains(low, "no image service is ready") ||
		strings.Contains(low, "no video service is ready") ||
		(strings.Contains(low, "not ready") && strings.Contains(low, "pick one below")) {
		return ""
	}
	return h
}

func wsMediaStatusRows(rep *statusv1.ReportResponse) (imgRow, vidRow *statusv1.Row) {
	if rep == nil {
		return nil, nil
	}
	secs := rep.GetSections()
	for _, sec := range secs {
		name := strings.ToLower(strings.TrimSpace(sec.GetName()))
		title := strings.ToLower(strings.TrimSpace(sec.GetTitle()))
		if len(secs) > 1 && name != "" && name != "media" && title != "media" {
			continue
		}
		for _, row := range sec.GetRows() {
			switch strings.ToLower(strings.TrimSpace(state.CleanText(row.GetLabel()))) {
			case "images":
				imgRow = row
			case "videos":
				vidRow = row
			}
		}
	}
	return imgRow, vidRow
}

func wsExtractChosenProvider(resp *configv1.GetResponse) string {
	st := resp.GetSetting()
	if st == nil {
		return ""
	}
	for _, opt := range st.GetOptions() {
		if opt.GetCurrent() {
			val := strings.TrimSpace(opt.GetValue())
			if val == "" || strings.EqualFold(val, "auto") || strings.EqualFold(val, "null") {
				return ""
			}
			return val
		}
	}
	raw := strings.TrimSpace(st.GetValue())
	if unq, err := strconv.Unquote(raw); err == nil {
		raw = strings.TrimSpace(unq)
	} else {
		raw = strings.Trim(raw, `"'`)
	}
	if raw == "" || strings.EqualFold(raw, "auto") || strings.EqualFold(raw, "null") {
		return ""
	}
	return raw
}

func wsMergeGenStatus(resp *generatev1.ListResponse, kind generatev1.Kind, statusRow *statusv1.Row, chosen string, statusUnavailable bool) *generatev1.ListResponse {
	if resp == nil {
		return nil
	}
	if chosen != "" {
		resp.Chosen = chosen
	}
	if statusUnavailable {
		resp.On = true
		resp.Serving = ""
		resp.Hindrance = ""
		for _, sv := range resp.GetServices() {
			if chosen != "" && (strings.EqualFold(sv.GetName(), chosen) || strings.EqualFold(state.CleanText(sv.GetTitle()), chosen)) {
				sv.Chosen = true
			}
			sv.State = generatev1.State_STATE_UNSPECIFIED
			sv.Words = "Unavailable"
		}
		return resp
	}
	resp.On = kind != generatev1.Kind_KIND_VIDEO
	byLabel := make(map[string]*statusv1.Row)
	if statusRow != nil {
		val := strings.TrimSpace(state.CleanText(statusRow.GetValue()))
		low := strings.ToLower(val)
		switch {
		case low == "disabled":
			resp.On = false
			resp.Serving = ""
		case strings.HasPrefix(low, "using "):
			resp.On = true
			title := strings.TrimSpace(val[len("using "):])
			if !strings.EqualFold(title, "none") {
				resp.Serving = title
			}
		case low == "no service available":
			resp.On = true
			resp.Serving = ""
		default:
			resp.On = statusRow.GetMark() != statusv1.Mark_MARK_OFF
		}
		var notes []string
		for _, n := range statusRow.GetNotes() {
			if clean := strings.TrimSpace(state.CleanText(n)); clean != "" {
				notes = append(notes, clean)
			}
		}
		if len(notes) > 0 {
			resp.Hindrance = strings.Join(notes, " ")
		}
		for _, cr := range statusRow.GetRows() {
			if lbl := strings.ToLower(strings.TrimSpace(state.CleanText(cr.GetLabel()))); lbl != "" {
				byLabel[lbl] = cr
			}
		}
	}
	for _, sv := range resp.GetServices() {
		if chosen != "" && (strings.EqualFold(sv.GetName(), chosen) || strings.EqualFold(state.CleanText(sv.GetTitle()), chosen)) {
			sv.Chosen = true
		}
		var cr *statusv1.Row
		if titleKey := strings.ToLower(strings.TrimSpace(state.CleanText(sv.GetTitle()))); titleKey != "" {
			cr = byLabel[titleKey]
		}
		if cr == nil {
			if nameKey := strings.ToLower(strings.TrimSpace(sv.GetName())); nameKey != "" {
				cr = byLabel[nameKey]
			}
		}
		needsAPIKey := sv.GetKey() != "" || wsGenDescNeedsAPIKey(sv.GetDescription())
		if cr != nil {
			raw := strings.TrimSpace(state.CleanText(cr.GetValue()))
			sv.Words = raw
			sv.State = wsParseGenState(raw, cr.GetMark(), needsAPIKey)
			if sv.State == generatev1.State_STATE_NOT_CONNECTED && needsAPIKey {
				sv.State = generatev1.State_STATE_NEEDS_KEY
			}
			if sv.State == generatev1.State_STATE_IN_USE && resp.Serving == "" {
				resp.Serving = cmp.Or(state.CleanText(sv.GetTitle()), sv.GetName())
			}
			continue
		}
		if needsAPIKey {
			sv.State = generatev1.State_STATE_NEEDS_KEY
		} else {
			sv.State = generatev1.State_STATE_NOT_CONNECTED
		}
	}
	return resp
}

func wsParseGenState(raw string, mark statusv1.Mark, hasKey bool) generatev1.State {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "in use":
		return generatev1.State_STATE_IN_USE
	case "ready":
		return generatev1.State_STATE_READY
	case "free":
		return generatev1.State_STATE_FREE
	case "needs an api key", "needs api key", "needs key":
		return generatev1.State_STATE_NEEDS_KEY
	case "not connected":
		return generatev1.State_STATE_NOT_CONNECTED
	case "needs setup":
		return generatev1.State_STATE_NEEDS_SETUP
	}
	if mark == statusv1.Mark_MARK_GOOD {
		return generatev1.State_STATE_IN_USE
	}
	if hasKey {
		return generatev1.State_STATE_NEEDS_KEY
	}
	return generatev1.State_STATE_NOT_CONNECTED
}

func wsBrowserState(th m.Theme, bs *browserv1.Service, connected bool) (label string, col m.Color, needsCfg bool) {
	raw := strings.ToLower(strings.TrimSpace(state.CleanText(bs.GetState())))
	chosen := bs.GetChosen()
	unreadyRaw := false
	switch raw {
	case "needs_api_key", "needs an api key", "needs api key", "needs_key",
		"needs_setup", "needs setup",
		"not_answering", "not answering", "silent",
		"not_ready", "not ready":
		unreadyRaw = true
	}
	if chosen && bs.GetReady() && !unreadyRaw {
		if connected {
			return "In use", th.Success, false
		}
		return "Selected", m.Mix(th.FG, th.Success, 0.55), false
	}
	optCol := th.FGSecondary
	if chosen {
		optCol = th.Warning
	}
	switch raw {
	case "needs_api_key", "needs an api key", "needs api key", "needs_key":
		return "Needs API key", optCol, true
	case "needs_setup", "needs setup":
		return "Needs setup", optCol, true
	case "not_answering", "not answering", "silent":
		return "Not answering", th.Warning, chosen
	case "ready":
		if chosen {
			if connected {
				return "In use", th.Success, false
			}
			return "Selected", m.Mix(th.FG, th.Success, 0.55), false
		}
		return "Ready", th.Success, false
	case "":
		if bs.GetReady() {
			return "Ready", th.Success, false
		}
		return "Not ready", optCol, true
	default:
		if chosen && !bs.GetReady() {
			return cmp.Or(wsCleanLabel(raw), "Not ready"), th.Warning, true
		}
		return wsCleanLabel(raw), wsStateColor(th, raw), false
	}
}

func wsGenState(th m.Theme, st generatev1.State, words string, chosen bool) (label string, col m.Color, ready bool) {
	optCol := th.FGSecondary
	if chosen {
		optCol = th.Warning
	}
	switch st {
	case generatev1.State_STATE_IN_USE:
		return "In use", th.Success, true
	case generatev1.State_STATE_READY:
		if chosen {
			return "Selected", m.Mix(th.FG, th.Success, 0.55), true
		}
		return "Ready", th.Success, true
	case generatev1.State_STATE_FREE:
		if chosen {
			return "Selected", m.Mix(th.FG, th.Success, 0.55), true
		}
		return "Free", th.Success, true
	case generatev1.State_STATE_NEEDS_KEY:
		return "Needs API key", optCol, false
	case generatev1.State_STATE_NOT_CONNECTED:
		return "Not connected", optCol, false
	case generatev1.State_STATE_NEEDS_SETUP:
		return "Needs setup", optCol, false
	default:
		return cmp.Or(state.CleanText(words), "Unknown"), th.FGSecondary, false
	}
}
