package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// renewing is a credential source that resolves nothing, renews every account it is asked to and counts the renewals.
type renewing struct {
	renewals *atomic.Int32
}

func (renewing) Credential(credentials.Account) (credentials.Credential, bool) {
	return credentials.Credential{}, false
}

func (renewing) Due(credentials.Account) bool { return false }

func (r renewing) Renew(context.Context, credentials.Account) (bool, error) {
	r.renewals.Add(1)
	return true, nil
}

// TestProvidersAddedRemovedAndRenamedAgainWithTheirRequestIDChangeOnce verifies that Add, Remove and Rename sent again with the request
// ID of an earlier request answer as that one did and change nothing more, where Add would add a second provider and Remove and Rename
// would find the provider gone, and that another request ID, or none, acts again.
func TestProvidersAddedRemovedAndRenamedAgainWithTheirRequestIDChangeOnce(t *testing.T) {
	s, cfg, _ := serving(t)
	ctx := t.Context()
	count := func() int { return len(s.providers.Every(cfg.In("default"))) }
	add := func(id string) *providerv1.AddResponse {
		t.Helper()
		added, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", RequestId: id})
		if err != nil {
			t.Fatalf("Add with request ID %q: %v", id, err)
		}
		return added
	}
	first := add("add-a")
	if again := add("add-a"); !proto.Equal(again, first) || count() != 1 {
		t.Fatalf("Add sent again with its request ID = %v with %d providers, want the first answer and one provider", again, count())
	}
	second, third := add("add-b").GetProvider().GetName(), add("").GetProvider().GetName()
	if count() != 3 || second == first.GetProvider().GetName() || third == second {
		t.Fatalf("Add with another request ID and with none left %d providers, %s and %s, want three", count(), second, third)
	}

	remove := func(id string) (*providerv1.RemoveResponse, error) {
		return s.Remove(ctx, &providerv1.RemoveRequest{Profile: "default", Provider: third, RequestId: id})
	}
	removed, err := remove("remove-a")
	if err != nil || count() != 2 {
		t.Fatalf("Remove = %v, %v with %d providers, want one removed", removed, err, count())
	}
	if again, err := remove("remove-a"); err != nil || !proto.Equal(again, removed) {
		t.Fatalf("Remove sent again with its request ID = %v, %v, want the first answer %v", again, err, removed)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := remove(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("Remove of the removed provider with request ID %q = %v, want NotFound", id, err)
		}
	}

	rename := func(id string) (*providerv1.RenameResponse, error) {
		return s.Rename(ctx, &providerv1.RenameRequest{Profile: "default", Provider: second, Title: "Team", RequestId: id})
	}
	renamed, err := rename("rename-a")
	if err != nil || renamed.GetProvider().GetDisplayName() != "Team" || renamed.GetProvider().GetName() == second {
		t.Fatalf("Rename = %v, %v, want the provider titled Team under a key of its own", renamed, err)
	}
	if again, err := rename("rename-a"); err != nil || !proto.Equal(again, renamed) {
		t.Fatalf("Rename sent again with its request ID = %v, %v, want the first answer %v", again, err, renamed)
	}
	for _, id := range []string{"rename-b", ""} {
		if _, err := rename(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("Rename of the renamed provider by its old name with request ID %q = %v, want NotFound", id, err)
		}
	}
}

// claiming is a provider kind that owns every loopback address, so a key from the environment is sent to a test's listing server.
type claiming struct{}

func (claiming) Specs() []provider.Spec {
	return []provider.Spec{{Name: "homed", DisplayName: "Homed", BaseURL: "https://homed.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, Claims: func(address string) bool { return strings.Contains(address, "//127.0.0.1:") }}}
}

// TestAccountsChangedAgainWithTheirRequestIDChangeOnce verifies that Connect, SetAddress, RenameAccount, KeepKey, Renew, RemoveAccount
// and SignOut sent again with the request ID of an earlier request answer as that one did and change nothing more, where Connect and
// SetAddress would save a second account, Renew would renew again, SignOut would sign out of the next account, and the others would find
// the account gone or changed, and that another request ID, or none, acts again.
func TestAccountsChangedAgainWithTheirRequestIDChangeOnce(t *testing.T) {
	s, cfg, _ := serving(t)
	var renewals atomic.Int32
	s.credentials.Register(renewing{renewals: &renewals})
	t.Setenv("ICEBATH_TEST_ACME_KEY", "sk-from-variable")
	ctx := t.Context()
	address := listing(t)
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", BaseUrl: address}); err != nil {
		t.Fatal(err)
	}
	accounts := func() []string {
		instance, _ := s.providers.Instance(cfg.In("default"), "acme")
		return instance.Accounts
	}

	connectKey := func(id string) *providerv1.ConnectResponse {
		t.Helper()
		connected, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default", Provider: "acme",
			Fields: map[string]string{providerconfig.APIKeyField: "sk-typed"}, RequestId: id})
		if err != nil {
			t.Fatalf("Connect with request ID %q: %v", id, err)
		}
		return connected
	}
	connected := connectKey("connect-a")
	if again := connectKey("connect-a"); !proto.Equal(again, connected) || len(accounts()) != 1 {
		t.Fatalf("Connect sent again with its request ID = %v with accounts %v, want the first answer and one account", again, accounts())
	}
	connectKey("connect-b")
	connectKey("")
	if len(accounts()) != 3 {
		t.Fatalf("Connect with another request ID and with none left accounts %v, want three", accounts())
	}

	if _, err := s.UseAccount(ctx, &providerv1.UseAccountRequest{Profile: "default", Provider: "acme"}); err != nil {
		t.Fatal(err)
	}
	readdress := func(id string) *providerv1.SetAddressResponse {
		t.Helper()
		key := "sk-moved"
		set, err := s.SetAddress(ctx, &providerv1.SetAddressRequest{Profile: "default", Provider: "acme", Address: address, Key: &key,
			RequestId: id})
		if err != nil {
			t.Fatalf("SetAddress with request ID %q: %v", id, err)
		}
		return set
	}
	set := readdress("address-a")
	// SetAddress saves the key to the account in use, so sending it twice leaves the same accounts. A key connected between the requests
	// shows in the provider every later answer carries, which tells an answer kept from the first request from one made again.
	connectKey("")
	if again := readdress("address-a"); !proto.Equal(again, set) {
		t.Fatalf("SetAddress sent again with its request ID = %v, want the first answer %v", again, set)
	}
	for _, id := range []string{"address-b", ""} {
		if other := readdress(id); proto.Equal(other, set) {
			t.Fatalf("SetAddress with request ID %q answered as the first request did, want it run again and list the account connected since",
				id)
		}
	}

	named := connected.GetAccount().GetName()
	retitle := func(id string) (*providerv1.RenameAccountResponse, error) {
		return s.RenameAccount(ctx, &providerv1.RenameAccountRequest{Profile: "default", Provider: "acme", Account: named, Name: "Office",
			RequestId: id})
	}
	retitled, err := retitle("retitle-a")
	if err != nil || retitled.GetAccount().GetTitle() != "Office" || retitled.GetAccount().GetName() == named {
		t.Fatalf("RenameAccount = %v, %v, want the account titled Office under a key of its own", retitled, err)
	}
	office := retitled.GetAccount().GetName()
	if again, err := retitle("retitle-a"); err != nil || !proto.Equal(again, retitled) {
		t.Fatalf("RenameAccount sent again with its request ID = %v, %v, want the first answer %v", again, err, retitled)
	}
	for _, id := range []string{"retitle-b", ""} {
		if _, err := retitle(id); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("RenameAccount of the renamed account by its old name with request ID %q = %v, want InvalidArgument", id, err)
		}
	}

	// A key from a variable is sent only to an address its provider owns, so the account that keeps one belongs to a provider that
	// claims the listing server's address.
	s.providers.Register(claiming{})
	s.credentials.Register(credentials.Keyed{Provider: "homed", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "homed", BaseUrl: address}); err != nil {
		t.Fatal(err)
	}
	variable, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default", Provider: "homed",
		Fields: map[string]string{providerconfig.KeyEnv: "ICEBATH_TEST_ACME_KEY"}})
	if err != nil {
		t.Fatal(err)
	}
	keep := func(id string) (*providerv1.KeepKeyResponse, error) {
		return s.KeepKey(ctx, &providerv1.KeepKeyRequest{Profile: "default", Provider: "homed", Account: variable.GetAccount().GetName(),
			RequestId: id})
	}
	kept, err := keep("keep-a")
	if err != nil {
		t.Fatalf("KeepKey: %v", err)
	}
	if again, err := keep("keep-a"); err != nil || !proto.Equal(again, kept) {
		t.Fatalf("KeepKey sent again with its request ID = %v, %v, want the first answer %v", again, err, kept)
	}
	for _, id := range []string{"keep-b", ""} {
		if _, err := keep(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("KeepKey of a key already kept with request ID %q = %v, want FailedPrecondition", id, err)
		}
	}

	renew := func(id string) *providerv1.RenewResponse {
		t.Helper()
		renewed, err := s.Renew(ctx, &providerv1.RenewRequest{Profile: "default", Provider: "acme", Account: office, RequestId: id})
		if err != nil {
			t.Fatalf("Renew with request ID %q: %v", id, err)
		}
		return renewed
	}
	renewed := renew("renew-a")
	if again := renew("renew-a"); !proto.Equal(again, renewed) || renewals.Load() != 1 {
		t.Fatalf("Renew sent again with its request ID = %v after %d renewals, want the first answer after one", again, renewals.Load())
	}
	renew("renew-b")
	renew("")
	if renewals.Load() != 3 {
		t.Fatalf("Renew with another request ID and with none renewed %d times in all, want three", renewals.Load())
	}

	unaccount := func(id string) (*providerv1.RemoveAccountResponse, error) {
		return s.RemoveAccount(ctx, &providerv1.RemoveAccountRequest{Profile: "default", Provider: "acme", Account: office, RequestId: id})
	}
	unaccounted, err := unaccount("unaccount-a")
	if err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	if again, err := unaccount("unaccount-a"); err != nil || !proto.Equal(again, unaccounted) {
		t.Fatalf("RemoveAccount sent again with its request ID = %v, %v, want the first answer %v", again, err, unaccounted)
	}
	for _, id := range []string{"unaccount-b", ""} {
		if _, err := unaccount(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("RemoveAccount of the removed account with request ID %q = %v, want NotFound", id, err)
		}
	}

	left := accounts()
	if _, err := s.UseAccount(ctx, &providerv1.UseAccountRequest{Profile: "default", Provider: "acme", Account: left[0]}); err != nil {
		t.Fatal(err)
	}
	signOut := func(id string) *providerv1.SignOutResponse {
		t.Helper()
		out, err := s.SignOut(ctx, &providerv1.SignOutRequest{Profile: "default", Provider: "acme", RequestId: id})
		if err != nil {
			t.Fatalf("SignOut with request ID %q: %v", id, err)
		}
		return out
	}
	out := signOut("out-a")
	if again := signOut("out-a"); !proto.Equal(again, out) || len(accounts()) != len(left)-1 {
		t.Fatalf("SignOut sent again with its request ID = %v with accounts %v, want the first answer and one account signed out of", again,
			accounts())
	}
	// A sign-out leaves the provider on its next account, so one that runs again signs out of that one.
	for n, id := range []string{"out-b", ""} {
		if other := signOut(id); other.GetSaid() == out.GetSaid() || len(accounts()) != len(left)-2-n {
			t.Fatalf("SignOut with request ID %q = %v with accounts %v, want it to sign out of the account the provider used next", id,
				other, accounts())
		}
	}
}

// TestAMoveOfARetiredModelSentAgainWithItsRequestIDAnswersAsTheFirst verifies that MoveRetired sent again with the request ID of the
// request that moved a setting to another model answers as that one did instead of finding the setting no longer holds the model, and
// that another request ID, or none, finds it moved.
func TestAMoveOfARetiredModelSentAgainWithItsRequestIDAnswersAsTheFirst(t *testing.T) {
	both := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"a1","object":"model"},{"id":"a2","object":"model"}]}`)
	}))
	t.Cleanup(both.Close)
	s, cfg, _ := serving(t)
	ctx := t.Context()
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", BaseUrl: both.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDefaultModel(ctx, &providerv1.SetDefaultModelRequest{Profile: "default", Provider: "acme", Model: "a1"}); err != nil {
		t.Fatal(err)
	}
	key := "providers.acme." + providerconfig.DefaultModel
	move := func(id string) (*providerv1.MoveRetiredResponse, error) {
		return s.MoveRetired(ctx, &providerv1.MoveRetiredRequest{Profile: "default", Key: key, Model: "a1", To: "a2", RequestId: id})
	}
	moved, err := move("move-a")
	if err != nil || cfg.In("default").GetString(key) != "a2" {
		t.Fatalf("MoveRetired = %v, %v with %s = %q, want a2", moved, err, key, cfg.In("default").GetString(key))
	}
	if again, err := move("move-a"); err != nil || !proto.Equal(again, moved) {
		t.Fatalf("MoveRetired sent again with its request ID = %v, %v, want the first answer %v", again, err, moved)
	}
	for _, id := range []string{"move-b", ""} {
		if _, err := move(id); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("MoveRetired of a model the setting no longer holds with request ID %q = %v, want InvalidArgument", id, err)
		}
	}
}

// TestASignInSentAgainWithItsRequestIDGetsTheFirstFlowsLastStep verifies that StartSignIn sent again with the request ID of a sign-in
// that ended streams that sign-in's flow ID and then its last step, and saves no second account, and that another request ID, or none,
// runs a sign-in of its own.
func TestASignInSentAgainWithItsRequestIDGetsTheFirstFlowsLastStep(t *testing.T) {
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Account", Type: credentials.OAuth,
			Run: func(*credentials.Prompter) (credentials.Signed, error) {
				return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: "sk-signed"}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)
	ctx := t.Context()
	address := listing(t)
	count := func() int { return len(s.providers.Every(cfg.In("default"))) }
	signIn := func(id string) []*providerv1.SignInStep {
		t.Helper()
		stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
			Settings: map[string]string{providerconfig.BaseURL: address}, RequestId: id})
		if err != nil {
			t.Fatalf("StartSignIn with request ID %q: %v", id, err)
		}
		defer stream.Close()
		var steps []*providerv1.SignInStep
		for {
			step, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("StartSignIn with request ID %q ended with %v after %v", id, err, steps)
			}
			steps = append(steps, step)
		}
		if len(steps) < 2 || steps[0].GetId() == "" || !steps[len(steps)-1].GetDone() || steps[len(steps)-1].GetAccount().GetName() == "" {
			t.Fatalf("StartSignIn with request ID %q streamed %v, want the flow ID first and a saved account last", id, steps)
		}
		return steps
	}
	first := signIn("sign-a")
	if count() != 1 {
		t.Fatalf("the first sign-in left %d providers, want one", count())
	}
	again := signIn("sign-a")
	if len(again) != 2 || !proto.Equal(again[0], first[0]) || !proto.Equal(again[1], first[len(first)-1]) || count() != 1 {
		t.Fatalf("StartSignIn sent again with its request ID streamed %v with %d providers, want the first flow ID and last step and one "+
			"provider", again, count())
	}
	if other := signIn("sign-b"); other[0].GetId() == first[0].GetId() || count() != 2 {
		t.Fatalf("StartSignIn with another request ID streamed %v with %d providers, want a sign-in of its own", other, count())
	}
	if bare := signIn(""); bare[0].GetId() == first[0].GetId() || count() != 3 {
		t.Fatalf("StartSignIn with no request ID streamed %v with %d providers, want a sign-in of its own", bare, count())
	}
}

// TestAnAnswerSentAgainWithItsRequestIDAnswersOneQuestion verifies that AnswerSignIn sent again with the request ID of an answer that
// was taken answers as the first did and does not answer the question the flow asks next, which a request with another ID answers, and
// that after the flow ended the first request ID still gets its answer while another one finds the flow gone.
func TestAnAnswerSentAgainWithItsRequestIDAnswersOneQuestion(t *testing.T) {
	ways := func() []credentials.SignIn {
		return []credentials.SignIn{{Spec: "acme", Title: "Acme Account", Type: credentials.OAuth,
			Run: func(p *credentials.Prompter) (credentials.Signed, error) {
				one, ok := p.Ask("First", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				two, ok := p.Ask("Second", false)
				if !ok {
					return credentials.Signed{}, credentials.ErrCancelled
				}
				return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: "sk-" + one + "-" + two}}, nil
			}}}
	}
	client, s, cfg := signInClient(t, ways)
	ctx := t.Context()
	stream, err := client.StartSignIn(ctx, &providerv1.StartSignInRequest{Profile: "default", Spec: "acme", Method: credentials.OAuth,
		Settings: map[string]string{providerconfig.BaseURL: listing(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var flow string
	var first *providerv1.AnswerSignInResponse
	answer := func(id, text string) (*providerv1.AnswerSignInResponse, error) {
		return client.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{Profile: "default", Id: flow, Text: text, RequestId: id})
	}
	var last *providerv1.SignInStep
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("StartSignIn ended with %v", err)
		}
		if step.GetId() != "" {
			flow = step.GetId()
		}
		switch step.GetQuestion() {
		case 1:
			if first, err = answer("answer-a", "one"); err != nil {
				t.Fatalf("AnswerSignIn to the first question: %v", err)
			}
		case 2:
			if again, err := answer("answer-a", "one"); err != nil || !proto.Equal(again, first) {
				t.Fatalf("AnswerSignIn sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
			}
			if _, err := answer("answer-b", "two"); err != nil {
				t.Fatalf("AnswerSignIn to the second question: %v", err)
			}
		}
		if step.GetDone() {
			last = step
		}
	}
	if last == nil || last.GetError() != "" {
		t.Fatalf("last step = %v, want the account saved", last)
	}
	if got := savedKey(t, s, cfg, last); got != "sk-one-two" {
		t.Fatalf("saved key = %q, want the first answer to the first question alone and the second answer to the second", got)
	}
	if again, err := answer("answer-a", "one"); err != nil || !proto.Equal(again, first) {
		t.Fatalf("AnswerSignIn sent again with its request ID after the flow ended = %v, %v, want the first answer", again, err)
	}
	if _, err := answer("answer-c", "three"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("AnswerSignIn with another request ID after the flow ended = %v, want NotFound", err)
	}
}
