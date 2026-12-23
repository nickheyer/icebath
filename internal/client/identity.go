// Package client holds the mechanics a program uses to reach an icebath server: the identity its requests carry, the in-process, local
// and remote transports, per-call waits and liveness, carrying a session open across a restart of the local server, and the hello
// handshake.
package client

import (
	"cmp"
	"context"
	"sync/atomic"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/languages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	languagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// fallbackLanguage is the language a window speaks when the server picks none.
const fallbackLanguage = "en"

// Identity is one window of a client program as a server knows it: the window ID every request of its connections carries, the
// profile and language of those requests, whether sessions it creates start with approvals off, and the waits, the pinger and the
// restart notice its connections use.
type Identity struct {
	profile atomic.Pointer[string]
	id      string
	// Language header value sent with requests, empty until Speak is called
	language atomic.Pointer[string]
	// Sessions created from this window start with approvals off
	yolo atomic.Bool
	// Per-call wait and timed-out prompt (bound.go)
	waiting atomic.Pointer[waiting]
	// Liveness pinger for quiet streams, and how long a stream stays quiet and a probe waits (bound.go)
	pinger atomic.Pointer[Pinger]
	alive  atomic.Pointer[liveness]
	// What tells the person that a session open waits for the server to come back from a restart, and the longest pause between two
	// looks at that server in nanoseconds, 0 for RestartLook (restart.go)
	restarting atomic.Pointer[func()]
	looks      atomic.Int64
}

// NewIdentity returns a window identity with a fresh window ID, bound to profile ("" uses the server's active profile).
func NewIdentity(profile string) *Identity {
	i := &Identity{id: strs.Random(16)}
	i.Use(profile)
	return i
}

// Restarting sets what tells the person, once per wait, that a session open waits for the server of the settings folder to come back
// from a restart.
func (i *Identity) Restarting(say func()) {
	i.restarting.Store(&say)
}

// restartingSaid tells the person that a session open waits for a restarting server, when Restarting set what says it.
func (i *Identity) restartingSaid() {
	if i == nil {
		return
	}
	if say := i.restarting.Load(); say != nil && *say != nil {
		(*say)()
	}
}

// Speak sets the language header of the requests that follow.
func (i *Identity) Speak(id string) {
	i.language.Store(&id)
}

// Language returns the language the window speaks, or "".
func (i *Identity) Language() string {
	if i == nil {
		return ""
	}
	if id := i.language.Load(); id != nil {
		return *id
	}
	return ""
}

// ID returns the window ID sent with each request.
func (i *Identity) ID() string {
	if i == nil {
		return ""
	}
	return i.id
}

// Yolo sets whether sessions created from this window start with approvals off.
func (i *Identity) Yolo(on bool) {
	i.yolo.Store(on)
}

type identityKey struct{}

// WithIdentity attaches i to ctx.
func WithIdentity(ctx context.Context, i *Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, i)
}

// IdentityOf returns the identity attached to ctx, or nil when none is.
func IdentityOf(ctx context.Context) *Identity {
	i, _ := ctx.Value(identityKey{}).(*Identity)
	return i
}

// Use switches the window to profile from its next request on.
func (i *Identity) Use(profile string) {
	i.profile.Store(&profile)
}

// Profile returns the window's profile, or "" while the server's active profile serves it.
func (i *Identity) Profile() string {
	if i == nil {
		return ""
	}
	if profile := i.profile.Load(); profile != nil {
		return *profile
	}
	return ""
}

// Settle keeps the window's profile on the server behind conn when that server has a profile of the same name, and otherwise switches
// the window to the server's active profile. The wanted profile stays when the server cannot list its profiles.
func (i *Identity) Settle(ctx context.Context, conn *connect.Client) error {
	wanted := i.Profile()
	i.Use("")
	listed, err := profilev1connect.NewProfileServiceClient(conn).List(ctx, &profilev1.ListRequest{})
	if err != nil {
		i.Use(wanted)
		return err
	}
	for _, row := range listed.GetProfiles() {
		if row.GetName() == wanted {
			i.Use(wanted)
			return nil
		}
	}
	i.Use(listed.GetActive())
	return nil
}

// Resolve asks the server behind conn which language the window speaks in its profile (LanguageService.Pick, with this computer's
// languages): the language the profile's language setting names, else the first of this computer's languages the profile has, else
// English. It speaks the answer from the next request on and returns it. It fails, leaving the language as it was, when the server does
// not answer.
func (i *Identity) Resolve(ctx context.Context, conn *connect.Client) (string, error) {
	picked, err := languagesv1connect.NewLanguageServiceClient(conn).Pick(ctx, &languagesv1.PickRequest{Computer: languages.Computers()})
	if err != nil {
		return "", err
	}
	id := cmp.Or(picked.GetId(), fallbackLanguage)
	i.Speak(id)
	return id, nil
}

// intercept puts the window's headers on every request of a connection made with it. A connection made with a nil identity sends none.
func (i *Identity) intercept(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if info, ok := connect.CallInfoForClientContext(ctx); ok && i != nil {
			if profile := i.Profile(); profile != "" {
				info.RequestHeader().Set(server.ProfileHeader, profile)
			}
			info.RequestHeader().Set(server.WindowHeader, i.id)
			if language := i.Language(); language != "" {
				info.RequestHeader().Set(server.LanguageHeader, language)
			}
			if i.yolo.Load() {
				info.RequestHeader().Set(server.YoloHeader, "1")
			}
		}
		return next(ctx, spec)
	}
}
