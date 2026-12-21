package app

import (
	"context"
	"errors"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// replacing is a ProviderService whose sign-in asks a question and, before anyone answers, ends because a newer sign-in took its place.
type replacing struct {
	providerv1connect.UnimplementedProviderServiceHandler
}

func (replacing) StartSignIn(_ context.Context, _ *providerv1.StartSignInRequest, stream providerv1connect.ProviderServiceStartSignInServerStream) error {
	for _, step := range []*providerv1.SignInStep{
		{Id: "flow-1"},
		{Id: "flow-1", Ask: "Region", Question: 1},
		{Id: "flow-1", Done: true, Failure: providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED,
			Error: "A newer sign-in to this provider took the place of this one."},
	} {
		if err := stream.Send(step); err != nil {
			return err
		}
	}
	return nil
}

// TestServedSignInEndsWhileAQuestionIsOpen verifies that a sign-in the server ends while its question waits for the user, as when a
// newer sign-in replaces it, ends here at once with what its last step says, rather than waiting for an answer nobody needs.
func TestServedSignInEndsWhileAQuestionIsOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	services := connect.NewServer()
	providerv1connect.RegisterProviderServiceHandler(services, replacing{})
	service := providerv1connect.NewProviderServiceClient(connect.NewClient(connectinprocess.New(services)))
	// The window never runs, so the question is never shown and never answered.
	kit := &tui.Kit{Env: &cards.Env{Ctx: ctx, Send: func(tea.Msg) {}}}
	s := &signing{kit: kit, service: service, method: &providerv1.SignInMethod{Spec: "acme", Name: credentials.OAuth},
		target: Target{Profile: "default", Provider: &providerv1.Provider{Name: "acme", Spec: "acme", DisplayName: "Acme"}}}
	_, err := s.runRPC(ctx, nil, false)
	ended, ok := errors.AsType[*served](err)
	if !ok || ended.step.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED {
		t.Fatalf("runRPC returned %v, want the replaced flow's last step", err)
	}
	if ctx.Err() != nil {
		t.Fatal("runRPC waited for the unanswered question until the test's deadline")
	}
	if got := failure(err, "Acme"); got != "A newer sign-in to this provider took the place of this one." {
		t.Fatalf("failure shown = %q", got)
	}
}
