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

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/extensions/packs"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File of the extensions folder naming the packs the profile installed and what each brought, a name no extension can have
const packsFile = ".packs.json"

// Registrant that installs skills from the hub, as a pack names them: each fetched, set aside and scanned by the hub's own pipeline before
// it is placed and recorded in the hub's lock
type Hub interface {
	// What the hub finds of the skill the identifier names, without installing it: its name, source and trust, and whether the profile has
	// it; an error a person reads when no source has it
	Find(ctx context.Context, cfg *config.Config, id string) (Skill, error)
	// Fetches, scans and installs the skill, refused in words when its scan or its place does not let it in; one the profile has is left as
	// it is
	Get(ctx context.Context, cfg *config.Config, id string) (Skill, error)
	// Skills the hub installed into the profile, by name
	Held(cfg *config.Config) []Skill
	// Removes a skill the hub installed into the profile
	Drop(ctx context.Context, cfg *config.Config, name string) error
}

// A skill of the hub
type Skill struct {
	// Identifier the hub and a pack know it by, such as official/devops/docker, and the name it is installed under
	ID, Name string
	// Registry it comes from and how far that is trusted: builtin, trusted or community
	Source, Trust string
	// The profile has it
	Installed bool
}

// A pack read and resolved, waiting for the person's word: what installing it does, part by part
type PackReview struct {
	Token string
	Pack  *packs.Pack
	// Where it was read from, as the person named it
	Source   string
	Parts    []PackPart
	Settings []PackSetting
	Skills   []PackSkill
}

// One extension of a pack as installing it would go
type PackPart struct {
	Entry packs.Entry
	// What its fetch found, waiting to be installed; nil for one the profile has at its pin and one that could not be fetched
	Review *Review
	// Extension of the profile it is already, at its pin; nil when it is not
	Installed *Extension
	// Why it can't be installed, empty when it can
	Problem string
	// Why it needs the person's own word beside the one they give the pack, a sentence each; none when the pack's word is enough
	Asks []string
}

// What the extension is called: as its manifest names it, else as the pack does
func (p PackPart) Name() string {
	switch {
	case p.Review != nil && p.Review.Manifest != nil:
		return p.Review.Manifest.Name
	case p.Installed != nil:
		return p.Installed.Name
	}
	return p.Entry.Name
}

// What a person knows the extension by: its title, else its name, else what the pack calls it
func (p PackPart) Title() string {
	switch {
	case p.Review != nil && p.Review.Manifest != nil:
		return cmp.Or(p.Review.Manifest.Title, p.Review.Manifest.Name)
	case p.Installed != nil:
		return p.Installed.Title()
	}
	return p.Entry.Shown()
}

// One setting a pack seeds, as it changes the profile
type PackSetting struct {
	// Extension it is of, and its key in full
	Extension, Key string
	Title          string
	// What it holds now and what the pack sets it to, as a person reads them
	From, To string
	// The person set it already, so the pack leaves it as it is
	Kept bool
	// Why the pack can't set it, empty when it can
	Problem string
	// Value the pack sets, as the setting keeps it
	value any
}

// One skill a pack brings, as the hub finds it
type PackSkill struct {
	Skill
	// Why it can't be installed, empty when it can
	Problem string
}

// What the person says to installing a pack beside their word for the whole: the values each extension needs, by extension and variable,
// the extensions they give their own word to, and those they install although the scan found something dangerous in them
type PackAnswer struct {
	Values map[string]map[string]string
	Agreed []string
	Anyway []string
}

// What became of one part of a pack as it installed
type PackStep struct {
	// The extension, setting or skill, as a person reads it
	Part string
	// It went in, or the profile had it already; false for one that failed or was left out
	Done bool
	// What became of it, one sentence
	Said string
}

// What the profile keeps of a pack it installed
type PackRecord struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Author  string `json:"author,omitempty"`
	// Where it was read from, as the person named it
	Source    string    `json:"source"`
	Installed time.Time `json:"installed"`
	// Every extension the pack names, by the name it has in the profile, or as the pack calls one that never came in
	Parts []string `json:"parts"`
	// Extensions and skills it installed that the profile did not have, which removing it offers to remove
	Brought []string `json:"brought,omitempty"`
	Skills  []string `json:"skills,omitempty"`
	// Settings it seeded, by key
	Seeded []string `json:"seeded,omitempty"`
	// What did not go in, each with why, which installing the pack again tries anew
	Failed []string `json:"failed,omitempty"`
}

// A pack waiting for the person's word in one profile, until it runs out
type packReview struct {
	PackReview
	profile string
	expires time.Time
}

// Reads a pack from a whole path of this computer or an https address, and resolves every part of it without installing anything: each
// extension the profile has at its pin found, each other one fetched at its pin and inspected as an install inspects it, each setting said
// as a change from what to what, each skill as the hub finds it. What was fetched waits under the review's token until it is installed or
// the review runs out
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

// Bytes of a pack and how it is named: a file of this computer named by its whole path or under ~, or an https address fetched through
// the client that never reaches this machine, its network or a cloud's metadata, each read to the most a pack may be
func (h *Extensions) readPack(ctx context.Context, cfg *config.Config, source string) ([]byte, string, error) {
	source = strings.TrimSpace(source)
	switch {
	case source == "":
		return nil, "", errors.New("Say which pack to read: the whole path of its file or its https address.")
	case strings.HasPrefix(source, "https://"):
		data, err := fetchPack(ctx, cfg, source)
		if err != nil {
			return nil, "", fmt.Errorf("The pack at %s could not be fetched: %s", source, strs.Sentence(err.Error()))
		}
		return data, source, nil
	case strings.Contains(source, "://"):
		return nil, "", errors.New("Packs are read from a file of this computer or an https address, nothing else.")
	}
	path, ok := localFolder(source)
	if !ok {
		// The server may run in another folder than the window, so a file is named whole
		return nil, "", errors.New("Give the whole path of the pack's file, such as ~/packs/voice.yaml.")
	}
	info, err := os.Stat(path)
	switch {
	case err != nil || !info.Mode().IsRegular():
		return nil, "", fmt.Errorf("There is no pack file at %s.", path)
	case info.Size() > packs.MaxBytes:
		return nil, "", fmt.Errorf("The pack %s is larger than %s, the most a pack may be.", path, strs.Size(packs.MaxBytes))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return data, path, nil
}

// Body of a pack at an https address, every redirect checked as the first address is, within the time a fetch of a pack may take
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
			return errors.New("it redirects to an address that is not https")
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
		return nil, fmt.Errorf("it answered %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, packs.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// Whether the extension of the profile is the one the entry names at its pin: of the catalog entry of its name, or of its repository and
// folder, at the commit
func pinnedAt(e *Extension, entry packs.Entry) bool {
	if e.Record.Commit != entry.Ref {
		return false
	}
	if entry.Repo == "" {
		return e.Record.Source == FromCatalog && e.Record.Entry == entry.Name
	}
	return e.Record.Source == FromGit && sameRepo(e.Record.URL, entry.Address()) && e.Record.Subdir == entry.Subdir
}

// Whether two addresses name one repository, its case and a .git at its end aside
func sameRepo(a, b string) bool {
	trim := func(address string) string {
		return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(address), "/"), ".git")
	}
	return trim(a) == trim(b)
}

// Fetches the extension of an entry of a pack at the commit it is pinned to and inspects it as an install does, the review waiting under
// its token as one of Inspect does: an entry of the catalog from the catalog's repository and folder, any other from its repository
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

// Puts the files of an entry of a pack at its pin in the staging folder and says where they came from. An entry of the catalog pinned to
// the commit the catalog reviewed is the catalog's install with its tier; at any other commit it keeps the entry but no tier, so what only
// an official or verified entry may bring is left out of it, and its scan is that of the community
func (h *Extensions) stagePinned(ctx context.Context, cfg *config.Config, r *review, entry packs.Entry, catalog []Entry) error {
	if entry.Repo == "" {
		at := slices.IndexFunc(catalog, func(e Entry) bool { return e.Name == entry.Name })
		if at < 0 {
			return fmt.Errorf("The catalog lists no extension %s.", entry.Name)
		}
		listed := catalog[at]
		if problem := listed.Problem(); problem != "" {
			return fmt.Errorf("%s can't be installed here. %s", listed.Name, problem)
		}
		r.Notes = append(r.Notes, listed.Issues...)
		r.Record = Record{Source: FromCatalog, Entry: listed.Name, URL: listed.Repo, Commit: entry.Ref, Subdir: listed.Subdir}
		if entry.Ref == listed.Commit {
			r.Record.Tier = listed.Tier
		} else {
			listed.Tier = "community"
			r.Notes = append(r.Notes, "The pack pins it at "+Short(entry.Ref)+", not at "+Short(listed.Commit)+" that the catalog reviewed, so "+
				"it is installed as any repository is, and the catalog's update is offered after.")
		}
		r.Entry = &listed
		return h.clone(ctx, cfg, r, listed.Repo, "", entry.Ref, listed.Subdir)
	}
	address := entry.Address()
	switch {
	case strings.HasPrefix(address, "https://"), strings.HasPrefix(address, "ssh://"), strings.HasPrefix(address, "git@"):
	case strings.HasPrefix(address, "http://"):
		return errors.New("Extensions are fetched over https or ssh, not http.")
	default:
		return fmt.Errorf("%s is no repository icebath can fetch. Give owner/repo or a git address.", entry.Repo)
	}
	if entry.Subdir != "" && !filepath.IsLocal(filepath.FromSlash(entry.Subdir)) {
		return errors.New("The folder under subdir must be inside the repository.")
	}
	r.Record = Record{Source: FromGit, URL: address, Subdir: entry.Subdir}
	return h.clone(ctx, cfg, r, address, "", entry.Ref, entry.Subdir)
}

// Why what a review fetched needs the person's own word beyond a quiet yes, such as beside the one they give a pack, a sentence each: each
// kind of trust it brings, each strong right it is granted, what its scan found, a build from its source, and more reach than the version
// the profile has
func (h *Extensions) Asks(r *Review) []string {
	var out []string
	for _, kind := range h.Trusted(r.Manifest) {
		out = append(out, "It is trusted as "+article(kind.Noun)+" "+kind.Noun+": "+strs.Sentence(lowered(kind.Trust)))
	}
	for _, answer := range h.Granted(r.Manifest) {
		if answer.Strong {
			out = append(out, "It may ask for "+answer.Noun+", a strong right: what it does there counts as done by you.")
		}
	}
	switch {
	case r.Dangerous:
		out = append(out, "The scan found something dangerous in it.")
	case r.Caution:
		out = append(out, "The scan found something in it to look at.")
	}
	if r.Builds {
		out = append(out, "It is built from its Go source as it installs.")
	}
	if r.Widened {
		out = append(out, "It reaches more than the version you have.")
	}
	return out
}

// The article a noun takes
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiouAEIOU", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// Sentence with its first letter made small, so it reads on after a colon
func lowered(sentence string) string {
	if sentence == "" || strings.HasPrefix(sentence, "icebath") {
		return sentence
	}
	return strings.ToLower(sentence[:1]) + sentence[1:]
}

// The settings a pack seeds, each said against the setting its extension declares: what it holds now and what the pack sets, the person's
// own value kept, and refused when the extension declares no such setting, when it is a secret, or when the value is none it takes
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
				s.Problem = "The pack seeds it for " + seed.Extension + ", which is none of its extensions."
			case manifest == nil:
				s.Problem = "Its extension can't be installed, so it can't be set."
			}
			if s.Problem != "" {
				out = append(out, s)
				continue
			}
			spec := slices.IndexFunc(manifest.Settings, func(spec SettingSpec) bool { return spec.Key == key })
			if spec < 0 {
				s.Problem = name + " declares no setting " + key + "."
				out = append(out, s)
				continue
			}
			declared := setting(name, manifest.Settings[spec])
			s.Title = declared.Title
			checked, err := declared.Check(seed.Values[key])
			switch {
			case declared.Secret:
				s.Problem = "It holds a secret, which a pack never sets."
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

// The skills a pack brings as the hub finds them, each refused in words when the hub has none of that identifier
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

// What the hub finds of a skill, or why it can't be asked
func hubFind(ctx context.Context, cfg *config.Config, hub Hub, ok bool, id string) (Skill, error) {
	if !ok {
		return Skill{}, errors.New("No skills hub is part of this build of icebath, so the skills of a pack can't be installed.")
	}
	return hub.Find(ctx, cfg, id)
}

// Takes the pack of the token out of those waiting, nil when it is not there for the profile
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

// Lets go of the packs that waited past their review's life, and of what their parts fetched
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

// Lets go of what the parts of a pack fetched and nobody installed
func (h *Extensions) dropParts(cfg *config.Config, r *packReview) {
	for _, part := range r.Parts {
		if part.Review != nil {
			h.Cancel(cfg, part.Review.Token)
		}
	}
}

// Lets go of a pack of the profile the person turned down, with what its parts fetched
func (h *Extensions) CancelPack(cfg *config.Config, token string) {
	if r := h.takePack(cfg, token); r != nil {
		h.dropParts(cfg, r)
	}
}

// Installs a pack the person agreed to as a whole, each part through the install of its own: an extension that needs the person's own word
// goes in only with it, one the scan found dangerous only with their anyway, each with the values it needs as given; then the settings
// seeded, the person's own values kept; then the skills through the hub's scan. What went in stays whatever failed after it, each part
// says what became of it, and the profile remembers the pack and what it brought, so installing it again finishes it
func (h *Extensions) InstallPack(ctx context.Context, cfg *config.Config, token string, answer PackAnswer) ([]PackStep, error) {
	r := h.takePack(cfg, token)
	if r == nil {
		return nil, errors.New("This pack is no longer waiting to be installed. Read it again first.")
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
			fail(title, title+" was not installed. "+part.Problem)
			continue
		case part.Installed != nil:
			in[name] = true
			steps = append(steps, PackStep{Part: title, Done: true, Said: title + " is installed already at " + Short(part.Entry.Ref) + "."})
			continue
		case len(part.Asks) > 0 && !slices.Contains(answer.Agreed, name):
			h.Cancel(cfg, part.Review.Token)
			fail(title, title+" was left out, as it needs your own word: "+lowered(part.Asks[0])+" Install the pack again and agree to it.")
			continue
		}
		e, err := h.Install(ctx, cfg, part.Review.Token, answer.Values[name], slices.Contains(answer.Anyway, name))
		if err != nil {
			fail(title, title+" was not installed. "+strs.Full(err.Error()))
			continue
		}
		in[e.Name] = true
		if part.Review.Replaces == nil {
			record.Brought = append(record.Brought, e.Name)
		}
		said := "Installed " + title + " at " + Short(part.Entry.Ref) + "."
		if e.Manifest != nil {
			said = "Installed " + strings.TrimSpace(title+" "+e.Manifest.Version) + " at " + Short(part.Entry.Ref) + "."
			if missing := Unset(cfg, needNames(e.Manifest.Needs)); missing != "" {
				said += " It needs " + missing + " set before it works."
			}
		}
		steps = append(steps, PackStep{Part: title, Done: true, Said: said})
	}
	steps = append(steps, h.seedPack(cfg, r.Settings, in, &record)...)
	steps = append(steps, h.getSkills(ctx, cfg, r.Skills, &record)...)
	if err := h.remember(cfg, record); err != nil {
		steps = append(steps, PackStep{Part: r.Pack.Name, Said: "The profile could not keep the record of the pack: " + strs.Full(err.Error())})
	}
	h.changed(cfg.Profile())
	return steps, nil
}

// Names of the variables of the specs
func needNames(specs []EnvSpec) []string {
	out := make([]string, 0, len(specs))
	for _, spec := range specs {
		out = append(out, spec.Name)
	}
	return out
}

// Sets each setting of a pack whose extension is in the profile now, checked again by the setting the installed extension declares, the
// person's own value kept
func (h *Extensions) seedPack(cfg *config.Config, settings []PackSetting, in map[string]bool, record *PackRecord) []PackStep {
	var steps []PackStep
	for _, s := range settings {
		part := s.Title + " of " + s.Extension
		switch {
		case s.Problem != "":
			steps = append(steps, PackStep{Part: part, Said: part + " was not set. " + s.Problem})
			record.Failed = append(record.Failed, part+" was not set. "+s.Problem)
			continue
		case !in[s.Extension]:
			steps = append(steps, PackStep{Part: part, Said: part + " was not set, as " + s.Extension + " is not installed."})
			record.Failed = append(record.Failed, part+" was not set, as "+s.Extension+" is not installed.")
			continue
		case cfg.Holds(s.Key):
			steps = append(steps, PackStep{Part: part, Done: true, Said: part + " keeps your value, " + s.From + "."})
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
			said := part + " was not set. " + strs.Full(err.Error())
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		}
		record.Seeded = append(record.Seeded, s.Key)
		steps = append(steps, PackStep{Part: part, Done: true, Said: "Set " + part + " to " + s.To + "."})
	}
	return steps
}

// Installs the skills of a pack through the hub, each scanned by it, one the profile has left as it is
func (h *Extensions) getSkills(ctx context.Context, cfg *config.Config, skills []PackSkill, record *PackRecord) []PackStep {
	var steps []PackStep
	hub, ok := capability[Hub](&h.Registry)
	for _, skill := range skills {
		part := "The skill " + skill.ID
		switch {
		case skill.Problem != "":
			said := part + " was not installed. " + skill.Problem
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		case skill.Installed:
			steps = append(steps, PackStep{Part: part, Done: true, Said: part + " is installed already."})
			continue
		case !ok:
			said := part + " was not installed, as no skills hub is part of this build of icebath."
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		}
		got, err := hub.Get(ctx, cfg, skill.ID)
		if err != nil {
			said := part + " was not installed. " + strs.Full(err.Error())
			steps = append(steps, PackStep{Part: part, Said: said})
			record.Failed = append(record.Failed, said)
			continue
		}
		record.Skills = append(record.Skills, got.Name)
		steps = append(steps, PackStep{Part: part, Done: true, Said: "Installed the skill " + got.Name + ", scanned by the hub."})
	}
	return steps
}

// The packs the profile installed, in the order it installed them
func (h *Extensions) Packs(cfg *config.Config) []PackRecord {
	var records []PackRecord
	if data, err := os.ReadFile(filepath.Join(Folder(cfg), packsFile)); err == nil {
		json.Unmarshal(data, &records)
	}
	return records
}

// Keeps the record of a pack installed, merged into the one of a pack of its name installed before: what each install brought kept, what
// failed as the last install left it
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

// Items of both lists, each once, in order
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

// What removing a pack takes along when the person asks: the extensions and skills it brought that the profile still has and no other pack
// the profile installed names
func (h *Extensions) Brought(cfg *config.Config, name string) (extensions, skills []string, err error) {
	records := h.Packs(cfg)
	at := slices.IndexFunc(records, func(r PackRecord) bool { return r.Name == name })
	if at < 0 {
		return nil, nil, fmt.Errorf("The profile installed no pack called %s.", name)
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

// Forgets a pack the profile installed, and with take removes what only it brought, as Brought lists it; each removal says what became of it
func (h *Extensions) RemovePack(ctx context.Context, cfg *config.Config, name string, take bool) ([]PackStep, error) {
	extensions, skills, err := h.Brought(cfg, name)
	if err != nil {
		return nil, err
	}
	var steps []PackStep
	if take {
		for _, extension := range extensions {
			if err := h.Remove(cfg, extension, false); err != nil {
				steps = append(steps, PackStep{Part: extension, Said: extension + " was not removed. " + strs.Full(err.Error())})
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
				steps = append(steps, PackStep{Part: skill, Said: "The skill " + skill + " was not removed. " + strs.Full(err.Error())})
				continue
			}
			steps = append(steps, PackStep{Part: skill, Done: true, Said: "Removed the skill " + skill + "."})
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
	return append(steps, PackStep{Part: name, Done: true, Said: "Forgot the pack " + name + "."}), nil
}

// What a pack the profile installed lacks now: its extensions the profile no longer has, and what failed as it last installed, a sentence
// each; none when every part is there
func (h *Extensions) PackGaps(cfg *config.Config, record PackRecord) []string {
	var out []string
	for _, part := range record.Parts {
		if ValidName(part) && !h.Has(cfg, part) {
			out = append(out, part+" is no longer installed.")
		}
	}
	return append(out, record.Failed...)
}

// Packs that name the extension, by name
func (h *Extensions) PacksOf(cfg *config.Config, name string) []string {
	var out []string
	for _, record := range h.Packs(cfg) {
		if slices.Contains(record.Parts, name) {
			out = append(out, record.Name)
		}
	}
	return out
}

// The YAML of a pack of the profile's extensions, those turned on alone when on says so: each pinned to the commit it is installed at, by
// its name in the catalog or by its repository and folder; the settings of each that differ from their defaults, secrets and what the
// host keeps of its own left out; and the skills the hub installed. What can't travel is left out and said, in the file as comment lines
// and in what it answers
func (h *Extensions) ExportPack(cfg *config.Config, name string, on bool) ([]byte, []string, error) {
	pack := &packs.Pack{Name: cmp.Or(strings.TrimSpace(name), packs.DefaultName), Version: "1.0.0",
		Description: "The extensions of the profile " + cfg.Profile() + ", exported on " + time.Now().Format(time.DateOnly) + "."}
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
			left = append(left, e.Name+": the setting "+key+", which holds a secret")
		}
		if len(seed.Keys) > 0 {
			pack.Seeds = append(pack.Seeds, seed)
		}
	}
	if len(pack.Extensions) == 0 {
		return nil, left, errors.New("No extension of the profile can be exported: a pack names each one by the catalog or a repository " +
			"at a commit, and none was installed so.")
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

// Value of a setting as a pack carries it: a length of time as the text the setting reads back, such as 1h30m0s, anything else as plain
// data
func seedValue(value any) any {
	if length, ok := value.(time.Duration); ok {
		return length.String()
	}
	return plain(value)
}

// Entry of a pack that installs the extension as it is, or why none can
func exported(e *Extension) (packs.Entry, string) {
	record := e.Record
	if !commitSha.MatchString(record.Commit) {
		switch record.Source {
		case FromFolder:
			return packs.Entry{}, "copied from a folder of this computer, which no pack can fetch"
		case "":
			return packs.Entry{}, "put in the extensions folder by hand, so no pack can fetch it"
		}
		return packs.Entry{}, "it has no record of the commit it was installed at"
	}
	switch record.Source {
	case FromCatalog:
		return packs.Entry{Name: record.Entry, Ref: record.Commit}, ""
	case FromGit:
		return packs.Entry{Repo: packs.Repository(record.URL), Subdir: record.Subdir, Ref: record.Commit}, ""
	}
	return packs.Entry{}, "it has no record of where it came from"
}

// Settings of the extension that differ from their defaults as the profile keeps them, a secret setting and every secret inside a value left
// out, with the keys left out for their secrets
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
