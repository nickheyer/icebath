package acp

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the keys of the things an editor is asked for a session start with: an approval prompt, and a question of the agent
const (
	approvalKey = "approval:"
	questionKey = "question:"
)

// Tells the editor what the session does until its window tells its last, then takes back what the editor was being asked for it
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

// Tells the editor a part of the reply being written, its text or its thoughts, under the id the parts of one message share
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

// Tells the editor something said beside the reply, as a message of its own
func (e *editor) say(f *following, text string) {
	e.update(f, acp.SessionUpdate{AgentMessage: &acp.MessageChunk{Content: acp.TextBlock(text + "\n\n"), MessageID: strs.Random(16)}})
}

// Tells the editor one thing the session did
func (e *editor) tell(f *following, event Event) {
	if event.Restart {
		// What was written of the reply was dropped, so what comes now is another message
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
	if notice := strings.TrimSpace(event.Notice); notice != "" {
		e.say(f, notice)
	}
	if event.Stopped || event.Failure != "" {
		e.abandon(f)
		// The failure of a reply the editor's prompt started is the failure that prompt is answered with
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
			told := &acp.UsageUpdate{Size: int(state.Window), Used: int(state.Used)}
			if state.Cost > 0 {
				told.Cost = &acp.Cost{Amount: state.Cost, Currency: "USD"}
			}
			e.update(f, acp.SessionUpdate{Usage: told})
		}
		// What changed how the session stands may have changed what the editor shows as set on it, such as a command that picked a model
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

// Tells the editor of a message the session stored: what a person sent it from elsewhere, what the agent wrote where it was not told
// as it grew, the tools the agent calls, and what a tool gave back
func (e *editor) message(f *following, message *sessionsv1.Message) {
	if message.GetRemoved() || message.GetModelOnly() {
		return
	}
	chunk := func(text, id string) *acp.MessageChunk {
		return &acp.MessageChunk{Content: acp.TextBlock(text), MessageID: id}
	}
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		// What the editor sent is the editor's own to show, and what the agent sent itself for the model alone is shown nowhere. A
		// message that hands the agent several things a person sent names each on a line of its own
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

// Tells the editor that the calls of tools still open ended with no result, the reply that made them having ended first
func (e *editor) abandon(f *following) {
	f.mu.Lock()
	open := slices.Sorted(maps.Keys(f.calls))
	f.calls = map[string]bool{}
	f.mu.Unlock()
	for _, id := range open {
		e.update(f, acp.SessionUpdate{ToolCallUpdate: &acp.ToolCallUpdate{ToolCallID: id, Status: acp.ToolFailed}})
	}
}

// What an answer of an approval prompt does, as an editor draws it
func answerKind(value string) string {
	switch value {
	case approvals.Session, approvals.Always:
		return acp.AllowAlways
	case approvals.Deny:
		return acp.RejectOnce
	}
	return acp.AllowOnce
}

// Asks the editor each approval prompt that waits and was not asked yet, and takes back the ones that wait no more, such as one a
// person answered elsewhere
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

// Asks the editor one approval prompt and answers it with what the person picked, with deny when they picked nothing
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
	choice := approvals.Deny
	if err == nil && !answer.Outcome.Cancelled && slices.ContainsFunc(approval.Choices, func(c Choice) bool { return c.Value == answer.Outcome.OptionID }) {
		choice = answer.Outcome.OptionID
	}
	// The card of the prompt is closed as the answer it got draws it: done for one that lets the action go ahead
	closed := &acp.ToolCallUpdate{ToolCallID: card.ToolCallID, Status: acp.ToolFailed}
	if waits && choice != approvals.Deny {
		closed.Status = acp.ToolCompleted
	}
	e.update(f, acp.SessionUpdate{ToolCallUpdate: closed})
	if !waits {
		// The prompt was answered elsewhere or its reply was stopped, which settled it
		return
	}
	if err := f.window.Approve(approval.ID, choice); err != nil {
		e.say(f, strs.Full(err.Error()))
	}
}

// Asks the editor the questions the agent waits on: in a form where the editor has forms, as a pick among the choices of a question
// that has some otherwise, and a question the editor can show neither way is told in the reply and goes unanswered. The questions
// that wait no more are taken back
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
		// A question another than the agent asks, such as an extension, is shown as theirs
		said := "The agent asked: " + question.Text
		if asked.From != "" {
			question.Text = strs.Capital(asked.From) + " asks: " + question.Text
			said = question.Text
		}
		go func() {
			key := questionKey + asked.ID + ":" + question.ID
			values, shown := e.ask(asking[question.ID], f, question, forms)
			f.mu.Lock()
			_, waits := f.asking[key]
			delete(f.asking, key)
			f.mu.Unlock()
			if !waits {
				return
			}
			if !shown {
				e.say(f, said+"\nThis editor shows no such question, so it went unanswered.")
			}
			if err := f.window.Answer(asked.ID, question.ID, values); err != nil {
				e.say(f, strs.Full(err.Error()))
			}
		}()
	}
}

// Asks the editor one question and gives what the person answered, none for one they skipped; false for a question the editor can
// show in no way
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
		if err != nil || answer.Action != "accept" {
			return nil, true
		}
		switch given := answer.Content["answer"].(type) {
		case string:
			return []string{given}, true
		case []any:
			var picked []string
			for _, each := range given {
				if text, ok := each.(string); ok {
					picked = append(picked, text)
				}
			}
			return picked, true
		}
		return nil, true
	}
	if len(question.Choices) == 0 {
		return nil, false
	}
	title := strs.Clip(question.Text, titleLimit)
	block := acp.TextBlock(question.Text)
	card := acp.ToolCallUpdate{ToolCallID: "question-" + question.ID, Title: &title, Kind: acp.KindOther, Status: acp.ToolPending,
		Content: []acp.ToolCallContent{{Content: &block}}, RawInput: map[string]any{"question": question.Text, "choices": question.Choices}}
	request := acp.RequestPermissionRequest{SessionID: f.id, ToolCall: card}
	for i, choice := range question.Choices {
		request.Options = append(request.Options, acp.PermissionOption{OptionID: "choice-" + strconv.Itoa(i), Name: choice, Kind: acp.AllowOnce})
	}
	request.Options = append(request.Options, acp.PermissionOption{OptionID: "skip", Name: "Skip", Kind: acp.RejectOnce})
	var answer acp.RequestPermissionResponse
	err := e.conn.Call(ctx, acp.MethodSessionRequestPermission, request, &answer)
	var picked []string
	if err == nil && !answer.Outcome.Cancelled {
		if index, err := strconv.Atoi(strings.TrimPrefix(answer.Outcome.OptionID, "choice-")); err == nil && index >= 0 && index < len(question.Choices) {
			picked = []string{question.Choices[index]}
		}
	}
	closed := &acp.ToolCallUpdate{ToolCallID: card.ToolCallID, Status: acp.ToolFailed}
	if picked != nil {
		closed.Status = acp.ToolCompleted
	}
	e.update(f, acp.SessionUpdate{ToolCallUpdate: closed})
	return picked, true
}
