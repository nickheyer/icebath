package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
	bitwardenv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
)

// bitwardenOf creates a test Bitwarden service, config, and profile config.yaml path pre-populated with text.
func bitwardenOf(t *testing.T, text string) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := bitwardensecrets.Register(registry, nil)
	host.Register(registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, store: store}, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Sample Bitwarden config using ${VAR} references and an inline YAML comment.
const referenced = "secrets:\n  bitwarden:\n    enabled: true\n    # the project\n    project_id: ${BW_TEST_PROJECT}\n" +
	"    server_url: ${BW_TEST_SERVER}\n    access_token_env: ${BW_TEST_TOKEN_NAME}\n"

func TestStateIsWritten(t *testing.T) {
	t.Setenv("BW_TEST_PROJECT", "project-one")
	t.Setenv("BW_TEST_SERVER", "https://vault.bitwarden.eu")
	t.Setenv("BW_TEST_TOKEN_NAME", "BW_TEST_TOKEN")
	t.Setenv("BW_TEST_TOKEN", "0.a-token-never-shown")
	s, cfg, _ := bitwardenOf(t, referenced)
	state := s.settings(cfg)
	if state.GetProjectId() != "${BW_TEST_PROJECT}" || state.GetServerUrl() != "${BW_TEST_SERVER}" ||
		state.GetTokenEnv() != "${BW_TEST_TOKEN_NAME}" {
		t.Fatalf("settings() = %v", state)
	}
	// Token lookup expands ${VAR} references when checking whether the token is set.
	if !state.GetTokenSet() || !state.GetEnabled() {
		t.Fatalf("TokenSet=%v, Enabled=%v; want true, true", state.GetTokenSet(), state.GetEnabled())
	}
}

func TestProjectInUseIsListedAsWritten(t *testing.T) {
	t.Setenv("BW_TEST_PROJECT", "project-one")
	_, cfg, _ := bitwardenOf(t, referenced)
	projects := []bitwardensecrets.Project{{ID: "project-one", Name: "One"}, {ID: "project-two", Name: "Two"}}
	response := listed(cfg, projects, nil)
	if got := response.GetProjects(); len(got) != 2 || got[0].GetId() != "${BW_TEST_PROJECT}" || got[0].GetName() != "One" ||
		got[1].GetId() != "project-two" {
		t.Fatalf("listed() = %v", got)
	}
	// Hidden project reports the unexpanded ${VAR} reference when inaccessible.
	if got := hidden(cfg, projects[1:]); got != "${BW_TEST_PROJECT}" {
		t.Fatalf("hidden(missing) = %q, want ${BW_TEST_PROJECT}", got)
	}
	if got := hidden(cfg, projects); got != "" {
		t.Fatalf("hidden(present) = %q, want empty", got)
	}
}

func TestSetupKeepsWhatIsWritten(t *testing.T) {
	_, cfg, path := bitwardenOf(t, referenced)
	before := file(t, path)
	// Round-tripping unchanged ${VAR} references preserves config.yaml formatting and comments.
	if err := chosen(cfg, "${BW_TEST_PROJECT}", "${BW_TEST_SERVER}"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("round-trip modified config.yaml:\n%s", got)
	}
	// Selecting a literal project updates project_id, and empty server clears server_url.
	if err := chosen(cfg, "project-two", ""); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "project_id: ${BW_TEST_PROJECT}", "project_id: project-two", 1)
	want = strings.Replace(want, "    server_url: ${BW_TEST_SERVER}\n", "", 1)
	if got := file(t, path); got != want {
		t.Fatalf("updated config.yaml =\n%s\nwant:\n%s", got, want)
	}
}

// TestSetupRefusesAServerWithoutScheme verifies that a server URL is taken with https:// or http:// or as a ${NAME} reference, trimmed of
// spaces and trailing slashes, that an empty one is the US cloud, and that Setup and Projects refuse any other with CodeInvalidArgument
// before they run bws or save anything.
func TestSetupRefusesAServerWithoutScheme(t *testing.T) {
	for typed, ok := range map[string]bool{
		"https://vault.example.com":    true,
		"http://localhost:8080":        true,
		"${BW_SERVER}":                 true,
		"https://${BW_HOST}/bitwarden": true,
		"":                             true,
		"vault.example.com":            false,
		"ftp://vault.example.com":      false,
	} {
		if _, err := address(typed); (err == nil) != ok {
			t.Fatalf("address(%q) = %v, want accepted=%t", typed, err, ok)
		}
	}
	if got, err := address(" https://vault.example.com/ "); err != nil || got != "https://vault.example.com" {
		t.Fatalf("address(trailing slash) = %q, %v; want https://vault.example.com", got, err)
	}
	s, _, path := bitwardenOf(t, referenced)
	before := file(t, path)
	ctx := context.Background()
	_, err := s.Setup(ctx, &bitwardenv1.SetupRequest{Token: "0.a-token", ProjectId: "project-one", ServerUrl: "vault.example.com"})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("Setup(vault.example.com) = %v, want an invalid argument naming https://", err)
	}
	if _, err := s.Projects(ctx, &bitwardenv1.ProjectsRequest{Token: "0.a-token", ServerUrl: "vault.example.com"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Projects(vault.example.com) = %v, want an invalid argument", err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("a refused setup changed config.yaml:\n%s", got)
	}
}

// TestStateListsRegions verifies that State offers the US cloud, the EU cloud and a self-hosted server, says the region of the server
// in settings, and says how to make an access token.
func TestStateListsRegions(t *testing.T) {
	t.Setenv("BW_TEST_SERVER", bitwardensecrets.EUServer)
	s, cfg, _ := bitwardenOf(t, referenced)
	state := s.settings(cfg)
	var ids []string
	for _, region := range state.GetRegions() {
		ids = append(ids, region.GetId())
		if region.GetTitle() == "" || region.GetDetail() == "" {
			t.Fatalf("region %v has no title or detail", region)
		}
		if want := map[string]string{"eu": bitwardensecrets.EUServer}[region.GetId()]; region.GetServerUrl() != want {
			t.Fatalf("region %s server = %q, want %q", region.GetId(), region.GetServerUrl(), want)
		}
	}
	if !slices.Equal(ids, []string{"us", "eu", "own"}) {
		t.Fatalf("regions = %v, want us, eu, own", ids)
	}
	if state.GetRegion() != "eu" || state.GetServerUrl() != "${BW_TEST_SERVER}" || state.GetEnvServerUrl() != "" {
		t.Fatalf("region = %q, server = %q, env server = %q; want eu from the written reference", state.GetRegion(), state.GetServerUrl(),
			state.GetEnvServerUrl())
	}
	if !strings.Contains(state.GetTokenHelp(), "Access tokens") || !strings.Contains(state.GetTokenHelp(), "starts with 0.") {
		t.Fatalf("token help = %q", state.GetTokenHelp())
	}
	for server, want := range map[string]string{"": "us", "https://vault.bitwarden.com/": "us", bitwardensecrets.EUServer: "eu",
		"https://bw.example.com": "own"} {
		if got := bitwardensecrets.RegionOf(server); got != want {
			t.Fatalf("RegionOf(%q) = %q, want %q", server, got, want)
		}
	}
}

// TestStateSaysTheServerOfTheKeysFile verifies that a BWS_SERVER_URL in the profile's keys file, which bws uses when settings name no
// server, reaches State with its region, and that a server written in settings wins over it.
func TestStateSaysTheServerOfTheKeysFile(t *testing.T) {
	s, cfg, _ := bitwardenOf(t, "secrets:\n  bitwarden:\n    enabled: true\n    project_id: project-one\n")
	if err := cfg.SaveEnv(bitwardenconfig.ServerURLEnv, bitwardensecrets.EUServer); err != nil {
		t.Fatal(err)
	}
	state := s.settings(cfg)
	if state.GetServerUrl() != "" || state.GetEnvServerUrl() != bitwardensecrets.EUServer || state.GetRegion() != "eu" {
		t.Fatalf("server = %q, env server = %q, region = %q; want the keys file's EU server", state.GetServerUrl(), state.GetEnvServerUrl(),
			state.GetRegion())
	}
	if err := chosen(cfg, "project-one", "https://bw.example.com"); err != nil {
		t.Fatal(err)
	}
	state = s.settings(cfg)
	if state.GetServerUrl() != "https://bw.example.com" || state.GetEnvServerUrl() != "" || state.GetRegion() != "own" {
		t.Fatalf("server = %q, env server = %q, region = %q; want the written self-hosted server", state.GetServerUrl(),
			state.GetEnvServerUrl(), state.GetRegion())
	}
}

// TestBitwardenSaysWhatToDo verifies the remedies on the wire: for a token of another region, for a wrong token, for a token that sees
// no project, after a token call that could not install bws, found the project hidden or saved a token for a store that is off, and the
// manual download when bws cannot be installed.
func TestBitwardenSaysWhatToDo(t *testing.T) {
	for cause, want := range map[string]string{"region": regionRemedy, "token": tokenRemedy, "": ""} {
		if got := failure(&bitwardensecrets.Refusal{Text: "refused", Cause: cause}).GetRemedy(); got != want {
			t.Fatalf("failure(%q).Remedy = %q, want %q", cause, got, want)
		}
	}
	_, cfg, _ := bitwardenOf(t, "")
	if got := listed(cfg, nil, nil).GetRemedy(); got != noProject {
		t.Fatalf("listed(no project).Remedy = %q, want %q", got, noProject)
	}
	if got := listed(cfg, []bitwardensecrets.Project{{ID: "p", Name: "P"}}, nil).GetRemedy(); got != "" {
		t.Fatalf("listed(one project).Remedy = %q, want empty", got)
	}
	if got := listed(cfg, nil, &bitwardensecrets.Refusal{Text: "refused", Cause: "token"}).GetRemedy(); got != "" {
		t.Fatalf("listed(refused).Remedy = %q, want empty beside the failure", got)
	}
	for _, c := range []struct {
		response *bitwardenv1.TokenResponse
		says     string
	}{
		{&bitwardenv1.TokenResponse{BinaryMissing: true}, bitwardensecrets.ManualDownload},
		{&bitwardenv1.TokenResponse{Failure: failure(&bitwardensecrets.Refusal{Cause: "region"})}, regionRemedy},
		{&bitwardenv1.TokenResponse{HiddenProject: "${BW_TEST_PROJECT}"}, "${BW_TEST_PROJECT}"},
		{&bitwardenv1.TokenResponse{Disabled: true}, "/secrets on bitwarden"},
	} {
		if got := tokenNext(c.response); !strings.Contains(got, c.says) {
			t.Fatalf("tokenNext(%v) = %q, want it to say %q", c.response, got, c.says)
		}
	}
	if got := tokenNext(&bitwardenv1.TokenResponse{Projects: 2}); got != "" {
		t.Fatalf("tokenNext(accepted) = %q, want empty", got)
	}
	if got := uninstalled(errors.New("the download failed")).Error(); !strings.Contains(got, bitwardensecrets.ManualDownload) {
		t.Fatalf("uninstalled() = %q, want the manual download", got)
	}
	if !odd("ops_token") || odd("0.a-token") {
		t.Fatal("odd() does not tell a token without 0. from an access token")
	}
}

// TestPreviewSaysEachActionTyped verifies that a setup preview carries the typed action of each secret and its words.
func TestPreviewSaysEachActionTyped(t *testing.T) {
	s, cfg, _ := bitwardenOf(t, "")
	preview := s.preview(cfg, map[string]string{"BW_TEST_PREVIEW_VALUE": "a", "1BAD": "b"}, []string{"a warning"})
	if len(preview.GetRows()) != 2 || len(preview.GetWarnings()) != 1 {
		t.Fatalf("preview = %v", preview)
	}
	for _, row := range preview.GetRows() {
		want := map[string]secretsv1.Action{"BW_TEST_PREVIEW_VALUE": secretsv1.Action_ACTION_EXPORT,
			"1BAD": secretsv1.Action_ACTION_SKIP_INVALID}[row.GetName()]
		if row.GetAction() != want || row.GetSaid() == "" {
			t.Fatalf("row %s = %v, %q; want %v with words", row.GetName(), row.GetAction(), row.GetSaid(), want)
		}
	}
}
