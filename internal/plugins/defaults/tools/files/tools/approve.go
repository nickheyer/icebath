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

// Name the answer to a change of a file is asked under
const editRisk = "file_edit"

// Names of files a change to which is asked about whenever changes are asked about at all, wherever the file is: the keys and the values
// programs are started with
var guardedNames = strs.Set(".env", ".env.local", ".env.production", "id_rsa", "id_ed25519")

// What a call would change, gathered by running it with nothing written: the files it touches in the order it reaches them, and each as
// a read finds it before the call reached it and as the call would leave it, nil for a file that is not there and for one that goes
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

// A file as a read finds it where the files are kept, with the sha256 of its exact bytes for one that holds no text too; nil for one
// that is not there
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

// A file a call writes the text to, as a read finds it then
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

// What the file reads as the call left it so far, false when the call did not reach it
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

// Whether a file reads the same as another, nil for one that is not there: the same text, or the same bytes for one that holds none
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

// What a file holds as a change to it is shown: its text, or what it is for one that holds no text such as an image; nil for one that is
// not there
func shownText(r *readResult) *string {
	if r == nil {
		return nil
	}
	if textual(r) {
		return &r.Content
	}
	text := "(a file of " + strs.Size(float64(r.FileSize)) + " that is no text)"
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

// The files of the call that changed where they are kept since the call ran with nothing written, such as one a person edited while they
// were asked, as the person is shown them; none when every file is as the call found it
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

// Whether a path names a file a change to which is always asked about: one under a folder of git or of SSH, or one named as the files
// that hold keys are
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

// A file as the person is shown it: under the folder the call works in by its path from there, else by its whole path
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

// Asks before the changes a call would make, where the session's settings say such changes are asked about: the person is shown every
// change of the call in the one prompt and answers for this call alone. Empty when the changes may be made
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
		// What was approved is what was shown, so a file that changed while the person was asked is not written over
		if changed := planned.changed(o); len(changed) > 0 {
			return "BLOCKED: " + strs.And(changed) + " changed while the change was asked about, so what was approved is no longer what would be " +
				"written. No file was modified. Read the file again and make the change anew."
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
