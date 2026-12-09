package sessions

import (
	"errors"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// A topic row is kept under the profile name without surrounding space, and an empty name reads as the default profile
func TestTopicProfile(t *testing.T) {
	for name, want := range map[string]string{"": "default", "   ": "default", " work ": "work", "default": "default", "main": "main"} {
		if got := TopicProfile(name); got != want {
			t.Fatalf("TopicProfile(%q) = %q, want %q", name, got, want)
		}
	}
}

// A session held by another topic is a conflict that no storage failure explains, and it reaches a client as already exists with its
// sentence
func TestTopicLinkedIsAConflict(t *testing.T) {
	var err error = &TopicLinked{Session: "s1"}
	if !errors.Is(err, fault.ErrConflict) || errors.Is(err, fault.ErrRefusal) {
		t.Fatalf("errors.Is placed %v in the wrong kinds", err)
	}
	if cause := fault.CauseOf(err); cause != fault.CauseUnknown {
		t.Fatalf("the cause of a linked topic is %q", cause)
	}
	var wire *connect.Error
	if !errors.As(err, &wire) || wire.Code() != connect.CodeAlreadyExists || wire.Message() != err.Error() {
		t.Fatalf("the linked topic reaches a client as %v", wire)
	}
	var linked *TopicLinked
	if !errors.As(err, &linked) || linked.Session != "s1" {
		t.Fatalf("errors.As found %v", linked)
	}
}

// The members the store and the gateway share keep their wire names: the session member of a routing entry and the end reason of a
// repaired donor, which no reset reason equals
func TestRoutingNames(t *testing.T) {
	if RouteSessionField != "session_id" || ChatAdoptedKey != "_chat_adopted" {
		t.Fatalf("the routing names changed: %q, %q", RouteSessionField, ChatAdoptedKey)
	}
	if Boundary(EndSupersededByRepair) || EndSupersededByRepair == EndCompression {
		t.Fatalf("the repair end reason %q reads as a boundary", EndSupersededByRepair)
	}
	if ChatAdoptedKey == ModelLockKey || ChatAdoptedKey == ChosenRouteKey || ChatAdoptedKey == OverridesKey {
		t.Fatalf("the adopted chat marker %q shares a settings key", ChatAdoptedKey)
	}
}
