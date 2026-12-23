package server

import (
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	nemorelayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
)

// TestARestartThatFailedRunsAgainUnderItsRequestID verifies that NemoRelayService.Restart keeps no answer for a request that failed: a
// restart refused while NeMo Relay is disabled leaves nothing under its request ID, so the same ID sent once NeMo Relay is enabled tries
// the restart, and a restart that failed there (the test's runtimes have no package manager to install the runtime with) is tried
// again by the same ID, and by another ID or none.
func TestARestartThatFailedRunsAgainUnderItsRequestID(t *testing.T) {
	relay, cfg, rt := relayed(t)
	var moved atomic.Int32
	defer rt.Listen(func(string) { moved.Add(1) })()
	restart := func(id string) error {
		t.Helper()
		_, err := relay.Restart(t.Context(), &nemorelayv1.RestartRequest{Profile: "default", RequestId: id})
		return err
	}
	if err := restart("restart-a"); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("Restart while NeMo Relay is disabled = %v, want FailedPrecondition saying it is disabled", err)
	}
	if moved.Load() != 0 {
		t.Fatalf("a refused Restart moved the runtime %d times, want it untouched", moved.Load())
	}
	if err := cfg.In("default").Set(nemorelayconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	tried := func(id, what string) {
		t.Helper()
		before := moved.Load()
		err := restart(id)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "package manager") {
			t.Fatalf("Restart %s = %v, want FailedPrecondition saying no package manager installs the runtime", what, err)
		}
		if moved.Load() == before {
			t.Fatalf("Restart %s did not try to start the runtime", what)
		}
	}
	tried("restart-a", "with the request ID of a refused one")
	tried("restart-a", "with the request ID of a failed one")
	tried("restart-b", "with another request ID")
	tried("", "with no request ID")
}
