package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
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
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func run(t *testing.T, cfg *config.Config, argument string) string {
	t.Helper()
	said, err := settings(context.Background(), cfg, &slash.Call{Argument: argument, Config: cfg}, argument)
	if err != nil {
		t.Fatal(err)
	}
	return said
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

func TestSettingsSaysBlankForNothingHeld(t *testing.T) {
	cfg := heldFixture(t)
	said := run(t, cfg, "vault")
	for _, want := range []string{"Token (vault.token): not set", "Values (vault.values): blank", "Greeting (vault.greeting): blank"} {
		if !strings.Contains(said, want) {
			t.Errorf("/settings vault is missing %q:\n%s", want, said)
		}
	}
}
