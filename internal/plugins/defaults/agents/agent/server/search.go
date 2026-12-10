package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What a request of the session carries of the tools it is offered, the one assembly of the tools host: the window of the route's model
// sizes the share that turns tool search on, the session's counter counts the definitions, and what tool search tells of the tools it
// finds is kept with the session's other kept texts, so its requests carry the same tools until its prompt is built again. A run of nil
// keeps nothing, as for what a new session would be sent
func (a *Agent) assemble(ctx context.Context, r *run, env *tools.Env, settings *config.Config, route provider.Route,
	offered []tools.Def) tools.Assembly {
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

// Text the session keeps under the name from the first time it is made, for the life of the session: what the sections of its prompt keep,
// such as the workspace snapshot, and the description of tool_search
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

// Every tool the turn reaches by name, those its requests carry and those tool search finds, which the guardrails judge calls of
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

// One tool a tool_call runs as a call of its own: the tool, its arguments, and the call's id, with its place after it for one of several
func entryOf(p *pending, at int) *pending {
	entry := p.bridged[at]
	one := &pending{call: &sessionsv1.ToolCall{Id: tools.EntryID(p.call.GetId(), at, len(p.bridged)), Name: entry.Name, Arguments: entry.Arguments},
		def: entry.Def, known: true}
	if err := json.Unmarshal([]byte(cmp.Or(entry.Arguments, "{}")), &one.args); err != nil {
		one.invalid = err.Error()
	}
	return one
}

// The only tool a tool_call runs as a call of its own, which the batch plans by as it would plan a call of that tool. false for any other
// call, and for a tool_call that runs more than one tool or none
func peeled(p *pending) (*pending, bool) {
	if len(p.bridged) != 1 || p.bridged[0].Refusal != "" {
		return nil, false
	}
	return entryOf(p, 0), true
}

// Deadline of a tool_call: what each tool it runs would have alone, together. None when one of them watches its own liveness
func (x *executor) allotted(p *pending, base time.Duration) time.Duration {
	total := time.Duration(0)
	for _, entry := range p.bridged {
		if entry.Refusal != "" {
			continue
		}
		one := x.limit(&pending{def: entry.Def}, base)
		if one == 0 {
			return 0
		}
		total += one
	}
	return total
}

// Runs each tool a tool_call names as a call of it would run, under its own name and arguments, through the same dispatch: the guardrails,
// the approvals, the wrappers and hooks of the tools host, the framing of outside content. Their results are joined in order under the
// call, a tool refused answered with why, and those not started once the reply was stopped skipped. A call of one tool keeps that tool's
// name on its result
func (x *executor) bridge(ctx context.Context, p *pending, env tools.Env, waits *waiting) ran {
	names, texts := make([]string, len(p.bridged)), make([]string, len(p.bridged))
	out := ran{failed: true}
	var shown []string
	for i, entry := range p.bridged {
		names[i] = entry.Name
		switch {
		case entry.Refusal != "":
			// A tool the turn offers that the entry can't run, its arguments wrong, is an attempt as a call whose arguments never parsed is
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
		// The only tool of a tool_call takes the approval decided ahead for the call, which was decided on that tool's arguments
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
		// A tool that moved the session has the tools after it work in the folder it moved to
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

// The note of the message, with after it what tool search tells once of the groups of tools it finds that the kept listing does not name,
// and of those it names that are gone, when no message of the session told it yet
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
