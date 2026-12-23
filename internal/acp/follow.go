package acp

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Key prefixes for pending editor approval and question prompts.
const (
	approvalKey = "approval:"
	questionKey = "question:"
)

// watch forwards session events to the editor until the window closes, then cancels pending prompts.
func (e *editor) watch(f *following) {
	for event := range f.window.Events() {
		e.tell(f, event)
	}
	close(f.gone)
	f.mu.Lock()
	asked := f.asking
	f.asking = map[string]context.CancelFunc{}
	f.mu.Unlock()
	for _, cancel := range asked {
		cancel()
	}
}

// grows streams a reply text or reasoning chunk under a shared message ID.
func (e *editor) grows(f *following, text string, thought bool) {
	f.mu.Lock()
	if f.writing == "" {
		f.writing = strs.Random(16)
	}
	chunk := &acp.MessageChunk{Content: acp.TextBlock(text), MessageID: f.writing}
	if thought {
		f.thought = true
	} else {
		f.streamed = true
	}
	f.mu.Unlock()
	if thought {
		e.update(f, acp.SessionUpdate{AgentThought: chunk})
		return
	}
	e.update(f, acp.SessionUpdate{AgentMessage: chunk})
}

// say emits an out-of-band informational message to the editor.
func (e *editor) say(f *following, text string) {
	e.update(f, acp.SessionUpdate{AgentMessage: &acp.MessageChunk{Content: acp.TextBlock(text + "\n\n"), MessageID: strs.Random(16)}})
}

// tell translates a session Event into ACP notifications or prompt completions.
func (e *editor) tell(f *following, event Event) {
	if event.Restart {
		// Discard previous partial reply state so subsequent output starts a new message.
		f.mu.Lock()
		f.writing, f.streamed, f.thought = "", false, false
		f.mu.Unlock()
	}
	if event.Delta != "" {
		e.grows(f, event.Delta, false)
	}
	if event.Reasoning != "" {
		e.grows(f, event.Reasoning, true)
	}
	if event.Message != nil {
		e.message(f, event.Message)
	}
	if progress := event.Progress; progress != nil && progress.Call != "" && strings.TrimSpace(progress.Message) != "" {
		block := acp.TextBlock(progress.Message)
		e.update(f, acp.SessionUpdate{ToolCallUpdate: &acp.ToolCallUpdate{ToolCallID: progress.Call, Status: acp.ToolInProgress,
			Content: []acp.ToolCallContent{{Content: &block}}}})
	}
	if event.Prompted {
		e.approve(f, event.Approvals)
	}
	if event.Asked {
		e.question(f, event.Questions)
	}
	if event.Continued != "" {
		f.mu.Lock()
		f.current = event.Continued
		f.mu.Unlock()
	}
	if event.Renewed != "" {
		// The session was ended for a new one, which the editor goes on with under the same editor session.
		f.mu.Lock()
		f.current, f.writing, f.streamed, f.thought = event.Renewed, "", false, false
		size := f.size
		f.mu.Unlock()
		e.abandon(f)
		// Nothing is in the new session's context yet.
		if size > 0 {
			e.update(f, acp.SessionUpdate{Usage: &acp.UsageUpdate{Size: size}})
		}
		e.refresh(e.ctx, f)
	}
	if notice := strings.TrimSpace(event.Notice); notice != "" {
		e.say(f, notice)
	}
	if event.Stopped || event.Failure != "" {
		e.abandon(f)
		// Failures on editor-initiated prompts are returned directly on the prompt response.
		if why := strings.TrimSpace(event.Failure); why != "" && !event.Sent {
			e.say(f, strs.Full(why))
		}
	}
	if event.Title != "" {
		title := event.Title
		e.update(f, acp.SessionUpdate{Info: &acp.SessionInfoUpdate{Title: &title, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}})
	}
	if state := event.State; state != nil {
		if state.Window > 0 {
			f.mu.Lock()
			f.size = int(state.Window)
			f.mu.Unlock()
			told := &acp.UsageUpdate{Size: int(state.Window), Used: int(state.Used)}
			if state.Cost > 0 {
				told.Cost = &acp.Cost{Amount: state.Cost, Currency: "USD"}
			}
			e.update(f, acp.SessionUpdate{Usage: told})
		}
		// Refresh options in case a command or state change updated the active model or mode.
		e.refresh(e.ctx, f)
	}
	if end := event.Ended; end != nil {
		e.refresh(e.ctx, f)
		f.mu.Lock()
		ended := f.prompts[end.ID]
		f.mu.Unlock()
		if ended != nil {
			select {
			case ended <- *end:
			default:
			}
		}
	}
}

// message forwards a completed transcript message or tool result to the editor.
func (e *editor) message(f *following, message *sessionsv1.Message) {
	if message.GetRemoved() || message.GetModelOnly() {
		return
	}
	chunk := func(text, id string) *acp.MessageChunk {
		return &acp.MessageChunk{Content: acp.TextBlock(text), MessageID: id}
	}
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		// Skip messages originated by this editor (tracked by platform IDs) and hidden internal messages.
		f.mu.Lock()
		own := message.GetPlatformId() != "" && !slices.ContainsFunc(strings.Split(message.GetPlatformId(), "\n"), func(id string) bool {
			return !slices.Contains(f.sent, id)
		})
		f.mu.Unlock()
		if own || message.GetDisplay() == hidden || strings.TrimSpace(message.GetText()) == "" {
			return
		}
		e.update(f, acp.SessionUpdate{UserMessage: chunk(message.GetText(), cmp.Or(message.GetUid(), strs.Random(16)))})
	case sessionsv1.Role_ROLE_ASSISTANT:
		f.mu.Lock()
		streamed, thought, id, cwd := f.streamed, f.thought, cmp.Or(f.writing, strs.Random(16)), f.cwd
		f.streamed, f.thought, f.writing = false, false, ""
		for _, call := range message.GetToolCalls() {
			f.calls[call.GetId()] = true
		}
		f.mu.Unlock()
		if reasoned := strings.TrimSpace(message.GetReasoning()); reasoned != "" && !thought {
			e.update(f, acp.SessionUpdate{AgentThought: chunk(reasoned, id)})
		}
		if text := message.GetText(); strings.TrimSpace(text) != "" && !streamed && message.GetDisplay() != withheld {
			e.update(f, acp.SessionUpdate{AgentMessage: chunk(text, id)})
		}
		for _, call := range message.GetToolCalls() {
			e.update(f, acp.SessionUpdate{ToolCall: e.host.started(e.cfg, call, cwd, e.limit())})
		}
	case sessionsv1.Role_ROLE_TOOL:
		f.mu.Lock()
		delete(f.calls, message.GetToolCallId())
		cwd := f.cwd
		f.mu.Unlock()
		e.update(f, acp.SessionUpdate{ToolCallUpdate: e.host.ended(message, cwd, e.limit())})
		if told := e.host.planned(message); told != nil {
			e.update(f, acp.SessionUpdate{Plan: told})
		}
	}
}

// abandon marks any still-open tool calls as failed when a turn is stopped or errors out.
func (e *editor) abandon(f *following) {
	f.mu.Lock()
	open := slices.Sorted(maps.Keys(f.calls))
	f.calls = map[string]bool{}
	f.mu.Unlock()
	for _, id := range open {
		e.update(f, acp.SessionUpdate{ToolCallUpdate: &acp.ToolCallUpdate{ToolCallID: id, Status: acp.ToolFailed}})
	}
}

// answerKind maps an approval choice value to an ACP permission option kind.
func answerKind(value string) string {
	switch value {
	case approvals.Session, approvals.Always:
		return acp.AllowAlways
	case approvals.Deny:
		return acp.RejectOnce
	}
	return acp.AllowOnce
}

// approve reconciles pending approval prompts with the editor, launching new requests and cancelling resolved prompts.
func (e *editor) approve(f *following, waiting []Approval) {
	f.mu.Lock()
	still := map[string]bool{}
	var fresh []Approval
	for _, approval := range waiting {
		still[approvalKey+approval.ID] = true
		if _, asked := f.asking[approvalKey+approval.ID]; !asked {
			fresh = append(fresh, approval)
		}
	}
	var gone []context.CancelFunc
	for key, cancel := range f.asking {
		if strings.HasPrefix(key, approvalKey) && !still[key] {
			gone = append(gone, cancel)
			delete(f.asking, key)
		}
	}
	asking := make([]context.Context, len(fresh))
	for i, approval := range fresh {
		ctx, cancel := context.WithCancel(e.ctx)
		f.asking[approvalKey+approval.ID], asking[i] = cancel, ctx
	}
	f.mu.Unlock()
	for _, cancel := range gone {
		cancel()
	}
	for i, approval := range fresh {
		go e.permit(asking[i], f, approval)
	}
}

// permit prompts the editor for one approval decision. A card the editor dismissed, or an editor that went away, is no answer: the
// prompt stays open for whoever can still answer it, and it is shown again the next time the session lists it.
func (e *editor) permit(ctx context.Context, f *following, approval Approval) {
	card := e.host.asked(approval)
	request := acp.RequestPermissionRequest{SessionID: f.id, ToolCall: card}
	for _, choice := range approval.Choices {
		request.Options = append(request.Options, acp.PermissionOption{OptionID: choice.Value, Name: strs.Filled(choice.Title, choice.Value),
			Kind: answerKind(choice.Value)})
	}
	var answer acp.RequestPermissionResponse
	err := e.conn.Call(ctx, acp.MethodSessionRequestPermission, request, &answer)
	f.mu.Lock()
	_, waits := f.asking[approvalKey+approval.ID]
	delete(f.asking, approvalKey+approval.ID)
	f.mu.Unlock()
	choice, answered := approvals.Deny, false
	if err == nil && !answer.Outcome.Cancelled && slices.ContainsFunc(approval.Choices, func(c Choice) bool { return c.Value == answer.Outcome.OptionID }) {
		choice, answered = answer.Outcome.OptionID, true
	}
	// Marks the approval card as completed when approved, or failed otherwise.
	closed := &acp.ToolCallUpdate{ToolCallID: card.ToolCallID, Status: acp.ToolFailed}
	if waits && answered && choice != approvals.Deny {
		closed.Status = acp.ToolCompleted
	}
	e.update(f, acp.SessionUpdate{ToolCallUpdate: closed})
	if !waits || !answered {
		// Already answered elsewhere, withdrawn, or not answered at all.
		return
	}
	if err := f.window.Approve(approval.ID, choice); err != nil {
		e.say(f, strs.Full(err.Error()))
	}
}

// question reconciles pending question sets with the editor, cancelling resolved questions and prompting new ones.
func (e *editor) question(f *following, asked *Questions) {
	e.mu.Lock()
	forms := e.client.Elicitation != nil && e.client.Elicitation.Form != nil
	e.mu.Unlock()
	f.mu.Lock()
	still := map[string]bool{}
	var fresh []Question
	asking := map[string]context.Context{}
	if asked != nil {
		for _, question := range asked.Questions {
			key := questionKey + asked.ID + ":" + question.ID
			still[key] = true
			if _, waits := f.asking[key]; waits {
				continue
			}
			ctx, cancel := context.WithCancel(e.ctx)
			f.asking[key], asking[question.ID] = cancel, ctx
			fresh = append(fresh, question)
		}
	}
	var gone []context.CancelFunc
	for key, cancel := range f.asking {
		if strings.HasPrefix(key, questionKey) && !still[key] {
			gone = append(gone, cancel)
			delete(f.asking, key)
		}
	}
	f.mu.Unlock()
	for _, cancel := range gone {
		cancel()
	}
	for _, question := range fresh {
		// Prefix questions from extensions or other non-agent sources with their sender name.
		if asked.From != "" {
			question.Text = strs.Capital(asked.From) + " asks: " + question.Text
		}
		go func() {
			key := questionKey + asked.ID + ":" + question.ID
			values, answered := e.ask(asking[question.ID], f, question, forms)
			f.mu.Lock()
			_, waits := f.asking[key]
			delete(f.asking, key)
			f.mu.Unlock()
			// A question the editor gave no answer to stays open for whoever can still answer it, and it is asked again the next
			// time the session lists it.
			if !waits || !answered {
				return
			}
			if err := f.window.Answer(asked.ID, question.ID, values); err != nil {
				e.say(f, strs.Full(err.Error()))
			}
		}()
	}
}

// skipOption is the card choice that skips a question.
const skipOption = "skip"

// ask asks the editor one question. It returns the answer, nil for a skipped question, and false when the editor gave no answer: the
// request failed or came back with something that is no choice of the question. A form the person declined or cancelled, and a
// card the person dismissed, skip the question.
func (e *editor) ask(ctx context.Context, f *following, question Question, forms bool) ([]string, bool) {
	if forms {
		schema := map[string]any{"type": "string"}
		if len(question.Choices) > 0 {
			schema["enum"] = question.Choices
			if question.Multi {
				schema = map[string]any{"type": "array", "items": schema}
			}
		}
		var answer acp.ElicitationResponse
		err := e.conn.Call(ctx, acp.MethodElicitationCreate, acp.ElicitationRequest{SessionID: f.id, Mode: "form", Message: question.Text,
			RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"answer": schema}, "required": []string{"answer"}}}, &answer)
		switch {
		case err != nil:
			return nil, false
		case answer.Action == "decline" || answer.Action == "cancel":
			return nil, true
		case answer.Action != "accept":
			return nil, false
		}
		switch given := answer.Content["answer"].(type) {
		case string:
			return []string{given}, true
		case []any:
			picked := make([]string, 0, len(given))
			for _, each := range given {
				text, ok := each.(string)
				if !ok {
					return nil, false
				}
				picked = append(picked, text)
			}
			return picked, true
		}
		return nil, false
	}
	// An editor without forms shows the question as a card, with a choice for each offered answer and one that skips it.
	title := question.Text
	block := acp.TextBlock(question.Text)
	card := acp.ToolCallUpdate{ToolCallID: "question-" + question.ID, Title: &title, Kind: acp.KindOther, Status: acp.ToolPending,
		Content: []acp.ToolCallContent{{Content: &block}}, RawInput: map[string]any{"question": question.Text, "choices": question.Choices}}
	request := acp.RequestPermissionRequest{SessionID: f.id, ToolCall: card}
	for i, choice := range question.Choices {
		request.Options = append(request.Options, acp.PermissionOption{OptionID: "choice-" + strconv.Itoa(i), Name: choice, Kind: acp.AllowOnce})
	}
	request.Options = append(request.Options, acp.PermissionOption{OptionID: skipOption, Name: "Skip", Kind: acp.RejectOnce})
	var answer acp.RequestPermissionResponse
	err := e.conn.Call(ctx, acp.MethodSessionRequestPermission, request, &answer)
	var picked []string
	answered := false
	switch {
	case err != nil:
	case answer.Outcome.Cancelled || answer.Outcome.OptionID == skipOption:
		answered = true
	default:
		if index, err := strconv.Atoi(strings.TrimPrefix(answer.Outcome.OptionID, "choice-")); err == nil && index >= 0 && index < len(question.Choices) {
			picked, answered = []string{question.Choices[index]}, true
		}
	}
	closed := &acp.ToolCallUpdate{ToolCallID: card.ToolCallID, Status: acp.ToolFailed}
	if picked != nil {
		closed.Status = acp.ToolCompleted
	}
	e.update(f, acp.SessionUpdate{ToolCallUpdate: closed})
	return picked, answered
}
