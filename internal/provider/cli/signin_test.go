package cli

import (
	"context"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

// signingIn is a ProviderService with one provider kind whose OAuth sign-in the server runs. It records each StartSignIn request, and
// when ask is set the flow asks a question, is replaced by a newer sign-in once that question is answered, and ends saying so.
type signingIn struct {
	providerv1connect.UnimplementedProviderServiceHandler
	ask      bool
	mu       sync.Mutex
	started  []*providerv1.StartSignInRequest
	answered chan struct{}
}

func (*signingIn) List(context.Context, *providerv1.ListRequest) (*providerv1.ListResponse, error) {
	return &providerv1.ListResponse{}, nil
}

func (*signingIn) Specs(context.Context, *providerv1.SpecsRequest) (*providerv1.SpecsResponse, error) {
	return &providerv1.SpecsResponse{Specs: []*providerv1.Spec{{Name: "acme", DisplayName: "Acme", Keyed: true, SignsIn: true}}}, nil
}

func (*signingIn) SignInMethods(context.Context, *providerv1.SignInMethodsRequest) (*providerv1.SignInMethodsResponse, error) {
	return &providerv1.SignInMethodsResponse{Methods: []*providerv1.SignInMethod{{Spec: "acme", Name: credentials.OAuth, Type: credentials.OAuth,
		Title: "Acme account"}}}, nil
}

func (s *signingIn) StartSignIn(_ context.Context, request *providerv1.StartSignInRequest, stream providerv1connect.ProviderServiceStartSignInServerStream) error {
	s.mu.Lock()
	s.started = append(s.started, request)
	s.mu.Unlock()
	if err := stream.Send(&providerv1.SignInStep{Id: "flow-1"}); err != nil {
		return err
	}
	if s.ask {
		if err := stream.Send(&providerv1.SignInStep{Id: "flow-1", Ask: "Region: ", Question: 1}); err != nil {
			return err
		}
		<-s.answered
		told := "A newer sign-in to this provider took the place of this one."
		return stream.Send(&providerv1.SignInStep{Id: "flow-1", Done: true, Failure: providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED, Error: told,
			Advice: []string{told}})
	}
	return stream.Send(&providerv1.SignInStep{Id: "flow-1", Done: true, Identity: "ann@acme.test", Account: &providerv1.Account{Name: "ann", Title: "Ann"},
		Provider: &providerv1.Provider{Name: "acme", Spec: "acme", DisplayName: "Acme"}})
}

// AnswerSignIn finds the flow already gone, as it is once a newer sign-in replaced it.
func (s *signingIn) AnswerSignIn(context.Context, *providerv1.AnswerSignInRequest) (*providerv1.AnswerSignInResponse, error) {
	close(s.answered)
	return nil, connect.NewError(connect.CodeNotFound, "Sign-in flow is no longer active.")
}

func (s *signingIn) client() *connect.Client {
	services := connect.NewServer()
	providerv1connect.RegisterProviderServiceHandler(services, s)
	return connect.NewClient(connectinprocess.New(services))
}

// TestAuthAddNoBrowserAsksForManualSteps verifies that --no-browser reaches the sign-in the server runs as a browser it cannot count
// on, so a flow with a manual variant gives its manual steps, while a plain auth add on the server's own computer does not.
func TestAuthAddNoBrowserAsksForManualSteps(t *testing.T) {
	for _, name := range []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID",
		"STACKBLITZ"} {
		t.Setenv(name, "")
	}
	service := &signingIn{}
	conn := service.client()
	for _, c := range []struct {
		args   []string
		remote bool
	}{
		{[]string{"add", "acme", "--type", "oauth"}, false},
		{[]string{"add", "acme", "--type", "oauth", "--no-browser"}, true},
	} {
		out, errs := run(authCommands(conn)[0], c.args...)
		if !strings.Contains(out, "Added Acme account Ann") {
			t.Fatalf("auth %q printed %q and %q, want the account added", c.args, out, errs)
		}
		service.mu.Lock()
		got := service.started[len(service.started)-1].GetRemote()
		service.mu.Unlock()
		if got != c.remote {
			t.Errorf("auth %q started the sign-in with remote=%v, want %v", c.args, got, c.remote)
		}
	}
}

// TestAuthAddReportsAFlowReplacedWhileAsking verifies that an answer finding its sign-in already over is followed by what the flow's
// last step says, rather than by the bare refusal of the answer.
func TestAuthAddReportsAFlowReplacedWhileAsking(t *testing.T) {
	service := &signingIn{ask: true, answered: make(chan struct{})}
	root := authCommands(service.client())[0]
	root.SetIn(strings.NewReader("eu\n"))
	_, errs := run(root, "add", "acme", "--type", "oauth")
	if !strings.Contains(errs, "A newer sign-in to this provider took the place of this one.") || strings.Contains(errs, "no longer active") {
		t.Fatalf("auth add printed %q, want the flow's own word that a newer sign-in replaced it", errs)
	}
}
