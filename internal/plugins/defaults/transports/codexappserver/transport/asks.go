package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest file read to show what a change of the program does to it
const shownFile = 1 << 20

// What the program of a session asks and tells, as one app server of the session: what a retired one still sends is turned away
type listener struct {
	t   *thread
	gen int
}

func (l listener) Notification(_ context.Context, method string, params json.RawMessage) {
	l.t.told(l.gen, method, params)
}

func (l listener) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	return l.t.asked(ctx, l.gen, method, params)
}

// Takes what the program tells: what the thread counts is kept whether a turn runs or not, and everything goes to the turn under way
func (t *thread) told(gen int, method string, params json.RawMessage) {
	t.mu.Lock()
	if gen != t.gen {
		t.mu.Unlock()
		return
	}
	switch method {
	case appserver.NoticeTokenUsage:
		var usage appserver.TokenUsage
		if json.Unmarshal(params, &usage) == nil {
			counted := usage.TokenUsage
			delta := counted.Last
			if t.totals {
				delta = less(counted.Total, t.total)
			}
			t.spent = more(t.spent, delta)
			t.total, t.totals, t.lastInput = counted.Total, true, counted.Last.Input
			if counted.Window > 0 {
				t.window = counted.Window
			}
		}
	case appserver.NoticeRateLimits:
		var limits appserver.RateLimits
		if json.Unmarshal(params, &limits) == nil {
			t.limits, t.limitsAt, t.limitsTold = &limits.RateLimits, time.Now(), false
		}
	case appserver.NoticeRequestResolved:
		var resolved struct {
			ID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(params, &resolved) == nil {
			if cancel := t.asking[strings.TrimSpace(string(resolved.ID))]; cancel != nil {
				cancel()
			}
		}
	}
	inbox, turning := t.inbox, t.turn != ""
	t.mu.Unlock()
	if turning && inbox != nil {
		inbox.put(incoming{method: method, params: params})
	}
}

// Tokens of a count that another count took, none below zero
func less(a, b appserver.Tokens) appserver.Tokens {
	return appserver.Tokens{Total: max(a.Total-b.Total, 0), Input: max(a.Input-b.Input, 0), Cached: max(a.Cached-b.Cached, 0),
		CacheWrite: max(a.CacheWrite-b.CacheWrite, 0), Output: max(a.Output-b.Output, 0), Reasoning: max(a.Reasoning-b.Reasoning, 0)}
}

// Tokens of two counts together
func more(a, b appserver.Tokens) appserver.Tokens {
	return appserver.Tokens{Total: a.Total + b.Total, Input: a.Input + b.Input, Cached: a.Cached + b.Cached, CacheWrite: a.CacheWrite + b.CacheWrite,
		Output: a.Output + b.Output, Reasoning: a.Reasoning + b.Reasoning}
}

// Answers what the program asks: a call of icebath's tools waits for the agent to run it, a renewal of the sign-in is made by the route,
// leave and questions go through the session as the agent's own would, and what icebath does not answer is refused so the program never
// waits on it
func (t *thread) asked(ctx context.Context, gen int, method string, params json.RawMessage) (any, error) {
	t.mu.Lock()
	if gen != t.gen {
		t.mu.Unlock()
		return nil, &acp.Error{Code: appserver.CodeInvalidRequest, Message: "icebath ended this app server, so it answers nothing more."}
	}
	host, route := t.host, t.route
	id := strings.TrimSpace(string(acp.RequestID(ctx)))
	ctx, cancel := context.WithCancel(ctx)
	t.asking[id] = cancel
	t.mu.Unlock()
	defer func() {
		cancel()
		t.mu.Lock()
		delete(t.asking, id)
		t.mu.Unlock()
	}()
	switch method {
	case appserver.AskToolCall:
		return t.toolCall(ctx, params)
	case appserver.AskTokens:
		return t.renew(ctx, route)
	case appserver.AskAttestation:
		return nil, acp.MethodNotFound(method)
	}
	if host == nil {
		return t.unanswered(method)
	}
	switch method {
	case appserver.AskCommand:
		return t.command(ctx, host, params)
	case appserver.AskFileChange:
		return t.fileChange(ctx, host, params)
	case appserver.AskPermissions:
		return t.permissions(ctx, host, params)
	case appserver.AskUserInput:
		return t.userInput(ctx, host, params)
	case appserver.AskElicitation:
		return t.elicitation(ctx, host, params)
	case appserver.AskV1Command:
		return t.v1Command(ctx, host, params)
	case appserver.AskV1Patch:
		return t.v1Patch(ctx, host, params)
	}
	return nil, acp.MethodNotFound(method)
}

// The answer to an ask that comes while no session's turn can answer it: leave refused, questions unanswered
func (t *thread) unanswered(method string) (any, error) {
	switch method {
	case appserver.AskCommand, appserver.AskFileChange:
		return appserver.Decision{Decision: appserver.Decline}, nil
	case appserver.AskPermissions:
		return appserver.PermissionsAnswer{Permissions: json.RawMessage("{}"), Scope: "turn"}, nil
	case appserver.AskUserInput:
		return appserver.UserInputAnswer{Answers: map[string]appserver.AnswerList{}}, nil
	case appserver.AskElicitation:
		return appserver.ElicitationAnswer{Action: appserver.ElicitCancel}, nil
	case appserver.AskV1Command, appserver.AskV1Patch:
		return t.v1Decision(false, "No icebath session is answering now."), nil
	}
	return nil, acp.MethodNotFound(method)
}

// A call of icebath's tools the thread made: handed to the turn under way, which has the agent run it, and answered once the agent did;
// answered as not run when icebath gives the turn up first
func (t *thread) toolCall(ctx context.Context, params json.RawMessage) (any, error) {
	var ask appserver.ToolCallAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	arguments := strings.TrimSpace(string(ask.Arguments))
	if arguments == "" || arguments == "null" {
		arguments = "{}"
	}
	name := ask.Tool
	if ask.Namespace != "" {
		name = ask.Namespace + "__" + ask.Tool
	}
	w := &waiting{call: &sessionsv1.ToolCall{Id: cmp.Or(ask.CallID, "codex_call_"+strs.Random(12)), Name: name, Arguments: arguments},
		answer: make(chan appserver.ToolCallAnswer, 1)}
	t.mu.Lock()
	inbox, turning := t.inbox, t.turn != ""
	if turning {
		t.waits = append(t.waits, w)
	}
	t.mu.Unlock()
	if !turning || inbox == nil {
		return notRun("No icebath turn is running, so the tool was not run."), nil
	}
	inbox.put(incoming{call: w})
	select {
	case answer, ok := <-w.answer:
		if !ok {
			return notRun("icebath gave the work up before the tool ran."), nil
		}
		return answer, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The answer to a call of icebath's tools that did not run, and why
func notRun(why string) appserver.ToolCallAnswer {
	return appserver.ToolCallAnswer{ContentItems: []appserver.ContentItem{{Type: appserver.ContentText, Text: why}}, Success: false}
}

// A fresh ChatGPT token for the program, which the route renews as it renews its own: the account icebath keeps stays icebath's, only the
// token goes to Codex
func (t *thread) renew(ctx context.Context, route provider.Route) (any, error) {
	if route.Keeper == nil || route.Keeper.Recover == nil {
		return nil, acp.InternalError("icebath can't renew the " + route.Provider + " sign-in. Sign in again in /providers.")
	}
	renewed, ok := route.Keeper.Recover(ctx, &provider.APIError{Provider: route.Provider, Model: route.Model, StatusCode: 401, Kind: provider.ErrAuth,
		Message: "Codex was refused the ChatGPT token it was given."})
	account := chatGPTAccount(renewed.APIKey)
	if !ok || account == "" {
		return nil, acp.InternalError("icebath couldn't renew the " + route.Provider + " sign-in. Sign in again in /providers.")
	}
	t.mu.Lock()
	t.route, t.signed = renewed, fingerprint(renewed.APIKey)
	t.mu.Unlock()
	return appserver.TokensAnswer{AccessToken: renewed.APIKey, AccountID: account, PlanType: chatGPTPlan(renewed.APIKey)}, nil
}

// Leave to run a command: icebath's own rules for commands decide first, as before the agent's own commands, and one they let through
// that runs beyond Codex's sandbox is asked of the user as the session's approvals ask
func (t *thread) command(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.CommandAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	return commanded(ctx, host, ask), nil
}

// The answer to leave asked to run a command
func commanded(ctx context.Context, host *provider.Session, ask appserver.CommandAsk) appserver.Decision {
	reason := strings.TrimSpace(ask.Reason)
	if ask.Network != nil && strings.TrimSpace(ask.Command) == "" {
		target := ask.Network.Host
		if ask.Network.Protocol != "" {
			target += " over " + ask.Network.Protocol
		}
		err := host.Approve(ctx, provider.Action{Key: "Codex reaches " + ask.Network.Host, Description: cmp.Or(reason,
			"Codex asks to reach a site its sandbox keeps it from"), Target: target})
		return decided(ctx, err)
	}
	if ask.Kind == "writeStdin" {
		err := host.Approve(ctx, provider.Action{Key: "Codex writes to a running command", Description: cmp.Or(reason,
			"Codex asks to type into a command that runs"), Target: ask.Command})
		return decided(ctx, err)
	}
	asked, err := host.Command(ctx, ask.Command, ask.Cwd)
	if err != nil {
		return decided(ctx, err)
	}
	if !asked {
		target := ask.Command
		if ask.Cwd != "" {
			target += "\nin " + ask.Cwd
		}
		word, _, _ := strings.Cut(strings.TrimSpace(ask.Command), " ")
		err = host.Approve(ctx, provider.Action{Key: "Codex runs " + cmp.Or(word, "a command"), Description: cmp.Or(reason,
			"Codex asks to run a command beyond its sandbox"), Target: target})
	}
	return decided(ctx, err)
}

// Answer of leave asked of the user: go ahead unless they or a rule refused, and stop the turn when its stop left the ask unanswered
func decided(ctx context.Context, err error) appserver.Decision {
	switch {
	case err != nil && ctx.Err() != nil:
		return appserver.Decision{Decision: appserver.Cancel}
	case err != nil:
		return appserver.Decision{Decision: appserver.Decline}
	}
	return appserver.Decision{Decision: appserver.Accept}
}

// Leave to change files, shown to the user as the changes the files would take
func (t *thread) fileChange(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.FileChangeAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	t.mu.Lock()
	changes := t.changes[ask.ItemID]
	t.mu.Unlock()
	var paths []string
	edits := make([]provider.Edit, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
		edits = append(edits, edited(change))
	}
	description := cmp.Or(strings.TrimSpace(ask.Reason), "Codex asks to change files beyond its sandbox")
	if ask.GrantRoot != "" {
		description += ", and to write anywhere under " + ask.GrantRoot + " for the rest of the session"
	}
	err := host.Approve(ctx, provider.Action{Key: "Codex changes files", Description: description, Target: cmp.Or(strings.Join(paths, "\n"),
		"Files listed in the patch"), Edits: edits})
	return decided(ctx, err), nil
}

// A change of a file as the user is shown it: what the file holds now and what it would hold
func edited(change appserver.Change) provider.Edit {
	edit := provider.Edit{Path: change.Path}
	text := change.Diff
	switch change.Kind.Type {
	case appserver.ChangeAdd:
		edit.After = &text
		return edit
	case appserver.ChangeDelete:
		if now, ok := readShown(change.Path); ok {
			text = now
		}
		edit.Before = &text
		return edit
	}
	before, ok := readShown(change.Path)
	if !ok {
		return edit
	}
	edit.Before = &before
	patch, _, _ := strings.Cut(text, "\n\nMoved to: ")
	if !strings.HasPrefix(patch, "--- ") {
		patch = "--- a/" + change.Path + "\n+++ b/" + change.Path + "\n" + patch
	}
	for _, file := range diff.Parse(patch) {
		if after, ok := diff.Apply(before, file.Hunks, false); ok {
			edit.After = &after
		}
		break
	}
	if change.Kind.MovePath != "" {
		edit.Path = change.Kind.MovePath
	}
	return edit
}

// Text of a file small enough to show, false for one that is not there, too large or no text
func readShown(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > shownFile {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil || slices.Contains(data, 0) {
		return "", false
	}
	return string(data), true
}

// Leave for more than the sandbox allows: the network, or folders to read and write, for this turn
func (t *thread) permissions(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.PermissionsAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	var wanted appserver.Permissions
	json.Unmarshal(ask.Permissions, &wanted)
	var parts []string
	if wanted.Network != nil && wanted.Network.Enabled != nil && *wanted.Network.Enabled {
		parts = append(parts, "reach the network")
	}
	if fs := wanted.FileSystem; fs != nil {
		if len(fs.Read) > 0 {
			parts = append(parts, "read "+strs.And(fs.Read))
		}
		if len(fs.Write) > 0 {
			parts = append(parts, "write "+strs.And(fs.Write))
		}
	}
	err := host.Approve(ctx, provider.Action{Key: "Codex asks for more than its sandbox allows", Description: cmp.Or(strings.TrimSpace(ask.Reason),
		"Codex asks for more than its sandbox allows"), Target: strs.Capital(cmp.Or(strs.And(parts), "more permissions")) + " for this turn"})
	if err != nil {
		return appserver.PermissionsAnswer{Permissions: json.RawMessage("{}"), Scope: "turn"}, nil
	}
	return appserver.PermissionsAnswer{Permissions: ask.Permissions, Scope: "turn"}, nil
}

// Choice that lets the user type an answer of their own to a question that offers one
const otherChoice = "Something else"

// Questions the thread asks the user, asked as the clarify tool asks them. An answer of their own typed in a question of its own
func (t *thread) userInput(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.UserInputAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	questions := make([]provider.Question, 0, len(ask.Questions))
	for _, q := range ask.Questions {
		text := q.Question
		var choices []string
		for _, option := range q.Options {
			choices = append(choices, option.Label)
			if option.Description != "" {
				text += "\n" + option.Label + ": " + option.Description
			}
		}
		if q.IsOther && len(choices) > 0 {
			choices = append(choices, otherChoice)
		}
		questions = append(questions, provider.Question{ID: q.ID, Header: q.Header, Text: text, Choices: choices, Secret: q.IsSecret})
	}
	answers, err := host.Ask(ctx, questions)
	if err != nil {
		return appserver.UserInputAnswer{Answers: map[string]appserver.AnswerList{}}, nil
	}
	var typed []provider.Question
	for _, q := range ask.Questions {
		if slices.Contains(answers[q.ID], otherChoice) {
			typed = append(typed, provider.Question{ID: q.ID, Header: q.Header, Text: "Your own answer to: " + q.Question, Secret: q.IsSecret})
		}
	}
	if len(typed) > 0 {
		if own, err := host.Ask(ctx, typed); err == nil {
			for id, said := range own {
				answers[id] = said
			}
		}
	}
	out := appserver.UserInputAnswer{Answers: map[string]appserver.AnswerList{}}
	for id, said := range answers {
		out.Answers[id] = appserver.AnswerList{Answers: said}
	}
	return out, nil
}

// What a server of the thread's MCP servers asks the user: a form asked as questions, an address to open asked as a choice, and a check
// of who they are, which icebath can't make, declined. A server handed to Codex is named as the profile names it
func (t *thread) elicitation(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.ElicitationAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	t.mu.Lock()
	named := t.handed[ask.ServerName]
	t.mu.Unlock()
	server := cmp.Or(named, ask.ServerName, "An MCP server")
	switch ask.Mode {
	case appserver.ElicitURL:
		answers, err := host.Ask(ctx, []provider.Question{{ID: "open", Header: server, Text: cmp.Or(ask.Message, server+" asks you to open a page") +
			"\n" + ask.URL, Choices: []string{"Done", "Decline"}}})
		if err != nil {
			return appserver.ElicitationAnswer{Action: appserver.ElicitCancel}, nil
		}
		if !slices.Contains(answers["open"], "Done") {
			return appserver.ElicitationAnswer{Action: appserver.ElicitDecline}, nil
		}
		return appserver.ElicitationAnswer{Action: appserver.ElicitAccept}, nil
	case appserver.ElicitForm, appserver.ElicitOpenAIForm, appserver.ElicitOpenAIForm2, "":
		return t.form(ctx, host, server, ask)
	}
	return appserver.ElicitationAnswer{Action: appserver.ElicitDecline}, nil
}

// One field of a form a server asks to be filled in
type field struct {
	Type        string   `json:"type"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Enum        []string `json:"enum"`
	OneOf       []struct {
		Const string `json:"const"`
		Title string `json:"title"`
	} `json:"oneOf"`
	Format string `json:"format"`
}

// A form a server asks to be filled in, each field a question of its own, the answers given back as the schema types them
func (t *thread) form(ctx context.Context, host *provider.Session, server string, ask appserver.ElicitationAsk) (any, error) {
	var schema struct {
		Properties map[string]field `json:"properties"`
		Required   []string         `json:"required"`
	}
	json.Unmarshal(ask.Schema, &schema)
	names := slices.Sorted(maps.Keys(schema.Properties))
	var questions []provider.Question
	values := map[string]map[string]string{}
	for _, name := range names {
		f := schema.Properties[name]
		text := cmp.Or(f.Title, name)
		if f.Description != "" {
			text += ": " + f.Description
		}
		if slices.Contains(schema.Required, name) {
			text += " (required)"
		}
		q := provider.Question{ID: name, Header: server, Text: text, Secret: f.Format == "password"}
		switch {
		case f.Type == "boolean":
			q.Choices = []string{"Yes", "No"}
		case len(f.OneOf) > 0:
			values[name] = map[string]string{}
			for _, option := range f.OneOf {
				label := cmp.Or(option.Title, option.Const)
				q.Choices = append(q.Choices, label)
				values[name][label] = option.Const
			}
		case len(f.Enum) > 0:
			q.Choices = f.Enum
		}
		questions = append(questions, q)
	}
	if ask.Message != "" && len(questions) > 0 {
		questions[0].Text = ask.Message + "\n\n" + questions[0].Text
	}
	answers, err := host.Ask(ctx, questions)
	if err != nil {
		return appserver.ElicitationAnswer{Action: appserver.ElicitCancel}, nil
	}
	content := map[string]any{}
	for _, name := range names {
		said := answers[name]
		if len(said) == 0 || strings.TrimSpace(said[0]) == "" {
			if slices.Contains(schema.Required, name) {
				return appserver.ElicitationAnswer{Action: appserver.ElicitDecline}, nil
			}
			continue
		}
		answer := strings.TrimSpace(said[0])
		switch f := schema.Properties[name]; {
		case f.Type == "boolean":
			content[name] = answer == "Yes"
		case f.Type == "number" || f.Type == "integer":
			number, err := strconv.ParseFloat(answer, 64)
			if err != nil {
				return appserver.ElicitationAnswer{Action: appserver.ElicitDecline}, nil
			}
			if f.Type == "integer" {
				content[name] = int64(number)
			} else {
				content[name] = number
			}
		case values[name] != nil:
			content[name] = values[name][answer]
		default:
			content[name] = answer
		}
	}
	return appserver.ElicitationAnswer{Action: appserver.ElicitAccept, Content: content}, nil
}

// Leave to run a command, as the program's first protocol asks it
func (t *thread) v1Command(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.V1CommandAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	answer := commanded(ctx, host, appserver.CommandAsk{Command: strs.Quote(ask.Command...), Cwd: ask.Cwd, Reason: ask.Reason})
	return t.v1Decision(answer.Decision == appserver.Accept, "The user or an icebath rule refused it."), nil
}

// Leave to change files, as the program's first protocol asks it
func (t *thread) v1Patch(ctx context.Context, host *provider.Session, params json.RawMessage) (any, error) {
	var ask appserver.V1PatchAsk
	if err := json.Unmarshal(params, &ask); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	paths := slices.Sorted(maps.Keys(ask.FileChanges))
	edits := make([]provider.Edit, len(paths))
	for i, path := range paths {
		edits[i] = provider.Edit{Path: path}
	}
	err := host.Approve(ctx, provider.Action{Key: "Codex changes files", Description: cmp.Or(strings.TrimSpace(ask.Reason),
		"Codex asks to change files beyond its sandbox"), Target: strings.Join(paths, "\n"), Edits: edits})
	return t.v1Decision(err == nil, "The user or an icebath rule refused it."), nil
}

// A decision of the program's first protocol, which releases before rust-v0.145.0 take a refusal as a word and later ones with its reason
func (t *thread) v1Decision(accepted bool, why string) any {
	if accepted {
		return map[string]any{"decision": "approved"}
	}
	t.mu.Lock()
	version := t.version
	t.mu.Unlock()
	if version.Before(appserver.Rejecting) {
		return map[string]any{"decision": "denied"}
	}
	return map[string]any{"decision": map[string]any{"denied": map[string]any{"rejection": why}}}
}
