package skills

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Search returns deduplicated skill matches ordered by trust level, caching recent queries.
func (h *Hub) Search(ctx context.Context, scope *skills.Scope, query, filter string, limit int) ([]Meta, error) {
	r := h.run(scope, nil)
	sources, err := r.sources()
	if err != nil {
		return nil, err
	}
	list, _, err := h.list(ctx, listKey(r, sources, "search", filter, query), func() *gathered {
		return r.searched(ctx, sources, query, filter)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(head(list.skills, limit)), nil
}

// Browse returns a paginated list of skills matching filter, invoking done as each source completes. With sample set, each source
// contributes a smaller sample instead of its full list.
func (h *Hub) Browse(ctx context.Context, scope *skills.Scope, page, size int, filter string, sample bool, done func(source string, n int)) (Page, error) {
	r := h.run(scope, nil)
	sources, err := r.sources()
	if err != nil {
		return Page{}, err
	}
	kind := "browse"
	if sample {
		kind = "browse-sample"
	}
	list, asked, err := h.list(ctx, listKey(r, sources, kind, filter, ""), func() *gathered {
		return r.browsed(ctx, sources, filter, sample, done)
	})
	if err != nil {
		return Page{}, err
	}
	if !asked && done != nil {
		for _, c := range list.counts {
			done(c.Source, c.N)
		}
	}
	return list.page(page, size), nil
}

// InstalledIDs returns the identifiers of all hub-installed skills in scope, including canonical ClawHub IDs.
func (h *Hub) InstalledIDs(scope *skills.Scope) map[string]bool {
	out := map[string]bool{}
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return out
	}
	for _, entry := range lock.Installed {
		if entry == nil || entry.Identifier == "" {
			continue
		}
		out[entry.Identifier] = true
		if card, ok := clawhubCard(entry.Identifier); ok && entry.Source == "clawhub" {
			out[card] = true
		}
	}
	return out
}

// Inspect returns metadata and the SKILL.md body preview for identifier without installing it.
func (h *Hub) Inspect(ctx context.Context, scope *skills.Scope, identifier string, say Say) (*Meta, string, error) {
	r := h.run(scope, say)
	sources, err := r.sources()
	if err != nil {
		return nil, "", err
	}
	if identifier = r.full(ctx, identifier, sources); identifier == "" {
		return nil, "", nil
	}
	meta, bundle, _ := r.resolve(ctx, identifier, sources)
	if meta == nil {
		r.fail("No source has %s. Search for it with /skills search.", identifier)
		return nil, "", nil
	}
	return meta, preview(bundle), nil
}

// preview returns the SKILL.md body below frontmatter, or empty if unavailable.
func preview(b *Bundle) string {
	if b == nil {
		return ""
	}
	data, ok := b.file("SKILL.md")
	if !ok {
		return ""
	}
	// Front matter fields are already shown on the skill detail header.
	_, body := skills.Parse(strings.ToValidUTF8(string(data), "\uFFFD"))
	return strings.Trim(body, "\n")
}

// Check describes the update status of an installed hub skill.
type Check struct {
	Name, Identifier, Source string
	// up_to_date, update_available, unavailable, orphaned, or invalid_install.
	Status string
	// Content digests for the installed copy and the upstream source.
	Current, Latest string
}

// names returns sorted skill names from lock.
func names(lock *skills.Lock) []string {
	return slices.Sorted(maps.Keys(lock.Installed))
}

// Check checks installed hub skills (or only name if non-empty) against their originating sources.
func (h *Hub) Check(ctx context.Context, scope *skills.Scope, name string) ([]Check, error) {
	checks, err := h.run(scope, nil).check(ctx, name)
	return checks, err
}

func (r *run) check(ctx context.Context, name string) ([]Check, error) {
	lock, err := skills.ReadLock(r.scope.Dir())
	if err != nil {
		return nil, err
	}
	sources, err := r.sources()
	if err != nil {
		return nil, err
	}
	var out []Check
	// Row indices to query against upstream sources, mapped to their lockfile entries.
	asking := map[int]*skills.Installed{}
	for _, entryName := range names(lock) {
		if name != "" && entryName != name {
			continue
		}
		entry := lock.Installed[entryName]
		if entry == nil {
			continue
		}
		row := Check{Name: entryName, Identifier: entry.Identifier, Source: entry.Source}
		dir, err := r.installDir(entry.InstallPath, cmp.Or(entryName, "skill"))
		switch {
		case err != nil:
			row.Status = "invalid_install"
		case !fsx.IsDir(dir):
			row.Status = "orphaned"
		default:
			asking[len(out)] = entry
		}
		out = append(out, row)
	}
	// Query sources concurrently while preserving the sorted row order.
	slots := make(chan struct{}, checkers)
	var wg sync.WaitGroup
	for at, entry := range asking {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			r.checkOne(ctx, &out[at], entry, sources)
		})
	}
	wg.Wait()
	return out, nil
}

// checkers limits concurrent update-check queries.
const checkers = 8

// checkOne compares an installed skill against its originating source by revision or content digest.
func (r *run) checkOne(ctx context.Context, row *Check, entry *skills.Installed, sources []Source) {
	alias := map[string]string{"skills.sh": "skills-sh"}[row.Source]
	matching := slices.DeleteFunc(slices.Clone(sources), func(s Source) bool { return s.ID() != row.Source && s.ID() != alias })
	recorded := ""
	if v, ok := entry.Metadata["source_revision"]; ok && v != nil {
		recorded = fmt.Sprint(v)
	}
	if recorded != "" && slices.ContainsFunc(matching, func(s Source) bool { return s.Revision(ctx, row.Identifier) == recorded }) {
		row.Status, row.Current, row.Latest = "up_to_date", entry.ContentHash, entry.ContentHash
		return
	}
	var bundle *Bundle
	for _, src := range matching {
		if bundle = src.Fetch(ctx, row.Identifier); bundle != nil {
			break
		}
	}
	if bundle == nil {
		row.Status = "unavailable"
		return
	}
	row.Current, row.Latest = entry.ContentHash, bundleHash(bundle)
	row.Status = "update_available"
	if row.Current == row.Latest {
		row.Status = "up_to_date"
	}
}

// edited reports whether an installed skill directory has been modified since installation.
func (r *run) edited(entry *skills.Installed) bool {
	dir := filepath.Join(r.scope.Dir(), filepath.FromSlash(entry.InstallPath))
	return entry.ContentHash != "" && fsx.IsDir(dir) && skills.ContentHash(dir) != entry.ContentHash
}

// Update updates outdated hub skills (or only name), skipping locally modified skills unless force is true.
func (h *Hub) Update(ctx context.Context, scope *skills.Scope, name string, force bool, say Say) (bool, error) {
	r := h.run(scope, say)
	checks, err := r.check(ctx, name)
	if err != nil {
		return false, err
	}
	updates := slices.DeleteFunc(checks, func(c Check) bool { return c.Status != "update_available" })
	if len(updates) == 0 {
		r.line(Good, "All hub skills are up to date.")
		return true, nil
	}
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return false, err
	}
	var skipped, failed []string
	for _, c := range updates {
		category := ""
		if entry := lock.Installed[c.Name]; entry != nil {
			if parent := path.Dir(path.Clean(entry.InstallPath)); parent != "." {
				category = parent
			}
			if !force && r.edited(entry) {
				skipped = append(skipped, c.Name)
				r.line(Warn, "Skipped %s because local edits would be overwritten.", c.Name)
				continue
			}
		}
		r.line(Heading, "Updating %s...", c.Name)
		// Reinstall replaces the existing copy only if the security scan passes.
		attempt, err := h.Stage(ctx, scope, Install{Identifier: c.Identifier, Category: category, Reinstall: true, Yes: true, Source: c.Source}, say)
		if err != nil {
			return false, err
		}
		if attempt.Outcome == Failed {
			failed = append(failed, c.Name)
		}
	}
	if updated := len(updates) - len(skipped) - len(failed); updated > 0 {
		r.line(Good, "Updated %s.", strs.Count(updated, "skill"))
	}
	if len(skipped) > 0 {
		slices.Sort(skipped)
		r.line(Detail, "Preserved local edits in %s: %s.", strs.Count(len(skipped), "skill"), strings.Join(skipped, ", "))
		r.line(Detail, "Run /skills update --force to overwrite them.")
	}
	if len(failed) > 0 {
		slices.Sort(failed)
		r.line(Bad, "Failed to update: %s.", strings.Join(failed, ", "))
		return false, nil
	}
	return true, nil
}

// Audit re-scans installed hub skills (or only name), optionally running the Python deep scan.
func (h *Hub) Audit(ctx context.Context, scope *skills.Scope, name string, deep bool, say Say) (bool, error) {
	r := h.run(scope, say)
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return false, err
	}
	if len(lock.Installed) == 0 {
		r.line(Detail, "No hub skills installed to scan.")
		return true, nil
	}
	targets := slices.DeleteFunc(names(lock), func(n string) bool { return name != "" && n != name || lock.Installed[n] == nil })
	if len(targets) == 0 {
		r.fail("%s is not a hub-installed skill and cannot be audited.", name)
		return false, nil
	}
	r.line(Heading, "Scanning %s for risks...", strs.Count(len(targets), "skill"))
	for _, n := range targets {
		entry := lock.Installed[n]
		// Skip paths escaping the skills directory (already flagged by Check).
		dir, err := r.installDir(entry.InstallPath, n)
		if err != nil {
			r.line(Warn, "%s was not scanned. %s", n, strs.Full(err.Error()))
			continue
		}
		if !fsx.Exists(dir) {
			r.line(Warn, "Directory missing for %s: %s", n, entry.InstallPath)
			continue
		}
		// Never allow publisher-chosen identifiers to elevate scan trust.
		result, _, err := r.scan(ctx, skills.ScanRequest{Dir: dir, Source: untrusted(entry.Identifier, entry.Source), Skill: true}, "", "")
		if err != nil {
			r.fail("Failed to scan %s: %s", n, strs.Sentence(err.Error()))
			continue
		}
		r.line(Plain, report(result))
		if deep {
			r.line(Plain, deepReport(deepScan(dir), n))
		}
		r.line(Plain, "")
	}
	return true, nil
}

// Uninstall removes a hub-installed skill and its lockfile entry.
func (h *Hub) Uninstall(ctx context.Context, scope *skills.Scope, name string) (bool, string, error) {
	r := h.run(scope, nil)
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return false, "", err
	}
	entry := lock.Installed[name]
	if entry == nil {
		return false, fmt.Sprintf("%s is not a hub-installed skill (it may be built-in).", name), nil
	}
	// If the install path is unsafe, remove only the lockfile entry and leave files intact.
	dir, invalid := r.installDir(entry.InstallPath, name)
	// Removes the skill folder under the lockfile write lock so the locked-skills seal records it as an authorized change.
	ctx, done, err := scope.Writing(ctx)
	if err != nil {
		return false, "", err
	}
	if invalid == nil {
		defer done(dir)
	} else {
		defer done()
	}
	if invalid == nil && fsx.Exists(dir) {
		if err := fsx.RemoveTree(dir); err != nil {
			return false, "", err
		}
	}
	err = scope.UpdateLock(ctx, func(lock *skills.Lock) (bool, error) {
		delete(lock.Installed, name)
		return true, nil
	})
	if err != nil {
		return false, "", err
	}
	r.audit("UNINSTALL", name, entry.Source, entry.Trust, "n/a", "user_request")
	h.registry.Forget()
	if invalid != nil {
		return true, fmt.Sprintf("Removed lockfile record for %s without deleting files. %s", name, strs.Full(invalid.Error())), nil
	}
	return true, fmt.Sprintf("Uninstalled %s from %s.", name, entry.InstallPath), nil
}

// Tap identifies a user-configured GitHub skill repository.
type Tap struct {
	Repo string
	Path string
}

// Taps returns the user's configured taps in order.
func (h *Hub) Taps(scope *skills.Scope) ([]Tap, error) {
	taps, err := h.run(scope, nil).taps()
	var out []Tap
	for _, t := range taps {
		out = append(out, Tap{Repo: t.Repo, Path: t.Path})
	}
	return out, err
}

// Tap adds, updates, or removes a GitHub tap repository, returning false if nothing changed.
func (h *Hub) Tap(ctx context.Context, scope *skills.Scope, repo, path string, remove bool) (bool, error) {
	r := h.run(scope, nil)
	if err := r.ensure(); err != nil {
		return false, err
	}
	// Invalidate cached browse/search lists since available taps changed.
	defer h.forgetLists()
	if remove {
		return r.removeTap(ctx, repo)
	}
	folder, err := tapFolder(path)
	if err != nil {
		return false, err
	}
	return r.addTap(ctx, repo, folder)
}

// Trust sets or clears project trust for path and prints the resulting state.
func (h *Hub) Trust(scope *skills.Scope, path string, trust bool, say Say) (skills.Trust, bool) {
	r := h.run(scope, say)
	result, err := scope.SetTrusted(path, trust)
	if err != nil {
		r.line(Plain, err.Error())
		return result, false
	}
	switch {
	case !trust && !result.Changed:
		r.line(Plain, "%s was not trusted, so nothing changed.", result.Root)
		return result, true
	case !trust:
		r.line(Good, "Removed trust for %s.", result.Root)
		r.line(Plain, "icebath will no longer load skills from this project's directory.")
		return result, true
	case result.Changed:
		r.line(Good, "Trusted %s.", result.Root)
	default:
		r.line(Plain, "%s is already trusted.", result.Root)
	}
	if result.Skills > 0 {
		r.line(Plain, "The project's %s load in sessions started there, taking precedence over profile skills.", strs.Count(result.Skills, "skill"))
	} else {
		r.line(Plain, "The project has no skills yet. Add them under %s.", strings.Join(skills.ProjectSkillDirs(), " or "))
	}
	return result, true
}

// SnapshotSkill records an installed hub skill in an exported snapshot.
type SnapshotSkill struct {
	Name       string `json:"name"`
	Source     string `json:"source"`
	Identifier string `json:"identifier"`
	Category   string `json:"category"`
}

// Snapshot captures installed hub skills and taps for re-installation elsewhere.
type Snapshot struct {
	Version    string          `json:"icebath_version"`
	ExportedAt string          `json:"exported_at"`
	Skills     []SnapshotSkill `json:"skills"`
	Taps       []SnapshotTap   `json:"taps"`
}

type SnapshotTap struct {
	Repo string `json:"repo"`
	Path string `json:"path,omitempty"`
}

// Export builds a Snapshot of installed hub skills and taps.
func (h *Hub) Export(scope *skills.Scope) (Snapshot, error) {
	r := h.run(scope, nil)
	lock, err := skills.ReadLock(scope.Dir())
	if err != nil {
		return Snapshot{}, err
	}
	taps, err := r.taps()
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{Version: provider.Version(), ExportedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00"), Skills: []SnapshotSkill{},
		Taps: []SnapshotTap{}}
	for _, n := range names(lock) {
		entry := lock.Installed[n]
		if entry == nil {
			continue
		}
		category := ""
		if strings.Contains(entry.InstallPath, "/") {
			category = path.Dir(path.Clean(entry.InstallPath))
		}
		out.Skills = append(out.Skills, SnapshotSkill{Name: n, Source: entry.Source, Identifier: entry.Identifier, Category: category})
	}
	for _, t := range taps {
		out.Taps = append(out.Taps, SnapshotTap{Repo: t.Repo, Path: t.Path})
	}
	return out, nil
}

// ReadSnapshot parses a JSON snapshot payload, stripping any UTF-8 BOM.
func ReadSnapshot(data []byte) (Snapshot, error) {
	var out Snapshot
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\uFEFF")), &out); err != nil {
		return Snapshot{}, err
	}
	return out, nil
}

// Imported reports what a snapshot import changed.
type Imported struct {
	// Taps added and listed skills installed.
	Taps, Installed int
	// Names of listed skills that failed to install.
	Failed []string
	// Installs staged for confirmation or waiting for a name.
	Pending []*Pending
}

// Import adds the taps a snapshot lists and installs its skills, reporting progress through say. Without yes, installs that need
// confirmation are staged and returned in Imported.Pending for Commit or Discard.
func (h *Hub) Import(ctx context.Context, scope *skills.Scope, data []byte, force, yes bool, say Say) (Imported, error) {
	if !utf8.Valid(data) {
		return Imported{}, errors.New("The snapshot is not valid UTF-8 text.")
	}
	snap, err := ReadSnapshot(data)
	if err != nil {
		return Imported{}, errors.New("The snapshot is not valid JSON. Export a new one and try again.")
	}
	r := h.run(scope, say)
	var out Imported
	for _, tap := range snap.Taps {
		if tap.Repo == "" {
			continue
		}
		if _, err := h.Tap(ctx, scope, tap.Repo, tap.Path, false); err != nil {
			return out, fmt.Errorf("Failed to add the skill tap %s: %s", tap.Repo, strs.Sentence(err.Error()))
		}
		out.Taps++
	}
	if out.Taps > 0 {
		r.line(Detail, "Added %s.", strs.Count(out.Taps, "skill tap"))
	}
	if len(snap.Skills) == 0 {
		r.line(Detail, "The snapshot does not list any skills to install.")
		return out, nil
	}
	r.line(Heading, "Installing %s from the snapshot...", strs.Count(len(snap.Skills), "skill"))
	for _, skill := range snap.Skills {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if skill.Identifier == "" {
			r.line(Warn, "Skipped %s, which has no identifier.", cmp.Or(skill.Name, "a skill without a name"))
			continue
		}
		label := cmp.Or(skill.Name, skill.Identifier)
		r.line(Heading, "%s", label)
		req := Install{Identifier: skill.Identifier, Category: skill.Category, Force: force, Yes: yes}
		// Keep the name given to a URL-installed skill whose SKILL.md has none.
		if skill.Source == "url" {
			req.Name = skill.Name
		}
		attempt, err := h.Stage(ctx, scope, req, say)
		if err != nil {
			return out, err
		}
		switch attempt.Outcome {
		case Installed:
			out.Installed++
		case Staged, NeedsName:
			if attempt.Pending != nil {
				out.Pending = append(out.Pending, attempt.Pending)
			}
		case Failed:
			out.Failed = append(out.Failed, label)
		}
	}
	switch {
	case len(out.Failed) > 0:
		r.line(Bad, "Some snapshot skills failed to install (see above): %s.", strings.Join(out.Failed, ", "))
	case len(out.Pending) > 0:
		r.line(Warn, "%s waiting for confirmation before installing.", strs.Agreeing(len(out.Pending), "skill", "is", "are"))
	default:
		r.line(Good, "Installed every skill in the snapshot.")
	}
	return out, nil
}
