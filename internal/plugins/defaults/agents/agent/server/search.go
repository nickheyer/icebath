package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// assemble builds the session's toolset definitions and configures tool search using the route's context window and token counter.
func (a *Agent) assemble(ctx context.Context, r *run, env *tools.Env, settings *config.Config, route provider.Route,
	offered []tools.Def) tools.Assembly {
	// A background fork cannot reach the user, so it is not offered a tool that waits on an answer from them.
	if forkContext(ctx) != "" {
		offered = slices.DeleteFunc(slices.Clone(offered), func(def tools.Def) bool { return def.Unforked })
	}
	env.Window = a.window(ctx, settings, route)
	if p := a.priced(settings, route); p.counter != nil {
		env.Count = func(text string, definitions []map[string]any) int {
			if len(definitions) == 0 {
				n, _ := p.counter.Text(text)
				return n
			}
			n, _ := p.counter.Request(text, nil, definitions, p.price(), nil)
			return n
		}
	}
	if r != nil {
		env.Keep = r.keep
	}
	return a.tools.Assemble(env, offered)
}

// keep memoizes session-scoped prompt fragments such as workspace snapshots and tool_search descriptions.
func (r *run) keep(name string, make func() string) string {
	r.mu.Lock()
	text, ok := r.kept[name]
	r.mu.Unlock()
	if ok {
		return text
	}
	text = make()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kept == nil {
		r.kept = map[string]string{}
	}
	if kept, ok := r.kept[name]; ok {
		return kept
	}
	r.kept[name] = text
	return text
}

// reachable returns all active and deferred tool definitions exposed to the turn.
func reachable(assembly tools.Assembly) map[string]tools.Def {
	defs := make(map[string]tools.Def, len(assembly.Defs)+len(assembly.Deferred))
	for _, def := range assembly.Defs {
		defs[def.Name] = def
	}
	for _, def := range assembly.Deferred {
		defs[def.Name] = def
	}
	return defs
}

// entryOf converts a bridged tool entry at index at into an executable pending call.
func entryOf(p *pending, at int) *pending {
	entry := p.bridged[at]
	one := &pending{call: &sessionsv1.ToolCall{Id: tools.EntryID(p.call.GetId(), at, len(p.bridged)), Name: entry.Name, Arguments: entry.Arguments},
		def: entry.Def, known: true}
	if err := json.Unmarshal([]byte(cmp.Or(entry.Arguments, "{}")), &one.args); err != nil {
		one.invalid = err.Error()
	}
	return one
}

// peeled unwraps a single-entry bridged call so pre-approval applies to the underlying tool.
func peeled(p *pending) (*pending, bool) {
	if len(p.bridged) != 1 || p.bridged[0].Refusal != "" {
		return nil, false
	}
	return entryOf(p, 0), true
}

// allotted returns the total timeout across all bridged entries, or 0 if any entry manages its own liveness.
func (x *executor) allotted(p *pending, base time.Duration) time.Duration {
	total := time.Duration(0)
	for i, entry := range p.bridged {
		if entry.Refusal != "" {
			continue
		}
		// The entry's arguments go along so a blocking window it declares, such as a process wait, raises its share.
		one := x.limit(entryOf(p, i), base)
		if one == 0 {
			return 0
		}
		total += one
	}
	return total
}

// bridge executes each entry in a bridged tool_call sequentially through standard dispatch and joins their outputs.
func (x *executor) bridge(ctx context.Context, p *pending, env tools.Env, waits *waiting) ran {
	names, texts := make([]string, len(p.bridged)), make([]string, len(p.bridged))
	out := ran{failed: true}
	var shown []string
	for i, entry := range p.bridged {
		names[i] = entry.Name
		switch {
		case entry.Refusal != "":
			// Count invalid calls to offered tools as attempts.
			if _, known := x.tools[entry.Name]; known {
				x.tally.attempt()
			}
			texts[i] = entry.Refusal
			continue
		case ctx.Err() != nil:
			texts[i] = fmt.Sprintf("[Tool execution skipped: %s was not started. %s]", entry.Name, x.stopWords(ctx))
			continue
		}
		one := entryOf(p, i)
		// Forward single-entry pre-approval preparation to the unwrapped tool.
		if len(p.bridged) == 1 {
			one.preparation = p.preparation
		}
		result := x.dispatch(ctx, one, env, waits)
		texts[i] = result.text
		if len(p.bridged) == 1 {
			out.added = result.added
		} else {
			texts[i] += result.added
		}
		out.media = append(out.media, result.media...)
		out.use = dataUse(out.use, result.use)
		if result.display != "" {
			shown = append(shown, result.display)
		}
		out.failed = out.failed && result.failed
		out.abandoned = out.abandoned || result.abandoned
		// Propagate directory changes to subsequent bridged entries.
		if result.cwd != "" {
			out.cwd, env.Cwd = result.cwd, result.cwd
		}
	}
	out.text, out.display = tools.Joined(names, texts), strings.Join(shown, "\n\n")
	if len(p.bridged) == 1 {
		out.tool = p.bridged[0].Name
	}
	env.Aux.Read(out.use)
	return out
}

// toldTools appends the tool-search group summary to note once per session.
func (a *Agent) toldTools(ctx context.Context, r *run, store sessions.Store, assembly tools.Assembly, note string) string {
	told := assembly.Note()
	if told == "" {
		return note
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return note
	}
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_USER && strings.Contains(cmp.Or(m.GetSent(), m.GetText()), told) {
			return note
		}
	}
	return strings.TrimSpace(note + "\n\n" + told)
}
