package server

import (
	"os"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestSettingWritesAnswerARepeatOnce verifies that Rename and Unset sent again with the same request ID get the first answer and change
// nothing twice, also after what they changed was put back, and that the same request with another request ID, and with none, acts again.
func TestSettingWritesAnswerARepeatOnce(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers", Value: "{one: {command: run}}"})
	must(err)
	sentOnce(t, "Rename", func(id string) (*configv1.RenameResponse, error) {
		return s.Rename(ctx, &configv1.RenameRequest{Key: "net.servers.one", To: "two", RequestId: id})
	}, func() int {
		if config.Dig(cfg.Stored("net.servers"), "two") != nil {
			return 1
		}
		return 0
	}, func() {
		_, err := s.Rename(ctx, &configv1.RenameRequest{Key: "net.servers.two", To: "one"})
		must(err)
	})
	must(cfg.Set("net.tries", 5))
	sentOnce(t, "Unset", func(id string) (*configv1.UnsetResponse, error) {
		return s.Unset(ctx, &configv1.UnsetRequest{Key: "net.tries", RequestId: id})
	}, func() int {
		if cfg.Stored("net.tries") == nil {
			return 1
		}
		return 0
	}, func() { must(cfg.Set("net.tries", 5)) })
}

// TestFileWritesAnswerARepeatOnce verifies that Seed and Write of the profile .env file sent again with the same request ID get the
// first answer and change nothing twice, also after what they changed was put back, and that the same request with another request ID,
// and with none, acts again.
func TestFileWritesAnswerARepeatOnce(t *testing.T) {
	s, cfg, _ := keysFixture(t)
	ctx := t.Context()
	path := cfg.EnvPath()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sentOnce(t, "Seed", func(id string) (*configv1.SeedResponse, error) {
		return s.Seed(ctx, &configv1.SeedRequest{Path: path, RequestId: id})
	}, func() int {
		if fsx.Exists(path) {
			return 1
		}
		return 0
	}, func() { must(os.Remove(path)) })
	sentOnce(t, "Write", func(id string) (*configv1.WriteResponse, error) {
		return s.Write(ctx, &configv1.WriteRequest{Path: path, Text: "NET_PLAIN=hello\n", RequestId: id})
	}, func() int {
		if cfg.Dotenv()["NET_PLAIN"] == "hello" {
			return 1
		}
		return 0
	}, func() {
		_, err := cfg.RemoveEnv("NET_PLAIN")
		must(err)
	})
}
