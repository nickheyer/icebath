package authority

import (
	"errors"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// TestMemberRefused verifies the permission_denied refusal properties and connect code for MemberRefused.
func TestMemberRefused(t *testing.T) {
	refused := MemberRefused()
	if refused.Reason != fault.ReasonPermissionDenied || refused.Field != MemberField || refused.Detail != MemberDetail {
		t.Fatalf("MemberRefused() = %+v", refused)
	}
	var err error = refused
	if !errors.Is(err, MemberRefused()) || !errors.Is(err, fault.ErrProofRejected) || !errors.Is(err, fault.ErrRefusal) {
		t.Fatal("refusal does not match MemberRefused, ErrProofRejected, or ErrRefusal")
	}
	if errors.Is(fault.Refuse(fault.ReasonPermissionDenied, "principal_id", ""), MemberRefused()) {
		t.Fatal("permission_denied for another field should not match MemberRefused")
	}
	if sent, ok := errors.AsType[*connect.Error](err); !ok || sent.Code() != connect.CodePermissionDenied {
		t.Fatalf("connect error = %v, want CodePermissionDenied", sent)
	}
	if got, ok := fault.Refused(err); !ok || got != refused {
		t.Fatalf("fault.Refused = %v, %v; want %v, true", got, ok, refused)
	}
	if GuardSubmit != "submit" || GuardExecute != "execute" {
		t.Fatalf("GuardSubmit=%q GuardExecute=%q, want submit and execute", GuardSubmit, GuardExecute)
	}
}
