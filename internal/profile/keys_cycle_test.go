package profile

import (
	"bytes"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func TestCredentialWalksDropRecursiveAliasesOnly(t *testing.T) {
	raw := []byte("node: &node {label: saved, password: private, child: *node}\ncopy: *node\n")
	stripped, err := Unkeyed(nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stripped, []byte("private")) {
		t.Fatalf("credential was exported in %s", stripped)
	}
	restored := Rekeyed(nil, []byte("node: &node {label: saved, child: *node}\ncopy: *node\n"), raw)
	for _, test := range []struct {
		data []byte
		want string
	}{{stripped, ""}, {restored, "private"}} {
		var settings map[string]map[string]string
		if err := yaml.Unmarshal(test.data, &settings); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"node", "copy"} {
			if settings[key]["label"] != "saved" || settings[key]["password"] != test.want {
				t.Fatalf("%s lost settings in %s", key, test.data)
			}
		}
	}
}

// aliasFanOut builds a YAML document with levels levels of width aliases each (width^levels expanded visits).
func aliasFanOut(levels, width int, leaf, attach string) []byte {
	var b strings.Builder
	b.WriteString("password: private-value\n")
	b.WriteString("l0: &l0 [")
	for i := range width {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(leaf)
	}
	b.WriteString("]\n")
	for lvl := 1; lvl < levels; lvl++ {
		prev := "l" + string(rune('0'+lvl-1))
		cur := "l" + string(rune('0'+lvl))
		b.WriteString(cur + ": &" + cur + " [")
		for i := range width {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("*" + prev)
		}
		b.WriteString("]\n")
	}
	top := "l" + string(rune('0'+levels-1))
	b.WriteString(attach + "*" + top + "\n")
	return []byte(b.String())
}

func TestUnkeyedAndRekeyedBoundAliasFanOut(t *testing.T) {
	bomb := aliasFanOut(9, 9, "x", "top: ")

	stripped, err := Unkeyed(nil, bomb)
	if err == nil {
		t.Fatal("Unkeyed succeeded on 9-level alias fan-out; want budget error")
	}
	if stripped != nil {
		t.Fatalf("Unkeyed returned data on budget error: %d bytes", len(stripped))
	}
	if !strings.Contains(err.Error(), "too many YAML aliases") {
		t.Fatalf("Unkeyed error = %q, want alias budget message", err.Error())
	}

	// Alias fan-out in restored data trips the copy budget inside within/resolvedCopy.
	if restored := Rekeyed(nil, bomb, []byte("top: [[]]\n")); !bytes.Equal(restored, bomb) {
		t.Fatalf("Rekeyed with restored alias fan-out modified data (%d bytes vs %d)", len(restored), len(bomb))
	}

	// Alias fan-out under a declared secret in live data trips the visit budget inside holdsCredentials
	// and discards the entire pass (including the earlier top-level password).
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	cfg.Register(config.Sections{{Key: "vault", Title: "Vault", Settings: []config.Setting{
		{Key: "vault.top", Title: "Top", Default: []any{}, Secret: true},
	}}})
	secretBomb := aliasFanOut(9, 9, `""`, "vault:\n  top: ")
	data := []byte("vault: {}\n")
	if restored := Rekeyed(cfg, data, secretBomb); !bytes.Equal(restored, data) {
		t.Fatalf("Rekeyed with live secret alias fan-out returned %q, want original data %q", restored, data)
	}

	// Matching 9-level alias fan-out on both sides returns restored data unchanged.
	if restored := Rekeyed(nil, bomb, bomb); !bytes.Equal(restored, bomb) {
		t.Fatalf("Rekeyed with matching alias fan-out modified data (%d bytes vs %d)", len(restored), len(bomb))
	}
}
