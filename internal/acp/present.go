package acp

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How the transcript shows a message nobody reads: one the agent sent itself for the model alone, and what a reply said before the
// hooks that rewrite replies were heard
const (
	hidden   = "hidden"
	withheld = "withheld"
)

// What kind of work a tool is by how the app draws it
var drawn = map[string]string{tools.IconRead: acp.KindRead, tools.IconWrite: acp.KindEdit, tools.IconEdit: acp.KindEdit,
	tools.IconFind: acp.KindSearch, tools.IconSearch: acp.KindSearch, tools.IconShell: acp.KindExecute, tools.IconOutput: acp.KindExecute,
	tools.IconKill: acp.KindExecute, tools.IconFetch: acp.KindFetch, tools.IconPlan: acp.KindThink, tools.IconAgent: acp.KindExecute}

// What kind of work a tool is, as an editor shows it: what the way the app draws the tool says, and for any other tool reading where
// it changes nothing
func (a *ACP) kind(name string) string {
	def, ok := a.tools.Def(name)
	if !ok {
		return acp.KindOther
	}
	if kind, known := drawn[def.Icon]; known {
		return kind
	}
	if def.Effect == tools.ReadOnly {
		return acp.KindRead
	}
	return acp.KindOther
}

// The arguments of a call as the model wrote them, an empty object for none or for what is no object
func arguments(raw string) map[string]any {
	held := map[string]any{}
	json.Unmarshal([]byte(raw), &held)
	if held == nil {
		held = map[string]any{}
	}
	return held
}

// The arguments of a call as a user reads them, one to a line
func written(args map[string]any) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	encoder.Encode(args)
	return out.String()
}

// A value of the arguments in a few words
func brief(value any) string {
	switch held := value.(type) {
	case nil:
		return ""
	case string:
		return strings.Join(strings.Fields(held), " ")
	case float64, bool:
		return fmt.Sprint(held)
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// title returns a tool call's whole title in the editor: the tool's title and the call's subject, the argument the tool marks as its
// subject or else its first text argument.
func (a *ACP) title(call *sessionsv1.ToolCall, args map[string]any) string {
	def, declared := a.tools.Def(call.GetName())
	title := strs.Filled(def.Title, call.GetName())
	about := ""
	if declared && def.Subject != "" {
		about = brief(args[def.Subject])
	}
	if about == "" {
		// The arguments are read in the order the model wrote them, which a map does not keep
		decoder := json.NewDecoder(strings.NewReader(cmp.Or(call.GetShown(), call.GetArguments())))
		if token, err := decoder.Token(); err == nil && token == json.Delim('{') {
			for decoder.More() && about == "" {
				if _, err := decoder.Token(); err != nil {
					break
				}
				var value any
				if decoder.Decode(&value) != nil {
					break
				}
				if text, ok := value.(string); ok {
					about = brief(text)
				}
			}
		}
	}
	if about == "" {
		return title
	}
	return title + ": " + about
}

// A path a call names as an editor opens it: from the folder the session works in where it is no whole path
func placed(path, cwd string) string {
	if !filepath.IsAbs(path) && cwd != "" && !strings.HasPrefix(path, "~") {
		return filepath.Join(cwd, path)
	}
	return path
}

// The files a call of a tool is about, as the tool says which paths its calls name, from the folder the session works in, each with the
// line the call starts at where the tool says which argument holds it. A folder, such as one a search looks through, left out
func (a *ACP) locations(cfg *config.Config, name string, args map[string]any, cwd string) []acp.ToolCallLocation {
	def, ok := a.tools.Def(name)
	if !ok || def.Paths == nil {
		return nil
	}
	paths, _ := def.Paths(&tools.Env{Cwd: cwd, Config: cfg}, args)
	var out []acp.ToolCallLocation
	for _, path := range paths {
		if path = strings.TrimSpace(path); path == "" {
			continue
		}
		path = placed(path, cwd)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			continue
		}
		at := acp.ToolCallLocation{Path: path}
		if number, ok := args[def.Line].(float64); def.Line != "" && ok && number >= 1 {
			line := int(number)
			at.Line = &line
		}
		out = append(out, at)
	}
	return out
}

// A call of a tool as an editor is told it starts: what it is called and what kind of work it is, the files it is about, and the
// arguments the model wrote, which the editor shows until the call ends
func (a *ACP) started(cfg *config.Config, call *sessionsv1.ToolCall, cwd string, limit int) *acp.ToolCall {
	raw := arguments(call.GetArguments())
	args := arguments(cmp.Or(call.GetShown(), call.GetArguments()))
	out := &acp.ToolCall{ToolCallID: call.GetId(), Title: a.title(call, args), Kind: a.kind(call.GetName()), Status: acp.ToolInProgress,
		Locations: a.locations(cfg, call.GetName(), raw, cwd), RawInput: args}
	if len(args) > 0 {
		block := acp.TextBlock(clipped(written(args), limit))
		out.Content = []acp.ToolCallContent{{Content: &block}}
	}
	return out
}

// Most bytes of a file read to tell an editor all of what a change left of it
const wholeLimit = 4 << 20

// The text of a file of this computer, false for one that is not there, is no text or is too long to tell whole
func held(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > wholeLimit {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	return strings.TrimPrefix(string(data), "\ufeff"), true
}

// changes returns a unified diff's file changes for an editor to draw, with file paths resolved from the session's working folder. A local
// file still unchanged since the edit is sent in full, before and after. Any other file is sent as the changed lines and their surrounding
// lines.
func changes(text, cwd string) []acp.ToolCallContent {
	var out []acp.ToolCallContent
	for _, file := range diff.Parse(text) {
		path := file.Name()
		if path == "" || len(file.Hunks) == 0 {
			continue
		}
		path = placed(path, cwd)
		var before, after strings.Builder
		for _, hunk := range file.Hunks {
			took, put := hunk.Texts()
			before.WriteString(took)
			after.WriteString(put)
		}
		change := &acp.Diff{Path: path, NewText: after.String()}
		made, gone := file.From == "/dev/null", file.To == "/dev/null"
		if !made {
			old := before.String()
			change.OldText = &old
		}
		if now, there := held(path); there && !made && !gone {
			// A file written with the line ends of Windows is compared as the change was made, with the line ends the agent wrote
			for _, text := range []string{now, strings.ReplaceAll(now, "\r\n", "\n")} {
				if was, fits := diff.Apply(text, file.Hunks, true); fits {
					change.OldText, change.NewText = &was, text
					break
				}
			}
		}
		out = append(out, acp.ToolCallContent{Diff: change})
	}
	return out
}

// clipped returns the text an editor shows: whole, unless the user set the "Tool result length" limit. A longer text is cut there and ends
// with a line saying how many characters were omitted.
func clipped(text string, limit int) string {
	text = strings.TrimSpace(text)
	if letters := []rune(text); limit > 0 && len(letters) > limit {
		text = string(letters[:limit]) + "\n... " + strs.Count(len(letters)-limit, "character") + " more"
	}
	return text
}

// What a user reads of a result of a tool: what the tool said they are shown in its place, unless that is data for a view rather
// than words, otherwise the error of a failure as a sentence, otherwise its text
func outcome(result *sessionsv1.Message) string {
	if shown := strings.TrimSpace(result.GetShown()); shown != "" && !strings.HasPrefix(shown, "{") && !strings.HasPrefix(shown, "[") &&
		!strings.HasPrefix(shown, "data:") {
		return shown
	}
	var failure struct {
		Error string `json:"error"`
	}
	if result.GetFailed() && json.Unmarshal([]byte(result.GetText()), &failure) == nil && failure.Error != "" {
		return strs.Full(failure.Error)
	}
	return result.GetText()
}

// ended returns the editor's update for a finished tool call: the call status, plus the call's file changes, its image, or otherwise its
// result text.
func (a *ACP) ended(result *sessionsv1.Message, cwd string, limit int) *acp.ToolCallUpdate {
	update := &acp.ToolCallUpdate{ToolCallID: result.GetToolCallId(), Status: acp.ToolCompleted}
	if result.GetFailed() {
		update.Status = acp.ToolFailed
	}
	// What a tool gave back whole is the editor's to read as it is, where it is an object as most results are
	var object map[string]any
	if json.Unmarshal([]byte(result.GetText()), &object) == nil && object != nil {
		update.RawOutput = object
	}
	shown := strings.TrimSpace(result.GetShown())
	var made []acp.ToolCallContent
	if !result.GetFailed() {
		made = changes(shown, cwd)
	}
	switch kind, data, encoded := strings.Cut(strings.TrimPrefix(shown, "data:"), ";base64,"); {
	case len(made) > 0:
		update.Content = made
	case encoded && strings.HasPrefix(shown, "data:image/"):
		update.Content = []acp.ToolCallContent{{Content: &acp.ContentBlock{Image: &acp.MediaContent{Data: data, MimeType: kind}}}}
		if text := clipped(result.GetText(), limit); text != "" {
			block := acp.TextBlock(text)
			update.Content = append(update.Content, acp.ToolCallContent{Content: &block})
		}
	default:
		if text := clipped(outcome(result), limit); text != "" {
			block := acp.TextBlock(text)
			update.Content = []acp.ToolCallContent{{Content: &block}}
		}
	}
	return update
}

// The plan a result of a tool tells of, as the plugin of the tool reads it out of the result. nil when it tells none
func (a *ACP) planned(result *sessionsv1.Message) *acp.Plan {
	for _, registrant := range a.all() {
		planner, ok := registrant.(Planner)
		if !ok {
			continue
		}
		steps, told := planner.Plan(result)
		if !told {
			continue
		}
		out := &acp.Plan{Entries: []acp.PlanEntry{}}
		for _, step := range steps {
			text := strings.TrimSpace(step.Text)
			if text == "" {
				continue
			}
			status := acp.PlanPending
			switch {
			case step.Done:
				status = acp.PlanCompleted
			case step.Doing:
				status = acp.PlanInProgress
			}
			out.Entries = append(out.Entries, acp.PlanEntry{Content: text, Priority: acp.PriorityMedium, Status: status})
		}
		return out
	}
	return nil
}

// What the editor is shown of an approval prompt: the changes to files it asks about, drawn as the changes they are, or the command or
// action with why it was flagged
func (a *ACP) asked(approval Approval) acp.ToolCallUpdate {
	out := acp.ToolCallUpdate{ToolCallID: "approval-" + approval.ID, Status: acp.ToolPending, Kind: acp.KindExecute,
		RawInput: map[string]any{"command": approval.Command, "description": approval.Reason}}
	title := strs.Filled(approval.Title, approval.Reason)
	if len(approval.Edits) > 0 {
		out.Kind = acp.KindEdit
		var paths []string
		for _, edit := range approval.Edits {
			change := &acp.Diff{Path: edit.Path, OldText: edit.Before}
			if edit.After != nil {
				change.NewText = *edit.After
			}
			out.Content = append(out.Content, acp.ToolCallContent{Diff: change})
			out.Locations = append(out.Locations, acp.ToolCallLocation{Path: edit.Path})
			paths = append(paths, edit.Path)
		}
		title = "Approve edit: " + strs.And(paths)
		out.RawInput = map[string]any{"paths": paths, "description": approval.Reason}
	} else {
		text := "$ " + approval.Command
		if approval.Reason != "" {
			text = approval.Reason + "\n" + text
		}
		block := acp.TextBlock(text)
		out.Content = []acp.ToolCallContent{{Content: &block}}
		if title == "" {
			title = approval.Command
		} else if approval.Command != "" && !strings.Contains(approval.Command, "\n") {
			title += ": " + approval.Command
		}
	}
	out.Title = &title
	return out
}

// What an editor is told of a session it loads: every message of its transcript a user is shown, in order, the calls of tools with
// what each gave back. A call that got no result is told as one that failed, unless running says it may run still, which leaves it open
// for the session's events to end. The calls it left open
func (a *ACP) replay(cfg *config.Config, messages []*sessionsv1.Message, cwd string, limit int, running map[string]bool) ([]acp.SessionUpdate,
	[]string) {
	var out []acp.SessionUpdate
	var open, left []string
	chunk := func(message *sessionsv1.Message, text string) *acp.MessageChunk {
		return &acp.MessageChunk{Content: acp.TextBlock(text), MessageID: message.GetUid()}
	}
	for _, message := range messages {
		if message.GetRemoved() || message.GetModelOnly() {
			continue
		}
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			// A message a pre_llm_call hook withheld shows what the user typed
			if text := a.tools.Show(cfg, message).GetText(); strings.TrimSpace(text) != "" && message.GetDisplay() != hidden {
				out = append(out, acp.SessionUpdate{UserMessage: chunk(message, text)})
				// A message whose turn the provider's safety filter refused is followed by the notice of the refusal
				if notice := strings.TrimSpace(message.GetRefused()); notice != "" {
					out = append(out, acp.SessionUpdate{AgentMessage: &acp.MessageChunk{Content: acp.TextBlock(notice), MessageID: message.GetUid() + ":refused"}})
				}
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			if thought := strings.TrimSpace(message.GetReasoning()); thought != "" {
				out = append(out, acp.SessionUpdate{AgentThought: chunk(message, thought)})
			}
			if text := message.GetText(); strings.TrimSpace(text) != "" && message.GetDisplay() != withheld {
				out = append(out, acp.SessionUpdate{AgentMessage: chunk(message, text)})
			}
			// A transcript read from the store holds each call as the model wrote it, so what a tool hides is hidden here
			for _, call := range a.tools.Show(cfg, message).GetToolCalls() {
				out = append(out, acp.SessionUpdate{ToolCall: a.started(cfg, call, cwd, limit)})
				open = append(open, call.GetId())
			}
		case sessionsv1.Role_ROLE_TOOL:
			out = append(out, acp.SessionUpdate{ToolCallUpdate: a.ended(message, cwd, limit)})
			open = slices.DeleteFunc(open, func(id string) bool { return id == message.GetToolCallId() })
			if told := a.planned(message); told != nil {
				out = append(out, acp.SessionUpdate{Plan: told})
			}
		}
	}
	for _, id := range open {
		if running[id] {
			left = append(left, id)
			continue
		}
		out = append(out, acp.SessionUpdate{ToolCallUpdate: &acp.ToolCallUpdate{ToolCallID: id, Status: acp.ToolFailed}})
	}
	return out, left
}
