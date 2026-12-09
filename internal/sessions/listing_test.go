package sessions

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The last stored message decides the status of a session as upstream's classify_session_status does: an error finish wins over every
// role, an interrupted finish or a turn left to the user, a tool or an assistant's calls reads interrupted, and the finish reason is
// read trimmed and in any case
func TestTurnStatus(t *testing.T) {
	user, assistant, tool := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL
	for _, c := range []struct {
		role   sessionsv1.Role
		calls  bool
		finish string
		want   string
	}{
		{assistant, false, "", StatusComplete},
		{assistant, false, "stop", StatusComplete},
		{sessionsv1.Role_ROLE_SYSTEM, false, "", StatusComplete},
		{assistant, true, "", StatusInterrupted},
		{assistant, true, "tool_calls", StatusInterrupted},
		{user, false, "", StatusInterrupted},
		{tool, false, "", StatusInterrupted},
		{assistant, false, "INTERRUPTED", StatusInterrupted},
		{assistant, false, "error", StatusError},
		{user, false, "error", StatusError},
		{assistant, true, " Agent_Error ", StatusError},
		{tool, false, "content_filter", StatusError},
	} {
		if got := TurnStatus(c.role, c.calls, c.finish); got != c.want {
			t.Errorf("a last %v message with calls %v and finish %q reads %s, and it reads %s", c.role, c.calls, c.finish, got, c.want)
		}
	}
}

// The recent browse bounds of upstream's RecentBrowseQuery: a limit of at least 1, candidates by default 8 for each conversation and at
// least 128 within the limit and 2048, lineage rows by default 8 for each candidate within the candidates and 8192. Zero takes the
// default, a negative limit or time stands for upstream's explicit 0 and -1, and bounding twice changes nothing
func TestRecentBounds(t *testing.T) {
	for _, c := range []struct {
		ask, want RecentAsk
	}{
		{RecentAsk{Limit: -1, Timeout: -time.Second, Candidates: 1, Lineage: 1}, RecentAsk{Limit: 1, Timeout: -time.Second, Candidates: 1, Lineage: 1}},
		{RecentAsk{Limit: 20}, RecentAsk{Limit: 20, Timeout: 3 * time.Second, Candidates: 160, Lineage: 1280}},
		{RecentAsk{}, RecentAsk{Limit: 20, Timeout: 3 * time.Second, Candidates: 160, Lineage: 1280}},
		{RecentAsk{Limit: 100, Candidates: 1_000_000, Lineage: 10_000_000}, RecentAsk{Limit: 100, Timeout: 3 * time.Second, Candidates: 2048,
			Lineage: 8192}},
		{RecentAsk{Limit: 5000}, RecentAsk{Limit: 5000, Timeout: 3 * time.Second, Candidates: 5000, Lineage: 8192}},
		{RecentAsk{Limit: 1}, RecentAsk{Limit: 1, Timeout: 3 * time.Second, Candidates: 128, Lineage: 1024}},
		{RecentAsk{Limit: 10, Candidates: 3, Lineage: 2}, RecentAsk{Limit: 10, Timeout: 3 * time.Second, Candidates: 10, Lineage: 10}},
	} {
		got := c.ask.Bounded()
		if got.Limit != c.want.Limit || got.Timeout != c.want.Timeout || got.Candidates != c.want.Candidates || got.Lineage != c.want.Lineage {
			t.Errorf("%+v bounds to %+v, and it bounds to %+v", c.ask, got, c.want)
		}
		again := got.Bounded()
		if again.Limit != got.Limit || again.Timeout != got.Timeout || again.Candidates != got.Candidates || again.Lineage != got.Lineage {
			t.Errorf("bounding %+v again gives %+v", got, again)
		}
	}
}

// The workspace key of a conversation is its git repo root, else its working directory, each trimmed, and empty without either
// (upstream workspace_key)
func TestPickerRootWorkspace(t *testing.T) {
	for _, c := range []struct {
		root PickerRoot
		want string
	}{
		{PickerRoot{Directory: "/work/app/sub", GitRoot: "/work/app"}, "/work/app"},
		{PickerRoot{Directory: " /work/loose ", GitRoot: "   "}, "/work/loose"},
		{PickerRoot{Directory: `C:\work\app`}, `C:\work\app`},
		{PickerRoot{GitRoot: " /work/repo\n"}, "/work/repo"},
		{PickerRoot{Directory: "  ", GitRoot: "\t"}, ""},
		{PickerRoot{}, ""},
	} {
		if got := c.root.Workspace(); got != c.want {
			t.Errorf("%+v has the workspace key %q, and it has %q", c.root, got, c.want)
		}
	}
}

// A recent browse past its time is a transient failure a caller can retry, with no disk cause, and it answers deadline exceeded
func TestRecentTimeout(t *testing.T) {
	err := error(&RecentTimeout{Timeout: 3 * time.Second})
	if !errors.Is(err, fault.ErrTransient) || !errors.Is(err, fault.ErrPersistence) || errors.Is(err, fault.ErrContention) {
		t.Errorf("%v matches the wrong kinds", err)
	}
	if cause := fault.CauseOf(err); cause != fault.CauseUnknown {
		t.Errorf("the timeout has the cause %s", cause)
	}
	if code := connect.CodeOf(err); code != connect.CodeDeadlineExceeded {
		t.Errorf("the timeout answers %v", code)
	}
	if want := "Listing the recent sessions took longer than 3s, so it stopped. Try again, or narrow the list."; err.Error() != want {
		t.Errorf("the timeout says %q", err.Error())
	}
	if want := "Listing the recent sessions took longer than 0s, so it stopped. Try again, or narrow the list."; (&RecentTimeout{Timeout: -time.Second}).Error() != want {
		t.Errorf("a timeout with no time left says %q", (&RecentTimeout{Timeout: -time.Second}).Error())
	}
}
