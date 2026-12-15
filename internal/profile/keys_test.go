package profile

import (
	"bytes"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func unmarshalMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := yaml.Unmarshal(data, &out); err != nil {
		t.Fatalf("yaml.Unmarshal failed: %v\n%s", err, data)
	}
	return out
}

func TestRekeyedResolvesLiveAliases(t *testing.T) {
	live := []byte("password: &k private-a\nproviders:\n  a:\n    password: *k\n")
	data := []byte("providers:\n  a: {}\n")
	got := Rekeyed(nil, data, live)
	if bytes.Contains(got, []byte("*k")) || bytes.Contains(got, []byte("&k")) {
		t.Fatalf("Rekeyed output kept alias or anchor:\n%s", got)
	}
	m := unmarshalMap(t, got)
	if m["password"] != "private-a" {
		t.Fatalf("top-level password = %v, want private-a", m["password"])
	}
	providers, _ := m["providers"].(map[string]any)
	a, _ := providers["a"].(map[string]any)
	if a["password"] != "private-a" {
		t.Fatalf("providers.a.password = %v, want private-a", a["password"])
	}
}

func TestRekeyedKeepsCredentialWhoseAnchorStaysBehind(t *testing.T) {
	live := []byte("label: &k private-a\nproviders:\n  a:\n    password: *k\n")
	data := []byte("providers:\n  a: {}\n")
	got := Rekeyed(nil, data, live)
	m := unmarshalMap(t, got)
	if _, hasLabel := m["label"]; hasLabel {
		t.Fatalf("non-credential anchor key label leaked into output:\n%s", got)
	}
	providers, _ := m["providers"].(map[string]any)
	a, _ := providers["a"].(map[string]any)
	if a["password"] != "private-a" {
		t.Fatalf("providers.a.password = %v, want private-a", a["password"])
	}
}

func TestRekeyedResolvesSequenceAliases(t *testing.T) {
	live := []byte("x: &k private-a\ntoken: [*k]\n")
	data := []byte("token: []\n")
	got := Rekeyed(nil, data, live)
	m := unmarshalMap(t, got)
	list, ok := m["token"].([]any)
	if !ok || len(list) != 1 || list[0] != "private-a" {
		t.Fatalf("token = %v, want [private-a]\n%s", m["token"], got)
	}
}

func TestRekeyedDropsLiveAnchors(t *testing.T) {
	live := []byte("providers:\n  a:\n    password: &k private-a\n")
	data := []byte("k: &k other\nproviders:\n  a: {}\nlater: *k\n")
	got := Rekeyed(nil, data, live)
	m := unmarshalMap(t, got)
	if m["later"] != "other" {
		t.Fatalf("later = %v, want other\n%s", m["later"], got)
	}
	providers, _ := m["providers"].(map[string]any)
	a, _ := providers["a"].(map[string]any)
	if a["password"] != "private-a" {
		t.Fatalf("providers.a.password = %v, want private-a", a["password"])
	}
}

func TestRekeyedDoesNotShareAcrossRestoredAliases(t *testing.T) {
	data := []byte("providers:\n  a: &r {name: one}\n  b: *r\n")
	live := []byte("providers:\n  b: {name: one, password: private-b}\n  a: {name: one}\n")
	got := Rekeyed(nil, data, live)
	m := unmarshalMap(t, got)
	providers, _ := m["providers"].(map[string]any)
	a, _ := providers["a"].(map[string]any)
	b, _ := providers["b"].(map[string]any)
	if b["password"] != "private-b" {
		t.Fatalf("providers.b.password = %v, want private-b\n%s", b["password"], got)
	}
	if _, leaked := a["password"]; leaked {
		t.Fatalf("providers.a gained password through shared restored alias:\n%s", got)
	}
}

func TestRekeyedKeepsAliasesOfDisplacedEmptyValue(t *testing.T) {
	data := []byte("providers:\n  a: {password: &e \"\"}\n  b: {password: *e}\n")
	live := []byte("providers:\n  a: {password: private-a}\n  b: {}\n")
	got := Rekeyed(nil, data, live)
	m := unmarshalMap(t, got)
	providers, _ := m["providers"].(map[string]any)
	a, _ := providers["a"].(map[string]any)
	b, _ := providers["b"].(map[string]any)
	if a["password"] != "private-a" {
		t.Fatalf("providers.a.password = %v, want private-a", a["password"])
	}
	val, has := b["password"]
	if !has || val != "" {
		t.Fatalf("providers.b.password = (%v, present=%v), want (\"\", true)\n%s", val, has, got)
	}
}

func TestRekeyedGivesUpPastCopyLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("l0: &l0 [x,x,x,x,x,x,x,x,x,x]\n")
	for lvl := 1; lvl < 5; lvl++ {
		prev := "l" + string(rune('0'+lvl-1))
		cur := "l" + string(rune('0'+lvl))
		b.WriteString(cur + ": &" + cur + " [")
		for i := range 10 {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("*" + prev)
		}
		b.WriteString("]\n")
	}
	b.WriteString("top: *l4\n")
	data := []byte(b.String())
	live := []byte("top: [[]]\n")

	if got := Rekeyed(nil, data, live); !bytes.Equal(got, data) {
		t.Fatalf("Rekeyed past copyLimit modified data (%d bytes vs %d)", len(got), len(data))
	}
}

func TestUnkeyedReadsAliasKeysByName(t *testing.T) {
	stripped, err := Unkeyed(nil, []byte("names: &n password\ndb:\n  *n : private-a\n"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stripped, []byte("private-a")) {
		t.Fatalf("credential remained in stripped output:\n%s", stripped)
	}
	m := unmarshalMap(t, stripped)
	db, _ := m["db"].(map[string]any)
	if _, has := db["password"]; has {
		t.Fatalf("db still holds password key:\n%s", stripped)
	}
}

func TestUnkeyedNeverReturnsWhatItCannotStrip(t *testing.T) {
	out, err := Unkeyed(nil, []byte("a:\n\tb: {password: plain}\n"))
	if err == nil || out != nil {
		t.Fatalf("Unkeyed on broken YAML = (%q, %v), want (nil, error)", out, err)
	}
}
