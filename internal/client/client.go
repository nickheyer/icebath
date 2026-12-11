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

// authorized injects HTTP Basic auth from user into each request; clients using it must disable redirects.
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

// Window stores per-terminal connection metadata (profile, ID, language, yolo, and timeout settings) for requests.
type Window struct {
	profile atomic.Pointer[string]
	id      string
	// Language header value sent with requests; empty until Speak is called.
	language atomic.Pointer[string]
	// Whether sessions started from this window bypass approval prompts.
	yolo atomic.Bool
	// Per-call timeout and retry prompt configuration (bound.go).
	waiting atomic.Pointer[waiting]
	// Liveness pinger for idle streams (bound.go).
	pinger atomic.Pointer[Pinger]
	// What tells the person that a session open waits for the server to come back from a restart (restart.go).
	restarting atomic.Pointer[func()]
}

// Restarting sets what tells the person, once per wait, that a session open waits for the server of the settings folder to come back
// from a restart.
func (w *Window) Restarting(say func()) {
	w.restarting.Store(&say)
}

// restartingSaid tells the person that a session open waits for a restarting server, when Restarting set what says it.
func (w *Window) restartingSaid() {
	if w == nil {
		return
	}
	if say := w.restarting.Load(); say != nil && *say != nil {
		(*say)()
	}
}

// Speak sets the response language header for subsequent requests.
func (w *Window) Speak(id string) {
	w.language.Store(&id)
}

// Language returns the window's configured language, or "".
func (w *Window) Language() string {
	if w == nil {
		return ""
	}
	if id := w.language.Load(); id != nil {
		return *id
	}
	return ""
}

// NewWindow creates a Window bound to profile ("" uses the server's active profile).
func NewWindow(profile string) *Window {
	w := &Window{id: strs.Random(16)}
	w.Use(profile)
	return w
}

// ID returns the unique window identifier sent with each request.
func (w *Window) ID() string {
	if w == nil {
		return ""
	}
	return w.id
}

// Yolo configures whether sessions started from this window skip approval prompts.
func (w *Window) Yolo(on bool) {
	w.yolo.Store(on)
}

type windowKey struct{}

// WithWindow attaches w to ctx.
func WithWindow(ctx context.Context, w *Window) context.Context {
	return context.WithValue(ctx, windowKey{}, w)
}

// WindowOf returns the Window from ctx, or nil if none is attached.
func WindowOf(ctx context.Context) *Window {
	w, _ := ctx.Value(windowKey{}).(*Window)
	return w
}

// Use switches the window to profile starting with the next request.
func (w *Window) Use(profile string) {
	w.profile.Store(&profile)
}

// Profile returns the window's profile, or "" when using the server's active profile.
func (w *Window) Profile() string {
	if w == nil {
		return ""
	}
	if profile := w.profile.Load(); profile != nil {
		return *profile
	}
	return ""
}

// Settle switches the window to a matching profile on the remote server, or falls back to the server's active profile.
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

// intercept attaches window metadata headers to outgoing Connect requests.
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

// Remote connects to a remote server at address using basic auth if credentials are present and disabling HTTP redirects.
func Remote(address string, window *Window, env httpx.Env) *connect.Client {
	transport := lively(httpx.Transport(env), address, window.waited())
	parsed, err := url.Parse(address)
	if err != nil || parsed.User == nil {
		return connected(connecthttp.NewTransport(&http.Client{Transport: transport, CheckRedirect: unfollowed}, address), window, nil)
	}
	user := parsed.User
	parsed.User = nil
	return connected(connecthttp.NewTransport(&http.Client{Transport: authorized{user: user, next: transport}, CheckRedirect: unfollowed},
		parsed.String()), window, nil)
}

// unfollowed rejects HTTP redirects so Connect RPC calls fail rather than forwarding credentials.
func unfollowed(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// InProcess creates a client connected to an in-process Connect server resolved lazily on first call.
func InProcess(services func() *connect.Server, window *Window) *connect.Client {
	return connected(&inProcess{services: services}, window, nil)
}

// inProcess lazily initializes the in-process Connect transport on first use.
type inProcess struct {
	services  func() *connect.Server
	once      sync.Once
	transport connect.Transport
}

func (t *inProcess) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	t.once.Do(func() { t.transport = connectinprocess.New(t.services()) })
	return t.transport.NewClientStream(ctx, spec)
}
