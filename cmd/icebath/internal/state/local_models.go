package state

import (
	"cmp"
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
)

const (
	localCatalogTimeout      = 4 * time.Minute
	localCatalogReconnectMin = time.Second
	localCatalogReconnectMax = 15 * time.Second
)

// LocalCatalogState holds the cached llama.cpp model catalog snapshot and sync status for a profile and link revision.
type LocalCatalogState struct {
	Profile string
	LinkRev uint64
	Resp    *llamacppv1.CatalogResponse
	Loading bool
	Error   string
	Loaded  bool
}

type localCatalogSync struct {
	seq         uint64
	linkRev     uint64
	profile     string
	reqProfile  string
	switchSeq   uint64
	rollbackSeq uint64
	client      *icebath.Client
	loading     bool
	watching    bool
	cancel      context.CancelFunc
}

func (a *App) cancelLocalCatalogLocked() context.CancelFunc {
	cancel := a.localCat.cancel
	a.localCat.seq++
	a.localCat.linkRev = 0
	a.localCat.profile = ""
	a.localCat.reqProfile = ""
	a.localCat.switchSeq = 0
	a.localCat.rollbackSeq = 0
	a.localCat.client = nil
	a.localCat.loading = false
	a.localCat.watching = false
	a.localCat.cancel = nil
	return cancel
}

// EnsureLocalCatalog loads and watches the local llama.cpp model catalog on the app lifecycle context.
// Switching away from the Local Models view does not cancel an in-flight Hugging Face sync, and
// repeated calls for the same profile, client, and link revision reuse an active load or live watch
// stream unless force is true.
func (a *App) EnsureLocalCatalog(profile string, force bool) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || (a.profile != "" && profile != "" && profile != a.profile) {
		a.mu.Unlock()
		return
	}
	c := a.client
	if c == nil {
		a.mu.Unlock()
		if force {
			stillDisconnected := false
			a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
				a.mu.Lock()
				disconnected := a.client == nil
				a.mu.Unlock()
				if !disconnected {
					return prev
				}
				stillDisconnected = true
				if prev.Profile != profile {
					return LocalCatalogState{
						Profile: profile,
						Error:   "Not connected to server.",
					}
				}
				prev.Loading = false
				prev.Error = "Not connected to server."
				return prev
			})
			if stillDisconnected {
				a.Notify("error", "Local Models", "Not connected to server.")
			}
		}
		return
	}
	linkRev := a.linkRev
	reqProfile := cmp.Or(profile, a.profile)
	startSwitchSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	sameScope := reqProfile != "" || (a.localCat.switchSeq == startSwitchSeq && a.localCat.rollbackSeq == startRollbackSeq)
	if !force && sameScope && a.localCat.profile == profile && a.localCat.reqProfile == reqProfile &&
		a.localCat.client == c && a.localCat.linkRev == linkRev &&
		(a.localCat.loading || a.localCat.watching) {
		a.mu.Unlock()
		return
	}
	prevCancel := a.localCat.cancel
	a.localCat.seq++
	seq := a.localCat.seq
	a.localCat.linkRev = linkRev
	a.localCat.profile = profile
	a.localCat.reqProfile = reqProfile
	a.localCat.switchSeq = startSwitchSeq
	a.localCat.rollbackSeq = startRollbackSeq
	a.localCat.client = c
	a.localCat.loading = true
	a.localCat.watching = false
	syncCtx, syncCancel := context.WithCancel(a.ctx)
	a.localCat.cancel = syncCancel
	a.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}

	var shouldRefresh bool
	current := false
	a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
		a.mu.Lock()
		ok := a.localCat.seq == seq && a.linkRev == linkRev &&
			(reqProfile != "" || (a.ctx.Err() == nil && a.profileSwitching == 0 &&
				a.profileSwitchSeq == startSwitchSeq && a.switchRollbackSeq == startRollbackSeq))
		a.mu.Unlock()
		if !ok {
			return prev
		}
		current = true
		shouldRefresh = force && prev.Loaded && prev.Profile == profile && prev.LinkRev == linkRev
		if prev.Profile != profile || prev.LinkRev != linkRev {
			return LocalCatalogState{
				Profile: profile,
				LinkRev: linkRev,
				Loading: true,
			}
		}
		prev.Loading = force || !prev.Loaded
		prev.Error = ""
		return prev
	})
	if !current {
		syncCancel()
		a.mu.Lock()
		if a.localCat.seq == seq {
			a.localCat.linkRev = 0
			a.localCat.profile = ""
			a.localCat.reqProfile = ""
			a.localCat.switchSeq = 0
			a.localCat.rollbackSeq = 0
			a.localCat.client = nil
			a.localCat.loading = false
			a.localCat.watching = false
			a.localCat.cancel = nil
		}
		a.mu.Unlock()
		return
	}

	go a.syncLocalCatalog(c, syncCtx, syncCancel, seq, linkRev, profile, reqProfile, startSwitchSeq, startRollbackSeq, shouldRefresh)
}

func (a *App) syncLocalCatalog(c *icebath.Client, syncCtx context.Context, syncCancel context.CancelFunc, seq, linkRev uint64, profile, reqProfile string, startSwitchSeq, startRollbackSeq uint64, shouldRefresh bool) {
	defer func() {
		syncCancel()
		clearLoading := false
		a.mu.Lock()
		if a.localCat.seq == seq {
			clearLoading = a.localCat.loading
			a.localCat.linkRev = 0
			a.localCat.profile = ""
			a.localCat.reqProfile = ""
			a.localCat.switchSeq = 0
			a.localCat.rollbackSeq = 0
			a.localCat.client = nil
			a.localCat.loading = false
			a.localCat.watching = false
			a.localCat.cancel = nil
		}
		a.mu.Unlock()
		if clearLoading {
			a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
				a.mu.Lock()
				stillCurrent := a.localCat.seq == seq && a.linkRev == linkRev
				a.mu.Unlock()
				if !stillCurrent || !prev.Loading || prev.Profile != profile || prev.LinkRev != linkRev {
					return prev
				}
				prev.Loading = false
				return prev
			})
		}
	}()

	isCurrentLocked := func() bool {
		if a.localCat.seq != seq || a.linkRev != linkRev {
			return false
		}
		if reqProfile == "" {
			return a.ctx.Err() == nil && a.profileSwitching == 0 &&
				a.profileSwitchSeq == startSwitchSeq && a.switchRollbackSeq == startRollbackSeq
		}
		return true
	}

	isCurrent := func() bool {
		a.mu.Lock()
		ok := isCurrentLocked()
		a.mu.Unlock()
		return ok
	}

	recordError := func(msg string, watching bool) bool {
		recorded := false
		a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
			a.mu.Lock()
			ok := isCurrentLocked()
			if ok {
				a.localCat.loading = false
				a.localCat.watching = watching
			}
			a.mu.Unlock()
			if !ok {
				return prev
			}
			recorded = true
			if prev.Profile != profile || prev.LinkRev != linkRev {
				return prev
			}
			prev.Loading = false
			prev.Error = msg
			return prev
		})
		return recorded
	}

	failLoad := func(msg string) {
		recordError(msg, false)
	}

	publish := func(resp *llamacppv1.CatalogResponse, watching bool, errMsg string) bool {
		published := false
		a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
			a.mu.Lock()
			ok := isCurrentLocked()
			if ok {
				a.localCat.loading = false
				a.localCat.watching = watching
			}
			a.mu.Unlock()
			if !ok {
				return prev
			}
			published = true
			return LocalCatalogState{
				Profile: profile,
				LinkRev: linkRev,
				Resp:    resp,
				Loading: false,
				Error:   errMsg,
				Loaded:  true,
			}
		})
		return published
	}

	svc := llamacppv1connect.NewLocalModelsServiceClient(c.Conn())
	refreshFailed := false
	refreshErrMsg := ""

	if shouldRefresh {
		if !isCurrent() {
			return
		}
		rctx, rcancel := context.WithTimeout(syncCtx, localCatalogTimeout)
		res, err := svc.Refresh(rctx, &llamacppv1.RefreshRequest{Profile: reqProfile})
		rErr := rctx.Err()
		rcancel()
		if !isCurrent() || syncCtx.Err() != nil {
			return
		}
		if err != nil && connect.CodeOf(err) != connect.CodeUnimplemented {
			refreshFailed = true
			msg := localCatalogErrorText(rErr, err)
			refreshErrMsg = msg
			if !recordError(msg, true) {
				return
			}
			if a.CheckProfileStable(startSwitchSeq, startRollbackSeq) {
				a.Notify("error", "Catalog", msg)
			}
		} else if res != nil {
			if said := CleanCLIGuidance(res.GetSaid()); said != "" && a.CheckProfileStable(startSwitchSeq, startRollbackSeq) {
				a.Notify("success", "Catalog", said)
			}
		}
	}

	delivered := false
	fallbackRan := false
	backoff := localCatalogReconnectMin

	fallbackUnary := func(keepWatching bool) bool {
		uctx, ucancel := context.WithTimeout(syncCtx, localCatalogTimeout)
		resp, err := svc.Catalog(uctx, &llamacppv1.CatalogRequest{Profile: reqProfile})
		uErr := uctx.Err()
		ucancel()
		if !isCurrent() || syncCtx.Err() != nil {
			return true
		}
		if err != nil {
			if errors.Is(uErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				failLoad(localCatalogErrorText(uErr, err))
				return true
			}
			if errors.Is(uErr, context.Canceled) {
				return true
			}
			failLoad(localCatalogErrorText(uErr, err))
			return isPermanentLocalCatalogError(err)
		}
		if resp == nil {
			resp = &llamacppv1.CatalogResponse{}
		}
		if !publish(resp, keepWatching, refreshErrMsg) {
			return true
		}
		delivered = true
		return false
	}

	for syncCtx.Err() == nil && isCurrent() {
		gotMsg, stop := func() (bool, bool) {
			watchCtx, watchCancel := context.WithCancelCause(syncCtx)
			defer watchCancel(nil)

			var initTimer *time.Timer
			if !delivered {
				// Enforce a generous deadline only until the first WatchCatalog snapshot arrives so an active
				// live catalog stream stays open for subsequent model downloads, deletes, or refreshes.
				initTimer = time.AfterFunc(localCatalogTimeout, func() {
					watchCancel(context.DeadlineExceeded)
				})
				defer initTimer.Stop()
			}

			stream, err := svc.WatchCatalog(watchCtx, &llamacppv1.CatalogRequest{Profile: reqProfile})
			if err != nil {
				if initTimer != nil {
					initTimer.Stop()
				}
				if !isCurrent() || syncCtx.Err() != nil {
					return false, true
				}
				if !delivered {
					cause := context.Cause(watchCtx)
					if errors.Is(cause, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
						failLoad(localCatalogErrorText(cause, err))
						return false, true
					}
					if errors.Is(cause, context.Canceled) {
						return false, true
					}
					if connect.CodeOf(err) == connect.CodeUnimplemented {
						if !fallbackRan && !refreshFailed {
							fallbackRan = true
							fallbackUnary(false)
						}
						return false, true
					}
					if isPermanentLocalCatalogError(err) {
						if !refreshFailed {
							failLoad(CleanCLIGuidance(ErrorMessage(err)))
						}
						return false, true
					}
					if !fallbackRan && !refreshFailed {
						fallbackRan = true
						if fallbackUnary(true) {
							return false, true
						}
					} else if !refreshFailed && !a.LocalCatalog.Get().Loaded {
						failLoad(CleanCLIGuidance(ErrorMessage(err)))
					}
					return false, false
				}
				if connect.CodeOf(err) == connect.CodeUnimplemented {
					return false, true
				}
				if isPermanentLocalCatalogError(err) {
					failLoad(CleanCLIGuidance(ErrorMessage(err)))
					return false, true
				}
				return false, false
			}
			defer func() { _ = stream.Close() }()

			streamGotMsg := false
			for {
				msg, rerr := stream.Receive()
				if !isCurrent() {
					return streamGotMsg, true
				}
				if rerr != nil {
					if initTimer != nil {
						initTimer.Stop()
					}
					if syncCtx.Err() != nil {
						return streamGotMsg, true
					}
					if !delivered {
						cause := context.Cause(watchCtx)
						if errors.Is(cause, context.DeadlineExceeded) || errors.Is(rerr, context.DeadlineExceeded) {
							failLoad(localCatalogErrorText(cause, rerr))
							return false, true
						}
						if errors.Is(cause, context.Canceled) {
							return false, true
						}
						if connect.CodeOf(rerr) == connect.CodeUnimplemented {
							if !fallbackRan && !refreshFailed {
								fallbackRan = true
								fallbackUnary(false)
							}
							return false, true
						}
						if isPermanentLocalCatalogError(rerr) {
							if !refreshFailed {
								failLoad(CleanCLIGuidance(ErrorMessage(rerr)))
							}
							return false, true
						}
						if !fallbackRan && !refreshFailed {
							fallbackRan = true
							if fallbackUnary(true) {
								return false, true
							}
						} else if !refreshFailed && !a.LocalCatalog.Get().Loaded {
							failLoad(CleanCLIGuidance(ErrorMessage(rerr)))
						}
						return false, false
					}
					if connect.CodeOf(rerr) == connect.CodeUnimplemented {
						return streamGotMsg, true
					}
					if isPermanentLocalCatalogError(rerr) {
						failLoad(CleanCLIGuidance(ErrorMessage(rerr)))
						return streamGotMsg, true
					}
					return streamGotMsg, false
				}
				if msg == nil {
					continue
				}
				firstSnapshot := !delivered
				if !delivered {
					delivered = true
					if initTimer != nil {
						initTimer.Stop()
					}
				}
				streamGotMsg = true
				errMsg := ""
				if firstSnapshot && refreshErrMsg != "" {
					errMsg = refreshErrMsg
				} else {
					refreshErrMsg = ""
				}
				if !publish(msg, true, errMsg) {
					return true, true
				}
			}
		}()

		if stop || syncCtx.Err() != nil || !isCurrent() {
			return
		}
		if gotMsg {
			backoff = localCatalogReconnectMin
		}
		if !waitCtx(syncCtx, backoff) {
			return
		}
		backoff = min(backoff*2, localCatalogReconnectMax)
	}
}

func isPermanentLocalCatalogError(err error) bool {
	return isPermanentConnectError(err) || connect.CodeOf(err) == connect.CodeNotFound
}

func localCatalogErrorText(ctxErr, err error) string {
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "Catalog sync timed out while querying Hugging Face. Retry to continue."
	}
	return CleanCLIGuidance(ErrorMessage(err))
}
