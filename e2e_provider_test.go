package icebath

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// tourModels are the models the mock provider lists. New sessions start on the first.
var tourModels = []string{"tour-large", "tour-small"}

// The messages a test sends the mock provider, one per exchange it knows.
const (
	sayHello  = "Hello, who are you?"
	sayFormat = "Show me your formatting"
	sayThink  = "Think it through first"
	sayStory  = "Tell me a long story"
	sayList   = "List the files here"
	sayDelete = "Delete the build folder"
	sayWait   = "Wait for my word"
)

// exchange is what the mock provider answers to a user message that contains say: the reasoning it streams first, its reply, a command it
// asks the terminal tool to run when the request offers that tool, and the reply that follows once the command's result came back.
type exchange struct {
	say, thought, reply, command, after string
}

// talk is every exchange the mock provider knows.
var talk = []exchange{
	{say: sayHello, reply: "I am the local mock model. How can I help?"},
	{say: sayFormat, reply: formatting},
	{say: sayThink, thought: "The user wants to see reasoning. I work out what is asked, what I know, and the short answer. Then I " +
		"answer in one line.", reply: "The short answer is yes."},
	{say: sayStory, reply: story()},
	{say: sayList, reply: "I will list them.", command: "ls -la", after: "The listing is above."},
	{say: sayDelete, reply: "I will remove it.", command: "rm -rf ./build", after: "The folder was deleted."},
	{say: sayWait, reply: "I waited for your word."},
}

// formatting is a reply that uses every kind of formatting a model writes.
const formatting = "# Formatting sample\n\nHere is **bold**, *italic*, `code` and a [link](https://icebath.app).\n\n" +
	"## A list\n\n1. First the install\n2. Then the first run\n   - with a nested point\n   - and another\n3. Then the tour\n\n" +
	"## Code\n\n```go\nfunc main() {\n\tfmt.Println(\"hello from the tour\")\n}\n```\n\n" +
	"## A table\n\n| Feature | Reached with | Holds |\n|---|---|---|\n| Commands | a slash | Every command |\n" +
	"| Settings | a command | Every setting |\n\n> A quote, to close.\n\nEnd of formatting sample."

// story returns a reply in twelve parts, long enough to arrive in many pieces.
func story() string {
	var parts []string
	for part := 1; part <= 12; part++ {
		var sentences []string
		for line := 1; line <= 6; line++ {
			sentences = append(sentences, fmt.Sprintf("This is sentence %d of part %d, written so the reply runs long.", line, part))
		}
		parts = append(parts, fmt.Sprintf("## Part %d\n\n%s", part, strings.Join(sentences, " ")))
	}
	return strings.Join(parts, "\n\n") + "\n\nThe story ends here."
}

// exchanged returns the exchange for say, and fails the test when the mock provider has nothing scripted for it.
func exchanged(t *testing.T, say string) exchange {
	t.Helper()
	at := slices.IndexFunc(talk, func(each exchange) bool { return each.say == say })
	if at < 0 {
		t.Fatalf("the mock provider has nothing scripted for %q", say)
	}
	return talk[at]
}

// tour is a mock model provider that speaks the OpenAI chat completions protocol under /v1, like a model server someone runs: it lists
// tourModels and answers from talk, streamed or whole, with reasoning, tool calls, token usage and structured output. A reply a test
// holds stops at its hold point until the test releases it.
type tour struct {
	web *httptest.Server
	// listed counts the model listings the provider answered
	listed atomic.Int32
	mu     sync.Mutex
	// holds are the held replies by the message they answer
	holds map[string]*held
	// texts holds the text of every message of every request for a session's own turn, which offers the model tools, in the order they
	// came. A title or a summary the server asks for beside a turn offers none and is left out
	texts []string
}

// held is a reply that stops at a point until the test releases it.
type held struct {
	// cut is how many bytes of the reply go out before it stops
	cut int
	// reached is closed once a request got to the point, and released once the test released the reply
	reached, released chan struct{}
	reach, release    sync.Once
}

// newTour starts the mock provider for the test. When the test ends, after the servers the test started later stopped, it releases
// every held reply and stops.
func newTour(t *testing.T) *tour {
	t.Helper()
	m := &tour{holds: map[string]*held{}}
	m.web = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.web.Close)
	t.Cleanup(m.letGo)
	return m
}

// base returns the base URL that a provider for the mock uses.
func (m *tour) base() string {
	return m.web.URL + "/v1"
}

// hold makes the reply to say stop just before the text from, or before its first byte when from is empty, and returns what stops it.
// Only the request for a session's own turn stops there.
func (m *tour) hold(t *testing.T, say, from string) *held {
	t.Helper()
	reply := exchanged(t, say).reply
	cut := strings.Index(reply, from)
	if cut < 0 {
		t.Fatalf("the reply to %q does not contain %q", say, from)
	}
	h := &held{cut: cut, reached: make(chan struct{}), released: make(chan struct{})}
	m.mu.Lock()
	m.holds[say] = h
	m.mu.Unlock()
	return h
}

// letGo releases every held reply.
func (m *tour) letGo() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.holds {
		h.letGo()
	}
}

// letGo releases the held reply, at once and for every request that reaches its point later.
func (h *held) letGo() {
	h.release.Do(func() { close(h.released) })
}

// wait tells that a request got to the hold point and waits until the test releases the reply. It reports false when the request
// ended first.
func (h *held) wait(ctx context.Context) bool {
	h.reach.Do(func() { close(h.reached) })
	select {
	case <-h.released:
		return true
	case <-ctx.Done():
		return false
	}
}

// await waits until a request got to the hold point, and fails the test when none does within the test's bound.
func (h *held) await(t *testing.T) {
	t.Helper()
	select {
	case <-h.reached:
	case <-timed(t).Done():
		t.Fatal("no request for the session's turn reached the point where its reply waits")
	}
}

// serve answers the model listing and the chat completions, and nothing else.
func (m *tour) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		m.listed.Add(1)
		var listed []map[string]any
		for _, id := range tourModels {
			listed = append(listed, map[string]any{"id": id, "object": "model", "owned_by": "tour", "context_length": 200000})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": listed})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		m.chat(w, r)
	default:
		http.NotFound(w, r)
	}
}

// asked is the part of a chat completions request the mock provider reads.
type asked struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools  []offered `json:"tools"`
	Format struct {
		Schema struct {
			Schema map[string]any `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

// offered is a tool a request offers the model.
type offered struct {
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

// said returns the text in a message's content: a string, or the joined text parts in a list.
func said(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	json.Unmarshal(content, &parts)
	for _, part := range parts {
		text += part.Text
	}
	return text
}

// fill returns a value that fits the JSON schema, for a request that asks for structured output.
func fill(schema map[string]any) any {
	kind, _ := schema["type"].(string)
	switch kind {
	case "object":
		value := map[string]any{}
		properties, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, name := range required {
			property, _ := properties[fmt.Sprint(name)].(map[string]any)
			value[fmt.Sprint(name)] = fill(property)
		}
		return value
	case "array":
		items, _ := schema["items"].(map[string]any)
		return []any{fill(items)}
	case "integer", "number":
		return 1
	case "boolean":
		return true
	}
	if choices, _ := schema["enum"].([]any); len(choices) > 0 {
		return choices[0]
	}
	return "An icebath tour"
}

// answer picks what the mock replies to body. A request for structured output gets a value that fits its schema. A request with an
// exchange's message in its last user message gets the reply that follows the exchange's command once a tool result came back, the
// command when the request offers the terminal tool, and otherwise the reasoning and reply. Any other request gets ok. hold stops the
// reply, nil when the reply does not stop.
func (m *tour) answer(body asked) (thought, text, command string, hold *held) {
	if body.Format.Schema.Schema != nil {
		filled, _ := json.Marshal(fill(body.Format.Schema.Schema))
		return "", string(filled), "", nil
	}
	user, ran := "", false
	for _, message := range body.Messages {
		switch message.Role {
		case "user":
			user, ran = said(message.Content), false
		case "tool":
			ran = true
		}
	}
	terminal := slices.ContainsFunc(body.Tools, func(tool offered) bool { return tool.Function.Name == "terminal" })
	for _, each := range talk {
		switch {
		case !strings.Contains(user, each.say):
		case ran:
			return "", each.after, "", nil
		case each.command != "" && terminal:
			return "", each.reply, each.command, nil
		default:
			// A session's own turn offers the model tools, and a title or a summary that the server asks for beside it comes without tools,
			// so only the turn waits.
			if len(body.Tools) > 0 {
				m.mu.Lock()
				hold = m.holds[each.say]
				m.mu.Unlock()
			}
			return each.thought, each.reply, "", hold
		}
	}
	return "", "ok", "", nil
}

// chat answers a chat completions request, whole or as a stream of server-sent events in pieces of 24 bytes, reasoning first, and with
// the tool call and the token usage last. A held reply stops at its hold point until the test releases it.
func (m *tour) chat(w http.ResponseWriter, r *http.Request) {
	var body asked
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(body.Tools) > 0 {
		m.mu.Lock()
		for _, message := range body.Messages {
			m.texts = append(m.texts, said(message.Content))
		}
		m.mu.Unlock()
	}
	thought, text, command, hold := m.answer(body)
	cut := len(text)
	if hold != nil {
		cut = min(hold.cut, len(text))
	}
	prompt, completion := 1200+40*len(body.Messages), max(len(text)/4, 8)
	usage := map[string]any{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion}
	var calls []map[string]any
	finish := "stop"
	if command != "" {
		arguments, _ := json.Marshal(map[string]string{"command": command})
		calls = []map[string]any{{"index": 0, "id": "call_tour", "type": "function",
			"function": map[string]any{"name": "terminal", "arguments": string(arguments)}}}
		finish = "tool_calls"
	}
	whole := map[string]any{"id": "chatcmpl-tour", "created": 0, "model": body.Model}
	if !body.Stream {
		if hold != nil && !hold.wait(r.Context()) {
			return
		}
		message := map[string]any{"role": "assistant", "content": text}
		if thought != "" {
			message["reasoning_content"] = thought
		}
		if calls != nil {
			message["tool_calls"] = calls
		}
		whole["object"], whole["usage"] = "chat.completion", usage
		whole["choices"] = []map[string]any{{"index": 0, "message": message, "finish_reason": finish}}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(whole)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	whole["object"] = "chat.completion.chunk"
	send := func(delta map[string]any, finish any) {
		whole["choices"] = []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}
		data, _ := json.Marshal(whole)
		fmt.Fprintf(w, "data: %s\n\n", data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	pieces := func(field, text string) {
		for len(text) > 0 {
			piece := min(24, len(text))
			for piece < len(text) && text[piece]&0xc0 == 0x80 {
				piece++
			}
			send(map[string]any{field: text[:piece]}, nil)
			text = text[piece:]
		}
	}
	send(map[string]any{"role": "assistant", "content": ""}, nil)
	pieces("reasoning_content", thought)
	pieces("content", text[:cut])
	if hold != nil && !hold.wait(r.Context()) {
		return
	}
	pieces("content", text[cut:])
	if calls != nil {
		send(map[string]any{"tool_calls": calls}, nil)
	}
	send(map[string]any{}, finish)
	whole["choices"], whole["usage"] = []any{}, usage
	data, _ := json.Marshal(whole)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
}

// sent reports how many messages of the requests for a session's own turn the mock answered so far hold marker in their text.
func (m *tour) sent(marker string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, text := range m.texts {
		if strings.Contains(text, marker) {
			n++
		}
	}
	return n
}

// connect adds the mock as a provider to the client's profile at its address, the way someone adds a model server they run, has the
// server list the mock's models, keeps tour-large as the provider's default model and as the model new sessions start on, and returns
// the provider's name. It fails the test when a step does not do what it says.
func (m *tour) connect(t *testing.T, ctx context.Context, c *Client) string {
	t.Helper()
	devOff(t, ctx, c)
	added, err := providerv1connect.NewProviderServiceClient(c.Conn()).Add(ctx, &providerv1.AddRequest{Spec: customconfig.Name,
		BaseUrl: m.base()})
	if err != nil {
		t.Fatalf("adding the model server at %s with ProviderService.Add failed: %v", m.base(), err)
	}
	made := added.GetProvider()
	name := made.GetName()
	if name == "" || made.GetSpec() != customconfig.Name || !made.GetUsable() {
		t.Fatalf("ProviderService.Add made %v, want a usable %s provider", made, customconfig.Name)
	}
	m.choose(t, ctx, c, name)
	return name
}

// devOff keeps the server of c from asking models.dev on the network for model limits and prices, which no test reaches.
func devOff(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	if _, err := configv1connect.NewConfigServiceClient(c.Conn()).Set(ctx, &configv1.SetRequest{Key: modelsconfig.DevEnabled,
		Value: "false"}); err != nil {
		t.Fatalf("ConfigService.Set(%s) failed: %v", modelsconfig.DevEnabled, err)
	}
}

// choose has the server list the models of name, a provider at the mock's address, and keeps tour-large as the provider's default model
// and as the model new sessions start on. It fails the test when a step does not do what it says.
func (m *tour) choose(t *testing.T, ctx context.Context, c *Client, name string) {
	t.Helper()
	providers := providerv1connect.NewProviderServiceClient(c.Conn())
	listed, err := providers.Models(ctx, &providerv1.ModelsRequest{Provider: name, Refresh: true})
	if err != nil {
		t.Fatalf("ProviderService.Models failed: %v", err)
	}
	for _, model := range tourModels {
		if !slices.Contains(listed.GetModels(), model) {
			t.Fatalf("ProviderService.Models lists %v (%s), want %v from the model server", listed.GetModels(), listed.GetUnlisted(),
				tourModels)
		}
	}
	if listed.GetFallback() {
		t.Errorf("ProviderService.Models lists stand-in models, want the model server's own list")
	}
	chosen, err := providers.SetDefaultModel(ctx, &providerv1.SetDefaultModelRequest{Provider: name, Model: tourModels[0]})
	if err != nil {
		t.Fatalf("ProviderService.SetDefaultModel failed: %v", err)
	}
	if got := chosen.GetProvider().GetDefaultModel(); got != tourModels[0] {
		t.Fatalf("the provider's default model is %q after SetDefaultModel, want %s", got, tourModels[0])
	}
	guard, err := providers.Guard(ctx, &providerv1.GuardRequest{Provider: name, Model: tourModels[0], Setting: agentconfig.Model})
	switch {
	case err != nil:
		t.Fatalf("ProviderService.Guard failed: %v", err)
	case guard.GetNever():
		t.Fatalf("the model guards refuse %s for good: %s", tourModels[0], guard.GetText())
	case len(guard.GetWarnings()) > 0:
		// A pick saved in a setting is used without anyone there to answer, so a warned model is allowed for good first.
		if _, err := providers.Allow(ctx, &providerv1.AllowRequest{Provider: name, Model: tourModels[0]}); err != nil {
			t.Fatalf("ProviderService.Allow failed: %v", err)
		}
	}
	if _, err := providers.SetPrimary(ctx, &providerv1.SetPrimaryRequest{Provider: name, Model: tourModels[0],
		Token: guard.GetToken()}); err != nil {
		t.Fatalf("ProviderService.SetPrimary failed: %v", err)
	}
	now, err := providers.List(ctx, &providerv1.ListRequest{})
	if err != nil {
		t.Fatalf("ProviderService.List failed: %v", err)
	}
	if now.GetPrimaryProvider() != name || now.GetPrimaryModel() != tourModels[0] {
		t.Fatalf("new sessions start on %s through %q, want %s through %s", now.GetPrimaryModel(), now.GetPrimaryProvider(), tourModels[0],
			name)
	}
}

// journey is a program's run through the package in one test: the mock provider, an embedded server that serves only this program, and
// a client for that server with the mock connected and tour-large chosen for new sessions.
type journey struct {
	// ctx bounds the test's steps
	ctx  context.Context
	tour *tour
	srv  *Server
	c    *Client
	// provider is the name of the mock's provider in the profile
	provider string
	// stopped gets the server's EventStopped once it stopped
	stopped chan Event
}

// begin starts a journey for the test in its own settings folder, with a client made with opts.
func begin(t *testing.T, opts ClientOptions) *journey {
	t.Helper()
	dir := isolated(t)
	j := &journey{ctx: timed(t), tour: newTour(t), stopped: make(chan Event, 1)}
	j.srv = serving(t, ServerOptions{Dir: dir, Private: true, Events: func(event Event) {
		if event.Kind != EventStopped {
			return
		}
		select {
		case j.stopped <- event:
		default:
		}
	}})
	c, err := j.srv.Client(j.ctx, opts)
	if err != nil {
		t.Fatalf("Server.Client failed: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	j.c = c
	connected := step(t, "the mock provider added and chosen")
	j.provider = j.tour.connect(t, j.ctx, c)
	connected()
	return j
}

// opened creates a session through c, in a new folder for it, with request as its request id, and returns its ID and its folder.
func opened(t *testing.T, ctx context.Context, c *Client, request string) (string, string) {
	t.Helper()
	defer step(t, "SessionService.Create with the request id "+cmp.Or(request, "none"))()
	folder := t.TempDir()
	made, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Create(ctx, &sessionsv1.CreateRequest{Directory: folder,
		RequestId: request})
	if err != nil {
		t.Fatalf("SessionService.Create failed: %v", err)
	}
	return made.GetSession().GetId(), folder
}

// say sends text to the session through c.
func say(t *testing.T, ctx context.Context, c *Client, session, text string) {
	t.Helper()
	agent := agentv1connect.NewAgentServiceClient(c.Conn())
	if _, err := agent.Send(ctx, &agentv1.SendRequest{SessionId: session, Text: text}); err != nil {
		t.Fatalf("AgentService.Send(%q) failed: %v", text, err)
	}
}

// watching is one session's watch stream, which the test reads in order.
type watching struct {
	stream agentv1connect.AgentServiceWatchClientStream
}

// watch opens the session's watch stream through c and returns once its first event arrived. From then on the server sends the stream
// every event in the session, and the stream closes when the test ends.
func watch(t *testing.T, ctx context.Context, c *Client, session string) *watching {
	t.Helper()
	stream, err := agentv1connect.NewAgentServiceClient(c.Conn()).Watch(ctx, &agentv1.WatchRequest{SessionId: session})
	if err != nil {
		t.Fatalf("AgentService.Watch failed: %v", err)
	}
	w := &watching{stream: stream}
	t.Cleanup(w.close)
	w.next(t, "the session's first event")
	return w
}

// close ends the stream.
func (w *watching) close() {
	w.stream.Close()
}

// next returns the session's next event, and fails the test, saying what it waited for, when the stream ends first.
func (w *watching) next(t *testing.T, what string) *agentv1.WatchResponse {
	t.Helper()
	event, err := w.stream.Receive()
	if err != nil {
		t.Fatalf("the session's watch ended while it waited for %s: %v", what, err)
	}
	return event
}

// turn reads the session's events until its run started working and ended, and returns them in order. on, when not nil, sees each
// event when it arrives. what says what the turn is for, in the failure message when a turn never ends.
func (w *watching) turn(t *testing.T, what string, on func(*agentv1.WatchResponse)) []*agentv1.WatchResponse {
	t.Helper()
	defer step(t, "turn of "+what)()
	var events []*agentv1.WatchResponse
	working := false
	for {
		event := w.next(t, "the end of "+what)
		events = append(events, event)
		if on != nil {
			on(event)
		}
		if busy, ok := event.GetEvent().(*agentv1.WatchResponse_Busy); ok {
			switch {
			case busy.Busy:
				working = true
			case working:
				return events
			}
		}
	}
}

// messagesOf returns the messages the events carry, in order.
func messagesOf(events []*agentv1.WatchResponse) []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	for _, event := range events {
		if message := event.GetMessage(); message != nil {
			messages = append(messages, message)
		}
	}
	return messages
}

// streamedOf returns the reply text and the reasoning that the events' deltas carried since the reply last restarted.
func streamedOf(events []*agentv1.WatchResponse) (text, reasoning string) {
	var written, thought strings.Builder
	for _, event := range events {
		delta := event.GetDelta()
		switch {
		case delta == nil:
		case delta.GetRestart():
			written.Reset()
			thought.Reset()
		default:
			written.WriteString(delta.GetText())
			thought.WriteString(delta.GetReasoning())
		}
	}
	return written.String(), thought.String()
}

// replied returns the reply that ended a turn, the model's last message without tool calls, and fails the test with the failures and
// notices the turn sent when there is none or it failed.
func replied(t *testing.T, events []*agentv1.WatchResponse) *sessionsv1.Message {
	t.Helper()
	var reply *sessionsv1.Message
	for _, message := range messagesOf(events) {
		if message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(message.GetToolCalls()) == 0 {
			reply = message
		}
	}
	if reply != nil && !reply.GetFailed() {
		return reply
	}
	var told []string
	for _, event := range events {
		if failure := event.GetFailure(); failure != nil {
			told = append(told, fmt.Sprintf("failure %s %s: %s", failure.GetLayer(), failure.GetCode(), failure.GetMessage()))
		}
		if notice := event.GetNotice(); notice != "" {
			told = append(told, "notice: "+notice)
		}
	}
	if reply != nil {
		told = append(told, "failed reply: "+reply.GetText())
	}
	t.Fatalf("the turn ended without a reply from the model, and sent %q", told)
	return nil
}
