package codeassist

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// fake mocks Google OAuth and Code Assist API endpoints for tests.
type fake struct {
	mu        sync.Mutex
	calls     []string
	bodies    map[string]map[string]any
	load      func(project string) map[string]any
	onboarded map[string]any
	polls     int
	refreshed int
	refuse    string
}

func (f *fake) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		if f.bodies == nil {
			f.bodies = map[string]map[string]any{}
		}
		f.bodies[r.URL.Path] = body
		w.Header().Set("Content-Type", "application/json")
		reply := func(status int, payload any) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(payload)
		}
		switch r.URL.Path {
		case "/token":
			form, _ := url.ParseQuery(string(data))
			if form.Get("client_secret") != "secret" {
				reply(401, map[string]any{"error": "invalid_client"})
				return
			}
			if f.refuse != "" {
				reply(400, map[string]any{"error": f.refuse, "error_description": "Token has been expired or revoked."})
				return
			}
			if form.Get("grant_type") == "refresh_token" {
				f.refreshed++
				reply(200, map[string]any{"access_token": "renewed", "expires_in": 3599})
				return
			}
			if form.Get("code") != "the-code" || form.Get("code_verifier") == "" {
				reply(400, map[string]any{"error": "invalid_grant"})
				return
			}
			reply(200, map[string]any{"access_token": "access", "refresh_token": "refresh", "expires_in": 3599, "scope": "a b"})
		case "/userinfo":
			reply(200, map[string]any{"email": "me@example.com"})
		case "/v1internal:loadCodeAssist":
			project, _ := body["cloudaicompanionProject"].(string)
			reply(200, f.load(project))
		case "/v1internal:onboardUser":
			reply(200, map[string]any{"name": "operations/onboard-1", "done": false})
		case "/v1internal/operations/onboard-1":
			f.polls++
			reply(200, map[string]any{"name": "operations/onboard-1", "done": true, "response": f.onboarded})
		case "/v1internal:retrieveUserQuota":
			reply(200, map[string]any{"buckets": []any{
				map[string]any{"modelId": "model-a", "remainingFraction": 0.25, "resetTime": "2026-12-06T00:00:00Z", "tokenType": "REQUESTS"},
				map[string]any{"remainingFraction": 0.5},
			}})
		default:
			reply(404, map[string]any{"error": map[string]any{"code": 404, "message": "no such method"}})
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func api(server *httptest.Server) API {
	return API{Spec: "test-assist", Program: "Test CLI", Base: server.URL, Metadata: map[string]any{"pluginType": "GEMINI"}, PollEvery: time.Millisecond,
		Polls: 5}
}

func TestSetupTakesTheTierAndPlanAnAccountHas(t *testing.T) {
	f := &fake{load: func(string) map[string]any {
		return map[string]any{"currentTier": map[string]any{"id": "standard-tier", "name": "Gemini Code Assist"},
			"paidTier":                map[string]any{"id": "g1-ultra-tier", "name": "Google AI Ultra", "availableCredits": []any{map[string]any{"creditType": "GOOGLE_ONE_AI", "creditAmount": "250"}}},
			"cloudaicompanionProject": map[string]any{"id": "projects/managed-1"}}
	}}
	server := f.serve(t)
	got, err := api(server).Setup(context.Background(), os.Getenv, "token", "", Rules{})
	if err != nil || got.Project != "managed-1" || got.Tier != "g1-ultra-tier" || got.Plan != "Google AI Ultra" || got.Credits[OneCredits] != "250" {
		t.Errorf("Setup returned %+v, %v", got, err)
	}
}

func TestSetupOnboardsTheFreeTierWithoutAProject(t *testing.T) {
	f := &fake{load: func(project string) map[string]any {
		if project == "free-1" {
			return map[string]any{"currentTier": map[string]any{"id": "free-tier", "name": "Free"}}
		}
		return map[string]any{"allowedTiers": []any{map[string]any{"id": "free-tier", "isDefault": true, "name": "Free"}}}
	}, onboarded: map[string]any{"cloudaicompanionProject": map[string]any{"id": "free-1"}}}
	server := f.serve(t)
	got, err := api(server).Setup(context.Background(), os.Getenv, "token", "", Rules{FreeWithoutProject: true})
	if err != nil || got.Project != "free-1" || got.Tier != "free-tier" || got.Plan != "Free" || f.polls != 1 {
		t.Errorf("Setup returned %+v, %v after %d polls", got, err, f.polls)
	}
	onboard := f.bodies["/v1internal:onboardUser"]
	if onboard["tierId"] != "free-tier" || onboard["cloudaicompanionProject"] != nil {
		t.Errorf("unexpected onboardUser payload: %v", onboard)
	}
}

func TestSetupTellsWhatOnlyTheUserCanFix(t *testing.T) {
	cases := map[string]struct {
		load  map[string]any
		rules Rules
		want  string
	}{
		"validation": {load: map[string]any{"ineligibleTiers": []any{map[string]any{"reasonCode": "VALIDATION_REQUIRED",
			"reasonMessage": "Verify your account.", "validationUrl": "https://accounts.google.com/v"}}},
			want: "Open https://accounts.google.com/v"},
		"ineligible": {load: map[string]any{"currentTier": map[string]any{"id": "standard-tier"},
			"ineligibleTiers": []any{map[string]any{"reasonCode": "UNSUPPORTED_LOCATION", "reasonMessage": "Not available in your country."}}},
			want: "Not available in your country"},
		"placeholder": {load: map[string]any{"currentTier": map[string]any{"id": "standard-tier"}, "cloudaicompanionProject": "default-cli-project"},
			rules: Rules{Placeholders: []string{"default-cli-project"}}, want: "requires your own Google Cloud project"},
		"project": {load: map[string]any{"projectValidationError": map[string]any{"message": "Project is not allowed"}},
			want: "Google refused the project for Code Assist: Project is not allowed."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			load := c.load
			server := (&fake{load: func(string) map[string]any { return load }}).serve(t)
			_, err := api(server).Setup(context.Background(), os.Getenv, "token", "", c.rules)
			var problem *SetupError
			if !errors.As(err, &problem) || !strings.Contains(problem.Message, c.want) {
				t.Errorf("Setup failed with %v", err)
			}
		})
	}
	server := (&fake{load: func(string) map[string]any { return nil }}).serve(t)
	if _, err := api(server).Setup(context.Background(), os.Getenv, "token", "1234567", Rules{}); err == nil ||
		!strings.Contains(err.Error(), "project number") {
		t.Errorf("expected error for numeric project ID, got %v", err)
	}
}

func TestSetupReadsARefusalGoogleExplains(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"disabled","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",
			"reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/x"}}]}}`)
	}))
	defer server.Close()
	_, err := API{Program: "Test CLI", Base: server.URL}.Setup(context.Background(), os.Getenv, "token", "", Rules{})
	var problem *SetupError
	if !errors.As(err, &problem) || problem.Link != "https://forms.gle/x" || !strings.Contains(problem.Message, "disabled Test CLI") {
		t.Errorf("unexpected error for suspended account: %v", err)
	}
}

func TestQuotaGivesEachModelsBucket(t *testing.T) {
	server := (&fake{}).serve(t)
	buckets, err := api(server).Quota(context.Background(), os.Getenv, "token", "p")
	if err != nil || len(buckets) != 1 || buckets[0].Model != "model-a" || buckets[0].Remaining != 0.25 || buckets[0].Resets.IsZero() {
		t.Fatalf("Quota returned %+v, %v", buckets, err)
	}
	usage := Usage("google", "Google AI Ultra", BucketLimits(buckets), map[string]string{OneCredits: "40"})
	if usage.Plan != "Google AI Ultra" || len(usage.Windows) != 1 || *usage.Windows[0].Used != 75 || !usage.Windows[0].Model ||
		usage.Details[0] != "Google AI credits left: 40" {
		t.Errorf("unexpected usage: %+v", usage)
	}
}

// signinAt redirects OAuth endpoints to the test server for the duration of the test.
func signinAt(t *testing.T, server *httptest.Server) {
	t.Helper()
	authorize, token, userinfo := authorizeURL, tokenURL, userinfoURL
	authorizeURL, tokenURL, userinfoURL = server.URL+"/authorize", server.URL+"/token", server.URL+"/userinfo"
	t.Cleanup(func() { authorizeURL, tokenURL, userinfoURL = authorize, token, userinfo })
}

var client = Client{Spec: "test-assist", Program: "Test CLI", ID: "client", Secret: "secret", Scopes: []string{"a", "b"}, Host: "localhost",
	Port: 51121, Path: "/callback"}

// prompter creates a test Prompter that derives input from the displayed authorization URL.
func prompter(answer func(link string) string) *credentials.Prompter {
	var shown string
	return &credentials.Prompter{Ctx: context.Background(), Out: io.Discard, Env: os.Getenv,
		Show: func(link, _ string) { shown = link },
		Ask:  func(string, bool) (string, bool) { return answer(shown), true }}
}

func TestASignInPastesWhatTheBrowserEndsOn(t *testing.T) {
	server := (&fake{}).serve(t)
	signinAt(t, server)
	var link *url.URL
	tokens, err := SignIn(prompter(func(shown string) string {
		link, _ = url.Parse(shown)
		return link.Query().Get("redirect_uri") + "?state=" + link.Query().Get("state") + "&code=the-code&scope=a"
	}), client, FlowPaste)
	if err != nil || tokens.Access != "access" || tokens.Refresh != "refresh" || tokens.Email != "me@example.com" || tokens.Expiry.Before(time.Now()) {
		t.Fatalf("SignIn returned %+v, %v", tokens, err)
	}
	query := link.Query()
	if query.Get("redirect_uri") != "http://localhost:51121/callback" || query.Get("code_challenge_method") != "S256" ||
		query.Get("access_type") != "offline" || query.Get("scope") != "a b" || query.Get("prompt") != "" {
		t.Errorf("unexpected authorization query: %v", query)
	}
	_, err = SignIn(prompter(func(string) string { return "http://localhost:51121/callback?state=other&code=the-code" }), client, FlowPaste)
	var failure *credentials.AuthError
	if !errors.As(err, &failure) || failure.Code != "state_mismatch" {
		t.Errorf("expected state_mismatch error, got %v", err)
	}
	paged := client
	paged.CodePage, paged.Consent = "https://codeassist.google.com/authcode", true
	tokens, err = SignIn(prompter(func(shown string) string {
		link, _ = url.Parse(shown)
		return "https://codeassist.google.com/authcode?code=the-code"
	}), paged, FlowPaste)
	if err != nil || tokens.Access != "access" || link.Query().Get("redirect_uri") != paged.CodePage || link.Query().Get("prompt") != "consent" {
		t.Errorf("CodePage sign-in returned %+v, %v (link=%v)", tokens, err, link)
	}
}

// TestAPastedAddressOfAnotherSignInIsRefused verifies that a pasted address with another sign-in's state, or with none, is refused
// before its code or error is used, that the sign-in asks again and signs in with the address of its own, and that it ends refused
// when every pasted address belongs elsewhere. An address of the code page with another state is refused the same way.
func TestAPastedAddressOfAnotherSignInIsRefused(t *testing.T) {
	server := (&fake{}).serve(t)
	signinAt(t, server)
	for _, stray := range []string{"?state=other&code=the-code", "?code=the-code", "?state=other&error=access_denied"} {
		answers := 0
		tokens, err := SignIn(prompter(func(shown string) string {
			answers++
			link, _ := url.Parse(shown)
			if answers == 1 {
				return link.Query().Get("redirect_uri") + stray
			}
			return link.Query().Get("redirect_uri") + "?state=" + link.Query().Get("state") + "&code=the-code"
		}), client, FlowPaste)
		if err != nil || tokens.Access != "access" || answers != 2 {
			t.Fatalf("after the stray address %s the sign-in returned %+v, %v after %d answers, want it to ask again and sign in", stray,
				tokens, err, answers)
		}
		_, err = SignIn(prompter(func(shown string) string {
			link, _ := url.Parse(shown)
			return link.Query().Get("redirect_uri") + stray
		}), client, FlowPaste)
		var failure *credentials.AuthError
		if !errors.As(err, &failure) || failure.Code != "state_mismatch" {
			t.Errorf("only stray addresses %s gave %v, want state_mismatch", stray, err)
		}
	}
	paged := client
	paged.CodePage = "https://codeassist.google.com/authcode"
	_, err := SignIn(prompter(func(string) string { return "https://codeassist.google.com/authcode?code=the-code&state=other" }), paged,
		FlowPaste)
	var failure *credentials.AuthError
	if !errors.As(err, &failure) || failure.Code != "state_mismatch" {
		t.Errorf("a code page address of another sign-in gave %v, want state_mismatch", err)
	}
}

// TestAnAutomaticSignInFollowsWhereTheBrowserIs verifies that a sign-in left to choose its flow listens for the browser and sends the
// link to open when the browser's return reaches the flow, and asks for the address the browser ends on when the user's browser is on
// another computer and nothing relays its return.
func TestAnAutomaticSignInFollowsWhereTheBrowserIs(t *testing.T) {
	server := (&fake{}).serve(t)
	signinAt(t, server)
	local := client
	local.Port = 0
	opened := ""
	here := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard, Env: os.Getenv,
		Ask: func(label string, _ bool) (string, bool) {
			t.Errorf("the browser flow asked %q", label)
			return "", false
		},
		Open: func(link string) error {
			opened = link
			address, err := url.Parse(link)
			if err != nil {
				return err
			}
			back, err := url.Parse(address.Query().Get("redirect_uri"))
			if err != nil {
				return err
			}
			back.Host = "127.0.0.1:" + back.Port()
			back.RawQuery = url.Values{"state": {address.Query().Get("state")}, "code": {"the-code"}}.Encode()
			go func() {
				if reply, err := http.Get(back.String()); err == nil {
					reply.Body.Close()
				}
			}()
			return nil
		}}
	tokens, err := SignIn(here, local, FlowAuto)
	if err != nil || tokens.Access != "access" || opened == "" {
		t.Fatalf("browser sign-in returned %+v, %v (opened %q)", tokens, err, opened)
	}
	asked := false
	elsewhere := prompter(func(shown string) string {
		asked = true
		link, _ := url.Parse(shown)
		return link.Query().Get("redirect_uri") + "?state=" + link.Query().Get("state") + "&code=the-code"
	})
	elsewhere.Remote = true
	if tokens, err := SignIn(elsewhere, client, FlowAuto); err != nil || tokens.Access != "access" || !asked {
		t.Fatalf("sign-in for a browser elsewhere returned %+v, %v (asked for the address %t)", tokens, err, asked)
	}
}

func TestARenewalKeepsItsRefreshTokenAndTellsADeadOne(t *testing.T) {
	f := &fake{}
	server := f.serve(t)
	signinAt(t, server)
	tokens, err := Refresh(context.Background(), os.Getenv, client, "refresh", time.Second)
	if err != nil || tokens.Access != "renewed" || tokens.Refresh != "refresh" {
		t.Errorf("Refresh returned %+v, %v", tokens, err)
	}
	f.refuse = "invalid_grant"
	_, err = Refresh(context.Background(), os.Getenv, client, "refresh", time.Second)
	var failure *credentials.AuthError
	if !errors.As(err, &failure) || !failure.Relogin || !strings.Contains(failure.Message, "Token has been expired or revoked.") {
		t.Errorf("expected relogin error for revoked token, got %v", err)
	}
}

type specs struct{ base string }

func (s specs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "test-assist", DisplayName: "Test Assist", SignIn: true, BaseURL: s.base, Mode: provider.ModeGeminiNative,
		Auth: provider.AuthOAuth, Account: AccountSettings()}}
}

// profile sets up a temporary config profile with a test-assist provider pointing at server.
func profile(t *testing.T, server *httptest.Server) (*provider.Provider, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	providers.Registry.Register(specs{base: server.URL})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "test-assist", "assist", "Assist", ""); err != nil {
		t.Fatal(err)
	}
	return providers, settings
}

// account creates and reads back a test-assist account with the given fields.
func account(t *testing.T, providers *provider.Provider, settings *config.Config, fields map[string]any) credentials.Account {
	t.Helper()
	name, err := providers.Connect(settings, "assist", "", "", "me@example.com", fields)
	if err != nil {
		t.Fatal(err)
	}
	return reread(t, providers, settings, name)
}

func reread(t *testing.T, providers *provider.Provider, settings *config.Config, name string) credentials.Account {
	t.Helper()
	instance, ok := providers.Instance(settings, "assist")
	if !ok {
		t.Fatal("provider instance missing")
	}
	return credentials.Account{Name: name, Provider: instance, Fields: instance.AccountFields(name)}
}

func kindAt(server *httptest.Server) Kind {
	return Kind{Client: client, API: func(credentials.Account) API { return api(server) },
		Wanted:  func(credentials.Account) string { return "" },
		Headers: func(credentials.Account) map[string]string { return map[string]string{"User-Agent": "test/1"} }}
}

func TestAnAccountIsSetUpAndRenewedBeforeItsFirstRequest(t *testing.T) {
	f := &fake{load: func(string) map[string]any {
		return map[string]any{"currentTier": map[string]any{"id": "standard-tier", "name": "Standard"}, "cloudaicompanionProject": "proj-9"}
	}}
	server := f.serve(t)
	signinAt(t, server)
	providers, settings := profile(t, server)
	source := Source{Kind: kindAt(server)}
	acc := account(t, providers, settings, map[string]any{AccessToken: "old", RefreshToken: "refresh",
		Expiry: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)})
	if _, ok := source.Credential(acc); ok {
		t.Error("expected no credential for account without project")
	}
	if why, ok := source.Why(acc); !ok || !strings.Contains(why, "Code Assist project") {
		t.Errorf("unexpected Why output: %q", why)
	}
	if !source.Due(acc) {
		t.Fatal("expected expired account without project to be due")
	}
	if renewed, err := source.Renew(context.Background(), acc); !renewed || err != nil {
		t.Fatalf("Renew returned %v, %v", renewed, err)
	}
	acc = reread(t, providers, settings, acc.Name)
	credential, ok := source.Credential(acc)
	if !ok || credential.APIKey != "renewed" || credential.Project != "proj-9" || credential.Headers["User-Agent"] != "test/1" ||
		credential.Expires.Before(time.Now()) || acc.Fields.GetString(TierField) != "standard-tier" {
		t.Errorf("unexpected credential: %+v, ok=%v", credential, ok)
	}
	if source.Due(acc) {
		t.Error("expected renewed and provisioned account not to be due")
	}
}

func TestASetupThatFailedWaitsAndSaysWhy(t *testing.T) {
	server := (&fake{load: func(string) map[string]any {
		return map[string]any{"ineligibleTiers": []any{map[string]any{"reasonCode": "VALIDATION_REQUIRED", "reasonMessage": "Verify.",
			"validationUrl": "https://accounts.google.com/v"}}}
	}}).serve(t)
	providers, settings := profile(t, server)
	source := Source{Kind: kindAt(server)}
	acc := account(t, providers, settings, map[string]any{AccessToken: "token", RefreshToken: "refresh",
		Expiry: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	if _, err := source.Renew(context.Background(), acc); err == nil {
		t.Fatal("expected setup failure to return an error")
	}
	acc = reread(t, providers, settings, acc.Name)
	if source.Due(acc) {
		t.Error("expected failed setup to back off before retry")
	}
	if why, _ := source.Why(acc); !strings.Contains(why, "Open https://accounts.google.com/v") {
		t.Errorf("unexpected Why output: %q", why)
	}
}

func TestABorrowedSignInIsRenewedIntoTheAccount(t *testing.T) {
	f := &fake{load: func(string) map[string]any {
		return map[string]any{"currentTier": map[string]any{"id": "standard-tier"}, "cloudaicompanionProject": "proj-b"}
	}}
	server := f.serve(t)
	signinAt(t, server)
	providers, settings := profile(t, server)
	imported := Imported{Access: "program-token", Refresh: "program-refresh", Expiry: time.Now().Add(-time.Minute), Email: "me@example.com"}
	borrowed := &Borrowed{Kind: kindAt(server), Importer: Importer{Program: "Test CLI",
		Read:   func(func(string) string) (Imported, bool) { return imported, true },
		Places: func(func(string) string) []string { return []string{"~/.test"} }, Login: "Run test login."}}
	acc := account(t, providers, settings, map[string]any{providerconfig.Program: "Test CLI"})
	if _, ok := borrowed.Credential(acc); ok {
		t.Error("expected no credential for borrowed account without project")
	}
	if !borrowed.Due(acc) {
		t.Fatal("expected borrowed account with expired token and no project to be due")
	}
	if _, err := borrowed.Renew(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	acc = reread(t, providers, settings, acc.Name)
	credential, ok := borrowed.Credential(acc)
	if !ok || credential.APIKey != "renewed" || credential.Project != "proj-b" || credential.Origin != credentials.External ||
		credential.Source != "Test CLI" {
		t.Errorf("unexpected borrowed credential: %+v, ok=%v", credential, ok)
	}
	// When the external program re-authenticates, prefer its newer token over the previously refreshed one.
	imported = Imported{Access: "new-program-token", Refresh: "new-refresh", Expiry: time.Now().Add(time.Hour)}
	if credential, _ := borrowed.Credential(acc); credential.APIKey != "new-program-token" {
		t.Errorf("expected new external token, got %q", credential.APIKey)
	}
	if borrowed.Due(acc) {
		t.Error("expected fresh external sign-in not to be due")
	}
	if f.refreshed != 1 {
		t.Errorf("expected 1 token refresh, got %d", f.refreshed)
	}
}

func TestBaseNamesTheAPIVersion(t *testing.T) {
	for base, want := range map[string]string{"": "https://cloudcode-pa.googleapis.com/v1internal",
		"https://daily-cloudcode-pa.googleapis.com/": "https://daily-cloudcode-pa.googleapis.com/v1internal",
		"https://aicode.googleapis.com/v1alpha":      "https://aicode.googleapis.com/v1alpha"} {
		if got := Base(base); got != want {
			t.Errorf("Base(%q) = %q, want %q", base, got, want)
		}
	}
}
