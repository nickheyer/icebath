// Package hooks executes configured shell hooks, hook folders, and outbound webhooks for agent events.
package hooks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Registrant manages shell hooks, hook folders, and outbound webhooks across profiles.
type Registrant struct {
	// Package manager providing Git Bash for shell scripts on Windows.
	packages *packages.Packages
	// Terminal runner supplying profile-scoped environment variables without cross-profile credentials.
	terminal *terminal.Terminal
	mu       sync.Mutex
	profiles map[string]*profile
	// Pending outbound webhook delivery queue.
	outbound *queue
	// Chat gateway registry used to look up session origin metadata, or nil if unset.
	chats *gateway.Registry
	// Per-profile execution and failure history.
	book *book
	// Hook registry providing event point definitions and fire sites.
	points *hooks.Registry
}

// profile stores per-profile cached state for configured hooks, approvals, and warnings.
type profile struct {
	// Cached parsed hook specs and config snapshot key.
	read     string
	specs    []Spec
	complete bool
	parsed   bool
	// Cached outbound webhook targets and config snapshot key.
	posted  string
	targets []*Target
	listed  bool
	// Currently registered hook specs in registration order.
	wired []Spec
	// Launch-accepted hooks held in memory when the allowlist file is not writable.
	launched map[pair]bool
	// Hooks already recorded by auto-accept in this process.
	accepted map[pair]bool
	// Deduplicated warning messages already emitted.
	warned map[string]bool
	// Cached allowlist snapshot.
	list *listed
	// Cached hook folder scan snapshot.
	found *scanned
	// Launch-accepted and auto-accepted folder digests held in memory, keyed by folder path.
	held, taken map[string]string
}

func Register(registry *hooks.Registry, manager *packages.Packages, commands *terminal.Terminal) *Registrant {
	r := &Registrant{packages: manager, terminal: commands, profiles: map[string]*profile{}, outbound: newQueue(), book: newBook(),
		points: registry}
	registry.Register(r)
	return r
}

// Unfired reports whether no component in icebath emits point, returning false if no hook host is registered.
func (r *Registrant) Unfired(point string) bool {
	host := r.points.Host()
	return host != nil && len(host.Fired(point)) == 0
}

// Idle returns event names from f that are not emitted by any registered component.
func (r *Registrant) Idle(f Folder) []string {
	var out []string
	for _, event := range f.Folder.Events {
		if !slices.ContainsFunc(event.Points, func(point string) bool { return !r.Unfired(point) }) {
			out = append(out, event.Name)
		}
	}
	return out
}

// Unposted returns event names from target that are not emitted by any registered component.
func (r *Registrant) Unposted(target *Target) []string {
	var out []string
	for _, event := range target.Events {
		if r.Unfired(event) {
			out = append(out, event)
		}
	}
	return out
}

// Hears sets the chat gateway registry used to resolve session chat metadata for hook folders.
func (r *Registrant) Hears(chats *gateway.Registry) {
	r.chats = chats
}

// state returns the profile state for name, initializing it if needed. Caller must hold r.mu.
func (r *Registrant) state(name string) *profile {
	p := r.profiles[name]
	if p == nil {
		p = &profile{launched: map[pair]bool{}, accepted: map[pair]bool{}, warned: map[string]bool{}, held: map[string]string{},
			taken: map[string]string{}}
		r.profiles[name] = p
	}
	return p
}

// warn logs text once at warn level per profile, logging subsequent repeats at debug level.
func (r *Registrant) warn(name, text string) {
	r.mu.Lock()
	p := r.state(name)
	seen := p.warned[text]
	p.warned[text] = true
	r.mu.Unlock()
	if seen {
		log.Debug().Msg(text)
		return
	}
	log.Warn().Msg(text)
}

// configured returns the parsed hook specs for the profile, reparsing only when the raw or expanded config changes.
func (r *Registrant) configured(cfg *config.Config) ([]Spec, bool) {
	written := cfg.Written(shellconfig.Events)
	raw := cfg.Expanded(written)
	read, _ := encode([]any{written, raw}, false)
	r.mu.Lock()
	p := r.state(cfg.Profile())
	if p.parsed && p.read == read {
		specs, complete := p.specs, p.complete
		r.mu.Unlock()
		return specs, complete
	}
	r.mu.Unlock()
	specs, complete := r.specs(cfg.Profile(), written, raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	p.read, p.specs, p.complete, p.parsed = read, specs, complete, true
	return specs, complete
}

// Configured returns the configured shell hook specs for the profile.
func (r *Registrant) Configured(cfg *config.Config) []Spec {
	specs, _ := r.configured(cfg)
	return specs
}

// allowed returns approved hook pairs combining the allowlist file and in-memory launch approvals, plus allowlist readability.
func (r *Registrant) allowed(cfg *config.Config) (map[pair]bool, bool) {
	listed, readable := r.allowlist(cfg)
	return r.consented(cfg, listed), readable
}

// consented merges listed allowlist approvals with in-memory launch approvals, pruning launch entries now persisted on disk.
func (r *Registrant) consented(cfg *config.Config, listed map[pair]bool) map[pair]bool {
	allowed := maps.Clone(listed)
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.state(cfg.Profile())
	for consent := range p.launched {
		if allowed[consent] {
			delete(p.launched, consent)
			continue
		}
		allowed[consent] = true
	}
	return allowed
}

// Hooks returns active hook callbacks for approved shell hooks, hook folders, and outbound webhooks. Previously registered hooks remain
// active while the allowlist is unreadable or the events config has malformed entries so broken edits do not disarm guards.
func (r *Registrant) Hooks(cfg *config.Config) []hooks.Hook {
	specs, complete := r.configured(cfg)
	var wanted []Spec
	if len(specs) > 0 {
		allowed, readable := r.allowed(cfg)
		accept := cfg.GetBool(shellconfig.AutoAccept)
		for _, spec := range specs {
			switch {
			case allowed[spec.pair()]:
				wanted = append(wanted, spec)
			case accept:
				r.autoAccept(cfg, spec)
				wanted = append(wanted, spec)
			default:
				r.warn(cfg.Profile(), fmt.Sprintf("Shell hook for %s (%s) is not in %s and will not run. Approve it in /hooks or enable %s.",
					spec.Event, spec.Written, Allowlist(cfg), shellconfig.AutoAccept))
			}
		}
		if !(readable && complete) {
			reason := "an entry in " + shellconfig.Events + " is malformed"
			if !readable {
				reason = "the allowlist is unreadable"
			}
			r.warn(cfg.Profile(), fmt.Sprintf("shell hooks: %s, so removed or revoked hooks stay registered until it is fixed", reason))
		}
		complete = readable && complete
	}
	if complete {
		r.forget(cfg.Profile(), specs)
	}
	var out []hooks.Hook
	for _, spec := range r.wire(cfg.Profile(), wanted, complete) {
		out = append(out, hooks.Hook{Point: spec.Event, Name: fmt.Sprintf("shell_hook[%s:%s]", spec.Event, spec.Written),
			Owner: "shellhooks", Run: r.callback(cfg, spec)})
	}
	out = append(out, r.folderHooks(cfg)...)
	return append(out, r.posts(cfg)...)
}

// forget drops in-memory launch approvals for hooks no longer present in specs.
func (r *Registrant) forget(name string, specs []Spec) {
	configured := map[pair]bool{}
	for _, spec := range specs {
		configured[spec.pair()] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.state(name)
	for consent := range p.launched {
		if !configured[consent] {
			delete(p.launched, consent)
		}
	}
}

// autoAccept records an allowlist entry once when auto-accept is enabled.
func (r *Registrant) autoAccept(cfg *config.Config, spec Spec) {
	r.mu.Lock()
	p := r.state(cfg.Profile())
	done := p.accepted[spec.pair()]
	p.accepted[spec.pair()] = true
	r.mu.Unlock()
	if done {
		return
	}
	if err := r.record(cfg, spec.Event, spec.Written, spec.Command); err != nil {
		log.Warn().Msgf("shell hook approval could not be recorded: %s -> %s: %v", spec.Event, spec.Written, err)
		return
	}
	log.Info().Msgf("shell hook auto-approved via --accept-hooks / env / config: %s -> %s", spec.Event, spec.Written)
}

// wire reconciles registered hooks with wanted, preserving order and dropping removed entries only when complete is true.
func (r *Registrant) wire(name string, wanted []Spec, complete bool) []Spec {
	r.mu.Lock()
	p := r.state(name)
	want := map[key]Spec{}
	for _, spec := range wanted {
		if _, dup := want[spec.key()]; !dup {
			want[spec.key()] = spec
		}
	}
	var kept, gone []Spec
	have := map[key]bool{}
	for _, spec := range p.wired {
		if fresh, ok := want[spec.key()]; ok {
			kept = append(kept, fresh)
			have[spec.key()] = true
			continue
		}
		if !complete {
			kept = append(kept, spec)
			have[spec.key()] = true
			continue
		}
		gone = append(gone, spec)
	}
	var added []Spec
	for _, spec := range wanted {
		if !have[spec.key()] {
			have[spec.key()] = true
			kept = append(kept, spec)
			added = append(added, spec)
		}
	}
	p.wired = kept
	r.mu.Unlock()
	for _, spec := range added {
		matcher := cmp.Or(spec.Matcher.Written, "None")
		log.Info().Msgf("shell hook registered: %s -> %s (matcher=%s, timeout=%ds, fail_closed=%s)", spec.Event, spec.Written, matcher,
			spec.Timeout, show(spec.FailClosed))
	}
	slices.SortFunc(gone, func(a, b Spec) int { return strings.Compare(a.Event+"\x00"+a.Written, b.Event+"\x00"+b.Written) })
	for _, spec := range gone {
		log.Info().Msgf("shell hook unregistered (removed from config or allowlist): %s -> %s", spec.Event, spec.Written)
	}
	return kept
}

// callback builds the hook handler for spec, applying tool matcher filtering when applicable.
func (r *Registrant) callback(cfg *config.Config, spec Spec) func(context.Context, hooks.Event) (*hooks.Result, error) {
	point, _ := hooks.PointOf(spec.Event)
	return func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
		// A profile a plugin runs elsewhere has its hooks run by that backend, never by a process on this host.
		if cfg.Away() != nil {
			return nil, nil
		}
		fields := hooks.Payload(event)
		if point.Tool {
			tool, _ := fields["tool_name"].(string)
			if ok, err := spec.Matcher.Matches(tool); err != nil || !ok {
				return nil, err
			}
		}
		run, err := r.once(ctx, cfg, spec, fields)
		if err != nil {
			return nil, err
		}
		r.ran(cfg, HookKey(spec), run, spec.Timeout, point.Blocking)
		return result(run.Directive), nil
	}
}

// Accept approves all configured shell hooks and hook folders for the profile, keeping approvals in memory if the allowlist cannot be
// saved.
func (r *Registrant) Accept(_ context.Context, cfg *config.Config) error {
	folded := r.acceptFolders(cfg)
	specs, _ := r.configured(cfg)
	if len(specs) == 0 {
		return folded
	}
	allowed, _ := r.allowed(cfg)
	var errs []error
	var accepted []Spec
	for _, spec := range specs {
		if allowed[spec.pair()] {
			continue
		}
		if err := r.record(cfg, spec.Event, spec.Written, spec.Command); err != nil {
			errs = append(errs, err)
			continue
		}
		allowed[spec.pair()] = true
		accepted = append(accepted, spec)
		log.Info().Msgf("shell hook auto-approved via --accept-hooks / env / config: %s -> %s", spec.Event, spec.Written)
	}
	saved, _ := r.allowlist(cfg)
	r.mu.Lock()
	p := r.state(cfg.Profile())
	for _, spec := range accepted {
		if !saved[spec.pair()] {
			p.launched[spec.pair()] = true
		}
	}
	r.mu.Unlock()
	return errors.Join(append(errs, folded)...)
}

// Approve records allowlist approval for the configured hook matching event and command.
func (r *Registrant) Approve(cfg *config.Config, event, command string) error {
	spec, ok := r.Find(cfg, event, command)
	if !ok {
		return &Refusal{Message: "Hook " + command + " was not found on " + title(event) + "."}
	}
	return r.record(cfg, spec.Event, spec.Written, spec.Command)
}

// Find returns the configured hook spec matching event and raw command string.
func (r *Registrant) Find(cfg *config.Config, event, command string) (Spec, bool) {
	for _, spec := range r.Configured(cfg) {
		if spec.Event == event && spec.Written == command {
			return spec, true
		}
	}
	return Spec{}, false
}

// Flush stops the debounced run-record timer for profile name and saves pending records while keeping in-memory approvals and guards.
func (r *Registrant) Flush(cfg *config.Config, name string) {
	r.book.evict(runsFile(cfg.In(name)), true)
}

// Forget drops cached hook state, closes idle outbound webhook connections, and discards buffered run records for profile name.
func (r *Registrant) Forget(cfg *config.Config, name string) {
	r.mu.Lock()
	delete(r.profiles, name)
	r.mu.Unlock()
	r.outbound.evict(name)
	r.book.evict(runsFile(cfg.In(name)), false)
}

// Rename migrates hook folder approvals, in-memory consent, and buffered and saved run records when a profile is renamed from old to
// renamed.
func (r *Registrant) Rename(cfg *config.Config, old, renamed string) ([]string, error) {
	if old == "" || renamed == "" || old == renamed {
		return nil, nil
	}
	oldCfg, newCfg := cfg.In(old), cfg.In(renamed)
	oldRoot := filepath.Join(oldCfg.ProfileDir(old), folders.Root)
	newRoot := filepath.Join(newCfg.ProfileDir(renamed), folders.Root)
	seen := map[string]bool{}
	var err error
	if fsx.Exists(Allowlist(newCfg)) {
		err = r.update(newCfg, func(doc map[string]any) {
			list, _ := doc["approvals"].([]any)
			for _, item := range list {
				entry, ok := item.(map[string]any)
				if !ok {
					continue
				}
				dir, ok := entry["folder"].(string)
				if !ok {
					continue
				}
				if moved, inside := reroot(dir, oldRoot, newRoot); inside {
					entry["folder"] = moved
					seen[moved] = true
				}
			}
		})
	}
	r.mu.Lock()
	if p := r.profiles[old]; p != nil {
		delete(r.profiles, old)
		held := make(map[string]string, len(p.held))
		for dir, sum := range p.held {
			if moved, inside := reroot(dir, oldRoot, newRoot); inside {
				dir = moved
				seen[moved] = true
			}
			held[dir] = sum
		}
		taken := make(map[string]string, len(p.taken))
		for dir, sum := range p.taken {
			if moved, inside := reroot(dir, oldRoot, newRoot); inside {
				dir = moved
				seen[moved] = true
			}
			taken[dir] = sum
		}
		p.held, p.taken = held, taken
		p.list, p.found = nil, nil
		r.profiles[renamed] = p
	} else if existing := r.profiles[renamed]; existing != nil {
		existing.list, existing.found = nil, nil
	}
	r.mu.Unlock()
	r.outbound.evict(old)
	r.book.move(runsFile(oldCfg), runsFile(newCfg), oldRoot, newRoot)
	var lines []string
	if n := len(seen); n > 0 {
		lines = append(lines, "Kept approvals for "+strs.Count(n, "hook folder")+".")
	}
	return lines, err
}

// Close flushes pending outbound webhook deliveries, stops the delivery worker, closes idle HTTP connections, and saves unsaved run records.
func (r *Registrant) Close() error {
	r.outbound.close(flushWait)
	return r.book.close()
}

// Refusal is returned when a requested hook or webhook configuration change is invalid.
type Refusal struct{ Message string }

func (e *Refusal) Error() string { return e.Message }
