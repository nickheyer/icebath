package server

import (
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

// flows is a credential source that resolves nothing and carries sign-in flows.
type flows func() []credentials.SignIn

func (flows) Credential(credentials.Account) (credentials.Credential, bool) {
	return credentials.Credential{}, false
}

func (f flows) SignIns() []credentials.SignIn { return f() }

// savedKey returns the key the server saved for the account the last step of a sign-in names.
func savedKey(t *testing.T, s *service, cfg *config.Config, last *providerv1.SignInStep) string {
	t.Helper()
	instance, ok := s.providers.Instance(cfg.In("default"), last.GetProvider().GetName())
	if !ok || last.GetAccount().GetName() == "" {
		t.Fatalf("last step names no saved provider and account: %v", last)
	}
	return instance.AccountFields(last.GetAccount().GetName()).GetString(providerconfig.APIKeyField)
}

// listing serves a model list on loopback and returns the base URL for a provider there. The server checks the key a sign-in returned
// against the provider's model list before it saves the account, so a sign-in that is to be saved needs a provider that answers.
func listing(t *testing.T) string {
	t.Helper()
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"a1","object":"model"}]}`)
	}))
	t.Cleanup(served.Close)
	return served.URL + "/v1"
}

// signInClient mounts a ProviderService with optional sign-in flows on an in-process Connect server.
func signInClient(t *testing.T, ways func() []credentials.SignIn) (providerv1connect.ProviderServiceClient, *service, *config.Config) {
	t.Helper()
	s, cfg, _ := serving(t)
	if ways != nil {
		s.credentials.Register(flows(ways))
	}
	services := connect.NewServer()
	s.Mount(services)
	return providerv1connect.NewProviderServiceClient(connect.NewClient(connectinprocess.New(services))), s, cfg
}

func TestSignInMethodsNilSafeAndFiltering(t *testing.T) {
	ctx := context.Background()
	// A server whose credential sources carry no sign-in flow lists only the key ways of the kind that takes keys, and refuses an OAuth
	// StartSignIn with NotFound.
	client, _, _ := signInClient(t, nil)
	listed, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, method := range listed.GetMethods() {
		names = append(names, method.GetSpec()+"/"+method.GetName())
	}
	if !slices.Equal(names, []string{"acme/" + credentials.APIKey, "acme/" + credentials.KeyEnv}) {
		t.Fatalf("a server with no sign-in flows listed %v, want the two key ways of acme", names)
	}
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth})
	if err == nil {
		_, err = stream.Receive()
		stream.Close()
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("StartSignIn on a server with no sign-in flows err = %v, want NotFound", err)
	}

	// Registered sign-ins filter by spec, list a kind reached through another kind's flow, and list an outside sign-in with its
	// instructions, which StartSignIn refuses with them.
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{
			{Spec: "acme", Title: "Acme Account", About: "Sign in via browser", Type: credentials.OAuth,
				For: map[string]map[string]string{"acme-cn": {"region": "cn"}},
				Run: func(*credentials.Prompter) (credentials.Signed, error) { return credentials.Signed{}, nil }},
			{Spec: "acme", Title: "Acme Token", Type: "setup-token",
				Run: func(*credentials.Prompter) (credentials.Signed, error) { return credentials.Signed{}, nil }},
			{Spec: "acme", Title: "External Only", Type: "external", Elsewhere: "Run CLI"},
		}
	}
	client, _, _ = signInClient(t, ways)
	all, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	// The four registered ways, then the two key ways of acme, and the way only instructions stand for comes last.
	if len(all.GetMethods()) != 6 {
		t.Fatalf("SignInMethods(all) = %v, want 6 methods", all.GetMethods())
	}
	outside := all.GetMethods()[5]
	if outside.GetName() != "external" || outside.GetElsewhere() != "Run CLI" || !outside.GetOutside() {
		t.Fatalf("outside method = %v, want external with its instructions, last", outside)
	}
	if keyed := all.GetMethods()[3]; keyed.GetName() != credentials.APIKey || keyed.GetKind() != providerv1.SignInKind_SIGN_IN_KIND_API_KEY {
		t.Fatalf("method after the sign-ins = %v, want the API key way", keyed)
	}
	refused, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: "external"})
	if err == nil {
		_, err = refused.Receive()
		refused.Close()
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("StartSignIn of an outside method err = %v, want FailedPrecondition", err)
	}
	filtered, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default", Spec: "acme-cn"})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.GetMethods()) != 1 || filtered.GetMethods()[0].GetSpec() != "acme-cn" || filtered.GetMethods()[0].GetName() != credentials.OAuth ||
		filtered.GetMethods()[0].GetThrough() != "acme" {
		t.Fatalf("SignInMethods(acme-cn) = %v", filtered.GetMethods())
	}
}

func TestSignInFlowLifecycleAndProfileEnv(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Account",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				envVal := p.Env("ICEBATH_TEST_SIGNIN_ENV")
				p.Say("Starting sign-in.")
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape("http://127.0.0.1:1455/callback"), "ABCD-1234")
				code, ok := p.Ask("Verification code", true)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				region, ok := p.Ask("Region", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{
					Identity: "alice@acme.test",
					Fields:   map[string]any{"api_key": "sk-" + code + "-" + region + "-" + envVal},
				}, nil
			},
		}}
	}
	client, s, cfg := signInClient(t, ways)
	if err := cfg.SaveEnv("ICEBATH_TEST_SIGNIN_ENV", "from-profile-env"); err != nil {
		t.Fatal(err)
	}
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{
		Profile:  "default",
		Spec:     "acme",
		Method:   credentials.OAuth,
		Remote:   true,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var flowID, link, code, redirect string
	var said []string
	var final *providerv1.SignInStep
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		if step.GetId() != "" {
			flowID = step.GetId()
		}
		said = append(said, step.GetSay()...)
		if step.GetLink() != "" {
			link = step.GetLink()
		}
		if step.GetCode() != "" {
			code = step.GetCode()
		}
		if step.GetRedirect() != "" {
			redirect = step.GetRedirect()
		}
		switch step.GetQuestion() {
		case 1:
			if step.GetAsk() != "Verification code" || !step.GetSecret() {
				t.Fatalf("prompt 1 = (%q, secret=%v)", step.GetAsk(), step.GetSecret())
			}
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile:  "default",
				Id:       flowID,
				Text:     "typed-secret",
				Question: step.GetQuestion(),
			}); err != nil {
				t.Fatalf("AnswerSignIn(1) error: %v", err)
			}
		case 2:
			if step.GetAsk() != "Region" || step.GetSecret() {
				t.Fatalf("prompt 2 = (%q, secret=%v)", step.GetAsk(), step.GetSecret())
			}
			// Stale answer for question 1 must be ignored without corrupting prompt 2.
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile:  "default",
				Id:       flowID,
				Text:     "stale-value",
				Question: 1,
			}); err != nil {
				t.Fatalf("stale AnswerSignIn error: %v", err)
			}
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile:  "default",
				Id:       flowID,
				Text:     "us-west",
				Question: step.GetQuestion(),
			}); err != nil {
				t.Fatalf("AnswerSignIn(2) error: %v", err)
			}
		}
		if step.GetDone() {
			final = step
		}
	}
	if flowID == "" {
		t.Fatal("expected non-empty flow ID")
	}
	if !slices.Contains(said, "Starting sign-in.") {
		t.Fatalf("said = %v, missing Starting sign-in.", said)
	}
	if link == "" || code != "ABCD-1234" || redirect != "http://127.0.0.1:1455/callback" {
		t.Fatalf("link=%q code=%q redirect=%q", link, code, redirect)
	}
	if final == nil || final.GetError() != "" || final.GetIdentity() != "alice@acme.test" {
		t.Fatalf("final step = %v", final)
	}
	// The server added the provider and saved the account, and the last step names both and carries no credential.
	// The account is titled with the identity the flow returned. Its own identity field comes from the saved credential, which this
	// test's credential source does not read.
	if !final.GetAdded() || final.GetAgain() || final.GetProvider().GetSpec() != "acme" || final.GetAccount().GetName() == "" ||
		final.GetAccount().GetTitle() != "alice@acme.test" {
		t.Fatalf("final step = %v, want a new acme provider with the signed-in account", final)
	}
	if got := savedKey(t, s, cfg, final); got != "sk-typed-secret-us-west-from-profile-env" {
		t.Fatalf("saved key = %q, want the one the flow returned", got)
	}
	if strings.Contains(final.String(), "typed-secret") {
		t.Fatalf("final step carries the credential: %v", final)
	}
}

func TestSignInCancelEndsStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Account",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				if _, ok := p.Ask("Waiting for cancel", false); !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{}, nil
			},
		}}
	}
	client, _, _ := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var flowID string
	var final *providerv1.SignInStep
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		if step.GetId() != "" {
			flowID = step.GetId()
		}
		if step.GetAsk() != "" {
			if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: flowID}); err != nil {
				t.Fatalf("CancelSignIn error: %v", err)
			}
		}
		if step.GetDone() {
			final = step
		}
	}
	if final == nil || final.GetError() != credentials.ErrCancelled.Error() || final.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED ||
		len(final.GetAdvice()) == 0 || final.GetAccount() != nil {
		t.Fatalf("final step after cancel = %v, want cancelled error", final)
	}
	if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flowID, Text: "late"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("AnswerSignIn after cancel err = %v, want NotFound", err)
	}
}

func TestSignInRemotePastedLoopbackCallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Browser",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				cb, err := p.Listen("127.0.0.1", 0, "/auth/callback", "Acme", "acme_busy")
				if err != nil {
					return credentials.Signed{}, err
				}
				defer cb.Close()
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(cb.Redirect)+"&state=state-xyz", "")
				code, err := cb.Wait(p.Ctx, 10*time.Second, "state-xyz", "acme")
				if err != nil {
					return credentials.Signed{}, err
				}
				return credentials.Signed{
					Identity: "remote@acme.test",
					Fields:   map[string]any{"api_key": code},
				}, nil
			},
		}}
	}
	client, s, cfg := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{
		Profile:  "default",
		Spec:     "acme",
		Method:   credentials.OAuth,
		Remote:   true,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var flowID string
	var final *providerv1.SignInStep
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		if step.GetId() != "" {
			flowID = step.GetId()
		}
		if redirect := step.GetRedirect(); redirect != "" {
			// Invalid pasted URL returns InvalidArgument without ending the flow.
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile: "default",
				Id:      flowID,
				Pasted:  "http://localhost/callback",
			}); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("AnswerSignIn(bad pasted) err = %v, want InvalidArgument", err)
			}
			// Valid pasted redirect URL delivers the code to the active server callback listener.
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile: "default",
				Id:      flowID,
				Pasted:  redirect + "?code=auth-code-99&state=state-xyz",
			}); err != nil {
				t.Fatalf("AnswerSignIn(valid pasted) error: %v", err)
			}
		}
		if step.GetDone() {
			final = step
		}
	}
	if final == nil || final.GetError() != "" || final.GetIdentity() != "remote@acme.test" {
		t.Fatalf("final step = %v", final)
	}
	if got := savedKey(t, s, cfg, final); got != "auth-code-99" {
		t.Fatalf("saved key = %q, want auth-code-99", got)
	}
}

// TestAPastedAddressAtEachMomentOfASignIn verifies what an address pasted into a sign-in does at each moment of it: while the flow asks a
// question it is the answer, before the flow listens for the browser it is refused as awaited by nothing, while the flow waits for the
// browser it reaches the flow's listener, once the browser came back it is refused as not needed without sending the user to start
// over, and once the flow ended it is refused as gone.
func TestAPastedAddressAtEachMomentOfASignIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	gate := make(chan struct{})
	answered, waited := make(chan string, 1), make(chan string, 1)
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Browser",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				text, ok := p.Ask("Workspace", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				answered <- text
				select {
				case <-gate:
				case <-p.Ctx.Done():
					return credentials.Signed{}, credentials.ErrCancelled
				}
				back, err := p.Listen("127.0.0.1", 0, "/callback", "Acme", "acme_busy")
				if err != nil {
					return credentials.Signed{}, err
				}
				defer back.Close()
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(back.Redirect)+"&state=s1", "")
				code, err := back.Wait(p.Ctx, time.Minute, "s1", "acme")
				if err != nil {
					return credentials.Signed{}, err
				}
				waited <- code
				select {
				case <-gate:
				case <-p.Ctx.Done():
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{Identity: "dana@acme.test", Fields: map[string]any{"api_key": code}}, nil
			},
		}}
	}
	client, s, cfg := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Remote: true, Settings: map[string]string{providerconfig.BaseURL: listing(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	paste := func(id, pasted string) error {
		_, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id, Pasted: pasted})
		return err
	}
	next := func(want func(*providerv1.SignInStep) bool) *providerv1.SignInStep {
		t.Helper()
		for {
			step, err := stream.Receive()
			if err != nil {
				t.Fatalf("stream.Receive() error: %v", err)
			}
			if want(step) {
				return step
			}
		}
	}
	asked := next(func(step *providerv1.SignInStep) bool { return step.GetAsk() != "" })
	id := asked.GetId()
	// While the flow asks a question, the pasted address is its answer.
	const typed = "http://127.0.0.1:1/elsewhere?code=typed&state=q"
	if err := paste(id, typed); err != nil {
		t.Fatalf("a paste while the flow asks a question was refused: %v", err)
	}
	if got := <-answered; got != typed {
		t.Fatalf("the question was answered with %q, want the pasted address", got)
	}
	// Before the flow listens for the browser or shows a link, nothing awaits a pasted address.
	if err := paste(id, "http://127.0.0.1:1/callback?code=early&state=s1"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a paste before the flow listens = %v, want FailedPrecondition", err)
	}
	gate <- struct{}{}
	linked := next(func(step *providerv1.SignInStep) bool { return step.GetRedirect() != "" })
	// While the flow waits for the browser, the pasted address reaches its listener.
	if err := paste(id, linked.GetRedirect()+"?code=pasted-code-1&state=s1"); err != nil {
		t.Fatalf("a paste while the flow waits for the browser was refused: %v", err)
	}
	if code := <-waited; code != "pasted-code-1" {
		t.Fatalf("the flow's listener took code %q, want the pasted one", code)
	}
	// Once the browser came back, the flow goes on with that answer, and a paste is not needed.
	err = paste(id, linked.GetRedirect()+"?code=c2&state=s1")
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a paste after the browser came back = %v, want InvalidArgument", err)
	}
	if said := err.Error(); !strings.Contains(said, "already has") || strings.Contains(said, "again") {
		t.Fatalf("a paste after the browser came back was told %q, want it told the flow has its answer and not to start over", said)
	}
	gate <- struct{}{}
	final := next(func(step *providerv1.SignInStep) bool { return step.GetDone() })
	if final.GetAccount() == nil {
		t.Fatalf("final step = %v, want a saved account", final)
	}
	if got := savedKey(t, s, cfg, final); got != "pasted-code-1" {
		t.Fatalf("saved key = %q, want the pasted code", got)
	}
	// Once the flow ended, it is gone.
	if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("after the last step the stream gave %v, want its end", err)
	}
	if err := paste(id, linked.GetRedirect()+"?code=c3&state=s1"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a paste after the flow ended = %v, want NotFound", err)
	}
}

// TestAPastedAddressAnswersAQuestionAskedWhileTheFlowListens verifies the order an extension's sign-in may take, asking a question while
// the listener it opened is still open for the browser: a pasted address is the answer to the question, and the listener takes nothing
// of it, so the browser, or an address pasted once the question was answered, still answers the listener.
func TestAPastedAddressAnswersAQuestionAskedWhileTheFlowListens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	answered, later := make(chan string, 1), make(chan error, 1)
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Browser",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				back, err := p.Listen("127.0.0.1", 0, "/callback", "Acme", "acme_busy")
				if err != nil {
					return credentials.Signed{}, err
				}
				defer back.Close()
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(back.Redirect)+"&state=s1", "")
				text, ok := p.Ask("Workspace", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				answered <- text
				// The listener took nothing of the paste that answered the question, so it takes the next address.
				later <- back.Deliver(back.Redirect + "?code=browser&state=s1")
				code, err := back.Wait(p.Ctx, time.Minute, "s1", "acme")
				if err != nil {
					return credentials.Signed{}, err
				}
				return credentials.Signed{Identity: "dana@acme.test", Fields: map[string]any{"api_key": code}}, nil
			},
		}}
	}
	client, s, cfg := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Remote: true, Settings: map[string]string{providerconfig.BaseURL: listing(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var asked *providerv1.SignInStep
	for asked == nil {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		if step.GetAsk() != "" {
			asked = step
		}
	}
	pasted := "http://127.0.0.1:1/callback?code=pasted&state=s1"
	if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: asked.GetId(), Pasted: pasted}); err != nil {
		t.Fatalf("a paste while the flow asks a question and listens was refused: %v", err)
	}
	select {
	case got := <-answered:
		if got != pasted {
			t.Fatalf("the question was answered with %q, want the pasted address", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the paste never answered the question the flow asked while it listened")
	}
	if err := <-later; err != nil {
		t.Fatalf("the listener refused the address after the paste answered the question: %v, want it still waiting", err)
	}
	for {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		if step.GetDone() {
			if got := savedKey(t, s, cfg, step); got != "browser" {
				t.Fatalf("saved key = %q, want the code the listener took after the question", got)
			}
			return
		}
	}
}

// TestAPastedAddressFollowsTheFlowToItsNextListener verifies that a flow that opens a second listener after its first took its answer,
// as an extension's sign-in can, has a paste refused as answered between the two, and has a paste reach the second listener from the
// moment it opened, never the first.
func TestAPastedAddressFollowsTheFlowToItsNextListener(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	gate := make(chan struct{})
	waited := make(chan string, 2)
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Browser",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				for i, state := range []string{"s1", "s2"} {
					if i > 0 {
						select {
						case <-gate:
						case <-p.Ctx.Done():
							return credentials.Signed{}, credentials.ErrCancelled
						}
					}
					back, err := p.Listen("127.0.0.1", 0, "/callback", "Acme", "acme_busy")
					if err != nil {
						return credentials.Signed{}, err
					}
					p.Show("https://auth.acme.test/authorize?step="+state+"&redirect_uri="+url.QueryEscape(back.Redirect)+"&state="+state, "")
					code, err := back.Wait(p.Ctx, time.Minute, state, "acme")
					back.Close()
					if err != nil {
						return credentials.Signed{}, err
					}
					waited <- code
				}
				<-p.Ctx.Done()
				return credentials.Signed{}, credentials.ErrCancelled
			},
		}}
	}
	client, _, _ := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	paste := func(id, pasted string) error {
		_, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id, Pasted: pasted})
		return err
	}
	linked := func() *providerv1.SignInStep {
		t.Helper()
		for {
			step, err := stream.Receive()
			if err != nil {
				t.Fatalf("stream.Receive() error: %v", err)
			}
			if step.GetRedirect() != "" {
				return step
			}
		}
	}
	first := linked()
	if err := paste(first.GetId(), first.GetRedirect()+"?code=one&state=s1"); err != nil {
		t.Fatalf("a paste while the flow waits at its first listener was refused: %v", err)
	}
	if code := <-waited; code != "one" {
		t.Fatalf("the first listener took %q, want the pasted code", code)
	}
	// The first listener took its answer, and the second is not open yet.
	err = paste(first.GetId(), first.GetRedirect()+"?code=between&state=s1")
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a paste between the two listeners = %v, want InvalidArgument saying the flow has its answer", err)
	}
	gate <- struct{}{}
	second := linked()
	if second.GetRedirect() == first.GetRedirect() {
		t.Fatalf("the second listener reported the first one's address %q", second.GetRedirect())
	}
	if err := paste(second.GetId(), second.GetRedirect()+"?code=two&state=s2"); err != nil {
		t.Fatalf("a paste while the flow waits at its second listener was refused: %v", err)
	}
	if code := <-waited; code != "two" {
		t.Fatalf("the second listener took %q, want the pasted code", code)
	}
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: first.GetId()}); err != nil {
		t.Fatal(err)
	}
}

// TestPastedAddressReachesOnlyTheFlowsListener verifies that a pasted address goes to the listener its sign-in opened, at once, even
// when another program listens at the same port on the IPv6 loopback, which the name localhost in the address resolves to first. That
// program receives nothing, so it never sees the pasted code, and a listener that closed takes nothing either.
func TestPastedAddressReachesOnlyTheFlowsListener(t *testing.T) {
	callback, err := credentials.Listen("127.0.0.1", 0, "/callback", "Acme", "acme_busy")
	if err != nil {
		t.Fatal(err)
	}
	defer callback.Close()
	at, err := url.Parse(callback.Redirect)
	if err != nil || at.Hostname() != "localhost" {
		t.Fatalf("callback address = %q, want one naming localhost", callback.Redirect)
	}
	reached := make(chan struct{}, 1)
	if squat, err := net.Listen("tcp6", "[::1]:"+at.Port()); err == nil {
		defer squat.Close()
		go func() {
			for {
				conn, err := squat.Accept()
				if err != nil {
					return
				}
				// It takes the connection and never answers, as a program that is not a sign-in listener would.
				select {
				case reached <- struct{}{}:
				default:
				}
				defer conn.Close()
			}
		}()
	} else {
		t.Logf("the IPv6 loopback is unavailable here (%v), so only delivery to the flow's listener is checked", err)
	}
	// The flow is told of the listener it opened, and shows the link back to it.
	f := &signInFlow{}
	f.opened(callback)
	if redirect := f.linked("https://auth.acme.test/authorize?redirect_uri=" + url.QueryEscape(callback.Redirect)); redirect != callback.Redirect ||
		f.back != callback {
		t.Fatalf("showing the link found redirect %q and listener %p, want %q and %p", redirect, f.back, callback.Redirect, callback)
	}
	began := time.Now()
	if err := deliverLoopback(f.back, callback.Redirect+"?code=c9&state=s9"); err != nil {
		t.Fatalf("deliverLoopback: %v", err)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("handing over the pasted address took %v", took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code, err := callback.Wait(ctx, 5*time.Second, "s9", "acme"); err != nil || code != "c9" {
		t.Fatalf("the flow's listener got code %q (%v), want c9", code, err)
	}
	select {
	case <-reached:
		t.Fatal("the program on the IPv6 loopback received the pasted address")
	default:
	}
	if err := deliverLoopback(f.back, callback.Redirect+"?code=c10&state=s9"); err == nil {
		t.Fatal("a pasted address was taken after the flow's listener closed")
	}
	// A flow that opened no listener is still under way (one that ended is not found at all), so the refusal does not send the user
	// to start over.
	if err := deliverLoopback(nil, callback.Redirect+"?code=c11&state=s9"); err == nil {
		t.Fatal("a pasted address was taken by a flow that opened no listener")
	} else if said := err.Error(); strings.Contains(said, "ended") || strings.Contains(said, "again") {
		t.Fatalf("the refusal for a flow that opened no listener says %q, which sends the user to start over", said)
	}
}

// TestPastedAddressNeverReachesAnotherListener verifies that an address pasted into a sign-in goes to the callback listener that flow
// opened and to no other: once the flow's listener closed, another listener that took the same port, such as the one of another
// sign-in, receives nothing, and the paste is refused.
func TestPastedAddressNeverReachesAnotherListener(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	closed := make(chan string, 1)
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Browser",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				cb, err := p.Listen("127.0.0.1", 0, "/auth/callback", "Acme", "acme_busy")
				if err != nil {
					return credentials.Signed{}, err
				}
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(cb.Redirect)+"&state=mine", "")
				// The browser came back, so the listener closed, and the flow goes on with the rest of its work.
				cb.Close()
				closed <- cb.Redirect
				<-p.Ctx.Done()
				return credentials.Signed{}, credentials.ErrCancelled
			},
		}}
	}
	client, _, _ := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var flowID, redirect string
	for redirect == "" {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		flowID, redirect = cmp.Or(step.GetId(), flowID), step.GetRedirect()
	}
	mine := <-closed
	at, err := url.Parse(mine)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(at.Port())
	if err != nil {
		t.Fatal(err)
	}
	other, err := credentials.Listen("127.0.0.1", port, "/auth/callback", "Other", "other_busy")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flowID,
		Pasted: redirect + "?code=pasted-code&state=mine"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AnswerSignIn after the flow's listener closed err = %v, want InvalidArgument", err)
	}
	waited, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if code, err := other.Wait(waited, time.Second, "mine", "other"); err == nil {
		t.Fatalf("another listener at the flow's port received the pasted code %q", code)
	}
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: flowID}); err != nil {
		t.Fatal(err)
	}
}

// TestPastedAddressSkipsAListenerTheFlowDidNotOpen verifies that a flow whose link sends the browser to a loopback address it does not
// listen at itself, as a sign-in that has the address pasted into its own question does, never takes the listener another sign-in
// already waits at there: a paste that reaches the flow while it asks nothing is refused, and the other listener receives nothing.
func TestPastedAddressSkipsAListenerTheFlowDidNotOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	other, err := credentials.Listen("127.0.0.1", 0, "/oauth2callback", "Other", "other_busy")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Manual",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(other.Redirect)+"&state=mine", "")
				<-p.Ctx.Done()
				return credentials.Signed{}, credentials.ErrCancelled
			},
		}}
	}
	client, _, _ := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var flowID, redirect string
	for redirect == "" {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		flowID, redirect = cmp.Or(step.GetId(), flowID), step.GetRedirect()
	}
	if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flowID,
		Pasted: redirect + "?code=pasted-code&state=mine"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AnswerSignIn to a flow with no listener of its own err = %v, want InvalidArgument", err)
	}
	// An address that carries neither a code nor an error is refused as malformed, whether or not the flow listens.
	_, err = client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flowID, Pasted: redirect + "?state=mine"})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "does not contain a code or error") {
		t.Fatalf("AnswerSignIn of an address with neither a code nor an error = %v, want it refused as malformed", err)
	}
	waited, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if code, err := other.Wait(waited, time.Second, "mine", "other"); err == nil {
		t.Fatalf("the listener another sign-in waits at received the pasted code %q", code)
	}
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: flowID}); err != nil {
		t.Fatal(err)
	}
}

// TestPastedAddressSkipsAListenerOpenedAfterTheFlowBegan verifies that a flow whose link names a loopback address it does not listen at
// itself never takes the listener another sign-in opened there after this flow began, before it showed its link: a paste that reaches
// the flow while it asks nothing is refused, and the other sign-in, whose listener would otherwise end it with whatever error the paste
// named, receives nothing.
func TestPastedAddressSkipsAListenerOpenedAfterTheFlowBegan(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began, shown := make(chan struct{}), make(chan string)
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Manual",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				close(began)
				redirect := <-shown
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(redirect)+"&state=mine", "")
				<-p.Ctx.Done()
				return credentials.Signed{}, credentials.ErrCancelled
			},
		}}
	}
	client, _, _ := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("stream.Receive() error: %v", err)
	}
	<-began
	// Another sign-in, on this server or any other in this process, listens at the address the flow is about to name.
	other, err := credentials.Listen("127.0.0.1", 0, "/oauth2callback", "Other", "other_busy")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	shown <- other.Redirect
	flowID, redirect := first.GetId(), ""
	for redirect == "" {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		flowID, redirect = cmp.Or(step.GetId(), flowID), step.GetRedirect()
	}
	if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flowID,
		Pasted: redirect + "?error=access_denied&error_description=planted"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AnswerSignIn to a flow with no listener of its own err = %v, want InvalidArgument", err)
	}
	waited, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if _, err := other.Wait(waited, time.Second, "theirs", "other"); !credentials.Cancelled(err) {
		t.Fatalf("the listener another sign-in opened received the paste: %v", err)
	}
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: flowID}); err != nil {
		t.Fatal(err)
	}
}

// TestSignInNewerFlowReplacesOlder verifies that a link a flow opens without showing it reaches the client as a step, and that a
// second sign-in to the same provider kind ends the first with a step that says so and then runs in its place.
func TestSignInNewerFlowReplacesOlder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const link = "https://auth.acme.test/authorize"
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{
			Spec:  "acme",
			Title: "Acme Browser",
			Type:  credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				if err := p.Open(link); err != nil {
					return credentials.Signed{}, err
				}
				<-p.Ctx.Done()
				return credentials.Signed{}, credentials.ErrCancelled
			},
		}}
	}
	client, _, _ := signInClient(t, ways)
	request := &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth}

	first, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	for {
		step, err := first.Receive()
		if err != nil {
			t.Fatalf("first flow ended before its link: %v", err)
		}
		if step.GetLink() == link {
			break
		}
	}

	second, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for {
		step, err := first.Receive()
		if err != nil {
			t.Fatalf("first flow ended without a final step: %v", err)
		}
		if step.GetDone() {
			if !strings.Contains(step.GetError(), "newer sign-in") {
				t.Fatalf("first flow ended with %q, want it to say a newer sign-in replaced it", step.GetError())
			}
			break
		}
	}
	for {
		step, err := second.Receive()
		if err != nil {
			t.Fatalf("second flow ended before its link: %v", err)
		}
		if step.GetDone() {
			t.Fatalf("second flow ended with %q, want it to run", step.GetError())
		}
		if step.GetLink() == link {
			break
		}
	}
}

// TestSignInEndedWhileWaitingSaysSo verifies that a flow still waiting for an older flow to let go ends with a last step saying why,
// rather than with a bare stream error: cancelled when CancelSignIn stops it, and replaced when a third sign-in to the same provider
// takes its place in turn.
func TestSignInEndedWhileWaitingSaysSo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const link = "https://auth.acme.test/authorize"
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var runs atomic.Int32
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Browser", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				p.Show(link, "")
				if runs.Add(1) == 1 {
					// The first flow holds its callback port until released, whatever its context says.
					<-release
				} else {
					<-p.Ctx.Done()
				}
				return credentials.Signed{}, credentials.ErrCancelled
			}}}
	}
	client, s, _ := signInClient(t, ways)
	request := &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth}
	// waiting returns the ID of the one flow other than the first, once it is registered and waiting for the first to let go.
	waiting := func(firstID string) string {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			s.signInMu.Lock()
			var others []string
			for id := range s.flows {
				if id != firstID {
					others = append(others, id)
				}
			}
			s.signInMu.Unlock()
			if len(others) == 1 {
				return others[0]
			}
		}
		t.Fatal("the waiting sign-in flow never registered")
		return ""
	}

	first, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	var firstID string
	for {
		step, err := first.Receive()
		if err != nil {
			t.Fatalf("first flow ended before its link: %v", err)
		}
		firstID = cmp.Or(firstID, step.GetId())
		if step.GetLink() == link {
			break
		}
	}
	// The second flow replaces the first and waits for it to let go of its port, which it does not do. Cancelling it there ends it
	// with a step that says it was cancelled.
	stopped, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer stopped.Close()
	if _, err := client.CancelSignIn(ctx, &providerv1.CancelSignInRequest{Profile: "default", Id: waiting(firstID)}); err != nil {
		t.Fatal(err)
	}
	if ended := last(t, stopped); ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_CANCELLED || ended.GetAccount() != nil {
		t.Fatalf("flow cancelled while waiting ended with %v, want the step saying it was cancelled", ended)
	}
	// Another flow waits the same way, and a third sign-in replaces it while it still waits.
	second, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	waiting(firstID)
	third, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	ended := last(t, second)
	if ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED || !strings.Contains(ended.GetError(), "newer sign-in") ||
		ended.GetAccount() != nil {
		t.Fatalf("second flow ended with %v, want the step saying a newer sign-in replaced it", ended)
	}
	close(release)
	if ended := last(t, first); ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED {
		t.Fatalf("first flow ended with %v, want it replaced", ended)
	}
	for {
		step, err := third.Receive()
		if err != nil {
			t.Fatalf("third flow ended before its link: %v", err)
		}
		if step.GetDone() {
			t.Fatalf("third flow ended with %v, want it to run", step)
		}
		if step.GetLink() == link {
			break
		}
	}
}

// TestSignInTimeoutBeyondDurationHoldsLongest verifies that a wait too long for a duration reaches the flow as the longest one, never
// as a negative or wrapped length that would end the wait at once or fall back to the flow's own short wait.
func TestSignInTimeoutBeyondDurationHoldsLongest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waits := make(chan time.Duration, 3)
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme OAuth", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				waits <- p.Wait(time.Minute)
				return credentials.Signed{}, errors.New("stop here")
			}}}
	}
	client, _, _ := signInClient(t, ways)
	for _, c := range []struct {
		seconds float64
		want    time.Duration
	}{
		{1e12, time.Duration(math.MaxInt64)},
		{float64(math.MaxInt64), time.Duration(math.MaxInt64)},
		{90, 90 * time.Second},
	} {
		stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", TimeoutSeconds: c.seconds})
		if err != nil {
			t.Fatal(err)
		}
		last(t, stream)
		if got := <-waits; got != c.want {
			t.Errorf("a %g second timeout reached the flow as %v, want %v", c.seconds, got, c.want)
		}
	}
}

// TestSignInLateAnswerNeverAnswersTheNextQuestion verifies that an answer meant for a question already answered, as from a second
// client, is dropped rather than taken as the answer to the flow's next question.
func TestSignInLateAnswerNeverAnswersTheNextQuestion(t *testing.T) {
	f := &signInFlow{answers: make(chan string, 1)}
	first := f.beginAsk()
	if !f.answer(first, "one") {
		t.Fatal("an open question refused its answer")
	}
	if got := <-f.answers; got != "one" {
		t.Fatalf("first question got %q, want one", got)
	}
	// A second client answers the same question before the flow closes it, and again after it closes it.
	f.answer(first, "late")
	f.endAsk(first)
	if f.answer(first, "later") {
		t.Fatal("a closed question reported the flow still asking")
	}
	next := f.beginAsk()
	f.answer(first, "stale")
	f.answer(next, "two")
	if got := <-f.answers; got != "two" {
		t.Fatalf("second question got %q, want two", got)
	}
	select {
	case got := <-f.answers:
		t.Fatalf("an answer for the first question was left for later: %q", got)
	default:
	}
}

// ownKinds declares a kind with no address of its own, so the user names a server for each provider of it.
type ownKinds struct{}

func (ownKinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "selfhost", DisplayName: "Self-hosted", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

// TestSignInToAServerAlreadyAddedKeepsItsProvider verifies that a sign-in started for a kind and an address, which a provider of the
// profile already serves, saves to that provider without reporting it as added, and leaves it and its accounts in place when the
// account cannot be saved.
func TestSignInToAServerAlreadyAddedKeepsItsProvider(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "selfhost", Title: "Self-hosted sign-in", Type: credentials.OAuth,
			Run: func(*credentials.Prompter) (credentials.Signed, error) {
				return credentials.Signed{Identity: "dana@self.test", Fields: map[string]any{"api_key": "sk-from-sign-in"}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)
	s.providers.Register(ownKinds{})
	s.credentials.Register(credentials.Keyed{Provider: "selfhost", Variables: []string{"ICEBATH_TEST_SELFHOST_KEY"}})
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid key"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(rejecting.Close)
	for _, c := range []struct {
		address string
		saved   bool
	}{{rejecting.URL + "/v1", false}, {listing(t), true}} {
		const theirs = "mine"
		filed(t, cfg, filepath.Join(cfg.ProfileDir("default"), "config.yaml"), "providers:\n  "+theirs+":\n    type: selfhost\n    base_url: "+
			c.address+"\n    accounts:\n      kept:\n        title: Kept\n        api_key: sk-already-there\n")
		stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "selfhost",
			Settings: map[string]string{providerconfig.BaseURL: c.address}})
		if err != nil {
			t.Fatal(err)
		}
		ended := last(t, stream)
		instance, ok := s.providers.Instance(cfg.In("default"), theirs)
		switch {
		case !ok || len(instance.Accounts) == 0:
			t.Fatalf("sign-in to %s (saved=%v) ended with %v and took away the provider already there", c.address, c.saved, ended)
		case !c.saved && ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_UNSAVED:
			t.Fatalf("sign-in with a rejected key ended with %v, want SIGN_IN_FAILURE_UNSAVED", ended)
		case c.saved && (ended.GetAccount() == nil || ended.GetProvider().GetName() != theirs || ended.GetAdded()):
			t.Fatalf("sign-in to a server already added ended with %v, want its account saved to %s and the provider not reported added", ended,
				theirs)
		}
	}
}

// last reads a sign-in stream that asks nothing to its final step.
func last(t *testing.T, stream interface {
	Receive() (*providerv1.SignInStep, error)
	Close() error
}) *providerv1.SignInStep {
	t.Helper()
	defer stream.Close()
	for {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("stream ended before a final step: %v", err)
		}
		if step.GetDone() {
			return step
		}
	}
}

// A credential a sign-in just obtained is kept when the provider's model list cannot be reached to check it, since the sign-in could
// not be repeated without the user. A credential the provider rejects is not kept, and the provider the sign-in added is removed.
func TestSignInKeepsUncheckedCredentialAndDropsRejectedOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme OAuth", Type: credentials.OAuth,
			Run: func(*credentials.Prompter) (credentials.Signed, error) {
				return credentials.Signed{Identity: "carol@acme.test", Fields: map[string]any{"api_key": "sk-just-issued"}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)

	// Nothing listens at this address, so the model list request fails to connect.
	gone := httptest.NewServer(http.NotFoundHandler())
	unreachable := gone.URL + "/v1"
	gone.Close()
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme",
		Settings: map[string]string{providerconfig.BaseURL: unreachable}})
	if err != nil {
		t.Fatal(err)
	}
	kept := last(t, stream)
	if kept.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_UNSPECIFIED || kept.GetAccount() == nil || !kept.GetAdded() {
		t.Fatalf("final step with an unreachable model list = %v, want the account saved", kept)
	}
	if got := savedKey(t, s, cfg, kept); got != "sk-just-issued" {
		t.Fatalf("saved key = %q, want sk-just-issued", got)
	}

	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid key"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(rejecting.Close)
	if _, err := client.Remove(ctx, &providerv1.RemoveRequest{Profile: "default", Provider: kept.GetProvider().GetName()}); err != nil {
		t.Fatal(err)
	}
	stream, err = client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme",
		Settings: map[string]string{providerconfig.BaseURL: rejecting.URL + "/v1"}})
	if err != nil {
		t.Fatal(err)
	}
	refused := last(t, stream)
	if refused.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_UNSAVED || refused.GetAccount() != nil || refused.GetError() == "" {
		t.Fatalf("final step with a rejected key = %v, want SIGN_IN_FAILURE_UNSAVED", refused)
	}
	if left := s.providers.Every(cfg.In("default")); len(left) != 0 {
		t.Fatalf("providers after a sign-in that could not be saved = %d, want the added one removed", len(left))
	}
}
