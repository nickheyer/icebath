package sessions

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestTurnStatus verifies turn status derivation from the last message's role, tool-call flag, and finish reason.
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
			t.Errorf("TurnStatus(%v, %v, %q) = %s, want %s", c.role, c.calls, c.finish, got, c.want)
		}
	}
}

// TestRecentBounds verifies defaults, minimums, ceilings, and idempotence for RecentAsk.Bounded.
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
			t.Errorf("%+v.Bounded() = %+v, want %+v", c.ask, got, c.want)
		}
		again := got.Bounded()
		if again.Limit != got.Limit || again.Timeout != got.Timeout || again.Candidates != got.Candidates || again.Lineage != got.Lineage {
			t.Errorf("second Bounded() on %+v = %+v", got, again)
		}
	}
}

// TestPickerRootWorkspace verifies workspace key extraction from trimmed git root or working directory.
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
			t.Errorf("%+v.Workspace() = %q, want %q", c.root, got, c.want)
		}
	}
}

// TestRecentTimeout verifies RecentTimeout fault classification, Connect error code, and message formatting.
func TestRecentTimeout(t *testing.T) {
	err := error(&RecentTimeout{Timeout: 3 * time.Second})
	if !errors.Is(err, fault.ErrTransient) || !errors.Is(err, fault.ErrPersistence) || errors.Is(err, fault.ErrContention) {
		t.Errorf("unexpected error classification for %v", err)
	}
	if cause := fault.CauseOf(err); cause != fault.CauseUnknown {
		t.Errorf("CauseOf = %s, want %s", cause, fault.CauseUnknown)
	}
	if code := connect.CodeOf(err); code != connect.CodeDeadlineExceeded {
		t.Errorf("CodeOf = %v, want %v", code, connect.CodeDeadlineExceeded)
	}
	if want := "Listing recent sessions took longer than 3s and was stopped. Try again or narrow the filter."; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if want := "Listing recent sessions took longer than 0s and was stopped. Try again or narrow the filter."; (&RecentTimeout{Timeout: -time.Second}).Error() != want {
		t.Errorf("negative timeout Error() = %q, want %q", (&RecentTimeout{Timeout: -time.Second}).Error(), want)
	}
}

// TestMomentSpelledUnits verifies spelled-out, day, and week durations count back from the given time and unknown units are refused.
func TestMomentSpelledUnits(t *testing.T) {
	now := time.Date(2026, time.July, 5, 12, 0, 0, 0, time.UTC)
	for raw, want := range map[string]time.Time{
		"2 weeks": now.Add(-14 * 24 * time.Hour),
		"1.5d":    now.Add(-36 * time.Hour),
		"3 Hours": now.Add(-3 * time.Hour),
	} {
		if got, ok := Moment(raw, now, time.UTC); !ok || !got.Equal(want) {
			t.Errorf("Moment(%q) = %v, %t, want %v, true", raw, got, ok, want)
		}
	}
	if got, ok := Moment("3 fortnights", now, time.UTC); ok {
		t.Errorf("Moment(3 fortnights) = %v, true, want false", got)
	}
}
