package server

import (
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

// TestAnAnswerToAReplacedSignInFindsItGone verifies what a client meets when a newer sign-in to the same provider replaces a sign-in
// while its question is open. The replaced sign-in's stream ends with a last step that says a newer sign-in replaced it, gives advice
// for the user and comes without an account, and then the stream closes. After that the server refuses an answer to its question and a
// pasted address with NotFound, a cancel that names its ID changes nothing, and the newer sign-in goes on to ask its own question until
// the test cancels it.
func TestAnAnswerToAReplacedSignInFindsItGone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Account", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				if _, ok := p.Ask("Region", false); !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{}, errors.New("This sign-in only asks its question.")
			}}}
	}
	client, _, _ := signInClient(t, ways)
	request := &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth}
	// asking reads stream up to its question and returns the sign-in's ID and the number of the question.
	asking := func(stream providerv1connect.ProviderServiceStartSignInClientStream, which string) (string, int32) {
		t.Helper()
		var id string
		for {
			step, err := stream.Receive()
			switch {
			case err != nil:
				t.Fatalf("the %s sign-in ended before its question: %v", which, err)
			case step.GetDone():
				t.Fatalf("the %s sign-in ended with %v before its question", which, step)
			}
			id = cmp.Or(id, step.GetId())
			if step.GetAsk() == "Region" {
				return id, step.GetQuestion()
			}
		}
	}

	first, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	replaced, question := asking(first, "first")
	second, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	var ended *providerv1.SignInStep
	for ended == nil {
		step, err := first.Receive()
		if err != nil {
			t.Fatalf("the replaced sign-in ended without a last step: %v", err)
		}
		if step.GetDone() {
			ended = step
		}
	}
	if ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED || !strings.Contains(ended.GetError(), "newer sign-in") ||
		len(ended.GetAdvice()) == 0 || ended.GetAccount() != nil || ended.GetProvider() != nil {
		t.Fatalf("the replaced sign-in ended with %v, want the step that says a newer sign-in replaced it, with advice and without an "+
			"account", ended)
	}
	// The stream closes once the replaced sign-in is gone from the server.
	if step, err := first.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("after its last step the replaced sign-in sent %v, %v, want the end of its stream", step, err)
	}

	for what, late := range map[string]*providerv1.AnswerSignInRequest{
		"an answer to its question": {Profile: "default", Id: replaced, Question: question, Text: "eu"},
		"a pasted address":          {Profile: "default", Id: replaced, Pasted: "http://127.0.0.1:1455/callback?code=late&state=late"},
	} {
		if _, err := client.AnswerSignIn(ctx, late); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("%s sent to the replaced sign-in = %v, want NotFound", what, err)
		}
	}
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: replaced}); err != nil {
		t.Errorf("CancelSignIn(%s) after the replacement = %v, want it to succeed and change nothing", replaced, err)
	}

	// Cancelling the replaced sign-in left the newer sign-in running, which asks its own question under its own ID.
	newer, _ := asking(second, "newer")
	if newer == "" || newer == replaced {
		t.Fatalf("the newer sign-in runs under the ID %q, want an ID other than %q", newer, replaced)
	}
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: newer}); err != nil {
		t.Fatal(err)
	}
	if cancelled := last(t, second); cancelled.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED ||
		cancelled.GetAccount() != nil {
		t.Errorf("the newer sign-in ended with %v after its cancel, want the step that says it was cancelled", cancelled)
	}
}
