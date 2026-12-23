package credentials

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

func alibabaConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{
		alibabaconfig.DashScopeAPIKeyEnv, alibabaconfig.DashScopeBaseURLEnv, alibabaconfig.DashScopeCNBaseURLEnv,
		alibabaconfig.CodingPlanAPIKeyEnv, alibabaconfig.CodingPlanBaseURLEnv, alibabaconfig.CodingPlanCNAPIKeyEnv, alibabaconfig.CodingPlanCNBaseURLEnv,
		alibabaconfig.TokenPlanAPIKeyEnv, alibabaconfig.TokenPlanBaseURLEnv, alibabaconfig.TokenPlanCNAPIKeyEnv, alibabaconfig.TokenPlanCNBaseURLEnv,
		alibabaconfig.QwenAPIKeyEnv, alibabaconfig.QwenBaseURLEnv,
	} {
		t.Setenv(name, "")
	}
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg, dir
}

func TestAccountFieldsSelectBaseURL(t *testing.T) {
	cfg, dir := alibabaConfig(t)
	s := source{}
	instance := provider.Instance{ID: alibabaconfig.Name, Spec: provider.Spec{Name: alibabaconfig.Name}, Settings: cfg.View("providers.alibaba")}

	cases := []struct {
		name        string
		fields      map[string]any
		wantAuth    provider.AuthKind
		wantBaseURL string
		wantKey     string
	}{
		{
			name:        "dashscope-intl",
			fields:      map[string]any{providerconfig.APIKeyField: "sk-intl-0001"},
			wantAuth:    provider.AuthAPIKey,
			wantBaseURL: alibabaconfig.IntlBaseURL,
			wantKey:     "sk-intl-0001",
		},
		{
			name:        "dashscope-cn",
			fields:      map[string]any{providerconfig.APIKeyField: "sk-cn-0001", alibabaconfig.Region: alibabaconfig.RegionCN},
			wantAuth:    provider.AuthAPIKey,
			wantBaseURL: alibabaconfig.CNBaseURL,
			wantKey:     "sk-cn-0001",
		},
		{
			name:        "coding-intl",
			fields:      map[string]any{providerconfig.APIKeyField: "sk-code-0001", alibabaconfig.AccountType: alibabaconfig.TypeCodingPlan},
			wantAuth:    provider.AuthAPIKey,
			wantBaseURL: alibabaconfig.CodingPlanBaseURL,
			wantKey:     "sk-code-0001",
		},
		{
			name: "coding-cn",
			fields: map[string]any{providerconfig.APIKeyField: "sk-code-cn-0001", alibabaconfig.AccountType: alibabaconfig.TypeCodingPlan,
				alibabaconfig.Region: alibabaconfig.RegionCN},
			wantAuth:    provider.AuthAPIKey,
			wantBaseURL: alibabaconfig.CodingPlanCNBaseURL,
			wantKey:     "sk-code-cn-0001",
		},
		{
			name: "token-cn",
			fields: map[string]any{providerconfig.APIKeyField: "sk-tok-cn-0001", alibabaconfig.AccountType: alibabaconfig.TypeTokenPlan,
				alibabaconfig.Region: alibabaconfig.RegionCN},
			wantAuth:    provider.AuthAPIKey,
			wantBaseURL: alibabaconfig.TokenPlanCNBaseURL,
			wantKey:     "sk-tok-cn-0001",
		},
		{
			name: "qwen-oauth",
			fields: map[string]any{alibabaconfig.AccessToken: "oauth-token-1", alibabaconfig.ResourceURL: "portal.qwen.ai",
				alibabaconfig.Expiry: time.Now().Add(time.Hour).UnixMilli()},
			wantAuth:    provider.AuthOAuth,
			wantBaseURL: alibabaconfig.OAuthBaseURL,
			wantKey:     "oauth-token-1",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := cfg.Set("providers.alibaba.accounts."+c.name, c.fields); err != nil {
				t.Fatal(err)
			}
			view := cfg.View("providers.alibaba.accounts." + c.name)
			cred, ok := s.Credential(credentials.Account{Name: c.name, Provider: instance, Fields: view})
			if !ok {
				t.Fatalf("Credential(%s) returned false", c.name)
			}
			if cred.Auth != c.wantAuth || cred.BaseURL != c.wantBaseURL || cred.APIKey != c.wantKey {
				t.Fatalf("Credential(%s) = (%q, %q, %q), want (%q, %q, %q)", c.name, cred.Auth, cred.BaseURL, cred.APIKey,
					c.wantAuth, c.wantBaseURL, c.wantKey)
			}
		})
	}

	// Borrowed Qwen CLI account reads ~/.qwen/oauth_creds.json.
	qwenDir := filepath.Join(dir, ".qwen")
	if err := os.MkdirAll(qwenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qwenDir, "oauth_creds.json"),
		[]byte(`{"access_token":"cli-token-1","refresh_token":"cli-refresh-1","resource_url":"portal.qwen.ai"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.alibaba.accounts.cli", map[string]any{providerconfig.Program: qwenCLI}); err != nil {
		t.Fatal(err)
	}
	cliView := cfg.View("providers.alibaba.accounts.cli")
	cred, ok := s.Credential(credentials.Account{Name: "cli", Provider: instance, Fields: cliView})
	if !ok || cred.Auth != provider.AuthOAuth || cred.APIKey != "cli-token-1" || cred.BaseURL != alibabaconfig.OAuthBaseURL || cred.Origin != credentials.External {
		t.Fatalf("CLI Credential = (%+v, %v)", cred, ok)
	}
}

func TestEnvFallbacksSelectMatchingEndpoint(t *testing.T) {
	cfg, _ := alibabaConfig(t)
	s := source{}
	outside := credentials.Account{
		Provider: provider.Instance{ID: alibabaconfig.Name, Spec: provider.Spec{Name: alibabaconfig.Name}},
		Fields:   cfg.View("").Bare(),
	}
	t.Setenv(alibabaconfig.CodingPlanCNAPIKeyEnv, "sk-env-code-cn")
	cred, ok := s.Credential(outside)
	if !ok || cred.BaseURL != alibabaconfig.CodingPlanCNBaseURL || cred.APIKey != "sk-env-code-cn" {
		t.Fatalf("env Credential = (%+v, %v), want coding-plan CN", cred, ok)
	}
}

// TestQwenCLIWayReadsTheIcebathComputer verifies that the Qwen CLI way is marked as reading the computer icebath runs on, fails with a
// sentence that names that computer while it holds no Qwen CLI credentials, and borrows them once they are there. The key plans are
// key ways a person answers.
func TestQwenCLIWayReadsTheIcebathComputer(t *testing.T) {
	_, dir := alibabaConfig(t)
	t.Setenv("USERPROFILE", dir)
	if !QwenCLI.Local || QwenCLI.Loopback || QwenCLI.File || QwenCLI.Key {
		t.Fatalf("Qwen CLI way = %+v, want it to read the computer icebath runs on and nothing else", QwenCLI)
	}
	for _, plan := range []credentials.SignIn{CodingPlan, TokenPlan} {
		if !plan.Key || !plan.Attended || plan.Local {
			t.Fatalf("%s way = %+v, want a key way a person answers", plan.Title, plan)
		}
	}
	p := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard}
	if _, err := QwenCLI.Run(p); err == nil || !strings.Contains(err.Error(), "on the computer icebath runs on") {
		t.Fatalf("Qwen CLI way without credentials err = %v, want a sentence naming the computer icebath runs on", err)
	}
	path := filepath.Join(dir, ".qwen", "oauth_creds.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"refresh_token":"cli-refresh-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cliFiles.Forget(path)
	if _, err := QwenCLI.Run(p); err == nil || !strings.Contains(err.Error(), "contain no access token") {
		t.Fatalf("Qwen CLI way with no access token err = %v, want it refused", err)
	}
	if err := os.WriteFile(path, []byte(`{"access_token":"cli-token-1","refresh_token":"cli-refresh-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cliFiles.Forget(path)
	signed, err := QwenCLI.Run(p)
	if err != nil {
		t.Fatal(err)
	}
	if signed.Fields[providerconfig.Program] != qwenCLI {
		t.Fatalf("Qwen CLI way fields = %v, want the account to borrow the Qwen CLI sign-in", signed.Fields)
	}
}
