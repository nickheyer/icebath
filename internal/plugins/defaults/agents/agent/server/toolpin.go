package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/install"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// toolPinKey stores per-session tool pin metadata and tool_search state in ModelConfig.
const toolPinKey = "_tool_pin"

// toolPin holds the pinned tool definitions for a session to keep the provider prompt cache prefix stable across turns.
type toolPin struct {
	// Owning session (compressed continuations start fresh without pinning old tools).
	session string
	// Build signature and delegation backend active when these definitions were created.
	version, backend string
	// Ordered tool entries matching the request wire order.
	tools []pinTool
	// Last persisted JSON blob, or nil if unpersisted/dirty.
	raw []byte
	// Host and selection marks from the current and previous folds in this process.
	now, before *pinMark
	// Tool reload counter for the profile recorded at the latest fold.
	reloads uint64
	// Fingerprint of the user's computer the definitions were rendered for, empty for a session with none (prompt.Device.Fingerprint).
	device string
}

// pinTool stores one pinned tool name and its exact serialized JSON schema.
type pinTool struct {
	name string
	raw  json.RawMessage
}

// pinMark snapshots the tool registry generation, the permitted tool selection and the user's computer the session can act on at one
// fold. A computer that connects, goes away or changes is a change like a new selection: the tools it makes usable join the pin.
type pinMark struct {
	Generation uint64 `json:"generation"`
	Selection  string `json:"selection"`
	Device     string `json:"device,omitempty"`
}

// pinStored is the serialized tool pin saved in the session store.
type pinStored struct {
	Version string            `json:"version"`
	Tools   []json.RawMessage `json:"tools"`
	Backend string            `json:"delegation_backend,omitempty"`
	// Device is the fingerprint of the user's computer the stored definitions carry the device parameter for, empty for none.
	Device string `json:"device,omitempty"`
}

// pinRecord is the ModelConfig metadata stored alongside a tool pin.
type pinRecord struct {
	Pin     string   `json:"pin"`
	Process string   `json:"process,omitempty"`
	Now     *pinMark `json:"now,omitempty"`
	Before  *pinMark `json:"before,omitempty"`
	Reloads uint64   `json:"reloads"`
	Search  string   `json:"search,omitempty"`
}

// pinVersion returns a build identifier (commit/version plus binary size and mtime if modified or unversioned).
func pinVersion() string {
	build := install.Running()
	version := cmp.Or(build.Commit, build.Version)
	if version != "" && !build.Modified {
		return version
	}
	program, err := os.Executable()
	if err != nil {
		return version
	}
	info, err := os.Stat(program)
	if err != nil {
		return version
	}
	return fmt.Sprintf("%s+%d.%d", version, info.Size(), info.ModTime().UnixNano())
}

// merge folds fresh tools onto current without reordering or altering already-sent definitions, excluding held tools.
func merge(current, fresh []pinTool, stays func(name string) bool, held map[string]bool) []pinTool {
	built := make(map[string]bool, len(fresh))
	for _, tool := range fresh {
		built[tool.name] = true
	}
	out := make([]pinTool, 0, len(current)+len(fresh))
	sent := map[string]bool{}
	for _, tool := range current {
		if !sent[tool.name] && (built[tool.name] || stays(tool.name)) {
			out, sent[tool.name] = append(out, tool), true
		}
	}
	for _, tool := range fresh {
		if !sent[tool.name] && !held[tool.name] {
			out, sent[tool.name] = append(out, tool), true
		}
	}
	return out
}

// restorePin merges assembly onto the session's pinned tool definitions (restoring from store on first turn) so the tool prefix stays
// byte-stable for provider prompt caching, then persists updates and refits assembly. Returns whether the final definitions changed.
func (a *Agent) restorePin(ctx context.Context, r *run, store sessions.Store, env *tools.Env, assembly *tools.Assembly) bool {
	id := r.sessionID()
	fresh := pinToolsOf(assembly.Definitions)
	built := make(map[string]pinTool, len(fresh))
	for _, tool := range fresh {
		built[tool.name] = tool
	}
	permitted := a.pinPermitted(ctx, r, store, env)
	defs := maps.Clone(permitted)
	for _, def := range assembly.Defs {
		defs[def.Name] = def
	}
	stays := func(name string) bool {
		_, ok := permitted[name]
		return ok
	}
	device := env.Device.Fingerprint()
	mark := &pinMark{Generation: a.tools.Generation(), Selection: pinSelection(permitted), Device: device}
	next := &toolPin{session: id, version: pinVersion(), backend: delegation.Configured(env.Config), now: mark,
		reloads: a.tools.Reloads(env.Config.Profile()), device: device}
	r.mu.Lock()
	pin := r.pin
	r.mu.Unlock()
	// Prior carried tools (nil when rebuilding from scratch), plus restored tool_search schema/text if applicable.
	var base []pinTool
	var searchRaw json.RawMessage
	var searchKept string
	// Fingerprint of the user's computer the carried definitions were rendered for.
	var rendered string
	merged := fresh
	switch {
	case pin != nil && pin.session == id && pin.backend == next.backend && pin.reloads == next.reloads:
		next.before, next.raw, base, rendered = pin.now, pin.raw, pin.tools, pin.device
		merged = merge(pin.tools, fresh, stays, a.pinHeld(pin.before, mark))
	case pin != nil:
		next.before = pin.now
	default:
		saved, raw := storedPinOf(ctx, store, id)
		record := pinRecordOf(ctx, store, id, raw)
		here := record != nil && record.Process != "" && record.Process == a.processKey()
		next.raw = raw
		if here {
			next.before = record.Now
		}
		if saved == nil || saved.Backend != next.backend || here && record.Reloads != next.reloads {
			break
		}
		base, rendered = pinnedOf(saved, saved.Version != "" && saved.Version == next.version, built, permitted, env), saved.Device
		var before *pinMark
		if here {
			before = record.Before
		}
		// Bridged tool_search tools stay pinned only in the process that pinned them.
		carries := func(name string) bool { return stays(name) && (here || !toolsearch.Bridge(name)) }
		merged = merge(base, fresh, carries, a.pinHeld(before, mark))
		if record != nil {
			searchKept = record.Search
			for _, raw := range saved.Tools {
				if tool, ok := pinToolOf(raw); ok && tool.name == tools.SearchTool {
					searchRaw = tool.raw
				}
			}
		}
	}
	if base != nil {
		merged = refreshedPin(gatedPin(merged, built, defs), base, built, defs, env)
		// The user's computer connected, went away or changed since the definitions were pinned, so the tools that act on it say so.
		if rendered != device {
			merged = devicedPin(merged, built, defs, env)
		}
	}
	next.tools = merged
	changed := !samePin(merged, fresh)
	// Keep restored tool_search state only if its schema remained intact.
	restored := ""
	if at := slices.IndexFunc(merged, func(tool pinTool) bool { return tool.name == tools.SearchTool }); at >= 0 && searchKept != "" &&
		bytes.Equal(merged[at].raw, searchRaw) {
		restored = searchKept
	}
	r.mu.Lock()
	if r.pin != pin {
		// Pin was cleared mid-fold (e.g. compaction): refit assembly for this turn, then let the next turn rebuild from scratch.
		r.mu.Unlock()
		if changed {
			a.tools.Refit(env, assembly, pinDefinitions(merged))
		}
		return changed
	}
	if restored != "" {
		if r.kept == nil {
			r.kept = map[string]string{}
		}
		r.kept[tools.KeptSearch] = restored
	}
	kept := ""
	if slices.ContainsFunc(merged, func(tool pinTool) bool { return tool.name == tools.SearchTool }) {
		kept = r.kept[tools.KeptSearch]
	}
	r.pin = next
	r.mu.Unlock()
	a.storePin(ctx, store, r, next, kept)
	if changed || restored != "" {
		a.tools.Refit(env, assembly, pinDefinitions(merged))
	}
	return changed
}

// refreshPin clears the tool pin locally and in the store so the next turn rebuilds full definitions (e.g. after compaction).
func (a *Agent) refreshPin(ctx context.Context, r *run, store sessions.Store) {
	id := r.sessionID()
	r.mu.Lock()
	r.pin = nil
	r.mu.Unlock()
	dropPin(ctx, store, id)
}

// dropPin removes the stored tool pin and its ModelConfig metadata.
func dropPin(ctx context.Context, store sessions.Store, id string) {
	// Clear the pin even if the requesting turn was cancelled.
	ctx = context.WithoutCancel(ctx)
	if err := store.PinTools(ctx, id, nil); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to clear session tool pin")
	}
	if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{toolPinKey: nil}}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to clear tool pin metadata")
	}
}

// pinnedTools returns the ordered names of currently pinned tools for r, or nil before pinning.
func (a *Agent) pinnedTools(r *run) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pin == nil {
		return nil
	}
	names := make([]string, len(r.pin.tools))
	for i, tool := range r.pin.tools {
		names[i] = tool.name
	}
	return names
}

// pinnedView refits assembly to the currently pinned or stored tool definitions without mutating the pin.
func (a *Agent) pinnedView(ctx context.Context, r *run, store sessions.Store, env *tools.Env, assembly *tools.Assembly) {
	id := r.sessionID()
	r.mu.Lock()
	var carried []pinTool
	if r.pin != nil && r.pin.session == id {
		carried = slices.Clone(r.pin.tools)
	}
	r.mu.Unlock()
	if carried == nil {
		saved, _ := storedPinOf(ctx, store, id)
		if saved == nil {
			return
		}
		for _, raw := range saved.Tools {
			if tool, ok := pinToolOf(raw); ok {
				carried = append(carried, tool)
			}
		}
	}
	a.tools.Refit(env, assembly, pinDefinitions(carried))
}

// pinPermitted returns all policy-permitted tools (plus bridged tool_search tools) regardless of runtime availability checks.
func (a *Agent) pinPermitted(ctx context.Context, r *run, store sessions.Store, env *tools.Env) map[string]tools.Def {
	c := r.subagent()
	surface := env.Platform
	if c != nil {
		// Subagents evaluate tools against the delegating interface while focus follows the child session, falling back if unreadable.
		if session, err := store.Get(ctx, r.sessionID()); err == nil {
			surface = platformOf(session)
		}
	}
	focus, _ := agentprompt.Focusing(env.Config, surface, env.Cwd)
	out := map[string]tools.Def{}
	for _, def := range a.tools.Permitted(env) {
		if _, seen := out[def.Name]; seen || !toolsearch.Bridge(def.Name) && (focus && def.Unfocused || c != nil && !c.offers(def)) {
			continue
		}
		out[def.Name] = def
	}
	return out
}

// pinHeld returns tools that should be held back from adding because neither the registry nor settings changed since the prior fold.
// A tool whose check follows the moment (tools.Def.Joins) is never held: it joins on the fold the check first passes.
func (a *Agent) pinHeld(before, now *pinMark) map[string]bool {
	if before == nil || now == nil || *before != *now {
		return nil
	}
	return a.tools.Held()
}

// pinSelection hashes the sorted list of permitted tool names for change detection.
func pinSelection(permitted map[string]tools.Def) string {
	sum := sha256.Sum256([]byte(strings.Join(slices.Sorted(maps.Keys(permitted)), "\x00")))
	return hex.EncodeToString(sum[:])
}

// pinHash returns the SHA-256 hex digest of raw pinned bytes.
func pinHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// pinToolsOf extracts named JSON tool schemas from definitions, skipping invalid entries.
func pinToolsOf(definitions []map[string]any) []pinTool {
	out := make([]pinTool, 0, len(definitions))
	for _, definition := range definitions {
		raw, err := json.Marshal(definition)
		if err != nil {
			continue
		}
		if tool, ok := pinToolOf(raw); ok {
			out = append(out, tool)
		}
	}
	return out
}

// pinToolOf decodes one serialized tool schema into a pinTool, returning false if invalid or unnamed.
func pinToolOf(raw json.RawMessage) (pinTool, bool) {
	var definition struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &definition) != nil || definition.Function.Name == "" {
		return pinTool{}, false
	}
	return pinTool{name: definition.Function.Name, raw: raw}, true
}

// pinDefinitions deserializes pinned tools back into definition maps.
func pinDefinitions(pinned []pinTool) []map[string]any {
	out := make([]map[string]any, 0, len(pinned))
	for _, tool := range pinned {
		var definition map[string]any
		if json.Unmarshal(tool.raw, &definition) == nil {
			out = append(out, definition)
		}
	}
	return out
}

// samePin reports whether two pinned tool slices have identical names, order, and bytes.
func samePin(a, b []pinTool) bool {
	return slices.EqualFunc(a, b, func(x, y pinTool) bool { return x.name == y.name && bytes.Equal(x.raw, y.raw) })
}

// pinDefinition renders and marshals a single tool definition for env.
func pinDefinition(def tools.Def, env *tools.Env) (json.RawMessage, bool) {
	definitions := tools.Definitions([]tools.Def{def}, env)
	if len(definitions) == 0 {
		return nil, false
	}
	raw, err := json.Marshal(definitions[0])
	return raw, err == nil
}

// storedPinOf loads and decodes the persisted tool pin for session id, returning nil if missing or invalid.
func storedPinOf(ctx context.Context, store sessions.Store, id string) (*pinStored, []byte) {
	raw, err := store.PinnedTools(ctx, id)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Failed to read session tool pin")
		return nil, nil
	}
	var saved pinStored
	if len(raw) == 0 || json.Unmarshal(raw, &saved) != nil || saved.Tools == nil {
		return nil, raw
	}
	return &saved, raw
}

// pinRecordOf loads the ModelConfig pin metadata matching raw's hash, or nil if absent or mismatched.
func pinRecordOf(ctx context.Context, store sessions.Store, id string, raw []byte) *pinRecord {
	if len(raw) == 0 {
		return nil
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil
	}
	var config map[string]json.RawMessage
	var record pinRecord
	if json.Unmarshal([]byte(session.GetModelConfig()), &config) != nil || json.Unmarshal(config[toolPinKey], &record) != nil ||
		record.Pin != pinHash(raw) {
		return nil
	}
	return &record
}

// pinnedOf converts a stored pin into pinTools for this build, keeping schemas byte-identical on matching builds and refreshing otherwise.
func pinnedOf(saved *pinStored, same bool, built map[string]pinTool, permitted map[string]tools.Def, env *tools.Env) []pinTool {
	out := make([]pinTool, 0, len(saved.Tools))
	for _, raw := range saved.Tools {
		tool, ok := pinToolOf(raw)
		if !ok || same {
			if ok {
				out = append(out, tool)
			}
			continue
		}
		if fresh, ok := built[tool.name]; ok {
			out = append(out, fresh)
			continue
		}
		if def, ok := permitted[tool.name]; ok {
			if made, ok := pinDefinition(def, env); ok {
				tool.raw = made
			}
		}
		out = append(out, tool)
	}
	return out
}

// gatedPin removes stale code-execution tools carried from prior turns if no command-running tool remains in merged.
func gatedPin(merged []pinTool, built map[string]pinTool, defs map[string]tools.Def) []pinTool {
	if slices.ContainsFunc(merged, func(tool pinTool) bool { return defs[tool.name].Runs == tools.RunsCommands }) {
		return merged
	}
	return slices.DeleteFunc(merged, func(tool pinTool) bool {
		_, made := built[tool.name]
		return !made && defs[tool.name].Runs == tools.RunsCode
	})
}

// refreshedPin updates dynamic tool schemas (e.g. tools listing other tools) if any tool was dropped during merging.
func refreshedPin(merged, base []pinTool, built map[string]pinTool, defs map[string]tools.Def, env *tools.Env) []pinTool {
	left := make(map[string]bool, len(merged))
	for _, tool := range merged {
		left[tool.name] = true
	}
	if !slices.ContainsFunc(base, func(tool pinTool) bool { return !left[tool.name] }) {
		return merged
	}
	for i, tool := range merged {
		def, ok := defs[tool.name]
		if !ok || def.Dynamic == nil {
			continue
		}
		if fresh, ok := built[tool.name]; ok {
			merged[i] = fresh
		} else if made, ok := pinDefinition(def, env); ok {
			merged[i].raw = made
		}
	}
	return merged
}

// devicedPin renders again every carried tool that takes the device parameter, for the user's computer the session can act on at
// this fold. The parameter comes with a computer that connected, goes with one that went away and describes the one there is, and
// every other carried definition keeps its bytes.
func devicedPin(merged []pinTool, built map[string]pinTool, defs map[string]tools.Def, env *tools.Env) []pinTool {
	for i, tool := range merged {
		def, ok := defs[tool.name]
		if !ok || def.Device == nil {
			continue
		}
		if fresh, ok := built[tool.name]; ok {
			merged[i] = fresh
		} else if made, ok := pinDefinition(def, env); ok {
			merged[i].raw = made
		}
	}
	return merged
}

// storePin persists the updated tool pin and its ModelConfig metadata unless unchanged.
func (a *Agent) storePin(ctx context.Context, store sessions.Store, r *run, pin *toolPin, search string) {
	stored := pinStored{Version: pin.version, Tools: make([]json.RawMessage, len(pin.tools)), Backend: pin.backend, Device: pin.device}
	for i, tool := range pin.tools {
		stored.Tools[i] = tool.raw
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		log.Warn().Str("session", pin.session).Err(err).Msg("Failed to marshal session tool pin")
		return
	}
	r.mu.Lock()
	held := bytes.Equal(raw, pin.raw)
	r.mu.Unlock()
	if held {
		return
	}
	// Persist the pin even if the triggering turn was cancelled.
	ctx = context.WithoutCancel(ctx)
	if err := store.PinTools(ctx, pin.session, raw); err != nil {
		log.Warn().Str("session", pin.session).Err(err).Msg("Failed to store session tool pin")
		return
	}
	// Clear the stored pin again if compaction invalidated r.pin during the write.
	dropped := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		pin.raw = raw
		return r.pin != pin
	}
	if dropped() {
		dropPin(ctx, store, pin.session)
		return
	}
	record := pinRecord{Pin: pinHash(raw), Process: a.processKey(), Now: pin.now, Before: pin.before, Reloads: pin.reloads, Search: search}
	if err := store.Update(ctx, pin.session, sessions.Change{ModelConfig: map[string]any{toolPinKey: record}}); err != nil {
		log.Warn().Str("session", pin.session).Err(err).Msg("Failed to save tool pin metadata")
	}
	if dropped() {
		dropPin(ctx, store, pin.session)
	}
}

// joinsCarried reports whether delegate_task joins subagents synchronously based on the pinned schema carried in requests,
// ensuring delivery semantics match what the model read even if settings or interface changed mid-session.
func (a *Agent) joinsCarried(r *run, env *tools.Env) bool {
	if env == nil || env.OneShot || r == nil {
		return joins(env)
	}
	r.mu.Lock()
	pin := r.pin
	r.mu.Unlock()
	if pin == nil || pin.session != r.sessionID() {
		return joins(env)
	}
	for _, tool := range pin.tools {
		if tool.name != delegateName {
			continue
		}
		var definition struct {
			Function struct {
				Parameters struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(tool.raw, &definition) != nil {
			break
		}
		// Synchronous delegate_task schema omits live control parameters such as "action".
		_, controls := definition.Function.Parameters.Properties["action"]
		return !controls
	}
	return joins(env)
}

// delegateName is the name of the subagent delegation tool.
const delegateName = "delegate_task"
