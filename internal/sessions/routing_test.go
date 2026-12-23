package sessions

import (
	"errors"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// TestTopicProfile verifies whitespace trimming and empty-to-default fallback for TopicProfile.
func TestTopicProfile(t *testing.T) {
	for name, want := range map[string]string{"": "default", "   ": "default", " work ": "work", "default": "default", "main": "main"} {
		if got := TopicProfile(name); got != want {
			t.Fatalf("TopicProfile(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestTopicLinkedIsAConflict verifies TopicLinked fault classification, cause, and Connect error mapping.
func TestTopicLinkedIsAConflict(t *testing.T) {
	var err error = &TopicLinked{Session: "s1"}
	if !errors.Is(err, fault.ErrConflict) || errors.Is(err, fault.ErrRefusal) {
		t.Fatalf("errors.Is placed %v in unexpected kinds", err)
	}
	if cause := fault.CauseOf(err); cause != fault.CauseUnknown {
		t.Fatalf("CauseOf = %q, want %q", cause, fault.CauseUnknown)
	}
	var wire *connect.Error
	if !errors.As(err, &wire) || wire.Code() != connect.CodeAlreadyExists || wire.Message() != err.Error() {
		t.Fatalf("Connect error = %v", wire)
	}
	var linked *TopicLinked
	if !errors.As(err, &linked) || linked.Session != "s1" {
		t.Fatalf("errors.As found %v", linked)
	}
}

// TestRoutingNames verifies routing wire constants and boundary non-collision.
func TestRoutingNames(t *testing.T) {
	if RouteSessionField != "session_id" || ChatAdoptedKey != "_chat_adopted" {
		t.Fatalf("routing constants changed: %q, %q", RouteSessionField, ChatAdoptedKey)
	}
	if Boundary(EndSupersededByRepair) || EndSupersededByRepair == EndCompression {
		t.Fatalf("EndSupersededByRepair %q treated as boundary", EndSupersededByRepair)
	}
	if ChatAdoptedKey == ModelLockKey || ChatAdoptedKey == ChosenRouteKey || ChatAdoptedKey == OverridesKey {
		t.Fatalf("ChatAdoptedKey %q collides with settings key", ChatAdoptedKey)
	}
}
