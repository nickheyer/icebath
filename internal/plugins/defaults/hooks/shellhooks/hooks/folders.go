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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long the hook folders of a profile as last read are used before their files are looked at again, so a folder dropped in or changed
// is taken up within it and a firing of every piece of a reply costs no look at the disk
const rescan = 2 * time.Second

// Where a hook folder comes from
const (
	// The hooks folder of the profile's own folder
	FromProfile = "profile"
	// The hooks folder of the folder every profile shares, which a folder of the profile's of the same name stands in for
	FromShared = "shared"
)

// One hook folder of a profile, as last read, with how it stands
type Folder struct {
	folders.Found
	// FromProfile or FromShared
	From string
	// Turned off by the profile's settings, so it does not run
	Off bool
	// Allowed for what HOOK.yaml and the files its command names hold now, so it runs. And allowed for what they held before, so it asks
	// again
	Allowed, Changed bool
	// When it was allowed, empty when the allowlist does not say or it runs with no approval of its own
	ApprovedAt string
	// It runs though nobody allowed it, because Run without asking lets every hook run
	Unasked bool
}

// How the folder stands in the words every page and command shows
func (f Folder) State() string {
	switch {
	case f.Err != nil:
		return "Can't be read"
	case f.Off:
		return "Off"
	case f.Changed && !f.Unasked:
		return "Changed since you allowed it"
	case f.Allowed, f.Unasked:
		return "Allowed"
	}
	return "Not allowed"
}

// Whether the folder's hook runs on its events
func (f Folder) Runs() bool {
	return f.Err == nil && !f.Off && (f.Allowed || f.Unasked)
}

// Whether the program the folder's command runs is there and may run: a file named by a path that may be run, otherwise a name found on the
// PATH of this process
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

// The hook folders of a profile as last read: when, what their files said of themselves then, and what they declared
type scanned struct {
	at    time.Time
	files string
	found []Folder
}

// Folders of hook folders of the profile, each with where it comes from: its own, then the one every profile shares
func roots(cfg *config.Config) [][2]string {
	return [][2]string{{FromProfile, filepath.Join(cfg.ProfileDir(cfg.Profile()), folders.Root)},
		{FromShared, filepath.Join(cfg.Dir(), folders.Root)}}
}

// Where a hook folder of the profile is dropped: the hooks folder of the profile, then the one every profile shares
func Roots(cfg *config.Config) []string {
	var out []string
	for _, root := range roots(cfg) {
		out = append(out, root[1])
	}
	return out
}

// Whether a name is a hook point a shell hook may run on
func shellPoint(name string) bool {
	point, ok := hooks.PointOf(name)
	return ok && !point.NoShell
}

// What the files of the hook folders say of themselves now: the HOOK.yaml of each folder of both folders of hook folders, and every other
// file the commands of those read last named, each by its version (fsx.Settled). While one changed a moment ago, as a change right after
// it may keep its version, the fingerprint ends in the time of the look, so no two looks then are taken for the same files and the folders
// are read again: a hook changed since it was allowed must never run on what was read of it before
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

// The hook folders of the profile, read again once their files changed, looked at at most every 2 seconds: those of its own folder, then
// those of the folder every profile shares that none of its own stands in for by name. What does not read is warned about once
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
			r.warn(cfg.Profile(), "The hook folder "+f.Dir+" is left out: "+f.Err.Error())
		}
		for _, note := range f.Folder.Notes {
			r.warn(cfg.Profile(), "The hook folder "+f.Dir+": "+note)
		}
	}
	return found
}

// Every hook folder of the profile with how it stands: off, allowed for what it holds now, changed since it was allowed, or running
// unasked while Run without asking is on. None while the profile's settings leave hook folders out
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

// The hook folder of the name, false for none
func (r *Registrant) Folder(cfg *config.Config, name string) (Folder, bool) {
	for _, f := range r.Folders(cfg) {
		if f.Base == name {
			return f, true
		}
	}
	return Folder{}, false
}

// Approval of each hook folder the allowlist holds, by the folder: the last one given of each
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

// Puts the hook folder on the allowlist for what its HOOK.yaml and the files its command names hold now, in place of any approval of it
func (r *Registrant) recordFolder(cfg *config.Config, f Folder) error {
	entry := map[string]any{"folder": f.Dir, "name": f.Folder.Name, "digest": f.Folder.Digest, "approved_at": stamp(time.Now())}
	return r.update(cfg, func(doc map[string]any) {
		list, _ := doc["approvals"].([]any)
		kept := []any{}
		for _, item := range list {
			if held, _ := item.(map[string]any); held["folder"] != f.Dir {
				kept = append(kept, item)
			}
		}
		doc["approvals"] = append(kept, entry)
	})
}

// Allows the hook folder of the name to run for what its HOOK.yaml and the files its command names hold now, as the hooks screen does; a
// change of any of them asks again
func (r *Registrant) AllowFolder(cfg *config.Config, name string) error {
	f, ok := r.Folder(cfg, name)
	switch {
	case !ok:
		return &Refusal{Message: "There is no hook folder " + name + "."}
	case f.Err != nil:
		return &Refusal{Message: "The hook folder " + name + " can't be allowed, because " + strs.Lower(f.Err.Error())}
	}
	return r.recordFolder(cfg, f)
}

// Takes every approval of the hook folder of the name off the allowlist, the folder staying where it is. Whether there was one
func (r *Registrant) RevokeFolder(cfg *config.Config, name string) (bool, error) {
	f, ok := r.Folder(cfg, name)
	if !ok {
		return false, &Refusal{Message: "There is no hook folder " + name + "."}
	}
	r.mu.Lock()
	p := r.state(cfg.Profile())
	_, held := p.held[f.Dir]
	delete(p.held, f.Dir)
	delete(p.taken, f.Dir)
	r.mu.Unlock()
	removed := false
	err := r.update(cfg, func(doc map[string]any) {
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
	return removed || held, err
}

// Turns the hook folder of the name on or off for the profile, the folder and its approval kept either way. What was done, in a sentence
func (r *Registrant) SwitchFolder(cfg *config.Config, name string, on bool) (string, error) {
	if _, ok := r.Folder(cfg, name); !ok {
		return "", &Refusal{Message: "There is no hook folder " + name + "."}
	}
	off := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(shellconfig.FoldersOff)), func(each string) bool { return each == name })
	said := "The hook folder " + name + " is on."
	if !on {
		off = append(off, name)
		said = "The hook folder " + name + " is off. It stays where it is and no longer runs."
	}
	slices.Sort(off)
	if err := cfg.Set(shellconfig.FoldersOff, off); err != nil {
		return "", err
	}
	return said, nil
}

// Allows every hook folder of the profile not allowed for what it holds now, as a launch with --accept-hooks does: each recorded on the
// allowlist, and held for the life of this process when the allowlist could not keep it
func (r *Registrant) acceptFolders(cfg *config.Config) error {
	var errs []error
	var accepted []Folder
	for _, f := range r.Folders(cfg) {
		if f.Err != nil || f.Allowed {
			continue
		}
		if err := r.recordFolder(cfg, f); err != nil {
			errs = append(errs, err)
			continue
		}
		accepted = append(accepted, f)
		log.Info().Msgf("hook folder auto-approved via --accept-hooks / env / config: %s", f.Dir)
	}
	saved := r.list(cfg).folders
	r.mu.Lock()
	p := r.state(cfg.Profile())
	for _, f := range accepted {
		if given, _ := saved[f.Dir]["digest"].(string); given != f.Folder.Digest {
			p.held[f.Dir] = f.Folder.Digest
		}
	}
	r.mu.Unlock()
	return errors.Join(errs...)
}

// Records the approval the auto accept setting gives a hook folder whose files the allowlist lacks, once for each digest of them
func (r *Registrant) takeFolder(cfg *config.Config, f Folder) {
	r.mu.Lock()
	p := r.state(cfg.Profile())
	done := p.taken[f.Dir] == f.Folder.Digest
	p.taken[f.Dir] = f.Folder.Digest
	r.mu.Unlock()
	if done {
		return
	}
	if err := r.recordFolder(cfg, f); err != nil {
		log.Warn().Msgf("hook folder approval could not be recorded: %s: %v", f.Dir, err)
		return
	}
	log.Info().Msgf("hook folder auto-approved via --accept-hooks / env / config: %s", f.Dir)
}

// Callbacks of the hook folders of the profile that run: each event of hook folders heard once on each point it stands for, a folder's events
// that share a point run once for a firing of it, and each hook point a folder names by its own name run as a shell hook of the settings is.
// A folder that waits to be allowed is warned about once
func (r *Registrant) folderHooks(cfg *config.Config) []hooks.Hook {
	var out []hooks.Hook
	for _, f := range r.Folders(cfg) {
		switch {
		case f.Err != nil, f.Off:
			continue
		case f.Changed && !f.Unasked:
			r.warn(cfg.Profile(), "The hook folder "+f.Dir+" changed since you allowed it, so it does not run. Allow it again in /hooks.")
			continue
		case !f.Runs():
			r.warn(cfg.Profile(), "The hook folder "+f.Dir+" is not allowed, so it does not run. Allow it in /hooks, or turn on "+
				shellconfig.AutoAccept+".")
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

// Callback of a folder's events of hook folders on one point: for a firing that is one of them, the command run with the event as hook
// folders read it, and the answer of the hook of a slash command handed back
func (r *Registrant) asFolder(cfg *config.Config, f Folder, point string, events []folders.Event) func(context.Context,
	hooks.Event) (*hooks.Result, error) {
	return func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
		fields := hooks.Payload(event)
		fired, ok := folders.Fired(point, fields)
		if !ok || !slices.ContainsFunc(events, func(e folders.Event) bool { return e.Runs(fired) }) {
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

// Callback of a hook point a folder names by its own name: its command run in the folder as a shell hook of the settings runs, with the
// event as a shell hook reads it and its answer read as one
func (r *Registrant) asShell(cfg *config.Config, f Folder, point string) func(context.Context, hooks.Event) (*hooks.Result, error) {
	spec := Spec{Event: point, Command: f.Folder.Command, Written: f.Folder.Command, Timeout: f.Folder.Timeout}
	blocking := false
	if p, ok := hooks.PointOf(point); ok {
		blocking = p.Blocking
	}
	return func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
		run, err := r.runAsShell(ctx, cfg, f, spec, hooks.Payload(event))
		if err != nil {
			return nil, err
		}
		r.ran(cfg, FolderKey(f.Dir), run, f.Folder.Timeout, blocking)
		return result(run.Directive), nil
	}
}

// Runs the folder's command once in the folder on an event of hook folders, handed on its input the event's name, its context, the folder of
// the turn and the profile: how it ran, and what it answered when it ended well with a JSON object, as hook folders answer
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
	answer := answerOf(run.Stdout)
	run.Directive = answer
	return run, answer, nil
}

// Runs the folder's command once in the folder on a hook point it names by its own name, as a shell hook of the settings runs: how it ran,
// its answer read as a shell hook's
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

// First word of a command as a user is shown it, the word as it runs when the command does not read as words
func shownFirst(command, runs string) string {
	words, err := strs.Shell(command)
	if err != nil || len(words) == 0 {
		return runs
	}
	return words[0]
}

// The JSON object a command printed, nil for nothing, no JSON or no object
func answerOf(stdout string) map[string]any {
	var answer map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &answer) != nil {
		return nil
	}
	return answer
}

// Where the session a firing names talks, as the chat apps say: the app, who last wrote there, the chat and its thread and kind; empty
// for a session no chat talks to, and where no chat apps are handed over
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

// Runs the hook folder of the name once on a sample of one of its events, the first when none is named, as the hooks screen and the
// doctor test it: how it ran, its answer as the directive. The run is not counted among its runs
func (r *Registrant) TestFolder(ctx context.Context, cfg *config.Config, name, event string) (*Run, error) {
	f, ok := r.Folder(cfg, name)
	switch {
	case !ok:
		return nil, &Refusal{Message: "There is no hook folder " + name + "."}
	case f.Err != nil:
		return nil, &Refusal{Message: "The hook folder " + name + " can't run, because " + strs.Lower(f.Err.Error())}
	}
	at := slices.IndexFunc(f.Folder.Events, func(e folders.Event) bool { return event == "" || e.Name == event })
	if at < 0 {
		return nil, &Refusal{Message: "The hook folder " + name + " does not run on " + event + "."}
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
