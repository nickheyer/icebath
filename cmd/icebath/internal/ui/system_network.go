package ui

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
	remotev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
)

// Server (RemoteService: Get, Check, Set)
var sysServerComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysServerState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		checkSeq       uint64
		resp           *remotev1.GetResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		editing        bool
		addrBuf        string
		passBuf        string
		action         string
		checkRes       *remotev1.CheckResponse
		checking       bool
		pendingFocusID string
	}

	serverState, updateServerState := m.UseUpdater(c, sysServerState{})
	remoteResp := serverState.resp
	remoteLoading := serverState.loading
	remoteLoaded := serverState.loaded
	remoteErr := serverState.err
	remoteEditing := serverState.editing
	remoteAddrBuf := serverState.addrBuf
	remotePassBuf := serverState.passBuf
	remoteAction := serverState.action
	remoteBusy := remoteAction != ""
	remoteCheckRes := serverState.checkRes
	remoteChecking := serverState.checking
	pendingFocusID := serverState.pendingFocusID
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocusID

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	checkSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			actSeqRef.Current.Add(1)
			checkSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		lastFocusSeqRef.Current = p.focusSeq
		switch {
		case offline:
			appHandle.SetFocus("rem-refresh")
		case remoteEditing:
			appHandle.SetFocus("rem-addr-in")
		case !remoteBusy:
			appHandle.SetFocus("rem-edit")
		default:
			appHandle.SetFocus("rem-refresh")
		}
		return nil
	}, p.focusSeq, offline, remoteEditing, remoteBusy, uiModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			if remoteEditing {
				p.onSubContext("form")
			} else {
				p.onSubContext("")
			}
		}
		return nil
	}, remoteEditing)

	setPendingFocusID := func(id string) {
		updateServerState(func(prev sysServerState) sysServerState {
			prev.pendingFocusID = id
			return prev
		})
	}
	closeRemoteEdit := func(focusTarget string) {
		cseq := checkSeqRef.Current.Add(1)
		updateServerState(func(prev sysServerState) sysServerState {
			prev.editing = false
			prev.addrBuf = ""
			prev.passBuf = ""
			prev.checkSeq = cseq
			prev.checking = false
			prev.checkRes = nil
			if focusTarget != "" {
				prev.pendingFocusID = focusTarget
			}
			return prev
		})
	}

	m.UseKey(c, func(ev *m.KeyEvent) {
		if ev.PropagationStopped() || ev.DefaultPrevented() || anyUIModalOpen() {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && remoteEditing {
			ev.StopPropagation()
			ev.PreventDefault()
			if remoteBusy {
				return
			}
			focusTarget := ""
			if paneFocusedRef.Current.Load() {
				focusTarget = "rem-edit"
			}
			closeRemoteEdit(focusTarget)
		}
	})

	reloadRemote := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := seqRef.Current.Add(1)
				updateServerState(func(prev sysServerState) sysServerState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					gen := genRef.Current.Load()
					seq := seqRef.Current.Add(1)
					updateServerState(func(prev sysServerState) sysServerState {
						if prev.gen != gen {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			gen := genRef.Current.Load()
			cseq := checkSeqRef.Current.Add(1)
			updateServerState(func(prev sysServerState) sysServerState {
				if prev.gen != gen {
					return prev
				}
				prev.checkSeq = cseq
				prev.checking = false
				prev.checkRes = nil
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Remote Server", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		cseq := checkSeqRef.Current.Add(1)
		updateServerState(func(prev sysServerState) sysServerState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.checkSeq = cseq
			prev.checking = false
			prev.checkRes = nil
			prev.loading = true
			prev.err = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && seqRef.Current.Load() == seq {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateServerState(func(prev sysServerState) sysServerState {
						if prev.gen != gen || prev.seq != seq {
							return prev
						}
						prev.loading = false
						if abortedForSwitch {
							if sameProfile {
								prev.rollbackResync = true
							}
						} else {
							prev.loaded = true
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := remotev1connect.NewRemoteServiceClient(cli.Conn()).Get(ctx, &remotev1.GetRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateServerState(func(prev sysServerState) sysServerState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.err = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
				return
			}
			committed = true
			updateServerState(func(prev sysServerState) sysServerState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = ""
				prev.resp = r
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		wasFocused := paneFocusedRef.Current.Load()
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		newCheckSeq := checkSeqRef.Current.Add(1)
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "rem-refresh"
				} else {
					nextPendingFocus = "rem-edit"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextPendingFocus = "rem-refresh"
		}
		updateServerState(func(prev sysServerState) sysServerState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.checkSeq = newCheckSeq
			next.rollbackResync = false
			next.action = ""
			next.checking = false
			next.checkRes = nil
			next.pendingFocusID = nextPendingFocus
			if profileChanged {
				next.editing = false
				next.addrBuf = ""
				next.passBuf = ""
				next.resp = nil
				next.loading = false
				next.loaded = false
				next.err = ""
			}
			return next
		})
		reloadRemote(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	remModalOpen := uiModalOpen || anyUIModalOpen()
	remModalClosing, remPostModalTick := useSysModalCloseDelay(c, remModalOpen)
	useSysOfflineRefreshFocus(c, offline, remModalOpen || remModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocusID("") }, "rem-refresh")
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !serverState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !serverState.loaded || serverState.rollbackResync || (rollbackChanged && serverState.loading) {
			reloadRemote(false)
		}
		return nil
	}, rollbackSeq, serverState.rollbackResync)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || remModalOpen || remModalClosing || pendingFocusID == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocusID
		if offline {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if target == "rem-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("rem-refresh")
			}
			return nil
		}
		if target == "rem-edit" && (remoteEditing || remoteBusy) {
			return nil
		}
		clickGuard.clearOrigin()
		setPendingFocusID("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocusID, offline, remoteEditing, remoteBusy, uiModalOpen, scopePendingReset, remModalClosing, remPostModalTick)

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)
	remStackActs := contentW < remCardInnerBreak
	formTwoRows := contentW < 76

	remControlsDisabled := remoteBusy || offline
	hasRemote := remoteResp != nil && strings.TrimSpace(cmp.Or(remoteResp.GetShown(), remoteResp.GetAddress())) != ""
	trimmedRemAddr := strings.TrimSpace(remoteAddrBuf)
	canCheckRemote := hasRemote || (remoteEditing && trimmedRemAddr != "")

	var remActs []m.Node
	if canCheckRemote {
		remActs = append(remActs, keyedNode("rem-check", uiBtnLoading("rem-check", "Check", m.ButtonText, m.RoleDefault, remoteChecking || remControlsDisabled, remoteChecking, func() {
			reqSwitchSeq := profileSwitchSeq
			startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
			if scopePendingReset || !tokOK {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Remote Server", "Not connected to server.")
				}
				return
			}
			if remoteChecking || remoteBusy {
				return
			}
			req := &remotev1.CheckRequest{}
			if remoteEditing && trimmedRemAddr != "" {
				req.Address = trimmedRemAddr
				req.Password = remotePassBuf
			}
			gen := genRef.Current.Load()
			seq := checkSeqRef.Current.Add(1)
			updateServerState(func(prev sysServerState) sysServerState {
				if prev.gen != gen {
					return prev
				}
				prev.checkSeq = seq
				prev.checking = true
				prev.checkRes = nil
				return prev
			})
			go func() {
				committed := false
				defer func() {
					if !committed && genRef.Current.Load() == gen && checkSeqRef.Current.Load() == seq {
						abortedForSwitch := !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
						sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
						updateServerState(func(prev sysServerState) sysServerState {
							if prev.gen != gen || prev.checkSeq != seq {
								return prev
							}
							prev.checking = false
							if abortedForSwitch && sameProfile {
								prev.rollbackResync = true
							}
							return prev
						})
					}
				}()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || checkSeqRef.Current.Load() != seq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 18*time.Second)
				defer cancel()
				r, err := remotev1connect.NewRemoteServiceClient(cli.Conn()).Check(ctx, req)
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || checkSeqRef.Current.Load() != seq {
					return
				}
				if err != nil {
					p.app.Notify("error", "Remote Server", rewriteSlashFindingText(state.ErrorMessage(err), nil))
					return
				}
				committed = true
				updateServerState(func(prev sysServerState) sysServerState {
					if prev.gen != gen || prev.checkSeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.checking = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.checking = false
					prev.checkRes = r
					return prev
				})
			}()
		})))
	}
	if !remoteEditing {
		remActs = append(remActs, keyedNode("rem-edit", uiBtn("rem-edit", "Configure", m.ButtonFlat, m.RolePrimary, remControlsDisabled, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			if p.app.Client() == nil {
				p.app.Notify("error", "Remote Server", "Not connected to server.")
				return
			}
			clickGuard.markClickOrigin("rem-edit")
			hasResp := remoteResp != nil
			nextAddr := ""
			if hasResp {
				nextAddr = cmp.Or(remoteResp.GetShown(), stripURLPassword(remoteResp.GetAddress()))
			}
			cseq := checkSeqRef.Current.Add(1)
			updateServerState(func(prev sysServerState) sysServerState {
				if hasResp {
					prev.addrBuf = nextAddr
				}
				prev.passBuf = ""
				prev.checkSeq = cseq
				prev.checking = false
				prev.checkRes = nil
				prev.editing = true
				prev.pendingFocusID = "rem-addr-in"
				return prev
			})
		})))
	}
	if hasRemote {
		remActs = append(remActs, keyedNode("rem-clear", uiBtnLoading("rem-clear", "Use Local", m.ButtonText, m.RoleWarning, remControlsDisabled, remoteAction == "clear", func() {
			reqSwitchSeq := profileSwitchSeq
			startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
			if scopePendingReset || !tokOK {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Remote Server", "Not connected to server.")
				}
				return
			}
			if remoteBusy {
				return
			}
			clickGuard.markClickOrigin("rem-clear")
			paneFocusedRef.Current.Store(true)
			gen := genRef.Current.Load()
			actSeq := actSeqRef.Current.Add(1)
			cseq := checkSeqRef.Current.Add(1)
			updateServerState(func(prev sysServerState) sysServerState {
				if prev.gen != gen {
					return prev
				}
				prev.actSeq = actSeq
				prev.checkSeq = cseq
				prev.checking = false
				prev.checkRes = nil
				prev.action = "clear"
				return prev
			})
			go func() {
				committed := false
				defer func() {
					if !committed && genRef.Current.Load() == gen && actSeqRef.Current.Load() == actSeq {
						updateServerState(func(prev sysServerState) sysServerState {
							if prev.gen != gen || prev.actSeq != actSeq {
								return prev
							}
							prev.action = ""
							return prev
						})
					}
				}()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				svc := remotev1connect.NewRemoteServiceClient(cli.Conn())
				if _, err := svc.Set(ctx, &remotev1.SetRequest{Clear: true}); err != nil {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
						return
					}
					p.app.Notify("error", "Remote Server", rewriteSlashFindingText(state.ErrorMessage(err), nil))
					return
				}
				applyRemoteClearRollbackAbort := func(prev sysServerState, cseq2 uint64) sysServerState {
					next := prev
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if prev.actSeq == actSeq {
						next.action = ""
						if sameProfile {
							next.editing = false
							next.addrBuf = ""
							next.passBuf = ""
							if cseq2 != 0 {
								next.checkSeq = cseq2
							}
							next.checking = false
							next.checkRes = nil
							if paneFocusedRef.Current.Load() && next.pendingFocusID == "" {
								next.pendingFocusID = "rem-edit"
							}
						}
					}
					if sameProfile {
						next.rollbackResync = true
					}
					return next
				}
				markRemoteClearRollbackResync := func() {
					if genRef.Current.Load() != gen {
						return
					}
					var cseq2 uint64
					if actSeqRef.Current.Load() == actSeq && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						cseq2 = checkSeqRef.Current.Add(1)
					}
					committed = true
					updateServerState(func(prev sysServerState) sysServerState {
						if prev.gen != gen {
							return prev
						}
						return applyRemoteClearRollbackAbort(prev, cseq2)
					})
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markRemoteClearRollbackResync()
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				p.app.Notify("success", "Remote Server", "Switched back to local server.")
				rseq := seqRef.Current.Add(1)
				gctx, gcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				gr, gerr := svc.Get(gctx, &remotev1.GetRequest{})
				gcancel()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markRemoteClearRollbackResync()
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				seqMatch := seqRef.Current.Load() == rseq
				var getErrMsg string
				if seqMatch && gerr != nil {
					getErrMsg = rewriteSlashFindingText(state.ErrorMessage(gerr), nil)
				}
				actMatch := actSeqRef.Current.Load() == actSeq
				var cseq2 uint64
				if actMatch {
					cseq2 = checkSeqRef.Current.Add(1)
				}
				wantFocus := ""
				if actMatch && paneFocusedRef.Current.Load() {
					wantFocus = "rem-edit"
				}
				committed = true
				updateServerState(func(prev sysServerState) sysServerState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						return applyRemoteClearRollbackAbort(prev, cseq2)
					}
					if prev.actSeq == actSeq {
						next.action = ""
						next.editing = false
						next.addrBuf = ""
						next.passBuf = ""
						next.checkSeq = cseq2
						next.checking = false
						next.checkRes = nil
						if wantFocus != "" {
							next.pendingFocusID = wantFocus
						}
					}
					if seqMatch && prev.seq <= rseq {
						next.seq = rseq
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
						if gerr != nil {
							next.err = getErrMsg
						} else {
							next.err = ""
							next.resp = gr
						}
					}
					return next
				})
			}()
		})))
	}

	remActGap := max(L.GapInline, L.GapTextBtn)
	var remHeader m.Node
	estH := 2 * padY
	if remStackActs && len(remActs) > 1 {
		remHeader = m.VStack(
			microLabel(th, "Connection"),
			m.HStack(remActs...).Gap(0).Style(
				m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(remActGap, L.GapWrapY).WrapItems(),
			),
		).Gap(1).Style(m.NewStyle().WPct(100))
		estH += 4
	} else if len(remActs) > 0 {
		remHeader = m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, "Connection")),
			m.HStack(remActs...).Gap(remActGap).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		estH += 2
	} else {
		remHeader = microLabel(th, "Connection")
		estH += 2
	}

	remoteInitialPending := !remoteLoaded && remoteResp == nil && remoteErr == "" && !offline
	remotePending := remoteLoading || remoteInitialPending

	var remRows []m.Node
	switch {
	case offline:
		remRows = append(remRows, m.HStack(
			statusDot(th, "◦", "Disconnected", th.FGSecondary, th.FGSecondary, m.Color{}),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
		).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("rem-status"))
		estH += settingsWrappedLines("Not connected to server.", max(12, contentW-18))
	case remoteErr != "":
		msg := "Failed to load remote config: " + remoteErr
		remRows = append(remRows, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("rem-status"))
		estH += settingsWrappedLines(msg, contentW)
	case remoteResp == nil && remotePending:
		remRows = append(remRows, m.Spinner(m.SpinnerProps{Label: "Checking…"}).Key("rem-status"))
		estH++
	case remoteResp == nil:
		msg := "Server connection status unavailable."
		remRows = append(remRows, m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("rem-status"))
		estH += settingsWrappedLines(msg, contentW)
	case hasRemote:
		addrText := cmp.Or(state.CleanText(remoteResp.GetShown()), state.CleanText(stripURLPassword(remoteResp.GetAddress())))
		if remoteResp.GetHasPassword() {
			addrText += " · password saved"
		}
		remRows = append(remRows, m.HStack(
			statusDot(th, "●", "Remote", th.Primary, th.FGHighlight, m.Color{}),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(addrText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
		).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("rem-status"))
		estH += settingsWrappedLines(addrText, max(12, contentW-12))
		if remoteResp.GetCleartext() {
			msg := "Warning: connection is unencrypted HTTP."
			remRows = append(remRows, m.Text(msg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("rem-cleartext"))
			estH += settingsWrappedLines(msg, contentW)
		}
		if prob := rewriteSlashFindingText(remoteResp.GetProblem(), nil); prob != "" {
			remRows = append(remRows, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("rem-problem"))
			estH += settingsWrappedLines(prob, contentW)
		}
	case state.CleanText(remoteResp.GetProblem()) != "":
		prob := rewriteSlashFindingText(remoteResp.GetProblem(), nil)
		remRows = append(remRows, m.HStack(
			statusDot(th, "●", "Error", th.Error, th.Error, m.Color{}),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(prob, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
		).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("rem-status"))
		estH += settingsWrappedLines(prob, max(12, contentW-10))
	default:
		remRows = append(remRows, keyedNode("rem-status", statusDot(th, "●", "Local", th.Success, th.FG, m.Color{})))
		estH++
	}

	if remoteCheckRes != nil {
		col := th.Success
		msg := "Remote server responded cleanly."
		if remoteCheckRes.GetRejected() {
			col = th.Error
			msg = cmp.Or(rewriteSlashFindingText(remoteCheckRes.GetProblem(), nil), "Authentication rejected.")
		} else if !remoteCheckRes.GetAnswers() {
			col = th.Error
			msg = cmp.Or(rewriteSlashFindingText(remoteCheckRes.GetProblem(), nil), "Server did not answer.")
		}
		remRows = append(remRows, m.Box(m.Props{
			Key:   "rem-check-res",
			Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
		},
			m.Text(msg, m.NewStyle().FGColor(col).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(msg, contentW)
	}

	if remoteEditing {
		saveRemote := func() {
			reqSwitchSeq := profileSwitchSeq
			startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
			if scopePendingReset || !tokOK {
				return
			}
			addr := strings.TrimSpace(remoteAddrBuf)
			cli := p.app.Client()
			if cli == nil {
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Remote Server", "Not connected to server.")
				}
				return
			}
			if remoteBusy || addr == "" {
				return
			}
			paneFocusedRef.Current.Store(true)
			gen := genRef.Current.Load()
			actSeq := actSeqRef.Current.Add(1)
			cseq := checkSeqRef.Current.Add(1)
			pass := remotePassBuf
			updateServerState(func(prev sysServerState) sysServerState {
				if prev.gen != gen {
					return prev
				}
				prev.actSeq = actSeq
				prev.checkSeq = cseq
				prev.checking = false
				prev.checkRes = nil
				prev.action = "save"
				return prev
			})
			go func() {
				committed := false
				defer func() {
					if !committed && genRef.Current.Load() == gen && actSeqRef.Current.Load() == actSeq {
						updateServerState(func(prev sysServerState) sysServerState {
							if prev.gen != gen || prev.actSeq != actSeq {
								return prev
							}
							prev.action = ""
							return prev
						})
					}
				}()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				svc := remotev1connect.NewRemoteServiceClient(cli.Conn())
				r, err := svc.Set(ctx, &remotev1.SetRequest{
					Address:  addr,
					Password: pass,
				})
				applyRemoteSaveRollbackAbort := func(prev sysServerState, cseq2 uint64) sysServerState {
					next := prev
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if prev.actSeq == actSeq {
						next.action = ""
						if sameProfile {
							next.editing = false
							next.addrBuf = ""
							next.passBuf = ""
							if cseq2 != 0 {
								next.checkSeq = cseq2
							}
							next.checking = false
							next.checkRes = nil
							if paneFocusedRef.Current.Load() && next.pendingFocusID == "" {
								next.pendingFocusID = "rem-edit"
							}
						}
					}
					if sameProfile {
						next.rollbackResync = true
					}
					return next
				}
				markRemoteSaveRollbackResync := func() {
					if genRef.Current.Load() != gen {
						return
					}
					var cseq2 uint64
					if actSeqRef.Current.Load() == actSeq && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						cseq2 = checkSeqRef.Current.Add(1)
					}
					committed = true
					updateServerState(func(prev sysServerState) sysServerState {
						if prev.gen != gen {
							return prev
						}
						return applyRemoteSaveRollbackAbort(prev, cseq2)
					})
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if err == nil {
						markRemoteSaveRollbackResync()
					}
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				if err != nil {
					p.app.Notify("error", "Remote Server", rewriteSlashFindingText(state.ErrorMessage(err), nil))
					return
				}
				note := "Saved remote server."
				if r != nil && r.GetNote() != "" {
					note = cmp.Or(rewriteSlashFindingText(r.GetNote(), nil), note)
				}
				p.app.Notify("success", "Remote Server", note)
				rseq := seqRef.Current.Add(1)
				gctx, gcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				gr, gerr := svc.Get(gctx, &remotev1.GetRequest{})
				gcancel()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markRemoteSaveRollbackResync()
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				seqMatch := seqRef.Current.Load() == rseq
				var getErrMsg string
				if seqMatch && gerr != nil {
					getErrMsg = rewriteSlashFindingText(state.ErrorMessage(gerr), nil)
				}
				actMatch := actSeqRef.Current.Load() == actSeq
				var cseq2 uint64
				if actMatch {
					cseq2 = checkSeqRef.Current.Add(1)
				}
				wantFocus := ""
				if actMatch && paneFocusedRef.Current.Load() {
					wantFocus = "rem-edit"
				}
				committed = true
				updateServerState(func(prev sysServerState) sysServerState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						return applyRemoteSaveRollbackAbort(prev, cseq2)
					}
					if prev.actSeq == actSeq {
						next.action = ""
						next.editing = false
						next.addrBuf = ""
						next.passBuf = ""
						next.checkSeq = cseq2
						next.checking = false
						next.checkRes = nil
						if wantFocus != "" {
							next.pendingFocusID = wantFocus
						}
					}
					if seqMatch && prev.seq <= rseq {
						next.seq = rseq
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
						if gerr != nil {
							next.err = getErrMsg
						} else {
							next.err = ""
							next.resp = gr
						}
					}
					return next
				})
			}()
		}
		remCancelOnEsc := func(ev *m.KeyEvent) {
			if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				if remoteBusy {
					return
				}
				closeRemoteEdit("rem-edit")
			}
		}
		remAddrStyle := formInputStyle(th).Grow(1).MinW(12)
		remPassStyle := formInputStyle(th).W(24).Fixed()
		if formTwoRows {
			remAddrStyle = formInputStyle(th).WPct(100)
			remPassStyle = formInputStyle(th).Grow(1).MinW(12)
		}
		remAddrIn := m.Input(m.InputProps{
			ID:          "rem-addr-in",
			Value:       &remoteAddrBuf,
			ReadOnly:    remControlsDisabled,
			Placeholder: "https://host:port",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				cseq := checkSeqRef.Current.Add(1)
				updateServerState(func(prev sysServerState) sysServerState {
					prev.addrBuf = v
					prev.checkSeq = cseq
					prev.checking = false
					prev.checkRes = nil
					return prev
				})
			},
			OnSubmit:  func(string) { saveRemote() },
			OnKeyDown: remCancelOnEsc,
			Style:     remAddrStyle,
		})
		remPassIn := m.Input(m.InputProps{
			ID:          "rem-pass-in",
			Value:       &remotePassBuf,
			ReadOnly:    remControlsDisabled,
			Password:    true,
			Placeholder: "Password (optional)",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				cseq := checkSeqRef.Current.Add(1)
				updateServerState(func(prev sysServerState) sysServerState {
					prev.passBuf = v
					prev.checkSeq = cseq
					prev.checking = false
					prev.checkRes = nil
					return prev
				})
			},
			OnSubmit:  func(string) { saveRemote() },
			OnKeyDown: remCancelOnEsc,
			Style:     remPassStyle,
		})
		remCanSave := strings.TrimSpace(remoteAddrBuf) != ""
		remSaveBtn := uiBtnLoading("rem-save", "Save", m.ButtonSolid, m.RolePrimary, remControlsDisabled || !remCanSave, remoteAction == "save" && remCanSave, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("rem-save")
			saveRemote()
		})
		remCancelBtn := uiBtn("rem-cancel", "Cancel", m.ButtonText, m.RoleDefault, remoteBusy, func() {
			clickGuard.markClickOrigin("rem-cancel")
			closeRemoteEdit("rem-edit")
		})
		remFormRows := []m.Node{
			m.Text("Remote Server", m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
		}
		if formTwoRows {
			remFormRows = append(remFormRows,
				remAddrIn,
				m.HStack(remPassIn, remSaveBtn, remCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)
		} else {
			remFormRows = append(remFormRows,
				m.HStack(remAddrIn, remPassIn, remSaveBtn, remCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)
		}
		remFormH := 3 + 2*L.CardY + len(remFormRows) + max(0, len(remFormRows)-1)
		estH += remFormH
		remRows = append(remRows, m.Box(m.Props{
			Key:       "rem-edit-form",
			Style:     m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
			OnKeyDown: remCancelOnEsc,
		},
			cardBoxPadY(L, th, L.CardY, 1, remFormRows...),
		))
	}

	nodes := []m.Node{
		editorialSection(L, remHeader, remRows...),
	}
	scrolls := estH > availH

	var remHdrRight m.Node = refreshBtn("rem-refresh", "Refresh", func() { reloadRemote(true) })
	if offline {
		remHdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("rem-refresh", "Refresh", func() { reloadRemote(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	serverScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, serverScrollRef, p.profile, profileSwitchSeq)
	serverScrollRescue := useSysScrollFocusRescue(c, "server-scroll", scrolls, func() string {
		switch {
		case offline:
			return "rem-refresh"
		case remoteEditing:
			return "rem-addr-in"
		case !remoteBusy:
			return "rem-edit"
		default:
			return "rem-refresh"
		}
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			serverScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocusID("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			serverScrollRescue.onBlurCapture(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocusID("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, "Server"), remHdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("server-scroll", scrolls),
			Focusable: scrolls,
			HandleRef: serverScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
	)
})

// Peers (PeersService: List, Save, Check, Remove)
var sysPeersComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysPeersState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		checkSeq       uint64
		resp           *peersv1.ListResponse
		err            string
		loading        bool
		loaded         bool
		rollbackResync bool
		action         string
		adding         bool
		editingName    string
		nameBuf        string
		urlBuf         string
		keyBuf         string
		profileBuf     string
		noteBuf        string
		confirmDel     *peersv1.Peer
		checkName      string
		checks         map[string]*peersv1.CheckResponse
		pendingFocusID string
	}

	peersState, updatePeersState := m.UseUpdater(c, sysPeersState{})
	peersResp := peersState.resp
	peersErr := peersState.err
	peersLoading := peersState.loading
	peersLoaded := peersState.loaded
	peerAction := peersState.action
	peerBusy := peerAction != ""
	peerAdding := peersState.adding
	peerEditing := peersState.editingName
	peerNameBuf := peersState.nameBuf
	peerURLBuf := peersState.urlBuf
	peerKeyBuf := peersState.keyBuf
	peerProfileBuf := peersState.profileBuf
	peerNoteBuf := peersState.noteBuf
	confirmPeerDel := peersState.confirmDel
	peerCheckName := peersState.checkName
	peerChecks := peersState.checks
	pendingFocusID := peersState.pendingFocusID
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocusID
	localModal := confirmPeerDel != nil

	setPendingFocusID := func(id string) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.pendingFocusID = id
			return prev
		})
	}
	setConfirmPeerDel := func(pr *peersv1.Peer) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.confirmDel = pr
			return prev
		})
	}
	setPeerNameBuf := func(v string) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.nameBuf = v
			return prev
		})
	}
	setPeerURLBuf := func(v string) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.urlBuf = v
			return prev
		})
	}
	setPeerKeyBuf := func(v string) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.keyBuf = v
			return prev
		})
	}
	setPeerProfileBuf := func(v string) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.profileBuf = v
			return prev
		})
	}
	setPeerNoteBuf := func(v string) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.noteBuf = v
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	checkSeqRef := m.UseRef(c, &atomic.Uint64{})
	peerCheckMuRef := m.UseRef(c, &sync.Mutex{})
	peerCheckNameRef := m.UseRef(c, "")
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			actSeqRef.Current.Add(1)
			peerCheckMuRef.Current.Lock()
			checkSeqRef.Current.Add(1)
			peerCheckNameRef.Current = ""
			peerCheckMuRef.Current.Unlock()
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		lastFocusSeqRef.Current = p.focusSeq
		switch {
		case offline:
			appHandle.SetFocus("peers-refresh")
		case peerAdding && peerEditing != "":
			appHandle.SetFocus("peer-url-in")
		case peerAdding:
			appHandle.SetFocus("peer-name-in")
		case !peerBusy:
			appHandle.SetFocus("peers-add-toggle")
		default:
			appHandle.SetFocus("peers-refresh")
		}
		return nil
	}, p.focusSeq, offline, peerAdding, peerEditing, peerBusy, uiModalOpen, localModal)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			if peerAdding {
				p.onSubContext("form")
			} else {
				p.onSubContext("")
			}
		}
		return nil
	}, peerAdding)

	deletePeerCheckKey := func(prev map[string]*peersv1.CheckResponse, name string) map[string]*peersv1.CheckResponse {
		if _, ok := prev[name]; !ok {
			return prev
		}
		if len(prev) <= 1 {
			return nil
		}
		next := make(map[string]*peersv1.CheckResponse, len(prev)-1)
		for k, v := range prev {
			if k != name {
				next[k] = v
			}
		}
		return next
	}

	setPeerCheckResult := func(prev map[string]*peersv1.CheckResponse, name string, r *peersv1.CheckResponse) map[string]*peersv1.CheckResponse {
		next := make(map[string]*peersv1.CheckResponse, len(prev)+1)
		for k, v := range prev {
			next[k] = v
		}
		next[name] = r
		return next
	}

	invalidateAllPeerChecks := func() uint64 {
		peerCheckMuRef.Current.Lock()
		cseq := checkSeqRef.Current.Add(1)
		peerCheckNameRef.Current = ""
		peerCheckMuRef.Current.Unlock()
		return cseq
	}

	invalidatePeerCheck := func(name string) (bool, uint64) {
		peerCheckMuRef.Current.Lock()
		invalidated := peerCheckNameRef.Current == name
		var cseq uint64
		if invalidated {
			cseq = checkSeqRef.Current.Add(1)
			peerCheckNameRef.Current = ""
		}
		peerCheckMuRef.Current.Unlock()
		return invalidated, cseq
	}

	clearAllPeerChecks := func() {
		cseq := invalidateAllPeerChecks()
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.checkSeq = cseq
			prev.checkName = ""
			prev.checks = nil
			return prev
		})
	}

	resetPeerForm := func(open, focusToggle bool) {
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.editingName = ""
			prev.nameBuf = ""
			prev.urlBuf = ""
			prev.keyBuf = ""
			prev.profileBuf = ""
			prev.noteBuf = ""
			prev.adding = open
			if open {
				prev.pendingFocusID = "peer-name-in"
			} else if focusToggle {
				prev.pendingFocusID = "peers-add-toggle"
			}
			return prev
		})
	}

	openPeerEdit := func(pr *peersv1.Peer) {
		if pr == nil {
			return
		}
		updatePeersState(func(prev sysPeersState) sysPeersState {
			prev.editingName = pr.GetName()
			prev.nameBuf = pr.GetName()
			prev.urlBuf = pr.GetUrl()
			prev.keyBuf = ""
			prev.profileBuf = pr.GetProfile()
			prev.noteBuf = pr.GetNote()
			prev.adding = true
			prev.pendingFocusID = "peer-url-in"
			return prev
		})
	}

	m.UseKey(c, func(ev *m.KeyEvent) {
		if ev.PropagationStopped() || ev.DefaultPrevented() || anyUIModalOpen() || confirmPeerDel != nil {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && peerAdding {
			ev.StopPropagation()
			ev.PreventDefault()
			if peerBusy {
				return
			}
			resetPeerForm(false, paneFocusedRef.Current.Load())
		}
	})

	reloadPeers := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := seqRef.Current.Add(1)
				updatePeersState(func(prev sysPeersState) sysPeersState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					gen := genRef.Current.Load()
					seq := seqRef.Current.Add(1)
					updatePeersState(func(prev sysPeersState) sysPeersState {
						if prev.gen != gen {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			gen := genRef.Current.Load()
			updatePeersState(func(prev sysPeersState) sysPeersState {
				if prev.gen != gen {
					return prev
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Peers", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updatePeersState(func(prev sysPeersState) sysPeersState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.err = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && seqRef.Current.Load() == seq {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updatePeersState(func(prev sysPeersState) sysPeersState {
						if prev.gen != gen || prev.seq != seq {
							return prev
						}
						prev.loading = false
						if abortedForSwitch {
							if sameProfile {
								prev.rollbackResync = true
							}
						} else {
							prev.loaded = true
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := peersv1connect.NewPeersServiceClient(cli.Conn()).List(ctx, &peersv1.ListRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updatePeersState(func(prev sysPeersState) sysPeersState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.err = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					if paneFocusedRef.Current.Load() && !prev.adding {
						if prev.action == "" {
							prev.pendingFocusID = "peers-add-toggle"
						} else {
							prev.pendingFocusID = "peers-refresh"
						}
					}
					return prev
				})
				return
			}
			committed = true
			updatePeersState(func(prev sysPeersState) sysPeersState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = ""
				prev.resp = r
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		wasFocused := paneFocusedRef.Current.Load()
		hadConfirm := confirmPeerDel != nil
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		newCheckSeq := invalidateAllPeerChecks()
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			if wasFocused || hadConfirm {
				if isOfflineNow {
					nextPendingFocus = "peers-refresh"
				} else {
					nextPendingFocus = "peers-add-toggle"
				}
			}
		} else if linkChanged && isOfflineNow && (wasFocused || hadConfirm) {
			nextPendingFocus = "peers-refresh"
		} else if linkChanged && hadConfirm && wasFocused {
			if peerAdding {
				if peerEditing != "" {
					nextPendingFocus = "peer-url-in"
				} else {
					nextPendingFocus = "peer-name-in"
				}
			} else {
				nextPendingFocus = "peers-add-toggle"
			}
		}
		updatePeersState(func(prev sysPeersState) sysPeersState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.checkSeq = newCheckSeq
			next.rollbackResync = false
			next.action = ""
			next.checkName = ""
			next.checks = nil
			next.confirmDel = nil
			next.pendingFocusID = nextPendingFocus
			if profileChanged {
				next.adding = false
				next.editingName = ""
				next.nameBuf = ""
				next.urlBuf = ""
				next.keyBuf = ""
				next.profileBuf = ""
				next.noteBuf = ""
				next.resp = nil
				next.loading = false
				next.loaded = false
				next.err = ""
			}
			return next
		})
		reloadPeers(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	peersModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	peersModalClosing, peersPostModalTick := useSysModalCloseDelay(c, peersModalOpen)
	useSysOfflineRefreshFocus(c, offline, peersModalOpen || peersModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocusID("") }, "peers-refresh")
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !peersState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !peersState.loaded || peersState.rollbackResync || (rollbackChanged && peersState.loading) {
			reloadPeers(false)
		}
		return nil
	}, rollbackSeq, peersState.rollbackResync)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || peersModalOpen || peersModalClosing || pendingFocusID == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocusID
		if offline {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if target == "peers-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("peers-refresh")
			}
			return nil
		}
		if target == "peers-add-toggle" && (peerAdding || peerBusy) {
			return nil
		}
		clickGuard.clearOrigin()
		setPendingFocusID("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocusID, offline, peerAdding, peerBusy, uiModalOpen, localModal, scopePendingReset, peersModalClosing, peersPostModalTick)

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)
	peerFormTwoRows := contentW < 80
	peerStackHdr := contentW < 64

	peersList := []*peersv1.Peer(nil)
	reachedAt := ""
	if peersResp != nil {
		peersList = peersResp.GetPeers()
		reachedAt = state.CleanText(peersResp.GetReachedAt())
	}

	peersTitle := "Peers"
	if len(peersList) > 0 {
		peersTitle = fmt.Sprintf("Peers (%d)", len(peersList))
	}

	peersHdrLeft := []m.Node{
		m.Box(m.Props{Style: m.NewStyle().Fixed()}, microLabel(th, "Peer Agents")),
	}
	if reachedAt != "" {
		peersHdrLeft = append(peersHdrLeft,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(reachedAt, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
		)
	}
	peerControlsDisabled := peerBusy || offline
	peersHdrRowItems := []m.Node{
		m.HStack(peersHdrLeft...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
	}
	if !peerAdding {
		peersHdrRowItems = append(peersHdrRowItems, uiBtn("peers-add-toggle", "Add Peer", m.ButtonFlat, m.RolePrimary, peerControlsDisabled, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			if p.app.Client() == nil {
				p.app.Notify("error", "Peers", "Not connected to server.")
				return
			}
			clickGuard.markClickOrigin("peers-add-toggle")
			resetPeerForm(true, false)
		}))
	}
	peersHeader := m.HStack(peersHdrRowItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))

	var peersSectionRows []m.Node
	estH := 2*padY + 2

	if peerAdding {
		savePeer := func() {
			reqSwitchSeq := profileSwitchSeq
			startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
			if scopePendingReset || !tokOK {
				return
			}
			pname := strings.TrimSpace(peerNameBuf)
			purl := strings.TrimSpace(peerURLBuf)
			cli := p.app.Client()
			if cli == nil {
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Peers", "Not connected to server.")
				}
				return
			}
			if peerBusy || pname == "" || purl == "" {
				return
			}
			paneFocusedRef.Current.Store(true)
			gen := genRef.Current.Load()
			actSeq := actSeqRef.Current.Add(1)
			pkey := peerKeyBuf
			pprof := strings.TrimSpace(peerProfileBuf)
			pnote := strings.TrimSpace(peerNoteBuf)
			wasEditing := peerEditing != ""
			invCheck, cseq := invalidatePeerCheck(pname)
			updatePeersState(func(prev sysPeersState) sysPeersState {
				if prev.gen != gen {
					return prev
				}
				next := prev
				next.actSeq = actSeq
				next.action = "save"
				if invCheck {
					next.checkSeq = cseq
					next.checkName = ""
				}
				next.checks = deletePeerCheckKey(prev.checks, pname)
				return next
			})
			go func() {
				committed := false
				defer func() {
					if !committed && genRef.Current.Load() == gen && actSeqRef.Current.Load() == actSeq {
						updatePeersState(func(prev sysPeersState) sysPeersState {
							if prev.gen != gen || prev.actSeq != actSeq {
								return prev
							}
							prev.action = ""
							return prev
						})
					}
				}()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				svc := peersv1connect.NewPeersServiceClient(cli.Conn())
				if _, err := svc.Save(ctx, &peersv1.SaveRequest{
					Peer: &peersv1.Peer{
						Name:    pname,
						Url:     purl,
						Profile: pprof,
						Note:    pnote,
					},
					Key: pkey,
				}); err != nil {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
						return
					}
					p.app.Notify("error", "Peers", rewriteSlashFindingText(state.ErrorMessage(err), nil))
					return
				}
				applyPeerSaveRollbackAbort := func(prev sysPeersState, invCheck2 bool, cseq2 uint64) sysPeersState {
					next := prev
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if prev.actSeq == actSeq {
						next.action = ""
						if sameProfile {
							next.adding = false
							next.editingName = ""
							next.nameBuf = ""
							next.urlBuf = ""
							next.keyBuf = ""
							next.profileBuf = ""
							next.noteBuf = ""
							if paneFocusedRef.Current.Load() && next.pendingFocusID == "" {
								next.pendingFocusID = "peers-add-toggle"
							}
						}
					}
					if sameProfile {
						if invCheck2 {
							next.checkSeq = cseq2
							next.checkName = ""
						}
						next.checks = deletePeerCheckKey(prev.checks, pname)
						next.rollbackResync = true
					}
					return next
				}
				markPeerSaveRollbackResync := func() {
					if genRef.Current.Load() != gen {
						return
					}
					var invCheck2 bool
					var cseq2 uint64
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						invCheck2, cseq2 = invalidatePeerCheck(pname)
					}
					committed = true
					updatePeersState(func(prev sysPeersState) sysPeersState {
						if prev.gen != gen {
							return prev
						}
						return applyPeerSaveRollbackAbort(prev, invCheck2, cseq2)
					})
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markPeerSaveRollbackResync()
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				if wasEditing {
					p.app.Notify("success", "Peers", "Updated peer "+pname+".")
				} else {
					p.app.Notify("success", "Peers", "Saved peer "+pname+".")
				}
				rseq := seqRef.Current.Add(1)
				lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				lr, lerr := svc.List(lctx, &peersv1.ListRequest{})
				lcancel()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markPeerSaveRollbackResync()
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				seqMatch := seqRef.Current.Load() == rseq
				var listErrMsg string
				if seqMatch && lerr != nil {
					listErrMsg = rewriteSlashFindingText(state.ErrorMessage(lerr), nil)
				}
				invCheck2, cseq2 := invalidatePeerCheck(pname)
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "peers-add-toggle"
				}
				committed = true
				updatePeersState(func(prev sysPeersState) sysPeersState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						return applyPeerSaveRollbackAbort(prev, invCheck2, cseq2)
					}
					if invCheck2 {
						next.checkSeq = cseq2
						next.checkName = ""
					}
					next.checks = deletePeerCheckKey(prev.checks, pname)
					if prev.actSeq == actSeq {
						next.action = ""
						next.adding = false
						next.editingName = ""
						next.nameBuf = ""
						next.urlBuf = ""
						next.keyBuf = ""
						next.profileBuf = ""
						next.noteBuf = ""
						if wantFocus != "" {
							next.pendingFocusID = wantFocus
						}
					}
					if seqMatch && prev.seq <= rseq {
						next.seq = rseq
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
						if lerr != nil {
							next.err = listErrMsg
						} else {
							next.err = ""
							next.resp = lr
						}
					}
					return next
				})
			}()
		}
		peerCancelOnEsc := func(ev *m.KeyEvent) {
			if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				if peerBusy {
					return
				}
				resetPeerForm(false, true)
			}
		}
		editingPeer := peerEditing != ""
		peerNameStyle := formInputStyle(th).W(20).Fixed()
		peerURLStyle := formInputStyle(th).Grow(1).MinW(14)
		if peerFormTwoRows {
			peerNameStyle = formInputStyle(th).Flex(1).MinW(14)
			peerURLStyle = formInputStyle(th).Flex(2).MinW(16)
		}
		peerNameIn := m.Input(m.InputProps{
			ID:          "peer-name-in",
			Value:       &peerNameBuf,
			ReadOnly:    editingPeer || peerControlsDisabled,
			Placeholder: "Name",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerNameBuf,
			OnSubmit: func(string) {
				if strings.TrimSpace(peerURLBuf) == "" && appHandle.SetFocus != nil {
					appHandle.SetFocus("peer-url-in")
					return
				}
				savePeer()
			},
			OnKeyDown: peerCancelOnEsc,
			Style:     peerNameStyle,
		})
		peerURLIn := m.Input(m.InputProps{
			ID:          "peer-url-in",
			Value:       &peerURLBuf,
			ReadOnly:    peerControlsDisabled,
			Placeholder: "https://peer-host:port",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerURLBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       peerURLStyle,
		})
		keyPlaceholder := "API key"
		if editingPeer {
			keyPlaceholder = "API key (keep current)"
		}
		peerKeyIn := m.Input(m.InputProps{
			ID:          "peer-key-in",
			Value:       &peerKeyBuf,
			ReadOnly:    peerControlsDisabled,
			Password:    true,
			Placeholder: keyPlaceholder,
			Rounded:     m.RadiusNone,
			OnChange:    setPeerKeyBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(12),
		})
		peerProfileIn := m.Input(m.InputProps{
			ID:          "peer-profile-in",
			Value:       &peerProfileBuf,
			ReadOnly:    peerControlsDisabled,
			Placeholder: "Remote profile (optional)",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerProfileBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(12),
		})
		peerNoteIn := m.Input(m.InputProps{
			ID:          "peer-note-in",
			Value:       &peerNoteBuf,
			ReadOnly:    peerControlsDisabled,
			Placeholder: "Note (optional)",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerNoteBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(12),
		})
		peerCanSave := strings.TrimSpace(peerNameBuf) != "" && strings.TrimSpace(peerURLBuf) != ""
		peerSaveBtn := uiBtnLoading("peer-save-btn", "Save", m.ButtonSolid, m.RolePrimary, peerControlsDisabled || !peerCanSave, peerAction == "save" && peerCanSave, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("peer-save-btn")
			savePeer()
		})
		peerCancelBtn := uiBtn("peer-cancel-btn", "Cancel", m.ButtonText, m.RoleDefault, peerBusy, func() {
			clickGuard.markClickOrigin("peer-cancel-btn")
			resetPeerForm(false, true)
		})
		peerFormTitle := "Add Peer"
		if editingPeer {
			peerFormTitle = "Edit Peer " + peerEditing
		}
		formRows := []m.Node{
			m.Text(peerFormTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
		}
		if peerFormTwoRows {
			formRows = append(formRows,
				m.HStack(peerNameIn, peerURLIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.HStack(peerKeyIn, peerProfileIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.HStack(peerNoteIn, peerSaveBtn, peerCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)
		} else {
			formRows = append(formRows,
				m.HStack(peerNameIn, peerURLIn, peerKeyIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.HStack(peerProfileIn, peerNoteIn, peerSaveBtn, peerCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)
		}
		peerFormPadBot := 0
		if len(peersList) > 0 || offline {
			peerFormPadBot = 1
		}
		peerFormH := 2 + 2*L.CardY + peerFormPadBot + len(formRows) + max(0, len(formRows)-1)
		estH += peerFormH
		peersSectionRows = append(peersSectionRows, m.Box(m.Props{
			Style:     m.NewStyle().WPct(100).PadTRBL(0, 0, peerFormPadBot, 0),
			OnKeyDown: peerCancelOnEsc,
		},
			cardBoxPadY(L, th, L.CardY, 1, formRows...),
		))
	}

	if offline {
		offMsg := "Not connected to server."
		offSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
		if len(peersList) > 0 {
			offSt = offSt.PadTRBL(0, 0, 1, 0)
			estH++
		}
		peersSectionRows = append(peersSectionRows, m.Text(offMsg, offSt))
		estH += settingsWrappedLines(offMsg, contentW)
	}
	peersInitialPending := !offline && !peersLoaded && peersResp == nil && peersErr == ""
	peersPending := peersLoading || peersInitialPending
	if !offline && peersErr != "" {
		msg := "Failed to load peers: " + peersErr
		peersSectionRows = append(peersSectionRows, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estH += settingsWrappedLines(msg, contentW)
	} else if !offline && peersPending && len(peersList) == 0 {
		peersSectionRows = append(peersSectionRows, m.Spinner(m.SpinnerProps{Label: "Loading peers…"}))
		estH++
	} else if len(peersList) == 0 {
		if !offline && !peerAdding {
			peersSectionRows = append(peersSectionRows, m.Text("No peers", m.NewStyle().FGColor(th.FGSecondary)))
			estH++
		}
	} else {
		for idx, peer := range peersList {
			pr := peer
			pname := pr.GetName()
			keyLbl, keyCol := "No key", th.Warning
			if pr.GetKeyed() {
				keyLbl, keyCol = "Keyed", th.Success
			}
			checkingThis := peerCheckName == pname
			pActs := []m.Node{
				uiBtnLoading("peer-chk-"+pname, "Check", m.ButtonText, m.RoleDefault, peerControlsDisabled || peerCheckName != "", checkingThis, func() {
					reqSwitchSeq := profileSwitchSeq
					startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
					if scopePendingReset || !tokOK {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							p.app.Notify("error", "Peers", "Not connected to server.")
						}
						return
					}
					if peerBusy || peerCheckName != "" {
						return
					}
					peerCheckMuRef.Current.Lock()
					if peerCheckNameRef.Current != "" {
						peerCheckMuRef.Current.Unlock()
						return
					}
					seq := checkSeqRef.Current.Add(1)
					peerCheckNameRef.Current = pname
					peerCheckMuRef.Current.Unlock()
					gen := genRef.Current.Load()
					updatePeersState(func(prev sysPeersState) sysPeersState {
						if prev.gen != gen {
							return prev
						}
						prev.checkSeq = seq
						prev.checkName = pname
						return prev
					})
					go func() {
						committed := false
						defer func() {
							peerCheckMuRef.Current.Lock()
							stale := genRef.Current.Load() != gen || checkSeqRef.Current.Load() != seq
							if !stale {
								peerCheckNameRef.Current = ""
							}
							peerCheckMuRef.Current.Unlock()
							if !committed && !stale {
								abortedForSwitch := !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
								sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
								updatePeersState(func(prev sysPeersState) sysPeersState {
									if prev.gen != gen || prev.checkSeq != seq {
										return prev
									}
									prev.checkName = ""
									if abortedForSwitch && sameProfile {
										prev.rollbackResync = true
									}
									return prev
								})
							}
						}()
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || checkSeqRef.Current.Load() != seq {
							return
						}
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						r, err := peersv1connect.NewPeersServiceClient(cli.Conn()).Check(ctx, &peersv1.CheckRequest{Target: pname})
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || checkSeqRef.Current.Load() != seq {
							return
						}
						if err != nil {
							p.app.Notify("error", pname, rewriteSlashFindingText(state.ErrorMessage(err), nil))
							return
						}
						peerCheckMuRef.Current.Lock()
						stale := !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || checkSeqRef.Current.Load() != seq
						if !stale {
							peerCheckNameRef.Current = ""
						}
						peerCheckMuRef.Current.Unlock()
						if stale {
							return
						}
						committed = true
						updatePeersState(func(prev sysPeersState) sysPeersState {
							if prev.gen != gen || prev.checkSeq != seq {
								return prev
							}
							if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								prev.checkName = ""
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									prev.rollbackResync = true
								}
								return prev
							}
							next := prev
							next.checkName = ""
							next.checks = setPeerCheckResult(prev.checks, pname, r)
							return next
						})
					}()
				}),
				uiBtn("peer-edit-"+pname, "Edit", m.ButtonText, m.RoleDefault, peerControlsDisabled, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if p.app.Client() == nil {
						p.app.Notify("error", "Peers", "Not connected to server.")
						return
					}
					clickGuard.markClickOrigin("peer-edit-" + pname)
					openPeerEdit(pr)
				}),
				uiBtnLoading("peer-rm-"+pname, "Remove", m.ButtonText, m.RoleDanger, peerControlsDisabled, peerAction == "remove:"+pname, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if p.app.Client() == nil {
						p.app.Notify("error", "Peers", "Not connected to server.")
						return
					}
					setConfirmPeerDel(pr)
				}),
			}
			peerActGap := max(L.GapInline, L.GapTextBtn)
			var pRows []m.Node
			peerRowH := 0
			if peerStackHdr {
				pRows = append(pRows,
					m.HStack(
						m.Text(pname, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
						m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, keyLbl, keyCol),
					).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					m.HStack(pActs...).Gap(0).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(peerActGap, L.GapWrapY).WrapItems(),
					),
				)
				peerRowH += 2
			} else {
				pRows = append(pRows, m.HStack(
					m.HStack(
						m.Text(pname, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
						m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, keyLbl, keyCol),
					).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					m.HStack(pActs...).Gap(peerActGap).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				peerRowH++
			}
			var meta []string
			if u := state.CleanText(pr.GetUrl()); u != "" {
				meta = append(meta, u)
			}
			if pr.GetProfile() != "" {
				meta = append(meta, "profile: "+pr.GetProfile())
			}
			if note := state.CleanText(pr.GetNote()); note != "" {
				meta = append(meta, note)
			}
			if len(meta) > 0 {
				pRows = append(pRows, m.Text(strings.Join(meta, " · "), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
				peerRowH++
			}
			if needs := pr.GetNeeds(); len(needs) > 0 {
				needMsg := "Used by: " + strings.Join(needs, ", ")
				pRows = append(pRows, m.Text(needMsg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				peerRowH += settingsWrappedLines(needMsg, contentW)
			}
			if cr, ok := peerChecks[pname]; ok && cr != nil {
				rawProb := state.CleanText(cr.GetProblem())
				if cr.GetReached() && cr.GetKeyed() && rawProb == "" {
					info := fmt.Sprintf("Reachable · %s · %dms", cmp.Or(state.CleanText(cr.GetVersion()), "ok"), cr.GetTook())
					pRows = append(pRows, m.Text(info, m.NewStyle().FGColor(th.Success).Truncate()))
					peerRowH++
				} else {
					fallback := "Unreachable."
					if cr.GetReached() {
						fallback = "Authentication or health check failed."
					}
					prob := cmp.Or(rewriteSlashFindingText(rawProb, nil), fallback)
					if cr.GetTook() > 0 {
						prob = fmt.Sprintf("%s (%dms)", prob, cr.GetTook())
					}
					pRows = append(pRows, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
					peerRowH += settingsWrappedLines(prob, contentW)
				}
			}
			if idx > 0 {
				peersSectionRows = append(peersSectionRows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadXY(0, 1)}, m.Divider()).Key("peer-div-"+pname))
				estH += 3
			}
			estH += peerRowH
			peersSectionRows = append(peersSectionRows, keyedNode("peer-"+pname, m.VStack(pRows...).Gap(0).Style(m.NewStyle().WPct(100))))
		}
	}

	var peerDelModal m.Node
	if confirmPeerDel != nil {
		pr := confirmPeerDel
		pname := pr.GetName()
		bodyNodes := []m.Node{
			m.Text("This removes peer "+pname+" and its stored API key from this profile.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		}
		if needs := pr.GetNeeds(); len(needs) > 0 {
			bodyNodes = append(bodyNodes, m.Text("Warning: still referenced by "+strings.Join(needs, ", ")+".", m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)))
		}
		peerDelModalW, peerDelHint := confirmModalMetrics(L, win.W, "Cancel", "Remove")
		peerDelFooter := modalFooter(L, th, peerDelHint,
			uiBtnAutoFocus("peer-del-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmPeerDel(nil) }),
			uiBtn("peer-del-confirm", "Remove", m.ButtonSolid, m.RoleDanger, false, func() {
				reqSwitchSeq := profileSwitchSeq
				startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
				if scopePendingReset || !tokOK {
					setConfirmPeerDel(nil)
					return
				}
				paneFocusedRef.Current.Store(true)
				cli := p.app.Client()
				if cli == nil {
					setConfirmPeerDel(nil)
					if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						p.app.Notify("error", "Peers", "Not connected to server.")
					}
					return
				}
				if peerBusy {
					setConfirmPeerDel(nil)
					return
				}
				gen := genRef.Current.Load()
				actSeq := actSeqRef.Current.Add(1)
				invCheck, cseq := invalidatePeerCheck(pname)
				updatePeersState(func(prev sysPeersState) sysPeersState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					next.confirmDel = nil
					next.actSeq = actSeq
					next.action = "remove:" + pname
					if invCheck {
						next.checkSeq = cseq
						next.checkName = ""
					}
					next.checks = deletePeerCheckKey(prev.checks, pname)
					return next
				})
				go func() {
					committed := false
					defer func() {
						if !committed && genRef.Current.Load() == gen && actSeqRef.Current.Load() == actSeq {
							updatePeersState(func(prev sysPeersState) sysPeersState {
								if prev.gen != gen || prev.actSeq != actSeq {
									return prev
								}
								prev.action = ""
								return prev
							})
						}
					}()
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
						return
					}
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					svc := peersv1connect.NewPeersServiceClient(cli.Conn())
					if _, err := svc.Remove(ctx, &peersv1.RemoveRequest{Name: pname}); err != nil {
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
							return
						}
						wantFocus := actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load()
						committed = true
						updatePeersState(func(prev sysPeersState) sysPeersState {
							if prev.gen != gen || prev.actSeq != actSeq {
								return prev
							}
							next := prev
							next.action = ""
							if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								return next
							}
							if wantFocus {
								target := "peers-add-toggle"
								if prev.adding {
									if prev.editingName != "" {
										target = "peer-url-in"
									} else {
										target = "peer-name-in"
									}
								}
								next.pendingFocusID = target
							}
							return next
						})
						if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							p.app.Notify("error", pname, rewriteSlashFindingText(state.ErrorMessage(err), nil))
						}
						return
					}
					applyPeerDelRollbackAbort := func(prev sysPeersState, invCheck2 bool, cseq2 uint64) sysPeersState {
						next := prev
						sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
						if prev.actSeq == actSeq {
							next.action = ""
							if sameProfile {
								if prev.editingName == pname {
									next.adding = false
									next.editingName = ""
									next.nameBuf = ""
									next.urlBuf = ""
									next.keyBuf = ""
									next.profileBuf = ""
									next.noteBuf = ""
								}
								if prev.confirmDel != nil && prev.confirmDel.GetName() == pname {
									next.confirmDel = nil
								}
								if paneFocusedRef.Current.Load() && next.pendingFocusID == "" {
									target := "peers-add-toggle"
									if next.adding {
										if next.editingName != "" {
											target = "peer-url-in"
										} else {
											target = "peer-name-in"
										}
									}
									next.pendingFocusID = target
								}
							}
						}
						if sameProfile {
							if invCheck2 {
								next.checkSeq = cseq2
								next.checkName = ""
							}
							next.checks = deletePeerCheckKey(prev.checks, pname)
							next.rollbackResync = true
						}
						return next
					}
					markPeerDelRollbackResync := func() {
						if genRef.Current.Load() != gen {
							return
						}
						var invCheck2 bool
						var cseq2 uint64
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							invCheck2, cseq2 = invalidatePeerCheck(pname)
						}
						committed = true
						updatePeersState(func(prev sysPeersState) sysPeersState {
							if prev.gen != gen {
								return prev
							}
							return applyPeerDelRollbackAbort(prev, invCheck2, cseq2)
						})
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						markPeerDelRollbackResync()
						return
					}
					if genRef.Current.Load() != gen {
						return
					}
					p.app.Notify("info", "Peers", "Removed peer "+pname+".")
					rseq := seqRef.Current.Add(1)
					lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					lr, lerr := svc.List(lctx, &peersv1.ListRequest{})
					lcancel()
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						markPeerDelRollbackResync()
						return
					}
					if genRef.Current.Load() != gen {
						return
					}
					seqMatch := seqRef.Current.Load() == rseq
					var listErrMsg string
					if seqMatch && lerr != nil {
						listErrMsg = rewriteSlashFindingText(state.ErrorMessage(lerr), nil)
					}
					invCheck2, cseq2 := invalidatePeerCheck(pname)
					wantFocus := actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load()
					committed = true
					updatePeersState(func(prev sysPeersState) sysPeersState {
						if prev.gen != gen {
							return prev
						}
						next := prev
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return applyPeerDelRollbackAbort(prev, invCheck2, cseq2)
						}
						if invCheck2 {
							next.checkSeq = cseq2
							next.checkName = ""
						}
						next.checks = deletePeerCheckKey(prev.checks, pname)
						if prev.actSeq == actSeq {
							next.action = ""
							if prev.editingName == pname {
								next.adding = false
								next.editingName = ""
								next.nameBuf = ""
								next.urlBuf = ""
								next.keyBuf = ""
								next.profileBuf = ""
								next.noteBuf = ""
							}
							if wantFocus {
								target := "peers-add-toggle"
								if next.adding {
									if next.editingName != "" {
										target = "peer-url-in"
									} else {
										target = "peer-name-in"
									}
								}
								next.pendingFocusID = target
							}
						}
						if seqMatch && prev.seq <= rseq {
							next.seq = rseq
							next.loading = false
							next.loaded = true
							next.rollbackResync = false
							if lerr != nil {
								next.err = listErrMsg
							} else {
								next.err = ""
								next.resp = lr
							}
						}
						return next
					})
				}()
			}),
		)
		peerDelModal = keyedNode("peer-del-modal", uiModal(
			true,
			"Remove peer "+pname+"?",
			"",
			peerDelModalW,
			win.W,
			win.H,
			peerDelFooter,
			func() { setConfirmPeerDel(nil) },
			bodyNodes...,
		))
	}

	nodes := []m.Node{
		editorialSection(L, peersHeader, peersSectionRows...),
	}
	scrolls := estH > availH

	var peersHdrRight m.Node = refreshBtn("peers-refresh", "Refresh", func() {
		clearAllPeerChecks()
		reloadPeers(true)
	})
	if offline {
		peersHdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("peers-refresh", "Refresh", func() {
				clearAllPeerChecks()
				reloadPeers(true)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	peersScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, peersScrollRef, p.profile, profileSwitchSeq)
	peersScrollRescue := useSysScrollFocusRescue(c, "peers-scroll", scrolls, func() string {
		switch {
		case offline:
			return "peers-refresh"
		case peerAdding && peerEditing != "":
			return "peer-url-in"
		case peerAdding:
			return "peer-name-in"
		case !peerBusy:
			return "peers-add-toggle"
		default:
			return "peers-refresh"
		}
	})

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				peersScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocusID("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				peersScrollRescue.onBlurCapture(ev)
				clickGuard.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
						clickGuard.clearOrigin()
						setPendingFocusID("")
					}
				}
			},
		},
			paneHeader(L, th, paneTitleText(th, peersTitle), peersHdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("peers-scroll", scrolls),
				Focusable: scrolls,
				HandleRef: peersScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
		),
		peerDelModal,
	)
})
