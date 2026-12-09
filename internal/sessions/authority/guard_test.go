package authority

import (
	"errors"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// TestMemberRefused checks the refusal for a room member the member check refused: permission_denied with its own field and detail, a
// kind of fault.ErrProofRejected, the permission denied code on the wire, and matched by errors.Is only with that field.
func TestMemberRefused(t *testing.T) {
	refused := MemberRefused()
	if refused.Reason != fault.ReasonPermissionDenied || refused.Field != MemberField || refused.Detail != MemberDetail {
		t.Fatalf("MemberRefused() = %+v", refused)
	}
	var err error = refused
	if !errors.Is(err, MemberRefused()) || !errors.Is(err, fault.ErrProofRejected) || !errors.Is(err, fault.ErrRefusal) {
		t.Fatal("the refusal is not a permission_denied refusal of the member check")
	}
	if errors.Is(fault.Refuse(fault.ReasonPermissionDenied, "principal_id", ""), MemberRefused()) {
		t.Fatal("a permission_denied refusal of another check matches the member refusal")
	}
	if sent, ok := errors.AsType[*connect.Error](err); !ok || sent.Code() != connect.CodePermissionDenied {
		t.Fatalf("the refusal carries %v, want the permission denied code", sent)
	}
	if got, ok := fault.Refused(err); !ok || got != refused {
		t.Fatalf("fault.Refused found %v, %v; want the refusal itself", got, ok)
	}
	if GuardSubmit != "submit" || GuardExecute != "execute" {
		t.Fatalf("operations %q and %q, want submit and execute", GuardSubmit, GuardExecute)
	}
}
