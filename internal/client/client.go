package client

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/nickheyer/icebath/v2/internal/server"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// authorized is the transport that signs each request in with the user and password from the server address, over basic authentication.
// The clients that use it never follow a redirect, because it signs every request that passes through it
type authorized struct {
	user *url.Userinfo
	next http.RoundTripper
}

func (a authorized) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	password, _ := a.user.Password()
	request.SetBasicAuth(a.user.Username(), password)
	return a.next.RoundTrip(request)
}

// Window is a terminal's connection identity: its profile and id go with every request, so one server answers each terminal on its own
// profile
type Window struct {
	profile atomic.Pointer[string]
	id      string
	// language is the language that the window speaks, and the server answers the window requests in it. It is unset until the window sets
	// a language
	language atomic.Pointer[string]
	// yolo reports whether the sessions that the window starts run without asking
	yolo atomic.Bool
	// waiting sets how long the window calls wait and who decides about a call that the server did not answer in time. It is nil until the
	// window sets it (bound.go)
	waiting atomic.Pointer[waiting]
	// pinger checks on the server when a stream goes quiet. It is nil when no stream is watched (bound.go)
	pinger atomic.Pointer[Pinger]
}

// Speak makes the server answer the window requests in the language with the id, starting with the next request
func (w *Window) Speak(id string) {
	w.language.Store(&id)
}

// Language returns the language that the window speaks, or an empty string until the window sets a language
func (w *Window) Language() string {
	if w == nil {
		return ""
	}
	if id := w.language.Load(); id != nil {
		return *id
	}
	return ""
}

// NewWindow returns a window on the profile. An empty name means the server's start profile
func NewWindow(profile string) *Window {
	w := &Window{id: strs.Random(16)}
	w.Use(profile)
	return w
}

// ID returns the id that the window sends with every request
func (w *Window) ID() string {
	if w == nil {
		return ""
	}
	return w.id
}

// Yolo sets whether the sessions that the window starts run without asking, starting with the next request
func (w *Window) Yolo(on bool) {
	w.yolo.Store(on)
}

type windowKey struct{}

// WithWindow returns a context for a command that runs through the window, so the command can read the window's profile locally
func WithWindow(ctx context.Context, w *Window) context.Context {
	return context.WithValue(ctx, windowKey{}, w)
}

// WindowOf returns the window that the command runs through, or nil when the command has no window. A nil window has an empty Profile
func WindowOf(ctx context.Context) *Window {
	w, _ := ctx.Value(windowKey{}).(*Window)
	return w
}

// Use moves the window to the profile, starting with the next request
func (w *Window) Use(profile string) {
	w.profile.Store(&profile)
}

// Profile returns the window's profile, or an empty string when the window uses its server's start profile
func (w *Window) Profile() string {
	if w == nil {
		return ""
	}
	if profile := w.profile.Load(); profile != nil {
		return *profile
	}
	return ""
}

// Settle moves a window for a server on another computer to the server profile with the same name, otherwise to the server's start profile,
// so the window never asks for a profile that its server does not keep
func (w *Window) Settle(ctx context.Context, conn *connect.Client) error {
	wanted := w.Profile()
	w.Use("")
	listed, err := profilev1connect.NewProfileServiceClient(conn).List(ctx, &profilev1.ListRequest{})
	if err != nil {
		w.Use(wanted)
		return err
	}
	for _, row := range listed.GetProfiles() {
		if row.GetName() == wanted {
			w.Use(wanted)
			return nil
		}
	}
	w.Use(listed.GetActive())
	return nil
}

// intercept sets the window id and the window profile on each request. A request that sets its own profile in its fields keeps that profile
func (w *Window) intercept(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if info, ok := connect.CallInfoForClientContext(ctx); ok && w != nil {
			if profile := w.Profile(); profile != "" {
				info.RequestHeader().Set(server.ProfileHeader, profile)
			}
			info.RequestHeader().Set(server.WindowHeader, w.id)
			if language := w.Language(); language != "" {
				info.RequestHeader().Set(server.LanguageHeader, language)
			}
			if w.yolo.Load() {
				info.RequestHeader().Set(server.YoloHeader, "1")
			}
		}
		return next(ctx, spec)
	}
}

// Remote returns a window's connection to a server at the address. A user and password in the address sign each request in over basic
// authentication. The connection goes through the proxy and with the authorities from the environment for the window's start profile. Its
// calls wait the way the window sets, and its connections stay alive under the wait that the window sets when the connection opens
// (bound.go). The connection never follows a redirect: Connect RPC has no use for a redirect, and a redirect would send the user and
// password to another address
func Remote(address string, window *Window, env httpx.Env) *connect.Client {
	transport := lively(httpx.Transport(env), address, window.waited())
	parsed, err := url.Parse(address)
	if err != nil || parsed.User == nil {
		return connected(connecthttp.NewTransport(&http.Client{Transport: transport, CheckRedirect: unfollowed}, address), window)
	}
	user := parsed.User
	parsed.User = nil
	return connected(connecthttp.NewTransport(&http.Client{Transport: authorized{user: user, next: transport}, CheckRedirect: unfollowed},
		parsed.String()), window)
}

// unfollowed is the CheckRedirect for a connection that never follows a redirect. The client returns the redirect to Connect RPC, and the
// call fails
func unfollowed(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// InProcess returns a window's connection to the services in this process. The connection fetches the services on its first call, so the
// connection can be made before every feature has registered
func InProcess(services func() *connect.Server, window *Window) *connect.Client {
	return connected(&inProcess{services: services}, window)
}

// inProcess is the transport to the services in this process. The transport is made at its first call
type inProcess struct {
	services  func() *connect.Server
	once      sync.Once
	transport connect.Transport
}

func (t *inProcess) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	t.once.Do(func() { t.transport = connectinprocess.New(t.services()) })
	return t.transport.NewClientStream(ctx, spec)
}
