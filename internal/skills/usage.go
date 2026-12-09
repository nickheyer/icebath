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

// Lifecycle states of a skill
const (
	StateActive   = "active"
	StateStale    = "stale"
	StateArchived = "archived"
)

// Who made a skill, as its record says
const (
	ByAgent     = "agent"
	ByLearn     = "learn"
	ByInstalled = "installed"
)

// What is known of one skill's use: how often it was loaded, viewed and changed, its lifecycle state and the user's holds on it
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
	// Kept from automatic maintenance. skill_manage may not delete it
	Pinned     bool   `json:"pinned"`
	ArchivedAt string `json:"archived_at,omitempty"`
	// When the curator first saw it, which starts its inactivity clock
	FirstSeenAt string `json:"first_seen_at,omitempty"`
	// The user's content lock: the agent may not change it at all
	Locked bool `json:"locked,omitempty"`
	// Older spelling of CreatedBy agent
	AgentCreated bool `json:"agent_created,omitempty"`
}

func fresh() *Record {
	return &Record{CreatedAt: now(), State: StateActive}
}

// Latest time it was used, viewed or changed, none when never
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

// Times it was used, viewed or changed
func (r *Record) Count() int64 {
	return r.UseCount + r.ViewCount + r.PatchCount
}

// Whether the curator manages it
func (r *Record) Managed() bool {
	return r != nil && (r.CreatedBy == ByAgent || r.AgentCreated)
}

func (s *Scope) usageFile() string { return filepath.Join(s.Dir(), ".usage.json") }

// Folder archived skills are moved to
func (s *Scope) ArchiveDir() string { return filepath.Join(s.Dir(), ".archive") }

type heldKey struct{}

// Holds an exclusive lock on the path across processes, again for a context already holding it. The returned context holds it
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

// Every record of the profile's skills, by name, each a copy the caller may change. None when there is no file. A file that is there but
// holds no object of records, or a record object whose fields are not a record's, is damage, an error, so nothing saves over the user's
// locks and every write guard refuses; an entry that is no object is no record and is left out. The file is decoded again only once its
// version moved, and on each look while it changed a moment ago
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
			return nil, fmt.Errorf("The skill usage file %s holds %s, not an object of skill records.", file, jsonKind(text))
		}
		return nil, fmt.Errorf("The skill usage file %s can't be read: %w", file, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("The skill usage file %s holds null, not an object of skill records.", file)
	}
	records := make(map[string]Record, len(raw))
	for name, body := range raw {
		if !strings.HasPrefix(strings.TrimLeft(string(body), " \t\r\n"), "{") {
			continue
		}
		record := &Record{}
		if err := json.Unmarshal(body, record); err != nil {
			return nil, fmt.Errorf("The skill usage file %s can't be read: the record of %s holds a value of the wrong kind (%w).", file, name,
				err)
		}
		out[name] = record
		records[name] = *record
	}
	// Kept unless a write of the records came since the look at the file, which moves the generation
	if settled && version != "" {
		keep(kept, &kept.usage, generation, file, usageFile{version: version, records: records})
	}
	return out, nil
}

// What a JSON text that is no object holds, as a user reads it, by how it starts
func jsonKind(text string) string {
	switch trimmed := strings.TrimLeft(text, " \t\r\n"); {
	case strings.HasPrefix(trimmed, "["):
		return "a list"
	case strings.HasPrefix(trimmed, `"`):
		return "a text"
	case strings.HasPrefix(trimmed, "true"), strings.HasPrefix(trimmed, "false"):
		return "a boolean"
	}
	return "a number"
}

// Record of a skill, a fresh one when it has none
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

// Changes the records under their lock and writes them when change says so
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
	// The records as they were are let go, and a read of them that began before this write is not kept after it
	drop(kept, &kept.usage, s.usageFile())
	return err
}

// Changes one skill's record, made fresh when it has none; origins, when given, limit it to skills the curator may manage, refusing any
// other with why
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

// Counts a view of a skill
func (s *Scope) Viewed(ctx context.Context, name string) error {
	return s.mutate(ctx, name, nil, func(r *Record) {
		r.ViewCount++
		r.LastViewedAt = now()
	})
}

// Tells the on_skill_lifecycle hooks of a change of the skill's state its record took: what the change was, where the skill comes from,
// the turn it happened in, and for a load its count and whether it was a reuse, after a change of the skill or not
func (s *Scope) lifecycle(ctx context.Context, name, action string, uses, reused, afterPatch any) {
	h := s.registry.shared().hooks
	if name == "" || !h.Has(s.Config, hooks.SkillLifecycle) {
		return
	}
	provenance, err := s.origin(name)
	if err != nil {
		log.Debug().Err(err).Msgf("skill_usage lifecycle hook failed for %s/%s", name, action)
		return
	}
	turn := hooks.TurnOf(ctx)
	h.Fire(ctx, s.Config, hooks.Skill{Action: action, Name: name, Provenance: provenance, Task: turn.Task, Session: cmp.Or(turn.Session, s.Session),
		Uses: uses, Reused: reused, Patched: afterPatch})
}

// Where a skill comes from as the lifecycle hooks tell it: installed for one the hub, the bundle or a plugin brought, agent_created for
// one the agent made, external for one of an external folder, local for another of the profile's own, unknown otherwise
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

// Counts a use of a skill, keeping which patch generation was last reused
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

// Counts a change of a skill and starts a new patch generation. The hooks hear of a patch as patched and of any other change as edited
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

// Starts a new record for a skill just made, by the agent or by /learn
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

// Records a skill the hub installed as active
func (s *Scope) Installed(ctx context.Context, name string) error {
	err := s.mutate(ctx, name, nil, func(r *Record) {
		r.CreatedBy, r.State, r.ArchivedAt = ByInstalled, StateActive, ""
	})
	if err == nil {
		s.lifecycle(ctx, name, "installed", nil, nil, nil)
	}
	return err
}

// Starts the inactivity clock of a skill the curator may manage the first time it is seen
func (s *Scope) Seen(ctx context.Context, name string) error {
	return s.Origins().Seen(ctx, name)
}

// Starts a skill's inactivity clock again now, a stale one made active
func (s *Scope) Reanchor(ctx context.Context, name string) error {
	return s.mutate(ctx, name, nil, func(r *Record) {
		r.CreatedAt, r.FirstSeenAt = now(), now()
		if r.State == StateStale {
			r.State = StateActive
		}
	})
}

// Hands a skill to the curator, refusing one it may not manage with why
func (s *Scope) Adopt(ctx context.Context, name string) error {
	return s.mutate(ctx, name, s.Origins(), func(r *Record) { r.CreatedBy = ByAgent })
}

// Sets the lifecycle state of a skill the curator may manage, refusing any other with why
func (s *Scope) SetState(ctx context.Context, name, state string) error {
	return s.setState(ctx, name, state, s.Origins())
}

// Sets the lifecycle state of a skill, of one the curator may manage as the origins given say, of any when a move that checked it first
// sets it with none
func (s *Scope) setState(ctx context.Context, name, state string, origins *Origins) error {
	if state != StateActive && state != StateStale && state != StateArchived {
		return fmt.Errorf("%q is not a skill state.", state)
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
	// The hooks hear of a skill archived, gone stale, or brought back from the archive
	action := map[string]string{StateArchived: "archived", StateStale: "stale"}[state]
	if state == StateActive && previous == StateArchived {
		action = "restored"
	}
	if err == nil && changed && action != "" {
		s.lifecycle(ctx, name, action, nil, nil, nil)
	}
	return err
}

// Pins or unpins a skill the curator may manage, refusing any other with why
func (s *Scope) SetPinned(ctx context.Context, name string, pinned bool) error {
	return s.mutate(ctx, name, s.Origins(), func(r *Record) { r.Pinned = pinned })
}

// Locks a skill's content from the agent, or lifts the lock
func (s *Scope) SetLocked(ctx context.Context, name string, locked bool) error {
	return s.mutate(ctx, name, nil, func(r *Record) { r.Locked = locked })
}

// Whether the user locked the skill's content. An error when the records can't be read, so a write guard fails closed
func (s *Scope) IsLocked(name string) (bool, error) {
	usage, err := s.Usage()
	if err != nil {
		return false, err
	}
	return usage[name] != nil && usage[name].Locked, nil
}

// Skills whose content the user locked, sorted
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

// Drops a skill's record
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

// Lines of a small file of names, without blanks or comments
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

// Built in skills the curator archived, which syncing leaves archived
func (s *Scope) Suppressed() (map[string]bool, error) {
	names, err := lines(s.suppressedFile())
	out := map[string]bool{}
	for _, name := range names {
		out[name] = true
	}
	return out, err
}

// Adds a name to the curator's suppressed list or takes it off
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

// Names of the built in skills: those the seeded sources put in the profile, and those the curator archived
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

// Whether the skill is built in
func (s *Scope) Bundled(name string) (bool, error) {
	names, err := s.bundledNames()
	return names[name], err
}

// Where skills come from and whether the curator may manage them, for as many skills as are asked about: the hub's lock, the built in
// names, the skill folders and the archive each read once, the first time a question needs it. What is written after it was read is not
// seen, so it answers one pass over the skills
type Origins struct {
	scope *Scope
	// Names the hub installed
	hub map[string]bool
	// Names of the built in skills, and why they can't be read
	builtin     map[string]bool
	builtinErr  error
	builtinRead bool
	// Folders that belong to others, resolved
	outside     []string
	outsideRead bool
	// First folder of each name in the profile's own folder, and in the extra folders and the one new skills are made in
	locals, externals map[string]string
	// Folders of the archive, and why it can't be read
	archived     []string
	archivedErr  error
	archivedRead bool
}

// Where the scope's skills come from, read as questions need it
func (s *Scope) Origins() *Origins {
	return &Origins{scope: s}
}

// Whether the hub installed the skill
func (o *Origins) HubInstalled(name string) bool {
	if o.hub == nil {
		o.hub = o.scope.hubNames()
	}
	return o.hub[name]
}

// Whether the skill is built in
func (o *Origins) Bundled(name string) (bool, error) {
	if !o.builtinRead {
		o.builtin, o.builtinErr = o.scope.bundledNames()
		o.builtinRead = true
	}
	return o.builtin[name], o.builtinErr
}

// Whether the path lies in an extra skill folder or a trusted project's, which belong to others and are never changed by maintenance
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

// Folder of the skill of the name in the profile's own folder, never in an extra one: the first in path order declaring it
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

// Folder of the skill of the name in an extra folder or the folder new skills are made in: the first in their order declaring it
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

// Names of the archived skills
func (o *Origins) Archived() ([]string, error) {
	if !o.archivedRead {
		o.archived, o.archivedErr = o.scope.Archived()
		o.archivedRead = true
	}
	return slices.Clone(o.archived), o.archivedErr
}

// Whether the archive holds a skill of the name, under it or with the time it was archived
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

// Whether the curator may manage the skill: one of the profile's own folder or its archive yes, a built in one only with
// curator.prune_builtins, hub and extra folder ones never, nor a name no skill has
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

// Where a skill comes from: hub, bundled, external or agent, the last for any of the profile's own folder, whose record says who made it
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

// Why the curator may not manage the skill of the name, nil when it may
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
		return fmt.Errorf("Skill '%s' is installed from the hub, so the curator never changes it.", name)
	case provenance == "bundled":
		return fmt.Errorf("Skill '%s' comes with icebath. Turn on Bundled in the curator's options to let it manage bundled skills.", name)
	case provenance == "external":
		return fmt.Errorf("Skill '%s' is in one of your extra skills folders, which the curator never changes.", name)
	}
	return fmt.Errorf("There is no skill named %s.", name)
}

// Starts the inactivity clock of a skill the curator may manage the first time it is seen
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

// Sets the lifecycle state of a skill the curator may manage, refusing any other with why
func (o *Origins) SetState(ctx context.Context, name, state string) error {
	return o.scope.setState(ctx, name, state, o)
}

// Whether the curator may manage the skill: one of the profile's own folder or its archive yes, a built in one only with
// curator.prune_builtins, hub and extra folder ones never, nor a name no skill has
func (s *Scope) Eligible(name, path string) (bool, error) {
	return s.Origins().Eligible(name, path)
}

// Why the curator may not manage the skill of the name, nil when it may
func (s *Scope) Unmanaged(name string) error {
	return s.Origins().Unmanaged(name)
}

// Setting of the curator that lets it archive built in skills. The curator's own section registers it
const PruneBuiltins = "curator.prune_builtins"

// Where a skill comes from: hub, bundled, external or agent, the last for any of the profile's own folder, whose record says who made it
func (s *Scope) Provenance(name string) (string, error) {
	return s.Origins().Provenance(name)
}

// Moves a skill the curator may manage into the archive, under its name or with the time when that is taken
func (s *Scope) Archive(ctx context.Context, name string) (string, error) {
	origins := s.Origins()
	dir := origins.local(name)
	if dir == "" && origins.external(name) != "" {
		return "", fmt.Errorf("Skill '%s' is in one of your extra skills folders, which the curator never changes.", name)
	}
	eligible, err := origins.Eligible(name, dir)
	if err != nil {
		return "", err
	}
	if !eligible {
		if origins.HubInstalled(name) {
			return "", fmt.Errorf("Skill '%s' is installed from the hub, so it is never archived. Uninstall it in /skills instead.", name)
		}
		return "", fmt.Errorf("Skill '%s' comes with icebath. Turn on Bundled in the curator's options to allow archiving it.", name)
	}
	if dir == "" {
		return "", fmt.Errorf("Skill '%s' was not found.", name)
	}
	dest := filepath.Join(s.ArchiveDir(), name)
	if err := os.MkdirAll(s.ArchiveDir(), 0o755); err != nil {
		return "", fmt.Errorf("The archive folder could not be made: %s.", pathError(err))
	}
	if fsx.Exists(dest) {
		dest = filepath.Join(s.ArchiveDir(), filepath.Base(dir)+"-"+time.Now().UTC().Format("20060102150405"))
	}
	return dest, s.relocate(ctx, dir, dest, name, "archive")
}

// Moves an archived skill back into the profile's folder, never over a hub or built in skill of the name
func (s *Scope) Restore(ctx context.Context, name string) (string, error) {
	if s.HubInstalled(name) {
		return "", fmt.Errorf("Skill '%s' is installed from the hub now, so bringing the archived one back would hide it.", name)
	}
	bundled, err := s.Bundled(name)
	if err != nil {
		return "", err
	}
	if bundled && !s.Config.GetBool(PruneBuiltins) {
		return "", fmt.Errorf("Skill '%s' comes with icebath now, so bringing the archived one back would hide it.", name)
	}
	if !fsx.Exists(s.ArchiveDir()) {
		return "", errors.New("Nothing is archived.")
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
		return "", errors.New("A skill is already at " + dest + ", so the archived one stays archived.")
	}
	return dest, s.relocate(ctx, found[0], dest, name, "restore")
}

// Moves a skill folder for an archive or a restore, logged in the change log, with the suppressed list and its state following
func (s *Scope) relocate(ctx context.Context, src, dest, name, action string) error {
	archiving := action == "archive"
	before := s.capture(src, name)
	if err := move(src, dest); err != nil {
		return fmt.Errorf("Skill '%s' could not be moved for the %s: %s.", name, action, pathError(err))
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
	// The skills are scanned again, so what looks a skill up by name finds it where it went
	s.registry.Forget()
	state := StateActive
	if archiving {
		state = StateArchived
	}
	if err := s.setState(ctx, name, state, nil); err != nil {
		return err
	}
	s.log(ctx, action, name, change{before: before, captured: true, after: dest})
	return nil
}

// Renames a folder, copying it across file systems
func move(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dest); err == nil {
		return nil
	}
	if err := copyTree(os.DirFS(src), ".", dest, false, false); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

// Deletes the folder of an archived skill for good, logged in the change log so a rollback can bring it back
func (s *Scope) Purge(ctx context.Context, name string) error {
	dir := filepath.Join(s.ArchiveDir(), name)
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || !fsx.IsDir(dir) {
		return fmt.Errorf("Skill '%s' is not in the archive.", name)
	}
	before := s.capture(dir, name)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("The archived skill could not be deleted: %s.", pathError(err))
	}
	s.registry.Forget()
	s.log(ctx, "purge", name, change{before: before, captured: true})
	return nil
}

// Names of the archived skills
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

// Folders of the skills the user locked, by name, resolved: the file and terminal tools refuse changes under them with LockRefusal. A lock
// is kept under the name the skill declares, which its folder need not share, so a folder is found by either. An error when the lock record
// can't be read, where SkillDirs gives the folders every guard then counts as locked
func (s *Scope) LockedDirs() (map[string]string, error) {
	names, err := s.LockedNames()
	if err != nil || len(names) == 0 {
		return nil, err
	}
	return s.foldersNamed(func(name string) bool { return slices.Contains(names, name) }), nil
}

// Every skill folder of the profile's skill folders, by its folder's name and by the name its SKILL.md declares, resolved, the first found
// for each name winning: what the lock guards count as locked while the lock record can't be read
func (s *Scope) SkillDirs() map[string]string {
	return s.foldersNamed(func(string) bool { return true })
}

// Skill folders of the profile's skill folders by the names wanted, in one walk of them: each by its folder's name and by the name its
// SKILL.md declares, resolved, the first found for each name winning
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
