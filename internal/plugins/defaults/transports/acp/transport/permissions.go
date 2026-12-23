package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// maxRawInputChars caps rawInput JSON displayed inside an approval prompt target.
const maxRawInputChars = 2000

// canApprove reports whether this session has an approval path available for tool actions and file edits.
func (s *session) canApprove() bool {
	return s.host != nil && s.host.Approve != nil || s.r.approvals != nil
}

// canCommand reports whether this session has an approval path available for shell commands.
func (s *session) canCommand() bool {
	return s.host != nil && s.host.Command != nil || s.r.approvals != nil
}

// approvalSessionID returns the session key used to route and scope approval grants.
func (s *session) approvalSessionID() string {
	return cmp.Or(s.sessionID, "acp:"+s.state.SessionID)
}

// approvalContext builds an approvals.Context when no provider.Session callback is attached.
func (s *session) approvalContext() approvals.Context {
	return approvals.Context{
		Session: s.approvalSessionID(),
		Config:  s.cfg,
		Source:  s.source,
	}
}

// approvalsOff reports whether command and action approval prompts are disabled for this session.
func (s *session) approvalsOff() bool {
	return s.r.approvals != nil && s.r.approvals.EffectiveMode(s.cfg, s.approvalSessionID()) == approvalsconfig.Off
}

// allowedKeys snapshots the current profile's permanent allowlist keys so Always choices can be detected.
func (s *session) allowedKeys() map[string]bool {
	if s.r.approvals == nil || s.cfg == nil {
		return nil
	}
	entries := s.r.approvals.Allowed(s.cfg)
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.Value != "" {
			out[entry.Value] = true
		}
	}
	return out
}

// addedAllowlist reports whether after contains any permanent allowlist key absent from before.
func addedAllowlist(before, after map[string]bool) bool {
	for key := range after {
		if !before[key] {
			return true
		}
	}
	return false
}

// approveAction routes a non-shell action (or file write) through the session's approval gate, reporting whether
// the approval is persisted as a permanent "always" grant.
func (s *session) approveAction(ctx context.Context, key, description, target string, edits []tools.Edit, strict bool) (bool, error) {
	before := s.allowedKeys()
	var err error
	switch {
	case s.host != nil && s.host.Approve != nil:
		providerEdits := make([]provider.Edit, len(edits))
		for i, edit := range edits {
			providerEdits[i] = provider.Edit{Path: edit.Path, Before: edit.Before, After: edit.After}
		}
		err = s.host.Approve(ctx, provider.Action{Key: key, Description: description, Target: target, Edits: providerEdits})
	case s.r.approvals != nil:
		err = s.r.approvals.Gate(ctx, s.approvalContext(), tools.Gate{Key: key, Description: description, Target: target,
			Edits: edits, Strict: strict})
	default:
		return false, errors.New("No approval handler is available in this session.")
	}
	if err != nil {
		return false, err
	}
	after := s.allowedKeys()
	return before[key] || after[key] || addedAllowlist(before, after), nil
}

// checkCommandPermission checks pre-execution guards and command approval policy for an ACP agent's own execute request.
func (s *session) checkCommandPermission(ctx context.Context, command, cwd string) (asked, always bool, err error) {
	if _, hosted := terminal.Hosted(s.cfg); !hosted && s.r.approvals != nil {
		if refusal := s.r.approvals.LifecycleIn(s.cfg, command, cwd, true, approvals.HostScript(cwd), nil); refusal != "" {
			return false, false, errors.New(refusal)
		}
	}
	if s.r.terminal != nil {
		if refusal := detect.SelfRepoIn(s.cfg, s.r.terminal, nil, s.approvalSessionID(), command, cwd, nil); refusal != "" {
			return false, false, errors.New(refusal)
		}
	}
	if s.r.skills != nil {
		scope := s.r.skills.Scope(s.cfg, s.l.dir)
		if refusal := approvals.SkillLockIn(scope, nil, command, cwd, nil, approvals.HostScript(cwd)); refusal != "" {
			return false, false, errors.New("Blocked: " + refusal)
		}
	}
	before := s.allowedKeys()
	switch {
	case s.host != nil && s.host.Command != nil:
		asked, err = s.host.Command(ctx, command, cwd)
		if err != nil {
			return asked, false, err
		}
		return asked, addedAllowlist(before, s.allowedKeys()), nil
	case s.r.approvals != nil:
		verdict := s.r.approvals.Command(ctx, s.approvalContext(), command, cwd, false)
		if verdict.Refusal != nil {
			return verdict.User, false, verdict.Refusal
		}
		return verdict.User, addedAllowlist(before, s.allowedKeys()), nil
	}
	return false, false, errors.New("No approval handler is available to check commands in this session.")
}

// requestPermission routes an ACP session/request_permission callback through icebath approvals and maps the
// resulting decision to the agent's offered PermissionOption IDs.
func (s *session) requestPermission(ctx context.Context, params json.RawMessage) (any, error) {
	var request acp.RequestPermissionRequest
	if err := json.Unmarshal(params, &request); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	if !s.canApprove() {
		return acp.RequestPermissionResponse{Outcome: selectPermissionOption(request.Options, false, false, ctx.Err() != nil)}, nil
	}
	tc := request.ToolCall
	kind := strings.ToLower(strings.TrimSpace(tc.Kind))
	title := ""
	if tc.Title != nil {
		title = strings.TrimSpace(*tc.Title)
	}
	command, cwd := extractCommand(tc, s.l.dir)
	edits := extractEdits(tc.Content)
	key, description, target := buildPermissionPrompt(s.label, s.l.dir, tc, kind, title, command, cwd, edits)

	if (kind == acp.KindExecute || kind == "") && command != "" {
		asked, always, err := s.checkCommandPermission(ctx, command, cwd)
		if err != nil {
			return acp.RequestPermissionResponse{Outcome: selectPermissionOption(request.Options, false, false, ctx.Err() != nil)}, nil
		}
		if asked || s.approvalsOff() {
			return acp.RequestPermissionResponse{Outcome: selectPermissionOption(request.Options, true, always, false)}, nil
		}
		always, err = s.approveAction(ctx, key, description, target, edits, false)
		return acp.RequestPermissionResponse{Outcome: selectPermissionOption(request.Options, err == nil, always, err != nil && ctx.Err() != nil)}, nil
	}

	always, err := s.approveAction(ctx, key, description, target, edits, false)
	return acp.RequestPermissionResponse{Outcome: selectPermissionOption(request.Options, err == nil, always, err != nil && ctx.Err() != nil)}, nil
}

// selectPermissionOption picks the best matching option ID from options for the approval outcome, returning
// Cancelled only when canceled is true or when the agent did not offer a matching option.
func selectPermissionOption(options []acp.PermissionOption, approved, always, canceled bool) acp.PermissionOutcome {
	if canceled {
		return acp.PermissionOutcome{Cancelled: true}
	}
	find := func(kinds ...string) (string, bool) {
		for _, want := range kinds {
			for _, opt := range options {
				if opt.Kind == want && opt.OptionID != "" {
					return opt.OptionID, true
				}
			}
		}
		return "", false
	}
	if approved {
		if always {
			if id, ok := find(acp.AllowAlways, acp.AllowOnce); ok {
				return acp.PermissionOutcome{OptionID: id}
			}
		} else if id, ok := find(acp.AllowOnce, acp.AllowAlways); ok {
			return acp.PermissionOutcome{OptionID: id}
		}
		return acp.PermissionOutcome{Cancelled: true}
	}
	if id, ok := find(acp.RejectOnce, acp.RejectAlways); ok {
		return acp.PermissionOutcome{OptionID: id}
	}
	return acp.PermissionOutcome{Cancelled: true}
}

// extractCommand extracts a shell command and working directory from an ACP ToolCallUpdate when present.
func extractCommand(tc acp.ToolCallUpdate, baseDir string) (command, cwd string) {
	cwd = baseDir
	if raw, ok := tc.RawInput.(map[string]any); ok {
		for _, key := range []string{"command", "cmd"} {
			if parsed := commandValue(raw[key]); parsed != "" {
				command = parsed
				break
			}
		}
		if args := stringSlice(raw["args"]); len(args) > 0 && command != "" {
			command = strs.Quote(append([]string{command}, args...)...)
		}
		for _, key := range []string{"cwd", "workdir", "directory"} {
			if dir, ok := raw[key].(string); ok && strings.TrimSpace(dir) != "" {
				dir = strings.TrimSpace(dir)
				if !filepath.IsAbs(dir) && baseDir != "" {
					dir = filepath.Join(baseDir, dir)
				}
				cwd = dir
				break
			}
		}
	}
	if command == "" && strings.EqualFold(strings.TrimSpace(tc.Kind), acp.KindExecute) && tc.Title != nil {
		command = strings.TrimSpace(*tc.Title)
	}
	return command, cwd
}

// commandValue converts a string or string-slice JSON value into a shell command string.
func commandValue(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		words := stringSlice(v)
		if len(words) == 0 {
			return ""
		}
		return strs.Quote(words...)
	}
	return ""
}

// stringSlice converts a JSON array of strings into a Go string slice.
func stringSlice(value any) []string {
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// extractEdits converts ACP Diff tool-call content items into icebath tools.Edit previews.
func extractEdits(content []acp.ToolCallContent) []tools.Edit {
	var edits []tools.Edit
	for _, item := range content {
		if item.Diff == nil {
			continue
		}
		after := item.Diff.NewText
		edits = append(edits, tools.Edit{Path: item.Diff.Path, Before: item.Diff.OldText, After: &after})
	}
	return edits
}

// permissionVerb returns a short human-readable verb phrase for an ACP tool call kind.
func permissionVerb(kind string) string {
	switch kind {
	case acp.KindRead:
		return "read files"
	case acp.KindEdit:
		return "edit files"
	case acp.KindDelete:
		return "delete files"
	case acp.KindMove:
		return "move files"
	case acp.KindSearch:
		return "search files"
	case acp.KindExecute:
		return "run a command"
	case acp.KindFetch:
		return "fetch a resource"
	case acp.KindSwitchMode:
		return "switch mode"
	}
	return "use a tool"
}

// buildPermissionPrompt constructs the approval key, description, and display target for an ACP permission request.
func buildPermissionPrompt(label, baseDir string, tc acp.ToolCallUpdate, kind, title, command, cwd string,
	edits []tools.Edit) (key, description, target string) {
	verb := permissionVerb(kind)
	if title != "" {
		description = fmt.Sprintf("%s wants to %s: %s", label, verb, title)
	} else {
		description = fmt.Sprintf("%s wants to %s", label, verb)
	}

	switch {
	case command != "":
		word, _, _ := strings.Cut(strings.TrimSpace(command), " ")
		key = "acp:execute:" + cmp.Or(word, "command")
		target = command
		if cwd != "" && cwd != baseDir {
			target += "\nin " + cwd
		}
	case len(edits) > 0:
		key = "acp:" + cmp.Or(kind, acp.KindEdit)
		parts := make([]string, 0, len(edits))
		for _, edit := range edits {
			name := shownPath(edit.Path, baseDir)
			before := ""
			if edit.Before != nil {
				before = *edit.Before
			}
			after := ""
			if edit.After != nil {
				after = *edit.After
			}
			parts = append(parts, strings.TrimRight(diff.Files(before, after, name), "\n"))
		}
		target = strings.Join(parts, "\n\n")
	default:
		key = "acp:" + cmp.Or(kind, strs.Head(title, 64), acp.KindOther)
		var lines []string
		for _, loc := range tc.Locations {
			if strings.TrimSpace(loc.Path) == "" {
				continue
			}
			line := shownPath(loc.Path, baseDir)
			if loc.Line != nil && *loc.Line > 0 {
				line += ":" + strconv.Itoa(*loc.Line)
			}
			lines = append(lines, line)
		}
		if tc.RawInput != nil {
			if encoded, err := json.Marshal(tc.RawInput); err == nil {
				text := strings.TrimSpace(string(encoded))
				if text != "" && text != "{}" && text != "null" {
					lines = append(lines, strs.Head(text, maxRawInputChars))
				}
			}
		}
		target = cmp.Or(strings.Join(lines, "\n"), title, verb)
	}
	return key, description, target
}
