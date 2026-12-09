package authority

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The operations of the session mutation commands: the name a client sends with each change, and the name its receipt records.
const (
	OperationModel      = "model"
	OperationBranch     = "branch"
	OperationReasoning  = "reasoning"
	OperationWorkspace  = "workspace"
	OperationEditorMCP  = "editor_mcp"
	OperationEditPolicy = "edit_policy"
	OperationCompress   = "compress"
	OperationDelete     = "delete"
	OperationReset      = "reset"
	OperationImport     = "import"
	OperationRewind     = "rewind"
	OperationRename     = "rename"
	OperationArchive    = "archive"
	OperationSidebar    = "sidebar"
)

// Operations returns the fourteen operations. ParseMutation builds one command type for each, and refuses every other name.
func Operations() []string {
	return []string{OperationModel, OperationBranch, OperationReasoning, OperationWorkspace, OperationEditorMCP, OperationEditPolicy,
		OperationCompress, OperationDelete, OperationReset, OperationImport, OperationRewind, OperationRename, OperationArchive,
		OperationSidebar}
}

// GenerationRequired reports whether a mutation with the operation must carry the runtime generation its sender read: delete, rewind,
// reset, branch, model and compress, the changes that a turn starting in between would make wrong.
func GenerationRequired(operation string) bool {
	switch operation {
	case OperationDelete, OperationRewind, OperationReset, OperationBranch, OperationModel, OperationCompress:
		return true
	}
	return false
}

// MetadataFields returns the keys a sidebar command sets besides project_membership: title, which is text, and the archived, hidden,
// pinned and unread flags, which are true or false.
func MetadataFields() []string {
	return []string{"title", "archived", "hidden", "pinned", "unread"}
}

// CompactedPrefix starts the detail of the invalid_params refusal for a rewind whose target user message a compression summarized, and
// CompactedTargetDetail is that whole detail. A client tells this refusal apart from one for a target that is gone by the prefix.
const (
	CompactedPrefix       = "compacted:"
	CompactedTargetDetail = CompactedPrefix + " target user message was summarized when the session was compressed"
)

// The approval policies that an edit_policy command sets for an editor session. A sensitive path, such as a key or an environment
// file, is asked about under every policy.
const (
	// EditAsk asks before each edit
	EditAsk = "ask"
	// EditWorkspaceSession accepts the edits inside the workspace and the temporary folder for the rest of the session
	EditWorkspaceSession = "workspace_session"
	// EditSession accepts every file edit for the rest of the session
	EditSession = "session"
)

// Command is one typed change of a session that a receipted mutation commits. The set is closed: ModelPick, Branch, ReasoningPick,
// Workspace, EditorMCP, EditPolicy, Compress, Delete, Reset, Import, Rewind, Rename, Archive and Sidebar, one for each operation.
// Payload is what the operation sends on the wire, with the fields that are not set left out, and the receipt key and digest are
// computed over it. ParseMutation reads a payload back into the command whose Payload returns it.
type Command interface {
	// Operation returns the operation the command commits.
	Operation() string
	// Payload returns a new copy of the wire payload for the command.
	Payload() map[string]any
	mutation()
}

// ModelPick picks the model of a session, with the provider, the confirmation token of a pick that asks for one, and the reasoning level
// picked with the model. Model is required. Provider, Confirm and Reasoning are sent only when they are not empty. Every value sent
// keeps a character after trimming, and Reasoning is a level that ReasoningPick takes.
type ModelPick struct {
	Model, Provider, Confirm, Reasoning string
}

// Operation returns model.
func (ModelPick) Operation() string { return OperationModel }

// Payload returns model, and provider, confirm and reasoning when they are set.
func (c ModelPick) Payload() map[string]any {
	payload := map[string]any{"model": c.Model}
	if c.Provider != "" {
		payload["provider"] = c.Provider
	}
	if c.Confirm != "" {
		payload["confirm"] = c.Confirm
	}
	if c.Reasoning != "" {
		payload["reasoning"] = c.Reasoning
	}
	return payload
}

func (ModelPick) mutation() {}

// Branch copies the active transcript of a local conversation into a new local conversation with its own route and its own copy of the
// launch settings. Through is the id of the last active message the copy takes, where zero takes every active message. Title names the
// copy, where nil or an empty title gives it the next title of its lineage. Fingerprint identifies the editor MCP servers that the
// process running the session prepared for the copy, where nil sends none.
type Branch struct {
	Title       *string
	Through     int64
	Fingerprint *string
}

// Operation returns branch.
func (Branch) Operation() string { return OperationBranch }

// Payload returns title, through_message_id and mcp_servers, each when it is set, with the fingerprint inside mcp_servers.
func (c Branch) Payload() map[string]any {
	payload := map[string]any{}
	if c.Title != nil {
		payload["title"] = *c.Title
	}
	if c.Through != 0 {
		payload["through_message_id"] = c.Through
	}
	if c.Fingerprint != nil {
		payload["mcp_servers"] = map[string]any{"fingerprint": *c.Fingerprint}
	}
	return payload
}

func (Branch) mutation() {}

// ReasoningPick picks the reasoning level of a session. A level is none, false, disabled or off, which turn reasoning off, or minimal,
// low, medium, high, xhigh, max or ultra, in any letter case and with spaces around it. A nil Effort returns the session to the level
// its profile sets.
type ReasoningPick struct {
	Effort *string
}

// Operation returns reasoning.
func (ReasoningPick) Operation() string { return OperationReasoning }

// Payload returns effort, which is null for a nil Effort.
func (c ReasoningPick) Payload() map[string]any {
	if c.Effort == nil {
		return map[string]any{"effort": nil}
	}
	return map[string]any{"effort": *c.Effort}
}

func (ReasoningPick) mutation() {}

// Workspace moves a conversation, its sessions and its launch settings to the folder Cwd, which keeps a character after trimming.
type Workspace struct {
	Cwd string
}

// Operation returns workspace.
func (Workspace) Operation() string { return OperationWorkspace }

// Payload returns cwd.
func (c Workspace) Payload() map[string]any { return map[string]any{"cwd": c.Cwd} }

func (Workspace) mutation() {}

// EditorMCP sets the editor MCP servers of a session. The process that runs the session prepares the servers, and the command names them
// by the fingerprint of their selection.
type EditorMCP struct {
	Fingerprint string
}

// Operation returns editor_mcp.
func (EditorMCP) Operation() string { return OperationEditorMCP }

// Payload returns mcp_servers with the fingerprint inside.
func (c EditorMCP) Payload() map[string]any {
	return map[string]any{"mcp_servers": map[string]any{"fingerprint": c.Fingerprint}}
}

func (EditorMCP) mutation() {}

// EditPolicy sets the edit approval policy of an editor session to EditAsk, EditWorkspaceSession or EditSession.
type EditPolicy struct {
	Policy string
}

// Operation returns edit_policy.
func (EditPolicy) Operation() string { return OperationEditPolicy }

// Payload returns policy.
func (c EditPolicy) Payload() map[string]any { return map[string]any{"policy": c.Policy} }

func (EditPolicy) mutation() {}

// Compress commits a summary that the process running the session prepared. Focus is the topic the summary keeps in view, Preview asks
// what a summary would take without committing one, Partial summarizes the older part of the transcript only, and KeepLast is how many
// of the newest messages a partial summary leaves whole. Each is sent only when set, where a zero KeepLast is not set, and KeepLast is
// valid only with Partial set to true.
type Compress struct {
	Focus    *string
	Preview  *bool
	Partial  *bool
	KeepLast int64
}

// Operation returns compress.
func (Compress) Operation() string { return OperationCompress }

// Payload returns focus, preview, partial and keep_last, each when it is set.
func (c Compress) Payload() map[string]any {
	payload := map[string]any{}
	if c.Focus != nil {
		payload["focus"] = *c.Focus
	}
	if c.Preview != nil {
		payload["preview"] = *c.Preview
	}
	if c.Partial != nil {
		payload["partial"] = *c.Partial
	}
	if c.KeepLast != 0 {
		payload["keep_last"] = c.KeepLast
	}
	return payload
}

func (Compress) mutation() {}

// Delete retires a session and every session of its conversation. With KeepPinned set to true, the delete refuses session_pinned in its
// own write when any session it would remove is pinned, also one the caller never listed, so a clean-up that covers unpinned chats only
// deletes nothing of a pinned one. A nil KeepPinned is not sent, and a KeepPinned set to false is sent and deletes the way nil does.
type Delete struct {
	KeepPinned *bool
}

// Operation returns delete.
func (Delete) Operation() string { return OperationDelete }

// Payload returns keep_pinned when it is set, and an empty object otherwise.
func (c Delete) Payload() map[string]any {
	if c.KeepPinned == nil {
		return map[string]any{}
	}
	return map[string]any{"keep_pinned": *c.KeepPinned}
}

func (Delete) mutation() {}

// Reset starts a new session for a local conversation, and the conversation sends its next messages there.
type Reset struct{}

// Operation returns reset.
func (Reset) Operation() string { return OperationReset }

// Payload returns an empty object.
func (Reset) Payload() map[string]any { return map[string]any{} }

func (Reset) mutation() {}

// Import imports sessions with their messages from an export. Sessions holds the export entries, each a JSON object, and the first entry
// is the session the mutation names. A parent session outside the import is linked only when its history control names the owner of
// the imported session under the owner rule of the mutation, and any other parent is detached.
type Import struct {
	Sessions []any
}

// Operation returns import.
func (Import) Operation() string { return OperationImport }

// Payload returns sessions.
func (c Import) Payload() map[string]any { return map[string]any{"sessions": slices.Clone(c.Sessions)} }

func (Import) mutation() {}

// Rewind takes back a transcript from the user message with id Target, which is an active user message of the current transcript of
// the session. PreserveHandoff keeps the compaction handoff that the target carries, where nil is not sent. The receipt holds the target
// message with the prompt the user typed, also when the stored message holds the notice that stands in for a withheld prompt.
type Rewind struct {
	Target          int64
	PreserveHandoff *bool
}

// Operation returns rewind.
func (Rewind) Operation() string { return OperationRewind }

// Payload returns target_message_id, and preserve_compaction_handoff when it is set.
func (c Rewind) Payload() map[string]any {
	payload := map[string]any{"target_message_id": c.Target}
	if c.PreserveHandoff != nil {
		payload["preserve_compaction_handoff"] = *c.PreserveHandoff
	}
	return payload
}

func (Rewind) mutation() {}

// Rename sets the title a user gave a conversation. The title goes on the live tip of the compression chain of the session the mutation
// names, and the commit moves the revision of every session of that chain and of a session the title was taken from. A title that is
// empty once cleaned clears the title of every session of the chain, and the receipt holds the title of the tip.
type Rename struct {
	Title string
}

// Operation returns rename.
func (Rename) Operation() string { return OperationRename }

// Payload returns title.
func (c Rename) Payload() map[string]any { return map[string]any{"title": c.Title} }

func (Rename) mutation() {}

// Archive archives every session of the compression chain of a conversation, and restores them when Archived is false.
type Archive struct {
	Archived bool
}

// Operation returns archive.
func (Archive) Operation() string { return OperationArchive }

// Payload returns archived.
func (c Archive) Payload() map[string]any { return map[string]any{"archived": c.Archived} }

func (Archive) mutation() {}

// Sidebar sets what the session list shows for a conversation: its title, its archived, hidden, pinned and unread flags, and its project.
// Each is sent only when set, and a sidebar command sets at least one. The flags cover every session of the compression chain and move
// the revision of each, the title is written the way Rename writes it, and pinning leaves the hidden flag as it is.
type Sidebar struct {
	Title                            *string
	Archived, Hidden, Pinned, Unread *bool
	Project                          *ProjectMembership
}

// Operation returns sidebar.
func (Sidebar) Operation() string { return OperationSidebar }

// Payload returns title, archived, hidden, pinned, unread and project_membership, each when it is set.
func (c Sidebar) Payload() map[string]any {
	payload := map[string]any{}
	if c.Title != nil {
		payload["title"] = *c.Title
	}
	for _, field := range []struct {
		key  string
		flag *bool
	}{{"archived", c.Archived}, {"hidden", c.Hidden}, {"pinned", c.Pinned}, {"unread", c.Unread}} {
		if field.flag != nil {
			payload[field.key] = *field.flag
		}
	}
	if c.Project != nil {
		payload["project_membership"] = c.Project.Wire()
	}
	return payload
}

func (Sidebar) mutation() {}

// The states of a ProjectMembership.
const (
	// ProjectAssigned files the session under the project it names
	ProjectAssigned = "assigned"
	// ProjectDetached files the session under no project, also when its folder belongs to one
	ProjectDetached = "detached"
	// ProjectAuto files the session under the project its folder belongs to
	ProjectAuto = "auto"
)

// ProjectMax caps the characters of the project id an assigned membership names.
const ProjectMax = 256

// ProjectMembership changes the project a session is filed under. State is ProjectAssigned, ProjectDetached or ProjectAuto. Project is
// the project id of an assigned membership, which keeps a character after trimming and has at most 256 characters, and it is empty for
// the other two states.
type ProjectMembership struct {
	State   string
	Project string
}

// Check returns nil for a valid membership, and an invalid_params refusal for project_membership otherwise.
func (m ProjectMembership) Check() error {
	switch m.State {
	case ProjectAssigned:
		switch {
		case jsonx.PyStrip(m.Project) == "":
			return cmdRefuse("project_membership", "an assigned project membership names no project")
		case cmdChars(m.Project) > ProjectMax:
			return cmdRefuse("project_membership", "the project id is longer than 256 characters")
		}
		return nil
	case ProjectDetached, ProjectAuto:
		if m.Project != "" {
			return cmdRefuse("project_membership", "only an assigned project membership names a project")
		}
		return nil
	}
	return cmdRefuse("project_membership", "the project membership state is not assigned, detached or auto")
}

// Wire returns the membership the way a payload sends it: state and project_id for an assigned membership, and state alone otherwise.
func (m ProjectMembership) Wire() map[string]any {
	if m.State == ProjectAssigned {
		return map[string]any{"state": m.State, "project_id": m.Project}
	}
	return map[string]any{"state": m.State}
}

// Stored returns the value the project_id column of the session takes: the project of an assigned membership, an empty text for a
// detached one, and nil for an automatic one, which leaves the project to the folder.
func (m ProjectMembership) Stored() *string {
	switch m.State {
	case ProjectAssigned:
		return new(m.Project)
	case ProjectDetached:
		return new("")
	}
	return nil
}

// ParseProjectMembership reads the project_membership value of a payload. An assigned membership has exactly the keys state and
// project_id, with project_id text, and a detached or automatic one has the key state alone. A ProjectMembership, or a pointer to one,
// comes back as it is once Check passes. Every other value is an invalid_params refusal for project_membership.
func ParseProjectMembership(value any) (ProjectMembership, error) {
	switch given := value.(type) {
	case ProjectMembership:
		if err := given.Check(); err != nil {
			return ProjectMembership{}, err
		}
		return given, nil
	case *ProjectMembership:
		if given != nil {
			return ParseProjectMembership(*given)
		}
	}
	keys, get, ok := jsonObject(value)
	if !ok {
		return ProjectMembership{}, cmdRefuse("project_membership", "the project membership is not a JSON object")
	}
	fields := cmdFields{keys: keys, get: get}
	state, _ := cmdText(fields.value("state"))
	switch state {
	case ProjectAssigned:
		project, text := cmdText(fields.value("project_id"))
		if _, mismatch := fields.mismatch("state", "project_id"); mismatch || !text {
			return ProjectMembership{}, cmdRefuse("project_membership", "an assigned project membership has state and a project_id text")
		}
		membership := ProjectMembership{State: ProjectAssigned, Project: project}
		if err := membership.Check(); err != nil {
			return ProjectMembership{}, err
		}
		return membership, nil
	case ProjectDetached, ProjectAuto:
		if _, mismatch := fields.mismatch("state"); mismatch {
			return ProjectMembership{}, cmdRefuse("project_membership", "a detached or automatic project membership has state alone")
		}
		return ProjectMembership{State: state}, nil
	}
	return ProjectMembership{}, cmdRefuse("project_membership", "the project membership state is not assigned, detached or auto")
}

// ParseMutation reads the payload of an operation into its command, and refuses as invalid_params an operation that is not one of
// Operations and a payload that is not a JSON object or breaks the rule of the operation, naming the key at fault. A JSON object is a
// *jsonx.Object, or a Go map with string keys behind any pointers. Text is a JSON string, a flag is true or false, and an id or a count
// is a JSON int within the 64-bit range: true, 1.0 and a json.Number with a fraction or an exponent are not ints. The rules:
//
//   - model: model, with any of provider, confirm and reasoning, each text that keeps a character after trimming, where reasoning is a
//     level of ReasoningPick
//   - branch: any of title (text), through_message_id (an id above zero) and mcp_servers (an object with a fingerprint text and nothing
//     else)
//   - reasoning: effort alone, null or a level
//   - workspace: cwd alone, text that keeps a character after trimming
//   - editor_mcp: mcp_servers alone, an object with a fingerprint text and nothing else
//   - edit_policy: policy alone, ask, workspace_session or session
//   - compress: any of focus (text), preview (a flag), partial (a flag) and keep_last (a count of at least 1, sent only with partial
//     true)
//   - delete: nothing, or keep_pinned alone as a flag
//   - reset: nothing
//   - import: sessions alone, a list of JSON objects
//   - rewind: target_message_id (an id above zero), with preserve_compaction_handoff as a flag or not at all
//   - rename: title alone, text
//   - archive: archived alone, a flag
//   - sidebar: at least one of title (text), archived, hidden, pinned and unread (flags) and project_membership (ParseProjectMembership)
func ParseMutation(operation string, payload any) (Command, error) {
	keys, get, ok := jsonObject(payload)
	if !ok {
		return nil, cmdRefuse("payload", "the payload is not a JSON object")
	}
	fields := cmdFields{keys: keys, get: get}
	switch operation {
	case OperationModel:
		return fields.model()
	case OperationBranch:
		return fields.branch()
	case OperationReasoning:
		return fields.reasoning()
	case OperationWorkspace:
		return fields.workspace()
	case OperationEditorMCP:
		return fields.editorMCP()
	case OperationEditPolicy:
		return fields.editPolicy()
	case OperationCompress:
		return fields.compress()
	case OperationDelete:
		return fields.deletion()
	case OperationReset:
		return fields.reset()
	case OperationImport:
		return fields.imported()
	case OperationRewind:
		return fields.rewind()
	case OperationRename:
		return fields.rename()
	case OperationArchive:
		return fields.archive()
	case OperationSidebar:
		return fields.sidebar()
	}
	return nil, cmdRefuse("operation", "no session change has this name")
}

// MutationKey returns the receipt key and the digest of a mutation request. The key is the fingerprint of the principal and the request
// id over the session, so the same identity finds the same receipt. The digest is the fingerprint of the operation, the payload, the
// expected revision and, when it is set, the expected generation over the session, so an exact retry carries the receipt's digest and
// a request id reused for another change carries another. Refusals are the refusals from Fingerprint, and MutationKey checks no
// identity text: ReceiptKey and ChatPickKey do.
func MutationKey(principal Principal, session, request, operation string, payload any, revision Revision,
	generation *Generation) (key, digest string, err error) {
	key, err = Fingerprint(session, map[string]any{"principal": principal, "request": request})
	if err != nil {
		return "", "", err
	}
	change := map[string]any{"operation": operation, "payload": payload, "expected_revision": revision}
	if generation != nil {
		change["expected_generation"] = *generation
	}
	digest, err = Fingerprint(session, change)
	if err != nil {
		return "", "", err
	}
	return key, digest, nil
}

// ReceiptKey returns the key of the mutation receipt for a principal, a session and a request id, the key MutationKey returns, once each
// is an identity text. An invalid one is an invalid_params refusal for principal_id, session_id or request_id. A lookup of a receipt by
// its identity alone, whatever its digest, reads this key.
func ReceiptKey(principal Principal, session, request string) (string, error) {
	if err := mutationIdentity(principal, session, request); err != nil {
		return "", err
	}
	return Fingerprint(session, map[string]any{"principal": principal, "request": request})
}

// ChatPick is a pick that a viewer makes on a chat app, such as a model from the model menu of a chat, named as the mutation request
// its receipt records. Revision and Generation are the runtime revision and generation of the session the viewer read.
type ChatPick struct {
	Request    string
	Operation  string
	Payload    map[string]any
	Revision   Revision
	Generation Generation
}

// ChatPickKey returns the receipt key and the digest of a chat pick on a session, as MutationKey computes them with both fences. Before
// that it refuses as invalid_params, in this order: a principal, session or request id that is not an identity text, an expected
// revision or generation below zero, and a payload that has no canonical JSON form.
func ChatPickKey(principal Principal, session string, pick ChatPick) (key, digest string, err error) {
	if err := mutationIdentity(principal, session, pick.Request); err != nil {
		return "", "", err
	}
	if err := pick.Revision.Expected(); err != nil {
		return "", "", err
	}
	if err := pick.Generation.Expected(); err != nil {
		return "", "", err
	}
	if _, err := CanonicalObject(pick.Payload); err != nil {
		return "", "", err
	}
	return MutationKey(principal, session, pick.Request, pick.Operation, pick.Payload, pick.Revision, &pick.Generation)
}

// mutationIdentity checks the principal, the session and the request id that name a mutation receipt, in that order
func mutationIdentity(principal Principal, session, request string) error {
	if err := principal.Check(); err != nil {
		return err
	}
	if err := Identity("session_id", session); err != nil {
		return err
	}
	return Identity("request_id", request)
}

// reasoningOff returns the levels that turn reasoning off, and reasoningEfforts returns the efforts, least first. Together they are the
// words that a reasoning setting of icebath reads
func reasoningOff() []string { return []string{"none", "false", "disabled", "off"} }

func reasoningEfforts() []string {
	return []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra"}
}

// reasoningLevel reports whether value names a level once it is trimmed and in lower case. The capital I with a dot lowers to an i and a
// combining dot first, the way Python lowers it, so that letter never reads as a plain i
func reasoningLevel(value string) bool {
	level := strings.ToLower(strings.ReplaceAll(jsonx.PyStrip(value), "İ", "i̇"))
	return slices.Contains(reasoningOff(), level) || slices.Contains(reasoningEfforts(), level)
}

// cmdRefuse returns the invalid_params refusal for a mutation command, naming the field at fault and why
func cmdRefuse(field, detail string) error {
	return fault.Refuse(fault.ReasonInvalidParams, field, detail)
}

// cmdFields is a payload object that ParseMutation reads: its keys and the value at each key
type cmdFields struct {
	keys []string
	get  func(string) (any, bool)
}

// has reports whether the payload has the key
func (f cmdFields) has(key string) bool {
	_, ok := f.get(key)
	return ok
}

// value returns the value at the key, and nil when the payload has none
func (f cmdFields) value(key string) any {
	value, _ := f.get(key)
	return value
}

// stray returns the first key of the payload that is not one of names, and false when every key is one of them
func (f cmdFields) stray(names ...string) (string, bool) {
	for _, key := range f.keys {
		if !slices.Contains(names, key) {
			return key, true
		}
	}
	return "", false
}

// mismatch returns the first key of the payload that is not one of names, or else the first of names that the payload lacks, and false
// when the payload has exactly the keys names
func (f cmdFields) mismatch(names ...string) (string, bool) {
	if key, ok := f.stray(names...); ok {
		return key, true
	}
	for _, name := range names {
		if !f.has(name) {
			return name, true
		}
	}
	return "", false
}

// only refuses a payload that does not have exactly the keys names, naming the first key at fault
func (f cmdFields) only(operation string, names ...string) error {
	if key, ok := f.mismatch(names...); ok {
		return cmdRefuse(key, "the "+operation+" change takes "+strings.Join(names, " and ")+" and nothing else")
	}
	return nil
}

// within refuses a payload with a key that is not one of names, naming that key
func (f cmdFields) within(operation string, names ...string) error {
	if key, ok := f.stray(names...); ok {
		return cmdRefuse(key, "the "+operation+" change takes no such field")
	}
	return nil
}

// text returns the text at the key, refusing any other value
func (f cmdFields) text(key string) (string, error) {
	text, ok := cmdText(f.value(key))
	if !ok {
		return "", cmdRefuse(key, "the value is not text")
	}
	return text, nil
}

// filled returns the text at the key, refusing any other value and text that is empty once trimmed
func (f cmdFields) filled(key string) (string, error) {
	text, ok := cmdText(f.value(key))
	if !ok || jsonx.PyStrip(text) == "" {
		return "", cmdRefuse(key, "the value is not text with a character other than space")
	}
	return text, nil
}

// flag returns the flag at the key, refusing any value but true and false
func (f cmdFields) flag(key string) (*bool, error) {
	flag, ok := cmdFlag(f.value(key))
	if !ok {
		return nil, cmdRefuse(key, "the value is not true or false")
	}
	return &flag, nil
}

// id returns the id at the key, refusing any value but an int from 1 to the top of the 64-bit range
func (f cmdFields) id(key string) (int64, error) {
	id, ok := cmdCount(f.value(key))
	if !ok || id < 1 {
		return 0, cmdRefuse(key, "the value is not a message id")
	}
	return id, nil
}

// fingerprint returns the fingerprint at the key, refusing any value but an object with a fingerprint text and nothing else
func (f cmdFields) fingerprint(key string) (string, error) {
	keys, get, ok := jsonObject(f.value(key))
	if ok {
		inner := cmdFields{keys: keys, get: get}
		if _, mismatch := inner.mismatch("fingerprint"); !mismatch {
			if text, ok := cmdText(inner.value("fingerprint")); ok {
				return text, nil
			}
		}
	}
	return "", cmdRefuse(key, "the value is not an object with a fingerprint text and nothing else")
}

func (f cmdFields) model() (Command, error) {
	if !f.has("model") {
		return nil, cmdRefuse("model", "a model change names no model")
	}
	if err := f.within(OperationModel, "model", "provider", "confirm", "reasoning"); err != nil {
		return nil, err
	}
	var pick ModelPick
	for _, key := range f.keys {
		text, err := f.filled(key)
		if err != nil {
			return nil, err
		}
		switch key {
		case "model":
			pick.Model = text
		case "provider":
			pick.Provider = text
		case "confirm":
			pick.Confirm = text
		case "reasoning":
			if !reasoningLevel(text) {
				return nil, cmdRefuse(key, "the value is not a reasoning level")
			}
			pick.Reasoning = text
		}
	}
	return pick, nil
}

func (f cmdFields) branch() (Command, error) {
	if err := f.within(OperationBranch, "title", "through_message_id", "mcp_servers"); err != nil {
		return nil, err
	}
	var branch Branch
	if f.has("mcp_servers") {
		fingerprint, err := f.fingerprint("mcp_servers")
		if err != nil {
			return nil, err
		}
		branch.Fingerprint = &fingerprint
	}
	if f.has("title") {
		title, err := f.text("title")
		if err != nil {
			return nil, err
		}
		branch.Title = &title
	}
	if f.has("through_message_id") {
		through, err := f.id("through_message_id")
		if err != nil {
			return nil, err
		}
		branch.Through = through
	}
	return branch, nil
}

func (f cmdFields) reasoning() (Command, error) {
	if err := f.only(OperationReasoning, "effort"); err != nil {
		return nil, err
	}
	effort := f.value("effort")
	if jsonx.KindOf(effort) == jsonx.KindNone {
		return ReasoningPick{}, nil
	}
	level, ok := cmdText(effort)
	if !ok || !reasoningLevel(level) {
		return nil, cmdRefuse("effort", "the value is not null or a reasoning level")
	}
	return ReasoningPick{Effort: &level}, nil
}

func (f cmdFields) workspace() (Command, error) {
	if err := f.only(OperationWorkspace, "cwd"); err != nil {
		return nil, err
	}
	cwd, err := f.filled("cwd")
	if err != nil {
		return nil, err
	}
	return Workspace{Cwd: cwd}, nil
}

func (f cmdFields) editorMCP() (Command, error) {
	if err := f.only(OperationEditorMCP, "mcp_servers"); err != nil {
		return nil, err
	}
	fingerprint, err := f.fingerprint("mcp_servers")
	if err != nil {
		return nil, err
	}
	return EditorMCP{Fingerprint: fingerprint}, nil
}

func (f cmdFields) editPolicy() (Command, error) {
	if err := f.only(OperationEditPolicy, "policy"); err != nil {
		return nil, err
	}
	policy, ok := cmdText(f.value("policy"))
	if !ok || !slices.Contains([]string{EditAsk, EditWorkspaceSession, EditSession}, policy) {
		return nil, cmdRefuse("policy", "the value is not ask, workspace_session or session")
	}
	return EditPolicy{Policy: policy}, nil
}

func (f cmdFields) compress() (Command, error) {
	if err := f.within(OperationCompress, "focus", "preview", "partial", "keep_last"); err != nil {
		return nil, err
	}
	var compress Compress
	if f.has("focus") {
		focus, err := f.text("focus")
		if err != nil {
			return nil, err
		}
		compress.Focus = &focus
	}
	for _, field := range []struct {
		key  string
		slot **bool
	}{{"preview", &compress.Preview}, {"partial", &compress.Partial}} {
		if !f.has(field.key) {
			continue
		}
		flag, err := f.flag(field.key)
		if err != nil {
			return nil, err
		}
		*field.slot = flag
	}
	if f.has("keep_last") {
		count, ok := cmdCount(f.value("keep_last"))
		if !ok {
			return nil, cmdRefuse("keep_last", "the value is not a whole number")
		}
		if compress.Partial == nil || !*compress.Partial || count < 1 {
			return nil, cmdRefuse("keep_last", "keep_last needs partial set to true and a count of at least 1")
		}
		compress.KeepLast = count
	}
	return compress, nil
}

func (f cmdFields) deletion() (Command, error) {
	if err := f.within(OperationDelete, "keep_pinned"); err != nil {
		return nil, err
	}
	if !f.has("keep_pinned") {
		return Delete{}, nil
	}
	keep, err := f.flag("keep_pinned")
	if err != nil {
		return nil, err
	}
	return Delete{KeepPinned: keep}, nil
}

func (f cmdFields) reset() (Command, error) {
	if err := f.within(OperationReset); err != nil {
		return nil, err
	}
	return Reset{}, nil
}

func (f cmdFields) imported() (Command, error) {
	if err := f.only(OperationImport, "sessions"); err != nil {
		return nil, err
	}
	entries, ok := cmdItems(f.value("sessions"))
	if !ok {
		return nil, cmdRefuse("sessions", "the value is not a list")
	}
	for i, entry := range entries {
		if _, _, ok := jsonObject(entry); !ok {
			return nil, cmdRefuse("sessions", "entry "+strconv.Itoa(i)+" is not a JSON object")
		}
	}
	return Import{Sessions: slices.Clone(entries)}, nil
}

func (f cmdFields) rewind() (Command, error) {
	if !f.has("target_message_id") {
		return nil, cmdRefuse("target_message_id", "a rewind change names no target message")
	}
	if err := f.within(OperationRewind, "target_message_id", "preserve_compaction_handoff"); err != nil {
		return nil, err
	}
	target, err := f.id("target_message_id")
	if err != nil {
		return nil, err
	}
	rewind := Rewind{Target: target}
	if f.has("preserve_compaction_handoff") {
		if rewind.PreserveHandoff, err = f.flag("preserve_compaction_handoff"); err != nil {
			return nil, err
		}
	}
	return rewind, nil
}

func (f cmdFields) rename() (Command, error) {
	if err := f.only(OperationRename, "title"); err != nil {
		return nil, err
	}
	title, err := f.text("title")
	if err != nil {
		return nil, err
	}
	return Rename{Title: title}, nil
}

func (f cmdFields) archive() (Command, error) {
	if err := f.only(OperationArchive, "archived"); err != nil {
		return nil, err
	}
	archived, err := f.flag("archived")
	if err != nil {
		return nil, err
	}
	return Archive{Archived: *archived}, nil
}

func (f cmdFields) sidebar() (Command, error) {
	if len(f.keys) == 0 {
		return nil, cmdRefuse("payload", "a sidebar change sets no field")
	}
	if err := f.within(OperationSidebar, append(MetadataFields(), "project_membership")...); err != nil {
		return nil, err
	}
	var sidebar Sidebar
	if f.has("project_membership") {
		membership, err := ParseProjectMembership(f.value("project_membership"))
		if err != nil {
			return nil, err
		}
		sidebar.Project = &membership
	}
	if f.has("title") {
		title, err := f.text("title")
		if err != nil {
			return nil, err
		}
		sidebar.Title = &title
	}
	for _, field := range []struct {
		key  string
		slot **bool
	}{{"archived", &sidebar.Archived}, {"hidden", &sidebar.Hidden}, {"pinned", &sidebar.Pinned}, {"unread", &sidebar.Unread}} {
		if !f.has(field.key) {
			continue
		}
		flag, err := f.flag(field.key)
		if err != nil {
			return nil, err
		}
		*field.slot = flag
	}
	return sidebar, nil
}

// cmdText returns v as text when it is a JSON string
func cmdText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// cmdFlag returns v as a flag when it is true or false, and never for a number
func cmdFlag(v any) (bool, bool) {
	if jsonx.KindOf(v) != jsonx.KindBool {
		return false, false
	}
	n, err := jsonx.PyInt(v)
	if err != nil {
		return false, false
	}
	return n.Sign() != 0, true
}

// cmdCount returns v as a whole number when it is a JSON int within the 64-bit range, and never for a flag or a float
func cmdCount(v any) (int64, bool) {
	if jsonx.KindOf(v) != jsonx.KindInt {
		return 0, false
	}
	n, err := jsonx.PyInt(v)
	if err != nil || !n.IsInt64() {
		return 0, false
	}
	return n.Int64(), true
}

// cmdItems returns the items of v when it is a JSON list: a slice or an array of anything but bytes, behind any pointers
func cmdItems(v any) ([]any, bool) {
	if jsonx.KindOf(v) != jsonx.KindList {
		return nil, false
	}
	if list, ok := v.([]any); ok {
		return list, true
	}
	r := reflect.ValueOf(v)
	for r.Kind() == reflect.Pointer || r.Kind() == reflect.Interface {
		r = r.Elem()
	}
	list := make([]any, r.Len())
	for i := range list {
		list[i] = r.Index(i).Interface()
	}
	return list, true
}

// cmdChars counts the characters of s the way Python counts a str: a lone surrogate in its three-byte form is one character, and so is a
// byte that is not UTF-8
func cmdChars(s string) int {
	count := 0
	for i := 0; i < len(s); count++ {
		if _, ok := surrogate(s[i:]); ok {
			i += 3
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return count
}
