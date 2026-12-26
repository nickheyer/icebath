package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	accessv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/access/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/access/v1/accessv1connect"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

func wsGatewayState(th m.Theme, st gatewayv1.State) (string, m.Color) {
	switch st {
	case gatewayv1.State_STATE_CONNECTED:
		return "connected", th.Success
	case gatewayv1.State_STATE_CONNECTING:
		return "connecting", th.Warning
	case gatewayv1.State_STATE_FAILED:
		return "failed", th.Error
	case gatewayv1.State_STATE_INCOMPLETE:
		return "incomplete", th.Warning
	case gatewayv1.State_STATE_ELSEWHERE:
		return "elsewhere", th.Primary
	default:
		return "off", th.FGSecondary
	}
}

type wsAppChatsState struct {
	app    string
	chats  []*gatewayv1.Chat
	loaded bool
	err    string
	unimpl bool
}

type wsFixState struct {
	seq      uint64
	app      string
	progress string
}

// =============================================================================
// Channels: Chat Apps
// =============================================================================

var wsChatAppsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	gwDone, updateGwDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingConfirmFocusRef := m.UseRef(c, &wsAtomicString{})
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateGwDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	gwResp, updateGwResp := m.UseUpdater(c, (*gatewayv1.ListResponse)(nil))
	setGwResp := func(v *gatewayv1.ListResponse) {
		updateGwResp(func(*gatewayv1.ListResponse) *gatewayv1.ListResponse { return v })
	}
	appsResp, updateAppsResp := m.UseUpdater(c, (*setupv1.ChatAppsResponse)(nil))
	setAppsResp := func(v *setupv1.ChatAppsResponse) {
		updateAppsResp(func(*setupv1.ChatAppsResponse) *setupv1.ChatAppsResponse { return v })
	}
	gwLoadingState, updateGwLoading := m.UseUpdater(c, wsBoolState{})
	gwLoading := gwLoadingState.val
	setGwLoading := func(v bool) { wsUpdateBool(updateGwLoading, nil, v) }
	gwErrState, updateGwErr := m.UseUpdater(c, wsErrState{})
	gwErr, gwUnimpl := gwErrState.err, gwErrState.unimpl
	gwSeqRef := m.UseRef(c, &atomic.Uint64{})
	gwDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	gwUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	gwRollbackResyncState, updateGwRollbackResync := m.UseUpdater(c, wsBoolState{})
	gwRollbackResync := gwRollbackResyncState.val
	chatsRollbackResyncState, updateChatsRollbackResync := m.UseUpdater(c, wsBoolState{})
	chatsRollbackResync := chatsRollbackResyncState.val
	appFilter, setAppFilter := m.UseState(c, "")
	gwFilterFocused, setGwFilterFocused := m.UseState(c, false)
	onFormOpenRef := m.UseRef(c, p.onFormOpen)
	onFormOpenRef.Current = p.onFormOpen
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	inactiveAppIdx, setInactiveAppIdx := m.UseState(c, 0)
	selAppState, updateSelApp := m.UseUpdater(c, wsStrState{})
	selApp := selAppState.val
	setSelApp := func(v string) { wsUpdateStr(updateSelApp, nil, v) }
	selAppRef := m.UseRef(c, &wsAtomicString{})
	chatsSelMu := m.UseRef(c, &sync.Mutex{}).Current
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	gwScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, gwScrollRef, appFilter, p.profile, profileSwitchSeq)
	gwListResetGen := useWsListResetGen(c, p.profile, profileSwitchSeq, appFilter)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current
	appChats, updateAppChats := m.UseUpdater(c, wsAppChatsState{})
	setAppChats := func(v wsAppChatsState) { updateAppChats(func(wsAppChatsState) wsAppChatsState { return v }) }
	chatsLoadingState, updateChatsLoading := m.UseUpdater(c, wsBoolState{})
	chatsLoading := chatsLoadingState.val
	setChatsLoading := func(v bool) { wsUpdateBool(updateChatsLoading, nil, v) }
	chatsSeqRef := m.UseRef(c, &atomic.Uint64{})
	chatsUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	confirmFixApp, setConfirmFixApp := m.UseState(c, "")
	fixState, updateFixState := m.UseUpdater(c, wsFixState{})
	fixingApp, fixProgress := fixState.app, fixState.progress
	fixSeqRef := m.UseRef(c, &atomic.Uint64{})
	fixCancelRef := m.UseRef(c, &atomic.Pointer[context.CancelFunc]{})
	gwDefaultTargetRef := m.UseRef(c, &wsAtomicString{})

	cancelFixApp := func() {
		fixSeqRef.Current.Add(1)
		if cp := fixCancelRef.Current.Swap(nil); cp != nil && *cp != nil {
			(*cp)()
		}
	}

	gwApps := gwResp.GetApps()
	aq := strings.ToLower(strings.TrimSpace(appFilter))
	activeConfirmFixApp := false
	if confirmFixApp != "" && fixingApp != confirmFixApp {
		for _, ap := range gwApps {
			if ap.GetName() != confirmFixApp {
				continue
			}
			if aq != "" {
				title := cmp.Or(state.CleanText(ap.GetTitle()), ap.GetName())
				stLbl, _ := wsGatewayState(th, ap.GetState())
				hay := strings.ToLower(title + " " + ap.GetName() + " " + ap.GetAccount() + " " + ap.GetNote() + " " + ap.GetAbout() + " " + stLbl)
				if !strings.Contains(hay, aq) {
					break
				}
			}
			if slices.Contains(ap.GetActions(), gatewayv1.AppAction_APP_ACTION_FIX) {
				activeConfirmFixApp = true
			}
			break
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		if confirmFixApp != "" && !activeConfirmFixApp {
			if !anyUIModalOpen() && focusEpoch.inPane() && pendingConfirmFocusRef.Current.Load() == "" {
				pendingConfirmFocusRef.Current.Store("__gw_scroll__")
			}
			setConfirmFixApp("")
		}
		return nil
	}, gwResp, appFilter, confirmFixApp, fixingApp, activeConfirmFixApp, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if p.onFormOpen != nil {
			p.onFormOpen(activeConfirmFixApp)
		}
		return nil
	}, activeConfirmFixApp)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && activeConfirmFixApp {
			ev.StopPropagation()
			ev.PreventDefault()
			if focusEpoch.inPane() {
				pendingConfirmFocusRef.Current.Store("ws-gw-fix-" + confirmFixApp)
			}
			setConfirmFixApp("")
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			if appHandle.SetFocus != nil {
				pendingActionFocusRef.Current.Store(nil)
				ev.StopPropagation()
				ev.PreventDefault()
				appHandle.SetFocus("ws-gw-filter")
			}
		}
	})

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			gwUnlocks.clear()
			chatsUnlocks.clear()
			cancelFixApp()
			gwSeqRef.Current.Add(1)
			chatsSelMu.Lock()
			selAppRef.Current.Store("")
			chatsSeqRef.Current.Add(1)
			chatsSelMu.Unlock()
			if onFormOpenRef.Current != nil {
				onFormOpenRef.Current(false)
			}
		}
	}, m.OnMount)

	loadChatsWithSeq := func(appName string, profGen, seq uint64, onDone ...func()) uint64 {
		cli := p.app.Client()
		if cli == nil || appName == "" {
			if chatsSeqRef.Current.Load() == seq && gate.valid(profGen) {
				chatsUnlocks.runUpTo(seq)
			}
			updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
				if chatsSeqRef.Current.Load() != seq || !gate.valid(profGen) || (appName != "" && selAppRef.Current.Load() != appName) {
					return cur
				}
				if appName == "" || cur.app != appName {
					return wsAppChatsState{app: appName}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
			keepClear := func() bool {
				return chatsSeqRef.Current.Load() == seq && gate.valid(profGen) && (appName == "" || selAppRef.Current.Load() == appName)
			}
			wsUpdateBool(updateChatsLoading, keepClear, false)
			wsUpdateBool(updateChatsRollbackResync, keepClear, false)
			return 0
		}
		if !gate.valid(profGen) || selAppRef.Current.Load() != appName {
			if chatsSeqRef.Current.Load() == seq && gate.valid(profGen) {
				chatsUnlocks.runUpTo(seq)
			}
			return 0
		}
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		keepChats := func() bool {
			return chatsSeqRef.Current.Load() == seq && gate.valid(profGen) && selAppRef.Current.Load() == appName
		}
		startRollbackSeq, tokOK := wsLoadProfileToken(p.app, reqProfile, reqSwitchSeq)
		if !tokOK {
			if keepChats() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				chatsUnlocks.runUpTo(seq)
				updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
					if !keepChats() || cur.app == appName {
						return cur
					}
					return wsAppChatsState{app: appName}
				})
				wsUpdateBool(updateChatsLoading, keepChats, false)
				wsUpdateBool(updateChatsRollbackResync, keepChats, true)
			}
			return 0
		}
		keepChatsStable := func() bool {
			return keepChats() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			chatsUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateChatsLoading, keepChats, true)
		if keepChats() {
			updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
				if !keepChatsStable() {
					return cur
				}
				if cur.app != appName {
					return wsAppChatsState{app: appName}
				}
				cur.err = ""
				cur.unimpl = false
				return cur
			})
		}
		go func() {
			loadDone := false
			defer func() {
				if chatsSeqRef.Current.Load() == seq && gate.valid(profGen) {
					if wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						chatsUnlocks.runUpTo(seq)
						wsUpdateBool(updateChatsLoading, keepChats, false)
					}
					wsSetRollbackResync(updateChatsRollbackResync, keepChats, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, loadDone)
				}
			}()
			if !keepChatsStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Chats(ctx, &gatewayv1.ChatsRequest{
				Profile: reqProfile, App: appName,
			})
			if !keepChatsStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
					if !keepChatsStable() {
						return cur
					}
					var prevChats []*gatewayv1.Chat
					prevLoaded := false
					if cur.app == appName {
						prevChats = cur.chats
						prevLoaded = cur.loaded
					}
					return wsAppChatsState{app: appName, chats: prevChats, loaded: prevLoaded, err: msg, unimpl: unimpl}
				})
				loadDone = true
				return
			}
			var nextChats []*gatewayv1.Chat
			if resp != nil {
				nextChats = resp.GetChats()
			}
			updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
				if !keepChatsStable() {
					return cur
				}
				return wsAppChatsState{app: appName, chats: nextChats, loaded: true}
			})
			loadDone = true
		}()
		return seq
	}

	loadChats := func(appName string, expectedGen uint64, onDone ...func()) uint64 {
		chatsSelMu.Lock()
		if appName != "" && selAppRef.Current.Load() != appName {
			chatsSelMu.Unlock()
			return 0
		}
		profGen, seq, ok := gate.begin(expectedGen, chatsSeqRef.Current)
		chatsSelMu.Unlock()
		if !ok {
			return 0
		}
		return loadChatsWithSeq(appName, profGen, seq, onDone...)
	}

	reloadGateways := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, gwSeqRef.Current)
		if !ok {
			return 0
		}
		keepGw := func() bool {
			return gwSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepGw() {
				gwUnlocks.runUpTo(seq)
			}
			chatsSelMu.Lock()
			var cSeq uint64
			bumpedChats := false
			if keepGw() {
				cSeq = chatsSeqRef.Current.Add(1)
				bumpedChats = true
			}
			chatsSelMu.Unlock()
			wsUpdateBool(updateGwLoading, keepGw, false)
			wsUpdateBool(updateGwRollbackResync, keepGw, false)
			if bumpedChats {
				if chatsSeqRef.Current.Load() == cSeq && gate.valid(profGen) {
					chatsUnlocks.runUpTo(cSeq)
				}
				keepBumpedChats := func() bool {
					return chatsSeqRef.Current.Load() == cSeq && gate.valid(profGen)
				}
				wsUpdateBool(updateChatsLoading, keepBumpedChats, false)
				wsUpdateBool(updateChatsRollbackResync, keepBumpedChats, false)
				updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
					if chatsSeqRef.Current.Load() != cSeq || !gate.valid(profGen) {
						return cur
					}
					cur.err = ""
					cur.unimpl = false
					return cur
				})
			}
			if keepGw() {
				wsUpdateErr(updateGwErr, keepGw, "", false)
				wsStoreMaxU64(gwDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "gw", seq, false)
				updateGwDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepGw() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				gwUnlocks.runUpTo(seq)
				wsUpdateBool(updateGwLoading, keepGw, false)
				wsUpdateBool(updateGwRollbackResync, keepGw, true)
			}
			return 0
		}
		keepGwStable := func() bool {
			return keepGw() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			gwUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateGwLoading, keepGw, true)
		if keepGw() {
			wsUpdateErr(updateGwErr, keepGwStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepGw() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						gwUnlocks.runUpTo(seq)
						wsUpdateBool(updateGwLoading, keepGw, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(gwDoneSeqRef.Current, seq)
						updateGwDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepGwStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(gwDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "gw", seq, false)
						updateGwDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepGwStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateGwRollbackResync, keepGw, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepGwStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			gwOK := false
			var listedApps []*gatewayv1.App
			if r, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).List(ctx, &gatewayv1.ListRequest{Profile: reqProfile}); err != nil {
				if !keepGwStable() {
					return
				}
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateGwErr, keepGwStable, msg, unimpl)
			} else {
				if !keepGwStable() {
					return
				}
				gwOK = true
				listedApps = r.GetApps()
				updateGwResp(func(cur *gatewayv1.ListResponse) *gatewayv1.ListResponse {
					if !keepGwStable() {
						return cur
					}
					return r
				})
				wsUpdateErr(updateGwErr, keepGwStable, "", false)
			}
			if !keepGwStable() {
				return
			}
			if cr, cerr := setupv1connect.NewChatAppsServiceClient(cli.Conn()).List(ctx, &setupv1.ChatAppsRequest{Profile: reqProfile}); cerr == nil {
				if !keepGwStable() {
					return
				}
				updateAppsResp(func(cur *setupv1.ChatAppsResponse) *setupv1.ChatAppsResponse {
					if !keepGwStable() {
						return cur
					}
					return cr
				})
			} else if !keepGwStable() {
				return
			}
			if !keepGwStable() {
				return
			}
			if gwOK {
				loadOK = true
			} else {
				loadFailed = true
			}
			curApp := selAppRef.Current.Load()
			if curApp != "" {
				if gwOK {
					found := false
					for _, ap := range listedApps {
						if ap.GetName() == curApp {
							found = true
							break
						}
					}
					if !found {
						chatsSelMu.Lock()
						cleared := false
						var cSeq uint64
						if keepGwStable() && selAppRef.Current.CompareAndSwap(curApp, "") {
							cSeq = chatsSeqRef.Current.Add(1)
							cleared = true
						}
						chatsSelMu.Unlock()
						if !cleared {
							return
						}
						if chatsSeqRef.Current.Load() == cSeq && gate.valid(profGen) {
							chatsUnlocks.runUpTo(cSeq)
						}
						wsUpdateStr(updateSelApp, func() bool {
							return gate.valid(profGen) && selAppRef.Current.Load() == "" && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
						}, "")
						updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
							if chatsSeqRef.Current.Load() != cSeq || !gate.valid(profGen) || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
								return cur
							}
							return wsAppChatsState{}
						})
						wsUpdateBool(updateChatsLoading, func() bool {
							return chatsSeqRef.Current.Load() == cSeq && gate.valid(profGen)
						}, false)
						return
					}
				}
				if keepGwStable() && selAppRef.Current.Load() == curApp {
					loadChats(curApp, profGen)
				}
			} else {
				updateSelApp(func(cur wsStrState) wsStrState {
					if cur.val == "" || !gate.valid(profGen) || selAppRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsStrState{seq: nextWsStateSeq.Add(1), val: ""}
				})
				updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
					if (cur.app == "" && len(cur.chats) == 0 && !cur.loaded && cur.err == "" && !cur.unimpl) || !gate.valid(profGen) || selAppRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsAppChatsState{}
				})
				updateChatsLoading(func(cur wsBoolState) wsBoolState {
					if !cur.val || !gate.valid(profGen) || selAppRef.Current.Load() != "" || !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq) {
						return cur
					}
					return wsBoolState{seq: nextWsStateSeq.Add(1), val: false}
				})
			}
		}()
		return seq
	}

	gwScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			gwUnlocks.clear()
			chatsUnlocks.clear()
			cancelFixApp()
			gwSeqRef.Current.Add(1)
			chatsSelMu.Lock()
			selAppRef.Current.Store("")
			chatsSeqRef.Current.Add(1)
			chatsSelMu.Unlock()
			setGwResp(nil)
			setAppsResp(nil)
			wsUpdateErr(updateGwErr, nil, "", false)
			setGwLoading(false)
			fixVer := nextWsStateSeq.Add(1)
			updateFixState(func(wsFixState) wsFixState { return wsFixState{seq: fixVer} })
			setSelApp("")
			setAppChats(wsAppChatsState{})
			setChatsLoading(false)
			pendingConfirmFocusRef.Current.Store("")
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			setConfirmFixApp("")
			setAppFilter("")
			setGwFilterFocused(false)
			setInactiveAppIdx(0)
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateGwRollbackResync, nil, false)
		wsUpdateBool(updateChatsRollbackResync, nil, false)
		reloadGateways(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if gwScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !gwRollbackResync && !chatsRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		needGw := gwRollbackResync || (rollbackChanged && ((gwResp == nil && gwErr == "") || gwLoading))
		needChats := !needGw && selApp != "" && (chatsRollbackResync || (rollbackChanged && (chatsLoading || appChats.app != selApp || (!appChats.loaded && appChats.err == ""))))
		if needGw {
			wsUpdateBool(updateGwRollbackResync, nil, false)
			wsUpdateBool(updateChatsRollbackResync, nil, false)
			reloadGateways(0)
		} else if needChats {
			wsUpdateBool(updateChatsRollbackResync, nil, false)
			loadChats(selApp, 0)
		} else if chatsRollbackResync {
			wsUpdateBool(updateChatsRollbackResync, nil, false)
		}
		return nil
	}, rollbackSeq, gwRollbackResync, chatsRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	subCtx := "apps"
	if gwFilterFocused {
		subCtx = "apps:filter"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	isGwAppScope := func(s string) bool {
		return strings.HasPrefix(s, "gw:") && s != "gw:fix"
	}
	isGwFixScope := func(s string) bool {
		return s == "gw:fix"
	}

	runFixApp := func(appName, appTitle string, consented bool, originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, cmp.Or(appTitle, "Chat Apps"))
			return
		}
		unlock, ok := busy.tryLockUnless("gw:fix", appName, isGwAppScope)
		if !ok {
			return
		}
		profGen, seq, ok := gate.begin(0, fixSeqRef.Current)
		if !ok {
			unlock()
			return
		}
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			unlock()
			return
		}
		startEpoch := focusEpoch.capture(originID)
		reqProfile := p.profile
		reqSwitchSeq := profileSwitchSeq
		ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
		cFn := cancel
		fixCancelRef.Current.Store(&cFn)
		pendingConfirmFocusRef.Current.Store("__gw_scroll__")
		setConfirmFixApp("")
		startFixVer := nextWsStateSeq.Add(1)
		updateFixState(func(cur wsFixState) wsFixState {
			if fixSeqRef.Current.Load() != seq || !gate.valid(profGen) {
				return cur
			}
			return wsFixState{seq: startFixVer, app: appName, progress: "Applying fix…"}
		})
		go func() {
			handedOff := false
			var finishOnce sync.Once
			finishFix := func() {
				finishOnce.Do(func() {
					if fixSeqRef.Current.Load() == seq {
						fixCancelRef.Current.CompareAndSwap(&cFn, nil)
						if gate.valid(profGen) {
							doneFixVer := nextWsStateSeq.Add(1)
							updateFixState(func(cur wsFixState) wsFixState {
								if fixSeqRef.Current.Load() != seq || !gate.valid(profGen) {
									return cur
								}
								return wsFixState{seq: doneFixVer}
							})
						}
					}
					unlock()
				})
			}
			defer func() {
				cancel()
				if fixSeqRef.Current.Load() == seq {
					fixCancelRef.Current.CompareAndSwap(&cFn, nil)
				}
				if !handedOff {
					finishFix()
				}
			}()
			if fixSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				return
			}
			stream, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Fix(ctx, &gatewayv1.FixRequest{
				Profile:   reqProfile,
				App:       appName,
				Consented: consented,
			})
			if err != nil {
				if fixSeqRef.Current.Load() == seq && gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) && !errors.Is(err, context.Canceled) {
					p.app.Notify("error", appTitle, state.ErrorMessage(err))
				}
				return
			}
			defer stream.Close()
			lastSaid := ""
			for {
				msg, rerr := stream.Receive()
				if fixSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					if fixSeqRef.Current.Load() == seq {
						wsMarkMutationRollbackResync(updateGwRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
					return
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						break
					}
					if errors.Is(rerr, context.Canceled) {
						return
					}
					p.app.Notify("error", appTitle, state.ErrorMessage(rerr))
					waitSeq := reloadGateways(profGen, finishFix)
					if waitSeq > 0 {
						handedOff = true
					}
					if focusEpoch.canFocus(startEpoch) {
						setPendingFocus(&wsPendingFocus{
							target:        "__gw_scroll__",
							waitKey:       "gw",
							waitSeq:       waitSeq,
							waitBusyScope: "gw:fix",
						})
					}
					return
				}
				if prog := state.CleanText(msg.GetProgress()); prog != "" {
					progVer := nextWsStateSeq.Add(1)
					updateFixState(func(cur wsFixState) wsFixState {
						if fixSeqRef.Current.Load() != seq || !gate.valid(profGen) {
							return cur
						}
						return wsFixState{seq: progVer, app: appName, progress: prog}
					})
				}
				if said := state.CleanText(msg.GetSaid()); said != "" {
					lastSaid = said
				}
			}
			if fixSeqRef.Current.Load() != seq || !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				if fixSeqRef.Current.Load() == seq {
					wsMarkMutationRollbackResync(updateGwRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
				}
				return
			}
			p.app.Notify("success", appTitle, cmp.Or(lastSaid, "Fix applied."))
			waitSeq := reloadGateways(profGen, finishFix)
			if waitSeq > 0 {
				handedOff = true
			}
			if focusEpoch.canFocus(startEpoch) {
				setPendingFocus(&wsPendingFocus{
					target:        "__gw_scroll__",
					waitKey:       "gw",
					waitSeq:       waitSeq,
					waitBusyScope: "gw:fix",
				})
			}
		}()
	}

	anyAppHasCfg := false
	if p.openSettings != nil {
		for _, ap := range gwApps {
			if ap.GetSection() != "" {
				anyAppHasCfg = true
				break
			}
		}
	}

	appsPaneW := effW
	if appsPaneW > L.MaxFormW {
		appsPaneW = L.MaxFormW
	}
	activeCardInnerW := max(20, appsPaneW-2*L.PaneX)
	if appsPaneW <= 0 {
		activeCardInnerW = 60
	}
	compactAppHint := appsPaneW > 0 && appsPaneW < 54
	matchedApps := 0
	activeCardRows := 0
	firstGwActiveBtn := ""
	mountedGwBtns := make(map[string]bool)
	gwCardFallback := make(map[string]string)
	var activeCards []m.Node
	var inactiveApps []*gatewayv1.App

	turnChatApp := func(ap *gatewayv1.App, on bool, originID string) {
		if ap == nil {
			return
		}
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, cmp.Or(state.CleanText(ap.GetTitle()), ap.GetName(), "Chat Apps"))
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		name := ap.GetName()
		title := cmp.Or(state.CleanText(ap.GetTitle()), name)
		sec := ap.GetSection()
		enablingLastInactive := on && len(inactiveApps) == 1 && inactiveApps[0].GetName() == name
		unlock, ok := busy.tryLockUnless("gw:"+name, "turn", isGwFixScope)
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
			if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Turn(ctx, &gatewayv1.TurnRequest{
				Profile: reqProfile, App: name, On: on,
			}); err != nil {
				if !gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					return
				}
				if on && sec != "" && p.openSettings != nil && wsIsFailedPrecondition(err) {
					p.app.Notify("warning", title, state.ErrorMessage(err))
					p.openSettings(sec, "")
					return
				}
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				waitSeq := reloadGateways(profGen, unlock)
				if waitSeq > 0 {
					handedOff = true
					if (enablingLastInactive || !on) && focusEpoch.canFocus(startEpoch) {
						setPendingFocus(&wsPendingFocus{
							target:        "__gw_scroll__",
							waitKey:       "gw",
							waitSeq:       waitSeq,
							waitBusyScope: "gw:" + name,
						})
					}
				}
			} else {
				wsMarkMutationRollbackResync(updateGwRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	gwEmptyMsg := wsOfflineEmpty(p.app, "No chat apps")
	if len(gwApps) == 0 && len(appsResp.GetCatalog()) == 0 {
		activeCards = append(activeCards, wsKeyNode("ws-gw-empty", wsEmptyOrErr(th, gwLoading, "Loading chat apps…", gwErr, gwUnimpl, gwEmptyMsg)))
		if !gwLoading && gwErr != "" {
			activeCardRows += wsModalWrappedRows(gwErr, activeCardInnerW)
		} else if !gwLoading {
			activeCardRows += wsModalWrappedRows(gwEmptyMsg, activeCardInnerW)
		} else {
			activeCardRows++
		}
	}
	for _, item := range gwApps {
		ap := item
		name := ap.GetName()
		title := cmp.Or(state.CleanText(ap.GetTitle()), name)
		stLbl, stCol := wsGatewayState(th, ap.GetState())
		if aq != "" {
			hay := strings.ToLower(title + " " + name + " " + ap.GetAccount() + " " + ap.GetNote() + " " + ap.GetAbout() + " " + stLbl)
			if !strings.Contains(hay, aq) {
				continue
			}
		}
		matchedApps++
		isOff := ap.GetState() == gatewayv1.State_STATE_OFF
		isPaused := ap.GetPaused()
		isSel := selApp == name

		gwActs := ap.GetActions()
		hasActs := len(gwActs) > 0
		canTurnOn := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_ON) || (!hasActs && isOff)
		canTurnOff := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_OFF) || (!hasActs && !isOff)
		canReconnect := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_RECONNECT) ||
			(!hasActs && !isOff && ap.GetState() != gatewayv1.State_STATE_INCOMPLETE && ap.GetState() != gatewayv1.State_STATE_ELSEWHERE)
		canFix := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_FIX)

		sub := state.CleanText(cmp.Or(ap.GetAccount(), ap.GetNote()))
		if sub == "" {
			if standing := state.CleanText(ap.GetStanding()); standing != "" && !strings.EqualFold(standing, stLbl) {
				sub = standing
			}
		}
		if strings.EqualFold(sub, stLbl) {
			sub = ""
		}
		prob := state.CleanText(ap.GetProblem())

		if isOff && !isPaused && !isSel && !canFix && !(activeConfirmFixApp && confirmFixApp == name) && fixingApp != name && sub == "" && prob == "" {
			inactiveApps = append(inactiveApps, ap)
			continue
		}

		if len(activeCards) > 0 {
			activeCards = append(activeCards, m.Divider().Key("gw-div-"+name))
			activeCardRows++
		}

		turnOn := canTurnOn && (!canTurnOff || isOff)
		turnLbl := "Turn Off"
		turnRole := m.RoleDefault
		if turnOn {
			turnLbl = "Enable"
			if !isOff || sub != "" {
				turnRole = m.RolePrimary
			}
		}
		sec := ap.GetSection()
		gwScope := "gw:" + name
		gwFixBusy := fixingApp != "" || busy.has("gw:fix")
		anyGwAppBusy := busy.hasAny(isGwAppScope)
		gwOpBusy := busy.has(gwScope) || gwFixBusy

		var acts []m.Node
		var actLabels []string
		if canReconnect {
			if !gwOpBusy {
				mountedGwBtns["ws-gw-rec-"+name] = true
				if gwCardFallback[name] == "" {
					gwCardFallback[name] = "ws-gw-rec-" + name
				}
				if firstGwActiveBtn == "" {
					firstGwActiveBtn = "ws-gw-rec-" + name
				}
			}
			actLabels = append(actLabels, "Reconnect")
			acts = append(acts, wsKeyNode("gw-rec", uiBtnLoading("ws-gw-rec-"+name, "Reconnect", m.ButtonText, m.RolePrimary, gwOpBusy, busy.is(gwScope, "reconnect"), func() {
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
				unlock, ok := busy.tryLockUnless(gwScope, "reconnect", isGwFixScope)
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-gw-rec-" + name)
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
					if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Reconnect(ctx, &gatewayv1.ReconnectRequest{
						Profile: reqProfile, App: name,
					}); err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", title, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						p.app.Notify("success", title, "Reconnect requested.")
						waitSeq := reloadGateways(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "ws-gw-rec-" + name,
									fallback:      "__gw_card__:" + name,
									waitKey:       "gw",
									waitSeq:       waitSeq,
									waitBusyScope: gwScope,
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateGwRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if canFix || fixingApp == name {
			if fixingApp == name {
				actLabels = append(actLabels, "Fixing…")
				acts = append(acts, wsKeyNode("gw-fix", uiBtnLoading("ws-gw-fix-"+name, "Fixing…", m.ButtonText, m.RolePrimary, true, true, nil)))
			} else if activeConfirmFixApp && confirmFixApp == name {
				actLabels = append(actLabels, "  Confirm Fix  ", "Cancel")
				acts = append(acts,
					wsKeyNode("gw-fixok", uiBtn("ws-gw-fixok-"+name, "Confirm Fix", m.ButtonSolid, m.RolePrimary, gwFixBusy || anyGwAppBusy, func() {
						runFixApp(name, title, true, "ws-gw-fixok-"+name)
					})),
					wsKeyNode("gw-fixno", uiBtnAutoFocus("ws-gw-fixno-"+name, "Cancel", m.ButtonText, m.RoleDefault, gwFixBusy, func() {
						if fixingApp != "" || busy.hasLive("gw:fix") {
							return
						}
						pendingConfirmFocusRef.Current.Store("ws-gw-fix-" + name)
						setConfirmFixApp("")
					})),
				)
			} else {
				if !gwFixBusy && !anyGwAppBusy {
					mountedGwBtns["ws-gw-fix-"+name] = true
					if gwCardFallback[name] == "" {
						gwCardFallback[name] = "ws-gw-fix-" + name
					}
					if firstGwActiveBtn == "" {
						firstGwActiveBtn = "ws-gw-fix-" + name
					}
				}
				actLabels = append(actLabels, "Fix")
				acts = append(acts, wsKeyNode("gw-fix", uiBtn("ws-gw-fix-"+name, "Fix", m.ButtonText, m.RolePrimary, gwFixBusy || anyGwAppBusy, func() {
					if fixingApp != "" || busy.hasLive("gw:fix") || busy.hasAnyLive(isGwAppScope) {
						return
					}
					pendingActionFocusRef.Current.Store(nil)
					pendingConfirmFocusRef.Current.Store("")
					setConfirmFixApp(name)
				})))
			}
		}
		if ap.GetState() == gatewayv1.State_STATE_FAILED || isPaused {
			pLbl := "Pause"
			if isPaused {
				pLbl = "Resume"
			}
			if !gwOpBusy {
				mountedGwBtns["ws-gw-pause-"+name] = true
				if gwCardFallback[name] == "" {
					gwCardFallback[name] = "ws-gw-pause-" + name
				}
				if firstGwActiveBtn == "" {
					firstGwActiveBtn = "ws-gw-pause-" + name
				}
			}
			actLabels = append(actLabels, pLbl)
			acts = append(acts, wsKeyNode("gw-pause", uiBtnLoading("ws-gw-pause-"+name, pLbl, m.ButtonText, m.RoleWarning, gwOpBusy, busy.is(gwScope, "pause"), func() {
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
				unlock, ok := busy.tryLockUnless(gwScope, "pause", isGwFixScope)
				if !ok {
					return
				}
				startEpoch := focusEpoch.capture("ws-gw-pause-" + name)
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
					if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Pause(ctx, &gatewayv1.PauseRequest{
						Profile: reqProfile, App: name, Paused: !isPaused,
					}); err != nil {
						if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
							p.app.Notify("error", title, state.ErrorMessage(err))
						}
						return
					}
					if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
						waitSeq := reloadGateways(profGen, unlock)
						if waitSeq > 0 {
							handedOff = true
							if focusEpoch.canFocus(startEpoch) {
								setPendingFocus(&wsPendingFocus{
									target:        "__gw_scroll__",
									waitKey:       "gw",
									waitSeq:       waitSeq,
									waitBusyScope: gwScope,
								})
							}
						}
					} else {
						wsMarkMutationRollbackResync(updateGwRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
					}
				}()
			})))
		}
		if canTurnOn || canTurnOff {
			if !gwOpBusy {
				mountedGwBtns["ws-gw-turn-"+name] = true
				if gwCardFallback[name] == "" {
					gwCardFallback[name] = "ws-gw-turn-" + name
				}
				if firstGwActiveBtn == "" {
					firstGwActiveBtn = "ws-gw-turn-" + name
				}
			}
			actLabels = append(actLabels, turnLbl)
			acts = append(acts, wsKeyNode("gw-turn", uiBtnLoading("ws-gw-turn-"+name, turnLbl, m.ButtonText, turnRole, gwOpBusy, busy.is(gwScope, "turn"), func() {
				turnChatApp(ap, turnOn, "ws-gw-turn-"+name)
			})))
		}
		chatsLbl := "Chats"
		if isSel {
			chatsLbl = "Hide Chats"
		}
		mountedGwBtns["ws-gw-chats-"+name] = true
		if gwCardFallback[name] == "" {
			gwCardFallback[name] = "ws-gw-chats-" + name
		}
		if firstGwActiveBtn == "" {
			firstGwActiveBtn = "ws-gw-chats-" + name
		}
		actLabels = append(actLabels, chatsLbl)
		acts = append(acts, wsKeyNode("gw-chats", uiBtn("ws-gw-chats-"+name, chatsLbl, m.ButtonText, m.RoleDefault, false, func() {
			chatsSelMu.Lock()
			next := name
			if selAppRef.Current.Load() == name {
				next = ""
			}
			if next != "" && wsOffline(p.app) {
				chatsSelMu.Unlock()
				wsNotifyOffline(p.app, title)
				return
			}
			profGen, cSeq, ok := gate.begin(0, chatsSeqRef.Current)
			if !ok {
				chatsSelMu.Unlock()
				return
			}
			selAppRef.Current.Store(next)
			chatsSelMu.Unlock()
			if chatsSeqRef.Current.Load() == cSeq && gate.valid(profGen) {
				chatsUnlocks.runUpTo(cSeq)
			}
			stillCurrent := func() bool {
				return gate.valid(profGen) && chatsSeqRef.Current.Load() == cSeq && selAppRef.Current.Load() == next
			}
			if next == "" {
				if gate.valid(profGen) && selAppRef.Current.Load() == "" && isOff && !isPaused && !canFix && !(activeConfirmFixApp && confirmFixApp == name) && fixingApp != name && sub == "" && prob == "" {
					setPendingFocus(&wsPendingFocus{
						originID: "ws-gw-chats-" + name,
						target:   "__gw_scroll__",
					})
				}
				wsUpdateStr(updateSelApp, func() bool {
					return gate.valid(profGen) && selAppRef.Current.Load() == ""
				}, "")
				updateAppChats(func(cur wsAppChatsState) wsAppChatsState {
					if !stillCurrent() {
						return cur
					}
					return wsAppChatsState{}
				})
				wsUpdateBool(updateChatsLoading, stillCurrent, false)
				return
			}
			wsUpdateStr(updateSelApp, func() bool {
				return gate.valid(profGen) && selAppRef.Current.Load() == next
			}, next)
			if stillCurrent() {
				loadChatsWithSeq(next, profGen, cSeq)
			}
		})))
		if sec != "" && p.openSettings != nil {
			actLabels = append(actLabels, "Configure")
			acts = append(acts, wsKeyNode("gw-set", uiBtn("ws-gw-set-"+name, "Configure", m.ButtonText, m.RoleDefault, false, func() {
				p.openSettings(sec, "")
			})))
		}

		gwDotGlyph := "●"
		if isOff {
			gwDotGlyph = "◦"
		}
		titleFG := th.FGHighlight
		if isSel {
			titleFG = th.Primary
		}
		rowLines := []m.Node{
			m.HStack(
				m.Text(title, m.NewStyle().FGColor(titleFG).Bold().Grow(1).MinW(0).Truncate()),
				statusDot(th, gwDotGlyph, stLbl, stCol, stCol, m.Color{}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("gw-hdr"),
		}
		cardRows := 1
		if sub != "" {
			rowLines = append(rowLines, m.Text(sub, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("gw-sub"))
			cardRows++
		}
		if prob != "" {
			rowLines = append(rowLines, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("gw-prob"))
			cardRows += wsModalWrappedRows(prob, activeCardInnerW)
		}
		if fixingApp == name && fixProgress != "" {
			rowLines = append(rowLines, m.Text(fixProgress, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)).Key("gw-fix"))
			cardRows += wsModalWrappedRows(fixProgress, activeCardInnerW)
		} else if activeConfirmFixApp && confirmFixApp == name {
			askText := cmp.Or(state.CleanText(ap.GetFixAsk()), state.CleanText(ap.GetRemedy().GetAsk()), "Apply fix and reconnect "+title+"?")
			rowLines = append(rowLines, m.Text(askText, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("gw-fix"))
			cardRows += wsModalWrappedRows(askText, activeCardInnerW)
		}
		rowLines = append(rowLines, wsKeyNode("gw-acts", wrapTextActionRow(L, acts...)))
		actLines := max(1, wsWrapTextLines(activeCardInnerW, actLabels, L.GapTextBtn))
		cardRows += 1 + (actLines-1)*(1+L.GapWrapY)

		if isSel {
			var selAppChats []*gatewayv1.Chat
			var chatsErr string
			var chatsUnimpl bool
			if appChats.app == selApp {
				selAppChats = appChats.chats
				chatsErr = appChats.err
				chatsUnimpl = appChats.unimpl
			}
			chatsEmptyMsg := wsOfflineEmpty(p.app, "No known chats")
			if len(selAppChats) == 0 {
				rowLines = append(rowLines, m.Box(m.Props{Key: "gw-chats-status", Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2)},
					wsEmptyOrErr(th, chatsLoading, "Loading chats…", chatsErr, chatsUnimpl, chatsEmptyMsg)))
				if !chatsLoading && chatsErr != "" {
					cardRows += wsModalWrappedRows(chatsErr, max(16, activeCardInnerW-2))
				} else if !chatsLoading {
					cardRows += wsModalWrappedRows(chatsEmptyMsg, max(16, activeCardInnerW-2))
				} else {
					cardRows++
				}
			} else if chatsErr != "" {
				rowLines = append(rowLines, m.Box(m.Props{Key: "gw-chats-status", Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2)},
					wsEmptyOrErr(th, false, "", chatsErr, chatsUnimpl, "")))
				cardRows += wsModalWrappedRows(chatsErr, max(16, activeCardInnerW-2))
			}
			for _, chItem := range selAppChats {
				cardRows++
				ch := chItem
				addr := ch.GetAddress()
				muted := ch.GetMuted()
				chTitle := cmp.Or(state.CleanText(ch.GetTitle()), addr)
				if ch.GetHome() {
					chTitle += " (Home)"
				}
				mLbl := "Mute"
				if muted {
					mLbl = "Unmute"
				}
				chatScope := "gch:" + name + ":" + addr
				rowLines = append(rowLines, m.HStack(
					m.Text(chTitle, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()).Key("gch-title"),
					func() m.Node {
						if muted {
							return wsKeyNode("gch-muted", statusTag(th, "Muted", th.Warning))
						}
						return nil
					}(),
					wsKeyNode("gch-mute-btn", uiBtnLoading("ws-chat-mute-"+name+"-"+addr, mLbl, m.ButtonText, m.RolePrimary, busy.has(chatScope), busy.is(chatScope, "mute"), func() {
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
						unlock, ok := busy.tryLock(chatScope, "mute")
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
							if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Mute(ctx, &gatewayv1.MuteRequest{
								Profile: reqProfile, App: name, Chat: addr, Off: muted,
							}); err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", name, state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) && selAppRef.Current.Load() == name {
								if loadChats(name, profGen, unlock) > 0 {
									handedOff = true
								}
							} else if selAppRef.Current.Load() == name {
								wsMarkMutationRollbackResync(updateChatsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).PadTRBL(0, 0, 0, 2)).Key("gch-"+addr))
			}
		}

		activeCards = append(activeCards, m.VStack(rowLines...).Gap(0).Style(m.NewStyle().WPct(100)).Key("gw-"+name))
		activeCardRows += cardRows
	}

	var availCatalog []*setupv1.CatalogApp
	for _, ca := range appsResp.GetCatalog() {
		if aq != "" {
			hay := strings.ToLower(ca.GetTitle() + " " + ca.GetName() + " " + ca.GetSummary())
			if !strings.Contains(hay, aq) {
				continue
			}
		}
		availCatalog = append(availCatalog, ca)
	}
	if aq != "" && matchedApps == 0 && len(availCatalog) == 0 && (len(gwApps) > 0 || len(appsResp.GetCatalog()) > 0) {
		activeCards = append(activeCards, m.Text("No matching apps", m.NewStyle().FGColor(th.FGSecondary)).Key("ws-gw-nomatch"))
		activeCardRows++
	}
	if len(availCatalog) > 0 {
		hasAbove := len(activeCards) > 0
		var catRows []m.Node
		if hasAbove {
			catRows = append(catRows, m.Divider().Key("ws-gw-cat-div"))
		}
		catRows = append(catRows, wsKeyNode("ws-gw-cat-lbl", microLabel(th, fmt.Sprintf("Available (%d)", len(availCatalog)))))
		for i, item := range availCatalog {
			ca := item
			cName := ca.GetName()
			if i > 0 {
				catRows = append(catRows, m.Divider().Key("catdiv-"+cName))
			}
			blocked := state.CleanText(ca.GetBlocked())
			catScope := "catapp:" + cName
			if blocked == "" && !busy.has(catScope) && firstGwActiveBtn == "" {
				firstGwActiveBtn = "ws-catapp-inst-" + cName
			}
			actLbl := "Install"
			doneMsg := "Installed."
			if ca.GetInstalled() {
				actLbl = "Enable"
				doneMsg = "Enabled."
			}
			catRows = append(catRows, m.VStack(
				m.HStack(
					m.Text(cmp.Or(state.CleanText(ca.GetTitle()), cName), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					uiBtnLoading("ws-catapp-inst-"+cName, actLbl, m.ButtonText, m.RolePrimary, blocked != "" || busy.has(catScope), busy.is(catScope, "install"), func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, cmp.Or(state.CleanText(ca.GetTitle()), cName))
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLock(catScope, "install")
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-catapp-inst-" + cName)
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
							ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
							defer cancel()
							resp, err := setupv1connect.NewChatAppsServiceClient(cli.Conn()).Install(ctx, &setupv1.InstallAppRequest{
								Profile: reqProfile, Name: cName,
							})
							if err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", cName, state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								p.app.Notify("success", cName, cmp.Or(state.CleanText(resp.GetSaid()), doneMsg))
								waitSeq := reloadGateways(profGen, unlock)
								if waitSeq > 0 {
									handedOff = true
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "__gw_scroll__",
											waitKey:       "gw",
											waitSeq:       waitSeq,
											waitBusyScope: catScope,
										})
									}
								}
							} else {
								wsMarkMutationRollbackResync(updateGwRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(blocked, wsOneLineSummary(ca.GetSummary())), m.NewStyle().FGColor(func() m.Color {
					if blocked != "" {
						return th.Warning
					}
					return th.FGSecondary
				}()).Truncate()),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("catapp-"+cName))
		}
		catTopPad := 0
		if hasAbove {
			catTopPad = 1
		}
		activeCards = append(activeCards, m.VStack(catRows...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(catTopPad, 0, 0, 0)).Key("ws-gw-cat"))
		activeCardRows += catTopPad + len(availCatalog)*3
		if hasAbove {
			activeCardRows++
		}
	}

	curInactiveIdx := inactiveAppIdx
	if len(inactiveApps) == 0 {
		curInactiveIdx = 0
	} else if curInactiveIdx >= len(inactiveApps) {
		curInactiveIdx = len(inactiveApps) - 1
	} else if curInactiveIdx < 0 {
		curInactiveIdx = 0
	}

	gwErrBanner := gwErr != "" && (len(gwApps) > 0 || len(appsResp.GetCatalog()) > 0)
	gwErrRows := 0
	if gwErrBanner {
		gwErrRows = wsModalWrappedRows(gwErr, activeCardInnerW) + 1
	}

	const appsBottomPad = 1
	appsChrome := 9 + gwErrRows
	activeBoxH := 0
	activeScrolls := false
	activeUsedH := 0
	if len(inactiveApps) > 0 && len(activeCards) > 0 {
		maxActiveH := max(5, (win.H-appsChrome)/2)
		if win.H <= 0 {
			maxActiveH = 8
		}
		activeBoxH = min(maxActiveH, activeCardRows+1)
		activeScrolls = activeCardRows+1 > activeBoxH
		activeUsedH = activeBoxH + 1
	}
	appsScrolls := wsWillScroll(win.H, appsChrome+appsBottomPad, activeCardRows+1)
	gwScrollFocusable := false
	if len(inactiveApps) == 0 {
		gwScrollFocusable = appsScrolls
	} else if len(activeCards) > 0 {
		gwScrollFocusable = activeScrolls
	}

	hasInactiveApps := len(inactiveApps) > 0
	gwDefaultTarget := "ws-gw-filter"
	if gwScrollFocusable {
		gwDefaultTarget = "ws-gw-scroll"
	} else if firstGwActiveBtn != "" {
		gwDefaultTarget = firstGwActiveBtn
	} else if hasInactiveApps {
		gwDefaultTarget = "ws-gw-list"
	}
	gwDefaultTargetRef.Current.Store(gwDefaultTarget)
	useWsScrollFocusRescue(c, focusEpoch, "ws-gw-scroll", gwScrollFocusable, uiModalOpen, func() string {
		return gwDefaultTarget
	})

	// Focus primary control only on explicit rail/drawer activation once initial RPC settles.
	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if gwLoading || (p.app.Client() != nil && gwResp == nil && appsResp == nil && gwErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(cmp.Or(gwDefaultTargetRef.Current.Load(), "ws-gw-filter"))
		}
		return nil
	}, p.focusSeq, gwLoading, gwResp, appsResp, gwErr, gwDefaultTarget, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "gw" {
			if pf.waitSeq > 0 {
				if gwDone.ok < pf.waitSeq {
					if gwDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if gwDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if gwLoading {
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
		if pf.fallback != "" && !mountedGwBtns[target] {
			target = pf.fallback
		}
		if cardName, ok := strings.CutPrefix(target, "__gw_card__:"); ok {
			if fb := gwCardFallback[cardName]; fb != "" {
				target = fb
			} else {
				target = "__gw_scroll__"
			}
		}
		if target == "__gw_scroll__" {
			target = gwDefaultTarget
		}
		appHandle.SetFocus(target)
		return nil
	}, gwLoading, gwResp, appsResp, gwDefaultTarget, busy.tick, gwDone.tick, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingConfirmFocusRef.Current.Store("")
			return nil
		}
		if !activeConfirmFixApp {
			if target := pendingConfirmFocusRef.Current.Swap(""); target != "" {
				if appHandle.SetFocus != nil {
					if target != "__gw_scroll__" && !mountedGwBtns[target] {
						target = gwDefaultTarget
					}
					if target == "__gw_scroll__" {
						target = cmp.Or(gwDefaultTargetRef.Current.Load(), "ws-gw-filter")
					}
					focusEpoch.allowTarget(target)
					appHandle.SetFocus(target)
				}
			}
		}
		return nil
	}, confirmFixApp, activeConfirmFixApp, gwDefaultTarget, busy.tick, uiModalOpen)

	gwTitle := "Chat Apps"
	if gwResp != nil && len(gwApps) > 0 {
		if aq != "" {
			gwTitle = fmt.Sprintf("Chat Apps (%d of %d)", matchedApps, len(gwApps))
		} else if gwResp.GetEnabled() > 0 {
			gwTitle = fmt.Sprintf("Chat Apps (%d/%d connected)", gwResp.GetConnected(), gwResp.GetEnabled())
		} else {
			gwTitle = fmt.Sprintf("Chat Apps (%d/%d on)", gwResp.GetEnabled(), len(gwApps))
		}
	}

	appFilterParts := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0).H(1),
		}, m.Input(m.InputProps{
			ID:          "ws-gw-filter",
			Value:       &appFilter,
			Placeholder: "Filter chat apps…",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				pendingActionFocusRef.Current.Store(nil)
				pendingConfirmFocusRef.Current.Store("")
				setConfirmFixApp("")
				setAppFilter(v)
				setInactiveAppIdx(0)
			},
			OnSubmit: func(string) {
				if appHandle.SetFocus != nil {
					if len(inactiveApps) > 0 {
						appHandle.SetFocus("ws-gw-list")
					} else if gwScrollFocusable {
						appHandle.SetFocus("ws-gw-scroll")
					} else if firstGwActiveBtn != "" {
						appHandle.SetFocus(firstGwActiveBtn)
					}
				}
			},
			OnKeyDown: wsEscapeKey(func() {
				if appFilter != "" {
					pendingConfirmFocusRef.Current.Store("")
					setConfirmFixApp("")
					setAppFilter("")
					setInactiveAppIdx(0)
					return
				}
				if appHandle.SetFocus != nil {
					if len(inactiveApps) > 0 {
						appHandle.SetFocus("ws-gw-list")
					} else if gwScrollFocusable {
						appHandle.SetFocus("ws-gw-scroll")
					} else if firstGwActiveBtn != "" {
						appHandle.SetFocus(firstGwActiveBtn)
					} else {
						appHandle.SetFocus("ws-gw-ref")
					}
				} else if appHandle.Blur != nil {
					appHandle.Blur()
				}
			}),
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if appFilter != "" {
		appFilterParts = append(appFilterParts, flushTextBtn("ws-gw-filter-clr", "Clear", th.FGSecondary, func() {
			pendingActionFocusRef.Current.Store(nil)
			pendingConfirmFocusRef.Current.Store("")
			setConfirmFixApp("")
			setAppFilter("")
			setInactiveAppIdx(0)
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("ws-gw-filter")
			}
		}))
	}

	gwListChrome := appsChrome + activeUsedH + 2 + appsBottomPad
	gwListScrolls := len(inactiveApps) > 0 && ((win.H == 0 && len(inactiveApps) > 12) || (win.H > 0 && len(inactiveApps) > max(1, win.H-gwListChrome)))
	gwListRightPad := max(0, L.PaneX-1)
	gwHdrRightPad := L.PaneX
	if gwListScrolls {
		gwListRightPad = L.ScrollGap
		gwHdrRightPad = L.ScrollGap + 2
	}
	gwFilterRightPad := L.PaneX
	if gwListScrolls || activeScrolls || (len(inactiveApps) == 0 && appsScrolls) {
		gwFilterRightPad = L.ScrollGap + 1
	}

	appsHdr := m.Box(m.Props{
		Key:   "ws-gw-hdr",
		Style: m.NewStyle().WPct(100).Fixed().Col(),
	}, paneHeader(L, th, wsPaneTitle(th, gwTitle), refreshBtn("ws-gw-ref", "Refresh", func() {
		if wsOffline(p.app) {
			wsNotifyOffline(p.app, "Chat Apps")
			return
		}
		reloadGateways(0)
	})))

	appsBodyChildren := []m.Node{
		m.HStack(appFilterParts...).Gap(L.GapInline).Style(
			m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, gwFilterRightPad, 1, L.PaneX),
		).Key("ws-gw-filter-row"),
	}
	if gwErrBanner {
		appsBodyChildren = append(appsBodyChildren, m.Box(m.Props{
			Key:   "ws-gw-err-banner",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, L.PaneX, 1, L.PaneX),
		}, wsEmptyOrErr(th, false, "", gwErr, gwUnimpl, "")))
	}

	if len(inactiveApps) == 0 {
		appsBodyChildren = append(appsBodyChildren,
			wsKeyed("ws-gw-active-wrap", wsScrollWrapPad(0, appsBottomPad, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-gw-scroll", gwScrollFocusable), Focusable: gwScrollFocusable,
				HandleRef: gwScrollRef,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsCompactCardWrap(L, appsScrolls, 0, activeCards...)))),
		)
	} else {
		if len(activeCards) > 0 {
			activeScrollNode := m.Box(m.Props{
				Key:   "ws-gw-active-wrap",
				Style: m.NewStyle().WPct(100).H(activeBoxH).Fixed().Col(),
			}, m.ScrollView(m.ScrollViewProps{
				ID: focusableID("ws-gw-scroll", gwScrollFocusable), Focusable: gwScrollFocusable,
				HandleRef: gwScrollRef,
				Style:     m.NewStyle().WPct(100).HPct(100),
			}, wsCompactCardWrap(L, activeScrolls, 0, activeCards...)))
			appsBodyChildren = append(appsBodyChildren,
				activeScrollNode,
				m.Divider().Key("ws-gw-active-div"),
			)
		}

		keyHint := "Enter/e Enable · c Configure"
		if compactAppHint {
			keyHint = "e Enable · c Config"
		}
		appsBodyChildren = append(appsBodyChildren,
			m.HStack(
				m.Text("App", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text(keyHint, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, gwHdrRightPad, 0, L.PaneX)).Key("ws-gw-list-hdr"),
			m.Divider().Key("ws-gw-list-div"),
		)

		triggerInactiveTurn := func(ap *gatewayv1.App) {
			if ap == nil {
				return
			}
			gwActs := ap.GetActions()
			hasActs := len(gwActs) > 0
			isOff := ap.GetState() == gatewayv1.State_STATE_OFF
			canTurnOn := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_ON) || (!hasActs && isOff)
			canTurnOff := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_OFF) || (!hasActs && !isOff)
			if !canTurnOn && !canTurnOff {
				return
			}
			turnOn := canTurnOn && (!canTurnOff || isOff)
			turnChatApp(ap, turnOn, "ws-gw-list")
		}
		triggerInactiveCfg := func(ap *gatewayv1.App) {
			if ap == nil || p.openSettings == nil {
				return
			}
			if sec := ap.GetSection(); sec != "" {
				p.openSettings(sec, "")
			}
		}

		listNode := m.VirtualList(m.VirtualListProps[*gatewayv1.App]{
			ID:         "ws-gw-list",
			Items:      inactiveApps,
			Selected:   &curInactiveIdx,
			ItemHeight: 1,
			ItemKey:    func(ap *gatewayv1.App) string { return ap.GetName() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect:   func(i int, _ *gatewayv1.App) { setInactiveAppIdx(i) },
			OnActivate: func(i int, ap *gatewayv1.App) {
				setInactiveAppIdx(i)
				triggerInactiveTurn(ap)
			},
			RenderItem: func(ap *gatewayv1.App, idx int, selected, focused bool) m.Node {
				name := ap.GetName()
				title := cmp.Or(state.CleanText(ap.GetTitle()), name)
				stLbl, stCol := wsGatewayState(th, ap.GetState())
				gwActs := ap.GetActions()
				hasActs := len(gwActs) > 0
				isOff := ap.GetState() == gatewayv1.State_STATE_OFF
				canTurnOn := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_ON) || (!hasActs && isOff)
				canTurnOff := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_OFF) || (!hasActs && !isOff)
				turnOn := canTurnOn && (!canTurnOff || isOff)
				turnLbl := "Off"
				if turnOn {
					turnLbl = "Enable"
				}
				gwBusy := busy.has("gw:" + name)
				gwFixBusy := fixingApp != "" || busy.has("gw:fix")
				if gwBusy {
					turnLbl = "…"
				}
				sec := ap.GetSection()
				titleSt := m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()
				dotCol := stCol
				turnFG := m.Mix(th.FG, th.Primary, 0.35)
				cfgFG := th.Primary
				if selected && focused {
					titleSt = titleSt.FGColor(th.FGHighlightStrong)
					if stCol == th.FGSecondary {
						dotCol = th.FGSecondaryHover
					} else {
						dotCol = selectedAccentFG(th, stCol, true)
					}
					turnFG = th.FGHighlightStrong
					if th.Mode == m.ModeLight {
						cfgFG = selectedAccentFG(th, th.Primary, true)
					} else {
						cfgFG = m.Mix(th.Primary, th.FGHighlightStrong, 0.45)
					}
				} else if selected {
					titleSt = titleSt.FGColor(th.FGHighlight)
					if dotCol == th.FGSecondary {
						dotCol = th.FGSecondaryHover
					} else {
						dotCol = selectedAccentFG(th, dotCol, true)
					}
					turnFG = selectedAccentFG(th, turnFG, true)
					cfgFG = selectedAccentFG(th, cfgFG, true)
				}
				var actParts []m.Node
				if canTurnOn || canTurnOff {
					actParts = append(actParts, m.Box(m.Props{
						Key:   "gw-turn-slot",
						Style: m.NewStyle().W(wsChatTurnColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd),
					}, wsRowLink("ws-gw-turn-"+name, turnLbl, turnFG, gwBusy || gwFixBusy, func() {
						setInactiveAppIdx(idx)
						turnChatApp(ap, turnOn, "ws-gw-list")
					})))
				}
				if anyAppHasCfg {
					cfgSlotSt := m.NewStyle().W(wsChatCfgColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
					if sec != "" && p.openSettings != nil {
						actParts = append(actParts, m.Box(m.Props{Key: "gw-cfg-slot", Style: cfgSlotSt}, wsRowLink("ws-gw-set-"+name, "Configure", cfgFG, false, func() {
							setInactiveAppIdx(idx)
							p.openSettings(sec, "")
						})))
					} else {
						actParts = append(actParts, m.Box(m.Props{Key: "gw-cfg-slot", Style: cfgSlotSt}))
					}
				}
				rowParts := []m.Node{
					m.Text(title, titleSt),
					statusDot(th, "◦", stLbl, dotCol, dotCol, m.Color{}),
				}
				if len(actParts) > 0 {
					rowParts = append(rowParts, m.HStack(actParts...).Gap(L.GapTextBtn).Style(m.NewStyle().Align(m.AlignCenter).Fixed()))
				}
				rowGap := L.GapInline
				if appsPaneW == 0 || appsPaneW >= 62 {
					rowGap = L.GapCol
				}
				return listRowFocus(L, th, selected, focused, gwListRightPad, m.HStack(rowParts...).Gap(rowGap).Style(
					m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
				))
			},
		}).Key(fmt.Sprintf("ws-gw-vl-%d", gwListResetGen))
		appsBodyChildren = append(appsBodyChildren, m.Box(m.Props{
			Key:   "ws-gw-list-wrap",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, appsBottomPad, 0),
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone || len(inactiveApps) == 0 || curInactiveIdx >= len(inactiveApps) {
					return
				}
				cur := inactiveApps[curInactiveIdx]
				switch {
				case ev.Key == m.KeySpace || (ev.Key == m.KeyRune && (ev.Rune == 'e' || ev.Rune == 'E')):
					ev.StopPropagation()
					ev.PreventDefault()
					triggerInactiveTurn(cur)
				case ev.Key == m.KeyRune && (ev.Rune == 'c' || ev.Rune == 'C'):
					if cur.GetSection() != "" && p.openSettings != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						triggerInactiveCfg(cur)
					}
				}
			},
		}, listNode))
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
				setGwFilterFocused(ev.Target.ID() == "ws-gw-filter")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusEpoch.onBlurCapture(ev)
			wsClearPendingFocusOnBlur(pendingActionFocusRef.Current, ev)
			if anyUIModalOpen() {
				return
			}
			if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) || ev.RelatedTarget.ID() != "ws-gw-filter" {
				setGwFilterFocused(false)
			}
		},
	},
		appsHdr,
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
		}, appsBodyChildren...),
	)
})

// =============================================================================
// Channels: Pairing
// =============================================================================

var wsPairingComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	effW := p.paneW
	if effW <= 0 {
		effW = win.W
	}

	accDone, updateAccDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateAccDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	accResp, updateAccResp := m.UseUpdater(c, (*accessv1.ListResponse)(nil))
	setAccResp := func(v *accessv1.ListResponse) {
		updateAccResp(func(*accessv1.ListResponse) *accessv1.ListResponse { return v })
	}
	accLoadingState, updateAccLoading := m.UseUpdater(c, wsBoolState{})
	accLoading := accLoadingState.val
	setAccLoading := func(v bool) { wsUpdateBool(updateAccLoading, nil, v) }
	accErrState, updateAccErr := m.UseUpdater(c, wsErrState{})
	accErr, accUnimpl := accErrState.err, accErrState.unimpl
	accSeqRef := m.UseRef(c, &atomic.Uint64{})
	accDoneSeqRef := m.UseRef(c, &atomic.Uint64{})
	accUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	accRollbackResyncState, updateAccRollbackResync := m.UseUpdater(c, wsBoolState{})
	accRollbackResync := accRollbackResyncState.val
	pairCode, updatePairCode := m.UseUpdater(c, "")
	setPairCode := func(v string) { updatePairCode(func(string) string { return v }) }
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	accScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, accScrollRef, p.profile, profileSwitchSeq)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			accUnlocks.clear()
			accSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadAccess := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, accSeqRef.Current)
		if !ok {
			return 0
		}
		keepAcc := func() bool {
			return accSeqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepAcc() {
				accUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateAccLoading, keepAcc, false)
			wsUpdateBool(updateAccRollbackResync, keepAcc, false)
			if keepAcc() {
				wsUpdateErr(updateAccErr, keepAcc, "", false)
				wsStoreMaxU64(accDoneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "acc", seq, false)
				updateAccDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepAcc() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				accUnlocks.runUpTo(seq)
				wsUpdateBool(updateAccLoading, keepAcc, false)
				wsUpdateBool(updateAccRollbackResync, keepAcc, true)
			}
			return 0
		}
		keepAccStable := func() bool {
			return keepAcc() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			accUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateAccLoading, keepAcc, true)
		if keepAcc() {
			wsUpdateErr(updateAccErr, keepAccStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepAcc() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						accUnlocks.runUpTo(seq)
						wsUpdateBool(updateAccLoading, keepAcc, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(accDoneSeqRef.Current, seq)
						updateAccDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepAccStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(accDoneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "acc", seq, false)
						updateAccDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepAccStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateAccRollbackResync, keepAcc, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepAccStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := accessv1connect.NewAccessServiceClient(cli.Conn()).List(ctx, &accessv1.ListRequest{Profile: reqProfile})
			if !keepAccStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateAccErr, keepAccStable, msg, unimpl)
				loadFailed = true
				return
			}
			updateAccResp(func(cur *accessv1.ListResponse) *accessv1.ListResponse {
				if !keepAccStable() {
					return cur
				}
				return resp
			})
			wsUpdateErr(updateAccErr, keepAccStable, "", false)
			loadOK = true
		}()
		return seq
	}

	accScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			accUnlocks.clear()
			accSeqRef.Current.Add(1)
			setAccResp(nil)
			wsUpdateErr(updateAccErr, nil, "", false)
			setAccLoading(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
			setPairCode("")
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateAccRollbackResync, nil, false)
		reloadAccess(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if accScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !accRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if accRollbackResync || (rollbackChanged && ((accResp == nil && accErr == "") || accLoading)) {
			wsUpdateBool(updateAccRollbackResync, nil, false)
			reloadAccess(0)
		}
		return nil
	}, rollbackSeq, accRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if accLoading || (p.app.Client() != nil && accResp == nil && accErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("ws-pair-code")
		}
		return nil
	}, p.focusSeq, accLoading, accResp, accErr, uiModalOpen)

	approveCode := func(originID string) {
		if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
			return
		}
		submittedCode := pairCode
		code := strings.TrimSpace(submittedCode)
		if code == "" {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			wsNotifyOffline(p.app, "Pairing")
			return
		}
		profGen, mounted := gate.current()
		if !mounted {
			return
		}
		unlock, ok := busy.tryLock("pair:code", "approve")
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
			if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Approve(ctx, &accessv1.ApproveRequest{
				Profile: reqProfile, Code: code,
			}); err != nil {
				if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
					p.app.Notify("error", "Pairing", state.ErrorMessage(err))
				}
				return
			}
			if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
				p.app.Notify("success", "Pairing", "Approved pairing code.")
				updatePairCode(func(cur string) string {
					if !gate.valid(profGen) || cur != submittedCode {
						return cur
					}
					return ""
				})
				if reloadAccess(profGen, unlock) > 0 {
					handedOff = true
				}
				if focusEpoch.canFocus(startEpoch) {
					setPendingFocus(&wsPendingFocus{
						target: "ws-pair-code",
					})
				}
			} else {
				wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
			}
		}()
	}

	var accItems []m.Node
	pairCodeBusy := busy.has("pair:code")
	accItems = append(accItems, m.HStack(
		m.Input(m.InputProps{
			ID: "ws-pair-code", Value: &pairCode, Placeholder: "Pairing code…",
			Rounded: m.RadiusNone, OnChange: setPairCode, OnSubmit: func(string) { approveCode("ws-pair-code") },
			Style: formInputStyle(th).Grow(1).MinW(0),
		}),
		uiBtnLoading("ws-pair-go", "Approve", m.ButtonSolid, m.RolePrimary, pairCodeBusy || strings.TrimSpace(pairCode) == "", pairCodeBusy, func() { approveCode("ws-pair-go") }),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ws-acc-code-row"))

	pending := accResp.GetPending()
	approved := accResp.GetApproved()
	blocked := accResp.GetBlocked()
	accGap := L.GapBlock

	accEmptyMsg := wsOfflineEmpty(p.app, "No access lists")
	if accResp == nil {
		accItems = append(accItems, wsKeyNode("ws-acc-err", wsEmptyOrErr(th, accLoading, "Loading access lists…", accErr, accUnimpl, accEmptyMsg)))
	} else {
		if accErr != "" {
			accItems = append(accItems, wsKeyNode("ws-acc-err", wsEmptyOrErr(th, false, "", accErr, accUnimpl, "")))
		}
		waitLbl := microLabel(th, wsMicroCountLabel("Waiting approval", len(pending)))
		if len(pending) == 0 {
			accItems = append(accItems, m.VStack(
				waitLbl,
				m.Text("None pending", m.NewStyle().FGColor(th.FGSecondary)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-acc-wait"))
		} else {
			waitCards := make([]m.Node, 0, len(pending))
			for _, item := range pending {
				pr := item
				pid, plat := pr.GetId(), pr.GetPlatform()
				who := cmp.Or(state.CleanText(pr.GetName()), pr.GetUser(), pid)
				asked := wsFormatTime(pr.GetAsked())
				pairMeta := "ID: " + pr.GetUser()
				if asked != "" {
					pairMeta += " · " + asked
				}
				pairScope := "pair:" + plat + ":" + pid
				pairBusy := busy.has(pairScope)
				waitCards = append(waitCards, wsKeyed("pair-"+plat+"-"+pid, cardBoxColored(L, th, th.Warning, true,
					m.HStack(
						m.Text(who, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
						statusTag(th, cmp.Or(wsCleanLabel(plat), "Shared"), th.Primary),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					m.Text(pairMeta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
					wsCardActionRow(L,
						uiBtnLoading("ws-p-app-"+plat+"-"+pid, "Approve", m.ButtonSolid, m.RolePrimary, pairBusy, busy.is(pairScope, "approve"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Access")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(pairScope, "approve")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-p-app-" + plat + "-" + pid)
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
								if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Approve(ctx, &accessv1.ApproveRequest{
									Profile: reqProfile, Platform: plat, Id: pid,
								}); err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Access", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									waitSeq := reloadAccess(profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-acc-scroll",
												waitKey:       "acc",
												waitSeq:       waitSeq,
												waitBusyScope: pairScope,
											})
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						}),
						uiBtnLoading("ws-p-deny-"+plat+"-"+pid, "Deny", m.ButtonText, m.RoleDefault, pairBusy, busy.is(pairScope, "deny"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Access")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(pairScope, "deny")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-p-deny-" + plat + "-" + pid)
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
								if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Deny(ctx, &accessv1.DenyRequest{
									Profile: reqProfile, Platform: plat, Id: pid, Block: false,
								}); err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Access", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									waitSeq := reloadAccess(profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-acc-scroll",
												waitKey:       "acc",
												waitSeq:       waitSeq,
												waitBusyScope: pairScope,
											})
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						}),
						uiBtnLoading("ws-p-blk-"+plat+"-"+pid, "Block", m.ButtonText, m.RoleDanger, pairBusy, busy.is(pairScope, "block"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Access")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(pairScope, "block")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-p-blk-" + plat + "-" + pid)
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
								if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Deny(ctx, &accessv1.DenyRequest{
									Profile: reqProfile, Platform: plat, Id: pid, Block: true,
								}); err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Access", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									waitSeq := reloadAccess(profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-acc-scroll",
												waitKey:       "acc",
												waitSeq:       waitSeq,
												waitBusyScope: pairScope,
											})
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						}),
					),
				)))
			}
			accItems = append(accItems, wsKeyNode("ws-acc-wait", editorialSection(L, waitLbl,
				m.VStack(waitCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			)))
		}

		apprLbl := microLabel(th, wsMicroCountLabel("Approved", len(approved)))
		if len(approved) == 0 {
			accItems = append(accItems, m.Divider().Key("ws-acc-appr-div"), m.VStack(
				apprLbl,
				m.Text("No approved users", m.NewStyle().FGColor(th.FGSecondary)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-acc-appr"))
		} else {
			apprList := make([]m.Node, 0, len(approved))
			for _, item := range approved {
				u := item
				plat, uid := u.GetPlatform(), u.GetUser()
				platLbl := cmp.Or(wsCleanLabel(plat), "Shared")
				who := cmp.Or(state.CleanText(u.GetName()), uid)
				uScope := "acc:" + plat + ":" + uid
				uBusy := busy.has(uScope)
				apprList = append(apprList, m.HStack(
					m.VStack(
						m.Text(who, m.NewStyle().FGColor(th.FG).Bold().Truncate()),
						m.Text(platLbl+" · "+uid, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
					).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
					m.HStack(
						uiBtnLoading("ws-u-rev-"+plat+"-"+uid, "Revoke", m.ButtonText, m.RolePrimary, uBusy, busy.is(uScope, "revoke"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Access")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(uScope, "revoke")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-u-rev-" + plat + "-" + uid)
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
								resp, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Revoke(ctx, &accessv1.PersonRequest{
									Profile: reqProfile, Platform: plat, User: uid,
								})
								if err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Access", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									if still := state.CleanText(resp.GetStill()); still != "" {
										p.app.Notify("warning", "Access", still)
									} else {
										p.app.Notify("success", "Access", "Access revoked for "+who+".")
									}
									waitSeq := reloadAccess(profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-acc-scroll",
												waitKey:       "acc",
												waitSeq:       waitSeq,
												waitBusyScope: uScope,
											})
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						}),
						uiBtnLoading("ws-u-blk-"+plat+"-"+uid, "Block", m.ButtonText, m.RoleDanger, uBusy, busy.is(uScope, "block"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Access")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(uScope, "block")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-u-blk-" + plat + "-" + uid)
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
								if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Block(ctx, &accessv1.PersonRequest{
									Profile: reqProfile, Platform: plat, User: uid, Name: u.GetName(),
								}); err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Access", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									waitSeq := reloadAccess(profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-acc-scroll",
												waitKey:       "acc",
												waitSeq:       waitSeq,
												waitBusyScope: uScope,
											})
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						}),
					).Gap(L.GapCol).Style(m.NewStyle().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("appr-"+plat+"-"+uid))
			}
			accItems = append(accItems, m.Divider().Key("ws-acc-appr-div"), wsKeyNode("ws-acc-appr", editorialSection(L, apprLbl,
				m.VStack(apprList...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			)))
		}

		blkLbl := microLabel(th, wsMicroCountLabel("Blocked", len(blocked)))
		if len(blocked) == 0 {
			accItems = append(accItems, m.Divider().Key("ws-acc-blk-div"), m.VStack(
				blkLbl,
				m.Text("No blocked users", m.NewStyle().FGColor(th.FGSecondary)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-acc-blk"))
		} else {
			blkList := make([]m.Node, 0, len(blocked))
			for _, item := range blocked {
				u := item
				plat, uid := u.GetPlatform(), u.GetUser()
				platLbl := cmp.Or(wsCleanLabel(plat), "Shared")
				who := cmp.Or(state.CleanText(u.GetName()), uid)
				bScope := "acc:" + plat + ":" + uid
				blkList = append(blkList, m.HStack(
					m.Text(who+" ("+platLbl+")", m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					uiBtnLoading("ws-u-unb-"+plat+"-"+uid, "Unblock", m.ButtonText, m.RolePrimary, busy.has(bScope), busy.is(bScope, "unblock"), func() {
						if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							wsNotifyOffline(p.app, "Access")
							return
						}
						profGen, mounted := gate.current()
						if !mounted {
							return
						}
						unlock, ok := busy.tryLock(bScope, "unblock")
						if !ok {
							return
						}
						startEpoch := focusEpoch.capture("ws-u-unb-" + plat + "-" + uid)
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
							if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Unblock(ctx, &accessv1.PersonRequest{
								Profile: reqProfile, Platform: plat, User: uid,
							}); err != nil {
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									p.app.Notify("error", "Access", state.ErrorMessage(err))
								}
								return
							}
							if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
								waitSeq := reloadAccess(profGen, unlock)
								if waitSeq > 0 {
									handedOff = true
									if focusEpoch.canFocus(startEpoch) {
										setPendingFocus(&wsPendingFocus{
											target:        "ws-acc-scroll",
											waitKey:       "acc",
											waitSeq:       waitSeq,
											waitBusyScope: bScope,
										})
									}
								}
							} else {
								wsMarkMutationRollbackResync(updateAccRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
							}
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("blk-"+plat+"-"+uid))
			}
			accItems = append(accItems, m.Divider().Key("ws-acc-blk-div"), wsKeyNode("ws-acc-blk", editorialSection(L, blkLbl, blkList...)))
		}
	}

	accW := effW
	if accW <= 0 || accW > L.MaxFormW {
		accW = L.MaxFormW
	}
	accErrW := max(24, accW-2*L.PaneX)
	const accChrome = 7
	accEst := 2 + accGap
	if accResp == nil {
		if !accLoading && accErr != "" {
			accEst += wsModalWrappedRows(accErr, accErrW)
		} else if !accLoading {
			accEst += wsModalWrappedRows(accEmptyMsg, accErrW)
		} else {
			accEst++
		}
	} else {
		if accErr != "" {
			accEst += wsModalWrappedRows(accErr, accErrW) + accGap
		}
		if len(pending) == 0 {
			accEst += 2
		} else {
			accEst += 2 + len(pending)*6 + (len(pending)-1)*L.GapBlock
		}
		if len(approved) == 0 {
			accEst += 1 + accGap*2 + 2
		} else {
			accEst += 1 + accGap*2 + 2 + len(approved)*2 + (len(approved)-1)*L.GapBlock
		}
		if len(blocked) == 0 {
			accEst += 1 + accGap*2 + 2
		} else {
			accEst += 1 + accGap*2 + 2 + len(blocked)
		}
	}
	accScrolls := wsWillScroll(win.H, accChrome, accEst)
	accBody := m.VStack(accItems...).Gap(accGap).Style(
		m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(1, wsScrollRightPad(L, accScrolls, 0), 0, L.PaneX),
	)
	useWsScrollFocusRescue(c, focusEpoch, "ws-acc-scroll", accScrolls, uiModalOpen, func() string {
		return "ws-pair-code"
	})

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "acc" {
			if pf.waitSeq > 0 {
				if accDone.ok < pf.waitSeq {
					if accDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if accDoneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if accLoading {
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
		if target == "ws-acc-scroll" && !accScrolls {
			target = "ws-pair-code"
		}
		appHandle.SetFocus(target)
		return nil
	}, accLoading, accResp, accErr, accScrolls, busy.tick, accDone.tick, uiModalOpen)

	title := "Pairing"
	if len(pending) > 0 {
		title = fmt.Sprintf("Pairing (%d pending)", len(pending))
	}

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
		paneHeader(L, th, wsPaneTitle(th, title), refreshBtn("ws-acc-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Pairing")
				return
			}
			reloadAccess(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-acc-scroll", accScrolls), Focusable: accScrolls,
			HandleRef: accScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, accBody)),
	)
})

// =============================================================================
// Channels: Rooms
// =============================================================================

var wsRoomsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	rmDone, updateRmDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateRmDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	roomsResp, updateRoomsResp := m.UseUpdater(c, (*roomsv1.ListResponse)(nil))
	setRoomsResp := func(v *roomsv1.ListResponse) {
		updateRoomsResp(func(*roomsv1.ListResponse) *roomsv1.ListResponse { return v })
	}
	loadingState, updateLoading := m.UseUpdater(c, wsBoolState{})
	loading := loadingState.val
	setLoading := func(v bool) { wsUpdateBool(updateLoading, nil, v) }
	roomsErrState, updateRoomsErr := m.UseUpdater(c, wsErrState{})
	roomsErr, roomsUnimpl := roomsErrState.err, roomsErrState.unimpl
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	roomsUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	roomsRollbackResyncState, updateRoomsRollbackResync := m.UseUpdater(c, wsBoolState{})
	roomsRollbackResync := roomsRollbackResyncState.val
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	roomsScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, roomsScrollRef, p.profile, profileSwitchSeq)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			roomsUnlocks.clear()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadRooms := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepRooms := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepRooms() {
				roomsUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateLoading, keepRooms, false)
			wsUpdateBool(updateRoomsRollbackResync, keepRooms, false)
			if keepRooms() {
				wsUpdateErr(updateRoomsErr, keepRooms, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "rooms", seq, false)
				updateRmDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepRooms() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				roomsUnlocks.runUpTo(seq)
				wsUpdateBool(updateLoading, keepRooms, false)
				wsUpdateBool(updateRoomsRollbackResync, keepRooms, true)
			}
			return 0
		}
		keepRoomsStable := func() bool {
			return keepRooms() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			roomsUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateLoading, keepRooms, true)
		if keepRooms() {
			wsUpdateErr(updateRoomsErr, keepRoomsStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepRooms() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						roomsUnlocks.runUpTo(seq)
						wsUpdateBool(updateLoading, keepRooms, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateRmDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepRoomsStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "rooms", seq, false)
						updateRmDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepRoomsStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateRoomsRollbackResync, keepRooms, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepRoomsStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			rr, err := roomsv1connect.NewRoomsServiceClient(cli.Conn()).List(ctx, &roomsv1.ListRequest{Profile: reqProfile, Limit: 40})
			if !keepRoomsStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateRoomsErr, keepRoomsStable, msg, unimpl)
				loadFailed = true
				return
			}
			updateRoomsResp(func(cur *roomsv1.ListResponse) *roomsv1.ListResponse {
				if !keepRoomsStable() {
					return cur
				}
				return rr
			})
			wsUpdateErr(updateRoomsErr, keepRoomsStable, "", false)
			loadOK = true
		}()
		return seq
	}

	roomsScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			roomsUnlocks.clear()
			seqRef.Current.Add(1)
			setRoomsResp(nil)
			wsUpdateErr(updateRoomsErr, nil, "", false)
			setLoading(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateRoomsRollbackResync, nil, false)
		reloadRooms(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if roomsScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !roomsRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if roomsRollbackResync || (rollbackChanged && ((roomsResp == nil && roomsErr == "") || loading)) {
			wsUpdateBool(updateRoomsRollbackResync, nil, false)
			reloadRooms(0)
		}
		return nil
	}, rollbackSeq, roomsRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	const roomsChrome = 7
	roomsW := p.paneW
	if roomsW <= 0 {
		roomsW = win.W
	}
	if roomsW <= 0 || roomsW > L.MaxFormW {
		roomsW = L.MaxFormW
	}
	roomsErrW := max(24, roomsW-2*L.PaneX)
	roomCardInnerW := max(20, roomsErrW-2*L.CardX-2)

	roomsOffline := wsOffline(p.app)
	rooms := roomsResp.GetRooms()
	firstRoomBtn := ""
	roomCardsH := 0
	var items []m.Node
	if len(rooms) == 0 {
		if loading || roomsErr != "" || roomsOffline {
			items = append(items, wsKeyNode("ws-rm-empty", wsEmptyOrErr(th, loading, "Loading rooms…", roomsErr, roomsUnimpl, wsOfflineEmpty(p.app, "No rooms"))))
		} else {
			items = append(items, m.VStack(
				m.Text("No rooms", m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.Text("Multi-agent rooms appear here when you create or join a shared room.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-rm-empty"))
		}
	} else {
		if roomsErr != "" {
			items = append(items, wsKeyNode("ws-rm-err", wsEmptyOrErr(th, false, "", roomsErr, roomsUnimpl, "")))
		}
		for _, item := range rooms {
			rm := item
			rid := rm.GetId()
			st := rm.GetStatus()
			var memNames []string
			for _, mem := range rm.GetMembers() {
				lbl := cmp.Or(mem.GetHandle(), mem.GetName(), mem.GetProfile())
				if lbl != "" {
					memNames = append(memNames, "@"+strings.TrimPrefix(lbl, "@"))
				}
			}
			stLbl, stCol := "Idle", th.FGSecondary
			if st != nil {
				switch {
				case st.GetError() != "":
					stLbl, stCol = "Error", th.Error
				case st.GetBlocked() || st.GetStalled():
					stLbl, stCol = "Blocked", th.Warning
				case st.GetWaiting() > 0:
					stLbl, stCol = "Waiting", th.Warning
				case st.GetRunning() || st.GetWorking():
					stLbl, stCol = "Running", th.Primary
				}
			}
			if rm.GetReplica() {
				stLbl += " · Replica"
			}
			lines := []m.Node{
				m.HStack(
					m.Text(cmp.Or(state.CleanText(rm.GetName()), rid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, stLbl, stCol),
					func() m.Node {
						if st != nil && (st.GetRunning() || st.GetWorking()) {
							rmScope := "room:" + rid
							if !busy.has(rmScope) && firstRoomBtn == "" {
								firstRoomBtn = "ws-rm-stop-" + rid
							}
							return uiBtnLoading("ws-rm-stop-"+rid, "Stop", m.ButtonText, m.RoleDanger, busy.has(rmScope), busy.is(rmScope, "stop"), func() {
								if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
									return
								}
								cli := p.app.Client()
								if cli == nil {
									wsNotifyOffline(p.app, "Rooms")
									return
								}
								profGen, mounted := gate.current()
								if !mounted {
									return
								}
								unlock, ok := busy.tryLock(rmScope, "stop")
								if !ok {
									return
								}
								startEpoch := focusEpoch.capture("ws-rm-stop-" + rid)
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
									if _, err := roomsv1connect.NewRoomsServiceClient(cli.Conn()).Stop(ctx, &roomsv1.StopRequest{
										Profile: reqProfile, Room: rid,
									}); err != nil {
										if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
											p.app.Notify("error", "Rooms", state.ErrorMessage(err))
										}
										return
									}
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										waitSeq := reloadRooms(profGen, unlock)
										if waitSeq > 0 {
											handedOff = true
											if focusEpoch.canFocus(startEpoch) {
												setPendingFocus(&wsPendingFocus{
													target:        "ws-rooms-scroll",
													waitKey:       "rooms",
													waitSeq:       waitSeq,
													waitBusyScope: rmScope,
												})
											}
										}
									} else {
										wsMarkMutationRollbackResync(updateRoomsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
									}
								}()
							})
						}
						return nil
					}(),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text("Members: "+cmp.Or(strings.Join(memNames, ", "), "none"), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			roomCardH := 2 + 1 + 1
			if len(rm.GetShares()) > 0 {
				roomCardH++
				lines = append(lines, m.Text("Shared with "+wsPlural(len(rm.GetShares()), "peer", "peers"), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			}
			if st != nil {
				if errTxt := state.CleanText(st.GetError()); errTxt != "" {
					roomCardH += wsModalWrappedRows(errTxt, roomCardInnerW)
					lines = append(lines, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				}
				if wait := st.GetWaiting(); wait > 0 {
					waitTxt := wsPlural(int(wait), "item waiting", "items waiting")
					roomCardH += wsModalWrappedRows(waitTxt, roomCardInnerW)
					lines = append(lines, m.Text(waitTxt, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				}
			}
			roomCardsH += roomCardH
			items = append(items, wsKeyed("room-"+rid, cardBox(L, th, true, lines...)))
		}
	}

	estRows := 2
	if len(rooms) == 0 {
		if !loading && roomsErr != "" {
			estRows += wsModalWrappedRows(roomsErr, roomsErrW)
		} else if loading {
			estRows++
		} else if roomsOffline {
			estRows += wsModalWrappedRows(wsNotConnectedMsg, roomsErrW)
		} else {
			estRows += 1 + wsModalWrappedRows("Multi-agent rooms appear here when you create or join a shared room.", roomsErrW)
		}
	} else {
		if roomsErr != "" {
			estRows += wsModalWrappedRows(roomsErr, roomsErrW) + L.GapBlock
		}
		estRows += roomCardsH + max(0, len(rooms)-1)*L.GapBlock
	}
	scrolls := wsWillScroll(win.H, roomsChrome, estRows)
	roomsPrimaryFocus := func() string {
		if scrolls {
			return "ws-rooms-scroll"
		}
		if firstRoomBtn != "" {
			return firstRoomBtn
		}
		return "ws-rooms-ref"
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-rooms-scroll", scrolls, uiModalOpen, roomsPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if loading || (p.app.Client() != nil && roomsResp == nil && roomsErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(roomsPrimaryFocus())
		}
		return nil
	}, p.focusSeq, loading, roomsResp, roomsErr, scrolls, firstRoomBtn, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "rooms" {
			if pf.waitSeq > 0 {
				if rmDone.ok < pf.waitSeq {
					if rmDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if loading {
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
		if target == "ws-rooms-scroll" && !scrolls {
			target = roomsPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, loading, roomsResp, scrolls, firstRoomBtn, busy.tick, rmDone.tick, uiModalOpen)

	title := wsMicroCountLabel("Rooms", len(rooms))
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
		paneHeader(L, th, wsPaneTitle(th, title), refreshBtn("ws-rooms-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Rooms")
				return
			}
			reloadRooms(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-rooms-scroll", scrolls), Focusable: scrolls,
			HandleRef: roomsScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, scrolls, 0, items...))),
	)
})

// =============================================================================
// Channels: Bots
// =============================================================================

var wsBotsComp = m.Component(func(c *m.Ctx, p wsDestProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	L := p.layout

	botDone, updateBotDone := m.UseUpdater(c, wsLoadDoneSeq{})
	busy := useWsBusy(c)
	focusEpoch := useWsFocusEpoch(c)
	pendingActionFocusRef := m.UseRef(c, &atomic.Pointer[wsPendingFocus]{})
	setPendingFocus := func(pf *wsPendingFocus) {
		pendingActionFocusRef.Current.Store(pf)
		updateBotDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
			d.tick++
			return d
		})
	}

	botsResp, updateBotsResp := m.UseUpdater(c, (*botsv1.RosterResponse)(nil))
	setBotsResp := func(v *botsv1.RosterResponse) {
		updateBotsResp(func(*botsv1.RosterResponse) *botsv1.RosterResponse { return v })
	}
	loadingState, updateLoading := m.UseUpdater(c, wsBoolState{})
	loading := loadingState.val
	setLoading := func(v bool) { wsUpdateBool(updateLoading, nil, v) }
	botsErrState, updateBotsErr := m.UseUpdater(c, wsErrState{})
	botsErr, botsUnimpl := botsErrState.err, botsErrState.unimpl
	seqRef := m.UseRef(c, &atomic.Uint64{})
	doneSeqRef := m.UseRef(c, &atomic.Uint64{})
	botsUnlocks := m.UseRef(c, &wsSeqUnlockQueue{}).Current
	botsRollbackResyncState, updateBotsRollbackResync := m.UseUpdater(c, wsBoolState{})
	botsRollbackResync := botsRollbackResyncState.val
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	focusSeqWaitingRef := m.UseRef(c, uint64(0))
	lastProfileRef := m.UseRef(c, p.profile)
	profileSwitchSeq := useWsProfileSwitchSeq(c, p.app)
	lastProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	rollbackSeq := useWsSwitchRollbackSeq(c, p.app)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	lastLinkRevRef := m.UseRef(c, p.linkRev)
	botsScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	useWsScrollReset(c, botsScrollRef, p.profile, profileSwitchSeq)
	gate := m.UseRef(c, &wsTabGate{mounted: true, gen: 1}).Current

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			gate.unmount()
			busy.tracker.clearAll()
			botsUnlocks.clear()
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	reloadBots := func(expectedGen uint64, onDone ...func()) uint64 {
		profGen, seq, ok := gate.begin(expectedGen, seqRef.Current)
		if !ok {
			return 0
		}
		keepBots := func() bool {
			return seqRef.Current.Load() == seq && gate.valid(profGen)
		}
		cli := p.app.Client()
		if cli == nil {
			if keepBots() {
				botsUnlocks.runUpTo(seq)
			}
			wsUpdateBool(updateLoading, keepBots, false)
			wsUpdateBool(updateBotsRollbackResync, keepBots, false)
			if keepBots() {
				wsUpdateErr(updateBotsErr, keepBots, "", false)
				wsStoreMaxU64(doneSeqRef.Current, seq)
				wsClearPendingFocusWait(pendingActionFocusRef.Current, "bots", seq, false)
				updateBotDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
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
			if keepBots() && wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
				botsUnlocks.runUpTo(seq)
				wsUpdateBool(updateLoading, keepBots, false)
				wsUpdateBool(updateBotsRollbackResync, keepBots, true)
			}
			return 0
		}
		keepBotsStable := func() bool {
			return keepBots() && wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
		}
		for _, fn := range onDone {
			botsUnlocks.add(seq, fn)
		}
		wsUpdateBool(updateLoading, keepBots, true)
		if keepBots() {
			wsUpdateErr(updateBotsErr, keepBotsStable, "", false)
		}
		go func() {
			loadOK := false
			loadFailed := false
			defer func() {
				if keepBots() {
					abortedForSwitch := !wsLoadProfileCurrent(p.app, reqProfile, reqSwitchSeq, startRollbackSeq)
					if !abortedForSwitch || wsCommittedProfileMatches(p.app, reqProfile, reqSwitchSeq) {
						botsUnlocks.runUpTo(seq)
						wsUpdateBool(updateLoading, keepBots, false)
					}
					if !abortedForSwitch && loadOK {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						updateBotDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepBotsStable() {
								return d
							}
							if seq > d.ok {
								d.ok = seq
							}
							d.tick++
							return d
						})
					} else if !abortedForSwitch && loadFailed {
						wsStoreMaxU64(doneSeqRef.Current, seq)
						wsClearPendingFocusWait(pendingActionFocusRef.Current, "bots", seq, false)
						updateBotDone(func(d wsLoadDoneSeq) wsLoadDoneSeq {
							if !keepBotsStable() {
								return d
							}
							if seq > d.err {
								d.err = seq
							}
							d.tick++
							return d
						})
					}
					wsSetRollbackResync(updateBotsRollbackResync, keepBots, p.app, reqProfile, reqSwitchSeq, startRollbackSeq, !abortedForSwitch && (loadOK || loadFailed))
				}
			}()
			if !keepBotsStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			br, err := botsv1connect.NewBotsServiceClient(cli.Conn()).Roster(ctx, &botsv1.RosterRequest{Profile: reqProfile})
			if !keepBotsStable() {
				return
			}
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				wsUpdateErr(updateBotsErr, keepBotsStable, msg, unimpl)
				loadFailed = true
				return
			}
			updateBotsResp(func(cur *botsv1.RosterResponse) *botsv1.RosterResponse {
				if !keepBotsStable() {
					return cur
				}
				return br
			})
			wsUpdateErr(updateBotsErr, keepBotsStable, "", false)
			loadOK = true
		}()
		return seq
	}

	botsScopeResetPending := lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq || lastLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			lastProfileRef.Current = p.profile
			lastProfileSwitchSeqRef.Current = profileSwitchSeq
			gate.bumpGen()
			busy.reset()
			botsUnlocks.clear()
			seqRef.Current.Add(1)
			setBotsResp(nil)
			wsUpdateErr(updateBotsErr, nil, "", false)
			setLoading(false)
			pendingActionFocusRef.Current.Store(nil)
			focusEpoch.invalidate()
		}
		lastLinkRevRef.Current = p.linkRev
		lastRollbackSeqRef.Current = rollbackSeq
		wsUpdateBool(updateBotsRollbackResync, nil, false)
		reloadBots(0)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		if botsScopeResetPending || lastProfileRef.Current != p.profile || lastProfileSwitchSeqRef.Current != profileSwitchSeq {
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if !rollbackChanged && !botsRollbackResync {
			return nil
		}
		if p.app.Client() == nil || !wsProfileSeqCurrent(p.app, p.profile, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if botsRollbackResync || (rollbackChanged && ((botsResp == nil && botsErr == "") || loading)) {
			wsUpdateBool(updateBotsRollbackResync, nil, false)
			reloadBots(0)
		}
		return nil
	}, rollbackSeq, botsRollbackResync, p.profile, profileSwitchSeq, p.linkRev)

	bots := botsResp.GetBots()
	firstBotBtn := ""
	botCardsH := 0
	items := make([]m.Node, 0, len(bots)+3)
	if len(bots) > 0 && botsErr != "" {
		items = append(items, wsKeyNode("ws-bot-err", wsEmptyOrErr(th, false, "", botsErr, botsUnimpl, "")))
	}
	for _, item := range bots {
		bt := item
		handle := cmp.Or(bt.GetHandle(), bt.GetName(), bt.GetProfile())
		cleanHandle := strings.TrimPrefix(strings.TrimSpace(handle), "@")
		title := cmp.Or(state.CleanText(bt.GetTitle()), state.CleanText(bt.GetName()), "@"+cleanHandle)
		dotFG := th.FGSecondary
		stLbl := "Ready"
		pausedTS := bt.GetStanding().GetPaused()
		paused := pausedTS != nil && pausedTS.IsValid() && pausedTS.AsTime().After(time.Now())
		chatState := strings.ToLower(strings.TrimSpace(bt.GetChat().GetState()))
		switch {
		case paused:
			dotFG, stLbl = th.Warning, "Paused"
		case chatState == "waiting_approval":
			dotFG, stLbl = th.Warning, "Waiting approval"
		case chatState == "waiting_clarify":
			dotFG, stLbl = th.Warning, "Waiting reply"
		case chatState == "paused":
			dotFG, stLbl = th.Warning, "Paused"
		case chatState == "working" || bt.GetChat().GetBusy() || bt.GetStanding().GetRunning() > 0:
			dotFG, stLbl = th.Primary, "Busy"
		case bt.Online != nil && !*bt.Online:
			dotFG, stLbl = th.FGSecondary, "Offline"
		case bt.Online != nil && *bt.Online:
			dotFG, stLbl = th.Success, "Online"
		case bt.GetPeer() != "":
			dotFG, stLbl = th.Primary, "Peer"
		case bt.GetLink() != "":
			dotFG, stLbl = th.FGSecondary, "Relayed"
		default:
			dotFG, stLbl = th.Success, "Local"
		}
		meta := "@" + cleanHandle
		if role := state.CleanText(bt.GetRole()); role != "" {
			meta += " · " + role
		}
		if lk := state.CleanText(cmp.Or(bt.GetLinkLabel(), bt.GetPeer())); lk != "" {
			meta += " · " + lk
		}
		if q := bt.GetStanding().GetQueued(); q > 0 {
			meta += fmt.Sprintf(" · %d queued", q)
		}
		if paused && chatState != "" && chatState != "idle" && chatState != "paused" {
			meta += " · " + wsCleanLabel(chatState)
		}
		botDotGlyph := "●"
		if dotFG == th.FGSecondary {
			botDotGlyph = "◦"
		}
		botKey := fmt.Sprintf("%s-%s-%s", handle, bt.GetPeer(), bt.GetLink())
		bLines := []m.Node{
			m.HStack(
				m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusDot(th, botDotGlyph, stLbl, dotFG, dotFG, m.Color{}),
				func() m.Node {
					if paused {
						botScope := "bot:" + botKey
						if !busy.has(botScope) && firstBotBtn == "" {
							firstBotBtn = "ws-bot-unp-" + botKey
						}
						return uiBtnLoading("ws-bot-unp-"+botKey, "Unpause", m.ButtonText, m.RolePrimary, busy.has(botScope), busy.is(botScope, "unpause"), func() {
							if !wsProfileCurrent(p.app, p.profile, profileSwitchSeq, lastProfileRef.Current, lastProfileSwitchSeqRef.Current) {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								wsNotifyOffline(p.app, "Bots")
								return
							}
							profGen, mounted := gate.current()
							if !mounted {
								return
							}
							unlock, ok := busy.tryLock(botScope, "unpause")
							if !ok {
								return
							}
							startEpoch := focusEpoch.capture("ws-bot-unp-" + botKey)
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
								if _, err := botsv1connect.NewBotsServiceClient(cli.Conn()).Unpause(ctx, &botsv1.UnpauseRequest{
									Profile: reqProfile, Bot: handle,
								}); err != nil {
									if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
										p.app.Notify("error", "Bots", state.ErrorMessage(err))
									}
									return
								}
								if gate.validProfile(profGen, p.app, reqProfile, reqSwitchSeq) {
									waitSeq := reloadBots(profGen, unlock)
									if waitSeq > 0 {
										handedOff = true
										if focusEpoch.canFocus(startEpoch) {
											setPendingFocus(&wsPendingFocus{
												target:        "ws-bots-scroll",
												waitKey:       "bots",
												waitSeq:       waitSeq,
												waitBusyScope: botScope,
											})
										}
									}
								} else {
									wsMarkMutationRollbackResync(updateBotsRollbackResync, gate, profGen, p.app, reqProfile, reqSwitchSeq)
								}
							}()
						})
					}
					return nil
				}(),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		}
		if paused {
			if untilTxt := wsFormatTime(pausedTS); untilTxt != "" {
				bLines = append(bLines, m.Text("Paused until "+untilTxt, m.NewStyle().FGColor(th.Warning).Truncate()))
			}
		}
		if work := wsOneLineSummary(cmp.Or(bt.GetStanding().GetWorking(), bt.GetChat().GetPreview(), bt.GetDescription())); work != "" {
			bLines = append(bLines, m.Text(work, m.NewStyle().FGColor(th.FG).Truncate()))
		}
		botCardsH += 2 + len(bLines)
		items = append(items, wsKeyed("bot-"+botKey, cardBox(L, th, true, bLines...)))
	}

	var unreachedNode m.Node
	unreachedText := ""
	if un := botsResp.GetUnreached(); len(un) > 0 {
		var peers []string
		for _, u := range un {
			entry := state.CleanText(u.GetPeer())
			if why := state.CleanText(u.GetWhy()); why != "" {
				entry += " (" + why + ")"
			}
			if entry != "" {
				peers = append(peers, entry)
			}
		}
		if len(peers) > 0 {
			unreachedText = "Unreached peers: " + strings.Join(peers, "; ")
			unreachedNode = m.Text(unreachedText, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("ws-bot-unreached")
		}
	}
	botsOffline := wsOffline(p.app)
	const botsEmptyDesc = "Configured agent handles and peer bots appear here once registered."
	if len(items) == 0 {
		if loading || botsErr != "" || botsOffline {
			items = append(items, wsKeyNode("ws-bot-empty", wsEmptyOrErr(th, loading, "Loading bot roster…", botsErr, botsUnimpl, wsOfflineEmpty(p.app, "No bots"))))
		} else {
			items = append(items, m.VStack(
				m.Text("No bots", m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.Text(botsEmptyDesc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("ws-bot-empty"))
		}
	}
	if unreachedNode != nil {
		items = append(items, unreachedNode)
	}

	const botsChrome = 7
	botsW := p.paneW
	if botsW <= 0 {
		botsW = win.W
	}
	if botsW <= 0 || botsW > L.MaxFormW {
		botsW = L.MaxFormW
	}
	botsErrW := max(24, botsW-2*L.PaneX)
	estRows := 2
	if len(bots) == 0 {
		if !loading && botsErr != "" {
			estRows += wsModalWrappedRows(botsErr, botsErrW)
		} else if loading {
			estRows++
		} else if botsOffline {
			estRows += wsModalWrappedRows(wsNotConnectedMsg, botsErrW)
		} else {
			estRows += 1 + wsModalWrappedRows(botsEmptyDesc, botsErrW)
		}
		if unreachedText != "" {
			estRows += wsModalWrappedRows(unreachedText, botsErrW) + L.GapBlock
		}
	} else {
		if botsErr != "" {
			estRows += wsModalWrappedRows(botsErr, botsErrW) + L.GapBlock
		}
		estRows += botCardsH + max(0, len(bots)-1)*L.GapBlock
		if unreachedText != "" {
			estRows += wsModalWrappedRows(unreachedText, botsErrW) + L.GapBlock
		}
	}
	scrolls := wsWillScroll(win.H, botsChrome, estRows)
	botsPrimaryFocus := func() string {
		if scrolls {
			return "ws-bots-scroll"
		}
		if firstBotBtn != "" {
			return firstBotBtn
		}
		return "ws-bots-ref"
	}
	useWsScrollFocusRescue(c, focusEpoch, "ws-bots-scroll", scrolls, uiModalOpen, botsPrimaryFocus)

	m.UseEffect(c, func() m.Cleanup {
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		if anyUIModalOpen() {
			return nil
		}
		if loading || (p.app.Client() != nil && botsResp == nil && botsErr == "") {
			focusSeqWaitingRef.Current = p.focusSeq
			return nil
		}
		focusSeqWaitingRef.Current = 0
		lastFocusSeqRef.Current = p.focusSeq
		if appHandle.SetFocus != nil {
			appHandle.SetFocus(botsPrimaryFocus())
		}
		return nil
	}, p.focusSeq, loading, botsResp, botsErr, scrolls, firstBotBtn, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		pf := pendingActionFocusRef.Current.Load()
		if pf == nil {
			return nil
		}
		if anyUIModalOpen() || !focusEpoch.inPane() {
			pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
			return nil
		}
		if pf.waitKey == "bots" {
			if pf.waitSeq > 0 {
				if botDone.ok < pf.waitSeq {
					if botDone.err >= pf.waitSeq {
						pendingActionFocusRef.Current.CompareAndSwap(pf, nil)
					}
					return nil
				}
				if doneSeqRef.Current.Load() < pf.waitSeq {
					return nil
				}
			}
			if loading {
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
		if target == "ws-bots-scroll" && !scrolls {
			target = botsPrimaryFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, loading, botsResp, scrolls, firstBotBtn, busy.tick, botDone.tick, uiModalOpen)

	title := wsMicroCountLabel("Bots", len(bots))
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
		paneHeader(L, th, wsPaneTitle(th, title), refreshBtn("ws-bots-ref", "Refresh", func() {
			if wsOffline(p.app) {
				wsNotifyOffline(p.app, "Bots")
				return
			}
			reloadBots(0)
		})),
		wsScrollWrapPad(0, 1, m.ScrollView(m.ScrollViewProps{
			ID: focusableID("ws-bots-scroll", scrolls), Focusable: scrolls,
			HandleRef: botsScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsEditorialWrapScroll(L, scrolls, 0, items...))),
	)
})
