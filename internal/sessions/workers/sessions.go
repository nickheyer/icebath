package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Producer is the receipt stream of one execution as the typed verbs in this package use it. Persist sends one operation with its
// payload, the canonical JSON object the verb built, as the next write of the stream, and answers the result the store recorded for
// that write. A replay of the same write answers the same bytes as the first answer. A refusal comes back as its fault error, and the
// store wrote nothing for it.
type Producer interface {
	Persist(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error)
}

// Send encodes payload in the canonical encoding and sends it on p as the operation, and answers the stored result. Every typed verb
// in this package sends through it, and a record of another operation, such as a compaction, sends its Payload through it the same
// way. A payload with no JSON form, such as one holding NaN or an infinity, is the invalid_params refusal from the encoding, and so is
// a payload whose canonical text is longer than MaxPayload bytes. Nothing is sent for either, so the stream keeps its next sequence
// free and records no failure.
func Send(ctx context.Context, p Producer, operation string, payload map[string]any) (json.RawMessage, error) {
	data, err := authority.Canonical(payload)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPayload {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is larger than 4 MiB")
	}
	return p.Persist(ctx, operation, data)
}

// The session operations of the receipt stream. Each one runs inside the receipt transaction on the session the execution is assigned
// to, after the epoch, assignment, generation and sequence fences and after the replay of a committed receipt, so a payload check
// refuses with invalid_params only once the fences have passed.
const (
	// OpTitle sets the title under title source precedence
	OpTitle = "session.title"
	// OpTitleSource overwrites who set the title of a titled session
	OpTitleSource = "session.title_source"
	// OpNextTitle reads the next free numbered title for a title the execution is allowed to number
	OpNextTitle = "session.next_title"
	// OpActivity stamps the last activity when the stamp moves forward
	OpActivity = "session.activity"
	// OpActivityClear clears the activity labels and keeps the stamp
	OpActivityClear = "session.activity_clear"
	// OpBillingRoute replaces the provider and base URL that bill the calls
	OpBillingRoute = "session.billing_route"
	// OpAPIContent records the text sent to the model for the newest active user message
	OpAPIContent = "session.api_content"
	// OpMessageAPIContent records the text sent to the model for one active user message
	OpMessageAPIContent = "session.message_api_content"
	// OpUserContent rewrites the content of one active user message
	OpUserContent = "session.user_content"
	// OpCreate fills the unset facets of the session row the owner made
	OpCreate = "session.create"
	// OpEnd ends the session unless it already ended
	OpEnd = "session.end"
	// OpLifecycle reads what the newest message says about the last turn
	OpLifecycle = "session.lifecycle"
	// OpPrompt replaces the stored system prompt
	OpPrompt = "session.prompt"
	// OpSidecars merges a patch of sidecar keys into the model settings
	OpSidecars = "session.sidecars"
	// OpTools replaces the frozen tool list
	OpTools = "session.tools"
	// OpTailRole reads the role of the newest active message of the conversation
	OpTailRole = "session.tail_role"
	// OpRowRole reads the role of one active message
	OpRowRole = "session.row_role"
	// OpTranscriptAppend appends a batch of messages under the transcript write guards
	OpTranscriptAppend = "transcript.append"
)

// SessionOperations returns every session operation of the receipt stream, the closed family a store runs for the typed verbs in
// this file. An operation outside every family is refused as invalid_params before the store opens a transaction.
func SessionOperations() []string {
	return []string{OpTitle, OpTitleSource, OpNextTitle, OpActivity, OpActivityClear, OpBillingRoute, OpAPIContent,
		OpMessageAPIContent, OpUserContent, OpCreate, OpEnd, OpLifecycle, OpPrompt, OpSidecars, OpTools, OpTailRole, OpRowRole,
		OpTranscriptAppend}
}

// TitleSource names who set a title. The three sources rank from least to most authority, and a title from a lower source never
// replaces one from a higher source.
type TitleSource string

// The title sources, least authority first. The store refuses any other source as invalid_params
const (
	// TitleDerived is a title icebath derived from the messages
	TitleDerived TitleSource = "derived"
	// TitleLLM is a title a model wrote
	TitleLLM TitleSource = "llm"
	// TitleUser is a title the user chose
	TitleUser TitleSource = "user"
)

// TitleUnavailableText is the error a session.title receipt records when the store refused the title itself: another session has it,
// the name is reserved, or it is too long.
const TitleUnavailableText = "That title is already taken, reserved or too long, so the session kept its title."

// TitleResult is the stored result of session.title. Value is the answer of the title store: true when the title changed, false when
// a title from a source with more authority kept its place. A title the store refused is not an error: the receipt records Value
// false with Error and Candidate, the title the execution asked for, and that receipt later allows NextTitle on the candidate. A
// refusal kept as a result keeps the stream free of a lasting failure, and the exact retry replays it.
type TitleResult struct {
	Value     bool   `json:"value"`
	Error     string `json:"error,omitempty"`
	Candidate string `json:"title_candidate,omitempty"`
}

// TitleUnavailable returns the result a store records for a title it refused, with candidate as the title the execution asked for.
func TitleUnavailable(candidate string) TitleResult {
	return TitleResult{Error: TitleUnavailableText, Candidate: candidate}
}

// Activity is the payload of session.activity. At is the stamp in epoch seconds, and nil takes the store clock. Description and
// Provenance are the labels as the execution sent them. The store bounds the description and maps an unknown provenance to
// unknown, and it writes the stamp and both labels together only when the stamp moves strictly forward.
type Activity struct {
	At                      *float64
	Description, Provenance *string
}

// Payload returns the activity as the wire carries it, with ts, description and provenance always present and null for nil.
func (a Activity) Payload() map[string]any {
	return map[string]any{"ts": opOptional(a.At), "description": opOptional(a.Description), "provenance": opOptional(a.Provenance)}
}

// Route is the payload of session.billing_route. Provider and BaseURL replace the stored ones, nil clearing them, and Mode replaces the
// stored billing mode only when it is set. The route never touches the stored system prompt.
type Route struct {
	Provider, BaseURL, Mode *string
}

// Payload returns the route as the wire carries it, with provider, base_url and billing_mode always present and null for nil.
func (r Route) Payload() map[string]any {
	return map[string]any{"provider": opOptional(r.Provider), "base_url": opOptional(r.BaseURL), "billing_mode": opOptional(r.Mode)}
}

// Create is the payload of session.create, the constructor upsert on a session row the owner already made. Source is the surface
// label the session has, and the store refuses a create whose label differs from the stored one. Each facet below that is set must
// equal the stored value, compared as stored text, or the store refuses with permission_denied, because routing, lineage and the
// working folder belong to the owner: User, Key, Chat, ChatType, Thread, Parent, Directory, Profile, GitRoot, Origin and Name. Model
// and SystemPrompt fill the row only where it has none. Config holds model settings, only the keys in Constructor, and on a subagent
// row it merges beside the marker the owner wrote. A nil field leaves its key out of the payload, and a deleted session id is
// not_found.
type Create struct {
	Source string
	// Model and SystemPrompt fill an unset model and system prompt
	Model, SystemPrompt *string
	// User is the chat user id, Key the session routing key, Chat the chat id, ChatType the chat type, Thread the thread id, Parent the
	// parent session id, Directory the working folder, Profile the owning profile, GitRoot the git repository root, Origin the JSON of
	// where the session came from and Name the display name
	User, Key, Chat, ChatType, Thread, Parent, Directory, Profile, GitRoot, Origin, Name *string
	// Config is the model settings patch of Constructor keys, nil for none
	Config map[string]any
}

// Payload returns the create as the wire carries it: source, and each other key only when its field is set.
func (c Create) Payload() map[string]any {
	payload := map[string]any{"source": c.Source}
	fields := []struct {
		key   string
		value *string
	}{
		{"model", c.Model}, {"system_prompt", c.SystemPrompt}, {"user_id", c.User}, {"session_key", c.Key}, {"chat_id", c.Chat},
		{"chat_type", c.ChatType}, {"thread_id", c.Thread}, {"parent_session_id", c.Parent}, {"cwd", c.Directory},
		{"profile_name", c.Profile}, {"git_repo_root", c.GitRoot}, {"origin_json", c.Origin}, {"display_name", c.Name},
	}
	for _, field := range fields {
		if field.value != nil {
			payload[field.key] = *field.value
		}
	}
	if c.Config != nil {
		payload["model_config"] = c.Config
	}
	return payload
}

// ToolPin is the tool list a session froze for its later turns, in one of two forms. The list form is Names, each name 1 to 256
// characters. The versioned form is Version and Tools, the tool definitions as the model received them, with Backend naming the
// delegation backend the delegation tool was built from, at most 64 characters, or empty for none. A non-nil Tools selects the
// versioned form, so a versioned pin with no tools carries an empty slice. The store refuses a pin that encodes to more than 4 MiB.
type ToolPin struct {
	Names   []string
	Version string
	Tools   []any
	Backend string
}

// wire returns the pin as the tool_names value carries it: null for a nil pin, the list of names, or the versioned object
func (p *ToolPin) wire() any {
	switch {
	case p == nil:
		return nil
	case p.Tools == nil && p.Names == nil:
		return []string{}
	case p.Tools == nil:
		return p.Names
	}
	pin := map[string]any{"version": p.Version, "tools": p.Tools}
	if p.Backend != "" {
		pin["delegation_backend"] = p.Backend
	}
	return pin
}

// Lifecycle is what the newest message of a session, active or not, says about its last turn.
type Lifecycle string

// The lifecycle statuses session.lifecycle answers
const (
	// LifecycleEmpty is a session with no messages
	LifecycleEmpty Lifecycle = "empty"
	// LifecycleComplete is a turn that ended with a reply
	LifecycleComplete Lifecycle = "complete"
	// LifecycleInterrupted is a turn that stopped after a user message, a tool call or a tool result
	LifecycleInterrupted Lifecycle = "interrupted"
	// LifecycleError is a turn whose last reply failed
	LifecycleError Lifecycle = "error"
)

// AppendResult is the stored result of transcript.append: Count is the number of rows the append inserted, and Annotations holds one
// row annotation for each message sent, in the order sent, so the execution learns the row ids, stamps and uids the owner assigned.
type AppendResult struct {
	Count       int          `json:"count"`
	Annotations []Annotation `json:"annotations"`
}

// SetTitle runs session.title with {"title", "source"}: the title store writes title under source precedence, and a nil title or an
// empty one clears the title. The store refuses a source other than the three title sources as invalid_params. A title the store
// refused comes back as TitleUnavailable, not as an error.
func SetTitle(ctx context.Context, p Producer, title *string, source TitleSource) (TitleResult, error) {
	raw, err := Send(ctx, p, OpTitle, map[string]any{"title": opOptional(title), "source": string(source)})
	if err != nil {
		return TitleResult{}, err
	}
	fields, err := opFields(OpTitle, raw, "value")
	if err != nil {
		return TitleResult{}, err
	}
	if opNull(fields["value"]) {
		return TitleResult{}, opUnreadable(OpTitle, errors.New("the value is null"))
	}
	var result TitleResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return TitleResult{}, opUnreadable(OpTitle, err)
	}
	return result, nil
}

// SetTitleSource runs session.title_source with {"source"}: it overwrites who set the title of a titled session, and answers false
// for a session with no title.
func SetTitleSource(ctx context.Context, p Producer, source TitleSource) (bool, error) {
	return opValue[bool](ctx, p, OpTitleSource, map[string]any{"source": string(source)})
}

// NextTitle runs session.next_title with {"base_title"}. The store allows it only for the session's own title, or for the candidate a
// running execution of the session recorded in a refused session.title receipt, and refuses any other base with permission_denied.
// The base is the title with any " #N" suffix removed. The answer is the base when no session has the base as its title or as a
// numbered title, and otherwise the base with " #N", N one past the highest number in use and at least 2. It writes nothing.
func NextTitle(ctx context.Context, p Producer, base string) (string, error) {
	return opValue[string](ctx, p, OpNextTitle, map[string]any{"base_title": base})
}

// TouchActivity runs session.activity with the activity payload. The stamp and the labels move together, and only when the stamp is
// later than the stored one.
func TouchActivity(ctx context.Context, p Producer, activity Activity) error {
	return opVoid(ctx, p, OpActivity, activity.Payload())
}

// ClearActivity runs session.activity_clear with {}: the description becomes empty and the provenance unknown, and the stamp stays.
func ClearActivity(ctx context.Context, p Producer) error {
	return opVoid(ctx, p, OpActivityClear, map[string]any{})
}

// SetBillingRoute runs session.billing_route with the route payload.
func SetBillingRoute(ctx context.Context, p Producer, route Route) error {
	return opVoid(ctx, p, OpBillingRoute, route.Payload())
}

// SetLatestAPIContent runs session.api_content with {"content", "api_content"}: sent becomes the text sent to the model for the newest
// active user message of the session, only when that message's stored content equals content in its stored encoding. It answers the
// number of messages changed, 0 or 1.
func SetLatestAPIContent(ctx context.Context, p Producer, content any, sent string) (int, error) {
	return opValue[int](ctx, p, OpAPIContent, map[string]any{"content": content, "api_content": sent})
}

// SetMessageAPIContent runs session.message_api_content with {"row_id", "content", "api_content"}: as SetLatestAPIContent, on the
// active user message with id row in this session. The store refuses a row id below 1 as invalid_params. It answers the number of
// messages changed, 0 or 1.
func SetMessageAPIContent(ctx context.Context, p Producer, row int64, content any, sent string) (int, error) {
	return opValue[int](ctx, p, OpMessageAPIContent, map[string]any{"row_id": row, "content": content, "api_content": sent})
}

// SetUserContent runs session.user_content with {"row_id", "content"}, plus "display_metadata" when display is not nil. It rewrites the
// content of the active user message with id row in this session. With display, the store also clears the text sent to the model and
// merges display into the stored display metadata: a key of display wins, a null value removes the key, and other keys stay, so an
// empty non-nil display only clears the sent text. It answers the number of messages changed, 0 or 1.
func SetUserContent(ctx context.Context, p Producer, row int64, content any, display map[string]any) (int, error) {
	payload := map[string]any{"row_id": row, "content": content}
	if display != nil {
		payload["display_metadata"] = display
	}
	return opValue[int](ctx, p, OpUserContent, payload)
}

// CreateSession runs session.create with the create payload and answers the session id.
func CreateSession(ctx context.Context, p Producer, create Create) (string, error) {
	return opValue[string](ctx, p, OpCreate, create.Payload())
}

// EndSession runs session.end with {"end_reason"}: the session ends with reason unless it already ended, so the first reason stays.
// The store refuses an empty reason as invalid_params.
func EndSession(ctx context.Context, p Producer, reason string) error {
	return opVoid(ctx, p, OpEnd, map[string]any{"end_reason": reason})
}

// SessionLifecycle runs session.lifecycle with {} and answers the status the newest message implies, LifecycleEmpty without messages.
func SessionLifecycle(ctx context.Context, p Producer) (Lifecycle, error) {
	status, err := opValue[Lifecycle](ctx, p, OpLifecycle, map[string]any{})
	if err != nil {
		return "", err
	}
	switch status {
	case LifecycleEmpty, LifecycleComplete, LifecycleInterrupted, LifecycleError:
		return status, nil
	}
	return "", opUnreadable(OpLifecycle, fmt.Errorf("the stored status %q is not a lifecycle status", string(status)))
}

// SetSystemPrompt runs session.prompt with {"system_prompt"}: the stored prompt becomes prompt, and nil clears it. The write moves the
// session revision even when the prompt is the one stored.
func SetSystemPrompt(ctx context.Context, p Producer, prompt *string) error {
	return opVoid(ctx, p, OpPrompt, map[string]any{"system_prompt": opOptional(prompt)})
}

// PatchSidecars runs session.sidecars with {"patch"}: patch merges into the model settings, a null value removes its key, and the store
// refuses a key outside Sidecars as invalid_params.
func PatchSidecars(ctx context.Context, p Producer, patch map[string]any) error {
	if patch == nil {
		patch = map[string]any{}
	}
	return opVoid(ctx, p, OpSidecars, map[string]any{"patch": patch})
}

// SetToolPin runs session.tools with {"tool_names"}: the frozen tool list becomes pin, and nil clears it.
func SetToolPin(ctx context.Context, p Producer, pin *ToolPin) error {
	return opVoid(ctx, p, OpTools, map[string]any{"tool_names": pin.wire()})
}

// TailRole runs session.tail_role with {} and answers the role of the newest active message that is not a system or session note
// message, or an empty string when there is none.
func TailRole(ctx context.Context, p Producer) (string, error) {
	role, err := opValue[*string](ctx, p, OpTailRole, map[string]any{})
	return opDeref(role), err
}

// RowRole runs session.row_role with {"row_id"} and answers the role of the active message with id row in this session, or an empty
// string when there is none.
func RowRole(ctx context.Context, p Producer, row int64) (string, error) {
	role, err := opValue[*string](ctx, p, OpRowRole, map[string]any{"row_id": row})
	return opDeref(role), err
}

// AppendTranscript runs transcript.append with {"messages"}, plus "turn_lease_holder" when holder is not nil. Each message goes on the
// wire as its protojson object with the proto field names, so a field the message model lacks is refused as invalid_params when the
// store reads it back. The store refuses more than MaxBatch messages and a role other than user, assistant, system or tool as
// invalid_params, and a message id outside this session as permission_denied. The append then runs with the transcript write guards:
// a lost turn lease, another process's live summary lease and a session a summary closed each refuse it, and a stale summary lock or
// turn lease of a process that is gone is reclaimed inside the guard. A message the execution saw stored before, sent with its uid and
// marked restored, is accepted and not stored again.
func AppendTranscript(ctx context.Context, p Producer, messages []*sessionsv1.Message, holder *string) (AppendResult, error) {
	wire, err := opMessages(messages)
	if err != nil {
		return AppendResult{}, err
	}
	payload := map[string]any{"messages": wire}
	if holder != nil {
		payload["turn_lease_holder"] = *holder
	}
	raw, err := Send(ctx, p, OpTranscriptAppend, payload)
	if err != nil {
		return AppendResult{}, err
	}
	fields, err := opFields(OpTranscriptAppend, raw, "count", "annotations")
	if err != nil {
		return AppendResult{}, err
	}
	if opNull(fields["count"]) {
		return AppendResult{}, opUnreadable(OpTranscriptAppend, errors.New("the count is null"))
	}
	var result AppendResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return AppendResult{}, opUnreadable(OpTranscriptAppend, err)
	}
	return result, nil
}

// opUnreadableText is the sentence for a stored result without the shape its operation answers with
const opUnreadableText = "The session store kept an answer to a worker write that icebath can't read, so the outcome of that write is " +
	"unknown. Check the store with Repair in /storage."

// opVoid sends an operation whose stored result is {"value": null} and checks that the result has its value key
func opVoid(ctx context.Context, p Producer, operation string, payload map[string]any) error {
	raw, err := Send(ctx, p, operation, payload)
	if err != nil {
		return err
	}
	_, err = opFields(operation, raw, "value")
	return err
}

// opValue sends an operation and decodes the value key of its stored result into T. A null value reads as nil only for a T that can
// be nil, so a bool, number or text answer that is null is unreadable and never a zero value
func opValue[T any](ctx context.Context, p Producer, operation string, payload map[string]any) (T, error) {
	var value T
	raw, err := Send(ctx, p, operation, payload)
	if err != nil {
		return value, err
	}
	fields, err := opFields(operation, raw, "value")
	if err != nil {
		return value, err
	}
	if opNull(fields["value"]) {
		switch reflect.TypeFor[T]().Kind() {
		case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
			return value, nil
		}
		return value, opUnreadable(operation, errors.New("the value is null"))
	}
	if err := json.Unmarshal(fields["value"], &value); err != nil {
		return value, opUnreadable(operation, err)
	}
	return value, nil
}

// opFields decodes a stored result into its top-level fields and checks that each key in keys is there
func opFields(operation string, raw json.RawMessage, keys ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, opUnreadable(operation, err)
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return nil, opUnreadable(operation, fmt.Errorf("the %s key is missing", key))
		}
	}
	return fields, nil
}

// opNull reports whether a stored field is the JSON null
func opNull(field json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(field), []byte("null"))
}

// opUnreadable returns the store failure for a stored result of the operation that does not have its shape
func opUnreadable(operation string, err error) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: opUnreadableText, Err: fmt.Errorf("the answer to %s: %w", operation, err)}
}

// opMessages returns the messages in their wire form, an empty list for none, each one as its protojson object with the proto field
// names. Every list of rows a payload carries goes through it. Text that is not UTF-8, which protojson has no form for, goes on the wire
// with each run of bytes that are not UTF-8 replaced by U+FFFD, the way the store keeps the text of a message it appends, and the
// caller's message keeps its text. The same message always gives the same wire form, so a resend digests the same. A message that has no
// protojson form even so, such as one with a time outside the years 1 to 9999, is an invalid_params refusal that names the message by
// its place in its list
func opMessages(messages []*sessionsv1.Message) ([]any, error) {
	encode := protojson.MarshalOptions{UseProtoNames: true}
	wire := make([]any, 0, len(messages))
	for i, message := range messages {
		data, err := encode.Marshal(message)
		if err != nil {
			scrubbed := proto.Clone(message)
			opScrub(scrubbed.ProtoReflect())
			data, err = encode.Marshal(scrubbed)
		}
		if err != nil {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "", "message "+strconv.Itoa(i)+" in its list has no JSON form")
		}
		wire = append(wire, json.RawMessage(data))
	}
	return wire, nil
}

// opScrub makes every text the message holds UTF-8, at any depth: each text field, each text in a list, and each key and text value of a
// map, with every run of bytes that are not UTF-8 replaced by U+FFFD. A map key that becomes a key the map has already keeps the entry
// that has the key, and of two keys that become the same key the one first in byte order wins, so the outcome never depends on the order
// of a map
func opScrub(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList():
			list := m.Mutable(fd).List()
			for i := range list.Len() {
				list.Set(i, opScrubbed(fd, list.Get(i)))
			}
		case fd.IsMap():
			entries := m.Mutable(fd).Map()
			var keys []protoreflect.MapKey
			entries.Range(func(key protoreflect.MapKey, _ protoreflect.Value) bool {
				keys = append(keys, key)
				return true
			})
			text := fd.MapKey().Kind() == protoreflect.StringKind
			if text {
				slices.SortFunc(keys, func(a, b protoreflect.MapKey) int { return strings.Compare(a.String(), b.String()) })
			}
			for _, key := range keys {
				value := opScrubbed(fd.MapValue(), entries.Get(key))
				if text && !utf8.ValidString(key.String()) {
					entries.Clear(key)
					key = protoreflect.ValueOfString(strings.ToValidUTF8(key.String(), string(utf8.RuneError))).MapKey()
					if entries.Has(key) {
						continue
					}
				}
				entries.Set(key, value)
			}
		case fd.Kind() == protoreflect.StringKind:
			m.Set(fd, opScrubbed(fd, v))
		case fd.Message() != nil:
			opScrub(m.Mutable(fd).Message())
		}
		return true
	})
}

// opScrubbed returns one value of the field with its text made UTF-8: text with every run of bytes that are not UTF-8 replaced by U+FFFD,
// and a message scrubbed in place by opScrub. Any other value comes back as it is
func opScrubbed(fd protoreflect.FieldDescriptor, v protoreflect.Value) protoreflect.Value {
	switch {
	case fd.Kind() == protoreflect.StringKind:
		return protoreflect.ValueOfString(strings.ToValidUTF8(v.String(), string(utf8.RuneError)))
	case fd.Message() != nil:
		opScrub(v.Message())
	}
	return v
}

// opOptional returns the value p points at, and nil for a nil p, so a payload holds plain JSON values
func opOptional[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// opDeref returns the text p points at, and an empty string for a nil p
func opDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
