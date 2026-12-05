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

// A terminal's connection identity: its profile and id go with every request, so one server answers each terminal on its own profile
type Window struct {
	profile atomic.Pointer[string]
	id      string
	// Language the window speaks, which its requests are answered in. None named until it knows it
	language atomic.Pointer[string]
	// Sessions it starts run without asking
	yolo atomic.Bool
	// How long its calls wait and who is asked about one its server did not answer in time. nil until the window says (bound.go)
	waiting atomic.Pointer[waiting]
	// pinger checks on the server when a stream goes quiet. It is nil when no stream is watched (bound.go)
	pinger atomic.Pointer[Pinger]
}

// Has the window's requests answered in the language of the id from its next request on
func (w *Window) Speak(id string) {
	w.language.Store(&id)
}

// Language the window speaks, empty until it names one
func (w *Window) Language() string {
	if w == nil {
		return ""
	}
	if id := w.language.Load(); id != nil {
		return *id
	}
	return ""
}

// New window on the profile. An empty name means the server's start profile
func NewWindow(profile string) *Window {
	w := &Window{id: strs.Random(16)}
	w.Use(profile)
	return w
}

// Id sent with every request
func (w *Window) ID() string {
	if w == nil {
		return ""
	}
	return w.id
}

// Sets whether sessions started from the next request on run without asking
func (w *Window) Yolo(on bool) {
	w.yolo.Store(on)
}

type windowKey struct{}

// Context of a command run through the window, so the command can read the window's profile locally
func WithWindow(ctx context.Context, w *Window) context.Context {
	return context.WithValue(ctx, windowKey{}, w)
}

// Window the command runs through, nil for none (whose Profile is empty)
func WindowOf(ctx context.Context) *Window {
	w, _ := ctx.Value(windowKey{}).(*Window)
	return w
}

// Has the window be on the profile from its next request on
func (w *Window) Use(profile string) {
	w.profile.Store(&profile)
}

// Profile the window is on, empty for the one its server started on
func (w *Window) Profile() string {
	if w == nil {
		return ""
	}
	if profile := w.profile.Load(); profile != nil {
		return *profile
	}
	return ""
}

// Has a window of a server on another computer be on the profile of its name there, otherwise on the profile that server started on, so the
// window never names a profile its server does not keep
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

// Names the window and its profile on each request, leaving a request that names a profile of its own to say so in its own fields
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

// Connection of a window to a server at the address, a user and password in it signing each request in, through the proxy and with the
// authorities of the environment of the profile the window was started on. Its calls wait as the window says, and its connections are kept
// alive as the wait set as it opens says (bound.go)
func Remote(address string, window *Window, env httpx.Env) *connect.Client {
	transport := lively(httpx.Transport(env), address, window.waited())
	parsed, err := url.Parse(address)
	if err != nil || parsed.User == nil {
		return connected(connecthttp.NewTransport(&http.Client{Transport: transport}, address), window)
	}
	user := parsed.User
	parsed.User = nil
	return connected(connecthttp.NewTransport(&http.Client{Transport: authorized{user: user, next: transport}}, parsed.String()), window)
}

// Connection of a window to this process's own services. The services are fetched on the first call, so it can be made before every
// feature has registered
func InProcess(services func() *connect.Server, window *Window) *connect.Client {
	return connected(&inProcess{services: services}, window)
}

// Transport to the services of this process, made at its first call
type inProcess struct {
	services  func() *connect.Server
	once      sync.Once
	transport connect.Transport
}

func (t *inProcess) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	t.once.Do(func() { t.transport = connectinprocess.New(t.services()) })
	return t.transport.NewClientStream(ctx, spec)
}
