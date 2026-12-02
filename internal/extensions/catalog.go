package extensions

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tiers of the catalog, official first, and those whose entries may be installed into every profile
var (
	Tiers        = []string{"official", "verified", "community"}
	defaultTiers = []string{"official", "verified"}
)

// Shelves an entry of the catalog is listed on, general for one that names none
var Shelves = []string{"memory", "platform", "web", "tools", "voice", "automation", "models", "general"}

// Systems an entry of the catalog may name, as Go names them: those icebath is built for
var catalogSystems = []string{"linux", "darwin", "windows"}

// Catalog of extensions as icebath ships it, the very file icebath.app publishes at the default address, which stands in for that address
// while it can't be read and no copy of it is kept
//
//go:embed extension-catalog.json
var shippedCatalog []byte

// The shipped catalog decoded once, as it never changes while icebath runs; its readers only read it
var shippedDocument = sync.OnceValue(func() document {
	var doc document
	if err := json.Unmarshal(shippedCatalog, &doc); err != nil {
		panic("extensions: the shipped extension catalog is not a catalog: " + err.Error())
	}
	return doc
})

// How long a read of the catalog document is kept before it is read again, the longest a read may take, and the most bytes it reads
const (
	catalogAge     = 24 * time.Hour
	catalogTimeout = 15 * time.Second
	catalogMax     = 8 << 20
)

var (
	catalogName = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	commitSha   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Extension offered for install
type Entry struct {
	Name        string
	Title       string
	Description string
	// Shelf it is listed on: memory, platform, web, tools, voice, automation, models or general
	Category string
	// official, verified or community
	Tier    string
	Version string
	// Repository its files come from, at a commit and a folder of it
	Repo, Commit, Subdir string
	// Page that documents it
	Docs string
	// Systems it runs on, as Go names them, every one when empty
	Platforms []string
	// Installed into every profile once, for an official or verified entry
	Default bool
	// What it says it adds and the variables it needs
	Tools, Hooks, Needs []string
	// Problems known of it, said before it is installed
	Issues []string
	// Version of icebath it needs at least, empty for any
	Icebath string
	Tags    []string
	License string
}

// Extension pulled from the catalog, which installing refuses
type Removed struct {
	Name   string `json:"name"`
	Repo   string `json:"repo,omitempty"`
	Reason string `json:"reason"`
	Date   string `json:"date,omitempty"`
}

// The catalog document as its address serves it
type document struct {
	Entries []documentEntry `json:"entries"`
	Removed []Removed       `json:"removed"`
}

type documentEntry struct {
	Name        string   `json:"name"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Tier        string   `json:"tier"`
	Version     string   `json:"version"`
	Repo        string   `json:"repo"`
	Commit      string   `json:"commit"`
	Subdir      string   `json:"subdir"`
	Docs        string   `json:"docs"`
	Platforms   []string `json:"platforms"`
	Default     bool     `json:"default"`
	Icebath     string   `json:"icebath"`
	Issues      []string `json:"issues"`
	Needs       []string `json:"needs"`
	Tags        []string `json:"tags"`
	License     string   `json:"license"`
	Adds        struct {
		Tools []string `json:"tools"`
		Hooks []string `json:"hooks"`
	} `json:"adds"`
}

// Entry of the document, false for one that does not hold together: a name, an https repository and the full commit it is pinned to
func (d documentEntry) entry() (Entry, bool) {
	subdir := strings.Trim(d.Subdir, "/")
	if !catalogName.MatchString(d.Name) || !strings.HasPrefix(d.Repo, "https://") || !commitSha.MatchString(d.Commit) ||
		subdir != "" && !filepath.IsLocal(filepath.FromSlash(subdir)) {
		return Entry{}, false
	}
	return Entry{Name: d.Name, Title: d.Title, Description: strs.Line(d.Description), Category: cmp.Or(d.Category, "general"),
		Tier: cmp.Or(d.Tier, "community"), Version: d.Version, Repo: d.Repo, Commit: d.Commit, Subdir: subdir, Docs: d.Docs,
		Platforms: d.Platforms, Default: d.Default, Tools: d.Adds.Tools, Hooks: d.Adds.Hooks, Needs: d.Needs, Issues: d.Issues,
		Icebath: d.Icebath, Tags: d.Tags, License: d.License}, true
}

// Whether the entry runs on this system and this icebath
func (e Entry) Runs() bool { return e.Problem() == "" }

// Why the entry can't be installed here, empty when it can
func (e Entry) Problem() string {
	switch {
	case len(e.Platforms) > 0 && !slices.Contains(e.Platforms, runtime.GOOS):
		return "It runs on " + strings.Join(e.Platforms, ", ") + " only."
	case Older(e.Icebath):
		return "It needs icebath " + e.Icebath + " or newer."
	}
	return ""
}

// What the catalog the profile reads offers it, by tier and name, with the extensions the document pulled. A document that can't be read
// leaves its entries out, the error saying why
func (h *Extensions) Offered(ctx context.Context, cfg *config.Config, fresh bool) ([]Entry, []Removed, error) {
	doc, err := h.document(ctx, cfg, fresh)
	var entries []Entry
	named := map[string]bool{}
	for _, d := range doc.Entries {
		entry, ok := d.entry()
		if ok && !named[entry.Name] {
			named[entry.Name] = true
			entries = append(entries, entry)
		}
	}
	slices.SortStableFunc(entries, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(tier(a.Tier), tier(b.Tier)), strings.Compare(a.Name, b.Name))
	})
	return entries, doc.Removed, err
}

func tier(name string) int {
	if at := slices.Index(Tiers, name); at >= 0 {
		return at
	}
	return len(Tiers)
}

// Sentences saying an extension of the title was pulled from the catalog, on the day the document gives, and why
func (r Removed) told(title string) string {
	when := ""
	if r.Date != "" {
		when = " on " + r.Date
	}
	return strings.TrimSpace(title + " was pulled from the catalog" + when + ". " + strs.Sentence(r.Reason))
}

// Pulled entry whose name or repository is the one given, false when none is
func pulled(removed []Removed, name, repo string) (Removed, bool) {
	repo = strings.TrimSuffix(strings.ToLower(repo), ".git")
	for _, r := range removed {
		if r.Name == name || r.Repo != "" && strings.TrimSuffix(strings.ToLower(r.Repo), ".git") == repo {
			return r, true
		}
	}
	return Removed{}, false
}

// Text of the setting under the key as the settings write it, every ${NAME} kept, the spaces around it trimmed: what a message of the
// extensions says of a value of the settings, never the value of a variable it names
func settingText(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// Length of time of the setting under the key in words, as the settings write it where that names a variable
func limitText(cfg *config.Config, key string) string {
	if text := settingText(cfg, key); config.Referencing(text) {
		return text
	}
	return strs.Span(cfg.GetDuration(key))
}

// The catalog document of the profile's address, from the file of the profile's cache it was last kept in while that is fresh, else from
// the address, falling back on the kept file, and for icebath's own address with no file kept on the catalog icebath ships. The kept file
// is read again only once it changed
func (h *Extensions) document(ctx context.Context, cfg *config.Config, fresh bool) (document, error) {
	address := cfg.GetString(extensionsconfig.CatalogURL)
	if address == "" {
		return document{}, nil
	}
	sum := sha256.Sum256([]byte(address))
	path := filepath.Join(cacheFolder(cfg, "catalogs"), hex.EncodeToString(sum[:8])+".json")
	kept, info, _ := h.catalogs.read(path, func(data []byte) document {
		var doc document
		json.Unmarshal(data, &doc)
		return doc
	})
	if !fresh && info != nil && time.Since(info.ModTime()) < catalogAge {
		return kept, nil
	}
	// What stands in when the address does not answer: a person's own catalog is never taken for icebath's
	if info == nil && address == extensionsconfig.DefaultCatalog {
		kept = shippedDocument()
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	// The address is said as the settings write it, never with the value of a variable it names
	named := settingText(cfg, extensionsconfig.CatalogURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return kept, fmt.Errorf("The extension catalog at %s is no address icebath can reach: %w", named, httpx.Unaddressed(err))
	}
	req.Header.Set("User-Agent", provider.UserAgent("icebath"))
	req.Header.Set("Accept", "application/json")
	resp, err := web.Client(cfg, catalogTimeout, true).Do(req)
	if err != nil {
		return kept, fmt.Errorf("The extension catalog at %s can't be reached: %w", named, httpx.Unaddressed(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return kept, fmt.Errorf("The extension catalog at %s answered %s.", named, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, catalogMax+1))
	if err != nil {
		return kept, err
	}
	if len(data) > catalogMax {
		return kept, fmt.Errorf("The extension catalog at %s is larger than the %s icebath reads.", named, strs.Size(catalogMax))
	}
	var doc document
	if err := json.Unmarshal(data, &doc); err != nil {
		return kept, fmt.Errorf("The extension catalog at %s is not a catalog icebath can read: %w", named, err)
	}
	if err := fsx.Write(path, data, 0o644); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("The extension catalog was not kept")
	}
	return doc, nil
}

// Catalog of extensions as icebath ships it, the very file icebath.app publishes at the default address
func ShippedCatalog() []byte {
	return bytes.Clone(shippedCatalog)
}

// Why a body is no catalog of extensions to publish, nil when it is one: entries and pulled extensions and nothing else, every entry one
// this build installs from, named once, of a known tier and shelf, on systems icebath is built for, a default one official or verified;
// every pulled extension named, with a reason and a day, and listed no more
func CheckCatalog(raw []byte) error {
	var doc struct {
		Entries *[]documentEntry `json:"entries"`
		Removed *[]Removed       `json:"removed"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return fmt.Errorf("It is no catalog of extensions: %v.", err)
	}
	if doc.Entries == nil || doc.Removed == nil {
		return errors.New("It is no catalog of extensions: it needs a list of entries and a list of pulled extensions, either one empty.")
	}
	named := map[string]bool{}
	for _, d := range *doc.Entries {
		entry, ok := d.entry()
		switch {
		case !ok:
			return fmt.Errorf("The entry %q does not hold together: it needs a name of lower case letters, digits, dashes and underscores, an "+
				"https repository, the full commit it is pinned to and a folder inside that repository.", d.Name)
		case named[entry.Name]:
			return fmt.Errorf("The catalog lists %s twice.", entry.Name)
		case !slices.Contains(Tiers, entry.Tier):
			return fmt.Errorf("The entry %s is of the tier %s, which is none of %s.", entry.Name, entry.Tier, strings.Join(Tiers, ", "))
		case !slices.Contains(Shelves, entry.Category):
			return fmt.Errorf("The entry %s is on the shelf %s, which is none of %s.", entry.Name, entry.Category, strings.Join(Shelves, ", "))
		case entry.Default && !slices.Contains(defaultTiers, entry.Tier):
			return fmt.Errorf("The entry %s is installed into every profile, which only an official or verified one may be.", entry.Name)
		}
		for _, system := range entry.Platforms {
			if !slices.Contains(catalogSystems, system) {
				return fmt.Errorf("The entry %s runs on %s, which is none of %s.", entry.Name, system, strings.Join(catalogSystems, ", "))
			}
		}
		named[entry.Name] = true
	}
	for _, r := range *doc.Removed {
		if _, err := time.Parse(time.DateOnly, r.Date); !catalogName.MatchString(r.Name) || strings.TrimSpace(r.Reason) == "" || err != nil {
			return fmt.Errorf("The pulled extension %q needs a name, a reason and the day it was pulled as YYYY-MM-DD.", r.Name)
		}
		if named[r.Name] {
			return fmt.Errorf("The catalog lists %s and pulls it too.", r.Name)
		}
	}
	return nil
}
