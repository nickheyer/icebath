package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	batchv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	runnerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
)

const (
	wsAutoSplitBreakpoint = 116
	wsAutoGridBreakpoint  = 116
)

type wsBatchRowsState struct {
	batch  string
	rows   []*batchv1.Row
	loaded bool
	err    string
	unimpl bool
}

type wsKanbanTasksState struct {
	board  string
	resp   *kanbanv1.TasksResponse
	err    string
	unimpl bool
}

type wsWhDeliveriesState struct {
	hook   string
	items  []*webhooksv1.Delivery
	loaded bool
	err    string
	unimpl bool
}

var nextWsStateSeq atomic.Uint64

type wsErrState struct {
	seq    uint64
	err    string
	unimpl bool
}

type wsStrState struct {
	seq uint64
	val string
}

type wsBoolState struct {
	seq uint64
	val bool
}

type wsIntState struct {
	seq uint64
	val int
}

type wsSchedPreviewState struct {
	seq  uint64
	text string
	err  string
}

func wsUpdateErr(update func(func(wsErrState) wsErrState), keep func() bool, msg string, unimpl bool) {
	ver := nextWsStateSeq.Add(1)
	update(func(cur wsErrState) wsErrState {
		if keep != nil && !keep() {
			return cur
		}
		return wsErrState{seq: ver, err: msg, unimpl: unimpl}
	})
}

func wsUpdateStr(update func(func(wsStrState) wsStrState), keep func() bool, val string) {
	ver := nextWsStateSeq.Add(1)
	update(func(cur wsStrState) wsStrState {
		if keep != nil && !keep() {
			return cur
		}
		return wsStrState{seq: ver, val: val}
	})
}

func wsUpdateBool(update func(func(wsBoolState) wsBoolState), keep func() bool, val bool) {
	ver := nextWsStateSeq.Add(1)
	update(func(cur wsBoolState) wsBoolState {
		if keep != nil && !keep() {
			return cur
		}
		return wsBoolState{seq: ver, val: val}
	})
}

func wsUpdateInt(update func(func(wsIntState) wsIntState), keep func() bool, val int) {
	ver := nextWsStateSeq.Add(1)
	update(func(cur wsIntState) wsIntState {
		if keep != nil && !keep() {
			return cur
		}
		return wsIntState{seq: ver, val: val}
	})
}

func wsSetRollbackResync(update func(func(wsBoolState) wsBoolState), keep func() bool, app *state.App, reqProfile string, reqSwitchSeq, startRollbackSeq uint64, finished bool) {
	ver := nextWsStateSeq.Add(1)
	update(func(cur wsBoolState) wsBoolState {
		if keep != nil && !keep() {
			return cur
		}
		if !wsLoadProfileCurrent(app, reqProfile, reqSwitchSeq, startRollbackSeq) {
			if wsCommittedProfileMatches(app, reqProfile, reqSwitchSeq) {
				return wsBoolState{seq: ver, val: true}
			}
			return cur
		}
		if finished {
			return wsBoolState{seq: ver, val: false}
		}
		return cur
	})
}

func wsMarkMutationRollbackResync(update func(func(wsBoolState) wsBoolState), gate *wsTabGate, profGen uint64, app *state.App, reqProfile string, reqSwitchSeq uint64) {
	if gate != nil && gate.valid(profGen) && wsCommittedProfileMatches(app, reqProfile, reqSwitchSeq) {
		wsUpdateBool(update, func() bool { return gate.valid(profGen) }, true)
	}
}

// wsKeyNode assigns a stable VDOM key to an Element or Stack without adding
// an extra wrapper Box when node already supports Key directly.
func wsKeyNode(key string, node m.Node) m.Node {
	if node == nil {
		return nil
	}
	if el, ok := node.(*m.Element); ok {
		return el.Key(key)
	}
	if st, ok := node.(m.Stack); ok {
		return st.Key(key)
	}
	return wsKeyed(key, node)
}

type wsWhRotatedSecret struct {
	seq    uint64
	name   string
	secret string
}

// wsDeliverPicker bundles server-populated delivery target options shared by Cron and Webhooks.
type wsDeliverPicker struct {
	ordered []*configv1.Option
	loading bool
	note    string
	reload  func(expectedGen uint64)
	reset   func()
}

func useWsDeliverPicker(c *m.Ctx, app *state.App, profile string, linkRev uint64, gate *wsTabGate) wsDeliverPicker {
	opts, updateOpts := m.UseUpdater(c, []*configv1.Option(nil))
	loadedState, updateLoaded := m.UseUpdater(c, wsBoolState{})
	loaded := loadedState.val
	loadingState, updateLoading := m.UseUpdater(c, wsBoolState{})
	loading := loadingState.val
	noteState, updateNote := m.UseUpdater(c, wsStrState{})
	note := noteState.val
	rollbackResyncState, updateRollbackResync := m.UseUpdater(c, wsBoolState{})
	rollbackResync := rollbackResyncState.val
	profileSwitchSeq := useWsProfileSwitchSeq(c, app)
	rollbackSeq := useWsSwitchRollbackSeq(c, app)
	lastProfileRef := m.UseRef(c, profile)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastLinkRevRef := m.UseRef(c, linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	seqRef := m.UseRef(c, &atomic.Uint64{})

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reload := func(expectedGen uint64) {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return
		}
		keepOpt := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := app.Client()
		if cli == nil {
			wsUpdateBool(updateLoading, keepOpt, false)
			wsUpdateBool(updateRollbackResync, keepOpt, false)
			return
		}
		reqProfile := profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepOpt() && wsCommittedProfileMatches(app, reqProfile, reqSwitchSeq) {
				wsUpdateBool(updateLoading, keepOpt, false)
				wsUpdateBool(updateRollbackResync, keepOpt, true)
			}
			return
		}
		keepOptStable := func() bool {
			return keepOpt() && wsLoadProfileCurrent(app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateLoading, keepOpt, true)
		go func() {
			loadDone := false
			defer func() {
				if keepOpt() {
					if wsLoadProfileCurrent(app, reqProfile, reqSwitchSeq, startRollbackSeq) || wsCommittedProfileMatches(app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateLoading, keepOpt, false)
					}
					wsSetRollbackResync(updateRollbackResync, keepOpt, app, reqProfile, reqSwitchSeq, startRollbackSeq, loadDone)
				}
			}()
			if !keepOptStable() {
				return
			}
			ctx, cancel := context.WithTimeout(app.Context(), 10*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Options(ctx, &configv1.OptionsRequest{
				Profile: reqProfile,
				Picks:   "deliver",
			})
			if !keepOptStable() {
				return
			}
			if err != nil {
				loadDone = true
				return
			}
			if resp != nil {
				nextOpts := resp.GetOptions()
				nextNote := state.CleanText(resp.GetNote())
				updateOpts(func(cur []*configv1.Option) []*configv1.Option {
					if !keepOptStable() {
						return cur
					}
					return nextOpts
				})
				wsUpdateStr(updateNote, keepOptStable, nextNote)
			}
			wsUpdateBool(updateLoaded, keepOptStable, true)
			loadDone = true
		}()
	}

	reset := func() {
		seqRef.Current.Add(1)
		updateOpts(func([]*configv1.Option) []*configv1.Option { return nil })
		wsUpdateBool(updateLoaded, nil, false)
		wsUpdateStr(updateNote, nil, "")
		wsUpdateBool(updateLoading, nil, false)
		wsUpdateBool(updateRollbackResync, nil, false)
	}

	scopeResetPending := lastProfileRef.Current != profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != linkRev
	m.UseEffect(c, func() m.Cleanup {
		if scopeResetPending || lastProfileRef.Current != profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != linkRev {
			lastProfileRef.Current = profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			lastLinkRevRef.Current = linkRev
			lastRollbackSeqRef.Current = rollbackSeq
			wsUpdateBool(updateRollbackResync, nil, false)
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !rollbackResync {
			return nil
		}
		if app == nil || app.Client() == nil || !wsProfileSeqCurrent(app, profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if rollbackResync || (rollbackChanged && (!loaded || loading)) {
			wsUpdateBool(updateRollbackResync, nil, false)
			reload(0)
		}
		return nil
	}, rollbackSeq, rollbackResync, profile, profileSwitchSeq, linkRev)

	ordered := make([]*configv1.Option, 0, len(opts))
	hasUnavail := false
	for _, opt := range opts {
		if !opt.GetUnavailable() {
			ordered = append(ordered, opt)
		} else {
			hasUnavail = true
		}
	}
	for _, opt := range opts {
		if opt.GetUnavailable() {
			ordered = append(ordered, opt)
		}
	}
	effNote := note
	if effNote == "" && hasUnavail {
		effNote = "Dimmed targets require a configured chat app or home chat."
	}

	return wsDeliverPicker{
		ordered: ordered,
		loading: loading,
		note:    effNote,
		reload:  reload,
		reset:   reset,
	}
}

func (dp wsDeliverPicker) optionLabels(curVal string) []string {
	var labels []string
	hasEmptyOpt := false
	for _, opt := range dp.ordered {
		if opt.GetValue() == "" {
			hasEmptyOpt = true
			break
		}
	}
	if !hasEmptyOpt {
		labels = append(labels, wsSelectBtnLabel("Default", curVal == ""))
	}
	for _, o := range dp.ordered {
		val := o.GetValue()
		title := cmp.Or(state.CleanText(o.GetTitle()), val, "Default")
		if b := state.CleanText(o.GetBadge()); b != "" {
			title += " (" + b + ")"
		}
		sel := curVal == val || (strings.HasSuffix(val, ":") && strings.HasPrefix(curVal, val))
		labels = append(labels, wsSelectBtnLabel(title, sel))
	}
	return labels
}

func (dp wsDeliverPicker) render(L Layout, th m.Theme, appHandle m.AppHandle, idPrefix, curVal, inputID string, setVal func(string), onPick func(), inputNode m.Node) m.Node {
	var targetBtns []m.Node
	hasEmptyOpt := false
	for _, opt := range dp.ordered {
		if opt.GetValue() == "" {
			hasEmptyOpt = true
			break
		}
	}
	if !hasEmptyOpt {
		isDef := curVal == ""
		targetBtns = append(targetBtns, wsKeyNode("deliv-default", uiBtn(idPrefix+"-default", wsSelectBtnLabel("Default", isDef),
			wsSelectBtnVariant(isDef), wsSelectBtnRole(isDef), false,
			func() {
				setVal("")
				if onPick != nil {
					onPick()
				}
			})))
	}
	for i, opt := range dp.ordered {
		o := opt
		val := o.GetValue()
		title := cmp.Or(state.CleanText(o.GetTitle()), val, "Default")
		if b := state.CleanText(o.GetBadge()); b != "" {
			title += " (" + b + ")"
		}
		sel := curVal == val || (strings.HasSuffix(val, ":") && strings.HasPrefix(curVal, val))
		targetBtns = append(targetBtns, wsKeyNode(fmt.Sprintf("deliv-%d-%s", i, val), uiBtn(fmt.Sprintf("%s-%d", idPrefix, i), wsSelectBtnLabel(title, sel),
			wsSelectBtnVariant(sel), wsSelectBtnRole(sel), o.GetUnavailable(),
			func() {
				setVal(val)
				if onPick != nil {
					onPick()
				}
				if strings.HasSuffix(val, ":") && appHandle.SetFocus != nil {
					appHandle.SetFocus(inputID)
				}
			})))
	}
	body := []m.Node{wrapActionRow(L, targetBtns...)}
	if inputNode != nil {
		body = append(body, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)}, inputNode))
	}
	if dp.loading {
		body = append(body, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text("Loading delivery targets from server…", m.NewStyle().FGColor(th.FGSecondary)),
		))
	} else if dp.note != "" {
		body = append(body, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(dp.note, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		))
	}
	return wsFormFieldGroup(microLabel(th, "Delivery target"), body...)
}

// =============================================================================
// Automation: Cron
// =============================================================================

var wsCronComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	cronDone, updateCronDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	deliver := useWsDeliverPicker(c, p.app, p.profile, p.linkRev, gate)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	cronResp, updateCronResp := m.UseUpdater(c, (*cronv1.ListResponse)(nil))
	setCronResp := func(v *cronv1.ListResponse) {
		updateCronResp(func(*cronv1.ListResponse) *cronv1.ListResponse { return v })
	}
	cronLoadingState, updateCronLoading := m.UseUpdater(c, wsBoolState{})
	cronLoading := cronLoadingState.val
	setCronLoading := func(v bool) { wsUpdateBool(updateCronLoading, nil, v) }
	cronErrState, updateCronErr := m.UseUpdater(c, wsErrState{})
	cronErr, cronUnimpl := cronErrState.err, cronErrState.unimpl
	confirmDelCronState, updateConfirmDelCron := m.UseUpdater(c, wsConfirmTarget{})
	confirmDelCron := confirmDelCronState.target
	setConfirmDelCron := func(target, returnID string) {
		updateConfirmDelCron(func(wsConfirmTarget) wsConfirmTarget {
			return wsConfirmTarget{target: target, returnID: returnID}
		})
	}
	cronSeqRef := m.UseRef(c, &atomic.Uint64{})
	cronDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	cronUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	cronRollbackResyncState, updateCronRollbackResync := m.UseUpdater(c, wsBoolState{})
	cronRollbackResync := cronRollbackResyncState.val
	cronPreviewRollbackResyncState, updateCronPreviewRollbackResync := m.UseUpdater(c, wsBoolState{})
	cronPreviewRollbackResync := cronPreviewRollbackResyncState.val
	cronScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	useWsScrollReset(c, cronScrollRef, p.profile, profileSwitchSeq)

	type wsCronFormState struct {
		open      bool
		editingID string
		name      string
		sched     string
		prompt    string
		deliver   string
		saving    bool
	}
	cronForm, updateCronForm := m.UseUpdater(c, wsCronFormState{})
	newJobOpen := cronForm.open
	editingJobID := cronForm.editingID
	newJobName := cronForm.name
	newJobSched := cronForm.sched
	newJobPrompt := cronForm.prompt
	newJobDeliver := cronForm.deliver
	newJobSaving := cronForm.saving
	setNewJobOpen := func(v bool) { updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.open = v; return cur }) }
	setEditingJobID := func(v string) {
		updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.editingID = v; return cur })
	}
	setNewJobName := func(v string) { updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.name = v; return cur }) }
	setNewJobSched := func(v string) {
		updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.sched = v; return cur })
	}
	setNewJobPrompt := func(v string) {
		updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.prompt = v; return cur })
	}
	setNewJobDeliver := func(v string) {
		updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.deliver = v; return cur })
	}
	setNewJobSaving := func(v bool) { updateCronForm(func(cur wsCronFormState) wsCronFormState { cur.saving = v; return cur }) }
	cronFormInstRef := m.UseRef(c, &atomic.Uint64{})
	schedPreviewState, updateSchedPreviewState := m.UseUpdater(c, wsSchedPreviewState{})
	schedPreview, schedPreviewErr := schedPreviewState.text, schedPreviewState.err
	setSchedPreviewState := func(keep func() bool, text, errTxt string) {
		ver := nextWsStateSeq.Add(1)
		updateSchedPreviewState(func(cur wsSchedPreviewState) wsSchedPreviewState {
			if keep != nil && !keep() {
				return cur
			}
			return wsSchedPreviewState{seq: ver, text: text, err: errTxt}
		})
	}
	clearSchedPreviewErr := func() {
		ver := nextWsStateSeq.Add(1)
		updateSchedPreviewState(func(cur wsSchedPreviewState) wsSchedPreviewState {
			return wsSchedPreviewState{seq: ver, text: cur.text}
		})
	}
	cronPreviewSeqRef := m.UseRef(c, &atomic.Uint64{})

	needCronFocusRef := m.UseRef(c, &atomic.Bool{})
	needCronFormFocusRef := m.UseRef(c, false)
	cronFormFocusSeq, setCronFormFocusSeq := m.UseState(c, 0)
	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	cronPrimaryFocusRef := m.UseRef(c, &wsAtomicString{})
	cronScrollsRef := m.UseRef(c, false)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateCronDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	cronSaving := newJobSaving || busy.has("cron:save")
	closeNewJobWithFocus := func(wantFocus bool) {
		cronFormInstRef.Current.Add(1)
		cronPreviewSeqRef.Current.Add(1)
		needCronFormFocusRef.Current = false
		if wantFocus {
			needCronFocusRef.Current.Store(true)
		}
		clearSchedPreviewErr()
		wsUpdateBool(updateCronPreviewRollbackResync, nil, false)
		setEditingJobID("")
		setNewJobOpen(false)
	}
	closeNewJob := func() { closeNewJobWithFocus(true) }
	cancelNewJob := func() {
		if newJobSaving || busy.hasLive("cron:save") {
			return
		}
		closeNewJob()
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			cronUnlocks.clear()
			cronSeqRef.Current.Add(1)
			cronPreviewSeqRef.Current.Add(1)
			cronFormInstRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	reloadCron := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, cronSeqRef.Current)
		if !ok {
			return 0
		}
		keepCron := func() bool {
			return cronSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepCron() {
				cronUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateCronLoading, keepCron, false)
			wsUpdateBool(updateCronRollbackResync, keepCron, false)
			if keepCron() {
				wsUpdateErr(updateCronErr, keepCron, "", false)
				wsStoreMaxU64(cronDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "cron", seq, false)
				updateCronDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepCron() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				cronUnlocks.runUpTo(seq)
				wsUpdateBool(updateCronLoading, keepCron, false)
				wsUpdateBool(updateCronRollbackResync, keepCron, true)
			}
			return 0
		}
		keepCronStable := func() bool {
			return keepCron() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			cronUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateCronLoading, keepCron, true)
		if keepCron() {
			wsUpdateErr(updateCronErr, keepCronStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepCron() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						cronUnlocks.runUpTo(seq)
						wsUpdateBool(updateCronLoading, keepCron, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(cronDoneSeqRef.Current, seq)
						updateCronDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepCronStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(cronDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "cron", seq, false)
						updateCronDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepCronStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateCronRollbackResync, keepCron, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepCronStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).List(ctx, &cronv1.ListRequest{Profile: reqProfile})
			if !keepCronStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateCronErr, keepCronStable, msg, unimpl)
				loadFailed = true
				return
			}
			updateCronResp(func(cur *cronv1.ListResponse) *cronv1.ListResponse {
				if !keepCronStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateCronErr, keepCronStable, "", false)
			loadOK = true
		}()
		return seq
	}

	cronScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			cronUnlocks.clear()
			deliver.reset()
			cronSeqRef.Current.Add(1)
			cronPreviewSeqRef.Current.Add(1)
			cronFormInstRef.Current.Add(1)
			needCronFocusRef.Current.Store(false)
			needCronFormFocusRef.Current = false
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			setCronResp(nil)
			wsUpdateErr(updateCronErr, nil, "", false)
			setCronLoading(false)
			setConfirmDelCron("", "")
			updateCronForm(func(wsCronFormState) wsCronFormState { return wsCronFormState{} })
			setSchedPreviewState(nil, "", "")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateCronRollbackResync, nil, false)
		wsUpdateBool(updateCronPreviewRollbackResync, nil, false)
		reloadCron(0)
		deliver.reload(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	jobs := cronResp.GetJobs()
	activeConfirmDelCron := false
	if confirmDelCron != "" {
		for _, j := range jobs {
			if j.GetId() != "" && j.GetId() == confirmDelCron {
				jobActs := j.GetActions()
				if len(jobActs) == 0 || slices.Contains(jobActs, "remove") {
					activeConfirmDelCron = true
				}
				break
			}
		}
	}

	confirmDelCronBusy := activeConfirmDelCron && busy.hasLive("cron:"+confirmDelCron)

	m.UseEffect(c, func() m.Cleanup {
		if confirmDelCron != "" && !activeConfirmDelCron {
			stale := confirmDelCron
			updateConfirmDelCron(func(cur wsConfirmTarget) wsConfirmTarget {
				if cur.target == stale {
					return wsConfirmTarget{}
				}
				return cur
			})
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, stale, "ws-cron-scroll")
			}
		}
		return nil
	}, cronResp, confirmDelCron, activeConfirmDelCron, uiModalOpen)

	cronFormOpen := newJobOpen || activeConfirmDelCron
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(cronFormOpen)
		}
		return nil
	}, cronFormOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			needCronFocusRef.Current.Store(false)
			return nil
		}
		if !newJobOpen && needCronFocusRef.Current.Swap(false) {
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(cmp.Or(cronPrimaryFocusRef.Current.Load(), "ws-cron-new-toggle"))
			}
		}
		return nil
	}, newJobOpen, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() {
			needCronFormFocusRef.Current = false
			return nil
		}
		if newJobOpen && needCronFormFocusRef.Current {
			needCronFormFocusRef.Current = false
			if h := cronScrollRef.Current; h != nil && h.ScrollTo != nil {
				h.ScrollTo(0, 0)
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("ws-cron-new-name")
			}
		}
		return nil
	}, newJobOpen, editingJobID, cronFormFocusSeq, uiModalOpen)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		switch {
		case activeConfirmDelCron:
			if !busy.hasLive("cron:" + confirmDelCron) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, confirmDelCron, cmp.Or(confirmDelCronState.returnID, "ws-cron-del-"+confirmDelCron))
				}
				setConfirmDelCron("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		case newJobOpen:
			if !newJobSaving && !busy.hasLive("cron:save") {
				closeNewJobWithFocus(focusEpoch.inPane())
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	previewSchedFor := func(raw string, notifyOffline bool) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if notifyOffline {
				wsNotifyOffline(p.app, "Cron")
			}
			return
		}
		profGen, seq, ok := gate.begin(0, cronPreviewSeqRef.Current)
		if !ok {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		keepPreview := func() bool {
			return cronPreviewSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepPreview() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				wsUpdateBool(updateCronPreviewRollbackResync, keepPreview, true)
			}
			return
		}
		keepPreviewStable := func() bool {
			return keepPreview() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		clearSchedPreviewErr()
		go func() {
			loadDone := false
			defer func() {
				if keepPreview() {
					wsSetRollbackResync(updateCronPreviewRollbackResync, keepPreview, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, loadDone)
				}
			}()
			if !keepPreviewStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 8*time.Second)
			defer cancel()
			resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).Preview(ctx, &cronv1.PreviewRequest{
				Profile: reqProfile, Schedule: s,
			})
			if !keepPreviewStable() {
				return
			}
			if err != nil {
				setSchedPreviewState(keepPreviewStable, "", state.ErrorMessage(err))
				loadDone = true
				return
			}
			if resp.GetProblem() != "" {
				setSchedPreviewState(keepPreviewStable, "", state.CleanText(resp.GetProblem()))
				loadDone = true
				return
			}
			txt := cmp.Or(state.CleanText(resp.GetMeaning()), state.CleanText(resp.GetDisplay()))
			if len(resp.GetNext()) > 0 {
				if nt := wsFormatTime(resp.GetNext()[0]); nt != "" {
					txt += " (next " + nt + ")"
				}
			}
			setSchedPreviewState(keepPreviewStable, txt, "")
			loadDone = true
		}()
	}
	previewSched := func() { previewSchedFor(newJobSched, true) }

	m.UseEffect(c, func() m.Cleanup {
		if cronScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !cronRollbackResync && !cronPreviewRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if cronRollbackResync || (rollbackChanged && ((cronResp == nil && cronErr == "") || cronLoading)) {
			wsUpdateBool(updateCronRollbackResync, nil, false)
			reloadCron(0)
		}
		if cronPreviewRollbackResync {
			wsUpdateBool(updateCronPreviewRollbackResync, nil, false)
			if newJobOpen && strings.TrimSpace(newJobSched) != "" {
				previewSchedFor(newJobSched, false)
			}
		}
		return nil
	}, rollbackSeq, cronRollbackResync, cronPreviewRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	renderFormInst := cronFormInstRef.Current.Load()
	saveJob := func(originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		if newJobSaving || busy.hasLive("cron:save") || cronFormInstRef.Current.Load() != renderFormInst {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Cron")
			return
		}
		sched := strings.TrimSpace(newJobSched)
		prompt := strings.TrimSpace(newJobPrompt)
		if sched == "" || prompt == "" {
			setSchedPreviewState(nil, "", "Schedule and prompt are both required.")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("cron:save", "save")
		if !ok {
			return
		}
		if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || cronFormInstRef.Current.Load() != renderFormInst {
			unlock()
			return
		}
		startEpoch := focusEpoch.capture(originID)
		formInst := renderFormInst
		editID := editingJobID
		name := strings.TrimSpace(newJobName)
		deliverTarget := strings.TrimSpace(newJobDeliver)
		changes := &cronv1.Changes{
			Schedule: &sched,
			Prompt:   &prompt,
		}
		if editID != "" || name != "" {
			changes.Name = &name
		}
		if editID != "" || deliverTarget != "" {
			changes.Deliver = &deliverTarget
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		setNewJobSaving(true)
		clearSchedPreviewErr()
		go func() {
			handedOff := false
			clearSaving := func() {
				if gate.valid(profGen) {
					updateCronForm(func(cur wsCronFormState) wsCronFormState {
						if !gate.valid(profGen) || cronFormInstRef.Current.Load() != formInst {
							return cur
						}
						cur.saving = false
						return cur
					})
				}
			}
			var finishOnce sync.Once
			finish := func() {
				finishOnce.Do(func() {
					clearSaving()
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).Save(ctx, &cronv1.SaveRequest{
				Profile: reqProfile,
				Id:      editID,
				Changes: changes,
			})
			if err != nil {
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					return
				}
				if cronFormInstRef.Current.Load() == formInst {
					setSchedPreviewState(func() bool {
						return gate.valid(profGen) && cronFormInstRef.Current.Load() == formInst
					}, "", state.ErrorMessage(err))
				} else {
					p.app.Notify("error", "Cron", state.ErrorMessage(err))
				}
				return
			}
			if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				wsMarkMutationRollbackResync(updateCronRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				return
			}
			var cleanNotices []string
			for _, n := range resp.GetNotices() {
				if cn := state.CleanText(n); cn != "" {
					cleanNotices = append(cleanNotices, cn)
				}
			}
			doneMsg := "Scheduled job created."
			if editID != "" {
				doneMsg = "Scheduled job updated."
			}
			if len(cleanNotices) > 0 {
				p.app.Notify("warning", "Cron", doneMsg+" "+strings.Join(cleanNotices, " "))
			} else {
				p.app.Notify("success", "Cron", doneMsg)
			}
			if gate.valid(profGen) {
				if cronFormInstRef.Current.Load() == formInst {
					closeForm := func() {
						if gate.valid(profGen) {
							if cronFormInstRef.Current.CompareAndSwap(formInst, formInst+1) {
								closeInst := formInst + 1
								prevSeq := cronPreviewSeqRef.Current.Add(1)
								if focusEpoch.canFocus(startEpoch) {
									needCronFocusRef.Current.Store(true)
								}
								updateCronForm(func(cur wsCronFormState) wsCronFormState {
									if !gate.valid(profGen) || cronFormInstRef.Current.Load() != closeInst {
										return cur
									}
									return wsCronFormState{}
								})
								setSchedPreviewState(func() bool {
									return gate.valid(profGen) && cronPreviewSeqRef.Current.Load() == prevSeq
								}, "", "")
							} else {
								clearSaving()
							}
						}
					}
					finishClose := func() {
						finishOnce.Do(func() {
							closeForm()
							unlock()
						})
					}
					if reloadCron(profGen, finishClose) > 0 {
						handedOff = true
					} else {
						finishClose()
						handedOff = true
					}
				} else if reloadCron(profGen, finish) > 0 {
					handedOff = true
				}
			}
		}()
	}

	mountedBtns := make(map[string]bool)
	firstCronBodyBtn := ""
	cronContentW := effW
	if cronContentW <= 0 || cronContentW > L.MaxFormW {
		cronContentW = L.MaxFormW
	}
	cronCardInnerW := max(24, cronContentW-2*L.PaneX-2*L.CardX-2)
	var cronItems []m.Node
	if prob := state.CleanText(cronResp.GetSchedulerProblem()); prob != "" {
		cronItems = append(cronItems, m.Text("Scheduler notice: "+prob, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ws-cron-sched-prob"))
	}
	if notice := state.CleanText(cronResp.GetNotice()); notice != "" {
		cronItems = append(cronItems, m.Text(notice, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-cron-notice"))
	}

	cronFormEst := 0
	if newJobOpen {
		cronPresets := []struct {
			id    string
			label string
			expr  string
		}{
			{id: "1h", label: "Every 1h", expr: "every 1h"},
			{id: "daily", label: "Daily 9am", expr: "every day at 9am"},
			{id: "weekdays", label: "Weekdays 9am", expr: "weekdays at 9am"},
			{id: "weekly", label: "Weekly Mon", expr: "every monday 9am"},
		}
		var presetBtns []m.Node
		presetChipLabels := make([]string, 0, len(cronPresets))
		curSchedLow := strings.ToLower(strings.TrimSpace(newJobSched))
		for _, pr := range cronPresets {
			preset := pr
			sel := curSchedLow == preset.expr
			chipLbl := wsSelectBtnLabel(preset.label, sel)
			presetChipLabels = append(presetChipLabels, chipLbl)
			presetBtns = append(presetBtns, uiBtn("ws-cron-pre-"+preset.id, chipLbl,
				wsSelectBtnVariant(sel), wsSelectBtnRole(sel), false,
				func() {
					setNewJobSched(preset.expr)
					setSchedPreviewState(nil, "", "")
					previewSchedFor(preset.expr, false)
				}))
		}
		stackCronInputs := effW > 0 && cronContentW < wsFormStackBreakpoint
		schedInput := m.Input(m.InputProps{
			ID: "ws-cron-new-sched", Value: &newJobSched, Placeholder: "Schedule (e.g. every 1h, every day at 9am, 0 9 * * 1-5)",
			Rounded: m.RadiusNone,
			OnChange: func(v string) {
				cronPreviewSeqRef.Current.Add(1)
				setNewJobSched(v)
				setSchedPreviewState(nil, "", "")
			},
			OnSubmit: func(string) {
				if strings.TrimSpace(newJobPrompt) != "" {
					saveJob("ws-cron-new-sched")
					return
				}
				previewSched()
			},
			OnKeyDown: wsEscapeKey(cancelNewJob),
			Style:     formInputStyle(th).Grow(1).MinW(0),
		})
		prevBtn := uiBtn("ws-cron-preview", "Preview", m.ButtonFlat, m.RoleDefault, strings.TrimSpace(newJobSched) == "", previewSched)
		cronNameGrp := wsFormFieldGroup(microLabel(th, "Name"),
			m.Input(m.InputProps{
				ID: "ws-cron-new-name", Value: &newJobName, Placeholder: "Job name (optional)",
				Rounded: m.RadiusNone, OnChange: setNewJobName,
				OnSubmit:  func(string) { saveJob("ws-cron-new-name") },
				OnKeyDown: wsEscapeKey(cancelNewJob),
				Style:     formInputStyle(th).WPct(100),
			}),
		)
		cronSchedGrp := wsFormFieldGroup(microLabel(th, "Schedule"),
			m.HStack(schedInput, prevBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)
		var cronTopRow m.Node
		if stackCronInputs {
			cronTopRow = m.VStack(cronNameGrp, cronSchedGrp).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		} else {
			cronTopRow = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().W(wsCronNameInputW).Fixed().Col()}, cronNameGrp),
				m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Col()}, cronSchedGrp),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100))
		}

		formTitle := "New Scheduled Job"
		submitLbl := "Create Job"
		if editingJobID != "" {
			formTitle = "Edit Scheduled Job"
			submitLbl = "Save Changes"
		}
		formLines := []m.Node{
			m.Text(formTitle, m.NewStyle().FGColor(th.FGHighlight).Bold()).Key("ws-cron-form-title"),
			wsKeyNode("ws-cron-form-top", cronTopRow),
			wsKeyNode("ws-cron-form-presets", wsFormFieldGroup(microLabel(th, "Presets"), wrapActionRow(L, presetBtns...))),
			wsKeyNode("ws-cron-form-prompt", wsFormFieldGroup(microLabel(th, "Prompt"),
				m.Input(m.InputProps{
					ID: "ws-cron-new-prompt", Value: &newJobPrompt, Placeholder: "Prompt to run on each schedule tick…",
					Rounded: m.RadiusNone,
					OnChange: func(v string) {
						setNewJobPrompt(v)
						clearSchedPreviewErr()
					},
					OnSubmit:  func(string) { saveJob("ws-cron-new-prompt") },
					OnKeyDown: wsEscapeKey(cancelNewJob),
					Style:     formInputStyle(th).WPct(100),
				}),
			)),
			wsKeyNode("ws-cron-form-deliver", deliver.render(L, th, appHandle, "ws-cron-deliv", newJobDeliver, "ws-cron-new-deliver", setNewJobDeliver, clearSchedPreviewErr,
				m.Input(m.InputProps{
					ID:          "ws-cron-new-deliver",
					Value:       &newJobDeliver,
					Placeholder: "Optional custom target (e.g. session:<id>, file:<path>, notice)",
					Rounded:     m.RadiusNone,
					OnChange: func(v string) {
						setNewJobDeliver(v)
						clearSchedPreviewErr()
					},
					OnSubmit:  func(string) { saveJob("ws-cron-new-deliver") },
					OnKeyDown: wsEscapeKey(cancelNewJob),
					Style:     formInputStyle(th).WPct(100),
				}),
			)),
		}
		extraFormRows := 0
		if schedPreview != "" {
			formLines = append(formLines, m.Text("Schedule: "+schedPreview, m.NewStyle().FGColor(th.Success).Truncate()).Key("ws-cron-form-prev"))
			extraFormRows++
		}
		if schedPreviewErr != "" {
			formLines = append(formLines, m.Text(schedPreviewErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ws-cron-form-err"))
			extraFormRows += wsModalWrappedRows(schedPreviewErr, cronCardInnerW)
		}
		cronSubmitDisabled := cronSaving || strings.TrimSpace(newJobSched) == "" || strings.TrimSpace(newJobPrompt) == ""
		formLines = append(formLines, m.HStack(
			uiBtnLoading("ws-cron-create", submitLbl, m.ButtonSolid, m.RolePrimary, cronSubmitDisabled, cronSaving, func() { saveJob("ws-cron-create") }),
			uiBtn("ws-cron-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, cronSaving, cancelNewJob),
		).Gap(L.GapInline).Key("ws-cron-form-acts"))
		cronTopRows := 2
		if stackCronInputs {
			cronTopRows = 4 + L.GapBlock
		}
		presetRows := 1 + wsWrapChipRows(cronCardInnerW, presetChipLabels, L.GapInline, L.GapWrapY)
		promptRows := 2
		delivNoteRows := 0
		if deliver.loading {
			delivNoteRows = 2
		} else if deliver.note != "" {
			delivNoteRows = 1 + wsModalWrappedRows(deliver.note, cronCardInnerW)
		}
		delivRows := 1 + wsWrapChipRows(cronCardInnerW, deliver.optionLabels(newJobDeliver), L.GapInline, L.GapWrapY) + 2 + delivNoteRows
		cronFormEst = 2 + 2*L.CardY + (1 + cronTopRows + presetRows + promptRows + delivRows + extraFormRows + 1) + max(0, len(formLines)-1)*L.GapBlock
		if len(jobs) > 0 || cronLoading || cronErr != "" {
			cronFormEst += L.GapBlock
		}
		cronItems = append(cronItems, wsKeyed("ws-cron-form", cardBoxColored(L, th, th.Primary, false, formLines...)))
	}

	cronEmptyMsg := wsOfflineEmpty(p.app, "No jobs")
	if len(jobs) == 0 && (!newJobOpen || cronLoading || cronErr != "") {
		cronItems = append(cronItems, wsKeyNode("ws-cron-status", wsEmptyOrErr(th, cronLoading, "Loading scheduled jobs…", cronErr, cronUnimpl, cronEmptyMsg)))
	} else if cronErr != "" {
		cronItems = append(cronItems, wsKeyNode("ws-cron-status", wsEmptyOrErr(th, false, "", cronErr, cronUnimpl, "")))
	}
	cronJobsH := 0
	for _, item := range jobs {
		j := item
		jid := j.GetId()
		cronScope := "cron:" + jid
		jobBusy := busy.has(cronScope)
		st := strings.ToLower(j.GetState())
		isPaused := st == "paused"
		isCompleted := st == "completed"
		isRunning := j.GetRunning()

		stLabel := cmp.Or(wsCleanLabel(st), "Idle")
		stCol := wsStateColor(th, st)
		if isRunning {
			stLabel = "Running"
			stCol = th.Primary
		}
		schedTxt := cmp.Or(state.CleanText(j.GetMeaning()), wsHumanizeCron(j.GetSchedule()), "Manual")
		delivTxt := cmp.Or(state.CleanText(j.GetDeliverShown()), state.CleanText(j.GetDeliver()), "Origin")
		meta := schedTxt + " · deliver: " + delivTxt
		if nxt := wsFormatTime(j.GetNextRun()); nxt != "" {
			meta += " · next " + nxt
		}
		if lst := wsFormatTime(j.GetLastRun()); lst != "" {
			meta += " · last " + lst
			if j.GetLastStatus() != "" {
				meta += " (" + j.GetLastStatus() + ")"
			}
		}

		runCronOp := func(op, originID string) {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Cron")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock(cronScope, op)
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture(originID)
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
				svc := cronv1connect.NewCronServiceClient(cli.Conn())
				var resp *cronv1.JobResponse
				var err error
				switch op {
				case "run":
					resp, err = svc.Run(ctx, &cronv1.RunRequest{Profile: reqProfile, Id: jid})
				case "cancel":
					resp, err = svc.Cancel(ctx, &cronv1.JobRequest{Profile: reqProfile, Id: jid})
				case "pause":
					resp, err = svc.Pause(ctx, &cronv1.JobRequest{Profile: reqProfile, Id: jid})
				case "resume", "rearm":
					resp, err = svc.Resume(ctx, &cronv1.ResumeRequest{Profile: reqProfile, Id: jid})
				case "delete":
					resp, err = svc.Remove(ctx, &cronv1.RemoveRequest{Profile: reqProfile, Id: jid})
				}
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Cron", state.ErrorMessage(err))
					}
					return
				}
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					wsMarkMutationRollbackResync(updateCronRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					return
				}
				fallback := "Job updated."
				switch op {
				case "run":
					fallback = "Triggered job run."
				case "cancel":
					fallback = "Cancelled job run."
				case "pause":
					fallback = "Paused job."
				case "resume":
					fallback = "Resumed job."
				case "rearm":
					fallback = "Rearmed job."
				case "delete":
					fallback = "Deleted job."
				}
				p.app.Notify("success", "Cron", cmp.Or(state.CleanText(resp.GetMessage()), fallback))
				if gate.valid(profGen) {
					if op == "delete" {
						clearDelConfirm := func() {
							if gate.valid(profGen) {
								wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, jid)
								updateConfirmDelCron(func(cur wsConfirmTarget) wsConfirmTarget {
									if !gate.valid(profGen) || cur.target != jid {
										return cur
									}
									return wsConfirmTarget{}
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
						waitSeq := reloadCron(profGen, finish)
						if waitSeq > 0 {
							handedOff = true
						} else {
							clearDelConfirm()
						}
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "ws-cron-scroll",
								waitKey:       "cron_settle",
								waitSeq:       waitSeq,
								waitBusyScope: cronScope,
							})
						}
					} else {
						nextTarget := "ws-cron-scroll"
						switch op {
						case "run":
							nextTarget = "ws-cron-stop-" + jid
						case "cancel":
							nextTarget = "ws-cron-run-" + jid
						case "pause":
							nextTarget = "ws-cron-res-" + jid
						case "resume", "rearm":
							nextTarget = "ws-cron-pause-" + jid
						}
						waitSeq := reloadCron(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        nextTarget,
									fallback:      "ws-cron-scroll",
									waitKey:       "cron",
									waitSeq:       waitSeq,
									waitBusyScope: cronScope,
								})
							}
						}
					}
				}
			}()
		}

		jobActs := j.GetActions()
		hasJobActs := len(jobActs) > 0
		canCancel := isRunning && (!hasJobActs || slices.Contains(jobActs, "cancel"))
		canRun := !isRunning && (!hasJobActs || slices.Contains(jobActs, "run"))
		canResume := (!hasJobActs && isPaused) || (hasJobActs && slices.Contains(jobActs, "resume"))
		canRearm := (!hasJobActs && isCompleted) || (hasJobActs && slices.Contains(jobActs, "rearm"))
		canPause := (!hasJobActs && !isPaused && !isCompleted) || (hasJobActs && slices.Contains(jobActs, "pause"))
		canRemove := !hasJobActs || slices.Contains(jobActs, "remove")

		var acts []m.Node
		var actLabels []string
		if canCancel {
			if !jobBusy {
				mountedBtns["ws-cron-stop-"+jid] = true
				if firstCronBodyBtn == "" {
					firstCronBodyBtn = "ws-cron-stop-" + jid
				}
			}
			actLabels = append(actLabels, "Cancel Run")
			acts = append(acts, wsKeyNode("cron-stop", uiBtnLoading("ws-cron-stop-"+jid, "Cancel Run", m.ButtonText, m.RoleDanger, jobBusy, busy.is(cronScope, "cancel"), func() { runCronOp("cancel", "ws-cron-stop-"+jid) })))
		} else if canRun {
			if !jobBusy {
				mountedBtns["ws-cron-run-"+jid] = true
				if firstCronBodyBtn == "" {
					firstCronBodyBtn = "ws-cron-run-" + jid
				}
			}
			actLabels = append(actLabels, "Run now")
			acts = append(acts, wsKeyNode("cron-run", uiBtnLoading("ws-cron-run-"+jid, "Run now", m.ButtonText, m.RolePrimary, jobBusy, busy.is(cronScope, "run"), func() { runCronOp("run", "ws-cron-run-"+jid) })))
		}
		editDisabled := jobBusy || cronSaving || confirmDelCronBusy
		if !editDisabled && firstCronBodyBtn == "" {
			firstCronBodyBtn = "ws-cron-edit-" + jid
		}
		actLabels = append(actLabels, "Edit")
		acts = append(acts, wsKeyNode("cron-edit", uiBtn("ws-cron-edit-"+jid, "Edit", m.ButtonText, m.RoleDefault, editDisabled, func() {
			if jobBusy || busy.hasLive(cronScope) || cronSaving || busy.hasLive("cron:save") || (activeConfirmDelCron && busy.hasLive("cron:"+confirmDelCron)) {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			setConfirmDelCron("", "")
			cronFormInstRef.Current.Add(1)
			cronPreviewSeqRef.Current.Add(1)
			needCronFocusRef.Current.Store(false)
			needCronFormFocusRef.Current = true
			setEditingJobID(jid)
			setNewJobName(j.GetName())
			setNewJobSched(j.GetSchedule())
			setNewJobPrompt(j.GetPrompt())
			setNewJobDeliver(j.GetDeliver())
			setSchedPreviewState(nil, "", "")
			setNewJobOpen(true)
			setCronFormFocusSeq(cronFormFocusSeq + 1)
			if len(deliver.ordered) == 0 && !deliver.loading {
				deliver.reload(0)
			}
		})))
		switch {
		case canResume:
			if !jobBusy {
				mountedBtns["ws-cron-res-"+jid] = true
				if firstCronBodyBtn == "" {
					firstCronBodyBtn = "ws-cron-res-" + jid
				}
			}
			actLabels = append(actLabels, "Resume")
			acts = append(acts, wsKeyNode("cron-res", uiBtnLoading("ws-cron-res-"+jid, "Resume", m.ButtonText, m.RolePrimary, jobBusy, busy.is(cronScope, "resume"), func() { runCronOp("resume", "ws-cron-res-"+jid) })))
		case canRearm:
			if !jobBusy {
				mountedBtns["ws-cron-rearm-"+jid] = true
				if firstCronBodyBtn == "" {
					firstCronBodyBtn = "ws-cron-rearm-" + jid
				}
			}
			actLabels = append(actLabels, "Rearm")
			acts = append(acts, wsKeyNode("cron-rearm", uiBtnLoading("ws-cron-rearm-"+jid, "Rearm", m.ButtonText, m.RolePrimary, jobBusy, busy.is(cronScope, "rearm"), func() { runCronOp("rearm", "ws-cron-rearm-"+jid) })))
		case canPause:
			if !jobBusy {
				mountedBtns["ws-cron-pause-"+jid] = true
				if firstCronBodyBtn == "" {
					firstCronBodyBtn = "ws-cron-pause-" + jid
				}
			}
			actLabels = append(actLabels, "Pause")
			acts = append(acts, wsKeyNode("cron-pause", uiBtnLoading("ws-cron-pause-"+jid, "Pause", m.ButtonText, m.RoleWarning, jobBusy, busy.is(cronScope, "pause"), func() { runCronOp("pause", "ws-cron-pause-"+jid) })))
		}
		if canRemove {
			if activeConfirmDelCron && confirmDelCron == jid {
				actLabels = append(actLabels, "  Confirm Delete  ", "Cancel")
				acts = append(acts,
					wsKeyNode("cron-delok", uiBtnLoading("ws-cron-delok-"+jid, "Confirm Delete", m.ButtonSolid, m.RoleDanger, jobBusy, busy.is(cronScope, "delete"), func() { runCronOp("delete", "ws-cron-delok-"+jid) })),
					wsKeyNode("cron-delno", uiBtnAutoFocus("ws-cron-delno-"+jid, "Cancel", m.ButtonText, m.RoleDefault, jobBusy, func() {
						if jobBusy || busy.hasLive(cronScope) {
							return
						}
						wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, jid, "ws-cron-del-"+jid)
						setConfirmDelCron("", "")
					})),
				)
			} else {
				delDisabled := jobBusy || (newJobOpen && cronSaving) || confirmDelCronBusy
				if !delDisabled {
					mountedBtns["ws-cron-del-"+jid] = true
				}
				actLabels = append(actLabels, "Delete")
				acts = append(acts, wsKeyNode("cron-del", uiBtn("ws-cron-del-"+jid, "Delete", m.ButtonText, m.RoleDanger, delDisabled, func() {
					if jobBusy || busy.hasLive(cronScope) || (newJobOpen && (cronSaving || busy.hasLive("cron:save"))) || (activeConfirmDelCron && busy.hasLive("cron:"+confirmDelCron)) {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					cronFormInstRef.Current.Add(1)
					cronPreviewSeqRef.Current.Add(1)
					needCronFocusRef.Current.Store(false)
					setEditingJobID("")
					clearSchedPreviewErr()
					setNewJobOpen(false)
					pendingConfirmFocusRef.Current.Store(nil)
					setConfirmDelCron(jid, "ws-cron-del-"+jid)
				})))
			}
		}

		cardLines := []m.Node{
			m.HStack(
				m.Text(cmp.Or(state.CleanText(j.GetTitle()), j.GetName(), jid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLabel, stCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("cron-hdr"),
			m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("cron-meta"),
		}
		jobCardH := 2 + 1 + 1
		if pr := wsOneLineSummary(j.GetPrompt()); pr != "" {
			jobCardH++
			cardLines = append(cardLines, m.Text(pr, m.NewStyle().FGColor(th.FG).Truncate()).Key("cron-prompt"))
		}
		if errTxt := state.CleanText(cmp.Or(j.GetLastError(), j.GetLastDeliveryError())); errTxt != "" {
			jobCardH += wsModalWrappedRows(errTxt, cronCardInnerW)
			cardLines = append(cardLines, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("cron-err"))
		}
		actLines := max(1, wsWrapTextLines(cronCardInnerW, actLabels, L.GapTextBtn))
		jobCardH += 1 + actLines + max(0, actLines-1)*L.GapWrapY
		cronJobsH += jobCardH
		cardLines = append(cardLines, wsKeyNode("cron-acts", wsCardTextActionRow(L, acts...)))
		cronItems = append(cronItems, wsKeyed("cron-"+jid, cardBox(L, th, true, cardLines...)))
	}

	if suggs := cronResp.GetSuggestions(); len(suggs) > 0 {
		makeSuggCard := func(sg *cronv1.Suggestion, gridCell bool) m.Node {
			s := sg
			sid := s.GetId()
			suggScope := "csug:" + sid
			suggBusy := busy.has(suggScope)
			if !suggBusy && firstCronBodyBtn == "" {
				firstCronBodyBtn = "ws-csug-acc-" + sid
			}
			headerRow := m.HStack(
				m.Text(cmp.Or(state.CleanText(s.GetTitle()), sid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				m.Text(wsHumanizeCron(s.GetSchedule()), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
			descNode := m.Text(wsOneLineSummary(s.GetDescription()), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord).Grow(1))
			actionRow := m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, 0, 0, 0),
			}, wrapTextActionRow(L,
				uiBtnLoading("ws-csug-acc-"+sid, "Accept", m.ButtonText, m.RolePrimary, suggBusy, busy.is(suggScope, "accept"), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Suggestion")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(suggScope, "accept")
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-csug-acc-" + sid)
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
						resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).Accept(ctx, &cronv1.SuggestionRequest{
							Profile: reqProfile, Id: sid,
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Suggestion", state.ErrorMessage(err))
							}
							return
						}
						if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							wsMarkMutationRollbackResync(updateCronRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							return
						}
						var cleanNotices []string
						for _, n := range resp.GetNotices() {
							if cn := state.CleanText(n); cn != "" {
								cleanNotices = append(cleanNotices, cn)
							}
						}
						if len(cleanNotices) > 0 {
							p.app.Notify("warning", "Suggestion", "Scheduled job created. "+strings.Join(cleanNotices, " "))
						} else {
							p.app.Notify("success", "Suggestion", "Scheduled job created.")
						}
						if gate.valid(profGen) {
							waitSeq := reloadCron(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "ws-cron-scroll",
										waitKey:       "cron",
										waitSeq:       waitSeq,
										waitBusyScope: suggScope,
									})
								}
							}
						}
					}()
				}),
				uiBtnLoading("ws-csug-dis-"+sid, "Dismiss", m.ButtonText, m.RoleDefault, suggBusy, busy.is(suggScope, "dismiss"), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Suggestion")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(suggScope, "dismiss")
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-csug-dis-" + sid)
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
						if _, err := cronv1connect.NewCronServiceClient(cli.Conn()).Dismiss(ctx, &cronv1.SuggestionRequest{
							Profile: reqProfile, Id: sid,
						}); err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Suggestion", state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("info", "Suggestion", "Suggestion dismissed.")
							waitSeq := reloadCron(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "ws-cron-scroll",
										waitKey:       "cron",
										waitSeq:       waitSeq,
										waitBusyScope: suggScope,
									})
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateCronRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				}),
			))

			if gridCell {
				return m.Box(m.Props{
					Key: "csug-" + sid,
					Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).Col().GapAll(0).
						WithBorder(m.BorderRounded).WithBorderColor(th.Border).
						PadXY(L.CardX, 0),
				}, headerRow, descNode, actionRow)
			}
			return wsKeyed("csug-"+sid, cardBox(L, th, true, headerRow, descNode, actionRow))
		}

		var suggBody m.Node
		if (effW == 0 || effW >= wsAutoGridBreakpoint) && len(suggs) > 1 {
			gridRows := make([]m.Node, 0, (len(suggs)+1)/2)
			for i := 0; i < len(suggs); i += 2 {
				leftCard := makeSuggCard(suggs[i], true)
				var rightCard m.Node
				if i+1 < len(suggs) {
					rightCard = makeSuggCard(suggs[i+1], true)
				} else {
					rightCard = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0))})
				}
				gridRows = append(gridRows, m.HStack(leftCard, rightCard).Gap(L.GapCol).Style(
					m.NewStyle().WPct(100).Align(m.AlignStretch),
				).Key(fmt.Sprintf("csug-row-%d", i/2)))
			}
			suggBody = m.VStack(gridRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		} else {
			stacked := make([]m.Node, 0, len(suggs))
			for _, sg := range suggs {
				stacked = append(stacked, makeSuggCard(sg, false))
			}
			suggBody = m.VStack(stacked...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		}
		cronItems = append(cronItems, m.Divider().Key("ws-cron-sugg-div"), m.VStack(
			microLabel(th, fmt.Sprintf("Suggestions (%d)", len(suggs))),
			suggBody,
		).Gap(1).Style(m.NewStyle().WPct(100)).Key("ws-cron-sugg"))
	}

	var cronNewBtn m.Node
	if !newJobOpen {
		cronNewBtn = wsKeyNode("ws-cron-new-toggle", uiBtn("ws-cron-new-toggle", "+ New Job", m.ButtonSolid, m.RolePrimary, confirmDelCronBusy, func() {
			if activeConfirmDelCron && busy.hasLive("cron:"+confirmDelCron) {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			setConfirmDelCron("", "")
			cronFormInstRef.Current.Add(1)
			cronPreviewSeqRef.Current.Add(1)
			needCronFocusRef.Current.Store(false)
			needCronFormFocusRef.Current = true
			setSchedPreviewState(nil, "", "")
			setEditingJobID("")
			setNewJobName("")
			setNewJobSched("")
			setNewJobPrompt("")
			setNewJobDeliver("")
			setNewJobOpen(true)
			setCronFormFocusSeq(cronFormFocusSeq + 1)
			if len(deliver.ordered) == 0 && !deliver.loading {
				deliver.reload(0)
			}
		}))
	}
	cronHeaderRight := wsHeaderWithRefresh(L, th, refreshBtn("ws-cron-ref", "Refresh", func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "Cron")
			return
		}
		reloadCron(0)
	}), cronNewBtn)

	cronEst := 2
	cronW := max(24, cronContentW-2*L.PaneX)
	if prob := state.CleanText(cronResp.GetSchedulerProblem()); prob != "" {
		cronEst += wsModalWrappedRows("Scheduler notice: "+prob, cronW) + L.GapBlock
	}
	if notice := state.CleanText(cronResp.GetNotice()); notice != "" {
		cronEst += wsModalWrappedRows(notice, cronW) + L.GapBlock
	}
	if newJobOpen {
		cronEst += cronFormEst
	}
	if len(jobs) == 0 {
		if !cronLoading && cronErr != "" {
			cronEst += wsModalWrappedRows(cronErr, cronW)
		} else if cronLoading {
			cronEst++
		} else if !newJobOpen {
			cronEst += wsModalWrappedRows(cronEmptyMsg, cronW)
		}
	} else {
		if cronErr != "" {
			cronEst += wsModalWrappedRows(cronErr, cronW) + L.GapBlock
		}
		cronEst += cronJobsH + max(0, len(jobs)-1)*L.GapBlock
	}
	if suggs := cronResp.GetSuggestions(); len(suggs) > 0 {
		suggCardH := func(sg *cronv1.Suggestion, innerW int) int {
			descH := max(1, wsModalWrappedRows(wsOneLineSummary(sg.GetDescription()), innerW))
			actLines := max(1, wsWrapTextLines(innerW, []string{"Accept", "Dismiss"}, L.GapTextBtn))
			actH := 1 + actLines + max(0, actLines-1)*L.GapWrapY
			return 2 + 1 + descH + actH
		}
		suggBodyH := 0
		suggRows := 0
		if (effW == 0 || effW >= wsAutoGridBreakpoint) && len(suggs) > 1 {
			suggGridInnerW := max(16, (cronW-L.GapCol)/2-2*L.CardX-2)
			for i := 0; i < len(suggs); i += 2 {
				rowH := suggCardH(suggs[i], suggGridInnerW)
				if i+1 < len(suggs) {
					rowH = max(rowH, suggCardH(suggs[i+1], suggGridInnerW))
				}
				suggBodyH += rowH
				suggRows++
			}
		} else {
			for _, sg := range suggs {
				suggBodyH += suggCardH(sg, cronCardInnerW)
				suggRows++
			}
		}
		cronEst += 1 + L.GapBlock*2 + 2 + suggBodyH + max(0, suggRows-1)*L.GapBlock
	}
	cronScrolls := wsWillScroll(win.H, 7, cronEst)
	cronPrimaryFocus := func() string {
		if newJobOpen {
			return "ws-cron-new-name"
		}
		if cronScrolls {
			return "ws-cron-scroll"
		}
		if firstCronBodyBtn != "" {
			return firstCronBodyBtn
		}
		if !newJobOpen && !confirmDelCronBusy {
			return "ws-cron-new-toggle"
		}
		return "ws-cron-ref"
	}
	cronScrollsRef.Current = cronScrolls
	cronPrimaryFocusRef.Current.Store(cronPrimaryFocus())
	useWsScrollFocusRescue(c, focusEpoch, "ws-cron-scroll", cronScrolls, uiModalOpen, cronPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if cronLoading || (p.app.Client() != nil && cronResp == nil && cronErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(cronPrimaryFocus())
		}
		return nil
	}, p.focusSeq, cronLoading, cronResp, cronErr, cronScrolls, firstCronBodyBtn, newJobOpen, confirmDelCronBusy, uiModalOpen)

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
		case "cron":
			if pf.waitSeq > 0 {
				if cronDone.ok < pf.waitSeq {
					if cronDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if cronDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if cronLoading {
				return nil
			}
		case "cron_settle":
			if pf.waitSeq > 0 {
				if (cronDone.ok < pf.waitSeq && cronDone.err < pf.waitSeq) || cronDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if cronLoading {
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
		if pf.fallback != "" && !mountedBtns[target] {
			target = pf.fallback
		}
		if target == "ws-cron-scroll" && !cronScrolls {
			target = cronPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, cronLoading, cronResp, cronScrolls, firstCronBodyBtn, newJobOpen, confirmDelCronBusy, busy.tick, cronDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		pf := pendingConfirmFocusRef.Current.Load()
		if pf == nil || pf.focusID == "" || activeConfirmDelCron {
			return nil
		}
		if !pendingConfirmFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		target := pf.focusID
		if target == "ws-cron-scroll" || !mountedBtns[target] {
			target = cronPrimaryFocus()
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, confirmDelCron, activeConfirmDelCron, confirmDelCronBusy, newJobOpen, cronScrolls, firstCronBodyBtn, busy.tick, uiModalOpen)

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
		paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Cron", len(jobs))), cronHeaderRight),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("ws-cron-scroll", cronScrolls),
			Focusable: cronScrolls,
			HandleRef: cronScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, cronScrolls, 0, cronItems...))),
	)
})

// =============================================================================
// Automation: Loops
// =============================================================================

var wsLoopsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	loopsDone, updateLoopsDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	loopsResp, updateLoopsResp := m.UseUpdater(c, (*loopsv1.ListResponse)(nil))
	setLoopsResp := func(v *loopsv1.ListResponse) {
		updateLoopsResp(func(*loopsv1.ListResponse) *loopsv1.ListResponse { return v })
	}
	loopsLoadingState, updateLoopsLoading := m.UseUpdater(c, wsBoolState{})
	loopsLoading := loopsLoadingState.val
	setLoopsLoading := func(v bool) { wsUpdateBool(updateLoopsLoading, nil, v) }
	loopsErrState, updateLoopsErr := m.UseUpdater(c, wsErrState{})
	loopsErr, loopsUnimpl := loopsErrState.err, loopsErrState.unimpl
	loopsSeqRef := m.UseRef(c, &atomic.Uint64{})
	loopsDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	loopsUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	loopsRollbackResyncState, updateLoopsRollbackResync := m.UseUpdater(c, wsBoolState{})
	loopsRollbackResync := loopsRollbackResyncState.val
	type wsEditLoopState struct {
		key      string
		writable string
		saving   bool
	}
	editLoop, updateEditLoop := m.UseUpdater(c, wsEditLoopState{})
	editLoopKey := editLoop.key
	editLoopWritable := editLoop.writable
	editLoopSaving := editLoop.saving
	setEditLoopKey := func(v string) { updateEditLoop(func(cur wsEditLoopState) wsEditLoopState { cur.key = v; return cur }) }
	setEditLoopWritable := func(v string) {
		updateEditLoop(func(cur wsEditLoopState) wsEditLoopState { cur.writable = v; return cur })
	}
	setEditLoopSaving := func(v bool) { updateEditLoop(func(cur wsEditLoopState) wsEditLoopState { cur.saving = v; return cur }) }
	editLoopKeyRef := m.UseRef(c, &wsAtomicString{})
	editLoopInstRef := m.UseRef(c, &atomic.Uint64{})
	renderFormInst := editLoopInstRef.Current.Load()
	editLoopSaveSeqRef := m.UseRef(c, &atomic.Uint64{})
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	loopsScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, loopsScrollRef, p.profile, profileSwitchSeq)

	needLoopFocusRef := m.UseRef(c, &atomic.Bool{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	loopsPrimaryFocusRef := m.UseRef(c, &wsAtomicString{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateLoopsDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	closeEditLoopWithFocus := func(wantFocus bool) {
		editLoopInstRef.Current.Add(1)
		if wantFocus {
			needLoopFocusRef.Current.Store(true)
		}
		editLoopKeyRef.Current.Store("")
		setEditLoopKey("")
	}
	closeEditLoop := func() { closeEditLoopWithFocus(true) }

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			loopsUnlocks.clear()
			loopsSeqRef.Current.Add(1)
			editLoopInstRef.Current.Add(1)
			editLoopSaveSeqRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	reloadLoops := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, loopsSeqRef.Current)
		if !ok {
			return 0
		}
		keepLoops := func() bool {
			return loopsSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepLoops() {
				loopsUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateLoopsLoading, keepLoops, false)
			wsUpdateBool(updateLoopsRollbackResync, keepLoops, false)
			if keepLoops() {
				wsUpdateErr(updateLoopsErr, keepLoops, "", false)
				wsStoreMaxU64(loopsDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "loops", seq, false)
				updateLoopsDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepLoops() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				loopsUnlocks.runUpTo(seq)
				wsUpdateBool(updateLoopsLoading, keepLoops, false)
				wsUpdateBool(updateLoopsRollbackResync, keepLoops, true)
			}
			return 0
		}
		keepLoopsStable := func() bool {
			return keepLoops() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			loopsUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateLoopsLoading, keepLoops, true)
		if keepLoops() {
			wsUpdateErr(updateLoopsErr, keepLoopsStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepLoops() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						loopsUnlocks.runUpTo(seq)
						wsUpdateBool(updateLoopsLoading, keepLoops, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(loopsDoneSeqRef.Current, seq)
						updateLoopsDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepLoopsStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(loopsDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "loops", seq, false)
						updateLoopsDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepLoopsStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateLoopsRollbackResync, keepLoops, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepLoopsStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := loopsv1connect.NewLoopsServiceClient(cli.Conn()).List(ctx, &loopsv1.ListRequest{Profile: reqProfile})
			if !keepLoopsStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateLoopsErr, keepLoopsStable, msg, unimpl)
				loadFailed = true
				return
			}
			updateLoopsResp(func(cur *loopsv1.ListResponse) *loopsv1.ListResponse {
				if !keepLoopsStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateLoopsErr, keepLoopsStable, "", false)
			loadOK = true
		}()
		return seq
	}

	loopsScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			loopsUnlocks.clear()
			loopsSeqRef.Current.Add(1)
			needLoopFocusRef.Current.Store(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			setLoopsResp(nil)
			wsUpdateErr(updateLoopsErr, nil, "", false)
			setLoopsLoading(false)
			editLoopInstRef.Current.Add(1)
			editLoopSaveSeqRef.Current.Add(1)
			editLoopKeyRef.Current.Store("")
			updateEditLoop(func(wsEditLoopState) wsEditLoopState { return wsEditLoopState{} })
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateLoopsRollbackResync, nil, false)
		reloadLoops(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if loopsScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !loopsRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if loopsRollbackResync || (rollbackChanged && ((loopsResp == nil && loopsErr == "") || loopsLoading)) {
			wsUpdateBool(updateLoopsRollbackResync, nil, false)
			reloadLoops(0)
		}
		return nil
	}, rollbackSeq, loopsRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	loops := loopsResp.GetLoops()
	activeEditLoop := false
	if editLoopKey != "" {
		for _, lp := range loops {
			lk := lp.GetSession() + "-" + lp.GetKind()
			if lk != "" && lk == editLoopKey {
				lpActs := lp.GetActions()
				if len(lpActs) == 0 || slices.Contains(lpActs, "writable") {
					activeEditLoop = true
				}
				break
			}
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		if editLoopKey != "" && !activeEditLoop {
			editLoopInstRef.Current.Add(1)
			editLoopKeyRef.Current.Store("")
			setEditLoopKey("")
			setEditLoopWritable("")
			if !anyUIModalOpen() && focusEpoch.inPane() {
				needLoopFocusRef.Current.Store(true)
			}
		}
		return nil
	}, loopsResp, editLoopKey, activeEditLoop, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(activeEditLoop)
		}
		return nil
	}, activeEditLoop)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			needLoopFocusRef.Current.Store(false)
			return nil
		}
		if !activeEditLoop && needLoopFocusRef.Current.Swap(false) {
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(cmp.Or(loopsPrimaryFocusRef.Current.Load(), "ws-loops-ref"))
			}
		}
		return nil
	}, activeEditLoop, uiModalOpen)

	activeLoopKey := ""
	if activeEditLoop {
		activeLoopKey = editLoopKey
	}
	prevEditLoopKeyRef := m.UseRef(c, "")
	m.UseEffect(c, func() m.Cleanup {
		prev := prevEditLoopKeyRef.Current
		prevEditLoopKeyRef.Current = activeLoopKey
		if activeLoopKey != "" && activeLoopKey != prev && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-loop-wr-in-" + activeLoopKey)
		}
		return nil
	}, activeLoopKey)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		if activeEditLoop {
			if !editLoopSaving && !busy.hasLive("loop:wr:"+editLoopKey) {
				closeEditLoopWithFocus(focusEpoch.inPane())
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	contentW := effW
	if contentW <= 0 || contentW > L.MaxFormW {
		contentW = L.MaxFormW
	}
	loopsErrW := max(24, contentW-2*L.PaneX)
	loopCardInnerW := max(20, loopsErrW-2*L.CardX-2)

	const loopsEmptyDesc = "No active loops or heartbeats. Ask the agent in Chat to start a recurring loop."
	loopsOffline := wsOffline(p.app)
	mountedBtns := make(map[string]bool)
	firstLoopBtn := ""
	loopsCardsH := 0
	var rows []m.Node
	if prob := state.CleanText(loopsResp.GetProblem()); prob != "" {
		rows = append(rows, m.Text(prob, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ws-loop-prob"))
	}
	if len(loops) == 0 {
		if loopsLoading || loopsErr != "" || loopsOffline {
			rows = append(rows, wsKeyNode("ws-loop-status", wsEmptyOrErr(th, loopsLoading, "Loading loops…", loopsErr, loopsUnimpl, wsOfflineEmpty(p.app, "No loops"))))
		} else {
			emptyLoopNodes := []m.Node{
				m.Text("No loops", m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.Text(loopsEmptyDesc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			}
			if p.openChat != nil {
				firstLoopBtn = "ws-loops-open-chat"
				emptyLoopNodes = append(emptyLoopNodes, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.HStack(
						uiBtn("ws-loops-open-chat", "Open Chat", m.ButtonFlat, m.RolePrimary, false, p.openChat),
					),
				))
			}
			rows = append(rows, m.VStack(emptyLoopNodes...).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-loop-status"))
		}
	} else if loopsErr != "" {
		rows = append(rows, wsKeyNode("ws-loop-status", wsEmptyOrErr(th, false, "", loopsErr, loopsUnimpl, "")))
	}
	for _, item := range loops {
		lp := item
		sessID := lp.GetSession()
		kind := lp.GetKind()
		loopKey := sessID + "-" + kind
		st := lp.GetState()
		isPaused := strings.EqualFold(st, "paused")
		isEnded := strings.EqualFold(st, "stopped") || strings.EqualFold(st, "done") || strings.EqualFold(st, "ended")
		lpActs := lp.GetActions()
		canPause := !isPaused && !isEnded
		canResume := isPaused || isEnded
		canStop := !strings.EqualFold(st, "stopped")
		canWritable := true
		if len(lpActs) > 0 {
			canPause = slices.Contains(lpActs, "pause")
			canResume = slices.Contains(lpActs, "resume")
			canStop = slices.Contains(lpActs, "stop")
			canWritable = slices.Contains(lpActs, "writable")
		}

		writable := lp.GetWritable()
		writableText := "Session folder only"
		if len(writable) > 0 {
			writableText = strings.Join(writable, ", ")
		}
		runMeta := wsPlural(int(lp.GetRuns()), "run", "runs")
		if lp.GetTimes() > 0 {
			runMeta = fmt.Sprintf("%d/%d runs", lp.GetRuns(), lp.GetTimes())
		}
		if nxt := wsFormatTime(lp.GetNext()); nxt != "" {
			runMeta += " · next " + nxt
		}
		if lst := wsFormatTime(lp.GetLast()); lst != "" {
			runMeta += " · last " + lst
		}
		if until := state.CleanText(lp.GetUntil()); until != "" {
			runMeta += " · until " + until
		}
		if by := state.CleanText(lp.GetSetBy()); by != "" {
			runMeta += " · by " + by
		}

		var actions []m.Node
		var actLabels []string
		runLoopAction := func(op, originID string) {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Loops")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock("loop:op", loopKey+":"+op)
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture(originID)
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
				svc := loopsv1connect.NewLoopsServiceClient(cli.Conn())
				req := &loopsv1.LoopRequest{Profile: reqProfile, Session: sessID, Kind: kind}
				var resp *loopsv1.ChangeResponse
				var err error
				switch op {
				case "pause":
					resp, err = svc.Pause(ctx, req)
				case "resume":
					resp, err = svc.Resume(ctx, req)
				case "stop":
					resp, err = svc.Stop(ctx, req)
				}
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Loops", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("success", "Loops", cmp.Or(state.CleanText(resp.GetMessage()), wsCleanLabel(op)+" completed."))
					nextTarget := "ws-loops-scroll"
					switch op {
					case "pause", "stop":
						nextTarget = "ws-loop-res-" + loopKey
					case "resume":
						nextTarget = "ws-loop-pause-" + loopKey
					}
					waitSeq := reloadLoops(profGen, unlock)
					if waitSeq > 0 {
						handedOff = true
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        nextTarget,
								fallback:      "ws-loops-scroll",
								waitKey:       "loops",
								waitSeq:       waitSeq,
								waitBusyScope: "loop:op",
							})
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateLoopsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}
		anyLoopBusy := busy.has("loop:op")
		if canResume {
			if !anyLoopBusy {
				mountedBtns["ws-loop-res-"+loopKey] = true
				if firstLoopBtn == "" {
					firstLoopBtn = "ws-loop-res-" + loopKey
				}
			}
			actLabels = append(actLabels, "Resume")
			actions = append(actions, wsKeyNode("loop-res", uiBtnLoading("ws-loop-res-"+loopKey, "Resume", m.ButtonFlat, m.RolePrimary, anyLoopBusy, busy.is("loop:op", loopKey+":resume"), func() { runLoopAction("resume", "ws-loop-res-"+loopKey) })))
		}
		if canPause {
			if !anyLoopBusy {
				mountedBtns["ws-loop-pause-"+loopKey] = true
				if firstLoopBtn == "" {
					firstLoopBtn = "ws-loop-pause-" + loopKey
				}
			}
			actLabels = append(actLabels, "Pause")
			actions = append(actions, wsKeyNode("loop-pause", uiBtnLoading("ws-loop-pause-"+loopKey, "Pause", m.ButtonFlat, m.RoleWarning, anyLoopBusy, busy.is("loop:op", loopKey+":pause"), func() { runLoopAction("pause", "ws-loop-pause-"+loopKey) })))
		}
		if canStop {
			if !anyLoopBusy {
				mountedBtns["ws-loop-stop-"+loopKey] = true
				if firstLoopBtn == "" {
					firstLoopBtn = "ws-loop-stop-" + loopKey
				}
			}
			actLabels = append(actLabels, "Stop")
			actions = append(actions, wsKeyNode("loop-stop", uiBtnLoading("ws-loop-stop-"+loopKey, "Stop", m.ButtonFlat, m.RoleDanger, anyLoopBusy, busy.is("loop:op", loopKey+":stop"), func() { runLoopAction("stop", "ws-loop-stop-"+loopKey) })))
		}
		wrScope := "loop:wr:" + loopKey
		wrSaving := editLoopSaving || busy.has(wrScope)
		isEditingWr := loopKey != "" && canWritable && activeEditLoop && editLoopKey == loopKey
		if canWritable {
			if !wrSaving && firstLoopBtn == "" {
				firstLoopBtn = "ws-loop-wr-" + loopKey
			}
			wrBtnLbl := "Edit Writable"
			if isEditingWr {
				wrBtnLbl = "Close Writable"
			}
			actLabels = append(actLabels, wrBtnLbl)
			actions = append(actions, wsKeyNode("loop-wr", uiBtn("ws-loop-wr-"+loopKey, wrBtnLbl, m.ButtonFlat, m.RoleDefault, wrSaving, func() {
				curEdit := editLoopKeyRef.Current.Load()
				if wrSaving || busy.hasLive(wrScope) || (curEdit != "" && busy.hasLive("loop:wr:"+curEdit)) {
					return
				}
				if editLoopKey == loopKey {
					closeEditLoop()
					return
				}
				pendingActionFocusRef.Current.Store(nil)
				needLoopFocusRef.Current.Store(false)
				editLoopInstRef.Current.Add(1)
				editLoopKeyRef.Current.Store(loopKey)
				setEditLoopKey(loopKey)
				setEditLoopWritable(strings.Join(writable, "; "))
			})))
		}

		hdrParts := []m.Node{
			m.Text(cmp.Or(state.CleanText(lp.GetTitle()), sessID), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
			statusTag(th, cmp.Or(wsCleanLabel(kind), "Loop"), th.Primary),
			statusTag(th, cmp.Or(wsCleanLabel(st), "Idle"), wsStateColor(th, st)),
		}
		if lp.GetRunning() {
			hdrParts = append(hdrParts, statusTag(th, "Running", th.Primary))
		}
		if lp.GetDeferred() {
			hdrParts = append(hdrParts, statusTag(th, "Deferred", th.Warning))
		}
		if cad := state.CleanText(lp.GetCadence()); cad != "" {
			hdrParts = append(hdrParts, m.Text(cad, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
		}

		cardItems := []m.Node{
			m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("loop-hdr"),
			m.Text(runMeta, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("loop-meta"),
			m.HStack(
				m.Text("Writable:", m.NewStyle().FGColor(th.FGSecondary).Bold().NoWrapText().Fixed()),
				m.Text(state.CleanText(writableText), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("loop-wr"),
		}
		loopCardH := 2 + 1 + wsModalWrappedRows(runMeta, loopCardInnerW) + 1
		pr := wsOneLineSummary(lp.GetPrompt())
		rsn := state.CleanText(lp.GetReason())
		if isEditingWr {
			saveWritable := func(originID string) {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				if editLoopSaving || busy.hasLive(wrScope) || editLoopInstRef.Current.Load() != renderFormInst {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, "Loops")
					return
				}
				var dirs []string
				for _, part := range strings.FieldsFunc(editLoopWritable, func(r rune) bool { return r == ';' || r == '\n' }) {
					if trimmed := strings.TrimSpace(part); trimmed != "" {
						dirs = append(dirs, trimmed)
					}
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock(wrScope, "save")
				if !ok {
					return
				}
				if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || editLoopInstRef.Current.Load() != renderFormInst {
					unlock()
					return
				}
				startEpoch := focusEpoch.capture(originID)
				formInst := renderFormInst
				saveSeq := editLoopSaveSeqRef.Current.Add(1)
				reqProfile := p.profile
				reqSwitchSeq := profileSwitchSeq
				setEditLoopSaving(true)
				go func() {
					handedOff := false
					defer func() {
						if !handedOff {
							unlock()
						}
					}()
					defer func() {
						if gate.valid(profGen) {
							updateEditLoop(func(cur wsEditLoopState) wsEditLoopState {
								if !gate.valid(profGen) || editLoopSaveSeqRef.Current.Load() != saveSeq {
									return cur
								}
								cur.saving = false
								return cur
							})
						}
					}()
					if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						return
					}
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := loopsv1connect.NewLoopsServiceClient(cli.Conn()).SetWritable(ctx, &loopsv1.SetWritableRequest{
						Profile:  reqProfile,
						Session:  sessID,
						Kind:     kind,
						Writable: dirs,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", "Loops", state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", "Loops", cmp.Or(state.CleanText(resp.GetMessage()), "Writable folders updated."))
						if editLoopKeyRef.Current.Load() == loopKey && editLoopInstRef.Current.CompareAndSwap(formInst, formInst+1) {
							closeInst := formInst + 1
							editLoopKeyRef.Current.CompareAndSwap(loopKey, "")
							if focusEpoch.canFocus(startEpoch) {
								needLoopFocusRef.Current.Store(true)
							}
							updateEditLoop(func(cur wsEditLoopState) wsEditLoopState {
								if !gate.valid(profGen) || editLoopInstRef.Current.Load() != closeInst {
									return cur
								}
								cur.key = ""
								if editLoopSaveSeqRef.Current.Load() == saveSeq {
									cur.saving = false
								}
								return cur
							})
						}
						if reloadLoops(profGen, unlock) > 0 {
							handedOff = true
						}
					} else {
						wsMarkMutationRollbackResync(updateLoopsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			}
			botPad := 0
			if pr != "" || rsn != "" {
				botPad = 1
			}
			loopCardH += 2 + botPad
			cardItems = append(cardItems, m.Box(m.Props{
				Key:   "loop-wr-form",
				Style: m.NewStyle().WPct(100).PadTRBL(1, 0, botPad, 0),
			}, m.HStack(
				m.Input(m.InputProps{
					ID:          "ws-loop-wr-in-" + loopKey,
					Value:       &editLoopWritable,
					Placeholder: "Semicolon-separated absolute folders (blank = session folder only)",
					Rounded:     m.RadiusNone,
					OnChange:    setEditLoopWritable,
					OnSubmit:    func(string) { saveWritable("ws-loop-wr-in-" + loopKey) },
					OnKeyDown: wsEscapeKey(func() {
						if !wrSaving && !busy.hasLive(wrScope) {
							closeEditLoop()
						}
					}),
					Style: formInputStyle(th).Grow(1).MinW(0),
				}),
				uiBtnLoading("ws-loop-wr-save-"+loopKey, "Save", m.ButtonSolid, m.RolePrimary, wrSaving, wrSaving, func() { saveWritable("ws-loop-wr-save-" + loopKey) }),
				uiBtn("ws-loop-wr-cancel-"+loopKey, "Cancel", m.ButtonFlat, m.RoleDefault, wrSaving, func() {
					if !wrSaving && !busy.hasLive(wrScope) {
						closeEditLoop()
					}
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))))
		}
		if pr != "" {
			loopCardH++
			cardItems = append(cardItems, m.Text(pr, m.NewStyle().FGColor(th.FG).Truncate()).Key("loop-prompt"))
		}
		if rsn != "" {
			loopCardH += wsModalWrappedRows(rsn, loopCardInnerW)
			cardItems = append(cardItems, m.Text(rsn, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("loop-reason"))
		}
		loopCardH += 1 + wsWrapChipRows(loopCardInnerW, actLabels, L.GapInline, L.GapWrapY)
		loopsCardsH += loopCardH
		cardItems = append(cardItems, wsKeyNode("loop-acts", wsCardActionRow(L, actions...)))
		rows = append(rows, wsKeyed("loop-"+loopKey, cardBox(L, th, true, cardItems...)))
	}

	loopsEst := 2
	if prob := state.CleanText(loopsResp.GetProblem()); prob != "" {
		loopsEst += wsModalWrappedRows(prob, loopsErrW) + L.GapBlock
	}
	if len(loops) == 0 {
		if !loopsLoading && loopsErr != "" {
			loopsEst += wsModalWrappedRows(loopsErr, loopsErrW)
		} else if loopsLoading {
			loopsEst++
		} else if loopsOffline {
			loopsEst += wsModalWrappedRows(wsNotConnectedMsg, loopsErrW)
		} else {
			loopsEst += 1 + wsModalWrappedRows(loopsEmptyDesc, loopsErrW)
			if p.openChat != nil {
				loopsEst += 2
			}
		}
	} else {
		if loopsErr != "" {
			loopsEst += wsModalWrappedRows(loopsErr, loopsErrW) + L.GapBlock
		}
		loopsEst += loopsCardsH + max(0, len(loops)-1)*L.GapBlock
	}
	loopsScrolls := wsWillScroll(win.H, 7, loopsEst)
	loopsPrimaryFocus := func() string {
		if activeEditLoop {
			return "ws-loop-wr-in-" + editLoopKey
		}
		if loopsScrolls {
			return "ws-loops-scroll"
		}
		if firstLoopBtn != "" {
			return firstLoopBtn
		}
		return "ws-loops-ref"
	}
	loopsPrimaryFocusRef.Current.Store(loopsPrimaryFocus())
	useWsScrollFocusRescue(c, focusEpoch, "ws-loops-scroll", loopsScrolls, uiModalOpen, loopsPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if loopsLoading || (p.app.Client() != nil && loopsResp == nil && loopsErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(loopsPrimaryFocus())
		}
		return nil
	}, p.focusSeq, loopsLoading, loopsResp, loopsErr, loopsScrolls, firstLoopBtn, activeEditLoop, editLoopKey, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "loops" {
			if pf.waitSeq > 0 {
				if loopsDone.ok < pf.waitSeq {
					if loopsDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if loopsDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if loopsLoading {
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
		if pf.fallback != "" && !mountedBtns[target] {
			target = pf.fallback
		}
		if target == "ws-loops-scroll" && !loopsScrolls {
			target = loopsPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, loopsLoading, loopsResp, loopsScrolls, firstLoopBtn, activeEditLoop, editLoopKey, busy.tick, loopsDone.tick, uiModalOpen)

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
		paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Loops", len(loops))), refreshBtn("ws-loops-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Loops")
				return
			}
			reloadLoops(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("ws-loops-scroll", loopsScrolls),
			Focusable: loopsScrolls,
			HandleRef: loopsScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, loopsScrolls, 0, rows...))),
	)
})

// =============================================================================
// Automation: Batches
// =============================================================================

var wsBatchesComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	batchDone, updateBatchDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	batchResp, updateBatchResp := m.UseUpdater(c, (*batchv1.ListResponse)(nil))
	setBatchResp := func(v *batchv1.ListResponse) {
		updateBatchResp(func(*batchv1.ListResponse) *batchv1.ListResponse { return v })
	}
	batchLoadingState, updateBatchLoading := m.UseUpdater(c, wsBoolState{})
	batchLoading := batchLoadingState.val
	setBatchLoading := func(v bool) { wsUpdateBool(updateBatchLoading, nil, v) }
	batchErrState, updateBatchErr := m.UseUpdater(c, wsErrState{})
	batchErr, batchUnimpl := batchErrState.err, batchErrState.unimpl
	batchesListSeqRef := m.UseRef(c, &atomic.Uint64{})
	batchesDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	batchUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	batchRollbackResyncState, updateBatchRollbackResync := m.UseUpdater(c, wsBoolState{})
	batchRollbackResync := batchRollbackResyncState.val
	batchDetailRollbackResyncState, updateBatchDetailRollbackResync := m.UseUpdater(c, wsBoolState{})
	batchDetailRollbackResync := batchDetailRollbackResyncState.val
	selBatchState, updateSelBatch := m.UseUpdater(c, wsStrState{})
	selBatch := selBatchState.val
	setSelBatch := func(v string) { wsUpdateStr(updateSelBatch, nil, v) }
	selBatchRef := m.UseRef(c, &wsAtomicString{})
	batchSelMu := m.UseRef(c, &sync.Mutex{}).Current
	batchDetail, updateBatchDetail := m.UseUpdater(c, (*batchv1.GetResponse)(nil))
	setBatchDetail := func(v *batchv1.GetResponse) {
		updateBatchDetail(func(*batchv1.GetResponse) *batchv1.GetResponse { return v })
	}
	batchRows, updateBatchRows := m.UseUpdater(c, wsBatchRowsState{})
	setBatchRows := func(v wsBatchRowsState) {
		updateBatchRows(func(wsBatchRowsState) wsBatchRowsState { return v })
	}
	batchRowsLoadingState, updateBatchRowsLoading := m.UseUpdater(c, wsBoolState{})
	batchRowsLoading := batchRowsLoadingState.val
	setBatchRowsLoading := func(v bool) { wsUpdateBool(updateBatchRowsLoading, nil, v) }
	batchSeqRef := m.UseRef(c, &atomic.Uint64{})
	type wsNewBatchFormState struct {
		open     bool
		name     string
		dataset  string
		workers  string
		dist     string
		starting bool
	}
	newBatchForm, updateNewBatchForm := m.UseUpdater(c, wsNewBatchFormState{})
	newBatchOpen := newBatchForm.open
	newBatchName := newBatchForm.name
	newBatchDataset := newBatchForm.dataset
	newBatchWorkers := newBatchForm.workers
	newBatchDist := newBatchForm.dist
	newBatchStarting := newBatchForm.starting
	setNewBatchOpen := func(v bool) {
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState { cur.open = v; return cur })
	}
	setNewBatchName := func(v string) {
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState { cur.name = v; return cur })
	}
	setNewBatchDataset := func(v string) {
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState { cur.dataset = v; return cur })
	}
	setNewBatchWorkers := func(v string) {
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState { cur.workers = v; return cur })
	}
	setNewBatchDist := func(v string) {
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState { cur.dist = v; return cur })
	}
	setNewBatchStarting := func(v bool) {
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState { cur.starting = v; return cur })
	}
	batchFormInstRef := m.UseRef(c, &atomic.Uint64{})
	confirmDelBatchState, updateConfirmDelBatch := m.UseUpdater(c, wsConfirmTarget{})
	confirmDelBatch := confirmDelBatchState.target
	setConfirmDelBatch := func(target, returnID string) {
		updateConfirmDelBatch(func(wsConfirmTarget) wsConfirmTarget {
			return wsConfirmTarget{target: target, returnID: returnID}
		})
	}
	selDistState, updateSelDist := m.UseUpdater(c, wsStrState{})
	selDist := selDistState.val
	setSelDist := func(v string) { wsUpdateStr(updateSelDist, nil, v) }
	selDistRef := m.UseRef(c, &uiAtomicString{})
	distStartFocused, setDistStartFocused := m.UseState(c, false)
	distListFocusedRef := m.UseRef(c, &atomic.Bool{})
	distListResetGen, updateDistListResetGen := m.UseUpdater(c, uint64(0))
	resetDistListTop := func() {
		if !distListFocusedRef.Current.Load() {
			updateDistListResetGen(func(v uint64) uint64 { return v + 1 })
		}
	}
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	batchNarrowScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	batchLeftScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	batchRightScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, batchNarrowScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, batchLeftScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, batchRightScrollRef, selBatch, selDist, p.profile, profileSwitchSeq)

	needBatchFocusRef := m.UseRef(c, &atomic.Bool{})
	pendingBatchFocusRef := m.UseRef(c, &wsAtomicString{})
	batchFocusSeq, setBatchFocusSeq := m.UseState(c, 0)
	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	batchLeftScrollsRef := m.UseRef(c, false)
	batchScrollsRef := m.UseRef(c, false)
	firstBatchBtnRef := m.UseRef(c, &wsAtomicString{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateBatchDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	batchStarting := newBatchStarting || busy.has("batch:start")
	closeNewBatchWithFocus := func(wantFocus bool) {
		batchFormInstRef.Current.Add(1)
		pendingBatchFocusRef.Current.Store("")
		if wantFocus {
			needBatchFocusRef.Current.Store(true)
		}
		updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState {
			cur.open = false
			cur.name = ""
			cur.dataset = ""
			cur.workers = ""
			cur.dist = ""
			return cur
		})
	}
	closeNewBatch := func() { closeNewBatchWithFocus(true) }
	cancelNewBatch := func() {
		if newBatchStarting || busy.hasLive("batch:start") {
			return
		}
		closeNewBatch()
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			batchUnlocks.clear()
			batchesListSeqRef.Current.Add(1)
			batchSelMu.Lock()
			selBatchRef.Current.Store("")
			selDistRef.Current.Store("")
			batchSeqRef.Current.Add(1)
			batchSelMu.Unlock()
			batchFormInstRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	loadBatchDetailWithSeq := func(name string, profGen, seq uint64, clearPrev bool) {
		cli := p.app.Client()
		if cli == nil || name == "" {
			if clearPrev || name == "" {
				updateBatchDetail(func(cur *batchv1.GetResponse) *batchv1.GetResponse {
					if batchSeqRef.Current.Load() != seq || !gate.valid(profGen) || (name != "" && selBatchRef.Current.Load() != name) {
						return cur
					}
					return nil
				})
			}
			updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
				if batchSeqRef.Current.Load() != seq || !gate.valid(profGen) || (name != "" && selBatchRef.Current.Load() != name) {
					return cur
				}
				if clearPrev || name == "" || cur.batch != name {
					return wsBatchRowsState{batch: name}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			keepClear := func() bool {
				return batchSeqRef.Current.Load() == seq && gate.valid(profGen) && (name == "" || selBatchRef.Current.Load() == name)
			}
			wsUpdateBool(updateBatchRowsLoading, keepClear, false)
			wsUpdateBool(updateBatchDetailRollbackResync, keepClear, false)
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		keepDetail := func() bool {
			return batchSeqRef.Current.Load() == seq && gate.valid(profGen) && selBatchRef.Current.Load() == name
		}
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepDetail() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				if clearPrev {
					updateBatchDetail(func(cur *batchv1.GetResponse) *batchv1.GetResponse {
						if !keepDetail() {
							return cur
						}
						return nil
					})
					updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
						if !keepDetail() {
							return cur
						}
						return wsBatchRowsState{batch: name}
					})
				}
				wsUpdateBool(updateBatchRowsLoading, keepDetail, false)
				wsUpdateBool(updateBatchDetailRollbackResync, keepDetail, true)
			}
			return
		}
		keepDetailStable := func() bool {
			return keepDetail() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		if keepDetail() {
			updateBatchDetail(func(cur *batchv1.GetResponse) *batchv1.GetResponse {
				if !keepDetailStable() {
					return cur
				}
				if clearPrev || (cur != nil && cur.GetBatch().GetOptions().GetName() != name) {
					return nil
				}
				return cur
			})
			updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
				if !keepDetailStable() {
					return cur
				}
				if clearPrev || cur.batch != name {
					return wsBatchRowsState{batch: name}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
		}
		wsUpdateBool(updateBatchRowsLoading, keepDetail, true)
		go func() {
			loadDone := false
			defer func() {
				if batchSeqRef.Current.Load() == seq && gate.valid(profGen) {
					if wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateBatchRowsLoading, keepDetail, false)
					}
					wsSetRollbackResync(updateBatchDetailRollbackResync, keepDetail, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, loadDone)
				}
			}()
			if !keepDetailStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := batchv1connect.NewBatchServiceClient(cli.Conn())
			var detailErr string
			detailUnimpl := false
			if det, err := svc.Get(ctx, &batchv1.NameRequest{Profile: reqProfile, Name: name}); err != nil {
				if !keepDetailStable() {
					return
				}
				detailErr, detailUnimpl = wsErrMessage(err)
			} else {
				if !keepDetailStable() {
					return
				}
				nextDet := det
				updateBatchDetail(func(cur *batchv1.GetResponse) *batchv1.GetResponse {
					if !keepDetailStable() {
						return cur
					}
					return nextDet
				})
			}
			if !keepDetailStable() {
				return
			}
			var nextRows []*batchv1.Row
			rowsLoaded := false
			if rows, err := svc.Rows(ctx, &batchv1.RowsRequest{Profile: reqProfile, Name: name, Limit: 60}); err != nil {
				if !keepDetailStable() {
					return
				}
				msg, unimpl := wsErrMessage(err)
				if detailErr == "" {
					detailErr, detailUnimpl = msg, unimpl
				} else if msg != detailErr {
					detailErr = detailErr + "\n" + msg
					detailUnimpl = detailUnimpl && unimpl
				} else {
					detailUnimpl = detailUnimpl && unimpl
				}
			} else {
				if !keepDetailStable() {
					return
				}
				if rows != nil {
					nextRows = rows.GetRows()
					rowsLoaded = true
				}
			}
			if !keepDetailStable() {
				return
			}
			updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
				if !keepDetailStable() {
					return cur
				}
				var outRows []*batchv1.Row
				outLoaded := rowsLoaded
				if rowsLoaded {
					outRows = nextRows
				} else if cur.batch == name {
					outRows = cur.rows
					outLoaded = cur.loaded
				}
				return wsBatchRowsState{
					batch:  name,
					rows:   outRows,
					loaded: outLoaded,
					err:    detailErr,
					unimpl: detailUnimpl,
				}
			})
			loadDone = true
		}()
	}

	loadBatchDetail := func(name string, expectedGen uint64, clearPrev bool) {
		batchSelMu.Lock()
		if name != "" && selBatchRef.Current.Load() != name {
			batchSelMu.Unlock()
			return
		}
		profGen, seq, ok := gate.begin(expectedGen, batchSeqRef.Current)
		batchSelMu.Unlock()
		if !ok {
			return
		}
		loadBatchDetailWithSeq(name, profGen, seq, clearPrev)
	}

	reloadBatches := func(prefer string, expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, batchesListSeqRef.Current)
		if !ok {
			return 0
		}
		keepBatches := func() bool {
			return batchesListSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepBatches() {
				batchUnlocks.runUpTo(seq)
			}
			batchSelMu.Lock()
			var detailSeq uint64
			bumpedDetail := false
			if gate.valid(profGen) && batchesListSeqRef.Current.Load() == seq {
				detailSeq = batchSeqRef.Current.Add(1)
				bumpedDetail = true
			}
			batchSelMu.Unlock()
			wsUpdateBool(updateBatchLoading, keepBatches, false)
			wsUpdateBool(updateBatchRollbackResync, keepBatches, false)
			if bumpedDetail {
				keepBumpedDetail := func() bool {
					return batchSeqRef.Current.Load() == detailSeq && gate.valid(profGen)
				}
				wsUpdateBool(updateBatchRowsLoading, keepBumpedDetail, false)
				wsUpdateBool(updateBatchDetailRollbackResync, keepBumpedDetail, false)
				updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
					if batchSeqRef.Current.Load() != detailSeq || !gate.valid(profGen) {
						return cur
					}
					cur.err = ""
					cur.unimpl = false
					return cur
				})
			}
			if keepBatches() {
				wsUpdateErr(updateBatchErr, keepBatches, "", false)
				wsStoreMaxU64(batchesDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "batch", seq, false)
				updateBatchDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepBatches() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				batchUnlocks.runUpTo(seq)
				wsUpdateBool(updateBatchLoading, keepBatches, false)
				wsUpdateBool(updateBatchRollbackResync, keepBatches, true)
			}
			return 0
		}
		keepBatchesStable := func() bool {
			return keepBatches() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			batchUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateBatchLoading, keepBatches, true)
		if keepBatches() {
			wsUpdateErr(updateBatchErr, keepBatchesStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepBatches() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						batchUnlocks.runUpTo(seq)
						wsUpdateBool(updateBatchLoading, keepBatches, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(batchesDoneSeqRef.Current, seq)
						updateBatchDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepBatchesStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(batchesDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "batch", seq, false)
						updateBatchDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepBatchesStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateBatchRollbackResync, keepBatches, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepBatchesStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := batchv1connect.NewBatchServiceClient(cli.Conn()).List(ctx, &batchv1.ListRequest{Profile: reqProfile})
			if !keepBatchesStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateBatchErr, keepBatchesStable, msg, unimpl)
				if selBatchRef.Current.Load() == "" {
					updateSelBatch(func(cur wsStrState) wsStrState {
						if cur.val == "" || !gate.valid(profGen) || selBatchRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
					})
					updateBatchDetail(func(cur *batchv1.GetResponse) *batchv1.GetResponse {
						if cur == nil || !gate.valid(profGen) || selBatchRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return nil
					})
					updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
						if (cur.batch == "" && len(cur.rows) == 0 && !cur.loaded && cur.err == "" && !cur.unimpl) || !gate.valid(profGen) || selBatchRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsBatchRowsState{}
					})
				}
				loadFailed = true
				return
			}
			updateBatchResp(func(cur *batchv1.ListResponse) *batchv1.ListResponse {
				if !keepBatchesStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateBatchErr, keepBatchesStable, "", false)
			list := resp.GetBatches()
			clearBatchSelection := func(detailSeq uint64) {
				wsUpdateStr(updateSelBatch, func() bool {
					return gate.valid(profGen) && selBatchRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}, "")
				updateBatchDetail(func(cur *batchv1.GetResponse) *batchv1.GetResponse {
					if batchSeqRef.Current.Load() != detailSeq || !gate.valid(profGen) || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return nil
				})
				updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
					if batchSeqRef.Current.Load() != detailSeq || !gate.valid(profGen) || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsBatchRowsState{}
				})
				wsUpdateBool(updateBatchRowsLoading, func() bool {
					return batchSeqRef.Current.Load() == detailSeq && gate.valid(profGen)
				}, false)
			}
			if len(list) == 0 {
				batchSelMu.Lock()
				if !keepBatchesStable() {
					batchSelMu.Unlock()
					return
				}
				selBatchRef.Current.Store("")
				detailSeq := batchSeqRef.Current.Add(1)
				batchSelMu.Unlock()
				clearBatchSelection(detailSeq)
				loadOK = true
				return
			}
			batchSelMu.Lock()
			if !keepBatchesStable() {
				batchSelMu.Unlock()
				return
			}
			curBatch := selBatchRef.Current.Load()
			if prefer == "" && curBatch == "" {
				if curDist := selDistRef.Current.Load(); curDist != "" {
					for _, d := range resp.GetDistributions() {
						if d.GetName() == curDist {
							batchSelMu.Unlock()
							loadOK = true
							return
						}
					}
				}
			}
			want := prefer
			if want == "" {
				want = curBatch
			}
			next := ""
			if want != "" {
				for _, b := range list {
					if b.GetOptions().GetName() == want {
						next = want
						break
					}
				}
			}
			if next == "" {
				next = list[0].GetOptions().GetName()
			}
			if next == "" {
				if prefer == "" {
					if !selBatchRef.Current.CompareAndSwap(curBatch, "") {
						batchSelMu.Unlock()
						loadOK = true
						return
					}
				} else {
					selBatchRef.Current.Store("")
				}
				detailSeq := batchSeqRef.Current.Add(1)
				batchSelMu.Unlock()
				clearBatchSelection(detailSeq)
				loadOK = true
				return
			}
			if prefer == "" {
				if !selBatchRef.Current.CompareAndSwap(curBatch, next) {
					batchSelMu.Unlock()
					loadOK = true
					return
				}
			} else {
				selBatchRef.Current.Store(next)
			}
			selDistRef.Current.Store("")
			var detailSeq uint64
			if next != curBatch {
				detailSeq = batchSeqRef.Current.Add(1)
			}
			batchSelMu.Unlock()
			if next != curBatch && (curBatch == "" || prefer != "") && keepBatchesStable() && selBatchRef.Current.Load() == next && batchSeqRef.Current.Load() == detailSeq {
				resetDistListTop()
			}
			wsUpdateStr(updateSelBatch, func() bool {
				return gate.valid(profGen) && selBatchRef.Current.Load() == next && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
			}, next)
			wsUpdateStr(updateSelDist, func() bool {
				return gate.valid(profGen) && selDistRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
			}, "")
			loadOK = true
			if keepBatchesStable() && selBatchRef.Current.Load() == next && (next == curBatch || batchSeqRef.Current.Load() == detailSeq) {
				if next != curBatch {
					loadBatchDetailWithSeq(next, profGen, detailSeq, true)
				} else {
					loadBatchDetail(next, profGen, false)
				}
			}
		}()
		return seq
	}

	batchScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			batchUnlocks.clear()
			batchesListSeqRef.Current.Add(1)
			batchSelMu.Lock()
			selBatchRef.Current.Store("")
			selDistRef.Current.Store("")
			batchSeqRef.Current.Add(1)
			batchSelMu.Unlock()
			batchFormInstRef.Current.Add(1)
			needBatchFocusRef.Current.Store(false)
			pendingBatchFocusRef.Current.Store("")
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			setBatchResp(nil)
			wsUpdateErr(updateBatchErr, nil, "", false)
			setBatchLoading(false)
			setSelBatch("")
			setBatchDetail(nil)
			setBatchRows(wsBatchRowsState{})
			setBatchRowsLoading(false)
			updateNewBatchForm(func(wsNewBatchFormState) wsNewBatchFormState { return wsNewBatchFormState{} })
			setConfirmDelBatch("", "")
			setSelDist("")
			setDistStartFocused(false)
			distListFocusedRef.Current.Store(false)
			updateDistListResetGen(func(v uint64) uint64 { return v + 1 })
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateBatchRollbackResync, nil, false)
		wsUpdateBool(updateBatchDetailRollbackResync, nil, false)
		reloadBatches("", 0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if batchScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !batchRollbackResync && !batchDetailRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		needList := batchRollbackResync || (rollbackChanged && ((batchResp == nil && batchErr == "") || batchLoading))
		needDetail := !needList && selBatch != "" && (batchDetailRollbackResync || (rollbackChanged && (batchRowsLoading || (batchDetail == nil && (batchRows.batch != selBatch || (!batchRows.loaded && batchRows.err == ""))))))
		if needList {
			wsUpdateBool(updateBatchRollbackResync, nil, false)
			wsUpdateBool(updateBatchDetailRollbackResync, nil, false)
			reloadBatches("", 0)
		} else if needDetail {
			wsUpdateBool(updateBatchDetailRollbackResync, nil, false)
			loadBatchDetail(selBatch, 0, false)
		} else if batchDetailRollbackResync {
			wsUpdateBool(updateBatchDetailRollbackResync, nil, false)
		}
		return nil
	}, rollbackSeq, batchRollbackResync, batchDetailRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	batches := batchResp.GetBatches()
	dists := batchResp.GetDistributions()
	hasBatches := len(batches) > 0
	hasBatchDists := len(dists) > 0
	narrowSplit := effW > 0 && effW < wsAutoSplitBreakpoint

	subCtx := ""
	if distStartFocused && selBatch == "" && hasBatchDists && !newBatchOpen {
		subCtx = "batch:start"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	activeConfirmDelBatch := false
	if confirmDelBatch != "" {
		for _, b := range batches {
			rawName := strings.TrimSpace(b.GetOptions().GetName())
			if rawName != "" && rawName == confirmDelBatch && slices.Contains(b.GetActions(), "remove") {
				activeConfirmDelBatch = true
				break
			}
		}
	}

	confirmDelBatchBusy := activeConfirmDelBatch && busy.hasLive("batch:op")

	m.UseEffect(c, func() m.Cleanup {
		if confirmDelBatch != "" && !activeConfirmDelBatch {
			stale := confirmDelBatch
			updateConfirmDelBatch(func(cur wsConfirmTarget) wsConfirmTarget {
				if cur.target == stale {
					return wsConfirmTarget{}
				}
				return cur
			})
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, stale, "__batch_scroll__")
			}
		}
		return nil
	}, batchResp, confirmDelBatch, activeConfirmDelBatch, uiModalOpen)

	batchFormOpen := newBatchOpen || activeConfirmDelBatch
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(batchFormOpen)
		}
		return nil
	}, batchFormOpen)

	batchPrimaryFocus := func() string {
		if newBatchOpen {
			return "ws-batch-name"
		}
		firstBtn := firstBatchBtnRef.Current.Load()
		if narrowSplit {
			if !hasBatches && hasBatchDists {
				return "ws-dist-list"
			}
			if batchScrollsRef.Current {
				return "ws-batch-scroll"
			}
			if firstBtn != "" {
				return firstBtn
			}
			if hasBatchDists {
				return "ws-dist-list"
			}
			if !confirmDelBatchBusy {
				return "ws-batch-toggle"
			}
			return "ws-batch-ref"
		}
		if batchLeftScrollsRef.Current {
			return "ws-batch-left"
		}
		if firstBtn != "" {
			return firstBtn
		}
		if hasBatchDists {
			return "ws-dist-list"
		}
		if !confirmDelBatchBusy {
			return "ws-batch-toggle"
		}
		return "ws-batch-ref"
	}

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() {
			pendingBatchFocusRef.Current.Store("")
			return nil
		}
		if newBatchOpen {
			if target := pendingBatchFocusRef.Current.Swap(""); target != "" && appHandle.SetFocus != nil {
				appHandle.SetFocus(target)
			}
		}
		return nil
	}, newBatchOpen, batchFocusSeq, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			needBatchFocusRef.Current.Store(false)
			return nil
		}
		if !newBatchOpen && needBatchFocusRef.Current.Swap(false) && appHandle.SetFocus != nil {
			appHandle.SetFocus(batchPrimaryFocus())
		}
		return nil
	}, newBatchOpen, hasBatches, hasBatchDists, narrowSplit, uiModalOpen)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		switch {
		case activeConfirmDelBatch:
			if !busy.hasLive("batch:op") {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, confirmDelBatch, cmp.Or(confirmDelBatchState.returnID, "__batch_scroll__"))
				}
				setConfirmDelBatch("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		case newBatchOpen:
			if !newBatchStarting && !busy.hasLive("batch:start") {
				closeNewBatchWithFocus(focusEpoch.inPane())
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	renderFormInst := batchFormInstRef.Current.Load()
	startBatch := func(originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		if newBatchStarting || busy.hasLive("batch:start") || batchFormInstRef.Current.Load() != renderFormInst {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Batch")
			return
		}
		ds := strings.TrimSpace(newBatchDataset)
		if ds == "" {
			p.app.Notify("warning", "Batch", "Dataset path is required.")
			return
		}
		workers := int32(0)
		if wStr := strings.TrimSpace(newBatchWorkers); wStr != "" {
			v, err := strconv.ParseInt(wStr, 10, 32)
			if err != nil || v <= 0 {
				p.app.Notify("warning", "Batch", "Workers must be a positive whole number.")
				return
			}
			workers = int32(v)
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("batch:start", "start")
		if !ok {
			return
		}
		if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || batchFormInstRef.Current.Load() != renderFormInst {
			unlock()
			return
		}
		startEpoch := focusEpoch.capture(originID)
		formInst := renderFormInst
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		batchName := strings.TrimSpace(newBatchName)
		dist := newBatchDist
		setNewBatchStarting(true)
		go func() {
			handedOff := false
			clearStarting := func() {
				if gate.valid(profGen) {
					updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState {
						if !gate.valid(profGen) || batchFormInstRef.Current.Load() != formInst {
							return cur
						}
						cur.starting = false
						return cur
					})
				}
			}
			var finishOnce sync.Once
			finish := func() {
				finishOnce.Do(func() {
					clearStarting()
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := batchv1connect.NewBatchServiceClient(cli.Conn()).Start(ctx, &batchv1.StartRequest{
				Profile: reqProfile,
				Options: &batchv1.Options{
					Name:         batchName,
					Dataset:      ds,
					Workers:      workers,
					Distribution: dist,
				},
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Batch", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Batch", "Batch started.")
				bn := ""
				if resp != nil && resp.GetBatch() != nil {
					bn = resp.GetBatch().GetOptions().GetName()
				}
				if batchFormInstRef.Current.Load() == formInst {
					closeForm := func() {
						if gate.valid(profGen) {
							if batchFormInstRef.Current.CompareAndSwap(formInst, formInst+1) {
								closeInst := formInst + 1
								pendingBatchFocusRef.Current.Store("")
								if focusEpoch.canFocus(startEpoch) {
									needBatchFocusRef.Current.Store(true)
								}
								updateNewBatchForm(func(cur wsNewBatchFormState) wsNewBatchFormState {
									if !gate.valid(profGen) || batchFormInstRef.Current.Load() != closeInst {
										return cur
									}
									return wsNewBatchFormState{}
								})
							} else {
								clearStarting()
							}
						}
					}
					finishClose := func() {
						finishOnce.Do(func() {
							closeForm()
							unlock()
						})
					}
					if reloadBatches(bn, profGen, finishClose) > 0 {
						handedOff = true
					} else {
						finishClose()
						handedOff = true
					}
				} else if reloadBatches(bn, profGen, finish) > 0 {
					handedOff = true
				}
			} else {
				wsMarkMutationRollbackResync(updateBatchRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	batchCardW := effW
	if !narrowSplit && batchCardW > 0 {
		batchCardW = max(0, batchCardW/2-2)
	}
	batchErrW := 60
	batchCardInnerW := 60
	if batchCardW > 0 {
		batchErrW = max(24, batchCardW-2*L.PaneX)
		batchCardInnerW = max(24, batchCardW-2*L.PaneX-2*L.CardX-2)
	}
	batchCardsH := 0
	firstBatchBtn := ""
	var leftItems []m.Node
	if newBatchOpen {
		distName := cmp.Or(newBatchDist, "Default")
		distRowParts := []m.Node{
			wsKeyNode("batch-dist-name", m.Text(distName, m.NewStyle().FGColor(th.Primary).Bold().NoWrapText().Fixed())),
		}
		if newBatchDist != "" {
			distRowParts = append(distRowParts, wsKeyNode("batch-dist-default", uiBtn("ws-bdist-default", "Use Default", m.ButtonFlat, m.RoleDefault, batchStarting, func() {
				if batchStarting || busy.hasLive("batch:start") {
					return
				}
				setNewBatchDist("")
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("ws-batch-dataset")
				}
			})))
		}
		if len(dists) > 0 && !narrowSplit {
			distRowParts = append(distRowParts, wsKeyNode("batch-dist-hint", m.Text("Pick any distribution below", m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate())))
		}
		leftItems = append(leftItems, wsKeyed("ws-batch-form", cardBoxColored(L, th, th.Primary, false,
			m.Text("Start New Batch", m.NewStyle().FGColor(th.FGHighlight).Bold()),
			m.HStack(
				m.Input(m.InputProps{
					ID: "ws-batch-name", Value: &newBatchName, Placeholder: "Batch name (optional)",
					Rounded: m.RadiusNone, OnChange: setNewBatchName,
					OnSubmit:  func(string) { startBatch("ws-batch-name") },
					OnKeyDown: wsEscapeKey(cancelNewBatch),
					Style:     formInputStyle(th).Grow(1).MinW(0),
				}),
				m.Input(m.InputProps{
					ID: "ws-batch-workers", Value: &newBatchWorkers, Placeholder: "Workers",
					Rounded: m.RadiusNone, OnChange: setNewBatchWorkers,
					OnSubmit:  func(string) { startBatch("ws-batch-workers") },
					OnKeyDown: wsEscapeKey(cancelNewBatch),
					Style:     formInputStyle(th).W(wsBatchWorkersW).Fixed(),
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100)),
			m.Input(m.InputProps{
				ID: "ws-batch-dataset", Value: &newBatchDataset, Placeholder: "Dataset file path (JSONL)",
				Rounded: m.RadiusNone, OnChange: setNewBatchDataset, OnSubmit: func(string) { startBatch("ws-batch-dataset") },
				OnKeyDown: wsEscapeKey(cancelNewBatch),
				Style:     formInputStyle(th).WPct(100),
			}),
			wsFormFieldGroup(microLabel(th, "Distribution"),
				m.HStack(distRowParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			),
			m.HStack(
				uiBtnLoading("ws-batch-start-go", "Start Batch", m.ButtonSolid, m.RolePrimary, batchStarting || strings.TrimSpace(newBatchDataset) == "", batchStarting, func() { startBatch("ws-batch-start-go") }),
				uiBtn("ws-batch-start-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, batchStarting, cancelNewBatch),
			).Gap(L.GapInline),
		)))
	}
	batchEmptyMsg := wsOfflineEmpty(p.app, "No batches")
	if len(batches) == 0 && (!newBatchOpen || batchLoading || batchErr != "") {
		leftItems = append(leftItems, wsKeyNode("ws-batch-status", wsEmptyOrErr(th, batchLoading, "Loading batches…", batchErr, batchUnimpl, batchEmptyMsg)))
	} else if batchErr != "" {
		leftItems = append(leftItems, wsKeyNode("ws-batch-status", wsEmptyOrErr(th, false, "", batchErr, batchUnimpl, "")))
	}
	mountedBatchBtns := make(map[string]bool)
	for bIdx, item := range batches {
		b := item
		rawName := strings.TrimSpace(b.GetOptions().GetName())
		hasName := rawName != ""
		bDisplay := cmp.Or(rawName, "unnamed")
		bKey := cmp.Or(rawName, fmt.Sprintf("idx-%d", bIdx))
		selected := hasName && rawName == selBatch
		bState := b.GetState()
		prog := fmt.Sprintf("%d/%d done", b.GetDone(), b.GetTotal())
		if b.GetRunning() > 0 {
			prog += fmt.Sprintf(" · %d running", b.GetRunning())
		}
		if b.GetFailed() > 0 {
			prog += fmt.Sprintf(" · %d failed", b.GetFailed())
		}
		if u := b.GetUsage(); u != nil && u.GetCost() > 0 {
			prog += fmt.Sprintf(" · $%.4f", u.GetCost())
		}
		bActions := b.GetActions()
		canStop := slices.Contains(bActions, "stop")
		if len(bActions) == 0 {
			canStop = b.GetHere() && strings.EqualFold(bState, "running")
		}
		canCont := slices.Contains(bActions, "continue")
		canRem := slices.Contains(bActions, "remove")

		runBatchOp := func(op, originID string) {
			if rawName == "" {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, rawName)
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock("batch:op", rawName+":"+op)
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture(originID)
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
				timeout := 20 * time.Second
				if op == "stop" || op == "remove" {
					timeout = 55 * time.Second
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), timeout)
				defer cancel()
				svc := batchv1connect.NewBatchServiceClient(cli.Conn())
				req := &batchv1.ChangeRequest{Profile: reqProfile, Name: rawName}
				var err error
				switch op {
				case "stop":
					_, err = svc.Stop(ctx, req)
				case "continue":
					_, err = svc.Continue(ctx, req)
				case "remove":
					_, err = svc.Remove(ctx, req)
				}
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", rawName, state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("success", rawName, wsCleanLabel(op)+" completed.")
					if op == "remove" {
						clearDelConfirm := func() {
							if gate.valid(profGen) {
								wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, rawName)
								updateConfirmDelBatch(func(cur wsConfirmTarget) wsConfirmTarget {
									if !gate.valid(profGen) || cur.target != rawName {
										return cur
									}
									return wsConfirmTarget{}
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
						waitSeq := reloadBatches("", profGen, finish)
						if waitSeq > 0 {
							handedOff = true
						} else {
							clearDelConfirm()
						}
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "__batch_scroll__",
								waitKey:       "batch_settle",
								waitSeq:       waitSeq,
								waitBusyScope: "batch:op",
							})
						}
					} else if op == "stop" || op == "continue" {
						waitSeq := reloadBatches("", profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "__batch_scroll__",
									waitKey:       "batch",
									waitSeq:       waitSeq,
									waitBusyScope: "batch:op",
								})
							}
						}
					} else {
						if reloadBatches("", profGen, unlock) > 0 {
							handedOff = true
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateBatchRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}

		anyBatchBusy := busy.has("batch:op")
		var bActs []m.Node
		bActLabels := []string{"Inspect Rows"}
		bActs = append(bActs, wsKeyNode("batch-insp", uiBtn("ws-batch-insp-"+bKey, "Inspect Rows", m.ButtonFlat, m.RolePrimary, !hasName, func() {
			if !hasName {
				return
			}
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, rawName)
				return
			}
			batchSelMu.Lock()
			profGen, selSeq, ok := gate.begin(0, batchSeqRef.Current)
			if !ok {
				batchSelMu.Unlock()
				return
			}
			changed := selBatchRef.Current.Swap(rawName) != rawName
			selDistRef.Current.Store("")
			batchSelMu.Unlock()
			stillCurrent := func() bool {
				return gate.valid(profGen) && batchSeqRef.Current.Load() == selSeq && selBatchRef.Current.Load() == rawName
			}
			wsUpdateStr(updateSelBatch, func() bool {
				return gate.valid(profGen) && selBatchRef.Current.Load() == rawName
			}, rawName)
			wsUpdateStr(updateSelDist, func() bool {
				return gate.valid(profGen) && selDistRef.Current.Load() == ""
			}, "")
			if stillCurrent() {
				resetDistListTop()
				loadBatchDetailWithSeq(rawName, profGen, selSeq, changed)
			}
		})))
		if canStop {
			bActLabels = append(bActLabels, "Stop")
			bActs = append(bActs, wsKeyNode("batch-stop", uiBtnLoading("ws-batch-stop-"+bKey, "Stop", m.ButtonFlat, m.RoleDanger, !hasName || anyBatchBusy, hasName && busy.is("batch:op", rawName+":stop"), func() { runBatchOp("stop", "ws-batch-stop-"+bKey) })))
		}
		if canCont {
			bActLabels = append(bActLabels, "Continue")
			bActs = append(bActs, wsKeyNode("batch-cont", uiBtnLoading("ws-batch-cont-"+bKey, "Continue", m.ButtonFlat, m.RolePrimary, !hasName || anyBatchBusy, hasName && busy.is("batch:op", rawName+":continue"), func() { runBatchOp("continue", "ws-batch-cont-"+bKey) })))
		}
		if canRem {
			if hasName && activeConfirmDelBatch && confirmDelBatch == rawName {
				bActLabels = append(bActLabels, "Confirm Delete", "Cancel")
				bActs = append(bActs,
					wsKeyNode("batch-remok", uiBtnLoading("ws-batch-remok-"+bKey, "Confirm Delete", m.ButtonSolid, m.RoleDanger, anyBatchBusy, busy.is("batch:op", rawName+":remove"), func() { runBatchOp("remove", "ws-batch-remok-"+bKey) })),
					wsKeyNode("batch-remno", uiBtnAutoFocus("ws-batch-remno-"+bKey, "Cancel", m.ButtonFlat, m.RoleDefault, anyBatchBusy, func() {
						if anyBatchBusy || busy.hasLive("batch:op") {
							return
						}
						wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, rawName, "ws-batch-rem-"+bKey)
						setConfirmDelBatch("", "")
					})),
				)
			} else {
				remDisabled := !hasName || anyBatchBusy || (newBatchOpen && batchStarting) || confirmDelBatchBusy
				if !remDisabled {
					mountedBatchBtns["ws-batch-rem-"+bKey] = true
				}
				bActLabels = append(bActLabels, "Delete")
				bActs = append(bActs, wsKeyNode("batch-rem", uiBtn("ws-batch-rem-"+bKey, "Delete", m.ButtonFlat, m.RoleDanger, remDisabled, func() {
					if anyBatchBusy || busy.hasLive("batch:op") || (newBatchOpen && (batchStarting || busy.hasLive("batch:start"))) {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					needBatchFocusRef.Current.Store(false)
					pendingBatchFocusRef.Current.Store("")
					batchFormInstRef.Current.Add(1)
					setNewBatchOpen(false)
					pendingConfirmFocusRef.Current.Store(nil)
					setConfirmDelBatch(rawName, "ws-batch-rem-"+bKey)
				})))
			}
		}
		batchCardsH += 5 + wsWrapChipRows(batchCardInnerW, bActLabels, L.GapInline, L.GapWrapY)
		if hasName && firstBatchBtn == "" {
			firstBatchBtn = "ws-batch-insp-" + bKey
		}
		borderCol := th.Border
		if selected {
			borderCol = th.Primary
		}
		leftItems = append(leftItems, wsKeyed("batch-"+bKey, cardBoxColored(L, th, borderCol, true,
			m.HStack(
				m.Text(bDisplay, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, cmp.Or(wsCleanLabel(bState), "Idle"), wsStateColor(th, bState)),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(prog, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			wsCardActionRow(L, bActs...),
		)))
	}

	var activeDist *batchv1.Distribution
	fallbackDistIdx := -1
	if len(dists) > 0 {
		fallbackDistIdx = 0
		if selBatch == "" {
			for i, d := range dists {
				if d.GetName() == selDist {
					fallbackDistIdx = i
					break
				}
			}
		}
	}
	selDistIdx := -1
	if selBatch == "" && fallbackDistIdx >= 0 {
		selDistIdx = fallbackDistIdx
		activeDist = dists[fallbackDistIdx]
	}

	batchMetaText := ""
	hasBatchStats := false
	emptyBatchMsg := "Select a batch to inspect row progress and stats."
	if wsOffline(p.app) && len(batches) == 0 {
		emptyBatchMsg = wsNotConnectedMsg
	} else if len(batches) == 0 {
		emptyBatchMsg = "Start a batch to inspect row progress and stats."
	}
	batchRowsEmptyMsg := wsOfflineEmpty(p.app, "No rows yet")
	var selBatchRows []*batchv1.Row
	batchDetailErr := ""
	batchDetailUnimpl := false
	if selBatch != "" && batchRows.batch == selBatch {
		selBatchRows = batchRows.rows
		batchDetailErr = batchRows.err
		batchDetailUnimpl = batchRows.unimpl
	}
	var rightItems []m.Node
	if selBatch == "" {
		if activeDist != nil {
			dName := activeDist.GetName()
			var distHdr []m.Node
			if desc := state.CleanText(activeDist.GetDescription()); desc != "" {
				distHdr = append(distHdr, m.Text(desc, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)))
			}
			originLbl := "Built-in distribution"
			if activeDist.GetOwn() {
				originLbl = "Custom profile distribution"
			}
			distHdr = append(distHdr, m.Text(originLbl, m.NewStyle().FGColor(th.FGSecondary)))
			rightItems = append(rightItems, m.VStack(distHdr...).Gap(0).Style(m.NewStyle().WPct(100)).Key("dist-hdr-"+dName))
			chances := activeDist.GetChances()
			var chanceRows []m.Node
			for idx, ch := range chances {
				chanceRows = append(chanceRows, m.HStack(
					m.Text(cmp.Or(state.CleanText(ch.GetToolsets()), "Default"), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					m.Text(fmt.Sprintf("%d%%", ch.GetPercent()), m.NewStyle().FGColor(th.Primary).Bold().NoWrapText().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("dch-%s-%d", dName, idx)))
			}
			if len(chanceRows) > 0 {
				rightItems = append(rightItems,
					m.Divider().Key("dist-div-"+dName),
					wsKeyNode("dist-weights-"+dName, editorialSection(L, microLabel(th, fmt.Sprintf("Toolset weights (%d)", len(chanceRows))), chanceRows...)),
				)
			}
			openDistBatch := func() {
				if batchStarting || busy.hasLive("batch:start") || confirmDelBatchBusy || (activeConfirmDelBatch && busy.hasLive("batch:op")) {
					return
				}
				pendingActionFocusRef.Current.Store(nil)
				pendingConfirmFocusRef.Current.Store(nil)
				setConfirmDelBatch("", "")
				needBatchFocusRef.Current.Store(false)
				pendingBatchFocusRef.Current.Store("ws-batch-dataset")
				batchFormInstRef.Current.Add(1)
				setNewBatchDist(dName)
				setNewBatchOpen(true)
				setBatchFocusSeq(batchFocusSeq + 1)
			}
			rightItems = append(rightItems, m.HStack(
				uiBtn("ws-dist-start-"+dName, "Start Batch with "+dName, m.ButtonFlat, m.RolePrimary, batchStarting || confirmDelBatchBusy, openDistBatch),
			).Key("dist-start-"+dName))
		} else {
			rightItems = append(rightItems, m.Text(emptyBatchMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-batch-right-empty"))
		}
	} else {
		if det := batchDetail; det != nil && det.GetBatch() != nil && det.GetBatch().GetOptions().GetName() == selBatch {
			opts := det.GetBatch().GetOptions()
			meta := fmt.Sprintf("Dataset: %s", cmp.Or(state.CleanText(opts.GetDataset()), "none"))
			if opts.GetDistribution() != "" {
				meta += " · Dist: " + opts.GetDistribution()
			}
			if opts.GetWorkers() > 0 {
				meta += fmt.Sprintf(" · Workers: %d", opts.GetWorkers())
			}
			batchMetaText = meta
			rightItems = append(rightItems, m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-batch-meta"))
			if st := det.GetStatistics(); st != nil {
				hasBatchStats = true
				rightItems = append(rightItems, m.Text(
					fmt.Sprintf("Turns: %d · With reasoning: %d · Duration: %.1fs",
						st.GetAssistantTurns(), st.GetWithReasoning(), st.GetDurationSeconds()),
					m.NewStyle().FGColor(th.FGSecondary).Truncate(),
				).Key("ws-batch-stats"))
			}
		}
		if len(selBatchRows) == 0 {
			rightItems = append(rightItems, wsKeyNode("ws-batch-rows-status", wsEmptyOrErr(th, batchRowsLoading, "Loading rows…", batchDetailErr, batchDetailUnimpl, batchRowsEmptyMsg)))
		} else if batchDetailErr != "" {
			rightItems = append(rightItems, wsKeyNode("ws-batch-rows-status", wsEmptyOrErr(th, false, "", batchDetailErr, batchDetailUnimpl, "")))
		}
		batchDetailW := effW
		if !narrowSplit && batchDetailW > 0 {
			batchDetailW /= 2
		}
		batchRightInnerW := 0
		if batchDetailW > 0 {
			batchRightInnerW = max(0, batchDetailW-2*L.PaneX)
		}
		compactBatchTools := batchRightInnerW > 0 && batchRightInnerW < wsCompactInnerPaneW
		for _, rw := range selBatchRows {
			summary := cmp.Or(wsOneLineSummary(rw.GetError()), wsOneLineSummary(rw.GetPrompt()), "Row")
			sumFG := th.FGSecondary
			if rw.GetError() != "" {
				sumFG = th.Error
			}
			toolsLbl := fmt.Sprintf("%d tools", rw.GetToolCalls())
			toolsW := wsBatchRowToolsW
			if compactBatchTools {
				toolsLbl = fmt.Sprintf("%dt", rw.GetToolCalls())
				toolsW = wsBatchRowToolsCompactW
			}
			rightItems = append(rightItems, m.HStack(
				m.Text(fmt.Sprintf("#%d", rw.GetIndex()), m.NewStyle().W(wsBatchRowIdxW).Fixed().FGColor(th.FGHighlight).Bold().NoWrapText()),
				wsStatusCell(th, cmp.Or(wsCleanLabel(rw.GetState()), "Idle"), wsStateColor(th, rw.GetState()), wsBatchRowStateW),
				m.Text(toolsLbl, m.NewStyle().W(toolsW).Fixed().FGColor(th.FGSecondary).NoWrapText()),
				m.Text(summary, m.NewStyle().FGColor(sumFG).Grow(1).MinW(0).Truncate()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("brow-%d", rw.GetIndex())))
		}
	}

	var batchNewBtn m.Node
	if !newBatchOpen {
		batchNewBtn = wsKeyNode("ws-batch-toggle", uiBtn("ws-batch-toggle", "+ Start Batch", m.ButtonSolid, m.RolePrimary, confirmDelBatchBusy, func() {
			if confirmDelBatchBusy || (activeConfirmDelBatch && busy.hasLive("batch:op")) {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			setConfirmDelBatch("", "")
			needBatchFocusRef.Current.Store(false)
			pendingBatchFocusRef.Current.Store("ws-batch-name")
			batchFormInstRef.Current.Add(1)
			setNewBatchOpen(true)
			setBatchFocusSeq(batchFocusSeq + 1)
		}))
	}
	headerRight := wsHeaderWithRefresh(L, th, refreshBtn("ws-batch-ref", "Refresh", func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "Batches")
			return
		}
		reloadBatches("", 0)
	}), batchNewBtn)

	batchDetailTitle := "Batch Details"
	if selBatch != "" {
		batchDetailTitle = "Batch Details: " + selBatch
	} else if activeDist != nil {
		batchDetailTitle = "Distribution: " + activeDist.GetName()
	}
	batchTopEst := 2
	if newBatchOpen {
		var distChipLabels []string
		if newBatchDist != "" {
			distChipLabels = []string{"Use Default"}
		}
		distRows := max(1, wsWrapChipRows(batchCardInnerW, distChipLabels, L.GapInline, L.GapWrapY))
		batchTopEst += 2 + 2*L.CardY + (5 + distRows) + 4*L.GapBlock
		if len(batches) > 0 || batchLoading || batchErr != "" {
			batchTopEst += L.GapBlock
		}
	}
	if len(batches) == 0 {
		if !batchLoading && batchErr != "" {
			batchTopEst += wsModalWrappedRows(batchErr, batchErrW)
		} else if batchLoading {
			batchTopEst++
		} else if !newBatchOpen {
			batchTopEst += wsModalWrappedRows(batchEmptyMsg, batchErrW)
		}
	} else {
		if batchErr != "" {
			batchTopEst += wsModalWrappedRows(batchErr, batchErrW) + L.GapBlock
		}
		batchTopEst += batchCardsH + max(0, len(batches)-1)*L.GapBlock
	}
	batchRightEst := 2
	if selBatch == "" {
		if activeDist != nil {
			if desc := state.CleanText(activeDist.GetDescription()); desc != "" {
				batchRightEst += wsModalWrappedRows(desc, batchErrW)
			}
			batchRightEst++ // originLbl
			if nChances := len(activeDist.GetChances()); nChances > 0 {
				batchRightEst += 3 + nChances + 2*L.GapBlock
			}
			batchRightEst += L.GapBlock + 1 // gap + Start button
		} else {
			batchRightEst += wsModalWrappedRows(emptyBatchMsg, batchErrW)
		}
	} else {
		rightBlocks := 0
		if batchMetaText != "" {
			batchRightEst += wsModalWrappedRows(batchMetaText, batchErrW)
			rightBlocks++
		}
		if hasBatchStats {
			batchRightEst++
			rightBlocks++
		}
		if len(selBatchRows) == 0 {
			if !batchRowsLoading && batchDetailErr != "" {
				batchRightEst += wsModalWrappedRows(batchDetailErr, batchErrW)
			} else if !batchRowsLoading {
				batchRightEst += wsModalWrappedRows(batchRowsEmptyMsg, batchErrW)
			} else {
				batchRightEst++
			}
			rightBlocks++
		} else {
			if batchDetailErr != "" {
				batchRightEst += wsModalWrappedRows(batchDetailErr, batchErrW)
				rightBlocks++
			}
			batchRightEst += len(selBatchRows)
			rightBlocks += len(selBatchRows)
		}
		batchRightEst += max(0, rightBlocks-1) * L.GapBlock
	}

	selectDist := func(distName string) bool {
		batchSelMu.Lock()
		profGen, selSeq, ok := gate.begin(0, batchSeqRef.Current)
		if !ok {
			batchSelMu.Unlock()
			return false
		}
		selBatchRef.Current.Store("")
		selDistRef.Current.Store(distName)
		batchSelMu.Unlock()
		stillCleared := func() bool {
			return gate.valid(profGen) && batchSeqRef.Current.Load() == selSeq && selBatchRef.Current.Load() == ""
		}
		wsUpdateBool(updateBatchRowsLoading, stillCleared, false)
		updateBatchRows(func(cur wsBatchRowsState) wsBatchRowsState {
			if !stillCleared() {
				return cur
			}
			return wsBatchRowsState{}
		})
		wsUpdateStr(updateSelBatch, func() bool {
			return gate.valid(profGen) && selBatchRef.Current.Load() == ""
		}, "")
		wsUpdateStr(updateSelDist, func() bool {
			return gate.valid(profGen) && selDistRef.Current.Load() == distName
		}, distName)
		return stillCleared() && selDistRef.Current.Load() == distName
	}

	buildDistList := func(distListScrolls bool, borderGap, distListW, distAvailH int, listStyle m.Style) m.Node {
		distRightPad := max(0, L.PaneX-1-borderGap)
		if distListScrolls {
			distRightPad = L.ScrollGap
		}
		distScrollbarW := 0
		if distListScrolls {
			distScrollbarW = 1
		}
		listNode := m.VirtualList(m.VirtualListProps[*batchv1.Distribution]{
			ID:         "ws-dist-list",
			Items:      dists,
			Selected:   &selDistIdx,
			ItemHeight: 2,
			ItemKey:    func(d *batchv1.Distribution) string { return d.GetName() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect: func(_ int, d *batchv1.Distribution) {
				if d == nil {
					return
				}
				selectDist(d.GetName())
			},
			OnActivate: func(_ int, d *batchv1.Distribution) {
				if d == nil {
					return
				}
				if !selectDist(d.GetName()) {
					return
				}
				if batchStarting || busy.hasLive("batch:start") || confirmDelBatchBusy || (activeConfirmDelBatch && busy.hasLive("batch:op")) {
					return
				}
				pendingActionFocusRef.Current.Store(nil)
				pendingConfirmFocusRef.Current.Store(nil)
				setConfirmDelBatch("", "")
				batchFormInstRef.Current.Add(1)
				setNewBatchDist(d.GetName())
				needBatchFocusRef.Current.Store(false)
				pendingBatchFocusRef.Current.Store("ws-batch-dataset")
				setNewBatchOpen(true)
				setBatchFocusSeq(batchFocusSeq + 1)
			},
			RenderItem: func(d *batchv1.Distribution, idx int, selected, focused bool) m.Node {
				dName := d.GetName()
				var chParts []string
				for _, ch := range d.GetChances() {
					chParts = append(chParts, fmt.Sprintf("%s %d%%", ch.GetToolsets(), ch.GetPercent()))
				}
				chAvailW := 0
				if distListW > 0 {
					chAvailW = distListW - distScrollbarW - max(0, L.PaneX-2) - distRightPad - 1 - 2 - len([]rune(dName)) - L.GapInline
				}
				chSummary := wsFitTokenSummary(chParts, chAvailW)
				var rowBG m.Color
				var rail m.Node
				nameSt := m.NewStyle().FGColor(th.FG).Bold().NoWrapText().Fixed()
				chSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).NoWrapText().Truncate()
				descSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()
				if (selected || (selDistIdx < 0 && idx == fallbackDistIdx)) && focused {
					rowBG = th.FGHighlightBG
					railSt := m.NewStyle().W(2).H(1).Fixed().FGColor(th.Primary).BGColor(rowBG)
					rail = m.VStack(
						m.Text("▎ ", railSt),
						m.Text("▎ ", railSt),
					).Gap(0).Style(m.NewStyle().W(2).H(2).Fixed().BGColor(rowBG))
					nameSt = nameSt.FGColor(th.FGHighlightStrong).BGColor(rowBG)
					chSt = chSt.FGColor(th.FGHighlight).BGColor(rowBG)
					descSt = descSt.FGColor(th.FG).BGColor(rowBG)
				} else if selected {
					rowBG = unfocusedSelBG(th)
					railSt := m.NewStyle().W(2).H(1).Fixed().FGColor(th.FGSecondary).BGColor(rowBG)
					rail = m.VStack(
						m.Text("▎ ", railSt),
						m.Text("▎ ", railSt),
					).Gap(0).Style(m.NewStyle().W(2).H(2).Fixed().BGColor(rowBG))
					nameSt = nameSt.FGColor(th.FGHighlight).BGColor(rowBG)
					chSt = chSt.FGColor(th.FGSecondaryHover).BGColor(rowBG)
					descSt = descSt.FGColor(th.FGSecondaryHover).BGColor(rowBG)
				} else {
					rail = m.Box(m.Props{Style: m.NewStyle().W(2).H(2).Fixed()})
				}
				innerSt := m.NewStyle().WPct(100).H(2).Fixed().Row().PadTRBL(0, 1, 0, 0)
				colSt := m.NewStyle().Grow(1).MinW(0).H(2).Col()
				line1St := m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)
				line2BoxSt := m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).Clip()
				if rowBG.IsSet() {
					innerSt = innerSt.BGColor(rowBG)
					colSt = colSt.BGColor(rowBG)
					line1St = line1St.BGColor(rowBG)
					line2BoxSt = line2BoxSt.BGColor(rowBG)
				}
				return m.Box(m.Props{
					Style: m.NewStyle().WPct(100).H(2).Fixed().PadTRBL(0, distRightPad, 0, max(0, L.PaneX-2)),
				}, m.Box(m.Props{
					Style: innerSt,
				}, rail, m.VStack(
					m.HStack(
						m.Text(dName, nameSt),
						m.Text(chSummary, chSt),
					).Gap(L.GapInline).Style(line1St),
					m.Box(m.Props{Style: line2BoxSt}, m.Text(wsOneLineSummary(d.GetDescription()), descSt)),
				).Gap(0).Style(colSt)))
			},
		}).Key(fmt.Sprintf("dist-vl-%d", distListResetGen))
		return m.Box(m.Props{
			Style: listStyle.Col(),
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if selDistIdx < 0 && fallbackDistIdx >= 0 && len(dists) > 0 && ev.Mod == m.ModNone {
					last := len(dists) - 1
					page := max(1, distAvailH/2)
					target := -1
					switch {
					case ev.Key == m.KeyEnter:
						target = min(last, fallbackDistIdx)
					case ev.Key == m.KeyDown || (ev.Key == m.KeyRune && ev.Rune == 'j'):
						target = min(last, fallbackDistIdx+1)
					case ev.Key == m.KeyUp || (ev.Key == m.KeyRune && ev.Rune == 'k'):
						target = max(0, fallbackDistIdx-1)
					case ev.Key == m.KeyPageDown:
						target = min(last, fallbackDistIdx+page)
					case ev.Key == m.KeyPageUp:
						target = max(0, fallbackDistIdx-page)
					case ev.Key == m.KeyHome:
						target = 0
					case ev.Key == m.KeyEnd:
						target = last
					}
					if target >= 0 && target < len(dists) {
						ev.StopPropagation()
						ev.PreventDefault()
						if d := dists[target]; d != nil {
							if selectDist(d.GetName()) && ev.Key == m.KeyEnter && newBatchOpen && !batchStarting && !busy.hasLive("batch:start") {
								setNewBatchDist(d.GetName())
								pendingBatchFocusRef.Current.Store("ws-batch-dataset")
								setBatchFocusSeq(batchFocusSeq + 1)
							}
						}
					}
				}
			},
		}, listNode)
	}

	distCue := "Enter Start"
	if newBatchOpen {
		distCue = "Enter Pick"
	} else if selBatch != "" {
		distCue = "Enter/↑↓ Select"
	}

	var batchLeftScrolls, batchAllScrolls, batchRightScrolls bool
	var body m.Node
	if narrowSplit {
		showNarrowDists := len(dists) > 0 && !newBatchOpen
		narrowDistH := 0
		if showNarrowDists {
			maxDistH := 10
			if win.H > 0 && win.H <= 25 {
				maxDistH = 4
			} else if win.H > 0 && win.H <= 30 {
				maxDistH = 6
			}
			narrowDistH = min(len(dists)*2, maxDistH)
		}
		topChrome := 7
		if showNarrowDists {
			topChrome += 3 + narrowDistH
		}
		batchAllScrolls = wsWillScroll(win.H, topChrome, batchTopEst+batchRightEst+2+L.GapBlock)
		narrowRightPad := wsScrollRightPad(L, batchAllScrolls, 0)
		detailBlock := append([]m.Node{wsKeyNode("ws-batch-detail-hdr", sectionHeading(th, batchDetailTitle, ""))}, rightItems...)
		stackBlocks := []m.Node{
			m.VStack(leftItems...).Gap(L.GapBlock).Style(
				m.NewStyle().WPct(100).PadTRBL(1, narrowRightPad, 1, L.PaneX),
			),
			m.Divider(),
			m.VStack(detailBlock...).Gap(L.GapBlock).Style(
				m.NewStyle().WPct(100).PadTRBL(1, narrowRightPad, 1, L.PaneX),
			),
		}
		narrowScroll := m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-batch-scroll", batchAllScrolls), Focusable: batchAllScrolls,
			HandleRef: batchNarrowScrollRef,
			Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(stackBlocks...).Gap(0).Style(m.NewStyle().WPct(100)))
		narrowScrollBottomPad := 1
		if showNarrowDists {
			narrowScrollBottomPad = 0
		}
		narrowScrollWrap := m.Box(m.Props{
			Key:   "ws-batch-narrow-scroll-wrap",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col().PadTRBL(0, 0, narrowScrollBottomPad, 0),
		}, narrowScroll)
		paneChildren := []m.Node{
			wsKeyNode("ws-batch-narrow-hdr", paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Batches", len(batches))), headerRight)),
			narrowScrollWrap,
		}
		if showNarrowDists {
			narrowDistScrolls := len(dists)*2 > narrowDistH
			narrowDistHdrRightPad := L.PaneX
			if narrowDistScrolls {
				narrowDistHdrRightPad = L.ScrollGap + 2
			}
			paneChildren = append(paneChildren,
				m.Divider().Key("ws-batch-narrow-dist-div-top"),
				m.Box(m.Props{
					Key:   "ws-batch-narrow-dist-hdr",
					Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, narrowDistHdrRightPad, 0, L.PaneX),
				}, wsMicroHeaderRow(L, th, fmt.Sprintf("Distributions (%d)", len(dists)),
					m.Text(distCue, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				)),
				m.Divider().Key("ws-batch-narrow-dist-div-bot"),
				m.Box(m.Props{
					Key:   "ws-batch-narrow-dist-list",
					Style: m.NewStyle().WPct(100).H(narrowDistH+1).Fixed().Col().PadTRBL(0, 0, 1, 0),
				}, buildDistList(narrowDistScrolls, 0, effW, narrowDistH, m.NewStyle().WPct(100).HPct(100))),
			)
		}
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()}, paneChildren...)
	} else {
		batchRightScrolls = wsWillScroll(win.H, 7, batchRightEst)
		leftPaneChildren := []m.Node{
			wsKeyNode("ws-batch-wide-hdr", paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Batches", len(batches))), headerRight)),
		}
		if len(dists) == 0 {
			batchLeftScrolls = wsWillScroll(win.H, 7, batchTopEst)
			leftPaneChildren = append(leftPaneChildren, wsKeyNode("ws-batch-wide-only-scroll", wsScrollWrapPad(1, 1, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-batch-left", batchLeftScrolls), Focusable: batchLeftScrolls,
				HandleRef: batchLeftScrollRef,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsPaneWrapScroll(L, batchLeftScrolls, 1, leftItems...)))))
		} else {
			paneBodyH := 20
			if win.H > 0 {
				paneBodyH = max(8, win.H-6)
			}
			wideDistW := 0
			if effW > 0 {
				wideDistW = max(0, effW/2-2)
			}
			topUsedH := 3
			if !newBatchOpen && len(batches) == 0 {
				errW := 60
				if wideDistW > 0 {
					errW = max(16, wideDistW-2*L.PaneX)
				}
				if batchErr != "" && !batchLoading {
					topUsedH = 2 + wsModalWrappedRows(batchErr, errW)
				} else if !batchLoading {
					topUsedH = 2 + wsModalWrappedRows(batchEmptyMsg, errW)
				}
				leftPaneChildren = append(leftPaneChildren, m.VStack(leftItems...).Gap(L.GapBlock).Style(
					m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 1, L.PaneX),
				).Key("ws-batch-wide-empty"))
			} else {
				maxTopH := min(max(6, paneBodyH/2), max(2, paneBodyH-6))
				if newBatchOpen {
					maxTopH = max(2, paneBodyH-6)
				}
				topBoxH := min(batchTopEst, maxTopH)
				topUsedH = topBoxH
				batchLeftScrolls = batchTopEst > topBoxH
				leftPaneChildren = append(leftPaneChildren, m.Box(m.Props{
					Key:   "ws-batch-wide-scroll",
					Style: m.NewStyle().WPct(100).H(topBoxH).Fixed().Col().PadTRBL(0, 1, 0, 0),
				}, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-batch-left", batchLeftScrolls), Focusable: batchLeftScrolls,
					HandleRef: batchLeftScrollRef,
					Style:     m.NewStyle().WPct(100).HPct(100),
				}, wsPaneWrapScroll(L, batchLeftScrolls, 1, leftItems...))))
			}
			distAvailH := max(2, paneBodyH-topUsedH-4)
			distListScrolls := len(dists)*2 > distAvailH
			distHdrRightPad := L.PaneX
			if distListScrolls {
				distHdrRightPad = L.ScrollGap + 2 + 1
			}
			leftPaneChildren = append(leftPaneChildren,
				m.Divider().Key("ws-batch-wide-dist-div-top"),
				m.Box(m.Props{
					Key:   "ws-batch-wide-dist-hdr",
					Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, distHdrRightPad, 0, L.PaneX),
				}, wsMicroHeaderRow(L, th, fmt.Sprintf("Distributions (%d)", len(dists)),
					m.Text(distCue, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				)),
				m.Divider().Key("ws-batch-wide-dist-div-bot"),
				wsKeyNode("ws-batch-wide-dist-list", wsScrollWrapPad(1, 1, buildDistList(distListScrolls, 1, wideDistW, distAvailH, m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0))))),
			)
		}
		body = m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
				leftPaneChildren...,
			),
			m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, batchDetailTitle), nil),
				wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-batch-right", batchRightScrolls), Focusable: batchRightScrolls,
					HandleRef: batchRightScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, batchRightScrolls, 0, rightItems...))),
			),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	batchLeftScrollsRef.Current = batchLeftScrolls
	batchScrollsRef.Current = batchAllScrolls
	firstBatchBtnRef.Current.Store(firstBatchBtn)
	useWsScrollFocusRescue(c, focusEpoch, "ws-batch-scroll", narrowSplit && batchAllScrolls, uiModalOpen, batchPrimaryFocus)
	useWsScrollFocusRescue(c, focusEpoch, "ws-batch-left", !narrowSplit && batchLeftScrolls, uiModalOpen, batchPrimaryFocus)
	useWsScrollFocusRescue(c, focusEpoch, "ws-batch-right", !narrowSplit && batchRightScrolls, uiModalOpen, func() string {
		if !narrowSplit && selBatch == "" && activeDist != nil && !(batchStarting || confirmDelBatchBusy) {
			return "ws-dist-start-" + activeDist.GetName()
		}
		return batchPrimaryFocus()
	})

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if batchLoading || (p.app.Client() != nil && batchResp == nil && batchErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(batchPrimaryFocus())
		}
		return nil
	}, p.focusSeq, batchLoading, batchResp, batchErr, narrowSplit, batchLeftScrolls, batchAllScrolls, firstBatchBtn, hasBatchDists, newBatchOpen, uiModalOpen)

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
		case "batch":
			if pf.waitSeq > 0 {
				if batchDone.ok < pf.waitSeq {
					if batchDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if batchesDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if batchLoading {
				return nil
			}
		case "batch_settle":
			if pf.waitSeq > 0 {
				if (batchDone.ok < pf.waitSeq && batchDone.err < pf.waitSeq) || batchesDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if batchLoading {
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
		if target == "__batch_scroll__" {
			target = batchPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, batchLoading, batchResp, narrowSplit, batchLeftScrolls, batchAllScrolls, firstBatchBtn, hasBatchDists, newBatchOpen, busy.tick, batchDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		pf := pendingConfirmFocusRef.Current.Load()
		if pf == nil || pf.focusID == "" || activeConfirmDelBatch {
			return nil
		}
		if !pendingConfirmFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		target := pf.focusID
		if target == "__batch_scroll__" || !mountedBatchBtns[target] {
			target = batchPrimaryFocus()
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, confirmDelBatch, activeConfirmDelBatch, confirmDelBatchBusy, narrowSplit, hasBatches, hasBatchDists, newBatchOpen, batchLeftScrolls, batchAllScrolls, firstBatchBtn, busy.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
			if ev != nil && ev.Target != nil {
				id := ev.Target.ID()
				setDistStartFocused(id == "ws-dist-list" || strings.HasPrefix(id, "ws-dist-start-"))
				distListFocusedRef.Current.Store(id == "ws-dist-list")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				setDistStartFocused(false)
				distListFocusedRef.Current.Store(false)
			}
		},
	}, body)
})

// =============================================================================
// Automation: Kanban
// =============================================================================

var wsKanbanComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	uiModalStacked := m.UseStoreSelect(c, activeModalStore, func(n int32) bool { return n > 1 })
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	kbDone, updateKbDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	modalFocusEpoch := useWsFocusEpoch(c)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen
	onKanbanStateRef := m.UseRef(c, p.onKanbanState)
	onKanbanStateRef.Current = p.onKanbanState

	boardsResp, updateBoardsResp := m.UseUpdater(c, (*kanbanv1.BoardsResponse)(nil))
	setBoardsResp := func(v *kanbanv1.BoardsResponse) {
		updateBoardsResp(func(*kanbanv1.BoardsResponse) *kanbanv1.BoardsResponse { return v })
	}
	kanbanLoadingState, updateKanbanLoading := m.UseUpdater(c, wsBoolState{})
	kanbanLoading := kanbanLoadingState.val
	setKanbanLoading := func(v bool) { wsUpdateBool(updateKanbanLoading, nil, v) }
	kanbanErrState, updateKanbanErr := m.UseUpdater(c, wsErrState{})
	kanbanErr, kanbanUnimpl := kanbanErrState.err, kanbanErrState.unimpl
	kanbanBoardsSeqRef := m.UseRef(c, &atomic.Uint64{})
	kanbanBoardsLoadedSeqRef := m.UseRef(c, &atomic.Uint64{})
	kanbanDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	kbUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	kbRollbackResyncState, updateKbRollbackResync := m.UseUpdater(c, wsBoolState{})
	kbRollbackResync := kbRollbackResyncState.val
	kbTasksRollbackResyncState, updateKbTasksRollbackResync := m.UseUpdater(c, wsBoolState{})
	kbTasksRollbackResync := kbTasksRollbackResyncState.val
	kbModalRollbackResyncState, updateKbModalRollbackResync := m.UseUpdater(c, wsBoolState{})
	kbModalRollbackResync := kbModalRollbackResyncState.val
	kbModalLoadedState, updateKbModalLoaded := m.UseUpdater(c, wsBoolState{})
	kbModalLoaded := kbModalLoadedState.val
	type wsKbModalInit struct {
		title    string
		prio     string
		body     string
		assignee string
	}
	kbModalInitRef := m.UseRef(c, wsKbModalInit{})
	selBoardState, updateSelBoard := m.UseUpdater(c, wsStrState{})
	selBoard := selBoardState.val
	setSelBoard := func(v string) { wsUpdateStr(updateSelBoard, nil, v) }
	selBoardRef := m.UseRef(c, &wsAtomicString{})
	boardSelMu := m.UseRef(c, &sync.Mutex{}).Current
	boardSwitchSeqRef := m.UseRef(c, &atomic.Uint64{})
	tasksState, updateTasksResp := m.UseUpdater(c, wsKanbanTasksState{})
	setTasksResp := func(v wsKanbanTasksState) {
		updateTasksResp(func(wsKanbanTasksState) wsKanbanTasksState { return v })
	}
	tasksLoadingState, updateTasksLoading := m.UseUpdater(c, wsBoolState{})
	tasksLoading := tasksLoadingState.val
	setTasksLoading := func(v bool) { wsUpdateBool(updateTasksLoading, nil, v) }
	selTaskIdxState, updateSelTaskIdx := m.UseUpdater(c, wsIntState{})
	selTaskIdx := selTaskIdxState.val
	setSelTaskIdx := func(v int) { wsUpdateInt(updateSelTaskIdx, nil, v) }
	selTaskIDRef := m.UseRef(c, &wsAtomicString{})
	kbStatusFilterState, updateKbStatusFilter := m.UseUpdater(c, wsStrState{})
	kbStatusFilter := kbStatusFilterState.val
	setKbStatusFilter := func(v string) { wsUpdateStr(updateKbStatusFilter, nil, v) }
	kbStatusFilterRef := m.UseRef(c, &wsAtomicString{})
	kanbanSeqRef := m.UseRef(c, &atomic.Uint64{})
	kbShowArchivedState, updateKbShowArchived := m.UseUpdater(c, wsBoolState{})
	kbShowArchived := kbShowArchivedState.val
	setKbShowArchived := func(v bool) { wsUpdateBool(updateKbShowArchived, nil, v) }
	kbShowArchivedRef := m.UseRef(c, &atomic.Bool{})
	kbLoadedArchivedRef := m.UseRef(c, &atomic.Bool{})
	type kbReasonPromptState struct {
		inst       uint64
		board      string
		taskID     string
		verb       string
		label      string
		text       string
		req        bool
		asks       bool
		needsUntil bool
		until      string
	}
	kbReason, updateKbReason := m.UseUpdater(c, kbReasonPromptState{})
	kbReasonInstRef := m.UseRef(c, &atomic.Uint64{})
	kbReasonTaskID := kbReason.taskID
	kbReasonVerb := kbReason.verb
	kbReasonLabel := kbReason.label
	kbReasonText := kbReason.text
	kbReasonReq := kbReason.req
	kbReasonAsks := kbReason.asks
	kbReasonNeedsUntil := kbReason.needsUntil
	kbReasonUntil := kbReason.until
	setKbReasonText := func(v string) {
		updateKbReason(func(cur kbReasonPromptState) kbReasonPromptState {
			if cur.taskID == "" && cur.verb == "" {
				return cur
			}
			cur.text = v
			return cur
		})
	}
	setKbReasonUntil := func(v string) {
		updateKbReason(func(cur kbReasonPromptState) kbReasonPromptState {
			if cur.taskID == "" && cur.verb == "" {
				return cur
			}
			cur.until = v
			return cur
		})
	}
	type kbConfirmDelState struct {
		board    string
		target   string
		returnID string
	}
	kbConfirmDelTaskState, updateKbConfirmDelTask := m.UseUpdater(c, kbConfirmDelState{})
	kbConfirmDelTask := kbConfirmDelTaskState.target
	setKbConfirmDelTask := func(target, returnID string) {
		board := ""
		if target != "" {
			board = selBoard
		}
		updateKbConfirmDelTask(func(kbConfirmDelState) kbConfirmDelState {
			return kbConfirmDelState{board: board, target: target, returnID: returnID}
		})
	}
	type wsNewTaskFormState struct {
		open   bool
		title  string
		prio   string
		saving bool
	}
	newTaskForm, updateNewTaskForm := m.UseUpdater(c, wsNewTaskFormState{prio: "0"})
	newTaskOpen := newTaskForm.open
	newTaskTitle := newTaskForm.title
	newTaskPrio := newTaskForm.prio
	newTaskSaving := newTaskForm.saving
	setNewTaskOpen := func(v bool) {
		updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState { cur.open = v; return cur })
	}
	setNewTaskTitle := func(v string) {
		updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState { cur.title = v; return cur })
	}
	setNewTaskPrio := func(v string) {
		updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState { cur.prio = v; return cur })
	}
	setNewTaskSaving := func(v bool) {
		updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState { cur.saving = v; return cur })
	}
	kbNewFormInstRef := m.UseRef(c, &atomic.Uint64{})
	kbCreateSaveSeqRef := m.UseRef(c, &atomic.Uint64{})
	kbListFocused, setKbListFocused := m.UseState(c, false)
	lastProfileRef := m.UseRef(c, p.profile)

	kbModalOpen, setKbModalOpen := m.UseState(c, false)
	kbModalTaskID, setKbModalTaskID := m.UseState(c, "")
	kbModalBoard, setKbModalBoard := m.UseState(c, "")
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	kbModScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, kbModScrollRef, kbModalTaskID, p.profile, profileSwitchSeq)
	kbListResetGen := useWsListResetGen(c, p.profile, profileSwitchSeq, selBoard, kbStatusFilter, kbShowArchived)
	kbModalLoadingState, updateKbModalLoading := m.UseUpdater(c, wsBoolState{})
	kbModalLoading := kbModalLoadingState.val
	setKbModalLoading := func(v bool) { wsUpdateBool(updateKbModalLoading, nil, v) }
	kbModalResp, updateKbModalResp := m.UseUpdater(c, (*kanbanv1.TaskResponse)(nil))
	setKbModalResp := func(v *kanbanv1.TaskResponse) {
		updateKbModalResp(func(*kanbanv1.TaskResponse) *kanbanv1.TaskResponse { return v })
	}
	kbModalErrState, updateKbModalErr := m.UseUpdater(c, wsErrState{})
	kbModalErr := kbModalErrState.err
	setKbModalErr := func(v string) { wsUpdateErr(updateKbModalErr, nil, v, false) }
	kbEditTitleState, updateKbEditTitle := m.UseUpdater(c, wsStrState{})
	kbEditPrioState, updateKbEditPrio := m.UseUpdater(c, wsStrState{val: "0"})
	kbEditBodyState, updateKbEditBody := m.UseUpdater(c, wsStrState{})
	kbEditBodyFocused, setKbEditBodyFocused := m.UseState(c, false)
	kbEditAssigneeState, updateKbEditAssignee := m.UseUpdater(c, wsStrState{})
	kbEditTitle := kbEditTitleState.val
	kbEditPrio := kbEditPrioState.val
	kbEditBody := kbEditBodyState.val
	kbEditAssignee := kbEditAssigneeState.val
	setKbEditTitle := func(v string) { wsUpdateStr(updateKbEditTitle, nil, v) }
	setKbEditPrio := func(v string) { wsUpdateStr(updateKbEditPrio, nil, v) }
	setKbEditBody := func(v string) { wsUpdateStr(updateKbEditBody, nil, v) }
	setKbEditAssignee := func(v string) { wsUpdateStr(updateKbEditAssignee, nil, v) }
	kbCommentText, updateKbCommentText := m.UseUpdater(c, "")
	setKbCommentText := func(v string) { updateKbCommentText(func(string) string { return v }) }
	type kbModalFocusReq struct {
		seq   uint64
		gen   uint64
		epoch uint64
		id    string
	}
	kbModalSeqRef := m.UseRef(c, &atomic.Uint64{})
	kbModalLoadSeqRef := m.UseRef(c, &atomic.Int64{})
	pendingKbModalFocusRef := m.UseRef(c, &atomic.Pointer[kbModalFocusReq]{})
	kbModalFocusTick, updateKbModalFocusTick := m.UseUpdater(c, uint64(0))
	setPendingKbModalFocus := func(seq, gen, reqEpoch uint64, id string) {
		pendingKbModalFocusRef.Current.Store(&kbModalFocusReq{seq: seq, gen: gen, epoch: reqEpoch, id: id})
		updateKbModalFocusTick(func(t uint64) uint64 { return t + 1 })
	}

	needKbListFocusRef := m.UseRef(c, &atomic.Bool{})
	needKbModalCloseFocusRef := m.UseRef(c, &atomic.Bool{})
	needKbCreatedFocusRef := m.UseRef(c, &atomic.Bool{})
	kbCreatedWaitSeqRef := m.UseRef(c, &atomic.Uint64{})
	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	clearKbTaskPromptsIf := func(valid func() bool) {
		if valid != nil && !valid() {
			return
		}
		kbReasonInstRef.Current.Add(1)
		pendingConfirmFocusRef.Current.Store(nil)
		updateKbReason(func(cur kbReasonPromptState) kbReasonPromptState {
			if valid != nil && !valid() {
				return cur
			}
			return kbReasonPromptState{}
		})
		updateKbConfirmDelTask(func(cur kbConfirmDelState) kbConfirmDelState {
			if valid != nil && !valid() {
				return cur
			}
			return kbConfirmDelState{}
		})
	}
	clearKbTaskPrompts := func() {
		clearKbTaskPromptsIf(nil)
	}

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingKbModalFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if !kbModalOpen || kbModalSeqRef.Current.Load() != pf.seq || !gate.valid(pf.gen) {
			pendingKbModalFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.epoch != 0 && !modalFocusEpoch.canFocus(pf.epoch) {
			pendingKbModalFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if uiModalStacked || uiModalCount() > 1 {
			return nil
		}
		if !pendingKbModalFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus != nil {
			modalFocusEpoch.allowTarget(pf.id)
			appHandle.SetFocus(pf.id)
		}
		return nil
	}, kbModalOpen, uiModalStacked, kbModalFocusTick)

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			kbUnlocks.clear()
			modalFocusEpoch.onBlurCapture(nil)
			pendingKbModalFocusRef.Current.Store(nil)
			kanbanBoardsSeqRef.Current.Add(1)
			boardSelMu.Lock()
			if selBoardRef.Current.Swap("") != "" {
				boardSwitchSeqRef.Current.Add(1)
			}
			kbStatusFilterRef.Current.Store("")
			kanbanSeqRef.Current.Add(1)
			boardSelMu.Unlock()
			kbNewFormInstRef.Current.Add(1)
			kbReasonInstRef.Current.Add(1)
			kbCreateSaveSeqRef.Current.Add(1)
			kbModalSeqRef.Current.Add(1)
			kbModalLoadSeqRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
			if onKanbanStateRef.Current != nil {
				onKanbanStateRef.Current(false, false)
			}
		}
	}, m.OnMount)

	loadKanbanTasksWithSeq := func(board string, includeArchived bool, parentBoardSeq, profGen, seq uint64, revertArchived *bool) {
		stillCurrent := func() bool {
			return kanbanSeqRef.Current.Load() == seq && gate.valid(profGen) && (board == "" || selBoardRef.Current.Load() == board)
		}
		cli := p.app.Client()
		if cli == nil || board == "" {
			effBoardSeq := parentBoardSeq
			if effBoardSeq == 0 {
				if cur := kanbanBoardsSeqRef.Current.Load(); cur > 0 && kanbanBoardsLoadedSeqRef.Current.Load() == cur {
					effBoardSeq = cur
				}
			}
			if stillCurrent() && effBoardSeq > 0 && kanbanBoardsSeqRef.Current.Load() == effBoardSeq {
				kbUnlocks.runUpTo(effBoardSeq)
				wsStoreMaxU64(kanbanDoneSeqRef.Current, effBoardSeq)
				if cli == nil {
					wsClearPendingFocusWait(pendingActionFocusRef.Current, "kanban", effBoardSeq, false)
					updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
						if !stillCurrent() {
							return d
						}
						d.err = max(d.err, effBoardSeq)
						d.tick++
						return d
					})
				} else {
					updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
						if !stillCurrent() {
							return d
						}
						d.ok = max(d.ok, effBoardSeq)
						d.tick++
						return d
					})
				}
			}
			if cli == nil {
				var rev bool
				reverted := false
				boardSelMu.Lock()
				if stillCurrent() {
					rev = kbLoadedArchivedRef.Current.Load()
					if kbShowArchivedRef.Current.Load() != rev || includeArchived != rev || revertArchived != nil {
						kbShowArchivedRef.Current.Store(rev)
						reverted = true
					}
				}
				boardSelMu.Unlock()
				if reverted {
					wsUpdateBool(updateKbShowArchived, func() bool {
						return gate.valid(profGen) && kbShowArchivedRef.Current.Load() == rev
					}, rev)
				}
			}
			updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
				if !stillCurrent() {
					return cur
				}
				if board == "" {
					return wsKanbanTasksState{}
				}
				if cur.board != board {
					return wsKanbanTasksState{board: board}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			wsUpdateBool(updateTasksLoading, stillCurrent, false)
			wsUpdateBool(updateKbTasksRollbackResync, stillCurrent, false)
			return
		}
		finishParentBoard := func() {
			if gate.valid(profGen) && parentBoardSeq > 0 && kanbanBoardsSeqRef.Current.Load() == parentBoardSeq {
				kbUnlocks.runUpTo(parentBoardSeq)
				wsStoreMaxU64(kanbanDoneSeqRef.Current, parentBoardSeq)
				updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
					if parentBoardSeq > d.ok {
						d.ok = parentBoardSeq
					}
					d.tick++
					return d
				})
			}
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if stillCurrent() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				effBoardSeq := parentBoardSeq
				if effBoardSeq == 0 {
					if cur := kanbanBoardsSeqRef.Current.Load(); cur > 0 && kanbanBoardsLoadedSeqRef.Current.Load() == cur {
						effBoardSeq = cur
					}
				}
				if effBoardSeq > 0 && kanbanBoardsSeqRef.Current.Load() == effBoardSeq {
					kbUnlocks.runUpTo(effBoardSeq)
				}
				wsUpdateBool(updateTasksLoading, stillCurrent, false)
				wsUpdateBool(updateKbTasksRollbackResync, stillCurrent, true)
			}
			return
		}
		stillCurrentStable := func() bool {
			return stillCurrent() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateTasksLoading, stillCurrent, true)
		if stillCurrent() {
			updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
				if !stillCurrentStable() {
					return cur
				}
				if cur.board != board {
					return wsKanbanTasksState{board: board}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if kanbanSeqRef.Current.Load() == seq && gate.valid(profGen) {
					effBoardSeq := parentBoardSeq
					if effBoardSeq == 0 {
						if cur := kanbanBoardsSeqRef.Current.Load(); cur > 0 && kanbanBoardsLoadedSeqRef.Current.Load() == cur {
							effBoardSeq = cur
						}
					}
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if effBoardSeq > 0 && kanbanBoardsSeqRef.Current.Load() == effBoardSeq && (loadOK || loadFailed || (abortedForSwitch && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq))) {
						kbUnlocks.runUpTo(effBoardSeq)
					}
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateTasksLoading, stillCurrent, false)
					}
					if effBoardSeq > 0 && kanbanBoardsSeqRef.Current.Load() == effBoardSeq && !abortedForSwitch {
						if loadOK {
							wsStoreMaxU64(kanbanDoneSeqRef.Current, effBoardSeq)
							updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
								if !stillCurrentStable() {
									return d
								}
								if effBoardSeq > d.ok {
									d.ok = effBoardSeq
								}
								d.tick++
								return d
							})
						} else if loadFailed {
							wsStoreMaxU64(kanbanDoneSeqRef.Current, effBoardSeq)
							wsClearPendingFocusWait(pendingActionFocusRef.Current, "kanban", effBoardSeq, false)
							updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
								if !stillCurrentStable() {
									return d
								}
								if effBoardSeq > d.err {
									d.err = effBoardSeq
								}
								d.tick++
								return d
							})
						}
					}
					wsSetRollbackResync(updateKbTasksRollbackResync, stillCurrent, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !stillCurrent() {
				if selBoardRef.Current.Load() != board && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					finishParentBoard()
				}
				return
			}
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Tasks(ctx, &kanbanv1.TasksRequest{
				Profile:  reqProfile,
				Board:    board,
				Archived: includeArchived,
			})
			if !stillCurrent() {
				if selBoardRef.Current.Load() != board && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					finishParentBoard()
				}
				return
			}
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
					if !stillCurrentStable() {
						return cur
					}
					var prevResp *kanbanv1.TasksResponse
					if cur.board == board {
						prevResp = cur.resp
					}
					return wsKanbanTasksState{
						board:  board,
						resp:   prevResp,
						err:    msg,
						unimpl: unimpl,
					}
				})
				var rev bool
				reverted := false
				syncArchived := false
				boardSelMu.Lock()
				if stillCurrentStable() {
					rev = kbLoadedArchivedRef.Current.Load()
					syncArchived = true
					if kbShowArchivedRef.Current.Load() != rev || includeArchived != rev || revertArchived != nil {
						kbShowArchivedRef.Current.Store(rev)
						reverted = true
					}
				}
				boardSelMu.Unlock()
				if reverted {
					wsUpdateBool(updateKbShowArchived, func() bool {
						return gate.valid(profGen) && kbShowArchivedRef.Current.Load() == rev && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					}, rev)
				} else if syncArchived {
					updateKbShowArchived(func(cur wsBoolState) wsBoolState {
						if cur.val == rev || !gate.valid(profGen) || kbShowArchivedRef.Current.Load() != rev || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: rev}
					})
				}
				if !stillCurrent() {
					if selBoardRef.Current.Load() != board && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						finishParentBoard()
					}
					return
				}
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					return
				}
				p.app.Notify("error", "Kanban", msg)
				loadFailed = true
				return
			}
			boardSelMu.Lock()
			if !stillCurrentStable() {
				selChanged := selBoardRef.Current.Load() != board && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				boardSelMu.Unlock()
				if selChanged {
					finishParentBoard()
				}
				return
			}
			kbLoadedArchivedRef.Current.Store(includeArchived)
			boardSelMu.Unlock()
			wsUpdateBool(updateKbShowArchived, func() bool {
				return gate.valid(profGen) && kbShowArchivedRef.Current.Load() == includeArchived && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
			}, includeArchived)
			nextResp := resp
			updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
				if !stillCurrentStable() {
					return cur
				}
				return wsKanbanTasksState{board: board, resp: nextResp}
			})
			statusFlt := kbStatusFilterRef.Current.Load()
			clearedArchivedFilter := false
			if !includeArchived && strings.EqualFold(statusFlt, "archived") {
				prevFlt := statusFlt
				statusFlt = ""
				clearedArchivedFilter = true
				if stillCurrentStable() {
					if kbStatusFilterRef.Current.CompareAndSwap(prevFlt, "") {
						wsUpdateStr(updateKbStatusFilter, func() bool {
							return gate.valid(profGen) && selBoardRef.Current.Load() == board && kbStatusFilterRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
						}, "")
					}
				}
			} else if statusFlt == "" {
				updateKbStatusFilter(func(cur wsStrState) wsStrState {
					if cur.val == "" || !gate.valid(profGen) || selBoardRef.Current.Load() != board || kbStatusFilterRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
				})
			}
			wantID := selTaskIDRef.Current.Load()
			restoredIdx := 0
			visIdx := 0
			firstVisID := ""
			resolvedID := ""
			foundWant := false
			for _, rw := range resp.GetTasks() {
				if statusFlt != "" && !strings.EqualFold(rw.GetStatus(), statusFlt) {
					continue
				}
				if visIdx == 0 {
					firstVisID = rw.GetId()
				}
				if !clearedArchivedFilter && wantID != "" && rw.GetId() == wantID {
					restoredIdx = visIdx
					resolvedID = rw.GetId()
					foundWant = true
					break
				}
				visIdx++
			}
			if !foundWant {
				resolvedID = firstVisID
			}
			if stillCurrentStable() {
				selTaskIDRef.Current.CompareAndSwap(wantID, resolvedID)
			}
			nextIdx := restoredIdx
			wsUpdateInt(updateSelTaskIdx, stillCurrentStable, nextIdx)
			if !stillCurrent() {
				if selBoardRef.Current.Load() != board && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					finishParentBoard()
				}
				return
			}
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				return
			}
			loadOK = true
		}()
	}

	loadKanbanTasksFor := func(board string, parentBoardSeq, expectedGen uint64, revertArchived *bool) {
		boardSelMu.Lock()
		if board != "" && selBoardRef.Current.Load() != board {
			curGen, mounted := gate.current()
			boardSelMu.Unlock()
			if mounted && (expectedGen == 0 || curGen == expectedGen) && gate.valid(curGen) && parentBoardSeq > 0 && kanbanBoardsSeqRef.Current.Load() == parentBoardSeq {
				kbUnlocks.runUpTo(parentBoardSeq)
				wsStoreMaxU64(kanbanDoneSeqRef.Current, parentBoardSeq)
				updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
					if !gate.valid(curGen) || kanbanBoardsSeqRef.Current.Load() != parentBoardSeq {
						return d
					}
					if parentBoardSeq > d.ok {
						d.ok = parentBoardSeq
					}
					d.tick++
					return d
				})
			}
			return
		}
		profGen, seq, ok := gate.begin(expectedGen, kanbanSeqRef.Current)
		includeArchived := kbShowArchivedRef.Current.Load()
		boardSelMu.Unlock()
		if !ok {
			return
		}
		loadKanbanTasksWithSeq(board, includeArchived, parentBoardSeq, profGen, seq, revertArchived)
	}

	settledBoardSeq := func() uint64 {
		if kanbanLoading {
			return 0
		}
		cur := kanbanBoardsSeqRef.Current.Load()
		if cur > 0 && kanbanBoardsLoadedSeqRef.Current.Load() == cur {
			return cur
		}
		return 0
	}

	reloadKanbanWithSeq := func(expectedGen uint64, onDone func(uint64)) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, kanbanBoardsSeqRef.Current)
		if !ok {
			return 0
		}
		keepKb := func() bool {
			return kanbanBoardsSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepKb() {
				kbUnlocks.runUpTo(seq)
			}
			boardSelMu.Lock()
			var taskSeq uint64
			bumpedTask := false
			revertedArchived := false
			loadedArchived := false
			if gate.valid(profGen) && kanbanBoardsSeqRef.Current.Load() == seq {
				taskSeq = kanbanSeqRef.Current.Add(1)
				bumpedTask = true
				loadedArchived = kbLoadedArchivedRef.Current.Load()
				if kbShowArchivedRef.Current.Load() != loadedArchived {
					kbShowArchivedRef.Current.Store(loadedArchived)
					revertedArchived = true
				}
			}
			boardSelMu.Unlock()
			if revertedArchived {
				wsUpdateBool(updateKbShowArchived, func() bool {
					return gate.valid(profGen) && kbShowArchivedRef.Current.Load() == loadedArchived
				}, loadedArchived)
			}
			wsUpdateBool(updateKanbanLoading, keepKb, false)
			wsUpdateBool(updateKbRollbackResync, keepKb, false)
			if bumpedTask {
				keepBumpedTask := func() bool {
					return kanbanSeqRef.Current.Load() == taskSeq && gate.valid(profGen)
				}
				wsUpdateBool(updateTasksLoading, keepBumpedTask, false)
				wsUpdateBool(updateKbTasksRollbackResync, keepBumpedTask, false)
				updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
					if kanbanSeqRef.Current.Load() != taskSeq || !gate.valid(profGen) {
						return cur
					}
					cur.err = ""
					cur.unimpl = false
					return cur
				})
			}
			if keepKb() {
				wsUpdateErr(updateKanbanErr, keepKb, "", false)
				wsStoreMaxU64(kanbanDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "kanban", seq, false)
				updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepKb() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				kbUnlocks.runUpTo(seq)
				wsUpdateBool(updateKanbanLoading, keepKb, false)
				wsUpdateBool(updateKbRollbackResync, keepKb, true)
			}
			return 0
		}
		keepKbStable := func() bool {
			return keepKb() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		if onDone != nil {
			doneSeq := seq
			kbUnlocks.add(seq, func() { onDone(doneSeq) })
		}
		wsUpdateBool(updateKanbanLoading, keepKb, true)
		if keepKb() {
			wsUpdateErr(updateKanbanErr, keepKbStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			handedOffToTasks := false
			defer func() {
				if keepKb() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if loadOK || loadFailed || (abortedForSwitch && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)) {
						kbUnlocks.runUpTo(seq)
					}
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateKanbanLoading, keepKb, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(kanbanDoneSeqRef.Current, seq)
						updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepKbStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(kanbanDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "kanban", seq, false)
						updateKbDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepKbStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateKbRollbackResync, keepKb, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed || handedOffToTasks))
				}
			}()
			if !keepKbStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Boards(ctx, &kanbanv1.BoardsRequest{Profile: reqProfile})
			if !keepKbStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateKanbanErr, keepKbStable, msg, unimpl)
				if selBoardRef.Current.Load() == "" {
					updateSelBoard(func(cur wsStrState) wsStrState {
						if cur.val == "" || !gate.valid(profGen) || selBoardRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
					})
					updateKbStatusFilter(func(cur wsStrState) wsStrState {
						if cur.val == "" || !gate.valid(profGen) || selBoardRef.Current.Load() != "" || kbStatusFilterRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
					})
					updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
						if (cur.board == "" && cur.resp == nil && cur.err == "" && !cur.unimpl) || !gate.valid(profGen) || selBoardRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsKanbanTasksState{}
					})
				}
				loadFailed = true
				return
			}
			updateBoardsResp(func(cur *kanbanv1.BoardsResponse) *kanbanv1.BoardsResponse {
				if !keepKbStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateKanbanErr, keepKbStable, "", false)
			if !keepKbStable() {
				return
			}
			wsStoreMaxU64(kanbanBoardsLoadedSeqRef.Current, seq)
			boards := resp.GetBoards()
			clearBoardSelection := func(taskSeq, switchSeq uint64) {
				stillSwitched := func() bool {
					return gate.valid(profGen) && boardSwitchSeqRef.Current.Load() == switchSeq && selBoardRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}
				wsUpdateBool(updateTasksLoading, func() bool {
					return kanbanSeqRef.Current.Load() == taskSeq && gate.valid(profGen)
				}, false)
				wsUpdateStr(updateSelBoard, func() bool {
					return gate.valid(profGen) && selBoardRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}, "")
				if stillSwitched() {
					selTaskIDRef.Current.Store("")
				}
				clearKbTaskPromptsIf(stillSwitched)
				wsUpdateStr(updateKbStatusFilter, func() bool {
					return gate.valid(profGen) && selBoardRef.Current.Load() == "" && kbStatusFilterRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}, "")
				updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
					if kanbanSeqRef.Current.Load() != taskSeq || !gate.valid(profGen) || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsKanbanTasksState{}
				})
				wsUpdateInt(updateSelTaskIdx, stillSwitched, 0)
			}
			if len(boards) == 0 {
				boardSelMu.Lock()
				if !keepKbStable() {
					boardSelMu.Unlock()
					return
				}
				var switchSeq uint64
				if selBoardRef.Current.Swap("") != "" {
					switchSeq = boardSwitchSeqRef.Current.Add(1)
				} else {
					switchSeq = boardSwitchSeqRef.Current.Load()
				}
				kbStatusFilterRef.Current.Store("")
				taskSeq := kanbanSeqRef.Current.Add(1)
				boardSelMu.Unlock()
				clearBoardSelection(taskSeq, switchSeq)
				loadOK = true
				return
			}
			hasBoard := func(slug string) bool {
				if slug == "" {
					return false
				}
				for _, bd := range boards {
					if bd.GetSlug() == slug {
						return true
					}
				}
				return false
			}
			pickTarget := func(cur string) string {
				switch {
				case hasBoard(cur):
					return cur
				case hasBoard(resp.GetCurrent()):
					return resp.GetCurrent()
				default:
					return boards[0].GetSlug()
				}
			}
			boardSelMu.Lock()
			if !keepKbStable() {
				boardSelMu.Unlock()
				return
			}
			curSel := selBoardRef.Current.Load()
			target := pickTarget(curSel)
			if target == "" {
				var switchSeq uint64
				if selBoardRef.Current.Swap("") != "" {
					switchSeq = boardSwitchSeqRef.Current.Add(1)
				} else {
					switchSeq = boardSwitchSeqRef.Current.Load()
				}
				kbStatusFilterRef.Current.Store("")
				taskSeq := kanbanSeqRef.Current.Add(1)
				boardSelMu.Unlock()
				clearBoardSelection(taskSeq, switchSeq)
				loadOK = true
				return
			}
			selBoardRef.Current.Store(target)
			var taskSeq, switchSeq uint64
			var includeArchived bool
			if target != curSel {
				switchSeq = boardSwitchSeqRef.Current.Add(1)
				kbStatusFilterRef.Current.Store("")
				taskSeq = kanbanSeqRef.Current.Add(1)
				includeArchived = kbShowArchivedRef.Current.Load()
			}
			boardSelMu.Unlock()
			if target != curSel {
				stillTask := func() bool {
					return gate.valid(profGen) && kanbanSeqRef.Current.Load() == taskSeq && selBoardRef.Current.Load() == target && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}
				stillSwitch := func() bool {
					return gate.valid(profGen) && boardSwitchSeqRef.Current.Load() == switchSeq && selBoardRef.Current.Load() == target && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}
				if stillSwitch() {
					selTaskIDRef.Current.Store("")
				}
				clearKbTaskPromptsIf(stillSwitch)
				wsUpdateStr(updateKbStatusFilter, func() bool {
					return gate.valid(profGen) && selBoardRef.Current.Load() == target && kbStatusFilterRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				}, "")
				updateTasksResp(func(cur wsKanbanTasksState) wsKanbanTasksState {
					if !stillTask() {
						return cur
					}
					return wsKanbanTasksState{board: target}
				})
				wsUpdateInt(updateSelTaskIdx, stillSwitch, 0)
			} else if kbStatusFilterRef.Current.Load() == "" {
				updateKbStatusFilter(func(cur wsStrState) wsStrState {
					if cur.val == "" || !gate.valid(profGen) || selBoardRef.Current.Load() != target || kbStatusFilterRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
				})
			}
			wsUpdateStr(updateSelBoard, func() bool {
				return gate.valid(profGen) && selBoardRef.Current.Load() == target && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
			}, target)
			if keepKbStable() && selBoardRef.Current.Load() == target && (target == curSel || kanbanSeqRef.Current.Load() == taskSeq) {
				handedOffToTasks = true
				if target != curSel {
					loadKanbanTasksWithSeq(target, includeArchived, seq, profGen, taskSeq, nil)
				} else {
					loadKanbanTasksFor(target, seq, profGen, nil)
				}
			} else if keepKbStable() {
				loadOK = true
			}
		}()
		return seq
	}
	reloadKanban := func(expectedGen uint64, onDone ...func()) uint64 {
		if len(onDone) == 0 {
			return reloadKanbanWithSeq(expectedGen, nil)
		}
		return reloadKanbanWithSeq(expectedGen, func(uint64) {
			for _, fn := range onDone {
				if fn != nil {
					fn()
				}
			}
		})
	}

	kbScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			focusEpoch.invalidate()
			modalFocusEpoch.onBlurCapture(nil)
			kbUnlocks.clear()
			pendingKbModalFocusRef.Current.Store(nil)
			kanbanBoardsSeqRef.Current.Add(1)
			boardSelMu.Lock()
			if selBoardRef.Current.Swap("") != "" {
				boardSwitchSeqRef.Current.Add(1)
			}
			kbStatusFilterRef.Current.Store("")
			kbShowArchivedRef.Current.Store(false)
			kbLoadedArchivedRef.Current.Store(false)
			kanbanSeqRef.Current.Add(1)
			boardSelMu.Unlock()
			kbNewFormInstRef.Current.Add(1)
			kbReasonInstRef.Current.Add(1)
			kbCreateSaveSeqRef.Current.Add(1)
			kbModalSeqRef.Current.Add(1)
			kbModalLoadSeqRef.Current.Add(1)
			needKbListFocusRef.Current.Store(false)
			needKbModalCloseFocusRef.Current.Store(false)
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			setBoardsResp(nil)
			wsUpdateErr(updateKanbanErr, nil, "", false)
			setKanbanLoading(false)
			setSelBoard("")
			setTasksResp(wsKanbanTasksState{})
			setTasksLoading(false)
			setSelTaskIdx(0)
			selTaskIDRef.Current.Store("")
			setKbStatusFilter("")
			setKbShowArchived(false)
			clearKbTaskPrompts()
			updateNewTaskForm(func(wsNewTaskFormState) wsNewTaskFormState { return wsNewTaskFormState{prio: "0"} })
			setKbListFocused(false)
			setKbModalOpen(false)
			setKbModalTaskID("")
			setKbModalBoard("")
			setKbModalLoading(false)
			setKbModalResp(nil)
			setKbModalErr("")
			wsUpdateBool(updateKbModalLoaded, nil, false)
			kbModalInitRef.Current = wsKbModalInit{}
			setKbEditBodyFocused(false)
			setKbCommentText("")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateKbRollbackResync, nil, false)
		wsUpdateBool(updateKbTasksRollbackResync, nil, false)
		wsUpdateBool(updateKbModalRollbackResync, nil, false)
		reloadKanban(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	boards := boardsResp.GetBoards()
	var tasksResp *kanbanv1.TasksResponse
	tasksErr := ""
	tasksUnimpl := false
	if selBoard != "" && tasksState.board == selBoard {
		tasksResp = tasksState.resp
		tasksErr = tasksState.err
		tasksUnimpl = tasksState.unimpl
	}
	allTasks := tasksResp.GetTasks()
	var tasks []*kanbanv1.Row
	if kbStatusFilter == "" {
		tasks = allTasks
	} else {
		for _, rw := range allTasks {
			if strings.EqualFold(rw.GetStatus(), kbStatusFilter) {
				tasks = append(tasks, rw)
			}
		}
	}
	visibleKbTaskCount := len(tasks)
	hasVisibleKbTasks := visibleKbTaskCount > 0
	curTaskIdx := selTaskIdx
	if visibleKbTaskCount == 0 {
		curTaskIdx = 0
	} else if curTaskIdx >= visibleKbTaskCount {
		curTaskIdx = visibleKbTaskCount - 1
	} else if curTaskIdx < 0 {
		curTaskIdx = 0
	}
	var selectedKbTask *kanbanv1.Row
	if visibleKbTaskCount > 0 && curTaskIdx < visibleKbTaskCount {
		selectedKbTask = tasks[curTaskIdx]
	}

	activeKbReasonOpen := false
	if selectedKbTask != nil && kbReason.board == selBoard && kbReasonTaskID != "" && kbReasonVerb != "" && selectedKbTask.GetId() == kbReasonTaskID {
		for _, mv := range selectedKbTask.GetMoves() {
			if mv.GetVerb() == kbReasonVerb && (mv.GetReasonRequired() || mv.GetUntil()) {
				activeKbReasonOpen = true
				break
			}
		}
	}
	activeKbConfirmDel := selectedKbTask != nil &&
		kbConfirmDelTaskState.board == selBoard &&
		kbConfirmDelTask != "" &&
		selectedKbTask.GetId() == kbConfirmDelTask &&
		strings.EqualFold(selectedKbTask.GetStatus(), "archived")

	confirmDelTaskBusy := activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask)

	m.UseEffect(c, func() m.Cleanup {
		cleared := false
		if (kbReason.board != "" || kbReasonTaskID != "" || kbReasonVerb != "") && !activeKbReasonOpen {
			staleInst := kbReason.inst
			staleBoard := kbReason.board
			staleTaskID := kbReasonTaskID
			staleVerb := kbReasonVerb
			if staleInst != 0 {
				kbReasonInstRef.Current.CompareAndSwap(staleInst, staleInst+1)
			}
			updateKbReason(func(cur kbReasonPromptState) kbReasonPromptState {
				if cur.inst == staleInst && cur.board == staleBoard && cur.taskID == staleTaskID && cur.verb == staleVerb {
					return kbReasonPromptState{}
				}
				return cur
			})
			cleared = true
		}
		if (kbConfirmDelTask != "" || kbConfirmDelTaskState.board != "") && !activeKbConfirmDel {
			staleBoard := kbConfirmDelTaskState.board
			stale := kbConfirmDelTask
			wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, stale)
			updateKbConfirmDelTask(func(cur kbConfirmDelState) kbConfirmDelState {
				if cur.board == staleBoard && cur.target == stale {
					return kbConfirmDelState{}
				}
				return cur
			})
			cleared = true
		}
		if cleared && !kbModalOpen && !anyUIModalOpen() && focusEpoch.inPane() {
			needKbListFocusRef.Current.Store(true)
		}
		return nil
	}, selBoard, tasksResp, kbStatusFilter, selTaskIdx, kbReason.board, kbReasonTaskID, kbReasonVerb, kbConfirmDelTaskState.board, kbConfirmDelTask, activeKbReasonOpen, activeKbConfirmDel, kbModalOpen, uiModalOpen)

	kbFormOpen := !kbModalOpen && (newTaskOpen || activeKbReasonOpen || activeKbConfirmDel)
	m.UseEffect(c, func() m.Cleanup {
		if p.onKanbanState != nil {
			formOnly := !kbModalOpen && (newTaskOpen || activeKbReasonOpen)
			p.onKanbanState(kbListFocused && visibleKbTaskCount > 0 && !formOnly && !kbModalOpen, formOnly)
		}
		if p.onFormOpen != nil {
			p.onFormOpen(kbFormOpen)
		}
		return nil
	}, kbListFocused, visibleKbTaskCount, newTaskOpen, activeKbReasonOpen, activeKbConfirmDel, kbModalOpen, kbFormOpen)

	kbPrimaryFocus := func() string {
		if newTaskOpen {
			return "ws-kb-new-title"
		}
		if activeKbReasonOpen {
			if kbReasonNeedsUntil {
				return "ws-kb-mv-until"
			}
			return "ws-kb-mv-reason"
		}
		if hasVisibleKbTasks {
			return "ws-kanban-list"
		}
		if selBoard != "" && !newTaskOpen && !confirmDelTaskBusy {
			return "ws-kb-new"
		}
		return "ws-kb-ref"
	}

	m.UseEffect(c, func() m.Cleanup {
		if kbModalOpen || anyUIModalOpen() {
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			needKbListFocusRef.Current.Store(false)
			if !kbModalOpen {
				needKbModalCloseFocusRef.Current.Store(false)
			}
			return nil
		}
		if needKbModalCloseFocusRef.Current.Swap(false) {
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			needKbListFocusRef.Current.Store(false)
			if appHandle.SetFocus != nil {
				target := kbPrimaryFocus()
				focusEpoch.allowTarget(target)
				appHandle.SetFocus(target)
			}
			return nil
		}
		if !focusEpoch.inPane() {
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			needKbListFocusRef.Current.Store(false)
			return nil
		}
		if (!newTaskOpen || !needKbCreatedFocusRef.Current.Load()) && !activeKbReasonOpen && !activeKbConfirmDel && needKbListFocusRef.Current.Load() {
			if needKbCreatedFocusRef.Current.Load() {
				waitSeq := kbCreatedWaitSeqRef.Current.Load()
				if kanbanLoading || tasksLoading || (waitSeq > 0 && ((kbDone.ok < waitSeq && kbDone.err < waitSeq) || kanbanDoneSeqRef.Current.Load() < waitSeq)) {
					return nil
				}
			}
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			needKbListFocusRef.Current.Store(false)
			if !anyUIModalOpen() && appHandle.SetFocus != nil {
				target := kbPrimaryFocus()
				focusEpoch.allowTarget(target)
				appHandle.SetFocus(target)
			}
		}
		return nil
	}, kbModalOpen, newTaskOpen, activeKbReasonOpen, activeKbConfirmDel, kbStatusFilter, hasVisibleKbTasks, selBoard, kanbanLoading, tasksLoading, kbDone.tick, uiModalOpen)

	prevNewTaskOpenRef := m.UseRef(c, false)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevNewTaskOpenRef.Current
		prevNewTaskOpenRef.Current = newTaskOpen
		if newTaskOpen && !wasOpen && !kbModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-kb-new-title")
		}
		return nil
	}, newTaskOpen)

	kbPromptKey := ""
	if activeKbReasonOpen {
		kbPromptKey = kbReason.board + ":" + kbReasonTaskID + ":" + kbReasonVerb
	}
	prevKbPromptKeyRef := m.UseRef(c, "")
	m.UseEffect(c, func() m.Cleanup {
		prev := prevKbPromptKeyRef.Current
		prevKbPromptKeyRef.Current = kbPromptKey
		if kbPromptKey != "" && kbPromptKey != prev && !kbModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			if kbReasonNeedsUntil {
				appHandle.SetFocus("ws-kb-mv-until")
			} else {
				appHandle.SetFocus("ws-kb-mv-reason")
			}
		}
		return nil
	}, kbPromptKey, kbReasonNeedsUntil)

	kbTaskSaving := newTaskSaving || busy.has("kb:create")
	closeNewTaskWithFocus := func(wantFocus bool) {
		kbNewFormInstRef.Current.Add(1)
		if wantFocus {
			needKbListFocusRef.Current.Store(true)
		}
		setNewTaskOpen(false)
	}
	closeNewTask := func() { closeNewTaskWithFocus(true) }
	cancelNewTask := func() {
		if newTaskSaving || busy.hasLive("kb:create") {
			return
		}
		closeNewTask()
	}

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		switch {
		case activeKbReasonOpen:
			if focusEpoch.inPane() {
				needKbListFocusRef.Current.Store(true)
			}
			clearKbTaskPrompts()
			ev.StopPropagation()
			ev.PreventDefault()
		case activeKbConfirmDel:
			if !busy.hasLive("kb:task:" + kbConfirmDelTask) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, kbConfirmDelTask, cmp.Or(kbConfirmDelTaskState.returnID, "ws-kb-del-"+kbConfirmDelTask))
				}
				setKbConfirmDelTask("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		case newTaskOpen:
			if !newTaskSaving && !busy.hasLive("kb:create") {
				closeNewTaskWithFocus(focusEpoch.inPane())
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	renderFormInst := kbNewFormInstRef.Current.Load()
	createTask := func(originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		if newTaskSaving || busy.hasLive("kb:create") || selBoard == "" || kbNewFormInstRef.Current.Load() != renderFormInst {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Kanban")
			return
		}
		title := strings.TrimSpace(newTaskTitle)
		if title == "" {
			p.app.Notify("warning", "Kanban", "Task title is required.")
			return
		}
		prio := int32(0)
		if rawPrio := strings.TrimSpace(newTaskPrio); rawPrio != "" {
			v, err := strconv.ParseInt(rawPrio, 10, 32)
			if err != nil || v < 0 {
				p.app.Notify("warning", "Kanban", "Priority must be a non-negative whole number (higher goes first).")
				return
			}
			prio = int32(v)
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("kb:create", "create")
		if !ok {
			return
		}
		if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbNewFormInstRef.Current.Load() != renderFormInst {
			unlock()
			return
		}
		startEpoch := focusEpoch.capture(originID)
		formInst := renderFormInst
		saveSeq := kbCreateSaveSeqRef.Current.Add(1)
		board := selBoard
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		setNewTaskSaving(true)
		go func() {
			handedOff := false
			defer func() {
				if !handedOff {
					if gate.valid(profGen) {
						updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState {
							if !gate.valid(profGen) || kbCreateSaveSeqRef.Current.Load() != saveSeq {
								return cur
							}
							cur.saving = false
							return cur
						})
					}
					unlock()
				}
			}()
			if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Save(ctx, &kanbanv1.SaveRequest{
				Profile:  reqProfile,
				Board:    board,
				Title:    &title,
				Priority: &prio,
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Kanban", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Kanban", "Task created.")
				sameBoard := selBoardRef.Current.Load() == board
				if sameBoard {
					createdStatus := ""
					if resp != nil && resp.GetTask() != nil {
						if resp.GetTask().GetId() != "" {
							selTaskIDRef.Current.Store(resp.GetTask().GetId())
						}
						createdStatus = resp.GetTask().GetStatus()
					}
					if curFilter := kbStatusFilterRef.Current.Load(); curFilter != "" && (createdStatus == "" || !strings.EqualFold(createdStatus, curFilter)) {
						kbStatusFilterRef.Current.Store("")
						wsUpdateStr(updateKbStatusFilter, func() bool {
							return gate.valid(profGen) && selBoardRef.Current.Load() == board && kbStatusFilterRef.Current.Load() == ""
						}, "")
					}
				}
				if sameBoard && kbNewFormInstRef.Current.Load() == formInst {
					closeCreateForm := func(waitSeq uint64) {
						if gate.valid(profGen) {
							if selBoardRef.Current.Load() == board && kbNewFormInstRef.Current.CompareAndSwap(formInst, formInst+1) {
								closeInst := formInst + 1
								if focusEpoch.canFocus(startEpoch) {
									kbCreatedWaitSeqRef.Current.Store(waitSeq)
									needKbCreatedFocusRef.Current.Store(true)
									needKbListFocusRef.Current.Store(true)
								}
								updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState {
									if !gate.valid(profGen) {
										return cur
									}
									if kbCreateSaveSeqRef.Current.Load() == saveSeq {
										cur.saving = false
									}
									if kbNewFormInstRef.Current.Load() != closeInst {
										return cur
									}
									cur.open = false
									cur.title = ""
									cur.prio = "0"
									return cur
								})
							} else {
								updateNewTaskForm(func(cur wsNewTaskFormState) wsNewTaskFormState {
									if !gate.valid(profGen) || kbCreateSaveSeqRef.Current.Load() != saveSeq {
										return cur
									}
									cur.saving = false
									return cur
								})
							}
						}
					}
					var finishOnce sync.Once
					finish := func(waitSeq uint64) {
						finishOnce.Do(func() {
							closeCreateForm(waitSeq)
							unlock()
						})
					}
					waitSeq := reloadKanbanWithSeq(profGen, finish)
					if waitSeq > 0 {
						handedOff = true
					} else {
						finish(0)
						handedOff = true
					}
				} else {
					reloadKanban(profGen)
				}
			} else {
				wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	runTaskMove := func(tid, verb, reason string, until *timestamppb.Timestamp, originID string, promptInst uint64) bool {
		if selBoard == "" || tid == "" {
			return false
		}
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return false
		}
		if promptInst != 0 && kbReasonInstRef.Current.Load() != promptInst {
			return false
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Kanban")
			return false
		}
		profGen, mounted := gate.current()
		if !mounted {
			return false
		}
		unlock, ok := busy.tryLockUnless("kb:move", tid+":"+verb, func(existing string) bool {
			return strings.HasPrefix(existing, "kb:task:") || strings.HasPrefix(existing, "kb:modal:")
		})
		if !ok {
			return false
		}
		if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || (promptInst != 0 && !kbReasonInstRef.Current.CompareAndSwap(promptInst, promptInst+1)) {
			unlock()
			return false
		}
		startEpoch := focusEpoch.capture(originID)
		board := selBoard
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Move(ctx, &kanbanv1.MoveRequest{
				Profile: reqProfile,
				Board:   board,
				Id:      tid,
				Verb:    verb,
				Reason:  reason,
				Until:   until,
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Kanban", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), wsCleanLabel(verb)+" completed."))
				waitSeq := reloadKanban(profGen, unlock)
				if waitSeq > 0 {
					handedOff = true
					if focusEpoch.canFocus(startEpoch) {
						setPendingFocus(&wsPendingFocus{
							target:        "__kb_list__",
							waitKey:       "kanban",
							waitSeq:       waitSeq,
							waitBusyScope: "kb:move",
						})
					}
				}
			} else {
				wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
		return true
	}

	closeKbModal := func() {
		kbModalSeqRef.Current.Add(1)
		closeSeq := kbModalLoadSeqRef.Current.Add(1)
		modalFocusEpoch.onBlurCapture(nil)
		pendingKbModalFocusRef.Current.Store(nil)
		needKbModalCloseFocusRef.Current.Store(true)
		setKbModalOpen(false)
		keepClose := func() bool { return kbModalLoadSeqRef.Current.Load() == closeSeq }
		wsUpdateBool(updateKbModalLoading, keepClose, false)
		wsUpdateBool(updateKbModalLoaded, keepClose, false)
		wsUpdateBool(updateKbModalRollbackResync, keepClose, false)
		wsUpdateErr(updateKbModalErr, keepClose, "", false)
		kbModalInitRef.Current = wsKbModalInit{}
		setKbEditBodyFocused(false)
		setKbCommentText("")
	}

	loadKbTaskDetail := func(board, tid, initTitle, initPrio, initBody, initAssignee string) {
		if board == "" || tid == "" {
			return
		}
		profGen, seq, ok := gate.begin(0, kbModalSeqRef.Current)
		if !ok {
			return
		}
		loadSeq := kbModalLoadSeqRef.Current.Add(1)
		keepModal := func() bool {
			return kbModalSeqRef.Current.Load() == seq && kbModalLoadSeqRef.Current.Load() == loadSeq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			wsUpdateBool(updateKbModalLoading, keepModal, false)
			wsUpdateBool(updateKbModalRollbackResync, keepModal, false)
			wsUpdateErr(updateKbModalErr, keepModal, wsNotConnectedMsg, false)
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepModal() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				wsUpdateBool(updateKbModalLoading, keepModal, false)
				wsUpdateBool(updateKbModalRollbackResync, keepModal, true)
			}
			return
		}
		keepModalStable := func() bool {
			return keepModal() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateKbModalLoading, keepModal, true)
		wsUpdateErr(updateKbModalErr, keepModalStable, "", false)
		go func() {
			loadDone := false
			defer func() {
				if keepModal() {
					if wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateKbModalLoading, keepModal, false)
					}
					wsSetRollbackResync(updateKbModalRollbackResync, keepModal, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, loadDone)
				}
			}()
			if !keepModalStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Task(ctx, &kanbanv1.TaskRequest{
				Profile: reqProfile,
				Board:   board,
				Id:      tid,
			})
			if !keepModalStable() {
				return
			}
			if err != nil {
				wsUpdateErr(updateKbModalErr, keepModalStable, state.ErrorMessage(err), false)
				loadDone = true
				return
			}
			updateKbModalResp(func(cur *kanbanv1.TaskResponse) *kanbanv1.TaskResponse {
				if !keepModalStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateKbModalErr, keepModalStable, "", false)
			wsUpdateBool(updateKbModalLoaded, keepModalStable, true)
			if tk := resp.GetTask(); tk != nil {
				nextTitle := tk.GetTitle()
				nextPrio := strconv.Itoa(int(tk.GetPriority()))
				nextBody := tk.GetBody()
				nextAssignee := tk.GetAssignee()
				titleVer := nextWsStateSeq.Add(1)
				updateKbEditTitle(func(cur wsStrState) wsStrState {
					if keepModalStable() && cur.val == initTitle {
						return wsStrState{seq: titleVer, val: nextTitle}
					}
					return cur
				})
				prioVer := nextWsStateSeq.Add(1)
				updateKbEditPrio(func(cur wsStrState) wsStrState {
					if keepModalStable() && cur.val == initPrio {
						return wsStrState{seq: prioVer, val: nextPrio}
					}
					return cur
				})
				bodyVer := nextWsStateSeq.Add(1)
				updateKbEditBody(func(cur wsStrState) wsStrState {
					if keepModalStable() && cur.val == initBody {
						return wsStrState{seq: bodyVer, val: nextBody}
					}
					return cur
				})
				asgnVer := nextWsStateSeq.Add(1)
				updateKbEditAssignee(func(cur wsStrState) wsStrState {
					if keepModalStable() && cur.val == initAssignee {
						return wsStrState{seq: asgnVer, val: nextAssignee}
					}
					return cur
				})
			}
			loadDone = true
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		if kbScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !kbRollbackResync && !kbTasksRollbackResync && !kbModalRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		needBoards := kbRollbackResync || (rollbackChanged && ((boardsResp == nil && kanbanErr == "") || kanbanLoading))
		needTasks := !needBoards && selBoard != "" && (kbTasksRollbackResync || (rollbackChanged && (tasksLoading || tasksState.board != selBoard || (tasksState.resp == nil && tasksState.err == "") || kbShowArchivedRef.Current.Load() != kbLoadedArchivedRef.Current.Load())))
		needModal := kbModalOpen && kbModalBoard != "" && kbModalTaskID != "" && (kbModalRollbackResync || (rollbackChanged && (kbModalLoading || (!kbModalLoaded && kbModalErr == ""))))
		if needBoards {
			wsUpdateBool(updateKbRollbackResync, nil, false)
			wsUpdateBool(updateKbTasksRollbackResync, nil, false)
			reloadKanban(0)
		} else if needTasks {
			wsUpdateBool(updateKbTasksRollbackResync, nil, false)
			loadKanbanTasksFor(selBoard, settledBoardSeq(), 0, nil)
		} else if kbTasksRollbackResync {
			wsUpdateBool(updateKbTasksRollbackResync, nil, false)
		}
		if needModal {
			wsUpdateBool(updateKbModalRollbackResync, nil, false)
			initVals := kbModalInitRef.Current
			loadKbTaskDetail(kbModalBoard, kbModalTaskID, initVals.title, initVals.prio, initVals.body, initVals.assignee)
		} else if kbModalRollbackResync {
			wsUpdateBool(updateKbModalRollbackResync, nil, false)
		}
		return nil
	}, rollbackSeq, kbRollbackResync, kbTasksRollbackResync, kbModalRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	openKbTaskModal := func(row *kanbanv1.Row) {
		if row == nil || row.GetId() == "" || selBoard == "" || busy.hasLive("kb:move") || busy.hasLive("kb:task:"+row.GetId()) || busy.hasLive("kb:modal:"+row.GetId()) || (activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask)) {
			return
		}
		pendingActionFocusRef.Current.Store(nil)
		modalFocusEpoch.onBlurCapture(nil)
		pendingKbModalFocusRef.Current.Store(nil)
		pendingConfirmFocusRef.Current.Store(nil)
		if !newTaskSaving && !busy.hasLive("kb:create") {
			kbNewFormInstRef.Current.Add(1)
			setNewTaskOpen(false)
		}
		clearKbTaskPrompts()
		tid := row.GetId()
		board := selBoard
		selTaskIDRef.Current.Store(tid)
		initTitle := row.GetTitle()
		initPrio := strconv.Itoa(int(row.GetPriority()))
		initBody := row.GetBody()
		initAssignee := row.GetAssignee()
		kbModalInitRef.Current = wsKbModalInit{title: initTitle, prio: initPrio, body: initBody, assignee: initAssignee}
		wsUpdateBool(updateKbModalLoaded, nil, false)
		wsUpdateBool(updateKbModalRollbackResync, nil, false)
		setKbModalBoard(board)
		setKbModalTaskID(tid)
		setKbModalResp(&kanbanv1.TaskResponse{Board: board, Task: row})
		setKbModalErr("")
		setKbEditTitle(initTitle)
		setKbEditPrio(initPrio)
		setKbEditBody(initBody)
		setKbEditBodyFocused(false)
		setKbEditAssignee(initAssignee)
		setKbCommentText("")
		setKbModalOpen(true)
		loadKbTaskDetail(board, tid, initTitle, initPrio, initBody, initAssignee)
		if profGen, mounted := gate.current(); mounted {
			setPendingKbModalFocus(kbModalSeqRef.Current.Load(), profGen, 0, "ws-kb-mod-title")
		}
	}

	var boardBtns []m.Node
	var boardLabels []string
	if len(boards) > 1 {
		for _, item := range boards {
			bd := item
			slug := bd.GetSlug()
			lbl := fmt.Sprintf("%s (%d)", cmp.Or(state.CleanText(bd.GetName()), slug), bd.GetTotal())
			boardLabels = append(boardLabels, lbl)
			boardBtns = append(boardBtns, wsKeyNode("kb-bd-"+slug, flushTabBtn("ws-kb-bd-"+slug, lbl, selBoard == slug, confirmDelTaskBusy, func() {
				if activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask) {
					return
				}
				if wsOffline(p.app) {
					wsNotifyOffline(p.app, "Kanban")
					return
				}
				pendingActionFocusRef.Current.Store(nil)
				needKbCreatedFocusRef.Current.Store(false)
				kbCreatedWaitSeqRef.Current.Store(0)
				needKbListFocusRef.Current.Store(false)
				boardSelMu.Lock()
				profGen, selSeq, ok := gate.begin(0, kanbanSeqRef.Current)
				if !ok {
					boardSelMu.Unlock()
					return
				}
				switchedBoard := selBoardRef.Current.Swap(slug) != slug
				var switchSeq uint64
				if switchedBoard {
					switchSeq = boardSwitchSeqRef.Current.Add(1)
				} else {
					switchSeq = boardSwitchSeqRef.Current.Load()
				}
				kbStatusFilterRef.Current.Store("")
				includeArchived := kbShowArchivedRef.Current.Load()
				boardSelMu.Unlock()
				stillCurrent := func() bool {
					return gate.valid(profGen) && kanbanSeqRef.Current.Load() == selSeq && selBoardRef.Current.Load() == slug
				}
				stillSwitch := func() bool {
					return gate.valid(profGen) && boardSwitchSeqRef.Current.Load() == switchSeq && selBoardRef.Current.Load() == slug
				}
				if switchedBoard && stillSwitch() {
					kbNewFormInstRef.Current.Add(1)
				}
				if stillSwitch() {
					selTaskIDRef.Current.Store("")
				}
				clearKbTaskPromptsIf(stillSwitch)
				wsUpdateStr(updateSelBoard, func() bool {
					return gate.valid(profGen) && selBoardRef.Current.Load() == slug
				}, slug)
				wsUpdateStr(updateKbStatusFilter, func() bool {
					return gate.valid(profGen) && selBoardRef.Current.Load() == slug && kbStatusFilterRef.Current.Load() == ""
				}, "")
				wsUpdateInt(updateSelTaskIdx, stillSwitch, 0)
				if stillCurrent() {
					loadKanbanTasksWithSeq(slug, includeArchived, settledBoardSeq(), profGen, selSeq, nil)
				}
			})))
		}
	}

	var colSummary []m.Node
	var colLabels []string
	if cols := tasksResp.GetColumns(); len(cols) > 0 {
		setKbFilter := func(nextFilter string) {
			if activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask) {
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			kbStatusFilterRef.Current.Store(nextFilter)
			wsUpdateStr(updateKbStatusFilter, func() bool {
				return gate.valid(profGen) && kbStatusFilterRef.Current.Load() == nextFilter
			}, nextFilter)
			clearKbTaskPrompts()
			wantID := selTaskIDRef.Current.Load()
			nextIdx := 0
			vis := 0
			firstVisID := ""
			foundWant := false
			for _, rw := range allTasks {
				if nextFilter != "" && !strings.EqualFold(rw.GetStatus(), nextFilter) {
					continue
				}
				if vis == 0 {
					firstVisID = rw.GetId()
				}
				if wantID != "" && rw.GetId() == wantID {
					nextIdx = vis
					foundWant = true
					break
				}
				vis++
			}
			if !foundWant {
				selTaskIDRef.Current.Store(firstVisID)
			}
			setSelTaskIdx(nextIdx)
		}
		allLbl := fmt.Sprintf("All (%d)", len(allTasks))
		colLabels = append(colLabels, allLbl)
		colSummary = append(colSummary, wsKeyNode("kb-col-all", flushTabBtn(
			"ws-kb-col-all",
			allLbl,
			kbStatusFilter == "",
			confirmDelTaskBusy,
			func() { setKbFilter("") },
		)))
		for _, item := range cols {
			col := item
			colKey := col.GetKey()
			colLbl := cmp.Or(state.CleanText(col.GetLabel()), colKey)
			activeCol := kbStatusFilter != "" && strings.EqualFold(kbStatusFilter, colKey)
			btnLbl := fmt.Sprintf("%s %d", colLbl, col.GetCount())
			colLabels = append(colLabels, btnLbl)
			colSummary = append(colSummary,
				wsKeyNode("kb-col-"+colKey, flushTabBtn(
					"ws-kb-col-"+colKey,
					btnLbl,
					activeCol,
					confirmDelTaskBusy,
					func() {
						nextFilter := colKey
						if activeCol {
							nextFilter = ""
						}
						setKbFilter(nextFilter)
					},
				)),
			)
		}
	}

	kbCompactDetail := effW > 0 && effW < wsFormStackBreakpoint

	var taskFooter m.Node
	mountedKbBtns := make(map[string]bool)
	stackFooter := false
	moveBtnRows := 1
	kbPromptOpen := false
	kbPromptStacked := false
	if len(tasks) > 0 && curTaskIdx < len(tasks) {
		sel := tasks[curTaskIdx]
		tid := sel.GetId()
		isArchived := strings.EqualFold(sel.GetStatus(), "archived")
		anyMoveBusy := busy.has("kb:move")
		anyModalBusy := busy.hasPrefix("kb:modal:")
		taskModalBusy := busy.has("kb:modal:" + tid)
		taskBusy := busy.has("kb:task:" + tid)
		var moveBtns []m.Node
		var moveBtnLabels []string
		inspectDisabled := anyMoveBusy || taskBusy || taskModalBusy || confirmDelTaskBusy
		if !inspectDisabled {
			mountedKbBtns["ws-kb-inspect-"+tid] = true
		}
		moveBtns = append(moveBtns, wsKeyNode("kb-inspect-"+tid, uiBtn("ws-kb-inspect-"+tid, "Inspect", m.ButtonText, m.RolePrimary, inspectDisabled, func() {
			openKbTaskModal(sel)
		})))
		moveBtnLabels = append(moveBtnLabels, "Inspect")
		for _, item := range sel.GetMoves() {
			mv := item
			verb := mv.GetVerb()
			needsReason := mv.GetReasonRequired()
			asksReason := mv.GetAsks()
			needsUntil := mv.GetUntil()
			rsnLabel := cmp.Or(state.CleanText(mv.GetReason()), "Reason")
			needsPrompt := needsReason || needsUntil
			btnVar := m.ButtonText
			btnRole := m.RolePrimary
			switch strings.ToLower(strings.TrimSpace(verb)) {
			case "block":
				btnRole = m.RoleWarning
			case "archive":
				btnRole = m.RoleDefault
			}
			if needsPrompt && activeKbReasonOpen && kbReasonTaskID == tid && kbReasonVerb == verb {
				btnVar = m.ButtonSolid
			}
			mvLbl := wsCleanLabel(verb)
			if btnVar == m.ButtonSolid {
				moveBtnLabels = append(moveBtnLabels, "  "+mvLbl+"  ")
			} else {
				moveBtnLabels = append(moveBtnLabels, mvLbl)
			}
			mvBtnID := "ws-kb-mv-" + tid + "-" + verb
			mvDisabled := anyMoveBusy || anyModalBusy || taskBusy || confirmDelTaskBusy
			if !mvDisabled {
				mountedKbBtns[mvBtnID] = true
			}
			moveBtns = append(moveBtns, wsKeyNode("kb-mv-"+tid+"-"+verb, uiBtnLoading(mvBtnID, mvLbl, btnVar, btnRole, mvDisabled, busy.is("kb:move", tid+":"+verb), func() {
				if anyMoveBusy || busy.hasLive("kb:move") || anyModalBusy || busy.hasAnyLive(func(s string) bool { return strings.HasPrefix(s, "kb:modal:") }) || taskBusy || busy.hasLive("kb:task:"+tid) || (activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask)) {
					return
				}
				pendingConfirmFocusRef.Current.Store(nil)
				setKbConfirmDelTask("", "")
				if needsPrompt {
					if activeKbReasonOpen && kbReasonTaskID == tid && kbReasonVerb == verb {
						clearKbTaskPrompts()
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					needKbCreatedFocusRef.Current.Store(false)
					kbCreatedWaitSeqRef.Current.Store(0)
					needKbListFocusRef.Current.Store(false)
					if !newTaskSaving && !busy.hasLive("kb:create") {
						kbNewFormInstRef.Current.Add(1)
						setNewTaskOpen(false)
					}
					promptInst := kbReasonInstRef.Current.Add(1)
					updateKbReason(func(kbReasonPromptState) kbReasonPromptState {
						return kbReasonPromptState{
							inst:       promptInst,
							board:      selBoard,
							taskID:     tid,
							verb:       verb,
							label:      rsnLabel,
							req:        needsReason,
							asks:       asksReason,
							needsUntil: needsUntil,
						}
					})
					return
				}
				runTaskMove(tid, verb, "", nil, mvBtnID, 0)
			})))
		}
		if sel.GetLive() {
			reclaimDisabled := anyMoveBusy || taskBusy || taskModalBusy
			if !reclaimDisabled {
				mountedKbBtns["ws-kb-reclaim-"+tid] = true
			}
			moveBtnLabels = append(moveBtnLabels, "Reclaim")
			moveBtns = append(moveBtns, wsKeyNode("kb-reclaim-"+tid, uiBtnLoading("ws-kb-reclaim-"+tid, "Reclaim", m.ButtonText, m.RoleWarning, reclaimDisabled, busy.is("kb:task:"+tid, "reclaim"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, "Kanban")
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLockUnless("kb:task:"+tid, "reclaim", func(existing string) bool {
					return existing == "kb:move" || existing == "kb:modal:"+tid
				})
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-kb-reclaim-" + tid)
				board := selBoard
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
					resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Reclaim(ctx, &kanbanv1.ReclaimRequest{
						Profile: reqProfile, Board: board, Id: tid,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", "Kanban", state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Task reclaimed."))
						waitSeq := reloadKanban(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "__kb_list__",
									waitKey:       "kanban",
									waitSeq:       waitSeq,
									waitBusyScope: "kb:task:" + tid,
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if isArchived {
			if activeKbConfirmDel && tid != "" && kbConfirmDelTask == tid {
				moveBtnLabels = append(moveBtnLabels, "  Confirm Delete  ", "Cancel")
				moveBtns = append(moveBtns,
					wsKeyNode("kb-delok-"+tid, uiBtnLoading("ws-kb-delok-"+tid, "Confirm Delete", m.ButtonSolid, m.RoleDanger, anyMoveBusy || taskBusy || taskModalBusy, busy.is("kb:task:"+tid, "delete"), func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, "Kanban")
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLockUnless("kb:task:"+tid, "delete", func(existing string) bool {
							return existing == "kb:move" || existing == "kb:modal:"+tid
						})
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-kb-delok-" + tid)
						board := selBoard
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
							resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Remove(ctx, &kanbanv1.RemoveRequest{
								Profile: reqProfile, Board: board, Id: tid, Delete: true,
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", "Kanban", state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Archived task deleted."))
								clearDelConfirm := func() {
									if gate.valid(profGen) {
										wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, tid)
										updateKbConfirmDelTask(func(cur kbConfirmDelState) kbConfirmDelState {
											if !gate.valid(profGen) || cur.board != board || cur.target != tid {
												return cur
											}
											return kbConfirmDelState{}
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
								waitSeq := reloadKanban(profGen, finish)
								if waitSeq > 0 {
									handedOff = true
								} else {
									clearDelConfirm()
								}
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "__kb_list__",
										waitKey:       "kanban_settle",
										waitSeq:       waitSeq,
										waitBusyScope: "kb:task:" + tid,
									})
								}
							} else {
								wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					})),
					wsKeyNode("kb-delno-"+tid, uiBtnAutoFocus("ws-kb-delno-"+tid, "Cancel", m.ButtonText, m.RoleDefault, taskBusy, func() {
						if taskBusy || busy.hasLive("kb:task:"+tid) {
							return
						}
						wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, tid, "ws-kb-del-"+tid)
						setKbConfirmDelTask("", "")
					})),
				)
			} else {
				delDisabled := anyMoveBusy || taskBusy || taskModalBusy || (newTaskOpen && kbTaskSaving) || confirmDelTaskBusy
				if !delDisabled {
					mountedKbBtns["ws-kb-del-"+tid] = true
				}
				moveBtnLabels = append(moveBtnLabels, "Delete")
				moveBtns = append(moveBtns, wsKeyNode("kb-del-"+tid, uiBtn("ws-kb-del-"+tid, "Delete", m.ButtonText, m.RoleDanger, delDisabled, func() {
					if anyMoveBusy || busy.hasLive("kb:move") || taskBusy || busy.hasLive("kb:task:"+tid) || taskModalBusy || busy.hasLive("kb:modal:"+tid) || (newTaskOpen && (kbTaskSaving || busy.hasLive("kb:create"))) || (activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask)) {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					needKbCreatedFocusRef.Current.Store(false)
					kbCreatedWaitSeqRef.Current.Store(0)
					needKbListFocusRef.Current.Store(false)
					kbNewFormInstRef.Current.Add(1)
					setNewTaskOpen(false)
					clearKbTaskPrompts()
					pendingConfirmFocusRef.Current.Store(nil)
					setKbConfirmDelTask(tid, "ws-kb-del-"+tid)
				})))
			}
		}

		var footLines []m.Node
		footLines = append(footLines, m.Divider())
		info := cmp.Or(state.CleanText(sel.GetTitle()), tid)
		if errTxt := state.CleanText(sel.GetLastError()); errTxt != "" {
			info += " · Error: " + wsOneLineSummary(errTxt)
		}
		stackFooter = kbCompactDetail || (len(moveBtns) >= 4 && effW > 0 && effW < 120)
		if stackFooter {
			footRows := []m.Node{
				m.Text(info, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			if len(moveBtns) > 0 {
				footRows = append(footRows, wrapTextActionRow(L, moveBtns...))
				footInnerW := 0
				if effW > 0 {
					footInnerW = max(1, effW-2*L.PaneX)
				}
				moveBtnRows = max(1, wsWrapTextLines(footInnerW, moveBtnLabels, L.GapTextBtn))
			}
			footLines = append(footLines, m.VStack(footRows...).Gap(0).Style(m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)))
		} else {
			footLines = append(footLines, m.HStack(
				m.Text(info, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				m.HStack(moveBtns...).Gap(L.GapTextBtn).Style(m.NewStyle().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadXY(L.PaneX, 0)))
		}
		if activeKbReasonOpen && kbReasonTaskID == tid && kbReasonVerb != "" {
			kbPromptOpen = true
			renderReasonInst := kbReason.inst
			submitPromptMove := func(originID string) {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				if renderReasonInst == 0 || kbReasonInstRef.Current.Load() != renderReasonInst {
					return
				}
				if anyMoveBusy || busy.hasLive("kb:move") || anyModalBusy || busy.hasAnyLive(func(s string) bool { return strings.HasPrefix(s, "kb:modal:") }) || taskBusy || busy.hasLive("kb:task:"+tid) || (activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask)) {
					return
				}
				if wsOffline(p.app) {
					wsNotifyOffline(p.app, "Kanban")
					return
				}
				rsn := strings.TrimSpace(kbReasonText)
				if kbReasonReq && rsn == "" {
					p.app.Notify("warning", "Kanban", cmp.Or(kbReasonLabel, "Reason")+" is required.")
					return
				}
				var untilTS *timestamppb.Timestamp
				if kbReasonNeedsUntil {
					if rawUntil := strings.TrimSpace(kbReasonUntil); rawUntil != "" {
						parsed, err := wsParseUntilTime(rawUntil, time.Now())
						if err != nil {
							p.app.Notify("warning", "Kanban", err.Error())
							return
						}
						untilTS = timestamppb.New(parsed)
					} else if !kbReasonReq {
						p.app.Notify("warning", "Kanban", "Enter a future time (e.g. +2h, +1d, or 2026-05-01 09:00).")
						return
					}
				}
				v := kbReasonVerb
				sendRsn := ""
				if kbReasonAsks || kbReasonReq {
					sendRsn = rsn
				}
				if !runTaskMove(tid, v, sendRsn, untilTS, originID, renderReasonInst) {
					return
				}
				needKbListFocusRef.Current.Store(true)
				clearKbTaskPrompts()
			}
			dismissKbPrompt := func() {
				needKbListFocusRef.Current.Store(true)
				clearKbTaskPrompts()
			}
			canSubmit := !anyMoveBusy && !anyModalBusy && !taskBusy && !confirmDelTaskBusy && (!kbReasonReq || strings.TrimSpace(kbReasonText) != "") && (!kbReasonNeedsUntil || kbReasonReq || strings.TrimSpace(kbReasonUntil) != "")
			goBtn := uiBtnLoading("ws-kb-mv-reason-go", wsCleanLabel(kbReasonVerb), m.ButtonSolid, m.RolePrimary, !canSubmit, busy.is("kb:move", tid+":"+kbReasonVerb), func() { submitPromptMove("ws-kb-mv-reason-go") })
			cancelBtn := uiBtn("ws-kb-mv-reason-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, dismissKbPrompt)

			var promptNode m.Node
			switch {
			case kbReasonNeedsUntil && (kbReasonAsks || kbReasonReq):
				untilPlaceholder := "Until (e.g. +2h, +1d, 2026-05-01 09:00)…"
				if kbReasonReq {
					untilPlaceholder = "Until (optional, e.g. +2h, +1d)…"
				}
				rsnPlaceholder := cmp.Or(kbReasonLabel, "Reason") + " (optional)…"
				if kbReasonReq {
					rsnPlaceholder = cmp.Or(kbReasonLabel, "Reason") + " (required)…"
				}
				untilSt := formInputStyle(th).Grow(1).MinW(0)
				if kbCompactDetail {
					untilSt = formInputStyle(th).WPct(100)
				}
				untilIn := m.Input(m.InputProps{
					ID:          "ws-kb-mv-until",
					Value:       &kbReasonUntil,
					Placeholder: untilPlaceholder,
					Rounded:     m.RadiusNone,
					OnChange:    setKbReasonUntil,
					OnSubmit:    func(string) { submitPromptMove("ws-kb-mv-until") },
					OnKeyDown:   wsEscapeKey(dismissKbPrompt),
					Style:       untilSt,
				})
				rsnIn := m.Input(m.InputProps{
					ID:          "ws-kb-mv-reason",
					Value:       &kbReasonText,
					Placeholder: rsnPlaceholder,
					Rounded:     m.RadiusNone,
					OnChange:    setKbReasonText,
					OnSubmit:    func(string) { submitPromptMove("ws-kb-mv-reason") },
					OnKeyDown:   wsEscapeKey(dismissKbPrompt),
					Style:       formInputStyle(th).Grow(1).MinW(0),
				})
				if kbCompactDetail {
					kbPromptStacked = true
					promptNode = m.VStack(
						untilIn,
						m.HStack(rsnIn, goBtn, cancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 1, L.PaneX))
				} else {
					promptNode = m.HStack(untilIn, rsnIn, goBtn, cancelBtn).Gap(L.GapInline).Style(
						m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX),
					)
				}
			case kbReasonNeedsUntil:
				promptNode = m.HStack(
					m.Input(m.InputProps{
						ID:          "ws-kb-mv-until",
						Value:       &kbReasonUntil,
						Placeholder: "Until (e.g. +30m, +2h, +1d, 2026-05-01 09:00)…",
						Rounded:     m.RadiusNone,
						OnChange:    setKbReasonUntil,
						OnSubmit:    func(string) { submitPromptMove("ws-kb-mv-until") },
						OnKeyDown:   wsEscapeKey(dismissKbPrompt),
						Style:       formInputStyle(th).Grow(1).MinW(0),
					}),
					goBtn,
					cancelBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX))
			default:
				promptNode = m.HStack(
					m.Input(m.InputProps{
						ID:          "ws-kb-mv-reason",
						Value:       &kbReasonText,
						Placeholder: cmp.Or(kbReasonLabel, "Reason") + " (required)…",
						Rounded:     m.RadiusNone,
						OnChange:    setKbReasonText,
						OnSubmit:    func(string) { submitPromptMove("ws-kb-mv-reason") },
						OnKeyDown:   wsEscapeKey(dismissKbPrompt),
						Style:       formInputStyle(th).Grow(1).MinW(0),
					}),
					goBtn,
					cancelBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX))
			}
			footLines = append(footLines, promptNode)
		}
		taskFooter = m.VStack(footLines...).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
	}

	kbChrome := 10
	if len(boardBtns) > 1 {
		bInnerW := 0
		if effW > 0 {
			bInnerW = max(1, effW-2*L.PaneX)
		}
		bRows := max(1, wsWrapTextLines(bInnerW, boardLabels, L.GapTextBtn))
		kbChrome += 2 + (bRows-1)*(1+L.GapWrapY)
	}
	if len(colSummary) > 0 {
		colInnerW := 0
		if effW > 0 {
			colInnerW = max(1, effW-2*L.PaneX)
		}
		colRows := max(1, wsWrapTextLines(colInnerW, colLabels, L.GapTextBtn))
		kbChrome += 2 + (colRows-1)*(1+L.GapWrapY)
	}
	if newTaskOpen {
		kbChrome += 4
		if kbCompactDetail {
			kbChrome += 1 + L.GapBlock
		}
	}
	if stackFooter {
		kbChrome += 1 + (moveBtnRows-1)*(1+L.GapWrapY)
	}
	if kbPromptOpen {
		kbChrome += 3
		if kbPromptStacked {
			kbChrome += 1 + L.GapBlock
		}
	}
	kbErrW := 60
	if effW > 0 {
		kbErrW = max(16, effW-2*L.PaneX)
	}
	kbErrBanner := kanbanErr != "" && len(boards) > 0
	if kbErrBanner {
		kbChrome += wsModalWrappedRows(kanbanErr, kbErrW) + 1
	}
	kbTasksErrBanner := tasksErr != "" && len(boards) > 0 && tasksResp != nil && (!kbErrBanner || tasksErr != kanbanErr)
	if kbTasksErrBanner {
		kbChrome += wsModalWrappedRows(tasksErr, kbErrW) + 1
	}
	kbScrolls := (win.H == 0 && len(tasks) > 10) || (win.H > 0 && len(tasks) > max(1, win.H-kbChrome))
	kbRightPad := max(0, L.PaneX-1)
	kbHdrRightPad := L.PaneX
	if kbScrolls {
		kbRightPad = L.ScrollGap
		kbHdrRightPad = L.ScrollGap + 2
	}

	kbBodyKey := "ws-kb-body"
	var kanbanBody m.Node
	switch {
	case kanbanErr != "" && len(boards) == 0:
		kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
			wsEmptyOrErr(th, false, "", kanbanErr, kanbanUnimpl, ""))
	case (kanbanLoading || tasksLoading) && len(allTasks) == 0:
		kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
			m.Spinner(m.SpinnerProps{Label: "Loading board tasks…"}))
	case len(boards) == 0:
		kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
			m.Text(wsOfflineEmpty(p.app, "No boards"), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	case tasksErr != "" && tasksResp == nil:
		kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
			wsEmptyOrErr(th, false, "", tasksErr, tasksUnimpl, ""))
	case len(tasks) == 0 && kbStatusFilter != "":
		kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
			m.HStack(
				m.Text("No tasks in "+wsCleanLabel(kbStatusFilter), m.NewStyle().FGColor(th.FGSecondary)),
				flushTextBtn("ws-kb-col-clr", "Show all", th.Primary, func() {
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					kbStatusFilterRef.Current.Store("")
					wsUpdateStr(updateKbStatusFilter, func() bool {
						return gate.valid(profGen) && kbStatusFilterRef.Current.Load() == ""
					}, "")
					if len(allTasks) > 0 {
						selTaskIDRef.Current.Store(allTasks[0].GetId())
					} else {
						selTaskIDRef.Current.Store("")
					}
					setSelTaskIdx(0)
					setPendingFocus(&wsPendingFocus{originID: "ws-kb-col-clr", target: "__kb_list__"})
				}),
			).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)),
		)
	case len(tasks) == 0:
		tasksEmptyMsg := "No tasks"
		if tasksResp == nil && wsOffline(p.app) {
			tasksEmptyMsg = wsNotConnectedMsg
		}
		kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
			m.Text(tasksEmptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	default:
		kbBodyKey = fmt.Sprintf("ws-kb-vl-%d", kbListResetGen)
		kanbanBody = m.VirtualList(m.VirtualListProps[*kanbanv1.Row]{
			ID:         "ws-kanban-list",
			Items:      tasks,
			Selected:   &curTaskIdx,
			ItemHeight: 1,
			ItemKey:    func(r *kanbanv1.Row) string { return r.GetId() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect: func(i int, r *kanbanv1.Row) {
				if activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask) {
					return
				}
				setSelTaskIdx(i)
				if r != nil {
					selTaskIDRef.Current.Store(r.GetId())
				}
				clearKbTaskPrompts()
			},
			OnActivate: func(i int, r *kanbanv1.Row) {
				if activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask) {
					return
				}
				setSelTaskIdx(i)
				if r != nil {
					selTaskIDRef.Current.Store(r.GetId())
				}
				openKbTaskModal(r)
			},
			RenderItem: func(r *kanbanv1.Row, _ int, selected, focused bool) m.Node {
				stFG := wsStateColor(th, r.GetStatus())
				titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
				asgnSt := m.NewStyle().W(wsKanbanAssigneeColW).Fixed().FGColor(th.FGSecondary).Truncate()
				prioSt := m.NewStyle().W(wsKanbanPrioColW).Fixed().FGColor(th.FGSecondary).NoWrapText().Truncate()
				if selected {
					if focused {
						if stFG == th.Primary || stFG == th.FGSecondary {
							stFG = th.FGHighlightStrong
						} else {
							stFG = m.Mix(stFG, th.FGHighlightStrong, 0.55)
						}
						titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
						asgnSt = asgnSt.FGColor(th.FGHighlight)
						prioSt = prioSt.FGColor(th.FGHighlight)
					} else {
						if stFG == th.FGSecondary {
							stFG = th.FGSecondaryHover
						} else {
							stFG = selectedAccentFG(th, stFG, true)
						}
						titleSt = titleSt.FGColor(th.FGHighlight).Bold()
						asgnSt = asgnSt.FGColor(th.FGSecondaryHover)
						prioSt = prioSt.FGColor(th.FGSecondaryHover)
					}
				} else {
					switch {
					case r.GetPriority() >= 3:
						prioSt = prioSt.FGColor(th.Error).Bold()
					case r.GetPriority() >= 1:
						prioSt = prioSt.FGColor(th.Warning).Bold()
					}
				}
				stText := cmp.Or(wsCleanLabel(r.GetStatus()), "Open")
				if r.GetLive() {
					stText = "● " + stText
				}
				return listRowFocus(L, th, selected, focused, kbRightPad, m.HStack(
					m.Text(stText, m.NewStyle().W(wsKanbanStatusColW).Fixed().FGColor(stFG).Bold().NoWrapText().Truncate()),
					m.Text(wsKanbanPriorityLabel(r.GetPriority()), prioSt),
					m.Text(cmp.Or(state.CleanText(r.GetTitle()), r.GetId()), titleSt),
					m.Text(cmp.Or(state.CleanText(r.GetAssignee()), "Unassigned"), asgnSt),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
			},
		})
	}

	var kbTaskModal m.Node
	if kbModalOpen && kbModalTaskID != "" {
		renderModalSeq := kbModalSeqRef.Current.Load()
		curModalTask := kbModalResp.GetTask()
		modalBoard := cmp.Or(kbModalBoard, selBoard)
		modalTID := kbModalTaskID
		modInitialLoading := kbModalLoading && !kbModalLoaded
		normEditPrio := cmp.Or(strings.TrimSpace(kbEditPrio), "0")
		detailsUnchanged := curModalTask != nil &&
			strings.TrimSpace(kbEditTitle) == strings.TrimSpace(curModalTask.GetTitle()) &&
			normEditPrio == strconv.Itoa(int(curModalTask.GetPriority())) &&
			kbEditBody == curModalTask.GetBody()
		saveEditTask := func(originID string, disables bool) {
			if modInitialLoading || modalBoard == "" || modalTID == "" || detailsUnchanged {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbModalSeqRef.Current.Load() != renderModalSeq {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Kanban")
				return
			}
			title := strings.TrimSpace(kbEditTitle)
			if title == "" {
				p.app.Notify("warning", "Kanban", "Task title is required.")
				return
			}
			prio := int32(0)
			if rawP := strings.TrimSpace(kbEditPrio); rawP != "" {
				v, err := strconv.ParseInt(rawP, 10, 32)
				if err != nil || v < 0 {
					p.app.Notify("warning", "Kanban", "Priority must be a non-negative whole number.")
					return
				}
				prio = int32(v)
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless("kb:modal:"+modalTID, "save", func(existing string) bool {
				return existing == "kb:move" || existing == "kb:task:"+modalTID
			})
			if !ok {
				return
			}
			if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbModalSeqRef.Current.Load() != renderModalSeq {
				unlock()
				return
			}
			var startEpoch uint64
			if disables {
				startEpoch = modalFocusEpoch.capture(originID)
			}
			modalSeq := renderModalSeq
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			mutSeq := kbModalLoadSeqRef.Current.Add(1)
			keepMut := func() bool {
				return kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq && gate.valid(profGen)
			}
			wsUpdateBool(updateKbModalLoading, keepMut, false)
			submittedTitle := kbEditTitle
			bodyVal := kbEditBody
			submittedPrio := kbEditPrio
			go func() {
				defer unlock()
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) || kbModalSeqRef.Current.Load() != modalSeq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Save(ctx, &kanbanv1.SaveRequest{
					Profile:  reqProfile,
					Board:    modalBoard,
					Id:       modalTID,
					Title:    &title,
					Body:     &bodyVal,
					Priority: &prio,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq {
						if resp != nil {
							updateKbModalResp(func(cur *kanbanv1.TaskResponse) *kanbanv1.TaskResponse {
								if !keepMut() {
									return cur
								}
								return resp
							})
							wsUpdateErr(updateKbModalErr, keepMut, "", false)
							wsUpdateBool(updateKbModalLoaded, keepMut, true)
							if tk := resp.GetTask(); tk != nil {
								nextTitle := tk.GetTitle()
								nextPrio := strconv.Itoa(int(tk.GetPriority()))
								nextBody := tk.GetBody()
								titleVer := nextWsStateSeq.Add(1)
								updateKbEditTitle(func(cur wsStrState) wsStrState {
									if keepMut() && cur.val == submittedTitle {
										return wsStrState{seq: titleVer, val: nextTitle}
									}
									return cur
								})
								prioVer := nextWsStateSeq.Add(1)
								updateKbEditPrio(func(cur wsStrState) wsStrState {
									if keepMut() && cur.val == submittedPrio {
										return wsStrState{seq: prioVer, val: nextPrio}
									}
									return cur
								})
								bodyVer := nextWsStateSeq.Add(1)
								updateKbEditBody(func(cur wsStrState) wsStrState {
									if keepMut() && cur.val == bodyVal {
										return wsStrState{seq: bodyVer, val: nextBody}
									}
									return cur
								})
							}
						}
						if disables && modalFocusEpoch.canFocus(startEpoch) {
							setPendingKbModalFocus(modalSeq, profGen, startEpoch, "ws-kb-mod-title")
						}
					}
					reloadKanban(profGen)
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Task saved."))
				} else {
					wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					if kbModalSeqRef.Current.Load() == modalSeq {
						wsMarkMutationRollbackResync(updateKbModalRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}
			}()
		}
		assignModalTask := func(originID string, disables bool) {
			if modInitialLoading || modalBoard == "" || modalTID == "" {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbModalSeqRef.Current.Load() != renderModalSeq {
				return
			}
			submittedAssignee := kbEditAssignee
			assignee := strings.TrimSpace(submittedAssignee)
			if curModalTask != nil && assignee == strings.TrimSpace(curModalTask.GetAssignee()) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Kanban")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless("kb:modal:"+modalTID, "assign", func(existing string) bool {
				return existing == "kb:move" || existing == "kb:task:"+modalTID
			})
			if !ok {
				return
			}
			if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbModalSeqRef.Current.Load() != renderModalSeq {
				unlock()
				return
			}
			var startEpoch uint64
			if disables {
				startEpoch = modalFocusEpoch.capture(originID)
			}
			modalSeq := renderModalSeq
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			mutSeq := kbModalLoadSeqRef.Current.Add(1)
			keepMut := func() bool {
				return kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq && gate.valid(profGen)
			}
			wsUpdateBool(updateKbModalLoading, keepMut, false)
			go func() {
				defer unlock()
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) || kbModalSeqRef.Current.Load() != modalSeq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Assign(ctx, &kanbanv1.AssignRequest{
					Profile:  reqProfile,
					Board:    modalBoard,
					Id:       modalTID,
					Assignee: assignee,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq {
						if resp != nil {
							updateKbModalResp(func(cur *kanbanv1.TaskResponse) *kanbanv1.TaskResponse {
								if !keepMut() {
									return cur
								}
								return resp
							})
							wsUpdateErr(updateKbModalErr, keepMut, "", false)
							wsUpdateBool(updateKbModalLoaded, keepMut, true)
							if tk := resp.GetTask(); tk != nil {
								nextAssignee := tk.GetAssignee()
								asgnVer := nextWsStateSeq.Add(1)
								updateKbEditAssignee(func(cur wsStrState) wsStrState {
									if keepMut() && cur.val == submittedAssignee {
										return wsStrState{seq: asgnVer, val: nextAssignee}
									}
									return cur
								})
							}
						}
						if disables && modalFocusEpoch.canFocus(startEpoch) {
							setPendingKbModalFocus(modalSeq, profGen, startEpoch, "ws-kb-mod-assign-in")
						}
					}
					reloadKanban(profGen)
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Assignee updated."))
				} else {
					wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					if kbModalSeqRef.Current.Load() == modalSeq {
						wsMarkMutationRollbackResync(updateKbModalRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}
			}()
		}
		postModalComment := func(originID string, disables bool) {
			if modInitialLoading {
				return
			}
			submittedComment := kbCommentText
			txt := strings.TrimSpace(submittedComment)
			if modalBoard == "" || modalTID == "" || txt == "" {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbModalSeqRef.Current.Load() != renderModalSeq {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Kanban")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless("kb:modal:"+modalTID, "comment", func(existing string) bool {
				return existing == "kb:move" || existing == "kb:task:"+modalTID
			})
			if !ok {
				return
			}
			if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || kbModalSeqRef.Current.Load() != renderModalSeq {
				unlock()
				return
			}
			var startEpoch uint64
			if disables {
				startEpoch = modalFocusEpoch.capture(originID)
			}
			modalSeq := renderModalSeq
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			mutSeq := kbModalLoadSeqRef.Current.Add(1)
			keepMut := func() bool {
				return kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq && gate.valid(profGen)
			}
			wsUpdateBool(updateKbModalLoading, keepMut, false)
			go func() {
				defer unlock()
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) || kbModalSeqRef.Current.Load() != modalSeq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Comment(ctx, &kanbanv1.CommentRequest{
					Profile: reqProfile,
					Board:   modalBoard,
					Id:      modalTID,
					Text:    txt,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq {
						if resp != nil {
							updateKbModalResp(func(cur *kanbanv1.TaskResponse) *kanbanv1.TaskResponse {
								if !keepMut() {
									return cur
								}
								return resp
							})
							wsUpdateErr(updateKbModalErr, keepMut, "", false)
							wsUpdateBool(updateKbModalLoaded, keepMut, true)
						}
						updateKbCommentText(func(cur string) string {
							if kbModalSeqRef.Current.Load() == modalSeq && kbModalLoadSeqRef.Current.Load() == mutSeq && gate.valid(profGen) && cur == submittedComment {
								return ""
							}
							return cur
						})
						if disables && modalFocusEpoch.canFocus(startEpoch) {
							setPendingKbModalFocus(modalSeq, profGen, startEpoch, "ws-kb-mod-cm-in")
						}
					}
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Comment added."))
				} else if kbModalSeqRef.Current.Load() == modalSeq {
					wsMarkMutationRollbackResync(updateKbModalRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}

		modBusy := busy.has("kb:modal:"+modalTID) || busy.has("kb:move") || busy.has("kb:task:"+modalTID)
		var modLines []m.Node
		if kbModalLoading && kbModalResp == nil {
			modLines = append(modLines, m.Spinner(m.SpinnerProps{Label: "Loading task…"}).Key("ws-kb-mod-loading"))
		}
		if kbModalErr != "" {
			modLines = append(modLines, m.Text(kbModalErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ws-kb-mod-err"))
		}
		if curModalTask != nil {
			metaParts := []string{
				cmp.Or(wsCleanLabel(curModalTask.GetStatus()), "Open"),
				wsKanbanPriorityLabel(curModalTask.GetPriority()),
			}
			if cr := wsFormatTime(curModalTask.GetCreated()); cr != "" {
				metaParts = append(metaParts, "created "+cr)
			}
			if unt := wsFormatTime(curModalTask.GetUntil()); unt != "" {
				metaParts = append(metaParts, "until "+unt)
			}
			if ws := state.CleanText(curModalTask.GetWorkspace()); ws != "" {
				metaParts = append(metaParts, "workspace "+ws)
			}
			if br := state.CleanText(curModalTask.GetBranch()); br != "" {
				metaParts = append(metaParts, "branch "+br)
			}
			modLines = append(modLines, m.HStack(
				statusTag(th, cmp.Or(wsCleanLabel(curModalTask.GetStatus()), "Open"), wsStateColor(th, curModalTask.GetStatus())),
				m.Text(strings.Join(metaParts[1:], " · "), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ws-kb-mod-meta"))
			if errTxt := state.CleanText(curModalTask.GetLastError()); errTxt != "" {
				modLines = append(modLines, m.Text("Error: "+errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ws-kb-mod-last-err"))
			}
			if resTxt := state.CleanText(curModalTask.GetResult()); resTxt != "" {
				modLines = append(modLines, m.Text("Result: "+wsOneLineSummary(resTxt), m.NewStyle().FGColor(th.Success).WrapMode(m.WrapWord)).Key("ws-kb-mod-result"))
			}
		}

		modInnerW := modalInnerW(L.DialogAuthW, win.W)
		editPrioLbl, editPrioCol := wsKanbanPriorityHint(th, kbEditPrio)
		modTitleIn := m.Input(m.InputProps{
			ID: "ws-kb-mod-title", Value: &kbEditTitle, Placeholder: "Task title…",
			Rounded: m.RadiusNone, OnChange: setKbEditTitle,
			OnSubmit: func(string) { saveEditTask("ws-kb-mod-title", false) },
			Style:    formInputStyle(th).WPct(100),
		})
		modPrioLbl := m.Text("Priority (0-3):", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
		modPrioIn := m.Input(m.InputProps{
			ID: "ws-kb-mod-prio", Value: &kbEditPrio, Placeholder: "0",
			Rounded: m.RadiusNone, OnChange: setKbEditPrio,
			OnSubmit: func(string) { saveEditTask("ws-kb-mod-prio", false) },
			Style:    formInputStyle(th).W(wsKanbanPrioInputW).Fixed(),
		})
		modPrioHint := m.Text(editPrioLbl, m.NewStyle().W(wsKanbanPrioColW).Fixed().FGColor(editPrioCol).NoWrapText().Truncate())
		modTitlePrioNode := m.VStack(
			modTitleIn,
			m.HStack(modPrioLbl, modPrioIn, modPrioHint).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		detailsGrp := wsFormFieldGroup(microLabel(th, "Details"),
			modTitlePrioNode,
			m.Box(m.Props{
				Style:          m.NewStyle().WPct(100).Fixed().PadTRBL(1, 0, 0, 0),
				OnFocusCapture: func(*m.FocusEvent) { setKbEditBodyFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setKbEditBodyFocused(false) },
			}, framedTextArea(th, kbEditBodyFocused, 3, m.TextAreaProps{
				ID:          "ws-kb-mod-body",
				Value:       &kbEditBody,
				Placeholder: "Task details and acceptance criteria…",
				MinRows:     3,
				MaxRows:     3,
				SoftWrap:    true,
				OnChange:    setKbEditBody,
			})),
			m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
				m.HStack(
					uiBtnLoading("ws-kb-mod-save", "Save Task", m.ButtonSolid, m.RolePrimary, modBusy || modInitialLoading || strings.TrimSpace(kbEditTitle) == "" || editPrioLbl == "Invalid" || detailsUnchanged, busy.is("kb:modal:"+modalTID, "save"), func() { saveEditTask("ws-kb-mod-save", true) }),
				).Gap(L.GapInline),
			),
		)

		assignUnchanged := curModalTask != nil && strings.TrimSpace(kbEditAssignee) == strings.TrimSpace(curModalTask.GetAssignee())
		assignBtnLbl := "Assign"
		if curModalTask != nil && strings.TrimSpace(curModalTask.GetAssignee()) != "" && strings.TrimSpace(kbEditAssignee) == "" {
			assignBtnLbl = "Unassign"
		}
		assignGrp := wsFormFieldGroup(microLabel(th, "Assignment"),
			m.HStack(
				m.Input(m.InputProps{
					ID: "ws-kb-mod-assign-in", Value: &kbEditAssignee, Placeholder: "Assignee profile (blank to unassign)",
					Rounded: m.RadiusNone, OnChange: setKbEditAssignee,
					OnSubmit: func(string) { assignModalTask("ws-kb-mod-assign-in", false) },
					Style:    formInputStyle(th).Grow(1).MinW(0),
				}),
				uiBtnLoading("ws-kb-mod-assign-go", assignBtnLbl, m.ButtonFlat, m.RolePrimary, modBusy || modInitialLoading || assignUnchanged, busy.is("kb:modal:"+modalTID, "assign"), func() { assignModalTask("ws-kb-mod-assign-go", true) }),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)

		comments := kbModalResp.GetComments()
		var cmBodyRows []m.Node
		if len(comments) == 0 {
			cmBodyRows = append(cmBodyRows, m.Text("No comments yet", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-kb-mod-cm-empty"))
		}
		for idx, cm := range comments {
			who := cmp.Or(state.CleanText(cm.GetAuthor()), "Note")
			when := wsFormatTime(cm.GetAt())
			hdr := who
			if when != "" {
				hdr += " · " + when
			}
			cmSt := m.NewStyle().WPct(100)
			if idx > 0 {
				cmSt = cmSt.PadTRBL(1, 0, 0, 0)
			}
			cmBodyRows = append(cmBodyRows, m.VStack(
				m.Text(hdr, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				m.Text(state.CleanText(cm.GetBody()), m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			).Gap(0).Style(cmSt).Key(fmt.Sprintf("kbcm-%d", cm.GetId())))
		}
		cmBodyRows = append(cmBodyRows, m.Box(m.Props{Key: "ws-kb-mod-cm-form", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.HStack(
				m.Input(m.InputProps{
					ID: "ws-kb-mod-cm-in", Value: &kbCommentText, Placeholder: "Add a comment…",
					Rounded: m.RadiusNone, OnChange: setKbCommentText,
					OnSubmit: func(string) { postModalComment("ws-kb-mod-cm-in", false) },
					Style:    formInputStyle(th).Grow(1).MinW(0),
				}),
				uiBtnLoading("ws-kb-mod-cm-go", "Comment", m.ButtonFlat, m.RolePrimary, modBusy || modInitialLoading || strings.TrimSpace(kbCommentText) == "", busy.is("kb:modal:"+modalTID, "comment"), func() { postModalComment("ws-kb-mod-cm-go", true) }),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		))
		commentsGrp := wsFormFieldGroup(wsKeyNode("ws-kb-mod-cm-lbl", microLabel(th, fmt.Sprintf("Comments (%d)", len(comments)))), cmBodyRows...)

		modLines = append(modLines,
			wsKeyNode("ws-kb-mod-details", detailsGrp),
			m.Divider().Key("ws-kb-mod-div-1"),
			wsKeyNode("ws-kb-mod-assign", assignGrp),
			m.Divider().Key("ws-kb-mod-div-2"),
			wsKeyNode("ws-kb-mod-comments", commentsGrp),
		)

		modAvailH := modalMaxBodyH(win.H, true, true)
		modScrollH := modAvailH
		cmEstRows := 1
		if len(comments) > 0 {
			cmEstRows = 0
			for idx, cm := range comments {
				if idx > 0 {
					cmEstRows++
				}
				cmEstRows += 1 + wsModalWrappedRows(state.CleanText(cm.GetBody()), modInnerW)
			}
		}
		modEst := (11 + L.GapBlock) + 1 + 2 + 1 + (3 + cmEstRows)
		if kbModalLoading && kbModalResp == nil {
			modEst++
		}
		if kbModalErr != "" {
			modEst += wsModalWrappedRows(kbModalErr, modInnerW)
		}
		if curModalTask != nil {
			modEst++
			if errTxt := state.CleanText(curModalTask.GetLastError()); errTxt != "" {
				modEst += wsModalWrappedRows("Error: "+errTxt, modInnerW)
			}
			if resTxt := state.CleanText(curModalTask.GetResult()); resTxt != "" {
				modEst += wsModalWrappedRows("Result: "+wsOneLineSummary(resTxt), modInnerW)
			}
		}
		modEst += max(0, len(modLines)-1)
		modScrolls := modEst > modAvailH
		modRightPad := 0
		if modScrolls {
			modRightPad = L.ScrollGap
		}
		onModalFocusCapture := func(ev *m.FocusEvent) {
			modalFocusEpoch.onFocusCapture(ev)
		}
		onModalBlurCapture := func(ev *m.FocusEvent) {
			if ev != nil && ev.RelatedTarget != nil && strings.HasPrefix(ev.RelatedTarget.ID(), "ws-kb-mod-") {
				return
			}
			modalFocusEpoch.onBlurCapture(ev)
		}
		modBody := m.Box(m.Props{
			Style:          m.NewStyle().WPct(100).MaxH(modScrollH).Grow(1).MinH(0).Col().BGColor(th.BG),
			OnFocusCapture: onModalFocusCapture,
			OnBlurCapture:  onModalBlurCapture,
		}, m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("ws-kb-mod-scroll", modScrolls),
			Focusable: modScrolls,
			HandleRef: kbModScrollRef,
			Style:     m.NewStyle().WPct(100).MaxH(modScrollH).Grow(1).MinH(0),
		}, m.VStack(modLines...).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(0, modRightPad, 0, 0))))

		modHintBudget := modInnerW - L.GapCol - (m.StringWidth("Close") + 4)
		modHint := "esc close"
		for _, cand := range []string{"tab focus · esc close", "esc close"} {
			if m.StringWidth(cand) <= modHintBudget {
				modHint = cand
				break
			}
		}
		modFooter := m.Box(m.Props{
			Style:          m.NewStyle().WPct(100).BGColor(th.BG),
			OnFocusCapture: onModalFocusCapture,
			OnBlurCapture:  onModalBlurCapture,
		}, modalFooter(L, th, modHint,
			uiBtn("ws-kb-mod-close", "Close", m.ButtonFlat, m.RoleDefault, false, closeKbModal),
		))

		boardDisplay := modalBoard
		for _, bd := range boards {
			if bd.GetSlug() == modalBoard {
				boardDisplay = cmp.Or(state.CleanText(bd.GetName()), modalBoard)
				break
			}
		}
		modTitle := "Task #" + modalTID
		modSub := "Board: " + boardDisplay
		if curModalTask != nil && state.CleanText(curModalTask.GetTitle()) != "" {
			modTitle = state.CleanText(curModalTask.GetTitle())
		}
		if mNode := uiModal(true, modTitle, modSub, L.DialogAuthW, win.W, win.H, modFooter, closeKbModal, modBody); mNode != nil {
			kbTaskModal = wsKeyed("ws-kb-task-modal", mNode)
		}
	}

	kbTitle := wsMicroCountLabel("Kanban", len(boards))
	if len(boards) == 1 {
		bTitle := cmp.Or(state.CleanText(boards[0].GetName()), boards[0].GetSlug())
		bCount := boards[0].GetTotal()
		if kbCompactDetail {
			kbTitle = fmt.Sprintf("%s (%d)", bTitle, bCount)
		} else {
			kbTitle = fmt.Sprintf("Kanban · %s (%d)", bTitle, bCount)
		}
	}
	kbArchLbl := "◦ Archived"
	kbArchVar := m.ButtonText
	kbArchRole := m.RoleDefault
	if kbShowArchived {
		kbArchLbl = "● Archived"
		kbArchVar = m.ButtonFlat
		kbArchRole = m.RolePrimary
	}
	kbDispatchBusy := busy.has("kb:dispatch")
	var kbNewBtn m.Node
	if !newTaskOpen {
		kbNewBtn = wsKeyNode("ws-kb-new", uiBtn("ws-kb-new", "+ Task", m.ButtonSolid, m.RolePrimary, selBoard == "" || confirmDelTaskBusy, func() {
			if activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask) {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			clearKbTaskPrompts()
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			needKbListFocusRef.Current.Store(false)
			kbNewFormInstRef.Current.Add(1)
			setNewTaskOpen(true)
		}))
	}
	kbRight := wsHeaderWithRefresh(L, th,
		refreshBtn("ws-kb-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Kanban")
				return
			}
			reloadKanban(0)
		}),
		wsKeyNode("ws-kb-arch-tog", uiBtn("ws-kb-arch-tog", kbArchLbl, kbArchVar, kbArchRole, selBoard == "" || confirmDelTaskBusy, func() {
			if selBoard == "" || (activeKbConfirmDel && busy.hasLive("kb:task:"+kbConfirmDelTask)) {
				return
			}
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Kanban")
				return
			}
			boardSelMu.Lock()
			targetBoard := selBoardRef.Current.Load()
			if targetBoard == "" {
				boardSelMu.Unlock()
				return
			}
			profGen, selSeq, ok := gate.begin(0, kanbanSeqRef.Current)
			if !ok {
				boardSelMu.Unlock()
				return
			}
			prev := kbLoadedArchivedRef.Current.Load()
			next := !kbShowArchivedRef.Current.Load()
			kbShowArchivedRef.Current.Store(next)
			boardSelMu.Unlock()
			wsUpdateBool(updateKbShowArchived, func() bool {
				return gate.valid(profGen) && kbShowArchivedRef.Current.Load() == next
			}, next)
			stillCurrent := func() bool {
				return gate.valid(profGen) && kanbanSeqRef.Current.Load() == selSeq && selBoardRef.Current.Load() == targetBoard
			}
			if !stillCurrent() {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			needKbCreatedFocusRef.Current.Store(false)
			kbCreatedWaitSeqRef.Current.Store(0)
			needKbListFocusRef.Current.Store(false)
			if !next && stillCurrent() {
				if curFlt := kbStatusFilterRef.Current.Load(); strings.EqualFold(curFlt, "archived") && kbStatusFilterRef.Current.CompareAndSwap(curFlt, "") {
					wsUpdateStr(updateKbStatusFilter, func() bool {
						return gate.valid(profGen) && selBoardRef.Current.Load() == targetBoard && kbStatusFilterRef.Current.Load() == ""
					}, "")
					selTaskIDRef.Current.Store("")
					wsUpdateInt(updateSelTaskIdx, stillCurrent, 0)
				}
			}
			clearKbTaskPromptsIf(stillCurrent)
			if stillCurrent() {
				loadKanbanTasksWithSeq(targetBoard, next, settledBoardSeq(), profGen, selSeq, &prev)
			}
		})),
		wsKeyNode("ws-kb-dispatch", uiBtnLoading("ws-kb-dispatch", "Dispatch", m.ButtonFlat, m.RolePrimary, selBoard == "" || kbDispatchBusy || len(allTasks) == 0, kbDispatchBusy, func() {
			if selBoard == "" || len(allTasks) == 0 {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Kanban")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock("kb:dispatch", "dispatch")
			if !ok {
				return
			}
			board := selBoard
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
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Dispatch(ctx, &kanbanv1.DispatchRequest{
					Profile: reqProfile, Board: board,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Dispatch completed."))
					if reloadKanban(profGen, unlock) > 0 {
						handedOff = true
					}
				} else {
					wsMarkMutationRollbackResync(updateKbRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		})),
		kbNewBtn,
	)

	kbChildren := []m.Node{
		wsKeyNode("ws-kb-hdr", paneHeader(L, th, wsPaneTitle(th, kbTitle), kbRight)),
	}
	if len(boardBtns) > 1 {
		kbChildren = append(kbChildren,
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)}, wrapTextActionRow(L, boardBtns...)).Key("ws-kb-boards"),
			m.Divider().Key("ws-kb-boards-div"),
		)
	}
	if len(colSummary) > 0 {
		kbChildren = append(kbChildren,
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)}, wrapTextActionRow(L, colSummary...)).Key("ws-kb-cols"),
			m.Divider().Key("ws-kb-cols-div"),
		)
	}
	if newTaskOpen {
		newPrioLbl, newPrioCol := wsKanbanPriorityHint(th, newTaskPrio)
		titleSt := formInputStyle(th).Grow(1).MinW(0)
		if kbCompactDetail {
			titleSt = formInputStyle(th).WPct(100)
		}
		titleIn := m.Input(m.InputProps{
			ID: "ws-kb-new-title", Value: &newTaskTitle, Placeholder: "New task title…",
			Rounded: m.RadiusNone, OnChange: setNewTaskTitle,
			OnSubmit:  func(string) { createTask("ws-kb-new-title") },
			OnKeyDown: wsEscapeKey(cancelNewTask),
			Style:     titleSt,
		})
		prioLblNode := m.Text("Priority (0-3):", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
		prioIn := m.Input(m.InputProps{
			ID: "ws-kb-new-prio", Value: &newTaskPrio, Placeholder: "0",
			Rounded: m.RadiusNone, OnChange: setNewTaskPrio,
			OnSubmit:  func(string) { createTask("ws-kb-new-prio") },
			OnKeyDown: wsEscapeKey(cancelNewTask),
			Style:     formInputStyle(th).W(wsKanbanPrioInputW).Fixed(),
		})
		prioHintNode := m.Text(newPrioLbl, m.NewStyle().W(wsKanbanPrioColW).Fixed().FGColor(newPrioCol).NoWrapText().Truncate())
		createBtn := uiBtnLoading("ws-kb-new-go", "Create", m.ButtonSolid, m.RolePrimary, kbTaskSaving || strings.TrimSpace(newTaskTitle) == "" || newPrioLbl == "Invalid", kbTaskSaving, func() { createTask("ws-kb-new-go") })
		cancelBtn := uiBtn("ws-kb-new-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, kbTaskSaving, cancelNewTask)
		var newTaskForm m.Node
		if kbCompactDetail {
			newTaskForm = m.VStack(
				titleIn,
				m.HStack(
					prioLblNode,
					prioIn,
					prioHintNode,
					m.Spacer(),
					createBtn,
					cancelBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 1, L.PaneX)).Key("ws-kb-new-form")
		} else {
			newTaskForm = m.HStack(
				titleIn,
				prioLblNode,
				prioIn,
				prioHintNode,
				createBtn,
				cancelBtn,
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX)).Key("ws-kb-new-form")
		}
		kbChildren = append(kbChildren, newTaskForm, m.Divider().Key("ws-kb-new-form-div"))
	}
	if kbErrBanner {
		kbChildren = append(kbChildren,
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)},
				wsEmptyOrErr(th, false, "", kanbanErr, kanbanUnimpl, "")).Key("ws-kb-err"),
			m.Divider().Key("ws-kb-err-div"),
		)
	}
	if kbTasksErrBanner {
		kbChildren = append(kbChildren,
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)},
				wsEmptyOrErr(th, false, "", tasksErr, tasksUnimpl, "")).Key("ws-kb-tasks-err"),
			m.Divider().Key("ws-kb-tasks-err-div"),
		)
	}
	if len(tasks) > 0 {
		kbChildren = append(kbChildren,
			m.HStack(
				m.Text("Status", m.NewStyle().W(wsKanbanStatusColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text("Priority", m.NewStyle().W(wsKanbanPrioColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text("Task", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text("Assignee", m.NewStyle().W(wsKanbanAssigneeColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, kbHdrRightPad, 0, L.PaneX)).Key("ws-kb-col-hdr"),
			m.Divider().Key("ws-kb-col-hdr-div"),
		)
	}
	kbChildren = append(kbChildren, wsKeyed(kbBodyKey, kanbanBody))
	if taskFooter != nil {
		kbChildren = append(kbChildren, wsKeyNode("ws-kb-footer", taskFooter))
	}
	if kbTaskModal != nil {
		kbChildren = append(kbChildren, kbTaskModal)
	}

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if kbModalOpen || anyUIModalOpen() {
			return nil
		}
		kbInitialPending := kanbanLoading || tasksLoading || (p.app.Client() != nil && kanbanErr == "" && tasksErr == "" && (kanbanBoardsSeqRef.Current.Load() == 0 || kanbanDoneSeqRef.Current.Load() < kanbanBoardsSeqRef.Current.Load()))
		if kbInitialPending {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(kbPrimaryFocus())
		}
		return nil
	}, p.focusSeq, kanbanLoading, tasksLoading, boardsResp, tasksResp, kanbanErr, tasksErr, hasVisibleKbTasks, selBoard, newTaskOpen, activeKbReasonOpen, kbReasonNeedsUntil, kbDone.tick, kbModalOpen, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if kbModalOpen || anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		switch pf.waitKey {
		case "kanban":
			if pf.waitSeq > 0 {
				if kbDone.ok < pf.waitSeq {
					if kbDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if kanbanDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if kanbanLoading || tasksLoading {
				return nil
			}
		case "kanban_settle":
			if pf.waitSeq > 0 {
				if (kbDone.ok < pf.waitSeq && kbDone.err < pf.waitSeq) || kanbanDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if kanbanLoading || tasksLoading {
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
		if target == "__kb_list__" {
			target = kbPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, kanbanLoading, tasksLoading, tasksResp, hasVisibleKbTasks, selBoard, kbStatusFilter, newTaskOpen, busy.tick, kbDone.tick, kbModalOpen, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if kbModalOpen || anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		pf := pendingConfirmFocusRef.Current.Load()
		if pf == nil || pf.focusID == "" || activeKbConfirmDel {
			return nil
		}
		if !pendingConfirmFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		target := pf.focusID
		if target == "__kb_list__" || !mountedKbBtns[target] {
			target = kbPrimaryFocus()
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, kbConfirmDelTask, activeKbConfirmDel, confirmDelTaskBusy, hasVisibleKbTasks, selBoard, newTaskOpen, activeKbReasonOpen, kbReasonNeedsUntil, kbModalOpen, busy.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			exempt := wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if !exempt && ev != nil && ev.RelatedTarget != nil {
				targetID := ""
				if ev.Target != nil {
					targetID = ev.Target.ID()
				}
				if targetID != "ws-kb-new-cancel" && targetID != "ws-kb-new-go" && targetID != "ws-kb-mv-reason-cancel" && targetID != "ws-kb-mv-reason-go" && targetID != "ws-kb-col-clr" {
					needKbCreatedFocusRef.Current.Store(false)
					kbCreatedWaitSeqRef.Current.Store(0)
					needKbListFocusRef.Current.Store(false)
				}
			}
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
			if ev != nil && ev.Target != nil {
				setKbListFocused(ev.Target.ID() == "ws-kanban-list")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				if !kbModalOpen {
					needKbCreatedFocusRef.Current.Store(false)
					kbCreatedWaitSeqRef.Current.Store(0)
					needKbListFocusRef.Current.Store(false)
					needKbModalCloseFocusRef.Current.Store(false)
				}
				setKbListFocused(false)
			}
		},
	}, kbChildren...)
})

// =============================================================================
// Automation: Webhooks
// =============================================================================

var wsWebhooksComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	whDone, updateWhDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	deliver := useWsDeliverPicker(c, p.app, p.profile, p.linkRev, gate)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	hooksResp, updateHooksResp := m.UseUpdater(c, (*webhooksv1.ListResponse)(nil))
	setHooksResp := func(v *webhooksv1.ListResponse) {
		updateHooksResp(func(*webhooksv1.ListResponse) *webhooksv1.ListResponse { return v })
	}
	hooksLoadingState, updateHooksLoading := m.UseUpdater(c, wsBoolState{})
	hooksLoading := hooksLoadingState.val
	setHooksLoading := func(v bool) { wsUpdateBool(updateHooksLoading, nil, v) }
	hooksErrState, updateHooksErr := m.UseUpdater(c, wsErrState{})
	hooksErr, hooksUnimpl := hooksErrState.err, hooksErrState.unimpl
	whListSeqRef := m.UseRef(c, &atomic.Uint64{})
	whListDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	whUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	whRollbackResyncState, updateWhRollbackResync := m.UseUpdater(c, wsBoolState{})
	whRollbackResync := whRollbackResyncState.val
	whDelivRollbackResyncState, updateWhDelivRollbackResync := m.UseUpdater(c, wsBoolState{})
	whDelivRollbackResync := whDelivRollbackResyncState.val
	whDeliveries, updateWhDeliveries := m.UseUpdater(c, wsWhDeliveriesState{})
	setWhDeliveries := func(v wsWhDeliveriesState) {
		updateWhDeliveries(func(wsWhDeliveriesState) wsWhDeliveriesState { return v })
	}
	whDelivLoadingState, updateWhDelivLoading := m.UseUpdater(c, wsBoolState{})
	whDelivLoading := whDelivLoadingState.val
	setWhDelivLoading := func(v bool) { wsUpdateBool(updateWhDelivLoading, nil, v) }
	selWebhookState, updateSelWebhook := m.UseUpdater(c, wsStrState{})
	selWebhook := selWebhookState.val
	setSelWebhook := func(v string) { wsUpdateStr(updateSelWebhook, nil, v) }
	selWebhookRef := m.UseRef(c, &wsAtomicString{})
	whSelMu := m.UseRef(c, &sync.Mutex{}).Current
	whSeqRef := m.UseRef(c, &atomic.Uint64{})
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	whNarrowScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	whLeftScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	whRightScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, whNarrowScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, whLeftScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, whRightScrollRef, selWebhook, p.profile, profileSwitchSeq)
	type wsNewWhFormState struct {
		open    bool
		name    string
		events  string
		prompt  string
		deliver string
		saving  bool
	}
	newWhForm, updateNewWhForm := m.UseUpdater(c, wsNewWhFormState{})
	newWhOpen := newWhForm.open
	newWhName := newWhForm.name
	newWhEvents := newWhForm.events
	newWhPrompt := newWhForm.prompt
	newWhDeliver := newWhForm.deliver
	newWhSaving := newWhForm.saving
	setNewWhOpen := func(v bool) {
		updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState { cur.open = v; return cur })
	}
	setNewWhName := func(v string) {
		updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState { cur.name = v; return cur })
	}
	setNewWhEvents := func(v string) {
		updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState { cur.events = v; return cur })
	}
	setNewWhPrompt := func(v string) {
		updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState { cur.prompt = v; return cur })
	}
	setNewWhDeliver := func(v string) {
		updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState { cur.deliver = v; return cur })
	}
	setNewWhSaving := func(v bool) {
		updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState { cur.saving = v; return cur })
	}
	whFormInstRef := m.UseRef(c, &atomic.Uint64{})
	whRotated, updateWhRotated := m.UseUpdater(c, wsWhRotatedSecret{})
	setWhRotated := func(v wsWhRotatedSecret) {
		v.seq = nextWsStateSeq.Add(1)
		updateWhRotated(func(wsWhRotatedSecret) wsWhRotatedSecret { return v })
	}
	whRotatedName := whRotated.name
	whRotatedSecret := whRotated.secret
	confirmDelWhState, updateConfirmDelWh := m.UseUpdater(c, wsConfirmTarget{})
	confirmDelWh := confirmDelWhState.target
	setConfirmDelWh := func(target, returnID string) {
		updateConfirmDelWh(func(wsConfirmTarget) wsConfirmTarget {
			return wsConfirmTarget{target: target, returnID: returnID}
		})
	}
	lastProfileRef := m.UseRef(c, p.profile)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)

	needWhFocusRef := m.UseRef(c, &atomic.Bool{})
	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	whLeftScrollsRef := m.UseRef(c, false)
	whScrollsRef := m.UseRef(c, false)
	firstWhBtnRef := m.UseRef(c, &wsAtomicString{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateWhDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	whCreating := newWhSaving || busy.has("wh:create")
	closeNewWhWithFocus := func(wantFocus bool) {
		whFormInstRef.Current.Add(1)
		if wantFocus {
			needWhFocusRef.Current.Store(true)
		}
		setNewWhOpen(false)
	}
	closeNewWh := func() { closeNewWhWithFocus(true) }
	cancelNewWh := func() {
		if newWhSaving || busy.hasLive("wh:create") {
			return
		}
		closeNewWh()
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			whUnlocks.clear()
			whListSeqRef.Current.Add(1)
			whSelMu.Lock()
			selWebhookRef.Current.Store("")
			whSeqRef.Current.Add(1)
			whSelMu.Unlock()
			whFormInstRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	loadWebhookDeliveriesWithSeq := func(hookName string, profGen, seq uint64) {
		keepDeliv := func() bool {
			return whSeqRef.Current.Load() == seq && gate.valid(profGen) && selWebhookRef.Current.Load() == hookName
		}
		cli := p.app.Client()
		if cli == nil {
			updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
				if !keepDeliv() {
					return cur
				}
				if cur.hook != hookName {
					return wsWhDeliveriesState{hook: hookName}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			wsUpdateBool(updateWhDelivLoading, keepDeliv, false)
			wsUpdateBool(updateWhDelivRollbackResync, keepDeliv, false)
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepDeliv() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
					if !keepDeliv() || cur.hook == hookName {
						return cur
					}
					return wsWhDeliveriesState{hook: hookName}
				})
				wsUpdateBool(updateWhDelivLoading, keepDeliv, false)
				wsUpdateBool(updateWhDelivRollbackResync, keepDeliv, true)
			}
			return
		}
		keepDelivStable := func() bool {
			return keepDeliv() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateWhDelivLoading, keepDeliv, true)
		if keepDeliv() {
			updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
				if !keepDelivStable() {
					return cur
				}
				if cur.hook != hookName {
					return wsWhDeliveriesState{hook: hookName}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
		}
		go func() {
			loadDone := false
			defer func() {
				if whSeqRef.Current.Load() == seq && gate.valid(profGen) {
					if wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateWhDelivLoading, keepDeliv, false)
					}
					wsSetRollbackResync(updateWhDelivRollbackResync, keepDeliv, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, loadDone)
				}
			}()
			if !keepDelivStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Deliveries(ctx, &webhooksv1.DeliveriesRequest{
				Profile: reqProfile,
				Name:    hookName,
			})
			if !keepDelivStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
					if !keepDelivStable() {
						return cur
					}
					var prevItems []*webhooksv1.Delivery
					prevLoaded := false
					if cur.hook == hookName {
						prevItems = cur.items
						prevLoaded = cur.loaded
					}
					return wsWhDeliveriesState{hook: hookName, items: prevItems, loaded: prevLoaded, err: msg, unimpl: unimpl}
				})
				loadDone = true
				return
			}
			var nextDeliveries []*webhooksv1.Delivery
			if resp != nil {
				nextDeliveries = resp.GetDeliveries()
			}
			updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
				if !keepDelivStable() {
					return cur
				}
				return wsWhDeliveriesState{hook: hookName, items: nextDeliveries, loaded: true}
			})
			loadDone = true
		}()
	}

	loadWebhookDeliveries := func(hookName string, expectedGen uint64) {
		whSelMu.Lock()
		if selWebhookRef.Current.Load() != hookName {
			whSelMu.Unlock()
			return
		}
		profGen, seq, ok := gate.begin(expectedGen, whSeqRef.Current)
		whSelMu.Unlock()
		if !ok {
			return
		}
		loadWebhookDeliveriesWithSeq(hookName, profGen, seq)
	}

	reloadWebhooks := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, whListSeqRef.Current)
		if !ok {
			return 0
		}
		keepWh := func() bool {
			return whListSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepWh() {
				whUnlocks.runUpTo(seq)
			}
			whSelMu.Lock()
			var delivSeq uint64
			bumpedDeliv := false
			if gate.valid(profGen) && whListSeqRef.Current.Load() == seq {
				delivSeq = whSeqRef.Current.Add(1)
				bumpedDeliv = true
			}
			whSelMu.Unlock()
			wsUpdateBool(updateHooksLoading, keepWh, false)
			wsUpdateBool(updateWhRollbackResync, keepWh, false)
			if bumpedDeliv {
				keepBumpedDeliv := func() bool {
					return whSeqRef.Current.Load() == delivSeq && gate.valid(profGen)
				}
				wsUpdateBool(updateWhDelivLoading, keepBumpedDeliv, false)
				wsUpdateBool(updateWhDelivRollbackResync, keepBumpedDeliv, false)
				updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
					if whSeqRef.Current.Load() != delivSeq || !gate.valid(profGen) {
						return cur
					}
					cur.err = ""
					cur.unimpl = false
					return cur
				})
			}
			if keepWh() {
				wsUpdateErr(updateHooksErr, keepWh, "", false)
				wsStoreMaxU64(whListDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "webhooks", seq, false)
				updateWhDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepWh() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				whUnlocks.runUpTo(seq)
				wsUpdateBool(updateHooksLoading, keepWh, false)
				wsUpdateBool(updateWhRollbackResync, keepWh, true)
			}
			return 0
		}
		keepWhStable := func() bool {
			return keepWh() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			whUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateHooksLoading, keepWh, true)
		if keepWh() {
			wsUpdateErr(updateHooksErr, keepWhStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepWh() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						whUnlocks.runUpTo(seq)
						wsUpdateBool(updateHooksLoading, keepWh, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(whListDoneSeqRef.Current, seq)
						updateWhDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepWhStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(whListDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "webhooks", seq, false)
						updateWhDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepWhStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateWhRollbackResync, keepWh, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepWhStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).List(ctx, &webhooksv1.ListRequest{Profile: reqProfile})
			if !keepWhStable() {
				return
			}
			syncClearedWebhook := func() {
				updateSelWebhook(func(cur wsStrState) wsStrState {
					if cur.val == "" || !gate.valid(profGen) || selWebhookRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
				})
				updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
					if cur.hook == "" || !gate.valid(profGen) || selWebhookRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsWhDeliveriesState{}
				})
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateHooksErr, keepWhStable, msg, unimpl)
				if selWebhookRef.Current.Load() == "" {
					syncClearedWebhook()
				}
				loadFailed = true
				return
			}
			updateHooksResp(func(cur *webhooksv1.ListResponse) *webhooksv1.ListResponse {
				if !keepWhStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateHooksErr, keepWhStable, "", false)
			targetSel := selWebhookRef.Current.Load()
			clearedSel := false
			var clearedDelivSeq uint64
			if targetSel != "" {
				found := false
				for _, hk := range resp.GetHooks() {
					if hk.GetName() == targetSel {
						found = true
						break
					}
				}
				if !found {
					whSelMu.Lock()
					if keepWhStable() && selWebhookRef.Current.CompareAndSwap(targetSel, "") {
						clearedDelivSeq = whSeqRef.Current.Add(1)
						clearedSel = true
					}
					whSelMu.Unlock()
					if !clearedSel {
						if keepWhStable() {
							loadOK = true
						}
						return
					}
					delivSeq := clearedDelivSeq
					targetSel = ""
					wsUpdateStr(updateSelWebhook, func() bool {
						return gate.valid(profGen) && selWebhookRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					}, "")
					updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
						if whSeqRef.Current.Load() != delivSeq || !gate.valid(profGen) || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
							return cur
						}
						return wsWhDeliveriesState{}
					})
					wsUpdateBool(updateWhDelivLoading, func() bool {
						return whSeqRef.Current.Load() == delivSeq && gate.valid(profGen)
					}, false)
				}
			} else {
				syncClearedWebhook()
			}
			if !keepWhStable() {
				return
			}
			loadOK = true
			if selWebhookRef.Current.Load() == targetSel {
				if clearedSel {
					if whSeqRef.Current.Load() == clearedDelivSeq {
						loadWebhookDeliveriesWithSeq("", profGen, clearedDelivSeq)
					}
				} else {
					loadWebhookDeliveries(targetSel, profGen)
				}
			}
		}()
		return seq
	}

	whScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			focusEpoch.invalidate()
			whUnlocks.clear()
			deliver.reset()
			whListSeqRef.Current.Add(1)
			whSelMu.Lock()
			selWebhookRef.Current.Store("")
			whSeqRef.Current.Add(1)
			whSelMu.Unlock()
			whFormInstRef.Current.Add(1)
			needWhFocusRef.Current.Store(false)
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			setHooksResp(nil)
			wsUpdateErr(updateHooksErr, nil, "", false)
			setHooksLoading(false)
			setSelWebhook("")
			setWhDeliveries(wsWhDeliveriesState{})
			setWhDelivLoading(false)
			updateNewWhForm(func(wsNewWhFormState) wsNewWhFormState { return wsNewWhFormState{} })
			setWhRotated(wsWhRotatedSecret{})
			setConfirmDelWh("", "")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateWhRollbackResync, nil, false)
		wsUpdateBool(updateWhDelivRollbackResync, nil, false)
		reloadWebhooks(0)
		deliver.reload(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if whScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !whRollbackResync && !whDelivRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		needHooks := whRollbackResync || (rollbackChanged && ((hooksResp == nil && hooksErr == "") || hooksLoading))
		needDelivs := !needHooks && (whDelivRollbackResync || (rollbackChanged && (whDelivLoading || (hooksResp != nil && (whDeliveries.hook != selWebhook || (!whDeliveries.loaded && whDeliveries.err == ""))))))
		if needHooks {
			wsUpdateBool(updateWhRollbackResync, nil, false)
			wsUpdateBool(updateWhDelivRollbackResync, nil, false)
			reloadWebhooks(0)
		} else if needDelivs {
			wsUpdateBool(updateWhDelivRollbackResync, nil, false)
			loadWebhookDeliveries(selWebhook, 0)
		} else if whDelivRollbackResync {
			wsUpdateBool(updateWhDelivRollbackResync, nil, false)
		}
		return nil
	}, rollbackSeq, whRollbackResync, whDelivRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	webhooks := hooksResp.GetHooks()
	narrowSplit := effW > 0 && effW < wsAutoSplitBreakpoint
	activeConfirmDelWh := false
	if confirmDelWh != "" {
		for _, hk := range webhooks {
			if hk.GetName() != "" && hk.GetName() == confirmDelWh && !hk.GetDeclared() {
				activeConfirmDelWh = true
				break
			}
		}
	}

	confirmDelWhBusy := activeConfirmDelWh && busy.hasLive("wh:"+confirmDelWh)

	m.UseEffect(c, func() m.Cleanup {
		if confirmDelWh != "" && !activeConfirmDelWh {
			stale := confirmDelWh
			updateConfirmDelWh(func(cur wsConfirmTarget) wsConfirmTarget {
				if cur.target == stale {
					return wsConfirmTarget{}
				}
				return cur
			})
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, stale, "__wh_scroll__")
			}
		}
		return nil
	}, hooksResp, confirmDelWh, activeConfirmDelWh, uiModalOpen)

	whFormOpen := newWhOpen || activeConfirmDelWh
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(whFormOpen)
		}
		return nil
	}, whFormOpen)

	whPrimaryFocus := func() string {
		if newWhOpen {
			return "ws-wh-new-name"
		}
		firstBtn := firstWhBtnRef.Current.Load()
		if narrowSplit {
			if whScrollsRef.Current {
				return "ws-wh-scroll"
			}
			if firstBtn != "" {
				return firstBtn
			}
		} else {
			if whLeftScrollsRef.Current {
				return "ws-wh-left"
			}
			if firstBtn != "" {
				return firstBtn
			}
		}
		if !confirmDelWhBusy {
			return "ws-wh-new-toggle"
		}
		return "ws-wh-ref"
	}

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			needWhFocusRef.Current.Store(false)
			return nil
		}
		if !newWhOpen && needWhFocusRef.Current.Swap(false) && appHandle.SetFocus != nil {
			appHandle.SetFocus(whPrimaryFocus())
		}
		return nil
	}, newWhOpen, narrowSplit, uiModalOpen)

	prevNewWhOpenRef := m.UseRef(c, false)
	m.UseEffect(c, func() m.Cleanup {
		wasOpen := prevNewWhOpenRef.Current
		prevNewWhOpenRef.Current = newWhOpen
		if newWhOpen && !wasOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-wh-new-name")
		}
		return nil
	}, newWhOpen)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		switch {
		case activeConfirmDelWh:
			if !busy.hasLive("wh:" + confirmDelWh) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, confirmDelWh, cmp.Or(confirmDelWhState.returnID, "ws-wh-del-"+confirmDelWh))
				}
				setConfirmDelWh("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		case newWhOpen:
			if !newWhSaving && !busy.hasLive("wh:create") {
				closeNewWhWithFocus(focusEpoch.inPane())
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	renewKinds := make(map[string]bool)
	postedKinds := make(map[string]bool)
	for _, k := range hooksResp.GetKinds() {
		if k.GetRenews() {
			renewKinds[k.GetName()] = true
		}
		if k.GetPosted() {
			postedKinds[k.GetName()] = true
		}
	}

	renderFormInst := whFormInstRef.Current.Load()
	createWebhook := func(originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		if newWhSaving || busy.hasLive("wh:create") || whFormInstRef.Current.Load() != renderFormInst {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Webhooks")
			return
		}
		name := strings.TrimSpace(newWhName)
		if name == "" {
			p.app.Notify("warning", "Webhooks", "Webhook name is required.")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("wh:create", "create")
		if !ok {
			return
		}
		if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || whFormInstRef.Current.Load() != renderFormInst {
			unlock()
			return
		}
		startEpoch := focusEpoch.capture(originID)
		formInst := renderFormInst
		var evList []string
		for _, part := range strings.Split(newWhEvents, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				evList = append(evList, trimmed)
			}
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		prompt := strings.TrimSpace(newWhPrompt)
		deliverTarget := strings.TrimSpace(newWhDeliver)
		setNewWhSaving(true)
		go func() {
			handedOff := false
			clearSaving := func() {
				if gate.valid(profGen) {
					updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState {
						if !gate.valid(profGen) || whFormInstRef.Current.Load() != formInst {
							return cur
						}
						cur.saving = false
						return cur
					})
				}
			}
			var finishOnce sync.Once
			finish := func() {
				finishOnce.Do(func() {
					clearSaving()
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Save(ctx, &webhooksv1.SaveRequest{
				Profile: reqProfile,
				Hook: &webhooksv1.Hook{
					Name:    name,
					Events:  evList,
					Prompt:  prompt,
					Deliver: deliverTarget,
				},
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Webhooks", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Webhooks", "Webhook "+name+" created.")
				if resp != nil && resp.GetSecret() != "" {
					sec := resp.GetSecret()
					rotVer := nextWsStateSeq.Add(1)
					updateWhRotated(func(cur wsWhRotatedSecret) wsWhRotatedSecret {
						if !gate.valid(profGen) {
							return cur
						}
						return wsWhRotatedSecret{seq: rotVer, name: name, secret: sec}
					})
				}
				if whFormInstRef.Current.Load() == formInst {
					closeForm := func() {
						if gate.valid(profGen) {
							if whFormInstRef.Current.CompareAndSwap(formInst, formInst+1) {
								closeInst := formInst + 1
								if focusEpoch.canFocus(startEpoch) {
									needWhFocusRef.Current.Store(true)
								}
								updateNewWhForm(func(cur wsNewWhFormState) wsNewWhFormState {
									if !gate.valid(profGen) || whFormInstRef.Current.Load() != closeInst {
										return cur
									}
									return wsNewWhFormState{}
								})
							} else {
								clearSaving()
							}
						}
					}
					finishClose := func() {
						finishOnce.Do(func() {
							closeForm()
							unlock()
						})
					}
					if reloadWebhooks(profGen, finishClose) > 0 {
						handedOff = true
					} else {
						finishClose()
						handedOff = true
					}
				} else if reloadWebhooks(profGen, finish) > 0 {
					handedOff = true
				}
			} else {
				wsMarkMutationRollbackResync(updateWhRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	var curWhDeliveries []*webhooksv1.Delivery
	var whDelivErr string
	var whDelivUnimpl bool
	if whDeliveries.hook == selWebhook {
		curWhDeliveries = whDeliveries.items
		whDelivErr = whDeliveries.err
		whDelivUnimpl = whDeliveries.unimpl
	}
	whWideLeft := newWhOpen || len(curWhDeliveries) == 0
	whFormW := effW
	if !narrowSplit && effW > 0 {
		if whWideLeft {
			whFormW = effW * 3 / 5
		} else {
			whFormW = effW / 2
		}
	}
	whInnerW := max(0, whFormW-2*L.PaneX)
	whErrW := 60
	if whInnerW > 0 {
		whErrW = max(24, whInnerW)
	}
	whCardInnerW := max(20, whErrW-2*L.CardX-2)
	stackWhInputs := whFormW > 0 && whFormW < wsFormStackBreakpoint

	listener := hooksResp.GetListener()
	compactWhHdr := whInnerW > 0 && whInnerW < 64
	listDotFG := th.FGSecondary
	listDotLabel := "Listener off"
	if compactWhHdr {
		listDotLabel = "Off"
	}
	listAddr := ""
	if listener != nil {
		base := state.CleanText(listener.GetBase())
		addr := state.CleanText(listener.GetAddress())
		listAddr = cmp.Or(base, addr)
		if base != "" && addr != "" && base != addr && !strings.Contains(base, addr) {
			listAddr = base + " (" + addr + ")"
		}
		switch {
		case listener.GetProblem() != "":
			listDotFG = th.Error
			listDotLabel = "Error"
		case listener.GetListening():
			listDotFG = th.Success
			if compactWhHdr {
				listDotLabel = "Live"
			} else {
				listDotLabel = "Listening"
			}
		case listener.GetEnabled():
			listDotFG = th.Warning
			if compactWhHdr {
				listDotLabel = "Down"
			} else {
				listDotLabel = "Not listening"
			}
		}
	}
	whNewLbl := "+ New Webhook"
	if whInnerW > 0 && whInnerW < 72 {
		whNewLbl = "+ New"
	}

	var hookNodes []m.Node
	listAddrText := ""
	if listAddr != "" {
		listPrefix := "Endpoint: "
		if listener != nil && !listener.GetListening() {
			if listener.GetEnabled() {
				listPrefix = "Endpoint (not listening): "
			} else {
				listPrefix = "Endpoint (listener off): "
			}
		}
		listAddrText = listPrefix + listAddr
		hookNodes = append(hookNodes, m.Text(listAddrText, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-wh-addr"))
	}
	listProbText := ""
	if listener != nil && listener.GetProblem() != "" {
		listProbText = state.CleanText(listener.GetProblem())
		hookNodes = append(hookNodes, m.Text(listProbText, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ws-wh-prob"))
	}
	if whRotatedSecret != "" {
		hookNodes = append(hookNodes, wsKeyed("ws-wh-rotated", cardBoxColored(L, th, th.Success, true,
			m.HStack(
				m.Text("Webhook secret for "+cmp.Or(whRotatedName, "webhook")+" (shown once)", m.NewStyle().FGColor(th.Success).Bold().Grow(1).MinW(0).Truncate()),
				flushTextBtn("ws-wh-sec-dismiss", "Dismiss", th.FGSecondary, func() {
					setWhRotated(wsWhRotatedSecret{})
					setPendingFocus(&wsPendingFocus{originID: "ws-wh-sec-dismiss", target: "__wh_scroll__"})
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(whRotatedSecret, m.NewStyle().FGColor(th.FGHighlight).WrapMode(m.WrapWord)),
		)))
	}
	if newWhOpen {
		whNameIn := m.Input(m.InputProps{
			ID: "ws-wh-new-name", Value: &newWhName, Placeholder: "Name (e.g. github-pr)",
			Rounded: m.RadiusNone, OnChange: setNewWhName,
			OnSubmit:  func(string) { createWebhook("ws-wh-new-name") },
			OnKeyDown: wsEscapeKey(cancelNewWh),
			Style:     formInputStyle(th).WPct(100),
		})
		whEventsIn := m.Input(m.InputProps{
			ID: "ws-wh-new-events", Value: &newWhEvents, Placeholder: "Events (optional, comma-separated)",
			Rounded: m.RadiusNone, OnChange: setNewWhEvents,
			OnSubmit:  func(string) { createWebhook("ws-wh-new-events") },
			OnKeyDown: wsEscapeKey(cancelNewWh),
			Style:     formInputStyle(th).WPct(100),
		})
		whNameGrp := wsFormFieldGroup(microLabel(th, "Name"), whNameIn)
		whEventsGrp := wsFormFieldGroup(microLabel(th, "Events"), whEventsIn)
		var whTopFields m.Node
		if stackWhInputs {
			whTopFields = m.VStack(whNameGrp, whEventsGrp).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		} else {
			whTopFields = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).Col()}, whNameGrp),
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).Col()}, whEventsGrp),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100))
		}
		hookNodes = append(hookNodes, wsKeyed("ws-wh-form", cardBoxColored(L, th, th.Primary, false,
			m.Text("New Webhook", m.NewStyle().FGColor(th.FGHighlight).Bold()),
			whTopFields,
			wsFormFieldGroup(microLabel(th, "Prompt"),
				m.Input(m.InputProps{
					ID: "ws-wh-new-prompt", Value: &newWhPrompt, Placeholder: "Prompt template (optional; blank uses full payload)",
					Rounded: m.RadiusNone, OnChange: setNewWhPrompt,
					OnSubmit:  func(string) { createWebhook("ws-wh-new-prompt") },
					OnKeyDown: wsEscapeKey(cancelNewWh),
					Style:     formInputStyle(th).WPct(100),
				}),
			),
			deliver.render(L, th, appHandle, "ws-wh-target", newWhDeliver, "ws-wh-new-deliver", setNewWhDeliver, nil,
				m.Input(m.InputProps{
					ID: "ws-wh-new-deliver", Value: &newWhDeliver, Placeholder: "Optional custom target (e.g. session:<id>, file:<path>, notice)",
					Rounded: m.RadiusNone, OnChange: setNewWhDeliver, OnSubmit: func(string) { createWebhook("ws-wh-new-deliver") },
					OnKeyDown: wsEscapeKey(cancelNewWh),
					Style:     formInputStyle(th).WPct(100),
				}),
			),
			m.HStack(
				uiBtnLoading("ws-wh-new-go", "Create Webhook", m.ButtonSolid, m.RolePrimary, whCreating || strings.TrimSpace(newWhName) == "", whCreating, func() { createWebhook("ws-wh-new-go") }),
				uiBtn("ws-wh-new-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, whCreating, cancelNewWh),
			).Gap(L.GapInline),
		)))
	}
	whEmptyMsg := wsOfflineEmpty(p.app, "No webhooks")
	if len(webhooks) == 0 && (!newWhOpen || hooksLoading || hooksErr != "") {
		hookNodes = append(hookNodes, wsKeyNode("ws-wh-status", wsEmptyOrErr(th, hooksLoading, "Loading webhooks…", hooksErr, hooksUnimpl, whEmptyMsg)))
	} else if hooksErr != "" {
		hookNodes = append(hookNodes, wsKeyNode("ws-wh-status", wsEmptyOrErr(th, false, "", hooksErr, hooksUnimpl, "")))
	}
	whCardsH := 0
	mountedWhBtns := make(map[string]bool)
	for _, item := range webhooks {
		hk := item
		hName := hk.GetName()
		selected := selWebhook == hName
		disabled := hk.GetDisabled()
		declared := hk.GetDeclared()
		whScope := "wh:" + hName
		whBusy := busy.has(whScope)
		stLabel, stCol := "Active", th.Success
		if disabled {
			stLabel, stCol = "Disabled", th.FGSecondary
		} else if hk.GetProblem() != "" {
			stLabel, stCol = "Problem", th.Error
		}
		metaParts := []string{}
		if hk.GetKind() != "" {
			metaParts = append(metaParts, hk.GetKind())
		}
		if len(hk.GetEvents()) > 0 {
			metaParts = append(metaParts, strings.Join(hk.GetEvents(), ", "))
		}
		if del := state.CleanText(cmp.Or(hk.GetDeliverShown(), hk.GetDeliver())); del != "" {
			metaParts = append(metaParts, "-> "+del)
		}

		var hBtns []m.Node
		delivBtnLbl := wsSelectBtnLabel("Deliveries", selected)
		hBtnLabels := []string{delivBtnLbl, "Test"}
		hBtns = append(hBtns, wsKeyNode("wh-deliv", uiBtn("ws-wh-deliv-"+hName, delivBtnLbl, wsSelectBtnVariant(selected), wsSelectBtnRole(selected), false, func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, hName)
				return
			}
			whSelMu.Lock()
			profGen, selSeq, ok := gate.begin(0, whSeqRef.Current)
			if !ok {
				whSelMu.Unlock()
				return
			}
			next := hName
			if selWebhookRef.Current.Load() == hName {
				next = ""
			}
			selWebhookRef.Current.Store(next)
			whSelMu.Unlock()
			stillCurrent := func() bool {
				return gate.valid(profGen) && whSeqRef.Current.Load() == selSeq && selWebhookRef.Current.Load() == next
			}
			wsUpdateStr(updateSelWebhook, func() bool {
				return gate.valid(profGen) && selWebhookRef.Current.Load() == next
			}, next)
			updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
				if !stillCurrent() {
					return cur
				}
				return wsWhDeliveriesState{hook: next}
			})
			if stillCurrent() {
				loadWebhookDeliveriesWithSeq(next, profGen, selSeq)
			}
		})))
		hBtns = append(hBtns, wsKeyNode("wh-test", uiBtnLoading("ws-wh-test-"+hName, "Test", m.ButtonFlat, m.RoleDefault, disabled || whBusy, busy.is(whScope, "test"), func() {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, hName)
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock(whScope, "test")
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
				resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Test(ctx, &webhooksv1.TestRequest{
					Profile: reqProfile, Name: hName,
				})
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if err == nil {
						wsMarkMutationRollbackResync(updateWhDelivRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
					return
				}
				if err != nil {
					p.app.Notify("error", hName, state.ErrorMessage(err))
					return
				}
				status := resp.GetStatus()
				detail := state.CleanText(cmp.Or(resp.GetNote(), resp.GetAnswer()))
				msg := detail
				if status > 0 {
					msg = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", status, detail))
				} else if msg == "" {
					msg = "Webhook test failed."
				}
				level := "error"
				if status >= 200 && status < 300 {
					level = "success"
				} else if status >= 300 && status < 400 {
					level = "warning"
				}
				p.app.Notify(level, hName, msg)
				loadWebhookDeliveries(selWebhookRef.Current.Load(), profGen)
			}()
		})))
		if renewKinds[hk.GetKind()] {
			hBtnLabels = append(hBtnLabels, "Renew")
			hBtns = append(hBtns, wsKeyNode("wh-renew", uiBtnLoading("ws-wh-renew-"+hName, "Renew", m.ButtonFlat, m.RoleDefault, whBusy, busy.is(whScope, "renew"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, hName)
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock(whScope, "renew")
				if !ok {
					return
				}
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
					resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Renew(ctx, &webhooksv1.NameRequest{
						Profile: reqProfile, Name: hName,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", hName, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", hName, cmp.Or(state.CleanText(resp.GetSaid()), "Subscription renewed."))
						if reloadWebhooks(profGen, unlock) > 0 {
							handedOff = true
						}
					} else {
						wsMarkMutationRollbackResync(updateWhRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if !declared {
			togLbl := "Disable"
			togRole := m.RoleWarning
			if disabled {
				togLbl = "Enable"
				togRole = m.RolePrimary
			}
			hBtnLabels = append(hBtnLabels, togLbl, "Rotate")
			hBtns = append(hBtns, wsKeyNode("wh-tog", uiBtnLoading("ws-wh-tog-"+hName, togLbl, m.ButtonFlat, togRole, whBusy, busy.is(whScope, "toggle"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, hName)
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				cloned, ok := proto.Clone(hk).(*webhooksv1.Hook)
				if !ok {
					return
				}
				unlock, ok := busy.tryLock(whScope, "toggle")
				if !ok {
					return
				}
				cloned.Disabled = !disabled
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
					if _, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Save(ctx, &webhooksv1.SaveRequest{
						Profile:  reqProfile,
						Original: hName,
						Hook:     cloned,
						Revision: hk.GetRevision(),
					}); err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", hName, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						if disabled {
							p.app.Notify("success", hName, "Webhook enabled.")
						} else {
							p.app.Notify("success", hName, "Webhook disabled.")
						}
						if reloadWebhooks(profGen, unlock) > 0 {
							handedOff = true
						}
					} else {
						wsMarkMutationRollbackResync(updateWhRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
			rotateDisabled := hk.GetUnsigned() || (hk.GetKind() != "" && !postedKinds[hk.GetKind()])
			hBtns = append(hBtns, wsKeyNode("wh-rot", uiBtnLoading("ws-wh-rot-"+hName, "Rotate", m.ButtonFlat, m.RoleDefault, rotateDisabled || whBusy, busy.is(whScope, "rotate"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, hName)
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock(whScope, "rotate")
				if !ok {
					return
				}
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
					resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Rotate(ctx, &webhooksv1.NameRequest{
						Profile: reqProfile, Name: hName,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", hName, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", hName, "Webhook secret rotated.")
						if resp != nil && resp.GetSecret() != "" {
							sec := resp.GetSecret()
							rotVer := nextWsStateSeq.Add(1)
							updateWhRotated(func(cur wsWhRotatedSecret) wsWhRotatedSecret {
								if !gate.valid(profGen) {
									return cur
								}
								return wsWhRotatedSecret{seq: rotVer, name: hName, secret: sec}
							})
						}
						if reloadWebhooks(profGen, unlock) > 0 {
							handedOff = true
						}
					} else {
						wsMarkMutationRollbackResync(updateWhRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
			if hName != "" && activeConfirmDelWh && confirmDelWh == hName {
				hBtnLabels = append(hBtnLabels, "Confirm Delete", "Cancel")
				hBtns = append(hBtns,
					wsKeyNode("wh-delok", uiBtnLoading("ws-wh-delok-"+hName, "Confirm Delete", m.ButtonSolid, m.RoleDanger, whBusy, busy.is(whScope, "delete"), func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, hName)
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLock(whScope, "delete")
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-wh-delok-" + hName)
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
							if _, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Remove(ctx, &webhooksv1.NameRequest{
								Profile: reqProfile, Name: hName,
							}); err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", hName, state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("success", hName, "Webhook deleted.")
								clrRotVer := nextWsStateSeq.Add(1)
								updateWhRotated(func(cur wsWhRotatedSecret) wsWhRotatedSecret {
									if !gate.valid(profGen) || cur.name != hName {
										return cur
									}
									return wsWhRotatedSecret{seq: clrRotVer}
								})
								clearDelConfirm := func() {
									if gate.valid(profGen) {
										wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, hName)
										updateConfirmDelWh(func(cur wsConfirmTarget) wsConfirmTarget {
											if !gate.valid(profGen) || cur.target != hName {
												return cur
											}
											return wsConfirmTarget{}
										})
									}
								}
								whSelMu.Lock()
								clearedSel := false
								var delivSeq uint64
								if gate.valid(profGen) && selWebhookRef.Current.CompareAndSwap(hName, "") {
									delivSeq = whSeqRef.Current.Add(1)
									clearedSel = true
								}
								whSelMu.Unlock()
								if clearedSel {
									wsUpdateStr(updateSelWebhook, func() bool {
										return gate.valid(profGen) && selWebhookRef.Current.Load() == ""
									}, "")
									updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
										if whSeqRef.Current.Load() != delivSeq || !gate.valid(profGen) {
											return cur
										}
										return wsWhDeliveriesState{}
									})
									wsUpdateBool(updateWhDelivLoading, func() bool {
										return whSeqRef.Current.Load() == delivSeq && gate.valid(profGen)
									}, false)
								}
								var finishOnce sync.Once
								finish := func() {
									finishOnce.Do(func() {
										clearDelConfirm()
										unlock()
									})
								}
								waitSeq := reloadWebhooks(profGen, finish)
								if waitSeq > 0 {
									handedOff = true
								} else {
									clearDelConfirm()
								}
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "__wh_scroll__",
										waitKey:       "webhooks_settle",
										waitSeq:       waitSeq,
										waitBusyScope: whScope,
									})
								}
							} else {
								wsMarkMutationRollbackResync(updateWhRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					})),
					wsKeyNode("wh-delno", uiBtnAutoFocus("ws-wh-delno-"+hName, "Cancel", m.ButtonFlat, m.RoleDefault, whBusy, func() {
						if whBusy || busy.hasLive(whScope) {
							return
						}
						wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, hName, "ws-wh-del-"+hName)
						setConfirmDelWh("", "")
					})),
				)
			} else {
				delDisabled := whBusy || (newWhOpen && whCreating) || confirmDelWhBusy
				if !delDisabled {
					mountedWhBtns["ws-wh-del-"+hName] = true
				}
				hBtnLabels = append(hBtnLabels, "Delete")
				hBtns = append(hBtns, wsKeyNode("wh-del", uiBtn("ws-wh-del-"+hName, "Delete", m.ButtonFlat, m.RoleDanger, delDisabled, func() {
					if whBusy || busy.hasLive(whScope) || (newWhOpen && (whCreating || busy.hasLive("wh:create"))) || (activeConfirmDelWh && busy.hasLive("wh:"+confirmDelWh)) {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					needWhFocusRef.Current.Store(false)
					whFormInstRef.Current.Add(1)
					setNewWhOpen(false)
					pendingConfirmFocusRef.Current.Store(nil)
					setConfirmDelWh(hName, "ws-wh-del-"+hName)
				})))
			}
		}

		bCol := th.Border
		if selected {
			bCol = th.Primary
		}
		cardItems := []m.Node{
			m.HStack(
				m.Text(hName, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLabel, stCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("wh-hdr"),
		}
		whCardH := 2 + 1
		if len(metaParts) > 0 {
			whCardH++
			cardItems = append(cardItems, m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("wh-meta"))
		}
		if hk.GetUrl() != "" {
			whCardH++
			cardItems = append(cardItems, m.Text(state.CleanText(hk.GetUrl()), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("wh-url"))
		}
		if declared {
			if mgd := state.CleanText(hk.GetManaged()); mgd != "" {
				whCardH += wsModalWrappedRows(mgd, whCardInnerW)
				cardItems = append(cardItems, m.Text(mgd, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("wh-mgd"))
			}
		}
		if prob := state.CleanText(hk.GetProblem()); prob != "" {
			whCardH += wsModalWrappedRows(prob, whCardInnerW)
			cardItems = append(cardItems, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("wh-prob"))
		}
		whCardH += 1 + wsWrapChipRows(whCardInnerW, hBtnLabels, L.GapInline, L.GapWrapY)
		whCardsH += whCardH
		cardItems = append(cardItems, wsKeyNode("wh-acts", wsCardActionRow(L, hBtns...)))
		hookNodes = append(hookNodes, wsKeyed("wh-"+hName, cardBoxColored(L, th, bCol, true, cardItems...)))
	}

	whDelivEmptyMsg := wsOfflineEmpty(p.app, "No deliveries")
	var delivNodes []m.Node
	if len(curWhDeliveries) == 0 {
		delivNodes = append(delivNodes, wsKeyNode("ws-wh-deliv-status", wsEmptyOrErr(th, whDelivLoading, "Loading deliveries…", whDelivErr, whDelivUnimpl, whDelivEmptyMsg)))
	} else if whDelivErr != "" {
		delivNodes = append(delivNodes, wsKeyNode("ws-wh-deliv-status", wsEmptyOrErr(th, false, "", whDelivErr, whDelivUnimpl, "")))
	}
	whDelivsH := 0
	for _, dv := range curWhDeliveries {
		codeText := ""
		if dv.GetCode() > 0 {
			codeText = fmt.Sprintf("%d", dv.GetCode())
		}
		line := fmt.Sprintf("%s · %s", cmp.Or(dv.GetHook(), "hook"), cmp.Or(dv.GetEvent(), "event"))
		rsn := state.CleanText(dv.GetReason())
		whDelivsH++
		if rsn != "" {
			whDelivsH++
		}
		delivNodes = append(delivNodes, m.VStack(
			m.HStack(
				m.Text(line, m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, strings.TrimSpace(cmp.Or(wsCleanLabel(dv.GetStatus()), "Done")+" "+codeText), wsStateColor(th, dv.GetStatus())),
				m.Text(wsFormatTime(dv.GetAt()), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			func() m.Node {
				if rsn != "" {
					return m.Text(rsn, m.NewStyle().FGColor(th.FGSecondary).Truncate())
				}
				return nil
			}(),
		).Gap(0).Key("whd-"+dv.GetId()))
	}

	listDotGlyph := "●"
	if listDotFG == th.FGSecondary {
		listDotGlyph = "◦"
	}
	var whNewBtn m.Node
	if !newWhOpen {
		whNewBtn = wsKeyNode("ws-wh-new-toggle", uiBtn("ws-wh-new-toggle", whNewLbl, m.ButtonSolid, m.RolePrimary, confirmDelWhBusy, func() {
			if activeConfirmDelWh && busy.hasLive("wh:"+confirmDelWh) {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			setConfirmDelWh("", "")
			needWhFocusRef.Current.Store(false)
			whFormInstRef.Current.Add(1)
			setNewWhOpen(true)
			if len(deliver.ordered) == 0 && !deliver.loading {
				deliver.reload(0)
			}
		}))
	}
	whHeaderRight := wsHeaderWithRefresh(L, th,
		refreshBtn("ws-wh-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Webhooks")
				return
			}
			reloadWebhooks(0)
		}),
		wsKeyNode("ws-wh-status", statusDot(th, listDotGlyph, listDotLabel, listDotFG, th.FGSecondary, m.Color{})),
		whNewBtn,
	)

	delivTitle := "Recent Deliveries"
	if selWebhook != "" {
		delivTitle = "Deliveries: " + selWebhook
	}
	whLeftEst := 2
	if listAddrText != "" {
		whLeftEst += wsModalWrappedRows(listAddrText, whErrW) + L.GapBlock
	}
	if listProbText != "" {
		whLeftEst += wsModalWrappedRows(listProbText, whErrW) + L.GapBlock
	}
	if whRotatedSecret != "" {
		whLeftEst += 2 + 1 + wsModalWrappedRows(whRotatedSecret, whCardInnerW) + L.GapBlock
	}
	if newWhOpen {
		whTopRows := 2
		if stackWhInputs {
			whTopRows = 4 + L.GapBlock
		}
		whDelivChipRows := wsWrapChipRows(whCardInnerW, deliver.optionLabels(newWhDeliver), L.GapInline, L.GapWrapY)
		whDelivNoteRows := 0
		if deliver.loading {
			whDelivNoteRows = 2
		} else if deliver.note != "" {
			whDelivNoteRows = 1 + wsModalWrappedRows(deliver.note, whCardInnerW)
		}
		whDelivRows := 1 + whDelivChipRows + 2 + whDelivNoteRows
		whLeftEst += 2 + 2*L.CardY + (1 + whTopRows + 2 + whDelivRows + 1) + 4*L.GapBlock
		if len(webhooks) > 0 || hooksLoading || hooksErr != "" {
			whLeftEst += L.GapBlock
		}
	}
	if len(webhooks) == 0 {
		if !hooksLoading && hooksErr != "" {
			whLeftEst += wsModalWrappedRows(hooksErr, whErrW)
		} else if hooksLoading {
			whLeftEst++
		} else if !newWhOpen {
			whLeftEst += wsModalWrappedRows(whEmptyMsg, whErrW)
		}
	} else {
		if hooksErr != "" {
			whLeftEst += wsModalWrappedRows(hooksErr, whErrW) + L.GapBlock
		}
		whLeftEst += whCardsH + max(0, len(webhooks)-1)*L.GapBlock
	}
	whRightW := effW
	if !narrowSplit && effW > 0 {
		whRightW = max(0, effW-whFormW)
	}
	whRightErrW := 60
	if whRightW > 0 {
		whRightErrW = max(24, whRightW-2*L.PaneX)
	}
	whRightEst := 2
	if len(curWhDeliveries) == 0 {
		if !whDelivLoading && whDelivErr != "" {
			whRightEst += wsModalWrappedRows(whDelivErr, whRightErrW)
		} else if !whDelivLoading {
			whRightEst += wsModalWrappedRows(whDelivEmptyMsg, whRightErrW)
		} else {
			whRightEst++
		}
	} else {
		if whDelivErr != "" {
			whRightEst += wsModalWrappedRows(whDelivErr, whRightErrW) + L.GapBlock
		}
		whRightEst += whDelivsH + max(0, len(curWhDeliveries)-1)*L.GapBlock
	}
	firstWhBtn := ""
	if whRotatedSecret != "" {
		firstWhBtn = "ws-wh-sec-dismiss"
	} else if len(webhooks) > 0 {
		firstWhBtn = "ws-wh-deliv-" + webhooks[0].GetName()
	}

	showAllDeliveries := func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "Webhooks")
			return
		}
		whSelMu.Lock()
		profGen, selSeq, ok := gate.begin(0, whSeqRef.Current)
		if !ok {
			whSelMu.Unlock()
			return
		}
		selWebhookRef.Current.Store("")
		whSelMu.Unlock()
		stillCurrent := func() bool {
			return gate.valid(profGen) && whSeqRef.Current.Load() == selSeq && selWebhookRef.Current.Load() == ""
		}
		wsUpdateStr(updateSelWebhook, func() bool {
			return gate.valid(profGen) && selWebhookRef.Current.Load() == ""
		}, "")
		updateWhDeliveries(func(cur wsWhDeliveriesState) wsWhDeliveriesState {
			if !stillCurrent() {
				return cur
			}
			return wsWhDeliveriesState{}
		})
		if stillCurrent() {
			loadWebhookDeliveriesWithSeq("", profGen, selSeq)
		}
		if gate.valid(profGen) && selWebhookRef.Current.Load() == "" {
			setPendingFocus(&wsPendingFocus{originID: "ws-wh-all", target: "__wh_scroll__"})
		}
	}

	var whLeftScrolls, whAllScrolls, whRightFocusable bool
	var body m.Node
	if narrowSplit {
		delivHdr := m.HStack(
			m.Text(delivTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
			func() m.Node {
				if selWebhook != "" {
					return flushTextBtn("ws-wh-all", "Show all", th.Primary, showAllDeliveries)
				}
				return nil
			}(),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ws-wh-deliv-hdr")
		combined := append(hookNodes, m.Divider().Key("ws-wh-deliv-div"), delivHdr)
		combined = append(combined, delivNodes...)
		whAllScrolls = wsWillScroll(win.H, 7, whLeftEst+whRightEst+3*L.GapBlock)
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Webhooks", len(webhooks))), whHeaderRight),
			wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-wh-scroll", whAllScrolls), Focusable: whAllScrolls,
				HandleRef: whNarrowScrollRef,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsPaneWrapScroll(L, whAllScrolls, 0, combined...))),
		)
	} else {
		whLeftScrolls = wsWillScroll(win.H, 7, whLeftEst)
		whDelivScrolls := wsWillScroll(win.H, 7, whRightEst)
		whRightFocusable = whDelivScrolls
		whLeftFlex, whRightFlex := 1.0, 1.0
		if whWideLeft {
			whLeftFlex, whRightFlex = 3.0, 2.0
		}
		body = m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Flex(whLeftFlex).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
				paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Webhooks", len(webhooks))), whHeaderRight),
				wsScrollBorderWrap(m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-wh-left", whLeftScrolls), Focusable: whLeftScrolls,
					HandleRef: whLeftScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, whLeftScrolls, 1, hookNodes...))),
			),
			m.Box(m.Props{Style: m.NewStyle().Flex(whRightFlex).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, delivTitle), func() m.Node {
					if selWebhook != "" {
						return flushTextBtn("ws-wh-all", "Show all", th.Primary, showAllDeliveries)
					}
					return nil
				}()),
				wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-wh-right", whRightFocusable), Focusable: whRightFocusable,
					HandleRef: whRightScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, whDelivScrolls, 0, delivNodes...))),
			),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	whLeftScrollsRef.Current = whLeftScrolls
	whScrollsRef.Current = whAllScrolls
	firstWhBtnRef.Current.Store(firstWhBtn)
	useWsScrollFocusRescue(c, focusEpoch, "ws-wh-scroll", narrowSplit && whAllScrolls, uiModalOpen, whPrimaryFocus)
	useWsScrollFocusRescue(c, focusEpoch, "ws-wh-left", !narrowSplit && whLeftScrolls, uiModalOpen, whPrimaryFocus)
	useWsScrollFocusRescue(c, focusEpoch, "ws-wh-right", !narrowSplit && whRightFocusable, uiModalOpen, func() string {
		if !narrowSplit && selWebhook != "" {
			return "ws-wh-all"
		}
		return whPrimaryFocus()
	})

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if hooksLoading || (p.app.Client() != nil && hooksResp == nil && hooksErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(whPrimaryFocus())
		}
		return nil
	}, p.focusSeq, hooksLoading, hooksResp, hooksErr, narrowSplit, whLeftScrolls, whAllScrolls, firstWhBtn, newWhOpen, uiModalOpen)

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
		case "webhooks":
			if pf.waitSeq > 0 {
				if whDone.ok < pf.waitSeq {
					if whDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if whListDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if hooksLoading {
				return nil
			}
		case "webhooks_settle":
			if pf.waitSeq > 0 {
				if (whDone.ok < pf.waitSeq && whDone.err < pf.waitSeq) || whListDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if hooksLoading {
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
		if target == "__wh_scroll__" {
			target = whPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, hooksLoading, hooksResp, narrowSplit, whLeftScrolls, whAllScrolls, firstWhBtn, newWhOpen, busy.tick, whDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		pf := pendingConfirmFocusRef.Current.Load()
		if pf == nil || pf.focusID == "" || activeConfirmDelWh {
			return nil
		}
		if !pendingConfirmFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		target := pf.focusID
		if target == "__wh_scroll__" || !mountedWhBtns[target] {
			target = whPrimaryFocus()
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, confirmDelWh, activeConfirmDelWh, confirmDelWhBusy, narrowSplit, newWhOpen, whLeftScrolls, whAllScrolls, firstWhBtn, busy.tick, uiModalOpen)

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
	}, body)
})

// =============================================================================
// Automation: Runs (Runner Services, Active Runs, and Deliveries)
// =============================================================================

var wsRunsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	runDone, updateRunDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen

	runnerRuns, updateRunnerRuns := m.UseUpdater(c, (*runnerv1.ListResponse)(nil))
	setRunnerRuns := func(v *runnerv1.ListResponse) {
		updateRunnerRuns(func(*runnerv1.ListResponse) *runnerv1.ListResponse { return v })
	}
	runnerSvcs, updateRunnerSvcs := m.UseUpdater(c, []*runnerv1.Service(nil))
	setRunnerSvcs := func(v []*runnerv1.Service) {
		updateRunnerSvcs(func([]*runnerv1.Service) []*runnerv1.Service { return v })
	}
	runnerDelivs, updateRunnerDelivs := m.UseUpdater(c, []*runnerv1.Queued(nil))
	setRunnerDelivs := func(v []*runnerv1.Queued) {
		updateRunnerDelivs(func([]*runnerv1.Queued) []*runnerv1.Queued { return v })
	}
	runnerLoadingState, updateRunnerLoading := m.UseUpdater(c, wsBoolState{})
	runnerLoading := runnerLoadingState.val
	setRunnerLoading := func(v bool) { wsUpdateBool(updateRunnerLoading, nil, v) }
	runnerErrState, updateRunnerErr := m.UseUpdater(c, wsErrState{})
	runnerErr, runnerUnimpl := runnerErrState.err, runnerErrState.unimpl
	svcErrState, updateSvcErr := m.UseUpdater(c, wsErrState{})
	svcErr, svcUnimpl := svcErrState.err, svcErrState.unimpl
	delivErrState, updateDelivErr := m.UseUpdater(c, wsErrState{})
	delivErr, delivUnimpl := delivErrState.err, delivErrState.unimpl
	runnerSeqRef := m.UseRef(c, &atomic.Uint64{})
	runnerDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	runnerUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	runRollbackResyncState, updateRunRollbackResync := m.UseUpdater(c, wsBoolState{})
	runRollbackResync := runRollbackResyncState.val
	confirmDropDelivState, updateConfirmDropDeliv := m.UseUpdater(c, wsConfirmTarget{})
	confirmDropDeliv := confirmDropDelivState.target
	setConfirmDropDeliv := func(target, returnID string) {
		updateConfirmDropDeliv(func(wsConfirmTarget) wsConfirmTarget {
			return wsConfirmTarget{target: target, returnID: returnID}
		})
	}
	confirmStopSvcState, updateConfirmStopSvc := m.UseUpdater(c, wsConfirmTarget{})
	confirmStopSvc := confirmStopSvcState.target
	setConfirmStopSvc := func(target, returnID string) {
		updateConfirmStopSvc(func(wsConfirmTarget) wsConfirmTarget {
			return wsConfirmTarget{target: target, returnID: returnID}
		})
	}
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	runNarrowScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	runListScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	runSvcScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, runNarrowScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, runListScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, runSvcScrollRef, p.profile, profileSwitchSeq)

	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateRunDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			runnerUnlocks.clear()
			runnerSeqRef.Current.Add(1)
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	reloadRunner := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, runnerSeqRef.Current)
		if !ok {
			return 0
		}
		keepRun := func() bool {
			return runnerSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepRun() {
				runnerUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateRunnerLoading, keepRun, false)
			wsUpdateBool(updateRunRollbackResync, keepRun, false)
			if keepRun() {
				wsUpdateErr(updateRunnerErr, keepRun, "", false)
				wsUpdateErr(updateSvcErr, keepRun, "", false)
				wsUpdateErr(updateDelivErr, keepRun, "", false)
				wsStoreMaxU64(runnerDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "runner", seq, false)
				updateRunDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepRun() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				runnerUnlocks.runUpTo(seq)
				wsUpdateBool(updateRunnerLoading, keepRun, false)
				wsUpdateBool(updateRunRollbackResync, keepRun, true)
			}
			return 0
		}
		keepRunStable := func() bool {
			return keepRun() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			runnerUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateRunnerLoading, keepRun, true)
		if keepRun() {
			wsUpdateErr(updateRunnerErr, keepRunStable, "", false)
			wsUpdateErr(updateSvcErr, keepRunStable, "", false)
			wsUpdateErr(updateDelivErr, keepRunStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepRun() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						runnerUnlocks.runUpTo(seq)
						wsUpdateBool(updateRunnerLoading, keepRun, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(runnerDoneSeqRef.Current, seq)
						updateRunDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepRunStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(runnerDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "runner", seq, false)
						updateRunDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepRunStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateRunRollbackResync, keepRun, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepRunStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := runnerv1connect.NewRunnerServiceClient(cli.Conn())
			runsResp, err := svc.List(ctx, &runnerv1.ListRequest{Profile: reqProfile})
			if !keepRunStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateRunnerErr, keepRunStable, msg, unimpl)
				loadFailed = true
				return
			}
			updateRunnerRuns(func(cur *runnerv1.ListResponse) *runnerv1.ListResponse {
				if !keepRunStable() {
					return cur
				}
				return runsResp
			})
			wsUpdateErr(updateRunnerErr, keepRunStable, "", false)
			if !keepRunStable() {
				return
			}
			sResp, serr := svc.Services(ctx, &runnerv1.ServicesRequest{})
			if !keepRunStable() {
				return
			}
			if serr != nil {
				msg, unimpl := wsErrMessage(serr)
				wsUpdateErr(updateSvcErr, keepRunStable, msg, unimpl)
			} else {
				wsUpdateErr(updateSvcErr, keepRunStable, "", false)
				if sResp != nil {
					svcs := sResp.GetServices()
					updateRunnerSvcs(func(cur []*runnerv1.Service) []*runnerv1.Service {
						if !keepRunStable() {
							return cur
						}
						return svcs
					})
				}
			}
			if !keepRunStable() {
				return
			}
			dResp, derr := svc.Deliveries(ctx, &runnerv1.DeliveriesRequest{Profile: reqProfile, Limit: 30})
			if !keepRunStable() {
				return
			}
			if derr != nil {
				msg, unimpl := wsErrMessage(derr)
				wsUpdateErr(updateDelivErr, keepRunStable, msg, unimpl)
			} else {
				wsUpdateErr(updateDelivErr, keepRunStable, "", false)
				if dResp != nil {
					delivs := dResp.GetDeliveries()
					updateRunnerDelivs(func(cur []*runnerv1.Queued) []*runnerv1.Queued {
						if !keepRunStable() {
							return cur
						}
						return delivs
					})
				}
			}
			if !keepRunStable() {
				return
			}
			loadOK = true
		}()
		return seq
	}

	runScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			focusEpoch.invalidate()
			runnerUnlocks.clear()
			runnerSeqRef.Current.Add(1)
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			setRunnerRuns(nil)
			setRunnerSvcs(nil)
			setRunnerDelivs(nil)
			wsUpdateErr(updateRunnerErr, nil, "", false)
			wsUpdateErr(updateSvcErr, nil, "", false)
			wsUpdateErr(updateDelivErr, nil, "", false)
			setRunnerLoading(false)
			setConfirmDropDeliv("", "")
			setConfirmStopSvc("", "")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateRunRollbackResync, nil, false)
		reloadRunner(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if runScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !runRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if runRollbackResync || (rollbackChanged && ((runnerRuns == nil && runnerErr == "") || runnerLoading)) {
			wsUpdateBool(updateRunRollbackResync, nil, false)
			reloadRunner(0)
		}
		return nil
	}, rollbackSeq, runRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	liveRuns := runnerRuns.GetLive()
	recentRuns := runnerRuns.GetRecent()
	narrowSplit := effW > 0 && effW < wsAutoSplitBreakpoint

	upSvcs := 0
	for _, s := range runnerSvcs {
		if s.GetUp() {
			upSvcs++
		}
	}

	runShowEmptyOrErr := len(recentRuns) == 0 && len(liveRuns) == 0 && len(runnerDelivs) == 0 && delivErr == "" && (runnerErr != "" || (runnerLoading && runnerRuns == nil) || (wsOffline(p.app) && runnerRuns == nil))
	runErrW := 60
	if effW > 0 {
		w := effW
		if !narrowSplit {
			w /= 2
		}
		runErrW = max(24, w-2*L.PaneX)
	}
	runCardInnerW := max(20, runErrW-2*L.CardX-2)

	activeConfirmStopSvc := false
	if confirmStopSvc != "" {
		for _, sv := range runnerSvcs {
			if fmt.Sprintf("%s:%d", sv.GetName(), sv.GetPid()) == confirmStopSvc && sv.GetUp() {
				for _, v := range sv.GetVerbs() {
					vLow := strings.ToLower(v)
					if vLow == "down" || vLow == "stop" {
						activeConfirmStopSvc = true
						break
					}
				}
				break
			}
		}
	}
	activeConfirmDropDeliv := false
	if confirmDropDeliv != "" {
		for _, qd := range runnerDelivs {
			if qd.GetId() != "" && qd.GetId() == confirmDropDeliv && qd.GetDroppable() {
				activeConfirmDropDeliv = true
				break
			}
		}
	}
	confirmStopSvcBusy := activeConfirmStopSvc && busy.hasLive("rsvc:"+confirmStopSvc)
	confirmDropDelivBusy := activeConfirmDropDeliv && busy.hasLive("qdel:"+confirmDropDeliv)
	runConfirmBusy := confirmStopSvcBusy || confirmDropDelivBusy

	m.UseEffect(c, func() m.Cleanup {
		if confirmStopSvc != "" && !activeConfirmStopSvc {
			stale := confirmStopSvc
			updateConfirmStopSvc(func(cur wsConfirmTarget) wsConfirmTarget {
				if cur.target == stale {
					return wsConfirmTarget{}
				}
				return cur
			})
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, "svc:"+stale, "__run_svcs__")
			}
		}
		if confirmDropDeliv != "" && !activeConfirmDropDeliv {
			stale := confirmDropDeliv
			updateConfirmDropDeliv(func(cur wsConfirmTarget) wsConfirmTarget {
				if cur.target == stale {
					return wsConfirmTarget{}
				}
				return cur
			})
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, "deliv:"+stale, "__run_list__")
			}
		}
		return nil
	}, runnerSvcs, confirmStopSvc, activeConfirmStopSvc, runnerDelivs, confirmDropDeliv, activeConfirmDropDeliv, uiModalOpen)

	runFormOpen := activeConfirmDropDeliv || activeConfirmStopSvc
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(runFormOpen)
		}
		return nil
	}, runFormOpen)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		switch {
		case activeConfirmStopSvc:
			if !busy.hasLive("rsvc:" + confirmStopSvc) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, "svc:"+confirmStopSvc, cmp.Or(confirmStopSvcState.returnID, "__run_svcs__"))
				}
				setConfirmStopSvc("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		case activeConfirmDropDeliv:
			if !busy.hasLive("qdel:" + confirmDropDeliv) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, "deliv:"+confirmDropDeliv, cmp.Or(confirmDropDelivState.returnID, "ws-del-drop-"+confirmDropDeliv))
				}
				setConfirmDropDeliv("", "")
			}
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	serverPid := int32(0)
	for _, sv := range runnerSvcs {
		if !sv.GetElsewhere() && sv.GetServer() && sv.GetPid() > 0 {
			serverPid = sv.GetPid()
			break
		}
	}
	if serverPid == 0 && len(runnerSvcs) > 1 {
		firstPid := int32(0)
		samePidCount := 0
		allSamePid := true
		for _, sv := range runnerSvcs {
			pid := sv.GetPid()
			if pid <= 0 {
				continue
			}
			if firstPid == 0 {
				firstPid = pid
				samePidCount++
			} else if pid == firstPid {
				samePidCount++
			} else {
				allSamePid = false
				break
			}
		}
		if allSamePid && samePidCount > 1 {
			serverPid = firstPid
		}
	}

	svcEmptyMsg := wsOfflineEmpty(p.app, "No services")
	mountedBtns := make(map[string]bool)
	firstSvcBtn := ""
	firstRunBtn := ""
	var svcNodes []m.Node
	if len(runnerSvcs) == 0 {
		switch {
		case runnerLoading:
			svcNodes = append(svcNodes, wsKeyNode("ws-run-svc-status", wsEmptyOrErr(th, true, "Loading services…", "", false, svcEmptyMsg)))
		case svcErr != "":
			svcNodes = append(svcNodes, wsKeyNode("ws-run-svc-status", wsEmptyOrErr(th, false, "", svcErr, svcUnimpl, svcEmptyMsg)))
		case runnerErr != "":
			svcNodes = append(svcNodes, m.Text("Unavailable", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-run-svc-status"))
		default:
			svcNodes = append(svcNodes, m.Text(svcEmptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-run-svc-status"))
		}
	} else if svcErr != "" {
		svcNodes = append(svcNodes, wsKeyNode("ws-run-svc-status", wsEmptyOrErr(th, false, "", svcErr, svcUnimpl, "")))
	}
	runSvcsH := 0
	for _, item := range runnerSvcs {
		sv := item
		sName := sv.GetName()
		sPid := sv.GetPid()
		svcKey := fmt.Sprintf("%s:%d", sName, sPid)
		dotFG := th.FGSecondary
		stLbl := cmp.Or(wsCleanLabel(sv.GetHealth()), "Stopped")
		switch {
		case sv.GetGone() != "" || strings.EqualFold(sv.GetHealth(), "failed"):
			dotFG = th.Error
			stLbl = "Failed"
		case sv.GetUnwell() != "" || sv.GetFailing() > 0:
			dotFG = th.Error
			stLbl = "Unwell"
		case sv.GetUp() && sv.GetReady():
			dotFG = th.Success
			stLbl = "Running"
		case sv.GetUp():
			dotFG = th.Warning
			stLbl = "Starting"
		case sv.GetStopping():
			dotFG = th.Warning
			stLbl = "Stopping"
		}

		var vBtns []m.Node
		var vBtnLabels []string
		svcScope := fmt.Sprintf("rsvc:%s:%d", sName, sPid)
		svcBusy := busy.has(svcScope)
		sendSvcControl := func(v, vLbl, btnID, originID string, confirmedStop bool) {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, sName)
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock(svcScope, v)
			if !ok {
				return
			}
			startEpoch := focusEpoch.capture(originID)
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
				resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Control(ctx, &runnerv1.ControlRequest{
					Name: sName, Verb: v, Pid: sPid,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", sName, state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("success", sName, cmp.Or(state.CleanText(resp.GetDone()), vLbl+" sent."))
					if confirmedStop {
						clearStopConfirm := func() {
							if gate.valid(profGen) {
								wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, "svc:"+svcKey)
								updateConfirmStopSvc(func(cur wsConfirmTarget) wsConfirmTarget {
									if !gate.valid(profGen) || cur.target != svcKey {
										return cur
									}
									return wsConfirmTarget{}
								})
							}
						}
						var finishOnce sync.Once
						finish := func() {
							finishOnce.Do(func() {
								clearStopConfirm()
								unlock()
							})
						}
						waitSeq := reloadRunner(profGen, finish)
						if waitSeq > 0 {
							handedOff = true
						} else {
							clearStopConfirm()
						}
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "__run_svcs__",
								waitKey:       "runner_settle",
								waitSeq:       waitSeq,
								waitBusyScope: svcScope,
							})
						}
					} else if btnID != "" {
						waitSeq := reloadRunner(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        btnID,
									fallback:      "__run_svcs__",
									waitKey:       "runner",
									waitSeq:       waitSeq,
									waitBusyScope: svcScope,
								})
							}
						}
					} else {
						if reloadRunner(profGen, unlock) > 0 {
							handedOff = true
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateRunRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}
		for _, verb := range sv.GetVerbs() {
			v := verb
			vLow := strings.ToLower(v)
			vLbl := wsCleanLabel(v)
			role := m.RoleDefault
			isStopVerb := false
			switch vLow {
			case "down", "stop":
				vLbl = "Stop"
				role = m.RoleDanger
				isStopVerb = true
			case "up", "start":
				vLbl = "Start"
				role = m.RolePrimary
			case "restart":
				vLbl = "Restart"
				role = m.RolePrimary
			case "once":
				vLbl = "Run Once"
				role = m.RoleDefault
			}
			svcBtnID := fmt.Sprintf("ws-svc-%s-%d-%s", sName, sPid, v)
			if isStopVerb && sv.GetUp() {
				if activeConfirmStopSvc && confirmStopSvc == svcKey {
					vBtnLabels = append(vBtnLabels, "Confirm Stop", "Cancel")
					vBtns = append(vBtns,
						wsKeyNode("svc-"+v+"-ok", uiBtnLoading(svcBtnID+"-ok", "Confirm Stop", m.ButtonSolid, m.RoleDanger, svcBusy, busy.is(svcScope, v), func() {
							sendSvcControl(v, vLbl, svcBtnID, svcBtnID+"-ok", true)
						})),
						wsKeyNode("svc-"+v+"-no", uiBtnAutoFocus(svcBtnID+"-no", "Cancel", m.ButtonFlat, m.RoleDefault, svcBusy, func() {
							if svcBusy || busy.hasLive(svcScope) {
								return
							}
							wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, "svc:"+svcKey, svcBtnID)
							setConfirmStopSvc("", "")
						})),
					)
				} else {
					stopDisabled := svcBusy || runConfirmBusy
					if !stopDisabled {
						mountedBtns[svcBtnID] = true
						if firstSvcBtn == "" {
							firstSvcBtn = svcBtnID
						}
					}
					vBtnLabels = append(vBtnLabels, vLbl)
					vBtns = append(vBtns, wsKeyNode("svc-"+v, uiBtn(svcBtnID, vLbl, m.ButtonFlat, role, stopDisabled, func() {
						if svcBusy || busy.hasLive(svcScope) || (activeConfirmStopSvc && busy.hasLive("rsvc:"+confirmStopSvc)) || (activeConfirmDropDeliv && busy.hasLive("qdel:"+confirmDropDeliv)) {
							return
						}
						pendingActionFocusRef.Current.Store(nil)
						pendingConfirmFocusRef.Current.Store(nil)
						setConfirmDropDeliv("", "")
						setConfirmStopSvc(svcKey, svcBtnID)
					})))
				}
				continue
			}
			svcBtnDisabled := svcBusy || confirmStopSvcBusy
			if !svcBtnDisabled {
				mountedBtns[svcBtnID] = true
				if firstSvcBtn == "" {
					firstSvcBtn = svcBtnID
				}
			}
			vBtnLabels = append(vBtnLabels, vLbl)
			vBtns = append(vBtns, wsKeyNode("svc-"+v, uiBtnLoading(svcBtnID, vLbl, m.ButtonFlat, role, svcBtnDisabled, busy.is(svcScope, v), func() {
				if svcBusy || busy.hasLive(svcScope) || (activeConfirmStopSvc && busy.hasLive("rsvc:"+confirmStopSvc)) {
					return
				}
				if wsOffline(p.app) {
					wsNotifyOffline(p.app, sName)
					return
				}
				wsClearPendingConfirmPrefix(pendingConfirmFocusRef.Current, "svc:")
				setConfirmStopSvc("", "")
				sendSvcControl(v, vLbl, svcBtnID, svcBtnID, false)
			})))
		}

		info := fmt.Sprintf("Starts: %d", sv.GetStarts())
		if sv.GetDeaths() > 0 {
			info += fmt.Sprintf(" · Deaths: %d", sv.GetDeaths())
		}
		if sv.GetPid() > 0 && (sv.GetElsewhere() || (serverPid != 0 && sv.GetPid() != serverPid)) {
			info += fmt.Sprintf(" · PID %d", sv.GetPid())
		}
		svcDotGlyph := "●"
		if dotFG == th.FGSecondary {
			svcDotGlyph = "◦"
		}
		cardItems := []m.Node{
			m.HStack(
				m.Text(cmp.Or(state.CleanText(sv.GetTitle()), sName), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusDot(th, svcDotGlyph, stLbl, dotFG, dotFG, m.Color{}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("rsvc-hdr"),
			m.Text(info, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("rsvc-info"),
		}
		svcCardH := 2 + 1 + 1
		if txt := state.CleanText(cmp.Or(sv.GetGone(), sv.GetUnwell(), sv.GetUnready(), sv.GetSaid())); txt != "" {
			col := th.FGSecondary
			if sv.GetGone() != "" || sv.GetUnwell() != "" {
				col = th.Error
			}
			svcCardH += wsModalWrappedRows(txt, runCardInnerW)
			cardItems = append(cardItems, m.Text(txt, m.NewStyle().FGColor(col).WrapMode(m.WrapWord)).Key("rsvc-status"))
		}
		if len(vBtns) > 0 {
			svcCardH += 1 + wsWrapChipRows(runCardInnerW, vBtnLabels, L.GapInline, L.GapWrapY)
			cardItems = append(cardItems, wsKeyNode("rsvc-acts", wsCardActionRow(L, vBtns...)))
		}
		runSvcsH += svcCardH
		svcNodes = append(svcNodes, wsKeyed(fmt.Sprintf("rsvc-%s-%d", sName, sPid), cardBox(L, th, true, cardItems...)))
	}

	var runNodes []m.Node
	if !runShowEmptyOrErr && runnerErr != "" {
		runNodes = append(runNodes, wsKeyNode("ws-run-err", wsEmptyOrErr(th, false, "", runnerErr, runnerUnimpl, "")))
	}
	if len(liveRuns) > 0 {
		var activeCards []m.Node
		for _, item := range liveRuns {
			rn := item
			rid := rn.GetId()
			hdrParts := []m.Node{
				m.Text(cmp.Or(state.CleanText(rn.GetTitle()), rid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()).Key("lrun-title"),
			}
			if rn.GetElsewhere() {
				hdrParts = append(hdrParts, wsKeyNode("lrun-elsewhere", statusTag(th, "Elsewhere", th.Warning)))
			}
			runScope := "lrun:" + rid
			runBusy := busy.has(runScope)
			if !runBusy && firstRunBtn == "" {
				firstRunBtn = "ws-run-cancel-" + rid
			}
			hdrParts = append(hdrParts,
				wsKeyNode("lrun-state", statusTag(th, cmp.Or(wsCleanLabel(rn.GetState()), "Running"), th.Primary)),
				wsKeyNode("lrun-cancel", uiBtnLoading("ws-run-cancel-"+rid, "Cancel", m.ButtonFlat, m.RoleDanger, runBusy, busy.is(runScope, "cancel"), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Runner")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(runScope, "cancel")
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-run-cancel-" + rid)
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
						resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Cancel(ctx, &runnerv1.CancelRequest{
							Profile: reqProfile, Id: rid,
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Runner", state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("success", "Runner", cmp.Or(state.CleanText(resp.GetMessage()), "Run cancellation requested."))
							waitSeq := reloadRunner(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "__run_list__",
										waitKey:       "runner",
										waitSeq:       waitSeq,
										waitBusyScope: runScope,
									})
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateRunRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				})),
			)
			activeCards = append(activeCards, wsKeyed("lrun-"+rid, cardBoxColored(L, th, th.Primary, true,
				m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(fmt.Sprintf("%s · started %s · deliver: %s",
					cmp.Or(state.CleanText(rn.GetSourceTitle()), rn.GetSource()),
					cmp.Or(wsFormatTime(rn.GetStarted()), "now"),
					cmp.Or(state.CleanText(rn.GetDeliverShown()), rn.GetDeliver(), "local"),
				), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			)))
		}
		runNodes = append(runNodes, wsKeyNode("ws-run-active", editorialSection(L, microLabel(th, fmt.Sprintf("Active runs (%d)", len(liveRuns))),
			m.VStack(activeCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)))
	}

	delivCardsH := 0
	delivCardCount := 0
	if len(runnerDelivs) > 0 {
		var delivCards []m.Node
		if delivErr != "" {
			delivCards = append(delivCards, wsKeyNode("ws-run-deliv-err", wsEmptyOrErr(th, false, "", delivErr, delivUnimpl, "")))
		}
		for _, item := range runnerDelivs {
			qd := item
			qid := qd.GetId()
			qScope := "qdel:" + qid
			qBusy := busy.has(qScope)
			var dBtns []m.Node
			var dBtnLabels []string
			if qd.GetResendable() {
				resLoading := busy.is(qScope, "resend")
				if !qBusy && firstRunBtn == "" {
					firstRunBtn = "ws-del-res-" + qid
				}
				dBtnLabels = append(dBtnLabels, "Resend")
				dBtns = append(dBtns, wsKeyNode("del-res", uiBtnLoading("ws-del-res-"+qid, "Resend", m.ButtonFlat, m.RolePrimary, qBusy, resLoading, func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Delivery")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(qScope, "resend")
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-del-res-" + qid)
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
						resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Resend(ctx, &runnerv1.ResendRequest{
							Profile: reqProfile, Id: qid,
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Delivery", state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("success", "Delivery", cmp.Or(state.CleanText(resp.GetDone()), "Delivery queued for resend."))
							waitSeq := reloadRunner(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "__run_list__",
										waitKey:       "runner",
										waitSeq:       waitSeq,
										waitBusyScope: qScope,
									})
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateRunRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				})))
			}
			if qd.GetDroppable() {
				if qid != "" && activeConfirmDropDeliv && confirmDropDeliv == qid {
					dBtnLabels = append(dBtnLabels, "Confirm Drop", "Cancel")
					dBtns = append(dBtns,
						wsKeyNode("del-dropok", uiBtnLoading("ws-del-dropok-"+qid, "Confirm Drop", m.ButtonSolid, m.RoleDanger, qBusy, busy.is(qScope, "drop"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Delivery")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(qScope, "drop")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-del-dropok-" + qid)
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
								resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Drop(ctx, &runnerv1.DropRequest{
									Profile: reqProfile, Id: qid,
								})
								if err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Delivery", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("success", "Delivery", cmp.Or(state.CleanText(resp.GetDone()), "Pending delivery dropped."))
									clearDropConfirm := func() {
										if gate.valid(profGen) {
											wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, "deliv:"+qid)
											updateConfirmDropDeliv(func(cur wsConfirmTarget) wsConfirmTarget {
												if !gate.valid(profGen) || cur.target != qid {
													return cur
												}
												return wsConfirmTarget{}
											})
										}
									}
									var finishOnce sync.Once
									finish := func() {
										finishOnce.Do(func() {
											clearDropConfirm()
											unlock()
										})
									}
									waitSeq := reloadRunner(profGen, finish)
									if waitSeq > 0 {
										handedOff = true
									} else {
										clearDropConfirm()
									}
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "__run_list__",
											waitKey:       "runner_settle",
											waitSeq:       waitSeq,
											waitBusyScope: qScope,
										})
									}
								} else {
									wsMarkMutationRollbackResync(updateRunRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						})),
						wsKeyNode("del-dropno", uiBtnAutoFocus("ws-del-dropno-"+qid, "Cancel", m.ButtonFlat, m.RoleDefault, qBusy, func() {
							if qBusy || busy.hasLive(qScope) {
								return
							}
							wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, "deliv:"+qid, "ws-del-drop-"+qid)
							setConfirmDropDeliv("", "")
						})),
					)
				} else {
					dropDisabled := qBusy || runConfirmBusy
					if !dropDisabled {
						mountedBtns["ws-del-drop-"+qid] = true
						if firstRunBtn == "" {
							firstRunBtn = "ws-del-drop-" + qid
						}
					}
					dBtnLabels = append(dBtnLabels, "Drop")
					dBtns = append(dBtns, wsKeyNode("del-drop", uiBtn("ws-del-drop-"+qid, "Drop", m.ButtonFlat, m.RoleDanger, dropDisabled, func() {
						if qBusy || busy.hasLive(qScope) || (activeConfirmStopSvc && busy.hasLive("rsvc:"+confirmStopSvc)) || (activeConfirmDropDeliv && busy.hasLive("qdel:"+confirmDropDeliv)) {
							return
						}
						pendingActionFocusRef.Current.Store(nil)
						pendingConfirmFocusRef.Current.Store(nil)
						setConfirmStopSvc("", "")
						setConfirmDropDeliv(qid, "ws-del-drop-"+qid)
					})))
				}
			}
			delivCardH := 2 + 1 + 1
			errTxt := state.CleanText(qd.GetError())
			if errTxt != "" {
				delivCardH += wsModalWrappedRows(errTxt, runCardInnerW)
			}
			if len(dBtns) > 0 {
				delivCardH += 1 + wsWrapChipRows(runCardInnerW, dBtnLabels, L.GapInline, L.GapWrapY)
			}
			delivCardsH += delivCardH
			delivCards = append(delivCards, wsKeyed("qdel-"+qid, cardBox(L, th, true,
				m.HStack(
					m.Text(cmp.Or(state.CleanText(qd.GetTitle()), qid), m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, cmp.Or(wsCleanLabel(qd.GetState()), "Queued"), wsStateColor(th, qd.GetState())),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("qdel-hdr"),
				m.Text(fmt.Sprintf("Target: %s · %d tries", cmp.Or(state.CleanText(qd.GetShown()), qd.GetAddress()), qd.GetTries()),
					m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("qdel-meta"),
				func() m.Node {
					if errTxt != "" {
						return m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("qdel-err")
					}
					return nil
				}(),
				func() m.Node {
					if len(dBtns) > 0 {
						return wsKeyNode("qdel-acts", wsCardActionRow(L, dBtns...))
					}
					return nil
				}(),
			)))
		}
		delivCardCount = len(delivCards)
		runNodes = append(runNodes, wsKeyNode("ws-run-deliv", editorialSection(L, microLabel(th, fmt.Sprintf("Pending deliveries (%d)", len(runnerDelivs))),
			m.VStack(delivCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)))
	} else if delivErr != "" {
		runNodes = append(runNodes, wsKeyNode("ws-run-deliv", editorialSection(L, microLabel(th, "Pending deliveries"),
			wsEmptyOrErr(th, false, "", delivErr, delivUnimpl, ""),
		)))
	}

	recentRunsH := 0
	var recentBody []m.Node
	for _, rn := range recentRuns {
		summary := cmp.Or(wsOneLineSummary(rn.GetFailure()), wsOneLineSummary(rn.GetReply()))
		sumCol := th.FGSecondary
		if rn.GetFailure() != "" {
			sumCol = th.Error
		}
		recentRunsH++
		if summary != "" {
			recentRunsH++
		}
		recentBody = append(recentBody, m.VStack(
			m.HStack(
				m.Text(cmp.Or(state.CleanText(rn.GetTitle()), rn.GetId()), m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, cmp.Or(wsCleanLabel(rn.GetState()), "Done"), wsStateColor(th, rn.GetState())),
				m.Text(wsFormatTime(rn.GetEnded()), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			func() m.Node {
				if summary != "" {
					return m.Text(summary, m.NewStyle().FGColor(sumCol).Truncate())
				}
				return nil
			}(),
		).Gap(0).Key("rrun-"+rn.GetId()))
	}
	runEmptyMsg := wsOfflineEmpty(p.app, "No runs")
	recentLbl := microLabel(th, wsMicroCountLabel("Recent runs", len(recentRuns)))
	if runShowEmptyOrErr {
		runNodes = append(runNodes, wsKeyNode("ws-run-status", wsEmptyOrErr(th, runnerLoading, "Loading runs…", runnerErr, runnerUnimpl, runEmptyMsg)))
	} else if len(recentRuns) == 0 && len(liveRuns) == 0 {
		runNodes = append(runNodes, m.VStack(
			recentLbl,
			m.Text(runEmptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-run-recent"))
	} else if len(recentBody) > 0 {
		runNodes = append(runNodes, wsKeyNode("ws-run-recent", editorialSection(L, recentLbl,
			m.VStack(recentBody...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)))
	}

	runListEst := 2
	if runShowEmptyOrErr {
		if !runnerLoading && runnerErr != "" {
			runListEst += wsModalWrappedRows(runnerErr, runErrW)
		} else if !runnerLoading {
			runListEst += wsModalWrappedRows(runEmptyMsg, runErrW)
		} else {
			runListEst++
		}
	} else {
		if runnerErr != "" {
			runListEst += wsModalWrappedRows(runnerErr, runErrW)
		}
		if len(liveRuns) > 0 {
			runListEst += 2 + len(liveRuns)*4 + max(0, len(liveRuns)-1)*L.GapBlock
		}
		if len(runnerDelivs) > 0 {
			runListEst += 2 + delivCardsH + max(0, delivCardCount-1)*L.GapBlock
			if delivErr != "" {
				runListEst += wsModalWrappedRows(delivErr, runErrW)
			}
		} else if delivErr != "" {
			runListEst += 2 + wsModalWrappedRows(delivErr, runErrW)
		}
		if len(recentRuns) == 0 && len(liveRuns) == 0 {
			runListEst += 1 + wsModalWrappedRows(runEmptyMsg, runErrW)
		} else if len(recentBody) > 0 {
			runListEst += 2 + recentRunsH + max(0, len(recentBody)-1)*L.GapBlock
		}
		runListEst += max(0, len(runNodes)-1) * L.GapBlock
	}
	runListScrolls := wsWillScroll(win.H, 7, runListEst)

	runSvcEst := 2
	if len(runnerSvcs) == 0 {
		switch {
		case runnerLoading:
			runSvcEst++
		case svcErr != "":
			runSvcEst += wsModalWrappedRows(svcErr, runErrW)
		case runnerErr != "":
			runSvcEst++
		default:
			runSvcEst += wsModalWrappedRows(svcEmptyMsg, runErrW)
		}
	} else {
		if svcErr != "" {
			runSvcEst += wsModalWrappedRows(svcErr, runErrW) + L.GapBlock
		}
		runSvcEst += runSvcsH + max(0, len(runnerSvcs)-1)*L.GapBlock
	}
	refreshRunner := func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "Runs")
			return
		}
		reloadRunner(0)
	}
	var runSvcScrolls, runAllScrolls bool
	var body m.Node
	if narrowSplit {
		combined := make([]m.Node, 0, len(runNodes)+len(svcNodes)+2)
		combined = append(combined, runNodes...)
		narrowEst := runListEst
		if !(runShowEmptyOrErr && runnerErr != "" && len(runnerSvcs) == 0) {
			combined = append(combined,
				m.Divider().Key("ws-run-svc-div"),
				wsKeyNode("ws-run-svc-hdr", sectionHeading(th, fmt.Sprintf("Background Services (%d/%d up)", upSvcs, len(runnerSvcs)), "")),
			)
			combined = append(combined, svcNodes...)
			narrowEst += runSvcEst + 3*L.GapBlock
		}
		runAllScrolls = wsWillScroll(win.H, 7, narrowEst)
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, "Runs"), refreshBtn("ws-run-ref", "Refresh", refreshRunner)),
			wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-run-scroll", runAllScrolls), Focusable: runAllScrolls,
				HandleRef: runNarrowScrollRef,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsPaneWrapScroll(L, runAllScrolls, 0, combined...))),
		)
	} else {
		runSvcScrolls = wsWillScroll(win.H, 7, runSvcEst)
		body = m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
				paneHeader(L, th, wsPaneTitle(th, "Runs"), refreshBtn("ws-run-ref", "Refresh", refreshRunner)),
				wsScrollWrapPad(1, 1, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-run-list", runListScrolls), Focusable: runListScrolls,
					HandleRef: runListScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, runListScrolls, 1, runNodes...))),
			),
			m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Background Services (%d/%d up)", upSvcs, len(runnerSvcs))), nil),
				wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-run-svcs", runSvcScrolls), Focusable: runSvcScrolls,
					HandleRef: runSvcScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, runSvcScrolls, 0, svcNodes...))),
			),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	resolveRunTarget := func(target string) string {
		switch target {
		case "__run_svcs__":
			if narrowSplit {
				if runAllScrolls {
					return "ws-run-scroll"
				}
				if firstSvcBtn != "" {
					return firstSvcBtn
				}
				if firstRunBtn != "" {
					return firstRunBtn
				}
				return "ws-run-ref"
			}
			if runSvcScrolls {
				return "ws-run-svcs"
			}
			if firstSvcBtn != "" {
				return firstSvcBtn
			}
			if runListScrolls {
				return "ws-run-list"
			}
			if firstRunBtn != "" {
				return firstRunBtn
			}
			return "ws-run-ref"
		case "__run_list__":
			if narrowSplit {
				if runAllScrolls {
					return "ws-run-scroll"
				}
				if firstRunBtn != "" {
					return firstRunBtn
				}
				if firstSvcBtn != "" {
					return firstSvcBtn
				}
				return "ws-run-ref"
			}
			if runListScrolls {
				return "ws-run-list"
			}
			if firstRunBtn != "" {
				return firstRunBtn
			}
			if runSvcScrolls {
				return "ws-run-svcs"
			}
			if firstSvcBtn != "" {
				return firstSvcBtn
			}
			return "ws-run-ref"
		}
		return target
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-run-scroll", narrowSplit && runAllScrolls, uiModalOpen, func() string {
		return resolveRunTarget("__run_list__")
	})
	useWsScrollFocusRescue(c, focusEpoch, "ws-run-list", !narrowSplit && runListScrolls, uiModalOpen, func() string {
		return resolveRunTarget("__run_list__")
	})
	useWsScrollFocusRescue(c, focusEpoch, "ws-run-svcs", !narrowSplit && runSvcScrolls, uiModalOpen, func() string {
		return resolveRunTarget("__run_svcs__")
	})

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		pf := pendingConfirmFocusRef.Current.Load()
		if pf == nil || pf.focusID == "" || activeConfirmStopSvc || activeConfirmDropDeliv {
			return nil
		}
		if !pendingConfirmFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		target := pf.focusID
		if target != "__run_svcs__" && target != "__run_list__" && !mountedBtns[target] {
			if strings.HasPrefix(pf.forKey, "svc:") {
				target = "__run_svcs__"
			} else {
				target = "__run_list__"
			}
		}
		resolved := resolveRunTarget(target)
		focusEpoch.allowTarget(resolved)
		appHandle.SetFocus(resolved)
		return nil
	}, confirmStopSvc, activeConfirmStopSvc, confirmDropDeliv, activeConfirmDropDeliv, narrowSplit, runSvcScrolls, runAllScrolls, runListScrolls, firstRunBtn, firstSvcBtn, busy.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if runnerLoading || (p.app.Client() != nil && runnerRuns == nil && runnerErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(resolveRunTarget("__run_list__"))
		}
		return nil
	}, p.focusSeq, runnerLoading, runnerRuns, runnerSvcs, runnerDelivs, runnerErr, narrowSplit, runSvcScrolls, runAllScrolls, runListScrolls, firstRunBtn, firstSvcBtn, uiModalOpen)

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
		case "runner":
			if pf.waitSeq > 0 {
				if runDone.ok < pf.waitSeq {
					if runDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if runnerDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if runnerLoading {
				return nil
			}
		case "runner_settle":
			if pf.waitSeq > 0 {
				if (runDone.ok < pf.waitSeq && runDone.err < pf.waitSeq) || runnerDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if runnerLoading {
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
		if pf.fallback != "" && !mountedBtns[target] {
			target = pf.fallback
		}
		appHandle.SetFocus(resolveRunTarget(target))
		return nil
	}, runnerLoading, runnerRuns, runnerSvcs, runnerDelivs, narrowSplit, runSvcScrolls, runAllScrolls, runListScrolls, firstRunBtn, firstSvcBtn, busy.tick, runDone.tick, uiModalOpen)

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
	}, body)
})
