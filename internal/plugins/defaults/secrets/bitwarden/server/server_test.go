package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

// The Bitwarden service of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes only
// what it writes. The service, the settings and the path of the file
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

// Bitwarden with its project, its server and the variable of its token each named by reference, and a comment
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
		t.Fatalf("the state says %v", state)
	}
	// The token is looked for in the variable the setting reads as
	if !state.GetTokenSet() || !state.GetEnabled() {
		t.Fatalf("the state says the token is set %v and Bitwarden is on %v", state.GetTokenSet(), state.GetEnabled())
	}
}

func TestProjectInUseIsListedAsWritten(t *testing.T) {
	t.Setenv("BW_TEST_PROJECT", "project-one")
	_, cfg, _ := bitwardenOf(t, referenced)
	projects := []bitwardensecrets.Project{{ID: "project-one", Name: "One"}, {ID: "project-two", Name: "Two"}}
	response := listed(cfg, projects, nil)
	if got := response.GetProjects(); len(got) != 2 || got[0].GetId() != "${BW_TEST_PROJECT}" || got[0].GetName() != "One" ||
		got[1].GetId() != "project-two" {
		t.Fatalf("the projects are listed as %v", got)
	}
	// A token that does not see the project in use says it as it is written
	if got := hidden(cfg, projects[1:]); got != "${BW_TEST_PROJECT}" {
		t.Fatalf("the project hidden from the token is said as %q", got)
	}
	if got := hidden(cfg, projects); got != "" {
		t.Fatalf("a project the token sees is said to be hidden as %q", got)
	}
}

func TestSetupKeepsWhatIsWritten(t *testing.T) {
	_, cfg, path := bitwardenOf(t, referenced)
	before := file(t, path)
	// The project and the server sent back as the state says them leave the file as it is
	if err := chosen(cfg, "${BW_TEST_PROJECT}", "${BW_TEST_SERVER}"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("set up again as written, the file reads\n%s", got)
	}
	// Another project is that setting alone, and the US cloud takes the server out
	if err := chosen(cfg, "project-two", ""); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "project_id: ${BW_TEST_PROJECT}", "project_id: project-two", 1)
	want = strings.Replace(want, "    server_url: ${BW_TEST_SERVER}\n", "", 1)
	if got := file(t, path); got != want {
		t.Fatalf("set up again, the file reads\n%s\nrather than\n%s", got, want)
	}
}
