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
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tiers lists catalog trust tiers in display order; defaultTiers may auto-install into profiles.
var (
	Tiers        = []string{"official", "verified", "community"}
	defaultTiers = []string{"official", "verified"}
)

// Shelves lists valid catalog category shelves.
var Shelves = []string{"memory", "platform", "web", "tools", "voice", "automation", "models", "general"}

// catalogSystems lists supported OS targets in catalog entries.
var catalogSystems = []string{"linux", "darwin", "windows"}

// Embedded fallback extension catalog, used when the default catalog URL is unreachable and uncached.
//
//go:embed extension-catalog.json
var shippedCatalog []byte

// Decoded embedded catalog, parsed once on first access.
var shippedDocument = sync.OnceValue(func() document {
	var doc document
	if err := json.Unmarshal(shippedCatalog, &doc); err != nil {
		panic("extensions: invalid embedded extension catalog: " + err.Error())
	}
	return doc
})

// Catalog cache TTL, HTTP request timeout, and maximum document size.
const (
	catalogAge     = 24 * time.Hour
	catalogTimeout = 15 * time.Second
	catalogMax     = 8 << 20
)

var (
	catalogName = lazyRegexp(`^[a-z0-9_-]{1,64}$`)
	commitSha   = lazyRegexp(`^[0-9a-f]{40}$`)
)

// Entry describes a catalog extension available for installation.
type Entry struct {
	Name        string
	Title       string
	Description string
	// Catalog category: memory, platform, web, tools, voice, automation, models, or general.
	Category string
	// Trust tier: official, verified, or community.
	Tier    string
	Version string
	// Source git repository URL, pinned 40-char commit SHA, and optional subdirectory.
	Repo, Commit, Subdir string
	// Documentation URL.
	Docs string
	// Supported GOOS values; empty means all platforms.
	Platforms []string
	// Auto-install into new profiles (official and verified tiers only).
	Default bool
	// Declared capabilities and required environment variables.
	Tools, Hooks, Needs []string
	// Known issues displayed before installation.
	Issues []string
	// Minimum required icebath version; empty means any version.
	Icebath string
	Tags    []string
	License string
	// Onboarding marks entries the catalog picks for new users.
	Onboarding bool
	// Reviewed lists scan findings catalog maintainers read at this commit and judged harmless.
	Reviewed []ReviewedFinding
}

// ReviewedFinding is a security scan finding catalog maintainers read at an entry's pinned commit and judged harmless. Only a finding
// matching its pattern, file, and one of its lines leaves the verdict, and only for an install from the catalog at that commit.
type ReviewedFinding struct {
	Pattern string `json:"pattern_id"`
	File    string `json:"file"`
	Lines   []int  `json:"lines"`
	Reason  string `json:"reason"`
}

// Disclosure returns the sentence after "Disclosure:" (or "Disclosure —") in the entry's description, or empty when it has none.
func (e Entry) Disclosure() string {
	match := disclosure().FindStringSubmatch(strings.Join(strings.Fields(e.Description), " "))
	if match == nil {
		return ""
	}
	return firstSentence(match[1])
}

// disclosure finds the disclosure marker in a catalog description.
var disclosure = lazyRegexp(`\bDisclosure\s*[:\x{2014}]\s*(.+)`)

// firstSentence returns text up to and including its first ". ", or all of it.
func firstSentence(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if head, _, found := strings.Cut(text, ". "); found {
		return head + "."
	}
	return text
}

// Removed describes an extension removed from the catalog and blocked from installation.
type Removed struct {
	Name   string `json:"name"`
	Repo   string `json:"repo,omitempty"`
	Reason string `json:"reason"`
	Date   string `json:"date,omitempty"`
}

// document is the JSON schema returned by a catalog URL.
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
	Onboarding  bool     `json:"onboarding"`
	// Reviewed holds the maintainer-read scan findings at this commit.
	Reviewed []ReviewedFinding `json:"reviewed_scan_findings"`
	Adds     struct {
		Tools []string `json:"tools"`
		Hooks []string `json:"hooks"`
	} `json:"adds"`
}

// entry validates and converts a raw catalog entry.
func (d documentEntry) entry() (Entry, bool) {
	subdir := strings.Trim(d.Subdir, "/")
	if !catalogName().MatchString(d.Name) || !strings.HasPrefix(d.Repo, "https://") || !commitSha().MatchString(d.Commit) ||
		subdir != "" && !filepath.IsLocal(filepath.FromSlash(subdir)) {
		return Entry{}, false
	}
	return Entry{Name: d.Name, Title: d.Title, Description: strs.Line(d.Description), Category: cmp.Or(d.Category, "general"),
		Tier: cmp.Or(d.Tier, "community"), Version: d.Version, Repo: d.Repo, Commit: d.Commit, Subdir: subdir, Docs: d.Docs,
		Platforms: d.Platforms, Default: d.Default, Tools: d.Adds.Tools, Hooks: d.Adds.Hooks, Needs: d.Needs, Issues: d.Issues,
		Icebath: d.Icebath, Tags: d.Tags, License: d.License, Onboarding: d.Onboarding, Reviewed: d.Reviewed}, true
}

// Runs reports whether this entry can be installed on the current OS and icebath version.
func (e Entry) Runs() bool { return e.Problem() == "" }

// Problem returns why this entry cannot be installed here, or empty if compatible.
func (e Entry) Problem() string {
	switch {
	case len(e.Platforms) > 0 && !slices.Contains(e.Platforms, runtime.GOOS):
		return "Supported on " + strings.Join(e.Platforms, ", ") + " only."
	case Older(e.Icebath):
		return "Requires icebath " + e.Icebath + " or newer."
	}
	return ""
}

// Offered returns valid catalog entries sorted by tier and name, along with removed entries and any fetch error.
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

// ByShelf returns entries grouped by category in the order of Shelves, a category Shelves does not name after the ones it does, and
// within each category the entries that can be installed before those that cannot. Entries keep their order otherwise.
func ByShelf(entries []Entry) []Entry {
	out := slices.Clone(entries)
	shelf := func(e Entry) int {
		if at := slices.Index(Shelves, e.Category); at >= 0 {
			return at
		}
		return len(Shelves)
	}
	blocked := func(e Entry) int {
		if e.Problem() != "" {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(out, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(shelf(a), shelf(b)), strings.Compare(a.Category, b.Category), cmp.Compare(blocked(a), blocked(b)))
	})
	return out
}

func tier(name string) int {
	if at := slices.Index(Tiers, name); at >= 0 {
		return at
	}
	return len(Tiers)
}

// told formats a user-facing notice explaining when and why an extension was removed from the catalog.
func (r Removed) told(title string) string {
	when := ""
	if r.Date != "" {
		when = " on " + r.Date
	}
	return strings.TrimSpace(title + " was removed from the catalog" + when + ". " + strs.Sentence(r.Reason))
}

// pulled finds a removed catalog entry matching name or repository URL.
func pulled(removed []Removed, name, repo string) (Removed, bool) {
	repo = strings.TrimSuffix(strings.ToLower(repo), ".git")
	for _, r := range removed {
		if r.Name == name || r.Repo != "" && strings.TrimSuffix(strings.ToLower(r.Repo), ".git") == repo {
			return r, true
		}
	}
	return Removed{}, false
}

// settingText returns the unexpanded config value for key so error messages preserve ${VAR} references instead of leaking env values.
func settingText(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// limitText formats a duration setting, preserving unexpanded ${VAR} references if present.
func limitText(cfg *config.Config, key string) string {
	if text := settingText(cfg, key); config.Referencing(text) {
		return text
	}
	return strs.Span(cfg.GetDuration(key))
}

// document loads the catalog from cache if fresh, or fetches from the configured URL and falls back to cache or the embedded catalog.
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
	// Only fall back to the embedded catalog for the default URL, never for a custom user URL.
	if info == nil && address == extensionsconfig.DefaultCatalog {
		kept = shippedDocument()
	}
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	// Show the unexpanded setting string in errors so referenced env vars are not revealed.
	named := settingText(cfg, extensionsconfig.CatalogURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return kept, fmt.Errorf("invalid extension catalog URL %s: %w", named, httpx.Unaddressed(err))
	}
	req.Header.Set("User-Agent", provider.UserAgent("icebath"))
	req.Header.Set("Accept", "application/json")
	resp, err := web.Client(cfg, catalogTimeout, true).Do(req)
	if err != nil {
		return kept, fmt.Errorf("failed to reach extension catalog at %s: %w", named, httpx.Unaddressed(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return kept, fmt.Errorf("extension catalog at %s returned %s", named, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, catalogMax+1))
	if err != nil {
		return kept, err
	}
	if len(data) > catalogMax {
		return kept, fmt.Errorf("extension catalog at %s exceeds %s limit", named, strs.Size(catalogMax))
	}
	var doc document
	if err := json.Unmarshal(data, &doc); err != nil {
		return kept, fmt.Errorf("failed to parse extension catalog at %s: %w", named, err)
	}
	if err := fsx.Write(path, data, 0o644); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to cache extension catalog")
	}
	return doc, nil
}

// ShippedCatalog returns a copy of the embedded extension catalog JSON.
func ShippedCatalog() []byte {
	return bytes.Clone(shippedCatalog)
}

// CheckCatalog validates raw catalog JSON for publishing.
func CheckCatalog(raw []byte) error {
	var doc struct {
		Entries *[]documentEntry `json:"entries"`
		Removed *[]Removed       `json:"removed"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return fmt.Errorf("invalid extension catalog: %v", err)
	}
	if doc.Entries == nil || doc.Removed == nil {
		return errors.New("invalid extension catalog: requires both entries and removed arrays (either may be empty)")
	}
	named := map[string]bool{}
	for _, d := range *doc.Entries {
		entry, ok := d.entry()
		switch {
		case !ok:
			return fmt.Errorf("invalid entry %q: requires a lowercase alphanumeric/dash/underscore name, an https repository, a 40-char commit SHA, and a local subdirectory", d.Name)
		case named[entry.Name]:
			return fmt.Errorf("duplicate catalog entry %s", entry.Name)
		case !slices.Contains(Tiers, entry.Tier):
			return fmt.Errorf("entry %s has invalid tier %s (valid tiers: %s)", entry.Name, entry.Tier, strings.Join(Tiers, ", "))
		case !slices.Contains(Shelves, entry.Category):
			return fmt.Errorf("entry %s has invalid category %s (valid categories: %s)", entry.Name, entry.Category, strings.Join(Shelves, ", "))
		case entry.Default && !slices.Contains(defaultTiers, entry.Tier):
			return fmt.Errorf("entry %s cannot be marked default: only official or verified entries may be defaults", entry.Name)
		}
		for _, system := range entry.Platforms {
			if !slices.Contains(catalogSystems, system) {
				return fmt.Errorf("entry %s has unsupported platform %s (valid platforms: %s)", entry.Name, system, strings.Join(catalogSystems, ", "))
			}
		}
		named[entry.Name] = true
	}
	namePattern := catalogName()
	for _, r := range *doc.Removed {
		if _, err := time.Parse(time.DateOnly, r.Date); !namePattern.MatchString(r.Name) || strings.TrimSpace(r.Reason) == "" || err != nil {
			return fmt.Errorf("invalid removed entry %q: requires a name, reason, and YYYY-MM-DD date", r.Name)
		}
		if named[r.Name] {
			return fmt.Errorf("extension %s appears in both entries and removed lists", r.Name)
		}
	}
	return nil
}
