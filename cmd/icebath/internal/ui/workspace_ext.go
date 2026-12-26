package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	lspv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

type wsMcpProbeState struct {
	server string
	resp   *mcpv1.ProbeResponse
	err    string
	unimpl bool
}

type wsMcpActiveLogin struct {
	loginID   string
	profile   string
	switchSeq uint64
}

type wsActiveExtReview struct {
	token     string
	profile   string
	switchSeq uint64
}

type wsMcpLoginState struct {
	Seq       uint64
	loginSeq  uint64
	profile   string
	switchSeq uint64
	Open      bool
	Server    string
	LoginID   string
	Link      string
	Code      string
	Redirect  string
	Note      string
	Status    string
	Err       string
	Done      bool
}

type wsExtCatalogDoneSeqs struct {
	catOK, catErr   uint64
	extsOK, extsErr uint64
	tick            uint64
}

type wsRpcWidgetsState struct {
	seq      uint64
	profile  string
	linkRev  uint64
	storeRev uint64
	loaded   bool
	items    []*extensionsv1.Widget
}

// =============================================================================
// Extensions: MCP
// =============================================================================

var wsMcpComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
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

	mcpDone, updateMcpDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	mcpModalFocusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateMcpDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	mcpServers, updateMcpServers := m.UseUpdater(c, []*mcpv1.Server(nil))
	setMcpServers := func(v []*mcpv1.Server) {
		updateMcpServers(func([]*mcpv1.Server) []*mcpv1.Server { return v })
	}
	mcpLoadingState, updateMcpLoading := m.UseUpdater(c, wsBoolState{})
	mcpLoading := mcpLoadingState.val
	setMcpLoading := func(v bool) { wsUpdateBool(updateMcpLoading, nil, v) }
	mcpErrState, updateMcpErr := m.UseUpdater(c, wsErrState{})
	mcpErr, mcpUnimpl := mcpErrState.err, mcpErrState.unimpl
	mcpListSeqRef := m.UseRef(c, &atomic.Uint64{})
	mcpListDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	mcpUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	selMcpState, updateSelMcp := m.UseUpdater(c, wsStrState{})
	selMcp := selMcpState.val
	setSelMcp := func(v string) { wsUpdateStr(updateSelMcp, nil, v) }
	selMcpRef := m.UseRef(c, &wsAtomicString{})
	mcpSelMu := m.UseRef(c, &sync.Mutex{}).Current
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	mcpRollbackResyncState, updateMcpRollbackResync := m.UseUpdater(c, wsBoolState{})
	mcpRollbackResync := mcpRollbackResyncState.val
	setMcpRollbackResync := func(v bool) { wsUpdateBool(updateMcpRollbackResync, nil, v) }
	mcpProbeRollbackResyncState, updateMcpProbeRollbackResync := m.UseUpdater(c, wsBoolState{})
	mcpProbeRollbackResync := mcpProbeRollbackResyncState.val
	setMcpProbeRollbackResync := func(v bool) { wsUpdateBool(updateMcpProbeRollbackResync, nil, v) }
	mcpNarrowScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	mcpLeftScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	mcpRightScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, mcpNarrowScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, mcpLeftScrollRef, p.profile, profileSwitchSeq)
	useWsScrollReset(c, mcpRightScrollRef, selMcp, p.profile, profileSwitchSeq)
	mcpProbe, updateMcpProbe := m.UseUpdater(c, wsMcpProbeState{})
	setMcpProbe := func(v wsMcpProbeState) {
		updateMcpProbe(func(wsMcpProbeState) wsMcpProbeState { return v })
	}
	mcpProbeLoadingState, updateMcpProbeLoading := m.UseUpdater(c, wsBoolState{})
	mcpProbeLoading := mcpProbeLoadingState.val
	setMcpProbeLoading := func(v bool) { wsUpdateBool(updateMcpProbeLoading, nil, v) }
	focusedMcpToggle, setFocusedMcpToggle := m.UseState(c, "")
	mcpSeqRef := m.UseRef(c, &atomic.Uint64{})
	mcpLogin, updateMcpLogin := m.UseUpdater(c, wsMcpLoginState{})
	setMcpLogin := func(v wsMcpLoginState) {
		v.Seq = nextWsStateSeq.Add(1)
		updateMcpLogin(func(wsMcpLoginState) wsMcpLoginState { return v })
	}
	mcpLoginPaste, updateMcpLoginPaste := m.UseUpdater(c, "")
	setMcpLoginPaste := func(v string) {
		updateMcpLoginPaste(func(string) string { return v })
	}
	mcpLoginCancelRef := m.UseRef(c, &atomic.Pointer[context.CancelFunc]{})
	mcpCbCancelRef := m.UseRef(c, &atomic.Pointer[context.CancelFunc]{})
	mcpLoginActiveRef := m.UseRef(c, &atomic.Pointer[wsMcpActiveLogin]{})
	mcpLoginOpenRef := m.UseRef(c, &atomic.Uint64{})
	mcpLoginSeqRef := m.UseRef(c, &atomic.Uint64{})
	pendingMcpModalFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingModalFocus]{})
	mcpModalFocusTick, updateMcpModalFocusTick := m.UseUpdater(c, uint64(0))
	setPendingMcpModalFocus := func(seq, gen, reqEpoch uint64, id string) {
		pendingMcpModalFocusRef.Current.Store(&wsPendingModalFocus{seq: seq, gen: gen, epoch: reqEpoch, id: id})
		updateMcpModalFocusTick(func(t uint64) uint64 { return t + 1 })
	}

	sendCancelMcpLogin := func(profile, loginID string, switchSeq uint64) {
		if loginID == "" || !wsProfileSeqCurrent(p.app, profile, switchSeq) {
			return
		}
		cli := p.app.Client()
		if cli == nil || !wsProfileSeqCurrent(p.app, profile, switchSeq) {
			return
		}
		go func() {
			if !wsProfileSeqCurrent(p.app, profile, switchSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = mcpv1connect.NewMcpServiceClient(cli.Conn()).CancelLogin(ctx, &mcpv1.CancelLoginRequest{
				Profile: profile,
				Id:      loginID,
			})
		}()
	}

	cancelMcpLoginFor := func(profile string, switchSeq uint64) {
		mcpLoginSeqRef.Current.Add(1)
		mcpLoginOpenRef.Current.Store(0)
		mcpModalFocusEpoch.onBlurCapture(nil)
		pendingMcpModalFocusRef.Current.Store(nil)
		active := mcpLoginActiveRef.Current.Swap(nil)
		loginID := ""
		loginProfile := profile
		loginSwitchSeq := switchSeq
		if !mcpLogin.Done && mcpLogin.LoginID != "" {
			loginID = mcpLogin.LoginID
			if mcpLogin.profile != "" {
				loginProfile = mcpLogin.profile
			}
			loginSwitchSeq = mcpLogin.switchSeq
		}
		if active != nil && active.loginID != "" {
			loginID = active.loginID
			if active.profile != "" {
				loginProfile = active.profile
			}
			loginSwitchSeq = active.switchSeq
		}
		if cp := mcpLoginCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
			(*cp)()
		}
		if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
			(*cp)()
		}
		setMcpLogin(wsMcpLoginState{})
		setMcpLoginPaste("")
		if loginID != "" && wsProfileSeqCurrent(p.app, loginProfile, loginSwitchSeq) {
			sendCancelMcpLogin(loginProfile, loginID, loginSwitchSeq)
		}
	}
	cancelMcpLogin := func() {
		wasOpen := mcpLogin.Open
		cancelMcpLoginFor(p.profile, profileSwitchSeq)
		if wasOpen {
			setPendingFocus(&wsPendingFocus{target: "__mcp_scroll__", fromModal: true})
		}
	}

	needMcpDoneFocusRef := m.UseRef(c, false)
	m.UseEffect(c, func() m.Cleanup {
		needMcpDoneFocusRef.Current = mcpLogin.Open && mcpLogin.Done
		return nil
	}, mcpLogin.Open, mcpLogin.Done)

	m.UseEffect(c, func() m.Cleanup {
		if mcpLogin.Open && mcpLogin.Done && needMcpDoneFocusRef.Current && appHandle.SetFocus != nil && uiModalCount() <= 1 {
			needMcpDoneFocusRef.Current = false
			mcpModalFocusEpoch.allowTarget("ws-mcp-login-cancel")
			appHandle.SetFocus("ws-mcp-login-cancel")
		}
		return nil
	}, mcpLogin.Open, mcpLogin.Done, uiModalStacked)

	mcpPasteKey := ""
	if mcpLogin.Open && mcpLogin.LoginID != "" && !mcpLogin.Done {
		mcpPasteKey = mcpLogin.LoginID
	}
	prevMcpPasteKeyRef := m.UseRef(c, "")
	needMcpPasteFocusRef := m.UseRef(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if mcpPasteKey != prevMcpPasteKeyRef.Current {
			prevMcpPasteKeyRef.Current = mcpPasteKey
			needMcpPasteFocusRef.Current = mcpPasteKey != ""
		}
		if mcpPasteKey != "" && needMcpPasteFocusRef.Current && !uiModalStacked && uiModalCount() <= 1 && appHandle.SetFocus != nil {
			needMcpPasteFocusRef.Current = false
			mcpModalFocusEpoch.allowTarget("ws-mcp-login-paste")
			appHandle.SetFocus("ws-mcp-login-paste")
		}
		return nil
	}, mcpPasteKey, uiModalStacked)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingMcpModalFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if !mcpLogin.Open || mcpLogin.Done || mcpLoginSeqRef.Current.Load() != pf.seq || !gate.valid(pf.gen) {
			pendingMcpModalFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.epoch != 0 && !mcpModalFocusEpoch.canFocus(pf.epoch) {
			pendingMcpModalFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if uiModalStacked || uiModalCount() > 1 {
			return nil
		}
		if !pendingMcpModalFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if appHandle.SetFocus != nil {
			mcpModalFocusEpoch.allowTarget(pf.id)
			appHandle.SetFocus(pf.id)
		}
		return nil
	}, mcpLogin.Open, mcpLogin.Done, uiModalStacked, mcpModalFocusTick)

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			mcpUnlocks.clear()
			mcpModalFocusEpoch.onBlurCapture(nil)
			pendingMcpModalFocusRef.Current.Store(nil)
			mcpListSeqRef.Current.Add(1)
			mcpSelMu.Lock()
			selMcpRef.Current.Store("")
			mcpSeqRef.Current.Add(1)
			mcpSelMu.Unlock()
			mcpLoginSeqRef.Current.Add(1)
			mcpLoginOpenRef.Current.Store(0)
			active := mcpLoginActiveRef.Current.Swap(nil)
			if cp := mcpLoginCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
				(*cp)()
			}
			if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
				(*cp)()
			}
			if active != nil && active.loginID != "" && wsProfileSeqCurrent(p.app, active.profile, active.switchSeq) {
				sendCancelMcpLogin(active.profile, active.loginID, active.switchSeq)
			}
		}
	}, m.OnMount)

	probeMcpWithSeq := func(name string, profGen, seq uint64) {
		cli := p.app.Client()
		keepProbe := func() bool {
			return mcpSeqRef.Current.Load() == seq && gate.valid(profGen) && (name == "" || selMcpRef.Current.Load() == name)
		}
		if cli == nil || name == "" {
			updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
				if !keepProbe() {
					return cur
				}
				if name == "" || cur.server != name {
					return wsMcpProbeState{server: name}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			wsUpdateBool(updateMcpProbeLoading, keepProbe, false)
			wsUpdateBool(updateMcpProbeRollbackResync, keepProbe, false)
			return
		}
		if !gate.valid(profGen) {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				wsUpdateBool(updateMcpProbeLoading, keepProbe, false)
				wsUpdateBool(updateMcpProbeRollbackResync, func() bool {
					return keepProbe() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return
		}
		keepProbeLoad := func() bool {
			return keepProbe() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		if keepProbeLoad() {
			updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
				if !keepProbeLoad() {
					return cur
				}
				if cur.server != name {
					return wsMcpProbeState{server: name}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
		}
		wsUpdateBool(updateMcpProbeLoading, keepProbe, true)
		go func() {
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepProbe() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateMcpProbeLoading, keepProbe, false)
						wsUpdateBool(updateMcpProbeRollbackResync, func() bool {
							return keepProbe() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if mcpSeqRef.Current.Load() == seq && gate.valid(profGen) {
					wsUpdateBool(updateMcpProbeLoading, keepProbe, false)
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepProbe() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Probe(ctx, &mcpv1.ProbeRequest{
				Profile: reqProfile, Name: name, Live: true,
			})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepProbe() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
					if !keepProbeLoad() {
						return cur
					}
					var prevResp *mcpv1.ProbeResponse
					if cur.server == name {
						prevResp = cur.resp
					}
					return wsMcpProbeState{
						server: name,
						resp:   prevResp,
						err:    msg,
						unimpl: unimpl,
					}
				})
				updateMcpProbeRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepProbe() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						return cur
					}
					if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
				return
			}
			updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
				if !keepProbeLoad() {
					return cur
				}
				return wsMcpProbeState{server: name, resp: resp}
			})
			updateMcpProbeRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepProbe() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
					return cur
				}
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
				}
				return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
			})
		}()
	}

	probeMcp := func(name string, expectedGen uint64) {
		mcpSelMu.Lock()
		if name != "" && selMcpRef.Current.Load() != name {
			mcpSelMu.Unlock()
			return
		}
		profGen, seq, ok := gate.begin(expectedGen, mcpSeqRef.Current)
		mcpSelMu.Unlock()
		if !ok {
			return
		}
		probeMcpWithSeq(name, profGen, seq)
	}

	reloadMcp := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, mcpListSeqRef.Current)
		if !ok {
			return 0
		}
		keepMcp := func() bool {
			return mcpListSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepMcp() {
				mcpUnlocks.runUpTo(seq)
			}
			mcpSelMu.Lock()
			var probeSeq uint64
			bumpedProbe := false
			if keepMcp() {
				probeSeq = mcpSeqRef.Current.Add(1)
				bumpedProbe = true
			}
			mcpSelMu.Unlock()
			wsUpdateBool(updateMcpLoading, keepMcp, false)
			wsUpdateBool(updateMcpRollbackResync, keepMcp, false)
			if bumpedProbe {
				wsUpdateBool(updateMcpProbeLoading, func() bool {
					return mcpSeqRef.Current.Load() == probeSeq && gate.valid(profGen)
				}, false)
				wsUpdateBool(updateMcpProbeRollbackResync, func() bool {
					return mcpSeqRef.Current.Load() == probeSeq && gate.valid(profGen)
				}, false)
				updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
					if mcpSeqRef.Current.Load() != probeSeq || !gate.valid(profGen) {
						return cur
					}
					cur.err = ""
					cur.unimpl = false
					return cur
				})
			}
			if keepMcp() {
				wsUpdateErr(updateMcpErr, keepMcp, "", false)
				wsStoreMaxU64(mcpListDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "mcp", seq, false)
				updateMcpDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepMcp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				mcpUnlocks.runUpTo(seq)
				wsUpdateBool(updateMcpLoading, keepMcp, false)
				wsUpdateBool(updateMcpRollbackResync, func() bool {
					return keepMcp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			mcpUnlocks.add(seq, fn)
		}
		keepMcpLoad := func() bool {
			return keepMcp() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateMcpLoading, keepMcp, true)
		if keepMcpLoad() {
			wsUpdateErr(updateMcpErr, keepMcpLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepMcp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						mcpUnlocks.runUpTo(seq)
						wsUpdateBool(updateMcpLoading, keepMcp, false)
						wsUpdateBool(updateMcpRollbackResync, func() bool {
							return keepMcp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepMcp() {
					mcpUnlocks.runUpTo(seq)
					wsUpdateBool(updateMcpLoading, keepMcp, false)
					if loadOK {
						wsStoreMaxU64(mcpListDoneSeqRef.Current, seq)
						updateMcpDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepMcpLoad() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(mcpListDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "mcp", seq, false)
						updateMcpDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepMcpLoad() {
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
			if !keepMcp() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).List(ctx, &mcpv1.ListRequest{Profile: reqProfile})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepMcp() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateMcpErr, keepMcpLoad, msg, unimpl)
				updateMcpRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepMcp() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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
			wsUpdateErr(updateMcpErr, keepMcpLoad, "", false)
			if resp != nil {
				servers := resp.GetServers()
				updateMcpServers(func(cur []*mcpv1.Server) []*mcpv1.Server {
					if !keepMcpLoad() {
						return cur
					}
					return servers
				})
				updateMcpRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepMcp() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						return cur
					}
					if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
				loadOK = true
				curSel := selMcpRef.Current.Load()
				if curSel != "" {
					found := false
					for _, s := range servers {
						if s.GetName() == curSel {
							found = true
							break
						}
					}
					if !found {
						mcpSelMu.Lock()
						cleared := false
						var probeSeq uint64
						if keepMcpLoad() && selMcpRef.Current.CompareAndSwap(curSel, "") {
							probeSeq = mcpSeqRef.Current.Add(1)
							cleared = true
						}
						mcpSelMu.Unlock()
						if cleared {
							wsUpdateStr(updateSelMcp, func() bool {
								return gate.valid(profGen) && selMcpRef.Current.Load() == ""
							}, "")
							updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
								if mcpSeqRef.Current.Load() != probeSeq || !gate.valid(profGen) {
									return cur
								}
								return wsMcpProbeState{}
							})
							wsUpdateBool(updateMcpProbeLoading, func() bool {
								return mcpSeqRef.Current.Load() == probeSeq && gate.valid(profGen)
							}, false)
							wsUpdateBool(updateMcpProbeRollbackResync, func() bool {
								return mcpSeqRef.Current.Load() == probeSeq && gate.valid(profGen)
							}, false)
						}
					}
				}
			} else {
				updateMcpRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepMcp() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						return cur
					}
					if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
				loadOK = true
			}
		}()
		return seq
	}

	mcpScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			prevProfile := lastProfileRef.Current
			prevSwitchSeq := lastProfileSwitchSeqRef.Current
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			mcpUnlocks.clear()
			mcpModalFocusEpoch.onBlurCapture(nil)
			pendingMcpModalFocusRef.Current.Store(nil)
			mcpListSeqRef.Current.Add(1)
			mcpSelMu.Lock()
			selMcpRef.Current.Store("")
			mcpSeqRef.Current.Add(1)
			mcpSelMu.Unlock()
			setMcpServers(nil)
			wsUpdateErr(updateMcpErr, nil, "", false)
			setMcpLoading(false)
			setSelMcp("")
			setMcpProbe(wsMcpProbeState{})
			setMcpProbeLoading(false)
			setFocusedMcpToggle("")
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			cancelMcpLoginFor(prevProfile, prevSwitchSeq)
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setMcpRollbackResync(false)
		setMcpProbeRollbackResync(false)
		reloadMcp(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if mcpScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		anyResync := mcpRollbackResync || mcpProbeRollbackResync
		if !rollbackChanged && !anyResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		mcpUnloaded := mcpListSeqRef.Current.Load() == 0 || mcpListDoneSeqRef.Current.Load() < mcpListSeqRef.Current.Load()
		if mcpRollbackResync || (rollbackChanged && (mcpUnloaded || mcpLoading)) {
			setMcpRollbackResync(false)
			reloadMcp(0)
		}
		curSel := selMcpRef.Current.Load()
		probeUnloaded := curSel != "" && (mcpProbe.server != curSel || (mcpProbe.resp == nil && mcpProbe.err == ""))
		if curSel != "" && (mcpProbeRollbackResync || (rollbackChanged && (probeUnloaded || mcpProbeLoading))) {
			setMcpProbeRollbackResync(false)
			probeMcp(curSel, 0)
		} else if mcpProbeRollbackResync {
			setMcpProbeRollbackResync(false)
		}
		return nil
	}, rollbackSeq, mcpRollbackResync, mcpProbeRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	openMcpBrowserLink := func(link string) {
		if strings.TrimSpace(link) == "" {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			_, _ = icebath.OpenAction(ctx, &slashv1.UiAction{
				Kind:     slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION,
				Target:   icebath.ActionOpen,
				Argument: link,
			}, nil)
		}()
	}

	startMcpLogin := func(serverName string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		if serverName == "" || mcpLogin.Open || mcpLoginOpenRef.Current.Load() != 0 {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, serverName)
			return
		}
		unlock, ok := busy.tryLock("mcp:login", serverName)
		if !ok {
			return
		}
		if mcpLoginOpenRef.Current.Load() != 0 {
			unlock()
			return
		}
		profGen, seq, ok := gate.begin(0, mcpLoginSeqRef.Current)
		if !ok {
			unlock()
			return
		}
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			unlock()
			return
		}
		mcpLoginOpenRef.Current.Store(seq)
		pendingActionFocusRef.Current.Store(nil)
		mcpModalFocusEpoch.onBlurCapture(nil)
		pendingMcpModalFocusRef.Current.Store(nil)
		loginProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Minute)
		cFn := cancel
		mcpLoginCancelRef.Current.Store(&cFn)
		if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
			(*cp)()
		}
		mcpLoginActiveRef.Current.Store(nil)
		setMcpLoginPaste("")
		setMcpLogin(wsMcpLoginState{
			loginSeq:  seq,
			profile:   loginProfile,
			switchSeq: reqSwitchSeq,
			Open:      true,
			Server:    serverName,
			Status:    "Starting OAuth sign-in…",
		})
		go func() {
			handedOff := false
			committed := false
			var curEntry *wsMcpActiveLogin
			var doneSeq uint64
			sameCommittedProfile := func() bool {
				if p.app == nil || p.app.Context().Err() != nil {
					return false
				}
				if p.app.Link != nil {
					lk := p.app.Link.Get()
					if lk.ProfileSwitchSeq != reqSwitchSeq || (loginProfile != "" && lk.Profile != loginProfile) {
						return false
					}
				}
				return true
			}
			clearStaleLogin := func() {
				if mcpLoginSeqRef.Current.CompareAndSwap(seq, seq+1) {
					doneSeq = seq + 1
				}
				mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
				if curEntry != nil {
					mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
				}
				mcpLoginOpenRef.Current.CompareAndSwap(seq, 0)
				if doneSeq == 0 || mcpLoginSeqRef.Current.Load() != doneSeq {
					return
				}
				if gate.valid(profGen) {
					if curEntry != nil {
						if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
							(*cp)()
						}
					}
					mcpModalFocusEpoch.onBlurCapture(nil)
					pendingMcpModalFocusRef.Current.Store(nil)
					closeVer := nextWsStateSeq.Add(1)
					dSeq := doneSeq
					updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
						if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq || prev.loginSeq != seq {
							return prev
						}
						return wsMcpLoginState{Seq: closeVer}
					})
					updateMcpLoginPaste(func(prev string) string {
						if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq {
							return prev
						}
						return ""
					})
					setPendingFocus(&wsPendingFocus{
						originID:  "ws-mcp-signin-" + serverName,
						fromModal: true,
						target:    "__mcp_scroll__",
					})
				}
			}
			defer func() {
				mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
				if curEntry != nil {
					mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
				}
				if !committed {
					clearStaleLogin()
				}
				if !handedOff {
					unlock()
				}
			}()
			defer cancel()
			if mcpLoginSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
				return
			}
			stream, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Login(ctx, &mcpv1.LoginRequest{
				Profile: loginProfile,
				Name:    serverName,
			})
			if err != nil {
				if mcpLoginSeqRef.Current.CompareAndSwap(seq, seq+1) {
					doneSeq = seq + 1
					mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
					if curEntry != nil {
						mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
					}
					errMsg := state.ErrorMessage(err)
					if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == doneSeq {
						committed = true
						pendingMcpModalFocusRef.Current.Store(nil)
						loginVer := nextWsStateSeq.Add(1)
						dSeq := doneSeq
						updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
							if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq || prev.loginSeq != seq {
								return prev
							}
							if !sameCommittedProfile() {
								mcpModalFocusEpoch.onBlurCapture(nil)
								pendingMcpModalFocusRef.Current.Store(nil)
								mcpLoginOpenRef.Current.CompareAndSwap(seq, 0)
								return wsMcpLoginState{Seq: loginVer}
							}
							return wsMcpLoginState{
								Seq:       loginVer,
								loginSeq:  seq,
								profile:   loginProfile,
								switchSeq: reqSwitchSeq,
								Open:      true,
								Server:    serverName,
								Err:       errMsg,
								Done:      true,
							}
						})
						updateMcpLoginPaste(func(prev string) string {
							if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq {
								return prev
							}
							return ""
						})
						if gate.valid(profGen) && sameCommittedProfile() && mcpLoginSeqRef.Current.Load() == doneSeq {
							p.app.Notify("error", serverName, errMsg)
						}
					}
				}
				return
			}
			defer stream.Close()
			cur := wsMcpLoginState{
				loginSeq:  seq,
				profile:   loginProfile,
				switchSeq: reqSwitchSeq,
				Open:      true,
				Server:    serverName,
				Status:    "Waiting for authorization…",
			}
			openedLink := false
			for {
				ev, rerr := stream.Receive()
				if mcpLoginSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
					if rerr == nil && ev != nil && ev.GetDone() && state.CleanText(ev.GetError()) == "" && mcpLoginSeqRef.Current.Load() == seq {
						wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
						if selMcpRef.Current.Load() == serverName {
							wsMarkMutationRollbackResync(updateMcpProbeRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
						}
					} else if rerr == nil && ev != nil && ev.GetId() != "" && wsProfileSeqCurrent(p.app, loginProfile, reqSwitchSeq) {
						sendCancelMcpLogin(loginProfile, ev.GetId(), reqSwitchSeq)
					}
					return
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						break
					}
					if errors.Is(rerr, context.Canceled) && ctx.Err() != nil {
						mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
						if curEntry != nil {
							mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
						}
						return
					}
					if !mcpLoginSeqRef.Current.CompareAndSwap(seq, seq+1) {
						return
					}
					doneSeq = seq + 1
					mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
					if curEntry != nil {
						mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
					}
					cur.Err = state.ErrorMessage(rerr)
					cur.Done = true
					nextState := cur
					if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == doneSeq {
						committed = true
						if curEntry != nil {
							if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
								(*cp)()
							}
						}
						pendingMcpModalFocusRef.Current.Store(nil)
						nextState.Seq = nextWsStateSeq.Add(1)
						dSeq := doneSeq
						updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
							if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq || prev.loginSeq != seq {
								return prev
							}
							if !sameCommittedProfile() {
								mcpModalFocusEpoch.onBlurCapture(nil)
								pendingMcpModalFocusRef.Current.Store(nil)
								mcpLoginOpenRef.Current.CompareAndSwap(seq, 0)
								return wsMcpLoginState{Seq: nextState.Seq}
							}
							return nextState
						})
						updateMcpLoginPaste(func(prev string) string {
							if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq {
								return prev
							}
							return ""
						})
						if gate.valid(profGen) && sameCommittedProfile() && mcpLoginSeqRef.Current.Load() == doneSeq {
							p.app.Notify("error", serverName, nextState.Err)
						}
					}
					return
				}
				if ev.GetId() != "" {
					cur.LoginID = ev.GetId()
					entry := &wsMcpActiveLogin{
						loginID:   cur.LoginID,
						profile:   loginProfile,
						switchSeq: reqSwitchSeq,
					}
					if mcpLoginSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) || !mcpLoginActiveRef.Current.CompareAndSwap(curEntry, entry) {
						if wsProfileSeqCurrent(p.app, entry.profile, entry.switchSeq) {
							sendCancelMcpLogin(entry.profile, entry.loginID, entry.switchSeq)
						}
						return
					}
					curEntry = entry
					if mcpLoginSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
						if mcpLoginActiveRef.Current.CompareAndSwap(entry, nil) {
							if wsProfileSeqCurrent(p.app, entry.profile, entry.switchSeq) {
								sendCancelMcpLogin(entry.profile, entry.loginID, entry.switchSeq)
							}
						}
						return
					}
				}
				if ev.GetLink() != "" {
					cur.Link = ev.GetLink()
					cur.Status = "Finish sign-in in your browser, or paste the callback URL below."
					if !openedLink && mcpLoginSeqRef.Current.Load() == seq && gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
						openedLink = true
						openMcpBrowserLink(cur.Link)
					}
				}
				if ev.GetCode() != "" {
					cur.Code = ev.GetCode()
				}
				if ev.GetRedirect() != "" {
					cur.Redirect = ev.GetRedirect()
				}
				if ev.GetNote() != "" {
					cur.Note = state.CleanText(ev.GetNote())
				}
				if ev.GetDone() {
					if !mcpLoginSeqRef.Current.CompareAndSwap(seq, seq+1) {
						return
					}
					doneSeq = seq + 1
					mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
					if curEntry != nil {
						mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
					}
					cur.Done = true
					if errTxt := state.CleanText(ev.GetError()); errTxt != "" {
						cur.Err = errTxt
						nextState := cur
						if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == doneSeq {
							committed = true
							if curEntry != nil {
								if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
									(*cp)()
								}
							}
							pendingMcpModalFocusRef.Current.Store(nil)
							nextState.Seq = nextWsStateSeq.Add(1)
							dSeq := doneSeq
							updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
								if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq || prev.loginSeq != seq {
									return prev
								}
								if !sameCommittedProfile() {
									mcpModalFocusEpoch.onBlurCapture(nil)
									pendingMcpModalFocusRef.Current.Store(nil)
									mcpLoginOpenRef.Current.CompareAndSwap(seq, 0)
									return wsMcpLoginState{Seq: nextState.Seq}
								}
								return nextState
							})
							updateMcpLoginPaste(func(prev string) string {
								if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq {
									return prev
								}
								return ""
							})
							if gate.valid(profGen) && sameCommittedProfile() && mcpLoginSeqRef.Current.Load() == doneSeq {
								p.app.Notify("error", serverName, errTxt)
							}
						}
						return
					}
					if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == doneSeq {
						committed = true
						if disc := state.CleanText(ev.GetDiscoveryError()); disc != "" {
							p.app.Notify("warning", serverName, "Signed in, but tool discovery failed: "+disc)
						} else if ev.GetTools() > 0 {
							p.app.Notify("success", serverName, fmt.Sprintf("Signed in (%s available).", wsPlural(int(ev.GetTools()), "tool", "tools")))
						} else {
							p.app.Notify("success", serverName, "Signed in to "+serverName+".")
						}
						mcpModalFocusEpoch.onBlurCapture(nil)
						pendingMcpModalFocusRef.Current.Store(nil)
						mcpLoginOpenRef.Current.CompareAndSwap(seq, 0)
						doneLoginVer := nextWsStateSeq.Add(1)
						dSeq := doneSeq
						updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
							if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq || prev.loginSeq != seq {
								return prev
							}
							return wsMcpLoginState{Seq: doneLoginVer}
						})
						updateMcpLoginPaste(func(prev string) string {
							if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq {
								return prev
							}
							return ""
						})
						var waitSeq uint64
						if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
							waitSeq = reloadMcp(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
							}
						} else {
							wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
						}
						if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
							pf := &wsPendingFocus{
								originID:  "ws-mcp-signin-" + serverName,
								fromModal: true,
								target:    "__mcp_scroll__",
							}
							if waitSeq > 0 {
								pf.waitKey = "mcp"
								pf.waitSeq = waitSeq
								pf.waitBusyScope = "mcp:login"
							}
							setPendingFocus(pf)
							if selMcpRef.Current.Load() == serverName {
								probeMcp(serverName, profGen)
							}
						} else if gate.valid(profGen) {
							if waitSeq == 0 {
								wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
							}
							if selMcpRef.Current.Load() == serverName {
								wsMarkMutationRollbackResync(updateMcpProbeRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
							}
							pf := &wsPendingFocus{
								originID:  "ws-mcp-signin-" + serverName,
								fromModal: true,
								target:    "__mcp_scroll__",
							}
							if waitSeq > 0 {
								pf.waitKey = "mcp"
								pf.waitSeq = waitSeq
								pf.waitBusyScope = "mcp:login"
							}
							setPendingFocus(pf)
						}
					} else if mcpLoginSeqRef.Current.Load() == doneSeq {
						wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
						if selMcpRef.Current.Load() == serverName {
							wsMarkMutationRollbackResync(updateMcpProbeRollbackResync, gate, profGen, p.app, loginProfile, reqSwitchSeq)
						}
					}
					return
				}
				if mcpLoginSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) {
					return
				}
				nextState := cur
				nextState.Seq = nextWsStateSeq.Add(1)
				updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
					if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != seq || prev.loginSeq != seq {
						return prev
					}
					if !sameCommittedProfile() {
						return prev
					}
					return nextState
				})
			}
			if mcpLoginSeqRef.Current.CompareAndSwap(seq, seq+1) {
				doneSeq = seq + 1
				mcpLoginCancelRef.Current.CompareAndSwap(&cFn, nil)
				if curEntry != nil {
					mcpLoginActiveRef.Current.CompareAndSwap(curEntry, nil)
				}
				cur.Err = "Sign-in stream closed before completion."
				cur.Done = true
				nextState := cur
				if gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == doneSeq {
					committed = true
					if curEntry != nil {
						if cp := mcpCbCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
							(*cp)()
						}
					}
					pendingMcpModalFocusRef.Current.Store(nil)
					nextState.Seq = nextWsStateSeq.Add(1)
					dSeq := doneSeq
					updateMcpLogin(func(prev wsMcpLoginState) wsMcpLoginState {
						if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq || prev.loginSeq != seq {
							return prev
						}
						if !sameCommittedProfile() {
							mcpModalFocusEpoch.onBlurCapture(nil)
							pendingMcpModalFocusRef.Current.Store(nil)
							mcpLoginOpenRef.Current.CompareAndSwap(seq, 0)
							return wsMcpLoginState{Seq: nextState.Seq}
						}
						return nextState
					})
					updateMcpLoginPaste(func(prev string) string {
						if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != dSeq {
							return prev
						}
						return ""
					})
					if gate.valid(profGen) && sameCommittedProfile() && mcpLoginSeqRef.Current.Load() == doneSeq {
						p.app.Notify("error", serverName, nextState.Err)
					}
				}
			}
		}()
	}

	reconnectAllMcp := func() {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "MCP")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("mcp:reconnect", "all")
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Reload(ctx, &mcpv1.ReloadRequest{Profile: reqProfile})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "MCP", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "MCP", cmp.Or(state.CleanText(resp.GetMessage()), "MCP servers reconnected."))
				if reloadMcp(profGen, unlock) > 0 {
					handedOff = true
				}
				if curSel := selMcpRef.Current.Load(); curSel != "" {
					probeMcp(curSel, profGen)
				}
			} else {
				wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				if selMcpRef.Current.Load() != "" {
					wsMarkMutationRollbackResync(updateMcpProbeRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}
		}()
	}

	const mcpSplitBP = 116
	splitMcp := effW == 0 || effW >= mcpSplitBP
	mcpColW := effW
	if splitMcp && effW > 0 {
		mcpColW = effW / 2
	}
	mcpInnerW := 0
	if mcpColW > 0 {
		mcpInnerW = max(0, mcpColW-2*L.PaneX)
	}
	mcpErrW := 60
	if mcpInnerW > 0 {
		mcpErrW = max(24, mcpInnerW)
	}
	mcpCardInnerW := max(20, mcpErrW-2*L.CardX-2)

	mcpEmptyMsg := wsOfflineEmpty(p.app, "No MCP servers")
	mcpCardsH := 0
	mountedMcpBtns := make(map[string]bool)
	var mcpNodes []m.Node
	if len(mcpServers) == 0 {
		mcpNodes = append(mcpNodes, wsKeyNode("ws-mcp-status", wsEmptyOrErr(th, mcpLoading, "Loading MCP servers…", mcpErr, mcpUnimpl, mcpEmptyMsg)))
	} else if mcpErr != "" {
		mcpNodes = append(mcpNodes, wsKeyNode("ws-mcp-status", wsEmptyOrErr(th, false, "", mcpErr, mcpUnimpl, "")))
	}
	for _, item := range mcpServers {
		srv := item
		name := srv.GetName()
		selected := selMcp == name
		mcpEnScope := "mcp:en:" + name
		dotCol := wsStateColor(th, srv.GetState())
		if srv.GetError() != "" {
			dotCol = th.Error
		}
		stLbl := cmp.Or(wsCleanLabel(srv.GetState()), "Idle")
		meta := fmt.Sprintf("%s · %s", wsPlural(int(srv.GetTools()), "tool", "tools"), cmp.Or(srv.GetTransport(), "stdio"))
		if srv.GetNeedsAuth() {
			meta += " · Sign-in required"
		} else if srv.GetOauth() && srv.GetSignedIn() {
			meta += " · Signed in"
		}

		lines := []m.Node{
			m.HStack(
				toggleChipBusy("ws-mcp-en-"+name, srv.GetEnabled(), false, true, false, busy.has(mcpEnScope), func(next bool) {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, name)
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(mcpEnScope, "toggle")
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
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						if _, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Enable(ctx, &mcpv1.EnableRequest{
							Profile: reqProfile, Name: name, Enabled: next,
						}); err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", name, state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							if reloadMcp(profGen, unlock) > 0 {
								handedOff = true
							}
						} else {
							wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				}),
				m.Text(name, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusDot(th, func() string {
					if !srv.GetEnabled() || dotCol == th.FGSecondary {
						return "◦"
					}
					return "●"
				}(), stLbl, dotCol, dotCol, m.Color{}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("mcp-hdr"),
			m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("mcp-meta"),
		}
		srvCardH := 2 + 1 + 1
		if errTxt := state.CleanText(srv.GetError()); errTxt != "" {
			srvCardH += wsModalWrappedRows(errTxt, mcpCardInnerW)
			lines = append(lines, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("mcp-err"))
		}
		mcpActLabels := []string{"Tools"}
		mcpCardActs := []m.Node{
			wsKeyNode("mcp-tools", uiBtn("ws-mcp-tools-"+name, "Tools", m.ButtonText, m.RolePrimary, false, func() {
				if wsOffline(p.app) {
					wsNotifyOffline(p.app, name)
					return
				}
				mcpSelMu.Lock()
				profGen, selSeq, ok := gate.begin(0, mcpSeqRef.Current)
				if !ok {
					mcpSelMu.Unlock()
					return
				}
				selMcpRef.Current.Store(name)
				mcpSelMu.Unlock()
				stillCurrent := func() bool {
					return gate.valid(profGen) && mcpSeqRef.Current.Load() == selSeq && selMcpRef.Current.Load() == name
				}
				wsUpdateStr(updateSelMcp, func() bool {
					return gate.valid(profGen) && selMcpRef.Current.Load() == name
				}, name)
				if stillCurrent() {
					probeMcpWithSeq(name, profGen, selSeq)
				}
			})),
		}
		if srv.GetNeedsAuth() {
			signinDisabled := mcpLogin.Open || busy.has("mcp:login")
			signinLoading := (mcpLogin.Open && mcpLogin.Server == name) || busy.is("mcp:login", name)
			if !signinDisabled || signinLoading {
				mountedMcpBtns["ws-mcp-signin-"+name] = true
			}
			mcpActLabels = append(mcpActLabels, "  Sign In  ")
			mcpCardActs = append(mcpCardActs, wsKeyNode("mcp-signin", uiBtnLoading("ws-mcp-signin-"+name, "Sign In", m.ButtonFlat, m.RolePrimary, signinDisabled, signinLoading, func() {
				startMcpLogin(name)
			})))
		}
		mcpActLines := max(1, wsWrapTextLines(mcpCardInnerW, mcpActLabels, L.GapInline))
		srvCardH += 1 + mcpActLines + max(0, mcpActLines-1)*L.GapWrapY
		mcpCardsH += srvCardH
		lines = append(lines, wsKeyNode("mcp-acts", wsCardActionRow(L, mcpCardActs...)))
		bCol := th.Border
		if selected {
			bCol = th.Primary
		}
		mcpNodes = append(mcpNodes, wsKeyed("mcp-"+name, cardBoxColored(L, th, bCol, true, lines...)))
	}

	var curMcpProbe *mcpv1.ProbeResponse
	mcpProbeErr := ""
	mcpProbeUnimpl := false
	if selMcp != "" && mcpProbe.server == selMcp {
		curMcpProbe = mcpProbe.resp
		mcpProbeErr = mcpProbe.err
		mcpProbeUnimpl = mcpProbe.unimpl
	}
	mcpTools := curMcpProbe.GetTools()
	emptyToolMsg := "Select a server"
	if len(mcpServers) == 0 {
		emptyToolMsg = wsOfflineEmpty(p.app, "No tools")
	}
	var toolNodes []m.Node
	if selMcp == "" {
		toolNodes = append(toolNodes, m.Text(emptyToolMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-mcp-tools-status"))
	} else if mcpProbeLoading && curMcpProbe == nil {
		toolNodes = append(toolNodes, m.HStack(
			m.Spinner(m.SpinnerProps{}),
			m.Text("Probing "+selMcp+"…", m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).NoWrapText().Truncate()),
		).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).Clip()).Key("ws-mcp-tools-loading"))
	} else if curMcpProbe != nil {
		if mcpProbeErr != "" {
			toolNodes = append(toolNodes, wsKeyNode("ws-mcp-tools-probe-err", wsEmptyOrErr(th, false, "", mcpProbeErr, mcpProbeUnimpl, "")))
		}
		errTxt := state.CleanText(curMcpProbe.GetError())
		if errTxt != "" {
			toolNodes = append(toolNodes, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ws-mcp-tools-err"))
		}
		if nxt := state.CleanText(curMcpProbe.GetNextStep()); nxt != "" {
			toolNodes = append(toolNodes, m.Text(nxt, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ws-mcp-tools-next"))
		}
		if len(mcpTools) == 0 && errTxt == "" && mcpProbeErr == "" {
			toolNodes = append(toolNodes, m.Text("No tools", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-mcp-tools-empty"))
		}
		for _, item := range mcpTools {
			tl := item
			tName := tl.GetName()
			tOn := tl.GetEnabled()
			curMcp := selMcp
			toolScope := "mcp:tools:" + curMcp
			toolNodes = append(toolNodes, m.HStack(
				toggleChipBusy("ws-mcpt-"+curMcp+"-"+tName, tOn, false, true, false, busy.has(toolScope), func(next bool) {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, cmp.Or(curMcp, "MCP"))
						return
					}
					unlock, ok := busy.tryLock(toolScope, tName)
					if !ok {
						return
					}
					mcpSelMu.Lock()
					if curMcp != "" && selMcpRef.Current.Load() != curMcp {
						mcpSelMu.Unlock()
						unlock()
						return
					}
					profGen, seq, ok := gate.begin(0, mcpSeqRef.Current)
					mcpSelMu.Unlock()
					if !ok {
						unlock()
						return
					}
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						unlock()
						return
					}
					prevProbe := curMcpProbe
					reqProfile := p.profile
					reqSwitchSeq := profileSwitchSeq
					wsUpdateBool(updateMcpProbeLoading, func() bool {
						return mcpSeqRef.Current.Load() == seq && gate.valid(profGen) && (curMcp == "" || selMcpRef.Current.Load() == curMcp)
					}, false)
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
						resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).SetTools(ctx, &mcpv1.SetToolsRequest{
							Profile: reqProfile,
							Name:    curMcp,
							Tools:   map[string]bool{tName: next},
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", curMcp, state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							if resp != nil && prevProbe != nil && mcpSeqRef.Current.Load() == seq && selMcpRef.Current.Load() == curMcp {
								if cloned, ok := proto.Clone(prevProbe).(*mcpv1.ProbeResponse); ok {
									cloned.Tools = resp.GetTools()
									updateMcpProbe(func(cur wsMcpProbeState) wsMcpProbeState {
										if mcpSeqRef.Current.Load() != seq || !gate.valid(profGen) || selMcpRef.Current.Load() != curMcp {
											return cur
										}
										return wsMcpProbeState{server: curMcp, resp: cloned}
									})
								}
							} else if mcpSeqRef.Current.Load() != seq && selMcpRef.Current.Load() == curMcp {
								probeMcp(curMcp, profGen)
							}
							if reloadMcp(profGen, unlock) > 0 {
								handedOff = true
							}
						} else {
							wsMarkMutationRollbackResync(updateMcpRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							wsMarkMutationRollbackResync(updateMcpProbeRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				}),
				m.Text(tName, m.NewStyle().W(wsMcpToolNameColW).Fixed().FGColor(th.FGHighlight).Bold().NoWrapText().Truncate()),
				m.Text(wsOneLineSummary(tl.GetDescription()), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("mcpt-"+curMcp+"-"+tName))
		}
	} else {
		toolNodes = append(toolNodes, wsKeyNode("ws-mcp-tools-status", wsEmptyOrErr(th, false, "", mcpProbeErr, mcpProbeUnimpl, wsOfflineEmpty(p.app, "No tools"))))
	}

	reconnectLbl := "Reconnect All"
	if mcpInnerW > 0 && mcpInnerW < wsCompactInnerPaneW {
		reconnectLbl = "Reconnect"
	}
	reconnectBusy := busy.has("mcp:reconnect")
	var mcpLeading []m.Node
	if len(mcpServers) > 0 {
		mcpLeading = append(mcpLeading, wsKeyNode("ws-mcp-rec-all", uiBtnLoading("ws-mcp-rec-all", reconnectLbl, m.ButtonText, m.RolePrimary, reconnectBusy, reconnectBusy, reconnectAllMcp)))
	}
	if p.openSettings != nil {
		if len(mcpServers) == 0 {
			mcpLeading = append(mcpLeading, wsKeyNode("ws-mcp-cfg", uiBtn("ws-mcp-cfg", "Configure", m.ButtonSolid, m.RolePrimary, false, func() {
				p.openSettings("tools.mcp", "")
			})))
		} else {
			mcpLeading = append(mcpLeading, wsKeyNode("ws-mcp-cfg", flushTextBtn("ws-mcp-cfg", "Configure", th.FGSecondary, func() {
				p.openSettings("tools.mcp", "")
			})))
		}
	}
	mcpHdrRight := wsHeaderWithRefresh(L, th, refreshBtn("ws-mcp-ref", "Refresh", func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "MCP")
			return
		}
		reloadMcp(0)
	}), mcpLeading...)

	toolsTitle := fmt.Sprintf("Tools (%d)", len(mcpTools))
	if selMcp != "" {
		if curMcpProbe != nil {
			toolsTitle = fmt.Sprintf("Tools: %s (%d)", selMcp, len(mcpTools))
		} else {
			toolsTitle = "Tools: " + selMcp
		}
	}
	mcpEst := 2
	if len(mcpServers) == 0 {
		if !mcpLoading && mcpErr != "" {
			mcpEst += wsModalWrappedRows(mcpErr, mcpErrW)
		} else if !mcpLoading {
			mcpEst += wsModalWrappedRows(mcpEmptyMsg, mcpErrW)
		} else {
			mcpEst++
		}
	} else {
		if mcpErr != "" {
			mcpEst += wsModalWrappedRows(mcpErr, mcpErrW) + L.GapBlock
		}
		mcpEst += mcpCardsH + max(0, len(mcpServers)-1)*L.GapBlock
	}
	toolEst := 2
	if selMcp == "" {
		toolEst += wsModalWrappedRows(emptyToolMsg, mcpErrW)
	} else if mcpProbeLoading && curMcpProbe == nil {
		toolEst++
	} else if curMcpProbe == nil {
		if mcpProbeErr != "" {
			toolEst += wsModalWrappedRows(mcpProbeErr, mcpErrW)
		} else {
			toolEst += wsModalWrappedRows(wsOfflineEmpty(p.app, "No tools"), mcpErrW)
		}
	} else {
		toolBlocks := 0
		if mcpProbeErr != "" {
			toolEst += wsModalWrappedRows(mcpProbeErr, mcpErrW)
			toolBlocks++
		}
		errTxt := state.CleanText(curMcpProbe.GetError())
		if errTxt != "" {
			toolEst += wsModalWrappedRows(errTxt, mcpErrW)
			toolBlocks++
		}
		if nxt := state.CleanText(curMcpProbe.GetNextStep()); nxt != "" {
			toolEst += wsModalWrappedRows(nxt, mcpErrW)
			toolBlocks++
		}
		if len(mcpTools) == 0 && errTxt == "" && mcpProbeErr == "" {
			toolEst++
			toolBlocks++
		}
		if len(mcpTools) > 0 {
			toolEst += len(mcpTools)
			toolBlocks += len(mcpTools)
		}
		toolEst += max(0, toolBlocks-1) * L.GapBlock
	}
	firstMcpBtn := ""
	if len(mcpServers) > 0 {
		firstMcpBtn = "ws-mcp-en-" + mcpServers[0].GetName()
	}

	var mcpAllScrolls, mcpLeftScrolls, mcpRightScrolls bool
	var body m.Node
	if !splitMcp {
		all := append(mcpNodes,
			m.Divider().Key("ws-mcp-tools-div"),
			wsKeyNode("ws-mcp-tools-hdr", sectionHeading(th, toolsTitle, "")),
		)
		all = append(all, toolNodes...)
		mcpAllScrolls = wsWillScroll(win.H, 7, mcpEst+toolEst+3*L.GapBlock)
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("MCP", len(mcpServers))), mcpHdrRight),
			wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-mcp-scroll", mcpAllScrolls), Focusable: mcpAllScrolls,
				HandleRef: mcpNarrowScrollRef,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsPaneWrapScroll(L, mcpAllScrolls, 0, all...))),
		)
	} else {
		mcpLeftScrolls = wsWillScroll(win.H, 7, mcpEst)
		mcpRightScrolls = wsWillScroll(win.H, 7, toolEst)
		body = m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
				paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("MCP", len(mcpServers))), mcpHdrRight),
				wsScrollBorderWrap(m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-mcp-left", mcpLeftScrolls), Focusable: mcpLeftScrolls,
					HandleRef: mcpLeftScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, mcpLeftScrolls, 1, mcpNodes...))),
			),
			m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, toolsTitle), nil),
				wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-mcp-right", mcpRightScrolls), Focusable: mcpRightScrolls,
					HandleRef: mcpRightScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, mcpRightScrolls, 0, toolNodes...))),
			),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	var mcpModal m.Node
	if mcpLogin.Open {
		renderLoginSeq := mcpLoginSeqRef.Current.Load()
		submitMcpCallback := func(originID string, disables bool) {
			submittedPaste := mcpLoginPaste
			pasted := strings.TrimSpace(submittedPaste)
			loginID := mcpLogin.LoginID
			if loginID == "" || pasted == "" {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			active := mcpLoginActiveRef.Current.Load()
			if mcpLoginSeqRef.Current.Load() != renderLoginSeq || active == nil || active.loginID != loginID {
				return
			}
			loginProfile := cmp.Or(active.profile, p.profile)
			if p.profile != "" && loginProfile != p.profile {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, cmp.Or(mcpLogin.Server, "MCP"))
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			cbScope := "mcp:callback:" + loginID
			unlock, ok := busy.tryLock(cbScope, loginID)
			if !ok {
				return
			}
			curActive := mcpLoginActiveRef.Current.Load()
			if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || mcpLoginSeqRef.Current.Load() != renderLoginSeq || curActive == nil || curActive.loginID != loginID || cmp.Or(curActive.profile, p.profile) != loginProfile {
				unlock()
				return
			}
			var startEpoch uint64
			if disables {
				startEpoch = mcpModalFocusEpoch.capture(originID)
			}
			seq := renderLoginSeq
			reqSwitchSeq := profileSwitchSeq
			serverName := cmp.Or(mcpLogin.Server, "MCP")
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			cFn := cancel
			if prev := mcpCbCancelRef.Current.Swap(&cFn); prev != nil && *prev != nil {
				(*prev)()
			}
			curActive = mcpLoginActiveRef.Current.Load()
			if !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) || mcpLoginSeqRef.Current.Load() != seq || curActive == nil || curActive.loginID != loginID {
				mcpCbCancelRef.Current.CompareAndSwap(&cFn, nil)
				cancel()
				unlock()
				return
			}
			go func() {
				defer unlock()
				defer func() {
					mcpCbCancelRef.Current.CompareAndSwap(&cFn, nil)
					cancel()
				}()
				if curAct := mcpLoginActiveRef.Current.Load(); !gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) || mcpLoginSeqRef.Current.Load() != seq || curAct == nil || curAct.loginID != loginID {
					return
				}
				if _, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Callback(ctx, &mcpv1.CallbackRequest{
					Profile: loginProfile,
					Id:      loginID,
					Pasted:  pasted,
				}); err != nil {
					if curAct := mcpLoginActiveRef.Current.Load(); gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == seq && curAct != nil && curAct.loginID == loginID {
						p.app.Notify("error", serverName, state.ErrorMessage(err))
					}
					return
				}
				if curAct := mcpLoginActiveRef.Current.Load(); gate.validProfile(profGen, p.app, loginProfile, reqSwitchSeq) && mcpLoginSeqRef.Current.Load() == seq && curAct != nil && curAct.loginID == loginID {
					updateMcpLoginPaste(func(prev string) string {
						if !gate.valid(profGen) || mcpLoginSeqRef.Current.Load() != seq || prev != submittedPaste {
							return prev
						}
						return ""
					})
					if disables && mcpModalFocusEpoch.canFocus(startEpoch) {
						setPendingMcpModalFocus(seq, profGen, startEpoch, "ws-mcp-login-paste")
					}
				}
			}()
		}

		cbBusy := mcpLogin.LoginID != "" && busy.has("mcp:callback:"+mcpLogin.LoginID)
		lInnerW := modalInnerW(L.DialogAuthW, win.W)
		var loginLines []m.Node
		lEst := 0
		if mcpLogin.Err != "" {
			loginLines = append(loginLines, m.Text(mcpLogin.Err, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ws-mcp-login-status"))
			lEst += wsModalWrappedRows(mcpLogin.Err, lInnerW)
		} else if mcpLogin.Link == "" {
			statusLbl := cmp.Or(mcpLogin.Status, "Starting sign-in…")
			loginLines = append(loginLines, m.HStack(
				m.Spinner(m.SpinnerProps{}),
				m.Text(statusLbl, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("ws-mcp-login-status"))
			lEst += wsModalWrappedRows(statusLbl, max(10, lInnerW-2))
		} else {
			loginLines = append(loginLines, m.Text(mcpLogin.Status, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-mcp-login-status"))
			lEst += wsModalWrappedRows(mcpLogin.Status, lInnerW)
		}
		if mcpLogin.Code != "" {
			loginLines = append(loginLines, m.HStack(
				m.Text("Device code:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				m.Text(mcpLogin.Code, m.NewStyle().FGColor(th.Primary).Bold().Grow(1).MinW(0).WrapMode(m.WrapChar)),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("ws-mcp-login-code"))
			lEst += wsModalWrappedRows(mcpLogin.Code, max(10, lInnerW-m.StringWidth("Device code:")-L.GapInline))
		}
		if mcpLogin.Link != "" {
			linkURL := mcpLogin.Link
			loginLines = append(loginLines,
				m.Text(linkURL, m.NewStyle().FGColor(th.FGHighlight).WrapMode(m.WrapChar)).Key("ws-mcp-login-link"),
				m.HStack(
					uiBtn("ws-mcp-login-open", "Open Browser", m.ButtonFlat, m.RolePrimary, false, func() {
						openMcpBrowserLink(linkURL)
					}),
				).Gap(L.GapInline).Key("ws-mcp-login-open-row"),
			)
			lEst += wsModalWrappedRows(linkURL, lInnerW) + 1
		}
		if mcpLogin.Note != "" {
			loginLines = append(loginLines, m.Text(mcpLogin.Note, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-mcp-login-note"))
			lEst += wsModalWrappedRows(mcpLogin.Note, lInnerW)
		}
		hasCallbackInput := mcpLogin.LoginID != "" && !mcpLogin.Done
		if hasCallbackInput {
			loginLines = append(loginLines,
				m.Divider().Key("ws-mcp-login-cb-div"),
				m.HStack(
					m.Input(m.InputProps{
						ID:          "ws-mcp-login-paste",
						Value:       &mcpLoginPaste,
						Placeholder: "Paste callback URL if browser cannot reach loopback…",
						Rounded:     m.RadiusNone,
						OnChange:    setMcpLoginPaste,
						OnSubmit:    func(string) { submitMcpCallback("ws-mcp-login-paste", false) },
						Style:       formInputStyle(th).Grow(1).MinW(0),
					}),
					uiBtnLoading("ws-mcp-login-send", "Submit", m.ButtonSolid, m.RolePrimary, cbBusy || strings.TrimSpace(mcpLoginPaste) == "", cbBusy, func() { submitMcpCallback("ws-mcp-login-send", true) }),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ws-mcp-login-cb-row"),
			)
			lEst += 2
		}
		lEst += max(0, len(loginLines)-1)
		onMcpModalFocusCapture := func(ev *m.FocusEvent) {
			mcpModalFocusEpoch.onFocusCapture(ev)
		}
		onMcpModalBlurCapture := func(ev *m.FocusEvent) {
			if ev != nil && ev.RelatedTarget != nil && strings.HasPrefix(ev.RelatedTarget.ID(), "ws-mcp-login-") {
				return
			}
			mcpModalFocusEpoch.onBlurCapture(ev)
		}
		loginAvailH := modalMaxBodyH(win.H, true, true)
		loginBody := m.Box(m.Props{
			Style:          m.NewStyle().WPct(100).MaxH(loginAvailH).Grow(1).MinH(0).Col().BGColor(th.BG),
			OnFocusCapture: onMcpModalFocusCapture,
			OnBlurCapture:  onMcpModalBlurCapture,
		}, wsModalScrollBody(L, "ws-mcp-login-scroll", win.H, lEst, loginLines))
		closeLbl := "Cancel"
		if mcpLogin.Done {
			closeLbl = "Close"
		}
		loginHintBudget := lInnerW - L.GapCol - (m.StringWidth(closeLbl) + 4)
		loginHint := "esc close"
		if hasCallbackInput {
			for _, cand := range []string{"⏎ submit · esc close", "esc close"} {
				if m.StringWidth(cand) <= loginHintBudget {
					loginHint = cand
					break
				}
			}
		} else if mcpLogin.Link != "" {
			for _, cand := range []string{"tab switch · ⏎ select · esc close", "tab · ⏎ select · esc", "esc close"} {
				if m.StringWidth(cand) <= loginHintBudget {
					loginHint = cand
					break
				}
			}
		}
		var cancelBtn m.Node
		if hasCallbackInput {
			cancelBtn = uiBtn("ws-mcp-login-cancel", closeLbl, m.ButtonFlat, m.RoleDefault, false, cancelMcpLogin)
		} else {
			cancelBtn = uiBtnAutoFocus("ws-mcp-login-cancel", closeLbl, m.ButtonFlat, m.RoleDefault, false, cancelMcpLogin)
		}
		loginFooter := m.Box(m.Props{
			Style:          m.NewStyle().WPct(100).BGColor(th.BG),
			OnFocusCapture: onMcpModalFocusCapture,
			OnBlurCapture:  onMcpModalBlurCapture,
		}, modalFooter(L, th, loginHint, cancelBtn))
		if mNode := uiModal(true, "Sign in to "+mcpLogin.Server, "MCP server OAuth authentication", L.DialogAuthW, win.W, win.H, loginFooter, cancelMcpLogin, loginBody); mNode != nil {
			mcpModal = wsKeyed("ws-mcp-login-modal", mNode)
		}
	}

	mcpPrimaryFocus := func() string {
		if !splitMcp {
			if mcpAllScrolls {
				return "ws-mcp-scroll"
			}
			if firstMcpBtn != "" {
				return firstMcpBtn
			}
		} else {
			if mcpLeftScrolls {
				return "ws-mcp-left"
			}
			if firstMcpBtn != "" {
				return firstMcpBtn
			}
		}
		if p.openSettings != nil {
			return "ws-mcp-cfg"
		}
		return "ws-mcp-ref"
	}
	mcpScrollBlocked := mcpLogin.Open || uiModalOpen
	useWsScrollFocusRescue(c, focusEpoch, "ws-mcp-scroll", !splitMcp && mcpAllScrolls, mcpScrollBlocked, mcpPrimaryFocus)
	useWsScrollFocusRescue(c, focusEpoch, "ws-mcp-left", splitMcp && mcpLeftScrolls, mcpScrollBlocked, mcpPrimaryFocus)
	useWsScrollFocusRescue(c, focusEpoch, "ws-mcp-right", splitMcp && mcpRightScrolls, mcpScrollBlocked, func() string {
		if splitMcp && selMcp != "" && curMcpProbe != nil && len(mcpTools) > 0 {
			return "ws-mcpt-" + selMcp + "-" + mcpTools[0].GetName()
		}
		return mcpPrimaryFocus()
	})

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if mcpLogin.Open || anyUIModalOpen() {
			return nil
		}
		mcpInitialPending := mcpLoading || (p.app.Client() != nil && mcpErr == "" && (mcpListSeqRef.Current.Load() == 0 || mcpListDoneSeqRef.Current.Load() < mcpListSeqRef.Current.Load()))
		if mcpInitialPending {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(mcpPrimaryFocus())
		}
		return nil
	}, p.focusSeq, mcpLoading, mcpErr, splitMcp, mcpAllScrolls, mcpLeftScrolls, firstMcpBtn, mcpDone.tick, mcpLogin.Open, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil || mcpModal != nil {
			return nil
		}
		if anyUIModalOpen() || (!pf.fromModal && !focusEpoch.inPane()) {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		waitFailed := false
		waitPending := false
		if pf.waitKey == "mcp" {
			if pf.waitSeq > 0 {
				if mcpDone.ok < pf.waitSeq {
					if mcpDone.err >= pf.waitSeq {
						waitFailed = true
					} else {
						waitPending = true
					}
				} else if mcpListDoneSeqRef.Current.Load() < pf.waitSeq {
					waitPending = true
				}
			}
			if !waitFailed && mcpLoading {
				waitPending = true
			}
		}
		if !waitFailed && pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
			waitPending = true
		}
		if waitFailed {
			if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
				return nil
			}
			if pf.fromModal {
				if _, mounted := gate.current(); mounted && appHandle.SetFocus != nil {
					target := pf.originID
					if target == "" || !mountedMcpBtns[target] {
						target = mcpPrimaryFocus()
					}
					focusEpoch.allowTarget(target)
					appHandle.SetFocus(target)
				}
			}
			return nil
		}
		if waitPending {
			if pf.fromModal {
				if _, mounted := gate.current(); !mounted || appHandle.SetFocus == nil {
					pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					return nil
				}
				immediateTarget := pf.originID
				if immediateTarget == "" || !mountedMcpBtns[immediateTarget] {
					immediateTarget = mcpPrimaryFocus()
				}
				nextPF := *pf
				nextPF.fromModal = false
				nextPF.originID = immediateTarget
				if pendingActionFocusRef.Current.CompareAndSwap(pf, &nextPF) {
					focusEpoch.allowTarget(immediateTarget)
					appHandle.SetFocus(immediateTarget)
				}
			}
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		target := pf.target
		if target == "__mcp_scroll__" {
			target = mcpPrimaryFocus()
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, mcpLoading, splitMcp, mcpAllScrolls, mcpLeftScrolls, firstMcpBtn, mcpModal != nil, busy.tick, mcpDone.tick, uiModalOpen)

	mcpToggleMounted := false
	if focusedMcpToggle != "" {
		for _, srv := range mcpServers {
			if "ws-mcp-en-"+srv.GetName() == focusedMcpToggle {
				mcpToggleMounted = true
				break
			}
		}
		if !mcpToggleMounted && selMcp != "" && curMcpProbe != nil {
			for _, tl := range mcpTools {
				if "ws-mcpt-"+selMcp+"-"+tl.GetName() == focusedMcpToggle {
					mcpToggleMounted = true
					break
				}
			}
		}
	}
	mcpSubCtx := ""
	if mcpToggleMounted && !mcpLogin.Open {
		mcpSubCtx = "mcp:toggle"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(mcpSubCtx)
		}
		return nil
	}, mcpSubCtx)

	mcpRootChildren := []m.Node{wsKeyNode("ws-mcp-body", body)}
	if mcpModal != nil {
		mcpRootChildren = append(mcpRootChildren, mcpModal)
	}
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
				if strings.HasPrefix(id, "ws-mcp-en-") || strings.HasPrefix(id, "ws-mcpt-") {
					setFocusedMcpToggle(id)
				} else {
					setFocusedMcpToggle("")
				}
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				setFocusedMcpToggle("")
			}
		},
	}, mcpRootChildren...)
})

// =============================================================================
// Extensions: Skills
// =============================================================================

var wsSkillsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)

	skillsResp, updateSkillsResp := m.UseUpdater(c, (*skillsv1.ListResponse)(nil))
	setSkillsResp := func(v *skillsv1.ListResponse) {
		updateSkillsResp(func(*skillsv1.ListResponse) *skillsv1.ListResponse { return v })
	}
	skills := skillsResp.GetSkills()
	skillLoadingState, updateSkillLoading := m.UseUpdater(c, wsBoolState{})
	skillLoading := skillLoadingState.val
	setSkillLoading := func(v bool) { wsUpdateBool(updateSkillLoading, nil, v) }
	skillErrState, updateSkillErr := m.UseUpdater(c, wsErrState{})
	skillErr, skillUnimpl := skillErrState.err, skillErrState.unimpl
	skillsSeqRef := m.UseRef(c, &atomic.Uint64{})
	skillsUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	skillFilter, setSkillFilter := m.UseState(c, "")
	skillFilterFocused, setSkillFilterFocused := m.UseState(c, false)
	skillListFocused, setSkillListFocused := m.UseState(c, false)
	skillIdx, setSkillIdx := m.UseState(c, 0)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	skillsRollbackResyncState, updateSkillsRollbackResync := m.UseUpdater(c, wsBoolState{})
	skillsRollbackResync := skillsRollbackResyncState.val
	setSkillsRollbackResync := func(v bool) { wsUpdateBool(updateSkillsRollbackResync, nil, v) }
	skillsListResetGen := useWsListResetGen(c, p.profile, profileSwitchSeq, skillFilter)

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			skillsUnlocks.clear()
			skillsSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadSkills := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, skillsSeqRef.Current)
		if !ok {
			return 0
		}
		keepSkills := func() bool {
			return skillsSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepSkills() {
				skillsUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateSkillLoading, keepSkills, false)
			wsUpdateBool(updateSkillsRollbackResync, keepSkills, false)
			if keepSkills() {
				wsUpdateErr(updateSkillErr, keepSkills, "", false)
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
			if keepSkills() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				skillsUnlocks.runUpTo(seq)
				wsUpdateBool(updateSkillLoading, keepSkills, false)
				wsUpdateBool(updateSkillsRollbackResync, func() bool {
					return keepSkills() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			skillsUnlocks.add(seq, fn)
		}
		keepSkillsLoad := func() bool {
			return keepSkills() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateSkillLoading, keepSkills, true)
		if keepSkillsLoad() {
			wsUpdateErr(updateSkillErr, keepSkillsLoad, "", false)
		}
		go func() {
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepSkills() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						skillsUnlocks.runUpTo(seq)
						wsUpdateBool(updateSkillLoading, keepSkills, false)
						wsUpdateBool(updateSkillsRollbackResync, func() bool {
							return keepSkills() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepSkills() {
					skillsUnlocks.runUpTo(seq)
					wsUpdateBool(updateSkillLoading, keepSkills, false)
				}
			}()
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepSkills() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := skillsv1connect.NewSkillsServiceClient(cli.Conn()).List(ctx, &skillsv1.ListRequest{
				Scope: &skillsv1.Scope{Profile: reqProfile},
			})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepSkills() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateSkillErr, keepSkillsLoad, msg, unimpl)
				updateSkillsRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepSkills() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						return cur
					}
					if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
				return
			}
			wsUpdateErr(updateSkillErr, keepSkillsLoad, "", false)
			if resp != nil {
				updateSkillsResp(func(cur *skillsv1.ListResponse) *skillsv1.ListResponse {
					if !keepSkillsLoad() {
						return cur
					}
					return resp
				})
			}
			updateSkillsRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepSkills() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
					return cur
				}
				if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: true}
				}
				return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
			})
		}()
		return seq
	}

	skillsScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			skillsUnlocks.clear()
			skillsSeqRef.Current.Add(1)
			setSkillsResp(nil)
			wsUpdateErr(updateSkillErr, nil, "", false)
			setSkillLoading(false)
			setSkillFilter("")
			setSkillFilterFocused(false)
			setSkillListFocused(false)
			setSkillIdx(0)
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setSkillsRollbackResync(false)
		reloadSkills(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if skillsScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !skillsRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		skillsUnloaded := skillsResp == nil && skillErr == ""
		if skillsRollbackResync || (rollbackChanged && (skillsUnloaded || skillLoading)) {
			setSkillsRollbackResync(false)
			reloadSkills(0)
		}
		return nil
	}, rollbackSeq, skillsRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Mod != m.ModNone {
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' {
			if appHandle.SetFocus != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				appHandle.SetFocus("ws-skills-filter")
			}
		}
	})

	toggleSkill := func(name string, on bool) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, wsSkillDisplayName(name))
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("skill:"+name, "toggle")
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			if _, err := skillsv1connect.NewSkillsServiceClient(cli.Conn()).Toggle(ctx, &skillsv1.ToggleRequest{
				Scope:   &skillsv1.Scope{Profile: reqProfile},
				Names:   []string{name},
				Enabled: on,
			}); err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", wsSkillDisplayName(name), state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				if reloadSkills(profGen, unlock) > 0 {
					handedOff = true
				}
			} else {
				wsMarkMutationRollbackResync(updateSkillsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	onSkills := 0
	for _, sk := range skills {
		if sk.GetEnabled() {
			onSkills++
		}
	}

	sortedSkills := slices.Clone(skills)
	slices.SortFunc(sortedSkills, func(a, b *skillsv1.Skill) int {
		if d := strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName())); d != 0 {
			return d
		}
		return strings.Compare(a.GetName(), b.GetName())
	})
	sq := strings.ToLower(strings.TrimSpace(skillFilter))
	var filtered []*skillsv1.Skill
	for _, sk := range sortedSkills {
		disp := wsSkillDisplayName(sk.GetName())
		if sq != "" && !strings.Contains(strings.ToLower(sk.GetName()+" "+disp+" "+sk.GetDescription()+" "+sk.GetTrust()+" "+sk.GetSource()), sq) {
			continue
		}
		filtered = append(filtered, sk)
	}

	selIdx := skillIdx
	if len(filtered) == 0 {
		selIdx = 0
	} else if selIdx >= len(filtered) {
		selIdx = len(filtered) - 1
	} else if selIdx < 0 {
		selIdx = 0
	}

	subCtx := "skills:none"
	if len(filtered) > 0 && selIdx < len(filtered) {
		curSk := filtered[selIdx]
		if !curSk.GetEssential() && skillListFocused {
			subCtx = "skills:toggle"
		}
	}
	if skillFilterFocused {
		subCtx = "skills:filter"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if skillLoading || (p.app.Client() != nil && skillsResp == nil && skillErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			if len(filtered) > 0 {
				appHandle.SetFocus("ws-skills-list")
			} else {
				appHandle.SetFocus("ws-skills-filter")
			}
		}
		return nil
	}, p.focusSeq, skillLoading, skillsResp, skillErr, len(filtered), uiModalOpen)

	nameColW := wsSkillNameColW
	skColGap := L.GapCol
	if effW > 0 && effW < 96 {
		nameColW = wsSkillNameCompactW
		skColGap = L.GapInline
	}
	togLeadW := wsToggleColW + L.GapInline

	filterParts := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0).H(1),
		}, m.Input(m.InputProps{
			ID:          "ws-skills-filter",
			Value:       &skillFilter,
			Placeholder: "Filter skills by name, trust, or description…",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				setSkillFilter(v)
				setSkillIdx(0)
			},
			OnSubmit: func(string) {
				if len(filtered) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("ws-skills-list")
				}
			},
			OnKeyDown: wsEscapeKey(func() {
				if skillFilter != "" {
					setSkillFilter("")
					setSkillIdx(0)
					return
				}
				if appHandle.SetFocus != nil {
					if len(filtered) > 0 {
						appHandle.SetFocus("ws-skills-list")
					} else {
						appHandle.SetFocus("ws-skills-ref")
					}
				}
			}),
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if skillFilter != "" {
		filterParts = append(filterParts, flushTextBtn("ws-skills-clear", "Clear", th.FGSecondary, func() {
			setSkillFilter("")
			setSkillIdx(0)
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("ws-skills-filter")
			}
		}))
	}

	skillErrBanner := len(filtered) > 0 && skillErr != ""
	skillErrRows := 0
	if skillErrBanner {
		skErrW := 60
		if effW > 0 {
			skErrW = max(16, effW-2*L.PaneX)
		}
		skillErrRows = wsModalWrappedRows(skillErr, skErrW) + 1
	}

	skChrome := 11 + skillErrRows
	if len(filtered) > 0 && selIdx < len(filtered) {
		skChrome = 13 + skillErrRows
	}
	skScrolls := (win.H == 0 && len(filtered) > 12) || (win.H > 0 && len(filtered) > max(1, win.H-skChrome))
	skRightPad := max(0, L.PaneX-1)
	skHdrRightPad := L.PaneX
	if skScrolls {
		skRightPad = L.ScrollGap
		skHdrRightPad = L.ScrollGap + 2
	}

	var skBody m.Node
	if len(filtered) == 0 {
		emptyMsg := wsOfflineEmpty(p.app, "No skills")
		if sq != "" && (len(skills) > 0 || !wsOffline(p.app)) {
			emptyMsg = "No matching skills"
		}
		skBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, 1, L.PaneX)},
			wsEmptyOrErr(th, skillLoading, "Loading skills…", skillErr, skillUnimpl, emptyMsg)).Key("ws-skills-empty")
	} else {
		listNode := m.VirtualList(m.VirtualListProps[*skillsv1.Skill]{
			ID:         "ws-skills-list",
			Items:      filtered,
			Selected:   &selIdx,
			ItemHeight: 1,
			ItemKey:    func(sk *skillsv1.Skill) string { return sk.GetName() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect:   func(i int, _ *skillsv1.Skill) { setSkillIdx(i) },
			OnActivate: func(_ int, sk *skillsv1.Skill) {
				if !sk.GetEssential() {
					toggleSkill(sk.GetName(), !sk.GetEnabled())
				}
			},
			RenderItem: func(sk *skillsv1.Skill, idx int, selected, focused bool) m.Node {
				raw := sk.GetName()
				disp := wsSkillDisplayName(raw)
				on := sk.GetEnabled()
				essential := sk.GetEssential()
				trustLbl := cmp.Or(wsCleanLabel(sk.GetTrust()), wsCleanLabel(sk.GetSource()), "Local")
				if sk.GetEssential() {
					trustLbl = "Essential"
				}
				nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
				trustFG := th.FGSecondary
				if strings.EqualFold(sk.GetTrust(), "official") || strings.EqualFold(sk.GetTrust(), "builtin") {
					trustFG = th.Success
				} else if strings.EqualFold(sk.GetTrust(), "untrusted") {
					trustFG = th.Warning
				}
				trustSt := m.NewStyle().W(wsSkillTrustColW).Fixed().FGColor(trustFG).NoWrapText().Truncate()
				descSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()
				if selected {
					if focused {
						nameSt = nameSt.FGColor(th.FGHighlightStrong).Bold()
						trustSt = trustSt.FGColor(th.FGHighlight)
						descSt = descSt.FGColor(th.FG)
					} else {
						nameSt = nameSt.FGColor(th.FGHighlight).Bold()
						if trustFG == th.FGSecondary {
							trustSt = trustSt.FGColor(th.FGSecondaryHover)
						} else {
							trustSt = trustSt.FGColor(selectedAccentFG(th, trustFG, true))
						}
						descSt = descSt.FGColor(th.FGSecondaryHover)
					}
				}
				lead := m.HStack(
					toggleChipRow("ws-skill-tog-"+raw, on, selected, focused, essential || busy.has("skill:"+raw), func(v bool) {
						setSkillIdx(idx)
						toggleSkill(raw, v)
					}),
					m.Text(disp, nameSt),
				).Gap(L.GapInline).Style(m.NewStyle().W(togLeadW + nameColW).Fixed().Align(m.AlignCenter).Clip())
				skDesc := wsOneLineSummary(sk.GetDescription())
				if strings.EqualFold(sk.GetTrust(), "builtin") || strings.EqualFold(sk.GetTrust(), "official") ||
					strings.EqualFold(sk.GetSource(), "builtin") || strings.EqualFold(sk.GetSource(), "official") {
					skDesc = wsCleanCatalogSummary(sk.GetDescription())
				}
				return listRowFocus(L, th, selected, focused, skRightPad, m.HStack(
					lead,
					m.Text(trustLbl, trustSt),
					m.Text(skDesc, descSt),
				).Gap(skColGap).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
			},
		}).Key(fmt.Sprintf("ws-skills-vl-%d", skillsListResetGen))
		skBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Key == m.KeySpace && ev.Mod == m.ModNone && len(filtered) > 0 {
					ev.StopPropagation()
					ev.PreventDefault()
					sk := filtered[selIdx]
					if !sk.GetEssential() {
						toggleSkill(sk.GetName(), !sk.GetEnabled())
					}
				}
			},
		}, listNode).Key("ws-skills-list")
	}

	var skFooter m.Node
	if len(filtered) > 0 && selIdx < len(filtered) {
		cur := filtered[selIdx]
		trustLbl := cmp.Or(wsCleanLabel(cur.GetTrust()), "Local")
		sourceLbl := cmp.Or(wsCleanLabel(cur.GetSource()), "Profile")
		parts := []string{
			wsSkillDisplayName(cur.GetName()),
			"Trust: " + trustLbl,
		}
		if !strings.EqualFold(trustLbl, sourceLbl) {
			parts = append(parts, "Source: "+sourceLbl)
		}
		parts = append(parts, fmt.Sprintf("Uses: %d", cur.GetUseCount()))
		if cur.GetEssential() {
			parts = append(parts, "Essential")
		}
		if cur.GetModified() {
			parts = append(parts, "Modified")
		}
		if cur.GetLocked() {
			parts = append(parts, "Locked")
		}
		if rawPath := state.CleanText(cur.GetPath()); rawPath != "" {
			if dispPath := wsSkillDisplayPath(rawPath, skillsResp.GetSkillsDir()); dispPath != "" {
				parts = append(parts, dispPath)
			}
		}
		meta := strings.Join(parts, " · ")
		skFooter = m.VStack(
			m.Divider(),
			m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadXY(L.PaneX, 0).Clip()},
				m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			),
		).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
	}

	skTitle := fmt.Sprintf("Skills (%d enabled / %d)", onSkills, len(skills))
	if sq != "" {
		skTitle = fmt.Sprintf("Skills (%d of %d)", len(filtered), len(skills))
	}
	rescanBusy := busy.has("skills:rescan")
	rescanBtn := uiBtnLoading("ws-skills-rescan", "Rescan", m.ButtonText, m.RoleDefault, rescanBusy, rescanBusy, func() {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Skills")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("skills:rescan", "rescan")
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := skillsv1connect.NewSkillsServiceClient(cli.Conn()).Reload(ctx, &skillsv1.ReloadRequest{
				Scope: &skillsv1.Scope{Profile: reqProfile},
			})
			if err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Skills", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Skills", fmt.Sprintf("Rescanned (%d total).", resp.GetTotal()))
				if reloadSkills(profGen, unlock) > 0 {
					handedOff = true
				}
			} else {
				wsMarkMutationRollbackResync(updateSkillsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	})
	skHeaderRight := wsHeaderWithRefresh(L, th, refreshBtn("ws-skills-ref", "Refresh", func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "Skills")
			return
		}
		reloadSkills(0)
	}), wsKeyNode("ws-skills-rescan", rescanBtn))

	skChildren := []m.Node{
		wsKeyNode("ws-skills-hdr", paneHeader(L, th, wsPaneTitle(th, skTitle), skHeaderRight)),
		m.HStack(filterParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX)).Key("ws-skills-filter-bar"),
	}
	if skillErrBanner {
		skChildren = append(skChildren, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
		}, wsEmptyOrErr(th, false, "", skillErr, skillUnimpl, "")).Key("ws-skills-err"))
	}
	if len(filtered) > 0 {
		colHdr := m.HStack(
			m.Text("Skill", m.NewStyle().W(nameColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
			m.Text("Trust", m.NewStyle().W(wsSkillTrustColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
			m.Text("Description", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
		).Gap(skColGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, skHdrRightPad, 0, L.PaneX+togLeadW)).Key("ws-skills-col-hdr")
		skChildren = append(skChildren, colHdr, m.Divider().Key("ws-skills-col-hdr-div"))
	}
	skChildren = append(skChildren, skBody)
	if skFooter != nil {
		skChildren = append(skChildren, wsKeyNode("ws-skills-footer", skFooter))
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
			if ev != nil && ev.Target != nil {
				id := ev.Target.ID()
				setSkillListFocused(id == "ws-skills-list")
				setSkillFilterFocused(id == "ws-skills-filter")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				setSkillListFocused(false)
				setSkillFilterFocused(false)
				return
			}
			if ev.RelatedTarget.ID() != "ws-skills-list" {
				setSkillListFocused(false)
			}
			if ev.RelatedTarget.ID() != "ws-skills-filter" {
				setSkillFilterFocused(false)
			}
		},
	}, skChildren...)
})

// =============================================================================
// Extensions: Extensions (Installed & Catalog ONLY)
// =============================================================================

var wsExtensionsOnlyComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	extDone, updateExtDone := m.UseUpdater(c, wsExtCatalogDoneSeqs{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingConfirmFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingConfirmFocus]{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
			d.tick++
			return d
		})
	}

	exts, updateExts := m.UseUpdater(c, []*extensionsv1.Extension(nil))
	setExts := func(v []*extensionsv1.Extension) {
		updateExts(func([]*extensionsv1.Extension) []*extensionsv1.Extension { return v })
	}
	extLoadingState, updateExtLoading := m.UseUpdater(c, wsBoolState{})
	extLoading := extLoadingState.val
	setExtLoading := func(v bool) { wsUpdateBool(updateExtLoading, nil, v) }
	extErrState, updateExtErr := m.UseUpdater(c, wsErrState{})
	extErr, extUnimpl := extErrState.err, extErrState.unimpl
	extsSeqRef := m.UseRef(c, &atomic.Uint64{})
	extsDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	extsUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	extMode, setExtMode := m.UseState(c, "installed")
	catEntries, updateCatEntries := m.UseUpdater(c, []*extensionsv1.Entry(nil))
	setCatEntries := func(v []*extensionsv1.Entry) {
		updateCatEntries(func([]*extensionsv1.Entry) []*extensionsv1.Entry { return v })
	}
	catLoadingState, updateCatLoading := m.UseUpdater(c, wsBoolState{})
	catLoading := catLoadingState.val
	setCatLoading := func(v bool) { wsUpdateBool(updateCatLoading, nil, v) }
	catErrState, updateCatErr := m.UseUpdater(c, wsErrState{})
	catErr, catUnimpl := catErrState.err, catErrState.unimpl
	catFilter, setCatFilter := m.UseState(c, "")
	catFilterFocused, setCatFilterFocused := m.UseState(c, false)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen
	catSeqRef := m.UseRef(c, &atomic.Uint64{})
	catDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	catUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	inspectSeqRef := m.UseRef(c, &atomic.Uint64{})
	confirmRemExt, updateConfirmRemExt := m.UseUpdater(c, "")
	setConfirmRemExt := func(v string) { updateConfirmRemExt(func(string) string { return v }) }
	pendingExtReview, updatePendingExtReview := m.UseUpdater(c, (*extensionsv1.Review)(nil))
	setPendingExtReview := func(v *extensionsv1.Review) {
		updatePendingExtReview(func(*extensionsv1.Review) *extensionsv1.Review { return v })
	}
	extReviewActiveRef := m.UseRef(c, &atomic.Pointer[wsActiveExtReview]{})
	needExtModeFocusRef := m.UseRef(c, "")
	extInstalledFocusRef := m.UseRef(c, &wsAtomicString{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	extRollbackResyncState, updateExtRollbackResync := m.UseUpdater(c, wsBoolState{})
	extRollbackResync := extRollbackResyncState.val
	setExtRollbackResync := func(v bool) { wsUpdateBool(updateExtRollbackResync, nil, v) }
	catRollbackResyncState, updateCatRollbackResync := m.UseUpdater(c, wsBoolState{})
	catRollbackResync := catRollbackResyncState.val
	setCatRollbackResync := func(v bool) { wsUpdateBool(updateCatRollbackResync, nil, v) }
	catScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	extScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, catScrollRef, catFilter, p.profile, profileSwitchSeq)
	useWsScrollReset(c, extScrollRef, p.profile, profileSwitchSeq)

	sendCancelExtReview := func(profile, token string, switchSeq uint64) {
		if token == "" || !wsProfileSeqCurrent(p.app, profile, switchSeq) {
			return
		}
		cli := p.app.Client()
		if cli == nil || !wsProfileSeqCurrent(p.app, profile, switchSeq) {
			return
		}
		go func() {
			if !wsProfileSeqCurrent(p.app, profile, switchSeq) {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Cancel(ctx, &extensionsv1.CancelRequest{
				Profile: profile,
				Token:   token,
			})
		}()
	}

	cancelActiveExtReview := func() {
		active := extReviewActiveRef.Current.Swap(nil)
		setPendingExtReview(nil)
		if active != nil && active.token != "" && wsProfileSeqCurrent(p.app, active.profile, active.switchSeq) {
			sendCancelExtReview(active.profile, active.token, active.switchSeq)
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			extsUnlocks.clear()
			catUnlocks.clear()
			extsSeqRef.Current.Add(1)
			catSeqRef.Current.Add(1)
			inspectSeqRef.Current.Add(1)
			if rev := extReviewActiveRef.Current.Swap(nil); rev != nil && rev.token != "" && wsProfileSeqCurrent(p.app, rev.profile, rev.switchSeq) {
				sendCancelExtReview(rev.profile, rev.token, rev.switchSeq)
			}
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if extMode != "catalog" {
			setCatFilterFocused(false)
		}
		return nil
	}, extMode)

	extLocalModalOpen := pendingExtReview != nil
	m.UseEffect(c, func() m.Cleanup {
		if extLocalModalOpen || anyUIModalOpen() {
			needExtModeFocusRef.Current = ""
			return nil
		}
		if needExtModeFocusRef.Current != "" {
			target := needExtModeFocusRef.Current
			needExtModeFocusRef.Current = ""
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(target)
			}
		}
		return nil
	}, extMode, extLocalModalOpen, uiModalOpen)

	activeConfirmRemExt := false
	if confirmRemExt != "" {
		for _, ex := range exts {
			if ex.GetName() != "" && ex.GetName() == confirmRemExt && !strings.EqualFold(strings.TrimSpace(ex.GetSource()), "builtin") {
				activeConfirmRemExt = true
				break
			}
		}
	}
	confirmRemExtBusy := activeConfirmRemExt && busy.hasLive("ext:"+confirmRemExt)
	m.UseEffect(c, func() m.Cleanup {
		if confirmRemExt != "" && !activeConfirmRemExt {
			stale := confirmRemExt
			if extMode == "installed" && !extLocalModalOpen && !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == nil {
				wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, stale, "__ext_scroll__")
			}
			updateConfirmRemExt(func(cur string) string {
				if cur == stale {
					return ""
				}
				return cur
			})
		}
		return nil
	}, exts, confirmRemExt, activeConfirmRemExt, extMode, extLocalModalOpen, uiModalOpen)

	extFormOpen := !extLocalModalOpen && extMode == "installed" && activeConfirmRemExt
	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(extFormOpen)
		}
		return nil
	}, extFormOpen)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Mod != m.ModNone {
			return
		}
		if ev.Key == m.KeyEscape && activeConfirmRemExt && extMode == "installed" {
			ev.StopPropagation()
			ev.PreventDefault()
			if !busy.hasLive("ext:" + confirmRemExt) {
				if focusEpoch.inPane() {
					wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, confirmRemExt, "ws-ex-rem-"+confirmRemExt)
				}
				setConfirmRemExt("")
			}
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' && extMode == "catalog" && appHandle.SetFocus != nil {
			pendingActionFocusRef.Current.Store(nil)
			ev.StopPropagation()
			ev.PreventDefault()
			appHandle.SetFocus("ws-cat-filter")
		}
	})

	reloadCatalog := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, catSeqRef.Current)
		if !ok {
			return 0
		}
		keepCat := func() bool {
			return catSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepCat() {
				catUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateCatLoading, keepCat, false)
			wsUpdateBool(updateCatRollbackResync, keepCat, false)
			if keepCat() {
				wsUpdateErr(updateCatErr, keepCat, "", false)
				wsStoreMaxU64(catDoneSeqRef.Current, seq)
				updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
					if seq > d.catErr {
						d.catErr = seq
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
			if keepCat() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				catUnlocks.runUpTo(seq)
				wsUpdateBool(updateCatLoading, keepCat, false)
				wsUpdateBool(updateCatRollbackResync, func() bool {
					return keepCat() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			catUnlocks.add(seq, fn)
		}
		keepCatLoad := func() bool {
			return keepCat() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateCatLoading, keepCat, true)
		if keepCatLoad() {
			wsUpdateErr(updateCatErr, keepCatLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepCat() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						catUnlocks.runUpTo(seq)
						wsUpdateBool(updateCatLoading, keepCat, false)
						wsUpdateBool(updateCatRollbackResync, func() bool {
							return keepCat() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepCat() {
					catUnlocks.runUpTo(seq)
					wsUpdateBool(updateCatLoading, keepCat, false)
					if loadOK {
						wsStoreMaxU64(catDoneSeqRef.Current, seq)
						updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
							if !keepCatLoad() {
								return d
							}
							if seq > d.catOK {
								d.catOK = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(catDoneSeqRef.Current, seq)
						updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
							if !keepCatLoad() {
								return d
							}
							if seq > d.catErr {
								d.catErr = seq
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
			if !keepCat() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Catalog(ctx, &extensionsv1.CatalogRequest{
				Profile: reqProfile,
			})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepCat() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateCatErr, keepCatLoad, msg, unimpl)
				updateCatRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepCat() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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
			if resp != nil {
				if resp.GetError() != "" {
					errTxt := state.CleanText(resp.GetError())
					wsUpdateErr(updateCatErr, keepCatLoad, errTxt, false)
				} else {
					wsUpdateErr(updateCatErr, keepCatLoad, "", false)
				}
				entries := resp.GetEntries()
				updateCatEntries(func(cur []*extensionsv1.Entry) []*extensionsv1.Entry {
					if !keepCatLoad() {
						return cur
					}
					return entries
				})
			} else {
				wsUpdateErr(updateCatErr, keepCatLoad, "", false)
			}
			updateCatRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepCat() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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

	reloadExts := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, extsSeqRef.Current)
		if !ok {
			return 0
		}
		keepExts := func() bool {
			return extsSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepExts() {
				extsUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateExtLoading, keepExts, false)
			wsUpdateBool(updateExtRollbackResync, keepExts, false)
			if keepExts() {
				wsUpdateErr(updateExtErr, keepExts, "", false)
				wsStoreMaxU64(extsDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "exts", seq, false)
				updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
					if seq > d.extsErr {
						d.extsErr = seq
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
			if keepExts() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				extsUnlocks.runUpTo(seq)
				wsUpdateBool(updateExtLoading, keepExts, false)
				wsUpdateBool(updateExtRollbackResync, func() bool {
					return keepExts() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			extsUnlocks.add(seq, fn)
		}
		keepExtsLoad := func() bool {
			return keepExts() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateExtLoading, keepExts, true)
		if keepExtsLoad() {
			wsUpdateErr(updateExtErr, keepExtsLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepExts() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						extsUnlocks.runUpTo(seq)
						wsUpdateBool(updateExtLoading, keepExts, false)
						wsUpdateBool(updateExtRollbackResync, func() bool {
							return keepExts() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepExts() {
					extsUnlocks.runUpTo(seq)
					wsUpdateBool(updateExtLoading, keepExts, false)
					if loadOK {
						wsStoreMaxU64(extsDoneSeqRef.Current, seq)
						updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
							if !keepExtsLoad() {
								return d
							}
							if seq > d.extsOK {
								d.extsOK = seq
							}
							d.tick++
							return d
						})
					} else if loadFailed {
						wsStoreMaxU64(extsDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "exts", seq, false)
						updateExtDone(func(d wsExtCatalogDoneSeqs) wsExtCatalogDoneSeqs {
							if !keepExtsLoad() {
								return d
							}
							if seq > d.extsErr {
								d.extsErr = seq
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
			if !keepExts() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).List(ctx, &extensionsv1.ListRequest{Profile: reqProfile})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepExts() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateExtErr, keepExtsLoad, msg, unimpl)
				updateExtRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepExts() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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
			wsUpdateErr(updateExtErr, keepExtsLoad, "", false)
			if r != nil {
				nextExts := r.GetExtensions()
				updateExts(func(cur []*extensionsv1.Extension) []*extensionsv1.Extension {
					if !keepExtsLoad() {
						return cur
					}
					return nextExts
				})
			}
			updateExtRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepExts() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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

	extScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		profileSwitched := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq
		if profileSwitched {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			extsUnlocks.clear()
			catUnlocks.clear()
			extsSeqRef.Current.Add(1)
			catSeqRef.Current.Add(1)
			inspectSeqRef.Current.Add(1)
			setExts(nil)
			wsUpdateErr(updateExtErr, nil, "", false)
			setExtLoading(false)
			setCatEntries(nil)
			wsUpdateErr(updateCatErr, nil, "", false)
			setCatLoading(false)
			setCatFilter("")
			setCatFilterFocused(false)
			pendingConfirmFocusRef.Current.Store(nil)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			setConfirmRemExt("")
			cancelActiveExtReview()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setExtRollbackResync(false)
		setCatRollbackResync(false)
		reloadExts(0)
		if extMode == "catalog" || (!profileSwitched && len(catEntries) > 0) {
			reloadCatalog(0)
		}
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if extScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		anyResync := extRollbackResync || catRollbackResync
		if !rollbackChanged && !anyResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		extsUnloaded := extsSeqRef.Current.Load() == 0 || extsDoneSeqRef.Current.Load() < extsSeqRef.Current.Load()
		if extRollbackResync || (rollbackChanged && (extsUnloaded || extLoading)) {
			setExtRollbackResync(false)
			reloadExts(0)
		}
		catWanted := extMode == "catalog" || len(catEntries) > 0 || catLoading
		catUnloaded := catWanted && (catSeqRef.Current.Load() == 0 || catDoneSeqRef.Current.Load() < catSeqRef.Current.Load())
		if catRollbackResync || (rollbackChanged && (catUnloaded || catLoading)) {
			setCatRollbackResync(false)
			reloadCatalog(0)
		}
		return nil
	}, rollbackSeq, extRollbackResync, catRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	subCtx := ""
	if extLocalModalOpen {
		subCtx = "modal"
	} else if extMode == "catalog" {
		if catFilterFocused {
			subCtx = "ext:catalog:filter"
		} else {
			subCtx = "ext:catalog"
		}
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	instTabLabel := fmt.Sprintf("Installed (%d)", len(exts))
	catTabLabel := "Catalog"
	if len(catEntries) > 0 {
		catTabLabel = fmt.Sprintf("Catalog (%d)", len(catEntries))
	}
	extHdrRight := wsHeaderWithRefresh(L, th,
		refreshBtn("ws-ext-subref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Extensions")
				return
			}
			if extMode == "catalog" {
				reloadCatalog(0)
			} else {
				reloadExts(0)
			}
		}),
		wsKeyNode("ws-ext-m-inst", flushTabBtn("ws-ext-m-inst", instTabLabel, extMode == "installed", false, func() {
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			if extMode != "installed" {
				setCatFilterFocused(false)
				needExtModeFocusRef.Current = "ws-ext-m-inst"
				setExtMode("installed")
			}
		})),
		wsKeyNode("ws-ext-m-cat", flushTabBtn("ws-ext-m-cat", catTabLabel, extMode == "catalog", extMode == "installed" && confirmRemExtBusy, func() {
			if extMode == "installed" && activeConfirmRemExt && busy.hasLive("ext:"+confirmRemExt) {
				return
			}
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store(nil)
			setConfirmRemExt("")
			if extMode != "catalog" {
				needExtModeFocusRef.Current = "ws-cat-filter"
				setExtMode("catalog")
			} else if appHandle.SetFocus != nil {
				appHandle.SetFocus("ws-cat-filter")
			}
			if len(catEntries) == 0 && !catLoading {
				reloadCatalog(0)
			}
		})),
	)

	var catScrolls, extScrolls bool
	firstCatBtn := ""
	firstExtBtn := ""
	mountedCatBtns := make(map[string]bool)
	mountedExtBtns := make(map[string]bool)
	extCardFallback := make(map[string]string)
	var body m.Node
	if extMode == "catalog" {
		catW := effW
		if catW <= 0 || catW > L.MaxFormW {
			catW = L.MaxFormW
		}
		catInnerW := max(20, catW-2*L.PaneX)
		catCardInnerW := max(20, catInnerW-2*L.CardX-2)
		cq := strings.ToLower(strings.TrimSpace(catFilter))
		var catNodes []m.Node
		catErrText := ""
		if catErr != "" {
			if catUnimpl {
				catErrText = catErr
			} else {
				catErrText = "Catalog error: " + catErr
			}
			catNodes = append(catNodes, wsKeyNode("ws-cat-err", wsEmptyOrErr(th, false, "", catErrText, catUnimpl, "")))
		}
		if catLoading && len(catEntries) == 0 {
			catNodes = append(catNodes, m.Spinner(m.SpinnerProps{Label: "Loading extension catalog…"}).Key("ws-cat-loading"))
		}
		shown := 0
		catGroups := 0
		catCardsH := 0
		lastCat := ""
		seenCat := make(map[string]int)
		for _, item := range catEntries {
			ent := item
			eName := ent.GetName()
			eTitle := cmp.Or(state.CleanText(ent.GetTitle()), eName)
			hay := strings.ToLower(eName + " " + ent.GetTitle() + " " + ent.GetCategory() + " " + ent.GetDescription())
			if cq != "" && !strings.Contains(hay, cq) {
				continue
			}
			shown++
			if cat := cmp.Or(wsCleanLabel(ent.GetCategory()), "General"); cat != lastCat {
				lastCat = cat
				catGroups++
				grpKey := "ws-cat-grp-" + cat
				if seenCat[cat] > 0 {
					grpKey = fmt.Sprintf("ws-cat-grp-%s-%d", cat, seenCat[cat])
				}
				seenCat[cat]++
				catNodes = append(catNodes, wsKeyNode(grpKey, microLabel(th, cat)))
			}
			stLbl, stCol := "Available", th.FGSecondary
			if ent.GetInstalled() {
				stLbl, stCol = "Installed", th.Success
			} else if ent.GetProblem() != "" {
				stLbl, stCol = "Unavailable", th.Warning
			}
			metaParts := []string{}
			if ent.GetVersion() != "" {
				metaParts = append(metaParts, "v"+strings.TrimPrefix(ent.GetVersion(), "v"))
			}
			if ent.GetTier() != "" {
				metaParts = append(metaParts, wsCleanLabel(ent.GetTier()))
			}
			if len(ent.GetTools()) > 0 {
				metaParts = append(metaParts, wsPlural(len(ent.GetTools()), "tool", "tools"))
			}
			if len(ent.GetHooks()) > 0 {
				metaParts = append(metaParts, wsPlural(len(ent.GetHooks()), "hook", "hooks"))
			}
			cLines := []m.Node{
				m.HStack(
					m.Text(eTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
					statusTag(th, stLbl, stCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("cat-hdr"),
			}
			catCardH := 2 + 1
			if desc := wsOneLineSummary(ent.GetDescription()); desc != "" {
				catCardH += wsModalWrappedRows(desc, catCardInnerW)
				cLines = append(cLines, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("cat-desc"))
			}
			if prob := state.CleanText(cmp.Or(ent.GetProblem(), ent.GetDisclosure())); prob != "" {
				catCardH += wsModalWrappedRows(prob, catCardInnerW)
				cLines = append(cLines, m.Text(prob, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("cat-prob"))
			}
			if !ent.GetInstalled() {
				const catInstallScope = "cat:install"
				catOp := cmp.Or(eName, "extension")
				catBusy := busy.has(catInstallScope)
				instDisabled := ent.GetProblem() != "" || catBusy || pendingExtReview != nil
				instLoading := busy.is(catInstallScope, catOp)
				if !instDisabled || instLoading {
					mountedCatBtns["ws-cat-inst-"+eName] = true
				}
				if !instDisabled && firstCatBtn == "" {
					firstCatBtn = "ws-cat-inst-" + eName
				}
				catCardH += 1 + wsWrapChipRows(catCardInnerW, []string{"Install"}, L.GapInline, L.GapWrapY)
				cLines = append(cLines, wsKeyNode("cat-acts", wsCardActionRow(L,
					uiBtnLoading("ws-cat-inst-"+eName, "Install", m.ButtonFlat, m.RolePrimary, instDisabled, instLoading, func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						if extReviewActiveRef.Current.Load() != nil {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, eTitle)
							return
						}
						unlock, ok := busy.tryLock(catInstallScope, catOp)
						if !ok {
							return
						}
						if extReviewActiveRef.Current.Load() != nil {
							unlock()
							return
						}
						profGen, seq, ok := gate.begin(0, inspectSeqRef.Current)
						if !ok {
							unlock()
							return
						}
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							unlock()
							return
						}
						startEpoch := focusEpoch.capture("ws-cat-inst-" + eName)
						reqProfile := p.profile
						reqSwitchSeq := profileSwitchSeq
						go func() {
							handedOff := false
							defer func() {
								if !handedOff {
									unlock()
								}
							}()
							if inspectSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								return
							}
							ctx, cancel := context.WithTimeout(p.app.Context(), 2*time.Minute)
							defer cancel()
							svc := extensionsv1connect.NewExtensionServiceClient(cli.Conn())
							rev, err := svc.Inspect(ctx, &extensionsv1.InspectRequest{
								Profile: reqProfile,
								Source:  eName,
							})
							if inspectSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								if err == nil && rev != nil && rev.GetToken() != "" && wsProfileSeqCurrent(p.app, reqProfile, reqSwitchSeq) {
									sendCancelExtReview(reqProfile, rev.GetToken(), reqSwitchSeq)
								}
								return
							}
							if err != nil {
								p.app.Notify("error", eTitle, state.ErrorMessage(err))
								return
							}
							if rev == nil || rev.GetToken() == "" {
								p.app.Notify("error", eTitle, "Extension inspection returned no review token.")
								return
							}
							if rev.GetDangerous() {
								entry := &wsActiveExtReview{
									token:     rev.GetToken(),
									profile:   reqProfile,
									switchSeq: reqSwitchSeq,
								}
								if inspectSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) || !extReviewActiveRef.Current.CompareAndSwap(nil, entry) {
									if wsProfileSeqCurrent(p.app, entry.profile, entry.switchSeq) {
										sendCancelExtReview(entry.profile, entry.token, entry.switchSeq)
									}
									return
								}
								if inspectSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									if extReviewActiveRef.Current.CompareAndSwap(entry, nil) {
										if wsProfileSeqCurrent(p.app, entry.profile, entry.switchSeq) {
											sendCancelExtReview(entry.profile, entry.token, entry.switchSeq)
										}
									}
									return
								}
								pendingActionFocusRef.Current.Store(nil)
								updatePendingExtReview(func(cur *extensionsv1.Review) *extensionsv1.Review {
									if inspectSeqRef.Current.Load() != seq || !gate.valid(profGen) {
										return cur
									}
									return rev
								})
								return
							}
							if inspectSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								if wsProfileSeqCurrent(p.app, reqProfile, reqSwitchSeq) {
									sendCancelExtReview(reqProfile, rev.GetToken(), reqSwitchSeq)
								}
								return
							}
							resp, err := svc.Install(ctx, &extensionsv1.InstallRequest{
								Profile: reqProfile,
								Token:   rev.GetToken(),
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", eTitle, state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								msg := "Installed " + eTitle + "."
								if resp != nil && resp.GetExtension() != nil && len(resp.GetExtension().GetMissing()) > 0 {
									msg += " Configure required settings: " + strings.Join(resp.GetExtension().GetMissing(), ", ") + "."
								}
								p.app.Notify("success", eTitle, msg)
								var rem atomic.Int32
								rem.Store(2)
								var doneOnce sync.Once
								onOneDone := func() {
									if rem.Add(-1) <= 0 {
										doneOnce.Do(unlock)
									}
								}
								catWait := reloadCatalog(profGen, onOneDone)
								extWait := reloadExts(profGen, onOneDone)
								if catWait == 0 {
									onOneDone()
								}
								if extWait == 0 {
									onOneDone()
								}
								if catWait > 0 || extWait > 0 {
									handedOff = true
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											originID:      "ws-cat-inst-" + eName,
											target:        "ws-cat-scroll",
											waitKey:       "cat_settle",
											waitSeq:       catWait,
											waitSeq2:      extWait,
											waitBusyScope: catInstallScope,
										})
									}
								}
							} else {
								wsMarkMutationRollbackResync(updateExtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								wsMarkMutationRollbackResync(updateCatRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					}),
				)))
			}
			catCardsH += catCardH
			catNodes = append(catNodes, wsKeyed("cat-"+eName, cardBox(L, th, true, cLines...)))
		}
		emptyCatMsg := wsOfflineEmpty(p.app, "No extensions available in catalog")
		if cq != "" && (len(catEntries) > 0 || !wsOffline(p.app)) {
			emptyCatMsg = "No matching extensions"
		}
		if !catLoading && catErr == "" && shown == 0 {
			catNodes = append(catNodes, m.Text(emptyCatMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ws-cat-empty"))
		}
		catEst := 2
		if catErrText != "" {
			catEst += wsModalWrappedRows(catErrText, catInnerW)
		}
		if catLoading && len(catEntries) == 0 {
			catEst++
		}
		catEst += catGroups + catCardsH
		if !catLoading && catErr == "" && shown == 0 {
			catEst += wsModalWrappedRows(emptyCatMsg, catInnerW)
		}
		catEst += max(0, len(catNodes)-1) * L.GapBlock
		catScrolls = wsWillScroll(win.H, 9, catEst)
		catFilterRightPad := L.PaneX
		if catScrolls {
			catFilterRightPad = L.ScrollGap + 1
		}
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, "Extensions"), extHdrRight),
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
			},
				m.HStack(
					m.Box(m.Props{
						Style: m.NewStyle().Grow(1).MinW(0).H(1),
					}, m.Input(m.InputProps{
						ID: "ws-cat-filter", Value: &catFilter, Placeholder: "Filter catalog extensions…",
						Rounded: m.RadiusNone,
						OnChange: func(v string) {
							pendingActionFocusRef.Current.Store(nil)
							setCatFilter(v)
						},
						OnSubmit: func(string) {
							if appHandle.SetFocus != nil {
								if catScrolls {
									appHandle.SetFocus("ws-cat-scroll")
								} else if firstCatBtn != "" {
									appHandle.SetFocus(firstCatBtn)
								}
							}
						},
						OnKeyDown: wsEscapeKey(func() {
							if catFilter != "" {
								setCatFilter("")
								return
							}
							if appHandle.SetFocus != nil {
								if catScrolls {
									appHandle.SetFocus("ws-cat-scroll")
								} else if firstCatBtn != "" {
									appHandle.SetFocus(firstCatBtn)
								} else {
									appHandle.SetFocus("ws-ext-m-cat")
								}
							} else if appHandle.Blur != nil {
								appHandle.Blur()
							}
						}),
						Style: formInputStyle(th).WPct(100),
					})),
					func() m.Node {
						if catFilter != "" {
							return flushTextBtn("ws-cat-clr", "Clear", th.FGSecondary, func() {
								pendingActionFocusRef.Current.Store(nil)
								setCatFilter("")
								if appHandle.SetFocus != nil {
									appHandle.SetFocus("ws-cat-filter")
								}
							})
						}
						return nil
					}(),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, catFilterRightPad, 0, L.PaneX)),
				wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
					ID: focusableID("ws-cat-scroll", catScrolls), Focusable: catScrolls,
					HandleRef: catScrollRef,
					Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsEditorialWrapScroll(L, catScrolls, 0, catNodes...))),
			),
		)
	} else {
		extW := effW
		if extW <= 0 || extW > L.MaxFormW {
			extW = L.MaxFormW
		}
		extErrW := max(24, extW-2*L.PaneX)
		extCardInnerW := max(20, extErrW-2*L.CardX-2)
		extOffline := wsOffline(p.app)
		extCardsH := 0
		var extNodes []m.Node
		if len(exts) == 0 {
			if extLoading || extErr != "" || extOffline {
				extNodes = append(extNodes, wsKeyNode("ws-ext-empty", wsEmptyOrErr(th, extLoading, "Loading extensions…", extErr, extUnimpl, wsOfflineEmpty(p.app, "No extensions"))))
			} else {
				firstExtBtn = "ws-ext-browse-cat"
				extNodes = append(extNodes, m.VStack(
					m.Text("No extensions", m.NewStyle().FGColor(th.FGHighlight).Bold()),
					m.Text("Install extensions from the catalog to add tools and integrations.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
					m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
						m.HStack(
							uiBtn("ws-ext-browse-cat", "Browse Catalog", m.ButtonFlat, m.RolePrimary, false, func() {
								pendingActionFocusRef.Current.Store(nil)
								pendingConfirmFocusRef.Current.Store(nil)
								setConfirmRemExt("")
								needExtModeFocusRef.Current = "ws-cat-filter"
								setExtMode("catalog")
								if len(catEntries) == 0 && !catLoading {
									reloadCatalog(0)
								}
							}),
						),
					),
				).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-ext-empty"))
			}
		} else if extErr != "" {
			extNodes = append(extNodes, wsKeyNode("ws-ext-err", wsEmptyOrErr(th, false, "", extErr, extUnimpl, "")))
		}
		for _, item := range exts {
			ex := item
			eName := ex.GetName()
			eTitle := cmp.Or(state.CleanText(ex.GetTitle()), eName)
			exScope := "ext:" + eName
			exBusy := busy.has(exScope)
			stLbl, stCol := wsExtStanding(th, ex)
			meta := strings.TrimSpace(fmt.Sprintf("%s %s", ex.GetVersion(), ex.GetRuntime()))
			var eBtns []m.Node
			var eBtnLabels []string
			turnLbl := "Disable"
			turnRole := m.RoleDefault
			if !ex.GetOn() {
				turnLbl = "Enable"
				turnRole = m.RolePrimary
			}
			if !exBusy {
				mountedExtBtns["ws-ex-turn-"+eName] = true
				if extCardFallback[eName] == "" {
					extCardFallback[eName] = "ws-ex-turn-" + eName
				}
				if firstExtBtn == "" {
					firstExtBtn = "ws-ex-turn-" + eName
				}
			}
			eBtnLabels = append(eBtnLabels, turnLbl)
			eBtns = append(eBtns, wsKeyNode("ex-turn", uiBtnLoading("ws-ex-turn-"+eName, turnLbl, m.ButtonFlat, turnRole, exBusy, busy.is(exScope, "turn"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, eTitle)
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock(exScope, "turn")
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
					if _, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Turn(ctx, &extensionsv1.TurnRequest{
						Profile: reqProfile, Name: eName, On: !ex.GetOn(),
					}); err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", eTitle, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						if reloadExts(profGen, unlock) > 0 {
							handedOff = true
						}
					} else {
						wsMarkMutationRollbackResync(updateExtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
			if ex.GetRunning() || ex.GetFailed() != "" {
				if !exBusy {
					mountedExtBtns["ws-ex-rst-"+eName] = true
					if extCardFallback[eName] == "" {
						extCardFallback[eName] = "ws-ex-rst-" + eName
					}
				}
				eBtnLabels = append(eBtnLabels, "Restart")
				eBtns = append(eBtns, wsKeyNode("ex-rst", uiBtnLoading("ws-ex-rst-"+eName, "Restart", m.ButtonFlat, m.RoleDefault, exBusy, busy.is(exScope, "restart"), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, eTitle)
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(exScope, "restart")
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-ex-rst-" + eName)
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
						if _, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Restart(ctx, &extensionsv1.RestartRequest{
							Profile: reqProfile, Name: eName,
						}); err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", eTitle, state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("success", eTitle, "Restarted.")
							waitSeq := reloadExts(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "ws-ex-rst-" + eName,
										fallback:      "__ext_card__:" + eName,
										waitKey:       "exts",
										waitSeq:       waitSeq,
										waitBusyScope: exScope,
									})
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateExtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				})))
			}
			if sec := ex.GetSettings(); sec != "" && p.openSettings != nil {
				eBtnLabels = append(eBtnLabels, "Settings")
				eBtns = append(eBtns, wsKeyNode("ex-set", uiBtn("ws-ex-set-"+eName, "Settings", m.ButtonFlat, m.RoleDefault, exBusy, func() {
					p.openSettings(sec, "")
				})))
			}
			if !strings.EqualFold(strings.TrimSpace(ex.GetSource()), "builtin") {
				if eName != "" && activeConfirmRemExt && confirmRemExt == eName {
					eBtnLabels = append(eBtnLabels, "Confirm Remove", "Cancel")
					eBtns = append(eBtns,
						wsKeyNode("ex-remok", uiBtnLoading("ws-ex-remok-"+eName, "Confirm Remove", m.ButtonSolid, m.RoleDanger, exBusy, busy.is(exScope, "remove"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, eTitle)
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(exScope, "remove")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-ex-remok-" + eName)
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
								if _, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Remove(ctx, &extensionsv1.RemoveRequest{
									Profile: reqProfile, Name: eName,
								}); err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", eTitle, state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("success", eTitle, "Extension removed.")
									clearRemConfirm := func() {
										if gate.valid(profGen) {
											wsClearPendingConfirmFor(pendingConfirmFocusRef.Current, eName)
											updateConfirmRemExt(func(cur string) string {
												if !gate.valid(profGen) || cur != eName {
													return cur
												}
												return ""
											})
										}
									}
									var finishOnce sync.Once
									finish := func() {
										finishOnce.Do(func() {
											clearRemConfirm()
											unlock()
										})
									}
									waitSeq := reloadExts(profGen, finish)
									if waitSeq > 0 {
										handedOff = true
									} else {
										clearRemConfirm()
									}
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "__ext_scroll__",
											waitKey:       "exts_settle",
											waitSeq:       waitSeq,
											waitBusyScope: exScope,
										})
									}
									if len(catEntries) > 0 {
										reloadCatalog(profGen)
									}
								} else {
									wsMarkMutationRollbackResync(updateExtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
									wsMarkMutationRollbackResync(updateCatRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						})),
						wsKeyNode("ex-remno", uiBtnAutoFocus("ws-ex-remno-"+eName, "Cancel", m.ButtonFlat, m.RoleDefault, exBusy, func() {
							if exBusy || busy.hasLive(exScope) {
								return
							}
							wsSetPendingConfirmFocus(pendingConfirmFocusRef.Current, eName, "ws-ex-rem-"+eName)
							setConfirmRemExt("")
						})),
					)
				} else {
					remDisabled := exBusy || confirmRemExtBusy
					if !remDisabled {
						mountedExtBtns["ws-ex-rem-"+eName] = true
					}
					eBtnLabels = append(eBtnLabels, "Remove")
					eBtns = append(eBtns, wsKeyNode("ex-rem", uiBtn("ws-ex-rem-"+eName, "Remove", m.ButtonFlat, m.RoleDanger, remDisabled, func() {
						if exBusy || busy.hasLive(exScope) || (activeConfirmRemExt && busy.hasLive("ext:"+confirmRemExt)) {
							return
						}
						pendingActionFocusRef.Current.Store(nil)
						pendingConfirmFocusRef.Current.Store(nil)
						setConfirmRemExt(eName)
					})))
				}
			}

			lines := []m.Node{
				m.HStack(
					m.Text(eTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
					statusTag(th, stLbl, stCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ex-hdr"),
			}
			exCardH := 2 + 1
			if desc := wsOneLineSummary(ex.GetDescription()); desc != "" {
				exCardH += wsModalWrappedRows(desc, extCardInnerW)
				lines = append(lines, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("ex-desc"))
			}
			if len(ex.GetMissing()) > 0 {
				missTxt := "Missing settings: " + strings.Join(ex.GetMissing(), ", ")
				exCardH += wsModalWrappedRows(missTxt, extCardInnerW)
				lines = append(lines, m.Text(missTxt, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ex-miss"))
			}
			if prob := state.CleanText(cmp.Or(ex.GetFailed(), ex.GetProblem())); prob != "" {
				exCardH += wsModalWrappedRows(prob, extCardInnerW)
				lines = append(lines, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("ex-prob"))
			}
			exCardH += 1 + wsWrapChipRows(extCardInnerW, eBtnLabels, L.GapInline, L.GapWrapY)
			extCardsH += exCardH
			lines = append(lines, wsKeyNode("ex-acts", wsCardActionRow(L, eBtns...)))
			extNodes = append(extNodes, wsKeyed("ex-"+eName, cardBox(L, th, true, lines...)))
		}

		extEst := 2
		if len(exts) == 0 {
			if !extLoading && extErr != "" {
				extEst += wsModalWrappedRows(extErr, extErrW)
			} else if extLoading {
				extEst++
			} else if extOffline {
				extEst += wsModalWrappedRows(wsNotConnectedMsg, extErrW)
			} else {
				extEst += 1 + wsModalWrappedRows("Install extensions from the catalog to add tools and integrations.", extErrW) + 2
			}
		} else {
			if extErr != "" {
				extEst += wsModalWrappedRows(extErr, extErrW) + L.GapBlock
			}
			extEst += extCardsH + max(0, len(exts)-1)*L.GapBlock
		}
		extScrolls = wsWillScroll(win.H, 7, extEst)
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, "Extensions"), extHdrRight),
			wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-ext-scroll", extScrolls), Focusable: extScrolls,
				HandleRef: extScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsEditorialWrapScroll(L, extScrolls, 0, extNodes...))),
		)
	}
	extInstalledFocus := func() string {
		if extScrolls {
			return "ws-ext-scroll"
		}
		if firstExtBtn != "" {
			return firstExtBtn
		}
		return "ws-ext-m-inst"
	}
	extInstalledFocusRef.Current.Store(extInstalledFocus())
	extScrollBlocked := extLocalModalOpen || uiModalOpen
	useWsScrollFocusRescue(c, focusEpoch, "ws-cat-scroll", extMode == "catalog" && catScrolls, extScrollBlocked, func() string {
		if extMode == "catalog" {
			if firstCatBtn != "" {
				return firstCatBtn
			}
			return "ws-cat-filter"
		}
		return extInstalledFocus()
	})
	useWsScrollFocusRescue(c, focusEpoch, "ws-ext-scroll", extMode == "installed" && extScrolls, extScrollBlocked, func() string {
		if extMode == "installed" {
			return extInstalledFocus()
		}
		if catScrolls {
			return "ws-cat-scroll"
		}
		if firstCatBtn != "" {
			return firstCatBtn
		}
		return "ws-cat-filter"
	})

	var reviewModal m.Node
	if pendingExtReview != nil {
		rev := pendingExtReview
		installReviewedExt := func(rev *extensionsv1.Review, anyway bool) {
			if rev == nil || rev.GetToken() == "" {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			active := extReviewActiveRef.Current.Load()
			if active == nil || active.token != rev.GetToken() {
				return
			}
			reqProfile := cmp.Or(active.profile, p.profile)
			if p.profile != "" && reqProfile != p.profile {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, cmp.Or(state.CleanText(rev.GetTitle()), rev.GetName(), "Extensions"))
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			eName := cmp.Or(rev.GetName(), "extension")
			eTitle := cmp.Or(state.CleanText(rev.GetTitle()), eName)
			unlock, ok := busy.tryLock("cat:install", eName)
			if !ok {
				return
			}
			curActive := extReviewActiveRef.Current.Load()
			if !gate.valid(profGen) || !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) || curActive == nil || curActive.token != rev.GetToken() || cmp.Or(curActive.profile, p.profile) != reqProfile {
				unlock()
				return
			}
			reqSwitchSeq := profileSwitchSeq
			go func() {
				handedOff := false
				defer func() {
					if !handedOff {
						unlock()
					}
				}()
				if curAct := extReviewActiveRef.Current.Load(); !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) || curAct == nil || curAct.token != rev.GetToken() {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 2*time.Minute)
				defer cancel()
				resp, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Install(ctx, &extensionsv1.InstallRequest{
					Profile: reqProfile,
					Token:   rev.GetToken(),
					Anyway:  anyway,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", eTitle, state.ErrorMessage(err))
					}
					return
				}
				if active := extReviewActiveRef.Current.Load(); active != nil && active.token == rev.GetToken() {
					extReviewActiveRef.Current.CompareAndSwap(active, nil)
				}
				if !gate.valid(profGen) {
					return
				}
				updatePendingExtReview(func(cur *extensionsv1.Review) *extensionsv1.Review {
					if !gate.valid(profGen) || cur == nil || cur.GetToken() != rev.GetToken() {
						return cur
					}
					return nil
				})
				var catWait, extWait uint64
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					msg := "Installed " + eTitle + "."
					if resp != nil && resp.GetExtension() != nil && len(resp.GetExtension().GetMissing()) > 0 {
						msg += " Configure required settings: " + strings.Join(resp.GetExtension().GetMissing(), ", ") + "."
					}
					p.app.Notify("success", eTitle, msg)
					var rem atomic.Int32
					rem.Store(2)
					var doneOnce sync.Once
					onOneDone := func() {
						if rem.Add(-1) <= 0 {
							doneOnce.Do(unlock)
						}
					}
					catWait = reloadCatalog(profGen, onOneDone)
					extWait = reloadExts(profGen, onOneDone)
					if catWait == 0 {
						onOneDone()
					}
					if extWait == 0 {
						onOneDone()
					}
					if catWait > 0 || extWait > 0 {
						handedOff = true
					}
				} else {
					wsMarkMutationRollbackResync(updateExtRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					wsMarkMutationRollbackResync(updateCatRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
				if gate.valid(profGen) {
					pf := &wsPendingFocus{
						fromModal: true,
						target:    "__ext_modal_close__",
					}
					if rev.GetName() != "" {
						pf.originID = "ws-cat-inst-" + rev.GetName()
					}
					if catWait > 0 || extWait > 0 {
						pf.waitKey = "cat_settle"
						pf.waitSeq = catWait
						pf.waitSeq2 = extWait
						pf.waitBusyScope = "cat:install"
					}
					setPendingFocus(pf)
				}
			}()
		}
		const rScope = "cat:install"
		rBusy := busy.has(rScope)
		cancelPendingExtReview := func() {
			if rBusy || busy.hasLive(rScope) {
				return
			}
			curRev := pendingExtReview
			if curRev == nil {
				return
			}
			active := extReviewActiveRef.Current.Load()
			matchedActive := false
			if active != nil && (curRev.GetToken() == "" || active.token == curRev.GetToken()) {
				matchedActive = extReviewActiveRef.Current.CompareAndSwap(active, nil)
			}
			setPendingExtReview(nil)
			setPendingFocus(&wsPendingFocus{target: "__ext_modal_close__", fromModal: true})
			cancelProfile := p.profile
			cancelToken := curRev.GetToken()
			cancelSwitchSeq := profileSwitchSeq
			if matchedActive {
				cancelProfile = active.profile
				cancelToken = active.token
				cancelSwitchSeq = active.switchSeq
			} else if active != nil {
				cancelToken = ""
			}
			if cancelToken != "" && wsProfileSeqCurrent(p.app, cancelProfile, cancelSwitchSeq) {
				sendCancelExtReview(cancelProfile, cancelToken, cancelSwitchSeq)
			}
		}
		rTitle := cmp.Or(state.CleanText(rev.GetTitle()), rev.GetName(), "Extension")
		rModalW, rHint := confirmModalMetrics(L, win.W, "Cancel", "Install Anyway")
		rInnerW := modalInnerW(rModalW, win.W)
		var rLines []m.Node
		rEst := 0
		if rep := state.CleanText(rev.GetReport()); rep != "" {
			rLines = append(rLines, m.Text(rep, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			rEst += wsModalWrappedRows(rep, rInnerW)
		} else {
			fallbackMsg := "Security scan flagged dangerous findings in this extension."
			rLines = append(rLines, m.Text(fallbackMsg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			rEst += wsModalWrappedRows(fallbackMsg, rInnerW)
		}
		if len(rev.GetGrants()) > 0 {
			rLines = append(rLines, microLabel(th, "Requested permissions"))
			rEst++
			for i, gr := range rev.GetGrants() {
				grTxt := "· " + state.CleanText(gr)
				rLines = append(rLines, m.Text(grTxt, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key(fmt.Sprintf("extgr-%d", i)))
				rEst += wsModalWrappedRows(grTxt, rInnerW)
			}
		}
		rEst += max(0, len(rLines)-1)
		rBody := wsModalScrollBody(L, "ws-cat-rev-scroll", win.H, rEst, rLines)
		rFooter := modalFooter(L, th, rHint,
			uiBtnAutoFocus("ws-cat-rev-can", "Cancel", m.ButtonFlat, m.RoleDefault, rBusy, cancelPendingExtReview),
			uiBtnLoading("ws-cat-rev-go", "Install Anyway", m.ButtonSolid, m.RoleDanger, rBusy, rBusy, func() {
				installReviewedExt(rev, true)
			}),
		)
		if mNode := uiModal(true, "Review "+rTitle, "Security findings require confirmation before install.", rModalW, win.W, win.H, rFooter, func() {
			if !rBusy && !busy.hasLive(rScope) {
				cancelPendingExtReview()
			}
		}, rBody); mNode != nil {
			reviewModal = wsKeyed("ws-ext-review-modal", mNode)
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if extLocalModalOpen || anyUIModalOpen() {
			return nil
		}
		if extMode == "catalog" {
			catInitialPending := catLoading || (p.app.Client() != nil && catErr == "" && (catSeqRef.Current.Load() == 0 || catDoneSeqRef.Current.Load() < catSeqRef.Current.Load()))
			if catInitialPending {
				focusSeqWaitingRef.Current = p.focusSeq
				return nil
			}
		} else {
			extInitialPending := extLoading || (p.app.Client() != nil && extErr == "" && (extsSeqRef.Current.Load() == 0 || extsDoneSeqRef.Current.Load() < extsSeqRef.Current.Load()))
			if extInitialPending {
				focusSeqWaitingRef.Current = p.focusSeq
				return nil
			}
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			if extMode == "catalog" {
				appHandle.SetFocus("ws-cat-filter")
			} else {
				appHandle.SetFocus(extInstalledFocus())
			}
		}
		return nil
	}, p.focusSeq, extMode, catLoading, extLoading, catErr, extErr, catScrolls, extScrolls, firstExtBtn, extDone.tick, extLocalModalOpen, uiModalOpen)

	extModalImmediateFocus := func(originID string) string {
		if extMode == "catalog" {
			if originID != "" && mountedCatBtns[originID] {
				return originID
			}
			if catScrolls {
				return "ws-cat-scroll"
			}
			return cmp.Or(firstCatBtn, "ws-cat-filter")
		}
		return extInstalledFocus()
	}

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil || reviewModal != nil {
			return nil
		}
		if anyUIModalOpen() || (!pf.fromModal && !focusEpoch.inPane()) {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		waitFailed := false
		waitPending := false
		switch pf.waitKey {
		case "cat_settle":
			if pf.waitSeq > 0 && ((extDone.catOK < pf.waitSeq && extDone.catErr < pf.waitSeq) || catDoneSeqRef.Current.Load() < pf.waitSeq) {
				waitPending = true
			}
			if pf.waitSeq2 > 0 && ((extDone.extsOK < pf.waitSeq2 && extDone.extsErr < pf.waitSeq2) || extsDoneSeqRef.Current.Load() < pf.waitSeq2) {
				waitPending = true
			}
			if catLoading || extLoading {
				waitPending = true
			}
		case "exts":
			if pf.waitSeq > 0 {
				if extDone.extsOK < pf.waitSeq {
					if extDone.extsErr >= pf.waitSeq {
						waitFailed = true
					} else {
						waitPending = true
					}
				} else if extsDoneSeqRef.Current.Load() < pf.waitSeq {
					waitPending = true
				}
			}
			if !waitFailed && extLoading {
				waitPending = true
			}
		case "exts_settle":
			if pf.waitSeq > 0 && ((extDone.extsOK < pf.waitSeq && extDone.extsErr < pf.waitSeq) || extsDoneSeqRef.Current.Load() < pf.waitSeq) {
				waitPending = true
			}
			if extLoading {
				waitPending = true
			}
		}
		if !waitFailed && pf.waitBusyScope != "" && busy.has(pf.waitBusyScope) {
			waitPending = true
		}
		if waitFailed {
			if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
				return nil
			}
			if pf.fromModal {
				if _, mounted := gate.current(); mounted && appHandle.SetFocus != nil {
					target := extModalImmediateFocus(pf.originID)
					focusEpoch.allowTarget(target)
					appHandle.SetFocus(target)
				}
			}
			return nil
		}
		if waitPending {
			if pf.fromModal {
				if _, mounted := gate.current(); !mounted || appHandle.SetFocus == nil {
					pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					return nil
				}
				immediateTarget := extModalImmediateFocus(pf.originID)
				nextPF := *pf
				nextPF.fromModal = false
				nextPF.originID = immediateTarget
				if pendingActionFocusRef.Current.CompareAndSwap(pf, &nextPF) {
					focusEpoch.allowTarget(immediateTarget)
					appHandle.SetFocus(immediateTarget)
				}
			} else if pf.waitKey == "cat_settle" && extMode == "catalog" && pf.originID != "" && !mountedCatBtns[pf.originID] && focusEpoch.inPane() {
				if _, mounted := gate.current(); mounted && appHandle.SetFocus != nil {
					fallback := extModalImmediateFocus("")
					if fallback != "" && fallback != pf.originID {
						nextPF := *pf
						nextPF.originID = fallback
						if pendingActionFocusRef.Current.CompareAndSwap(pf, &nextPF) {
							focusEpoch.allowTarget(fallback)
							appHandle.SetFocus(fallback)
						}
					}
				}
			}
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		target := pf.target
		if pf.fallback != "" && !mountedExtBtns[target] {
			target = pf.fallback
		}
		if cardName, ok := strings.CutPrefix(target, "__ext_card__:"); ok {
			if extMode != "installed" {
				return nil
			}
			if fb := extCardFallback[cardName]; fb != "" {
				target = fb
			} else {
				target = "__ext_scroll__"
			}
		}
		switch target {
		case "__ext_modal_close__":
			if extMode == "catalog" {
				if catScrolls {
					target = "ws-cat-scroll"
				} else {
					target = cmp.Or(firstCatBtn, "ws-cat-filter")
				}
			} else {
				target = extInstalledFocus()
			}
		case "ws-cat-scroll":
			if extMode != "catalog" {
				return nil
			}
			if !catScrolls {
				target = cmp.Or(firstCatBtn, "ws-cat-filter")
			}
		case "__ext_scroll__":
			if extMode != "installed" {
				return nil
			}
			target = extInstalledFocus()
		default:
			if (pf.waitKey == "exts" || pf.waitKey == "exts_settle") && extMode != "installed" {
				return nil
			}
		}
		focusEpoch.allowTarget(target)
		appHandle.SetFocus(target)
		return nil
	}, extMode, catLoading, extLoading, catScrolls, extScrolls, firstCatBtn, firstExtBtn, reviewModal != nil, busy.tick, extDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if extLocalModalOpen || anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store(nil)
			return nil
		}
		if !activeConfirmRemExt {
			if pf := pendingConfirmFocusRef.Current.Swap(nil); pf != nil && pf.focusID != "" {
				if extMode == "installed" && appHandle.SetFocus != nil {
					target := pf.focusID
					if target == "__ext_scroll__" || !mountedExtBtns[target] {
						target = cmp.Or(extInstalledFocusRef.Current.Load(), "ws-ext-m-inst")
					}
					focusEpoch.allowTarget(target)
					appHandle.SetFocus(target)
				}
			}
		}
		return nil
	}, confirmRemExt, activeConfirmRemExt, confirmRemExtBusy, extMode, extScrolls, firstExtBtn, extLocalModalOpen, busy.tick, uiModalOpen)

	extRootProps := m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
			if ev != nil && ev.Target != nil {
				setCatFilterFocused(ev.Target.ID() == "ws-cat-filter")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) || ev.RelatedTarget.ID() != "ws-cat-filter" {
				setCatFilterFocused(false)
			}
		},
	}
	if reviewModal != nil {
		return m.Box(extRootProps, wsKeyNode("ws-ext-body", body), reviewModal)
	}
	return m.Box(extRootProps, wsKeyNode("ws-ext-body", body))
})

// =============================================================================
// Extensions: Widgets (Widgets ONLY)
// =============================================================================

var wsWidgetsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	storeWidgets := m.UseStore(c, p.app.Widgets)
	storeWidgetsRev := m.UseStore(c, p.app.WidgetsRev)
	openWids := m.UseStore(c, p.app.OpenWids)
	openWidKeys := make(map[string]bool, len(openWids))
	for _, ow := range openWids {
		if ow != nil && ow.Key != "" {
			openWidKeys[ow.Key] = true
		}
	}

	rpcWidgets, updateRpcWidgets := m.UseUpdater(c, wsRpcWidgetsState{})
	resetRpcWidgets := func() {
		ver := nextWsStateSeq.Add(1)
		updateRpcWidgets(func(wsRpcWidgetsState) wsRpcWidgetsState {
			return wsRpcWidgetsState{seq: ver}
		})
	}
	widLoadingState, updateWidLoading := m.UseUpdater(c, wsBoolState{})
	widLoading := widLoadingState.val
	setWidLoading := func(v bool) { wsUpdateBool(updateWidLoading, nil, v) }
	widErrState, updateWidErr := m.UseUpdater(c, wsErrState{})
	widErr, widUnimpl := widErrState.err, widErrState.unimpl
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	widDone, updateWidDone := m.UseUpdater(c, wsLoadDoneSeq{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	lastProfileRef := m.UseRef(c, p.profile)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	widRollbackResyncState, updateWidRollbackResync := m.UseUpdater(c, wsBoolState{})
	widRollbackResync := widRollbackResyncState.val
	setWidRollbackResync := func(v bool) { wsUpdateBool(updateWidRollbackResync, nil, v) }
	widScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, widScrollRef, p.profile, profileSwitchSeq)
	focusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	focusTick, updateFocusTick := m.UseUpdater(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateFocusTick(func(t uint64) uint64 { return t + 1 })
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadWidgets := func(expectedGen uint64) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepWid := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			ver := nextWsStateSeq.Add(1)
			updateRpcWidgets(func(cur wsRpcWidgetsState) wsRpcWidgetsState {
				if !keepWid() {
					return cur
				}
				return wsRpcWidgetsState{seq: ver}
			})
			wsUpdateBool(updateWidLoading, keepWid, false)
			wsUpdateBool(updateWidRollbackResync, keepWid, false)
			if keepWid() {
				wsUpdateErr(updateWidErr, keepWid, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				updateWidDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				wsUpdateBool(updateWidLoading, keepWid, false)
				wsUpdateBool(updateWidRollbackResync, func() bool {
					return keepWid() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		keepWidLoad := func() bool {
			return keepWid() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		reqLinkRev := p.linkRev
		var startStoreRev uint64
		if p.app.WidgetsRev != nil {
			startStoreRev = p.app.WidgetsRev.Get()
		}
		wsUpdateBool(updateWidLoading, keepWid, true)
		if keepWidLoad() {
			wsUpdateErr(updateWidErr, keepWidLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepWid() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						wsUpdateBool(updateWidLoading, keepWid, false)
						wsUpdateBool(updateWidRollbackResync, func() bool {
							return keepWid() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepWid() {
					wsUpdateBool(updateWidLoading, keepWid, false)
					if loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateWidDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepWidLoad() {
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
						updateWidDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepWidLoad() {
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
			if !keepWid() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			wr, err := extensionsv1connect.NewWidgetServiceClient(cli.Conn()).List(ctx, &extensionsv1.WidgetsRequest{Profile: reqProfile})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepWid() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateWidErr, keepWidLoad, msg, unimpl)
				updateWidRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepWid() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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
			wsUpdateErr(updateWidErr, keepWidLoad, "", false)
			nextWidgets := wr.GetWidgets()
			ver := nextWsStateSeq.Add(1)
			updateRpcWidgets(func(cur wsRpcWidgetsState) wsRpcWidgetsState {
				if !keepWidLoad() {
					return cur
				}
				return wsRpcWidgetsState{
					seq:      ver,
					profile:  reqProfile,
					linkRev:  reqLinkRev,
					storeRev: startStoreRev,
					loaded:   true,
					items:    nextWidgets,
				}
			})
			updateWidRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepWid() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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

	widScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			seqRef.Current.Add(1)
			resetRpcWidgets()
			wsUpdateErr(updateWidErr, nil, "", false)
			setWidLoading(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		} else if lastLinkRevRef.Current != p.linkRev {
			seqRef.Current.Add(1)
			resetRpcWidgets()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setWidRollbackResync(false)
		reloadWidgets(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if widScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !widRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		widReady := rpcWidgets.loaded && rpcWidgets.profile == p.profile && rpcWidgets.linkRev == p.linkRev
		widUnloaded := !widReady || seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load()
		if widRollbackResync || (rollbackChanged && (widUnloaded || widLoading)) {
			setWidRollbackResync(false)
			reloadWidgets(0)
		}
		return nil
	}, rollbackSeq, widRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	rpcWidgetsReady := rpcWidgets.loaded && rpcWidgets.profile == p.profile && rpcWidgets.linkRev == p.linkRev
	preferStoreWidgets := storeWidgetsRev > rpcWidgets.storeRev
	var widgets []*extensionsv1.Widget
	if p.app.Client() != nil {
		if rpcWidgetsReady && !preferStoreWidgets {
			widgets = rpcWidgets.items
		} else {
			widgets = storeWidgets
		}
	}

	widW := p.paneW
	if widW <= 0 {
		widW = win.W
	}
	if widW <= 0 || widW > L.MaxFormW {
		widW = L.MaxFormW
	}
	widErrW := max(24, widW-2*L.PaneX)
	widCardInnerW := max(20, widErrW-2*L.CardX-2)

	widEmptyMsg := wsOfflineEmpty(p.app, "No widgets")
	mountedBtns := make(map[string]bool)
	firstWidBtn := ""
	widCardsH := 0
	var widNodes []m.Node
	if len(widgets) == 0 {
		widNodes = append(widNodes, wsKeyNode("ws-wid-status", wsEmptyOrErr(th, widLoading, "Loading widgets…", widErr, widUnimpl, widEmptyMsg)))
	} else if widErr != "" {
		widNodes = append(widNodes, wsKeyNode("ws-wid-status", wsEmptyOrErr(th, false, "", widErr, widUnimpl, "")))
	}
	for _, item := range widgets {
		wid := item
		wKey := state.WidgetKey(wid)
		isOpen := openWidKeys[wKey]
		rawID := cmp.Or(state.CleanText(wid.GetSpec().GetId()), wid.GetKey())
		wTitle := cmp.Or(wsCleanLabel(rawID), rawID)
		wHdr := []m.Node{
			wsKeyNode("wid-title", m.Text(wTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate())),
		}
		if isOpen {
			if firstWidBtn == "" {
				firstWidBtn = "ws-wid-focus-" + wKey
			}
			wHdr = append(wHdr,
				wsKeyNode("wid-open-tag", statusTag(th, "Open", th.Success)),
				wsKeyNode("wid-focus", uiBtn("ws-wid-focus-"+wKey, "Focus", m.ButtonFlat, m.RolePrimary, false, func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					if p.openWidget != nil {
						p.openWidget()
					}
				})),
				wsKeyNode("wid-close", uiBtn("ws-wid-close-"+wKey, "Close", m.ButtonFlat, m.RoleDanger, false, func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					setPendingFocus(&wsPendingFocus{
						originID: "ws-wid-close-" + wKey,
						target:   "ws-wid-open-" + wKey,
						fallback: "ws-wid-scroll",
						waitKey:  "wid",
					})
					p.app.CloseWidget(wKey)
				})),
			)
		} else {
			mountedBtns["ws-wid-open-"+wKey] = true
			if firstWidBtn == "" {
				firstWidBtn = "ws-wid-open-" + wKey
			}
			wHdr = append(wHdr,
				wsKeyNode("wid-open", uiBtn("ws-wid-open-"+wKey, "Open", m.ButtonFlat, m.RolePrimary, false, func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					if wsOffline(p.app) {
						wsNotifyOffline(p.app, wTitle)
						return
					}
					p.app.OpenWidget(wid, "")
					if p.openWidget != nil {
						p.openWidget()
					}
				})),
			)
		}
		wLines := []m.Node{
			m.HStack(wHdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		}
		widCardH := 2 + 1
		if help := wsEnsurePeriod(state.CleanText(wid.GetSpec().GetHelp())); help != "" {
			widCardH += wsModalWrappedRows(help, widCardInnerW)
			wLines = append(wLines, m.Text(help, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		}
		widCardsH += widCardH
		widNodes = append(widNodes, wsKeyed("wid-"+wKey, cardBox(L, th, true, wLines...)))
	}

	widEst := 2
	if len(widgets) == 0 {
		if !widLoading && widErr != "" {
			widEst += wsModalWrappedRows(widErr, widErrW)
		} else if !widLoading {
			widEst += wsModalWrappedRows(widEmptyMsg, widErrW)
		} else {
			widEst++
		}
	} else {
		if widErr != "" {
			widEst += wsModalWrappedRows(widErr, widErrW) + L.GapBlock
		}
		widEst += widCardsH + max(0, len(widgets)-1)*L.GapBlock
	}
	scrolls := wsWillScroll(win.H, 7, widEst)
	widPrimaryFocus := func() string {
		if scrolls {
			return "ws-wid-scroll"
		}
		if firstWidBtn != "" {
			return firstWidBtn
		}
		return "ws-wid-ref"
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-wid-scroll", scrolls, uiModalOpen, widPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		widInitialPending := !rpcWidgetsReady && len(storeWidgets) == 0 && (widLoading || (p.app.Client() != nil && widErr == "" && (seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load())))
		if widInitialPending {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(widPrimaryFocus())
		}
		return nil
	}, p.focusSeq, widLoading, widErr, len(storeWidgets), rpcWidgetsReady, scrolls, firstWidBtn, widDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if !pendingActionFocusRef.Current.CompareAndSwap(pf, nil) {
			return nil
		}
		if _, mounted := gate.current(); appHandle.SetFocus == nil || !mounted {
			return nil
		}
		target := pf.target
		if pf.waitKey == "wid" && !mountedBtns[target] {
			target = widPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, len(openWids), scrolls, firstWidBtn, focusTick, uiModalOpen)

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
		paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Widgets", len(widgets))), refreshBtn("ws-wid-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Widgets")
				return
			}
			reloadWidgets(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-wid-scroll", scrolls), Focusable: scrolls,
			HandleRef: widScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, scrolls, 0, widNodes...))),
	)
})

// =============================================================================
// Extensions: Hooks (Hooks & Folder Approvals ONLY)
// =============================================================================

var wsHooksComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	hkDone, updateHkDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateHkDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	hooksResp, updateHooksResp := m.UseUpdater(c, (*hooksv1.ListResponse)(nil))
	setHooksResp := func(v *hooksv1.ListResponse) {
		updateHooksResp(func(*hooksv1.ListResponse) *hooksv1.ListResponse { return v })
	}
	hooksLoadingState, updateHooksLoading := m.UseUpdater(c, wsBoolState{})
	hooksLoading := hooksLoadingState.val
	setHooksLoading := func(v bool) { wsUpdateBool(updateHooksLoading, nil, v) }
	hooksErrState, updateHooksErr := m.UseUpdater(c, wsErrState{})
	hooksErr, hooksUnimpl := hooksErrState.err, hooksErrState.unimpl
	focusedFolderToggle, setFocusedFolderToggle := m.UseState(c, "")
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	hooksUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	hooksRollbackResyncState, updateHooksRollbackResync := m.UseUpdater(c, wsBoolState{})
	hooksRollbackResync := hooksRollbackResyncState.val
	setHooksRollbackResync := func(v bool) { wsUpdateBool(updateHooksRollbackResync, nil, v) }
	hooksScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, hooksScrollRef, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			hooksUnlocks.clear()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadHooks := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepHooks := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepHooks() {
				hooksUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateHooksLoading, keepHooks, false)
			wsUpdateBool(updateHooksRollbackResync, keepHooks, false)
			if keepHooks() {
				wsUpdateErr(updateHooksErr, keepHooks, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "hooks", seq, false)
				updateHkDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepHooks() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				hooksUnlocks.runUpTo(seq)
				wsUpdateBool(updateHooksLoading, keepHooks, false)
				wsUpdateBool(updateHooksRollbackResync, func() bool {
					return keepHooks() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			hooksUnlocks.add(seq, fn)
		}
		keepHooksLoad := func() bool {
			return keepHooks() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateHooksLoading, keepHooks, true)
		if keepHooksLoad() {
			wsUpdateErr(updateHooksErr, keepHooksLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepHooks() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						hooksUnlocks.runUpTo(seq)
						wsUpdateBool(updateHooksLoading, keepHooks, false)
						wsUpdateBool(updateHooksRollbackResync, func() bool {
							return keepHooks() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepHooks() {
					hooksUnlocks.runUpTo(seq)
					wsUpdateBool(updateHooksLoading, keepHooks, false)
					if loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateHkDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepHooksLoad() {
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
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "hooks", seq, false)
						updateHkDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepHooksLoad() {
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
			if !keepHooks() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			hr, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).List(ctx, &hooksv1.ListRequest{Profile: reqProfile})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepHooks() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateHooksErr, keepHooksLoad, msg, unimpl)
				updateHooksRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepHooks() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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
			updateHooksResp(func(cur *hooksv1.ListResponse) *hooksv1.ListResponse {
				if !keepHooksLoad() {
					return cur
				}
				return hr
			})
			wsUpdateErr(updateHooksErr, keepHooksLoad, "", false)
			updateHooksRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepHooks() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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

	hooksScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			hooksUnlocks.clear()
			seqRef.Current.Add(1)
			setHooksResp(nil)
			wsUpdateErr(updateHooksErr, nil, "", false)
			setHooksLoading(false)
			setFocusedFolderToggle("")
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setHooksRollbackResync(false)
		reloadHooks(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if hooksScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !hooksRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		hooksUnloaded := seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load()
		if hooksRollbackResync || (rollbackChanged && (hooksUnloaded || hooksLoading)) {
			setHooksRollbackResync(false)
			reloadHooks(0)
		}
		return nil
	}, rollbackSeq, hooksRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	hooksCount := len(hooksResp.GetHooks()) + len(hooksResp.GetFolders()) + len(hooksResp.GetWebhooks())
	folderToggleFocused := false
	if focusedFolderToggle != "" {
		for _, fd := range hooksResp.GetFolders() {
			if fd.GetName() == focusedFolderToggle && fd.GetApproval() != hooksv1.Approval_APPROVAL_UNREADABLE {
				folderToggleFocused = true
				break
			}
		}
	}
	subCtx := "hooks:none"
	if folderToggleFocused {
		subCtx = "hooks:toggle"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	hkW := p.paneW
	if hkW <= 0 {
		hkW = win.W
	}
	if hkW <= 0 || hkW > L.MaxFormW {
		hkW = L.MaxFormW
	}
	hkErrW := max(24, hkW-2*L.PaneX)
	hkCardInnerW := max(20, hkErrW-2*L.CardX-2)

	firstHookBtn := ""
	hookCardsH := 0
	pendingCardH := 0
	var hookNodes []m.Node
	if hooksCount > 0 && hooksErr != "" {
		hookNodes = append(hookNodes, wsKeyNode("ws-hk-err", wsEmptyOrErr(th, false, "", hooksErr, hooksUnimpl, "")))
	}
	hkAllBusy := busy.has("hk:all")
	isIndividualHookScope := func(existing string) bool {
		return existing != "hk:all" && (strings.HasPrefix(existing, "hk:") || strings.HasPrefix(existing, "hkf:"))
	}
	isApproveAllScope := func(existing string) bool {
		return existing == "hk:all"
	}
	if hooksResp != nil && hooksResp.GetPending() > 0 {
		hkAllDisabled := hkAllBusy || busy.hasPrefix("hk:") || busy.hasPrefix("hkf:")
		if !hkAllDisabled && firstHookBtn == "" {
			firstHookBtn = "ws-hk-accall"
		}
		pendingMsg := fmt.Sprintf("%s awaiting approval.", wsPlural(int(hooksResp.GetPending()), "hook", "hooks"))
		pendingTextW := max(12, hkCardInnerW-(len("Approve All")+4)-L.GapInline)
		pendingCardH = 2 + max(1, wsModalWrappedRows(pendingMsg, pendingTextW))
		hookNodes = append(hookNodes, wsKeyNode("ws-hk-pending", cardBoxColored(L, th, th.Warning, true,
			m.HStack(
				m.Text(pendingMsg,
					m.NewStyle().FGColor(th.Warning).Bold().Grow(1).MinW(0)),
				uiBtnLoading("ws-hk-accall", "Approve All", m.ButtonSolid, m.RolePrimary, hkAllDisabled, busy.is("hk:all", "accept"), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Hooks")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLockUnless("hk:all", "accept", isIndividualHookScope)
					if !ok {
						return
					}
					startEpoch := focusEpoch.capture("ws-hk-accall")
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
						resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Accept(ctx, &hooksv1.AcceptRequest{Profile: reqProfile})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", "Hooks", state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("success", "Hooks", cmp.Or(state.CleanText(resp.GetSaid()), "Hooks approved."))
							waitSeq := reloadHooks(profGen, unlock)
							if waitSeq > 0 {
								handedOff = true
								if focusEpoch.canFocus(startEpoch) {
									setPendingFocus(&wsPendingFocus{
										target:        "ws-hooks-scroll",
										waitKey:       "hooks",
										waitSeq:       waitSeq,
										waitBusyScope: "hk:all",
									})
								}
							}
						} else {
							wsMarkMutationRollbackResync(updateHooksRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)))
	}
	hooksOffline := wsOffline(p.app)
	const hooksEmptyDesc = "Lifecycle hooks, approved hook folders, and outbound hook webhooks appear here."
	if hooksCount == 0 {
		if hooksLoading || hooksErr != "" || hooksOffline {
			hookNodes = append(hookNodes, wsKeyNode("ws-hk-empty", wsEmptyOrErr(th, hooksLoading, "Loading hooks…", hooksErr, hooksUnimpl, wsOfflineEmpty(p.app, "No hooks"))))
		} else {
			hookNodes = append(hookNodes, m.VStack(
				m.Text("No hooks", m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.Text(hooksEmptyDesc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-hk-empty"))
		}
	}
	seenHookKey := make(map[string]int, len(hooksResp.GetHooks()))
	for _, item := range hooksResp.GetHooks() {
		hk := item
		ev, cmd := hk.GetEvent(), hk.GetCommand()
		hkHash := fnv.New64a()
		_, _ = hkHash.Write([]byte(ev))
		_, _ = hkHash.Write([]byte{0})
		_, _ = hkHash.Write([]byte(cmd))
		hkBase := fmt.Sprintf("%016x", hkHash.Sum64())
		occ := seenHookKey[hkBase]
		seenHookKey[hkBase] = occ + 1
		hkKey := fmt.Sprintf("%s-%d", hkBase, occ)
		hkScope := fmt.Sprintf("hk:%s\x00%s", ev, cmd)
		hkBusy := busy.has(hkScope)
		hkMutBusy := hkBusy || hkAllBusy
		stLbl, stCol := wsHookApproval(th, hk.GetApproval(), hk.GetState(), hk.GetAllowed())
		allowHook := func(op, originID string) {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Hooks")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless(hkScope, op, isApproveAllScope)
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
				resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Allow(ctx, &hooksv1.AllowRequest{
					Profile: reqProfile, Event: ev, Command: cmd,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", "Hooks", state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					wsNotifyHookChange(p.app, "Hooks", resp)
					waitSeq := reloadHooks(profGen, unlock)
					if waitSeq > 0 {
						handedOff = true
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "ws-hooks-scroll",
								waitKey:       "hooks",
								waitSeq:       waitSeq,
								waitBusyScope: hkScope,
							})
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateHooksRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}
		var hBtns []m.Node
		var hBtnLabels []string
		if hk.GetChanged() {
			reapID := "ws-hk-reap-" + hkKey
			if !hkMutBusy && firstHookBtn == "" {
				firstHookBtn = reapID
			}
			hBtnLabels = append(hBtnLabels, "Re-approve")
			hBtns = append(hBtns, wsKeyNode("hk-reap", uiBtnLoading(reapID, "Re-approve", m.ButtonFlat, m.RolePrimary, hkMutBusy, busy.is(hkScope, "reapprove"), func() { allowHook("reapprove", reapID) })))
		}
		if hk.GetAllowed() {
			revID := "ws-hk-rev-" + hkKey
			if !hkMutBusy && firstHookBtn == "" {
				firstHookBtn = revID
			}
			hBtnLabels = append(hBtnLabels, "Revoke")
			hBtns = append(hBtns, wsKeyNode("hk-rev", uiBtnLoading(revID, "Revoke", m.ButtonFlat, m.RoleWarning, hkMutBusy, busy.is(hkScope, "revoke"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, "Hooks")
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLockUnless(hkScope, "revoke", isApproveAllScope)
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture(revID)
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
					resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Revoke(ctx, &hooksv1.RevokeRequest{
						Profile: reqProfile, Event: ev, Command: cmd,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", "Hooks", state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						wsNotifyHookChange(p.app, "Hooks", resp)
						waitSeq := reloadHooks(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "ws-hooks-scroll",
									waitKey:       "hooks",
									waitSeq:       waitSeq,
									waitBusyScope: hkScope,
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateHooksRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		} else if !hk.GetChanged() {
			alwID := "ws-hk-alw-" + hkKey
			if !hkMutBusy && firstHookBtn == "" {
				firstHookBtn = alwID
			}
			hBtnLabels = append(hBtnLabels, "Allow")
			hBtns = append(hBtns, wsKeyNode("hk-alw", uiBtnLoading(alwID, "Allow", m.ButtonFlat, m.RolePrimary, hkMutBusy, busy.is(hkScope, "allow"), func() { allowHook("allow", alwID) })))
		}
		tstID := "ws-hk-tst-" + hkKey
		if !hkMutBusy && firstHookBtn == "" {
			firstHookBtn = tstID
		}
		hBtnLabels = append(hBtnLabels, "Test")
		hBtns = append(hBtns, wsKeyNode("hk-tst", uiBtnLoading(tstID, "Test", m.ButtonFlat, m.RoleDefault, hkMutBusy, busy.is(hkScope, "test"), func() {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, "Hooks")
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless(hkScope, "test", isApproveAllScope)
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
				resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Test(ctx, &hooksv1.TestRequest{
					Profile: reqProfile, Event: ev, Command: cmd,
				})
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					return
				}
				if err != nil {
					p.app.Notify("error", "Hooks", state.ErrorMessage(err))
					return
				}
				wsNotifyHookTest(p.app, "Hook Test", resp)
			}()
		})))
		hookCardsH += 2 + 1 + 1 + 1 + wsWrapChipRows(hkCardInnerW, hBtnLabels, L.GapInline, L.GapWrapY)
		hookNodes = append(hookNodes, wsKeyed("hk-"+hkKey, cardBox(L, th, true,
			m.HStack(
				m.Text(ev, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLbl, stCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(state.CleanText(cmd), m.NewStyle().FGColor(th.FG).Truncate()),
			wsCardActionRow(L, hBtns...),
		)))
	}
	for _, item := range hooksResp.GetFolders() {
		fd := item
		fName := fd.GetName()
		hkfScope := "hkf:" + fName
		hkfBusy := busy.has(hkfScope)
		hkfMutBusy := hkfBusy || hkAllBusy
		on := !fd.GetOff()
		unreadable := fd.GetApproval() == hooksv1.Approval_APPROVAL_UNREADABLE
		stLbl, stCol := wsHookApproval(th, fd.GetApproval(), fd.GetState(), fd.GetAllowed())
		allowFolder := func(op, originID string) {
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, fName)
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLockUnless(hkfScope, op, isApproveAllScope)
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
				resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).AllowFolder(ctx, &hooksv1.FolderRequest{
					Profile: reqProfile, Name: fName,
				})
				if err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", fName, state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					wsNotifyHookChange(p.app, fName, resp)
					waitSeq := reloadHooks(profGen, unlock)
					if waitSeq > 0 {
						handedOff = true
						if focusEpoch.canFocus(startEpoch) {
							setPendingFocus(&wsPendingFocus{
								target:        "ws-hooks-scroll",
								waitKey:       "hooks",
								waitSeq:       waitSeq,
								waitBusyScope: hkfScope,
							})
						}
					}
				} else {
					wsMarkMutationRollbackResync(updateHooksRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}
		if !unreadable && !hkfMutBusy && firstHookBtn == "" {
			firstHookBtn = "ws-hkf-sw-" + fName
		}
		var fBtns []m.Node
		var fBtnLabels []string
		if !unreadable {
			if fd.GetChanged() {
				fBtnLabels = append(fBtnLabels, "Re-approve")
				fBtns = append(fBtns, wsKeyNode("hkf-reap", uiBtnLoading("ws-hkf-reap-"+fName, "Re-approve", m.ButtonFlat, m.RolePrimary, hkfMutBusy, busy.is(hkfScope, "reapprove"), func() { allowFolder("reapprove", "ws-hkf-reap-"+fName) })))
			} else if !fd.GetAllowed() {
				fBtnLabels = append(fBtnLabels, "Allow")
				fBtns = append(fBtns, wsKeyNode("hkf-alw", uiBtnLoading("ws-hkf-alw-"+fName, "Allow", m.ButtonFlat, m.RolePrimary, hkfMutBusy, busy.is(hkfScope, "allow"), func() { allowFolder("allow", "ws-hkf-alw-"+fName) })))
			}
		}
		if fd.GetAllowed() {
			if !hkfMutBusy && firstHookBtn == "" {
				firstHookBtn = "ws-hkf-rev-" + fName
			}
			fBtnLabels = append(fBtnLabels, "Revoke")
			fBtns = append(fBtns, wsKeyNode("hkf-rev", uiBtnLoading("ws-hkf-rev-"+fName, "Revoke", m.ButtonFlat, m.RoleWarning, hkfMutBusy, busy.is(hkfScope, "revoke"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, fName)
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLockUnless(hkfScope, "revoke", isApproveAllScope)
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-hkf-rev-" + fName)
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
					resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).RevokeFolder(ctx, &hooksv1.FolderRequest{
						Profile: reqProfile, Name: fName,
					})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", fName, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						wsNotifyHookChange(p.app, fName, resp)
						waitSeq := reloadHooks(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "ws-hooks-scroll",
									waitKey:       "hooks",
									waitSeq:       waitSeq,
									waitBusyScope: hkfScope,
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateHooksRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if !unreadable {
			fBtnLabels = append(fBtnLabels, "Test")
			fBtns = append(fBtns, wsKeyNode("hkf-tst", uiBtnLoading("ws-hkf-tst-"+fName, "Test", m.ButtonFlat, m.RoleDefault, hkfMutBusy, busy.is(hkfScope, "test"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, fName)
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLockUnless(hkfScope, "test", isApproveAllScope)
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
					resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).TestFolder(ctx, &hooksv1.TestFolderRequest{
						Profile: reqProfile, Name: fName,
					})
					if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						return
					}
					if err != nil {
						p.app.Notify("error", fName, state.ErrorMessage(err))
						return
					}
					wsNotifyHookTest(p.app, fName, resp)
				}()
			})))
		}
		fLines := []m.Node{
			m.HStack(
				toggleChipBusy("ws-hkf-sw-"+fName, on, false, true, unreadable || hkfMutBusy, !unreadable && busy.is(hkfScope, "switch"), func(next bool) {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, fName)
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLockUnless(hkfScope, "switch", isApproveAllScope)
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
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).SwitchFolder(ctx, &hooksv1.SwitchFolderRequest{
							Profile: reqProfile, Name: fName, On: next,
						})
						if err != nil {
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("error", fName, state.ErrorMessage(err))
							}
							return
						}
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							wsNotifyHookChange(p.app, fName, resp)
							if reloadHooks(profGen, unlock) > 0 {
								handedOff = true
							}
						} else {
							wsMarkMutationRollbackResync(updateHooksRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
						}
					}()
				}),
				m.Text(cmp.Or(state.CleanText(fd.GetTitle()), fName), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLbl, stCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("hkf-hdr"),
			m.Text(cmp.Or(wsShortHomePath(state.CleanText(fd.GetPath())), strings.Join(fd.GetEvents(), ", ")), m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("hkf-path"),
		}
		fCardH := 2 + 1 + 1
		if prob := state.CleanText(fd.GetProblem()); prob != "" {
			fCardH += wsModalWrappedRows(prob, hkCardInnerW)
			fLines = append(fLines, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("hkf-prob"))
		}
		if len(fBtns) > 0 {
			fCardH += 1 + wsWrapChipRows(hkCardInnerW, fBtnLabels, L.GapInline, L.GapWrapY)
			fLines = append(fLines, wsKeyNode("hkf-acts", wsCardActionRow(L, fBtns...)))
		}
		hookCardsH += fCardH
		hookNodes = append(hookNodes, wsKeyed("hkf-"+fName, cardBox(L, th, true, fLines...)))
	}
	for _, item := range hooksResp.GetWebhooks() {
		wh := item
		key := wh.GetKey()
		hkwScope := "hkw:" + key
		hkwBusy := busy.has(hkwScope)
		whCol := wsStateColor(th, wh.GetState())
		if wh.GetPaused() {
			whCol = th.Warning
		} else if wh.GetSigned() && whCol == th.FGSecondary {
			whCol = th.Success
		}
		if !hkwBusy && firstHookBtn == "" {
			firstHookBtn = "ws-hkw-tst-" + key
		}
		whLines := []m.Node{
			m.HStack(
				m.Text(cmp.Or(state.CleanText(wh.GetLabel()), wh.GetUrl()), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, cmp.Or(wsCleanLabel(wh.GetState()), "Active"), whCol),
				uiBtnLoading("ws-hkw-tst-"+key, "Test", m.ButtonFlat, m.RoleDefault, hkwBusy, busy.is(hkwScope, "test"), func() {
					if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						wsNotifyOffline(p.app, "Hook Webhook")
						return
					}
					profGen, mounted := gate.current()
					if !mounted {
						return
					}
					unlock, ok := busy.tryLock(hkwScope, "test")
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
						resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).TestWebhook(ctx, &hooksv1.TestWebhookRequest{
							Profile: reqProfile, Key: key,
						})
						if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							return
						}
						if err != nil {
							p.app.Notify("error", "Hook Webhook", state.ErrorMessage(err))
							return
						}
						said := state.CleanText(resp.GetSaid())
						switch {
						case resp.GetPaused():
							p.app.Notify("warning", "Hook Webhook", cmp.Or(said, "Webhook is paused."))
						case !resp.GetOk():
							msg := said
							if st := resp.GetStatus(); st > 0 {
								msg = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", st, said))
							}
							p.app.Notify("error", "Hook Webhook", cmp.Or(msg, "Webhook test failed."))
						default:
							msg := said
							if st := resp.GetStatus(); st > 0 {
								msg = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", st, said))
							}
							p.app.Notify("success", "Hook Webhook", cmp.Or(msg, "Webhook test succeeded."))
						}
					}()
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(strings.Join(wh.GetEvents(), ", "), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		}
		whCardH := 2 + 1 + 1
		if pausedBy := state.CleanText(wh.GetPausedBy()); pausedBy != "" {
			whCardH += wsModalWrappedRows(pausedBy, hkCardInnerW)
			whLines = append(whLines, m.Text(pausedBy, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
		}
		hookCardsH += whCardH
		hookNodes = append(hookNodes, wsKeyed("hkw-"+key, cardBox(L, th, true, whLines...)))
	}

	hookEst := 2 + max(0, len(hookNodes)-1)*L.GapBlock
	if hooksCount > 0 && hooksErr != "" {
		hookEst += wsModalWrappedRows(hooksErr, hkErrW)
	}
	if hooksResp != nil && hooksResp.GetPending() > 0 {
		hookEst += pendingCardH
	}
	if hooksCount == 0 {
		if !hooksLoading && hooksErr != "" {
			hookEst += wsModalWrappedRows(hooksErr, hkErrW)
		} else if hooksLoading {
			hookEst++
		} else if hooksOffline {
			hookEst += wsModalWrappedRows(wsNotConnectedMsg, hkErrW)
		} else {
			hookEst += 1 + wsModalWrappedRows(hooksEmptyDesc, hkErrW)
		}
	} else {
		hookEst += hookCardsH
	}
	scrolls := wsWillScroll(win.H, 7, hookEst)
	hooksPrimaryFocus := func() string {
		if scrolls {
			return "ws-hooks-scroll"
		}
		if firstHookBtn != "" {
			return firstHookBtn
		}
		return "ws-hooks-ref"
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-hooks-scroll", scrolls, uiModalOpen, hooksPrimaryFocus)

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
			appHandle.SetFocus(hooksPrimaryFocus())
		}
		return nil
	}, p.focusSeq, hooksLoading, hooksResp, hooksErr, scrolls, firstHookBtn, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "hooks" {
			if pf.waitSeq > 0 {
				if hkDone.ok < pf.waitSeq {
					if hkDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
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
		if target == "ws-hooks-scroll" && !scrolls {
			target = hooksPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, hooksLoading, scrolls, firstHookBtn, busy.tick, hkDone.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
			if ev != nil && ev.Target != nil {
				if name, ok := strings.CutPrefix(ev.Target.ID(), "ws-hkf-sw-"); ok {
					setFocusedFolderToggle(name)
				} else {
					setFocusedFolderToggle("")
				}
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
				setFocusedFolderToggle("")
			}
		},
	},
		paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("Hooks", hooksCount)), refreshBtn("ws-hooks-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Hooks")
				return
			}
			reloadHooks(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-hooks-scroll", scrolls), Focusable: scrolls,
			HandleRef: hooksScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, scrolls, 0, hookNodes...))),
	)
})

// =============================================================================
// Extensions: LSP (Language Servers ONLY)
// =============================================================================

var wsLspComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	lspDone, updateLspDone := m.UseUpdater(c, wsLoadDoneSeq{})
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateLspDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	lspResp, updateLspResp := m.UseUpdater(c, (*lspv1.StatusResponse)(nil))
	setLspResp := func(v *lspv1.StatusResponse) {
		updateLspResp(func(*lspv1.StatusResponse) *lspv1.StatusResponse { return v })
	}
	lspLoadingState, updateLspLoading := m.UseUpdater(c, wsBoolState{})
	lspLoading := lspLoadingState.val
	setLspLoading := func(v bool) { wsUpdateBool(updateLspLoading, nil, v) }
	lspErrState, updateLspErr := m.UseUpdater(c, wsErrState{})
	lspErr, lspUnimpl := lspErrState.err, lspErrState.unimpl
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	lspUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	lspIdx, setLspIdx := m.UseState(c, 0)
	selLspID, setSelLspID := m.UseState(c, "")
	lspListFocused, setLspListFocused := m.UseState(c, false)
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	lspRollbackResyncState, updateLspRollbackResync := m.UseUpdater(c, wsBoolState{})
	lspRollbackResync := lspRollbackResyncState.val
	setLspRollbackResync := func(v bool) { wsUpdateBool(updateLspRollbackResync, nil, v) }
	lspListResetGen := useWsListResetGen(c, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			lspUnlocks.clear()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadLsp := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepLsp := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepLsp() {
				lspUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateLspLoading, keepLsp, false)
			wsUpdateBool(updateLspRollbackResync, keepLsp, false)
			if keepLsp() {
				wsUpdateErr(updateLspErr, keepLsp, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "lsp", seq, false)
				updateLspDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepLsp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				lspUnlocks.runUpTo(seq)
				wsUpdateBool(updateLspLoading, keepLsp, false)
				wsUpdateBool(updateLspRollbackResync, func() bool {
					return keepLsp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
				}, true)
			}
			return 0
		}
		for _, fn := range onDone {
			lspUnlocks.add(seq, fn)
		}
		keepLspLoad := func() bool {
			return keepLsp() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		wsUpdateBool(updateLspLoading, keepLsp, true)
		if keepLspLoad() {
			wsUpdateErr(updateLspErr, keepLspLoad, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			switchAborted := false
			defer func() {
				abortedForSwitch := switchAborted || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
				if abortedForSwitch {
					if keepLsp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						lspUnlocks.runUpTo(seq)
						wsUpdateBool(updateLspLoading, keepLsp, false)
						wsUpdateBool(updateLspRollbackResync, func() bool {
							return keepLsp() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq)
						}, true)
					}
					return
				}
				if keepLsp() {
					lspUnlocks.runUpTo(seq)
					wsUpdateBool(updateLspLoading, keepLsp, false)
					if loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateLspDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepLspLoad() {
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
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "lsp", seq, false)
						updateLspDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepLspLoad() {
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
			if !keepLsp() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			lr, err := lspv1connect.NewLspServiceClient(cli.Conn()).Status(ctx, &lspv1.StatusRequest{Profile: reqProfile})
			if !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if !keepLsp() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateLspErr, keepLspLoad, msg, unimpl)
				updateLspRollbackResync(func(cur wsBoolState) wsBoolState {
					if !keepLsp() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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
			updateLspResp(func(cur *lspv1.StatusResponse) *lspv1.StatusResponse {
				if !keepLspLoad() {
					return cur
				}
				return lr
			})
			wsUpdateErr(updateLspErr, keepLspLoad, "", false)
			updateLspRollbackResync(func(cur wsBoolState) wsBoolState {
				if !keepLsp() || !wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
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

	lspScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			lspUnlocks.clear()
			seqRef.Current.Add(1)
			setLspResp(nil)
			wsUpdateErr(updateLspErr, nil, "", false)
			setLspLoading(false)
			setLspIdx(0)
			setSelLspID("")
			setLspListFocused(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		setLspRollbackResync(false)
		reloadLsp(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if lspScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !lspRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		lspUnloaded := seqRef.Current.Load() == 0 || doneSeqRef.Current.Load() < seqRef.Current.Load()
		if lspRollbackResync || (rollbackChanged && (lspUnloaded || lspLoading)) {
			setLspRollbackResync(false)
			reloadLsp(0)
		}
		return nil
	}, rollbackSeq, lspRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	lspCount := len(lspResp.GetServers())
	installedLspCount := 0
	for _, sv := range lspResp.GetServers() {
		if wsLspServerInstalled(sv) {
			installedLspCount++
		}
	}

	shortH := win.H > 0 && win.H <= 32
	lspBarPadY := 1
	if shortH {
		lspBarPadY = 0
	}

	subCtx := "lsp:none"
	var lspPaneItems []m.Node
	if lspResp == nil {
		lspPaneItems = append(lspPaneItems, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX),
		}, wsEmptyOrErr(th, lspLoading, "Loading language servers…", lspErr, lspUnimpl, wsOfflineEmpty(p.app, "No language servers"))).Key("ws-lsp-empty"))
	} else {
		clients := lspResp.GetClients()
		disabledSet := make(map[string]bool, len(lspResp.GetDisabled()))
		for _, d := range lspResp.GetDisabled() {
			disabledSet[d] = true
		}
		var lspTopBtns []m.Node
		if len(clients) > 0 {
			lspStopBusy := busy.has("lsp:stop")
			lspTopBtns = append(lspTopBtns, wsKeyNode("lsp-stop", uiBtnLoading("ws-lsp-stop", "Stop All", m.ButtonFlat, m.RoleDanger, lspStopBusy, busy.is("lsp:stop", "stop"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, "LSP")
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock("lsp:stop", "stop")
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-lsp-stop")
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
					resp, err := lspv1connect.NewLspServiceClient(cli.Conn()).Stop(ctx, &lspv1.StopRequest{Profile: reqProfile})
					if err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", "LSP", state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", "LSP", fmt.Sprintf("Stopped %s.", wsPlural(int(resp.GetStopped()), "server", "servers")))
						waitSeq := reloadLsp(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "ws-lsp-list",
									waitKey:       "lsp",
									waitSeq:       waitSeq,
									waitBusyScope: "lsp:stop",
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateLspRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if len(lspResp.GetUntrustedSkipped()) > 0 {
			lspTrustBusy := busy.has("lsp:trust")
			lspTopBtns = append(lspTopBtns, wsKeyNode("lsp-trust", uiBtnLoading("ws-lsp-trust", "Trust Skipped", m.ButtonFlat, m.RolePrimary, lspTrustBusy, busy.is("lsp:trust", "trust"), func() {
				if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					wsNotifyOffline(p.app, "LSP")
					return
				}
				profGen, mounted := gate.current()
				if !mounted {
					return
				}
				unlock, ok := busy.tryLock("lsp:trust", "trust")
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-lsp-trust")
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
					if _, err := lspv1connect.NewLspServiceClient(cli.Conn()).Trust(ctx, &lspv1.TrustRequest{Profile: reqProfile}); err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", "LSP", state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", "LSP", "Trusted skipped folders.")
						waitSeq := reloadLsp(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "ws-lsp-list",
									waitKey:       "lsp",
									waitSeq:       waitSeq,
									waitBusyScope: "lsp:trust",
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateLspRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		chkLbl := "Checking off"
		chkCol := th.FGSecondary
		chkGlyph := "◦"
		chkGlyphSt := m.NewStyle().FGColor(chkCol).NoWrapText()
		if lspResp.GetChecking() {
			chkLbl = "Checking on"
			chkCol = th.Success
			chkGlyph = "●"
			chkGlyphSt = m.NewStyle().FGColor(chkCol).Bold().NoWrapText()
		}
		lspCountsText := fmt.Sprintf("%d installed · %s running", installedLspCount, wsPlural(len(clients), "client", "clients"))
		stackLspTopBtns := effW > 0 && effW < 84 && len(lspTopBtns) > 0
		chkDotCell := m.Box(m.Props{
			Style: m.NewStyle().W(wsToggleColW).H(1).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyCenter),
		}, m.Text(chkGlyph, chkGlyphSt))
		statusBarParts := []m.Node{
			chkDotCell,
			m.Text(chkLbl, m.NewStyle().FGColor(th.FG).NoWrapText().Fixed()),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(lspCountsText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
		}
		if len(lspTopBtns) > 0 && !stackLspTopBtns {
			statusBarParts = append(statusBarParts, m.HStack(lspTopBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed()))
		}
		if stackLspTopBtns {
			lspPaneItems = append(lspPaneItems, m.VStack(
				m.HStack(statusBarParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				wrapActionRow(L, lspTopBtns...),
			).Gap(0).Style(
				m.NewStyle().WPct(100).Fixed().PadTRBL(lspBarPadY, L.PaneX, lspBarPadY, L.PaneX),
			).Key("ws-lsp-status"))
		} else {
			lspPaneItems = append(lspPaneItems, m.HStack(statusBarParts...).Gap(L.GapInline).Style(
				m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(lspBarPadY, L.PaneX, lspBarPadY, L.PaneX),
			).Key("ws-lsp-status"))
		}
		if lspErr != "" {
			lspPaneItems = append(lspPaneItems, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, lspBarPadY, L.PaneX),
			}, wsEmptyOrErr(th, false, "", lspErr, lspUnimpl, "")).Key("ws-lsp-err"))
		}

		if len(clients) > 0 {
			clientRows := []m.Node{microLabel(th, fmt.Sprintf("Active clients (%d)", len(clients)))}
			for i, cl := range clients {
				cCol := wsStateColor(th, cl.GetState())
				if cl.GetState() == "" && cl.GetRunning() {
					cCol = th.Success
				}
				cGlyph := "●"
				if cCol == th.FGSecondary {
					cGlyph = "◦"
				}
				clientRows = append(clientRows, m.HStack(
					statusDot(th, cGlyph, cl.GetServer(), cCol, th.FGHighlight, m.Color{}),
					m.Text(wsShortHomePath(state.CleanText(cl.GetRoot())), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					statusTag(th, cmp.Or(wsCleanLabel(cl.GetState()), "Active"), cCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("lspc-%d-%s", i, cl.GetServer())))
			}
			lspPaneItems = append(lspPaneItems, m.VStack(clientRows...).Gap(0).Style(
				m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, lspBarPadY, L.PaneX),
			).Key("ws-lsp-clients"))
		}

		sortedServers := slices.Clone(lspResp.GetServers())
		lspServerRank := func(sv *lspv1.Server) int {
			sid := sv.GetId()
			standsInFor := sv.GetStandsInFor()
			blocked := !disabledSet[sid] && standsInFor != "" && disabledSet[standsInFor]
			stLow := strings.ToLower(strings.TrimSpace(sv.GetState()))
			switch {
			case wsLspServerUninstalled(stLow):
				return 4
			case blocked || disabledSet[sid] || stLow == "off":
				return 3
			case len(sv.GetRunning()) > 0 || stLow == "running":
				return 0
			case stLow == "installed":
				return 1
			case stLow == "failed":
				return 2
			default:
				return 3
			}
		}
		slices.SortFunc(sortedServers, func(a, b *lspv1.Server) int {
			if ra, rb := lspServerRank(a), lspServerRank(b); ra != rb {
				return cmp.Compare(ra, rb)
			}
			return strings.Compare(strings.ToLower(a.GetId()), strings.ToLower(b.GetId()))
		})

		toggleLspServer := func(sv *lspv1.Server) {
			if sv == nil {
				return
			}
			if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
				return
			}
			sid := sv.GetId()
			setSelLspID(sid)
			standsInFor := sv.GetStandsInFor()
			blockedByPrimary := !disabledSet[sid] && standsInFor != "" && disabledSet[standsInFor]
			if blockedByPrimary {
				p.app.Notify("info", sid, "Enable "+standsInFor+" first to toggle "+sid+".")
				return
			}
			if wsLspServerUninstalled(sv.GetState()) {
				p.app.Notify("info", sid, sid+" is not installed on this machine.")
				return
			}
			lspScope := "lsp:" + sid
			cli := p.app.Client()
			if cli == nil {
				wsNotifyOffline(p.app, sid)
				return
			}
			profGen, mounted := gate.current()
			if !mounted {
				return
			}
			unlock, ok := busy.tryLock(lspScope, "turn")
			if !ok {
				return
			}
			reqProfile := p.profile
			reqSwitchSeq := profileSwitchSeq
			enabled := !disabledSet[sid] && !strings.EqualFold(sv.GetState(), "off")
			next := !enabled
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
				if _, err := lspv1connect.NewLspServiceClient(cli.Conn()).Turn(ctx, &lspv1.TurnRequest{
					Profile: reqProfile, Server: sid, On: next,
				}); err != nil {
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("error", sid, state.ErrorMessage(err))
					}
					return
				}
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if reloadLsp(profGen, unlock) > 0 {
						handedOff = true
					}
				} else {
					wsMarkMutationRollbackResync(updateLspRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
			}()
		}

		curLspIdx := lspIdx
		if selLspID != "" {
			for idx, sv := range sortedServers {
				if sv.GetId() == selLspID {
					curLspIdx = idx
					break
				}
			}
		}
		if len(sortedServers) == 0 {
			curLspIdx = 0
		} else if curLspIdx >= len(sortedServers) {
			curLspIdx = len(sortedServers) - 1
		} else if curLspIdx < 0 {
			curLspIdx = 0
		}
		if len(sortedServers) > 0 && curLspIdx < len(sortedServers) {
			curSv := sortedServers[curLspIdx]
			curSid := curSv.GetId()
			curBlocked := !disabledSet[curSid] && curSv.GetStandsInFor() != "" && disabledSet[curSv.GetStandsInFor()]
			if !curBlocked && !wsLspServerUninstalled(curSv.GetState()) && lspListFocused {
				subCtx = "lsp:toggle"
			}
		}

		maxLspIDLen := L.StatusLabelW
		for _, sv := range sortedServers {
			if n := len([]rune(sv.GetId())); n > maxLspIDLen {
				maxLspIDLen = n
			}
		}
		lspNameColW := min(wsLspNameMaxW, max(L.StatusLabelW, maxLspIDLen))
		if effW > 0 && effW < 92 {
			lspNameColW = min(wsLspNameMedW, max(L.StatusLabelW, maxLspIDLen))
		}

		lspPaneItems = append(lspPaneItems, m.Divider().Key("ws-lsp-div"))
		if len(sortedServers) == 0 {
			lspPaneItems = append(lspPaneItems, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX),
			}, m.Text("No language servers", m.NewStyle().FGColor(th.FGSecondary))).Key("ws-lsp-empty"))
		} else {
			lspListChrome := 6 + 1 + 2*lspBarPadY + 4
			if stackLspTopBtns {
				lspListChrome++
			}
			if len(clients) > 0 {
				lspListChrome += 1 + len(clients) + lspBarPadY
			}
			if lspErr != "" {
				lspW := effW
				if lspW <= 0 || lspW > L.MaxFormW {
					lspW = L.MaxFormW
				}
				lspListChrome += wsModalWrappedRows(lspErr, max(16, lspW-2*L.PaneX)) + lspBarPadY
			}
			lspListScrolls := (win.H == 0 && len(sortedServers) > 12) || (win.H > 0 && len(sortedServers) > max(1, win.H-lspListChrome))
			lspRightPad := max(0, L.PaneX-1)
			lspHdrRightPad := L.PaneX
			if lspListScrolls {
				lspRightPad = L.ScrollGap
				lspHdrRightPad = L.ScrollGap + 2
			}
			lspTogLeadW := wsToggleColW + L.GapInline
			lspColHdr := m.HStack(
				m.Text("Server", m.NewStyle().W(lspNameColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text("Extensions", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text("Status", m.NewStyle().W(wsLspStatusColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, lspHdrRightPad, 0, L.PaneX+lspTogLeadW)).Key("ws-lsp-col-hdr")
			lspPaneItems = append(lspPaneItems, lspColHdr, m.Divider().Key("ws-lsp-col-hdr-div"))
			lspList := m.VirtualList(m.VirtualListProps[*lspv1.Server]{
				ID:         "ws-lsp-list",
				Items:      sortedServers,
				Selected:   &curLspIdx,
				ItemHeight: 1,
				ItemKey:    func(sv *lspv1.Server) string { return sv.GetId() },
				Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				OnSelect: func(i int, sv *lspv1.Server) {
					setLspIdx(i)
					if sv != nil {
						setSelLspID(sv.GetId())
					}
				},
				OnActivate: func(_ int, sv *lspv1.Server) { toggleLspServer(sv) },
				RenderItem: func(sv *lspv1.Server, idx int, selected, focused bool) m.Node {
					sid := sv.GetId()
					standsInFor := sv.GetStandsInFor()
					blockedByPrimary := !disabledSet[sid] && standsInFor != "" && disabledSet[standsInFor]
					isUninstalled := wsLspServerUninstalled(sv.GetState())
					enabled := !disabledSet[sid] && !blockedByPrimary && !strings.EqualFold(sv.GetState(), "off")
					checked := enabled && !isUninstalled
					stLbl := cmp.Or(wsCleanLabel(sv.GetState()), "Idle")
					stCol := wsStateColor(th, stLbl)
					if blockedByPrimary {
						stLbl = "Blocked"
						stCol = th.FGSecondary
					} else if isUninstalled {
						stLbl = "Not installed"
						stCol = th.FGSecondary
					} else if disabledSet[sid] || strings.EqualFold(sv.GetState(), "off") {
						stLbl = "Off"
						stCol = th.FGSecondary
					} else if len(sv.GetRunning()) > 0 {
						stLbl = "Running"
						stCol = wsStateColor(th, stLbl)
					}
					nameSt := m.NewStyle().W(lspNameColW).Fixed().FGColor(th.FGHighlight).Bold().NoWrapText().Truncate()
					extSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()
					statusSt := m.NewStyle().FGColor(stCol).W(wsLspStatusColW).Fixed().NoWrapText().Truncate()
					if isUninstalled {
						nameSt = nameSt.FGColor(th.FG)
					} else {
						statusSt = statusSt.Bold()
					}
					if selected {
						if focused {
							nameSt = nameSt.FGColor(th.FGHighlightStrong).Bold()
							extSt = extSt.FGColor(th.FG)
							if stCol == th.FGSecondary {
								statusSt = statusSt.FGColor(th.FGHighlight)
							} else {
								statusSt = statusSt.FGColor(m.Mix(stCol, th.FGHighlightStrong, 0.55))
							}
						} else {
							nameSt = nameSt.FGColor(th.FGHighlight).Bold()
							extSt = extSt.FGColor(th.FGSecondaryHover)
							if stCol == th.FGSecondary {
								statusSt = statusSt.FGColor(th.FGSecondaryHover)
							} else {
								statusSt = statusSt.FGColor(selectedAccentFG(th, stCol, true))
							}
						}
					}
					lspScope := "lsp:" + sid
					extList := strings.Join(sv.GetExtensions(), " ")
					togDisabled := blockedByPrimary || isUninstalled || busy.has(lspScope)
					return listRowFocus(L, th, selected, focused, lspRightPad, m.HStack(
						toggleChipRow("ws-lsp-tog-"+sid, checked, selected, focused, togDisabled, func(_ bool) {
							setLspIdx(idx)
							setSelLspID(sid)
							toggleLspServer(sv)
						}),
						m.Text(sid, nameSt),
						m.Text(cmp.Or(extList, state.CleanText(sv.GetDescription())), extSt),
						m.Text(stLbl, statusSt),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
				},
			}).Key(fmt.Sprintf("ws-lsp-vl-%d", lspListResetGen))
			lspPaneItems = append(lspPaneItems, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, 1, 0),
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Key == m.KeySpace && ev.Mod == m.ModNone && len(sortedServers) > 0 {
						ev.StopPropagation()
						ev.PreventDefault()
						toggleLspServer(sortedServers[curLspIdx])
					}
				},
			}, lspList).Key("ws-lsp-list"))
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if lspLoading || (p.app.Client() != nil && lspResp == nil && lspErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			if lspCount > 0 {
				appHandle.SetFocus("ws-lsp-list")
			} else {
				appHandle.SetFocus("ws-lsp-ref")
			}
		}
		return nil
	}, p.focusSeq, lspLoading, lspResp, lspErr, lspCount, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "lsp" {
			if pf.waitSeq > 0 {
				if lspDone.ok < pf.waitSeq {
					if lspDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if lspLoading {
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
		if target == "ws-lsp-list" && lspCount == 0 {
			target = "ws-lsp-ref"
		}
		appHandle.SetFocus(target)
		return nil
	}, lspLoading, lspCount, busy.tick, lspDone.tick, uiModalOpen)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			wsHandleFocusCapture(focusEpoch, pendingActionFocusRef.Current, ev)
			if ev != nil && ev.RelatedTarget != nil && focusSeqWaitingRef.Current != 0 {
				lastFocusSeqRef.Current = focusSeqWaitingRef.Current
				focusSeqWaitingRef.Current = 0
			}
			if ev != nil && ev.Target != nil {
				setLspListFocused(ev.Target.ID() == "ws-lsp-list")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || ev.RelatedTarget == nil || ev.RelatedTarget.ID() != "ws-lsp-list" {
				setLspListFocused(false)
			}
		},
	},
		paneHeader(L, th, wsPaneTitle(th, wsMicroCountLabel("LSP", lspCount)), refreshBtn("ws-lsp-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "LSP")
				return
			}
			reloadLsp(0)
		})),
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
		}, lspPaneItems...),
	)
})

func wsNotifyHookChange(app *state.App, title string, resp *hooksv1.ChangeResponse) {
	if resp == nil {
		return
	}
	said := state.CleanText(resp.GetSaid())
	if resp.GetRuns() || resp.GetUnsaved() {
		fallback := "Hook setting updated with warnings."
		if resp.GetRuns() {
			fallback = "Hook still runs because automatic approval is enabled."
		} else if resp.GetUnsaved() {
			fallback = "Approval applies only until restart because the allowlist could not be saved."
		}
		app.Notify("warning", title, cmp.Or(said, fallback))
	} else if said != "" {
		app.Notify("success", title, said)
	}
}

func wsNotifyHookTest(app *state.App, title string, resp *hooksv1.TestResponse) {
	runs := resp.GetRuns()
	if len(runs) == 0 {
		app.Notify("warning", title, "No hooks ran.")
		return
	}
	var ran, skipped, failed int
	var firstFail, firstSkip string
	for _, t := range runs {
		if sk := state.CleanText(t.GetSkipped()); sk != "" {
			skipped++
			if firstSkip == "" {
				firstSkip = sk
			}
			continue
		}
		ran++
		r := t.GetRun()
		if r == nil {
			continue
		}
		switch {
		case r.GetError() != "":
			failed++
			if firstFail == "" {
				firstFail = state.CleanText(r.GetError())
			}
		case r.GetTimedOut():
			failed++
			if firstFail == "" {
				firstFail = "Hook timed out."
			}
		case r.GetExited() && r.GetExitCode() != 0:
			failed++
			if firstFail == "" {
				msg := fmt.Sprintf("Exited with code %d", r.GetExitCode())
				if se := wsOneLineSummary(r.GetStderr()); se != "" {
					msg += ": " + se
				}
				firstFail = msg
			}
		}
	}
	switch {
	case failed > 0:
		msg := fmt.Sprintf("%d/%d failed: %s", failed, ran, firstFail)
		if ran == 1 {
			msg = firstFail
		}
		app.Notify("error", title, msg)
	case ran == 0 && skipped > 0:
		app.Notify("warning", title, "Skipped: "+firstSkip)
	case skipped > 0:
		app.Notify("warning", title, fmt.Sprintf("Ran %s (%d skipped: %s).", wsPlural(ran, "hook", "hooks"), skipped, firstSkip))
	default:
		app.Notify("success", title, fmt.Sprintf("Ran %s successfully.", wsPlural(ran, "hook", "hooks")))
	}
}

func wsHookApproval(th m.Theme, ap hooksv1.Approval, fallbackState string, allowed bool) (string, m.Color) {
	switch ap {
	case hooksv1.Approval_APPROVAL_ALLOWED:
		return "Allowed", th.Success
	case hooksv1.Approval_APPROVAL_AUTOMATIC:
		return "Auto", th.Success
	case hooksv1.Approval_APPROVAL_NOT_ALLOWED:
		return "Pending", th.Warning
	case hooksv1.Approval_APPROVAL_CHANGED:
		return "Changed", th.Warning
	case hooksv1.Approval_APPROVAL_OFF:
		return "Off", th.FGSecondary
	case hooksv1.Approval_APPROVAL_UNREADABLE:
		return "Unreadable", th.Error
	default:
		lbl := wsCleanLabel(fallbackState)
		if lbl == "" {
			if allowed {
				return "Allowed", th.Success
			}
			return "Pending", th.Warning
		}
		return lbl, wsStateColor(th, lbl)
	}
}

func wsExtStanding(th m.Theme, ex *extensionsv1.Extension) (string, m.Color) {
	lbl := state.CleanText(ex.GetStandingLabel())
	switch ex.GetSeverity() {
	case extensionsv1.Severity_SEVERITY_FINE:
		return cmp.Or(lbl, "Running"), th.Success
	case extensionsv1.Severity_SEVERITY_HEED:
		return cmp.Or(lbl, "Needs setup"), th.Warning
	case extensionsv1.Severity_SEVERITY_BROKEN:
		return cmp.Or(lbl, "Broken"), th.Error
	default:
		if ex.GetOn() {
			return cmp.Or(lbl, "On"), th.Success
		}
		return cmp.Or(lbl, "Off"), th.FGSecondary
	}
}
