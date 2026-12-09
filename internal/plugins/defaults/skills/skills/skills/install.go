package skills

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What an operation of the hub came to
type Outcome int

const (
	// Nothing changed, such as a skill installed already
	Unchanged Outcome = iota
	Installed
	// Fetched and scanned, waiting for the user's yes
	Staged
	// A skill at a URL with no usable name, waiting for the user to give one
	NeedsName
	Failed
)

// What an install is asked to do
type Install struct {
	// Skill to install: an identifier, a short name, or a URL of a SKILL.md
	Identifier string
	// Category folder it goes in, its source's when empty
	Category string
	// Name for a skill at a URL that has none
	Name string
	// Installs over an installed copy and despite a verdict the trust of its source does not let pass, a dangerous one of a community or
	// trusted source excepted. Asks nothing
	Force bool
	// Asks nothing
	Yes bool
	// Source the identifier is pinned to, as an update pins the one a skill came from. Any when empty
	Source string
	// Installs over an installed copy, the scan's verdict still deciding
	Reinstall bool
}

// What an install came to: its outcome, the install it left waiting for the user, and whether installing again goes past what stopped it,
// with Reinstall for a copy installed already and with Force for a verdict the source's trust does not let pass
type Attempt struct {
	Outcome   Outcome
	Pending   *Pending
	Forceable bool
}

// What an install waiting for the user tells them
type Pending struct {
	ID     string
	Name   string
	Source string
	// Whether the skill is an official one of icebath, which ships with it
	Official bool
	// Whether to ask for a category, with those the skills folder has. A skill at a URL installed without one
	AskCategory bool
	Categories  []string
	// Category it goes in unless the user gives one
	Category string
	// The skills folder as the user reads it
	SkillsDir string
	// Address of a skill that needs a name
	URL string
}

// A skill fetched, quarantined and scanned, waiting for the user's yes
type staged struct {
	home string
	// Its folder in quarantine, and the folder of this install there
	dir, holder string
	bundle      *Bundle
	result      Result
	prov        provenance
	category    string
	at          time.Time
}

// How long a staged install waits for the user
const stagedTTL = time.Hour

// Drops the staged installs the user left waiting too long, with their quarantined files, then the folders as old in the quarantine of the
// run's profile that no staged install holds, which a server that stopped or a page that closed without reaching the server left behind
func (h *Hub) expire(r *run) {
	h.mu.Lock()
	defer h.mu.Unlock()
	held := map[string]bool{}
	for id, st := range h.staged {
		if time.Since(st.at) > stagedTTL {
			os.RemoveAll(st.holder)
			delete(h.staged, id)
			continue
		}
		held[st.holder] = true
	}
	entries, _ := os.ReadDir(r.quarantine())
	for _, entry := range entries {
		holder := filepath.Join(r.quarantine(), entry.Name())
		if info, err := entry.Info(); err == nil && !held[holder] && time.Since(info.ModTime()) > stagedTTL {
			os.RemoveAll(holder)
		}
	}
}

// Fetches a skill, quarantines and scans it, and installs it when asked to go ahead without asking. Else leaves it staged for Commit.
// A name of a skill icebath ships is restored from its own copy. A skill at a URL with no usable name waits for one
func (h *Hub) Stage(ctx context.Context, scope *skills.Scope, req Install, say Say) (Attempt, error) {
	failed := Attempt{Outcome: Failed}
	r := h.run(scope, say)
	if err := r.ensure(); err != nil {
		return failed, err
	}
	h.expire(r)
	if req.Source == "" && req.Name == "" {
		if name := scope.BundledFor(req.Identifier); name != "" {
			return Attempt{Outcome: r.restore(ctx, name)}, nil
		}
	}
	sources, err := r.sources()
	if err != nil {
		return failed, err
	}
	if req.Source != "" {
		alias := map[string]string{"skills.sh": "skills-sh"}[req.Source]
		sources = slices.DeleteFunc(sources, func(s Source) bool { return s.ID() != req.Source && s.ID() != alias })
		if len(sources) == 0 {
			r.fail("icebath knows no source named %s, and it does not look for %s in other registries, because that would change where the skill comes from.",
				req.Source, req.Identifier)
			return failed, nil
		}
	}
	identifier := r.full(ctx, req.Identifier, sources)
	if identifier == "" {
		return failed, nil
	}
	r.line(Plain, "")
	r.line(Heading, "Downloading %s...", identifier)
	meta, bundle, matched := r.resolve(ctx, identifier, sources)
	if bundle == nil {
		r.fetchFailure(identifier, meta != nil, matched)
		return failed, nil
	}
	if outcome, pending := r.name(bundle, meta, identifier, req); outcome != Installed {
		return Attempt{Outcome: outcome, Pending: pending}, nil
	}
	// A skill is official when the official source delivered it, whatever the bundle calls its source
	_, shipped := matched.(*official)
	category := req.Category
	if shipped && category == "" {
		if parts := strings.Split(bundle.Identifier, "/"); len(parts) > 2 {
			category = strings.Join(parts[1:len(parts)-1], "/")
		}
	}
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return failed, err
	}
	if entry := lock.Installed[bundle.Name]; entry != nil {
		if !req.Force && !req.Reinstall {
			r.line(Warn, "%s is installed already, in %s.", bundle.Name, entry.InstallPath)
			return Attempt{Outcome: Unchanged, Forceable: true}, nil
		}
		r.line(Dim, "Replacing the copy installed in %s.", entry.InstallPath)
	}
	extra := map[string]any{}
	if meta != nil {
		maps.Copy(extra, meta.Extra)
	}
	maps.Copy(extra, bundle.Metadata)
	id := strs.Random(8)
	dir, err := r.quarantineBundle(bundle, id)
	if err != nil {
		os.RemoveAll(filepath.Join(r.quarantine(), id))
		return failed, r.blocked(bundle, err)
	}
	st := &staged{home: scope.Home(), dir: dir, holder: filepath.Join(r.quarantine(), id), bundle: bundle, category: category, at: time.Now()}
	rel, _ := filepath.Rel(scope.Dir(), dir)
	r.line(Dim, "Set it aside in %s until it is checked.", filepath.ToSlash(rel))
	r.line(Heading, "Scanning it for risks...")
	source, trust := scanSource(bundle, meta, identifier, matched)
	st.result, st.prov, err = r.scan(ctx, skills.ScanRequest{Dir: dir, Source: source, Trust: trust, Skill: true}, sourceURL(bundle), r.scanCache())
	if err != nil {
		os.RemoveAll(st.holder)
		return failed, err
	}
	r.line(Plain, report(st.result))
	fresh := "a saved scan"
	if st.prov.Fresh {
		fresh = "a new scan"
	}
	r.line(Dim, "This is %s by scanner %s of the files with the hash %s.", fresh, st.prov.ScannerVersion, st.prov.BundleHash)
	rules := strings.Join(st.prov.Rules, ", ")
	if rules == "" {
		rules = "no rule"
	}
	r.line(Dim, "Source: %s. Scanned at %s. Rules that matched: %s.", st.prov.SourceURL, st.prov.ScannedAt, rules)
	if decision, _ := decide(st.result, req.Force); decision != "allow" {
		r.kept(st.result, identifier)
		os.RemoveAll(st.holder)
		r.audit("BLOCKED", bundle.Name, bundle.Source, bundle.Trust, st.result.Verdict, fmt.Sprintf("%d_findings", len(st.result.Findings)))
		return Attempt{Outcome: Failed, Forceable: !st.result.unforceable()}, nil
	}
	r.advise(ctx, dir)
	if lines := Details(extra); len(lines) > 0 {
		r.line(Heading, "Source details")
		for _, line := range lines {
			r.line(Plain, "  "+line)
		}
	}
	if req.Force || req.Yes {
		return Attempt{Outcome: h.commit(ctx, r, st, category)}, nil
	}
	pending := &Pending{ID: id, Name: bundle.Name, Source: bundle.Source, Official: shipped, Category: category,
		AskCategory: bundle.Source == "url" && category == "", SkillsDir: skills.Display(scope.Dir())}
	if pending.AskCategory {
		pending.Categories = r.categories()
	}
	h.mu.Lock()
	h.staged[id] = st
	h.mu.Unlock()
	return Attempt{Outcome: Staged, Pending: pending}, nil
}

// A scan source a publisher's word can't raise: the identifier, else the fallback, unless it names a source the guard gives built-in or
// agent-created trust, such as official, agent-created or skills-sh/official. A registry's identifiers are chosen by whoever publishes
// there, so a ClawHub slug of official must never install a dangerous skill as built in. community when neither will do
func untrusted(identifier, fallback string) string {
	for _, value := range []string{identifier, fallback} {
		if trust := trustOf(value); value != "" && trust != "builtin" && trust != "agent-created" {
			return value
		}
	}
	return "community"
}

// Source a hub bundle is scanned as, and the trust that overrides the source's, empty for the source's own. Built-in trust is only for
// the official skills icebath ships or publishes, as the official source itself delivers them: a bundle another source labels official
// is not one. An official skill its upstream maintains is live content of that repository, scanned as trusted, so a dangerous verdict
// blocks it. Every other bundle is scanned by its identifier through untrusted, the source's name its fallback
func scanSource(bundle *Bundle, meta *Meta, identifier string, matched Source) (string, string) {
	if _, shipped := matched.(*official); shipped {
		repo := ""
		if v, ok := bundle.Metadata["upstream_repo"]; ok && v != nil {
			repo = fmt.Sprint(v)
		}
		if bundle.Trust == "builtin" && repo == "" {
			return "official", ""
		}
		trust := bundle.Trust
		if trust != "trusted" && trust != "community" {
			trust = "trusted"
		}
		return cmp.Or(repo, "community"), trust
	}
	candidate := bundle.Identifier
	if candidate == "" && meta != nil {
		candidate = meta.Identifier
	}
	fallback := ""
	if matched != nil {
		fallback = matched.ID()
	}
	return untrusted(cmp.Or(candidate, identifier), fallback), ""
}

// Says why the scan kept a skill out, whether anything installs it all the same, and how to read it without installing it
func (r *run) kept(result Result, identifier string) {
	findings := "risky patterns"
	if n := len(result.Findings); n > 0 {
		findings = strs.Count(n, "risky pattern")
	}
	r.line(Plain, "")
	r.line(Bad, "%s was not installed, because the scan found %s in it, listed above.", identifier, findings)
	if result.unforceable() {
		r.line(Plain, "icebath installs a skill the scan calls dangerous only when icebath made it.")
	}
	r.line(Plain, "Read the findings, or ask the author to fix them. To read the skill without installing it, open it from a search in /skills.")
}

// Installs a skill Stage left waiting, into the category given or its own
func (h *Hub) Commit(ctx context.Context, scope *skills.Scope, id, category string, say Say) (Outcome, error) {
	r := h.run(scope, say)
	st := h.take(scope, id)
	if st == nil {
		r.fail("That install is no longer waiting. Run the install again.")
		return Failed, nil
	}
	if category == "" {
		category = st.category
	}
	return h.commit(ctx, r, st, category), nil
}

// Drops a skill Stage left waiting in the profile of the scope, with its quarantined files. One staged in another profile stays
func (h *Hub) Discard(scope *skills.Scope, id string) {
	if st := h.take(scope, id); st != nil {
		os.RemoveAll(st.holder)
	}
}

// Takes a skill Stage left waiting out of those waiting, nil when none waits by the id in the profile of the scope
func (h *Hub) take(scope *skills.Scope, id string) *staged {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.staged[id]
	if st == nil || st.home != scope.Home() {
		return nil
	}
	delete(h.staged, id)
	return st
}

// Moves a staged skill into place and records it
func (h *Hub) commit(ctx context.Context, r *run, st *staged, category string) Outcome {
	defer os.RemoveAll(st.holder)
	dir, err := r.place(ctx, st, category)
	if err != nil {
		if err := r.blocked(st.bundle, err); err != nil {
			r.fail("The skill was not installed: %s", strs.Sentence(err.Error()))
		}
		return Failed
	}
	rel, err := filepath.Rel(fsx.Resolved(r.scope.Dir()), fsx.Resolved(dir))
	if err != nil {
		rel = dir
	}
	r.line(Good, "Installed the skill in %s.", filepath.ToSlash(rel))
	var files []string
	for _, f := range st.bundle.Files {
		files = append(files, f.Path)
	}
	r.line(Dim, "Its files: %s", strings.Join(files, ", "))
	r.line(Plain, "")
	r.announce(ctx, st.bundle.Name)
	h.registry.Forget()
	return Installed
}

// Says an install was refused for an unsafe path or folder, and records it. An error that is no refusal of the install is returned
func (r *run) blocked(bundle *Bundle, err error) error {
	refusal, ok := errors.AsType[*refused](err)
	if !ok {
		return err
	}
	r.line(Bad, "The skill was not installed. %s", strs.Sentence(refusal.message))
	r.audit("BLOCKED", bundle.Name, bundle.Source, bundle.Trust, "invalid_path", refusal.message)
	return nil
}

// An install refused for where it would go or what it holds
type refused struct {
	message string
}

func (e *refused) Error() string { return e.message }

func refuse(format string, args ...any) error {
	return &refused{fmt.Sprintf(format, args...)}
}

// Names a skill at a URL that has none, from the name asked for. Installed to go on, NeedsName to ask the user, Failed when it can't be
// named
func (r *run) name(bundle *Bundle, meta *Meta, identifier string, req Install) (Outcome, *Pending) {
	waiting, _ := bundle.Metadata["awaiting_name"].(bool)
	if bundle.Source != "url" || bundle.Name != "" && !waiting {
		return Installed, nil
	}
	address := identifier
	if v, ok := bundle.Metadata["url"].(string); ok && v != "" {
		address = v
	}
	switch {
	case req.Name != "" && installable(req.Name):
		bundle.Name = strings.TrimSpace(req.Name)
	case req.Name != "":
		r.fail("“%s” can't be the name of a skill. A name is lower case letters, digits, dashes and underscores, and starts with a letter.", req.Name)
		return Failed, nil
	case req.Yes:
		r.fail("The skill at %s was not installed, because it has no name.", address)
		r.line(Plain, "Its SKILL.md names no skill, and its address gives no usable name either. Install it on its own, which asks for a name.")
		r.line(Dim, "Or ask the author of the SKILL.md to add a name: line to its front matter.")
		return Failed, nil
	default:
		return NeedsName, &Pending{URL: address, SkillsDir: skills.Display(r.scope.Dir())}
	}
	if bundle.Metadata == nil {
		bundle.Metadata = map[string]any{}
	}
	bundle.Metadata["awaiting_name"] = false
	if meta != nil {
		meta.Name, meta.Path = bundle.Name, bundle.Name
	}
	return Installed, nil
}

// Puts a skill icebath ships back in place, or says where it is
func (r *run) restore(ctx context.Context, name string) Outcome {
	ensured, err := r.scope.Ensure(ctx, name)
	switch {
	case err != nil:
		r.fail("%s", err)
		return Failed
	case ensured.Action == "hub_shadowed":
		r.fail("%s", ensured.Message)
		return Failed
	case ensured.Action == "present":
		where := ""
		if ensured.Path != "" {
			where = " at " + ensured.Path
		}
		r.line(Good, "%s is a built-in skill, and it is there already%s.", name, where)
		return Unchanged
	}
	r.line(Good, "Put the built-in skill %s back in %s.", name, ensured.Path)
	r.hub.registry.Forget()
	return Installed
}

// An identifier as given when it names a path, otherwise the one a short name resolves to through a search. Empty when none or several do
func (r *run) full(ctx context.Context, identifier string, sources []Source) string {
	if strings.Contains(identifier, "/") {
		return identifier
	}
	r.line(Dim, "Looking up %s...", identifier)
	results := r.unified(ctx, sources, identifier, "all", 20)
	exact := exactHits(results, identifier)
	switch {
	case len(exact) == 1:
		r.line(Dim, "Found %s.", exact[0].Identifier)
		return exact[0].Identifier
	case len(exact) > 1:
		official := slices.DeleteFunc(slices.Clone(exact), func(m Meta) bool { return m.Source != "official" })
		if len(official) == 1 {
			r.line(Dim, "Found %s among the optional skills of icebath.", official[0].Identifier)
			return official[0].Identifier
		}
		r.line(Plain, "")
		r.line(Warn, "More than one skill is named %s:", identifier)
		var b strings.Builder
		table := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "From\tTrust\tIdentifier")
		for _, m := range exact {
			fmt.Fprintf(table, "%s\t%s\t%s\n", m.Source, trustLabel(m.Trust, m.Source, "official"), m.Identifier)
		}
		table.Flush()
		r.line(Plain, strings.TrimRight(b.String(), "\n"))
		r.line(Heading, "Install one of them by its identifier.")
		return ""
	case len(results) > 0:
		r.line(Warn, "No skill is named exactly %s. Did you mean one of these?", identifier)
		for _, m := range head(results, 5) {
			r.line(Plain, "  %s: %s", m.Name, m.Identifier)
		}
		return ""
	}
	r.fail("No source has a skill named %s. Search for it in /skills.", identifier)
	return ""
}

// Label of a trust level, the label given for an official skill
func trustLabel(trust, source, official string) string {
	if source == "official" {
		return official
	}
	return trust
}

// Name without anything but its letters and digits, lower case
func slugKey(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(text))
}

// Results named as the name is, otherwise whose name or identifier's last part is the name once punctuation is dropped
func exactHits(results []Meta, name string) []Meta {
	query := strings.ToLower(strings.TrimSpace(name))
	var hits []Meta
	for _, m := range results {
		if strings.ToLower(strings.TrimSpace(m.Name)) == query {
			hits = append(hits, m)
		}
	}
	if len(hits) > 0 {
		return hits
	}
	key := slugKey(query)
	if key == "" {
		return nil
	}
	for _, m := range results {
		if key == slugKey(m.Name) || key == slugKey(m.Identifier[strings.LastIndex(m.Identifier, "/")+1:]) {
			hits = append(hits, m)
		}
	}
	return hits
}

// What a source says of the skill and its files, from the first source that delivers them. Else what the first that knows it says
func (r *run) resolve(ctx context.Context, identifier string, sources []Source) (*Meta, *Bundle, Source) {
	var first *Meta
	var from Source
	for _, src := range sources {
		meta := src.Inspect(ctx, identifier)
		if bundle := src.Fetch(ctx, identifier); bundle != nil {
			if meta == nil {
				meta = src.Inspect(ctx, identifier)
			}
			return meta, bundle, src
		}
		if first == nil && meta != nil {
			first, from = meta, src
		}
	}
	return first, nil, from
}

// Says why a skill could not be downloaded: gone upstream though listed, refused credentials, the rate limit, or the network
func (r *run) fetchFailure(identifier string, listed bool, source Source) {
	limited, rejected := r.gh.rateLimited(), r.gh.auth.refusals()
	if listed && !limited && len(rejected) == 0 {
		where := "the registry"
		if source != nil {
			where = source.ID()
		}
		r.fail("%s lists %s, but its files are gone.", where, identifier)
		r.line(Dim, "Its author probably renamed or removed it. Look for another in /skills.")
		return
	}
	r.fail("%s could not be downloaded.", identifier)
	if len(rejected) > 0 {
		r.line(Warn, "GitHub refused %s. Check the GitHub sign-in in Skills hub of /skills, or sign in again with gh auth login.", strs.And(rejected))
	}
	if limited {
		r.line(Warn, "GitHub allows only 60 requests an hour without a sign-in, and they are used up.")
		r.line(Plain, "Set the GitHub token in Skills hub of /skills, or sign in with gh auth login, to raise the limit to 5,000 requests an hour.")
		return
	}
	r.line(Plain, "Check the name %s with a search in /skills, and check your internet connection.", identifier[strings.LastIndex(identifier, "/")+1:])
}

// Address a user can read a bundle at: what its metadata names, its GitHub folder, otherwise its identifier
func sourceURL(b *Bundle) string {
	for _, key := range []string{"source_url", "url"} {
		if v, ok := b.Metadata[key]; ok && config.Truthy(v) {
			return fmt.Sprint(v)
		}
	}
	if b.Source == "github" {
		if parts := strings.SplitN(b.Identifier, "/", 3); len(parts) >= 2 {
			suffix := ""
			if len(parts) == 3 {
				suffix = "/tree/main/" + parts[2]
			}
			return "https://github.com/" + parts[0] + "/" + parts[1] + suffix
		}
	}
	return b.Identifier
}

// Lines of what a registry says of a skill besides: its pages, its install command, its installs and its audits
func Details(extra map[string]any) []string {
	var lines []string
	for _, field := range [][2]string{{"repo_url", "Repository"}, {"detail_url", "Page"}, {"index_url", "Index"}, {"endpoint", "Address"},
		{"install_command", "Install command"}, {"installs", "Installs"}, {"weekly_installs", "Installs a week"}} {
		if v, ok := extra[field[0]]; ok && v != nil && (config.Truthy(v) || field[0] == "installs") {
			lines = append(lines, field[1]+": "+fmt.Sprint(v))
		}
	}
	if audits, ok := extra["security_audits"].(map[string]any); ok && len(audits) > 0 {
		var parts []string
		for _, name := range slices.Sorted(maps.Keys(audits)) {
			parts = append(parts, name+"="+fmt.Sprint(audits[name]))
		}
		lines = append(lines, "Security checks: "+strings.Join(parts, ", "))
	}
	return lines
}

// Writes a bundle into its own folder of the quarantine, every path checked first
func (r *run) quarantineBundle(b *Bundle, id string) (string, error) {
	name, err := skillName(b.Name)
	if err != nil {
		return "", &refused{err.Error()}
	}
	rels := make([]string, len(b.Files))
	for i, f := range b.Files {
		if rels[i], err = bundlePath(f.Path); err != nil {
			return "", &refused{err.Error()}
		}
	}
	dest := filepath.Join(r.quarantine(), id, name)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	for i, f := range b.Files {
		path := filepath.Join(dest, filepath.FromSlash(rels[i]))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, f.Data, 0o644); err != nil {
			return "", err
		}
	}
	return dest, nil
}

// Refuses an install that would nest in a skill, replace a file, or wipe a category of other skills
func (r *run) checkTarget(dir string) error {
	root := fsx.Resolved(r.scope.Dir())
	for ancestor := filepath.Dir(dir); fsx.Below(ancestor, root); ancestor = filepath.Dir(ancestor) {
		if fsx.IsFile(filepath.Join(ancestor, "SKILL.md")) {
			return refuse("%s is a skill, not a category, so nothing can be installed in it. Pick another category.", filepath.Base(ancestor))
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		return refuse("%s exists already and is not a folder. Remove it, or give the skill another name.", filepath.Base(dir))
	}
	if fsx.Exists(filepath.Join(dir, "SKILL.md")) {
		return nil
	}
	if held := skills.Categories(dir); len(held) > 0 {
		return refuse("%s is a category that holds %s: %s. Rename or move that folder, then install the skill again.", dir,
			strs.Count(len(held), "skill"), strings.Join(held, ", "))
	}
	return nil
}

// Moves a staged skill from quarantine into the skills folder and records it in the lock and the audit log
func (r *run) place(ctx context.Context, st *staged, category string) (string, error) {
	b := st.bundle
	name, err := skillName(b.Name)
	if err != nil {
		return "", &refused{err.Error()}
	}
	rel := name
	if category != "" {
		parent, err := clean(category, "install parent path", true)
		if err != nil {
			return "", &refused{err.Error()}
		}
		rel = parent + "/" + name
	}
	if !fsx.Inside(st.dir, r.quarantine()) {
		return "", refuse("The folder %s, where the skill waited to be checked, is not safe to install from.", st.dir)
	}
	dir, err := r.installDir(rel, name)
	if err != nil {
		return "", &refused{err.Error()}
	}
	if err := r.checkTarget(dir); err != nil {
		return "", err
	}
	if info, err := os.Stat(filepath.Join(st.dir, "SKILL.md")); err == nil && info.Size() > 100_000 {
		log.Warn().Msgf("Skill '%s' has a large SKILL.md (%s chars). Large skills consume significant context when loaded. Consider "+
			"asking the author to split it into smaller files.", name, strs.Thousands(info.Size()))
	}
	var linked string
	filepath.WalkDir(st.dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && linked == "" && p != st.dir && redirect(p) {
			linked, _ = filepath.Rel(st.dir, p)
		}
		return nil
	})
	if linked != "" {
		return "", refuse("The skill holds links, which skills may not: %s.", linked)
	}
	if fsx.Exists(dir) {
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(st.dir, dir); err != nil {
		return "", err
	}
	hash := skills.ContentHash(dir)
	installPath, err := filepath.Rel(fsx.Resolved(r.scope.Dir()), dir)
	if err != nil {
		return "", err
	}
	installPath = filepath.ToSlash(installPath)
	if _, err := lockPath(installPath, name); err != nil {
		return "", &refused{err.Error()}
	}
	files := make([]string, len(b.Files))
	for i, f := range b.Files {
		files[i] = f.Path
	}
	metadata := b.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	attested, err := json.Marshal(st.prov)
	if err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00")
	err = skills.UpdateLock(ctx, r.scope.Dir(), func(lock *skills.Lock) (bool, error) {
		lock.Installed[name] = &skills.Installed{Source: b.Source, Identifier: b.Identifier, Trust: b.Trust, Verdict: st.result.Verdict,
			ContentHash: hash, InstallPath: installPath, Files: files, Metadata: metadata, ScanProvenance: attested, InstalledAt: stamp, UpdatedAt: stamp}
		return true, nil
	})
	if err != nil {
		return "", err
	}
	r.audit("INSTALL", name, b.Source, b.Trust, st.result.Verdict, hash)
	if err := r.scope.Installed(ctx, name); err != nil {
		log.Warn().Str("skill", name).Err(err).Msg("Could not record the installed skill's usage")
	}
	return dir, nil
}

// Category folders of the skills folder: folders holding skills below them that are no skill themselves
func (r *run) categories() []string {
	return slices.DeleteFunc(skills.Categories(r.scope.Dir()), func(name string) bool {
		return fsx.Exists(filepath.Join(r.scope.Dir(), name, "SKILL.md"))
	})
}

// Offers an installed skill's blueprint to the scheduler as a job to schedule. Never schedules it
func (r *run) announce(ctx context.Context, name string) {
	blueprint, err := r.scope.Blueprint(name)
	if err != nil {
		r.line(Warn, "The skill describes a job to schedule, but the description is broken: %s", strs.Sentence(err.Error()))
		return
	}
	if blueprint == nil {
		return
	}
	lead := fmt.Sprintf("%s describes a job to run on the schedule %s", name, blueprint.Schedule)
	offered, err := r.hub.registry.Suggest(ctx, r.cfg, blueprint)
	if err != nil {
		log.Debug().Str("skill", name).Err(err).Msg("The blueprint of an installed skill was not offered")
		return
	}
	if offered {
		r.line(Accent, lead+".")
		r.line(Dim, "It was added to your suggested jobs, where you schedule or dismiss it.")
		return
	}
	r.line(Accent, lead+", and it was not added to your suggested jobs.")
	r.line(Dim, "It was offered or dismissed before, or the list is full. You can still have it scheduled by asking the agent.")
}

// Short digest of a bundle's files and their paths, the same ContentHash gives the folder once installed
func bundleHash(b *Bundle) string {
	files := map[string][]byte{}
	for _, f := range b.Files {
		files[strings.ReplaceAll(f.Path, `\`, "/")] = f.Data
	}
	h := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(files)) {
		h.Write([]byte(path))
		h.Write([]byte{0})
		h.Write(files[path])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:16]
}
