package terminal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Verify Carried gives the shell state a session's next command starts in: the first snapshot along its chain that exists, with the secret
// declarations kept in memory for the generation it names and not those of another, a delegated session its parent's until it has its
// own, nothing of another session's, a snapshot printed through a backend, and none before the first snapshot; and that a snapshot larger
// than the guard reads is an error rather than state read in part.
func TestCarriedReadsTheSessionsOwnSnapshot(t *testing.T) {
	ctx := context.Background()
	s, runner := scriptedShell(t)
	s.snapshot = filepath.Join(t.TempDir(), "icebath-snap-test.sh")
	if got, err := s.Carried(ctx, "session-a"); got != "" || err != nil {
		t.Fatalf("a shell with no snapshot yet carries %q (%v), want none", got, err)
	}
	s.ready, s.handoff = true, &secretHandoff{}
	put := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.Carried(ctx, "session-a"); got != "" || err != nil {
		t.Fatalf("a session with no snapshot along its chain carries %q (%v), want none", got, err)
	}
	mine := s.snapshotOf("session-a")
	state := "__icebath_sgen=g1\n" + `declare -x CDPATH="/skills/ops"` + "\n" + `declare -x MULTI="line one` + "\nline two\"\n" +
		"f () \n{ \n    export INSIDE=no\n}\n"
	put(mine, state)
	s.handoff.keep(mine, "g0", []declaration{{name: "STALE_DIR", decl: `declare -x STALE_DIR="/old"`}})
	s.handoff.keep(mine, "g1", []declaration{{name: "SECRET_DIR", decl: `declare -x SECRET_DIR="/locked"`}})
	want := state + "\n" + `declare -x SECRET_DIR="/locked"`
	if got, err := s.Carried(ctx, "session-a"); got != want || err != nil {
		t.Errorf("session-a carries %q (%v), want its snapshot and the secrets of its generation %q", got, err, want)
	}
	put(s.snapshot, `declare -x CDPATH="/elsewhere"`+"\n")
	if got, _ := s.Carried(ctx, "session-b"); got != `declare -x CDPATH="/elsewhere"`+"\n" {
		t.Errorf("another session carries %q, want the environment's own state and never session-a's", got)
	}
	s.Seed(ctx, "child", "session-a")
	if got, _ := s.Carried(ctx, "child"); got != want {
		t.Errorf("a delegated session without a snapshot of its own carries %q, want its parent's %q", got, want)
	}
	put(mine, strings.Repeat("x", snapshotRead+1))
	if got, err := s.Carried(ctx, "session-a"); err == nil {
		t.Errorf("a snapshot larger than the guard reads carries %d bytes without an error", len(got))
	}
	s.handoff = nil
	runner.output = "motd\n" + s.snapshotMarker() + "\n" + `declare -x THROUGH="/backend"` + "\n"
	if got, err := s.Carried(ctx, "session-a"); got != `declare -x THROUGH="/backend"`+"\n" || err != nil {
		t.Errorf("a snapshot printed through the backend carries %q (%v)", got, err)
	}
	runner.output = "motd\n"
	if got, err := s.Carried(ctx, "session-a"); got != "" || err != nil {
		t.Errorf("a backend with no snapshot along the chain carries %q (%v), want none", got, err)
	}
	runner.output = s.snapshotMarker() + "\n" + strings.Repeat("y", snapshotRead+1)
	if _, err := s.Carried(ctx, "session-a"); err == nil {
		t.Error("a backend snapshot larger than the guard reads carries state without an error")
	}
}
