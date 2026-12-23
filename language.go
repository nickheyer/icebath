package icebath

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"golang.org/x/text/feature/plural"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	languagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// What picked the language a window speaks (Picked.By), as LanguageService.Pick says it.
const (
	// PickedOwn is the window's own choice
	PickedOwn = "own"
	// PickedProfile is the language the profile's language.use setting names
	PickedProfile = "profile"
	// PickedComputer is a language of this computer's user
	PickedComputer = "computer"
	// PickedEnglish is English, when nothing else matched
	PickedEnglish = "english"
)

// Picked is the language a server picked for a window.
type Picked struct {
	// ID is the language ID the window speaks, such as de or pt-br
	ID string
	// By says what picked it: PickedOwn, PickedProfile, PickedComputer or PickedEnglish
	By string
	// Language is the language with its names, its direction and how much of it is translated
	Language *languagesv1.Language
}

// ComputerLanguages returns the languages of this computer's user, most preferred first, as BCP 47 tags or locale strings such as de-AT
// or pt_BR.UTF-8: those the environment names (LC_ALL, LC_MESSAGES, every entry of LANGUAGE, LANG), then those the system's settings
// list. It is what a client sends LanguageService.Pick as the computer's languages.
func ComputerLanguages() []string {
	return languages.Computers()
}

// PickLanguage asks the server which language the window speaks in its profile (LanguageService.Pick), with own the language the window
// chose for itself, empty for none, and this computer's languages, and speaks the answer from the next request on: the server writes
// its own words in it and the program builds its words in it (Words). The server decides: the window's own choice when the profile has
// it, else the profile's language.use setting, else the first of this computer's languages the profile has, else English. A language the
// window chose and got is kept on every server the client moves to, and any other is picked again on each.
func (c *Client) PickLanguage(ctx context.Context, own string) (Picked, error) {
	return c.pickLanguage(ctx, c.Profile(), own)
}

// pickLanguage asks the server which language the window speaks in profile, with own its own choice, and speaks the answer.
func (c *Client) pickLanguage(ctx context.Context, profile, own string) (Picked, error) {
	answer, err := languagesv1connect.NewLanguageServiceClient(c.conn).Pick(ctx, &languagesv1.PickRequest{Profile: profile, Own: own,
		Computer: ComputerLanguages()})
	if err != nil {
		return Picked{}, err
	}
	picked := Picked{ID: answer.GetId(), By: answer.GetBy(), Language: answer.GetLanguage()}
	if picked.ID == "" {
		return Picked{}, errors.New("The server picked no language for this window, so it speaks the language it spoke before.")
	}
	c.id.Speak(picked.ID)
	c.mu.Lock()
	c.spoken = picked.By == PickedOwn
	c.mu.Unlock()
	return picked, nil
}

// WordsOf builds the program's words from a catalog response (LanguageService.Catalog): every entry of the response, its plural
// forms keyed by their CLDR names, over the catalogs in below, highest first, which hold words the server's catalog lacks. A key no
// layer holds reads in English. The language formats numbers, sizes, durations, dates, lists and plurals by its own CLDR rules.
func WordsOf(response *languagesv1.CatalogResponse, below ...lang.Catalog) *lang.Language {
	catalog := lang.Catalog{}
	for _, entry := range response.GetEntries() {
		if len(entry.GetForms()) == 0 {
			if entry.GetText() != "" {
				catalog[entry.GetKey()] = lang.Entry{Text: entry.GetText()}
			}
			continue
		}
		made := lang.Entry{Forms: map[plural.Form]string{}}
		for name, words := range entry.GetForms() {
			if form, ok := lang.FormOf(name); ok && words != "" {
				made.Forms[form] = words
			}
		}
		if len(made.Forms) > 0 {
			catalog[entry.GetKey()] = made
		}
	}
	described := response.GetLanguage()
	known := lang.Known{ID: described.GetId(), Endonym: described.GetEndonym(), English: described.GetEnglish(), RTL: described.GetRtl()}
	return lang.New(known, append([]lang.Catalog{catalog}, below...)...)
}

// Words returns the program's words in language, the language the window speaks when empty, from the catalog the server merged for the
// window's profile (LanguageService.Catalog): the extension language packs first, then the profile's catalogs, then the catalogs icebath
// bundles, those of the program running the server and those this client carried (Carry), over the catalogs in below.
func (c *Client) Words(ctx context.Context, language string, below ...lang.Catalog) (*lang.Language, error) {
	return c.words(ctx, c.Profile(), language, below)
}

// words returns the program's words in language from the catalog of profile, over below.
func (c *Client) words(ctx context.Context, profile, language string, below []lang.Catalog) (*lang.Language, error) {
	answer, err := c.catalog(ctx, profile, language)
	if err != nil {
		return nil, err
	}
	return WordsOf(answer, below...), nil
}

// catalog returns the catalog the server merged for language, the language the window speaks when empty, in profile.
func (c *Client) catalog(ctx context.Context, profile, language string) (*languagesv1.CatalogResponse, error) {
	if language == "" {
		language = c.Language()
	}
	return languagesv1connect.NewLanguageServiceClient(c.conn).Catalog(ctx, &languagesv1.CatalogRequest{Profile: profile,
		Language: language})
}

// Catalogs are the translations a client program has of its own words.
type Catalogs struct {
	// Languages are the catalogs by language ID, keyed by the English text of each word in the key format of lang.Catalog: a plural is
	// "<one> ⟨plural⟩ <other>" with its forms by CLDR name, and a text told apart by its context is "<text> ⟨<context>⟩"
	Languages map[string]lang.Catalog
	// Names give the name and the direction of a language icebath may know no name of, by language ID
	Names map[string]lang.Known
	// Texts are the English keys of the program's words that no catalog translates yet, which the server counts in each language's
	// coverage and writes for a translator
	Texts []string
}

// CatalogsIn reads the catalogs a program bundles for its own words from files, laid out as ServerOptions.Locales takes them: a locales
// folder at the root, with locales/<language ID>/<domain>.yaml files, or locales/<language ID>.yaml, and locales/domains.yaml, which
// names the domains and holds no words. A program carries what it read to a server it reaches (Carry), and gives the same files to a
// server it starts (ServerOptions.Locales). Of two files with the same key in one language, the first in name order wins. A folder or
// file whose name is no language ID is passed over.
func CatalogsIn(files fs.FS) (Catalogs, error) {
	read := Catalogs{Languages: map[string]lang.Catalog{}}
	listed, err := fs.ReadDir(files, languages.Folder)
	if err != nil {
		return Catalogs{}, fmt.Errorf("The %s folder of the program's catalogs could not be read: %w.", languages.Folder, err)
	}
	add := func(id, file string) error {
		data, err := fs.ReadFile(files, file)
		if err != nil {
			return fmt.Errorf("The catalog %s could not be read: %w.", file, err)
		}
		catalog, err := lang.Parse(data)
		if err != nil {
			return fmt.Errorf("The catalog %s is no catalog: %w.", file, err)
		}
		id = lang.Normalize(id)
		kept := read.Languages[id]
		if kept == nil {
			kept = lang.Catalog{}
			read.Languages[id] = kept
		}
		for key, entry := range catalog {
			if _, have := kept[key]; !have {
				kept[key] = entry
			}
		}
		return nil
	}
	for _, entry := range listed {
		name := entry.Name()
		switch {
		case name == languages.Domains:
		case entry.IsDir() && lang.Valid(name):
			inside, err := fs.ReadDir(files, path.Join(languages.Folder, name))
			if err != nil {
				return Catalogs{}, fmt.Errorf("The catalogs of %s could not be read: %w.", name, err)
			}
			for _, file := range inside {
				if !file.IsDir() && catalogFile(file.Name()) {
					if err := add(name, path.Join(languages.Folder, name, file.Name())); err != nil {
						return Catalogs{}, err
					}
				}
			}
		case !entry.IsDir() && catalogFile(name) && lang.Valid(strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")):
			if err := add(strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml"), path.Join(languages.Folder, name)); err != nil {
				return Catalogs{}, err
			}
		}
	}
	return read, nil
}

// catalogFile reports whether name is the name of a catalog file: a .yaml or .yml file.
func catalogFile(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

// Carried is what a server holds of the catalogs a client carried.
type Carried struct {
	// Problems say, in the window's language, each catalog or entry the server left out and why
	Problems []string
	// Languages is how many languages the server holds catalogs of for the client
	Languages int
	// Texts is how many distinct texts of the client the server knows, translated or not
	Texts int
}

// Carry hands the server the catalogs of the program's own words (LanguageService.Carry), in place of what the program carried before,
// so the server's Catalog, List coverage, Export and the profile's catalogs and extension packs include them for this client's windows.
// The window must have declared a client name (ClientOptions.Label.Name). The server holds them in memory until no window of the client
// is left, so a program carries them again on each server it reaches: FollowLanguage does that. Catalogs with no language and no text
// drop what the program carried.
func (c *Client) Carry(ctx context.Context, catalogs Catalogs) (Carried, error) {
	request := &languagesv1.CarryRequest{Texts: slices.Clone(catalogs.Texts)}
	for _, id := range slices.Sorted(maps.Keys(catalogs.Languages)) {
		carried := &languagesv1.CarriedLanguage{Language: id}
		if known, ok := catalogs.Names[id]; ok {
			carried.Endonym, carried.Rtl = known.Endonym, known.RTL
		}
		catalog := catalogs.Languages[id]
		for _, key := range slices.Sorted(maps.Keys(catalog)) {
			entry := catalog[key]
			sent := &languagesv1.Entry{Key: key}
			if entry.Plural() {
				sent.Forms = map[string]string{}
				for form, words := range entry.Forms {
					sent.Forms[lang.FormName(form)] = words
				}
			} else {
				sent.Text = entry.Text
			}
			carried.Entries = append(carried.Entries, sent)
		}
		request.Languages = append(request.Languages, carried)
	}
	answer, err := languagesv1connect.NewLanguageServiceClient(c.conn).Carry(ctx, request)
	if err != nil {
		return Carried{}, err
	}
	return Carried{Problems: answer.GetProblems(), Languages: int(answer.GetLanguages()), Texts: int(answer.GetTexts())}, nil
}

// Speaking says how a window follows the language it speaks (FollowLanguage).
type Speaking struct {
	// Profile is the profile whose language setting and catalogs count, the window's profile when empty
	Profile string
	// Own is the language the window chose for itself, empty to follow the profile's setting and this computer's languages
	Own string
	// Carry are the catalogs of the program's own words, carried on every server the client reaches. Nil carries nothing
	Carry *Catalogs
	// Below are catalogs laid under the server's catalog, for words it lacks, highest first
	Below []lang.Catalog
	// Spoken receives the language the window speaks and the program's words in it, first as the follow starts and again each time
	// either changes. It is called from one goroutine, one call at a time, and must return quickly
	Spoken func(Picked, *lang.Language)
	// Carried receives what each carry left out, or why the carry failed, nil to drop both. A carry that failed is made again the next
	// time the client reaches a server
	Carried func(Carried, error)
	// Pause is the first pause before a stream that broke opens again, or a failed pick is tried again. It doubles up to PauseMost. Zero
	// takes ListPause
	Pause time.Duration
	// PauseMost is the longest such pause. Zero takes ListPauseMost
	PauseMost time.Duration
}

// FollowLanguage keeps the window speaking its language for as long as ctx lasts: it carries the program's catalogs, picks the window's
// language (PickLanguage) and builds the program's words in it (Words), then does that again whenever the profile's language.use
// setting changes (ConfigService.Watch), the catalogs a client carries change (AgentService.Changes, topic languages), and each time the
// client reaches a server again, as after a move, where it carries the catalogs anew. Spoken hears each language and its words that
// differ from the last. A pick or a catalog that fails is tried again after a pause. FollowLanguage returns the cause of ctx when it
// ends, ErrClosed when the client closed, and the error of a server that has none of these services.
func (c *Client) FollowLanguage(ctx context.Context, speaking Speaking) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	again := make(chan struct{}, 1)
	poke := func() {
		select {
		case again <- struct{}{}:
		default:
		}
	}
	opts := FollowOptions{Pause: speaking.Pause, PauseMost: speaking.PauseMost, Final: []connect.Code{connect.CodeUnimplemented}}
	first, most := speaking.Pause, speaking.PauseMost
	if first <= 0 {
		first = ListPause
	}
	if most <= 0 {
		most = ListPauseMost
	}
	most = max(most, first)
	var followers sync.WaitGroup
	followers.Go(func() {
		stop(c.FollowSettings(ctx, speaking.Profile, []string{languagesconfig.Use}, func([]Change) { poke() }))
	})
	followers.Go(func() {
		agent := agentv1connect.NewAgentServiceClient(c.conn)
		changes := &agentv1.ChangesRequest{Profile: speaking.Profile, Topics: []string{hooks.ChangedLanguages}}
		stop(signals(ctx, Opens[agentv1.ChangesRequest, agentv1.Change](agent.Changes), changes, func(change *agentv1.Change) {
			if change.GetSequence() == 0 && speaking.Carry != nil {
				// The stream opened, on the server the client reaches now, which holds the program's catalogs once they are carried.
				carried, err := c.Carry(ctx, *speaking.Carry)
				if speaking.Carried != nil && ctx.Err() == nil {
					speaking.Carried(carried, err)
				}
			}
			poke()
		}, c.tracking(speaking.Profile, opts)).Wait())
	})
	ended := func() error {
		stop(nil)
		followers.Wait()
		return context.Cause(ctx)
	}
	var shownPick *languagesv1.Language
	var shownCatalog *languagesv1.CatalogResponse
	var shownBy string
	pause := first
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return ended()
		case <-again:
		case <-retry:
		}
		retry = nil
		picked, err := c.pickLanguage(ctx, speaking.Profile, speaking.Own)
		var answer *languagesv1.CatalogResponse
		if err == nil {
			answer, err = c.catalog(ctx, speaking.Profile, picked.ID)
		}
		switch {
		case ctx.Err() != nil:
			return ended()
		case stopsFollowing(err):
			stop(err)
			return ended()
		case err != nil:
			retry = time.After(pause)
			pause = min(2*pause, most)
			continue
		}
		pause = first
		if shownCatalog != nil && shownBy == picked.By && proto.Equal(shownPick, picked.Language) && proto.Equal(shownCatalog, answer) {
			continue
		}
		shownPick, shownCatalog, shownBy = picked.Language, answer, picked.By
		if speaking.Spoken != nil {
			speaking.Spoken(picked, WordsOf(answer, speaking.Below...))
		}
	}
}

// stopsFollowing reports whether err ends a follow for good: the client closed, or the server has no such service.
func stopsFollowing(err error) bool {
	return errors.Is(err, ErrClosed) || connect.CodeOf(err) == connect.CodeUnimplemented
}
