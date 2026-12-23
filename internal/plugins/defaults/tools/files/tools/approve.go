package tools

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// editRisk is the approval name for file changes.
const editRisk = "file_edit"

// guardedNames lists filenames that always require approval when file approval is enabled.
var guardedNames = []string{".env", ".env.local", ".env.production", "id_rsa", "id_ed25519"}

// trial records planned changes from a dry run: touched paths in order, plus before/after read results (nil when missing or deleted).
type trial struct {
	order         []string
	before, after map[string]*readResult
}

// tried executes work in dry-run mode and returns the planned changes.
func (o *ops) tried(work func()) *trial {
	o.trial = &trial{before: map[string]*readResult{}, after: map[string]*readResult{}}
	defer func() { o.trial = nil }()
	work()
	return o.trial
}

// found reads a file from storage and computes its SHA-256 digest for non-text files, returning nil if missing.
func (o *ops) found(path string) *readResult {
	held := o.readDisk(path)
	if held.NotFound {
		return nil
	}
	if held.sha256 == "" {
		held.sha256 = o.diskSha(path)
	}
	return held
}

// holding returns a synthetic readResult for content written during a dry run.
func holding(content string) *readResult {
	return &readResult{Content: content, FileSize: int64(len(content)), sha256: digest([]byte(content))}
}

// set records the resulting state of path (nil if deleted) and captures its initial on-disk state on first access.
func (t *trial) set(o *ops, path string, after *readResult) {
	if _, reached := t.after[path]; !reached {
		t.order = append(t.order, path)
		t.before[path] = o.found(path)
	}
	t.after[path] = after
}

// read returns the current dry-run state for path, or false if the call has not touched it.
func (t *trial) read(path string) (*readResult, bool) {
	after, reached := t.after[path]
	switch {
	case !reached:
		return nil, false
	case after == nil:
		return &readResult{Error: notFound + path, NotFound: true}, true
	}
	held := *after
	return &held, true
}

// same reports whether two read results represent identical content (nil means missing; non-text files compare by SHA-256).
func same(a, b *readResult) bool {
	switch {
	case a == nil || b == nil:
		return a == b
	case textual(a) && textual(b):
		return a.Content == b.Content
	}
	return a.sha256 != "" && a.sha256 == b.sha256
}

// textual reports whether r is a readable text result.
func textual(r *readResult) bool {
	return r.Error == "" && !r.IsBinary
}

// shownText formats a readResult for diff display, returning a summary for binary/unreadable files or nil if missing.
func shownText(r *readResult) *string {
	if r == nil {
		return nil
	}
	if textual(r) {
		return &r.Content
	}
	text := "(a " + strs.Size(float64(r.FileSize)) + " binary file)"
	switch {
	case r.IsImage:
		text = "(a " + strs.Size(float64(r.FileSize)) + " image)"
	case !r.IsBinary:
		text = "(a file that could not be read: " + r.Error + ")"
	}
	return &text
}

// edits returns the non-trivial edits recorded during the dry run.
func (t *trial) edits() []tools.Edit {
	var out []tools.Edit
	for _, path := range t.order {
		before, after := t.before[path], t.after[path]
		if same(before, after) {
			continue
		}
		out = append(out, tools.Edit{Path: path, Before: shownText(before), After: shownText(after)})
	}
	return out
}

// changed returns display paths for files modified on disk since the dry run, or nil if all match.
func (t *trial) changed(o *ops) []string {
	var out []string
	for _, path := range t.order {
		if !same(t.before[path], o.found(path)) {
			out = append(out, o.shown(path))
		}
	}
	return out
}

// starting notifies Starter registrants right before the first file mutation, after approval checks pass.
// Dry runs and bound backends (such as the user's own computer) do not modify local host files, so they skip notification.
func (o *ops) starting() {
	if o.trial == nil && o.call != nil && (o.lease == nil || !o.lease.Backend.Bound) {
		o.call.Starting(o.ctx)
	}
}

// asking reports whether edit approval prompts are enabled for this session.
func (o *ops) asking() bool {
	switch o.cfg.GetString(toolsconfig.EditApproval) {
	case toolsconfig.EditsAsk, toolsconfig.EditsWorkspace, toolsconfig.EditsSession:
		return true
	}
	return false
}

// guarded reports whether modifying path always requires approval (.git, .ssh, or sensitive filenames in guardedNames).
func guarded(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if lower := strings.ToLower(part); lower == ".git" || lower == ".ssh" {
			return true
		}
	}
	return slices.Contains(guardedNames, strings.ToLower(parts[len(parts)-1]))
}

// writableRoots returns the configured writable directories, the profile scratch directory, and the active session working directory.
func (o *ops) writableRoots() []string {
	roots := append(o.safeRoots(), o.scratchDir())
	if o.call != nil && o.call.Env != nil {
		folder := o.base
		if cwd := o.call.Env.Cwd; cwd != "" && o.lease != nil {
			folder = o.lease.Folder(cwd)
		}
		roots = append(roots, folder)
	}
	return roots
}

// workspace reports whether path lies within any directory in writableRoots.
func (o *ops) workspace(path string) bool {
	roots := o.writableRoots()
	target := o.canonical(path)
	for _, root := range roots {
		if root == "" {
			continue
		}
		if _, under := relativeTo(target, o.canonical(root)); under {
			return true
		}
	}
	return false
}

// asks reports whether the planned edits require user approval under the current EditApproval policy.
func (o *ops) asks(edits []tools.Edit) bool {
	switch o.cfg.GetString(toolsconfig.EditApproval) {
	case toolsconfig.EditsAsk:
		return true
	case toolsconfig.EditsWorkspace:
		return slices.ContainsFunc(edits, func(e tools.Edit) bool { return guarded(e.Path) || !o.workspace(e.Path) })
	case toolsconfig.EditsSession:
		return slices.ContainsFunc(edits, func(e tools.Edit) bool { return guarded(e.Path) })
	}
	return false
}

// shown returns path relative to o.base when inside it, or the full path otherwise.
func (o *ops) shown(path string) string {
	if rel, under := relativeTo(path, o.base); under && rel != "" {
		return rel
	}
	return path
}

// proposal formats a single edit as a unified diff or deletion header.
func (o *ops) proposal(edit tools.Edit) string {
	name := o.shown(edit.Path)
	switch {
	case edit.Before == nil:
		return created(name, *edit.After)
	case edit.After == nil:
		if text := fileDiff(name, *edit.Before, nil); text != "" {
			return text
		}
		return "# Deleted: " + name
	}
	return diff.Files(*edit.Before, *edit.After, name)
}

// approveEdits prompts the user once for all planned edits when required by policy, returning an empty string if approved.
func (o *ops) approveEdits(planned *trial) string {
	if planned == nil {
		return ""
	}
	edits := planned.edits()
	if len(edits) == 0 || !o.asks(edits) {
		return ""
	}
	names := make([]string, len(edits))
	parts := make([]string, len(edits))
	for i, edit := range edits {
		names[i] = o.shown(edit.Path)
		parts[i] = strings.TrimRight(o.proposal(edit), "\n")
	}
	targets := strs.And(names)
	description := "The agent wants to change " + targets + "."
	unanswered := "BLOCKED: this session requires approval before modifying " + targets + ", and no approval handler is available" +
		". The file was NOT modified. Do NOT retry it or attempt the same edit via another path (terminal, execute_code, etc.)."
	if o.cfg.GetString(toolsconfig.EditApproval) == toolsconfig.EditsWorkspace {
		// Workspace-scoped approval only prompts outside writable roots, so identify that boundary in the denial message.
		if at := slices.IndexFunc(edits, func(e tools.Edit) bool { return !guarded(e.Path) && !o.workspace(e.Path) }); at >= 0 {
			unanswered = "BLOCKED: " + o.shown(edits[at].Path) + " is outside this job's Writable folders."
		}
	}
	if o.call.Env.Gate == nil {
		return unanswered
	}
	err := o.call.Env.Gate(o.ctx, tools.Gate{Key: editRisk, Description: description, Target: strings.Join(parts, "\n\n"), Strict: true,
		Unanswered: unanswered, Edits: edits})
	if err == nil {
		// Guard against concurrent disk edits made while waiting for user approval.
		if changed := planned.changed(o); len(changed) > 0 {
			return "BLOCKED: " + strs.And(changed) + " changed on disk during the approval prompt, invalidating the reviewed diff. " +
				"No file was modified. Re-read the file and retry the edit."
		}
		return ""
	}
	why := "could not be approved (" + err.Error() + ")."
	if refusal, ok := errors.AsType[*tools.Refusal](err); ok {
		switch {
		case refusal.Outcome == "timeout":
			why = "was not approved: the approval prompt timed out without a user response. Silence is not consent."
		case refusal.Outcome == "denied" && refusal.Reason != "":
			why = "was denied by the user (their reason: " + strings.TrimSpace(refusal.Reason) + ")."
		case refusal.Outcome == "denied":
			why = "was denied by the user."
		case refusal.Outcome == "blocked":
			return cmp.Or(refusal.Message, unanswered)
		}
	}
	noun := "file was"
	if len(edits) > 1 {
		noun = "files were"
	}
	return "BLOCKED: the change to " + targets + " " + why + " The " + noun + " NOT modified. Do NOT retry it or attempt the same edit via " +
		"another path (terminal, execute_code, etc.)."
}
