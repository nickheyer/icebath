package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/vault"
)

// vaulted builds VaultService over a settings folder of its own and returns its verbs.
func vaulted(t *testing.T) (*Verbs, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	host := vault.New(cfg)
	verbs := Register(server.New(cfg), cfg, host)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return verbs, cfg
}

// home is the fields of a test address.
var home = map[string]string{"address_line1": "1 Main St", "city": "Springfield", "postal_code": "12345", "country": "US"}

// TestListSaysKindsFieldsAndWhereTheKeyMoves verifies that List sorts items by kind, gives every kind its name, purpose, noun, fields
// with their names and choices and the steps that ask for them, gives the name and the site every item has, and says where the key can
// move.
func TestListSaysKindsFieldsAndWhereTheKeyMoves(t *testing.T) {
	verbs, cfg := vaulted(t)
	ctx := context.Background()
	if _, err := verbs.Add(cfg, "address", "Home", "https://shop.example.com", home); err != nil {
		t.Fatal(err)
	}
	login := map[string]string{"identifier_type": "email", "identifier": "me@example.com", "password": "a-password-never-shown"}
	added, err := verbs.Add(cfg, "login", "GitHub", "https://github.com", login)
	if err != nil {
		t.Fatal(err)
	}
	if added.GetNote() != "Saved GitHub, an account for https://github.com, as "+added.GetItem().GetHandle()+"." {
		t.Fatalf("Add note = %q", added.GetNote())
	}
	listed, err := verbs.List(ctx, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, it := range listed.GetItems() {
		order = append(order, it.GetKind())
	}
	if !slices.Equal(order, []string{"login", "address"}) {
		t.Fatalf("items by kind = %v, want the login first", order)
	}
	if len(listed.GetKinds()) != len(vault.Kinds) {
		t.Fatalf("kinds = %v", listed.GetKinds())
	}
	for _, kind := range listed.GetKinds() {
		if kind.GetTitle() == "" || kind.GetAbout() == "" || kind.GetNoun() == "" || len(kind.GetSteps()) < 2 {
			t.Fatalf("kind %s = %v, want its words and steps", kind.GetKind(), kind)
		}
		for _, f := range kind.GetFields() {
			if f.GetTitle() == "" {
				t.Fatalf("field %s of %s has no name", f.GetKey(), kind.GetKind())
			}
		}
	}
	signs := listed.GetKinds()[0].GetFields()[0]
	if signs.GetKey() != "identifier_type" || len(signs.GetChoices()) != 3 || signs.GetChoices()[0].GetTitle() != "Email address" {
		t.Fatalf("identifier_type = %v, want three titled choices", signs)
	}
	var common []string
	for _, f := range listed.GetItemFields() {
		common = append(common, f.GetKey()+"="+f.GetTitle())
	}
	if !slices.Equal(common, []string{"label=Name", "origin=Site"}) {
		t.Fatalf("item fields = %v", common)
	}
	if listed.GetKey().GetStorage() != "file" || !slices.Equal(listed.GetKey().GetMoves(), []string{"keychain"}) {
		t.Fatalf("key = %v, want a file that can move to the keychain", listed.GetKey())
	}
}

// TestKeyMovesFollowWhereTheKeyIs verifies where the key can move from each place it can be, and what a move says.
func TestKeyMovesFollowWhereTheKeyIs(t *testing.T) {
	for _, c := range []struct {
		view vault.KeyView
		want []string
	}{
		{vault.KeyView{Location: vault.Location{Storage: "none"}, Configured: "file"}, []string{"keychain"}},
		{vault.KeyView{Location: vault.Location{Storage: "none"}, Configured: "keychain"}, []string{"file"}},
		{vault.KeyView{Location: vault.Location{Storage: "file"}}, []string{"keychain"}},
		{vault.KeyView{Location: vault.Location{Storage: "file", Left: "an-account"}}, []string{"keychain", "file"}},
		{vault.KeyView{Location: vault.Location{Storage: "keychain"}}, []string{"file"}},
	} {
		if got := moves(c.view); !slices.Equal(got, c.want) {
			t.Fatalf("moves(%+v) = %v, want %v", c.view, got, c.want)
		}
	}
	for _, c := range []struct {
		view vault.KeyView
		to   string
		says string
	}{
		{vault.KeyView{Location: vault.Location{Storage: "none"}}, "keychain", "keychain when the first item is saved"},
		{vault.KeyView{Location: vault.Location{Storage: "none"}}, "file", "file beside the vault when the first item is saved"},
		{vault.KeyView{Location: vault.Location{Storage: "file", Path: "/p/vault.key", Left: "an-account"}}, "file", "an-account"},
		{vault.KeyView{Location: vault.Location{Storage: "keychain"}, Keychain: "the keyring"}, "keychain", "/vault key move file"},
		{vault.KeyView{Location: vault.Location{Storage: "file", Path: "/p/vault.key"}}, "file", "/p/vault.key"},
	} {
		if got := moved(c.view, c.to); !strings.Contains(got, c.says) {
			t.Fatalf("moved(%+v, %s) = %q, want it to say %q", c.view, c.to, got, c.says)
		}
	}
	verbs, cfg := vaulted(t)
	movedKey, err := verbs.MoveKey(cfg, "file")
	if err != nil || movedKey.GetKey().GetStorage() != "none" || !strings.Contains(movedKey.GetNote(), "There is no vault key yet") {
		t.Fatalf("MoveKey(file) before any item = %v, %v", movedKey, err)
	}
	if said, err := verbs.Keyed(cfg); err != nil || !strings.Contains(said, "There is no vault key yet") ||
		!strings.Contains(said, "/vault key move keychain") {
		t.Fatalf("Keyed() = %q, %v", said, err)
	}
}

// TestItemsAreChangedAndRemovedWithWhatWasDone verifies that Item gives every field with its name and no secret value, and that Change
// and Remove say what they did, and Remove says when no item has the handle.
func TestItemsAreChangedAndRemovedWithWhatWasDone(t *testing.T) {
	verbs, cfg := vaulted(t)
	ctx := context.Background()
	login := map[string]string{"identifier_type": "username", "identifier": "me", "password": "a-password-never-shown"}
	added, err := verbs.Add(cfg, "login", "GitHub", "https://github.com", login)
	if err != nil {
		t.Fatal(err)
	}
	handle := added.GetItem().GetHandle()
	found, err := verbs.Item(ctx, cfg, handle)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range found.GetValues() {
		if value.GetField().GetTitle() == "" || value.GetField().GetSecret() && value.GetValue() != "" {
			t.Fatalf("value %v, want a named field and no secret", value)
		}
	}
	changed, err := verbs.Change(ctx, cfg, handle, "label", "GitHub work")
	if err != nil || changed.GetNote() != "Changed the name of GitHub work." {
		t.Fatalf("Change(label) = %v, %v", changed, err)
	}
	if changed, err = verbs.Change(ctx, cfg, handle, "identifier", "me@example.com"); err != nil ||
		changed.GetNote() != "Changed the email, phone or username of GitHub work." {
		t.Fatalf("Change(identifier) = %v, %v", changed, err)
	}
	removed, err := verbs.Remove(ctx, cfg, handle)
	if err != nil || !removed.GetRemoved() || !strings.HasPrefix(removed.GetNote(), "Removed GitHub work from the vault.") {
		t.Fatalf("Remove = %v, %v", removed, err)
	}
	if removed, err = verbs.Remove(ctx, cfg, handle); err != nil || removed.GetRemoved() || !strings.Contains(removed.GetNote(), "/vault list") {
		t.Fatalf("Remove again = %v, %v", removed, err)
	}
}
