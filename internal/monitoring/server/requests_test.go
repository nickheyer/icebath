package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/monitoring/v1"
)

// TestTestAnswersARepeatOnce verifies that a test export sent again with the same request ID gets the first answer and sends nothing
// again, and that another request ID, and none, send again: each send that is tried is recorded as the signal's latest attempt.
func TestTestAnswersARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	// Nothing listens on port 1, so every send is tried and refused at once.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	svc := &service{config: cfg, monitoring: monitoring.New(cfg)}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	tried := func() time.Time {
		var latest time.Time
		for _, sent := range svc.monitoring.Sends() {
			if sent.Tried.After(latest) {
				latest = sent.Tried
			}
		}
		return latest
	}
	send := func(id string) (*monitoringv1.TestResponse, error) {
		return svc.Test(context.Background(), &monitoringv1.TestRequest{RequestId: id})
	}
	first, err := send("request-a")
	attempt := tried()
	if err != nil || attempt.IsZero() {
		t.Fatalf("Test = %v, %v, want a send tried", first, err)
	}
	if again, err := send("request-a"); err != nil || !proto.Equal(first, again) || !tried().Equal(attempt) {
		t.Errorf("Test sent again with its request ID = %v, %v, want the first answer and no send tried", again, err)
	}
	for _, id := range []string{"request-b", ""} {
		before := tried()
		if _, err := send(id); err != nil || !tried().After(before) {
			t.Errorf("Test with request ID %q = %v, want a send tried again", id, err)
		}
	}
}
