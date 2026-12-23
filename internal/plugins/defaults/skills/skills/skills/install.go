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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Outcome represents the result of a hub install or staging operation.
type Outcome int

const (
	// Nothing changed (for example, the skill is already installed).
	Unchanged Outcome = iota
	Installed
	// Fetched and scanned; awaiting user confirmation.
	Staged
	// URL-based skill has no usable name and requires user input.
	NeedsName
	Failed
)

// Install specifies parameters for installing a skill.
type Install struct {
	// Identifier is a skill identifier, short name, or SKILL.md URL.
	Identifier string
	// Category is the target category subdirectory, or empty to use the source default.
	Category string
	// Name overrides the skill name for URL-based installs.
	Name string
	// Force overwrites an existing install and bypasses caution verdicts
	// (dangerous community/trusted skills remain blocked) without prompting.
	Force bool
	// Yes skips confirmation prompts.
	Yes bool
	// Source pins resolution to a specific registry ID (used during updates); empty searches all registries.
	Source string
	// Reinstall overwrites an existing install while still enforcing scan verdicts.
	Reinstall bool
}

// Attempt describes the result of Stage, including any pending confirmation
// details and whether Force or Reinstall can retry.
type Attempt struct {
	Outcome   Outcome
	Pending   *Pending
	Forceable bool
}

// Pending stores user-prompt details for a staged or unnamed skill install.
type Pending struct {
	ID     string
	Name   string
	Source string
	// Official is true for skills bundled with icebath.
	Official bool
	// AskCategory is true when the user should select a category (e.g., URL installs without one).
	AskCategory bool
	Categories  []string
	// Category is the default target category.
	Category string
	// SkillsDir is the display path of the skills directory.
	SkillsDir string
	// URL is the source URL when a skill needs a name.
	URL string
}

// staged tracks a quarantined and scanned skill awaiting Commit.
type staged struct {
	home string
	// Skill directory inside quarantine and its staging parent directory.
	dir, holder string
	bundle      *Bundle
	result      Result
	prov        provenance
	category    string
	at          time.Time
}

// stagedTTL is how long staged installs remain valid before cleanup.
const stagedTTL = time.Hour

// expire removes expired staged installs and orphaned quarantine directories from earlier runs.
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

// Stage fetches, quarantines, and scans a skill, installing immediately if Yes/Force is set or staging it for Commit.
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
			r.fail("Unknown source %q. icebath will not fall back to other registries for %s.",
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
	// Treat a skill as official only when delivered by the official source.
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
			r.line(Warn, "%s is already installed at %s.", bundle.Name, entry.InstallPath)
			return Attempt{Outcome: Unchanged, Forceable: true}, nil
		}
		r.line(Detail, "Replacing existing installation at %s.", entry.InstallPath)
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
	r.line(Detail, "Quarantined in %s for scanning.", filepath.ToSlash(rel))
	r.line(Heading, "Scanning for risks...")
	source, trust := scanSource(bundle, meta, identifier, matched)
	st.result, st.prov, err = r.scan(ctx, skills.ScanRequest{Dir: dir, Source: source, Trust: trust, Skill: true}, sourceURL(bundle), r.scanCache())
	if err != nil {
		os.RemoveAll(st.holder)
		return failed, err
	}
	r.line(Plain, report(st.result))
	fresh := "cached scan"
	if st.prov.Fresh {
		fresh = "fresh scan"
	}
	r.line(Detail, "Result: %s by %s (bundle hash %s).", fresh, st.prov.ScannerVersion, st.prov.BundleHash)
	rules := strings.Join(st.prov.Rules, ", ")
	if rules == "" {
		rules = "none"
	}
	r.line(Detail, "Source: %s. Scanned at %s. Matched rules: %s.", st.prov.SourceURL, st.prov.ScannedAt, rules)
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

// untrusted returns a scan source string that cannot elevate trust above community
// (ignoring publisher-chosen builtin or agent-created names).
func untrusted(identifier, fallback string) string {
	for _, value := range []string{identifier, fallback} {
		if trust := trustOf(value); value != "" && trust != "builtin" && trust != "agent-created" {
			return value
		}
	}
	return "community"
}

// scanSource determines the scan source and trust override for a bundle;
// builtin trust applies only to official bundles without an upstream repo.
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

// kept explains why a skill failed the scan and how to inspect it safely.
func (r *run) kept(result Result, identifier string) {
	findings := "risky patterns"
	if n := len(result.Findings); n > 0 {
		findings = strs.Count(n, "risky pattern")
	}
	r.line(Plain, "")
	r.line(Bad, "%s was not installed because the scan found %s (listed above).", identifier, findings)
	if result.unforceable() {
		r.line(Plain, "icebath only installs skills rated dangerous if they are built-in.")
	}
	r.line(Plain, "Review the findings or ask the author to fix them. You can still inspect the skill from a search in /skills without installing.")
}

// Commit installs a previously staged skill into the given or staged category.
func (h *Hub) Commit(ctx context.Context, scope *skills.Scope, id, category string, say Say) (Outcome, error) {
	r := h.run(scope, say)
	st := h.take(scope, id)
	if st == nil {
		r.fail("That staged install has expired. Run the install again.")
		return Failed, nil
	}
	if category == "" {
		category = st.category
	}
	return h.commit(ctx, r, st, category), nil
}

// Discard removes a staged install and its quarantined files for the given scope.
func (h *Hub) Discard(scope *skills.Scope, id string) {
	if st := h.take(scope, id); st != nil {
		os.RemoveAll(st.holder)
	}
}

// take removes and returns a staged install matching id and scope home.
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

// commit moves a staged skill from quarantine into the skills directory and updates lock/audit records.
func (h *Hub) commit(ctx context.Context, r *run, st *staged, category string) Outcome {
	defer os.RemoveAll(st.holder)
	dir, err := r.place(ctx, st, category)
	if err != nil {
		if err := r.blocked(st.bundle, err); err != nil {
			r.fail("Installation failed: %s", strs.Sentence(err.Error()))
		}
		return Failed
	}
	rel, err := filepath.Rel(fsx.Resolved(r.scope.Dir()), fsx.Resolved(dir))
	if err != nil {
		rel = dir
	}
	r.line(Good, "Installed skill to %s.", filepath.ToSlash(rel))
	var files []string
	for _, f := range st.bundle.Files {
		files = append(files, f.Path)
	}
	r.line(Detail, "Files: %s", strings.Join(files, ", "))
	r.line(Plain, "")
	r.announce(ctx, st.bundle.Name)
	h.registry.Forget()
	return Installed
}

// blocked reports and audits an install rejected for unsafe paths or directories, returning non-refusal errors unchanged.
func (r *run) blocked(bundle *Bundle, err error) error {
	refusal, ok := errors.AsType[*refused](err)
	if !ok {
		return err
	}
	r.line(Bad, "Skill not installed. %s", strs.Sentence(refusal.message))
	r.audit("BLOCKED", bundle.Name, bundle.Source, bundle.Trust, "invalid_path", refusal.message)
	return nil
}

// refused represents an install rejected due to invalid paths or targets.
type refused struct {
	message string
}

func (e *refused) Error() string { return e.message }

func refuse(format string, args ...any) error {
	return &refused{fmt.Sprintf(format, args...)}
}

// name resolves or validates the skill name for URL installs, returning NeedsName if user input is needed.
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
		r.fail("%q is not a valid skill name. Use lowercase letters, digits, dashes, and underscores, starting with a letter.", req.Name)
		return Failed, nil
	case req.Yes:
		r.fail("Skill at %s was not installed because it has no name.", address)
		r.line(Plain, "Its SKILL.md has no name field and the URL provides no usable name. Install it again with a name for it, such as "+
			"/skills install "+address+" --name <name>.")
		r.line(Detail, "Or ask the author of SKILL.md to add a name field to its frontmatter.")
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

// restore restores a bundled built-in skill if missing.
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
		r.line(Good, "%s is a built-in skill and is already present%s.", name, where)
		return Unchanged
	}
	r.line(Good, "Restored built-in skill %s to %s.", name, ensured.Path)
	r.hub.registry.Forget()
	return Installed
}

// full resolves a short skill name to a unique identifier via search.
func (r *run) full(ctx context.Context, identifier string, sources []Source) string {
	if strings.Contains(identifier, "/") {
		return identifier
	}
	r.line(Detail, "Looking up %s...", identifier)
	results := r.unified(ctx, sources, identifier, "all", 20)
	exact := exactHits(results, identifier)
	switch {
	case len(exact) == 1:
		r.line(Detail, "Found %s.", exact[0].Identifier)
		return exact[0].Identifier
	case len(exact) > 1:
		official := slices.DeleteFunc(slices.Clone(exact), func(m Meta) bool { return m.Source != "official" })
		if len(official) == 1 {
			r.line(Detail, "Found %s among optional icebath skills.", official[0].Identifier)
			return official[0].Identifier
		}
		r.line(Plain, "")
		r.line(Warn, "Multiple skills match %s:", identifier)
		var b strings.Builder
		table := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "From\tTrust\tIdentifier")
		for _, m := range exact {
			fmt.Fprintf(table, "%s\t%s\t%s\n", m.Source, trustLabel(m.Trust, m.Source, "official"), m.Identifier)
		}
		table.Flush()
		r.line(Plain, strings.TrimRight(b.String(), "\n"))
		r.line(Heading, "Install one of them by its full identifier.")
		return ""
	case len(results) > 0:
		r.line(Warn, "No exact match for %s. Similar skills:", identifier)
		for _, m := range head(results, 5) {
			r.line(Plain, "  %s: %s", m.Name, m.Identifier)
		}
		return ""
	}
	r.fail("No skill named %s found. Search for it in /skills.", identifier)
	return ""
}

// trustLabel returns official for official skills, or trust otherwise.
func trustLabel(trust, source, official string) string {
	if source == "official" {
		return official
	}
	return trust
}

// slugKey strips non-alphanumeric characters and lowercases text.
func slugKey(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(text))
}

// exactHits returns results matching name exactly, or matching normalized slug keys.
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

// resolve queries sources in order, returning metadata and bundle from the first source that succeeds.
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

// fetchFailure reports why a skill download failed.
func (r *run) fetchFailure(identifier string, listed bool, source Source) {
	limited, rejected := r.gh.rateLimited(), r.gh.auth.refusals()
	if listed && !limited && len(rejected) == 0 {
		where := "the registry"
		if source != nil {
			where = source.ID()
		}
		r.fail("%s lists %s, but its files are unavailable.", where, identifier)
		r.line(Detail, "The author may have renamed or removed it. Search for alternatives with /skills search.")
		return
	}
	r.fail("Failed to download %s.", identifier)
	if len(rejected) > 0 {
		r.line(Warn, "GitHub rejected %s. Check your GitHub login in Skills hub (/skills) or re-authenticate with gh auth login.", strs.And(rejected))
	}
	if limited {
		r.line(Warn, "Unauthenticated GitHub API rate limit (60 requests/hour) exhausted.")
		r.line(Plain, "Configure a GitHub token in Skills hub (/skills) or run gh auth login to raise the limit to 5,000 requests/hour.")
		return
	}
	r.line(Plain, "Verify %s with a search in /skills and check your internet connection.", identifier[strings.LastIndex(identifier, "/")+1:])
}

// sourceURL returns the human-readable source URL for a bundle.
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

// Details formats extra registry metadata lines for display.
func Details(extra map[string]any) []string {
	var lines []string
	for _, field := range [][2]string{{"repo_url", "Repository"}, {"detail_url", "Page"}, {"index_url", "Index"}, {"endpoint", "Address"},
		{"install_command", "Install command"}, {"installs", "Installs"}, {"weekly_installs", "Weekly installs"}} {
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

// quarantineBundle validates paths and writes bundle files into a quarantine directory.
func (r *run) quarantineBundle(b *Bundle, id string) (string, error) {
	name, err := skillName(b.Name)
	if err != nil {
		return "", &refused{err.Error()}
	}
	if why := oversized(len(b.Files), b.size()); why != "" {
		return "", refuse("%s cannot be installed because %s.", name, why)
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

// checkTarget verifies dir does not nest inside an existing skill, collide with a file, or overwrite a category directory.
func (r *run) checkTarget(dir string) error {
	root := fsx.Resolved(r.scope.Dir())
	for ancestor := filepath.Dir(dir); fsx.Below(ancestor, root); ancestor = filepath.Dir(ancestor) {
		if fsx.IsFile(filepath.Join(ancestor, "SKILL.md")) {
			return refuse("%s is a skill, not a category. Choose another category.", filepath.Base(ancestor))
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		return refuse("%s already exists and is not a directory. Remove it or pick another skill name.", filepath.Base(dir))
	}
	if fsx.Exists(filepath.Join(dir, "SKILL.md")) {
		return nil
	}
	if held := skills.Categories(dir); len(held) > 0 {
		return refuse("%s is a category containing %s (%s). Rename or move that directory before installing.", dir,
			strs.Count(len(held), "skill"), strings.Join(held, ", "))
	}
	return nil
}

// place validates and moves a staged skill from quarantine into the skills directory and updates lock/audit records.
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
		return "", refuse("Staging directory %s is outside quarantine.", st.dir)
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
		return "", refuse("Skill contains symlinks, which are not allowed: %s.", linked)
	}
	// Installs the skill under the lockfile write lock so the locked-skills seal recognizes it as an authorized change.
	ctx, done, err := r.scope.Writing(ctx)
	if err != nil {
		return "", err
	}
	defer done(dir)
	if fsx.Exists(dir) {
		if err := fsx.RemoveTree(dir); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	// The skill's files reach the disk as one batch before the folder is renamed into place, and the rename before the hub lock names
	// them. A crash leaves the folder whole in quarantine, or whole in place without a lock entry, never with an empty or cut file.
	if err := durable(ctx, r.quarantine(), st.dir); err != nil {
		return "", err
	}
	if err := os.Rename(st.dir, dir); err != nil {
		return "", err
	}
	if err := fsx.Durable(ctx, fsx.Resolved(r.scope.Dir()), []string{dir}); err != nil {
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
	err = r.scope.UpdateLock(ctx, func(lock *skills.Lock) (bool, error) {
		lock.Installed[name] = &skills.Installed{Source: b.Source, Identifier: b.Identifier, Trust: b.Trust, Verdict: st.result.Verdict,
			ContentHash: hash, InstallPath: installPath, Files: files, Metadata: metadata, ScanProvenance: attested, InstalledAt: stamp, UpdatedAt: stamp}
		return true, nil
	})
	if err != nil {
		return "", err
	}
	r.audit("INSTALL", name, b.Source, b.Trust, st.result.Verdict, hash)
	if err := r.scope.Installed(ctx, name); err != nil {
		log.Warn().Str("skill", name).Err(err).Msg("Failed to record usage for installed skill")
	}
	return dir, nil
}

// durable makes every file and folder under dir, and every folder from dir up to root, durable in one step.
func durable(ctx context.Context, root, dir string) error {
	var paths []string
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, p)
		return nil
	}); err != nil {
		return err
	}
	return fsx.Durable(ctx, root, paths)
}

// categories returns existing category directories that are not skills themselves.
func (r *run) categories() []string {
	return slices.DeleteFunc(skills.Categories(r.scope.Dir()), func(name string) bool {
		return fsx.Exists(filepath.Join(r.scope.Dir(), name, "SKILL.md"))
	})
}

// announce suggests any schedule blueprint in the installed skill without scheduling it.
func (r *run) announce(ctx context.Context, name string) {
	blueprint, err := r.scope.Blueprint(name)
	if err != nil {
		r.line(Warn, "Skill defines a schedule blueprint, but it is invalid: %s", strs.Sentence(err.Error()))
		return
	}
	if blueprint == nil {
		return
	}
	lead := fmt.Sprintf("%s defines a job scheduled for %s", name, blueprint.Schedule)
	offered, err := r.hub.registry.Suggest(ctx, r.cfg, blueprint)
	if err != nil {
		log.Debug().Str("skill", name).Err(err).Msg("Failed to suggest blueprint for installed skill")
		return
	}
	if offered {
		r.line(Note, lead+".")
		r.line(Detail, "Added to suggested jobs where you can schedule or dismiss it.")
		return
	}
	r.line(Note, lead+", but it was not added to suggested jobs.")
	r.line(Detail, "It may have been suggested or dismissed before, or the list is full. Ask the agent to schedule it directly.")
}

// bundleHash returns a short SHA-256 digest matching ContentHash for the installed directory.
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
