package client

import (
	"context"
	"net/http"
	"net/url"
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

// Profile a window works on and the id it names itself with, which every request of its connection carries, so a server several windows
// reach answers each on its own profile, a window that switches never moves another, and the server tells the windows on a profile apart
type Window struct {
	profile atomic.Pointer[string]
	id      string
	// Language the window speaks, which its requests are answered in; none named until it knows it
	language atomic.Pointer[string]
	// How long its calls wait and who is asked about one its server did not answer in time; nil until the window says (bound.go)
	waiting atomic.Pointer[waiting]
	// What asks after the server of a stream gone quiet; nil for none, which watches no stream (bound.go)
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

// Window that works on the profile, the server's own in use for none
func NewWindow(profile string) *Window {
	w := &Window{id: strs.Random(16)}
	w.Use(profile)
	return w
}

// Has the window work on the profile from its next request on
func (w *Window) Use(profile string) {
	w.profile.Store(&profile)
}

// Profile the window works on, empty for the one the server has in use
func (w *Window) Profile() string {
	if w == nil {
		return ""
	}
	if profile := w.profile.Load(); profile != nil {
		return *profile
	}
	return ""
}

// Has a window of a server on another computer work on the profile of its name there, else on the profile that server has in use, so the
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

// Connection of a window to the services of this process, its calls waiting as the window says
func InProcess(services *connect.Server, window *Window) *connect.Client {
	return connected(connectinprocess.New(services), window)
}
