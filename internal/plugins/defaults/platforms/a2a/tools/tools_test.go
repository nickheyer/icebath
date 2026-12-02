package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	a2aconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	a2a "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/gateway"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Other agents of the test's own, each under a path of one address: what each was sent, and how each answers
type others struct {
	mu   sync.Mutex
	sent map[string][]map[string]any
	auth map[string][]string
}

func (o *others) asked(name string) []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]map[string]any(nil), o.sent[name]...)
}

func (o *others) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	answer := func(value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	switch {
	case rest == ".well-known/agent-card.json" && name == "coder":
		// An agent of before the protocol's first version keeps its card elsewhere
		http.NotFound(w, r)
	case rest == ".well-known/agent.json" && name == "coder":
		answer(map[string]any{"name": "Coder", "protocolVersion": "0.3", "url": "http://" + r.Host + "/coder/rpc"})
	case rest == ".well-known/agent-card.json" && name == "scout":
		answer(map[string]any{"name": "Scout", "description": "Finds things out.", "capabilities": map[string]any{"streaming": true},
			"security":            []any{map[string]any{"bearer": []any{}}},
			"supportedInterfaces": []any{map[string]any{"protocolBinding": "JSONRPC", "protocolVersion": "1.0", "url": "http://" + r.Host + "/scout/a2a"}},
			"skills": []any{map[string]any{"id": "search", "name": "Search", "description": "Searches the web."},
				map[string]any{"id": "read", "description": "Reads pages."}}})
	case rest == ".well-known/agent-card.json":
		http.Error(w, "no card", http.StatusInternalServerError)
	case r.Method == http.MethodPost:
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		o.mu.Lock()
		o.sent[name] = append(o.sent[name], body)
		o.auth[name] = append(o.auth[name], r.Header.Get("Authorization")+" "+r.Header.Get("A2A-Version")+" "+rest)
		o.mu.Unlock()
		params, _ := body["params"].(map[string]any)
		message, _ := params["message"].(map[string]any)
		words := message["parts"].([]any)[0].(map[string]any)["text"].(string)
		conversation, _ := message["contextId"].(string)
		switch {
		case name == "scout" && r.Header.Get("Authorization") != "Bearer TOKEN":
			http.Error(w, "who are you", http.StatusUnauthorized)
		case name == "busy":
			http.Error(w, "slow down", http.StatusTooManyRequests)
		case strings.Contains(words, "explode"):
			answer(map[string]any{"jsonrpc": "2.0", "id": body["id"], "error": map[string]any{"code": -32000, "message": "boom"}})
		case strings.Contains(words, "which one"):
			answer(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"task": map[string]any{"id": "t2", "contextId": "ctx-theirs",
				"status": map[string]any{"state": "TASK_STATE_INPUT_REQUIRED", "message": map[string]any{"role": "ROLE_AGENT",
					"parts": []any{map[string]any{"text": "The red one or the blue one?"}}}}}}})
		case name == "coder":
			answer(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"message": map[string]any{"role": "ROLE_AGENT",
				"contextId": conversation, "parts": []any{map[string]any{"text": "A much longer answer from the coder about " + words}}}}})
		default:
			answer(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"task": map[string]any{"id": "t1", "contextId": conversation,
				"status":    map[string]any{"state": "TASK_STATE_COMPLETED"},
				"artifacts": []any{map[string]any{"artifactId": "a1", "parts": []any{map[string]any{"text": "Found: " + words}}}}}}})
		}
	default:
		http.NotFound(w, r)
	}
}

func TestA2ATools(t *testing.T) {
	o := &others{sent: map[string][]map[string]any{}, auth: map[string][]string{}}
	server := httptest.NewServer(o)
	defer server.Close()
	cfg := gatewaytest.Config(t, a2aconfig.Register, nil)
	defs := map[string]tools.Def{}
	for _, def := range (registrant{agents: a2a.Register(new(gateway.Registry), nil)}).Tools() {
		defs[def.Name] = def
		if def.Toolset != "a2a" || def.Schema == nil || def.About == "" || len(def.About) > 70 || strings.HasSuffix(def.About, ".") {
			t.Errorf("%s is declared as %+v", def.Name, def)
		}
	}
	if len(defs) != 5 {
		t.Fatalf("%d tools are declared", len(defs))
	}
	var asked []string
	allow := true
	env := &tools.Env{Config: cfg, Approve: func(_ context.Context, action, reason string) error {
		asked = append(asked, reason+" "+action)
		if !allow {
			return errors.New("no")
		}
		return nil
	}}
	call := func(name string, args map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		json.Unmarshal(raw, &decoded)
		return defs[name].Handler(context.Background(), &tools.Call{Name: name, Args: decoded, RawArgs: string(raw), Env: env})
	}

	// The tools are offered once the profile names another agent
	if defs["a2a_call"].Check(env) {
		t.Error("the tools are offered with no agent named and A2A off")
	}
	if got := call("a2a_list", nil); !strings.HasPrefix(got, "No peers configured. The user adds them under Other agents in the A2A settings.\n\nMetrics: 0 in / 0 out") {
		t.Errorf("no agents are listed as %q", got)
	}
	if err := cfg.Set(a2aconfig.Agents, map[string]any{
		"scout": map[string]any{"url": server.URL + "/scout/", "token": "TOKEN", "capabilities": []string{"research"}, "tenant": "blue"},
		"coder": map[string]any{"url": server.URL + "/coder", "capabilities": []string{"code", "research"}, "timeout": "45s"},
		"busy":  map[string]any{"url": server.URL + "/busy", "capabilities": []string{"queue"}},
	}); err != nil {
		t.Fatal(err)
	}
	if !defs["a2a_call"].Check(env) {
		t.Error("the tools are not offered with agents named")
	}
	if got := call("a2a_list", nil); !strings.HasPrefix(got, "Configured peers (3):\n  - busy: "+server.URL+"/busy (auth: none) caps: queue\n  - coder: "+
		server.URL+"/coder (auth: none) caps: code, research\n  - scout: "+server.URL+"/scout/ (auth: bearer) caps: research\n\nMetrics: ") {
		t.Errorf("the agents are listed as %q", got)
	}

	// What an agent says of itself, read by its name without asking the person, and by an address only once they allow it
	card := call("a2a_discover", map[string]any{"url": "scout"})
	if card != "Agent: Scout\nDescription: Finds things out.\nURL: "+server.URL+"/scout/a2a\nProtocol: JSONRPC v1.0\n"+
		"Streaming: true  Push: false  Auth required: yes\nSkills (2):\n  - Search: Searches the web.\n  - read: Reads pages." || len(asked) != 0 {
		t.Errorf("the card of a named agent reads %q after asking %v", card, asked)
	}
	old := call("a2a_discover", map[string]any{"url": server.URL + "/coder"})
	if old != "Agent: Coder\nDescription: \nURL: "+server.URL+"/coder/rpc\nProtocol: v0.3 (pre-1.0 card)\nStreaming: false  Push: false  Auth required: no\nSkills (0):" ||
		len(asked) != 1 || !strings.HasPrefix(asked[0], "a2a:"+server.URL+" The agent wants to read the agent card of "+server.URL+"/coder") {
		t.Errorf("the card at an address reads %q after asking %v", old, asked)
	}
	allow = false
	if got := call("a2a_discover", map[string]any{"url": server.URL + "/coder"}); !strings.HasPrefix(got, "Error: the user did not allow reaching") {
		t.Errorf("an address the person refused gave %q", got)
	}
	if got := call("a2a_call", map[string]any{"agent": server.URL + "/coder", "message": "hello"}); !strings.HasPrefix(got, "Error: the user did not allow reaching") ||
		len(o.asked("coder")) != 0 {
		t.Errorf("a task for an address the person refused gave %q", got)
	}
	allow = true
	for args, want := range map[string]string{"": `Error: "url" is required`, "nobody": `Error: "nobody" is neither an http(s):// URL nor one of the Other agents`,
		server.URL + "/missing": "Error: discovery failed — HTTP 500 from " + server.URL + "/missing."} {
		if got := call("a2a_discover", map[string]any{"url": args}); !strings.HasPrefix(got, want) {
			t.Errorf("discovering %q gave %q", args, got)
		}
	}

	// A task goes to where the card says, with the token, the tenant, and what is private masked, and the answer names the conversation
	answer := call("a2a_call", map[string]any{"agent": "scout", "message": "the price of tea, mail it to ann@example.com"})
	sent := o.asked("scout")
	if len(sent) != 1 {
		t.Fatalf("the scout was asked %d times and answered %q", len(sent), answer)
	}
	params := sent[0]["params"].(map[string]any)
	message := params["message"].(map[string]any)
	conversation, _ := message["contextId"].(string)
	words := message["parts"].([]any)[0].(map[string]any)["text"].(string)
	if sent[0]["method"] != "SendMessage" || sent[0]["jsonrpc"] != "2.0" || !strings.HasPrefix(sent[0]["id"].(string), "task-") || params["tenant"] != "blue" ||
		message["role"] != "ROLE_USER" || !strings.HasPrefix(conversation, "ctx-") || words != "the price of tea, mail it to [redacted-email]" ||
		o.auth["scout"][0] != "Bearer TOKEN 1.0 a2a" {
		t.Errorf("the scout was sent %v with %q", sent[0], o.auth["scout"])
	}
	if answer != "[scout · context "+conversation+" · completed]\nFound: the price of tea, mail it to [redacted-email]" {
		t.Errorf("the scout's answer reads %q", answer)
	}
	// The conversation goes on under its id, and what was said is read back
	if again := call("a2a_call", map[string]any{"agent_name": "scout", "task": "and of coffee", "contextId": conversation}); again !=
		"[scout · context "+conversation+" · completed]\nFound: and of coffee" {
		t.Errorf("the scout's second answer reads %q", again)
	}
	if got := call("a2a_history", map[string]any{"context_id": conversation}); got != "Conversation "+conversation+" (last 4 messages):\n"+
		"[user] the price of tea, mail it to [redacted-email]\n[agent] Found: the price of tea, mail it to [redacted-email]\n"+
		"[user] and of coffee\n[agent] Found: and of coffee" {
		t.Errorf("the conversation reads %q", got)
	}
	if got := call("a2a_history", map[string]any{"context_id": conversation, "limit": 1}); got != "Conversation "+conversation+" (last 1 messages):\n[agent] Found: and of coffee" {
		t.Errorf("the end of the conversation reads %q", got)
	}
	if got := call("a2a_history", map[string]any{"context_id": "ctx-none"}); got != `No persisted conversation for context "ctx-none".` {
		t.Errorf("a conversation nobody had reads %q", got)
	}
	if got := call("a2a_history", nil); !strings.HasPrefix(got, `Error: "context_id" is required`) {
		t.Errorf("no conversation reads %q", got)
	}
	if got := call("a2a_list", nil); !strings.Contains(got, "\n\nPersisted conversations (1) — recall with a2a_history:\n  - "+conversation+"\n\nMetrics: 2 in / 2 out, ") {
		t.Errorf("the conversations are listed as %q", got)
	}

	// An agent that needs more says so, in the conversation it names, and an agent of an older card answers at the address its card names
	if more := call("a2a_call", map[string]any{"agent": "scout", "message": "which one do you mean"}); more != "[scout · context ctx-theirs · input-required]\n"+
		"The red one or the blue one?\n\n(The peer needs more input — answer by calling a2a_call again with context_id \"ctx-theirs\".)" {
		t.Errorf("an agent that needs more reads %q", more)
	}
	if coded := call("a2a_call", map[string]any{"agent": "coder", "message": "sort a list"}); !strings.HasSuffix(coded, "]\nA much longer answer from the coder about sort a list") ||
		strings.Contains(coded, "·  ·") || o.auth["coder"][0] != " 1.0 rpc" {
		t.Errorf("the coder's answer reads %q, asked as %q", coded, o.auth["coder"])
	}
	// What fails says how
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"agent": "scout"}, `Error: both "agent" and "message" are required.`},
		{map[string]any{"agent": "nobody", "message": "hi"}, `Error: unknown agent "nobody". It is none of the Other agents in the A2A settings`},
		{map[string]any{"agent": "scout", "message": "explode"}, `Peer "scout" returned an error: boom`},
		{map[string]any{"agent": "busy", "message": "hi"}, `Error: peer "busy" rate limited us (HTTP 429). Retry later.`},
	} {
		if got := call("a2a_call", c.args); !strings.HasPrefix(got, c.want) {
			t.Errorf("%v gave %q, want %q", c.args, got, c.want)
		}
	}
	if err := cfg.Set(a2aconfig.Agents+".scout.token", "WRONG"); err != nil {
		t.Fatal(err)
	}
	if got := call("a2a_call", map[string]any{"agent": "scout", "message": "hi"}); got != `Error: peer "scout" rejected auth (HTTP 401). Check the configured token.` {
		t.Errorf("a token the agent does not know gave %q", got)
	}
	if err := cfg.Set(a2aconfig.Agents+".scout.token", "TOKEN"); err != nil {
		t.Fatal(err)
	}

	// The same task for every agent that is good at something: all their answers, the longest, or the first
	all := call("a2a_orchestrate", map[string]any{"capability": "research", "message": "tides"})
	if all != "Orchestrated \"research\" to 2 peer(s):\n\n--- coder ---\nA much longer answer from the coder about tides\n\n--- scout ---\nFound: tides" {
		t.Errorf("every answer reads %q", all)
	}
	if best := call("a2a_orchestrate", map[string]any{"capability": "research", "message": "tides", "mode": "BEST"}); best !=
		"[best: coder]\nA much longer answer from the coder about tides" {
		t.Errorf("the longest answer reads %q", best)
	}
	if first := call("a2a_orchestrate", map[string]any{"capability": "research", "message": "tides", "mode": "first"}); first !=
		"[first: coder]\nA much longer answer from the coder about tides" && first != "[first: scout]\nFound: tides" {
		t.Errorf("the first answer reads %q", first)
	}
	if everyone := call("a2a_orchestrate", map[string]any{"capability": "*", "message": "tides"}); !strings.HasPrefix(everyone, "Orchestrated \"*\" to 3 peer(s):\n\n--- busy ---\nError: HTTP 429: Too Many Requests\n\n--- coder ---") {
		t.Errorf("every agent's answer reads %q", everyone)
	}
	if none := call("a2a_orchestrate", map[string]any{"capability": "queue", "message": "tides", "mode": "best"}); none != "All peers failed:\n  busy: Error: HTTP 429: Too Many Requests" {
		t.Errorf("answers that all failed read %q", none)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"capability": "research"}, `Error: "message" is required.`},
		{map[string]any{"message": "tides"}, `Error: "capability" is required (or use "*" for all peers).`},
		{map[string]any{"capability": "painting", "message": "tides"}, `Error: no configured peers advertise capability "painting".`},
	} {
		if got := call("a2a_orchestrate", c.args); got != c.want {
			t.Errorf("%v gave %q, want %q", c.args, got, c.want)
		}
	}
}
