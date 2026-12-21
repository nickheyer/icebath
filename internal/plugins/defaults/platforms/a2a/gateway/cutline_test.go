package gateway

import (
	"os"
	"path/filepath"
	"testing"
)

// Verify a request accepted after a process died partway through writing the transcript line before it is still recognized when the
// peer sends it again: the cut line is closed off, so the acceptance is read on its own instead of being lost with the cut line, which
// would have the agent run the resent request a second time.
func TestAnAcceptanceAfterACutLineIsRecognized(t *testing.T) {
	r := records{folder: t.TempDir()}
	path := r.path("talk-1")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"context_id":"talk-1","role":"user","te`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.keep("talk-1", "user", "Summarize the report.", "task-1", "input-1", "")
	r.keep("talk-1", "agent", "The report says it rained.", "task-1", "", completed)
	accepted, state, reply := r.admitted("talk-1", "input-1")
	if !accepted || state != completed || reply != "The report says it rained." {
		t.Errorf("a request accepted after a cut line reads as accepted %v, state %q, reply %q, want it accepted and answered", accepted,
			state, reply)
	}
}
