package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pausev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1"
)

// sentOnce verifies that send with the request ID request-a takes effect, that the same request sent again after undo put back what it
// changed gets the first answer and takes no effect, and that send with the request ID request-b and with none takes effect again. took
// reports whether the change is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), took func() bool, undo func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if !took() {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if took() {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if !took() {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestStopsAnswerARepeatOnce verifies that Pause and Unpause sent again with the same request ID get the first answer and engage or lift
// no stop again, also after the stop was put back as it was, and that another request ID, and none, act again.
func TestStopsAnswerARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stops := pause.New(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	s := &service{config: cfg, pause: stops}
	ctx := context.Background()
	engage := func() {
		if _, _, _, err := stops.Engage(ctx, "", "you in your icebath client", "an incident"); err != nil {
			t.Fatal(err)
		}
	}
	lift := func() {
		if _, err := stops.Lift(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	held := func() bool { return len(stops.Stops()) > 0 }

	sentOnce(t, "Pause", func(id string) (*pausev1.PauseResponse, error) {
		return s.Pause(ctx, &pausev1.PauseRequest{Profile: "default", Everything: true, Reason: "an incident", RequestId: id})
	}, held, lift)

	engage()
	sentOnce(t, "Unpause", func(id string) (*pausev1.UnpauseResponse, error) {
		return s.Unpause(ctx, &pausev1.UnpauseRequest{Profile: "default", Everything: true, RequestId: id})
	}, func() bool { return !held() }, engage)
}
