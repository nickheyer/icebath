package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/pet"
)

// Folder is the pets' folder below the settings folder, with Mine for the user's own pets, Downloaded for the downloaded pets, Record for
// where each downloaded pet came from, and Hatching for the running hatches.
const (
	Folder     = "pets"
	Mine       = "mine"
	Downloaded = "downloaded"
	Record     = "downloaded.json"
	Hatching   = "hatching"
)

// userAgent is the user agent that identifies icebath to petdex. indexTime and fetchTime are the time limits for downloading the index and a
// pet, and indexMost, sheetMost and recordMost the size limits for each kind of download. The petdex index is near 2 MB, for over five
// thousand pets.
const (
	userAgent  = "icebath-agent-petdex"
	indexTime  = 30 * time.Second
	fetchTime  = 60 * time.Second
	indexMost  = 8 << 20
	sheetMost  = 32 << 20
	recordMost = 1 << 20
	// indexKept is how long the index read last is used again.
	indexKept = 5 * time.Minute
)

// ErrNoPet is the refusal for a pet name that no installed pet has.
var ErrNoPet = errors.New("No pet with that name is installed.")

// Installed is one installed pet and its source. Downloaded is set for a pet from an index or an address, which a backup leaves out and a
// restore downloads again. The user's own pets, hatched or added from their files, are not marked downloaded. From is the address it was downloaded
// from: its sheet, zip or pet.json. Entry and Index are its name in its index and the index's address.
type Installed struct {
	pet.Pet
	Downloaded         bool
	From, Entry, Index string
}

// Source is a downloaded pet's source in the downloads record. Title is the title the user gave it since, which a new
// download restores, and is empty while it keeps its original title.
type Source struct {
	From  string    `json:"from"`
	Entry string    `json:"entry,omitempty"`
	Index string    `json:"index,omitempty"`
	At    time.Time `json:"at"`
	Title string    `json:"title,omitempty"`
}

// Store has the pets that every profile shares, below the settings folder. index is the index as last read, with its address and the
// time it was read.
type Store struct {
	dir   string
	mu    sync.Mutex
	index struct {
		address string
		at      time.Time
		entries []pet.Entry
	}
}

func New(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.Dir(), Folder)}
}

// Dir returns the pets' folder.
func (s *Store) Dir() string { return s.dir }

func (s *Store) mine() pet.Folder       { return pet.Folder(filepath.Join(s.dir, Mine)) }
func (s *Store) downloaded() pet.Folder { return pet.Folder(filepath.Join(s.dir, Downloaded)) }

// Hatching returns the running hatches' folder.
func (s *Store) Hatching() string { return filepath.Join(s.dir, Hatching) }

// List returns every installed pet by name, the user's own first when a name is on both shelves, and the pet folders without a usable pet.
func (s *Store) List() ([]Installed, []pet.Broken, error) {
	mine, brokenMine, err := s.mine().List()
	if err != nil {
		return nil, nil, err
	}
	fetched, brokenFetched, err := s.downloaded().List()
	if err != nil {
		return nil, nil, err
	}
	sources := s.sources()
	var out []Installed
	for _, p := range mine {
		out = append(out, Installed{Pet: p})
	}
	for _, p := range fetched {
		if slices.ContainsFunc(out, func(i Installed) bool { return i.Name == p.Name }) {
			continue
		}
		source := sources[p.Name]
		out = append(out, Installed{Pet: p, Downloaded: true, From: source.From, Entry: source.Entry, Index: source.Index})
	}
	slices.SortFunc(out, func(a, b Installed) int { return cmp.Compare(a.Name, b.Name) })
	return out, append(brokenMine, brokenFetched...), nil
}

// Find returns the installed pet with the name, and ErrNoPet when no such pet is installed.
func (s *Store) Find(name string) (Installed, error) {
	if p, err := s.mine().Load(name); err == nil {
		return Installed{Pet: p}, nil
	} else if !errors.Is(err, pet.ErrNoPet) {
		return Installed{}, err
	}
	p, err := s.downloaded().Load(name)
	if errors.Is(err, pet.ErrNoPet) {
		return Installed{}, ErrNoPet
	}
	if err != nil {
		return Installed{}, err
	}
	source := s.sources()[name]
	return Installed{Pet: p, Downloaded: true, From: source.From, Entry: source.Entry, Index: source.Index}, nil
}

// Chosen returns the pet that the settings show: the chosen pet when it is installed, otherwise the first installed pet. It reports false
// when no pet is installed.
func (s *Store) Chosen(cfg *config.Config) (Installed, bool) {
	if name := strings.TrimSpace(cfg.GetString(petconfig.Chosen)); name != "" {
		if found, err := s.Find(name); err == nil {
			return found, true
		}
	}
	pets, _, err := s.List()
	if err != nil || len(pets) == 0 {
		return Installed{}, false
	}
	return pets[0], true
}

// Taken reports whether either shelf has a pet folder with the name, regardless of its contents.
func (s *Store) Taken(name string) bool {
	return fsx.Lexists(filepath.Join(string(s.mine()), name)) || fsx.Lexists(filepath.Join(string(s.downloaded()), name))
}

// Sheet returns the named pet's sheet, and the pet.
func (s *Store) Sheet(name string) ([]byte, Installed, error) {
	found, err := s.Find(name)
	if err != nil {
		return nil, Installed{}, err
	}
	data, err := os.ReadFile(found.Sheet)
	return data, found, err
}

// Revision returns a mark that changes whenever the pet's sheet changes, using fsx.Version: the sheet's write time, its size and what
// tells a replaced sheet apart. A sheet changed too recently for its version to show a later write in place (fsx.Settled) gets a separate
// mark until it settles, so a window reads it again then.
func Revision(p pet.Pet) string {
	version, settled := fsx.Settled(p.Sheet)
	if !settled {
		return version + ":changing"
	}
	return version
}

// Remove removes the named pet and its downloads record entry. It reports false when no such pet was installed.
func (s *Store) Remove(name string) (bool, error) {
	mine, err := s.mine().Remove(name)
	if err != nil {
		return false, err
	}
	fetched, err := s.downloaded().Remove(name)
	if err != nil {
		return false, err
	}
	if fetched {
		if err := s.forget(name); err != nil {
			return true, err
		}
	}
	return mine || fetched, nil
}

// Rename gives the named pet the title, and the name made from the title when no other pet has that name, like alpha's rename. It returns
// the pet's name after the rename, the old one when the pet kept it.
func (s *Store) Rename(name, title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", errors.New("Give the pet's new title to rename it.")
	}
	found, err := s.Find(name)
	if err != nil {
		return "", err
	}
	shelf := s.mine()
	if found.Downloaded {
		shelf = s.downloaded()
	}
	if err := shelf.Retitle(name, title); err != nil {
		return "", err
	}
	want := pet.Slug(title)
	if want == name || s.Taken(want) {
		want = name
	} else if err := shelf.Move(name, shelf, want); err != nil {
		return "", err
	}
	// A downloaded pet keeps its new name and title in the record too, so a new download after a restore keeps them
	if found.Downloaded {
		s.mu.Lock()
		defer s.mu.Unlock()
		sources := s.sources()
		if source, ok := sources[name]; ok {
			delete(sources, name)
			source.Title = title
			sources[want] = source
			if err := s.keepSources(sources); err != nil {
				return want, err
			}
		}
	}
	return want, nil
}

// Export returns the named pet's folder as a zip.
func (s *Store) Export(name string) ([]byte, error) {
	found, err := s.Find(name)
	if err != nil {
		return nil, err
	}
	if found.Downloaded {
		return s.downloaded().Export(name)
	}
	return s.mine().Export(name)
}

// Keep adds one of the user's own pets to the store, hatched or from a file they gave, under a free name, the title's when it is free.
func (s *Store) Keep(manifest pet.Manifest, sheet []byte, ext, title string) (Installed, error) {
	decoded, err := pet.Decode(sheet)
	if err != nil {
		return Installed{}, err
	}
	if decoded.CanLook() {
		manifest = manifest.With(pet.VersionField, 2)
	}
	title = cmp.Or(strings.TrimSpace(title), strings.TrimSpace(manifest.DisplayName()), "Pet")
	name := pet.Unique(pet.Slug(cmp.Or(manifest.ID(), title)), s.Taken)
	p, err := s.mine().Add(name, manifest.Named(name, title, "", ""), sheet, ext)
	if err != nil {
		return Installed{}, err
	}
	return Installed{Pet: p}, nil
}

// Take adds a pet from a file the user gave, by its bytes and its name: a zipped pet folder, or a sheet.
func (s *Store) Take(data []byte, file string) (Installed, error) {
	if pet.Zipped(data) {
		manifest, sheet, ext, err := pet.Unpack(data)
		if err != nil {
			return Installed{}, err
		}
		return s.Keep(manifest, sheet, ext, "")
	}
	title := pet.TitleOf(strings.ReplaceAll(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), "-", " "))
	return s.Keep(pet.NewManifest("", title, "", ""), data, filepath.Ext(file), title)
}

// Index returns the pet index at the settings' address, read again after indexKept or when fresh is set.
func (s *Store) Index(ctx context.Context, cfg *config.Config, fresh bool) ([]pet.Entry, error) {
	address := IndexOf(cfg)
	s.mu.Lock()
	if !fresh && s.index.address == address && time.Since(s.index.at) < indexKept {
		entries := s.index.entries
		s.mu.Unlock()
		return entries, nil
	}
	s.mu.Unlock()
	data, _, err := fetch(ctx, cfg, address, indexTime, indexMost)
	if err != nil {
		return nil, fmt.Errorf("The pet index could not be read. %w", err)
	}
	entries, err := pet.ParseIndex(data)
	if err != nil {
		return nil, fmt.Errorf("The pet index at %s can't be used: %w.", address, err)
	}
	s.mu.Lock()
	s.index.address, s.index.at, s.index.entries = address, time.Now(), entries
	s.mu.Unlock()
	return entries, nil
}

// IndexOf returns the settings' pet index address, and the petdex address when the setting is empty.
func IndexOf(cfg *config.Config) string {
	return cmp.Or(strings.TrimRight(strings.TrimSpace(cfg.GetString(petconfig.Index)), "/"), pet.Index)
}

// Install installs the index's pet with the name, matched regardless of case. A pet already installed is returned as it is unless force is
// set.
func (s *Store) Install(ctx context.Context, cfg *config.Config, name string, force bool) (Installed, error) {
	name = strings.TrimSpace(name)
	if !force {
		if found, err := s.Find(name); err == nil {
			return found, nil
		}
	}
	entries, err := s.Index(ctx, cfg, false)
	if err != nil {
		return Installed{}, err
	}
	at := slices.IndexFunc(entries, func(e pet.Entry) bool { return strings.EqualFold(e.Name, name) })
	if at < 0 {
		return Installed{}, fmt.Errorf("There is no pet %s in the index. /pet list shows its pets.", name)
	}
	return s.download(ctx, cfg, entries[at], IndexOf(cfg), entries[at].Name)
}

// download downloads an index pet under the name: its sheet and, when the index lists one, its pet.json, each only from the index's host.
func (s *Store) download(ctx context.Context, cfg *config.Config, entry pet.Entry, index, name string) (Installed, error) {
	if !pet.Hosted(entry.Sheet, index) {
		return Installed{}, fmt.Errorf("The index lists a sheet for %s on another site, so it was not downloaded.", entry.Name)
	}
	sheet, _, err := fetch(ctx, cfg, entry.Sheet, fetchTime, sheetMost)
	if err != nil {
		return Installed{}, fmt.Errorf("The sheet for %s could not be downloaded. %w", entry.Name, err)
	}
	if _, err := pet.Decode(sheet); err != nil {
		return Installed{}, fmt.Errorf("The index's sheet for %s can't be used: %w.", entry.Name, err)
	}
	manifest := pet.NewManifest(entry.Name, entry.Title, "", "")
	if entry.Manifest != "" && pet.Hosted(entry.Manifest, index) {
		if data, _, err := fetch(ctx, cfg, entry.Manifest, fetchTime, recordMost); err == nil {
			if read, err := pet.ReadManifest(data); err == nil {
				manifest = read.Named(entry.Name, cmp.Or(read.DisplayName(), entry.Title), "", "")
			}
		}
	}
	return s.put(name, manifest, sheet, pet.SheetExt(entry.Sheet), Source{From: entry.Sheet, Entry: entry.Name, Index: index, At: time.Now()})
}

// Fetch downloads a pet from an address the user gave: a zipped pet folder, a pet.json with its sheet beside it, or a sheet.
func (s *Store) Fetch(ctx context.Context, cfg *config.Config, address string) (Installed, error) {
	return s.fetched(ctx, cfg, address, "")
}

// fetched downloads a pet from the address under the name, or under the name from the pet or the address when the name is empty.
func (s *Store) fetched(ctx context.Context, cfg *config.Config, address, name string) (Installed, error) {
	address = strings.TrimSpace(address)
	data, kind, err := fetch(ctx, cfg, address, fetchTime, sheetMost)
	if err != nil {
		return Installed{}, fmt.Errorf("Nothing could be downloaded from %s. %w", address, err)
	}
	at, _ := url.Parse(address)
	base := strings.TrimSuffix(path.Base(at.Path), path.Ext(at.Path))
	source := Source{From: address, At: time.Now()}
	switch {
	case pet.Zipped(data):
		manifest, sheet, ext, err := pet.Unpack(data)
		if err != nil {
			return Installed{}, err
		}
		return s.put(cmp.Or(name, pet.Slug(cmp.Or(manifest.ID(), manifest.DisplayName(), base))), manifest, sheet, ext, source)
	case strings.Contains(kind, "json") || strings.EqualFold(path.Ext(at.Path), ".json"):
		manifest, err := pet.ReadManifest(data)
		if err != nil {
			return Installed{}, err
		}
		file := cmp.Or(strings.TrimSpace(manifest.Sheet()), "spritesheet.webp")
		next, err := at.Parse(file)
		if err != nil || !pet.Hosted(next.String(), address) {
			return Installed{}, fmt.Errorf("The pet.json at %s lists a sheet that is not beside it.", address)
		}
		sheet, _, err := fetch(ctx, cfg, next.String(), fetchTime, sheetMost)
		if err != nil {
			return Installed{}, fmt.Errorf("The pet's sheet at %s could not be downloaded. %w", address, err)
		}
		// The record keeps the pet.json, which a download again reads its sheet beside
		name = cmp.Or(name, pet.Slug(cmp.Or(manifest.ID(), manifest.DisplayName(), path.Base(path.Dir(at.Path)))))
		return s.put(name, manifest, sheet, pet.SheetExt(next.String()), source)
	}
	title := pet.TitleOf(strings.NewReplacer("-", " ", "_", " ").Replace(base))
	return s.put(cmp.Or(name, pet.Slug(base)), pet.NewManifest("", title, "", ""), data, pet.SheetExt(address), source)
}

// put adds a downloaded pet to the store under the name, replacing a downloaded pet with that name, and records its source.
func (s *Store) put(name string, manifest pet.Manifest, sheet []byte, ext string, source Source) (Installed, error) {
	if _, err := pet.Decode(sheet); err != nil {
		return Installed{}, err
	}
	if !pet.Valid(name) {
		name = pet.Slug(name)
	}
	if fsx.Lexists(filepath.Join(string(s.mine()), name)) {
		name = pet.Unique(name, s.Taken)
	}
	p, err := s.downloaded().Add(name, manifest.Named(name, "", "", ""), sheet, ext)
	if err != nil {
		return Installed{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sources := s.sources()
	sources[name] = source
	if err := s.keepSources(sources); err != nil {
		return Installed{}, err
	}
	return Installed{Pet: p, Downloaded: true, From: source.From, Entry: source.Entry, Index: source.Index}, nil
}

// Source returns a downloaded pet's source, and reports whether the pet was downloaded.
func (s *Store) Source(name string) (Source, bool) {
	source, ok := s.sources()[name]
	return source, ok
}

// Missing returns the downloaded pets in the record with a missing folder, by name, such as after a restore, which leaves them out.
func (s *Store) Missing() map[string]Source {
	missing := map[string]Source{}
	for name, source := range s.sources() {
		if !fsx.IsDir(filepath.Join(string(s.downloaded()), name)) {
			missing[name] = source
		}
	}
	return missing
}

// Refetch downloads a pet in the downloads record again under its recorded name, a renamed pet included: from its index when it came
// from one, otherwise from its address. When one of the user's own pets took the name in the meantime, the pet comes back under another
// name, which replaces the old one in the record, so the record never lists a missing folder.
func (s *Store) Refetch(ctx context.Context, cfg *config.Config, name string) (Installed, error) {
	source, ok := s.sources()[name]
	if !ok {
		return Installed{}, ErrNoPet
	}
	var installed Installed
	var err error
	if source.Entry != "" {
		entries, read := s.Index(ctx, cfg, false)
		if read != nil {
			return Installed{}, read
		}
		at := slices.IndexFunc(entries, func(e pet.Entry) bool { return e.Name == source.Entry })
		if at < 0 {
			return Installed{}, fmt.Errorf("%s is no longer in the pet index.", source.Entry)
		}
		installed, err = s.download(ctx, cfg, entries[at], cmp.Or(source.Index, IndexOf(cfg)), name)
	} else {
		installed, err = s.fetched(ctx, cfg, source.From, name)
	}
	if err != nil {
		return installed, err
	}
	if installed.Name != name {
		if err := s.forget(name); err != nil {
			return installed, err
		}
	}
	if source.Title == "" {
		return installed, nil
	}
	// The download brought the original title, so the user's title is put back
	if err := s.downloaded().Retitle(installed.Name, source.Title); err != nil {
		return installed, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sources := s.sources()
	kept := sources[installed.Name]
	kept.Title = source.Title
	sources[installed.Name] = kept
	installed.Title = source.Title
	return installed, s.keepSources(sources)
}

// sources returns each downloaded pet's source, by name. It returns an empty map when the record is missing or invalid.
func (s *Store) sources() map[string]Source {
	record := struct {
		Pets map[string]Source `json:"pets"`
	}{}
	data, err := os.ReadFile(filepath.Join(s.dir, Record))
	if err == nil && len(data) <= recordMost {
		json.Unmarshal(data, &record)
	}
	if record.Pets == nil {
		record.Pets = map[string]Source{}
	}
	return record.Pets
}

// keepSources writes the full downloads record.
func (s *Store) keepSources(sources map[string]Source) error {
	data, err := json.MarshalIndent(map[string]any{"pets": sources}, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(s.dir, Record), append(data, '\n'), 0o644)
}

// forget removes a pet from the downloads record.
func (s *Store) forget(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sources := s.sources()
	if _, ok := sources[name]; !ok {
		return nil
	}
	delete(sources, name)
	return s.keepSources(sources)
}

// fetch reads the address through the profile's checked web client: an http or https address on a public host, every redirect checked the
// same way, up to limit bytes within the timeout. It returns the body and its content type.
func fetch(ctx context.Context, cfg *config.Config, address string, timeout time.Duration, limit int64) ([]byte, string, error) {
	if !web.SafeURL(cfg, address) {
		return nil, "", fmt.Errorf("%s is not a public web address, so icebath does not download it.", address)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%s is not a valid address.", address)
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := web.Client(cfg, timeout, true).Do(request)
	if err != nil {
		return nil, "", fmt.Errorf("The request failed: %v.", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, "", fmt.Errorf("The site answered %s.", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, "", fmt.Errorf("The download was cut off: %v.", err)
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("The download is over the %d MB limit.", limit>>20)
	}
	return data, response.Header.Get("Content-Type"), nil
}

// Readable returns why the pets' folder can't be read, and nil when it can.
func (s *Store) Readable() error {
	if _, err := os.ReadDir(s.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
