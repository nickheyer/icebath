package server

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"

	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// TestTextThatIsNoDurationIsRefused verifies that a duration setting refuses text that is neither a duration nor a ${NAME} reference:
// Validate answers the sentence for typed text and for a value, Put refuses with the same sentence and saves nothing, and a reference
// is taken as written.
func TestTextThatIsNoDurationIsRefused(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	const refused = "Wait is not valid. Enter a duration in s, m, or h."
	for _, request := range []*configv1.ValidateRequest{
		{Key: "net.wait", Input: &configv1.ValidateRequest_Text{Text: "soon"}},
		{Key: "net.wait", Input: &configv1.ValidateRequest_Value{Value: "soon"}},
	} {
		answer, err := s.Validate(ctx, request)
		if err != nil {
			t.Fatalf("Validate(net.wait, soon) = %v", err)
		}
		if answer.GetProblem() != refused || answer.GetRefusal() != "" {
			t.Errorf("Validate(net.wait, soon) = %q %q, want %q", answer.GetProblem(), answer.GetRefusal(), refused)
		}
	}
	answer, err := s.Validate(ctx, &configv1.ValidateRequest{Key: "net.wait", Input: &configv1.ValidateRequest_Text{Text: "${NET_WAIT}"}})
	if err != nil || answer.GetProblem() != "" {
		t.Errorf("Validate(net.wait, ${NET_WAIT}) = %+v, %v, want the reference taken", answer, err)
	}
	_, err = s.Put(ctx, &configv1.PutRequest{Key: "net.wait", Value: "soon"})
	refusedWith(t, err, connect.CodeInvalidArgument, "", refused)
	if stored := cfg.Stored("net.wait"); stored != nil {
		t.Errorf("a refused duration was saved as %v", stored)
	}
}
