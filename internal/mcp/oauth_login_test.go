package mcp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// authorized is what an authorization ended with.
type authorized struct {
	code string
	err  error
}

// authorizing runs Authorize for login in the background and hands back what it ends with. The authorization has published its link and
// waits for its answer by the time it returns.
func authorizing(t *testing.T, ctx context.Context, login *Login, back Callback) <-chan authorized {
	t.Helper()
	link := "https://auth.example.test/authorize?state=" + back.State
	done := make(chan authorized, 1)
	go func() {
		query, err := login.Authorize(ctx, link, back)
		done <- authorized{query.Get("code"), err}
	}()
	for {
		login.mu.Lock()
		published := login.link == link && login.waiting
		login.mu.Unlock()
		if published {
			return done
		}
		select {
		case got := <-done:
			t.Fatalf("the authorization ended before it waited: (%q, %v)", got.code, got.err)
		case <-ctx.Done():
			t.Fatal("the authorization never published its link")
		case <-time.After(time.Millisecond):
		}
	}
}

// TestAPastedAddressReachesOnlyAWaitingAuthorization verifies when an address pasted into an MCP sign-in is taken: refused before the
// sign-in waits for a browser address; taken while it waits; refused, and never reported as used, once the browser's return or an
// earlier paste answered it or once its wait ended; and taken again by a later authorization of the same sign-in.
func TestAPastedAddressReachesOnlyAWaitingAuthorization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	login := NewLogin()
	login.ByClient()
	if err := login.Deliver("http://127.0.0.1:1/callback?code=early&state=s1"); err == nil || !strings.Contains(err.Error(), "not waiting") {
		t.Fatalf("a paste before the sign-in waits for the browser = %v, want it refused as not waiting", err)
	}
	done := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s1"})
	if err := login.Deliver("http://127.0.0.1:1/callback?code=theirs&state=other"); err == nil || !strings.Contains(err.Error(), "different sign-in") {
		t.Fatalf("a paste for another sign-in = %v, want it refused as another sign-in's", err)
	}
	if err := login.Deliver("http://127.0.0.1:1/callback?code=pasted&state=s1"); err != nil {
		t.Fatalf("a paste while the sign-in waits was refused: %v", err)
	}
	if err := login.Deliver("http://127.0.0.1:1/callback?code=second&state=s1"); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a second paste before the authorization took the first = %v, want it refused as answered", err)
	}
	if got := <-done; got.err != nil || got.code != "pasted" {
		t.Fatalf("Authorize = (%q, %v), want the pasted code", got.code, got.err)
	}
	if err := login.Deliver("http://127.0.0.1:1/callback?code=late&state=s1"); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a paste after the authorization took its answer = %v, want it refused as answered", err)
	}
	// An authorization whose wait ran out takes nothing afterwards.
	short, stop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	timedOut := authorizing(t, short, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s2"})
	if got := <-timedOut; got.err == nil {
		t.Fatalf("Authorize with no answer = %q, want its wait to run out", got.code)
	}
	if err := login.Deliver("http://127.0.0.1:1/callback?code=after&state=s2"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Fatalf("a paste after the wait ran out = %v, want it refused as no longer waiting", err)
	}
	// A later authorization of the same sign-in waits for its own answer.
	again := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s3"})
	if err := login.Deliver("http://127.0.0.1:1/callback?code=third&state=s3"); err != nil {
		t.Fatalf("a paste for the later authorization was refused: %v", err)
	}
	if got := <-again; got.err != nil || got.code != "third" {
		t.Fatalf("the later Authorize = (%q, %v), want the pasted code", got.code, got.err)
	}
}

// TestAPastedAddressIsReadAsTheBrowsersReturn verifies what a paste carries into an MCP sign-in's authorization: an address with neither
// a code nor an error is refused as malformed and the authorization keeps waiting; one carrying the server's error, with no code,
// answers it as the browser coming back with that error would; and a pasted skip word ends the sign-in.
func TestAPastedAddressIsReadAsTheBrowsersReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	login := NewLogin()
	login.ByClient()
	done := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s1"})
	if err := login.Deliver("http://127.0.0.1:1/callback?state=s1"); err == nil || !strings.Contains(err.Error(), "neither a code nor an error") {
		t.Fatalf("a paste with neither a code nor an error = %v, want it refused as malformed", err)
	}
	if err := login.Deliver("http://127.0.0.1:1/callback?error=access_denied&state=s1"); err != nil {
		t.Fatalf("a paste carrying the server's error was refused: %v", err)
	}
	got := <-done
	if got.err != nil || got.code != "" {
		t.Fatalf("Authorize after a pasted error = (%q, %v), want the error answer", got.code, got.err)
	}
	skipped := NewLogin()
	skipped.ByClient()
	ended := authorizing(t, ctx, skipped, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s2"})
	if err := skipped.Deliver(" Skip "); err != nil {
		t.Fatalf("a pasted skip word was refused: %v", err)
	}
	if got := <-ended; !errors.Is(got.err, ErrSkipped) {
		t.Fatalf("Authorize after a pasted skip word = (%q, %v), want the sign-in skipped", got.code, got.err)
	}
}

// TestAPasteAfterTheBrowserCameBackIsRefused verifies that once the browser came back to the sign-in's own listener, an address pasted
// afterwards is refused as answered rather than reported as used, and the authorization goes on with the browser's code.
func TestAPasteAfterTheBrowserCameBackIsRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	port, err := Reserve(0)
	if err != nil {
		t.Fatal(err)
	}
	redirect := "http://127.0.0.1:" + strconv.Itoa(port) + "/callback"
	login := NewLogin()
	done := authorizing(t, ctx, login, Callback{Redirect: redirect, Port: port, State: "s1"})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	response, err := client.Get(redirect + "?code=browser&state=s1")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if err := login.Deliver(redirect + "?code=pasted&state=s1"); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a paste after the browser came back = %v, want it refused as answered", err)
	}
	if got := <-done; got.err != nil || got.code != "browser" {
		t.Fatalf("Authorize = (%q, %v), want the browser's code", got.code, got.err)
	}
	if err := login.Deliver(redirect + "?code=later&state=s1"); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a paste after the authorization ended with the browser's code = %v, want it refused as answered", err)
	}
}

// arriving is a context whose Done runs arrive the first time an authorization looks at it, as its wait begins, so whatever arrive
// does reaches the wait together with the context's own end. done is the context's Done channel, nil for one never done, and err what
// Err reports once it is done.
type arriving struct {
	context.Context
	once   sync.Once
	arrive func()
	done   chan struct{}
	err    error
}

func (a *arriving) Done() <-chan struct{} {
	a.once.Do(a.arrive)
	return a.done
}

func (a *arriving) Err() error {
	if a.done == nil {
		return nil
	}
	select {
	case <-a.done:
		return a.err
	default:
		return nil
	}
}

// closedChannel returns a channel that is closed.
func closedChannel() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// browse brings the browser back to login's callback listener with query and returns the status and the page it was shown.
func browse(login *Login, method, query string) (int, string) {
	page := httptest.NewRecorder()
	login.returned(page, httptest.NewRequest(method, "/callback"+query, nil))
	return page.Code, page.Body.String()
}

// TestAnEndedSignInGoesOnWithNoAnswer verifies that a sign-in that ends as an address is pasted, or after one was, goes on with nothing:
// its authorization ends with why the sign-in ended or with the paste, whichever its wait saw first, and once it ended with nothing, a
// later paste is refused as no longer waiting and the browser coming back is told icebath stopped waiting, never that it is signed in.
func TestAnEndedSignInGoesOnWithNoAnswer(t *testing.T) {
	refusedLater := func(t *testing.T, login *Login, state string) {
		t.Helper()
		if err := login.Deliver("http://127.0.0.1:1/callback?code=later&state=" + state); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
			t.Fatalf("a paste after the sign-in ended = %v, want it refused as no longer waiting", err)
		}
		if _, page := browse(login, http.MethodGet, "?code=browser&state="+state); !strings.Contains(page, "stopped waiting") ||
			strings.Contains(page, "signed in") {
			t.Fatalf("the browser that came back after the sign-in ended was shown %q, want it told icebath stopped waiting", page)
		}
	}
	// The paste was taken, and the sign-in ended before its wait received it.
	dropped := NewLogin()
	dropped.mu.Lock()
	dropped.at, dropped.waiting = Callback{Redirect: "http://127.0.0.1:1/callback", State: "s"}, true
	dropped.mu.Unlock()
	if err := dropped.Deliver("http://127.0.0.1:1/callback?code=pasted&state=s"); err != nil {
		t.Fatal(err)
	}
	if query, ok := dropped.settle(false); ok {
		t.Fatalf("the wait of a sign-in that ended handed back %v, want nothing", query)
	}
	refusedLater(t, dropped, "s")
	// The paste and the end of the sign-in reach the wait together.
	ended := errors.New("Sign-in canceled by user.")
	endings := 0
	for range 64 {
		login := NewLogin()
		login.ByClient()
		ctx := &arriving{Context: context.Background(), arrive: func() {
			if err := login.Deliver("http://127.0.0.1:1/callback?code=pasted&state=s"); err != nil {
				t.Errorf("the paste as the sign-in ended was refused: %v", err)
			}
			login.Fail(ended)
		}}
		query, err := login.Authorize(ctx, "https://auth.example.test/authorize?state=s", Callback{Redirect: "http://127.0.0.1:1/callback", State: "s"})
		switch {
		case err == nil && query.Get("code") == "pasted":
		case errors.Is(err, ended):
			endings++
			refusedLater(t, login, "s")
		default:
			t.Fatalf("Authorize as the sign-in ended = (%v, %v), want the paste or why the sign-in ended", query, err)
		}
	}
	if endings == 0 {
		t.Fatal("no authorization of 64 saw the end of its sign-in first")
	}
}

// TestASignInThatEndsSaysWhyWhenItsContextEndsToo verifies that a sign-in that ended, whose end also ends the context its authorization
// waits under, as the manager's sign-in does, is told why it ended, never only that its context was canceled, whichever its wait saw
// first.
func TestASignInThatEndsSaysWhyWhenItsContextEndsToo(t *testing.T) {
	ended := errors.New("A newer sign-in for this server replaced this one.")
	for range 64 {
		login := NewLogin()
		login.ByClient()
		ctx := &arriving{Context: context.Background(), arrive: func() { login.Fail(ended) }, done: closedChannel(), err: context.Canceled}
		if _, err := login.Authorize(ctx, "https://auth.example.test/authorize?state=s", Callback{Redirect: "http://127.0.0.1:1/callback", State: "s"}); !errors.Is(err, ended) {
			t.Fatalf("Authorize of a sign-in that ended = %v, want why it ended", err)
		}
	}
}

// TestAnAnswerTakenAsTheAuthorizationRunsOutIsUsed verifies that an address pasted as the authorization's wait runs out is its answer,
// whichever its wait saw first, so a paste told it was taken never belongs to an authorization that timed out.
func TestAnAnswerTakenAsTheAuthorizationRunsOutIsUsed(t *testing.T) {
	for range 64 {
		login := NewLogin()
		login.ByClient()
		ctx := &arriving{Context: context.Background(), arrive: func() {
			if err := login.Deliver("http://127.0.0.1:1/callback?code=pasted&state=s"); err != nil {
				t.Errorf("the paste as the wait ran out was refused: %v", err)
			}
		}, done: closedChannel(), err: context.DeadlineExceeded}
		query, err := login.Authorize(ctx, "https://auth.example.test/authorize?state=s", Callback{Redirect: "http://127.0.0.1:1/callback", State: "s"})
		if err != nil || query.Get("code") != "pasted" {
			t.Fatalf("Authorize as its wait ran out with a paste taken = (%v, %v), want the paste", query, err)
		}
		if err := login.Deliver("http://127.0.0.1:1/callback?code=later&state=s"); err == nil || !strings.Contains(err.Error(), "already has") {
			t.Fatalf("a paste after the authorization went on with an earlier one = %v, want it refused as answered", err)
		}
	}
}

// TestACancelledAuthorizationGoesOnWithNoAnswer verifies that an authorization whose wait is cancelled without its sign-in ending, as
// when the manager closes, drops an address pasted as it was cancelled, as an ended sign-in does, rather than go on with it as a wait
// that ran out does: it ends with the paste or the cancellation, whichever its wait saw first, and once it ended cancelled, a later
// paste is refused as no longer waiting and the browser coming back is told icebath stopped waiting.
func TestACancelledAuthorizationGoesOnWithNoAnswer(t *testing.T) {
	cancelled := 0
	for range 64 {
		login := NewLogin()
		login.ByClient()
		ctx := &arriving{Context: context.Background(), arrive: func() {
			if err := login.Deliver("http://127.0.0.1:1/callback?code=pasted&state=s"); err != nil {
				t.Errorf("the paste as the wait was cancelled was refused: %v", err)
			}
		}, done: closedChannel(), err: context.Canceled}
		query, err := login.Authorize(ctx, "https://auth.example.test/authorize?state=s", Callback{Redirect: "http://127.0.0.1:1/callback", State: "s"})
		switch {
		case err == nil && query.Get("code") == "pasted":
		case errors.Is(err, context.Canceled):
			cancelled++
			if err := login.Deliver("http://127.0.0.1:1/callback?code=later&state=s"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
				t.Fatalf("a paste after the wait was cancelled = %v, want it refused as no longer waiting", err)
			}
			if _, page := browse(login, http.MethodGet, "?code=browser&state=s"); !strings.Contains(page, "stopped waiting") || strings.Contains(page, "signed in") {
				t.Fatalf("the browser that came back after the wait was cancelled was shown %q, want it told icebath stopped waiting", page)
			}
		default:
			t.Fatalf("Authorize as its wait was cancelled = (%v, %v), want the paste or the cancellation", query, err)
		}
	}
	if cancelled == 0 {
		t.Fatal("no authorization of 64 saw the cancellation first")
	}
}

// TestTheBrowserIsShownWhatTheAuthorizationGoesOnWith verifies that the browser coming back is shown what the authorization goes on
// with, whatever it carries itself: after the server's error was pasted, that the sign-in failed; after a code was, that the user is
// already signed in; and for a return carrying the server's error beside a code, which the sign-in refuses, that the sign-in failed.
func TestTheBrowserIsShownWhatTheAuthorizationGoesOnWith(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	login := NewLogin()
	login.ByClient()
	refused := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s1"})
	if err := login.Deliver("http://127.0.0.1:1/callback?error=access_denied&state=s1"); err != nil {
		t.Fatal(err)
	}
	if _, page := browse(login, http.MethodGet, "?code=browser&state=s1"); !strings.Contains(page, "Sign-in failed") ||
		!strings.Contains(page, "access_denied") || strings.Contains(page, "signed in") {
		t.Fatalf("the browser that came back with a code after the server's error was pasted was shown %q, want it told the sign-in failed", page)
	}
	if got := <-refused; got.err != nil || got.code != "" {
		t.Fatalf("Authorize = (%q, %v), want the pasted error", got.code, got.err)
	}
	signed := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s2"})
	if err := login.Deliver("http://127.0.0.1:1/callback?code=pasted&state=s2"); err != nil {
		t.Fatal(err)
	}
	if _, page := browse(login, http.MethodGet, "?error=access_denied&state=s2"); !strings.Contains(page, "already signed in") || strings.Contains(page, "failed") {
		t.Fatalf("the browser that came back with an error after a code was pasted was shown %q, want it told it is already signed in", page)
	}
	if got := <-signed; got.err != nil || got.code != "pasted" {
		t.Fatalf("Authorize = (%q, %v), want the pasted code", got.code, got.err)
	}
	both := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s3"})
	if _, page := browse(login, http.MethodGet, "?code=browser&error=server_error&state=s3"); !strings.Contains(page, "Sign-in failed") ||
		!strings.Contains(page, "server_error") || strings.Contains(page, "signed in") {
		t.Fatalf("the browser that came back with the server's error beside a code was shown %q, want it told the sign-in failed", page)
	}
	<-both
}

// TestAPasteAndTheBrowserAtOnceGiveTheAuthorizationOneAnswer verifies that when an address is pasted as the browser comes back to the
// authorization's own listener, exactly one of them answers it: the authorization goes on with the pasted code when the paste was taken,
// and with the browser's otherwise, in which case the paste is refused as answered, never as stopped.
func TestAPasteAndTheBrowserAtOnceGiveTheAuthorizationOneAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	for range 20 {
		port, err := Reserve(0)
		if err != nil {
			t.Fatal(err)
		}
		redirect := "http://127.0.0.1:" + strconv.Itoa(port) + "/callback"
		login := NewLogin()
		done := authorizing(t, ctx, login, Callback{Redirect: redirect, Port: port, State: "s"})
		var pasted error
		var wg sync.WaitGroup
		wg.Go(func() { pasted = login.Deliver(redirect + "?code=pasted&state=s") })
		wg.Go(func() {
			if response, err := client.Get(redirect + "?code=browser&state=s"); err == nil {
				response.Body.Close()
			}
		})
		wg.Wait()
		got := <-done
		switch {
		case got.err != nil:
			t.Fatalf("Authorize = %v, want one of the two answers", got.err)
		case pasted == nil && got.code != "pasted":
			t.Fatalf("the paste was taken and the authorization got %q", got.code)
		case pasted != nil && (got.code != "browser" || !strings.Contains(pasted.Error(), "already has")):
			t.Fatalf("the paste was refused with %v and the authorization got %q, want the browser's code and the paste told it was answered",
				pasted, got.code)
		}
	}
}

// TestTheBrowserReturnIsTakenOnlyByTheAuthorizationItAnswers verifies the browser coming back to the callback listener: one carrying
// another sign-in's state, or coming before the sign-in showed its link, is refused and leaves the authorization waiting; one carrying
// the provider's error answers it and is told the sign-in failed; one carrying the code is told the user is signed in; one after the
// authorization has its answer is told the user is already signed in; and one after the authorization ran out is told icebath stopped
// waiting. One with neither a code nor an error, or not a GET, is not a return at all.
func TestTheBrowserReturnIsTakenOnlyByTheAuthorizationItAnswers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	login := NewLogin()
	login.ByClient()
	for _, query := range []string{"?code=early&state=s1", "?code=early"} {
		if status, page := browse(login, http.MethodGet, query); status != http.StatusBadRequest || !strings.Contains(page, "different sign-in") {
			t.Fatalf("the browser before the sign-in showed its link (%s) got %d %q, want it refused as another sign-in's", query, status, page)
		}
	}
	if status, _ := browse(login, http.MethodGet, "?state=s1"); status != http.StatusNotFound {
		t.Fatalf("a return with neither a code nor an error got %d, want not found", status)
	}
	if status, _ := browse(login, http.MethodPost, "?code=c&state=s1"); status != http.StatusNotImplemented {
		t.Fatalf("a POST got %d, want not implemented", status)
	}
	done := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s1"})
	if status, page := browse(login, http.MethodGet, "?code=theirs&state=other"); status != http.StatusBadRequest || !strings.Contains(page, "different sign-in") {
		t.Fatalf("the browser carrying another sign-in's state got %d %q, want it refused as another sign-in's", status, page)
	}
	if status, page := browse(login, http.MethodGet, "?error=access_denied&state=s1"); status != http.StatusOK || !strings.Contains(page, "Sign-in failed") ||
		!strings.Contains(page, "access_denied") {
		t.Fatalf("the browser carrying the provider's error got %d %q, want it told the sign-in failed", status, page)
	}
	if got := <-done; got.err != nil || got.code != "" {
		t.Fatalf("Authorize after the browser came back with an error = (%q, %v), want the error answer, not another sign-in's code", got.code, got.err)
	}
	if _, page := browse(login, http.MethodGet, "?code=again&state=s1"); !strings.Contains(page, "Sign-in failed") || strings.Contains(page, "signed in") {
		t.Fatalf("the browser after the authorization had the provider's error was shown %q, want it told the sign-in failed", page)
	}
	signed := authorizing(t, ctx, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s2"})
	if status, page := browse(login, http.MethodGet, "?code=browser&state=s2"); status != http.StatusOK || !strings.Contains(page, "You are signed in") {
		t.Fatalf("the browser carrying the code got %d %q, want it told it is signed in", status, page)
	}
	if got := <-signed; got.err != nil || got.code != "browser" {
		t.Fatalf("Authorize = (%q, %v), want the browser's code", got.code, got.err)
	}
	if _, page := browse(login, http.MethodGet, "?code=again&state=s2"); !strings.Contains(page, "already signed in") {
		t.Fatalf("the browser after the authorization had its code was shown %q, want it told it is already signed in", page)
	}
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if got := <-authorizing(t, short, login, Callback{Redirect: "http://127.0.0.1:1/callback", State: "s3"}); got.err == nil {
		t.Fatalf("Authorize with no answer = %q, want its wait to run out", got.code)
	}
	if _, page := browse(login, http.MethodGet, "?code=late&state=s3"); !strings.Contains(page, "stopped waiting") || strings.Contains(page, "signed in") {
		t.Fatalf("the browser after the authorization ran out was shown %q, want it told icebath stopped waiting", page)
	}
}

// TestAnAuthorizationThatCouldNotListenTakesNoPaste verifies that an authorization whose callback port is taken ends without ever waiting,
// so an address pasted for it afterwards is refused as for a sign-in not waiting for the browser rather than reported as used, and that
// one after an earlier authorization of the same sign-in is refused as no longer waiting.
func TestAnAuthorizationThatCouldNotListenTakesNoPaste(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port
	redirect := "http://127.0.0.1:" + strconv.Itoa(port) + "/callback"
	login := NewLogin()
	if _, err := login.Authorize(context.Background(), "https://auth.example.test/authorize?state=s", Callback{Redirect: redirect, Port: port, State: "s"}); err == nil {
		t.Fatal("Authorize listened at a port another program holds")
	}
	if err := login.Deliver(redirect + "?code=pasted&state=s"); err == nil || !strings.Contains(err.Error(), "not waiting for the browser") {
		t.Fatalf("a paste after the authorization could not listen = %v, want it refused as not waiting", err)
	}
	// An earlier authorization ran out, and the next could not listen.
	short, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	login.ByClient()
	if _, err := login.Authorize(short, "https://auth.example.test/authorize?state=s0", Callback{Redirect: redirect, State: "s0"}); err == nil {
		t.Fatal("Authorize with no answer did not run out")
	}
	login.mu.Lock()
	login.client = false
	login.mu.Unlock()
	if _, err := login.Authorize(context.Background(), "https://auth.example.test/authorize?state=s1", Callback{Redirect: redirect, Port: port, State: "s1"}); err == nil {
		t.Fatal("Authorize listened at a port another program holds")
	}
	if err := login.Deliver(redirect + "?code=pasted&state=s0"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Fatalf("a paste for the earlier authorization = %v, want it refused as no longer waiting", err)
	}
	if err := login.Deliver(redirect + "?code=pasted&state=s1"); err == nil {
		t.Fatal("a paste for the authorization that could not listen was taken")
	}
}
