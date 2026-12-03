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

// Folders and files of the pets below the settings folder: the person's own pets, the downloaded ones, where each downloaded one came
// from, and the hatches under way
const (
	Folder     = "pets"
	Mine       = "mine"
	Downloaded = "downloaded"
	Record     = "downloaded.json"
	Hatching   = "hatching"
)

// How a download of the pets reads: the user agent petdex knows icebath by, the longest a download takes and the most bytes of each kind;
// the index of petdex is near 2 MB, for over five thousand pets
const (
	userAgent  = "icebath-agent-petdex"
	indexTime  = 30 * time.Second
	fetchTime  = 60 * time.Second
	indexMost  = 8 << 20
	sheetMost  = 32 << 20
	recordMost = 1 << 20
	// The index read last is used again for this long
	indexKept = 5 * time.Minute
)

// No pet of the name is installed
var ErrNoPet = errors.New("No pet of that name is installed.")

// One installed pet, where it came from and whether it can be had again
type Installed struct {
	pet.Pet
	// Downloaded from an index or an address, so a backup leaves it out and it is fetched again; false for the person's own, hatched or
	// taken from a file they gave
	Downloaded bool
	// Address it was downloaded from, its sheet, zip or pet.json, and for a pet of an index its name there and the address of the index
	From, Entry, Index string
}

// Where a downloaded pet came from, as the record of downloads keeps it
type Source struct {
	From  string    `json:"from"`
	Entry string    `json:"entry,omitempty"`
	Index string    `json:"index,omitempty"`
	At    time.Time `json:"at"`
	// Title the person gave it since it came, which a download again puts back; empty for the one it came with
	Title string `json:"title,omitempty"`
}

// The pets every profile shares, kept below the settings folder
type Store struct {
	dir string
	mu  sync.Mutex
	// The index as last read, from the address it was read from and when
	index struct {
		address string
		at      time.Time
		entries []pet.Entry
	}
}

func New(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.Dir(), Folder)}
}

// Folder the pets are kept in
func (s *Store) Dir() string { return s.dir }

func (s *Store) mine() pet.Folder       { return pet.Folder(filepath.Join(s.dir, Mine)) }
func (s *Store) downloaded() pet.Folder { return pet.Folder(filepath.Join(s.dir, Downloaded)) }

// Folder of the hatches under way
func (s *Store) Hatching() string { return filepath.Join(s.dir, Hatching) }

// Every installed pet by name, the person's own first where a name is in both, and the pet folders that hold no pet that can be used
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

// The installed pet of the name, ErrNoPet when none is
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

// The pet the settings show: the one they choose when it is installed, else the first installed; false for none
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

// Whether a pet folder of the name is in either shelf, whatever it holds
func (s *Store) Taken(name string) bool {
	return fsx.Lexists(filepath.Join(string(s.mine()), name)) || fsx.Lexists(filepath.Join(string(s.downloaded()), name))
}

// The sheet of the pet of the name, and the pet
func (s *Store) Sheet(name string) ([]byte, Installed, error) {
	found, err := s.Find(name)
	if err != nil {
		return nil, Installed{}, err
	}
	data, err := os.ReadFile(found.Sheet)
	return data, found, err
}

// Mark that changes whenever the sheet of the pet changes, as fsx.Version stamps it: when it was written, its size and what tells a sheet
// put in its place apart. A sheet that changed too lately for its version to tell a later write in place (fsx.Settled) is marked apart
// until it settles, so what was read of it meanwhile is read again then
func Revision(p pet.Pet) string {
	version, settled := fsx.Settled(p.Sheet)
	if !settled {
		return version + ":changing"
	}
	return version
}

// Removes the pet of the name and what the record keeps of it, false when none was installed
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

// Gives the pet of the name the title, and the name the title makes when no other pet has it, as alpha's rename does: the new name, the
// same as before when it kept its own
func (s *Store) Rename(name, title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", errors.New("A pet needs a title.")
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
	// A downloaded pet keeps its new name and title in the record too, so a download again after a restore brings it back as it is now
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

// The pet of the name as a zip of its folder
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

// Puts a pet that is the person's own into the store under a name no pet has, the title's when it is free: a hatched one, or one of a
// file they gave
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

// Takes a pet from a file the person gave, by its bytes and its name: a zip of a pet's folder, or a sheet of frames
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

// The index of pets at the address the settings name, read again past five minutes or when fresh is asked for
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
		return nil, fmt.Errorf("The index of pets could not be read. %w", err)
	}
	entries, err := pet.ParseIndex(data)
	if err != nil {
		return nil, fmt.Errorf("The index of pets at %s can't be used: %w.", address, err)
	}
	s.mu.Lock()
	s.index.address, s.index.at, s.index.entries = address, time.Now(), entries
	s.mu.Unlock()
	return entries, nil
}

// Address of the index the settings name, petdex's when they name none
func IndexOf(cfg *config.Config) string {
	return cmp.Or(strings.TrimRight(strings.TrimSpace(cfg.GetString(petconfig.Index)), "/"), pet.Index)
}

// The pet of the index of the name, found without regard to case, installed unless it is already and force is not asked for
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
		return Installed{}, fmt.Errorf("No pet named %s is in the index of pets.", name)
	}
	return s.download(ctx, cfg, entries[at], IndexOf(cfg), entries[at].Name)
}

// Downloads a pet of the index under the name: its sheet and, when the index names one, its pet.json, each from the host of the index alone
func (s *Store) download(ctx context.Context, cfg *config.Config, entry pet.Entry, index, name string) (Installed, error) {
	if !pet.Hosted(entry.Sheet, index) {
		return Installed{}, fmt.Errorf("The index names a sheet for %s on another site than its own, so it was not fetched.", entry.Name)
	}
	sheet, _, err := fetch(ctx, cfg, entry.Sheet, fetchTime, sheetMost)
	if err != nil {
		return Installed{}, fmt.Errorf("The sheet of %s could not be downloaded. %w", entry.Name, err)
	}
	if _, err := pet.Decode(sheet); err != nil {
		return Installed{}, fmt.Errorf("The sheet of %s that the index names can't be used: %w.", entry.Name, err)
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

// Downloads a pet from an address a person gave: a zip of a pet's folder, a pet.json whose sheet sits beside it, or a sheet of frames
func (s *Store) Fetch(ctx context.Context, cfg *config.Config, address string) (Installed, error) {
	return s.fetched(ctx, cfg, address, "")
}

// Downloads a pet from the address under the name, or under the name the pet or the address gives when it is empty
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
			return Installed{}, fmt.Errorf("The pet.json at %s names a sheet that is not beside it.", address)
		}
		sheet, _, err := fetch(ctx, cfg, next.String(), fetchTime, sheetMost)
		if err != nil {
			return Installed{}, fmt.Errorf("The sheet of the pet at %s could not be downloaded. %w", address, err)
		}
		// The record keeps the pet.json, which a download again reads its sheet beside
		name = cmp.Or(name, pet.Slug(cmp.Or(manifest.ID(), manifest.DisplayName(), path.Base(path.Dir(at.Path)))))
		return s.put(name, manifest, sheet, pet.SheetExt(next.String()), source)
	}
	title := pet.TitleOf(strings.NewReplacer("-", " ", "_", " ").Replace(base))
	return s.put(cmp.Or(name, pet.Slug(base)), pet.NewManifest("", title, "", ""), data, pet.SheetExt(address), source)
}

// Puts a downloaded pet into the store under the name, in place of a downloaded one of that name, and records where it came from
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

// Where a downloaded pet came from, false for a pet no download put there
func (s *Store) Source(name string) (Source, bool) {
	source, ok := s.sources()[name]
	return source, ok
}

// Downloaded pets the record names whose folder is gone, such as after a restore, which a backup leaves out, by name
func (s *Store) Missing() map[string]Source {
	missing := map[string]Source{}
	for name, source := range s.sources() {
		if !fsx.IsDir(filepath.Join(string(s.downloaded()), name)) {
			missing[name] = source
		}
	}
	return missing
}

// Downloads again a pet the record names, under that name, a pet renamed since it came among them: from its index when it came from one,
// else from the address it came from. Where a pet of the person's own took the name meanwhile it comes back under another, which the
// record keeps in its place, so the record names no folder that is not there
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
			return Installed{}, fmt.Errorf("%s is no longer in the index of pets.", source.Entry)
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
	// The title the person gave it, which the download brought as the one it came with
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

// The record of where each downloaded pet came from, by name; empty when there is none or it does not read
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

// Writes the record of where each downloaded pet came from, whole
func (s *Store) keepSources(sources map[string]Source) error {
	data, err := json.MarshalIndent(map[string]any{"pets": sources}, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(s.dir, Record), append(data, '\n'), 0o644)
}

// Drops a pet from the record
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

// Reads the address through the checked client of the profile's settings: an address that is http or https of a public host, every
// redirect checked the same way, at most limit bytes, within the time; the body and the type the server gave it
func fetch(ctx context.Context, cfg *config.Config, address string, timeout time.Duration, limit int64) ([]byte, string, error) {
	if !web.SafeURL(cfg, address) {
		return nil, "", fmt.Errorf("%s is no public web address, so icebath does not fetch it.", address)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%s is no address that can be fetched.", address)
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
		return nil, "", fmt.Errorf("The answer broke off: %v.", err)
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("The answer is larger than %d MB, more than icebath reads for it.", limit>>20)
	}
	return data, response.Header.Get("Content-Type"), nil
}

// Whether the folder of the pets can be read, so a check says why when it can't
func (s *Store) Readable() error {
	if _, err := os.ReadDir(s.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
