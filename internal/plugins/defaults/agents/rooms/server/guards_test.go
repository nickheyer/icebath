package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
)

// TestAnsweringARoomMembersApprovalIsGuarded verifies that answering a room member's approval prompt needs CanApprove, as
// AgentService.Approve and Deny do.
func TestAnsweringARoomMembersApprovalIsGuarded(t *testing.T) {
	want := map[string]string{roomsv1connect.RoomsServiceApproveProcedure: server.CanApprove}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
