package skills

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
	// Legacy boolean field superseded by CreatedBy == ByAgent.
	AgentCreated bool `json:"agent_created,omitempty"`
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
	return r != nil && (r.CreatedBy == ByAgent || r.AgentCreated)
}

func (s *Scope) usageFile() string { return filepath.Join(s.Dir(), ".usage.json") }

// ArchiveDir returns the directory for curator-archived skills.
func (s *Scope) ArchiveDir() string { return filepath.Join(s.Dir(), ".archive") }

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
		records[name] = *record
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
	dirty, err := change(usage)
	if err != nil || !dirty {
		return err
	}
	data, err := json.MarshalIndent(usage, "", "  ")
	if err != nil {
		return err
	}
	err = fsx.Replace(s.usageFile(), data, 0o644)
	// Evict cached usage and bump generation so stale concurrent reads are not cached.
	drop(kept, &kept.usage, s.usageFile())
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

// Created initializes a new usage record for a newly created skill and fires the created lifecycle hook.
func (s *Scope) Created(ctx context.Context, name string, agent bool) error {
	err := s.mutate(ctx, name, nil, func(r *Record) {
		*r = *fresh()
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

// SetLocked sets or clears the user content lock for name.
func (s *Scope) SetLocked(ctx context.Context, name string, locked bool) error {
	return s.mutate(ctx, name, nil, func(r *Record) { r.Locked = locked })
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

func (s *Scope) suppressedFile() string { return filepath.Join(s.Dir(), ".curator_suppressed") }

// Suppressed returns built-in skill names archived by the curator so Sync will not reinstall them.
func (s *Scope) Suppressed() (map[string]bool, error) {
	names, err := lines(s.suppressedFile())
	out := map[string]bool{}
	for _, name := range names {
		out[name] = true
	}
	return out, err
}

// suppress adds or removes name in .curator_suppressed.
func (s *Scope) suppress(name string, on bool) error {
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

// relocate moves a skill directory for archive or restore, updating suppression, state, and the ledger.
func (s *Scope) relocate(ctx context.Context, src, dest, name, action string) error {
	archiving := action == "archive"
	before := s.capture(src, name)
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
		if err := s.suppress(name, archiving); err != nil {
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
	s.log(ctx, action, name, change{before: before, captured: true, beforeRoot: src, after: dest})
	return nil
}

// move renames src to dest, falling back across filesystems to a copy that keeps links as links, then deleting src.
func move(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dest); err == nil {
		return nil
	}
	if err := mirror(src, dest); err != nil {
		return err
	}
	return fsx.RemoveTree(src)
}

// Purge permanently deletes an archived skill directory and records the removal in the ledger.
func (s *Scope) Purge(ctx context.Context, name string) error {
	dir := filepath.Join(s.ArchiveDir(), name)
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || !fsx.IsDir(dir) {
		return fmt.Errorf("Skill '%s' is not in the archive.", name)
	}
	before := s.capture(dir, name)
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

// LockedDirs maps user-locked skill names to their resolved directories, returning an error if .usage.json is unreadable.
func (s *Scope) LockedDirs() (map[string]string, error) {
	names, err := s.LockedNames()
	if err != nil || len(names) == 0 {
		return nil, err
	}
	return s.foldersNamed(func(name string) bool { return slices.Contains(names, name) }), nil
}

// SkillDirs maps all skill folder and declared names to resolved directories, used as a fail-closed fallback when locks are unreadable.
func (s *Scope) SkillDirs() map[string]string {
	return s.foldersNamed(func(string) bool { return true })
}

// foldersNamed maps matching skill folder and declared names to resolved directories in precedence order.
func (s *Scope) foldersNamed(wanted func(name string) bool) map[string]string {
	out := map[string]string{}
	for _, base := range s.Dirs() {
		for _, skillMD := range skillFiles(base) {
			dir := filepath.Dir(skillMD)
			for _, name := range []string{filepath.Base(dir), readName(skillMD, filepath.Base(dir))} {
				if _, seen := out[name]; !seen && wanted(name) {
					out[name] = fsx.Resolved(dir)
				}
			}
		}
	}
	return out
}
