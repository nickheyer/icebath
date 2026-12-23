package server

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	securityv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1"
)

// TestRepairSentAgainRepairsOnce verifies that SecurityService.Repair sent again with the request ID of an earlier request answers as
// that request did without running the repair again, and repairs again under another request ID or none.
func TestRepairSentAgainRepairsOnce(t *testing.T) {
	cfg, audit, repaired := risky(t)
	svc := &service{config: cfg, security: audit}
	repair := func(id string) (*securityv1.RepairResponse, error) {
		return svc.Repair(context.Background(), &securityv1.RepairRequest{RequestId: id})
	}
	first, err := repair("request-a")
	if err != nil || repaired.Load() != 1 {
		t.Fatalf("the first repair = %v after %d runs, want it run once", err, repaired.Load())
	}
	again, err := repair("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the repair sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	if n := repaired.Load(); n != 1 {
		t.Fatalf("the repair sent again with its request ID ran it %d times in all, want once", n)
	}
	for i, id := range []string{"request-b", ""} {
		if _, err := repair(id); err != nil {
			t.Fatalf("the repair with request ID %q = %v, want it run", id, err)
		}
		if n, want := repaired.Load(), int32(i+2); n != want {
			t.Fatalf("the repair with request ID %q left %d runs, want %d", id, n, want)
		}
	}
}
