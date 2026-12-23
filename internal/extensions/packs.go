package extensions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/packs"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// packsFile records installed extension packs and their provisioned resources inside the extensions folder.
const packsFile = ".packs.json"

// Hub installs skills referenced by extension packs through the skills hub scanning pipeline.
type Hub interface {
	// Find looks up a skill by ID without installing it.
	Find(ctx context.Context, cfg *config.Config, id string) (Skill, error)
	// Get downloads, scans, and installs a skill if not already present.
	Get(ctx context.Context, cfg *config.Config, id string) (Skill, error)
	// Held returns skills installed in the profile via the hub.
	Held(cfg *config.Config) []Skill
	// Drop removes a hub-installed skill from the profile.
	Drop(ctx context.Context, cfg *config.Config, name string) error
}

// Skill describes a skill entry managed by the skills hub.
type Skill struct {
	// Hub identifier (e.g., official/devops/docker) and local installed name.
	ID, Name string
	// Registry source and trust tier: builtin, trusted, or community.
	Source, Trust string
	// Installed reports whether the profile already has this skill.
	Installed bool
}

// PackReview summarizes a resolved pack awaiting user confirmation.
type PackReview struct {
	Token string
	Pack  *packs.Pack
	// File path or HTTPS URL of the loaded pack.
	Source   string
	Parts    []PackPart
	Settings []PackSetting
	Skills   []PackSkill
}

// PackPart describes one extension entry in a pack review.
type PackPart struct {
	Entry packs.Entry
	// Staged install review, or nil if already installed at the pinned commit or failed to fetch.
	Review *Review
	// Already installed extension at the pinned commit, or nil.
	Installed *Extension
	// Error preventing installation, or empty if ready.
	Problem string
	// Reasons requiring explicit per-extension approval beyond pack confirmation.
	Asks []string
}

// Name returns the extension identifier from the manifest, installed record, or pack entry.
func (p PackPart) Name() string {
	switch {
	case p.Review != nil && p.Review.Manifest != nil:
		return p.Review.Manifest.Name
	case p.Installed != nil:
		return p.Installed.Name
	}
	return p.Entry.Name
}

// Title returns the user-facing display title for this pack extension.
func (p PackPart) Title() string {
	switch {
	case p.Review != nil && p.Review.Manifest != nil:
		return cmp.Or(p.Review.Manifest.Title, p.Review.Manifest.Name)
	case p.Installed != nil:
		return p.Installed.Title()
	}
	return p.Entry.Shown()
}

// PackSetting describes a setting seeded by a pack.
type PackSetting struct {
	// Extension name and full setting key.
	Extension, Key string
	Title          string
	// Formatted current value and pack target value.
	From, To string
	// Kept is true if the user already configured this setting, so the pack leaves it unchanged.
	Kept bool
	// Error preventing seeding, or empty if valid.
	Problem string
	// Validated value to apply.
	value any
}

// PackSkill describes a skill entry in a pack review.
type PackSkill struct {
	Skill
	// Error preventing installation, or empty if ready.
	Problem string
}

// PackAnswer carries user approvals and env values collected during pack installation.
type PackAnswer struct {
	Values map[string]map[string]string
	Agreed []string
	Anyway []string
}

// PackStep reports the outcome for a single extension, setting, or skill during pack installation or removal.
type PackStep struct {
	// User-facing label of the extension, setting, or skill.
	Part string
	// True if installed/applied or already present; false if skipped or failed.
	Done bool
	// Summary sentence of the outcome.
	Said string
}

// PackRecord persists metadata and installed items for an applied pack.
type PackRecord struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Author  string `json:"author,omitempty"`
	// File path or HTTPS URL of the pack.
	Source    string    `json:"source"`
	Installed time.Time `json:"installed"`
	// All extension names included in the pack.
	Parts []string `json:"parts"`
	// Extensions and skills newly installed by this pack (candidates for removal).
	Brought []string `json:"brought,omitempty"`
	Skills  []string `json:"skills,omitempty"`
	// Config keys seeded by this pack.
	Seeded []string `json:"seeded,omitempty"`
	// Per-step failure messages from the last install attempt.
	Failed []string `json:"failed,omitempty"`
}

// packReview stores a staged PackReview until confirmed or expired.
type packReview struct {
	PackReview
	profile string
	expires time.Time
}

// Pack loads a pack from a local file or HTTPS URL and stages all non-installed extensions for review without applying changes.
func (h *Extensions) Pack(ctx context.Context, cfg *config.Config, source string) (*PackReview, error) {
	data, named, err := h.readPack(ctx, cfg, source)
	if err != nil {
		return nil, err
	}
	pack, err := packs.Read(data, named)
	if err != nil {
		return nil, err
	}
	h.expirePacks()
	entries, removed, _ := h.Offered(ctx, cfg, false)
	installed := h.Installed(cfg)
	r := &packReview{PackReview: PackReview{Token: strs.Random(12), Pack: pack, Source: named}, profile: cfg.Profile(),
		expires: time.Now().Add(reviewLife)}
	for _, entry := range pack.Extensions {
		part := PackPart{Entry: entry}
		if at := slices.IndexFunc(installed, func(e *Extension) bool { return pinnedAt(e, entry) }); at >= 0 {
			part.Installed = installed[at]
		} else if review, err := h.pinned(ctx, cfg, entry, entries, removed); err != nil {
			part.Problem = strs.Full(err.Error())
		} else {
			part.Review = review
			part.Asks = h.Asks(review)
		}
		r.Parts = append(r.Parts, part)
	}
	r.Settings = h.seeds(cfg, pack, r.Parts)
	r.Skills = h.packSkills(ctx, cfg, pack)
	h.mu.Lock()
	if h.packed == nil {
		h.packed = map[string]*packReview{}
	}
	h.packed[r.Token] = r
	h.mu.Unlock()
	return &r.PackReview, nil
}

// readPack loads pack bytes from an absolute/~ local file or an HTTPS URL, enforcing size and SSRF checks.
func (h *Extensions) readPack(ctx context.Context, cfg *config.Config, source string) ([]byte, string, error) {
	source = strings.TrimSpace(source)
	switch {
	case source == "":
		return nil, "", errors.New("Specify an absolute file path or HTTPS URL for the pack.")
	case strings.HasPrefix(source, "https://"):
		data, err := fetchPack(ctx, cfg, source)
		if err != nil {
			return nil, "", fmt.Errorf("failed to fetch pack from %s: %s", source, strs.Sentence(err.Error()))
		}
		return data, source, nil
	case strings.Contains(source, "://"):
		return nil, "", errors.New("Packs must be loaded from a local file or an HTTPS URL.")
	}
	path, ok := localFolder(source)
	if !ok {
		// The server may run in a different working directory than the client, so require an absolute path.
		return nil, "", errors.New("Specify an absolute pack file path, such as ~/packs/voice.yaml.")
	}
	info, err := os.Stat(path)
	switch {
	case err != nil || !info.Mode().IsRegular():
		return nil, "", fmt.Errorf("Pack file not found: %s.", path)
	case info.Size() > packs.MaxBytes:
		return nil, "", fmt.Errorf("Pack %s exceeds the %s size limit.", path, strs.Size(packs.MaxBytes))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return data, path, nil
}

// fetchPack downloads a pack over HTTPS while validating redirects and size limits.
func fetchPack(ctx context.Context, cfg *config.Config, address string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, packs.FetchLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, httpx.Unaddressed(err)
	}
	req.Header.Set("User-Agent", provider.UserAgent("icebath"))
	client := web.Client(cfg, packs.FetchLimit, true)
	safe := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.URL.Scheme != "https" {
			return errors.New("redirect target is not HTTPS")
		}
		if safe != nil {
			return safe(next, via)
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, httpx.Unaddressed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server returned %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, packs.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// pinnedAt reports whether e matches entry at its exact pinned commit.
func pinnedAt(e *Extension, entry packs.Entry) bool {
	if e.Record.Commit != entry.Ref {
		return false
	}
	if entry.Repo == "" {
		return e.Record.Source == FromCatalog && e.Record.Entry == entry.Name
	}
	return e.Record.Source == FromGit && sameRepo(e.Record.URL, entry.Address()) && e.Record.Subdir == entry.Subdir
}

// sameRepo compares two repository URLs ignoring trailing slashes, .git suffixes, and case.
func sameRepo(a, b string) bool {
	trim := func(address string) string {
		return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(address), "/"), ".git")
	}
	return trim(a) == trim(b)
}

// pinned fetches and inspects a pack entry at its pinned commit, returning a staged Review.
func (h *Extensions) pinned(ctx context.Context, cfg *config.Config, entry packs.Entry, catalog []Entry, removed []Removed) (*Review, error) {
	defer h.working(cfg.Profile())()
	h.expire(cfg)
	token := strs.Random(12)
	staged := filepath.Join(cacheFolder(cfg, "staging"), token)
	r := &review{Review: Review{Token: token}, profile: cfg.Profile(), staged: staged, expires: time.Now().Add(reviewLife)}
	if err := h.stagePinned(ctx, cfg, r, entry, catalog); err != nil {
		os.RemoveAll(staged)
		return nil, err
	}
	if err := h.examine(ctx, cfg, r, removed); err != nil {
		os.RemoveAll(staged)
		return nil, err
	}
	h.mu.Lock()
	h.reviews[token] = r
	h.mu.Unlock()
	return &r.Review, nil
}

// stagePinned clones a pack entry at its pinned commit into staging.
// Catalog entries matching the catalog's reviewed commit preserve their tier; other commits are downgraded to community trust.
func (h *Extensions) stagePinned(ctx context.Context, cfg *config.Config, r *review, entry packs.Entry, catalog []Entry) error {
	if entry.Repo == "" {
		at := slices.IndexFunc(catalog, func(e Entry) bool { return e.Name == entry.Name })
		if at < 0 {
			return fmt.Errorf("catalog has no extension named %s", entry.Name)
		}
		listed := catalog[at]
		if problem := listed.Problem(); problem != "" {
			return fmt.Errorf("%s cannot be installed here: %s", listed.Name, problem)
		}
		r.Notes = append(r.Notes, listed.Issues...)
		r.Record = Record{Source: FromCatalog, Entry: listed.Name, URL: listed.Repo, Commit: entry.Ref, Subdir: listed.Subdir}
		if entry.Ref == listed.Commit {
			r.Record.Tier = listed.Tier
		} else {
			listed.Tier = "community"
			r.Notes = append(r.Notes, "Pack pins commit "+entry.Ref+" instead of catalog-reviewed commit "+listed.Commit+
				", so it installs with community trust and will offer an update afterward.")
		}
		r.Entry = &listed
		return h.clone(ctx, cfg, r, listed.Repo, "", entry.Ref, listed.Subdir)
	}
	address := entry.Address()
	switch {
	case strings.HasPrefix(address, "https://"), strings.HasPrefix(address, "ssh://"), strings.HasPrefix(address, "git@"):
	case strings.HasPrefix(address, "http://"):
		return errors.New("Extensions must be fetched over https or ssh, not http.")
	default:
		return fmt.Errorf("%s is not a fetchable repository; specify owner/repo or a git URL", entry.Repo)
	}
	if entry.Subdir != "" && !filepath.IsLocal(filepath.FromSlash(entry.Subdir)) {
		return errors.New("Subdirectory must stay inside the repository.")
	}
	r.Record = Record{Source: FromGit, URL: address, Subdir: entry.Subdir}
	return h.clone(ctx, cfg, r, address, "", entry.Ref, entry.Subdir)
}

// Asks returns approval reasons requiring individual user confirmation beyond pack confirmation.
func (h *Extensions) Asks(r *Review) []string {
	var out []string
	for _, kind := range h.Trusted(r.Manifest) {
		out = append(out, "Granted "+kind.Noun+" trust: "+strs.Sentence(lowered(kind.Trust)))
	}
	for _, answer := range h.Granted(r.Manifest) {
		if answer.Strong {
			out = append(out, "May request "+answer.Noun+" (high-privilege grant: actions count as your own).")
		}
	}
	switch {
	case r.Dangerous:
		out = append(out, "Security scan flagged dangerous content.")
	case r.Caution:
		out = append(out, "Security scan flagged items for review.")
	}
	if r.Builds {
		out = append(out, "Requires building from Go source during installation.")
	}
	if r.Widened {
		out = append(out, "Requests broader permissions than the currently installed version.")
	}
	return out
}

// article returns "an" or "a" for noun.
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiouAEIOU", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// lowered lowercases the leading letter of sentence (preserving leading "icebath") for inline embedding after a colon.
func lowered(sentence string) string {
	if sentence == "" || strings.HasPrefix(sentence, "icebath") {
		return sentence
	}
	return strings.ToLower(sentence[:1]) + sentence[1:]
}

// seeds resolves pack setting overrides against each target extension's schema, preserving existing user-set values and rejecting secrets.
func (h *Extensions) seeds(cfg *config.Config, pack *packs.Pack, parts []PackPart) []PackSetting {
	var out []PackSetting
	for _, seed := range pack.Seeds {
		at := slices.IndexFunc(parts, func(p PackPart) bool { return p.Name() == seed.Extension || p.Entry.Name == seed.Extension })
		var manifest *Manifest
		name := seed.Extension
		if at >= 0 {
			name = parts[at].Name()
			switch {
			case parts[at].Review != nil:
				manifest = parts[at].Review.Manifest
			case parts[at].Installed != nil:
				manifest = parts[at].Installed.Manifest
			}
		}
		for _, key := range seed.Keys {
			s := PackSetting{Extension: name, Key: extensionsconfig.Of(name, key), Title: key}
			switch {
			case at < 0:
				s.Problem = "Target extension " + seed.Extension + " is not part of this pack."
			case manifest == nil:
				s.Problem = "Target extension cannot be installed, so this setting cannot be applied."
			}
			if s.Problem != "" {
				out = append(out, s)
				continue
			}
			spec := slices.IndexFunc(manifest.Settings, func(spec SettingSpec) bool { return spec.Key == key })
			if spec < 0 {
				s.Problem = name + " has no setting named " + key + "."
				out = append(out, s)
				continue
			}
			declared := setting(name, manifest.Settings[spec])
			s.Title = declared.Title
			checked, err := declared.Check(asDeclared(declared, seed.Values[key]))
			switch {
			case declared.Secret:
				s.Problem = "Secret settings cannot be configured by a pack."
			case err != nil:
				s.Problem = strs.Full(err.Error())
			}
			if s.Problem != "" {
				out = append(out, s)
				continue
			}
			s.value, s.To = checked, declared.Say(checked)
			s.From = declared.Say(declared.DefaultValue())
			if parts[at].Installed != nil && cfg.Holds(s.Key) {
				s.Kept, s.From = true, declared.Say(cfg.Get(s.Key))
			}
			out = append(out, s)
		}
	}
	return out
}

// packSkills resolves skill entries referenced by pack through the registered Hub.
func (h *Extensions) packSkills(ctx context.Context, cfg *config.Config, pack *packs.Pack) []PackSkill {
	var out []PackSkill
	hub, ok := capability[Hub](&h.Registry)
	for _, id := range pack.Skills {
		skill := PackSkill{Skill: Skill{ID: id}}
		switch found, err := hubFind(ctx, cfg, hub, ok, id); {
		case err != nil:
			skill.Problem = strs.Full(err.Error())
		default:
			skill.Skill = found
		}
		out = append(out, skill)
	}
	return out
}

// hubFind queries hub for skill id or returns an error if no skills hub is registered.
func hubFind(ctx context.Context, cfg *config.Config, hub Hub, ok bool, id string) (Skill, error) {
	if !ok {
		return Skill{}, errors.New("This icebath build has no skills hub, so pack skills cannot be installed.")
	}
	return hub.Find(ctx, cfg, id)
}

// takePack removes and returns the staged pack review for token and cfg's profile.
func (h *Extensions) takePack(cfg *config.Config, token string) *packReview {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.packed[token]
	if r == nil || r.profile != cfg.Profile() {
		return nil
	}
	delete(h.packed, token)
	return r
}

// expirePacks discards expired pack reviews and cancels their staged extension reviews.
func (h *Extensions) expirePacks() {
	h.mu.Lock()
	var gone []*packReview
	for token, r := range h.packed {
		if time.Now().After(r.expires) {
			gone = append(gone, r)
			delete(h.packed, token)
		}
	}
	h.mu.Unlock()
	for _, r := range gone {
		h.dropParts(h.Config(r.profile), r)
	}
}

// dropParts cancels staged extension reviews belonging to a pack review.
func (h *Extensions) dropParts(cfg *config.Config, r *packReview) {
	for _, part := range r.Parts {
		if part.Review != nil {
			h.Cancel(cfg, part.Review.Token)
		}
	}
}

// CancelPack discards a pending pack review and cleans up its staged extension files.
func (h *Extensions) CancelPack(cfg *config.Config, token string) {
	if r := h.takePack(cfg, token); r != nil {
		h.dropParts(cfg, r)
	}
}

// InstallPack installs an approved pack: extensions first (requiring explicit confirmation in answer.Agreed/Anyway),
// followed by non-secret setting seeds (preserving user overrides) and hub skills. Partial successes are recorded.
func (h *Extensions) InstallPack(ctx context.Context, cfg *config.Config, token string, answer PackAnswer) ([]PackStep, error) {
	r := h.takePack(cfg, token)
	if r == nil {
		return nil, errors.New("Pending pack review expired or not found. Read the pack again.")
	}
	record := PackRecord{Name: r.Pack.Name, Version: r.Pack.Version, Author: r.Pack.Author, Source: r.Source, Installed: time.Now().UTC()}
	var steps []PackStep
	fail := func(part, said string) {
		steps = append(steps, PackStep{Part: part, Said: said})
		record.Failed = append(record.Failed, said)
	}
	in := map[string]bool{}
	for _, part := range r.Parts {
		name, title := part.Name(), part.Title()
		record.Parts = append(record.Parts, cmp.Or(name, part.Entry.Shown()))
		switch {
		case part.Problem != "":
			fail(title, title+" was not installed: "+part.Problem)
			continue
		case part.Installed != nil:
			in[name] = true
			steps = append(steps, PackStep{Part: title, Done: true, Said: title + " is already installed at " + part.Entry.Ref + "."})
			continue
		case len(part.Asks) > 0 && !slices.Contains(answer.Agreed, name):
			h.Cancel(cfg, part.Review.Token)
			fail(title, title+" was skipped because it requires confirmation: "+lowered(part.Asks[0])+" Reinstall the pack and confirm to include it.")
			continue
		}
		e, err := h.Install(ctx, cfg, part.Review.Token, answer.Values[name], slices.Contains(answer.Anyway, name))
		if err != nil {
			fail(title, title+" failed to install: "+strs.Full(err.Error()))
			continue
		}
		in[e.Name] = true
		if part.Review.Replaces == nil {
			record.Brought = append(record.Brought, e.Name)
		}
		said := "Installed " + title + " at " + part.Entry.Ref + "."
		if e.Manifest != nil {
			said = "Installed " + strings.TrimSpace(title+" "+e.Manifest.Version) + " at " + part.Entry.Ref + "."
			if missing := Unset(cfg, needNames(e.Manifest.Needs)); missing != "" {
				said += " Requires " + missing + " to be set before use."
			}
		}
		steps = append(steps, PackStep{Part: title, Done: true, Said: said})
	}
	steps = append(steps, h.seedPack(cfg, r.Settings, in, &record)...)
	steps = append(steps, h.getSkills(ctx, cfg, r.Skills, &record)...)
	if err := h.remember(cfg, record); err != nil {
		steps = append(steps, PackStep{Part: r.Pack.Name, Said: "Failed to save pack record: " + strs.Full(err.Error())})
	}
	h.changed(cfg.Profile())
	return steps, nil
}

// needNames returns the environment variable names from specs.
func needNames(specs []EnvSpec) []string {
	out := make([]string, 0, len(specs))
	for _, spec := range specs {
		out = append(out, spec.Name)
	}
	return out
}

// seedPack applies valid non-overridden pack setting seeds for newly installed extensions.
func (h *Extensions) seedPack(cfg *config.Config, settings []PackSetting, in map[string]bool, record *PackRecord) []PackStep {
	var steps []PackStep
	for _, s := range settings {
		part := s.Title + " (" + s.Extension + ")"
		switch {
		case s.Problem != "":
			steps = append(steps, PackStep{Part: part, Said: part + " was skipped: " + s.Problem})
			record.Failed = append(record.Failed, part+" was skipped: "+s.Problem)
			continue
		case !in[s.Extension]:
			steps = append(steps, PackStep{Part: part, Said: part + " was skipped because " + s.Extension + " is not installed."})
			record.Failed = append(record.Failed, part+" was skipped because "+s.Extension+" is not installed.")
			continue
		case cfg.Holds(s.Key):
			steps = append(steps, PackStep{Part: part, Done: true, Said: part + " preserved existing user value."})
			continue
		}
		_, declared, ok := cfg.Setting(s.Key)
		value := s.value
		var err error
		if ok {
			value, err = declared.Check(value)
		}
		if err == nil {
			err = cfg.Change(s.Key, value)
		}
		if err != nil {
			said := part + " failed to set: " + strs.Full(err.Error())
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		}
		record.Seeded = append(record.Seeded, s.Key)
		steps = append(steps, PackStep{Part: part, Done: true, Said: "Set " + part + "."})
	}
	return steps
}

// getSkills installs pack skills through the hub scanner, skipping skills already present.
func (h *Extensions) getSkills(ctx context.Context, cfg *config.Config, skills []PackSkill, record *PackRecord) []PackStep {
	var steps []PackStep
	hub, ok := capability[Hub](&h.Registry)
	for _, skill := range skills {
		part := "Skill " + skill.ID
		switch {
		case skill.Problem != "":
			said := part + " was not installed: " + skill.Problem
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		case skill.Installed:
			steps = append(steps, PackStep{Part: part, Done: true, Said: part + " is already installed."})
			continue
		case !ok:
			said := part + " was not installed because this icebath build has no skills hub."
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		}
		got, err := hub.Get(ctx, cfg, skill.ID)
		if err != nil {
			said := part + " failed to install: " + strs.Full(err.Error())
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		}
		record.Skills = append(record.Skills, got.Name)
		steps = append(steps, PackStep{Part: part, Done: true, Said: "Installed skill " + got.Name + "."})
	}
	return steps
}

// Packs returns installed pack records for cfg's profile in installation order.
func (h *Extensions) Packs(cfg *config.Config) []PackRecord {
	var records []PackRecord
	if data, err := os.ReadFile(filepath.Join(Folder(cfg), packsFile)); err == nil {
		json.Unmarshal(data, &records)
	}
	return records
}

// remember persists record to .packs.json, merging brought extensions, skills, and seeded keys with any previous install of the same pack.
func (h *Extensions) remember(cfg *config.Config, record PackRecord) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	records := h.Packs(cfg)
	if at := slices.IndexFunc(records, func(r PackRecord) bool { return r.Name == record.Name }); at >= 0 {
		before := records[at]
		record.Brought = merged(before.Brought, record.Brought)
		record.Skills = merged(before.Skills, record.Skills)
		record.Seeded = merged(before.Seeded, record.Seeded)
		records[at] = record
	} else {
		records = append(records, record)
	}
	return writePacks(cfg, records)
}

// merged concatenates a and b preserving order and removing duplicates.
func merged(a, b []string) []string {
	return strs.Unique(slices.Concat(a, b))
}

func writePacks(cfg *config.Config, records []PackRecord) error {
	if len(records) == 0 {
		err := os.Remove(filepath.Join(Folder(cfg), packsFile))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(filepath.Join(Folder(cfg), packsFile), append(data, '\n'), 0o644)
}

// Brought returns extensions and skills installed exclusively by the named pack and not referenced by other installed packs.
func (h *Extensions) Brought(cfg *config.Config, name string) (extensions, skills []string, err error) {
	records := h.Packs(cfg)
	at := slices.IndexFunc(records, func(r PackRecord) bool { return r.Name == name })
	if at < 0 {
		return nil, nil, fmt.Errorf("Pack %s is not installed.", name)
	}
	others := map[string]bool{}
	for i, r := range records {
		if i == at {
			continue
		}
		for _, item := range slices.Concat(r.Parts, r.Brought, r.Skills) {
			others[item] = true
		}
	}
	for _, extension := range records[at].Brought {
		if !others[extension] && h.Has(cfg, extension) {
			extensions = append(extensions, extension)
		}
	}
	held := map[string]bool{}
	if hub, ok := capability[Hub](&h.Registry); ok {
		for _, skill := range hub.Held(cfg) {
			held[skill.Name] = true
		}
	}
	for _, skill := range records[at].Skills {
		if !others[skill] && held[skill] {
			skills = append(skills, skill)
		}
	}
	return extensions, skills, nil
}

// RemovePack deletes the pack record and, if take is true, removes extensions and skills exclusive to that pack.
func (h *Extensions) RemovePack(ctx context.Context, cfg *config.Config, name string, take bool) ([]PackStep, error) {
	extensions, skills, err := h.Brought(cfg, name)
	if err != nil {
		return nil, err
	}
	var steps []PackStep
	if take {
		for _, extension := range extensions {
			if err := h.Remove(cfg, extension, false); err != nil {
				steps = append(steps, PackStep{Part: extension, Said: "Failed to remove " + extension + ": " + strs.Full(err.Error())})
				continue
			}
			steps = append(steps, PackStep{Part: extension, Done: true, Said: "Removed " + extension + "."})
		}
		hub, ok := capability[Hub](&h.Registry)
		for _, skill := range skills {
			if !ok {
				break
			}
			if err := hub.Drop(ctx, cfg, skill); err != nil {
				steps = append(steps, PackStep{Part: skill, Said: "Failed to remove skill " + skill + ": " + strs.Full(err.Error())})
				continue
			}
			steps = append(steps, PackStep{Part: skill, Done: true, Said: "Removed skill " + skill + "."})
		}
	}
	h.mu.Lock()
	records := slices.DeleteFunc(h.Packs(cfg), func(r PackRecord) bool { return r.Name == name })
	err = writePacks(cfg, records)
	h.mu.Unlock()
	if err != nil {
		return steps, err
	}
	h.changed(cfg.Profile())
	return append(steps, PackStep{Part: name, Done: true, Said: "Removed pack " + name + "."}), nil
}

// PackGaps returns user-facing sentences describing missing extensions or failed steps for an installed pack record.
func (h *Extensions) PackGaps(cfg *config.Config, record PackRecord) []string {
	var out []string
	for _, part := range record.Parts {
		if ValidName(part) && !h.Has(cfg, part) {
			out = append(out, part+" is no longer installed.")
		}
	}
	return append(out, record.Failed...)
}

// PacksOf returns the names of installed packs that include extension name.
func (h *Extensions) PacksOf(cfg *config.Config, name string) []string {
	var out []string
	for _, record := range h.Packs(cfg) {
		if slices.Contains(record.Parts, name) {
			out = append(out, record.Name)
		}
	}
	return out
}

// ExportPack serializes installed extensions (or only enabled extensions when on is true), non-default non-secret settings, and hub skills
// as a pack YAML document, returning skipped item explanations alongside the YAML.
func (h *Extensions) ExportPack(cfg *config.Config, name string, on bool) ([]byte, []string, error) {
	pack := &packs.Pack{Name: cmp.Or(strings.TrimSpace(name), packs.DefaultName), Version: "1.0.0",
		Description: "Extensions from profile " + cfg.Profile() + ", exported on " + time.Now().Format(time.DateOnly) + "."}
	var left []string
	for _, e := range h.Installed(cfg) {
		if on && !e.On {
			continue
		}
		entry, why := exported(e)
		if why != "" {
			left = append(left, e.Name+": "+why)
			continue
		}
		pack.Extensions = append(pack.Extensions, entry)
		seed, dropped := exportSeed(cfg, e)
		for _, key := range dropped {
			left = append(left, e.Name+": secret setting "+key)
		}
		if len(seed.Keys) > 0 {
			pack.Seeds = append(pack.Seeds, seed)
		}
	}
	if len(pack.Extensions) == 0 {
		return nil, left, errors.New("No exportable extensions found. Extensions must come from the catalog or a pinned git commit.")
	}
	if hub, ok := capability[Hub](&h.Registry); ok {
		for _, skill := range hub.Held(cfg) {
			if skill.ID != "" {
				pack.Skills = append(pack.Skills, skill.ID)
			}
		}
		slices.Sort(pack.Skills)
	}
	text, err := packs.Write(pack, left)
	return text, left, err
}

// seedValue converts duration values to string form and normalizes other values for YAML pack serialization.
func seedValue(value any) any {
	if length, ok := value.(time.Duration); ok {
		return length.String()
	}
	return plain(value)
}

// exported converts an installed extension record into a pack Entry, or returns a reason why it cannot be exported.
func exported(e *Extension) (packs.Entry, string) {
	record := e.Record
	if !commitSha().MatchString(record.Commit) {
		switch record.Source {
		case FromFolder:
			return packs.Entry{}, "copied from a local folder, which a pack cannot reference"
		case "":
			return packs.Entry{}, "installed manually without source metadata"
		}
		return packs.Entry{}, "missing recorded commit SHA"
	}
	switch record.Source {
	case FromCatalog:
		return packs.Entry{Name: record.Entry, Ref: record.Commit}, ""
	case FromGit:
		return packs.Entry{Repo: packs.Repository(record.URL), Subdir: record.Subdir, Ref: record.Commit}, ""
	}
	return packs.Entry{}, "missing install source record"
}

// exportSeed collects non-default settings for e, stripping secret settings and embedded secrets and returning skipped key names.
func exportSeed(cfg *config.Config, e *Extension) (packs.Seed, []string) {
	seed := packs.Seed{Extension: e.Name, Values: map[string]any{}}
	if e.Manifest == nil {
		return seed, nil
	}
	values := map[string]any{}
	var left []string
	for _, spec := range e.Manifest.Settings {
		key := extensionsconfig.Of(e.Name, spec.Key)
		if !cfg.Holds(key) {
			continue
		}
		declared := setting(e.Name, spec)
		value := cfg.Written(key)
		if declared.Secret || packs.Forbidden(spec.Key, true) != "" {
			left = append(left, spec.Key)
			continue
		}
		if reflect.DeepEqual(plain(value), plain(declared.DefaultValue())) {
			continue
		}
		values[spec.Key] = seedValue(value)
	}
	kept, dropped := packs.Strip(values)
	for _, spec := range e.Manifest.Settings {
		if _, ok := kept[spec.Key]; ok {
			seed.Keys = append(seed.Keys, spec.Key)
			seed.Values[spec.Key] = kept[spec.Key]
		}
	}
	return seed, append(left, dropped...)
}
