package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configserver "github.com/lotekrelay/icebath/v2/internal/config/server"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// heldFixture loads a profile with a section that holds a secret, a table whose entries hold a secret field, a text setting and a
// URL setting.
func heldFixture(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "vault", Title: "Vault", Settings: []config.Setting{
		{Key: "vault.token", Title: "Token", Default: "", Secret: true},
		{Key: "vault.values", Title: "Values", Default: map[string]any{}, Entry: &config.Entry{Noun: "value", Fields: []config.Setting{
			{Title: "Value", Default: "", Secret: true},
		}}},
		{Key: "vault.greeting", Title: "Greeting", Default: ""},
		{Key: "vault.address", Title: "Address", Default: ""},
		{Key: "vault.mode", Title: "Mode", Default: "fast", Options: func() []config.Option {
			return []config.Option{{Value: "fast", Title: "Quick"}, {Value: "slow", Title: "Careful"}}
		}},
		{Key: "vault.mirrors", Title: "Mirrors", Default: []string{}, Names: func() []config.Option {
			return []config.Option{{Value: "primary", Title: "Main mirror"}}
		}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	// The settings files of a profile are asked of ConfigService, which answers for a profile that has a folder.
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// noPlaces reports no problem with place tools.
type noPlaces struct{}

func (noPlaces) Problems(*config.Config) []string { return nil }

// verbsOf returns the verbs ConfigService shares with /settings for cfg.
func verbsOf(cfg *config.Config) *configserver.Verbs {
	return configserver.Register(&server.Server{}, cfg, &provider.Registry{}, nil, nil, noPlaces{})
}

func run(t *testing.T, cfg *config.Config, argument string) string {
	t.Helper()
	said, _ := ran(t, cfg, argument)
	return said
}

// ran runs /settings with argument and returns its answer and the call, which holds what the command asked the client to open.
func ran(t *testing.T, cfg *config.Config, argument string) (string, *slash.Call) {
	t.Helper()
	call := &slash.Call{Argument: argument, Config: cfg}
	said, err := settings(context.Background(), cfg, call, argument, verbsOf(cfg))
	if err != nil {
		t.Fatal(err)
	}
	return said, call
}

// TestSettingsSearchesTheWordsItIsGiven verifies that words that name no setting or section search the settings, list each hit with its
// key, and that words nothing holds are refused.
func TestSettingsSearchesTheWordsItIsGiven(t *testing.T) {
	cfg := heldFixture(t)
	said := run(t, cfg, "greeting")
	if !strings.Contains(said, "Settings that match greeting:") || !strings.Contains(said, "- Greeting (vault.greeting)") {
		t.Errorf("/settings greeting = %q, want the greeting setting listed", said)
	}
	// The value a choice shows is searched too.
	if said := run(t, cfg, "quick"); !strings.Contains(said, "(vault.mode)") {
		t.Errorf("/settings quick = %q, want the mode setting whose value shows Quick", said)
	}
	if _, err := settings(context.Background(), cfg, &slash.Call{Argument: "zzz nothing", Config: cfg}, "zzz nothing", verbsOf(cfg)); err == nil {
		t.Error("/settings zzz nothing found something, want it refused")
	}
}

// TestSettingsOpensTableEntries verifies that the key of an entry, or of a field of an entry, opens it and says what it holds without
// printing a secret.
func TestSettingsOpensTableEntries(t *testing.T) {
	cfg := heldFixture(t)
	if err := cfg.Set("vault.values", map[string]any{"API": "entry-secret-value"}); err != nil {
		t.Fatal(err)
	}
	said, call := ran(t, cfg, "vault.values.API")
	if strings.Contains(said, "entry-secret-value") || !strings.Contains(said, "API") || !strings.Contains(said, "is set") {
		t.Errorf("/settings vault.values.API = %q, want the entry said to be set and nothing it holds", said)
	}
	if call.UiAction == nil || call.UiAction.Kind != slash.UiActionOpenSetting || call.UiAction.Target != "vault.values.API" {
		t.Errorf("/settings vault.values.API opened %+v, want the entry", call.UiAction)
	}
}

// TestSettingsSaysWhereTheFilesAreAndChecksThem verifies the two words /settings keeps for the settings files: files says where they
// are and check reports what is wrong in them.
func TestSettingsSaysWhereTheFilesAreAndChecksThem(t *testing.T) {
	cfg := heldFixture(t)
	said := run(t, cfg, "files")
	shared, own := cfg.Files()
	if !strings.Contains(said, "Settings file: "+own) || !strings.Contains(said, "Shared settings: "+shared) ||
		!strings.Contains(said, "Keys file: "+cfg.EnvPath()) {
		t.Errorf("/settings files = %q, want the settings file, the shared file and the keys file", said)
	}
	if said := run(t, cfg, "check"); !strings.Contains(said, "No problems found in the settings files.") {
		t.Errorf("/settings check = %q, want no problems", said)
	}
	if err := cfg.Set("vault.greeting", "hello"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte("vault:\n  greeting: hello\nstray_key: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if said := run(t, cfg, "check"); !strings.Contains(said, "Problems:") || !strings.Contains(said, "stray_key") {
		t.Errorf("/settings check = %q, want the stray key reported", said)
	}
}

func TestSettingsNeverPrintsWhatASecretHolds(t *testing.T) {
	cfg := heldFixture(t)
	if err := cfg.SaveEnv("VAULT_GREETING", "expanded-hidden-greeting"); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]any{
		"vault.token":    "plain-secret-token",
		"vault.values":   map[string]any{"API": "entry-secret-value"},
		"vault.greeting": "${VAULT_GREETING}",
		"vault.address":  "https://person:url-password@example.com/path?key=url-query-secret",
		"vault.mode":     "slow",
	} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	for _, argument := range []string{"vault", "vault.token", "vault.values", "vault.greeting", "vault.address"} {
		said := run(t, cfg, argument)
		for _, secret := range []string{"plain-secret-token", "entry-secret-value", "expanded-hidden-greeting", "url-password",
			"url-query-secret"} {
			if strings.Contains(said, secret) {
				t.Errorf("/settings %s printed %q:\n%s", argument, secret, said)
			}
		}
	}
	section := run(t, cfg, "vault")
	for _, want := range []string{"Token (vault.token): set", "Values (vault.values): 1 value", "Greeting (vault.greeting): ${VAULT_GREETING}",
		"Address (vault.address): https://example.com", "Mode (vault.mode): Careful"} {
		if !strings.Contains(section, want) {
			t.Errorf("/settings vault is missing %q:\n%s", want, section)
		}
	}
}

// A list says each of its items the way a text setting says its value, so an address in a list loses its credentials and the value of
// a query parameter that names one too, and keeps the rest of its query.
func TestSettingsSaysEachAddressOfAListWithoutItsCredentials(t *testing.T) {
	cfg := heldFixture(t)
	for items, want := range map[[3]string]string{
		// Said as one text, these items do not parse as an address, and the credentials of the first were printed.
		{"https://person:list-password@one.example", "primary", "https://other:list-password@two.example"}: "https://one.example, " +
			"Main mirror, https://two.example",
		// Said as one text, these parse as one address whose query holds the other items, which were dropped with the query.
		{"https://person:list-password@one.example/path?token=list-query-secret&v=2", "primary", "https://two.example"}: "https://one.example/" +
			"path?token=***&v=2, Main mirror, https://two.example",
	} {
		if err := cfg.Set("vault.mirrors", []any{items[0], items[1], items[2]}); err != nil {
			t.Fatal(err)
		}
		for _, argument := range []string{"vault", "vault.mirrors"} {
			said := run(t, cfg, argument)
			for _, secret := range []string{"list-password", "list-query-secret"} {
				if strings.Contains(said, secret) {
					t.Errorf("/settings %s printed %q:\n%s", argument, secret, said)
				}
			}
			if !strings.Contains(said, want) {
				t.Errorf("/settings %s is missing %q:\n%s", argument, want, said)
			}
		}
	}
}

// An address whose port or host is a variable reference does not parse as written, and its credentials were printed; text that is
// no address keeps every character, an @ or a colon in it included.
func TestSettingsSaysAnAddressWithAReferenceWithoutItsCredentials(t *testing.T) {
	cfg := heldFixture(t)
	for value, want := range map[string]string{
		"http://person:port-password@localhost:${VAULT_PORT}/path": "http://localhost:${VAULT_PORT}/path",
		"https://person:host-password@${VAULT_HOST}:8080":          "https://${VAULT_HOST}:8080",
		"${VAULT_SCHEME}://person:scheme-password@example.com":     "${VAULT_SCHEME}://example.com",
		"person@example.com": "person@example.com",
		"localhost:8080":     "localhost:8080",
		"Ask person@example.com: see https://example.com/?q=1 first": "Ask person@example.com: see https://example.com/?q=1 first",
	} {
		if err := cfg.Set("vault.address", value); err != nil {
			t.Fatal(err)
		}
		said := run(t, cfg, "vault.address")
		if strings.Contains(said, "-password") {
			t.Errorf("/settings vault.address printed the password of %q:\n%s", value, said)
		}
		if !strings.Contains(said, "is "+want+".") {
			t.Errorf("/settings vault.address for %q = %q, want it to say %q", value, said, want)
		}
		if err := cfg.Set("vault.mirrors", []any{value, "primary"}); err != nil {
			t.Fatal(err)
		}
		if said := run(t, cfg, "vault.mirrors"); strings.Contains(said, "-password") || !strings.Contains(said, want+", Main mirror") {
			t.Errorf("/settings vault.mirrors for %q = %q, want it to say %q", value, said, want)
		}
	}
}

// A pattern keeps every character, its groups and quantifiers included, also one that names its scheme as written, where they were
// cut away as a query; text that holds an address keeps every character but the address's password; and an address whose scheme and
// host are one reference keeps its query but the value of a parameter that names a credential, and loses its fragment.
func TestSettingsSaysPatternsWholeAndHidesPasswordsInText(t *testing.T) {
	cfg := heldFixture(t)
	for value, want := range map[string]string{
		`^https://(www\.)?example\.com/.*$`:                                  `^https://(www\.)?example\.com/.*$`,
		`https://example.com/(docs|api)?`:                                    `https://example.com/(docs|api)?`,
		"curl http://person:text-password@example.com/x":                     "curl http://***:***@example.com/x",
		"${VAULT_BASE}/v1?token=base-password&api-version=2#frag-password":   "${VAULT_BASE}/v1?token=***&api-version=2",
		"https://example.com/openai?api-version=2024-10-21&key=key-password": "https://example.com/openai?api-version=2024-10-21&key=***",
	} {
		if err := cfg.Set("vault.address", value); err != nil {
			t.Fatal(err)
		}
		said := run(t, cfg, "vault.address")
		if strings.Contains(said, "-password") || !strings.Contains(said, "is "+want+".") {
			t.Errorf("/settings vault.address for %q = %q, want it to say %q", value, said, want)
		}
		if err := cfg.Set("vault.mirrors", []any{value, "primary"}); err != nil {
			t.Fatal(err)
		}
		if said := run(t, cfg, "vault.mirrors"); strings.Contains(said, "-password") || !strings.Contains(said, want+", Main mirror") {
			t.Errorf("/settings vault.mirrors for %q = %q, want it to say %q", value, said, want)
		}
	}
}

// pairOwner is a feature that owns the picker kind whose choice of a model sets the provider beside it.
type pairOwner struct{}

func (pairOwner) Mount(*connect.Server) {}

func (pairOwner) Pickers() []config.Picker {
	return []config.Picker{{Kind: "pair",
		Choices: func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
			return config.PickerResult{}, nil
		},
		Beside: func(key string) []string {
			if key == "vault.model" {
				return []string{"vault.provider"}
			}
			return nil
		}}}
}

// TestSettingsSaysWhatIsSetTogether verifies that /settings says, for a setting whose picker sets another beside it, the setting it
// sets as well, and for that other setting, the setting whose choices set it.
func TestSettingsSaysWhatIsSetTogether(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "vault", Title: "Vault", Settings: []config.Setting{
		{Key: "vault.provider", Title: "Provider", Default: ""},
		{Key: "vault.model", Title: "Model", Default: "", Picks: "pair"},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host := &server.Server{}
	host.Register(pairOwner{})
	verbs := configserver.Register(host, cfg, &provider.Registry{}, nil, nil, noPlaces{})
	say := func(target string) string {
		t.Helper()
		said, err := settings(context.Background(), cfg, &slash.Call{Argument: target, Config: cfg}, target, verbs)
		if err != nil {
			t.Fatal(err)
		}
		return said
	}
	if said := say("vault.model"); !strings.Contains(said, "Choosing it sets Provider (vault.provider) as well.") {
		t.Errorf("/settings vault.model = %q, want the provider it sets as well", said)
	}
	if said := say("vault.provider"); !strings.Contains(said, "A choice of Model (vault.model) sets it as well, so the two are changed together.") {
		t.Errorf("/settings vault.provider = %q, want the model whose choices set it", said)
	}
}

func TestSettingsSaysBlankForNothingHeld(t *testing.T) {
	cfg := heldFixture(t)
	said := run(t, cfg, "vault")
	for _, want := range []string{"Token (vault.token): not set", "Values (vault.values): blank", "Greeting (vault.greeting): blank"} {
		if !strings.Contains(said, want) {
			t.Errorf("/settings vault is missing %q:\n%s", want, said)
		}
	}
}
