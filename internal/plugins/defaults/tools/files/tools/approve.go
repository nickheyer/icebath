package tools

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// editRisk is the approval name for file changes.
const editRisk = "file_edit"

// guardedNames are the file names that always need approval for a change when changes need approval at all, in any folder: key files
// and the program environment files.
var guardedNames = strs.Set(".env", ".env.local", ".env.production", "id_rsa", "id_ed25519")

// trial records a call's planned changes from a run that does not write anything: the touched files in order, and each file's read
// result before the call reached it and after the call. A missing file and a deleted file are nil.
type trial struct {
	order         []string
	before, after map[string]*readResult
}

// Runs the work with nothing written, and gives what it would change
func (o *ops) tried(work func()) *trial {
	o.trial = &trial{before: map[string]*readResult{}, after: map[string]*readResult{}}
	defer func() { o.trial = nil }()
	work()
	return o.trial
}

// found returns a file's read result in its storage location. A file without text also gets its exact bytes' sha256. A missing file
// returns nil.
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

// holding returns the read result for a file after a call writes the text to it.
func holding(content string) *readResult {
	return &readResult{Content: content, FileSize: int64(len(content)), sha256: digest([]byte(content))}
}

// Keeps what the file reads as from now on, nil once it goes, and what it read as before the call the first time the call reaches it
func (t *trial) set(o *ops, path string, after *readResult) {
	if _, reached := t.after[path]; !reached {
		t.order = append(t.order, path)
		t.before[path] = o.found(path)
	}
	t.after[path] = after
}

// read returns the file's read result in the call's current state, and false when the call did not reach it.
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

// same reports whether two read results match, where nil is a missing file: the same text, or the same bytes for files without text.
func same(a, b *readResult) bool {
	switch {
	case a == nil || b == nil:
		return a == b
	case textual(a) && textual(b):
		return a.Content == b.Content
	}
	return a.sha256 != "" && a.sha256 == b.sha256
}

// Whether a read found text
func textual(r *readResult) bool {
	return r.Error == "" && !r.IsBinary
}

// shownText returns a file's content for the change view: its text, or a description for a file without text such as an image. A
// missing file returns nil.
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
		text = "(an image of " + strs.Size(float64(r.FileSize)) + ")"
	case !r.IsBinary:
		text = "(a file that could not be read: " + r.Error + ")"
	}
	return &text
}

// The changes the call would make, those that change nothing left out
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

// changed returns the call's files that changed in storage after the trial run, such as a file that a user edited during the approval
// prompt, in their shown form. It returns nil when every file matches the trial.
func (t *trial) changed(o *ops) []string {
	var out []string
	for _, path := range t.order {
		if !same(t.before[path], o.found(path)) {
			out = append(out, o.shown(path))
		}
	}
	return out
}

// Whether the session asks about changes to files at all
func (o *ops) asking() bool {
	switch o.cfg.GetString(toolsconfig.EditApproval) {
	case toolsconfig.EditsAsk, toolsconfig.EditsWorkspace, toolsconfig.EditsSession:
		return true
	}
	return false
}

// guarded reports whether a change to the path always needs approval: a path under a git or SSH folder, or a file with a key file name.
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
	return guardedNames[strings.ToLower(parts[len(parts)-1])]
}

// writableRoots returns the Writable folders, the session's folder and the profile's scratch folder.
// The session's folder is seen from where commands run, and is missing for another plugin's write.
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

// workspace reports whether path is inside a folder of writableRoots.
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

// Whether the changes are asked about, by what the session's settings say of changes to files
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

// shown returns a file's display path: relative to the call's working folder when it is under that folder, otherwise its full path.
func (o *ops) shown(path string) string {
	if rel, under := relativeTo(path, o.base); under && rel != "" {
		return rel
	}
	return path
}

// The change to one file as a diff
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

// approveEdits asks before a call's changes when the session's settings require approval. The user sees every change from the call in
// one prompt and answers for this call only. It returns an empty string when the changes are allowed.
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
	unanswered := "BLOCKED: this session asks before changes to files such as this one, and nobody is there to approve the change to " + targets +
		". The file was NOT modified. Do NOT retry it or attempt the same edit via another path (terminal, execute_code, etc.)."
	if o.cfg.GetString(toolsconfig.EditApproval) == toolsconfig.EditsWorkspace {
		// A job's run asks only outside its Writable folders, so the run's record names that limit.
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
		// The approval covers only the shown changes, so a file that changed during the prompt is not overwritten
		if changed := planned.changed(o); len(changed) > 0 {
			return "BLOCKED: " + strs.And(changed) + " changed while the change was asked about, so what was approved is no longer what would be " +
				"written. No file was modified. Read the file again and make the change again."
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
