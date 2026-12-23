package server

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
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

// TestStoreChangesAnswerARepeatOnce verifies, for every SecretService call that takes a request ID, that a request sent again with the
// same request ID gets the first answer and changes nothing twice, also after what it changed was put back, and that the same request
// with another request ID, and with none, acts again.
func TestStoreChangesAnswerARepeatOnce(t *testing.T) {
	s, cfg := keeping(t, "secrets:\n  keeper:\n    env:\n      API_KEY: keeper://vault/api\n")
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// mapped reports 1 while the keeper store maps variable, or 1 while it does not when absent is set.
	mapped := func(variable string, absent bool) func() int {
		return func() int {
			if slices.Contains(s.verbs.Variables(cfg, "keeper"), variable) != absent {
				return 1
			}
			return 0
		}
	}
	sentOnce(t, "Bind", func(id string) (*secretsv1.ChangeResponse, error) {
		return s.Bind(ctx, &secretsv1.BindRequest{Name: "keeper", Variable: "NEW_KEY", Reference: "keeper://vault/new", Add: true,
			RequestId: id})
	}, mapped("NEW_KEY", false), func() {
		_, err := s.Unbind(ctx, &secretsv1.UnbindRequest{Name: "keeper", Variable: "NEW_KEY"})
		must(err)
	})
	sentOnce(t, "Unbind", func(id string) (*secretsv1.ChangeResponse, error) {
		return s.Unbind(ctx, &secretsv1.UnbindRequest{Name: "keeper", Variable: "API_KEY", RequestId: id})
	}, mapped("API_KEY", true), func() {
		_, err := s.Bind(ctx, &secretsv1.BindRequest{Name: "keeper", Variable: "API_KEY", Reference: "keeper://vault/api"})
		must(err)
	})
	sentOnce(t, "Rename", func(id string) (*secretsv1.ChangeResponse, error) {
		return s.Rename(ctx, &secretsv1.RenameRequest{Name: "keeper", Variable: "API_KEY", To: "OPENAI_API_KEY", RequestId: id})
	}, mapped("OPENAI_API_KEY", false), func() {
		_, err := s.Rename(ctx, &secretsv1.RenameRequest{Name: "keeper", Variable: "OPENAI_API_KEY", To: "API_KEY"})
		must(err)
	})
	must(cfg.SaveEnv("KEEPER_TOKEN", "a-keeper-token"))
	sentOnce(t, "Forget", func(id string) (*secretsv1.ChangeResponse, error) {
		return s.Forget(ctx, &secretsv1.ForgetRequest{Name: "keeper", RequestId: id})
	}, func() int {
		if cfg.Dotenv()["KEEPER_TOKEN"] == "" {
			return 1
		}
		return 0
	}, func() { must(cfg.SaveEnv("KEEPER_TOKEN", "a-keeper-token")) })
}
