package credentials

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPrompterTellsOfTheListenersItOpens verifies that a flow's callback listener opened through its prompter is handed to whoever runs
// the flow, that a listener that could not be opened is not, and that a prompter nobody asks still opens listeners.
func TestPrompterTellsOfTheListenersItOpens(t *testing.T) {
	var told []*Callback
	p := &Prompter{Opened: func(back *Callback) { told = append(told, back) }}
	first, err := p.Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if len(told) != 1 || told[0] != first {
		t.Fatalf("after Listen the prompter told of %v, want only %p", told, first)
	}
	at, err := url.Parse(first.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	address := "http://127.0.0.1:" + at.Port() + "/other"
	// The port is held, so nothing opens and nothing is told.
	if _, err := p.ListenOn(address, "Acme", "busy", t.TempDir()); err == nil {
		t.Fatal("a second listener opened at a port the first holds")
	}
	if len(told) != 1 {
		t.Fatalf("a listener that failed to open was told of: %v", told)
	}
	first.Close()
	second, err := p.ListenOn(address, "Acme", "busy", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if len(told) != 2 || told[1] != second {
		t.Fatalf("after ListenOn the prompter told of %v, want %p last", told, second)
	}
	quiet, err := (&Prompter{}).Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatalf("a prompter nobody asks did not open a listener: %v", err)
	}
	quiet.Close()
}

// TestAClosedListenerTakesNoPastedAddress verifies that a pasted address reaches an open listener once, that a closed one refuses it
// instead of taking it for nobody, and that closing twice is harmless.
func TestAClosedListenerTakesNoPastedAddress(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	if err := callback.Deliver(callback.Redirect + "?state=s"); err == nil {
		t.Fatal("an address with no code or error was taken")
	}
	if err := callback.Deliver(callback.Redirect + "?code=c1&state=s"); err != nil {
		t.Fatalf("an open listener refused a pasted address: %v", err)
	}
	if err := callback.Deliver(callback.Redirect + "?code=c2&state=s"); err == nil {
		t.Fatal("a listener took a second pasted address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code, err := callback.Wait(ctx, time.Minute, "s", "acme"); err != nil || code != "c1" {
		t.Fatalf("Wait = (%q, %v), want the pasted code c1", code, err)
	}
	// Wait closed the listener.
	if err := callback.Deliver(callback.Redirect + "?code=c3&state=s"); err == nil {
		t.Fatal("a closed listener took a pasted address")
	}
	callback.Close()
	callback.Close()
}

// TestAPasteAfterTheBrowserCameBackIsToldTheFlowHasItsAnswer verifies that an address pasted once the browser came back to the flow's
// listener, or once an earlier paste answered it, is refused as answered, before and after the flow's wait closed the listener: the flow
// goes on with that answer, so the user is never told to start the sign-in again. A listener that stopped waiting with no answer
// refuses as stopped.
func TestAPasteAfterTheBrowserCameBackIsToldTheFlowHasItsAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	answered := func(t *testing.T, err error, when string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s a pasted address was taken", when)
		}
		if said := err.Error(); !strings.Contains(said, "already has") || strings.Contains(said, "again") {
			t.Fatalf("%s the refusal says %q, want it to say the sign-in has its answer and not to start over", when, said)
		}
	}
	// The browser comes back to the listener, and the flow's wait takes its answer and closes the listener.
	browsed, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer browsed.Close()
	at, err := url.Parse(browsed.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	response, err := client.Get("http://127.0.0.1:" + at.Port() + "/back?code=browser&state=s")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if code, err := browsed.Wait(ctx, time.Minute, "s", "acme"); err != nil || code != "browser" {
		t.Fatalf("Wait = (%q, %v), want the browser's code", code, err)
	}
	answered(t, browsed.Deliver(browsed.Redirect+"?code=pasted&state=s"), "after the browser came back,")
	// A paste answers the listener, and a second paste comes before the flow's wait took the first.
	pasted, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer pasted.Close()
	if err := pasted.Deliver(pasted.Redirect + "?code=first&state=s"); err != nil {
		t.Fatalf("an open listener refused a pasted address: %v", err)
	}
	answered(t, pasted.Deliver(pasted.Redirect+"?code=second&state=s"), "after an earlier paste,")
	// A listener whose wait ended with no answer has stopped waiting.
	stopped, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	ended, end := context.WithCancel(ctx)
	end()
	if _, err := stopped.Wait(ended, time.Minute, "s", "acme"); !Cancelled(err) {
		t.Fatalf("Wait after its flow ended = %v, want the cancellation", err)
	}
	if err := stopped.Deliver(stopped.Redirect + "?code=late&state=s"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Fatalf("a listener that stopped waiting with no answer refused with %v, want it to say it stopped waiting", err)
	}
}

// TestABrowserReturnAfterTheWaitEndedIsNotTaken verifies that the browser's return reaching the listener once the flow's wait ended with
// no answer, a request already on its way as the wait ran out, is not taken: its page says the sign-in stopped waiting rather than that
// the user is signed in, and an address pasted afterwards is told the sign-in stopped waiting, never that it has its answer.
func TestABrowserReturnAfterTheWaitEndedIsNotTaken(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Close()
	ended, end := context.WithCancel(context.Background())
	end()
	if _, err := callback.Wait(ended, time.Minute, "s", "acme"); !Cancelled(err) {
		t.Fatalf("Wait after its flow ended = %v, want the cancellation", err)
	}
	// The request was accepted before the listener closed, and its handler runs now.
	page := httptest.NewRecorder()
	callback.server.Handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/back?code=late&state=s", nil))
	if said := page.Body.String(); !strings.Contains(said, "no longer waiting") || strings.Contains(said, "signed in") {
		t.Fatalf("the browser that came back after the wait ended was shown %q, want it told the sign-in stopped waiting", said)
	}
	if err := callback.Deliver(callback.Redirect + "?code=pasted&state=s"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Fatalf("a paste after the wait ended with no answer was refused with %v, want it told the sign-in stopped waiting", err)
	}
}

// TestAnAnswerTakenAsTheWaitEndsIsTheFlowsAnswer verifies that an answer the listener took just before its wait ended, which the wait has
// not received, is handed to the flow as the wait ends, so a paste or browser told its answer was taken never belongs to a flow that
// timed out, and that nothing is taken once the wait ended.
func TestAnAnswerTakenAsTheWaitEndsIsTheFlowsAnswer(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Close()
	if err := callback.Deliver(callback.Redirect + "?code=pasted&state=s"); err != nil {
		t.Fatal(err)
	}
	query, ok := callback.settle(true)
	if !ok || query.Get("code") != "pasted" {
		t.Fatalf("settle = (%v, %t), want the pasted answer", query, ok)
	}
	// The browser coming back once the wait ended is not taken, and the flow goes on with the paste, so the page does not send the user
	// back for a sign-in that stopped waiting.
	page := httptest.NewRecorder()
	callback.server.Handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/back?code=browser&state=s", nil))
	if said := page.Body.String(); strings.Contains(said, "no longer waiting") || !strings.Contains(said, "signed in") {
		t.Fatalf("the browser that came back after the flow went on with a paste was shown %q, want the signed-in page", said)
	}
	if err := callback.Deliver(callback.Redirect + "?code=again&state=s"); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a paste after the flow took its answer was refused with %v, want it told the flow has its answer", err)
	}
	if query, ok := callback.settle(true); ok {
		t.Fatalf("a second settle handed back %v, want nothing more", query)
	}
	// A wait that ends with nothing taken has no answer, and takes none after it.
	idle, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	if query, ok := idle.settle(true); ok {
		t.Fatalf("settle with nothing taken handed back %v", query)
	}
	if err := idle.Deliver(idle.Redirect + "?code=late&state=s"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Fatalf("a paste after the wait ended refused with %v, want it told the sign-in stopped waiting", err)
	}
}

// TestAWaitThatRunsOutGoesOnWithTheAnswerTakenAsItEnds verifies the wait itself running out: an answer taken as it runs out is the
// flow's answer whichever of the two the wait sees first, and a wait that runs out with no answer times out and takes nothing after,
// its page and a later paste saying the sign-in stopped waiting.
func TestAWaitThatRunsOutGoesOnWithTheAnswerTakenAsItEnds(t *testing.T) {
	least := leastWait
	leastWait = 0
	t.Cleanup(func() { leastWait = least })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The wait's timer has run out before it looks, and the paste is waiting too, so it sees either first.
	for range 64 {
		callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		if err := callback.Deliver(callback.Redirect + "?code=pasted&state=s"); err != nil {
			t.Fatal(err)
		}
		if code, err := callback.Wait(ctx, 0, "s", "acme"); err != nil || code != "pasted" {
			t.Fatalf("Wait as it ran out with a paste taken = (%q, %v), want the pasted code", code, err)
		}
		callback.Close()
	}
	idle, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	if _, err := idle.Wait(ctx, 0, "s", "acme"); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Wait with no answer = %v, want it timed out", err)
	}
	page := httptest.NewRecorder()
	idle.server.Handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/back?code=late&state=s", nil))
	if said := page.Body.String(); !strings.Contains(said, "no longer waiting") || strings.Contains(said, "signed in") {
		t.Fatalf("the browser that came back after the wait timed out was shown %q, want it told the sign-in stopped waiting", said)
	}
	if err := idle.Deliver(idle.Redirect + "?code=late&state=s"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Fatalf("a paste after the wait timed out was refused with %v, want it told the sign-in stopped waiting", err)
	}
}

// pasting is a context whose Done hands paste to the wait it is asked of, the first time, as the wait looks at it, and reports the
// context done or never done. It makes a paste and the end of the wait arrive together.
type pasting struct {
	context.Context
	once  sync.Once
	paste func()
	done  chan struct{}
}

func (p *pasting) Done() <-chan struct{} {
	p.once.Do(p.paste)
	return p.done
}

func (p *pasting) Err() error {
	select {
	case <-p.done:
		return context.Canceled
	default:
		return nil
	}
}

// TestACancelledFlowGoesOnWithNoAnswer verifies that a flow cancelled as a paste reached it, or after one did, drops that answer: the
// wait ends cancelled or with the paste, whichever it saw first, and once it ended cancelled, the browser coming back is told the sign-in
// stopped waiting, never that the user is signed in, and so is a later paste, never that the flow has its answer.
func TestACancelledFlowGoesOnWithNoAnswer(t *testing.T) {
	stopped := func(t *testing.T, callback *Callback) {
		t.Helper()
		page := httptest.NewRecorder()
		callback.server.Handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/back?code=browser&state=s", nil))
		if said := page.Body.String(); !strings.Contains(said, "no longer waiting") || strings.Contains(said, "signed in") {
			t.Fatalf("the browser that came back after the flow was cancelled was shown %q, want it told the sign-in stopped waiting", said)
		}
		if err := callback.Deliver(callback.Redirect + "?code=later&state=s"); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
			t.Fatalf("a paste after the flow was cancelled was refused with %v, want it told the sign-in stopped waiting", err)
		}
	}
	// The cancel ends the wait with the paste taken and not received.
	dropped, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer dropped.Close()
	if err := dropped.Deliver(dropped.Redirect + "?code=pasted&state=s"); err != nil {
		t.Fatal(err)
	}
	if query, ok := dropped.settle(false); ok {
		t.Fatalf("a cancelled wait handed back %v, want nothing", query)
	}
	stopped(t, dropped)
	// The paste and the cancel reach the wait together, and it sees either first.
	cancelled := 0
	for range 64 {
		callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		ctx := &pasting{Context: context.Background(), done: make(chan struct{})}
		close(ctx.done)
		ctx.paste = func() {
			if err := callback.Deliver(callback.Redirect + "?code=pasted&state=s"); err != nil {
				t.Errorf("the paste as the flow was cancelled was refused: %v", err)
			}
		}
		code, err := callback.Wait(ctx, time.Minute, "s", "acme")
		switch {
		case err == nil && code == "pasted":
		case Cancelled(err):
			cancelled++
			stopped(t, callback)
		default:
			t.Fatalf("Wait as the flow was cancelled = (%q, %v), want the paste or the cancellation", code, err)
		}
		callback.Close()
	}
	if cancelled == 0 {
		t.Fatal("no wait of 64 saw the cancellation first")
	}
}

// TestABrowserReturningWithAnErrorIsToldTheSignInFailed verifies that the browser coming back with the provider's error while the flow
// waits answers the flow with it, and its page says the sign-in failed rather than that the user is signed in.
func TestABrowserReturningWithAnErrorIsToldTheSignInFailed(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Close()
	page := httptest.NewRecorder()
	callback.server.Handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/back?error=access_denied&state=s", nil))
	if said := page.Body.String(); !strings.Contains(said, "failed") || strings.Contains(said, "signed in") {
		t.Fatalf("the browser that came back with an error was shown %q, want it told the sign-in failed", said)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := callback.Wait(ctx, time.Minute, "s", "acme"); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("Wait after the browser came back with an error = %v, want the provider's refusal", err)
	}
}

// TestTheBrowserIsShownWhatTheFlowGoesOnWith verifies that the browser coming back once the flow has its answer is shown what the flow
// goes on with, whatever the browser carries itself: that the sign-in failed after the provider's error was pasted, and that the user is
// signed in after a code was, before the wait received that answer, once it received it and has not yet closed the listener, and once it
// ran out with it. The browser coming back is never taken as a second answer.
func TestTheBrowserIsShownWhatTheFlowGoesOnWith(t *testing.T) {
	shown := func(t *testing.T, callback *Callback, query string) string {
		t.Helper()
		page := httptest.NewRecorder()
		callback.server.Handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/back"+query, nil))
		return page.Body.String()
	}
	for _, moment := range []string{"pending", "received", "ran out"} {
		refused, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		defer refused.Close()
		if err := refused.Deliver(refused.Redirect + "?error=access_denied&state=s"); err != nil {
			t.Fatal(err)
		}
		signed, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		defer signed.Close()
		if err := signed.Deliver(signed.Redirect + "?code=pasted&state=s"); err != nil {
			t.Fatal(err)
		}
		switch moment {
		case "received":
			// The wait receives its answer as Wait does, and has not closed the listener yet.
			<-refused.answer
			<-signed.answer
		case "ran out":
			if _, ok := refused.settle(true); !ok {
				t.Fatal("the wait that ran out did not go on with the pasted error")
			}
			if _, ok := signed.settle(true); !ok {
				t.Fatal("the wait that ran out did not go on with the pasted code")
			}
		}
		if said := shown(t, refused, "?code=browser&state=s"); !strings.Contains(said, "failed") || strings.Contains(said, "signed in") {
			t.Fatalf("the browser that came back with a code after the provider's error was pasted (%s) was shown %q, want it told the "+
				"sign-in failed", moment, said)
		}
		if said := shown(t, signed, "?error=access_denied&state=s"); strings.Contains(said, "failed") || !strings.Contains(said, "signed in") {
			t.Fatalf("the browser that came back with an error after a code was pasted (%s) was shown %q, want it told it is signed in",
				moment, said)
		}
		if len(refused.answer) != 0 && moment != "pending" || len(signed.answer) != 0 && moment != "pending" {
			t.Fatalf("the browser coming back (%s) was taken as a second answer", moment)
		}
	}
}

// TestAWaitLastsAtLeastItsLeastWait verifies that a flow asking for a shorter wait for the browser than leastWait, or for none, still
// waits that long before it times out.
func TestAWaitLastsAtLeastItsLeastWait(t *testing.T) {
	least := leastWait
	leastWait = 100 * time.Millisecond
	t.Cleanup(func() { leastWait = least })
	idle, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	began := time.Now()
	_, err = idle.Wait(context.Background(), 0, "s", "acme")
	if waited := time.Since(began); err == nil || !strings.Contains(err.Error(), "timed out") || waited < leastWait {
		t.Fatalf("Wait for no time = %v after %s, want it timed out after at least %s", err, waited, leastWait)
	}
}

// TestAPasteAndTheBrowserAtOnceGiveOneAnswer verifies that when an address is pasted as the browser comes back to the listener, exactly
// one of them answers the flow: the wait hands back the pasted code when the paste was taken, and the browser's otherwise, in which case
// the paste is refused as answered, never as stopped.
func TestAPasteAndTheBrowserAtOnceGiveOneAnswer(t *testing.T) {
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	for range 20 {
		callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		at, err := url.Parse(callback.Redirect)
		if err != nil {
			t.Fatal(err)
		}
		var pasted error
		var wg sync.WaitGroup
		wg.Go(func() { pasted = callback.Deliver(callback.Redirect + "?code=pasted&state=s") })
		wg.Go(func() {
			if response, err := client.Get("http://127.0.0.1:" + at.Port() + "/back?code=browser&state=s"); err == nil {
				response.Body.Close()
			}
		})
		wg.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		code, err := callback.Wait(ctx, time.Minute, "s", "acme")
		cancel()
		switch {
		case err != nil:
			t.Fatalf("Wait = %v, want one of the two answers", err)
		case pasted == nil && code != "pasted":
			t.Fatalf("the paste was taken and the flow got %q", code)
		case pasted != nil && (code != "browser" || !strings.Contains(pasted.Error(), "already has")):
			t.Fatalf("the paste was refused with %v and the flow got %q, want the browser's code and the paste told it was answered",
				pasted, code)
		}
		callback.Close()
	}
}

// TestAPastedErrorEndsTheFlowAsTheBrowsersWould verifies that a pasted address carrying the provider's error, with no code, reaches the
// flow's listener and ends the flow with the provider's refusal, as the browser coming back with it would.
func TestAPastedErrorEndsTheFlowAsTheBrowsersWould(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Close()
	if err := callback.Deliver(callback.Redirect + "?error=access_denied&error_description=The+user+said+no&state=s"); err != nil {
		t.Fatalf("a pasted error was refused: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = callback.Wait(ctx, time.Minute, "s", "acme")
	if failure, ok := errors.AsType[*AuthError](err); !ok || failure.Code != "authorization_denied" || !strings.Contains(failure.Message, "The user said no") {
		t.Fatalf("Wait after a pasted error = %v, want the provider's refusal", err)
	}
	if err := callback.Deliver(callback.Redirect + "?code=c&state=s"); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a paste after the pasted error answered the flow was refused with %v, want it told the flow has its answer", err)
	}
}

// TestCallbackSurvivesEverythingAtOnce verifies, under the race detector, that a pasted address, the browser's own request, Close and
// Wait can all run at once, and that Wait then hands back one answer or the cancellation.
func TestCallbackSurvivesEverythingAtOnce(t *testing.T) {
	for range 20 {
		callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { _ = callback.Deliver(callback.Redirect + "?code=pasted&state=s") })
		wg.Go(func() {
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
			if response, err := client.Get(callback.Redirect + "?code=browser&state=s"); err == nil {
				response.Body.Close()
			}
		})
		wg.Go(callback.Close)
		waited := make(chan string, 1)
		go func() {
			code, _ := callback.Wait(ctx, time.Minute, "s", "acme")
			waited <- code
		}()
		wg.Wait()
		cancel()
		if code := <-waited; code != "" && code != "pasted" && code != "browser" {
			t.Fatalf("Wait handed back %q", code)
		}
		callback.Close()
	}
}

// TestACancelRacingPastesTouchesTheListenerUnderItsLock verifies, under the race detector, that a cancelled wait dropping the answer it
// had not received (settle) and addresses pasted at the same moment read and write what the listener was answered with only under its
// lock: each paste is told the sign-in has its answer until the cancellation, and that it stopped waiting from then on, never otherwise.
func TestACancelRacingPastesTouchesTheListenerUnderItsLock(t *testing.T) {
	for range 20 {
		callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
		if err != nil {
			t.Fatal(err)
		}
		if err := callback.Deliver(callback.Redirect + "?code=first&state=s"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			// Each paste goes on until one is told the sign-in stopped waiting, which only the cancellation makes so.
			wg.Go(func() {
				for {
					err := callback.Deliver(callback.Redirect + "?code=again&state=s")
					switch {
					case err == nil:
						t.Error("a paste was taken after the listener had its answer")
						return
					case strings.Contains(err.Error(), "no longer waiting"):
						return
					case !strings.Contains(err.Error(), "already has"):
						t.Errorf("a paste was refused with %v", err)
						return
					}
				}
			})
		}
		if query, ok := callback.settle(false); ok {
			t.Fatalf("a cancelled wait handed back %v", query)
		}
		wg.Wait()
		callback.Close()
	}
}

// TestCloseFreesThePort verifies that a callback listener closed straight after it opened has let go of its port by the time Close
// returns, so a sign-in started again at once, such as one replacing it, can listen at that port.
func TestCloseFreesThePort(t *testing.T) {
	first, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	at, err := url.Parse(first.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	port := mustPort(t, at.Port())
	first.Close()
	for i := range 50 {
		again, err := Listen("127.0.0.1", port, "/back", "Acme", "busy")
		if err != nil {
			t.Fatalf("listening again (%d): %v", i, err)
		}
		again.Close()
	}
}

// TestARelayedFlowWaitsWithoutAFreePort verifies that while the client relays the browser's return, a callback whose port another
// program holds opens without a listener of its own at the same address, is told of, and takes the relayed return, while a flow whose
// client relays nothing is refused the port as before.
func TestARelayedFlowWaitsWithoutAFreePort(t *testing.T) {
	held, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	at, err := url.Parse(held.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	port := mustPort(t, at.Port())
	if _, err := (&Prompter{}).Listen("127.0.0.1", port, "/back", "Acme", "busy"); err == nil {
		t.Fatal("a flow whose client relays nothing opened a callback at a port another holds")
	}
	var told []*Callback
	p := &Prompter{Relayed: true, Opened: func(back *Callback) { told = append(told, back) }}
	for _, open := range []func() (*Callback, error){
		func() (*Callback, error) { return p.Listen("127.0.0.1", port, "/back", "Acme", "busy") },
		func() (*Callback, error) {
			return p.ListenOn("http://127.0.0.1:"+strconv.Itoa(port)+"/back", "Acme", "busy", t.TempDir())
		},
	} {
		back, err := open()
		if err != nil {
			t.Fatalf("a relayed flow was refused a held port: %v", err)
		}
		if len(told) == 0 || told[len(told)-1] != back || back.Path() != "/back" || !strings.HasSuffix(back.Redirect, ":"+strconv.Itoa(port)+"/back") {
			t.Fatalf("relayed callback = %+v, told %v, want it told of at the held address", back, told)
		}
		page, took := back.Returned(url.Values{"code": {"c1"}, "state": {"s1"}})
		if !took || !strings.Contains(page, "You are signed in to Acme") {
			t.Fatalf("relayed return = (%q, %v), want it taken with the signed-in page", page, took)
		}
		code, err := back.Wait(context.Background(), time.Second, "s1", "acme")
		if err != nil || code != "c1" {
			t.Fatalf("Wait = (%q, %v), want the relayed code", code, err)
		}
		back.Close()
	}
}

// TestPagesSayWhatTheFlowGoesOnWith verifies the page a browser coming back is answered with, the name escaped.
func TestPagesSayWhatTheFlowGoesOnWith(t *testing.T) {
	for _, c := range []struct {
		name              string
		answered, refused bool
		want              string
	}{
		{"Acme <test>", true, false, "You are signed in to Acme &lt;test&gt;."},
		{"Acme", true, true, "Sign-in to Acme failed."},
		{"Acme", false, false, "The sign-in to Acme is no longer waiting for the browser."},
		{"", false, false, "This sign-in is no longer waiting for the browser."},
	} {
		if got := Page(c.name, c.answered, c.refused); !strings.Contains(got, c.want) {
			t.Errorf("Page(%q, %v, %v) = %q, want it to say %q", c.name, c.answered, c.refused, got, c.want)
		}
	}
}

// TestAReturnWithAnotherStateIsNotTaken verifies that once the link of a flow gave the state its return carries, a browser return or a
// pasted address with another state, or with none, is refused as another sign-in's before anything else, on the relayed path, on the
// flow's own listener and as a paste alike, and that the return with the state still answers the flow.
func TestAReturnWithAnotherStateIsNotTaken(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Close()
	callback.Expect("s1")
	for _, stray := range []url.Values{{"code": {"stray"}, "state": {"s2"}}, {"code": {"stateless"}}, {"error": {"access_denied"}, "state": {"s2"}}} {
		if page, took := callback.Returned(stray); took || !strings.Contains(page, "another sign-in") {
			t.Fatalf("a relayed return %v = (%q, %v), want the page of another sign-in and nothing taken", stray, page, took)
		}
	}
	for _, query := range []string{"?code=pasted&state=s2", "?code=pasted"} {
		if err := callback.Deliver(callback.Redirect + query); err == nil || !strings.Contains(err.Error(), "another sign-in") {
			t.Fatalf("a pasted address %s = %v, want it refused as another sign-in's", query, err)
		}
	}
	at, err := url.Parse(callback.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"code=browser&state=s2", "code=browser"} {
		response, err := http.Get("http://127.0.0.1:" + at.Port() + "/back?" + query)
		if err != nil {
			t.Fatal(err)
		}
		page := new(strings.Builder)
		_, _ = io.Copy(page, response.Body)
		response.Body.Close()
		if !strings.Contains(page.String(), "another sign-in") {
			t.Fatalf("the browser coming back to the listener with %s was answered %q, want the page of another sign-in", query, page)
		}
	}
	if page, took := callback.Returned(url.Values{"code": {"right"}, "state": {"s1"}}); !took || !strings.Contains(page, "You are signed in") {
		t.Fatalf("the return with the state = (%q, %v), want it taken with the signed-in page", page, took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code, err := callback.Wait(ctx, time.Minute, "s1", "acme"); err != nil || code != "right" {
		t.Fatalf("Wait = (%q, %v), want the code of the return with the state", code, err)
	}
}

// TestAWaitExpectsItsOwnState verifies that a flow's wait makes the state it waits for the one every later return must carry, for a
// flow nobody told the state of its link: a return with another state is answered as another sign-in's once the wait began.
func TestAWaitExpectsItsOwnState(t *testing.T) {
	callback, err := Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	if err := callback.Deliver(callback.Redirect + "?code=right&state=s1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code, err := callback.Wait(ctx, time.Minute, "s1", "acme"); err != nil || code != "right" {
		t.Fatalf("Wait = (%q, %v), want the code of the return with the state", code, err)
	}
	if page, took := callback.Returned(url.Values{"code": {"stray"}, "state": {"s2"}}); took || !strings.Contains(page, "another sign-in") {
		t.Fatalf("a return with another state after the wait = (%q, %v), want the page of another sign-in", page, took)
	}
}

// TestARelayedFlowHoldsNoPortHere verifies that a flow whose client relays the browser's return listens at no port of the flow's
// computer, at any free port and at a port it names alike, so a client on this computer can listen there, refuses a return address of
// another computer, and still takes the relayed return.
func TestARelayedFlowHoldsNoPortHere(t *testing.T) {
	p := &Prompter{Relayed: true}
	back, err := p.Listen("127.0.0.1", 0, "/back", "Acme", "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	at, err := url.Parse(back.Redirect)
	if err != nil || at.Port() == "" || at.Path != "/back" {
		t.Fatalf("relayed redirect = %q (%v), want a loopback address with a port and the path", back.Redirect, err)
	}
	free := func(what string) {
		t.Helper()
		held, err := net.Listen("tcp", "127.0.0.1:"+at.Port())
		if err != nil {
			t.Fatalf("%s holds port %s of this computer: %v", what, at.Port(), err)
		}
		held.Close()
	}
	free("a relayed flow that asked for any port")
	fixed, err := p.ListenOn("http://127.0.0.1:"+at.Port()+"/fixed", "Acme", "busy", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fixed.Close()
	free("a relayed flow that named its port")
	if _, err := p.ListenOn("http://192.0.2.1:1/back", "Acme", "busy", t.TempDir()); err == nil {
		t.Fatal("a relayed flow took a return address of another computer")
	}
	if page, took := back.Returned(url.Values{"code": {"relayed"}}); !took || !strings.Contains(page, "You are signed in to Acme") {
		t.Fatalf("relayed return = (%q, %v), want it taken with the signed-in page", page, took)
	}
}

// mustPort parses a port number.
func mustPort(t *testing.T, port string) int {
	t.Helper()
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
