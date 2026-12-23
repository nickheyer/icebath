package tools

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	a2a "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/gateway"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Toolset name and display group for A2A tools.
const (
	toolset = "a2a"
	group   = "Other agents"
)

// workers bounds concurrent fan-out requests. historyMost and historyOf bound a2a_history message counts.
// shownOf truncates each recalled message to fit model context limits with a " ...[truncated]" suffix.
// skillsShown and talksShown bound the skills a2a_discover lists and the conversations a2a_list lists.
const (
	workers     = 6
	historyMost = 200
	historyOf   = 50
	shownOf     = 1000
	skillsShown = 20
	talksShown  = 25
)

// whereNamed describes the settings location for configured peers.
const whereNamed = group + " in the A2A settings"

type registrant struct {
	agents *a2a.Agents
}

func Register(registry *tools.Registry, agents *a2a.Agents) {
	registry.Register(registrant{agents: agents})
}

// Groups returns the A2A tool group linked to A2A settings.
func (registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Sections: []string{a2aconfig.Key}, Order: 125}}
}

// arg returns the first non-empty trimmed string value among names in call.Args.
func arg(call *tools.Call, names ...string) string {
	for _, name := range names {
		switch value := call.Args[name].(type) {
		case string:
			if strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		case nil:
		default:
			return strings.TrimSpace(fmt.Sprint(value))
		}
	}
	return ""
}

// shown returns of[key] formatted as a string, or missing when nil.
func shown(of map[string]any, key, missing string) string {
	if value := of[key]; value != nil {
		return fmt.Sprint(value)
	}
	return missing
}

// allowed requests user approval before contacting a peer URL that is not configured in settings, and reports the call's start once it
// may go ahead.
func allowed(ctx context.Context, call *tools.Call, peer a2a.Peer, doing string) error {
	if peer.Name != peer.URL {
		call.Starting(ctx)
		return nil
	}
	where := peer.URL
	if parsed, err := url.Parse(peer.URL); err == nil && parsed.Host != "" {
		where = parsed.Scheme + "://" + parsed.Host
	}
	if call.Env == nil || call.Env.Approve == nil {
		return fmt.Errorf("Error: %s is not in %s, and no approval handler is available.", peer.URL, whereNamed)
	}
	if err := call.Env.Approve(ctx, fmt.Sprintf("The agent wants to %s %s, which is not configured in settings.", doing, peer.URL), "a2a:"+where); err != nil {
		return fmt.Errorf("Error: the user denied access to %s. Do not retry without their direction.", peer.URL)
	}
	call.Starting(ctx)
	return nil
}

// discover fetches and formats a remote agent's A2A Agent Card.
func discover(ctx context.Context, call *tools.Call) string {
	address := arg(call, "url")
	if address == "" {
		return `Error: "url" is required (e.g. http://localhost:9999).`
	}
	cfg := call.Env.Config
	peer, known := a2a.PeerOf(cfg, address)
	if !known {
		return fmt.Sprintf("Error: %q is neither an http(s):// URL nor a configured peer in %s.", address, whereNamed)
	}
	if err := allowed(ctx, call, peer, "read the agent card for"); err != nil {
		return err.Error()
	}
	card, err := peer.Card(ctx, cfg, peer.Timeout)
	if err != nil {
		if refused, answered := errors.AsType[*a2a.CardRefused](err); answered {
			return fmt.Sprintf("Error: refusing the Agent Card at %s: %s. Its endpoints and skills are not shown.", peer.Shown(), refused.Reason)
		}
		if status, answered := errors.AsType[*a2a.Status](err); answered {
			return fmt.Sprintf("Error: discovery failed: HTTP %d from %s.", status.Code, peer.Shown())
		}
		return fmt.Sprintf("Error: could not reach %s: %s.", peer.Shown(), err)
	}
	can, _ := card["capabilities"].(map[string]any)
	skills, _ := card["skills"].([]any)
	secured := "no"
	switch security := card["security"].(type) {
	case []any:
		if len(security) > 0 {
			secured = "yes"
		}
	case map[string]any:
		if len(security) > 0 {
			secured = "yes"
		}
	}
	var ways []string
	if listed, _ := card["supportedInterfaces"].([]any); len(listed) > 0 {
		for _, each := range listed {
			if way, ok := each.(map[string]any); ok {
				ways = append(ways, fmt.Sprintf("%s v%s", shown(way, "protocolBinding", "?"), shown(way, "protocolVersion", "?")))
			}
		}
	}
	protocol := strings.Join(ways, ", ")
	if protocol == "" {
		protocol = fmt.Sprintf("v%s (pre-1.0 card)", shown(card, "protocolVersion", "?"))
	}
	lines := []string{"Agent: " + shown(card, "name", "?"), "Description: " + shown(card, "description", ""),
		"URL: " + a2a.Endpoint(peer.Shown(), card), "Protocol: " + protocol,
		fmt.Sprintf("Streaming: %t  Push: %t  Auth required: %s", can["streaming"] == true, can["pushNotifications"] == true, secured),
		fmt.Sprintf("Skills (%d):", len(skills))}
	for _, each := range skills[:min(len(skills), skillsShown)] {
		skill, _ := each.(map[string]any)
		lines = append(lines, fmt.Sprintf("  - %s: %s", shown(skill, "name", shown(skill, "id", "?")), shown(skill, "description", "")))
	}
	return strings.Join(lines, "\n")
}

// failure formats an outbound A2A call error for the model.
func failure(agent string, err error) string {
	if status, answered := errors.AsType[*a2a.Status](err); answered {
		switch status.Code {
		case 401, 403:
			return fmt.Sprintf("Error: peer %q rejected auth (HTTP %d). Check the configured token.", agent, status.Code)
		case 429:
			return fmt.Sprintf("Error: peer %q rate limited us (HTTP 429). Retry later.", agent)
		}
		return fmt.Sprintf("Error: call to %q failed: HTTP %d.", agent, status.Code)
	}
	if refused, answered := errors.AsType[*a2a.Refused](err); answered {
		return refused.Said
	}
	if _, answered := errors.AsType[*a2a.CardRefused](err); answered {
		return "Error: " + err.Error() + "."
	}
	return fmt.Sprintf("Error: call to %q failed: %s.", agent, err)
}

// ask sends a task to a single remote agent and returns its reply with context metadata.
func (r registrant) ask(ctx context.Context, call *tools.Call) string {
	agent, message, talk := arg(call, "agent", "agent_name", "name"), arg(call, "message", "text", "task"), arg(call, "context_id", "contextId")
	if agent == "" || message == "" {
		return `Error: both "agent" and "message" are required.`
	}
	cfg := call.Env.Config
	peer, known := a2a.PeerOf(cfg, agent)
	if !known {
		return fmt.Sprintf("Error: unknown agent %q (not in %s). Pass a configured peer name (see a2a_list) or a full http(s):// URL.", agent,
			whereNamed)
	}
	if err := allowed(ctx, call, peer, "send a task to"); err != nil {
		return err.Error()
	}
	reply, err := r.agents.Ask(ctx, cfg, peer, message, talk)
	if err != nil {
		return failure(agent, err)
	}
	header := fmt.Sprintf("[%s · context %s", agent, reply.Context)
	if reply.State != "" {
		header += " · " + strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(reply.State, "TASK_STATE_", ""), "_", "-"))
	}
	body := strs.Filled(reply.Text, "(no text reply)")
	if reply.State == a2a.InputRequired {
		body += fmt.Sprintf("\n\n(The peer needs more input. Answer by calling a2a_call again with context_id %q.)", reply.Context)
	}
	return header + "]\n" + body
}

// list reports configured peers, persisted conversations, and A2A metrics.
func (r registrant) list(_ context.Context, call *tools.Call) string {
	cfg := call.Env.Config
	var lines []string
	if peers := a2a.Peers(cfg); len(peers) > 0 {
		lines = append(lines, fmt.Sprintf("Configured peers (%d):", len(peers)))
		for _, peer := range peers {
			auth := "none"
			if peer.Token != "" {
				auth = "bearer"
			}
			line := fmt.Sprintf("  - %s: %s (auth: %s)", peer.Name, strs.Filled(peer.Shown(), "?"), auth)
			if len(peer.Capabilities) > 0 {
				line += " caps: " + strings.Join(peer.Capabilities, ", ")
			}
			lines = append(lines, line)
		}
	} else {
		lines = append(lines, "No peers configured. Add them under "+whereNamed+".")
	}
	if kept := a2a.Conversations(cfg); len(kept) > 0 {
		lines = append(lines, "", fmt.Sprintf("Persisted conversations (%d), recall with a2a_history:", len(kept)))
		for _, each := range kept[:min(len(kept), talksShown)] {
			lines = append(lines, "  - "+each)
		}
	}
	counted := r.agents.Counts(cfg)
	lines = append(lines, "", fmt.Sprintf("Metrics: %v in / %v out, %v completed, %v failed, %v streams, %v push sent, %v anti-loop, %v rate-limited, "+
		"avg %vms", counted["inbound_total"], counted["outbound_total"], counted["tasks_completed"], counted["tasks_failed"],
		counted["streams_started"], counted["push_sent"], counted["anti_loop_triggers"], counted["rate_limit_triggers"], counted["avg_latency_ms"]))
	return strings.Join(lines, "\n")
}

// history returns persisted messages for a given A2A context ID.
func history(_ context.Context, call *tools.Call) string {
	talk := arg(call, "context_id", "contextId")
	if talk == "" {
		return `Error: "context_id" is required (see a2a_list for known conversations).`
	}
	limit := historyOf
	if given, err := cast.ToIntE(call.Args["limit"]); err == nil && given != 0 {
		limit = max(1, min(given, historyMost))
	}
	said := a2a.Conversation(call.Env.Config, talk, limit)
	if len(said) == 0 {
		return fmt.Sprintf("No persisted conversation for context %q.", talk)
	}
	lines := []string{fmt.Sprintf("Conversation %s (last %d messages):", talk, len(said))}
	for _, each := range said {
		words := strings.TrimSpace(each.Text)
		if utf8.RuneCountInString(words) > shownOf {
			words = string([]rune(words)[:shownOf]) + " ...[truncated]"
		}
		lines = append(lines, fmt.Sprintf("[%s] %s", each.Role, words))
	}
	return strings.Join(lines, "\n")
}

// answer pairs a peer name with its reply or error string.
type answer struct {
	name, said string
}

func (a answer) failed() bool { return strings.HasPrefix(a.said, "Error:") }

// spread fans out a task across peers concurrently, cancelling remaining requests early when first is true.
func (r registrant) spread(ctx context.Context, cfg *config.Config, peers []a2a.Peer, message, talk string, first bool) []answer {
	asking, stop := context.WithCancel(ctx)
	defer stop()
	jobs := make(chan a2a.Peer, len(peers))
	for _, peer := range peers {
		jobs <- peer
	}
	close(jobs)
	done := make(chan answer, len(peers))
	var running sync.WaitGroup
	for range min(len(peers), workers) {
		running.Go(func() {
			for peer := range jobs {
				if asking.Err() != nil {
					continue
				}
				reply, err := r.agents.Ask(asking, cfg, peer, message, talk)
				switch {
				case err != nil && asking.Err() != nil && ctx.Err() == nil:
					// Cancelled after another peer succeeded first.
				case err != nil:
					done <- answer{peer.Name, "Error: " + err.Error()}
				default:
					done <- answer{peer.Name, strs.Filled(reply.Text, "(no reply)")}
				}
			}
		})
	}
	go func() {
		running.Wait()
		close(done)
	}()
	// Wait for all in-flight workers to finish before returning so conversation files are not updated after return.
	var answers []answer
	found := false
	for each := range done {
		if found {
			continue
		}
		answers = append(answers, each)
		if first && !each.failed() {
			found = true
			stop()
		}
	}
	return answers
}

// orchestrate sends a task to all peers matching capability and aggregates replies by mode.
func (r registrant) orchestrate(ctx context.Context, call *tools.Call) string {
	capability, message, talk := arg(call, "capability"), arg(call, "message", "task"), arg(call, "context_id")
	mode := strings.ToLower(arg(call, "mode"))
	if mode != "first" && mode != "best" {
		mode = "all"
	}
	switch {
	case message == "":
		return `Error: "message" is required.`
	case capability == "":
		return `Error: "capability" is required (or use "*" for all peers).`
	}
	cfg := call.Env.Config
	var matched []a2a.Peer
	for _, peer := range a2a.Peers(cfg) {
		if peer.URL != "" && (capability == "*" || slices.Contains(peer.Capabilities, capability)) {
			matched = append(matched, peer)
		}
	}
	if len(matched) == 0 {
		return fmt.Sprintf("Error: no configured peers advertise capability %q.", capability)
	}
	answers := r.spread(ctx, cfg, matched, message, talk, mode == "first")
	slices.SortStableFunc(answers, func(a, b answer) int { return strings.Compare(a.name, b.name) })
	if mode == "all" {
		lines := []string{fmt.Sprintf("Orchestrated %q to %d peer(s):", capability, len(matched))}
		for _, each := range answers {
			lines = append(lines, fmt.Sprintf("\n--- %s ---", each.name), each.said)
		}
		return strings.Join(lines, "\n")
	}
	var picked *answer
	for i, each := range answers {
		if each.failed() {
			continue
		}
		if picked == nil || mode == "best" && utf8.RuneCountInString(each.said) > utf8.RuneCountInString(picked.said) {
			picked = &answers[i]
		}
	}
	if picked == nil {
		lines := []string{"All peers failed:"}
		for _, each := range answers {
			lines = append(lines, fmt.Sprintf("  %s: %s", each.name, each.said))
		}
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("[%s: %s]\n%s", mode, picked.name, picked.said)
}

func (r registrant) Tools() []tools.Def {
	// Expose A2A tools when at least one peer is configured or A2A server mode is enabled.
	offered := func(env *tools.Env) bool {
		if env == nil || env.Config == nil {
			return false
		}
		return len(a2a.Peers(env.Config)) > 0 || env.Config.GetBool(gatewayconfig.Enabled(a2aconfig.Name))
	}
	text := func(description string) map[string]any { return tools.Property("string", description) }
	def := func(name, title, about, icon, subject string, effect tools.Effect, description string, required []string, properties map[string]any,
		handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: group, Icon: icon, Subject: subject,
			Schema: tools.Schema(description, required, properties), Handler: handler, Check: offered, Effect: effect, Unfocused: true,
			// Reaching a peer that is not configured waits for the user to allow it, so those handlers report when they start.
			Starts: name == "a2a_discover" || name == "a2a_call",
			// Remote peer output is untrusted external data.
			Untrusted: name != "a2a_list",
			Lacks: func(*tools.Env) string {
				return "Requires at least one configured peer or A2A enabled in A2A settings."
			}}
	}
	return []tools.Def{
		def("a2a_discover", "Agent card", "Fetch a remote agent's A2A card", tools.IconFetch, "url", tools.ReadOnly,
			"Fetch a remote agent's A2A Agent Card (name, capabilities, skills) from a URL. Use this to find out what a remote agent can do "+
				"before calling it.", []string{"url"},
			map[string]any{"url": text("The remote A2A agent's base URL, e.g. http://localhost:9999, or a configured peer's name.")}, discover),
		def("a2a_call", "Ask an agent", "Send a task to a remote agent and get its reply", tools.IconAgent, "agent", tools.Mutates,
			"Send a natural-language task to a remote A2A agent and return its reply. The agent is a peer (any A2A-compliant framework), "+
				`not a sub-agent you control. Pass "context_id" from a previous reply to continue a multi-turn exchange.`,
			[]string{"agent", "message"}, map[string]any{
				"agent":      text("Configured peer name (see a2a_list) or a full http(s):// URL."),
				"message":    text("The task / message to send the peer, in natural language."),
				"context_id": text("Optional: context id from a prior reply, to continue the conversation."),
			}, r.ask),
		def("a2a_list", "Other agents", "List configured peer agents and conversations", tools.IconFind, "", tools.ReadOnly,
			"List configured A2A peer agents, persisted A2A conversations, and metrics.", []string{}, map[string]any{}, r.list),
		def("a2a_history", "Agent talk", "Read a persisted A2A conversation transcript", tools.IconRead, "context_id", tools.ReadOnly,
			"Recall a persisted A2A conversation transcript by context_id. It survives restarts and context compaction. Use a2a_list to see "+
				"known context ids.", []string{"context_id"}, map[string]any{
				"context_id": text("The context id for the conversation to recall."),
				"limit":      tools.Property("integer", "Max messages to return (default 50, max 200)."),
			}, history),
		def("a2a_orchestrate", "Ask several agents", "Send a task to multiple agents by capability", tools.IconAgent, "capability", tools.Mutates,
			"Fan-out a task to multiple peer agents by capability. Peers are matched by the capabilities their entries list (see a2a_list). "+
				`Modes: "all" (return all replies), "first" (first successful), "best" (longest successful reply).`,
			[]string{"capability", "message"}, map[string]any{
				"capability": text(`Capability to match (e.g. "research", "code") or "*" for all peers.`),
				"message":    text("The task to send to all matching peers."),
				"mode": map[string]any{"type": "string", "enum": []string{"all", "first", "best"},
					"description": `How to aggregate results. Default: "all".`},
				"context_id": text("Optional: shared context id for all peers."),
			}, r.orchestrate),
	}
}
