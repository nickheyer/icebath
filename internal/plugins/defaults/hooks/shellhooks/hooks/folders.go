package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// rescan is how long hook folder scans are cached before re-checking disk.
const rescan = 2 * time.Second

// Origin of a hook folder.
const (
	// FromProfile indicates a hook folder under the active profile directory.
	FromProfile = "profile"
	// FromShared indicates a hook folder under the shared directory, overridden by a profile folder with the same name.
	FromShared = "shared"
)

// Folder describes a discovered hook folder and its approval status.
type Folder struct {
	folders.Found
	// FromProfile or FromShared.
	From string
	// Disabled by profile configuration.
	Off bool
	// Allowed reflects approval for the current manifest and referenced files, and Changed a drift since approval.
	Allowed, Changed bool
	// Approval timestamp from the allowlist, or empty if unapproved or auto-accepted.
	ApprovedAt string
	// Unasked is true when auto-accept allows the folder without explicit user approval.
	Unasked bool
}

// Approval returns whether the folder may run, and why.
func (f Folder) Approval() Approval {
	switch {
	case f.Err != nil:
		return ApprovalUnreadable
	case f.Off:
		return ApprovalOff
	case f.Changed && !f.Unasked:
		return ApprovalChanged
	case f.Allowed:
		return ApprovalAllowed
	case f.Unasked:
		return ApprovalAutomatic
	}
	return ApprovalNotAllowed
}

// State returns a display label for the folder status.
func (f Folder) State() string {
	return f.Approval().Label()
}

// Runs reports whether the folder hook is active and permitted to execute.
func (f Folder) Runs() bool {
	return f.Err == nil && !f.Off && (f.Allowed || f.Unasked)
}

// Pending reports whether the folder waits for approval: readable, on, and neither approved nor approved automatically.
func (f Folder) Pending() bool {
	return f.Err == nil && !f.Off && !f.Runs()
}

// Present reports whether the folder command binary exists and is executable.
func (f Folder) Present() bool {
	if len(f.Folder.Argv) == 0 {
		return false
	}
	program := f.Folder.Argv[0]
	if !strings.ContainsAny(program, `/\`) {
		_, err := exec.LookPath(program)
		return err == nil
	}
	return fsx.IsFile(program) && usable(program, true)
}

// scanned caches the result of scanning hook folders along with file fingerprints.
type scanned struct {
	at    time.Time
	files string
	found []Folder
}

// roots returns the profile and shared hook folder directories in precedence order.
func roots(cfg *config.Config) [][2]string {
	return [][2]string{{FromProfile, filepath.Join(cfg.ProfileDir(cfg.Profile()), folders.Root)},
		{FromShared, filepath.Join(cfg.Dir(), folders.Root)}}
}

// reroot rewrites dir from oldRoot to newRoot when dir lies inside oldRoot, returning the moved path and true.
func reroot(dir, oldRoot, newRoot string) (string, bool) {
	rel, err := filepath.Rel(oldRoot, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return dir, false
	}
	return filepath.Join(newRoot, rel), true
}

// Roots returns the directories searched for hook folders, profile first then shared.
func Roots(cfg *config.Config) []string {
	var out []string
	for _, root := range roots(cfg) {
		out = append(out, root[1])
	}
	return out
}

// shellPoint reports whether name is a hook point that supports shell hooks.
func shellPoint(name string) bool {
	point, ok := hooks.PointOf(name)
	return ok && !point.NoShell
}

// looked computes a fingerprint of all HOOK.yaml manifests and referenced command files using fsx.Settled. Unsettled files include a
// timestamp so the next lookup rescans rather than using a stale cache.
func looked(cfg *config.Config, last []Folder) string {
	var b strings.Builder
	settled := true
	note := func(path string) {
		if version, still := fsx.Settled(path); version != "" {
			fmt.Fprintf(&b, "%s\x00%s\x00", path, version)
			settled = settled && still
		}
	}
	for _, root := range roots(cfg) {
		entries, err := os.ReadDir(root[1])
		if err != nil {
			continue
		}
		for _, entry := range entries {
			note(filepath.Join(root[1], entry.Name(), folders.Manifest))
		}
	}
	for _, f := range last {
		for _, file := range f.Folder.Files[min(1, len(f.Folder.Files)):] {
			note(file)
		}
	}
	if !settled {
		fmt.Fprintf(&b, "\x01%d", time.Now().UnixNano())
	}
	return b.String()
}

// scan loads hook folders for the profile, debounced to at most once every 2 seconds unless files change. Profile folders override shared
// folders with the same name.
func (r *Registrant) scan(cfg *config.Config) []Folder {
	now := time.Now()
	r.mu.Lock()
	p := r.state(cfg.Profile())
	last := p.found
	r.mu.Unlock()
	if last != nil && now.Sub(last.at) < rescan {
		return last.found
	}
	var before []Folder
	if last != nil {
		before = last.found
	}
	files := looked(cfg, before)
	if last != nil && last.files == files {
		r.mu.Lock()
		p.found = &scanned{at: now, files: files, found: last.found}
		r.mu.Unlock()
		return last.found
	}
	var found []Folder
	var names []string
	for _, root := range roots(cfg) {
		for _, each := range folders.Scan(root[1], shellPoint) {
			if slices.Contains(names, each.Base) {
				continue
			}
			names = append(names, each.Base)
			found = append(found, Folder{Found: each, From: root[0]})
		}
	}
	r.mu.Lock()
	p.found = &scanned{at: now, files: files, found: found}
	r.mu.Unlock()
	for _, f := range found {
		if f.Err != nil {
			r.warn(cfg.Profile(), "Skipping hook folder "+f.Dir+": "+f.Err.Error())
		}
		for _, note := range f.Folder.Notes {
			r.warn(cfg.Profile(), "Hook folder "+f.Dir+": "+note)
		}
	}
	if last != nil {
		r.tell(cfg.Profile())
	}
	return found
}

// Rescan makes the next hook folder lookup of the profile compare the files on disk again instead of reusing a scan from the last
// two seconds.
func (r *Registrant) Rescan(cfg *config.Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.state(cfg.Profile()); p.found != nil {
		p.found = &scanned{files: p.found.files, found: p.found.found}
	}
}

// Folders returns all hook folders configured for the profile along with their enabled and approval state.
func (r *Registrant) Folders(cfg *config.Config) []Folder {
	if !cfg.GetBool(shellconfig.Folders) {
		return nil
	}
	found := slices.Clone(r.scan(cfg))
	off := cfg.GetStringSlice(shellconfig.FoldersOff)
	list := r.list(cfg)
	accept := cfg.GetBool(shellconfig.AutoAccept)
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.state(cfg.Profile())
	for i := range found {
		f := &found[i]
		f.Off = slices.Contains(off, f.Base)
		if f.Err != nil {
			continue
		}
		digest := f.Folder.Digest
		approval := list.folders[f.Dir]
		given, _ := approval["digest"].(string)
		f.Allowed = given == digest || p.held[f.Dir] == digest || p.taken[f.Dir] == digest
		f.Changed = !f.Allowed && given != ""
		if at, ok := approval["approved_at"].(string); ok && given == digest {
			f.ApprovedAt = at
		}
		f.Unasked = accept && !f.Allowed
	}
	return found
}

// Folder returns the named hook folder for the profile, or false if not found.
func (r *Registrant) Folder(cfg *config.Config, name string) (Folder, bool) {
	for _, f := range r.Folders(cfg) {
		if f.Base == name {
			return f, true
		}
	}
	return Folder{}, false
}

// folderApprovals indexes allowlist folder entries by directory path, keeping the latest entry per folder.
func folderApprovals(doc map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	list, _ := doc["approvals"].([]any)
	for _, item := range list {
		entry, _ := item.(map[string]any)
		if dir, ok := entry["folder"].(string); ok && dir != "" {
			out[dir] = entry
		}
	}
	return out
}

// recordFolder saves an allowlist approval for the current digest of f and reports whether it reached the file. An approval the file
// cannot take is held in memory until the server restarts.
func (r *Registrant) recordFolder(cfg *config.Config, f Folder) (bool, error) {
	entry := map[string]any{"folder": f.Dir, "name": f.Folder.Name, "digest": f.Folder.Digest, "approved_at": stamp(time.Now())}
	saved, err := r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		kept := []any{}
		for _, item := range list {
			if held, _ := item.(map[string]any); held["folder"] != f.Dir {
				kept = append(kept, item)
			}
		}
		doc["approvals"] = append(kept, entry)
	})
	if err != nil || saved {
		return saved, err
	}
	r.mu.Lock()
	r.state(cfg.Profile()).held[f.Dir] = f.Folder.Digest
	r.mu.Unlock()
	r.tell(cfg.Profile())
	return false, nil
}

// AllowFolder approves the named hook folder for its current manifest and referenced files. It reports whether the approval reached
// the allowlist: an approval the allowlist cannot take holds in memory until the server restarts.
func (r *Registrant) AllowFolder(cfg *config.Config, name string) (bool, error) {
	f, ok := r.Folder(cfg, name)
	switch {
	case !ok:
		return false, &Refusal{Message: "Hook folder " + name + " does not exist."}
	case f.Err != nil:
		return false, &Refusal{Message: "Cannot allow hook folder " + name + ": " + strs.Lower(f.Err.Error())}
	}
	return r.recordFolder(cfg, f)
}

// RevokeFolder removes allowlist and in-memory approvals for the named hook folder and reports whether an approval existed.
func (r *Registrant) RevokeFolder(cfg *config.Config, name string) (bool, error) {
	f, ok := r.Folder(cfg, name)
	if !ok {
		return false, &Refusal{Message: "Hook folder " + name + " does not exist."}
	}
	r.mu.Lock()
	p := r.state(cfg.Profile())
	_, held := p.held[f.Dir]
	delete(p.held, f.Dir)
	delete(p.taken, f.Dir)
	r.mu.Unlock()
	removed := false
	saved, err := r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		kept := []any{}
		for _, item := range list {
			if entry, _ := item.(map[string]any); entry["folder"] == f.Dir {
				removed = true
				continue
			}
			kept = append(kept, item)
		}
		doc["approvals"] = kept
	})
	switch {
	case err != nil:
		return held, err
	case !saved && removed:
		return held, unwritten(Allowlist(cfg), "hook folder "+name)
	}
	return removed || held, nil
}

// SwitchFolder enables or disables the named hook folder for the profile and returns a status message.
func (r *Registrant) SwitchFolder(cfg *config.Config, name string, on bool) (string, error) {
	if _, ok := r.Folder(cfg, name); !ok {
		return "", &Refusal{Message: "Hook folder " + name + " does not exist."}
	}
	off := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(shellconfig.FoldersOff)), func(each string) bool { return each == name })
	said := "Hook folder " + name + " is enabled."
	if !on {
		off = append(off, name)
		said = "Hook folder " + name + " is disabled. Its files remain on disk, but it will not run."
	}
	slices.Sort(off)
	if err := cfg.Set(shellconfig.FoldersOff, off); err != nil {
		return "", err
	}
	r.tell(cfg.Profile())
	return said, nil
}

// acceptFolders approves all unapproved hook folders for the profile, holding approvals in memory if the allowlist file is not
// writable. It reports how many it approved and whether any of those holds only in memory.
func (r *Registrant) acceptFolders(cfg *config.Config) (int, bool, error) {
	var errs []error
	count, unsaved := 0, false
	for _, f := range r.Folders(cfg) {
		if f.Err != nil || f.Allowed {
			continue
		}
		saved, err := r.recordFolder(cfg, f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		count++
		unsaved = unsaved || !saved
		log.Info().Msgf("hook folder approved by HooksService.Accept: %s", f.Dir)
	}
	return count, unsaved, errors.Join(errs...)
}

// takeFolder records an auto-accept approval once per hook folder digest.
func (r *Registrant) takeFolder(cfg *config.Config, f Folder) {
	r.mu.Lock()
	p := r.state(cfg.Profile())
	done := p.taken[f.Dir] == f.Folder.Digest
	p.taken[f.Dir] = f.Folder.Digest
	r.mu.Unlock()
	if done {
		return
	}
	if _, err := r.recordFolder(cfg, f); err != nil {
		log.Warn().Msgf("hook folder approval could not be recorded: %s: %v", f.Dir, err)
		return
	}
	log.Info().Msgf("hook folder approved by Automatic approval: %s", f.Dir)
}

// folderHooks builds hook callbacks for active hook folders and logs a one-time warning for unapproved folders.
func (r *Registrant) folderHooks(cfg *config.Config) []hooks.Hook {
	var out []hooks.Hook
	for _, f := range r.Folders(cfg) {
		switch {
		case f.Err != nil, f.Off:
			continue
		case f.Changed && !f.Unasked:
			r.warn(cfg.Profile(), "Hook folder "+f.Dir+" changed after approval and will not run. Review it, then approve it again with "+
				Slash("folder", f.Base, "allow")+".")
			continue
		case !f.Runs():
			r.warn(cfg.Profile(), "Hook folder "+f.Dir+" is not approved and will not run. Approve it with "+Slash("folder", f.Base, "allow")+
				", or turn on automatic approval with "+Slash("auto-accept", "on")+".")
			continue
		case f.Unasked:
			r.takeFolder(cfg, f)
		}
		var points []string
		heard := map[string][]folders.Event{}
		for _, event := range f.Folder.Events {
			for _, point := range event.Points {
				if !event.Folder {
					out = append(out, hooks.Hook{Point: point, Name: fmt.Sprintf("hook_folder[%s:%s]", f.Base, point), Owner: "shellhooks",
						Run: r.asShell(cfg, f, point)})
					continue
				}
				if _, seen := heard[point]; !seen {
					points = append(points, point)
				}
				heard[point] = append(heard[point], event)
			}
		}
		for _, point := range points {
			var names []string
			for _, event := range heard[point] {
				names = append(names, event.Name)
			}
			out = append(out, hooks.Hook{Point: point, Name: fmt.Sprintf("hook_folder[%s:%s]", f.Base, strings.Join(names, ",")),
				Owner: "shellhooks", Run: r.asFolder(cfg, f, point, heard[point])})
		}
	}
	return out
}

// asFolder returns a callback for folder-level events mapped to point.
func (r *Registrant) asFolder(cfg *config.Config, f Folder, point string, events []folders.Event) func(context.Context,
	hooks.Event) (*hooks.Result, error) {
	return func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
		fields := hooks.Payload(event)
		fired, ok := folders.Fired(point, fields)
		if !ok || !slices.ContainsFunc(events, func(e folders.Event) bool { return e.Runs(fired) }) || cfg.Away() != nil {
			return nil, nil
		}
		run, answer, err := r.runFolder(ctx, cfg, f, fired, fields)
		if err != nil {
			return nil, err
		}
		r.ran(cfg, FolderKey(f.Dir), run, f.Folder.Timeout, false)
		if strings.HasPrefix(fired, folders.CommandOf) {
			return result(decided(folders.Decide(answer))), nil
		}
		return nil, nil
	}
}

// asShell returns a callback that invokes the folder command using the standard shell hook input/output protocol.
func (r *Registrant) asShell(cfg *config.Config, f Folder, point string) func(context.Context, hooks.Event) (*hooks.Result, error) {
	spec := Spec{Event: point, Command: f.Folder.Command, Written: f.Folder.Command, Timeout: f.Folder.Timeout}
	blocking := false
	if p, ok := hooks.PointOf(point); ok {
		blocking = p.Blocking
	}
	return func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
		// A profile a plugin runs elsewhere has its hooks run by that backend, never by a process on this host.
		if cfg.Away() != nil {
			return nil, nil
		}
		run, err := r.runAsShell(ctx, cfg, f, spec, hooks.Payload(event))
		if err != nil {
			return nil, err
		}
		r.ran(cfg, FolderKey(f.Dir), run, f.Folder.Timeout, blocking)
		return result(run.Directive), nil
	}
}

// runFolder executes the folder command once with a folder-hook JSON payload and parses any JSON object output.
func (r *Registrant) runFolder(ctx context.Context, cfg *config.Config, f Folder, fired string, fields map[string]any) (*Run, map[string]any,
	error) {
	stdin, err := encode(ordered{{"hook_event_name", fired}, {"context", folders.Context(fired, fields, r.where(cfg, fields))},
		{"cwd", folder(ctx, cfg)}, {"profile", cfg.Profile()}}, false)
	if err != nil {
		return nil, nil, err
	}
	run, err := r.exec(ctx, cfg, f.Folder.Argv, shownFirst(f.Folder.Command, f.Folder.Argv[0]), f.Dir, f.Folder.Timeout, stdin)
	if err != nil {
		return nil, nil, err
	}
	if ended, problem := outcome(run, f.Folder.Timeout, false); ended != RanWell {
		log.Warn().Msgf("hook folder %s failed on %s: %s", f.Dir, fired, problem)
		return run, nil, nil
	}
	if run.cutStdout() {
		return run, nil, nil
	}
	answer := answerOf(run.Stdout)
	run.Directive = answer
	return run, answer, nil
}

// runAsShell executes the folder command once using the standard shell hook payload and directive parser.
func (r *Registrant) runAsShell(ctx context.Context, cfg *config.Config, f Folder, spec Spec, fields map[string]any) (*Run, error) {
	stdin, err := encode(input(ctx, cfg, spec.Event, fields), false)
	if err != nil {
		return nil, err
	}
	run, err := r.exec(ctx, cfg, f.Folder.Argv, shownFirst(f.Folder.Command, f.Folder.Argv[0]), f.Dir, f.Folder.Timeout, stdin)
	if err != nil {
		return nil, err
	}
	run.Directive = evaluate(spec, run)
	return run, nil
}

// shownFirst returns the display binary name from command, falling back to runs if parsing fails.
func shownFirst(command, runs string) string {
	words, err := strs.Shell(command)
	if err != nil || len(words) == 0 {
		return runs
	}
	return words[0]
}

// answerOf parses stdout as a JSON object, returning nil if empty or invalid.
func answerOf(stdout string) map[string]any {
	var answer map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &answer) != nil {
		return nil
	}
	return answer
}

// where returns the chat context associated with the session in fields, if available.
func (r *Registrant) where(cfg *config.Config, fields map[string]any) folders.Chat {
	if r.chats == nil || r.chats.Host() == nil {
		return folders.Chat{}
	}
	session := ""
	for _, key := range []string{"session_id", "session_key", "new_session_id"} {
		if session, _ = fields[key].(string); session != "" {
			break
		}
	}
	if session == "" {
		return folders.Chat{}
	}
	apps := r.chats.Host()
	app, chat, ok := apps.Where(cfg.Profile(), session)
	if !ok {
		return folders.Chat{}
	}
	person, _ := apps.Who(cfg.Profile(), session)
	return folders.Chat{Platform: app, User: person.ID, ID: chat.ID, Thread: chat.Thread, Kind: chat.Kind}
}

// TestFolder runs the named hook folder once against a sample payload without updating run statistics.
func (r *Registrant) TestFolder(ctx context.Context, cfg *config.Config, name, event string) (*Run, error) {
	f, ok := r.Folder(cfg, name)
	switch {
	case !ok:
		return nil, &Refusal{Message: "Hook folder " + name + " does not exist."}
	case f.Err != nil:
		return nil, &Refusal{Message: "Cannot run hook folder " + name + ": " + strs.Lower(f.Err.Error())}
	}
	at := slices.IndexFunc(f.Folder.Events, func(e folders.Event) bool { return event == "" || e.Name == event })
	if at < 0 {
		return nil, &Refusal{Message: "Hook folder " + name + " is not configured for " + event + "."}
	}
	chosen := f.Folder.Events[at]
	point := chosen.Points[0]
	fields := Sample(point, "")
	if !chosen.Folder {
		return r.runAsShell(ctx, cfg, f, Spec{Event: point, Command: f.Folder.Command, Written: f.Folder.Command, Timeout: f.Folder.Timeout},
			fields)
	}
	if command, ok := strings.CutPrefix(chosen.Name, folders.CommandOf); ok && command != "*" {
		fields["command"] = command
	}
	if chosen.Name == folders.ReactionRemoved {
		fields["payload"] = map[string]any{"emojis": []any{"👍"}, "removed": true, "user_id": "test-user", "chat_id": "test-chat"}
	}
	fired, ok := folders.Fired(point, fields)
	if !ok {
		fired = chosen.Name
	}
	run, answer, err := r.runFolder(ctx, cfg, f, fired, fields)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(fired, folders.CommandOf) && answer != nil {
		run.Directive = decided(folders.Decide(answer))
	}
	return run, nil
}
