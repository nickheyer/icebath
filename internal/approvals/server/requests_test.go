package server

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	approvalsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1"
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

// TestAllowlistChangesAnswerARepeatOnce verifies that Allow, Disallow and Change sent again with the same request ID get the first
// answer and change the allowlist once, also after what they changed was put back, and that the same request with another request ID,
// and with none, changes it again.
func TestAllowlistChangesAnswerARepeatOnce(t *testing.T) {
	s, _, _ := serving(t, "approvals:\n  allowlist:\n    - git status\n")
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// listed reports 1 while the allowlist holds entry, or 1 while it does not when absent is set.
	listed := func(entry string, absent bool) func() int {
		return func() int {
			t.Helper()
			answer, err := s.List(ctx, &approvalsv1.ListRequest{})
			must(err)
			if slices.Contains(answer.GetAllowed(), entry) != absent {
				return 1
			}
			return 0
		}
	}
	sentOnce(t, "Allow", func(id string) (*approvalsv1.AllowResponse, error) {
		return s.Allow(ctx, &approvalsv1.AllowRequest{Patterns: []string{"cargo build"}, RequestId: id})
	}, listed("cargo build", false), func() {
		_, err := s.Disallow(ctx, &approvalsv1.DisallowRequest{Patterns: []string{"cargo build"}})
		must(err)
	})
	sentOnce(t, "Disallow", func(id string) (*approvalsv1.DisallowResponse, error) {
		return s.Disallow(ctx, &approvalsv1.DisallowRequest{Patterns: []string{"git status"}, RequestId: id})
	}, listed("git status", true), func() {
		_, err := s.Allow(ctx, &approvalsv1.AllowRequest{Patterns: []string{"git status"}})
		must(err)
	})
	sentOnce(t, "Change", func(id string) (*approvalsv1.ChangeResponse, error) {
		return s.Change(ctx, &approvalsv1.ChangeRequest{Old: "git status", New: "git diff", RequestId: id})
	}, listed("git diff", false), func() {
		_, err := s.Change(ctx, &approvalsv1.ChangeRequest{Old: "git diff", New: "git status"})
		must(err)
	})
}
