package state

import (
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

// LocalCatalogState holds the cached llama.cpp model catalog snapshot and sync status for a profile.
type LocalCatalogState struct {
	Profile string
	Resp    *llamacppv1.CatalogResponse
	Loading bool
	Error   string
	Loaded  bool
}

type localCatalogSync struct {
	seq      uint64
	profile  string
	client   *icebath.Client
	loading  bool
	watching bool
	cancel   context.CancelFunc
}

// EnsureLocalCatalog loads and watches the local llama.cpp model catalog on the app lifecycle context.
// Switching away from the Local Models view does not cancel an in-flight Hugging Face sync, and
// repeated calls for the same profile and client reuse an active load or live watch stream unless force is true.
func (a *App) EnsureLocalCatalog(profile string, force bool) {
	c := a.Client()
	if c == nil {
		return
	}

	a.mu.Lock()
	if !force && a.localCat.profile == profile && a.localCat.client == c && (a.localCat.loading || a.localCat.watching) {
		a.mu.Unlock()
		return
	}
	cur := a.LocalCatalog.Get()
	if a.localCat.cancel != nil {
		a.localCat.cancel()
		a.localCat.cancel = nil
	}
	a.localCat.seq++
	seq := a.localCat.seq
	a.localCat.profile = profile
	a.localCat.client = c
	a.localCat.loading = true
	a.localCat.watching = false
	syncCtx, syncCancel := context.WithCancel(a.ctx)
	a.localCat.cancel = syncCancel
	shouldRefresh := force && cur.Loaded && cur.Profile == profile
	a.mu.Unlock()

	a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
		if prev.Profile != profile {
			return LocalCatalogState{
				Profile: profile,
				Loading: true,
			}
		}
		prev.Loading = force || !prev.Loaded
		prev.Error = ""
		return prev
	})

	go a.syncLocalCatalog(c, syncCtx, syncCancel, seq, profile, shouldRefresh)
}

func (a *App) syncLocalCatalog(c *icebath.Client, syncCtx context.Context, syncCancel context.CancelFunc, seq uint64, profile string, shouldRefresh bool) {
	defer func() {
		syncCancel()
		a.mu.Lock()
		if a.localCat.seq == seq {
			a.localCat.client = nil
			a.localCat.loading = false
			a.localCat.watching = false
			a.localCat.cancel = nil
		}
		a.mu.Unlock()
	}()

	isCurrent := func() bool {
		a.mu.Lock()
		ok := a.localCat.seq == seq
		a.mu.Unlock()
		return ok
	}

	recordError := func(msg string, watching bool) {
		a.mu.Lock()
		if a.localCat.seq != seq {
			a.mu.Unlock()
			return
		}
		a.localCat.loading = false
		a.localCat.watching = watching
		a.mu.Unlock()
		a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
			if prev.Profile != profile {
				return prev
			}
			prev.Loading = false
			prev.Error = msg
			return prev
		})
	}

	failLoad := func(msg string) {
		recordError(msg, false)
	}

	publish := func(resp *llamacppv1.CatalogResponse, watching bool, errMsg string) bool {
		a.mu.Lock()
		if a.localCat.seq != seq {
			a.mu.Unlock()
			return false
		}
		a.localCat.loading = false
		a.localCat.watching = watching
		a.mu.Unlock()
		a.LocalCatalog.Set(LocalCatalogState{
			Profile: profile,
			Resp:    resp,
			Loading: false,
			Error:   errMsg,
			Loaded:  true,
		})
		return true
	}

	svc := llamacppv1connect.NewLocalModelsServiceClient(c.Conn())
	refreshFailed := false
	refreshErrMsg := ""

	if shouldRefresh {
		rctx, rcancel := context.WithTimeout(syncCtx, localCatalogTimeout)
		res, err := svc.Refresh(rctx, &llamacppv1.RefreshRequest{Profile: profile})
		rErr := rctx.Err()
		rcancel()
		if !isCurrent() || syncCtx.Err() != nil {
			return
		}
		if err != nil && connect.CodeOf(err) != connect.CodeUnimplemented {
			refreshFailed = true
			msg := localCatalogErrorText(rErr, err)
			refreshErrMsg = msg
			recordError(msg, true)
			a.Notify("error", "Catalog", msg)
		} else if res != nil {
			if said := CleanText(res.GetSaid()); said != "" {
				a.Notify("success", "Catalog", said)
			}
		}
	}

	fallbackUnary := func(keepWatching bool) bool {
		uctx, ucancel := context.WithTimeout(syncCtx, localCatalogTimeout)
		resp, err := svc.Catalog(uctx, &llamacppv1.CatalogRequest{Profile: profile})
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
			return false
		}
		if resp == nil {
			resp = &llamacppv1.CatalogResponse{}
		}
		publish(resp, keepWatching, refreshErrMsg)
		return false
	}

	delivered := false
	fallbackRan := false
	backoff := localCatalogReconnectMin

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

			stream, err := svc.WatchCatalog(watchCtx, &llamacppv1.CatalogRequest{Profile: profile})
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
					if !fallbackRan && !refreshFailed {
						fallbackRan = true
						if fallbackUnary(true) {
							return false, true
						}
					} else if !refreshFailed && !a.LocalCatalog.Get().Loaded {
						failLoad(ErrorMessage(err))
					}
					return false, false
				}
				if connect.CodeOf(err) == connect.CodeUnimplemented {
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
						if !fallbackRan && !refreshFailed {
							fallbackRan = true
							if fallbackUnary(true) {
								return false, true
							}
						} else if !refreshFailed && !a.LocalCatalog.Get().Loaded {
							failLoad(ErrorMessage(rerr))
						}
						return false, false
					}
					if connect.CodeOf(rerr) == connect.CodeUnimplemented {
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

func localCatalogErrorText(ctxErr, err error) string {
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "Catalog sync timed out while querying Hugging Face. Retry to continue."
	}
	return ErrorMessage(err)
}
