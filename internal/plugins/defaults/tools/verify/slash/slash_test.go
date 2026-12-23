package slash

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	verifyserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// TestVerifyRunsThroughVerifyService checks that /verify reads its words and options before it runs anything, answering a wrong call
// with its usage, and that a run goes through the verbs VerifyService runs, which refuse a caller that is not a client on the server's
// computer.
func TestVerifyRunsThroughVerifyService(t *testing.T) {
	c := commands{verbs: &verifyserver.Verbs{}}
	run := func(argument string) (string, error) {
		t.Helper()
		return c.run(t.Context(), &slash.Call{Argument: argument, Cwd: t.TempDir()})
	}
	for argument, want := range map[string]string{
		"one two build":        "Name one folder",
		"--port 99999":         "--port takes a port number",
		"--limit soon":         "--limit takes a number of seconds",
		"status one two three": "/verify status takes at most one folder",
	} {
		if said, err := run(argument); err != nil || !strings.Contains(said, "/verify usage:") || !strings.Contains(said, want) {
			t.Errorf("/verify %s = (%q, %v), want the usage and %q", argument, said, err, want)
		}
	}
	if said, err := run("build test --skip-start"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("/verify build test from a caller off the server's computer = (%q, %v), want PermissionDenied", said, err)
	}
	if said, err := run("help"); err != nil || !strings.Contains(said, "**/verify**") {
		t.Errorf("/verify help = (%q, %v), want the guide", said, err)
	}
}
