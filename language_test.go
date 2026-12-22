package icebath

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"

	"golang.org/x/text/feature/plural"

	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	languagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// notebook are the catalogs of a sample program's own words: German, and an English catalog the server leaves out.
func notebook() Catalogs {
	return Catalogs{Languages: map[string]lang.Catalog{
		"de": {
			"Open the notebook.":        {Text: "Öffne das Notizbuch."},
			"%d note ⟨plural⟩ %d notes": {Forms: map[plural.Form]string{plural.One: "%d Notiz", plural.Other: "%d Notizen"}},
		},
		"en": {"Open the notebook.": {Text: "Open it."}},
	}, Texts: []string{"Close the notebook."}}
}

// TestTheWindowSpeaksTheLanguageTheServerPicks verifies, against a server in this process, that PickLanguage takes the window's own
// choice and else the profile's language setting, and speaks the answer; that Words builds the program's words from the server's catalog
// with plural forms, over catalogs laid under it; and that the catalogs a program carries are translated for it, with the English one
// left out as a problem.
func TestTheWindowSpeaksTheLanguageTheServerPicks(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c, err := srv.Client(ctx, ClientOptions{Label: Label{Name: "notes"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	picked, err := c.PickLanguage(ctx, "de")
	if err != nil || picked.ID != "de" || picked.By != PickedOwn || picked.Language.GetId() != "de" || c.Language() != "de" {
		t.Fatalf("PickLanguage(de) = (%+v, %v), speaking %q, want the window's own choice", picked, err, c.Language())
	}
	words, err := c.Words(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := words.T("Duplicate catalog key %q on line %d.", "a", 3); got != `Doppelter Katalogschlüssel "a" in Zeile 3.` {
		t.Errorf("the words in German say %q", got)
	}
	if got := words.N(2, "%s day", "%s days", "2"); got != "2 Tage" {
		t.Errorf("the plural in German says %q, want 2 Tage", got)
	}

	carried, err := c.Carry(ctx, notebook())
	if err != nil {
		t.Fatal(err)
	}
	if len(carried.Problems) == 0 || carried.Languages < 1 || carried.Texts < 3 {
		t.Errorf("Carry() = %+v, want the German catalog held, the English one left out as a problem, and every text known", carried)
	}
	words, err = c.Words(ctx, "de", lang.Catalog{"Only here.": {Text: "Nur hier."}})
	if err != nil {
		t.Fatal(err)
	}
	for _, said := range []struct{ got, want string }{
		{words.T("Open the notebook."), "Öffne das Notizbuch."},
		{words.N(2, "%d note", "%d notes", 2), "2 Notizen"},
		{words.N(1, "%d note", "%d notes", 1), "1 Notiz"},
		{words.T("Only here."), "Nur hier."},
		{words.T("Close the notebook."), "Close the notebook."},
	} {
		if said.got != said.want {
			t.Errorf("the program's words say %q, want %q", said.got, said.want)
		}
	}

	if _, err := c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: languagesconfig.Use, Value: "fr"}}}); err != nil {
		t.Fatal(err)
	}
	picked, err = c.PickLanguage(ctx, "")
	if err != nil || picked.ID != "fr" || picked.By != PickedProfile || c.Language() != "fr" {
		t.Errorf("PickLanguage() with the profile on French = (%+v, %v), want French by the profile", picked, err)
	}
}

// TestTheLanguageIsFollowed verifies, against a server in this process, that FollowLanguage carries the program's catalogs, tells the
// language and the words as the follow starts, tells them again when the profile's language setting changes, with the carried words
// translated, and ends with its context.
func TestTheLanguageIsFollowed(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c, err := srv.Client(ctx, ClientOptions{Label: Label{Name: "notes"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	type spoken struct {
		picked Picked
		words  *lang.Language
	}
	heard := make(chan spoken, 16)
	carries := make(chan error, 16)
	catalogs := notebook()
	following, stop := context.WithCancel(ctx)
	followed := make(chan error, 1)
	go func() {
		followed <- c.FollowLanguage(following, Speaking{Carry: &catalogs,
			Spoken:  func(picked Picked, words *lang.Language) { heard <- spoken{picked, words} },
			Carried: func(_ Carried, err error) { carries <- err }})
	}()
	select {
	case err := <-carries:
		if err != nil {
			t.Errorf("the follow's carry failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("FollowLanguage() never carried the program's catalogs")
	}
	select {
	case <-heard:
	case <-ctx.Done():
		t.Fatal("FollowLanguage() never told the language as it started")
	}
	if _, err := c.SaveSettings(ctx, SettingsSave{Values: []SettingValue{{Key: languagesconfig.Use, Value: "de"}}}); err != nil {
		t.Fatal(err)
	}
	for {
		var now spoken
		select {
		case now = <-heard:
		case <-ctx.Done():
			t.Fatal("FollowLanguage() never told the language the profile changed to")
		}
		if now.picked.ID != "de" {
			continue
		}
		if now.picked.By != PickedProfile || now.words.T("Open the notebook.") != "Öffne das Notizbuch." || c.Language() != "de" {
			t.Errorf("after the change the window speaks %+v with %q", now.picked, now.words.T("Open the notebook."))
		}
		break
	}
	stop()
	if err := <-followed; !errors.Is(err, context.Canceled) {
		t.Errorf("FollowLanguage() ended with %v, want the end of its context", err)
	}
}

// TestCatalogsAreReadFromTheirFolder verifies that CatalogsIn reads a program's catalogs laid out as a server reads them, merging the
// files of one language in name order, passing over the domains file and what names no language, and refuses files with no locales
// folder.
func TestCatalogsAreReadFromTheirFolder(t *testing.T) {
	files := fstest.MapFS{
		"locales/domains.yaml":          {Data: []byte("app: app.yaml\n")},
		"locales/de/app.yaml":           {Data: []byte("\"Open the notebook.\": \"Öffne das Notizbuch.\"\n")},
		"locales/de/more.yml":           {Data: []byte("\"Open the notebook.\": \"Mach auf.\"\n\"Close it.\": \"Schließ es.\"\n")},
		"locales/fr.yaml":               {Data: []byte("\"Close it.\": \"Ferme-le.\"\n")},
		"locales/not a language/x.yaml": {Data: []byte("\"Close it.\": \"?\"\n")},
	}
	read, err := CatalogsIn(files)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Languages) != 2 || read.Languages["de"]["Open the notebook."].Text != "Öffne das Notizbuch." ||
		read.Languages["de"]["Close it."].Text != "Schließ es." || read.Languages["fr"]["Close it."].Text != "Ferme-le." {
		t.Errorf("CatalogsIn() = %+v", read.Languages)
	}
	if _, err := CatalogsIn(fstest.MapFS{"other/de.yaml": {Data: []byte("a: b\n")}}); err == nil {
		t.Error("CatalogsIn() of files with no locales folder succeeded")
	}
}

// TestWordsAreBuiltFromACatalog verifies that WordsOf takes the language's names and direction, plain and plural entries, leaves out
// empty ones, and reads a key no layer holds in English.
func TestWordsAreBuiltFromACatalog(t *testing.T) {
	words := WordsOf(&languagesv1.CatalogResponse{Language: &languagesv1.Language{Id: "ar", Endonym: "العربية", English: "Arabic", Rtl: true},
		Entries: []*languagesv1.Entry{
			{Key: "Open.", Text: "افتح."},
			{Key: "Empty.", Text: ""},
			{Key: "%d file ⟨plural⟩ %d files", Forms: map[string]string{"one": "ملف %d", "other": "%d ملفات", "unknown": "?"}},
		}})
	if words.ID() != "ar" || !words.RightToLeft() || words.Endonym() != "العربية" {
		t.Errorf("WordsOf() speaks %s, right to left %t, named %s", words.ID(), words.RightToLeft(), words.Endonym())
	}
	if words.T("Open.") != "افتح." || words.T("Empty.") != "Empty." || words.Has("Empty.") {
		t.Errorf("WordsOf() says %q and %q", words.T("Open."), words.T("Empty."))
	}
	if !words.Has("%d file ⟨plural⟩ %d files") || words.T("Missing.") != "Missing." {
		t.Error("WordsOf() lost a plural entry, or translates a key it does not hold")
	}
}
