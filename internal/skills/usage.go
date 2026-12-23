package skills

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Skill lifecycle state constants.
const (
	StateActive   = "active"
	StateStale    = "stale"
	StateArchived = "archived"
)

// Skill provenance constants recorded in usage metadata.
const (
	ByAgent     = "agent"
	ByLearn     = "learn"
	ByInstalled = "installed"
)

// Bookkeeping files and folders kept at the top of the profile skills folder.
const (
	usageRecord      = ".usage.json"
	ledgerRecord     = ".curator_ledger.jsonl"
	suppressedRecord = ".curator_suppressed"
	manifestRecord   = ".bundled_manifest"
	syncedRecord     = ".bundled_synced"
	copyingRecord    = ".bundled_copying"
	hubFolder        = ".hub"
	locksFolder      = ".locks"
	archiveFolder    = ".archive"
	restoreFolder    = ".restore-backups"
)

// Records returns the names of the bookkeeping files and folders kept at the top of the profile skills folder: usage counts and user
// locks with their file lock, the curator ledger and suppression list, the bundled manifest, the record of the last sync that changed
// nothing and the record of copies under way, hub state, lock files, archived skills and restore backups. None of them is a skill, and
// the agent never writes them directly.
func Records() []string {
	return []string{usageRecord, usageRecord + ".lock", ledgerRecord, suppressedRecord, manifestRecord, syncedRecord, copyingRecord,
		hubFolder, locksFolder, archiveFolder, restoreFolder}
}

// Record tracks usage counts, lifecycle state, pins, and locks for a single skill.
type Record struct {
	CreatedBy                 string `json:"created_by,omitempty"`
	UseCount                  int64  `json:"use_count"`
	ViewCount                 int64  `json:"view_count"`
	LastUsedAt                string `json:"last_used_at,omitempty"`
	LastViewedAt              string `json:"last_viewed_at,omitempty"`
	PatchCount                int64  `json:"patch_count"`
	PatchGeneration           int64  `json:"patch_generation"`
	LastReusedPatchGeneration int64  `json:"last_reused_patch_generation"`
	LastPatchedAt             string `json:"last_patched_at,omitempty"`
	CreatedAt                 string `json:"created_at,omitempty"`
	State                     string `json:"state"`
	// Protects the skill from automatic curator archiving and deletion.
	Pinned     bool   `json:"pinned"`
	ArchivedAt string `json:"archived_at,omitempty"`
	// Timestamp when the curator first observed the skill, anchoring inactivity tracking.
	FirstSeenAt string `json:"first_seen_at,omitempty"`
	// User content lock blocking all agent modifications.
	Locked bool `json:"locked,omitempty"`
	// Folders that held the skill when locked. Paths inside the profile home (skills, create folder, archive) are stored relative so
	// cloned, restored, or moved profiles preserve them, while external paths are stored absolute with symlinks resolved. Only these
	// folders load under the locked name.
	Holds []string `json:"locked_folders,omitempty"`
	// Content digest of the folder the user locked, so a copy moved unchanged out of folders that no longer exist still loads, while
	// any other copy does not.
	Digest string `json:"locked_digest,omitempty"`
}

func fresh() *Record {
	return &Record{CreatedAt: now(), State: StateActive}
}

// Activity returns the most recent RFC3339Nano timestamp across usage, view, and patch events.
func (r *Record) Activity() string {
	var latest time.Time
	out := ""
	for _, stamp := range []string{r.LastUsedAt, r.LastViewedAt, r.LastPatchedAt} {
		if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil && (out == "" || t.After(latest)) {
			latest, out = t, stamp
		}
	}
	return out
}

// Count returns total uses, views, and patches recorded for the skill.
func (r *Record) Count() int64 {
	return r.UseCount + r.ViewCount + r.PatchCount
}

// Managed reports whether this skill was created or adopted for curator management.
func (r *Record) Managed() bool {
	return r != nil && r.CreatedBy == ByAgent
}

func (s *Scope) usageFile() string { return filepath.Join(s.Dir(), usageRecord) }

// ArchiveDir returns the directory for curator-archived skills.
func (s *Scope) ArchiveDir() string { return filepath.Join(s.Dir(), archiveFolder) }

type heldKey struct{}

// hold acquires a reentrant cross-process file lock on path and stores it in the returned context.
func hold(ctx context.Context, path string) (context.Context, func(), error) {
	key := filepath.Clean(path)
	held, _ := ctx.Value(heldKey{}).(map[string]bool)
	if held[key] {
		return ctx, func() {}, nil
	}
	release, err := fsx.Lock(ctx, key, -1)
	if err != nil {
		return ctx, nil, err
	}
	next := map[string]bool{key: true}
	for k := range held {
		next[k] = true
	}
	return context.WithValue(ctx, heldKey{}, next), release, nil
}

// HoldRecord acquires the file lock guarding cfg's profile usage and lock record so no skill can be locked or unlocked until release runs.
func HoldRecord(ctx context.Context, cfg *config.Config) (func(), error) {
	_, release, err := hold(ctx, (&Scope{Config: cfg}).usageFile()+".lock")
	return release, err
}

// Usage reads and caches skill usage records from .usage.json, failing on malformed JSON or non-object roots
// so write locks fail closed rather than overwriting damaged lock data.
func (s *Scope) Usage() (map[string]*Record, error) {
	file := s.usageFile()
	version, settled := fsx.Settled(file)
	known, ok, generation := recall(kept, &kept.usage, file)
	if settled && version != "" && ok && known.version == version {
		return known.copies(), nil
	}
	out := map[string]*Record{}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	text := strings.TrimPrefix(string(data), "\uFEFF")
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		if _, mismatched := errors.AsType[*json.UnmarshalTypeError](err); mismatched {
			return nil, fmt.Errorf("Skill usage file %s contains %s instead of a JSON object.", file, jsonKind(text))
		}
		return nil, fmt.Errorf("Cannot read skill usage file %s: %w", file, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("Skill usage file %s contains null instead of a JSON object.", file)
	}
	records := make(map[string]Record, len(raw))
	for name, body := range raw {
		if !strings.HasPrefix(strings.TrimLeft(string(body), " \t\r\n"), "{") {
			continue
		}
		record := &Record{}
		if err := json.Unmarshal(body, record); err != nil {
			return nil, fmt.Errorf("Cannot read skill usage file %s: entry %s has invalid field type (%w).", file, name, err)
		}
		out[name] = record
		cached := *record
		cached.Holds = slices.Clone(record.Holds)
		records[name] = cached
	}
	// Cache only if no concurrent write bumped the cache generation during the read.
	if settled && version != "" {
		keep(kept, &kept.usage, generation, file, usageFile{version: version, records: records})
	}
	return out, nil
}

// jsonKind describes the top-level JSON value type for error messages.
func jsonKind(text string) string {
	switch trimmed := strings.TrimLeft(text, " \t\r\n"); {
	case strings.HasPrefix(trimmed, "["):
		return "a list"
	case strings.HasPrefix(trimmed, `"`):
		return "a string"
	case strings.HasPrefix(trimmed, "true"), strings.HasPrefix(trimmed, "false"):
		return "a boolean"
	}
	return "a number"
}

// Record returns the usage record for name, or a fresh active record if none exists.
func (s *Scope) Record(name string) (*Record, error) {
	usage, err := s.Usage()
	if err != nil {
		return nil, err
	}
	if record := usage[name]; record != nil {
		return record, nil
	}
	return fresh(), nil
}

// update atomically reads, mutates, and writes .usage.json under its file lock.
func (s *Scope) update(ctx context.Context, change func(usage map[string]*Record) (bool, error)) error {
	_, release, err := hold(ctx, s.usageFile()+".lock")
	if err != nil {
		return err
	}
	defer release()
	usage, err := s.Usage()
	if err != nil {
		return err
	}
	before := lockSet(usage)
	dirty, err := change(usage)
	if err != nil || !dirty {
		return err
	}
	data, err := json.MarshalIndent(usage, "", "  ")
	if err != nil {
		return err
	}
	// Where the operating system holds the record against this process too, the hold is opened for the write.
	held := fence.Writing(fsx.Resolved(s.usageFile()))
	err = fsx.Replace(s.usageFile(), data, 0o644)
	held()
	// Evict cached usage and bump generation so stale concurrent reads are not cached.
	drop(kept, &kept.usage, s.usageFile())
	if err == nil {
		after := lockSet(usage)
		if !maps.EqualFunc(before, after, lock.same) {
			s.Fence()
		}
		if !maps.EqualFunc(before, after, lock.same) {
			// Which folder loads under a locked name follows the locks, so no catalog read before this write is reused.
			s.registry.forgetCatalogs()
		}
		s.locksWritten(ctx, before, after)
	}
	return err
}

// mutate updates a single skill's record, optionally verifying curator eligibility via origins.
func (s *Scope) mutate(ctx context.Context, name string, origins *Origins, change func(r *Record)) error {
	if name == "" {
		return nil
	}
	if origins != nil {
		if err := origins.Unmanaged(name); err != nil {
			return err
		}
	}
	return s.update(ctx, func(usage map[string]*Record) (bool, error) {
		if usage[name] == nil {
			usage[name] = fresh()
		}
		change(usage[name])
		return true, nil
	})
}

// Viewed increments ViewCount and updates LastViewedAt for name.
func (s *Scope) Viewed(ctx context.Context, name string) error {
	return s.mutate(ctx, name, nil, func(r *Record) {
		r.ViewCount++
		r.LastViewedAt = now()
	})
}

// lifecycle fires on_skill_lifecycle hooks with provenance and session context.
func (s *Scope) lifecycle(ctx context.Context, name, action string, uses, reused, afterPatch any) {
	h := s.registry.shared().hooks
	if name == "" || !h.Has(s.Config, hooks.SkillLifecycle) {
		return
	}
	provenance, err := s.origin(name)
	if err != nil {
		log.Debug().Err(err).Msgf("skills: lifecycle hook failed for %s/%s", name, action)
		return
	}
	turn := hooks.TurnOf(ctx)
	h.Fire(ctx, s.Config, hooks.Skill{Action: action, Name: name, Provenance: provenance, Task: turn.Task, Session: cmp.Or(turn.Session, s.Session),
		Uses: uses, Reused: reused, Patched: afterPatch})
}

// origin classifies skill provenance for lifecycle hooks (installed, agent_created, external, local, or unknown).
func (s *Scope) origin(name string) (string, error) {
	origins := s.Origins()
	bundled, err := origins.Bundled(name)
	if err != nil {
		return "", err
	}
	if origins.HubInstalled(name) || bundled {
		return "installed", nil
	}
	if strings.Contains(name, ":") {
		if _, found := s.Find(name); found {
			return "installed", nil
		}
	}
	usage, err := s.Usage()
	if err != nil {
		return "", err
	}
	record := usage[name]
	switch {
	case record != nil && record.CreatedBy == ByInstalled:
		return "installed", nil
	case record.Managed():
		return "agent_created", nil
	case origins.external(name) != "":
		return "external", nil
	case origins.local(name) != "" || record != nil:
		return "local", nil
	}
	return "unknown", nil
}

// Used increments UseCount, tracks patch reuse generations, and fires the loaded lifecycle hook.
func (s *Scope) Used(ctx context.Context, name string) error {
	var uses int64
	afterPatch := false
	err := s.mutate(ctx, name, nil, func(r *Record) {
		uses = r.UseCount
		r.LastReusedPatchGeneration = min(r.LastReusedPatchGeneration, r.PatchGeneration)
		if afterPatch = r.UseCount > 0 && r.PatchGeneration > r.LastReusedPatchGeneration; afterPatch {
			r.LastReusedPatchGeneration = r.PatchGeneration
		}
		r.UseCount++
		r.LastUsedAt = now()
	})
	if err == nil {
		s.lifecycle(ctx, name, "loaded", uses+1, uses > 0, afterPatch)
	}
	return err
}

// patched increments PatchCount and PatchGeneration and fires the patched or edited lifecycle hook.
func (s *Scope) patched(ctx context.Context, name, action string) error {
	err := s.mutate(ctx, name, nil, func(r *Record) {
		r.PatchCount++
		r.LastPatchedAt = now()
		r.PatchGeneration++
	})
	if err == nil {
		event := "edited"
		if action == "patch" {
			event = "patched"
		}
		s.lifecycle(ctx, name, event, nil, nil, nil)
	}
	return err
}

// Created initializes a new usage record for a newly created skill and fires the created lifecycle hook. Existing pins, locks,
// held folders, and content digests are preserved because only the user modifies them.
func (s *Scope) Created(ctx context.Context, name string, agent bool) error {
	err := s.mutate(ctx, name, nil, func(r *Record) {
		pinned, locked, holds, digest := r.Pinned, r.Locked, r.Holds, r.Digest
		*r = *fresh()
		r.Pinned, r.Locked, r.Holds, r.Digest = pinned, locked, holds, digest
		r.CreatedBy = ByLearn
		if agent {
			r.CreatedBy = ByAgent
		}
	})
	if err == nil {
		s.lifecycle(ctx, name, "created", nil, nil, nil)
	}
	return err
}

// Installed records a hub-installed skill as active and fires the installed lifecycle hook.
func (s *Scope) Installed(ctx context.Context, name string) error {
	err := s.mutate(ctx, name, nil, func(r *Record) {
		r.CreatedBy, r.State, r.ArchivedAt = ByInstalled, StateActive, ""
	})
	if err == nil {
		s.lifecycle(ctx, name, "installed", nil, nil, nil)
	}
	return err
}

// Seen records FirstSeenAt for a curator-eligible skill if not already recorded.
func (s *Scope) Seen(ctx context.Context, name string) error {
	return s.Origins().Seen(ctx, name)
}

// Reanchor resets the inactivity timestamps for name and reactivates stale skills.
func (s *Scope) Reanchor(ctx context.Context, name string) error {
	return s.mutate(ctx, name, nil, func(r *Record) {
		r.CreatedAt, r.FirstSeenAt = now(), now()
		if r.State == StateStale {
			r.State = StateActive
		}
	})
}

// Adopt transfers management of an eligible skill to the curator.
func (s *Scope) Adopt(ctx context.Context, name string) error {
	return s.mutate(ctx, name, s.Origins(), func(r *Record) { r.CreatedBy = ByAgent })
}

// SetState sets the lifecycle state of a curator-managed skill.
func (s *Scope) SetState(ctx context.Context, name, state string) error {
	return s.setState(ctx, name, state, s.Origins())
}

// setState updates a skill's lifecycle state, checking curator eligibility when origins is non-nil.
func (s *Scope) setState(ctx context.Context, name, state string, origins *Origins) error {
	if state != StateActive && state != StateStale && state != StateArchived {
		return fmt.Errorf("Invalid skill state %q.", state)
	}
	previous, changed := "", false
	err := s.mutate(ctx, name, origins, func(r *Record) {
		if r.State == state {
			return
		}
		previous, changed = r.State, true
		r.State = state
		switch state {
		case StateArchived:
			r.ArchivedAt = now()
		case StateActive:
			r.ArchivedAt = ""
		}
	})
	// Emit lifecycle hooks for archive, stale, or restore transitions.
	action := map[string]string{StateArchived: "archived", StateStale: "stale"}[state]
	if state == StateActive && previous == StateArchived {
		action = "restored"
	}
	if err == nil && changed && action != "" {
		s.lifecycle(ctx, name, action, nil, nil, nil)
	}
	return err
}

// SetPinned pins or unpins a curator-managed skill.
func (s *Scope) SetPinned(ctx context.Context, name string, pinned bool) error {
	return s.mutate(ctx, name, s.Origins(), func(r *Record) { r.Pinned = pinned })
}

// SetLocked sets or clears the user content lock for name. Locking records all matching folders across profile, create, external, and
// trusted project roots so new folders created later under that name cannot shadow the locked skill. Unlocking clears them. The active
// seal updates its snapshot under the record file lock so concurrent commands cannot alter newly locked skills.
func (s *Scope) SetLocked(ctx context.Context, name string, locked bool) error {
	ctx, release, err := hold(ctx, s.usageFile()+".lock")
	if err != nil {
		return err
	}
	defer release()
	var holds []string
	digest := ""
	if locked {
		var first string
		if holds, first = s.holding(name); first != "" {
			digest = dirHash(first)
		}
	}
	if err := s.mutate(ctx, name, nil, func(r *Record) { r.Locked, r.Holds, r.Digest = locked, holds, digest }); err != nil {
		return err
	}
	s.resealed(name)
	// Which folder loads under a locked name follows the lock, so cached catalogs and indexes are dropped and clients told.
	s.registry.Forget()
	return nil
}

// holding finds all folders matching name (by directory name or declared name) across profile, create, external, trusted project, and
// archive roots, returning sorted stored paths along with the primary folder path to hash for the lock digest.
func (s *Scope) holding(name string) ([]string, string) {
	var out []string
	first := ""
	take := func(dir string) {
		real := fsx.Resolved(dir)
		if first == "" {
			first = real
		}
		if kept := s.heldForm(real); !slices.Contains(out, kept) {
			out = append(out, kept)
		}
	}
	for _, base := range append(s.Dirs(), s.trustedProjectDirs()...) {
		for _, skillMD := range skillFiles(base) {
			if dir := filepath.Dir(skillMD); filepath.Base(dir) == name || readName(skillMD, filepath.Base(dir)) == name {
				take(dir)
			}
		}
	}
	if entries, err := os.ReadDir(s.ArchiveDir()); err == nil {
		for _, entry := range entries {
			dir := filepath.Join(s.ArchiveDir(), entry.Name())
			skillMD := filepath.Join(dir, "SKILL.md")
			if !fsx.IsFile(skillMD) {
				continue
			}
			if folder := unstamped(entry.Name()); folder == name || readName(skillMD, folder) == name {
				take(dir)
			}
		}
	}
	slices.Sort(out)
	return out, first
}

// trustedProjectDirs returns existing skill folders across all projects configured in skills.trusted_project_dirs.
func (s *Scope) trustedProjectDirs() []string {
	var out []string
	for _, entry := range list(s.Config.Get(skillsconfig.TrustedProjectDirs)) {
		for _, dir := range s.projectDirs(s.path(entry)) {
			if !slices.Contains(out, dir) {
				out = append(out, dir)
			}
		}
	}
	return out
}

// heldForm formats resolved folder real for storage in .usage.json: slash-separated and relative to profile home when inside it,
// or unchanged otherwise.
func (s *Scope) heldForm(real string) string {
	if rel, err := filepath.Rel(fsx.Resolved(s.Home()), real); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return real
}

// held resolves the paths stored in r.Holds, joining relative entries under profile home and ignoring malformed entries that escape home.
func (s *Scope) held(r *Record) []string {
	local := fsx.Resolved(s.Home())
	var out []string
	for _, entry := range r.Holds {
		switch rel := filepath.FromSlash(entry); {
		case filepath.IsAbs(entry):
			out = append(out, filepath.Clean(entry))
		case filepath.IsLocal(rel):
			out = append(out, filepath.Join(local, rel))
		}
	}
	return out
}

// guarded returns the resolved folders allowed to load for each locked skill: recorded folders when at least one exists, unchanged
// folders matching the locked digest if the skill was moved, or an empty slice until re-locked. Fails if the lock record is unreadable.
func (s *Scope) guarded() (map[string][]string, error) {
	usage, err := s.Usage()
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for name, r := range usage {
		if !r.Locked {
			continue
		}
		if holds := s.held(r); slices.ContainsFunc(holds, fsx.Exists) {
			out[name] = holds
			continue
		}
		out[name] = s.unchanged(name, r.Digest)
		if s.registry.first("gone\x00" + s.Dir() + "\x00" + name) {
			log.Warn().Str("skill", name).Msg("skills: " + name + " is locked, but none of its locked folders exist, so only an " +
				"unchanged copy can load. Lock it again with /curator lock " + name + " to choose its folder.")
		}
	}
	return out, nil
}

// Held returns the sorted resolved folders locked for name, or nil when name is not locked.
func (s *Scope) Held(name string) ([]string, error) {
	usage, err := s.Usage()
	if err != nil || usage[name] == nil || !usage[name].Locked {
		return nil, err
	}
	out := s.held(usage[name])
	slices.Sort(out)
	return out, nil
}

// unchanged finds folders matching name (by directory or declared name) across all guarded roots that match digest, returning empty if
// digest is blank.
func (s *Scope) unchanged(name, digest string) []string {
	out := []string{}
	if digest == "" {
		return out
	}
	for _, base := range s.GuardedDirs() {
		for _, skillMD := range skillFiles(base) {
			dir := filepath.Dir(skillMD)
			if real := fsx.Resolved(dir); (filepath.Base(dir) == name || readName(skillMD, filepath.Base(dir)) == name) &&
				!slices.Contains(out, real) && dirHash(dir) == digest {
				out = append(out, real)
			}
		}
	}
	return out
}

// aliased expands guarded locks to also key by each held folder's directory name and relative path under roots, preventing duplicate
// copies from claiming a locked skill by declared name, folder name, or relative path.
func aliased(guarded map[string][]string, roots []string) map[string][]string {
	out := map[string][]string{}
	add := func(alias string, folders []string) {
		if _, ok := out[alias]; !ok {
			out[alias] = []string{}
		}
		for _, folder := range folders {
			if !slices.Contains(out[alias], folder) {
				out[alias] = append(out[alias], folder)
			}
		}
	}
	for name, folders := range guarded {
		add(name, folders)
		for _, folder := range folders {
			if !fsx.Exists(folder) {
				continue
			}
			add(filepath.Base(folder), folders)
			for _, root := range roots {
				if rel, err := filepath.Rel(fsx.Resolved(root), folder); err == nil && filepath.IsLocal(rel) {
					add(filepath.ToSlash(rel), folders)
				}
			}
		}
	}
	return out
}

// heldIn reports whether the skill folder dir is one of folders, by resolved path or, for a folder reached another way such as through a
// bind mount or in another case, by identity.
func heldIn(dir string, folders []string) bool {
	real := fsx.Resolved(dir)
	if slices.Contains(folders, real) {
		return true
	}
	info, err := os.Stat(real)
	return err == nil && slices.ContainsFunc(folders, func(folder string) bool {
		other, err := os.Stat(folder)
		return err == nil && os.SameFile(info, other)
	})
}

// IsLocked reports whether name is locked by the user, failing on unreadable usage files.
func (s *Scope) IsLocked(name string) (bool, error) {
	usage, err := s.Usage()
	if err != nil {
		return false, err
	}
	return usage[name] != nil && usage[name].Locked, nil
}

// LockedNames returns sorted names of user-locked skills.
func (s *Scope) LockedNames() ([]string, error) {
	usage, err := s.Usage()
	if err != nil {
		return nil, err
	}
	var out []string
	for name, r := range usage {
		if r.Locked {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// drop removes name from .usage.json.
func (s *Scope) drop(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	return s.update(ctx, func(usage map[string]*Record) (bool, error) {
		_, ok := usage[name]
		delete(usage, name)
		return ok, nil
	})
}

// lines reads non-empty, non-comment lines from path.
func lines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimPrefix(string(data), "\uFEFF"), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out, nil
}

func (s *Scope) suppressedFile() string { return filepath.Join(s.Dir(), suppressedRecord) }

// Suppressed returns built-in skill names archived by the curator so Sync will not reinstall them.
func (s *Scope) Suppressed() (map[string]bool, error) {
	names, err := lines(s.suppressedFile())
	out := map[string]bool{}
	for _, name := range names {
		out[name] = true
	}
	return out, err
}

// suppress adds or removes name in .curator_suppressed under the record file lock so the locked-skill seal accepts icebath's update.
func (s *Scope) suppress(ctx context.Context, name string, on bool) error {
	_, done, err := s.Writing(ctx)
	if err != nil {
		return err
	}
	defer done(s.suppressedFile())
	names, err := s.Suppressed()
	if err != nil || name == "" || names[name] == on {
		return err
	}
	names[name] = on
	list := sorted(names)
	content := strings.Join(list, "\n")
	if len(list) > 0 {
		content += "\n"
	}
	return fsx.Replace(s.suppressedFile(), []byte(content), 0o644)
}

// bundledNames returns all built-in skill names tracked in the manifest or suppressed list.
func (s *Scope) bundledNames() (map[string]bool, error) {
	out, err := s.Suppressed()
	if err != nil {
		return nil, err
	}
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	for name := range manifest {
		out[name] = true
	}
	return out, nil
}

// Bundled reports whether name is a built-in skill.
func (s *Scope) Bundled(name string) (bool, error) {
	names, err := s.bundledNames()
	return names[name], err
}

// Origins caches skill provenance and directory lookups for a single evaluation pass.
type Origins struct {
	scope *Scope
	// Hub-installed skill names.
	hub map[string]bool
	// Built-in skill names and any read error.
	builtin     map[string]bool
	builtinErr  error
	builtinRead bool
	// Resolved external and trusted project directories.
	outside     []string
	outsideRead bool
	// First discovered path per skill name in Dir and in external/create directories.
	locals, externals map[string]string
	// Archived folder names and any read error.
	archived     []string
	archivedErr  error
	archivedRead bool
}

// Origins returns a lazy provenance cache for s.
func (s *Scope) Origins() *Origins {
	return &Origins{scope: s}
}

// HubInstalled reports whether name is tracked in the hub lock.
func (o *Origins) HubInstalled(name string) bool {
	if o.hub == nil {
		o.hub = o.scope.hubNames()
	}
	return o.hub[name]
}

// Bundled reports whether name is a built-in skill.
func (o *Origins) Bundled(name string) (bool, error) {
	if !o.builtinRead {
		o.builtin, o.builtinErr = o.scope.bundledNames()
		o.builtinRead = true
	}
	return o.builtin[name], o.builtinErr
}

// ExternalPath reports whether p resides inside an external or trusted project skills directory.
func (o *Origins) ExternalPath(p string) bool {
	if !o.outsideRead {
		for _, dir := range append(o.scope.External(), o.scope.ProjectDirs()...) {
			o.outside = append(o.outside, fsx.Resolved(dir))
		}
		o.outsideRead = true
	}
	if len(o.outside) == 0 {
		return false
	}
	p = fsx.Resolved(p)
	for _, dir := range o.outside {
		if fsx.Within(p, dir) {
			return true
		}
	}
	return false
}

// local returns the first directory in Dir declaring name, excluding external paths.
func (o *Origins) local(name string) string {
	if o.locals == nil {
		o.locals = map[string]string{}
		if fsx.Exists(o.scope.Dir()) {
			for _, skillMD := range skillFiles(o.scope.Dir()) {
				if o.ExternalPath(skillMD) {
					continue
				}
				if declared := readName(skillMD, filepath.Base(filepath.Dir(skillMD))); o.locals[declared] == "" {
					o.locals[declared] = filepath.Dir(skillMD)
				}
			}
		}
	}
	return o.locals[name]
}

// external returns the first directory in create_dir or external_dirs declaring name.
func (o *Origins) external(name string) string {
	if o.externals == nil {
		o.externals = map[string]string{}
		dirs := o.scope.Dirs()
		for _, base := range dirs[min(1, len(dirs)):] {
			for _, skillMD := range skillFiles(base) {
				if declared := readName(skillMD, filepath.Base(filepath.Dir(skillMD))); o.externals[declared] == "" {
					o.externals[declared] = filepath.Dir(skillMD)
				}
			}
		}
	}
	return o.externals[name]
}

// Archived returns all archived skill directory names.
func (o *Origins) Archived() ([]string, error) {
	if !o.archivedRead {
		o.archived, o.archivedErr = o.scope.Archived()
		o.archivedRead = true
	}
	return slices.Clone(o.archived), o.archivedErr
}

// inArchive reports whether name (with or without an archive timestamp suffix) exists in the archive.
func (o *Origins) inArchive(name string) (bool, error) {
	archived, err := o.Archived()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(archived, func(folder string) bool {
		stamp, stamped := strings.CutPrefix(folder, name+"-")
		return folder == name || stamped && len(stamp) == 14 && strings.Trim(stamp, "0123456789") == ""
	}), nil
}

// Eligible reports whether the curator may manage name at path.
func (o *Origins) Eligible(name, path string) (bool, error) {
	if path != "" && o.ExternalPath(path) || o.HubInstalled(name) {
		return false, nil
	}
	bundled, err := o.Bundled(name)
	if err != nil {
		return false, err
	}
	switch {
	case bundled:
		return o.scope.Config.GetBool(PruneBuiltins), nil
	case o.local(name) != "":
		return true, nil
	case o.external(name) != "":
		return false, nil
	}
	return o.inArchive(name)
}

// Provenance returns the skill origin category: hub, bundled, external, or agent.
func (o *Origins) Provenance(name string) (string, error) {
	if o.HubInstalled(name) {
		return "hub", nil
	}
	bundled, err := o.Bundled(name)
	if err != nil {
		return "", err
	}
	switch {
	case bundled:
		return "bundled", nil
	case o.local(name) == "" && o.external(name) != "":
		return "external", nil
	}
	return "agent", nil
}

// Unmanaged returns an error explaining why name cannot be managed by the curator, or nil if eligible.
func (o *Origins) Unmanaged(name string) error {
	ok, err := o.Eligible(name, "")
	if err != nil || ok {
		return err
	}
	provenance, err := o.Provenance(name)
	switch {
	case err != nil:
		return err
	case provenance == "hub":
		return fmt.Errorf("Skill '%s' is installed from the hub and cannot be modified by the curator.", name)
	case provenance == "bundled":
		return fmt.Errorf("Skill '%s' is built-in. Enable Bundled in curator options to manage built-in skills.", name)
	case provenance == "external":
		return fmt.Errorf("Skill '%s' is in an external skills directory and cannot be modified by the curator.", name)
	}
	return fmt.Errorf("Skill '%s' not found.", name)
}

// Seen records FirstSeenAt for an eligible skill if not already set.
func (o *Origins) Seen(ctx context.Context, name string) error {
	if ok, err := o.Eligible(name, ""); err != nil || !ok {
		return err
	}
	return o.scope.update(ctx, func(usage map[string]*Record) (bool, error) {
		if usage[name] != nil {
			return false, nil
		}
		usage[name] = fresh()
		usage[name].FirstSeenAt = now()
		return true, nil
	})
}

// SetState updates the lifecycle state of a curator-managed skill.
func (o *Origins) SetState(ctx context.Context, name, state string) error {
	return o.scope.setState(ctx, name, state, o)
}

// Eligible reports whether the curator may manage name at path.
func (s *Scope) Eligible(name, path string) (bool, error) {
	return s.Origins().Eligible(name, path)
}

// Unmanaged returns an error explaining why name cannot be managed by the curator, or nil if eligible.
func (s *Scope) Unmanaged(name string) error {
	return s.Origins().Unmanaged(name)
}

// PruneBuiltins is the config key permitting curator maintenance on built-in skills.
const PruneBuiltins = "curator.prune_builtins"

// Provenance returns the skill origin category: hub, bundled, external, or agent.
func (s *Scope) Provenance(name string) (string, error) {
	return s.Origins().Provenance(name)
}

// Archive moves an eligible skill into the archive directory, appending a timestamp if a copy already exists.
func (s *Scope) Archive(ctx context.Context, name string) (string, error) {
	origins := s.Origins()
	dir := origins.local(name)
	if dir == "" && origins.external(name) != "" {
		return "", fmt.Errorf("Skill '%s' is in an external skills directory and cannot be modified by the curator.", name)
	}
	eligible, err := origins.Eligible(name, dir)
	if err != nil {
		return "", err
	}
	if !eligible {
		if origins.HubInstalled(name) {
			return "", fmt.Errorf("Skill '%s' is installed from the hub and cannot be archived. Uninstall it in /skills instead.", name)
		}
		return "", fmt.Errorf("Skill '%s' is built-in. Enable Bundled in curator options to archive it.", name)
	}
	if dir == "" {
		return "", fmt.Errorf("Skill '%s' was not found.", name)
	}
	dest := filepath.Join(s.ArchiveDir(), name)
	if err := os.MkdirAll(s.ArchiveDir(), 0o755); err != nil {
		return "", fmt.Errorf("Failed to create archive directory: %s.", pathError(err))
	}
	if fsx.Exists(dest) {
		dest = filepath.Join(s.ArchiveDir(), filepath.Base(dir)+"-"+time.Now().UTC().Format("20060102150405"))
	}
	return dest, s.relocate(ctx, dir, dest, name, "archive")
}

// Restore moves an archived skill back into the profile skills directory if it will not be shadowed.
func (s *Scope) Restore(ctx context.Context, name string) (string, error) {
	if s.HubInstalled(name) {
		return "", fmt.Errorf("Skill '%s' is installed from the hub; restoring the archived copy would shadow it.", name)
	}
	bundled, err := s.Bundled(name)
	if err != nil {
		return "", err
	}
	if bundled && !s.Config.GetBool(PruneBuiltins) {
		return "", fmt.Errorf("Skill '%s' is built-in; restoring the archived copy would shadow it.", name)
	}
	if !fsx.Exists(s.ArchiveDir()) {
		return "", errors.New("No archived skills found.")
	}
	var dirs []string
	filepath.WalkDir(s.ArchiveDir(), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != s.ArchiveDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	var found []string
	for _, dir := range dirs {
		if filepath.Base(dir) == name {
			found = append(found, dir)
		}
	}
	if len(found) == 0 {
		for _, dir := range dirs {
			if stamp, ok := strings.CutPrefix(filepath.Base(dir), name+"-"); ok && len(stamp) == 14 && strings.Trim(stamp, "0123456789") == "" {
				found = append(found, dir)
			}
		}
		slices.Sort(found)
		slices.Reverse(found)
	}
	if len(found) == 0 {
		for _, dir := range dirs {
			if skillMD := filepath.Join(dir, "SKILL.md"); fsx.IsFile(skillMD) && readName(skillMD, filepath.Base(dir)) == name {
				found = append(found, dir)
			}
		}
	}
	if len(found) == 0 {
		return "", fmt.Errorf("Skill '%s' is not in the archive.", name)
	}
	dest := filepath.Join(s.Dir(), name)
	if fsx.Exists(dest) {
		return "", errors.New("A skill already exists at " + dest + "; keeping archived copy.")
	}
	return dest, s.relocate(ctx, found[0], dest, name, "restore")
}

// relocate moves a skill directory for archive or restore, updating suppression, state, and the ledger. It holds the record file lock
// throughout and updates the locked-skill seal afterward so archived or restored locked skills are not reverted.
func (s *Scope) relocate(ctx context.Context, src, dest, name, action string) error {
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return err
	}
	defer done(src, dest)
	archiving := action == "archive"
	before := s.capture(src, name)
	from := s.heldForm(fsx.Resolved(src))
	if err := move(src, dest); err != nil {
		return fmt.Errorf("Failed to %s skill '%s': %s.", action, name, pathError(err))
	}
	bundled := false
	if archiving {
		stamp := time.Now()
		os.Chtimes(dest, stamp, stamp)
		var err error
		if bundled, err = s.Bundled(name); err != nil {
			return err
		}
	}
	if !archiving || bundled {
		if err := s.suppress(ctx, name, archiving); err != nil {
			return err
		}
	}
	// Refresh skill caches so lookups resolve the relocated directory.
	s.registry.Forget()
	state := StateActive
	if archiving {
		state = StateArchived
	}
	if err := s.setState(ctx, name, state, nil); err != nil {
		return err
	}
	if err := s.moveHolds(ctx, from, s.heldForm(fsx.Resolved(dest))); err != nil {
		return err
	}
	s.log(ctx, action, name, change{before: before, captured: true, beforeRoot: src, after: dest})
	return nil
}

// moveHolds replaces folder path from with to across all locks so archiving or restoring a locked skill keeps its lock active and
// prevents duplicate copies from claiming its name while archived.
func (s *Scope) moveHolds(ctx context.Context, from, to string) error {
	return s.update(ctx, func(usage map[string]*Record) (bool, error) {
		changed := false
		for _, r := range usage {
			if at := slices.Index(r.Holds, from); r.Locked && at >= 0 {
				r.Holds[at], changed = to, true
				slices.Sort(r.Holds)
				r.Holds = slices.Compact(r.Holds)
			}
		}
		return changed, nil
	})
}

// move renames src to dest, falling back across filesystems to a copy that keeps links as links, then deleting src. The copy is on the
// disk before src is deleted, so a crash never loses both.
func move(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dest); err == nil {
		return nil
	}
	b := fsx.NewBatch(dest)
	if err := mirror(src, dest, b); err != nil {
		return err
	}
	if err := b.Commit(context.Background()); err != nil {
		return err
	}
	return fsx.RemoveTree(src)
}

// ArchivedName returns the skill name declared in an archived folder's SKILL.md, falling back to the unstamped folder name.
func ArchivedName(archiveDir, name string) string {
	return readName(filepath.Join(archiveDir, name, "SKILL.md"), unstamped(name))
}

// Purge permanently deletes an archived skill directory and records the removal in the ledger.
// Curator and agent callers are refused when the archived skill is locked or the lock record cannot be read.
func (s *Scope) Purge(ctx context.Context, name string) error {
	dir := filepath.Join(s.ArchiveDir(), name)
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || !fsx.IsDir(dir) {
		return fmt.Errorf("Skill '%s' is not in the archive.", name)
	}
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return err
	}
	touched := false
	defer func() {
		if touched {
			done(dir)
		} else {
			done()
		}
	}()
	if who := actor(ctx); who == ActorCurator || who == ActorAgent {
		usage, err := s.Usage()
		if err != nil {
			return errors.New(UnreadableRefusal(err.Error()))
		}
		for _, candidate := range strs.Unique([]string{ArchivedName(s.ArchiveDir(), name), unstamped(name), name}) {
			if r := usage[candidate]; r != nil && r.Locked {
				return errors.New(LockRefusal(candidate))
			}
		}
		real := fsx.Resolved(dir)
		for lockedName, r := range usage {
			if r != nil && r.Locked && slices.ContainsFunc(s.held(r), func(held string) bool { return fsx.Resolved(held) == real }) {
				return errors.New(LockRefusal(lockedName))
			}
		}
	}
	before := s.capture(dir, name)
	touched = true
	if err := fsx.RemoveTree(dir); err != nil {
		return fmt.Errorf("Failed to delete archived skill: %s.", pathError(err))
	}
	s.registry.Forget()
	s.log(ctx, "purge", name, change{before: before, captured: true, beforeRoot: dir})
	return nil
}

// Archived returns archived skill directory names.
func (s *Scope) Archived() ([]string, error) {
	entries, err := os.ReadDir(s.ArchiveDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		if fsx.IsDir(filepath.Join(s.ArchiveDir(), entry.Name())) {
			out = append(out, entry.Name())
		}
	}
	return out, nil
}

// LockedRoots maps each locked skill's resolved folder to its lock name across profile, create, external, session project, and trusted
// project roots (regardless of current working directory), including shadowed copies and archived locked folders. When the lock record
// cannot be read, all discovered skill folders are mapped alongside the read error so nothing is treated as unlocked.
func (s *Scope) LockedRoots() (map[string]string, error) {
	usage, err := s.Usage()
	if err != nil {
		return s.rootsOf(nil), err
	}
	return s.rootsOf(lockSet(usage)), nil
}

// lock captures the lock metadata stored for one locked skill: its allowed folders and its content digest (used if all recorded folders
// disappear).
type lock struct {
	holds  []string
	digest string
}

// same reports whether l and other hold the same folders and the same digest.
func (l lock) same(other lock) bool {
	return l.digest == other.digest && slices.Equal(l.holds, other.holds)
}

// lockOf returns the lock r sets.
func lockOf(r *Record) lock { return lock{holds: slices.Clone(r.Holds), digest: r.Digest} }

// lockSet returns the locks usage sets, by locked name.
func lockSet(usage map[string]*Record) map[string]lock {
	out := map[string]lock{}
	for name, r := range usage {
		if r.Locked {
			out[name] = lockOf(r)
		}
	}
	return out
}

// rootsOf maps locked folders to lock names using the same rules as LockedRoots. A nil locks map represents an unreadable record and
// maps every discovered skill folder.
func (s *Scope) rootsOf(locks map[string]lock) map[string]string {
	out := map[string]string{}
	if locks != nil && len(locks) == 0 {
		return out
	}
	for _, name := range slices.Sorted(maps.Keys(locks)) {
		for _, dir := range s.held(&Record{Holds: locks[name].holds}) {
			if real := fsx.Resolved(dir); fsx.IsDir(real) {
				if _, seen := out[real]; !seen {
					out[real] = name
				}
			}
		}
	}
	for _, base := range s.GuardedDirs() {
		for _, skillMD := range skillFiles(base) {
			dir := filepath.Dir(skillMD)
			real := fsx.Resolved(dir)
			if _, seen := out[real]; seen {
				continue
			}
			for _, name := range []string{filepath.Base(dir), readName(skillMD, filepath.Base(dir))} {
				if _, locked := locks[name]; locks == nil || locked {
					out[real] = name
					break
				}
			}
		}
	}
	return out
}
