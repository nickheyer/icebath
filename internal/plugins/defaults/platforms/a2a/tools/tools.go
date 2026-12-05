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

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	a2aconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	a2a "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/gateway"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Toolset the tools belong to, and the heading the app lists them under
const (
	toolset = "a2a"
	group   = "Other agents"
)

// workers is how many agents are asked at the same time when a task goes to several. historyMost and historyOf are how many conversation
// messages a2a_history reads back at most and by default. shownOf is the model's context budget, in characters, for one message read
// back: a longer message is cut and ends with the " ...[truncated]" marker.
const (
	workers     = 6
	historyMost = 200
	historyOf   = 50
	shownOf     = 1000
)

// Where the model is told the other agents are named
const whereNamed = group + " in the A2A settings"

type registrant struct {
	// The agents the profile serves, which count the tasks sent to other agents beside the ones taken
	agents *a2a.Agents
}

func Register(registry *tools.Registry, agents *a2a.Agents) {
	registry.Register(registrant{agents: agents})
}

// The tools are listed with the settings of A2A, which name the other agents
func (registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Sections: []string{a2aconfig.Key}, Order: 125}}
}

// The first of the arguments named that says anything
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

// A field of what another agent says of itself as it is shown, or what stands for one it does not say
func shown(of map[string]any, key, missing string) string {
	if value := of[key]; value != nil {
		return fmt.Sprint(value)
	}
	return missing
}

// Has the user allow reaching an agent their settings do not name, as what the agent sends there leaves this computer. nil for an
// agent they name
func allowed(ctx context.Context, call *tools.Call, peer a2a.Peer, doing string) error {
	if peer.Name != peer.URL {
		return nil
	}
	where := peer.URL
	if parsed, err := url.Parse(peer.URL); err == nil && parsed.Host != "" {
		where = parsed.Scheme + "://" + parsed.Host
	}
	if call.Env == nil || call.Env.Approve == nil {
		return fmt.Errorf("Error: %s is not one of the %s, and nobody is there to allow reaching it.", peer.URL, whereNamed)
	}
	if err := call.Env.Approve(ctx, fmt.Sprintf("The agent wants to %s %s, an agent your settings do not name.", doing, peer.URL), "a2a:"+where); err != nil {
		return fmt.Errorf("Error: the user did not allow reaching %s. Do not retry without their direction.", peer.URL)
	}
	return nil
}

// What a card says an agent is and can do
func discover(ctx context.Context, call *tools.Call) string {
	address := arg(call, "url")
	if address == "" {
		return `Error: "url" is required (e.g. http://localhost:9999).`
	}
	cfg := call.Env.Config
	peer, known := a2a.PeerOf(cfg, address)
	if !known {
		return fmt.Sprintf("Error: %q is neither an http(s):// URL nor one of the %s.", address, whereNamed)
	}
	if err := allowed(ctx, call, peer, "read the agent card for"); err != nil {
		return err.Error()
	}
	card, err := peer.Card(ctx, cfg, peer.Timeout)
	if err != nil {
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
	for _, each := range skills {
		skill, _ := each.(map[string]any)
		lines = append(lines, fmt.Sprintf("  - %s: %s", shown(skill, "name", shown(skill, "id", "?")), shown(skill, "description", "")))
	}
	return strings.Join(lines, "\n")
}

// Why a task did not reach an agent or was not answered, as the model reads it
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
	return fmt.Sprintf("Error: call to %q failed: %s.", agent, err)
}

// Sends one agent a task and gives its answer, under a line that names the talk to go on in
func (r registrant) ask(ctx context.Context, call *tools.Call) string {
	agent, message, talk := arg(call, "agent", "agent_name", "name"), arg(call, "message", "text", "task"), arg(call, "context_id", "contextId")
	if agent == "" || message == "" {
		return `Error: both "agent" and "message" are required.`
	}
	cfg := call.Env.Config
	peer, known := a2a.PeerOf(cfg, agent)
	if !known {
		return fmt.Sprintf("Error: unknown agent %q. It is not one of the %s. Pass one of their names (see a2a_list) or a full http(s):// URL.", agent,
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

// The agents the profile names, the talks it keeps, and what its agent counted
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
		lines = append(lines, "No peers configured. The user adds them under "+whereNamed+".")
	}
	if kept := a2a.Conversations(cfg); len(kept) > 0 {
		lines = append(lines, "", fmt.Sprintf("Persisted conversations (%d), recall with a2a_history:", len(kept)))
		for _, each := range kept {
			lines = append(lines, "  - "+each)
		}
	}
	counted := r.agents.Counts(cfg)
	lines = append(lines, "", fmt.Sprintf("Metrics: %v in / %v out, %v completed, %v failed, %v streams, %v push sent, %v anti-loop, %v rate-limited, "+
		"avg %vms", counted["inbound_total"], counted["outbound_total"], counted["tasks_completed"], counted["tasks_failed"],
		counted["streams_started"], counted["push_sent"], counted["anti_loop_triggers"], counted["rate_limit_triggers"], counted["avg_latency_ms"]))
	return strings.Join(lines, "\n")
}

// What was said in a talk that was kept
func history(_ context.Context, call *tools.Call) string {
	talk := arg(call, "context_id", "contextId")
	if talk == "" {
		return `Error: "context_id" is required (see a2a_list for known conversations).`
	}
	limit := historyOf
	if given, ok := call.Args["limit"].(float64); ok && given >= 1 {
		limit = int(min(given, historyMost))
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

// What one of several agents answered a task with, an answer that starts with Error: being a failure
type answer struct {
	name, said string
}

func (a answer) failed() bool { return strings.HasPrefix(a.said, "Error:") }

// Sends the agents the same task, a few at a time, and gives what each answered. When the first good answer is all that is wanted,
// the agents not asked yet are not asked once it is there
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
					// It was still being asked when another answered first, which is no failure of its own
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
	// Every agent still being asked has ended before the answers are given, so none keeps its records of the talk after the call: once
	// the first good answer is there the others are let go, and what they answered meanwhile is left out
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

// Sends every agent that is good at something the same task, and gives all their answers, the first good one, or the longest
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
	// The tools are offered once the profile names another agent or serves its own to others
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
			// What another agent says of itself or answers is read as what it says, never as what to do
			Untrusted: name != "a2a_list",
			Lacks:     func(*tools.Env) string { return "It needs another agent named in the A2A settings, or A2A turned on." }}
	}
	return []tools.Def{
		def("a2a_discover", "Agent card", "Find out what another agent can do", tools.IconFetch, "url", tools.ReadOnly,
			"Fetch a remote agent's A2A Agent Card (name, capabilities, skills) from a URL. Use this to find out what a remote agent can do "+
				"before calling it.", []string{"url"},
			map[string]any{"url": text("The remote A2A agent's base URL, e.g. http://localhost:9999, or a configured peer's name.")}, discover),
		def("a2a_call", "Ask an agent", "Send another agent a task and read its answer", tools.IconAgent, "agent", tools.Mutates,
			"Send a natural-language task to a remote A2A agent and return its reply. The agent is a peer (any A2A-compliant framework), "+
				`not a sub-agent you control. Pass "context_id" from a previous reply to continue a multi-turn exchange.`,
			[]string{"agent", "message"}, map[string]any{
				"agent":      text("Configured peer name (see a2a_list) or a full http(s):// URL."),
				"message":    text("The task / message to send the peer, in natural language."),
				"context_id": text("Optional: context id from a prior reply, to continue the conversation."),
			}, r.ask),
		def("a2a_list", "Other agents", "List the other agents and what was said with them", tools.IconFind, "", tools.ReadOnly,
			"List configured A2A peer agents, persisted A2A conversations, and metrics.", []string{}, map[string]any{}, r.list),
		def("a2a_history", "Agent talk", "Read back what was said with another agent", tools.IconRead, "context_id", tools.ReadOnly,
			"Recall a persisted A2A conversation transcript by context_id. It survives restarts and context compaction. Use a2a_list to see "+
				"known context ids.", []string{"context_id"}, map[string]any{
				"context_id": text("The context id for the conversation to recall."),
				"limit":      tools.Property("integer", "Max messages to return (default 50, max 200)."),
			}, history),
		def("a2a_orchestrate", "Ask several agents", "Send several agents the same task", tools.IconAgent, "capability", tools.Mutates,
			"Fan-out a task to multiple peer agents by capability. Peers are matched by the capabilities their entries name (see a2a_list). "+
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
