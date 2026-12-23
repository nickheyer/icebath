package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// groupKinds declares one kind of each group a kind is offered under besides the one found on the computer.
type groupKinds struct{}

func (groupKinds) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "vendor-b", DisplayName: "Vendor B", BaseURL: "https://vendor-b.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey},
		{Name: "router-a", DisplayName: "Router A", BaseURL: "https://router-a.test/v1", Mode: provider.ModeChatCompletions,
			Auth: provider.AuthAPIKey, Aggregator: true},
		{Name: "local-a", DisplayName: "Local A", BaseURL: "http://127.0.0.1:9/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthNone,
			Local: true},
		{Name: "cloud-a", DisplayName: "Cloud A", BaseURL: "https://cloud-a.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey},
	}
}

// TestProviderKindGroupingAndOrder verifies that Specs offers kinds grouped and ordered as a client shows them: the kind whose
// credential was found on the icebath computer first, then online kinds, gateways and self-hosted kinds, each by name, with the heading
// of each group, and that a kind already added leaves the found group.
func TestProviderKindGroupingAndOrder(t *testing.T) {
	s, cfg, path := serving(t)
	s.providers.Register(groupKinds{})
	t.Setenv("ICEBATH_TEST_ACME_KEY", "sk-found")
	listed, err := s.Specs(context.Background(), &providerv1.SpecsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var names, titles []string
	for _, spec := range listed.GetSpecs() {
		names, titles = append(names, spec.GetName()), append(titles, spec.GetGroupTitle())
	}
	if want := []string{"acme", "cloud-a", "vendor-b", "router-a", "local-a"}; !slices.Equal(names, want) {
		t.Fatalf("kinds in order = %v, want %v", names, want)
	}
	if want := []string{"Found on the icebath computer", "Online", "Online", "Gateways", "Self-hosted"}; !slices.Equal(titles, want) {
		t.Fatalf("group headings = %v, want %v", titles, want)
	}
	for _, spec := range listed.GetSpecs() {
		if skips := spec.GetName() == "acme" || spec.GetName() == "local-a"; spec.GetSkipsCredentials() != skips {
			t.Errorf("%s skips_credentials = %v, want %v", spec.GetName(), spec.GetSkipsCredentials(), skips)
		}
	}
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n")
	listed, err = s.Specs(context.Background(), &providerv1.SpecsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range listed.GetSpecs() {
		if spec.GetName() == "acme" && spec.GetGroup() != providerv1.SpecGroup_SPEC_GROUP_ONLINE {
			t.Fatalf("acme once added = %v, want it among the online kinds", spec)
		}
	}
}

// TestProvidersListedByGroupThenName verifies that List puts a turned off provider after the others, whatever its name, and orders
// providers of one group by name.
func TestProvidersListedByGroupThenName(t *testing.T) {
	s, cfg, path := serving(t)
	filed(t, cfg, path, "providers:\n  alpha:\n    type: acme\n    title: Alpha\n    enabled: false\n  gamma:\n    type: acme\n"+
		"    title: Gamma\n  beta:\n    type: acme\n    title: Beta\n")
	listed, err := s.List(context.Background(), &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range listed.GetProviders() {
		names = append(names, entry.GetName())
	}
	if !slices.Equal(names, []string{"beta", "gamma", "alpha"}) {
		t.Fatalf("providers in order = %v, want beta, gamma, then the turned off alpha", names)
	}
	if off := listed.GetProviders()[2]; off.GetGroup() != providerv1.ProviderGroup_PROVIDER_GROUP_TURNED_OFF || off.GetGroupTitle() != "Turned off" {
		t.Fatalf("turned off provider = %v, want its group and heading", off)
	}
	for _, c := range []struct {
		message *providerv1.Provider
		want    providerv1.ProviderGroup
	}{
		{&providerv1.Provider{Ready: true, Usable: true}, providerv1.ProviderGroup_PROVIDER_GROUP_READY},
		{&providerv1.Provider{Usable: true}, providerv1.ProviderGroup_PROVIDER_GROUP_NOT_CONNECTED},
		{&providerv1.Provider{}, providerv1.ProviderGroup_PROVIDER_GROUP_UNAVAILABLE},
		{&providerv1.Provider{Ready: true, Usable: true, Disabled: true}, providerv1.ProviderGroup_PROVIDER_GROUP_TURNED_OFF},
	} {
		if got := providerGroup(c.message); got != c.want {
			t.Errorf("providerGroup(%v) = %v, want %v", c.message, got, c.want)
		}
	}
}

// TestAccountActionsAndTrouble verifies the actions an account offers and what its trouble says: a key account is connected again
// with a key, a sign-in account with a sign-in, the order moves depend on the place, a key read from a variable can be stored, and
// every account can be renamed and removed.
func TestAccountActionsAndTrouble(t *testing.T) {
	s, cfg, path := serving(t)
	t.Setenv("ICEBATH_TEST_ACME_KEY", "sk-from-variable")
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    accounts:\n      first:\n        title: First\n        api_key: sk-1\n"+
		"        priority: 0\n      second:\n        title: Second\n        key_env: ICEBATH_TEST_ACME_KEY\n        priority: 1\n")
	listed, err := s.List(context.Background(), &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	accounts := listed.GetProviders()[0].GetAccounts()
	if len(accounts) != 2 {
		t.Fatalf("accounts = %v, want two", accounts)
	}
	for _, account := range accounts {
		got := account.GetActions()
		want := []providerv1.AccountAction{providerv1.AccountAction_ACCOUNT_ACTION_EDIT_KEY, providerv1.AccountAction_ACCOUNT_ACTION_ROTATION}
		if account.GetPlace() == 0 {
			want = append(want, providerv1.AccountAction_ACCOUNT_ACTION_MOVE_DOWN)
		} else {
			want = append(want, providerv1.AccountAction_ACCOUNT_ACTION_MOVE_UP)
		}
		if account.GetKeyEnv() != "" {
			want = append(want, providerv1.AccountAction_ACCOUNT_ACTION_STORE_KEY)
		}
		want = append(want, providerv1.AccountAction_ACCOUNT_ACTION_RENAME, providerv1.AccountAction_ACCOUNT_ACTION_REMOVE)
		if !slices.Equal(got, want) || account.GetSignsIn() {
			t.Errorf("account %s at %d: actions %v, signs in %v, want %v as a key account", account.GetName(), account.GetPlace(), got,
				account.GetSignsIn(), want)
		}
	}
	instance, _ := s.providers.Instance(cfg.In("default"), "acme")
	signsIn := &providerv1.Account{Name: "first", Auth: string(provider.AuthOAuth), Renewable: true, Status: "needs_sign_in"}
	signsIn.SignsIn = accountSignsIn(instance, signsIn)
	actions := accountActions(instance, signsIn)
	if !signsIn.GetSignsIn() || actions[0] != providerv1.AccountAction_ACCOUNT_ACTION_SIGN_IN ||
		!slices.Contains(actions, providerv1.AccountAction_ACCOUNT_ACTION_RENEW) || !slices.Contains(actions, providerv1.AccountAction_ACCOUNT_ACTION_CLEAR_LIMIT) {
		t.Fatalf("sign-in account actions = %v, want sign in, renew and clear limit", actions)
	}
	for _, c := range []struct {
		account *providerv1.Account
		want    string
	}{
		{&providerv1.Account{Status: "limited", Resets: timestamppb.New(time.Now().Add(time.Hour))}, "Limit reached until "},
		{&providerv1.Account{Status: "limited"}, "Limit reached."},
		{&providerv1.Account{Status: "needs_sign_in"}, "Sign-in expired. Sign in again."},
		{&providerv1.Account{Status: "dead"}, "rejected this account. Enter a new key."},
		{&providerv1.Account{Status: "dead", SignsIn: true}, "rejected this account. Sign in again."},
		{&providerv1.Account{Status: "unavailable", Missing: "ICEBATH_TEST_ACME_KEY is empty."}, "ICEBATH_TEST_ACME_KEY is empty."},
		{&providerv1.Account{Status: "ready"}, ""},
	} {
		got := accountTrouble(instance, c.account)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("trouble of %v = %q, want %q", c.account, got, c.want)
		}
	}
}

// TestGuardAnswersFollowWhereThePickGoes verifies the answers a client may offer: none without warnings, only another model when the
// guards never allow the pick, always or another for a pick saved to a setting, and once, always when lasting, or another for a switch.
func TestGuardAnswersFollowWhereThePickGoes(t *testing.T) {
	warned := []*providerv1.ModelWarning{{Kind: "expensive"}}
	once, always, other := providerv1.GuardAnswer_GUARD_ANSWER_ONCE, providerv1.GuardAnswer_GUARD_ANSWER_ALWAYS, providerv1.GuardAnswer_GUARD_ANSWER_OTHER
	for _, c := range []struct {
		response *providerv1.GuardResponse
		setting  bool
		want     []providerv1.GuardAnswer
	}{
		{&providerv1.GuardResponse{}, false, nil},
		{&providerv1.GuardResponse{Warnings: warned, Never: true, Lasting: true}, true, []providerv1.GuardAnswer{other}},
		{&providerv1.GuardResponse{Warnings: warned}, true, []providerv1.GuardAnswer{always, other}},
		{&providerv1.GuardResponse{Warnings: warned}, false, []providerv1.GuardAnswer{once, other}},
		{&providerv1.GuardResponse{Warnings: warned, Lasting: true}, false, []providerv1.GuardAnswer{once, always, other}},
	} {
		if got := guardAnswers(c.response, c.setting); !slices.Equal(got, c.want) {
			t.Errorf("guardAnswers(%v, setting=%v) = %v, want %v", c.response, c.setting, got, c.want)
		}
	}
}

// TestLimitFieldsCoverEveryOverride verifies that Limits describes every field a limit has, each by a Limit field of its name, in the
// order the override keys are checked, with a title and a sentence each.
func TestLimitFieldsCoverEveryOverride(t *testing.T) {
	s, _, _ := serving(t)
	listed, err := s.Limits(context.Background(), &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	fields := (&providerv1.Limit{}).ProtoReflect().Descriptor().Fields()
	var keys []string
	for i, field := range listed.GetFields() {
		if fields.ByName(protoreflect.Name(field.GetName())) == nil {
			t.Errorf("field %q is no field of Limit", field.GetName())
		}
		if field.GetTitle() == "" || !strings.HasSuffix(field.GetAbout(), ".") || field.GetKind() == providerv1.LimitFieldKind_LIMIT_FIELD_KIND_UNSPECIFIED {
			t.Errorf("field %v lacks a title, a sentence or a kind", field)
		}
		keys = append(keys, models.OverrideFields()[i].Key)
	}
	if !slices.Equal(keys, overrideFields) {
		t.Fatalf("override keys of the fields = %v, want every checked key %v", keys, overrideFields)
	}
}

// TestSetModelsAddsAndRemovesSingleModels verifies that SetModels changes single models on the list as it stands, keeping the others,
// and that taking the last one off shows every model again.
func TestSetModelsAddsAndRemovesSingleModels(t *testing.T) {
	s, cfg, path := serving(t)
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    models: [model-a]\n")
	ctx := context.Background()
	for _, c := range []struct {
		add, remove, want []string
	}{
		{[]string{"model-b"}, nil, []string{"model-a", "model-b"}},
		{[]string{"model-b"}, nil, []string{"model-a", "model-b"}},
		{nil, []string{"model-a"}, []string{"model-b"}},
		{nil, []string{"model-b"}, nil},
	} {
		set, err := s.SetModels(ctx, &providerv1.SetModelsRequest{Profile: "default", Provider: "acme", Add: c.add, Remove: c.remove})
		if err != nil {
			t.Fatal(err)
		}
		if got := set.GetProvider().GetModels(); !slices.Equal(got, c.want) {
			t.Fatalf("models after add %v and remove %v = %v, want %v", c.add, c.remove, got, c.want)
		}
	}
}

// TestConnectWithAKindAddsTheProviderAndTakesItAwayOnRefusal verifies that Connect given a kind instead of a provider adds the provider
// for the account, reports it added, and takes it away again when the provider refuses the key.
func TestConnectWithAKindAddsTheProviderAndTakesItAwayOnRefusal(t *testing.T) {
	s, cfg, _ := serving(t)
	ctx := context.Background()
	connected, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default", Spec: "acme", BaseUrl: listing(t),
		Fields: map[string]string{providerconfig.APIKeyField: "sk-good"}})
	if err != nil {
		t.Fatal(err)
	}
	if !connected.GetAdded() || connected.GetProvider().GetSpec() != "acme" || connected.GetAccount() == nil {
		t.Fatalf("Connect with a kind = %v, want a new acme provider with the account", connected)
	}
	if _, err := s.Remove(ctx, &providerv1.RemoveRequest{Profile: "default", Provider: connected.GetProvider().GetName()}); err != nil {
		t.Fatal(err)
	}
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid key"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(rejecting.Close)
	if _, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default", Spec: "acme", BaseUrl: rejecting.URL + "/v1",
		Fields: map[string]string{providerconfig.APIKeyField: "sk-bad"}}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("Connect with a refused key err = %v, want PermissionDenied", err)
	}
	if left := s.providers.Every(cfg.In("default")); len(left) != 0 {
		t.Fatalf("providers after a refused Connect = %d, want the added one taken away", len(left))
	}
	if _, err := s.Connect(ctx, &providerv1.ConnectRequest{Profile: "default",
		Fields: map[string]string{providerconfig.APIKeyField: "sk-bad"}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Connect with neither a provider nor a kind err = %v, want InvalidArgument", err)
	}
}
