package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

// here clears the variables that make this process count as a remote session, so an in-process client counts as one on the server's
// computer.
func here(t *testing.T) {
	t.Helper()
	for _, name := range []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID",
		"STACKBLITZ"} {
		t.Setenv(name, "")
	}
}

// signing reads a sign-in stream step by step, showing each step to watch, answering each question with answer, and returns every step
// up to the last one.
func signing(t *testing.T, ctx context.Context, client providerv1connect.ProviderServiceClient, request *providerv1.StartSignInRequest,
	answer func(step *providerv1.SignInStep) string, watch ...func(step *providerv1.SignInStep)) []*providerv1.SignInStep {
	t.Helper()
	stream, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var steps []*providerv1.SignInStep
	id := ""
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			t.Fatalf("stream ended before its last step, after %v", steps)
		}
		if err != nil {
			t.Fatalf("stream.Receive() error: %v", err)
		}
		if step.GetId() != "" {
			id = step.GetId()
		}
		steps = append(steps, step)
		for _, see := range watch {
			see(step)
		}
		if step.GetDone() {
			return steps
		}
		if step.GetAsk() != "" {
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: request.GetProfile(), Id: id,
				Text: answer(step), Question: step.GetQuestion()}); err != nil {
				t.Fatalf("AnswerSignIn error: %v", err)
			}
		}
	}
}

// TestKeyWaysAskTheKeyAndCheckItStrictly verifies that a kind that takes keys is connected with the server's API key and environment
// variable ways: the key is asked as a secret question, saved when the provider takes it, and refused with the provider the sign-in
// added taken away when the provider rejects it. A variable is asked by name and refused when it is not one.
func TestKeyWaysAskTheKeyAndCheckItStrictly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, s, cfg := signInClient(t, nil)
	asked := func(step *providerv1.SignInStep) string {
		if step.GetAsk() != "API key" || !step.GetSecret() {
			t.Errorf("key question = (%q, secret=%v), want a secret API key question", step.GetAsk(), step.GetSecret())
		}
		return "sk-typed-key"
	}
	steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.APIKey,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}}, asked)
	kept := steps[len(steps)-1]
	if kept.GetAccount() == nil || !kept.GetAdded() {
		t.Fatalf("last step of a key the provider takes = %v, want the account saved to a new provider", kept)
	}
	if got := savedKey(t, s, cfg, kept); got != "sk-typed-key" {
		t.Fatalf("saved key = %q, want sk-typed-key", got)
	}
	if kept.GetAccount().GetSignsIn() || !slices.Contains(kept.GetAccount().GetActions(), providerv1.AccountAction_ACCOUNT_ACTION_EDIT_KEY) {
		t.Fatalf("a key account = %v, want one that is connected again with a key", kept.GetAccount())
	}
	if _, err := client.Remove(ctx, &providerv1.RemoveRequest{Profile: "default", Provider: kept.GetProvider().GetName()}); err != nil {
		t.Fatal(err)
	}

	// A provider that cannot be reached cannot check a typed key, so the key is not kept, unlike a credential a sign-in just obtained.
	gone := httptest.NewServer(http.NotFoundHandler())
	unreachable := gone.URL + "/v1"
	gone.Close()
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid key"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(rejecting.Close)
	for _, address := range []string{rejecting.URL + "/v1", unreachable} {
		steps = signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.APIKey,
			Settings: map[string]string{providerconfig.BaseURL: address}}, asked)
		if refused := steps[len(steps)-1]; refused.GetAccount() != nil || refused.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_UNSAVED {
			t.Fatalf("last step of a key at %s = %v, want it refused and nothing saved", address, refused)
		}
		if left := s.providers.Every(cfg.In("default")); len(left) != 0 {
			t.Fatalf("providers after a refused key at %s = %d, want the added one taken away", address, len(left))
		}
	}

	// The variable way offers the kind's own variable and refuses a name that is no variable.
	steps = signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.KeyEnv,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}}, func(*providerv1.SignInStep) string { return "not a name" })
	if refused := steps[len(steps)-1]; refused.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_FAILED ||
		!strings.Contains(refused.GetError(), "is not a variable name") {
		t.Fatalf("last step of a bad variable = %v, want it refused as no variable name", refused)
	}
}

// TestSignInMethodsOfAProviderAndOfAnAccount verifies the ways listed for one provider: needs_name on a way one of its accounts already
// connects by, and for one account only the ways that connect it again, sign-ins for one that signs in and key ways for one that holds
// a key. The flags of a sign-in reach the method.
func TestSignInMethodsOfAProviderAndOfAnAccount(t *testing.T) {
	ctx := context.Background()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{
			{Spec: "acme", Title: "Acme Browser", Type: credentials.OAuth, Loopback: true,
				Run: func(*credentials.Prompter) (credentials.Signed, error) { return credentials.Signed{}, nil }},
			{Spec: "acme", Title: "Acme Program", Type: "program", Local: true,
				Run: func(*credentials.Prompter) (credentials.Signed, error) { return credentials.Signed{}, nil }},
			{Spec: "acme", Title: "Acme Key File", Type: "key-file", File: true,
				Run: func(*credentials.Prompter) (credentials.Signed, error) { return credentials.Signed{}, nil }},
		}
	}
	client, _, cfg := signInClient(t, ways)
	filed(t, cfg, filepath.Join(cfg.ProfileDir("default"), "config.yaml"), "providers:\n  acme:\n    type: acme\n    accounts:\n"+
		"      typed:\n        title: Typed\n        api_key: sk-typed\n")
	listed, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default", Provider: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*providerv1.SignInMethod{}
	for _, method := range listed.GetMethods() {
		byName[method.GetName()] = method
	}
	switch {
	case !byName[credentials.APIKey].GetNeedsName() || byName[credentials.KeyEnv].GetNeedsName() || byName[credentials.OAuth].GetNeedsName():
		t.Fatalf("needs_name = %v, want it on the API key way alone", listed.GetMethods())
	case !byName[credentials.OAuth].GetLoopback() || !byName["program"].GetReadsComputer() || !byName["key-file"].GetAsksFile():
		t.Fatalf("flags = %v, want loopback, reads_computer and asks_file from the sign-ins", listed.GetMethods())
	case byName[credentials.OAuth].GetAbout() != "Sign in with your browser":
		t.Fatalf("about of an OAuth way without one = %q", byName[credentials.OAuth].GetAbout())
	}
	again, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default", Provider: "acme", Account: "typed"})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []providerv1.SignInKind
	for _, method := range again.GetMethods() {
		kinds = append(kinds, method.GetKind())
	}
	if !slices.Equal(kinds, []providerv1.SignInKind{providerv1.SignInKind_SIGN_IN_KIND_API_KEY, providerv1.SignInKind_SIGN_IN_KIND_KEY_ENV}) {
		t.Fatalf("ways to connect a key account again = %v, want the key ways alone", again.GetMethods())
	}
	if _, err := client.SignInMethods(ctx, &providerv1.SignInMethodsRequest{Profile: "default", Provider: "acme",
		Account: "missing"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("ways for an account the provider lacks err = %v, want NotFound", err)
	}
}

// TestALinkTheFlowOpensAsksTheClientToOpenIt verifies that a flow showing a link and asking for it to be opened sends the link with its
// code, then the link again with open set, so a client opens it in the user's browser, and says it sent it.
func TestALinkTheFlowOpensAsksTheClientToOpenIt(t *testing.T) {
	here(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const link = "https://auth.acme.test/device"
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Device", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				p.Instructions(link, "WXYZ-1234")
				return credentials.Signed{}, credentials.ErrCancelled
			}}}
	}
	client, _, _ := signInClient(t, ways)
	steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme"}, nil)
	var opened, shown int
	var said []string
	for _, step := range steps {
		said = append(said, step.GetSay()...)
		switch {
		case step.GetLink() == link && step.GetOpen():
			opened++
		case step.GetLink() == link && step.GetCode() == "WXYZ-1234":
			shown++
		}
	}
	if opened != 1 || shown != 1 || !slices.Contains(said, "Sent the link to open in your browser.") {
		t.Fatalf("steps = %v, want the link shown with its code once and sent to open once", steps)
	}
}

// TestARemoteBrowserGetsManualStepsUnlessTheClientRelays verifies where a browser sign-in for a user at another computer finishes. A
// remote client that relays nothing gets the flow's manual steps and a question for the pasted code. A remote client that relays gets
// the loopback flow, its redirect marked to relay, and the browser's return it hands over with AnswerSignIn.relayed finishes the
// sign-in and gets the page that says so, while a second return is answered with that page and not taken.
func TestARemoteBrowserGetsManualStepsUnlessTheClientRelays(t *testing.T) {
	here(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Browser", Type: credentials.OAuth, Loopback: true,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				if !p.Browsing() {
					p.Show("https://auth.acme.test/authorize?mode=code", "")
					code, ok := p.Ask("Code from the browser", true)
					if !ok {
						return credentials.Signed{}, credentials.ErrCancelled
					}
					return credentials.Signed{Identity: "manual@acme.test", Fields: map[string]any{"api_key": code}}, nil
				}
				back, err := p.Listen("127.0.0.1", 0, "/callback", "Acme", "acme_busy")
				if err != nil {
					return credentials.Signed{}, err
				}
				defer back.Close()
				p.Instructions("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(back.Redirect)+"&state=s1", "")
				code, err := back.Wait(p.Ctx, time.Minute, "s1", "acme")
				if err != nil {
					return credentials.Signed{}, err
				}
				return credentials.Signed{Identity: "loop@acme.test", Fields: map[string]any{"api_key": code}}, nil
			}}}
	}
	client, _, _ := signInClient(t, ways)

	// Remote without relay: the manual steps and a question for the code.
	steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Remote: true,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}}, func(step *providerv1.SignInStep) string {
		if step.GetAsk() != "Code from the browser" {
			t.Errorf("remote question = %q, want the manual code question", step.GetAsk())
		}
		return "manual-code"
	})
	if last := steps[len(steps)-1]; last.GetIdentity() != "manual@acme.test" {
		t.Fatalf("remote sign-in without relay ended with %v, want the manual flow", last)
	}

	// Remote with relay: the loopback flow, its redirect marked to relay, finished by the relayed return.
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Remote: true, Relay: true,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	id, relayed := "", false
	for {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("relayed sign-in ended before its last step: %v", err)
		}
		if step.GetId() != "" {
			id = step.GetId()
		}
		if step.GetDone() {
			if step.GetIdentity() != "loop@acme.test" || step.GetAccount() == nil {
				t.Fatalf("relayed sign-in ended with %v, want the loopback flow saved", step)
			}
			break
		}
		if step.GetRedirect() == "" || relayed {
			continue
		}
		if !step.GetRelay() {
			t.Fatalf("step with a redirect for a relaying client = %v, want relay set", step)
		}
		at, err := url.Parse(step.GetRedirect())
		if err != nil {
			t.Fatal(err)
		}
		// A return with another sign-in's state, or none, is refused before anything else and leaves the flow waiting for its own.
		for _, stray := range []string{"?code=stray&state=s2", "?code=stray", "?error=access_denied&state=s2"} {
			refused, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id, Relayed: at.Path + stray})
			if err != nil {
				t.Fatal(err)
			}
			if refused.GetAccepted() || !strings.Contains(refused.GetPage(), "another sign-in") {
				t.Fatalf("relayed return %s answered %v, want it refused as another sign-in's", stray, refused)
			}
			if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id,
				Pasted: step.GetRedirect() + stray}); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("pasted address %s err = %v, want InvalidArgument", stray, err)
			}
		}
		answered, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id,
			Relayed: at.Path + "?code=relayed-code&state=s1"})
		if err != nil {
			t.Fatal(err)
		}
		if !answered.GetAccepted() || !strings.Contains(answered.GetPage(), "You are signed in to Acme") {
			t.Fatalf("relayed return answered %v, want it taken and the signed-in page", answered)
		}
		// The flow may have ended by now, so the page says it is signed in or that it stopped waiting, and the return is never taken.
		again, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id,
			Relayed: at.Path + "?code=second&state=s1"})
		if err != nil {
			t.Fatal(err)
		}
		if again.GetAccepted() || !strings.Contains(again.GetPage(), "You are signed in to Acme") && !strings.Contains(again.GetPage(), "no longer waiting") {
			t.Fatalf("second relayed return answered %v, want a page and nothing taken", again)
		}
		relayed = true
	}
	if !relayed {
		t.Fatal("the relayed sign-in sent no redirect")
	}
	gone, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id, Relayed: "/callback?code=late"})
	if err != nil || gone.GetAccepted() || !strings.Contains(gone.GetPage(), "no longer waiting") {
		t.Fatalf("relayed return after the sign-in ended = (%v, %v), want the page that says it stopped waiting", gone, err)
	}
}

// TestARelayedSignInWaitsWhenItsPortIsTaken verifies that a loopback flow whose fixed port another program holds on the server still
// waits for the browser's return when the client relays it, and finishes with what the client hands over.
func TestARelayedSignInWaitsWhenItsPortIsTaken(t *testing.T) {
	here(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	port := taken.Addr().(*net.TCPAddr).Port
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Browser", Type: credentials.OAuth, Loopback: true,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				back, err := p.Listen("127.0.0.1", port, "/fixed", "Acme", "acme_busy")
				if err != nil {
					return credentials.Signed{}, err
				}
				defer back.Close()
				p.Show("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(back.Redirect)+"&state=s1", "")
				code, err := back.Wait(p.Ctx, time.Minute, "s1", "acme")
				if err != nil {
					return credentials.Signed{}, err
				}
				return credentials.Signed{Identity: "fixed@acme.test", Fields: map[string]any{"api_key": code}}, nil
			}}}
	}
	client, _, _ := signInClient(t, ways)
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Remote: true, Relay: true,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	id := ""
	for {
		step, err := stream.Receive()
		if err != nil {
			t.Fatalf("sign-in ended before its last step: %v", err)
		}
		if step.GetId() != "" {
			id = step.GetId()
		}
		if step.GetDone() {
			if step.GetIdentity() != "fixed@acme.test" {
				t.Fatalf("sign-in on a taken port ended with %v, want it finished by the relayed return", step)
			}
			return
		}
		if step.GetRedirect() == "" {
			continue
		}
		if want := "http://localhost:" + strconv.Itoa(port) + "/fixed"; step.GetRedirect() != want {
			t.Fatalf("redirect = %q, want %q", step.GetRedirect(), want)
		}
		if answered, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id,
			Relayed: step.GetRedirect() + "?code=relayed-code&state=s1"}); err != nil || !answered.GetAccepted() {
			t.Fatalf("relayed return = (%v, %v), want it taken", answered, err)
		}
	}
}

// TestAnAnswerAfterANewerSignInTookOverFindsItGone verifies that an answer to a question of a flow a newer sign-in replaced is refused
// with NotFound, and that the replaced flow's stream ends with a last step saying a newer sign-in replaced it.
func TestAnAnswerAfterANewerSignInTookOverFindsItGone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Account", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				if _, ok := p.Ask("Region", false); !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				<-p.Ctx.Done()
				return credentials.Signed{}, credentials.ErrCancelled
			}}}
	}
	client, s, _ := signInClient(t, ways)
	request := &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth}
	first, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	var id string
	var question int32
	for question == 0 {
		step, err := first.Receive()
		if err != nil {
			t.Fatalf("first flow ended before its question: %v", err)
		}
		if step.GetId() != "" {
			id = step.GetId()
		}
		question = step.GetQuestion()
	}
	second, err := client.StartSignIn(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ended := last(t, first)
	if ended.GetFailure() != providerv1.SignInFailure_SIGN_IN_FAILURE_REPLACED || !slices.ContainsFunc(ended.GetAdvice(), func(line string) bool {
		return strings.Contains(line, "newer sign-in")
	}) {
		t.Fatalf("replaced flow ended with %v, want the step saying a newer sign-in replaced it", ended)
	}
	// The replaced flow lets go of its ID once its last step is sent.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s.signInMu.Lock()
		_, held := s.flows[id]
		s.signInMu.Unlock()
		if !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the replaced flow kept its ID")
		}
	}
	if _, err := client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: id, Text: "eu",
		Question: question}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("answer to the replaced flow err = %v, want NotFound", err)
	}
}

// TestAFileQuestionKeepsWhatTheUserHandsOver verifies that a question for a file reaches the client marked as one, that contents handed
// over are kept as a file only this user reads under the profile's keys folder, and that removing the account deletes the file.
func TestAFileQuestionKeepsWhatTheUserHandsOver(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "cloud", Title: "Cloud key file", Type: "key-file", File: true,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				contents, ok := p.AskFile("Key file contents, or a path on the computer icebath runs on")
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				path, err := p.KeepFile("cloud", "json", []byte(contents))
				if err != nil {
					return credentials.Signed{}, err
				}
				return credentials.Signed{Identity: "file@cloud.test", Fields: map[string]any{"api_key": "sk-file", "project_id": path}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)
	s.providers.Register(cloudKinds{})
	s.credentials.Register(credentials.Keyed{Provider: "cloud", Variables: []string{"ICEBATH_TEST_CLOUD_KEY"}})
	steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "cloud", Method: "key-file",
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}}, func(step *providerv1.SignInStep) string {
		if !step.GetFile() || step.GetSecret() {
			t.Errorf("file question = %v, want file set", step)
		}
		return `{"type":"service_account"}`
	})
	saved := steps[len(steps)-1]
	instance, ok := s.providers.Instance(cfg.In("default"), saved.GetProvider().GetName())
	if !ok || saved.GetAccount() == nil {
		t.Fatalf("last step = %v, want the account saved", saved)
	}
	path := instance.AccountFields(saved.GetAccount().GetName()).GetString("project_id")
	if !credentials.Kept(cfg.ProfileDir("default"), path) {
		t.Fatalf("kept file %q is not under the keys folder of the profile", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 && filepath.Separator == '/' {
		t.Fatalf("kept file mode = %v, want it readable by this user alone", mode)
	}
	if read, _ := os.ReadFile(path); string(read) != `{"type":"service_account"}` {
		t.Fatalf("kept file holds %q", read)
	}
	if _, err := client.RemoveAccount(ctx, &providerv1.RemoveAccountRequest{Profile: "default", Provider: instance.ID,
		Account: saved.GetAccount().GetName()}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("kept file after the account was removed: %v, want it deleted", err)
	}
}

// loopbackWays returns an Acme sign-in that listens for the browser where its return reaches the flow, and otherwise shows a link that
// ends on a code and asks for that code.
func loopbackWays() []credentials.SignIn {
	return []credentials.SignIn{{Spec: "acme", Title: "Acme Browser", Type: credentials.OAuth, Loopback: true,
		Run: func(p *credentials.Prompter) (credentials.Signed, error) {
			if !p.Browsing() {
				p.Instructions("https://auth.acme.test/authorize?mode=code", "")
				code, ok := p.Ask("Code from the browser", true)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{Identity: "manual@acme.test", Fields: map[string]any{"api_key": code}}, nil
			}
			back, err := p.Listen("127.0.0.1", 0, "/callback", "Acme", "acme_busy")
			if err != nil {
				return credentials.Signed{}, err
			}
			defer back.Close()
			p.Instructions("https://auth.acme.test/authorize?redirect_uri="+url.QueryEscape(back.Redirect)+"&state=s1", "")
			code, err := back.Wait(p.Ctx, time.Minute, "s1", "acme")
			if err != nil {
				return credentials.Signed{}, err
			}
			return credentials.Signed{Identity: "loop@acme.test", Fields: map[string]any{"api_key": code}}, nil
		}}}
}

// TestAClientOnTheServersComputerFinishesInItsBrowser verifies the sign-in of a client on the server's computer: the loopback flow
// runs, its link is sent to open with the redirect and no relay, and the browser coming back to the server's own listener finishes the
// sign-in with no question asked.
func TestAClientOnTheServersComputerFinishesInItsBrowser(t *testing.T) {
	here(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, _, _ := signInClient(t, loopbackWays)
	steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Relay: true,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}}, func(step *providerv1.SignInStep) string {
		t.Errorf("a client on the server's computer was asked %q", step.GetAsk())
		return ""
	}, func(step *providerv1.SignInStep) {
		if !step.GetOpen() || step.GetRedirect() == "" {
			return
		}
		if step.GetRelay() {
			t.Errorf("step for a client on the server's computer = %v, want no relay", step)
		}
		back, err := url.Parse(step.GetRedirect())
		if err != nil {
			t.Error(err)
			return
		}
		back.Host = "127.0.0.1:" + back.Port()
		// A browser that comes back with another sign-in's state, or none, is answered as such, and the flow waits on.
		for _, stray := range []string{"code=stray&state=s2", "code=stray"} {
			back.RawQuery = stray
			reply, err := http.Get(back.String())
			if err != nil {
				t.Error(err)
				return
			}
			page, _ := io.ReadAll(reply.Body)
			reply.Body.Close()
			if !strings.Contains(string(page), "another sign-in") {
				t.Errorf("the browser coming back with %s was answered %q, want the page of another sign-in", stray, page)
			}
		}
		back.RawQuery = "code=browser-code&state=s1"
		go func() {
			if reply, err := http.Get(back.String()); err == nil {
				reply.Body.Close()
			}
		}()
	})
	if last := steps[len(steps)-1]; last.GetIdentity() != "loop@acme.test" || last.GetAccount() == nil {
		t.Fatalf("sign-in on the server's computer ended with %v, want the loopback flow saved", last)
	}
}

// TestWhereTheBrowserIsComesFromTheRequestFirst verifies how the server decides where the user's browser is: an in-process client in a
// remote session of the server's computer is elsewhere, here brings it back to the server's computer, and remote wins over here.
func TestWhereTheBrowserIsComesFromTheRequestFirst(t *testing.T) {
	here(t)
	t.Setenv("SSH_CLIENT", "192.0.2.1 50000 22")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, _, _ := signInClient(t, loopbackWays)
	code := func(*providerv1.SignInStep) string { return "manual-code" }
	for _, c := range []struct {
		name         string
		remote, here bool
		want         string
	}{
		{name: "remote session", want: "manual@acme.test"},
		{name: "here", here: true, want: "loop@acme.test"},
		{name: "remote over here", remote: true, here: true, want: "manual@acme.test"},
	} {
		steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Remote: c.remote, Here: c.here,
			Settings: map[string]string{providerconfig.BaseURL: listing(t)}}, code, func(step *providerv1.SignInStep) {
			if !step.GetOpen() || step.GetRedirect() == "" {
				return
			}
			back, err := url.Parse(step.GetRedirect())
			if err != nil {
				t.Error(err)
				return
			}
			back.Host = "127.0.0.1:" + back.Port()
			back.RawQuery = "code=browser-code&state=s1"
			go func() {
				if reply, err := http.Get(back.String()); err == nil {
					reply.Body.Close()
				}
			}()
		})
		if last := steps[len(steps)-1]; last.GetIdentity() != c.want {
			t.Fatalf("%s: sign-in ended with %v, want %s", c.name, last, c.want)
		}
	}
}

// TestALocalWayTellsAUserElsewhereWhoseComputerItReads verifies that a way that signs in with what the server's computer has tells a
// user at another computer that it reads the server's computer, and says nothing of it to a user at the server's computer.
func TestALocalWayTellsAUserElsewhereWhoseComputerItReads(t *testing.T) {
	here(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Program", Type: "program", Local: true,
			Run: func(*credentials.Prompter) (credentials.Signed, error) {
				return credentials.Signed{}, credentials.ErrCancelled
			}}}
	}
	client, _, _ := signInClient(t, ways)
	for _, remote := range []bool{true, false} {
		steps := signing(t, ctx, client, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: "program", Remote: remote},
			nil)
		told := slices.ContainsFunc(steps, func(step *providerv1.SignInStep) bool {
			return slices.ContainsFunc(step.GetSay(), func(line string) bool { return strings.Contains(line, "computer icebath runs on") })
		})
		if told != remote {
			t.Fatalf("remote %t: told the way reads the server's computer = %t, want %t (steps %v)", remote, told, remote, steps)
		}
	}
}
