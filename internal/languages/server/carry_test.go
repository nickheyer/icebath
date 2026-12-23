package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	languagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// The words of the client the tests carry catalogs for: a greeting, a plural, and a text it has no translation of yet.
const (
	welcome = "Welcome back, %s."
	unsaid  = "Only in English."
)

// saved is the catalog key of the plural the client carries.
var saved = lang.Key("Saved %d notes.", "Saved %d note.", "", true, false)

// carrying is the language service of a new settings folder with the hello of ServerService, its languages host and its settings.
type carrying struct {
	srv       *server.Server
	service   *service
	languages *languages.Languages
	config    *config.Config
}

// carryServer serves LanguageService and the hello of ServerService over a new settings folder.
func carryServer(t *testing.T) carrying {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(languagesconfig.FolderVariable, "")
	t.Setenv(languagesconfig.UseVariable, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	l := languages.New(cfg)
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	s := serve(srv, cfg, l)
	srv.Register(s)
	serverserver.Register(srv)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return carrying{srv: srv, service: s, languages: l, config: cfg}
}

// window returns the language client of a new window and its ID. A window with a name says hello as that client first.
func (c carrying) window(t *testing.T, name string) (languagesv1connect.LanguageServiceClient, string) {
	t.Helper()
	id := client.NewIdentity("default")
	conn := client.InProcess(c.srv.Services, id)
	if name != "" {
		if _, err := client.Hello(t.Context(), conn, client.Info{Name: name, Kind: "desktop"}, nil); err != nil {
			t.Fatalf("Hello as %s: %v", name, err)
		}
	}
	return languagesv1connect.NewLanguageServiceClient(conn), id.ID()
}

// dutch is the Dutch catalog the client carries: two words that fit, one whose placeholders differ from the English text, and one that
// names a plural form no language has.
func dutch() *languagesv1.CarriedLanguage {
	return &languagesv1.CarriedLanguage{Language: "nl", Entries: []*languagesv1.Entry{
		{Key: welcome, Text: "Welkom terug, %s."},
		{Key: saved, Forms: map[string]string{"one": "%d notitie opgeslagen.", "other": "%d notities opgeslagen."}},
		{Key: "Broken %s", Text: "Kapot"},
		{Key: "Odd %d", Forms: map[string]string{"several": "%d raar"}},
	}}
}

// listed returns the language of List with id, or nil.
func listed(response *languagesv1.ListResponse, id string) *languagesv1.Language {
	for _, each := range response.GetLanguages() {
		if each.GetId() == id {
			return each
		}
	}
	return nil
}

// TestACarryNeedsAWindowThatNamedItsClient verifies that a window with no client name carries nothing.
func TestACarryNeedsAWindowThatNamedItsClient(t *testing.T) {
	c := carryServer(t)
	anonymous, _ := c.window(t, "")
	_, err := anonymous.Carry(t.Context(), &languagesv1.CarryRequest{Languages: []*languagesv1.CarriedLanguage{dutch()}})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Carry from a window with no client name = %v, want FailedPrecondition", err)
	}
	if c.languages.Speaks("nl") {
		t.Error("a refused carry left Dutch behind")
	}
}

// TestACarryServesItsClientsWindowsAlone verifies a carry end to end: the entries that do not fit come back as problems, List, Pick,
// Catalog and Export from a window of the client cover its words and languages while a window of another client sees none of them,
// an extension pack cannot override them, each change raises a languages change, a carry of nothing drops them, and the catalogs go
// once the last window that carried them is gone.
func TestACarryServesItsClientsWindowsAlone(t *testing.T) {
	c := carryServer(t)
	changes := hooks.NewChanges()
	c.languages.Changing(changes)
	var heard []hooks.Change
	defer changes.Listen(func(change hooks.Change) { heard = append(heard, change) })()
	acme, acmeWindow := c.window(t, "acme")
	zed, _ := c.window(t, "zed")
	before, err := acme.List(t.Context(), &languagesv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	carry := &languagesv1.CarryRequest{Languages: []*languagesv1.CarriedLanguage{dutch()}, Texts: []string{unsaid, ""}}
	held, err := acme.Carry(t.Context(), carry)
	if err != nil {
		t.Fatal(err)
	}
	if held.GetLanguages() != 1 || held.GetTexts() != 5 {
		t.Errorf("Carry holds %d languages and %d texts, want Dutch and the five texts of the client", held.GetLanguages(), held.GetTexts())
	}
	if problems := held.GetProblems(); len(problems) != 2 || !slices.ContainsFunc(problems, func(p string) bool {
		return strings.Contains(p, "Broken %s")
	}) || !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "several") }) {
		t.Errorf("Carry problems = %q, want the mismatched placeholder and the plural form no language has", problems)
	}
	if len(heard) != 1 || heard[0].Topic != hooks.ChangedLanguages || !slices.Equal(heard[0].IDs, []string{"acme"}) {
		t.Errorf("the carry raised %+v, want one languages change for acme", heard)
	}
	mine, err := acme.List(t.Context(), &languagesv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := zed.List(t.Context(), &languagesv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	nl := listed(mine, "nl")
	if nl == nil || nl.GetSaid() != 2 || listed(theirs, "nl") != nil {
		t.Errorf("Dutch is listed as %v for acme and %v for zed, want it for acme alone with its two words", nl, listed(theirs, "nl"))
	}
	if got, want := listed(mine, "en").GetTexts(), listed(before, "en").GetTexts()+5; got != want {
		t.Errorf("acme counts %d texts, want the %d of icebath and its own", got, want)
	}
	if got, want := listed(theirs, "en").GetTexts(), listed(before, "en").GetTexts(); got != want {
		t.Errorf("zed counts %d texts, want icebath's %d alone", got, want)
	}
	picked, err := acme.Pick(t.Context(), &languagesv1.PickRequest{Computer: []string{"nl_BE.UTF-8"}})
	if err != nil || picked.GetId() != "nl" || picked.GetBy() != languages.PickedComputer || picked.GetLanguage().GetSaid() != 2 {
		t.Errorf("acme picks %v (%v), want Dutch by its computer", picked, err)
	}
	if other, err := zed.Pick(t.Context(), &languagesv1.PickRequest{Computer: []string{"nl_BE.UTF-8"}}); err != nil ||
		other.GetId() != "en" || other.GetBy() != languages.PickedEnglish {
		t.Errorf("zed picks %v (%v), want English", other, err)
	}
	if err := c.config.Set(languagesconfig.Use, "fr"); err != nil {
		t.Fatal(err)
	}
	if profile, err := acme.Pick(t.Context(), &languagesv1.PickRequest{Own: "xx", Computer: []string{"nl"}}); err != nil ||
		profile.GetId() != "fr" || profile.GetBy() != languages.PickedProfile {
		t.Errorf("acme picks %v (%v), want French by the profile", profile, err)
	}
	if own, err := acme.Pick(t.Context(), &languagesv1.PickRequest{Own: "nl-NL"}); err != nil || own.GetId() != "nl" ||
		own.GetBy() != languages.PickedOwn {
		t.Errorf("acme picks %v (%v), want Dutch by its own choice", own, err)
	}
	catalog, err := acme.Catalog(t.Context(), &languagesv1.CatalogRequest{Language: "nl"})
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]*languagesv1.Entry{}
	for _, entry := range catalog.GetEntries() {
		entries[entry.GetKey()] = entry
	}
	if entries[welcome].GetText() != "Welkom terug, %s." || entries[saved].GetForms()["one"] != "%d notitie opgeslagen." ||
		entries["Broken %s"] != nil {
		t.Errorf("acme's Dutch catalog = %v, want its two words that fit", entries)
	}
	if _, err := zed.Catalog(t.Context(), &languagesv1.CatalogRequest{Language: "nl"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("zed's Dutch catalog = %v, want NotFound", err)
	}
	exported, err := acme.Export(t.Context(), &languagesv1.ExportRequest{Language: "de"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(exported.GetPath()); err != nil || !strings.Contains(string(data), `"`+unsaid+`":`) {
		t.Errorf("acme's German export leaves out its untranslated text (%v)", err)
	}
	if !c.languages.Replaces("de", welcome) || !c.languages.Replaces("nl", saved) {
		t.Error("an extension pack may override a word acme carries")
	}
	again, err := acme.Carry(t.Context(), carry)
	if err != nil || again.GetTexts() != 5 || len(heard) != 1 {
		t.Errorf("carrying the same catalogs again held %v (%v) and raised %d changes, want the same and none", again, err, len(heard)-1)
	}
	nothing, err := acme.Carry(t.Context(), &languagesv1.CarryRequest{})
	if err != nil || nothing.GetTexts() != 0 || c.languages.Speaks("nl") || len(heard) != 2 {
		t.Errorf("carrying nothing held %v (%v), want nothing and Dutch gone", nothing, err)
	}
	if _, err := acme.Carry(t.Context(), carry); err != nil {
		t.Fatal(err)
	}
	c.service.gone(acmeWindow)
	if c.languages.Speaks("nl") || slices.Contains(c.languages.Of("acme").Ids(c.config), "nl") || len(heard) != 4 {
		t.Error("acme's catalogs stayed after the last window that carried them was gone")
	}
}

// TestACarryHasBounds verifies that a carry of more languages or bytes than a client can carry is refused whole.
func TestACarryHasBounds(t *testing.T) {
	c := carryServer(t)
	acme, _ := c.window(t, "acme")
	many := &languagesv1.CarryRequest{}
	for range carriedMost + 1 {
		many.Languages = append(many.Languages, &languagesv1.CarriedLanguage{Language: "nl"})
	}
	if _, err := acme.Carry(t.Context(), many); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a carry of %d languages = %v, want InvalidArgument", len(many.Languages), err)
	}
	large := &languagesv1.CarryRequest{Texts: []string{strings.Repeat("x", carryMost+1)}}
	if _, err := acme.Carry(t.Context(), large); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a carry larger than %d bytes = %v, want InvalidArgument", carryMost, err)
	}
	if c.languages.Speaks("nl") {
		t.Error("a refused carry left catalogs behind")
	}
}
