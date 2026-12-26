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
	approvalsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	pausev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	securityv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1/securityv1connect"
	vaultv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

// Emergency Stop (PauseService: Get, Pause, Unpause)
var sysEmergencyStopComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysPauseState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		resp           *pausev1.GetResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		action         string
		reason         string
		pendingFocus   string
	}

	pauseState, updatePauseState := m.UseUpdater(c, sysPauseState{})
	pauseResp := pauseState.resp
	pauseLoading := pauseState.loading
	pauseLoaded := pauseState.loaded
	pauseRollbackResync := pauseState.rollbackResync
	pauseReason := pauseState.reason
	setPauseReason := func(v string) {
		updatePauseState(func(prev sysPauseState) sysPauseState {
			prev.reason = v
			return prev
		})
	}
	pauseAction := pauseState.action
	pauseBusy := pauseAction != ""
	pauseErr := pauseState.err
	pendingFocus := pauseState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	setPendingFocus := func(id string) {
		updatePauseState(func(prev sysPauseState) sysPauseState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil
	isPaused := pauseResp != nil && pauseResp.GetHolding() != nil
	hasOtherStops := pauseResp != nil && len(pauseResp.GetStops()) > 0
	pauseInitialPending := !pauseLoaded && pauseResp == nil && pauseErr == "" && !offline
	pausePending := pauseLoading || pauseInitialPending
	pausePrimaryTarget := func() string {
		if offline {
			return "pause-refresh"
		}
		if isPaused {
			return "sec-unpause"
		}
		return "sec-pause-reason"
	}

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if pauseInitialPending {
				prom.pending = true
				prom.autoFallbackID = "sec-pause-reason"
				appHandle.SetFocus("sec-pause-reason")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(pausePrimaryTarget())
			return nil
		}
		if prom.pending && !pauseInitialPending {
			prom.cancel()
			appHandle.SetFocus(pausePrimaryTarget())
		}
		return nil
	}, p.focusSeq, pauseInitialPending, pauseLoaded, isPaused, offline, uiModalOpen)

	loadPause := func(notifyOffline bool, wantFocus ...string) {
		focusTarget := ""
		if len(wantFocus) > 0 {
			focusTarget = wantFocus[0]
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := seqRef.Current.Add(1)
				updatePauseState(func(prev sysPauseState) sysPauseState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					if focusTarget != "" && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
						prev.pendingFocus = "__pause_primary__"
					}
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
					updatePauseState(func(prev sysPauseState) sysPauseState {
						if prev.gen != gen {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						if focusTarget != "" && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
							prev.pendingFocus = "__pause_primary__"
						}
						return prev
					})
				}
				return
			}
			gen := genRef.Current.Load()
			updatePauseState(func(prev sysPauseState) sysPauseState {
				if prev.gen != gen {
					return prev
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Emergency Stop", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updatePauseState(func(prev sysPauseState) sysPauseState {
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
					updatePauseState(func(prev sysPauseState) sysPauseState {
						if prev.gen != gen || prev.seq != seq {
							return prev
						}
						prev.loading = false
						if abortedForSwitch {
							if sameProfile {
								prev.rollbackResync = true
								if focusTarget != "" && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
									prev.pendingFocus = "__pause_primary__"
								}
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			r, err := pausev1connect.NewPauseServiceClient(cli.Conn()).Get(ctx, &pausev1.GetRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := scrubSlashError(err)
				committed = true
				updatePauseState(func(prev sysPauseState) sysPauseState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if focusTarget != "" && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "__pause_primary__"
							}
						}
						return prev
					}
					prev.err = errMsg
					if paneFocusedRef.Current.Load() || prev.pendingFocus != "" {
						prev.pendingFocus = "__pause_primary__"
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
				return
			}
			resolved := ""
			if focusTarget != "" && paneFocusedRef.Current.Load() {
				resolved = "sec-pause-prof"
				if r != nil && r.GetHolding() != nil {
					resolved = "sec-unpause"
				}
			}
			committed = true
			updatePauseState(func(prev sysPauseState) sysPauseState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
						if focusTarget != "" && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
							prev.pendingFocus = "__pause_primary__"
						}
					}
					return prev
				}
				prev.err = ""
				prev.resp = r
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				if resolved != "" {
					prev.pendingFocus = resolved
				}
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
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "pause-refresh"
				} else {
					nextPendingFocus = "__pause_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextPendingFocus = "pause-refresh"
		}
		updatePauseState(func(prev sysPauseState) sysPauseState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.rollbackResync = false
			next.err = ""
			next.action = ""
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.reason = ""
				next.resp = nil
				next.loading = false
				next.loaded = false
			}
			return next
		})
		loadPause(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	// Move focus cleanly across Pause and Resume button swaps once the replacement button mounts.
	pauseModalOpen := uiModalOpen || anyUIModalOpen()
	pauseModalClosing, pausePostModalTick := useSysModalCloseDelay(c, pauseModalOpen)
	useSysOfflineRefreshFocus(c, offline, pauseModalOpen || pauseModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "pause-refresh")
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !pauseRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !pauseState.loaded || pauseRollbackResync || (rollbackChanged && pauseState.loading) {
			loadPause(false)
		}
		return nil
	}, rollbackSeq, pauseRollbackResync)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || pauseModalOpen || pauseModalClosing || pauseBusy || pendingFocus == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "pause-refresh" || target == "__pause_primary__" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("pause-refresh")
			}
			return nil
		}
		if pauseRollbackResync || pauseLoading {
			return nil
		}
		if target == "__pause_primary__" {
			if pausePending {
				return nil
			}
			target = pausePrimaryTarget()
		} else if target == "sec-unpause" && !isPaused {
			target = "sec-pause-prof"
		} else if (target == "sec-pause-prof" || target == "sec-pause-reason") && isPaused {
			target = "sec-unpause"
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, isPaused, hasOtherStops, pauseBusy, pausePending, pauseLoading, pauseRollbackResync, pendingFocus, offline, uiModalOpen, scopePendingReset, pauseModalClosing, pausePostModalTick)

	applyPauseRollbackAbort := func(prev sysPauseState, reqSwitchSeq, actSeq uint64, clearReason bool) sysPauseState {
		next := prev
		if prev.actSeq == actSeq {
			next.action = ""
		}
		if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			if prev.actSeq == actSeq {
				if clearReason {
					next.reason = ""
				}
				if paneFocusedRef.Current.Load() && next.pendingFocus == "" {
					next.pendingFocus = "__pause_primary__"
				}
			}
			next.rollbackResync = true
		}
		return next
	}

	markPauseRollbackResync := func(reqSwitchSeq, gen, actSeq uint64, clearReason bool) {
		if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			updatePauseState(func(prev sysPauseState) sysPauseState {
				if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				return applyPauseRollbackAbort(prev, reqSwitchSeq, actSeq, clearReason)
			})
		}
	}

	finishPauseActionWithRefresh := func(svc pausev1connect.PauseServiceClient, reqSwitchSeq, startRollbackSeq, gen, actSeq uint64, fallbackFocus string, clearReason bool) bool {
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			markPauseRollbackResync(reqSwitchSeq, gen, actSeq, clearReason)
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		rseq := seqRef.Current.Add(1)
		rctx, rcancel := context.WithTimeout(p.app.Context(), 10*time.Second)
		r, rerr := svc.Get(rctx, &pausev1.GetRequest{})
		rcancel()
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			markPauseRollbackResync(reqSwitchSeq, gen, actSeq, clearReason)
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		seqMatch := seqRef.Current.Load() == rseq
		if seqMatch && rerr == nil {
			resolved := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				resolved = "sec-pause-prof"
				if r != nil && r.GetHolding() != nil {
					resolved = "sec-unpause"
				}
			}
			updatePauseState(func(prev sysPauseState) sysPauseState {
				if prev.gen != gen {
					return prev
				}
				next := prev
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					return applyPauseRollbackAbort(prev, reqSwitchSeq, actSeq, clearReason)
				}
				if prev.actSeq == actSeq {
					next.action = ""
					if clearReason {
						next.reason = ""
					}
					if resolved != "" {
						next.pendingFocus = resolved
					}
				}
				if prev.seq <= rseq {
					next.seq = rseq
					next.err = ""
					next.resp = r
					next.loading = false
					next.loaded = true
					next.rollbackResync = false
				}
				return next
			})
			return true
		}
		wantFallback := ""
		if !seqMatch && actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
			wantFallback = "__pause_primary__"
		}
		updatePauseState(func(prev sysPauseState) sysPauseState {
			if prev.gen != gen {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				return applyPauseRollbackAbort(prev, reqSwitchSeq, actSeq, clearReason)
			}
			if prev.actSeq != actSeq {
				return prev
			}
			prev.action = ""
			if clearReason {
				prev.reason = ""
			}
			if wantFallback != "" {
				prev.pendingFocus = wantFallback
			}
			return prev
		})
		if seqMatch && rerr != nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				loadPause(false, fallbackFocus)
			} else {
				markPauseRollbackResync(reqSwitchSeq, gen, actSeq, clearReason)
			}
		}
		return true
	}

	doPause := func(actionKey string, everything bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("warning", "Emergency Stop", "Not connected to server.")
			}
			return
		}
		if pauseBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		reason := strings.TrimSpace(pauseReason)
		prof := cmp.Or(strings.TrimSpace(p.profile), "default")
		paneFocusedRef.Current.Store(true)
		updatePauseState(func(prev sysPauseState) sysPauseState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updatePauseState(func(prev sysPauseState) sysPauseState {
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
			svc := pausev1connect.NewPauseServiceClient(cli.Conn())
			if _, err := svc.Pause(ctx, &pausev1.PauseRequest{
				Everything: everything,
				Reason:     reason,
			}); err != nil {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
					return
				}
				p.app.Notify("error", "Emergency Stop", scrubSlashError(err))
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markPauseRollbackResync(reqSwitchSeq, gen, actSeq, true)
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			note := "Paused profile " + prof + "."
			if everything {
				note = "Paused all profiles."
			}
			p.app.Notify("warning", "Emergency Stop", note)
			if finishPauseActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "sec-unpause", true) {
				committed = true
			}
		}()
	}

	doUnpauseReq := func(actionKey string, req *pausev1.UnpauseRequest) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("warning", "Emergency Stop", "Not connected to server.")
			}
			return
		}
		if pauseBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		prof := cmp.Or(strings.TrimSpace(req.GetProfile()), strings.TrimSpace(p.profile), "default")
		everything := req.GetEverything()
		paneFocusedRef.Current.Store(true)
		updatePauseState(func(prev sysPauseState) sysPauseState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updatePauseState(func(prev sysPauseState) sysPauseState {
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
			svc := pausev1connect.NewPauseServiceClient(cli.Conn())
			if _, err := svc.Unpause(ctx, req); err != nil {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
					return
				}
				p.app.Notify("error", "Emergency Stop", scrubSlashError(err))
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markPauseRollbackResync(reqSwitchSeq, gen, actSeq, false)
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			note := "Resumed profile " + prof + "."
			if everything {
				note = "Resumed all profiles."
			}
			p.app.Notify("success", "Emergency Stop", note)
			if finishPauseActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "sec-pause-prof", false) {
				committed = true
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	controlsDisabled := pauseBusy || offline
	tagLbl, tagCol := "Checking", th.FGSecondary
	switch {
	case offline:
		tagLbl, tagCol = "Disconnected", th.FGSecondary
	case pauseErr != "":
		tagLbl, tagCol = "Unavailable", th.Error
	case pauseResp == nil && pausePending:
		tagLbl, tagCol = "Checking", th.FGSecondary
	case pauseResp == nil:
		tagLbl, tagCol = "Unavailable", th.FGSecondary
	case isPaused:
		tagLbl, tagCol = "PAUSED", th.Error
	default:
		tagLbl, tagCol = "Running", th.Success
	}

	activeProf := cmp.Or(strings.TrimSpace(p.profile), "default")
	var body []m.Node
	estH := 2 * padY

	scopeSummary := fmt.Sprintf("Immediately halts autonomous activity, background jobs, and tool runs for profile %s or across all profiles.", activeProf)
	if isPaused {
		scopeSummary = fmt.Sprintf("Emergency stop is holding activity for profile %s. Resume when ready to restore normal operation.", activeProf)
	}
	body = append(body, m.Text(scopeSummary, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("pause-summary"))
	estH += settingsWrappedLines(scopeSummary, contentW)

	if offline {
		offlineMsg := "Not connected to server."
		body = append(body, m.Text(offlineMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("pause-banner"))
		estH += settingsWrappedLines(offlineMsg, contentW)
	} else if pauseErr != "" {
		errLine := "Failed to read pause status: " + pauseErr
		body = append(body, m.Text(errLine, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("pause-banner"))
		estH += settingsWrappedLines(errLine, contentW)
	} else if pauseResp == nil && !pausePending {
		emptyMsg := "Pause status unavailable."
		body = append(body, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("pause-banner"))
		estH += settingsWrappedLines(emptyMsg, contentW)
	}

	if isPaused {
		var statusRows []m.Node
		if h := pauseResp.GetHolding(); h != nil {
			rawMsg := cmp.Or(state.CleanText(h.GetNotice()), state.CleanText(h.GetReason()), "Emergency stop active ("+cmp.Or(h.GetScope(), "profile")+").")
			msg := cmp.Or(cleanPauseNotice(rawMsg), "Emergency stop active.")
			statusRows = append(statusRows, m.Text(msg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("pause-holding"))
			estH += settingsWrappedLines(msg, contentW)
		}
		statusRows = append(statusRows, m.Box(m.Props{
			Key:   "pause-resume-row",
			Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
		}, m.HStack(
			uiBtnLoading("sec-unpause", "Resume", m.ButtonSolid, m.RolePrimary, controlsDisabled, pauseAction == "unpause", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("sec-unpause")
				doUnpauseReq("unpause", &pausev1.UnpauseRequest{})
			}),
		).Gap(L.GapInline)))
		estH += 2

		var holdRows []m.Node
		idleHolds := 0
		for i, hold := range pauseResp.GetHolds() {
			if hold.GetWaiting() > 0 {
				line := fmt.Sprintf("· %s (%d waiting)", state.CleanText(hold.GetTitle()), hold.GetWaiting())
				holdRows = append(holdRows, m.Text(line, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key(fmt.Sprintf("ph-%d", i)))
				estH++
			} else {
				idleHolds++
			}
		}
		if idleHolds > 0 {
			summary := fmt.Sprintf("%s held · 0 waiting", pluralCount(idleHolds, "background subsystem", "background subsystems"))
			holdRows = append(holdRows, m.Text(summary, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("ph-idle"))
			estH++
		}
		if len(holdRows) > 0 {
			statusRows = append(statusRows, m.VStack(holdRows...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)).Key("pause-holds"))
			estH++
		}
		body = append(body,
			m.Divider().Key("pause-div"),
			keyedNode("pause-active", editorialSection(L, microLabel(th, "Active Stop"), statusRows...)),
		)
		estH += 3
	} else {
		var ctrlRows []m.Node
		if hasOtherStops {
			stops := pauseResp.GetStops()
			otherScopes := make([]string, 0, len(stops))
			for _, st := range stops {
				otherScopes = append(otherScopes, cmp.Or(state.CleanText(st.GetScope()), state.CleanText(st.GetProfile()), "other"))
			}
			otherText := "Other profiles paused: " + strings.Join(otherScopes, ", ")
			unpauseLbl := "Resume All"
			unpauseReq := &pausev1.UnpauseRequest{Everything: true}
			if len(stops) == 1 && stops[0].GetProfile() != "" {
				unpauseLbl = "Resume " + cmp.Or(state.CleanText(stops[0].GetProfile()), otherScopes[0])
				unpauseReq = &pausev1.UnpauseRequest{Profile: stops[0].GetProfile(), OnlyProfile: true}
			}
			ctrlRows = append(ctrlRows, m.Box(m.Props{
				Key:   "pause-others",
				Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
			}, m.HStack(
				m.Text(otherText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				uiBtnLoading("sec-unpause-others", unpauseLbl, m.ButtonFlat, m.RoleWarning, controlsDisabled, pauseAction == "unpause-others", func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin("sec-unpause-others")
					doUnpauseReq("unpause-others", unpauseReq)
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))))
			estH += 1 + max(1, settingsWrappedLines(otherText, max(12, contentW-m.StringWidth(unpauseLbl)-4-L.GapInline)))
		}

		onReasonChange := func(v string) {
			if controlsDisabled {
				return
			}
			focusPromRef.Current.cancel()
			setPauseReason(v)
		}
		reasonInput := m.Input(m.InputProps{
			ID:          "sec-pause-reason",
			Value:       &pauseReason,
			Placeholder: "Reason (optional)…",
			ReadOnly:    controlsDisabled,
			Rounded:     m.RadiusNone,
			OnChange:    onReasonChange,
			OnSubmit:    func(string) { doPause("pause-prof", false) },
			Style:       formInputStyle(th).Grow(1).MinW(16),
		})
		pauseProfBtn := uiBtnLoading("sec-pause-prof", "Pause Profile", m.ButtonFlat, m.RoleWarning, controlsDisabled, pauseAction == "pause-prof", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("sec-pause-prof")
			doPause("pause-prof", false)
		})
		pauseAllBtn := uiBtnLoading("sec-pause-all", "Pause All", m.ButtonSolid, m.RoleDanger, controlsDisabled, pauseAction == "pause-all", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("sec-pause-all")
			doPause("pause-all", true)
		})
		if contentW < 64 {
			pauseProfW := m.StringWidth("Pause Profile") + 4
			if pauseAction == "pause-prof" {
				pauseProfW += 2
			}
			pauseAllW := m.StringWidth("Pause All") + 4
			if pauseAction == "pause-all" {
				pauseAllW += 2
			}
			ctrlRows = append(ctrlRows,
				m.VStack(
					m.Input(m.InputProps{
						ID:          "sec-pause-reason",
						Value:       &pauseReason,
						Placeholder: "Reason (optional)…",
						ReadOnly:    controlsDisabled,
						Rounded:     m.RadiusNone,
						OnChange:    onReasonChange,
						OnSubmit:    func(string) { doPause("pause-prof", false) },
						Style:       formInputStyle(th).WPct(100),
					}),
					wrapActionRow(L, pauseProfBtn, pauseAllBtn),
				).Gap(1).Style(m.NewStyle().WPct(100)).Key("pause-input-row"),
			)
			pauseBtnLines := settingsWrapRowLines([]int{pauseProfW, pauseAllW}, L.GapInline, contentW)
			estH += 2 + pauseBtnLines + max(0, pauseBtnLines-1)*L.GapWrapY
		} else {
			ctrlRows = append(ctrlRows, m.HStack(
				reasonInput,
				pauseProfBtn,
				pauseAllBtn,
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("pause-input-row"))
			estH++
		}
		body = append(body,
			m.Divider().Key("pause-div"),
			keyedNode("pause-controls", editorialSection(L, microLabel(th, "Stop Controls"), ctrlRows...)),
		)
		estH += 3
	}

	estH += max(0, len(body)-1) * L.GapBlock
	scrolls := estH > availH

	hdrRight := m.HStack(
		statusTag(th, tagLbl, tagCol),
		m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
		refreshBtn("pause-refresh", "Refresh", func() { loadPause(true) }),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	pauseScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, pauseScrollRef, p.profile, profileSwitchSeq)
	pauseScrollRescue := useSysScrollFocusRescue(c, "pause-scroll", scrolls, func() string {
		if offline || (isPaused && pauseBusy && pauseAction != "unpause") {
			return "pause-refresh"
		}
		return pausePrimaryTarget()
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			pauseScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			pauseScrollRescue.onBlurCapture(ev)
			focusPromRef.Current.onBlurOutside(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocus("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, "Emergency Stop"), hdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("pause-scroll", scrolls),
			Focusable: scrolls,
			HandleRef: pauseScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(body...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
	)
})

// Approvals (ApprovalsService: List, Mode, Skip, Allow, Disallow)
var sysApprovalsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	activeSess := m.UseStore(c, p.app.Active)
	sessionID := activeSess.ID
	sessionIDRef := m.UseRef(c, &atomic.Value{})
	sessionIDRef.Current.Store(sessionID)
	getLiveSessionID := func() string {
		if v, ok := sessionIDRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}

	type sysApprState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		sid            string
		resp           *approvalsv1.ListResponse
		profileMode    string
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		action         string
		newRule        string
		pendingFocus   string
	}

	apprState, updateApprState := m.UseUpdater(c, sysApprState{})
	apprResp := apprState.resp
	profileApprMode := apprState.profileMode
	apprLoading := apprState.loading
	apprLoaded := apprState.loaded
	apprRollbackResync := apprState.rollbackResync
	apprErr := apprState.err
	apprAction := apprState.action
	apprBusy := apprAction != ""
	newRule := apprState.newRule
	setNewRule := func(v string) {
		updateApprState(func(prev sysApprState) sysApprState {
			prev.newRule = v
			return prev
		})
	}
	pendingFocus := apprState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	setPendingFocus := func(id string) {
		updateApprState(func(prev sysApprState) sysApprState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	scopeRef := m.UseRef(c, "")
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil

	effMode := ""
	if apprResp != nil {
		effMode = apprResp.GetEffectiveMode()
	}
	profMode := cmp.Or(profileApprMode, effMode)
	sessionOverride := apprResp != nil && (apprResp.GetSkipped() || apprResp.GetSessionMode() != "")
	modeIsNever := (strings.EqualFold(profMode, "off") || strings.EqualFold(profMode, "never") || strings.EqualFold(effMode, "off") || strings.EqualFold(effMode, "never")) && !sessionOverride
	skipped := apprResp != nil && apprResp.GetSkipped()
	skipAllowedByPolicy := true
	if apprResp != nil {
		if sChoices := apprResp.GetSessionChoices(); len(sChoices) > 0 {
			skipAllowedByPolicy = false
			for _, ch := range sChoices {
				if strings.EqualFold(ch.GetValue(), "off") {
					skipAllowedByPolicy = true
					break
				}
			}
		}
	}
	skipHardDisabled := sessionID == "" || apprResp == nil || apprResp.GetLaunched() || (!skipped && !skipAllowedByPolicy)
	skipToggleInvalid := apprResp == nil || apprResp.GetLaunched() || modeIsNever || skipHardDisabled

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
		}
	}, m.OnMount)

	apprInitialPending := !apprLoaded && apprResp == nil && apprErr == "" && !offline
	apprPrimaryTarget := func() string {
		if !offline && !apprBusy && apprResp != nil && apprErr == "" {
			if !apprResp.GetLaunched() {
				return "sec-mode-manual"
			}
			return "sec-allow-input"
		}
		return "appr-refresh"
	}

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if apprInitialPending {
				prom.pending = true
				prom.autoFallbackID = "appr-refresh"
				appHandle.SetFocus("appr-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(apprPrimaryTarget())
			return nil
		}
		if prom.pending && !apprInitialPending {
			prom.cancel()
			appHandle.SetFocus(apprPrimaryTarget())
		}
		return nil
	}, p.focusSeq, offline, apprInitialPending, apprLoaded, apprResp, apprErr, apprBusy, uiModalOpen)

	loadApprovals := func(notifyOffline bool, forSession ...string) {
		reqSwitchSeq := profileSwitchSeq
		sid := getLiveSessionID()
		if len(forSession) > 0 {
			sid = forSession[0]
			if getLiveSessionID() != sid {
				return
			}
		}
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := seqRef.Current.Add(1)
				updateApprState(func(prev sysApprState) sysApprState {
					if prev.gen != gen || getLiveSessionID() != sid {
						return prev
					}
					prev.seq = seq
					prev.sid = sid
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
					updateApprState(func(prev sysApprState) sysApprState {
						if prev.gen != gen || getLiveSessionID() != sid {
							return prev
						}
						prev.seq = seq
						prev.sid = sid
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			gen := genRef.Current.Load()
			curSID := getLiveSessionID()
			updateApprState(func(prev sysApprState) sysApprState {
				if prev.gen != gen {
					return prev
				}
				prev.sid = curSID
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Approvals", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateApprState(func(prev sysApprState) sysApprState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.sid = sid
			prev.loading = true
			prev.err = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && seqRef.Current.Load() == seq && getLiveSessionID() == sid {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateApprState(func(prev sysApprState) sysApprState {
						if prev.gen != gen || prev.seq != seq || prev.sid != sid || getLiveSessionID() != sid {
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
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq || getLiveSessionID() != sid {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := approvalsv1connect.NewApprovalsServiceClient(cli.Conn())
			r, err := svc.List(ctx, &approvalsv1.ListRequest{Session: sid})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq || getLiveSessionID() != sid {
				return
			}
			if err != nil {
				errMsg := scrubSlashError(err)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "__appr_primary__"
				}
				committed = true
				updateApprState(func(prev sysApprState) sysApprState {
					if prev.gen != gen || prev.seq != seq || prev.sid != sid || getLiveSessionID() != sid {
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
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			profModeVal := ""
			hasProfMode := false
			if r != nil {
				profModeVal = r.GetEffectiveMode()
				hasProfMode = true
				// Query profile-level mode separately when the active session has its own skip or mode override
				// so the profile Mode chips never snap to the session override, and defer storing apprResp
				// until both RPCs finish so sec-skip-toggle never unmounts mid-load.
				if sid != "" && (r.GetSkipped() || r.GetSessionMode() != "" || r.GetWinning() != "") {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						switchAborted = true
						return
					}
					pr, perr := svc.List(ctx, &approvalsv1.ListRequest{})
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						switchAborted = true
						return
					}
					if genRef.Current.Load() != gen || seqRef.Current.Load() != seq || getLiveSessionID() != sid {
						return
					}
					if perr == nil && pr != nil {
						profModeVal = pr.GetEffectiveMode()
					}
				}
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq || getLiveSessionID() != sid {
				return
			}
			committed = true
			updateApprState(func(prev sysApprState) sysApprState {
				if prev.gen != gen || prev.seq != seq || prev.sid != sid || getLiveSessionID() != sid {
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
				if hasProfMode {
					prev.profileMode = profModeVal
				}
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
		scope := fmt.Sprintf("%d\x00%s\x00%d", p.linkRev, p.profile, profileSwitchSeq)
		prevScope := scopeRef.Current
		scopeRef.Current = scope
		if prevScope != "" && prevScope != scope {
			newGen := genRef.Current.Add(1)
			newSeq := seqRef.Current.Add(1)
			newActSeq := actSeqRef.Current.Add(1)
			resetPendingThisCommit = true
			pendingFocusRef.Current = ""
			clickGuard.clearOrigin()
			nextPendingFocus := ""
			if profileChanged {
				focusPromRef.Current.cancel()
				if wasFocused {
					if isOfflineNow {
						nextPendingFocus = "appr-refresh"
					} else {
						nextPendingFocus = "__appr_primary__"
					}
				}
			} else if linkChanged && isOfflineNow && wasFocused {
				nextPendingFocus = "appr-refresh"
			}
			updateApprState(func(prev sysApprState) sysApprState {
				next := prev
				next.gen = newGen
				next.seq = newSeq
				next.actSeq = newActSeq
				next.sid = sessionID
				next.rollbackResync = false
				next.err = ""
				next.action = ""
				next.pendingFocus = nextPendingFocus
				if profileChanged {
					next.newRule = ""
					next.loading = false
					next.loaded = false
					next.resp = nil
					next.profileMode = ""
				}
				return next
			})
		}
		loadApprovals(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq, sessionID)

	apprModalOpen := uiModalOpen || anyUIModalOpen()
	apprModalClosing, apprPostModalTick := useSysModalCloseDelay(c, apprModalOpen)
	useSysOfflineRefreshFocus(c, offline, apprModalOpen || apprModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "appr-refresh")
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !apprRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !apprState.loaded || apprRollbackResync || (rollbackChanged && apprState.loading) || apprState.sid != sessionID {
			loadApprovals(false)
		}
		return nil
	}, rollbackSeq, apprRollbackResync)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || apprModalOpen || apprModalClosing || pendingFocus == "" || apprBusy || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "appr-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("appr-refresh")
			}
			return nil
		}
		if apprRollbackResync || apprLoading {
			return nil
		}
		if target == "__appr_primary__" || apprErr != "" ||
			(strings.HasPrefix(target, "sec-mode-") && (apprResp == nil || apprResp.GetLaunched())) ||
			(target == "sec-allow-input" && apprResp == nil) ||
			(target == "sec-skip-toggle" && skipToggleInvalid) {
			target = apprPrimaryTarget()
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, apprBusy, apprLoading, apprRollbackResync, apprResp, apprErr, skipToggleInvalid, uiModalOpen, scopePendingReset, apprModalClosing, apprPostModalTick)

	applyApprRollbackAbort := func(prev sysApprState, reqSwitchSeq, actSeq uint64, wantFocus string, clearNewRule bool) sysApprState {
		next := prev
		if prev.actSeq == actSeq {
			next.action = ""
		}
		if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			if prev.actSeq == actSeq {
				if clearNewRule {
					next.newRule = ""
				}
				if wantFocus != "" && paneFocusedRef.Current.Load() && next.pendingFocus == "" {
					next.pendingFocus = wantFocus
				}
			}
			next.rollbackResync = true
		}
		return next
	}

	markApprRollbackResync := func(reqSwitchSeq, gen, actSeq uint64, wantFocus string, clearNewRule bool) {
		if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			updateApprState(func(prev sysApprState) sysApprState {
				if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
			})
		}
	}

	finishApprovalsActionWithRefresh := func(svc approvalsv1connect.ApprovalsServiceClient, reqSwitchSeq, startRollbackSeq, gen, actSeq uint64, wantFocus string, clearNewRule bool, forSession ...string) bool {
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			markApprRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus, clearNewRule)
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		sid := getLiveSessionID()
		if len(forSession) > 0 {
			sid = forSession[0]
			if getLiveSessionID() != sid {
				focusTarget := ""
				if wantFocus != "" && actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					focusTarget = wantFocus
				}
				updateApprState(func(prev sysApprState) sysApprState {
					if prev.gen != gen {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
					}
					if prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if clearNewRule {
						prev.newRule = ""
					}
					if focusTarget != "" {
						prev.pendingFocus = focusTarget
					}
					return prev
				})
				return true
			}
		}
		rseq := seqRef.Current.Add(1)
		rctx, rcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
		defer rcancel()
		r, rerr := svc.List(rctx, &approvalsv1.ListRequest{Session: sid})
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			markApprRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus, clearNewRule)
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		focusTarget := ""
		if wantFocus != "" && actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
			focusTarget = wantFocus
		}
		seqMatch := seqRef.Current.Load() == rseq && getLiveSessionID() == sid
		if !seqMatch {
			updateApprState(func(prev sysApprState) sysApprState {
				if prev.gen != gen {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
				}
				if prev.actSeq != actSeq {
					return prev
				}
				prev.action = ""
				if clearNewRule {
					prev.newRule = ""
				}
				if focusTarget != "" {
					prev.pendingFocus = focusTarget
				}
				return prev
			})
			return true
		}
		if rerr != nil {
			errMsg := scrubSlashError(rerr)
			errFocus := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				errFocus = "__appr_primary__"
			}
			updateApprState(func(prev sysApprState) sysApprState {
				if prev.gen != gen {
					return prev
				}
				next := prev
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
				}
				if prev.actSeq == actSeq {
					next.action = ""
					if clearNewRule {
						next.newRule = ""
					}
					if errFocus != "" {
						next.pendingFocus = errFocus
					}
				}
				if prev.seq <= rseq && getLiveSessionID() == sid {
					next.seq = rseq
					next.sid = sid
					next.err = errMsg
					next.loading = false
					next.loaded = true
					next.rollbackResync = false
				}
				return next
			})
			return true
		}
		profModeVal := ""
		hasProfMode := false
		if r != nil {
			profModeVal = r.GetEffectiveMode()
			hasProfMode = true
			if sid != "" && (r.GetSkipped() || r.GetSessionMode() != "" || r.GetWinning() != "") {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markApprRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus, clearNewRule)
					return false
				}
				pr, perr := svc.List(rctx, &approvalsv1.ListRequest{})
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					markApprRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus, clearNewRule)
					return false
				}
				if genRef.Current.Load() != gen {
					return false
				}
				if perr == nil && pr != nil {
					if seqRef.Current.Load() != rseq || getLiveSessionID() != sid {
						updateApprState(func(prev sysApprState) sysApprState {
							if prev.gen != gen {
								return prev
							}
							if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
							}
							if prev.actSeq != actSeq {
								return prev
							}
							prev.action = ""
							if clearNewRule {
								prev.newRule = ""
							}
							if focusTarget != "" {
								prev.pendingFocus = focusTarget
							}
							return prev
						})
						return true
					}
					profModeVal = pr.GetEffectiveMode()
				}
			}
		}
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			markApprRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus, clearNewRule)
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		if seqRef.Current.Load() != rseq || getLiveSessionID() != sid {
			updateApprState(func(prev sysApprState) sysApprState {
				if prev.gen != gen {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
				}
				if prev.actSeq != actSeq {
					return prev
				}
				prev.action = ""
				if clearNewRule {
					prev.newRule = ""
				}
				if focusTarget != "" {
					prev.pendingFocus = focusTarget
				}
				return prev
			})
			return true
		}
		updateApprState(func(prev sysApprState) sysApprState {
			if prev.gen != gen {
				return prev
			}
			next := prev
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				return applyApprRollbackAbort(prev, reqSwitchSeq, actSeq, wantFocus, clearNewRule)
			}
			if prev.actSeq == actSeq {
				next.action = ""
				if clearNewRule {
					next.newRule = ""
				}
				if focusTarget != "" {
					next.pendingFocus = focusTarget
				}
			}
			if prev.seq <= rseq && getLiveSessionID() == sid {
				next.seq = rseq
				next.sid = sid
				next.err = ""
				next.resp = r
				if hasProfMode {
					next.profileMode = profModeVal
				}
				next.loading = false
				next.loaded = true
				next.rollbackResync = false
			}
			return next
		})
		return true
	}

	setProfileMode := func(mode string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Approvals", "Not connected to server.")
			}
			return
		}
		if apprBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		initFocus := ""
		if paneFocusedRef.Current.Load() {
			initFocus = "sec-mode-" + mode
		}
		updateApprState(func(prev sysApprState) sysApprState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "mode:" + mode
			if initFocus != "" {
				prev.pendingFocus = initFocus
			}
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updateApprState(func(prev sysApprState) sysApprState {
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
			svc := approvalsv1connect.NewApprovalsServiceClient(cli.Conn())
			r, err := svc.Mode(ctx, &approvalsv1.ModeRequest{Mode: mode})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if err == nil {
					markApprRollbackResync(reqSwitchSeq, gen, actSeq, "sec-mode-"+mode, false)
				}
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if err != nil {
				p.app.Notify("error", "Approvals", scrubSlashError(err))
				return
			}
			note := "Updated approval mode."
			if r != nil {
				if cleaned := scrubSlashText(r.GetNote()); cleaned != "" {
					note = cleaned
				}
			}
			p.app.Notify("success", "Approvals", note)
			if finishApprovalsActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "sec-mode-"+mode, false) {
				committed = true
			}
		}()
	}

	toggleSessionSkip := func(on bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Session Skip", "Not connected to server.")
			}
			return
		}
		if apprBusy || sessionID == "" {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		sid := sessionID
		curProfMode := profileApprMode
		if curProfMode == "" && apprResp != nil {
			curProfMode = apprResp.GetEffectiveMode()
		}
		updateApprState(func(prev sysApprState) sysApprState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "skip"
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updateApprState(func(prev sysApprState) sysApprState {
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
			svc := approvalsv1connect.NewApprovalsServiceClient(cli.Conn())
			r, err := svc.Skip(ctx, &approvalsv1.SkipRequest{
				Session: sid,
				On:      on,
			})
			wantFocus := "sec-skip-toggle"
			if !on && (strings.EqualFold(curProfMode, "off") || strings.EqualFold(curProfMode, "never")) {
				wantFocus = "sec-mode-off"
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if err == nil {
					markApprRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus, false)
				}
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if err != nil {
				p.app.Notify("error", "Session Skip", scrubSlashError(err))
				return
			}
			note := "Updated session skip."
			if r != nil {
				if cleaned := scrubSlashText(r.GetNote()); cleaned != "" {
					note = cleaned
				}
			}
			p.app.Notify("info", "Approvals", note)
			if finishApprovalsActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, wantFocus, false, sid) {
				committed = true
			}
		}()
	}

	addAllowRule := func(raw string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		pat := strings.TrimSpace(raw)
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Allowlist", "Not connected to server.")
			}
			return
		}
		if apprBusy || pat == "" {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		updateApprState(func(prev sysApprState) sysApprState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "allow-add"
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updateApprState(func(prev sysApprState) sysApprState {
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
			svc := approvalsv1connect.NewApprovalsServiceClient(cli.Conn())
			if _, err := svc.Allow(ctx, &approvalsv1.AllowRequest{
				Patterns: []string{pat},
			}); err != nil {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
					return
				}
				p.app.Notify("error", "Allowlist", scrubSlashError(err))
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markApprRollbackResync(reqSwitchSeq, gen, actSeq, "sec-allow-input", true)
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			p.app.Notify("success", "Allowlist", "Added "+pat+".")
			if finishApprovalsActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "sec-allow-input", true) {
				committed = true
			}
		}()
	}

	removeAllowRule := func(pat string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Allowlist", "Not connected to server.")
			}
			return
		}
		if apprBusy || pat == "" {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		updateApprState(func(prev sysApprState) sysApprState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "allow-rm:" + pat
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updateApprState(func(prev sysApprState) sysApprState {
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
			svc := approvalsv1connect.NewApprovalsServiceClient(cli.Conn())
			if _, err := svc.Disallow(ctx, &approvalsv1.DisallowRequest{
				Patterns: []string{pat},
			}); err != nil {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
					return
				}
				p.app.Notify("error", "Allowlist", scrubSlashError(err))
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markApprRollbackResync(reqSwitchSeq, gen, actSeq, "sec-allow-input", false)
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			p.app.Notify("info", "Allowlist", "Removed "+pat+".")
			if finishApprovalsActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "sec-allow-input", false) {
				committed = true
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)
	compactAppr := winH <= 26

	type modeBtnSpec struct {
		val   string
		title string
	}
	modeChoices := []modeBtnSpec{
		{val: "manual", title: "Always"},
		{val: "smart", title: "Smart"},
		{val: "off", title: "Never"},
	}

	modeTagLbl := ""
	for _, mc := range modeChoices {
		if strings.EqualFold(effMode, mc.val) {
			modeTagLbl = mc.title
			break
		}
	}
	if modeTagLbl == "" {
		modeTagLbl = cmp.Or(humanLabel(effMode), "Unknown")
	}
	hasApprOverride := apprResp != nil && (sessionOverride || apprResp.GetPinnedMode() != "" || apprResp.GetLaunched())
	if sessionOverride {
		if apprResp.GetSkipped() && strings.EqualFold(effMode, "off") {
			modeTagLbl = "Session: Skipping"
		} else {
			modeTagLbl = "Session: " + modeTagLbl
		}
	}
	modeTagCol := th.Primary
	switch strings.ToLower(effMode) {
	case "manual", "always":
		modeTagCol = th.Success
	case "off", "never":
		modeTagCol = th.Warning
	}

	var apprBody []m.Node
	apprH := 2
	var allowBody []m.Node
	allowH := 0

	apprControlsDisabled := apprBusy || offline
	apprPending := apprLoading || apprInitialPending
	if !offline && apprErr != "" {
		errLine := "Failed to load approvals: " + apprErr
		apprBody = append(apprBody, m.Text(errLine, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("appr-err"))
		apprH += settingsWrappedLines(errLine, contentW)
	} else if !offline && apprPending && apprResp == nil {
		apprBody = append(apprBody, m.Spinner(m.SpinnerProps{Label: "Loading approvals…"}).Key("appr-spinner"))
		apprH++
	} else if apprResp != nil {
		if offline {
			offMsg := "Not connected to server."
			apprBody = append(apprBody, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 1, 0).WrapMode(m.WrapWord)).Key("appr-offline"))
			apprH += 1 + settingsWrappedLines(offMsg, contentW)
		}
		if !apprResp.GetLaunched() {
			modeBtns := make([]m.Node, 0, len(modeChoices)+1)
			modeBtnWidths := make([]int, 0, len(modeChoices)+1)
			modeBtns = append(modeBtns, m.Text("Mode:", m.NewStyle().W(9).Fixed().FGColor(th.FGSecondary).NoWrapText()))
			modeBtnWidths = append(modeBtnWidths, 9)
			for _, mc := range modeChoices {
				val := mc.val
				isActive := strings.EqualFold(profMode, val)
				modeBtnWidths = append(modeBtnWidths, m.StringWidth(mc.title)+2)
				modeBtns = append(modeBtns, segmentedChipLoading("sec-mode-"+val, mc.title, m.Color{}, isActive, apprControlsDisabled, apprAction == "mode:"+val, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if apprControlsDisabled {
						return
					}
					clickGuard.markClickOrigin("sec-mode-" + val)
					setProfileMode(val)
				}))
			}
			apprBody = append(apprBody, keyedNode("appr-mode-row", wrapActionRow(L, modeBtns...)))
			modeLines := settingsWrapRowLines(modeBtnWidths, L.GapInline, contentW)
			apprH += modeLines + max(0, modeLines-1)*L.GapWrapY
		}

		winningNote := state.CleanText(apprResp.GetWinning())
		var noteParts []string
		if winningNote != "" {
			noteParts = append(noteParts, winningNote)
		}
		if apprResp.GetPinnedMode() != "" && !strings.Contains(strings.ToLower(winningNote), "pin") {
			noteParts = append(noteParts, "Managed pin: "+apprResp.GetPinnedMode())
		}
		if apprResp.GetLaunched() && winningNote == "" {
			noteParts = append(noteParts, "YOLO launch override active")
		}
		if sm := state.CleanText(apprResp.GetSessionMode()); sm != "" && !apprResp.GetSkipped() && winningNote == "" {
			noteParts = append(noteParts, "Session override: "+humanLabel(sm))
		}
		if len(noteParts) > 0 {
			noteLine := strings.Join(noteParts, " · ")
			apprBody = append(apprBody, m.Box(m.Props{Key: "appr-note", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
				m.Text(noteLine, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)),
			))
			apprH += 1 + settingsWrappedLines(noteLine, contentW)
		}

		var skipRowItems []m.Node
		var skipRowWidths []int
		if apprResp.GetLaunched() {
			msg := "Not prompting (Launch override)"
			skipRowWidths = []int{9, m.StringWidth(msg)}
			skipRowItems = []m.Node{
				m.Text("Session:", m.NewStyle().W(9).Fixed().FGColor(th.FGSecondary).NoWrapText()),
				m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
		} else if modeIsNever {
			msg := "Not prompting (Mode is Never)"
			skipRowWidths = []int{9, m.StringWidth(msg)}
			skipRowItems = []m.Node{
				m.Text("Session:", m.NewStyle().W(9).Fixed().FGColor(th.FGSecondary).NoWrapText()),
				m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
		} else {
			skipLbl, skipCol := "Prompting", th.Success
			if skipped {
				skipLbl, skipCol = "Skipping", th.Warning
			}
			skipDisabled := apprControlsDisabled || skipHardDisabled
			skipBtnLabel := "Skip Session Prompts"
			skipBtnRole := m.RoleDefault
			if skipped {
				skipBtnLabel = "Resume Session Prompts"
				skipBtnRole = m.RoleWarning
			}
			skipRowWidths = []int{9, m.StringWidth(skipLbl), 1, m.StringWidth(skipBtnLabel) + 4}
			skipRowItems = []m.Node{
				m.Text("Session:", m.NewStyle().W(9).Fixed().FGColor(th.FGSecondary).NoWrapText()),
				statusTag(th, skipLbl, skipCol),
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				uiBtnLoading("sec-skip-toggle", skipBtnLabel, m.ButtonFlat, skipBtnRole, skipDisabled, apprAction == "skip" && !skipHardDisabled, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin("sec-skip-toggle")
					toggleSessionSkip(!skipped)
				}),
			}
			if sessionID == "" {
				skipRowWidths = append(skipRowWidths, m.StringWidth("(open a chat session)"))
				skipRowItems = append(skipRowItems, m.Text("(open a chat session)", m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			}
		}
		skipRowNode := wrapActionRow(L, skipRowItems...)
		if !compactAppr {
			skipRowNode = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)}, skipRowNode)
			apprH++
		}
		apprBody = append(apprBody, keyedNode("appr-skip-row", skipRowNode))
		skipLines := settingsWrapRowLines(skipRowWidths, L.GapInline, contentW)
		apprH += skipLines + max(0, skipLines-1)*L.GapWrapY

		trimmedRule := strings.TrimSpace(newRule)
		addV, addR := m.ButtonFlat, m.RoleDefault
		if trimmedRule != "" && !apprControlsDisabled {
			addV, addR = m.ButtonSolid, m.RolePrimary
		}
		allowBody = append(allowBody, m.Box(m.Props{
			Key:   "al-input-row",
			Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
		}, m.HStack(
			m.Input(m.InputProps{
				ID:          "sec-allow-input",
				Value:       &newRule,
				ReadOnly:    apprControlsDisabled,
				Placeholder: "Add allowlist command or pattern…",
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					if apprControlsDisabled {
						return
					}
					focusPromRef.Current.cancel()
					setNewRule(v)
				},
				OnSubmit: addAllowRule,
				Style:    formInputStyle(th).Grow(1).MinW(12),
			}),
			uiBtnLoading("sec-allow-add", "Add", addV, addR, apprControlsDisabled || trimmedRule == "", apprAction == "allow-add", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("sec-allow-add")
				addAllowRule(newRule)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))))
		allowH += 4

		entries := apprResp.GetEntries()
		if len(entries) == 0 && len(apprResp.GetAllowed()) > 0 {
			for _, pat := range apprResp.GetAllowed() {
				entries = append(entries, &approvalsv1.Entry{Value: pat})
			}
		}
		if len(entries) == 0 {
			allowBody = append(allowBody, m.Text("No rules", m.NewStyle().FGColor(th.FGSecondary)).Key("al-empty"))
			allowH++
		} else {
			for i, e := range entries {
				val := e.GetValue()
				meta := cmp.Or(state.CleanText(e.GetTitle()), state.CleanText(e.GetAbout()), humanLabel(e.GetKind()))
				hasMeta := meta != "" && !strings.EqualFold(meta, val)
				var labelParts []m.Node
				if hasMeta {
					labelParts = []m.Node{
						m.Text(val, m.NewStyle().FGColor(th.FG).MaxWPct(65).Truncate()),
						m.Text("· "+meta, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					}
				} else {
					labelParts = []m.Node{
						m.Text(val, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					}
				}
				rmBtnID := fmt.Sprintf("sec-rm-%d", i)
				allowBody = append(allowBody, m.HStack(
					m.HStack(labelParts...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					uiBtnLoading(rmBtnID, "Remove", m.ButtonText, m.RoleDanger, apprControlsDisabled, apprAction == "allow-rm:"+val, func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						clickGuard.markClickOrigin(rmBtnID)
						removeAllowRule(val)
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)).Key(fmt.Sprintf("al-%d-%s", i, val)))
				allowH++
				if unsetMsg := scrubSlashText(e.GetUnset()); unsetMsg != "" {
					allowBody = append(allowBody, m.Text(unsetMsg, m.NewStyle().FGColor(th.Warning).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord)).Key(fmt.Sprintf("al-unset-%d-%s", i, val)))
					allowH += settingsWrappedLines(unsetMsg, max(1, contentW-2))
				}
			}
		}
	} else {
		emptyMsg := "Approval status unavailable."
		emptyKey := "appr-empty"
		if offline {
			emptyMsg = "Not connected to server."
			emptyKey = "appr-offline"
		}
		apprBody = append(apprBody, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key(emptyKey))
		apprH += settingsWrappedLines(emptyMsg, contentW)
	}

	nodes := []m.Node{
		keyedNode("appr-mode-sec", editorialSection(L, microLabel(th, "Approval Mode"), apprBody...)),
	}
	estH := 2*padY + apprH
	if len(allowBody) > 0 {
		nodes = append(nodes,
			m.Divider().Key("appr-allow-div"),
			keyedNode("appr-allow-sec", editorialSection(L, microLabel(th, "Command Allowlist"), allowBody...)),
		)
		estH += 1 + allowH
	}
	estH += max(0, len(nodes)-1) * L.GapBlock
	scrolls := estH > availH

	var hdrRight m.Node = refreshBtn("appr-refresh", "Refresh", func() { loadApprovals(true) })
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("appr-refresh", "Refresh", func() { loadApprovals(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	} else if hasApprOverride {
		hdrRight = m.HStack(
			statusTag(th, modeTagLbl, modeTagCol),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("appr-refresh", "Refresh", func() { loadApprovals(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	apprScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, apprScrollRef, p.profile, profileSwitchSeq)
	apprScrollRescue := useSysScrollFocusRescue(c, "appr-scroll", scrolls, apprPrimaryTarget)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			apprScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			apprScrollRescue.onBlurCapture(ev)
			focusPromRef.Current.onBlurOutside(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocus("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, "Approvals"), hdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("appr-scroll", scrolls),
			Focusable: scrolls,
			HandleRef: apprScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
	)
})

// Audit (SecurityService: Report, Audit, Repair, Dismiss)
var sysAuditComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysAuditState struct {
		gen            uint64
		auditSeq       uint64
		scanSeq        uint64
		actSeq         uint64
		report         *securityv1.Report
		loading        bool
		loaded         bool
		rollbackResync bool
		scanning       bool
		action         string
		err            string
		pendingFocus   string
	}

	auditState, updateAuditState := m.UseUpdater(c, sysAuditState{})
	secReport := auditState.report
	auditLoading := auditState.loading
	auditLoaded := auditState.loaded
	auditRollbackResync := auditState.rollbackResync
	secScanning := auditState.scanning
	secAction := auditState.action
	secBusy := secAction != ""
	secErr := auditState.err
	showDismissed, setShowDismissed := m.UseState(c, false)
	pendingFocus := auditState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	setPendingFocus := func(id string) {
		updateAuditState(func(prev sysAuditState) sysAuditState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	auditSeqRef := m.UseRef(c, &atomic.Uint64{})
	scanSeqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil
	auditInitialPending := !offline && !auditLoaded && secReport == nil && secErr == ""
	auditPending := auditLoading || auditInitialPending
	auditControlsDisabled := offline || secBusy || secScanning

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
			auditSeqRef.Current.Add(1)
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
		if offline || secBusy || secScanning {
			appHandle.SetFocus("audit-refresh")
		} else {
			appHandle.SetFocus("sec-scan-btn")
		}
		return nil
	}, p.focusSeq, offline, secBusy, secScanning, uiModalOpen)

	loadAuditReport := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := auditSeqRef.Current.Add(1)
				updateAuditState(func(prev sysAuditState) sysAuditState {
					if prev.gen != gen {
						return prev
					}
					prev.auditSeq = seq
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
					seq := auditSeqRef.Current.Add(1)
					updateAuditState(func(prev sysAuditState) sysAuditState {
						if prev.gen != gen {
							return prev
						}
						prev.auditSeq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			gen := genRef.Current.Load()
			updateAuditState(func(prev sysAuditState) sysAuditState {
				if prev.gen != gen {
					return prev
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Security Audit", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := auditSeqRef.Current.Add(1)
		updateAuditState(func(prev sysAuditState) sysAuditState {
			if prev.gen != gen {
				return prev
			}
			prev.auditSeq = seq
			prev.loading = true
			prev.err = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && auditSeqRef.Current.Load() == seq {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateAuditState(func(prev sysAuditState) sysAuditState {
						if prev.gen != gen || prev.auditSeq != seq {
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
			if genRef.Current.Load() != gen || auditSeqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Report(ctx, &securityv1.ReportRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || auditSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := scrubSlashError(err)
				committed = true
				updateAuditState(func(prev sysAuditState) sysAuditState {
					if prev.gen != gen || prev.auditSeq != seq {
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
			var nextRep *securityv1.Report
			hasRep := r != nil
			if hasRep {
				nextRep = r.GetReport()
			}
			committed = true
			updateAuditState(func(prev sysAuditState) sysAuditState {
				if prev.gen != gen || prev.auditSeq != seq {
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
				if hasRep {
					prev.report = nextRep
				}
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
		newAuditSeq := auditSeqRef.Current.Add(1)
		newScanSeq := scanSeqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			setShowDismissed(false)
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "audit-refresh"
				} else {
					nextPendingFocus = "sec-scan-btn"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextPendingFocus = "audit-refresh"
		}
		updateAuditState(func(prev sysAuditState) sysAuditState {
			next := prev
			next.gen = newGen
			next.auditSeq = newAuditSeq
			next.scanSeq = newScanSeq
			next.actSeq = newActSeq
			next.scanning = false
			next.loading = false
			next.rollbackResync = false
			next.err = ""
			next.action = ""
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.report = nil
				next.loaded = false
			}
			return next
		})
		loadAuditReport(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	auditModalOpen := uiModalOpen || anyUIModalOpen()
	auditModalClosing, auditPostModalTick := useSysModalCloseDelay(c, auditModalOpen)
	useSysOfflineRefreshFocus(c, offline, auditModalOpen || auditModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "audit-refresh")
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !auditRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !auditState.loaded || auditRollbackResync || (rollbackChanged && auditState.loading) {
			loadAuditReport(false)
		}
		return nil
	}, rollbackSeq, auditRollbackResync)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || auditModalOpen || auditModalClosing || pendingFocus == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "audit-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("audit-refresh")
			}
			return nil
		}
		if auditRollbackResync || auditLoading {
			return nil
		}
		if target == "sec-scan-btn" && (secBusy || secScanning) {
			return nil
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, secBusy, secScanning, auditLoading, auditRollbackResync, uiModalOpen, scopePendingReset, auditModalClosing, auditPostModalTick)

	markAuditRollbackResync := func(reqSwitchSeq, gen, actSeq uint64) {
		if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			updateAuditState(func(prev sysAuditState) sysAuditState {
				if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				if prev.actSeq == actSeq {
					prev.action = ""
					if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
						prev.pendingFocus = "sec-scan-btn"
					}
				}
				prev.rollbackResync = true
				return prev
			})
		}
	}

	runSecurityScan := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Security Audit", "Not connected to server.")
			}
			return
		}
		if secScanning || secBusy {
			return
		}
		gen := genRef.Current.Load()
		scanSeq := scanSeqRef.Current.Add(1)
		auditSeq := auditSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		initFocus := ""
		if paneFocusedRef.Current.Load() {
			initFocus = "sec-scan-btn"
		}
		updateAuditState(func(prev sysAuditState) sysAuditState {
			if prev.gen != gen {
				return prev
			}
			prev.scanSeq = scanSeq
			prev.auditSeq = auditSeq
			prev.scanning = true
			prev.err = ""
			prev.rollbackResync = false
			if initFocus != "" {
				prev.pendingFocus = initFocus
			}
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateAuditState(func(prev sysAuditState) sysAuditState {
						if prev.gen != gen {
							return prev
						}
						if prev.scanSeq == scanSeq {
							prev.scanning = false
						}
						if prev.auditSeq == auditSeq {
							prev.loading = false
							if abortedForSwitch {
								if sameProfile {
									prev.rollbackResync = true
								}
							} else {
								prev.loaded = true
							}
						} else if abortedForSwitch && sameProfile {
							prev.rollbackResync = true
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || scanSeqRef.Current.Load() != scanSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 45*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Audit(ctx, &securityv1.AuditRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || scanSeqRef.Current.Load() != scanSeq {
				return
			}
			postAuditSeq := auditSeqRef.Current.Add(1)
			if err != nil {
				msg := scrubSlashError(err)
				committed = true
				updateAuditState(func(prev sysAuditState) sysAuditState {
					if prev.gen != gen {
						return prev
					}
					if prev.scanSeq == scanSeq {
						prev.scanning = false
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.auditSeq <= postAuditSeq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if prev.auditSeq <= postAuditSeq {
						prev.auditSeq = postAuditSeq
						prev.err = msg
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Security Audit", msg)
				}
				return
			}
			var nextRep *securityv1.Report
			hasRep := r != nil
			if hasRep {
				nextRep = r.GetReport()
			}
			committed = true
			updateAuditState(func(prev sysAuditState) sysAuditState {
				if prev.gen != gen {
					return prev
				}
				if prev.scanSeq == scanSeq {
					prev.scanning = false
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.auditSeq <= postAuditSeq {
						prev.loading = false
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				if prev.auditSeq <= postAuditSeq {
					prev.auditSeq = postAuditSeq
					prev.err = ""
					if hasRep {
						prev.report = nextRep
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
				}
				return prev
			})
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("success", "Security Audit", "Scan complete.")
			}
		}()
	}

	repairFindings := func(actionKey string, ids []string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Security Repair", "Not connected to server.")
			}
			return
		}
		if secBusy || secScanning {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		auditSeq := auditSeqRef.Current.Add(1)
		updateAuditState(func(prev sysAuditState) sysAuditState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.auditSeq = auditSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateAuditState(func(prev sysAuditState) sysAuditState {
						if prev.gen != gen {
							return prev
						}
						if prev.actSeq == actSeq {
							prev.action = ""
						}
						if prev.auditSeq == auditSeq {
							prev.loading = false
						}
						if abortedForSwitch && sameProfile {
							prev.rollbackResync = true
							if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "sec-scan-btn"
							}
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Repair(ctx, &securityv1.RepairRequest{Ids: ids})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if err != nil {
				p.app.Notify("error", "Security Repair", scrubSlashError(err))
				return
			}
			var failedMsgs []string
			okCount := 0
			if r != nil {
				for _, rep := range r.GetRepaired() {
					if fail := scrubSlashText(rep.GetFailure()); fail != "" {
						lbl := cmp.Or(rewriteSlashFindingText(rep.GetTitle(), nil), state.CleanText(rep.GetTitle()), rep.GetId())
						if lbl != "" {
							failedMsgs = append(failedMsgs, lbl+": "+fail)
						} else {
							failedMsgs = append(failedMsgs, fail)
						}
					} else {
						okCount++
					}
				}
			}
			wantFocus := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				wantFocus = "sec-scan-btn"
			}
			hasReport := r != nil && r.GetReport() != nil && auditSeqRef.Current.Load() == auditSeq
			var nextRep *securityv1.Report
			if hasReport {
				nextRep = r.GetReport()
			}
			committed = true
			updateAuditState(func(prev sysAuditState) sysAuditState {
				if prev.gen != gen {
					return prev
				}
				next := prev
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.actSeq == actSeq {
						next.action = ""
					}
					if prev.auditSeq == auditSeq {
						next.loading = false
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						next.rollbackResync = true
						if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && next.pendingFocus == "" {
							next.pendingFocus = "sec-scan-btn"
						}
					}
					return next
				}
				if prev.actSeq == actSeq {
					next.action = ""
					if wantFocus != "" {
						next.pendingFocus = wantFocus
					}
				}
				if prev.auditSeq == auditSeq {
					next.loading = false
					if hasReport {
						next.err = ""
						next.report = nextRep
						next.loaded = true
						next.rollbackResync = false
					}
				}
				return next
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if !hasReport {
					markAuditRollbackResync(reqSwitchSeq, gen, actSeq)
				}
				return
			}
			if !hasReport {
				loadAuditReport(false)
			}
			switch {
			case len(failedMsgs) > 0:
				p.app.Notify("warning", "Security Repair", strings.Join(failedMsgs, "; "))
			case okCount > 0:
				p.app.Notify("success", "Security Repair", fmt.Sprintf("Repaired %s.", pluralCount(okCount, "finding", "findings")))
			default:
				p.app.Notify("info", "Security Repair", "No repairs applied.")
			}
		}()
	}

	dismissFinding := func(actionKey, id string, restore bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Security Audit", "Not connected to server.")
			}
			return
		}
		if secBusy || secScanning || id == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		auditSeq := auditSeqRef.Current.Add(1)
		updateAuditState(func(prev sysAuditState) sysAuditState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.auditSeq = auditSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateAuditState(func(prev sysAuditState) sysAuditState {
						if prev.gen != gen {
							return prev
						}
						if prev.actSeq == actSeq {
							prev.action = ""
						}
						if prev.auditSeq == auditSeq {
							prev.loading = false
						}
						if abortedForSwitch && sameProfile {
							prev.rollbackResync = true
							if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "sec-scan-btn"
							}
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Dismiss(ctx, &securityv1.DismissRequest{
				Ids:     []string{id},
				Restore: restore,
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if err != nil {
				p.app.Notify("error", "Security Audit", scrubSlashError(err))
				return
			}
			wantFocus := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				wantFocus = "sec-scan-btn"
			}
			hasReport := r != nil && r.GetReport() != nil && auditSeqRef.Current.Load() == auditSeq
			var nextRep *securityv1.Report
			if hasReport {
				nextRep = r.GetReport()
			}
			committed = true
			updateAuditState(func(prev sysAuditState) sysAuditState {
				if prev.gen != gen {
					return prev
				}
				next := prev
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.actSeq == actSeq {
						next.action = ""
					}
					if prev.auditSeq == auditSeq {
						next.loading = false
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						next.rollbackResync = true
						if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && next.pendingFocus == "" {
							next.pendingFocus = "sec-scan-btn"
						}
					}
					return next
				}
				if prev.actSeq == actSeq {
					next.action = ""
					if wantFocus != "" {
						next.pendingFocus = wantFocus
					}
				}
				if prev.auditSeq == auditSeq {
					next.loading = false
					if hasReport {
						next.err = ""
						next.report = nextRep
						next.loaded = true
						next.rollbackResync = false
					}
				}
				return next
			})
			if !hasReport {
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					loadAuditReport(false)
				} else {
					markAuditRollbackResync(reqSwitchSeq, gen, actSeq)
				}
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)
	wrapFindingHdr := contentW < 72

	openCount, dismissedCount, repairableCount := 0, 0, 0
	var visibleFindings []*securityv1.Finding
	if secReport != nil {
		for _, f := range secReport.GetFindings() {
			if f.GetDismissed() {
				dismissedCount++
				if showDismissed {
					visibleFindings = append(visibleFindings, f)
				}
			} else {
				openCount++
				if f.GetRepairs() != "" {
					repairableCount++
				}
				visibleFindings = append(visibleFindings, f)
			}
		}
	}

	auditTitle := "Audit"
	if secReport != nil {
		auditTitle = fmt.Sprintf("Audit (%d open)", openCount)
	}

	var auditActionBtns []m.Node
	var auditBtnWidths []int
	if secReport != nil && dismissedCount > 0 {
		lbl := "Show dismissed"
		if showDismissed {
			lbl = "Hide dismissed"
		}
		auditBtnWidths = append(auditBtnWidths, m.StringWidth(lbl))
		auditActionBtns = append(auditActionBtns, keyedNode("sec-toggle-dismissed", flushTextBtn("sec-toggle-dismissed", lbl, th.Primary, func() {
			setShowDismissed(!showDismissed)
		})))
	}
	if repairableCount > 0 {
		repAllW := m.StringWidth("Repair All") + 4
		if secAction == "repair-all" {
			repAllW += 2
		}
		auditBtnWidths = append(auditBtnWidths, repAllW)
		auditActionBtns = append(auditActionBtns, keyedNode("sec-repair-all", uiBtnLoading("sec-repair-all", "Repair All", m.ButtonFlat, m.RoleWarning, auditControlsDisabled, secAction == "repair-all", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("sec-repair-all")
			repairFindings("repair-all", nil)
		})))
	}
	scanBtnW := m.StringWidth("Scan") + 4
	if secScanning {
		scanBtnW += 2
	}
	auditBtnWidths = append(auditBtnWidths, scanBtnW)
	auditActionBtns = append(auditActionBtns, keyedNode("sec-scan-btn", uiBtnLoading("sec-scan-btn", "Scan", m.ButtonSolid, m.RolePrimary, auditControlsDisabled, secScanning, func() {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		clickGuard.markClickOrigin("sec-scan-btn")
		runSecurityScan()
	})))

	var summaryBody []m.Node
	if !offline && secErr != "" {
		summaryBody = append(summaryBody, m.Text("Audit error: "+secErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("sec-audit-err"))
	}
	auditLeadText := ""
	var auditLead m.Node
	switch {
	case offline && secReport == nil:
		auditLeadText = "Not connected to server."
		auditLead = m.Text(auditLeadText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord))
	case secScanning:
		auditLeadText = "Scanning…"
		auditLead = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}, m.Spinner(m.SpinnerProps{Label: auditLeadText}))
	case !offline && auditPending && secReport == nil:
		auditLeadText = "Loading report…"
		auditLead = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}, m.Spinner(m.SpinnerProps{Label: auditLeadText}))
	case secReport == nil:
		auditLeadText = "Not scanned"
		auditLead = m.Text(auditLeadText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate())
	default:
		sumParts := []string{
			pluralCount(len(secReport.GetChecks()), "check", "checks"),
			fmt.Sprintf("%d open", openCount),
		}
		if dismissedCount > 0 {
			sumParts = append(sumParts, fmt.Sprintf("%d dismissed", dismissedCount))
		}
		auditLeadText = strings.Join(sumParts, " · ")
		auditLead = m.Text(auditLeadText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate())
	}
	auditBtnsTotalW := max(0, len(auditBtnWidths)-1) * L.GapInline
	for _, bw := range auditBtnWidths {
		auditBtnsTotalW += bw
	}
	auditWrapBtns := m.StringWidth(auditLeadText)+L.GapCol+auditBtnsTotalW > contentW
	auditBtnsSt := m.NewStyle().Fixed().Align(m.AlignCenter).GapXY(L.GapInline, 0)
	auditRowSt := m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapCol, 0)
	if auditWrapBtns {
		auditBtnsSt = m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, L.GapWrapY).WrapItems()
		auditRowSt = m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapCol, L.GapWrapY).WrapItems()
	}
	summaryBody = append(summaryBody, m.HStack(
		auditLead,
		m.HStack(auditActionBtns...).Gap(0).Style(auditBtnsSt).Key("sec-audit-actions"),
	).Gap(0).Style(auditRowSt).Key("sec-audit-row"))

	if offline && secReport != nil {
		summaryBody = append(summaryBody, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("sec-audit-offline"))
	}
	if !secScanning && secReport != nil && len(visibleFindings) == 0 {
		summaryBody = append(summaryBody, m.Text("No open findings", m.NewStyle().FGColor(th.Success)).Key("sec-audit-clean"))
	}

	nodes := []m.Node{
		editorialSection(L, microLabel(th, "Security Audit"), summaryBody...),
	}
	estH := 2*padY + 3
	if offline && secReport == nil {
		estH += max(0, settingsWrappedLines(auditLeadText, contentW)-1)
	}
	if auditWrapBtns {
		btnLines := settingsWrapRowLines(auditBtnWidths, L.GapInline, contentW)
		estH += L.GapWrapY + btnLines + max(0, btnLines-1)*L.GapWrapY
	}
	if !offline && secErr != "" {
		estH += settingsWrappedLines("Audit error: "+secErr, contentW)
	}
	if offline && secReport != nil {
		estH += settingsWrappedLines("Not connected to server.", contentW)
	}
	if !secScanning && secReport != nil && len(visibleFindings) == 0 {
		estH++
	}

	if !secScanning && secReport != nil && len(visibleFindings) > 0 {
		nodes = append(nodes, m.Divider())
		estH++
		findingActGap := max(L.GapInline, L.GapTextBtn)
		for i, finding := range visibleFindings {
			f := finding
			fid := f.GetId()
			sev := strings.ToUpper(strings.TrimSpace(f.GetSeverity()))
			if sev == "" || sev == "UNKNOWN" {
				sev = "ADVISORY"
			}
			sevCol := severityColor(th, sev)
			if f.GetDismissed() {
				sev = "DISMISSED"
				sevCol = th.FGSecondary
			}
			var fBtns []m.Node
			var repairBtn m.Node
			repairBtnW := 0
			if !f.GetDismissed() && f.GetRepairs() != "" {
				repKey := "repair:" + fid
				repBtnID := fmt.Sprintf("sec-rep-%d", i)
				repairBtn = keyedNode("rep", uiBtnLoading(repBtnID, "Repair", m.ButtonFlat, m.RoleWarning, auditControlsDisabled, secAction == repKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin(repBtnID)
					repairFindings(repKey, []string{fid})
				}))
				repairBtnW = m.StringWidth("Repair") + 4
				if secAction == repKey {
					repairBtnW += 2
				}
				fBtns = append(fBtns, repairBtn)
			}
			var dismissBtn m.Node
			dismissBtnW := 0
			if f.GetDismissed() {
				restKey := "restore:" + fid
				restBtnID := fmt.Sprintf("sec-rest-%d", i)
				dismissBtn = keyedNode("rest", uiBtnLoading(restBtnID, "Restore", m.ButtonText, m.RolePrimary, auditControlsDisabled, secAction == restKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin(restBtnID)
					dismissFinding(restKey, fid, true)
				}))
				dismissBtnW = m.StringWidth("Restore")
				if secAction == restKey {
					dismissBtnW += 2
				}
			} else {
				disKey := "dismiss:" + fid
				disBtnID := fmt.Sprintf("sec-dis-%d", i)
				dismissBtn = keyedNode("dis", uiBtnLoading(disBtnID, "Dismiss", m.ButtonText, m.RoleDefault, auditControlsDisabled, secAction == disKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin(disBtnID)
					dismissFinding(disKey, fid, false)
				}))
				dismissBtnW = m.StringWidth("Dismiss")
				if secAction == disKey {
					dismissBtnW += 2
				}
			}
			fBtns = append(fBtns, dismissBtn)
			findingTitle := cmp.Or(rewriteSlashFindingText(f.GetTitle(), nil), state.CleanText(f.GetTitle()), fid)
			var fRows []m.Node
			fh := 1
			if wrapFindingHdr {
				titleLines := settingsWrappedLines(findingTitle, max(12, contentW-12))
				fh = titleLines
				fRows = append(fRows,
					m.HStack(
						statusTag(th, sev, sevCol),
						m.Text(findingTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).WrapMode(m.WrapWord)),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("hdr"),
				)
			} else {
				fRows = append(fRows, m.HStack(
					statusTag(th, sev, sevCol),
					m.Text(findingTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					m.HStack(fBtns...).Gap(findingActGap).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("hdr"))
			}
			cf := cleanDoctorFinding(condenseAdvisoryAbout(f.GetAbout()), f.GetFix())
			if !f.GetDismissed() {
				cf.actions = appendFindingMetaActions(cf.actions, f.GetSetting(), f.GetSlash())
			}
			if cf.detail != "" {
				fRows = append(fRows, m.Text(cf.detail, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)).Key("detail"))
				fh += settingsWrappedLines(cf.detail, contentW)
			}
			if cf.fix != "" {
				fRows = append(fRows, m.RichText(m.Props{
					Key:   "fix",
					Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
				},
					m.S("Fix: ", m.NewStyle().FGColor(th.FGSecondary).Bold()),
					m.S(cf.fix, m.NewStyle().FGColor(th.FG)),
				))
				fh += settingsWrappedLines("Fix: "+cf.fix, contentW)
			}
			var navBtns []m.Node
			var navWidths []int
			if !f.GetDismissed() && len(cf.actions) > 0 {
				for k, act := range cf.actions {
					if act.kind == "system" && act.target == "audit" {
						continue
					}
					if btn := buildDocNavBtn(fmt.Sprintf("sec-nav-%d-%d", i, k), act, p, th); btn != nil {
						navBtns = append(navBtns, keyedNode(fmt.Sprintf("nav-%d", k), btn))
						navWidths = append(navWidths, m.StringWidth(act.label))
					}
				}
			}
			if wrapFindingHdr {
				mergedBtns := make([]m.Node, 0, len(fBtns)+len(navBtns))
				mergedWidths := make([]int, 0, len(fBtns)+len(navBtns))
				if repairBtn != nil {
					mergedBtns = append(mergedBtns, repairBtn)
					mergedWidths = append(mergedWidths, repairBtnW)
				}
				mergedBtns = append(mergedBtns, navBtns...)
				mergedWidths = append(mergedWidths, navWidths...)
				if dismissBtn != nil {
					mergedBtns = append(mergedBtns, dismissBtn)
					mergedWidths = append(mergedWidths, dismissBtnW)
				}
				if len(mergedBtns) > 0 {
					fRows = append(fRows, m.HStack(mergedBtns...).Gap(0).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(findingActGap, L.GapWrapY).WrapItems(),
					).Key("acts"))
					actLines := settingsWrapRowLines(mergedWidths, findingActGap, contentW)
					fh += actLines + max(0, actLines-1)*L.GapWrapY
				}
			} else if len(navBtns) > 0 {
				fRows = append(fRows, keyedNode("acts", wrapTextActionRow(L, navBtns...)))
				navLines := settingsWrapRowLines(navWidths, L.GapTextBtn, contentW)
				fh += navLines + max(0, navLines-1)*L.GapWrapY
			}
			estH += fh
			nodes = append(nodes, keyedNode("secf-"+fid, m.VStack(fRows...).Gap(0).Style(m.NewStyle().WPct(100))))
		}
	}

	estH += max(0, len(nodes)-1) * L.GapBlock
	scrolls := estH > availH

	var hdrRight m.Node = refreshBtn("audit-refresh", "Refresh", func() { loadAuditReport(true) })
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("audit-refresh", "Refresh", func() { loadAuditReport(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	auditScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, auditScrollRef, p.profile, profileSwitchSeq)
	auditScrollRescue := useSysScrollFocusRescue(c, "audit-scroll", scrolls, func() string {
		if offline || secBusy || secScanning {
			return "audit-refresh"
		}
		return "sec-scan-btn"
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			auditScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			auditScrollRescue.onBlurCapture(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocus("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, auditTitle), hdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("audit-scroll", scrolls),
			Focusable: scrolls,
			HandleRef: auditScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
	)
})

// Vault (VaultService: List, MoveKey, SetSource, Unlock, Lock, Remove)
var sysVaultComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysVaultState struct {
		gen               uint64
		seq               uint64
		actSeq            uint64
		resp              *vaultv1.ListResponse
		loading           bool
		loaded            bool
		rollbackResync    bool
		err               string
		action            string
		unlockSourceName  string
		unlockSourceLabel string
		unlockPassBuf     string
		pendingFocus      string
	}

	vaultState, updateVaultState := m.UseUpdater(c, sysVaultState{})
	vaultResp := vaultState.resp
	vaultLoading := vaultState.loading
	vaultLoaded := vaultState.loaded
	vaultRollbackResync := vaultState.rollbackResync
	vaultErr := vaultState.err
	vaultAction := vaultState.action
	vaultBusy := vaultAction != ""
	unlockSourceName := vaultState.unlockSourceName
	unlockSourceLabel := vaultState.unlockSourceLabel
	unlockPassBuf := vaultState.unlockPassBuf
	setUnlockPassBuf := func(v string) {
		updateVaultState(func(prev sysVaultState) sysVaultState {
			prev.unlockPassBuf = v
			return prev
		})
	}
	pendingFocus := vaultState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	localModal := unlockSourceName != ""
	setPendingFocus := func(id string) {
		updateVaultState(func(prev sysVaultState) sysVaultState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
		}
	}, m.OnMount)

	firstFocusTarget := func() string {
		if !offline && vaultResp != nil && vaultErr == "" && !vaultBusy {
			if keyInfo := vaultResp.GetKey(); keyInfo != nil && len(keyInfo.GetMoves()) > 0 {
				return "vault-move-" + keyInfo.GetMoves()[0]
			}
			for _, src := range vaultResp.GetSources() {
				sName := src.GetName()
				sDisp := cmp.Or(state.CleanText(src.GetDisplayName()), sName)
				isMissing := strings.EqualFold(src.GetState(), "missing")
				isBrowserSrc := strings.Contains(strings.ToLower(sName), "browser") || strings.Contains(strings.ToLower(sDisp), "browser")
				if !isMissing {
					return "vault-src-" + sName
				}
				if isBrowserSrc && p.openSettings != nil {
					return "vault-cfg-browser"
				}
			}
		}
		return "vault-refresh"
	}

	vaultInitialPending := !vaultLoaded && vaultResp == nil && vaultErr == "" && !offline
	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if vaultInitialPending {
				prom.pending = true
				prom.autoFallbackID = "vault-refresh"
				appHandle.SetFocus("vault-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(firstFocusTarget())
			return nil
		}
		if prom.pending && !vaultInitialPending {
			prom.cancel()
			appHandle.SetFocus(firstFocusTarget())
		}
		return nil
	}, p.focusSeq, offline, vaultInitialPending, vaultLoaded, vaultResp, vaultErr, vaultBusy, uiModalOpen, localModal)

	vaultSourceStillLocked := func(vr *vaultv1.ListResponse, name string) bool {
		if vr == nil || name == "" {
			return false
		}
		for _, src := range vr.GetSources() {
			if src.GetName() == name {
				return !strings.EqualFold(src.GetState(), "missing") && src.GetLocked()
			}
		}
		return false
	}

	loadVault := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := seqRef.Current.Add(1)
				updateVaultState(func(prev sysVaultState) sysVaultState {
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
					updateVaultState(func(prev sysVaultState) sysVaultState {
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
			updateVaultState(func(prev sysVaultState) sysVaultState {
				if prev.gen != gen {
					return prev
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Vault", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateVaultState(func(prev sysVaultState) sysVaultState {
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
					updateVaultState(func(prev sysVaultState) sysVaultState {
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
			vr, verr := vaultv1connect.NewVaultServiceClient(cli.Conn()).List(ctx, &vaultv1.ListRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if verr != nil {
				errMsg := cleanVaultNote(state.ErrorMessage(verr))
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "__vault_primary__"
				}
				committed = true
				updateVaultState(func(prev sysVaultState) sysVaultState {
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
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			committed = true
			updateVaultState(func(prev sysVaultState) sysVaultState {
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
				prev.resp = vr
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				if prev.unlockSourceName != "" && !vaultSourceStillLocked(vr, prev.unlockSourceName) {
					prev.unlockSourceName = ""
					prev.unlockSourceLabel = ""
					prev.unlockPassBuf = ""
					if prev.pendingFocus == "" {
						prev.pendingFocus = "__vault_primary__"
					}
				}
				return prev
			})
		}()
	}

	markVaultRollbackResync := func(reqSwitchSeq, gen, actSeq uint64, wantFocus string) {
		if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			updateVaultState(func(prev sysVaultState) sysVaultState {
				if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				if prev.actSeq == actSeq {
					prev.action = ""
					if wantFocus != "" && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
						prev.pendingFocus = wantFocus
					}
				}
				prev.rollbackResync = true
				return prev
			})
		}
	}

	markVaultUnlockRollbackResync := func(reqSwitchSeq, gen, actSeq uint64, wantFocus string) {
		if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
			updateVaultState(func(prev sysVaultState) sysVaultState {
				if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					return prev
				}
				if prev.actSeq == actSeq {
					prev.action = ""
					if prev.unlockSourceName != "" && wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					prev.unlockSourceName = ""
					prev.unlockSourceLabel = ""
					prev.unlockPassBuf = ""
				}
				prev.rollbackResync = true
				return prev
			})
		}
	}

	finishVaultActionWithRefresh := func(svc vaultv1connect.VaultServiceClient, reqSwitchSeq, startRollbackSeq, gen, actSeq uint64, wantFocus string, closeUnlock bool, toggledSource ...string) bool {
		rollbackFocus := cmp.Or(wantFocus, "__vault_primary__")
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			if closeUnlock {
				markVaultUnlockRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus)
			} else {
				markVaultRollbackResync(reqSwitchSeq, gen, actSeq, rollbackFocus)
			}
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		rseq := seqRef.Current.Add(1)
		lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
		vr, verr := svc.List(lctx, &vaultv1.ListRequest{})
		lcancel()
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			if closeUnlock {
				markVaultUnlockRollbackResync(reqSwitchSeq, gen, actSeq, wantFocus)
			} else {
				markVaultRollbackResync(reqSwitchSeq, gen, actSeq, rollbackFocus)
			}
			return false
		}
		if genRef.Current.Load() != gen {
			return false
		}
		seqMatch := seqRef.Current.Load() == rseq
		var errMsg string
		if seqMatch && verr != nil {
			errMsg = cleanVaultNote(state.ErrorMessage(verr))
		}
		toggledName := ""
		if len(toggledSource) > 0 {
			toggledName = toggledSource[0]
		}
		sourceLost := false
		if seqMatch && wantFocus == "" {
			if verr != nil || vr == nil {
				sourceLost = true
			} else if toggledName != "" {
				sourceLost = true
				for _, src := range vr.GetSources() {
					if src.GetName() == toggledName {
						sourceLost = strings.EqualFold(src.GetState(), "missing")
						break
					}
				}
			}
		}
		focusTarget := ""
		if wantFocus != "" && (closeUnlock || paneFocusedRef.Current.Load()) && actSeqRef.Current.Load() == actSeq {
			focusTarget = wantFocus
		} else if sourceLost && paneFocusedRef.Current.Load() && actSeqRef.Current.Load() == actSeq {
			focusTarget = "__vault_primary__"
		}
		updateVaultState(func(prev sysVaultState) sysVaultState {
			if prev.gen != gen {
				return prev
			}
			next := prev
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if prev.actSeq == actSeq {
					next.action = ""
				}
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					if prev.actSeq == actSeq {
						if closeUnlock {
							if prev.unlockSourceName != "" && wantFocus != "" {
								next.pendingFocus = wantFocus
							}
							next.unlockSourceName = ""
							next.unlockSourceLabel = ""
							next.unlockPassBuf = ""
						} else if paneFocusedRef.Current.Load() && next.pendingFocus == "" {
							next.pendingFocus = rollbackFocus
						}
					}
					next.rollbackResync = true
				}
				return next
			}
			if prev.actSeq == actSeq {
				next.action = ""
				if closeUnlock {
					next.unlockSourceName = ""
					next.unlockSourceLabel = ""
					next.unlockPassBuf = ""
				}
				if focusTarget != "" {
					next.pendingFocus = focusTarget
				}
			}
			if seqMatch && prev.seq <= rseq {
				next.seq = rseq
				next.loading = false
				next.loaded = true
				next.rollbackResync = false
				if verr != nil {
					next.err = errMsg
				} else {
					next.err = ""
					next.resp = vr
					if next.unlockSourceName != "" && !vaultSourceStillLocked(vr, next.unlockSourceName) {
						next.unlockSourceName = ""
						next.unlockSourceLabel = ""
						next.unlockPassBuf = ""
						if next.pendingFocus == "" {
							next.pendingFocus = "__vault_primary__"
						}
					}
				}
			}
			return next
		})
		return true
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		hadModal := unlockSourceName != ""
		wasFocused := paneFocusedRef.Current.Load()
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			if wasFocused || hadModal {
				if isOfflineNow {
					nextPendingFocus = "vault-refresh"
				} else {
					nextPendingFocus = "__vault_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && (wasFocused || hadModal) {
			nextPendingFocus = "vault-refresh"
		} else if linkChanged && hadModal && wasFocused {
			nextPendingFocus = "__vault_primary__"
		}
		updateVaultState(func(prev sysVaultState) sysVaultState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.rollbackResync = false
			next.err = ""
			next.action = ""
			next.unlockSourceName = ""
			next.unlockSourceLabel = ""
			next.unlockPassBuf = ""
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.resp = nil
				next.loading = false
				next.loaded = false
			}
			return next
		})
		loadVault(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	vaultModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	vaultModalClosing, vaultPostModalTick := useSysModalCloseDelay(c, vaultModalOpen)
	useSysOfflineRefreshFocus(c, offline, vaultModalOpen || vaultModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "vault-refresh")
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !vaultRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !vaultState.loaded || vaultRollbackResync || (rollbackChanged && vaultState.loading) {
			loadVault(false)
		}
		return nil
	}, rollbackSeq, vaultRollbackResync)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || vaultModalOpen || vaultModalClosing || pendingFocus == "" || vaultBusy || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "vault-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("vault-refresh")
			}
			return nil
		}
		if vaultRollbackResync || vaultLoading {
			return nil
		}
		if target == "__vault_primary__" {
			target = firstFocusTarget()
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, vaultBusy, vaultLoading, vaultRollbackResync, uiModalOpen, localModal, vaultResp, vaultErr, scopePendingReset, vaultModalClosing, vaultPostModalTick)

	moveVaultKey := func(dest string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Vault Key", "Not connected to server.")
			}
			return
		}
		if vaultBusy || dest == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateVaultState(func(prev sysVaultState) sysVaultState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "move:" + dest
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updateVaultState(func(prev sysVaultState) sysVaultState {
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
			svc := vaultv1connect.NewVaultServiceClient(cli.Conn())
			r, err := svc.MoveKey(ctx, &vaultv1.MoveKeyRequest{To: dest})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if err == nil {
					markVaultRollbackResync(reqSwitchSeq, gen, actSeq, "__vault_primary__")
				}
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if err != nil {
				p.app.Notify("error", "Vault Key", cleanVaultNote(state.ErrorMessage(err)))
				return
			}
			note := "Moved vault key to " + humanLabel(dest) + "."
			if r != nil && r.GetNote() != "" {
				if cleaned := cleanVaultNote(r.GetNote()); cleaned != "" {
					note = cleaned
				}
			}
			p.app.Notify("success", "Vault Key", note)
			if finishVaultActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "__vault_primary__", false) {
				committed = true
			}
		}()
	}

	removeVaultItem := func(handle, label string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Vault", "Not connected to server.")
			}
			return
		}
		if vaultBusy || handle == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateVaultState(func(prev sysVaultState) sysVaultState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "rm:" + handle
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if !committed && actSeqRef.Current.Load() == actSeq {
					updateVaultState(func(prev sysVaultState) sysVaultState {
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
			svc := vaultv1connect.NewVaultServiceClient(cli.Conn())
			r, err := svc.Remove(ctx, &vaultv1.RemoveRequest{Handle: handle})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if err == nil {
					markVaultRollbackResync(reqSwitchSeq, gen, actSeq, "__vault_primary__")
				}
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if err != nil {
				p.app.Notify("error", "Vault", cleanVaultNote(state.ErrorMessage(err)))
				return
			}
			note := "Removed " + cmp.Or(label, handle) + "."
			if r != nil && r.GetNote() != "" {
				if cleaned := cleanVaultNote(r.GetNote()); cleaned != "" {
					note = cleaned
				}
			}
			p.app.Notify("info", "Vault", note)
			if finishVaultActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "__vault_primary__", false) {
				committed = true
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	var vaultSummary string
	if vaultResp != nil {
		vParts := []string{pluralCount(len(vaultResp.GetItems()), "item", "items")}
		if effW >= 90 {
			if st := state.CleanText(vaultResp.GetKey().GetStorage()); st != "" {
				vParts = append(vParts, "Key: "+humanLabel(st))
			}
		}
		if len(vaultResp.GetLocked()) > 0 {
			vParts = append(vParts, fmt.Sprintf("%d locked", len(vaultResp.GetLocked())))
		}
		vaultSummary = strings.Join(vParts, " · ")
	}

	var nodes []m.Node
	estH := 2 * padY

	vaultControlsDisabled := vaultBusy || offline
	vaultPending := vaultLoading || vaultInitialPending
	switch {
	case !offline && vaultErr != "":
		nodes = append(nodes, m.Text("Failed to load vault: "+vaultErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("vault-err"))
		estH += settingsWrappedLines("Failed to load vault: "+vaultErr, contentW)
	case !offline && vaultPending && vaultResp == nil:
		nodes = append(nodes, m.Spinner(m.SpinnerProps{Label: "Loading vault…"}).Key("vault-spinner"))
		estH++
	case vaultResp != nil:
		if offline {
			offMsg := "Not connected to server."
			nodes = append(nodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("vault-offline"))
			estH += settingsWrappedLines(offMsg, contentW)
		}
		if keyInfo := vaultResp.GetKey(); keyInfo != nil {
			keyLbl := "Key storage: " + cmp.Or(humanLabel(keyInfo.GetStorage()), "Local")
			moveBtns := make([]m.Node, 0, len(keyInfo.GetMoves())+1)
			moveWidths := make([]int, 0, len(keyInfo.GetMoves())+1)
			moveBtns = append(moveBtns, m.Text(keyLbl, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()).Key("vault-key-lbl"))
			moveWidths = append(moveWidths, m.StringWidth(keyLbl))
			for _, dest := range keyInfo.GetMoves() {
				target := dest
				btnLbl := "Move to " + humanLabel(target)
				moveKey := "move:" + target
				btnW := m.StringWidth(btnLbl) + 4
				if vaultAction == moveKey {
					btnW += 2
				}
				moveWidths = append(moveWidths, btnW)
				moveBtns = append(moveBtns, keyedNode("vault-move-"+target, uiBtnLoading("vault-move-"+target, btnLbl, m.ButtonFlat, m.RoleDefault, vaultControlsDisabled, vaultAction == moveKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin("vault-move-" + target)
					moveVaultKey(target)
				})))
			}
			nodes = append(nodes, keyedNode("vault-key-sec", editorialSection(L, microLabel(th, "Key Storage"), wrapActionRow(L, moveBtns...))))
			moveLines := settingsWrapRowLines(moveWidths, L.GapInline, contentW)
			estH += 2 + moveLines + max(0, moveLines-1)*L.GapWrapY
		}

		var srcRows []m.Node
		var missingExtVaults []string
		for i, src := range vaultResp.GetSources() {
			sName := src.GetName()
			sDisp := cmp.Or(state.CleanText(src.GetDisplayName()), sName)
			isOn := strings.EqualFold(src.GetState(), "on")
			isMissing := strings.EqualFold(src.GetState(), "missing")
			isBrowserSrc := strings.Contains(strings.ToLower(sName), "browser") || strings.Contains(strings.ToLower(sDisp), "browser")
			if !isBrowserSrc && isMissing {
				missingExtVaults = append(missingExtVaults, sDisp)
				continue
			}
			isReady := isOn && src.GetReady()
			isUnlocked := isOn && !src.GetLocked() && !src.GetReady()
			browserOff := isBrowserSrc && isBrowserRealProfileOff(src.GetMissing())
			browserErr := isBrowserSrc && isMissing && !browserOff
			sTag, sCol := cmp.Or(humanLabel(src.GetState()), "Off"), th.FGSecondary
			switch {
			case isMissing:
				switch {
				case browserOff:
					sTag, sCol = "Off", th.FGSecondary
				case isBrowserSrc:
					sTag, sCol = "Unavailable", th.Warning
				default:
					sTag, sCol = "Missing", th.FGSecondary
				}
			case src.GetLocked():
				sTag, sCol = "Locked", th.Warning
			case isReady:
				sTag, sCol = "Ready", th.Success
			case isUnlocked:
				sTag, sCol = "Unlocked", th.Success
			}
			var leadControl m.Node
			subIndent := switchLabelIndent
			if isMissing {
				subIndent = 2
				leadControl = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()},
					statusDotTrunc(th, "◦", sDisp, th.FGSecondary, th.FG, m.Color{}),
				)
			} else {
				srcKey := "src:" + sName
				leadControl = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()},
					uiSwitchBusy("vault-src-"+sName, isOn, vaultControlsDisabled, vaultAction == srcKey, sDisp, func(next bool) {
						reqSwitchSeq := profileSwitchSeq
						startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
						if scopePendingReset || !tokOK {
							return
						}
						cli := p.app.Client()
						if cli == nil {
							if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								p.app.Notify("error", sDisp, "Not connected to server.")
							}
							return
						}
						if vaultBusy {
							return
						}
						gen := genRef.Current.Load()
						actSeq := actSeqRef.Current.Add(1)
						updateVaultState(func(prev sysVaultState) sysVaultState {
							if prev.gen != gen {
								return prev
							}
							prev.actSeq = actSeq
							prev.action = srcKey
							return prev
						})
						go func() {
							committed := false
							defer func() {
								if !committed && actSeqRef.Current.Load() == actSeq {
									updateVaultState(func(prev sysVaultState) sysVaultState {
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
							svc := vaultv1connect.NewVaultServiceClient(cli.Conn())
							r, err := svc.SetSource(ctx, &vaultv1.SetSourceRequest{
								Name: sName,
								On:   next,
							})
							if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								if err == nil {
									markVaultRollbackResync(reqSwitchSeq, gen, actSeq, "__vault_primary__")
								}
								return
							}
							if genRef.Current.Load() != gen {
								return
							}
							if err != nil {
								p.app.Notify("error", sDisp, cleanVaultNote(state.ErrorMessage(err)))
								return
							}
							if r != nil && r.GetNote() != "" {
								if note := cleanVaultNote(r.GetNote()); note != "" {
									p.app.Notify("success", sDisp, note)
								}
							}
							if finishVaultActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "", false, sName) {
								committed = true
							}
						}()
					}),
				)
			}
			rowItems := []m.Node{
				keyedNode("vsrc-lead", leadControl),
				keyedNode("vsrc-tag", statusTag(th, sTag, sCol)),
			}
			if isBrowserSrc && p.openSettings != nil {
				rowItems = append(rowItems, keyedNode("vsrc-cfg", flushTextBtn("vault-cfg-browser", "Configure", th.Primary, func() {
					p.openSettings("browser", "browser.use_real_profile")
				})))
			} else if src.GetLocked() {
				unlockKey := "unlock:" + sName
				unlockBtnID := fmt.Sprintf("vault-unlock-%d", i)
				rowItems = append(rowItems, keyedNode("vsrc-unlock", uiBtnLoading(unlockBtnID, "Unlock", m.ButtonFlat, m.RolePrimary, vaultControlsDisabled, !offline && vaultAction == unlockKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if p.app.Client() == nil {
						p.app.Notify("error", sDisp, "Not connected to server.")
						return
					}
					clickGuard.markClickOrigin(unlockBtnID)
					updateVaultState(func(prev sysVaultState) sysVaultState {
						prev.unlockSourceName = sName
						prev.unlockSourceLabel = sDisp
						prev.unlockPassBuf = ""
						return prev
					})
				})))
			} else if isUnlocked {
				lockKey := "lock:" + sName
				lockBtnID := fmt.Sprintf("vault-lock-%d", i)
				rowItems = append(rowItems, keyedNode("vsrc-lock", uiBtnLoading(lockBtnID, "Lock", m.ButtonText, m.RoleDefault, vaultControlsDisabled, vaultAction == lockKey, func() {
					reqSwitchSeq := profileSwitchSeq
					startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
					if scopePendingReset || !tokOK {
						return
					}
					cli := p.app.Client()
					if cli == nil {
						if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							p.app.Notify("error", "Vault", "Not connected to server.")
						}
						return
					}
					if vaultBusy {
						return
					}
					clickGuard.markClickOrigin(lockBtnID)
					paneFocusedRef.Current.Store(true)
					gen := genRef.Current.Load()
					actSeq := actSeqRef.Current.Add(1)
					updateVaultState(func(prev sysVaultState) sysVaultState {
						if prev.gen != gen {
							return prev
						}
						prev.actSeq = actSeq
						prev.action = lockKey
						return prev
					})
					go func() {
						committed := false
						defer func() {
							if !committed && actSeqRef.Current.Load() == actSeq {
								updateVaultState(func(prev sysVaultState) sysVaultState {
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
						ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
						defer cancel()
						svc := vaultv1connect.NewVaultServiceClient(cli.Conn())
						if _, err := svc.Lock(ctx, &vaultv1.LockRequest{Name: sName}); err != nil {
							if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
								return
							}
							p.app.Notify("error", "Vault", cleanVaultNote(state.ErrorMessage(err)))
							return
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							markVaultRollbackResync(reqSwitchSeq, gen, actSeq, "__vault_primary__")
							return
						}
						if genRef.Current.Load() != gen {
							return
						}
						if finishVaultActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "__vault_primary__", false) {
							committed = true
						}
					}()
				})))
			}
			srcRows = append(srcRows, m.HStack(rowItems...).Gap(max(L.GapInline, L.GapTextBtn)).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("vsrc-"+sName))
			estH++
			if rawMiss := state.CleanText(src.GetMissing()); rawMiss != "" {
				miss := rawMiss
				missCol := th.FGSecondary
				if browserOff {
					miss = "Enable Real Browser Profile in Settings to use saved browser sign-ins."
				} else {
					miss = rewriteSlashFindingText(rawMiss, nil)
					if browserErr {
						missCol = th.Warning
					}
				}
				srcRows = append(srcRows, m.Text(miss, m.NewStyle().FGColor(missCol).PadTRBL(0, 0, 0, subIndent).WrapMode(m.WrapWord)).Key("vsrc-miss-"+sName))
				estH += settingsWrappedLines(miss, max(1, contentW-subIndent))
			}
		}
		if len(missingExtVaults) > 0 {
			note := "Not installed: " + strings.Join(missingExtVaults, ", ")
			noteSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
			if len(srcRows) > 0 {
				noteSt = noteSt.PadTRBL(1, 0, 0, 0)
				estH++
			}
			srcRows = append(srcRows, m.Text(note, noteSt).Key("vsrc-not-installed"))
			estH += settingsWrappedLines(note, contentW)
		}
		if len(srcRows) == 0 {
			srcRows = append(srcRows, m.Text("No vault sources configured.", m.NewStyle().FGColor(th.FGSecondary)).Key("vsrc-empty"))
			estH++
		}
		if len(nodes) > 0 {
			nodes = append(nodes, m.Divider().Key("vault-src-div"))
			estH++
		}
		nodes = append(nodes, keyedNode("vault-src-sec", editorialSection(L, microLabel(th, "Vault Sources"), srcRows...)))
		estH += 2

		var itemRows []m.Node
		if vItems := vaultResp.GetItems(); len(vItems) > 0 {
			for i, item := range vItems {
				it := item
				handle := it.GetHandle()
				label := cmp.Or(state.CleanText(it.GetLabel()), state.CleanText(it.GetIdentifier()), handle)
				var metaParts []string
				if k := state.CleanText(it.GetKind()); k != "" {
					metaParts = append(metaParts, humanLabel(k))
				}
				if orig := state.CleanText(it.GetOrigin()); orig != "" {
					metaParts = append(metaParts, orig)
				}
				if !it.GetLocal() && it.GetSource() != "" {
					metaParts = append(metaParts, state.CleanText(it.GetSource()))
				}
				itemCols := []m.Node{
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed()),
					m.Text(label, m.NewStyle().FGColor(th.FG).MaxWPct(50).Truncate()),
				}
				if len(metaParts) > 0 {
					itemCols = append(itemCols, m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()))
				} else {
					itemCols = append(itemCols, m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}))
				}
				if it.GetLocal() && handle != "" {
					rmBtnID := fmt.Sprintf("vault-rm-%d", i)
					itemCols = append(itemCols, uiBtnLoading(rmBtnID, "Remove", m.ButtonText, m.RoleDanger, vaultControlsDisabled, vaultAction == "rm:"+handle, func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						clickGuard.markClickOrigin(rmBtnID)
						removeVaultItem(handle, label)
					}))
				}
				itemRows = append(itemRows, m.HStack(itemCols...).Gap(max(L.GapInline, L.GapTextBtn)).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("vitem-%d-%s", i, handle)))
				estH++
			}
		} else {
			itemRows = append(itemRows, m.Text("No stored vault items.", m.NewStyle().FGColor(th.FGSecondary)).Key("vitem-empty"))
			estH++
		}
		nodes = append(nodes,
			m.Divider().Key("vault-items-div"),
			keyedNode("vault-items-sec", editorialSection(L, microLabel(th, "Stored Items"), itemRows...)),
		)
		estH += 3
	default:
		emptyMsg := "Vault unavailable."
		emptyKey := "vault-empty"
		if offline {
			emptyMsg = "Not connected to server."
			emptyKey = "vault-offline"
		}
		nodes = append(nodes, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key(emptyKey))
		estH += settingsWrappedLines(emptyMsg, contentW)
	}

	estH += max(0, len(nodes)-1) * L.GapBlock
	scrolls := estH > availH

	var unlockModal m.Node
	if unlockSourceName != "" {
		uName := unlockSourceName
		uLabel := cmp.Or(unlockSourceLabel, uName)
		unlockKey := "unlock:" + uName
		submitUnlock := func() {
			reqSwitchSeq := profileSwitchSeq
			startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
			if scopePendingReset || !tokOK {
				updateVaultState(func(prev sysVaultState) sysVaultState {
					prev.unlockSourceName = ""
					prev.unlockSourceLabel = ""
					prev.unlockPassBuf = ""
					return prev
				})
				return
			}
			pass := unlockPassBuf
			cli := p.app.Client()
			if cli == nil {
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", uLabel, "Not connected to server.")
				}
				return
			}
			if vaultBusy || pass == "" {
				return
			}
			paneFocusedRef.Current.Store(true)
			gen := genRef.Current.Load()
			actSeq := actSeqRef.Current.Add(1)
			updateVaultState(func(prev sysVaultState) sysVaultState {
				if prev.gen != gen {
					return prev
				}
				prev.actSeq = actSeq
				prev.action = unlockKey
				return prev
			})
			go func() {
				committed := false
				defer func() {
					if !committed && actSeqRef.Current.Load() == actSeq {
						updateVaultState(func(prev sysVaultState) sysVaultState {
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
				ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
				defer cancel()
				svc := vaultv1connect.NewVaultServiceClient(cli.Conn())
				r, err := svc.Unlock(ctx, &vaultv1.UnlockRequest{
					Name:           uName,
					MasterPassword: pass,
				})
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if err == nil {
						markVaultUnlockRollbackResync(reqSwitchSeq, gen, actSeq, "__vault_primary__")
					}
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				if err != nil {
					p.app.Notify("error", uLabel, cleanVaultNote(state.ErrorMessage(err)))
					return
				}
				note := "Unlocked " + uLabel + "."
				if r != nil && r.GetNote() != "" {
					if cleaned := cleanVaultNote(r.GetNote()); cleaned != "" {
						note = cleaned
					}
				}
				p.app.Notify("success", uLabel, note)
				if finishVaultActionWithRefresh(svc, reqSwitchSeq, startRollbackSeq, gen, actSeq, "__vault_primary__", true) {
					committed = true
				}
			}()
		}
		closeUnlock := func() {
			if vaultBusy {
				return
			}
			updateVaultState(func(prev sysVaultState) sysVaultState {
				prev.unlockSourceName = ""
				prev.unlockSourceLabel = ""
				prev.unlockPassBuf = ""
				return prev
			})
		}
		unlockModalW, _ := confirmModalMetrics(L, win.W, "Cancel", "Unlock")
		unlockBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth("Unlock") + 4
		unlockHintBudget := modalInnerW(unlockModalW, win.W) - L.GapCol - unlockBtnsW
		var unlockHintCands []string
		if unlockPassBuf != "" {
			unlockHintCands = []string{
				"⏎ unlock · tab focus · esc close",
				"⏎ unlock · tab · esc close",
				"⏎ unlock · tab · esc",
				"⏎ unlock · esc",
			}
		} else {
			unlockHintCands = []string{
				"tab focus · esc close",
				"tab · esc close",
				"esc close",
			}
		}
		unlockHint := unlockHintCands[len(unlockHintCands)-1]
		for _, cand := range unlockHintCands {
			if m.StringWidth(cand) <= unlockHintBudget {
				unlockHint = cand
				break
			}
		}
		unlockFooter := modalFooter(L, th, unlockHint,
			uiBtn("vault-unlock-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, vaultBusy, closeUnlock),
			uiBtnLoading("vault-unlock-submit", "Unlock", m.ButtonSolid, m.RolePrimary, vaultControlsDisabled || unlockPassBuf == "", vaultAction == unlockKey, submitUnlock),
		)
		unlockModal = keyedNode("vault-unlock-modal", uiModal(
			true,
			"Unlock "+uLabel,
			"Master password is kept in memory only until locked or timed out.",
			unlockModalW,
			win.W,
			win.H,
			unlockFooter,
			closeUnlock,
			m.Input(m.InputProps{
				ID:          "vault-unlock-pass",
				Value:       &unlockPassBuf,
				ReadOnly:    vaultBusy,
				Password:    true,
				AutoFocus:   true,
				Placeholder: "Master password…",
				Rounded:     m.RadiusNone,
				OnChange:    setUnlockPassBuf,
				OnSubmit:    func(string) { submitUnlock() },
				Style:       formInputStyle(th).WPct(100),
			}),
		))
	}

	var hdrRight m.Node = refreshBtn("vault-refresh", "Refresh", func() { loadVault(true) })
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("vault-refresh", "Refresh", func() { loadVault(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	} else if vaultSummary != "" {
		maxSummaryW := effW - 2*L.PaneX - L.GapCol - (m.StringWidth("Vault") + 1) - (2*L.GapInline + 1 + m.StringWidth("Refresh"))
		if maxSummaryW >= 8 {
			hdrRight = m.HStack(
				m.Text(vaultSummary, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().MaxW(maxSummaryW).MinW(0).Truncate()),
				m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
				refreshBtn("vault-refresh", "Refresh", func() { loadVault(true) }),
			).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Shrink(1))
		}
	}

	vaultScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, vaultScrollRef, p.profile, profileSwitchSeq)
	vaultScrollRescue := useSysScrollFocusRescue(c, "vault-scroll", scrolls, firstFocusTarget)

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				vaultScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
				focusPromRef.Current.onFocusCapture(ev)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocus("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				vaultScrollRescue.onBlurCapture(ev)
				focusPromRef.Current.onBlurOutside(ev)
				clickGuard.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
						clickGuard.clearOrigin()
						setPendingFocus("")
					}
				}
			},
		},
			paneHeader(L, th, paneTitleText(th, "Vault"), hdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("vault-scroll", scrolls),
				Focusable: scrolls,
				HandleRef: vaultScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
		),
		unlockModal,
	)
})

// Secrets (SecretService: Sources, Reload, Switch)
var sysSecretsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysSecretsState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		resp           *secretsv1.SourcesResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		action         string
		pendingFocus   string
	}

	secretsState, updateSecretsState := m.UseUpdater(c, sysSecretsState{})
	secretsResp := secretsState.resp
	secretsLoading := secretsState.loading
	secretsLoaded := secretsState.loaded
	secretsRollbackResync := secretsState.rollbackResync
	secretsErr := secretsState.err
	secretsAction := secretsState.action
	secretsBusy := secretsAction != ""
	pendingFocus := secretsState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	setPendingFocus := func(id string) {
		updateSecretsState(func(prev sysSecretsState) sysSecretsState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			actSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	secretsPrimaryTarget := func() string {
		if !offline && secretsResp != nil && secretsErr == "" && !secretsBusy {
			for _, s := range secretsResp.GetSources() {
				name := s.GetName()
				needsText := cmp.Or(cleanSecretsGuidance(s.GetNeeds()), cleanSecretsGuidance(s.GetLacks()))
				if needsText == "" {
					return "sec-store-" + name
				}
				if strings.TrimSpace(s.GetSection()) != "" && p.openSettings != nil {
					return "sec-store-cfg-" + name
				}
			}
		}
		return "secrets-refresh"
	}

	secretsInitialPending := !secretsLoaded && secretsResp == nil && secretsErr == "" && !offline
	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if secretsInitialPending {
				prom.pending = true
				prom.autoFallbackID = "secrets-refresh"
				appHandle.SetFocus("secrets-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(secretsPrimaryTarget())
			return nil
		}
		if prom.pending && !secretsInitialPending {
			prom.cancel()
			appHandle.SetFocus(secretsPrimaryTarget())
		}
		return nil
	}, p.focusSeq, offline, secretsInitialPending, secretsLoaded, secretsResp, secretsErr, secretsBusy, uiModalOpen)

	loadSecrets := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !tokOK {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				seq := seqRef.Current.Add(1)
				updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
					updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
			updateSecretsState(func(prev sysSecretsState) sysSecretsState {
				if prev.gen != gen {
					return prev
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
					updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
			sr, serr := secretsv1connect.NewSecretServiceClient(cli.Conn()).Sources(ctx, &secretsv1.SourcesRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if serr != nil {
				errMsg := cleanSecretsGuidance(state.ErrorMessage(serr))
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "__secrets_primary__"
				}
				committed = true
				updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			committed = true
			updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
				prev.resp = sr
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	refreshSecrets := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Secrets", "Not connected to server.")
			}
			return
		}
		if secretsBusy {
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		actSeq := actSeqRef.Current.Add(1)
		updateSecretsState(func(prev sysSecretsState) sysSecretsState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.actSeq = actSeq
			prev.loading = prev.resp == nil
			prev.err = ""
			prev.rollbackResync = false
			prev.action = "reload"
			return prev
		})
		go func() {
			committed := false
			switchAborted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && (actSeqRef.Current.Load() == actSeq || seqRef.Current.Load() == seq) {
					abortedForSwitch := switchAborted || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					sameProfile := sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateSecretsState(func(prev sysSecretsState) sysSecretsState {
						if prev.gen != gen {
							return prev
						}
						if prev.actSeq == actSeq {
							prev.action = ""
						}
						if prev.seq == seq {
							prev.loading = false
							if abortedForSwitch {
								if sameProfile {
									prev.rollbackResync = true
								}
							} else {
								prev.loaded = true
							}
						} else if abortedForSwitch && sameProfile {
							prev.rollbackResync = true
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
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := secretsv1connect.NewSecretServiceClient(cli.Conn())
			sr, serr := svc.Reload(ctx, &secretsv1.ReloadRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				switchAborted = true
				return
			}
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if serr != nil {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					switchAborted = true
					return
				}
				if sr2, serr2 := svc.Sources(ctx, &secretsv1.SourcesRequest{}); serr2 == nil {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						switchAborted = true
						return
					}
					if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
						return
					}
					committed = true
					updateSecretsState(func(prev sysSecretsState) sysSecretsState {
						if prev.gen != gen {
							return prev
						}
						if prev.actSeq == actSeq {
							prev.action = ""
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							if prev.seq == seq {
								prev.loading = false
							}
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
							}
							return prev
						}
						if prev.seq == seq {
							prev.err = ""
							prev.resp = sr2
							prev.loading = false
							prev.loaded = true
							prev.rollbackResync = false
						}
						return prev
					})
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					switchAborted = true
					return
				}
				if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				errMsg := cleanSecretsGuidance(state.ErrorMessage(serr))
				committed = true
				updateSecretsState(func(prev sysSecretsState) sysSecretsState {
					if prev.gen != gen {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.actSeq == actSeq {
							prev.action = ""
						}
						if prev.seq == seq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if prev.actSeq == actSeq {
						prev.action = ""
						if paneFocusedRef.Current.Load() {
							prev.pendingFocus = "__secrets_primary__"
						}
					}
					if prev.seq == seq {
						prev.err = errMsg
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
				return
			}
			committed = true
			updateSecretsState(func(prev sysSecretsState) sysSecretsState {
				if prev.gen != gen {
					return prev
				}
				if prev.actSeq == actSeq {
					prev.action = ""
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.seq == seq {
						prev.loading = false
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				if prev.seq == seq {
					prev.err = ""
					prev.resp = sr
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
				}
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
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "secrets-refresh"
				} else {
					nextPendingFocus = "__secrets_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextPendingFocus = "secrets-refresh"
		}
		updateSecretsState(func(prev sysSecretsState) sysSecretsState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.rollbackResync = false
			next.err = ""
			next.action = ""
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.resp = nil
				next.loading = false
				next.loaded = false
			}
			return next
		})
		loadSecrets()
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !secretsRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !secretsState.loaded || secretsRollbackResync || (rollbackChanged && secretsState.loading) {
			loadSecrets()
		}
		return nil
	}, rollbackSeq, secretsRollbackResync)

	secretsModalOpen := uiModalOpen || anyUIModalOpen()
	secretsModalClosing, secretsPostModalTick := useSysModalCloseDelay(c, secretsModalOpen)
	useSysOfflineRefreshFocus(c, offline, secretsModalOpen || secretsModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "secrets-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || secretsModalOpen || secretsModalClosing || pendingFocus == "" || secretsBusy || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "secrets-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("secrets-refresh")
			}
			return nil
		}
		if secretsRollbackResync || secretsLoading {
			return nil
		}
		if target == "__secrets_primary__" {
			target = secretsPrimaryTarget()
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, secretsBusy, secretsLoading, secretsRollbackResync, secretsResp, secretsErr, uiModalOpen, scopePendingReset, secretsModalClosing, secretsPostModalTick)

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	secretsControlsDisabled := secretsBusy || offline
	secretsPending := secretsLoading || secretsInitialPending
	var secretBody []m.Node
	estH := 2*padY + 2
	switch {
	case !offline && secretsErr != "":
		secretBody = append(secretBody, m.Text(secretsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estH += settingsWrappedLines(secretsErr, contentW)
	case !offline && (secretsPending || secretsBusy) && secretsResp == nil:
		secretBody = append(secretBody, m.Spinner(m.SpinnerProps{Label: "Loading secret stores…"}))
		estH++
	case secretsResp != nil:
		if offline {
			offMsg := "Not connected to server."
			secretBody = append(secretBody, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 1, 0).WrapMode(m.WrapWord)))
			estH += 1 + settingsWrappedLines(offMsg, contentW)
		}
		srcs := secretsResp.GetSources()
		if len(srcs) == 0 {
			secretBody = append(secretBody, m.Text("None configured", m.NewStyle().FGColor(th.FGSecondary)))
			estH++
		} else {
			for _, src := range srcs {
				s := src
				name := s.GetName()
				disp := cmp.Or(state.CleanText(s.GetLabel()), name)
				on := s.GetEnabled()
				errText := cleanSecretsGuidance(s.GetError())
				remedyText := cleanSecretsGuidance(s.GetRemedy())
				needsText := cmp.Or(cleanSecretsGuidance(s.GetNeeds()), cleanSecretsGuidance(s.GetLacks()))
				incomplete := needsText != ""
				secSection := strings.TrimSpace(s.GetSection())
				inlineNeeds := errText == "" && remedyText == "" && incomplete &&
					m.StringWidth(needsText) <= min(32, contentW/2)
				var storeTag m.Node
				if errText != "" {
					storeTag = statusTag(th, "Error", th.Error)
				} else if inlineNeeds {
					storeTag = statusTag(th, needsText, th.Warning)
				} else if incomplete {
					storeTag = statusTag(th, "Incomplete", th.Warning)
				} else if on {
					if fills := s.GetFills(); fills > 0 {
						storeTag = statusTag(th, pluralCount(int(fills), "fill", "fills"), th.Success)
					} else {
						storeTag = statusTag(th, "Active", th.Success)
					}
				}
				var leadNode m.Node
				subIndent := switchLabelIndent
				if incomplete {
					subIndent = 2
					leadNode = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()},
						statusDotTrunc(th, "◦", disp, th.FGSecondary, th.FG, m.Color{}),
					)
				} else {
					swKey := "switch:" + name
					leadNode = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()},
						uiSwitchBusy("sec-store-"+name, on, secretsControlsDisabled, secretsAction == swKey, disp, func(next bool) {
							reqSwitchSeq := profileSwitchSeq
							startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
							if scopePendingReset || !tokOK {
								return
							}
							cli := p.app.Client()
							if cli == nil {
								if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
									p.app.Notify("error", disp, "Not connected to server.")
								}
								return
							}
							if secretsBusy {
								return
							}
							gen := genRef.Current.Load()
							actSeq := actSeqRef.Current.Add(1)
							updateSecretsState(func(prev sysSecretsState) sysSecretsState {
								if prev.gen != gen {
									return prev
								}
								prev.actSeq = actSeq
								prev.action = swKey
								return prev
							})
							go func() {
								committed := false
								defer func() {
									if !committed && genRef.Current.Load() == gen && actSeqRef.Current.Load() == actSeq {
										updateSecretsState(func(prev sysSecretsState) sysSecretsState {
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
								svc := secretsv1connect.NewSecretServiceClient(cli.Conn())
								if _, err := svc.Switch(ctx, &secretsv1.SwitchRequest{
									Name: name,
									On:   next,
								}); err != nil {
									if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
										return
									}
									p.app.Notify("error", disp, cleanSecretsGuidance(state.ErrorMessage(err)))
									return
								}
								markSecretsRollbackResync := func() {
									if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
										updateSecretsState(func(prev sysSecretsState) sysSecretsState {
											if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
												return prev
											}
											if prev.actSeq == actSeq {
												prev.action = ""
												if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
													prev.pendingFocus = "__secrets_primary__"
												}
											}
											prev.rollbackResync = true
											return prev
										})
									}
								}
								if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
									markSecretsRollbackResync()
									return
								}
								if genRef.Current.Load() != gen {
									return
								}
								rseq := seqRef.Current.Add(1)
								lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								sr, serr := svc.Sources(lctx, &secretsv1.SourcesRequest{})
								lcancel()
								if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
									markSecretsRollbackResync()
									return
								}
								if genRef.Current.Load() != gen {
									return
								}
								seqMatch := seqRef.Current.Load() == rseq
								var errMsg string
								if seqMatch && serr != nil {
									errMsg = cleanSecretsGuidance(state.ErrorMessage(serr))
								}
								switchMissingOrIncomplete := serr != nil || sr == nil
								if !switchMissingOrIncomplete {
									switchMissingOrIncomplete = true
									for _, src := range sr.GetSources() {
										if src.GetName() == name {
											needs := cmp.Or(cleanSecretsGuidance(src.GetNeeds()), cleanSecretsGuidance(src.GetLacks()))
											switchMissingOrIncomplete = needs != ""
											break
										}
									}
								}
								focusTarget := ""
								if seqMatch && switchMissingOrIncomplete && paneFocusedRef.Current.Load() && actSeqRef.Current.Load() == actSeq {
									focusTarget = "__secrets_primary__"
								}
								committed = true
								updateSecretsState(func(prev sysSecretsState) sysSecretsState {
									if prev.gen != gen {
										return prev
									}
									nextState := prev
									if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
										if prev.actSeq == actSeq {
											nextState.action = ""
										}
										if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
											if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && nextState.pendingFocus == "" {
												nextState.pendingFocus = "__secrets_primary__"
											}
											nextState.rollbackResync = true
										}
										return nextState
									}
									if prev.actSeq == actSeq {
										nextState.action = ""
										if focusTarget != "" {
											nextState.pendingFocus = focusTarget
										}
									}
									if seqMatch && prev.seq <= rseq {
										nextState.seq = rseq
										nextState.loading = false
										nextState.loaded = true
										nextState.rollbackResync = false
										if serr != nil {
											nextState.err = errMsg
										} else {
											nextState.err = ""
											nextState.resp = sr
										}
									}
									return nextState
								})
							}()
						}),
					)
				}
				storeItems := []m.Node{keyedNode("lead", leadNode)}
				if storeTag != nil {
					storeItems = append(storeItems, keyedNode("tag", storeTag))
				}
				if secSection != "" && p.openSettings != nil {
					targetSec := secSection
					storeItems = append(storeItems, keyedNode("cfg", flushTextBtn("sec-store-cfg-"+name, "Configure", th.Primary, func() {
						p.openSettings(targetSec, "")
					})))
				}
				secretBody = append(secretBody, m.HStack(storeItems...).Gap(max(L.GapInline, L.GapTextBtn)).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ssrc-"+name))
				estH++
				subW := max(1, contentW-subIndent)
				if errText != "" {
					secretBody = append(secretBody, m.Text(errText, m.NewStyle().FGColor(th.Error).PadTRBL(0, 0, 0, subIndent).WrapMode(m.WrapWord)).Key("ssrc-err-"+name))
					estH += settingsWrappedLines(errText, subW)
				}
				if remedyText != "" {
					secretBody = append(secretBody, m.Text(remedyText, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, subIndent).WrapMode(m.WrapWord)).Key("ssrc-rem-"+name))
					estH += settingsWrappedLines(remedyText, subW)
				} else if needsText != "" && !inlineNeeds {
					secretBody = append(secretBody, m.Text(needsText, m.NewStyle().FGColor(th.Warning).PadTRBL(0, 0, 0, subIndent).WrapMode(m.WrapWord)).Key("ssrc-need-"+name))
					estH += settingsWrappedLines(needsText, subW)
				}
			}
		}
		if rawConflicts := secretsResp.GetConflicts(); len(rawConflicts) > 0 {
			cleaned := make([]string, 0, len(rawConflicts))
			hasSentence := false
			for _, raw := range rawConflicts {
				if txt := cleanSecretsGuidance(raw); txt != "" {
					if strings.HasSuffix(txt, ".") || strings.HasSuffix(txt, "!") || strings.HasSuffix(txt, "?") {
						hasSentence = true
					}
					cleaned = append(cleaned, txt)
				}
			}
			if len(cleaned) > 0 {
				sep := ", "
				if hasSentence {
					sep = " "
				}
				confText := "Conflicts: " + strings.Join(cleaned, sep)
				secretBody = append(secretBody, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.Text(confText, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)),
				))
				estH += 1 + settingsWrappedLines(confText, contentW)
			}
		}
	default:
		emptyMsg := "Secret stores unavailable."
		if offline {
			emptyMsg = "Not connected to server."
		}
		secretBody = append(secretBody, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		estH += settingsWrappedLines(emptyMsg, contentW)
	}

	nodes := []m.Node{
		editorialSection(L, microLabel(th, "Secret Stores"), secretBody...),
	}
	scrolls := estH > availH

	var hdrRight m.Node = refreshBtn("secrets-refresh", "Refresh", refreshSecrets)
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("secrets-refresh", "Refresh", refreshSecrets),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	secretsScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, secretsScrollRef, p.profile, profileSwitchSeq)
	secretsScrollRescue := useSysScrollFocusRescue(c, "secrets-scroll", scrolls, secretsPrimaryTarget)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			secretsScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			secretsScrollRescue.onBlurCapture(ev)
			focusPromRef.Current.onBlurOutside(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocus("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, "Secrets"), hdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("secrets-scroll", scrolls),
			Focusable: scrolls,
			HandleRef: secretsScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
	)
})

func readSecretsArgToken(s string, pos int) (tok string, nextPos int, hadPunct bool, ok bool) {
	start := pos
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	if start >= len(s) || strings.ContainsRune(".,;:!?)]", rune(s[start])) {
		return "", pos, false, false
	}
	if s[start] == '<' {
		rest := s[start:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[:nl]
		}
		if closeRel := strings.IndexByte(rest, '>'); closeRel > 1 {
			tokEnd := start + closeRel + 1
			if tokEnd < len(s) && strings.ContainsRune(".,;:!?)]'\"`", rune(s[tokEnd])) {
				hadPunct = true
			}
			return s[start:tokEnd], tokEnd, hadPunct, true
		}
	}
	return readNextToken(s, pos)
}

// cleanSecretsGuidance rewrites raw /secrets, /settings, /programs, and store-specific slash
// commands in secret-store status, error, remedy, and conflict text into plain TUI wording.
func cleanSecretsGuidance(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" || !strings.Contains(s, "/") {
		return s
	}
	if strings.Contains(s, "\n") {
		lines := strings.Split(s, "\n")
		for i, line := range lines {
			lines[i] = cleanSecretsGuidanceLine(line)
		}
		return strings.Join(lines, "\n")
	}
	return cleanSecretsGuidanceLine(s)
}

func cleanSecretsGuidanceLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || !strings.Contains(s, "/") {
		return s
	}
	clauseStop := []string{
		"to", "or", "and", "then", "so", "before", "after", "when", "if",
		"for", "with", "in", "on", "from", "by", "as", "but", "not", "instead",
	}
	proseStop := []string{
		"to", "for", "from", "in", "on", "at", "by", "as", "if", "or", "and", "with",
		"when", "then", "so", "that", "which", "where", "is", "are", "was", "be",
		"can", "may", "will", "should", "before", "after", "but", "not", "into",
		"onto", "about", "here", "there", "first", "instead", "check", "valid", "all",
		"under", "says", "say", "shows", "uses", "does", "have", "has", "lists", "keeps",
		"takes", "shares", "refers", "searches", "opening", "other", "sets",
	}
	onProseTargets := []string{
		"this", "the", "your", "a", "an", "that", "profile", "profiles",
		"each", "every", "local", "remote", "my", "our", "its", "their",
		"these", "those", "another", "other", "startup", "boot", "disk",
		"host", "port", "demand",
	}

	for scanFrom := 0; scanFrom < len(s); {
		rel := strings.IndexByte(s[scanFrom:], '/')
		if rel < 0 {
			break
		}
		i := scanFrom + rel
		if i > 0 && !isSlashStartBoundary(s[i-1]) {
			scanFrom = i + 1
			continue
		}
		if hasPrecedingHTTPMethod(s[:i]) {
			scanFrom = i + 1
			continue
		}
		cmdEnd := i + 1
		for cmdEnd < len(s) && ((s[cmdEnd] >= 'a' && s[cmdEnd] <= 'z') || (s[cmdEnd] >= 'A' && s[cmdEnd] <= 'Z')) {
			cmdEnd++
		}
		if cmdEnd == i+1 || (cmdEnd < len(s) && !isSlashEndBoundary(s[cmdEnd])) {
			scanFrom = cmdEnd
			continue
		}
		cmd := strings.ToLower(s[i+1 : cmdEnd])
		if cmd != "secrets" && cmd != "secret" && cmd != "onepassword" && cmd != "bitwarden" {
			scanFrom = cmdEnd
			continue
		}

		cmdStart := i
		argsEnd := cmdEnd
		hasBacktick := cmdStart > 0 && s[cmdStart-1] == '`'
		if hasBacktick {
			cmdStart--
		}
		leadWord, leadStart := findPrecedingLead(s[:cmdStart])
		spanStart := cmdStart
		includeLead := func() {
			if leadWord != "" {
				spanStart = leadStart
			}
		}
		isPrepLead := leadWord == "with" || leadWord == "via" || leadWord == "using" ||
			leadWord == "in" || leadWord == "under" || leadWord == "from" || leadWord == "at"
		isVerbLead := leadWord == "run" || leadWord == "use" || leadWord == "try" ||
			leadWord == "send" || leadWord == "open"

		var repl string
		if cmd == "onepassword" || cmd == "bitwarden" {
			if leadWord != "let" {
				if tok, np, hp, ok := readSecretsArgToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "status", "setup", "accounts", "projects", "token", "help":
						argsEnd = np
						if !hp && (lowTok == "setup" || lowTok == "token") {
							if nt, nnp, _, nok := readSecretsArgToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Settings"
				} else {
					repl = "in Settings"
				}
			case isVerbLead:
				includeLead()
				repl = "open Settings"
			default:
				repl = "Settings"
			}
		} else {
			sub := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readSecretsArgToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "reload":
						sub = lowTok
						argsEnd = np
					case "status", "off", "forget":
						sub = lowTok
						argsEnd = np
						if !hp {
							if nt, nnp, _, nok := readSecretsArgToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					case "on":
						isToggle := hp
						if !isToggle {
							if nt, _, _, nok := readSecretsArgToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
								isToggle = true
							}
						}
						if isToggle {
							sub = lowTok
							argsEnd = np
							if !hp {
								if nt, nnp, _, nok := readSecretsArgToken(s, argsEnd); nok {
									lowNT := strings.ToLower(nt)
									if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
										argsEnd = nnp
									}
								}
							}
						}
					case "order":
						sub = lowTok
						argsEnd = np
						for !hp {
							nt, nnp, nhp, nok := readSecretsArgToken(s, argsEnd)
							if !nok {
								break
							}
							lowNT := strings.ToLower(nt)
							if slices.Contains(clauseStop, lowNT) || slices.Contains(proseStop, lowNT) {
								break
							}
							argsEnd = nnp
							hp = nhp
						}
					case "set", "rename", "remove":
						sub = lowTok
						argsEnd = np
						maxArgs := 3
						if lowTok == "remove" {
							maxArgs = 2
						}
						for n := 0; n < maxArgs && !hp; n++ {
							nt, nnp, nhp, nok := readSecretsArgToken(s, argsEnd)
							if !nok {
								break
							}
							lowNT := strings.ToLower(nt)
							if slices.Contains(clauseStop, lowNT) {
								break
							}
							argsEnd = nnp
							hp = nhp
						}
					case "sync":
						sub = lowTok
						argsEnd = np
						if !hp {
							if nt, nnp, nhp, nok := readSecretsArgToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
									hp = nhp
									if !hp {
										if at, anp, _, aok := readSecretsArgToken(s, argsEnd); aok && strings.EqualFold(at, "apply") {
											argsEnd = anp
										}
									}
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch sub {
			case "reload":
				switch {
				case isPrepLead:
					includeLead()
					if leadWord == "from" {
						repl = "from Secrets"
					} else {
						repl = "using Refresh"
					}
				case isVerbLead:
					includeLead()
					repl = "use Refresh"
				default:
					repl = "Refresh"
				}
			case "sync":
				switch {
				case isPrepLead:
					includeLead()
					if leadWord == "from" {
						repl = "from Secrets"
					} else {
						repl = "in Secrets"
					}
				case isVerbLead:
					includeLead()
					repl = "sync in Secrets"
				default:
					repl = "syncing in Secrets"
				}
			default:
				switch {
				case isPrepLead:
					includeLead()
					if leadWord == "from" {
						repl = "from Secrets"
					} else {
						repl = "in Secrets"
					}
				case isVerbLead:
					includeLead()
					if sub == "status" {
						repl = "check Secrets"
					} else {
						repl = "open Secrets"
					}
				default:
					repl = "Secrets"
				}
			}
		}

		if isSentenceStart(s[:spanStart]) {
			repl = capitalizeFirst(repl)
		}
		s = s[:spanStart] + repl + s[argsEnd:]
		scanFrom = spanStart + len(repl)
	}

	if strings.Contains(s, "/") {
		return rewriteSlashFindingText(s, nil)
	}
	return cleanFindingPunctuation(s)
}

// isBrowserRealProfileOff reports whether a browser vault missing message means
// browser.use_real_profile is disabled rather than enabled and failing.
func isBrowserRealProfileOff(missing string) bool {
	lower := strings.ToLower(strings.TrimSpace(missing))
	if strings.Contains(lower, "is on") {
		return false
	}
	return strings.Contains(lower, "turn on browser.use_real_profile") ||
		strings.Contains(lower, "enable browser.use_real_profile") ||
		strings.Contains(lower, "browser.use_real_profile is off")
}

// cleanVaultNote scrubs raw /vault and other CLI slash commands out of Vault notes and errors.
func cleanVaultNote(raw string) string {
	s := state.CleanText(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "/") {
		return rewriteSlashFindingText(s, nil)
	}
	return s
}
