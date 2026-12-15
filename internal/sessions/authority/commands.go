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

// Session mutation operation identifiers sent by clients and stored in mutation receipts.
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

// Operations returns all 14 supported mutation operation names.
func Operations() []string {
	return []string{OperationModel, OperationBranch, OperationReasoning, OperationWorkspace, OperationEditorMCP, OperationEditPolicy,
		OperationCompress, OperationDelete, OperationReset, OperationImport, OperationRewind, OperationRename, OperationArchive,
		OperationSidebar}
}

// GenerationRequired reports whether operation must include expected_generation (delete, rewind, reset, branch, model, compress).
func GenerationRequired(operation string) bool {
	switch operation {
	case OperationDelete, OperationRewind, OperationReset, OperationBranch, OperationModel, OperationCompress:
		return true
	}
	return false
}

// MetadataFields returns the scalar fields modifiable by a sidebar command besides project_membership.
func MetadataFields() []string {
	return []string{"title", "archived", "hidden", "pinned", "unread"}
}

// CompactedPrefix and CompactedTargetDetail identify invalid_params refusals when rewinding to a compressed user message.
const (
	CompactedPrefix       = "compacted:"
	CompactedTargetDetail = CompactedPrefix + " target user message was summarized when the session was compressed"
)

// Approval policies configurable via edit_policy for editor sessions (sensitive paths still prompt).
const (
	// EditAsk prompts before every file edit.
	EditAsk = "ask"
	// EditWorkspaceSession auto-approves edits inside the workspace and temporary directory for the session.
	EditWorkspaceSession = "workspace_session"
	// EditSession auto-approves all file edits for the session.
	EditSession = "session"
)

// Command represents a typed session mutation committed with a receipt.
// Payload returns a wire map omitting unset fields for receipt fingerprinting; ParseMutation reconstructs the Command.
type Command interface {
	// Operation returns the operation name for the command.
	Operation() string
	// Payload returns a fresh wire payload map for the command.
	Payload() map[string]any
	mutation()
}

// ModelPick updates a session's model and optional provider, confirmation token, and reasoning level.
type ModelPick struct {
	Model, Provider, Confirm, Reasoning string
}

// Operation returns OperationModel.
func (ModelPick) Operation() string { return OperationModel }

// Payload returns model plus any non-empty provider, confirm, and reasoning fields.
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

// Branch copies the active transcript (up to Through, or all messages if 0) into a new local conversation with optional Title and MCP Fingerprint.
type Branch struct {
	Title       *string
	Through     int64
	Fingerprint *string
}

// Operation returns OperationBranch.
func (Branch) Operation() string { return OperationBranch }

// Payload returns set fields among title, through_message_id, and mcp_servers.fingerprint.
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

// ReasoningPick sets reasoning effort (none/false/disabled/off or minimal/low/medium/high/xhigh/max/ultra), or nil to inherit profile default.
type ReasoningPick struct {
	Effort *string
}

// Operation returns OperationReasoning.
func (ReasoningPick) Operation() string { return OperationReasoning }

// Payload returns {"effort": *Effort} or {"effort": nil}.
func (c ReasoningPick) Payload() map[string]any {
	if c.Effort == nil {
		return map[string]any{"effort": nil}
	}
	return map[string]any{"effort": *c.Effort}
}

func (ReasoningPick) mutation() {}

// Workspace updates the working directory Cwd across a conversation's sessions and launch settings.
type Workspace struct {
	Cwd string
}

// Operation returns OperationWorkspace.
func (Workspace) Operation() string { return OperationWorkspace }

// Payload returns {"cwd": Cwd}.
func (c Workspace) Payload() map[string]any { return map[string]any{"cwd": c.Cwd} }

func (Workspace) mutation() {}

// EditorMCP updates a session's editor MCP server selection by fingerprint.
type EditorMCP struct {
	Fingerprint string
}

// Operation returns OperationEditorMCP.
func (EditorMCP) Operation() string { return OperationEditorMCP }

// Payload returns {"mcp_servers": {"fingerprint": Fingerprint}}.
func (c EditorMCP) Payload() map[string]any {
	return map[string]any{"mcp_servers": map[string]any{"fingerprint": c.Fingerprint}}
}

func (EditorMCP) mutation() {}

// EditPolicy sets an editor session's edit approval policy (EditAsk, EditWorkspaceSession, or EditSession).
type EditPolicy struct {
	Policy string
}

// Operation returns OperationEditPolicy.
func (EditPolicy) Operation() string { return OperationEditPolicy }

// Payload returns {"policy": Policy}.
func (c EditPolicy) Payload() map[string]any { return map[string]any{"policy": c.Policy} }

func (EditPolicy) mutation() {}

// Compress commits or previews a transcript summary, optionally keeping the newest KeepLast messages intact when Partial is true.
type Compress struct {
	Focus    *string
	Preview  *bool
	Partial  *bool
	KeepLast int64
}

// Operation returns OperationCompress.
func (Compress) Operation() string { return OperationCompress }

// Payload returns set fields among focus, preview, partial, and keep_last.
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

// Delete retires a session and all sessions in its conversation, rejecting with session_pinned if KeepPinned is true and any target is pinned.
type Delete struct {
	KeepPinned *bool
}

// Operation returns OperationDelete.
func (Delete) Operation() string { return OperationDelete }

// Payload returns {"keep_pinned": *KeepPinned} when set, or an empty map.
func (c Delete) Payload() map[string]any {
	if c.KeepPinned == nil {
		return map[string]any{}
	}
	return map[string]any{"keep_pinned": *c.KeepPinned}
}

func (Delete) mutation() {}

// Reset starts a new session for a local conversation.
type Reset struct{}

// Operation returns OperationReset.
func (Reset) Operation() string { return OperationReset }

// Payload returns an empty map.
func (Reset) Payload() map[string]any { return map[string]any{} }

func (Reset) mutation() {}

// Import imports exported session objects, linking the first entry to the named session and attaching compatible external parents.
type Import struct {
	Sessions []any
}

// Operation returns OperationImport.
func (Import) Operation() string { return OperationImport }

// Payload returns {"sessions": ...}.
func (c Import) Payload() map[string]any { return map[string]any{"sessions": slices.Clone(c.Sessions)} }

func (Import) mutation() {}

// Rewind truncates the active transcript back to user message Target, optionally preserving its compaction handoff.
type Rewind struct {
	Target          int64
	PreserveHandoff *bool
}

// Operation returns OperationRewind.
func (Rewind) Operation() string { return OperationRewind }

// Payload returns target_message_id and optional preserve_compaction_handoff.
func (c Rewind) Payload() map[string]any {
	payload := map[string]any{"target_message_id": c.Target}
	if c.PreserveHandoff != nil {
		payload["preserve_compaction_handoff"] = *c.PreserveHandoff
	}
	return payload
}

func (Rewind) mutation() {}

// Rename updates the conversation title across its compression chain (clearing titles when Title is blank after trimming).
type Rename struct {
	Title string
}

// Operation returns OperationRename.
func (Rename) Operation() string { return OperationRename }

// Payload returns {"title": Title}.
func (c Rename) Payload() map[string]any { return map[string]any{"title": c.Title} }

func (Rename) mutation() {}

// Archive sets or clears the archived flag across all sessions in a conversation's compression chain.
type Archive struct {
	Archived bool
}

// Operation returns OperationArchive.
func (Archive) Operation() string { return OperationArchive }

// Payload returns {"archived": Archived}.
func (c Archive) Payload() map[string]any { return map[string]any{"archived": c.Archived} }

func (Archive) mutation() {}

// APISystemPrompt is the model_config key for the HTTP session's instruction override.
const APISystemPrompt = "api_system_prompt"

// Sidebar updates conversation metadata. A session PATCH can also edit the addressed segment's
// system prompt (empty clears it) and end it in the same receipted transaction.
type Sidebar struct {
	Title                            *string
	Archived, Hidden, Pinned, Unread *bool
	Project                          *ProjectMembership
	SystemPrompt                     *string
	EndReason                        string
}

// Operation returns OperationSidebar.
func (Sidebar) Operation() string { return OperationSidebar }

// Payload includes every requested change in the receipt fingerprint.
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
	if c.SystemPrompt != nil {
		payload["system_prompt"] = *c.SystemPrompt
	}
	if c.EndReason != "" {
		payload["end_reason"] = c.EndReason
	}
	return payload
}

func (Sidebar) mutation() {}

// ProjectMembership states.
const (
	// ProjectAssigned explicitly assigns the session to Project.
	ProjectAssigned = "assigned"
	// ProjectDetached clears project assignment even if the workspace directory belongs to a project.
	ProjectDetached = "detached"
	// ProjectAuto resolves project membership automatically from the workspace directory.
	ProjectAuto = "auto"
)

// ProjectMax limits assigned project ID length in characters.
const ProjectMax = 256

// ProjectMembership configures how a session is associated with a project.
type ProjectMembership struct {
	State   string
	Project string
}

// Check validates m and returns invalid_params for project_membership on failure.
func (m ProjectMembership) Check() error {
	switch m.State {
	case ProjectAssigned:
		switch {
		case jsonx.PyStrip(m.Project) == "":
			return cmdRefuse("project_membership", "assigned project membership requires a project_id")
		case cmdChars(m.Project) > ProjectMax:
			return cmdRefuse("project_membership", "project_id exceeds 256 characters")
		}
		return nil
	case ProjectDetached, ProjectAuto:
		if m.Project != "" {
			return cmdRefuse("project_membership", "project_id is only allowed when state is assigned")
		}
		return nil
	}
	return cmdRefuse("project_membership", "project membership state must be assigned, detached, or auto")
}

// Wire returns the wire map for m: {"state": State, "project_id": Project} when assigned, or {"state": State}.
func (m ProjectMembership) Wire() map[string]any {
	if m.State == ProjectAssigned {
		return map[string]any{"state": m.State, "project_id": m.Project}
	}
	return map[string]any{"state": m.State}
}

// Stored returns the database project_id column value: &Project for assigned, &"" for detached, or nil for auto.
func (m ProjectMembership) Stored() *string {
	switch m.State {
	case ProjectAssigned:
		return new(m.Project)
	case ProjectDetached:
		return new("")
	}
	return nil
}

// ParseProjectMembership decodes and validates a project_membership wire value or ProjectMembership struct.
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
		return ProjectMembership{}, cmdRefuse("project_membership", "project_membership must be a JSON object")
	}
	fields := cmdFields{keys: keys, get: get}
	state, _ := cmdText(fields.value("state"))
	switch state {
	case ProjectAssigned:
		project, text := cmdText(fields.value("project_id"))
		if _, mismatch := fields.mismatch("state", "project_id"); mismatch || !text {
			return ProjectMembership{}, cmdRefuse("project_membership", "assigned project membership requires state and string project_id")
		}
		membership := ProjectMembership{State: ProjectAssigned, Project: project}
		if err := membership.Check(); err != nil {
			return ProjectMembership{}, err
		}
		return membership, nil
	case ProjectDetached, ProjectAuto:
		if _, mismatch := fields.mismatch("state"); mismatch {
			return ProjectMembership{}, cmdRefuse("project_membership", "detached or auto project membership allows state only")
		}
		return ProjectMembership{State: state}, nil
	}
	return ProjectMembership{}, cmdRefuse("project_membership", "project membership state must be assigned, detached, or auto")
}

// ParseMutation parses and validates a mutation operation and JSON object payload into its typed Command.
// Unknown operations and schema or type violations return invalid_params naming the offending field.
func ParseMutation(operation string, payload any) (Command, error) {
	keys, get, ok := jsonObject(payload)
	if !ok {
		return nil, cmdRefuse("payload", "payload must be a JSON object")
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
	return nil, cmdRefuse("operation", "unknown session mutation operation")
}

// MutationKey computes the receipt lookup key (from principal, session, request) and request digest (from operation, payload, revision, generation).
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

// ReceiptKey validates principal, session, and request and returns their mutation receipt lookup key.
func ReceiptKey(principal Principal, session, request string) (string, error) {
	if err := mutationIdentity(principal, session, request); err != nil {
		return "", err
	}
	return Fingerprint(session, map[string]any{"principal": principal, "request": request})
}

// ChatPick represents a UI-triggered session pick (such as model selection) fenced by runtime revision and generation.
type ChatPick struct {
	Request    string
	Operation  string
	Payload    map[string]any
	Revision   Revision
	Generation Generation
}

// ChatPickKey validates pick identity, counters, and payload, then returns its receipt key and digest via MutationKey.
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

// mutationIdentity validates principal, session, and request in order.
func mutationIdentity(principal Principal, session, request string) error {
	if err := principal.Check(); err != nil {
		return err
	}
	if err := Identity("session_id", session); err != nil {
		return err
	}
	return Identity("request_id", request)
}

// reasoningOff lists reasoning levels that disable reasoning.
func reasoningOff() []string { return []string{"none", "false", "disabled", "off"} }

// reasoningEfforts lists supported reasoning effort levels in ascending order.
func reasoningEfforts() []string {
	return []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra"}
}

// reasoningLevel reports whether value matches a valid reasoning setting after Python-style stripping and case-folding (matching İ -> i̇).
func reasoningLevel(value string) bool {
	level := strings.ToLower(strings.ReplaceAll(jsonx.PyStrip(value), "İ", "i̇"))
	return slices.Contains(reasoningOff(), level) || slices.Contains(reasoningEfforts(), level)
}

// cmdRefuse builds an invalid_params refusal for field.
func cmdRefuse(field, detail string) error {
	return fault.Refuse(fault.ReasonInvalidParams, field, detail)
}

// cmdFields wraps an object's ordered keys and value lookup for command parsing.
type cmdFields struct {
	keys []string
	get  func(string) (any, bool)
}

// has reports whether key exists in f.
func (f cmdFields) has(key string) bool {
	_, ok := f.get(key)
	return ok
}

// value returns the value at key, or nil if absent.
func (f cmdFields) value(key string) any {
	value, _ := f.get(key)
	return value
}

// stray returns the first key in f not listed in names.
func (f cmdFields) stray(names ...string) (string, bool) {
	for _, key := range f.keys {
		if !slices.Contains(names, key) {
			return key, true
		}
	}
	return "", false
}

// mismatch returns the first unexpected or missing key relative to names.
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

// only requires f to contain exactly the keys in names.
func (f cmdFields) only(operation string, names ...string) error {
	if key, ok := f.mismatch(names...); ok {
		return cmdRefuse(key, operation+" requires "+strings.Join(names, " and ")+" only")
	}
	return nil
}

// within rejects any key in f not listed in names.
func (f cmdFields) within(operation string, names ...string) error {
	if key, ok := f.stray(names...); ok {
		return cmdRefuse(key, operation+" does not allow this field")
	}
	return nil
}

// text extracts a string at key.
func (f cmdFields) text(key string) (string, error) {
	text, ok := cmdText(f.value(key))
	if !ok {
		return "", cmdRefuse(key, "value must be a string")
	}
	return text, nil
}

// filled extracts a non-whitespace string at key.
func (f cmdFields) filled(key string) (string, error) {
	text, ok := cmdText(f.value(key))
	if !ok || jsonx.PyStrip(text) == "" {
		return "", cmdRefuse(key, "value must be a non-blank string")
	}
	return text, nil
}

// flag extracts a boolean at key.
func (f cmdFields) flag(key string) (*bool, error) {
	flag, ok := cmdFlag(f.value(key))
	if !ok {
		return nil, cmdRefuse(key, "value must be a boolean")
	}
	return &flag, nil
}

// id extracts a positive 64-bit integer message ID at key.
func (f cmdFields) id(key string) (int64, error) {
	id, ok := cmdCount(f.value(key))
	if !ok || id < 1 {
		return 0, cmdRefuse(key, "value must be a positive message ID")
	}
	return id, nil
}

// fingerprint extracts an object containing only a string "fingerprint" key.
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
	return "", cmdRefuse(key, "value must be an object with only a string fingerprint")
}

func (f cmdFields) model() (Command, error) {
	if !f.has("model") {
		return nil, cmdRefuse("model", "model mutation requires model")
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
				return nil, cmdRefuse(key, "invalid reasoning level")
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
		return nil, cmdRefuse("effort", "effort must be null or a valid reasoning level")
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
		return nil, cmdRefuse("policy", "policy must be ask, workspace_session, or session")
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
			return nil, cmdRefuse("keep_last", "keep_last must be an integer")
		}
		if compress.Partial == nil || !*compress.Partial || count < 1 {
			return nil, cmdRefuse("keep_last", "keep_last requires partial=true and count >= 1")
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
		return nil, cmdRefuse("sessions", "sessions must be a list")
	}
	for i, entry := range entries {
		if _, _, ok := jsonObject(entry); !ok {
			return nil, cmdRefuse("sessions", "entry "+strconv.Itoa(i)+" must be a JSON object")
		}
	}
	return Import{Sessions: slices.Clone(entries)}, nil
}

func (f cmdFields) rewind() (Command, error) {
	if !f.has("target_message_id") {
		return nil, cmdRefuse("target_message_id", "rewind mutation requires target_message_id")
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
		return nil, cmdRefuse("payload", "sidebar mutation requires at least one field")
	}
	if err := f.within(OperationSidebar, append(MetadataFields(), "project_membership", "system_prompt", "end_reason")...); err != nil {
		return nil, err
	}
	var sidebar Sidebar
	if f.has("system_prompt") {
		prompt, err := f.text("system_prompt")
		if err != nil {
			return nil, err
		}
		sidebar.SystemPrompt = &prompt
	}
	if f.has("end_reason") {
		reason, err := f.filled("end_reason")
		if err != nil {
			return nil, err
		}
		sidebar.EndReason = reason
	}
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

// cmdText returns v as a string if v is a JSON string.
func cmdText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// cmdFlag returns v as a bool if v is a JSON boolean (excluding numeric values).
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

// cmdCount returns v as a 64-bit integer if v is an exact JSON int (excluding booleans and floats).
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

// cmdItems returns slice elements when v is a JSON list (excluding byte slices).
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

// cmdChars counts characters in s using Python len(str) semantics (surrogates and invalid bytes count as 1).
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
