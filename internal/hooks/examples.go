package hooks

// What one point is declared with beyond how its callbacks run: an event of its own type as a hook receives it, and what a hook's answer
// may do there, each a line a user reads with the JSON a command prints for it. None for a point that only tells
type declaration struct {
	example Event
	answers []string
}

// A number or a time as an event holds it where it may hold none
func sampleInt(n int) *int { return &n }

func sampleFloat(f float64) *float64 { return &f }

// Session, turn and call the examples are of
const (
	exampleSession = "20260601_101500_a1b2c3"
	exampleTurn    = "turn-7"
	exampleCall    = "call_01"
	exampleRequest = "req-7-2"
	exampleTask    = "task-3"
	exampleAt      = 1780308900.0
)

// Answers some points share: replacing the text the point was given
var replaces = []string{`{"replace": "the new text"} puts the text in place of what the point was given.`}

// Every point with the event of its own type a hook receives and what its answer may do
var declared = map[string]declaration{
	PreToolCall: {example: ToolCall{Call: exampleToolCall(), Trace: []any{}}, answers: []string{
		`{"action": "block", "message": "why"} refuses the call, as an exit code of 2 does.`,
		`{"action": "modify", "args": {"command": "ls -la"}} merges those arguments into the call.`,
		`{"action": "approve", "message": "what to ask"} asks you before the call runs.`}},
	PostToolCall: {example: ToolDone{Outcome: exampleOutcome(), Trace: []any{}}},
	TransformTerminalOutput: {example: TerminalOutput{Command: "ls", Output: "notes.md\nreport.txt\n", ReturnCode: sampleInt(0), Task: exampleTask,
		Backend: "local", ID: exampleCall}, answers: replaces},
	TransformToolResult: {example: ToolResult{Outcome: exampleOutcome()}, answers: replaces},
	TransformLLMOutput: {example: Reply{Text: "The report is in notes/report.txt.", Session: exampleSession, Model: "model-a", Platform: "cli",
		Turn: exampleTurn}, answers: replaces},
	PreLLMCall: {example: Prompt{Session: exampleSession, Task: exampleTask, Turn: exampleTurn, Message: "What is the weather?",
		History: []map[string]any{{"role": "user", "content": "What is the weather?"}}, First: true, Model: "model-a", Platform: "cli"},
		answers: []string{`{"action": "block", "message": "why"} refuses the message, and the reply does not start.`,
			`{"context": "more to go on"} gives the agent the text with the message.`}},
	PostLLMCall: {example: Answered{Session: exampleSession, Task: exampleTask, Turn: exampleTurn, Message: "What is the weather?",
		Response: "It is sunny and 21 °C.", History: []map[string]any{}, Model: "model-a", Provider: "anthropic", Platform: "cli",
		Review: &ReviewSignals{SkillIterations: 4, MemoryTurns: 2, Background: true, SkillEvery: 10, MemoryEvery: 10}}},
	StreamStart:    {example: Started{Stream: exampleStream()}},
	StreamDelta:    {example: Delta{Stream: exampleStream(), Text: "It is sunny", Kind: "text"}},
	StreamEnd:      {example: Ended{Stream: exampleStream(), Text: "It is sunny and 21 °C.", Finished: true}},
	InterimMessage: {example: Interim{Stream: exampleStream(), Text: "Let me look at the forecast first.", Streamed: true}},
	PreVerify: {example: Verify{Session: exampleSession, Platform: "cli", Model: "model-a", Coding: true, Final: "All done. The change is applied.",
		Changed: []string{"src/app.tsx"}}, answers: []string{
		`{"action": "continue", "message": "what to check"} sends the agent back to check its work with the message.`}},
	PreAPIRequest: {example: APIRequest{Request: exampleRequestOf(), Message: "What is the weather?", History: []map[string]any{},
		Messages: []map[string]any{}, MessageCount: 4, ToolCount: 12, Tokens: 2048, Chars: 8192, MaxTokens: sampleInt(4096), Trace: []any{},
		Parameters: map[string]any{"max_tokens": 4096}}},
	PostAPIRequest: {example: APIResponse{Request: exampleRequestOf(), Duration: 1.234, Finished: exampleAt + 1.234, FirstAt: sampleFloat(exampleAt + 0.512),
		Finish: Optional("stop"), Messages: 4, Answering: "model-a", Usage: &Usage{Input: 2048, Output: 512, Requests: 1, Prompt: 2048,
			Total: 2560}, Window: sampleInt(200000), Chars: 1200}},
	APIRequestError: {example: APIError{Request: exampleRequestOf(), Duration: 0.8, Finished: exampleAt + 0.8, Status: sampleInt(429), Retries: 1,
		MaxRetries: 3, Retryable: true, Reason: Optional("rate_limit"), Error: Failure{Type: "rate_limit_error", Message: "Too many requests"}}},
	PreAuxiliaryCall: {example: AuxRequest{Auxiliary: exampleAuxiliary(), Sent: []map[string]any{}, Tokens: 256, Chars: 1024, MaxTokens: sampleInt(64)}},
	PostAuxiliaryCall: {example: AuxResponse{Auxiliary: exampleAuxiliary(), Finished: exampleAt + 0.42, Duration: 0.42, Finish: Optional("stop"),
		Answering: Optional("model-b"), Usage: &Usage{Input: 256, Output: 12, Requests: 1, Prompt: 256, Total: 268}, Chars: 40}},
	TransformAPIErrorClassification: {example: Classify{Provider: "anthropic", Model: "model-a", Status: sampleInt(529),
		Type: "overloaded_error", Message: "Overloaded", Error: "529 Overloaded", Tokens: 2048, Window: 200000, Count: 4}, answers: []string{
		"A plugin answers with how the failed request is to be treated: why it failed, and whether to retry, compress, rotate or fall back."}},
	SessionStart: {example: SessionStarted{Session: exampleSession, Model: "model-a", Platform: "cli"}},
	SessionEnd: {example: TurnEnded{Session: exampleSession, Task: exampleTask, Turn: exampleTurn, Completed: true, Reason: "text_response(stop)",
		Model: "model-a", Platform: "cli"}},
	SessionFinalize: {example: Finalized{Session: exampleSession, Platform: "cli", Reason: "shutdown"}, answers: []string{
		`{"message": "what to tell"} is told to you as the session closes.`}},
	SessionReset: {example: Reset{Session: Optional(exampleSession), Reason: "new_session", Platform: "cli", Old: Optional("20260601_093000_d4e5f6"),
		New: Optional(exampleSession)}},
	SessionMove: {example: SessionMoved{Session: exampleSession, From: "/home/user/code/site", To: "/home/user/code/site/web", Branch: "main",
		Root: "/home/user/code/site", Project: "p-1", Title: "Site"}},
	SessionDelete:  {example: Deleted{Session: exampleSession, Reason: "delete", Profile: Optional("default")}},
	SkillLifecycle: {example: Skill{Action: "loaded", Name: "pdf", Provenance: "bundled", Task: exampleTask, Session: exampleSession, Uses: 3}},
	SubagentStart: {example: SubagentStarted{Parent: Optional(exampleSession), ParentTurn: exampleTurn, ChildSession: Optional("20260601_101700_c7d8e9"),
		ChildAgent: "sa-1", Role: "researcher", Goal: "Find the release notes of 2.4"}},
	SubagentProgress: {example: SubagentProgressed{Parent: Optional(exampleSession), ChildSession: Optional("20260601_101700_c7d8e9"), ChildAgent: "sa-1",
		Tool: "Read file", Subject: "notes/report.txt", Calls: 3}},
	SubagentStop: {example: SubagentStopped{Parent: Optional(exampleSession), ParentTurn: exampleTurn, ChildSession: Optional("20260601_101700_c7d8e9"),
		ChildAgent: "sa-1", Role: Optional("researcher"), Goal: "Find the release notes of 2.4", Summary: Optional("The notes are in docs/2.4.md."),
		Status: "completed", Steps: []Step{{Tool: "read_file", Input: map[string]any{"argument_keys": []any{"path"}}, In: 64, Out: sampleInt(2048),
			Status: "ok"}}, Duration: 1234}},
	PreGatewayDispatch: {example: Arriving{Platform: "telegram", Profile: "default", Text: "What is on my calendar today?", Message: "4211",
		Kind: "text", Media: []string{}, Mentioned: true, Source: exampleChat()}, answers: []string{
		`{"action": "skip", "reason": "why"} drops the message: nothing answers it.`,
		`{"action": "rewrite", "text": "new words"} replaces the message text.`,
		`{"action": "allow"} passes it unchanged, and later hooks are skipped.`}},
	PostGatewayAdmission: {example: Admitted{SessionKey: "agent:main:telegram:dm:6308981865", Session: exampleSession, Platform: "telegram",
		Message: "4211", Text: "What is on my calendar today?", Source: exampleChat()}, answers: []string{
		`{"action": "handled", "reply": "what to say"} takes the message over: no reply starts, and the chat gets the reply when there is one.`}},
	AgentLoopStopped: {example: LoopStopped{SessionKey: "agent:main:telegram:dm:6308981865", Session: exampleSession, Platform: "telegram",
		Turn: exampleTurn, Task: exampleTask, Reason: StopReason(StopAsked), Invalidation: StopAsked}},
	PreApprovalRequest:   {example: exampleApproval()},
	PostApprovalResponse: {example: Approved{Approval: exampleApproval(), Choice: "once"}},
	HumanInputRequest:    {example: exampleHumanInput()},
	HumanInputResolved:   {example: HumanAnswered{HumanInput: exampleHumanInput(), Outcome: "once"}},
	RoomMemberActivity: {example: RoomActivity{Room: "room-1", Thread: "thread-1", Member: "member-2", Turn: exampleTurn, Task: exampleTask, Generation: 1,
		Kind: "tool.started", Seq: 3, Text: `{"path": "notes/report.txt"}`, Tool: "read_file"}},
	PreTranscription: {example: Transcription{File: "/home/user/.icebath/cache/audio/voice-01.ogg", Provider: "openai", Model: Optional("model-c"),
		Source: Optional("gateway")}, answers: []string{
		`{"model": "model-c", "language": "de", "prompt": "names to expect"} sets the transcription model, language and prompt.`}},
	KanbanTaskClaimed:   {example: BoardTaskClaimed{Board: exampleBoard(), Assignee: "researcher", Run: 12}},
	KanbanTaskCompleted: {example: BoardTaskCompleted{Board: exampleBoard(), Assignee: "researcher", Run: 12, Summary: "Wrote the notes to docs/2.4.md."}},
	KanbanTaskBlocked:   {example: BoardTaskBlocked{Board: exampleBoard(), Assignee: "researcher", Run: 12, Reason: "The release branch is not pushed yet."}},
	KanbanTaskUpdated:   {example: BoardTaskUpdated{Board: exampleBoard(), Assignee: "writer", Run: 12, Changed: []string{"assignee"}}},
	KanbanWorkerSpawned: {example: BoardWorkerSpawned{Board: exampleBoard(), Assignee: "researcher", Run: 12, Session: exampleSession,
		Workspace: "/home/user/.icebath/kanban/boards/default/workspaces/t-17"}},
	KanbanWorkerExited: {example: BoardWorkerExited{Board: exampleBoard(), Assignee: "researcher", Run: 12, Session: exampleSession, Kind: "crashed",
		Outcome: "requeued", Retry: "retrying"}},
	KanbanWorkerStaleClaim: {example: BoardWorkerStale{Board: exampleBoard(), Assignee: "researcher", Run: 12, Session: exampleSession, Stale: true,
		Retry: "retrying"}},
	KanbanDispatchTick: {example: BoardDispatched{Board: "default", Profile: "default", Outcome: "ok", Result: map[string]any{"started": 1}}},
	GatewayPlatformEvent: {example: PlatformEvent{Platform: "telegram", Kind: "reaction", Payload: map[string]any{"chat_id": "6308981865",
		"thread_id": "", "message_id": "4212", "user_id": "6308981865", "emojis": []any{"👍"}, "removed": false}}},
	GatewayStartup: {example: GatewayStarted{Platforms: []string{"telegram", "slack"}, Profile: "default"}},
	PreCommand: {example: Command{Surface: "cli", Name: "status", Alias: "status", Args: "", SessionKey: Optional(exampleSession),
		Platform: Optional("cli")}, answers: []string{
		`{"action": "block", "message": "why"} refuses the command, as {"decision": "deny"} does.`,
		`{"decision": "handled", "message": "what was done"} says the hook did it in the command's place.`,
		`{"decision": "rewrite", "command_name": "other", "raw_args": "words"} runs that command in its place.`}},
	PostCompaction: {example: Compacted{Session: exampleSession, Kind: "summarize", Reason: "turn_start_threshold", Before: sampleInt(180000),
		After: sampleInt(42000), Removed: sampleInt(120), Count: sampleInt(1)}},
	CompactionMarked: {example: CompactionMark{Session: exampleSession, Turn: exampleSession, Name: MarkCompaction,
		Record: CompactionRecord(map[string]any{"kind": "summarize", "scope": "history", "official": true, "method": "llm_summary",
			"trigger": "turn_start_threshold", "outcome": "committed", "failure_class": "none", "attempt_id": "5f0c2a9e4b1d4c7e8a6b3d2f1e0c9b8a",
			"session_id": exampleSession, "tokens_before": 180000, "tokens_after": 42000, "tokens_reclaimed": 138000,
			"token_count_method": "estimate_rough", "messages_before": 240, "messages_after": 120, "context_limit": 200000,
			"threshold_tokens": 160000, "duration_ms": 8400, "summarizer_model": "model-b", "compression_count": 1,
			"split_status": "in_place_committed", "in_place": true, "session_rotated": false})}},
	AccountExhausted: {example: Benched{Provider: "anthropic", Account: Account{ID: "work", Name: "work"}, Resets: new(int64(1780312500)),
		Reason: "rate_limit_exceeded", Ready: []Account{{ID: "home", Name: "home"}}}},
	CronIncident: {example: JobIncident{Profile: "default", Job: "job-3", Name: "Morning digest", ID: "inc-1", State: "detected", Kind: "timeout",
		Error: "The run did not end within 10 minutes.", Failures: 3, First: exampleAt - 7200, Last: exampleAt}},
}

func exampleToolCall() Call {
	return Call{Tool: "terminal", Args: map[string]any{"command": "echo hello"}, Task: exampleTask, Session: exampleSession, ID: exampleCall,
		Turn: exampleTurn, Request: exampleRequest}
}

func exampleOutcome() Outcome {
	return Outcome{Call: exampleToolCall(), Result: `{"output": "hello"}`, Duration: 42, Status: "ok"}
}

func exampleStream() Stream {
	return Stream{Turn: exampleTurn, Iteration: 1, Session: exampleSession, Model: "model-a", Provider: "anthropic", Surface: "cli"}
}

func exampleRequestOf() Request {
	return Request{Task: exampleTask, Turn: exampleTurn, ID: exampleRequest, Session: exampleSession, Platform: "cli", Model: "model-a",
		Provider: "anthropic", BaseURL: "https://api.anthropic.com", Mode: "anthropic_messages", Count: 2, Started: exampleAt}
}

func exampleAuxiliary() Auxiliary {
	return Auxiliary{Session: exampleSession, Task: exampleTask, Turn: exampleTurn, Platform: "cli", Job: "title_generation", ID: "aux-0123abcd",
		Count: 1, Model: "model-b", Provider: "anthropic", BaseURL: "https://api.anthropic.com", Mode: "anthropic_messages", Started: exampleAt,
		Messages: 2}
}

func exampleApproval() Approval {
	return Approval{Command: "rm -rf build", Description: "Deletes files recursively", Key: "rm_recursive", Keys: []string{"rm_recursive"},
		SessionKey: exampleSession, Surface: "chat", Session: exampleSession, Turn: exampleTurn, Call: exampleCall}
}

func exampleHumanInput() HumanInput {
	return HumanInput{Kind: "approval", ID: "ask-1", Session: exampleSession, SessionKey: exampleSession, Platform: "cli",
		Prompt: "Run rm -rf build?", Turn: exampleTurn, Call: exampleCall}
}

func exampleChat() ChatSource {
	return ChatSource{Platform: "telegram", Chat: "6308981865", ChatName: "Ada", ChatType: "dm", User: "6308981865", UserName: "Ada",
		Profile: "default"}
}

func exampleBoard() Board {
	return Board{Board: "default", Task: "t-17", Profile: "default"}
}

// The event a hook of the point receives, as an example of its own type, false for a name that is no point
func Exemplar(point string) (Event, bool) {
	d, ok := declared[point]
	return d.example, ok && d.example != nil
}

// The payload a hook of the point receives, as plain JSON data made from the example of its event, every field the event has with a value
// of the kind it holds. false for a name that is no point
func Example(point string) (map[string]any, bool) {
	event, ok := Exemplar(point)
	if !ok {
		return nil, false
	}
	payload := Payload(event)
	return payload, payload != nil
}

// What a hook's answer may do at the point, each a line a user reads with the JSON a command prints for it. None for a point that only
// tells of what happened
func Answers(point string) []string {
	return declared[point].answers
}
