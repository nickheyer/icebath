package server

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

type kinds struct{}

func (kinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// serving creates a test ProviderService, config, and config.yaml path with guards registered.
func serving(t *testing.T) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(kinds{})
	keys := credentials.New()
	keys.Register(credentials.Keyed{Provider: "acme", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	s := &service{config: cfg, providers: p, transports: transport.New(cfg), credentials: keys, models: models.New(cfg, &p.Registry)}
	s.guard()
	t.Cleanup(func() { _ = s.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return s, cfg, filepath.Join(cfg.ProfileDir("default"), "config.yaml")
}

// filed writes text to config.yaml and triggers a config write so formatting matches icebath output.
func filed(t *testing.T, cfg *config.Config, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return reread(t, path)
}

func reread(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// replaced applies exact single-occurrence string replacements to text.
func replaced(t *testing.T, text string, pairs ...string) string {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		if n := strings.Count(text, pairs[i]); n != 1 {
			t.Fatalf("expected 1 occurrence of %q, found %d:\n%s", pairs[i], n, text)
		}
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	return text
}

// Provider configuration using environment variable references.
const written = `providers:
  acme:
    type: acme
    title: ${ACME_TEAM} models
    base_url: https://${ACME_HOST}/v1
    default_model: ${ACME_MODEL}
    models:
      - a1
      - ${ACME_MODEL}
    on_exhausted: ${ACME_EXHAUSTED}
    ignored:
      - ${ACME_SOURCE}
    accounts:
      work:
        title: ${ACME_TEAM} work
        key_env: ${ACME_SOURCE}
models:
  overrides:
    acme:
      _default:
        supports_tools: true
`

// Environment variable values that must remain unexpanded in RPC responses.
func referenced(t *testing.T) {
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_TEAM", "Platform")
	t.Setenv("ACME_MODEL", "a2")
	t.Setenv("ACME_EXHAUSTED", "rotate")
	t.Setenv("ACME_SOURCE", "ACME_SECRET_SOURCE")
}

func TestListedAsWritten(t *testing.T) {
	s, cfg, path := serving(t)
	referenced(t)
	ctx := context.Background()
	filed(t, cfg, path, written)
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetProviders()) != 1 {
		t.Fatalf("listed %v", listed.GetProviders())
	}
	entry := listed.GetProviders()[0]
	switch {
	case entry.GetDisplayName() != "${ACME_TEAM} models":
		t.Fatalf("DisplayName = %q", entry.GetDisplayName())
	case entry.GetBaseUrl() != "https://${ACME_HOST}/v1":
		t.Fatalf("BaseUrl = %q", entry.GetBaseUrl())
	case entry.GetDefaultModel() != "${ACME_MODEL}":
		t.Fatalf("DefaultModel = %q", entry.GetDefaultModel())
	case !slices.Equal(entry.GetModels(), []string{"a1", "${ACME_MODEL}"}):
		t.Fatalf("Models = %v", entry.GetModels())
	case entry.GetOnExhausted() != "${ACME_EXHAUSTED}":
		t.Fatalf("OnExhausted = %q", entry.GetOnExhausted())
	case !slices.Equal(entry.GetIgnored(), []string{"${ACME_SOURCE}"}):
		t.Fatalf("Ignored = %v", entry.GetIgnored())
	case len(entry.GetAccounts()) != 1 || entry.GetAccounts()[0].GetTitle() != "${ACME_TEAM} work" || entry.GetAccounts()[0].GetKeyEnv() != "${ACME_SOURCE}":
		t.Fatalf("Accounts = %v", entry.GetAccounts())
	}
	// Expanded variable values must not appear anywhere in the List response.
	text, err := protojson.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"acme.example", "Platform", "ACME_SECRET_SOURCE"} {
		if strings.Contains(string(text), value) {
			t.Fatalf("listing leaked expanded value %q:\n%s", value, text)
		}
	}
	// Expanded values must not appear in Limits either.
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(limits.GetLimits()) != 1 || !limits.GetLimits()[0].GetTools() || limits.GetLimits()[0].GetProviderTitle() != "${ACME_TEAM} models" {
		t.Fatalf("limits = %v", limits.GetLimits())
	}
}

func TestSavedBackAsWritten(t *testing.T) {
	s, cfg, path := serving(t)
	referenced(t)
	ctx := context.Background()
	before := filed(t, cfg, path, written)
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	entry := listed.GetProviders()[0]
	// Saving back the shown base URL must leave config.yaml unchanged.
	if err := cfg.Change(entry.GetSection()+".base_url", entry.GetBaseUrl()); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("saving shown base_url modified config.yaml:\n%s", got)
	}
	// Saving back models, default_model, and ignored must also leave config.yaml unchanged.
	if err := cfg.Change(entry.GetSection()+".models", []any{"a1", "${ACME_MODEL}"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change(entry.GetSection()+".ignored", []any{"${ACME_SOURCE}"}); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("saving shown lists modified config.yaml:\n%s", got)
	}
	// Writing a new URL with a variable reference expands it for validation while storing it unexpanded.
	if err := cfg.Change(entry.GetSection()+".base_url", "https://${ACME_HOST}/v2"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "${ACME_HOST}/v1", "${ACME_HOST}/v2"); got != want {
		t.Fatalf("updated base_url:\n%s\nwant:\n%s", got, want)
	}
	if err := cfg.Change(entry.GetSection()+".base_url", "https://${ACME_NOWHERE}/v1"); err == nil || !strings.Contains(err.Error(), "ACME_NOWHERE is not set") {
		t.Fatalf("expected error for unset variable, got: %v", err)
	}
	// Renaming with the shown display name preserves the variable reference while deriving the key from the expanded name.
	before = reread(t, path)
	renamed, err := s.Rename(ctx, &providerv1.RenameRequest{Profile: "default", Provider: "acme", Title: entry.GetDisplayName()})
	if err != nil {
		t.Fatal(err)
	}
	if moved := renamed.GetProvider(); moved.GetName() != "acme-team-models" || moved.GetDisplayName() != "${ACME_TEAM} models" {
		t.Fatalf("renamed to %q (display %q)", moved.GetName(), moved.GetDisplayName())
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n    type", "\n  acme-team-models:\n    type", "\n    acme:\n      _default",
		"\n    acme-team-models:\n      _default"); got != want {
		t.Fatalf("after rename:\n%s\nwant:\n%s", got, want)
	}
	// Saving back a limit preserves its references.
	before = reread(t, path)
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLimit(ctx, &providerv1.SetLimitRequest{Profile: "default", Limit: limits.GetLimits()[0]}); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("saving shown limit modified config.yaml:\n%s", got)
	}
}

func TestRenamesThroughTheGuards(t *testing.T) {
	_, cfg, path := serving(t)
	referenced(t)
	before := filed(t, cfg, path, `providers:
  # (primary provider)
  acme:
    type: acme
    title: Acme main # shown in lists
    account: work
    accounts:
      # (first account)
      work:
        title: Work
        key_env: ${ACME_SOURCE}
  # (spare provider)
  other:
    type: acme
models:
  overrides:
    # (primary provider limits)
    acme:
      _default:
        supports_tools: true # set by hand
`)
	// Renaming a provider updates its key in place along with referencing overrides.
	if err := cfg.Rename("providers.acme", "team"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n", "\n  team:\n", "\n    acme:\n", "\n    team:\n"); got != want {
		t.Fatalf("after provider rename:\n%s\nwant:\n%s", got, want)
	}
	// Renaming an account updates its key in place along with the provider's selected account.
	before = reread(t, path)
	if err := cfg.Rename("providers.team.accounts.work", "office"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n      work:\n", "\n      office:\n", "account: work", "account: office"); got != want {
		t.Fatalf("after account rename:\n%s\nwant:\n%s", got, want)
	}
	// Renaming a limits entry moves it to the target provider in place.
	before = reread(t, path)
	if err := cfg.Rename(modelsconfig.Overrides+".team", "other"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n    team:\n", "\n    other:\n"); got != want {
		t.Fatalf("after limits rename:\n%s\nwant:\n%s", got, want)
	}
	// Invalid renames fail without modifying config.yaml.
	before = reread(t, path)
	for _, refused := range []struct{ key, to string }{
		{modelsconfig.Overrides + ".other", "nobody"},
		{modelsconfig.Overrides, "limits"},
		{"providers.team", "Not a key"},
		{"providers.team", "other"},
		{"providers.team.title", "name"},
		{"providers.team.accounts", "logins"},
		{"providers.team.accounts.office", "Not a key"},
		{"providers.nobody", "someone"},
	} {
		if err := cfg.Rename(refused.key, refused.to); err == nil {
			t.Fatalf("%s unexpectedly renamed to %s", refused.key, refused.to)
		}
		if got := reread(t, path); got != before {
			t.Fatalf("failed rename of %s modified config.yaml:\n%s", refused.key, got)
		}
	}
}

func TestConfigRPCsAndModelTimeouts(t *testing.T) {
	s, cfg, _ := serving(t)
	ctx := context.Background()
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", Name: "acme"}); err != nil {
		t.Fatal(err)
	}
	// Missing provider returns NotFound.
	if _, err := s.SetDefaultModel(ctx, &providerv1.SetDefaultModelRequest{Profile: "default", Provider: "missing", Model: "model-a"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("SetDefaultModel(missing) err = %v, want NotFound", err)
	}
	// SetDefaultModel stores a model and clears it when empty.
	updated, err := s.SetDefaultModel(ctx, &providerv1.SetDefaultModelRequest{Profile: "default", Provider: "acme", Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetProvider().GetDefaultModel() != "model-a" {
		t.Fatalf("DefaultModel = %q, want model-a", updated.GetProvider().GetDefaultModel())
	}
	cleared, err := s.SetDefaultModel(ctx, &providerv1.SetDefaultModelRequest{Profile: "default", Provider: "acme", Model: ""})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.GetProvider().GetDefaultModel() != "" || cfg.Stored("providers.acme.default_model") != nil {
		t.Fatalf("cleared DefaultModel = %q, stored = %v", cleared.GetProvider().GetDefaultModel(), cfg.Stored("providers.acme.default_model"))
	}
	// SetModels deduplicates entries, preserves @none first, and clears when empty.
	setModels, err := s.SetModels(ctx, &providerv1.SetModelsRequest{Profile: "default", Provider: "acme", Models: []string{"model-a", "vendor/model-b", "model-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(setModels.GetProvider().GetModels(), []string{"model-a", "vendor/model-b"}) || setModels.GetProvider().GetHidden() {
		t.Fatalf("Models = %v (hidden=%v)", setModels.GetProvider().GetModels(), setModels.GetProvider().GetHidden())
	}
	hidden, err := s.SetModels(ctx, &providerv1.SetModelsRequest{Profile: "default", Provider: "acme", Models: []string{"model-a", providerconfig.NoModels}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hidden.GetProvider().GetModels(), []string{providerconfig.NoModels, "model-a"}) || !hidden.GetProvider().GetHidden() {
		t.Fatalf("Hidden Models = %v (hidden=%v)", hidden.GetProvider().GetModels(), hidden.GetProvider().GetHidden())
	}
	resetModels, err := s.SetModels(ctx, &providerv1.SetModelsRequest{Profile: "default", Provider: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resetModels.GetProvider().GetModels()) != 0 || resetModels.GetProvider().GetHidden() {
		t.Fatalf("Reset Models = %v (hidden=%v)", resetModels.GetProvider().GetModels(), resetModels.GetProvider().GetHidden())
	}
	// SetOnExhausted validates policy values and supports clearing back to default.
	if _, err := s.SetOnExhausted(ctx, &providerv1.SetOnExhaustedRequest{Profile: "default", Provider: "acme", Policy: "drop"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetOnExhausted(invalid) err = %v, want InvalidArgument", err)
	}
	rotated, err := s.SetOnExhausted(ctx, &providerv1.SetOnExhaustedRequest{Profile: "default", Provider: "acme", Policy: "rotate"})
	if err != nil {
		t.Fatal(err)
	}
	if rotated.GetProvider().GetOnExhausted() != providerconfig.Rotate {
		t.Fatalf("OnExhausted = %q, want rotate", rotated.GetProvider().GetOnExhausted())
	}
	resetExhausted, err := s.SetOnExhausted(ctx, &providerv1.SetOnExhaustedRequest{Profile: "default", Provider: "acme", Policy: ""})
	if err != nil {
		t.Fatal(err)
	}
	if resetExhausted.GetProvider().GetOnExhausted() != providerconfig.Fail || cfg.Stored("providers.acme.on_exhausted") != nil {
		t.Fatalf("reset OnExhausted = %q, stored = %v", resetExhausted.GetProvider().GetOnExhausted(), cfg.Stored("providers.acme.on_exhausted"))
	}
	// SetModelTimeouts validates inputs, supports dotted model IDs, and preserves sibling models.
	if _, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: "", Timeout: &providerv1.ModelTimeout{TimeoutSeconds: 10}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetModelTimeouts(empty model) err = %v, want InvalidArgument", err)
	}
	if _, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: "model-a", Timeout: &providerv1.ModelTimeout{TimeoutSeconds: -1}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetModelTimeouts(negative timeout) err = %v, want InvalidArgument", err)
	}
	if _, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: "model-a", Timeout: &providerv1.ModelTimeout{StaleTimeoutSeconds: -5}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetModelTimeouts(negative stale) err = %v, want InvalidArgument", err)
	}
	dotted := "vendor.model-v1.5"
	first, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{
		Profile:  "default",
		Provider: "acme",
		Model:    dotted,
		Timeout:  &providerv1.ModelTimeout{TimeoutSeconds: 120, StaleTimeoutSeconds: 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := first.GetProvider().GetModelTimeouts()[dotted]; got == nil || got.GetTimeoutSeconds() != 120 || got.GetStaleTimeoutSeconds() != 30 {
		t.Fatalf("first ModelTimeouts = %v", first.GetProvider().GetModelTimeouts())
	}
	second, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{
		Profile:  "default",
		Provider: "acme",
		Model:    "model-a",
		Timeout:  &providerv1.ModelTimeout{TimeoutSeconds: 45},
	})
	if err != nil {
		t.Fatal(err)
	}
	both := second.GetProvider().GetModelTimeouts()
	if len(both) != 2 || both[dotted].GetTimeoutSeconds() != 120 || both[dotted].GetStaleTimeoutSeconds() != 30 || both["model-a"].GetTimeoutSeconds() != 45 {
		t.Fatalf("both ModelTimeouts = %v", both)
	}
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if got := listed.GetProviders()[0].GetModelTimeouts()[dotted]; got == nil || got.GetTimeoutSeconds() != 120 {
		t.Fatalf("List ModelTimeouts = %v", listed.GetProviders()[0].GetModelTimeouts())
	}
	// RemoveModelTimeouts deletes only the requested dotted model and leaves siblings intact.
	removed, err := s.RemoveModelTimeouts(ctx, &providerv1.RemoveModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: dotted})
	if err != nil {
		t.Fatal(err)
	}
	left := removed.GetProvider().GetModelTimeouts()
	if len(left) != 1 || left[dotted] != nil || left["model-a"].GetTimeoutSeconds() != 45 {
		t.Fatalf("after RemoveModelTimeouts = %v", left)
	}
	// Zeroing both timeout fields removes the remaining model entry and cleans up the table.
	emptied, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: "model-a", Timeout: &providerv1.ModelTimeout{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(emptied.GetProvider().GetModelTimeouts()) != 0 || cfg.Stored("providers.acme.model_timeouts") != nil {
		t.Fatalf("after clearing last model timeout = %v, stored = %v", emptied.GetProvider().GetModelTimeouts(), cfg.Stored("providers.acme.model_timeouts"))
	}
}

// TestModelTimeoutsKeepWhatTheySave verifies that a model timeout SetModelTimeouts accepts is one the provider then lists and requests
// use, fractions of a second and very long waits included, and that one the config would drop on reading is refused instead of saved.
func TestModelTimeoutsKeepWhatTheySave(t *testing.T) {
	s, cfg, _ := serving(t)
	ctx := context.Background()
	if _, err := s.Add(ctx, &providerv1.AddRequest{Profile: "default", Spec: "acme", Name: "acme"}); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []float64{2.5, 120, 1e20, float64(math.MaxInt64)} {
		set, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: "model-a",
			Timeout: &providerv1.ModelTimeout{TimeoutSeconds: seconds, StaleTimeoutSeconds: seconds}})
		if err != nil {
			t.Fatalf("SetModelTimeouts(%g) err = %v", seconds, err)
		}
		got := set.GetProvider().GetModelTimeouts()["model-a"]
		if got.GetTimeoutSeconds() != seconds || got.GetStaleTimeoutSeconds() != seconds {
			t.Fatalf("SetModelTimeouts(%g) saved %v, which the provider lists as %v", seconds, cfg.Stored("providers.acme.model_timeouts"),
				set.GetProvider().GetModelTimeouts())
		}
		instance, _ := s.providers.Instance(cfg, "acme")
		if used := (transport.Limits{Config: cfg, Settings: instance.Settings, Model: "model-a"}).Stream(ctx); !used.Configured ||
			used.Request != transport.Seconds(seconds) {
			t.Fatalf("SetModelTimeouts(%g) gave requests a timeout of %v (configured=%v)", seconds, used.Request, used.Configured)
		}
	}
	before := cfg.Stored("providers.acme.model_timeouts")
	if _, err := s.SetModelTimeouts(ctx, &providerv1.SetModelTimeoutsRequest{Profile: "default", Provider: "acme", Model: "model-a",
		Timeout: &providerv1.ModelTimeout{TimeoutSeconds: 0.5}}); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!strings.Contains(err.Error(), "Timeout must be a number of seconds, at least 1.") {
		t.Fatalf("SetModelTimeouts(0.5) err = %v, want InvalidArgument saying what it takes", err)
	}
	if after := cfg.Stored("providers.acme.model_timeouts"); !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused timeout changed the saved ones from %v to %v", before, after)
	}
}

type cloudKinds struct{}

func (cloudKinds) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:        "cloud",
		DisplayName: "Cloud",
		BaseURL:     "https://cloud.test/v1",
		Mode:        provider.ModeChatCompletions,
		Auth:        provider.AuthAPIKey,
		Account: []config.Setting{
			providerconfig.APIKey(),
			{Key: "project_id", Title: "Project", About: "Cloud project identifier.", Default: ""},
			{Key: "aws_profile", Title: "Profile", About: "Cloud profile name.", Default: ""},
			{Key: "custom_secret", Title: "Secret blob", About: "Private secret value.", Default: "", Secret: true},
		},
	}}
}

func TestAccountKeyCmdAndCustomFields(t *testing.T) {
	s, cfg, path := serving(t)
	s.providers.Register(cloudKinds{})
	t.Setenv("TEST_CLOUD_PROFILE", "expanded-profile-name")
	filed(t, cfg, path, `providers:
  cloud:
    type: cloud
    accounts:
      main:
        title: Main
        api_key: sk-secret-value
        key_cmd: vault-print --token
        sign_in_kept: kept-secret-blob
        access_token: tok-secret-access
        custom_secret: super-secret-custom
        project_id: proj-123
        aws_profile: ${TEST_CLOUD_PROFILE}
`)
	listed, err := s.List(context.Background(), &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetProviders()) != 1 || len(listed.GetProviders()[0].GetAccounts()) != 1 {
		t.Fatalf("unexpected providers: %v", listed.GetProviders())
	}
	acct := listed.GetProviders()[0].GetAccounts()[0]
	if acct.GetKeyCmd() != "vault-print --token" {
		t.Fatalf("KeyCmd = %q, want vault-print --token", acct.GetKeyCmd())
	}
	fields := acct.GetFields()
	if len(fields) != 2 || fields["project_id"] != "proj-123" || fields["aws_profile"] != "${TEST_CLOUD_PROFILE}" {
		t.Fatalf("Fields = %v, want project_id and unexpanded aws_profile only", fields)
	}
	raw, err := protojson.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk-secret-value", "kept-secret-blob", "tok-secret-access", "super-secret-custom", "expanded-profile-name"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("ListResponse leaked %q:\n%s", secret, raw)
		}
	}
}

func TestGuardsCoverConfigAndSignInRPCs(t *testing.T) {
	s, _, _ := serving(t)
	guards := s.Guards()
	for _, proc := range []string{
		providerv1connect.ProviderServiceSetAddressProcedure,
		providerv1connect.ProviderServiceConnectProcedure,
		providerv1connect.ProviderServiceSetDefaultModelProcedure,
		providerv1connect.ProviderServiceSetModelsProcedure,
		providerv1connect.ProviderServiceSetOnExhaustedProcedure,
		providerv1connect.ProviderServiceSetModelTimeoutsProcedure,
		providerv1connect.ProviderServiceRemoveModelTimeoutsProcedure,
		providerv1connect.ProviderServiceStartSignInProcedure,
		providerv1connect.ProviderServiceAnswerSignInProcedure,
		providerv1connect.ProviderServiceCancelSignInProcedure,
	} {
		if got := guards[proc]; got != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", proc, got, server.CanLower)
		}
	}
	for _, readProc := range []string{
		providerv1connect.ProviderServiceListProcedure,
		providerv1connect.ProviderServiceSpecsProcedure,
		providerv1connect.ProviderServiceModelsProcedure,
		providerv1connect.ProviderServiceSignInMethodsProcedure,
	} {
		if got, guarded := guards[readProc]; guarded {
			t.Errorf("read procedure %s unexpectedly guarded with %q", readProc, got)
		}
	}
}
