package tools

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestMaskHidesSecretArgumentsOnly verifies that mask redacts credential fields and secret headers while preserving empty and non-secret values.
func TestMaskHidesSecretArgumentsOnly(t *testing.T) {
	got, ok := mask(map[string]any{"api_key": "sk-secret-123", "token": "abc", "query": "safe", "X-Goog-Api-Key": "k",
		"x-access-token": "t", "max_tokens": 5.0, "session_id": "s", "password": "", "nested": map[string]any{"clientSecret": "c"}}).(map[string]any)
	if !ok {
		t.Fatal("mask did not return a map")
	}
	for _, key := range []string{"api_key", "token", "X-Goog-Api-Key", "x-access-token"} {
		if got[key] != "***" {
			t.Errorf("%s argument = %v, want ***", key, got[key])
		}
	}
	if got["query"] != "safe" || got["max_tokens"] != 5.0 || got["session_id"] != "s" || got["password"] != "" {
		t.Errorf("non-secret argument was masked: %v", got)
	}
	if nested, _ := got["nested"].(map[string]any); nested == nil || nested["clientSecret"] != "***" {
		t.Errorf("nested credential = %v, want ***", got["nested"])
	}
}

// reauthorizing returns a server with an OAuth provider that holds a token, so re-authorization reconnects it, served by a stand-in for
// its supervisor that answers each reconnect request with a fresh session. The sessions are never called, and close when the test ends.
func reauthorizing(t *testing.T) *server {
	t.Helper()
	store := mcp.NewStore(t.TempDir(), "srv")
	if err := store.SetTokens(&mcp.Token{AccessToken: "token-a"}); err != nil {
		t.Fatal(err)
	}
	provider, err := mcp.NewProvider("srv", "http://127.0.0.1:1/mcp", mcp.OAuthConfig{}, store, mcp.HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{name: "srv", provider: provider, running: true, wake: make(chan struct{}, 1), changed: make(chan struct{})}
	var (
		mu   sync.Mutex
		made []*mcp.Session
	)
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, session := range made {
			session.Close()
		}
	})
	go func() {
		for {
			select {
			case <-srv.wake:
			case <-t.Context().Done():
				return
			}
			transport, err := mcp.StartStreamableHTTP(mcp.HTTPOptions{URL: "http://127.0.0.1:1/mcp"})
			if err != nil {
				t.Errorf("starting a fresh transport: %v", err)
				return
			}
			fresh := mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
			mu.Lock()
			made = append(made, fresh)
			mu.Unlock()
			srv.mu.Lock()
			srv.session = fresh
			close(srv.changed)
			srv.changed = make(chan struct{})
			srv.mu.Unlock()
		}
	}()
	return srv
}

// runs returns an operation that fails with each of errs in turn and then answers ok, and a count of its runs.
func runs(errs ...error) (func() (string, error), *int) {
	calls := 0
	return func() (string, error) {
		calls++
		if calls <= len(errs) {
			return "", errs[calls-1]
		}
		return "ok", nil
	}, &calls
}

// TestAuthorizationFailureAfterAcceptanceIsNotReplayed verifies that a write-capable call runs once and reports both the sign-in and the
// unknown outcome when an authorization failure lost its answer after the server accepted it, while a call refused authorization before
// the server accepted it reports only the sign-in. No server here can be re-authorized.
func TestAuthorizationFailureAfterAcceptanceIsNotReplayed(t *testing.T) {
	refused := &mcp.NonInteractiveError{Msg: "Sign-in is needed."}
	for _, c := range []struct {
		name      string
		err       error
		uncertain bool
	}{
		{"accepted", &mcp.UnansweredError{Err: refused}, true},
		{"refused at once", refused, false},
	} {
		once, calls := runs(c.err, c.err)
		object := tools.Object((&pool{}).dispatch(t.Context(), &server{name: "srv"}, "tools/call tool-a", once, false, true))
		if *calls != 1 {
			t.Errorf("%s: the call ran %d times, want once", c.name, *calls)
		}
		if object["needs_reauth"] != true || (object["outcome_uncertain"] == true) != c.uncertain {
			t.Errorf("%s: dispatch reported %v, want needs_reauth with outcome_uncertain %v", c.name, object, c.uncertain)
		}
	}
}

// TestReauthorizedCallsRunAgainOnlyWhenSafe verifies what happens once re-authorization succeeds: a write-capable call the server
// accepted before its answer was lost is not run again and reports the unknown outcome, while a read-only call, and a call the server
// refused before acting, run again and return their answer.
func TestReauthorizedCallsRunAgainOnlyWhenSafe(t *testing.T) {
	refused := &mcp.NonInteractiveError{Msg: "Sign-in is needed."}
	for _, c := range []struct {
		name     string
		err      error
		readOnly bool
		runs     int
	}{
		{"accepted, write", &mcp.UnansweredError{Err: refused}, false, 1},
		{"accepted, read-only", &mcp.UnansweredError{Err: refused}, true, 2},
		{"refused at once, write", &mcp.UnsentError{Err: refused}, false, 2},
	} {
		srv := reauthorizing(t)
		once, calls := runs(c.err)
		result := (&pool{}).dispatch(t.Context(), srv, "tools/call tool-a", once, c.readOnly, true)
		if *calls != c.runs {
			t.Errorf("%s: the call ran %d times, want %d", c.name, *calls, c.runs)
		}
		object := tools.Object(result)
		switch {
		case c.runs == 2 && result != "ok":
			t.Errorf("%s: dispatch returned %q, want the answer of the second run", c.name, result)
		case c.runs == 1 && (object["outcome_uncertain"] != true || object["needs_reauth"] == true || object["reauthorized"] != true):
			t.Errorf("%s: dispatch reported %v, want an unknown outcome after a re-authorization that succeeded", c.name, object)
		}
	}
}

// TestOversizedAnswerToAWriteCallIsNotRetried verifies that a write-capable call the server accepted and answered with more than icebath
// reads runs once and reports an unknown outcome, while a read-only call reports the plain failure.
func TestOversizedAnswerToAWriteCallIsNotRetried(t *testing.T) {
	large := &mcp.UnansweredError{Err: fmt.Errorf("server at a sent a line larger than 1 B: %w", mcp.ErrBodyTooLarge)}
	for _, readOnly := range []bool{false, true} {
		once, calls := runs(large, large)
		object := tools.Object((&pool{}).dispatch(t.Context(), &server{name: "srv"}, "tools/call tool-a", once, readOnly, true))
		if *calls != 1 {
			t.Errorf("read-only %v: the call ran %d times, want once", readOnly, *calls)
		}
		if uncertain := object["outcome_uncertain"] == true && object["too_large"] == true; uncertain == readOnly {
			t.Errorf("read-only %v: dispatch reported %v, want an unknown outcome only for the write-capable call", readOnly, object)
		}
	}
}

// TestCallThatNeverReachedTheServerRunsAgain verifies that a write-capable call the server refused for an ended session runs again on
// the reconnected session and returns its answer, while one that lost its answer to the ended session reports an unknown outcome.
func TestCallThatNeverReachedTheServerRunsAgain(t *testing.T) {
	once, calls := runs(&mcp.UnsentError{Err: mcp.ErrSessionExpired})
	if result := (&pool{}).dispatch(t.Context(), reauthorizing(t), "tools/call tool-a", once, false, true); result != "ok" || *calls != 2 {
		t.Errorf("a call refused for an ended session ran %d times and returned %q, want twice and the answer", *calls, result)
	}
	once, calls = runs(&mcp.UnansweredError{Err: mcp.ErrSessionExpired})
	object := tools.Object((&pool{}).dispatch(t.Context(), reauthorizing(t), "tools/call tool-a", once, false, true))
	if *calls != 1 || object["outcome_uncertain"] != true {
		t.Errorf("a call that lost its answer to an ended session ran %d times and reported %v, want once and an unknown outcome", *calls,
			object)
	}
}

// TestTimedOutWriteCallIsNotRetried verifies that a write-capable call that timed out after the server received it reports an unknown
// outcome that says it timed out, while one that timed out before it reached the server reports the plain timeout.
func TestTimedOutWriteCallIsNotRetried(t *testing.T) {
	for _, c := range []struct {
		name      string
		cause     error
		uncertain bool
	}{
		{"received", &mcp.UnansweredError{Err: context.DeadlineExceeded}, true},
		{"never sent", &mcp.UnsentError{Err: context.DeadlineExceeded}, false},
	} {
		once, calls := runs(&timedOutError{msg: "MCP tool 'tool-a' on 'srv' timed out after 1s", cause: c.cause})
		object := tools.Object((&pool{}).dispatch(t.Context(), &server{name: "srv"}, "tools/call tool-a", once, false, true))
		if *calls != 1 || (object["outcome_uncertain"] == true && object["timed_out"] == true) != c.uncertain {
			t.Errorf("%s: the call ran %d times and reported %v, want once with an unknown outcome %v", c.name, *calls, object, c.uncertain)
		}
	}
}

// TestToldSaysTheOutcomeIsUnknownAtSignIn verifies what the user sees for a write-capable call with an unknown outcome: the sign-in and
// the unknown outcome when it also needs a sign-in, the sign-in and not a broken connection when sign-in was asked again and succeeded,
// and what lost the answer otherwise.
func TestToldSaysTheOutcomeIsUnknownAtSignIn(t *testing.T) {
	for result, want := range map[string]string{
		failure("x", "needs_reauth", true, "outcome_uncertain", true): "srv requires signing in again with /mcp sign-in srv, and it is unknown " +
			"whether the call took effect.",
		failure("x", "needs_reauth", false, "reauthorized", true, "outcome_uncertain", true): "srv requested re-authentication during the call, " +
			"so it is unknown whether it took effect.",
		failure("x", "outcome_uncertain", true, "too_large", true): "srv returned a response larger than icebath allows, so it is unknown whether the call took effect.",
		failure("x", "outcome_uncertain", true, "timed_out", true): "srv timed out, so it is unknown whether the call took effect.",
	} {
		call := &tools.Call{}
		told(call, "srv", result)
		if call.Display != want {
			t.Errorf("told(%s) shows %q, want %q", result, call.Display, want)
		}
	}
}
