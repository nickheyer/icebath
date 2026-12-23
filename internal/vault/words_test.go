package vault

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestKindsSayTheirFieldsAndSteps verifies the table of words every client reads: each kind has a name, a purpose and a noun, its steps
// ask for the name and the site first, then, for a login, how it signs in, and then every field of the kind exactly once in steps of
// at most three fields, and every field and identifier type has a name.
func TestKindsSayTheirFieldsAndSteps(t *testing.T) {
	for _, kind := range Kinds {
		said := KindOf(kind)
		if said.Title == "" || said.About == "" || said.Noun == "" {
			t.Fatalf("KindOf(%s) = %+v, want a name, a purpose and a noun", kind, said)
		}
		if len(said.Steps) == 0 || !slices.Equal(said.Steps[0].Keys, []string{"label", "origin"}) {
			t.Fatalf("KindOf(%s) steps = %+v, want the name and the site first", kind, said.Steps)
		}
		var asked []string
		for _, step := range said.Steps {
			if step.Intro == "" || len(step.Keys) == 0 || len(step.Keys) > 3 {
				t.Fatalf("KindOf(%s) step %+v, want a sentence and one to three fields", kind, step)
			}
			asked = append(asked, step.Keys...)
		}
		want := []string{"label", "origin"}
		for _, field := range KindFields(kind) {
			want = append(want, field.Key)
			if field.Title == "" || field.Title == field.Key {
				t.Fatalf("field %s of %s has no name", field.Key, kind)
			}
		}
		slices.Sort(asked)
		slices.Sort(want)
		if !slices.Equal(asked, want) {
			t.Fatalf("KindOf(%s) asks %v, want every field once: %v", kind, asked, want)
		}
	}
	if steps := KindOf("login").Steps; !slices.Equal(steps[1].Keys, []string{"identifier_type"}) {
		t.Fatalf("login steps = %+v, want how it signs in second", steps)
	}
	choices := KindFields("login")[0].Choices
	for i, id := range IdentifierTypes {
		if choices[i].Value != id || choices[i].Title == "" || choices[i].Title == id {
			t.Fatalf("identifier choice %d = %+v, want %s with its name", i, choices[i], id)
		}
	}
	for _, field := range ItemFields() {
		if !field.Required || field.Title == "" || field.About == "" {
			t.Fatalf("item field %+v, want a required field with a name and help", field)
		}
	}
	if got := KindOf("pager"); got.Title != "pager" || len(got.Steps) != 0 {
		t.Fatalf("KindOf(unknown) = %+v, want its key as its name", got)
	}
}

// TestAddAndChangeRefuseASiteWithoutHTTP verifies that an item of the profile's own vault is saved only for a site that starts with
// https:// or http://, when it is added and when its site is changed.
func TestAddAndChangeRefuseASiteWithoutHTTP(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	v := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	address := map[string]string{"address_line1": "1 Main St", "city": "Springfield", "postal_code": "12345", "country": "US"}
	for _, site := range []string{"shop.example.com", "ftp://shop.example.com", "android://com.example.shop"} {
		if _, err := v.Add(cfg, "address", "Home", site, address); err == nil {
			t.Fatalf("Add(%q) saved an item for a site that is not a website", site)
		}
	}
	added, err := v.Add(cfg, "address", "Home", "https://shop.example.com/checkout", address)
	if err != nil {
		t.Fatal(err)
	}
	if added.Origin != "https://shop.example.com" {
		t.Fatalf("origin = %q, want the site's origin", added.Origin)
	}
	if _, err := v.Change(t.Context(), cfg, added.ID, "origin", "ftp://shop.example.com"); err == nil ||
		!strings.Contains(err.Error(), "https://") {
		t.Fatalf("Change(origin, ftp) = %v, want a refusal naming https://", err)
	}
	changed, err := v.Change(t.Context(), cfg, added.ID, "origin", "http://localhost:8080")
	if err != nil || changed.Origin != "http://localhost:8080" {
		t.Fatalf("Change(origin, http) = %+v, %v", changed, err)
	}
}
