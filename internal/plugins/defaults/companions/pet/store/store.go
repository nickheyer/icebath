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

// Subdirectory and manifest names under the pets storage directory.
const (
	Folder     = "pets"
	Mine       = "mine"
	Downloaded = "downloaded"
	Record     = "downloaded.json"
	Hatching   = "hatching"
)

// HTTP client settings and size/timeout limits for petdex index (~2 MB for 5,000+ pets) and asset downloads.
const (
	userAgent  = "icebath-agent-petdex"
	indexTime  = 30 * time.Second
	fetchTime  = 60 * time.Second
	indexMost  = 8 << 20
	sheetMost  = 32 << 20
	recordMost = 1 << 20
	// indexKept is the TTL for the cached pet index.
	indexKept = 5 * time.Minute
)

// ErrNoPet is returned when no installed pet matches the requested name.
var ErrNoPet = errors.New("No pet is installed with that name.")

// Installed represents an installed pet and its origin metadata. Downloaded pets are omitted from backups and re-fetched on restore.
type Installed struct {
	pet.Pet
	Downloaded         bool
	From, Entry, Index string
}

// Source records download origin metadata for a fetched pet, including any user-assigned Title override.
type Source struct {
	From  string    `json:"from"`
	Entry string    `json:"entry,omitempty"`
	Index string    `json:"index,omitempty"`
	At    time.Time `json:"at"`
	Title string    `json:"title,omitempty"`
}

// Store manages shared pet directories and the cached remote index.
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

// Dir returns the root pets directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) mine() pet.Folder       { return pet.Folder(filepath.Join(s.dir, Mine)) }
func (s *Store) downloaded() pet.Folder { return pet.Folder(filepath.Join(s.dir, Downloaded)) }

// Hatching returns the directory for in-progress hatches.
func (s *Store) Hatching() string { return filepath.Join(s.dir, Hatching) }

// List returns all installed pets sorted by name (local pets take precedence over downloaded pets) and any invalid pet directories.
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

// Find returns the installed pet matching name, or ErrNoPet if not found.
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

// Chosen returns the profile's selected pet or the first installed pet, returning false if none are installed.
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

// Taken reports whether a directory for name exists in either local or downloaded pets.
func (s *Store) Taken(name string) bool {
	return fsx.Lexists(filepath.Join(string(s.mine()), name)) || fsx.Lexists(filepath.Join(string(s.downloaded()), name))
}

// Sheet loads the spritesheet bytes and metadata for the named pet.
func (s *Store) Sheet(name string) ([]byte, Installed, error) {
	found, err := s.Find(name)
	if err != nil {
		return nil, Installed{}, err
	}
	data, err := os.ReadFile(found.Sheet)
	return data, found, err
}

// Revision returns a cache token for the pet's spritesheet, appending ":changing" while file writes are still settling.
func Revision(p pet.Pet) string {
	version, settled := fsx.Settled(p.Sheet)
	if !settled {
		return version + ":changing"
	}
	return version
}

// Remove deletes the named pet and any download record, returning false if it was not installed.
func (s *Store) Remove(name string) (bool, error) {
	mine, err := s.mine().Remove(name)
	if err != nil {
		return false, err
	}
	fetched, err := s.downloaded().Remove(name)
	if err != nil {
		return false, err
	}
	s.dropThumbs(name)
	if fetched {
		if err := s.forget(name); err != nil {
			return true, err
		}
	}
	return mine || fetched, nil
}

// Rename updates the pet's title and renames its directory to the title slug if available, returning the resulting name.
func (s *Store) Rename(name, title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", errors.New("Specify a new title to rename the pet.")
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
	} else {
		s.dropThumbs(name)
	}
	// Preserve the custom name and title in the download record for re-fetches.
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

// Export packages the named pet directory into a zip archive.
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

// Keep saves a local pet (hatched or imported) under a unique slug derived from its ID or title.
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

// Take imports a pet from uploaded zip archive or spritesheet bytes.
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

// Index returns the remote pet index, refreshing from the configured URL when expired or when fresh is true.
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
		return nil, fmt.Errorf("Failed to fetch pet index: %w", err)
	}
	entries, err := pet.ParseIndex(data)
	if err != nil {
		return nil, fmt.Errorf("Invalid pet index at %s: %w.", address, err)
	}
	s.mu.Lock()
	s.index.address, s.index.at, s.index.entries = address, time.Now(), entries
	s.mu.Unlock()
	return entries, nil
}

// IndexOf returns the configured pet index URL or the default petdex URL.
func IndexOf(cfg *config.Config) string {
	return cmp.Or(strings.TrimRight(strings.TrimSpace(cfg.GetString(petconfig.Index)), "/"), pet.Index)
}

// Install fetches and installs the named pet from the index (case-insensitive), returning existing installs unless force is true.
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
		return Installed{}, fmt.Errorf("Pet %s not found in the index. Run /pet list to see available pets.", name)
	}
	return s.download(ctx, cfg, entries[at], IndexOf(cfg), entries[at].Name)
}

// download fetches a pet's spritesheet and optional manifest from the index host.
func (s *Store) download(ctx context.Context, cfg *config.Config, entry pet.Entry, index, name string) (Installed, error) {
	if !pet.Hosted(entry.Sheet, index) {
		return Installed{}, fmt.Errorf("Refused to download %s because its spritesheet is hosted outside the index domain.", entry.Name)
	}
	sheet, _, err := fetch(ctx, cfg, entry.Sheet, fetchTime, sheetMost)
	if err != nil {
		return Installed{}, fmt.Errorf("Failed to download spritesheet for %s: %w", entry.Name, err)
	}
	if _, err := pet.Decode(sheet); err != nil {
		return Installed{}, fmt.Errorf("Invalid spritesheet for %s: %w.", entry.Name, err)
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

// Fetch downloads and installs a pet from a zip archive, pet.json manifest, or spritesheet URL.
func (s *Store) Fetch(ctx context.Context, cfg *config.Config, address string) (Installed, error) {
	return s.fetched(ctx, cfg, address, "")
}

// fetched downloads a pet from url under name, deriving a name from the manifest or URL if name is empty.
func (s *Store) fetched(ctx context.Context, cfg *config.Config, address, name string) (Installed, error) {
	address = strings.TrimSpace(address)
	data, kind, err := fetch(ctx, cfg, address, fetchTime, sheetMost)
	if err != nil {
		return Installed{}, fmt.Errorf("Failed to download from %s: %w", address, err)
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
			return Installed{}, fmt.Errorf("The pet.json at %s references a spritesheet on a different host.", address)
		}
		sheet, _, err := fetch(ctx, cfg, next.String(), fetchTime, sheetMost)
		if err != nil {
			return Installed{}, fmt.Errorf("Failed to download spritesheet referenced by %s: %w", address, err)
		}
		// Record the pet.json URL so re-fetches resolve the relative spritesheet.
		name = cmp.Or(name, pet.Slug(cmp.Or(manifest.ID(), manifest.DisplayName(), path.Base(path.Dir(at.Path)))))
		return s.put(name, manifest, sheet, pet.SheetExt(next.String()), source)
	}
	title := pet.TitleOf(strings.NewReplacer("-", " ", "_", " ").Replace(base))
	return s.put(cmp.Or(name, pet.Slug(base)), pet.NewManifest("", title, "", ""), data, pet.SheetExt(address), source)
}

// put validates and saves a downloaded pet, recording its source metadata.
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

// Source returns download metadata for a pet, or false if it was not downloaded.
func (s *Store) Source(name string) (Source, bool) {
	source, ok := s.sources()[name]
	return source, ok
}

// Missing returns recorded downloaded pets that are absent on disk.
func (s *Store) Missing() map[string]Source {
	missing := map[string]Source{}
	for name, source := range s.sources() {
		if !fsx.IsDir(filepath.Join(string(s.downloaded()), name)) {
			missing[name] = source
		}
	}
	return missing
}

// Refetch re-downloads a previously fetched pet, preserving custom titles and resolving name collisions with local pets.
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
			return Installed{}, fmt.Errorf("%s is no longer listed in the pet index.", source.Entry)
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
	// Reapply the user's custom title after re-downloading the upstream manifest.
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

// sources loads the download metadata map, returning an empty map if missing or invalid.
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

// keepSources persists the download metadata map.
func (s *Store) keepSources(sources map[string]Source) error {
	data, err := json.MarshalIndent(map[string]any{"pets": sources}, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(s.dir, Record), append(data, '\n'), 0o644)
}

// forget deletes a pet entry from the download metadata map.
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

// fetch downloads an HTTP/HTTPS resource via the SSRF-checked web client within timeout and size limits.
func fetch(ctx context.Context, cfg *config.Config, address string, timeout time.Duration, limit int64) ([]byte, string, error) {
	if !web.SafeURL(cfg, address) {
		return nil, "", fmt.Errorf("Refused to download %s: only public web URLs are allowed.", address)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%s is not a valid URL.", address)
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := web.Client(cfg, timeout, true).Do(request)
	if err != nil {
		return nil, "", fmt.Errorf("Request failed: %v.", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, "", fmt.Errorf("Server returned %s.", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, "", fmt.Errorf("Download interrupted: %v.", err)
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("Download exceeds the %d MB limit.", limit>>20)
	}
	return data, response.Header.Get("Content-Type"), nil
}

// Readable verifies that the pets directory can be read if it exists.
func (s *Store) Readable() error {
	if _, err := os.ReadDir(s.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
