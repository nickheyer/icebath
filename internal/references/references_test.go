package references

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

type fixedPrefixes []Prefix

func (p fixedPrefixes) Prefixes(*config.Config) []Prefix { return p }

func testReferencesConfig(t *testing.T) (*config.Config, *References) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	refs := New(cfg)
	toolsconfig.Register(cfg,
		func() []config.Option { return nil },
		func(*config.Config) []config.Option { return nil },
		func() []config.Option { return nil },
	)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option {
		return []config.Option{
			{Value: "local", Title: "Local"},
			{Value: "docker", Title: "Docker"},
		}
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg, refs
}

func TestPrefixRedactionRules(t *testing.T) {
	cfg, refs := testReferencesConfig(t)
	token := "ghp_" + strings.Repeat("F", 29)
	body := "token=" + token

	refs.Register(fixedPrefixes{
		{
			Name:    "note",
			About:   "Redacted note",
			Redacts: true,
			Expand: func(_ context.Context, ask Ask, ref Reference) (string, error) {
				return Block(ask, SignOther, ref.Target, body), nil
			},
		},
		{
			Name:    "cred",
			About:   "Always secret",
			Redacts: true,
			Secret:  func(Ask, Reference) bool { return true },
			Expand: func(_ context.Context, ask Ask, ref Reference) (string, error) {
				return Block(ask, SignOther, ref.Target, body), nil
			},
		},
		{
			Name:    "plain",
			About:   "Unredacted text",
			Redacts: false,
			Expand: func(_ context.Context, ask Ask, ref Reference) (string, error) {
				return Block(ask, SignOther, ref.Target, body), nil
			},
		},
	})

	ask := Ask{Config: cfg, Window: 100000}

	if err := cfg.Set(toolsconfig.RedactSecrets, true); err != nil {
		t.Fatal(err)
	}
	redactedOn := refs.Expand(t.Context(), ask, "see @note:a")
	if strings.Contains(redactedOn.Added, token) {
		t.Fatalf("Redacts prefix leaked token when redact_secrets is on:\n%s", redactedOn.Added)
	}
	plainOn := refs.Expand(t.Context(), ask, "see @plain:a")
	if !strings.Contains(plainOn.Added, token) {
		t.Fatalf("prefix without Redacts should stay untouched:\n%s", plainOn.Added)
	}

	if err := cfg.Set(toolsconfig.RedactSecrets, false); err != nil {
		t.Fatal(err)
	}
	redactedOff := refs.Expand(t.Context(), ask, "see @note:a")
	if !strings.Contains(redactedOff.Added, token) {
		t.Fatalf("Redacts prefix should not redact when redact_secrets is off:\n%s", redactedOff.Added)
	}
	secretOff := refs.Expand(t.Context(), ask, "see @cred:a")
	if strings.Contains(secretOff.Added, token) {
		t.Fatalf("Secret prefix leaked token when redact_secrets is off:\n%s", secretOff.Added)
	}
}

func TestHostPrefixBlockedOnHostedProfileAndAllowedOnDocker(t *testing.T) {
	cfg, refs := testReferencesConfig(t)
	refs.Register(fixedPrefixes{
		{
			Name:  "local",
			About: "Host files",
			Host:  true,
			Expand: func(_ context.Context, ask Ask, ref Reference) (string, error) {
				return Block(ask, SignFile, ref.Target, "contents"), nil
			},
		},
	})
	ask := Ask{Config: cfg, Window: 100000}

	if err := cfg.Set(terminalconfig.HostedTenant, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	hosted := refs.Expand(t.Context(), ask, "read @local:a.txt")
	if len(hosted.Attached) != 1 || !strings.Contains(hosted.Attached[0].Failure, "not available for a hosted profile") {
		t.Fatalf("hosted expand = %+v, want hosted-profile refusal", hosted.Attached)
	}
	offers := refs.Complete(t.Context(), ask, "@loc", 10)
	if slices.ContainsFunc(offers, func(o Offer) bool { return o.Text == "@local:" }) {
		t.Fatalf("Complete offered @local: on hosted profile: %+v", offers)
	}

	if err := cfg.Set(terminalconfig.HostedTenant, ""); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(terminalconfig.Backend, "docker"); err != nil {
		t.Fatal(err)
	}
	docker := refs.Expand(t.Context(), ask, "read @local:a.txt")
	if len(docker.Attached) != 1 || docker.Attached[0].Failure != "" || !strings.Contains(docker.Added, "contents") {
		t.Fatalf("docker expand = %+v, added=%q, want success", docker.Attached, docker.Added)
	}
	offers = refs.Complete(t.Context(), ask, "@loc", 10)
	if !slices.ContainsFunc(offers, func(o Offer) bool { return o.Text == "@local:" }) {
		t.Fatalf("Complete omitted @local: on docker profile: %+v", offers)
	}
}
