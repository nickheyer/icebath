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

	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/install"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// Key of a session's model settings holding what its tool pin was folded against in the process that stored it, and what tool search kept
// beside the pinned tool_search
const toolPinKey = "_tool_pin"

// Tool definitions a session's requests are pinned to, so the prefix the provider caches stays the same between turns
type toolPin struct {
	// Session the pin is of. A compression that continued the conversation in a new session has the tools taken whole there
	session string
	// Code that built the definitions, and the delegation method of the session they were built for
	version, backend string
	// The tools in the order the requests carry them, each with what the model is sent of it
	tools []pinTool
	// The pin as the store keeps it, nil while no copy in the store is known to be this one
	raw []byte
	// The tools host and the session's settings at the newest fold of the pin in this process, and at the fold before it, before which the
	// build the newest fold took its tools from could not have started. nil where none is known
	now, before *pinMark
	// Times the tools of the session's profile were loaded again from scratch, as the newest fold read it
	reloads uint64
}

// One tool of a pin: its name and what the model is sent of it, byte for byte
type pinTool struct {
	name string
	raw  json.RawMessage
}

// What the tools host and a session's settings were at one fold of its pin
type pinMark struct {
	// Generation of the tools host
	Generation uint64 `json:"generation"`
	// Mark of the tools the session's settings let it have
	Selection string `json:"selection"`
}

// A pin as the store keeps it: the code that built it, its tools, and the delegation method of the session they were built for
type pinStored struct {
	Version string            `json:"version"`
	Tools   []json.RawMessage `json:"tools"`
	Backend string            `json:"delegation_backend,omitempty"`
}

// What a session's model settings keep beside its pin: the pin they belong to by its hash, the process that stored it with the marks of
// its two newest folds and the reload count there, and what tool search kept for the pinned tool_search
type pinRecord struct {
	Pin     string   `json:"pin"`
	Process string   `json:"process,omitempty"`
	Now     *pinMark `json:"now,omitempty"`
	Before  *pinMark `json:"before,omitempty"`
	Reloads uint64   `json:"reloads"`
	Search  string   `json:"search,omitempty"`
}

// Code a pin is built by: the commit of the build, otherwise its version. A build of changes not committed, or one that names neither, is
// told apart by its program file as well, as two such builds may define any tool differently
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

// The tools a session's requests carry next, folded from those they carry and those built now without moving a byte already sent: in the
// order sent, each tool a fresh one has the name of or that stays keeps its place and the bytes sent, then each fresh tool not sent yet in
// the order built, those held back left out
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

// Folds the tools the turn's assembly offers onto those the session's requests carry, so the tools array that heads every request keeps
// its bytes from turn to turn and the provider's prompt cache holds, and stores the pin when it changed. A tool already sent keeps its
// place and the bytes sent while it is built now or is still one the session's settings let it have, whatever its check says; one no
// registrant has any more, or that the settings took away, leaves; a tool new to the session comes last, unless it can be new only
// because its check lets it run since, as neither the tools host nor the session's settings moved. The session's first turn in this run
// restores the pin the store keeps: one of the same code keeps its bytes, one of other code takes each tool as made now, and the tools of
// tool search stay only in the process that pinned them. The tools are taken whole, and pinned so, while nothing is pinned, once the
// profile's tools were loaded again from scratch, once the session's delegation method changed and once its conversation went on in a new
// session. The assembly is left with the tools the requests carry, and whether that differs from what it was built with is returned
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
	mark := &pinMark{Generation: a.tools.Generation(), Selection: pinSelection(permitted)}
	next := &toolPin{session: id, version: pinVersion(), backend: delegation.Configured(env.Config), now: mark,
		reloads: a.tools.Reloads(env.Config.Profile())}
	r.mu.Lock()
	pin := r.pin
	r.mu.Unlock()
	// What the requests carried before the fold, nil when the tools are taken whole. And, for a restored pin, the bytes of the tool_search
	// it holds and the text tool search kept for them
	var base []pinTool
	var searchRaw json.RawMessage
	var searchKept string
	merged := fresh
	switch {
	case pin != nil && pin.session == id && pin.backend == next.backend && pin.reloads == next.reloads:
		next.before, next.raw, base = pin.now, pin.raw, pin.tools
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
		base = pinnedOf(saved, saved.Version != "" && saved.Version == next.version, built, permitted, env)
		var before *pinMark
		if here {
			before = record.Before
		}
		// The tools of tool search are carried only where the pin was made, as the same conversation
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
	}
	next.tools = merged
	changed := !samePin(merged, fresh)
	// The text tool search kept for the tool_search of a restored pin stays with it while the requests carry it as pinned
	restored := ""
	if at := slices.IndexFunc(merged, func(tool pinTool) bool { return tool.name == tools.SearchTool }); at >= 0 && searchKept != "" &&
		bytes.Equal(merged[at].raw, searchRaw) {
		restored = searchKept
	}
	r.mu.Lock()
	if r.pin != pin {
		// The pin was dropped while the fold ran, as a compaction asks, so the next turn takes the tools whole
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

// Has the session's next turn take the tools it is offered whole and pin them, as once its context was compacted, when the provider's
// prompt cache no longer holds what its requests carried: the pin is dropped here and in the store
func (a *Agent) refreshPin(ctx context.Context, r *run, store sessions.Store) {
	id := r.sessionID()
	r.mu.Lock()
	r.pin = nil
	r.mu.Unlock()
	dropPin(ctx, store, id)
}

// Drops the session's pin from the store, with what its model settings keep beside it
func dropPin(ctx context.Context, store sessions.Store, id string) {
	// The pin is dropped though the work that asked for it was stopped since
	ctx = context.WithoutCancel(ctx)
	if err := store.PinTools(ctx, id, nil); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not drop the session's tool pin")
	}
	if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{toolPinKey: nil}}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not drop what the session's tool pin was made against")
	}
}

// Names of the tools the session's requests carry, in the order they carry them, none before a turn of this run pinned them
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

// Fits the assembly a view of the session's context made to the tools the session's requests carry, without storing anything: those of its
// pin in their order and as sent, before a turn of this run the pin the store keeps as stored, and the assembly as made while there is none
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

// Tools the session's settings let its requests carry whatever their checks say now, by name: what its place gets of its profile's tools
// less those turned off, less what the coding focus or a subagent's task leaves out, as the turn's own offer leaves them out, and the tools
// of tool search, which the assembly adds past that offer
func (a *Agent) pinPermitted(ctx context.Context, r *run, store sessions.Store, env *tools.Env) map[string]tools.Def {
	c := r.subagent()
	surface := env.Platform
	if c != nil {
		// A subagent's tools see the surface of the session that delegated, while the coding posture is the one of its own session. Where
		// its record can't be read, the surface its tools see stands in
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

// Names a fold holds back: every tool registered while neither the tools host nor the session's settings moved since the fold before the
// build the pin's tools came from, as a tool can then be new only because its check lets it run since. None otherwise
func (a *Agent) pinHeld(before, now *pinMark) map[string]bool {
	if before == nil || now == nil || *before != *now {
		return nil
	}
	return a.tools.Registered()
}

// Mark of the tools the session's settings let it have, the same whatever order they come in
func pinSelection(permitted map[string]tools.Def) string {
	sum := sha256.Sum256([]byte(strings.Join(slices.Sorted(maps.Keys(permitted)), "\x00")))
	return hex.EncodeToString(sum[:])
}

// Hash a session's model settings name its pin by
func pinHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// The definitions as a pin holds them, each with its name and its bytes. One that can't be written as JSON or names no tool is left out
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

// One tool of a pin from the bytes of its definition, false for bytes that are no definition naming a tool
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

// What the model is sent of the tools, each a copy of its own read from its bytes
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

// Whether both carry the same tools in the same order, byte for byte
func samePin(a, b []pinTool) bool {
	return slices.EqualFunc(a, b, func(x, y pinTool) bool { return x.name == y.name && bytes.Equal(x.raw, y.raw) })
}

// What the model is sent of the tool for the session now, as an assembly makes it, false when it can't be written
func pinDefinition(def tools.Def, env *tools.Env) (json.RawMessage, bool) {
	definitions := tools.Definitions([]tools.Def{def}, env)
	if len(definitions) == 0 {
		return nil, false
	}
	raw, err := json.Marshal(definitions[0])
	return raw, err == nil
}

// The pin the store keeps for the session with its bytes, the pin nil when the store keeps none it can be read as
func storedPinOf(ctx context.Context, store sessions.Store, id string) (*pinStored, []byte) {
	raw, err := store.PinnedTools(ctx, id)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not read the session's tool pin")
		return nil, nil
	}
	var saved pinStored
	if len(raw) == 0 || json.Unmarshal(raw, &saved) != nil || saved.Tools == nil {
		return nil, raw
	}
	return &saved, raw
}

// What the session's model settings keep beside its pin of these bytes, nil when they keep nothing for it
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

// The tools of a stored pin as this build carries them: a pin of the same code keeps every byte. One of other code takes each tool as this
// turn built it, one it did not build as its registrant makes it for the session now while the session's settings let it have it, and
// any other as stored, which the fold lets go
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

// The tools with each one this turn did not build that runs code left out while none of them runs commands, as a session is offered a
// tool that runs code only beside one that runs commands
func gatedPin(merged []pinTool, built map[string]pinTool, defs map[string]tools.Def) []pinTool {
	if slices.ContainsFunc(merged, func(tool pinTool) bool { return defs[tool.name].Runs == tools.RunsCommands }) {
		return merged
	}
	return slices.DeleteFunc(merged, func(tool pinTool) bool {
		_, made := built[tool.name]
		return !made && defs[tool.name].Runs == tools.RunsCode
	})
}

// A fold that let a tool of the requests go moved the tools array already, so each tool left whose definition the session's state makes,
// such as one that lists the other tools, takes it as made now: as this turn built it, otherwise as its registrant makes it now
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

// Stores the pin with what its fold read beside it in the session's model settings, unless the store holds it already. A pin the store
// did not take is stored at the next fold
func (a *Agent) storePin(ctx context.Context, store sessions.Store, r *run, pin *toolPin, search string) {
	stored := pinStored{Version: pin.version, Tools: make([]json.RawMessage, len(pin.tools)), Backend: pin.backend}
	for i, tool := range pin.tools {
		stored.Tools[i] = tool.raw
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		log.Warn().Str("session", pin.session).Err(err).Msg("Could not write the session's tool pin")
		return
	}
	r.mu.Lock()
	held := bytes.Equal(raw, pin.raw)
	r.mu.Unlock()
	if held {
		return
	}
	// The pin is stored though the turn it was folded for was stopped since
	ctx = context.WithoutCancel(ctx)
	if err := store.PinTools(ctx, pin.session, raw); err != nil {
		log.Warn().Str("session", pin.session).Err(err).Msg("Could not store the session's tool pin")
		return
	}
	// A compaction that dropped the pin while it was stored has the next turn take the tools whole, so the store drops it again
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
		log.Warn().Str("session", pin.session).Err(err).Msg("Could not record what the session's tool pin was made against")
	}
	if dropped() {
		dropPin(ctx, store, pin.session)
	}
}

// Whether the session's calls of delegate_task wait for their subagents inside the call: as the delegate_task its requests carry tells the
// model, so the delivery a call gets is the one the model read however the settings or the surface changed since the requests first
// carried it. A one-shot run always waits, and a session whose requests carry no delegate_task waits as its settings say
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
		// The delegate_task of a session that waits for its subagents offers none of the live controls
		_, controls := definition.Function.Parameters.Properties["action"]
		return !controls
	}
	return joins(env)
}

// Name of the tool that starts subagents
const delegateName = "delegate_task"
