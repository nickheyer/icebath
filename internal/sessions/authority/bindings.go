package authority

import (
	"context"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// A local session's row, its route and its frozen launch policy are reserved in one write, and the stored receipt is the session's
// identity. The session id in its routing entry is the current transcript, which compression and a /new reset move forward along the
// lineage the receipt keeps. An API session binds its route, its declared conversation key and its receipt in one write. A session
// with no receipt of its own, such as an imported one, is controlled through a history-control binding. Owner checks arrive as data:
// the admission gate for an API binding, the native transport registry's answer for a history claim, and the OwnerRule that stored
// owner stamps are read by.

// APISource and RoomSource are the storage sources of an API binding: the label of a session the API server serves, and the label of
// a hosted room member's session, whose row is hidden and carries the room title. A stored API receipt without a storage source reads
// as APISource.
const (
	APISource  = "api_server"
	RoomSource = "bot_room"
)

// NewBinding is the receipt that Reserve stores for a local session: the sender's identity, the route the session takes, the routing
// entry stored under that route and the launch policy frozen with the session. The store reads source, model, cwd, request_json,
// client_env_json and client_env_rules_json from Policy, and session_id, created_at and origin.chat_id from Entry. Everything else in
// both is the caller's state, which the store keeps as it was sent.
type NewBinding struct {
	// Profile is the profile the session belongs to
	Profile string
	// Principal is the sender that reserves the session
	Principal Principal
	// Request is the request id of the create
	Request string
	// Session is the session id: LocalID of Profile, Principal and Request for a new session, and the id of the adopted row on the
	// adoption arm
	Session string
	// Route is the routing key the session takes
	Route string
	// Entry is the routing entry stored under Route, whose session_id must be Session
	Entry map[string]any
	// Policy is the launch policy frozen with the session
	Policy map[string]any
	// CreatedSource is the creation surface that the caller worked out from the policy source. It is empty for a source that is no
	// surface, and the row then takes the policy source as the surface that created it, because a session always names one
	CreatedSource string
	// Adopted is set only on the adoption arm: the id of the row without a receipt that the reservation binds, which must be Session
	Adopted string
	// Lineage is set only on the adoption arm: the chain of sessions the receipt starts with. Nil leaves it unset, and a lineage that is
	// set and empty is refused
	Lineage []string
	// Settings are the model settings that the row a reservation inserts starts with, such as the shell of the client that a create froze
	// under sessions.ClientKey, so the session holds them from the write that makes it. Nil inserts none. They are in no receipt, and a
	// replay or the adoption arm writes none
	Settings map[string]any
}

// Validate returns nil when b is a receipt that Reserve can store, and otherwise an invalid_params refusal that names the first field
// that fails. The checks run in this order: the five identity texts must not be empty; the policy source must be text that is not
// empty; the policy request_json must be text, the request an exact retry is compared by; the policy must carry model and cwd, each as
// text or null; the entry session_id must equal Session, because a reservation targets its own transcript; the entry created_at and
// updated_at must each be text that ParseISO reads; the entry origin must be an object with a chat_id that Python reads as true; a
// lineage that is set must not be empty. Reserve runs it before anything else.
func (b NewBinding) Validate() error {
	identity := [...]struct{ field, value string }{
		{"profile_id", b.Profile}, {"principal_id", string(b.Principal)}, {"request_id", b.Request}, {"session_id", b.Session},
		{"route", b.Route},
	}
	for _, text := range identity {
		if text.value == "" {
			return fault.Refuse(fault.ReasonInvalidParams, text.field, "the value is empty")
		}
	}
	if source, ok := bindText(b.Policy["source"]); !ok || source == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.source", "the policy source must be text that is not empty")
	}
	if _, ok := bindText(b.Policy["request_json"]); !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.request_json",
			"the policy must carry the create request as text, which an exact retry is compared by")
	}
	for _, name := range [...]string{"model", "cwd"} {
		value, present := b.Policy[name]
		if !present {
			return fault.Refuse(fault.ReasonInvalidParams, "policy."+name, "the policy must carry this key, as text or null")
		}
		if _, ok := bindText(value); !ok && jsonx.KindOf(value) != jsonx.KindNone {
			return fault.Refuse(fault.ReasonInvalidParams, "policy."+name, "the value must be text or null")
		}
	}
	if !jsonx.Equal(b.Entry["session_id"], b.Session) {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.session_id",
			"the entry session id must be the session id, because a reservation targets its own transcript")
	}
	if err := bindStamp(b.Entry["created_at"], "entry.created_at"); err != nil {
		return err
	}
	if err := bindStamp(b.Entry["updated_at"], "entry.updated_at"); err != nil {
		return err
	}
	if _, get, ok := jsonObject(b.Entry["origin"]); !ok || !bindChat(get) {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.origin", "the entry origin must be an object with a chat id")
	}
	if b.Lineage != nil && len(b.Lineage) == 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "lineage", "a lineage that is set must not be empty")
	}
	return nil
}

// Binding is one stored creation receipt, apart from the store. A later read may show a later target, because compression and resets
// move the receipt forward.
type Binding struct {
	// Profile is the profile the session belongs to
	Profile string
	// Principal is the sender that reserved the session
	Principal Principal
	// Request is the request id of the create
	Request string
	// Session is the creation id: the id the receipt was reserved under, which names the local conversation
	Session string
	// Route is the routing key the conversation takes
	Route string
	// Entry is the routing entry, whose session_id is the current transcript
	Entry map[string]any
	// Policy is the launch policy frozen with the session
	Policy map[string]any
	// Lineage is the chain of sessions the conversation ran through, from Session to the current transcript. A receipt that stores no
	// lineage reads as [Session]
	Lineage []string
	// Adopted is the id of the row the adoption arm bound, which equals Session, and empty for a receipt the reservation made a row for
	Adopted string
}

// Target returns the current transcript of the receipt: the session id in its routing entry, as Python's str writes it. An entry with
// no session id names no target, and Target returns an empty string.
func (b Binding) Target() string {
	value := b.Entry["session_id"]
	if jsonx.KindOf(value) == jsonx.KindNone {
		return ""
	}
	text, err := jsonx.PyStr(value)
	if err != nil {
		return ""
	}
	return text
}

// Receipt returns b in its JSON form, the receipt object that a snapshot of a local conversation carries: profile_id, principal_id,
// request_id, session_id, route, entry and policy, adopted_session_id when the receipt is adopted, and lineage when it is not
// [Session]. The entry, the policy and the lineage are copies with every object a map[string]any and every list a []any, so a change
// to the result leaves b as it was. ReadBinding reads the result back.
func (b Binding) Receipt() map[string]any {
	receipt := map[string]any{
		"profile_id": b.Profile, "principal_id": string(b.Principal), "request_id": b.Request, "session_id": b.Session,
		"route": b.Route, "entry": bindPlain(b.Entry, 0), "policy": bindPlain(b.Policy, 0),
	}
	if b.Adopted != "" {
		receipt["adopted_session_id"] = b.Adopted
	}
	if !slices.Equal(b.Lineage, []string{b.Session}) {
		lineage := make([]any, len(b.Lineage))
		for i, segment := range b.Lineage {
			lineage[i] = segment
		}
		receipt["lineage"] = lineage
	}
	return receipt
}

// ReadBinding reads a receipt in its JSON form back into a Binding, the reverse of Binding.Receipt. The receipt is a decoded JSON
// object, a *jsonx.Object or a Go map with string keys. It must hold text under profile_id, principal_id, request_id, session_id and
// route and an object under entry and under policy. An absent lineage reads as [session_id], and an absent or null
// adopted_session_id as a receipt that is not adopted. A receipt that is not an object, that lacks one of those values, or whose
// lineage is present and not a list of texts or whose adopted_session_id is neither text nor null is a storage_unavailable refusal,
// because the store holds what it wrote.
func ReadBinding(receipt any) (Binding, error) {
	_, get, ok := jsonObject(receipt)
	if !ok {
		return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "the stored receipt is not an object")
	}
	var binding Binding
	var principal string
	texts := [...]struct {
		key  string
		into *string
	}{
		{"profile_id", &binding.Profile}, {"principal_id", &principal}, {"request_id", &binding.Request},
		{"session_id", &binding.Session}, {"route", &binding.Route},
	}
	for _, text := range texts {
		found, _ := get(text.key)
		if *text.into, ok = bindText(found); !ok {
			return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, text.key, "the stored receipt has no text here")
		}
	}
	binding.Principal = Principal(principal)
	objects := [...]struct {
		key  string
		into *map[string]any
	}{{"entry", &binding.Entry}, {"policy", &binding.Policy}}
	for _, object := range objects {
		found, _ := get(object.key)
		if *object.into, ok = bindPlain(found, 0).(map[string]any); !ok {
			return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, object.key, "the stored receipt has no object here")
		}
	}
	adopted, _, ok := bindOptional(get, "adopted_session_id")
	if !ok {
		return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "adopted_session_id",
			"the adopted session id is neither text nor null")
	}
	binding.Adopted = adopted
	binding.Lineage = []string{binding.Session}
	if lineage, found := get("lineage"); found {
		segments, ok := bindList(lineage)
		if !ok {
			return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "the stored lineage is not a list of texts")
		}
		binding.Lineage = make([]string, len(segments))
		for i, segment := range segments {
			if binding.Lineage[i], ok = bindText(segment); !ok {
				return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "the stored lineage is not a list of texts")
			}
		}
	}
	return binding, nil
}

// Reserved is what Reserve returns: the stored receipt, and whether this call inserted it, which is false for the replay of an exact
// retry.
type Reserved struct {
	Binding Binding
	Created bool
}

// Lineage is one receipt's lineage as Lineages reads it: the creation id that owns the receipt, and the sessions it ran through.
type Lineage struct {
	Owner    string
	Segments []string
}

// Marks is what Marks reads for one session id.
type Marks struct {
	// Receipt reports a creation receipt under the id
	Receipt bool
	// Adopted reports an adoption binding under the id
	Adopted bool
	// Owner is the lineage owner of the session the caller asked about, read only when the caller asked and Receipt or Adopted holds,
	// and empty otherwise
	Owner string
}

// Adoptable is what AdoptionScan reads.
type Adoptable struct {
	// IDs are the sessions a native resume may adopt: every row with a label in LocalSources, by start time and then by id
	IDs []string
	// Bound has every id that holds a creation receipt or an adoption binding
	Bound map[string]bool
}

// HandedOff is one receipt that ReleaseHandedOff released: the row the chat lane took over and the source label of that lane.
type HandedOff struct {
	Row, Source string
}

// HistoryCheck is one authorization of a history edit for AuthorizeHistory.
type HistoryCheck struct {
	// Session is the session whose history the caller edits
	Session string
	// Profile is the profile the caller acts in, which a binding written for the session stores beside Subject
	Profile string
	// Subject is the owner stamp the caller acts as
	Subject string
	// MayCreate reports whether the caller may create sessions, which history without a binding of its own needs
	MayCreate bool
	// Native is the native transport registry's answer for the session. Nil skips the claim check, as the session listing does
	Native *bool
}

// NewAPIBinding is an API route binding for BindAPI.
type NewAPIBinding struct {
	// Session is the session id
	Session string
	// Route is the routing key the session takes
	Route string
	// Source is the storage source, APISource or RoomSource, which the row is stored with
	Source string
	// Title is the room title, which a RoomSource binding must carry, and empty for none
	Title string
	// Declared is the declared conversation key the request selected the session by, and empty for none
	Declared string
	// Caller is the request's checked session key, read only to adopt a row that already carries it as its session key, and empty for
	// none
	Caller string
	// Origin is the routing origin, whose user_id the row takes as its user
	Origin map[string]any
	// Entry is the routing entry stored under Route, whose session_id must be Session
	Entry map[string]any
	// Receipt is the binding receipt stored as JSON: profile_id, session_id, route and entry, and the optional declared_key,
	// storage_source, room_identity and room_generation. Its session_id must be Session, and a declared_key it carries must be Declared.
	// BindAPI stores Declared under declared_key when the receipt leaves it out
	Receipt map[string]any
	// Started is the start time a row the binding inserts takes
	Started time.Time
}

// Validate returns nil when b is a binding that BindAPI can store, and otherwise an invalid_params refusal that names the first field
// that fails. The checks run in this order: Session, Route and Source must not be empty; a RoomSource binding must carry Title; the
// origin user_id must be text; the entry session_id must equal Session; the entry created_at and updated_at must each be text that
// ParseISO reads; the receipt session_id must equal Session; a receipt declared_key that is not null must equal Declared, so the stored
// receipt never names another key than the one the registry gives the session. BindAPI runs it before anything else.
func (b NewAPIBinding) Validate() error {
	identity := [...]struct{ field, value string }{{"session_id", b.Session}, {"route", b.Route}, {"storage_source", b.Source}}
	for _, text := range identity {
		if text.value == "" {
			return fault.Refuse(fault.ReasonInvalidParams, text.field, "the value is empty")
		}
	}
	if b.Source == RoomSource && b.Title == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "title", "a room binding must carry the room title")
	}
	if _, ok := bindText(b.Origin["user_id"]); !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "origin.user_id", "the origin must carry the user id as text")
	}
	if !jsonx.Equal(b.Entry["session_id"], b.Session) {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.session_id", "the entry session id must be the session id")
	}
	if err := bindStamp(b.Entry["created_at"], "entry.created_at"); err != nil {
		return err
	}
	if err := bindStamp(b.Entry["updated_at"], "entry.updated_at"); err != nil {
		return err
	}
	if !jsonx.Equal(b.Receipt["session_id"], b.Session) {
		return fault.Refuse(fault.ReasonInvalidParams, "receipt.session_id", "the receipt session id must be the session id")
	}
	if declared := b.Receipt["declared_key"]; jsonx.KindOf(declared) != jsonx.KindNone && !jsonx.Equal(declared, b.Declared) {
		return fault.Refuse(fault.ReasonInvalidParams, "receipt.declared_key", "the receipt declared key must be the declared key")
	}
	return nil
}

// APIBinding is a stored API binding receipt, read by ReadAPIBinding.
type APIBinding struct {
	Profile, Session, Route string
	Entry                   map[string]any
	// Declared is the declared conversation key, and empty for none
	Declared string
	// Source is the storage source: APISource when the receipt leaves it out, and empty when the receipt stores null
	Source string
	// Room is the hosted room member's identity for a RoomSource binding, which RoomID derives the session id from, and nil for none
	Room *[4]string
	// RoomGeneration is the generation of the room member's session, 0 when the receipt stores none
	RoomGeneration int
}

// ReadAPIBinding reads the stored text of an API binding receipt the way Python's json.loads reads it. The receipt must be an object
// with text under profile_id, session_id and route and an object under entry. An absent or null declared_key reads as none, an absent
// storage_source as APISource and a null one as no source, which is the source of no binding, and an absent or null room_identity as
// none. A room_identity must be a list of four texts, and a room_generation, 0 when absent, must be a value Python's int converts to
// an int. Every other receipt is a storage_unavailable refusal, because the store holds what it wrote.
func ReadAPIBinding(stored string) (APIBinding, error) {
	value, err := jsonx.DecodeLoose([]byte(stored))
	if err != nil {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "the stored API binding receipt is not JSON")
	}
	_, get, ok := jsonObject(value)
	if !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json",
			"the stored API binding receipt is not an object")
	}
	var binding APIBinding
	texts := [...]struct {
		key  string
		into *string
	}{{"profile_id", &binding.Profile}, {"session_id", &binding.Session}, {"route", &binding.Route}}
	for _, text := range texts {
		found, _ := get(text.key)
		if *text.into, ok = bindText(found); !ok {
			return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, text.key, "the stored API binding receipt has no text here")
		}
	}
	entry, _ := get("entry")
	if binding.Entry, ok = bindPlain(entry, 0).(map[string]any); !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "entry", "the stored API binding entry is not an object")
	}
	declared, _, ok := bindOptional(get, "declared_key")
	if !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "declared_key", "the declared key is neither text nor null")
	}
	binding.Declared = declared
	source, _, ok := bindOptional(get, "storage_source")
	if !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "storage_source", "the storage source is neither text nor null")
	}
	// Only a receipt that leaves the key out is an API server's. A stored null names no source, so it equals the source of no binding
	binding.Source = source
	if _, named := get("storage_source"); !named {
		binding.Source = APISource
	}
	if identity, found := get("room_identity"); found && jsonx.KindOf(identity) != jsonx.KindNone {
		parts, ok := bindList(identity)
		if !ok || len(parts) != 4 {
			return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "room_identity",
				"the room identity is not a list of four texts")
		}
		var room [4]string
		for i, part := range parts {
			if room[i], ok = bindText(part); !ok {
				return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "room_identity",
					"the room identity is not a list of four texts")
			}
		}
		binding.Room = &room
	}
	if generation, found := get("room_generation"); found {
		n, err := jsonx.PyInt(generation)
		if err != nil || !n.IsInt64() || int64(int(n.Int64())) != n.Int64() {
			return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "room_generation", "the room generation is not an int")
		}
		binding.RoomGeneration = int(n.Int64())
	}
	return binding, nil
}

// Bindings is the repository of receipted bindings: the creation receipts of local sessions with the lineage reads over them, the route
// bindings of API sessions with their declared conversation keys, and the history-control bindings of sessions without a receipt of
// their own. Every verb is one transaction. A write checks the caller's epoch first in its transaction, and a stale epoch is a
// *fault.Stale of kind fault.StaleEpoch. Refusals are *fault.Refusal values with the reasons each verb names, or the typed forms of
// package fault for the same reasons.
type Bindings interface {
	// Reserve reserves the session row, the route and the receipt in one write. Before the write: binding.Validate; a nil request
	// while the policy holds a client_env_json that is not null is invalid_params, because an exact retry is judged by its own
	// client_env; the receipt must encode as canonical JSON, else invalid_params, also with a stale epoch. In the write, in order: the
	// epoch; a stored receipt replays with Created false when profile, principal, request id, session and route are equal and the
	// request is the same create retry, with the policy request_json as the client sent it and the client_env in request judged under
	// the frozen client_env_rules_json, and otherwise refuses invalid_params, while a stored receipt that does not read is
	// storage_unavailable; a retired id is not_found, so a retry never brings a deleted session back; an existing row is
	// storage_unavailable unless the binding is adopted; a route held in the routing index is admission_conflict; the adoption arm
	// binds the existing row (Adopted must equal Session, else storage_unavailable; the row must exist, else not_found; it must be
	// unrouted local history of this profile with a label in LocalSources and no user stamp other than one that belongs to the
	// principal under owner, else not_found; a history-control binding of the row must name the principal, else permission_denied;
	// the row must have no compression continuation, else admission_conflict; it must be idle, else session_busy, or
	// unknown_execution for work with an unknown outcome; its turn lease must not be live, else
	// runtime_coordination_required; it must not be adopted already, else storage_unavailable; the row keeps its label and gains the
	// route, the chat id, the principal and the origin, and the adoption binding is stored); then the row is inserted when absent
	// with CreatedSource stamped and its cwd taken from the create request, the routing entry is stored and the receipt is stored.
	// Created is true only when this call inserted the receipt. owner is the rule that stored owner stamps are read by, and nil reads
	// them strictly.
	Reserve(ctx context.Context, epoch Epoch, binding NewBinding, request map[string]any, owner *OwnerRule) (Reserved, error)
	// AdoptCompression appends, once, the compression steps that a writer which kept no receipt published past the receipt's tip, in
	// one write. Nothing happens when the stored receipt is no longer expected or no step can be adopted: every step must carry the
	// receipt's route, owner and principal, and the route must still target the tip. Otherwise the receipt, its routing entry and the
	// session revision move to the last step, after the moved receipt is validated as ValidateLineage validates it.
	AdoptCompression(ctx context.Context, epoch Epoch, session string, expected Binding) error
	// ResetTarget is a local /new, in one write. A missing parent or one that compression ended is admission_conflict; a parent whose
	// owner has no receipt is storage_unavailable; a receipt whose tip is not the parent is admission_conflict; running work on the
	// owner or the parent is session_busy, and work with an unknown outcome is unknown_execution. Then the child row named by the
	// entry's session_id is made from the parent with the policy's source, model and cwd and without the parent's turn lease, the
	// parent ends as session_reset with its conversation generation moved forward, the receipt and the routing entry move to the
	// child, and the owner's runtime generation moves forward.
	ResetTarget(ctx context.Context, epoch Epoch, parent string, entry map[string]any) error
	// EndIdle stamps ended_at and reason on the open target only while session has no queued, started or unknown admission and
	// neither id has a live worker execution, in one write. It returns the rows stamped, 0 or 1.
	EndIdle(ctx context.Context, epoch Epoch, session, target, reason string) (int, error)
	// BindAPI binds an API route in one write, after binding.Validate, in order: the epoch; gate, the owner's admission gate, answered
	// right after the epoch, where nil is open; a retired id is not_found; with walkedFrom, every generation APIGeneration(walkedFrom,
	// n) before the id must still be retired, and their sweep expiry is dropped, else chain_moved; a stored binding with another
	// storage source is permission_denied, one with another declared key is admission_conflict, and otherwise nothing is written;
	// the declared key held by another session is admission_conflict, and otherwise it is reserved; a row with another source is
	// permission_denied; a RoomSource title that differs from the row's, or that another session of the row's profile holds, is
	// admission_conflict, where a row the binding inserts is in the profile its receipt names; a row
	// on another session key adopts only Declared, or else Caller, as that key, which is then registered and stamped into the
	// receipt as its declared key, and otherwise admission_conflict; the route held by another session with a binding of its own is
	// admission_conflict, while a holder without one gives the route back. Then the row is inserted when absent, hidden for
	// RoomSource, with Started as its start time, its route columns are set, the routing entry is stored as given and the receipt is
	// stored. A refusal writes nothing.
	BindAPI(ctx context.Context, epoch Epoch, binding NewAPIBinding, gate Gate, walkedFrom string) error
	// ReleaseHandedOff hands off, in one write, every receipt whose current target row now carries another route and a source among
	// lanes: its earlier segments take the identity of the chat lane, the conversation title follows its head, and the receipt and its
	// adoption binding are deleted. It returns the handed off receipts by creation id.
	ReleaseHandedOff(ctx context.Context, epoch Epoch, lanes []string) (map[string]HandedOff, error)

	// HasHistory reports whether session has a message, an admission, a worker execution or a child session.
	HasHistory(ctx context.Context, session string) (bool, error)
	// Receipt returns the stored creation receipt of session. No receipt, and one that does not read, is storage_unavailable. The
	// receipt's identity is not checked against session.
	Receipt(ctx context.Context, session string) (Binding, error)
	// LocalIDs returns every id that holds a creation receipt, in store order.
	LocalIDs(ctx context.Context) ([]string, error)
	// Lineages returns the owner and the lineage of every receipt that stores a lineage. A receipt whose lineage does not read is
	// skipped.
	Lineages(ctx context.Context) ([]Lineage, error)
	// Marks reads whether a creation receipt and an adoption binding exist for session, and, when lineageOf is not empty and either
	// exists, the lineage owner of lineageOf, in one read.
	Marks(ctx context.Context, session, lineageOf string) (Marks, error)
	// LineageOwner returns the creation id whose receipt lineage holds session, found by the chat id of its row, and session itself
	// when no receipt holds it.
	LineageOwner(ctx context.Context, session string) (string, error)
	// ConversationIDs returns every row of the local conversation that session belongs to: its creation id first, then each segment of
	// the lineage, without repeats, and [session] when no receipt lineage holds it.
	ConversationIDs(ctx context.Context, session string) ([]string, error)
	// ValidateLineage validates the passed receipt against the rows and returns its tip. The receipt's session must be LocalID of its
	// profile, principal and request id, or the receipt must be adopted with Adopted equal to Session and the matching adoption
	// binding stored. The lineage must not be empty, must have no repeats and must run from the root to the entry's session_id, with
	// each hop a reset continuation or the next step of the compression chain, and the tip must have no further step. Anything else
	// is storage_unavailable.
	ValidateLineage(ctx context.Context, receipt Binding) (string, error)
	// CompressionAdoptable reports whether AdoptCompression would adopt steps for receipt.
	CompressionAdoptable(ctx context.Context, receipt Binding) (bool, error)
	// Restorable returns the passed receipt as a restore would commit it, in one read that writes nothing: the steps AdoptCompression
	// would adopt appended to its lineage and its target moved to the last of them, or the receipt unchanged when there are none,
	// then validated with the refusals of ValidateLineage.
	Restorable(ctx context.Context, receipt Binding) (Binding, error)
	// AuthorizeHistory authorizes a history edit in one read. A non-nil check.Native runs the claim check first: a missing or routed
	// row, a row with a history-control binding, and a row of check.Profile whose user stamp belongs to the subject under owner pass
	// it, and any other row needs the registry's answer to be true, else permission_denied. Then a missing or routed row is false; a
	// history-control binding decides alone, true when it names the subject by BindingNames under owner and permission_denied
	// otherwise, and its profile half is never compared, so a store that moved with its home keeps its bindings; a row that is
	// neither local history with a label in LocalSources nor an import is false; a user stamp that does not belong to the subject is
	// permission_denied; a caller that may not create sessions is permission_denied; and everything else is true.
	AuthorizeHistory(ctx context.Context, check HistoryCheck, owner *OwnerRule) (bool, error)
	// APIBinding returns the stored API binding receipt of session, read by ReadAPIBinding, and nil when there is none.
	APIBinding(ctx context.Context, session string) (*APIBinding, error)
	// DeclaredSession returns the session the declared conversation key is registered to, and false when it is registered to none.
	DeclaredSession(ctx context.Context, key string) (string, bool, error)
	// DeclaredGenerations returns every generation of the declared conversation key base that the store holds, by its number, with the
	// session each one is registered to, in one read. Generation 0 is base itself and generation n from 1 is GenerationRequest(base, n),
	// so only a key that is base, a colon and n in decimal names a generation: base:01, base:+1, base:0 and base:x are keys of their own.
	// A generation whose session was deleted went with that session and is left out, and every other one is returned, whatever gaps lie
	// below it. The result is empty for a base with no generation.
	DeclaredGenerations(ctx context.Context, base string) (map[int]string, error)
	// AdoptionScan reads the sessions a native resume may adopt and the ids already bound, in one read. The caller walks each
	// candidate's tip and judges it itself.
	AdoptionScan(ctx context.Context) (Adoptable, error)
	// HistoryBinding returns the stored history-control binding of session exactly as it was written, the ControlBinding text, and
	// false when there is none.
	HistoryBinding(ctx context.Context, session string) (string, bool, error)
	// HandoffHead returns the local owner and the head row that a /handoff of session moves, in one read: the lineage owner and the
	// compression tip of its receipt's current target when the receipt names one, and otherwise no owner and the compression tip of
	// session. A receipt that does not read names no target, and a missing row answers no owner and session itself.
	HandoffHead(ctx context.Context, session string) (owner, head string, err error)
	// BootIDs returns the ids of the receipts that boot restores, in one read: the receipt's target row is open, missing or ended by
	// compression, or the receipt's id has a queued, started or unknown admission or a stored viewer close. A receipt whose target
	// does not read is kept. The order is unspecified.
	BootIDs(ctx context.Context) ([]string, error)
}

// ParseISO reads text the way Python's datetime.fromisoformat reads it, the form the routing entries of receipts stamp their times in.
// The date is YYYY-MM-DD or YYYYMMDD, or a week date YYYY-Www, YYYYWww, YYYY-Www-D or YYYYWwwD, and any one character may follow it
// with a time: HH, HH:MM or HHMM, or HH:MM:SS or HHMMSS with an optional fraction after a dot or a comma, of which six digits count.
// The time may end in Z, or in + or - and an offset of the same shapes below 24 hours. Hour 24 with nothing after it but zeros is
// midnight of the next day. A time with an offset is that instant. A time without one is local time, and when the local clock shows
// it twice or skips it, the instant is the one Python's datetime.timestamp gives: the earlier of two readings, and for a skipped time
// the one the offset before the change gives. The result is in time.Local for a time without an offset. Any other text is an
// invalid_params refusal.
func ParseISO(text string) (time.Time, error) {
	if at, ok := isoParse(isoRunes(text), time.Local); ok {
		return at, nil
	}
	return time.Time{}, fault.Refuse(fault.ReasonInvalidParams, "", "the value is not an ISO 8601 date and time: "+text)
}

// plainDepth caps the nesting that bindPlain copies, the same cap jsonx applies when it reads a value
const plainDepth = 10000

// bindText returns v as text when Python reads v as a str
func bindText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// bindTruthy reports whether Python reads v as true: not None, not False, not zero, and not empty text, list or object
func bindTruthy(v any) bool {
	switch jsonx.KindOf(v) {
	case jsonx.KindNone:
		return false
	case jsonx.KindBool, jsonx.KindInt, jsonx.KindFloat:
		return !jsonx.Equal(v, 0)
	case jsonx.KindStr:
		return !jsonx.Equal(v, "")
	case jsonx.KindList:
		return !jsonx.Equal(v, []any{})
	case jsonx.KindDict:
		return !jsonx.Equal(v, map[string]any{})
	}
	return true
}

// bindChat reports whether the origin that get reads holds a chat_id that Python reads as true
func bindChat(get func(string) (any, bool)) bool {
	chat, _ := get("chat_id")
	return bindTruthy(chat)
}

// bindStamp returns nil when v is text that ParseISO reads, and otherwise an invalid_params refusal for field
func bindStamp(v any, field string) error {
	text, ok := bindText(v)
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, field, "the value must be an ISO 8601 time as text")
	}
	if _, err := ParseISO(text); err != nil {
		return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not an ISO 8601 time: "+text)
	}
	return nil
}

// bindOptional returns the text at key, with present false for an absent key and for null, and ok false for a value that is present
// and neither text nor null
func bindOptional(get func(string) (any, bool), key string) (text string, present, ok bool) {
	value, found := get(key)
	if !found || jsonx.KindOf(value) == jsonx.KindNone {
		return "", false, true
	}
	text, ok = bindText(value)
	return text, ok, ok
}

// bindList returns the items of v when Python reads v as a list
func bindList(v any) ([]any, bool) {
	if jsonx.KindOf(v) != jsonx.KindList {
		return nil, false
	}
	r := reflect.ValueOf(v)
	for r.Kind() == reflect.Pointer || r.Kind() == reflect.Interface {
		r = r.Elem()
	}
	items := make([]any, r.Len())
	for i := range items {
		items[i] = r.Index(i).Interface()
	}
	return items, true
}

// bindPlain returns a copy of v, nested depth levels deep, with every JSON object as a map[string]any and every list as a []any. Every
// other value is returned as it is
func bindPlain(v any, depth int) any {
	if depth > plainDepth {
		return v
	}
	if keys, get, ok := jsonObject(v); ok {
		object := make(map[string]any, len(keys))
		for _, key := range keys {
			value, _ := get(key)
			object[key] = bindPlain(value, depth+1)
		}
		return object
	}
	if items, ok := bindList(v); ok {
		for i, item := range items {
			items[i] = bindPlain(item, depth+1)
		}
		return items
	}
	return v
}

// isoClock is the time half of an ISO 8601 text
type isoClock struct {
	hour, minute, second, micro int
	// zoned reports a Z or an offset, and offset is that offset east of UTC
	zoned  bool
	offset time.Duration
	// nextDay reports hour 24, which reads as midnight of the next day
	nextDay bool
}

// isoRunes returns the code points of text the way Python reads them: a surrogate in its three-byte form is one code point, and every
// other byte that is not UTF-8 is one code point of its own, as Python's surrogateescape decoding gives it
func isoRunes(text string) []rune {
	runes := make([]rune, 0, len(text))
	for i := 0; i < len(text); {
		if r, n := utf8.DecodeRuneInString(text[i:]); r != utf8.RuneError || n != 1 {
			runes = append(runes, r)
			i += n
			continue
		}
		if r, ok := surrogate(text[i:]); ok {
			runes = append(runes, r)
			i += 3
			continue
		}
		runes = append(runes, 0xdc00+rune(text[i]))
		i++
	}
	return runes
}

// isoParse reads the code points of an ISO 8601 text as datetime.fromisoformat does, with a time without an offset read on the clock
// of local
func isoParse(r []rune, local *time.Location) (time.Time, bool) {
	if len(r) < 7 {
		return time.Time{}, false
	}
	at, ok := isoSeparator(r)
	if !ok {
		return time.Time{}, false
	}
	year, month, day, ok := isoDate(r[:min(at, len(r))])
	if !ok {
		return time.Time{}, false
	}
	var clock isoClock
	if rest := r[min(at+1, len(r)):]; len(rest) > 0 {
		if clock, ok = isoTime(rest); !ok {
			return time.Time{}, false
		}
		// Only a date that was valid moves on to the next day
		if clock.nextDay && month >= 1 && month <= 12 && day <= isoDays(year, month) {
			day++
			if day > isoDays(year, month) {
				day, month = 1, month+1
				if month > 12 {
					month, year = 1, year+1
				}
			}
		}
	}
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 || day > isoDays(year, month) ||
		clock.hour > 23 || clock.minute > 59 || clock.second > 59 {
		return time.Time{}, false
	}
	wall := time.Date(year, time.Month(month), day, clock.hour, clock.minute, clock.second, clock.micro*1000, time.UTC)
	if !clock.zoned {
		return time.Unix(isoLocal(wall.Unix(), local), int64(clock.micro)*1000).In(local), true
	}
	instant := wall.Add(-clock.offset)
	if clock.offset == 0 || clock.offset%time.Second != 0 {
		return instant.UTC(), true
	}
	return instant.In(time.FixedZone("", int(clock.offset/time.Second))), true
}

// isoSeparator returns the place of the character between the date and the time, worked out from the shape of the date the way
// datetime.fromisoformat works it out. It returns false for a week date that a dash ends too early
func isoSeparator(r []rune) (int, bool) {
	n := len(r)
	switch {
	case n == 7:
		return 7, true
	case r[4] == '-' && r[5] != 'W':
		return 10, true
	case r[4] == '-' && n > 8 && r[8] == '-':
		switch {
		case n == 9:
			return 0, false
		case n > 10 && isoDigit(r[10]):
			return 8, true
		}
		return 10, true
	case r[4] == '-':
		return 8, true
	case r[4] != 'W':
		return 8, true
	}
	at := 7
	for at < n && isoDigit(r[at]) {
		at++
	}
	switch {
	case at < 9:
		return at, true
	case at%2 == 0:
		return 7, true
	}
	return 8, true
}

// isoDate reads a date of 7, 8 or 10 ASCII characters into its year, month and day, which the caller checks for range. A week date
// reads as the day it names, already checked
func isoDate(r []rune) (year, month, day int, ok bool) {
	if n := len(r); n != 7 && n != 8 && n != 10 {
		return 0, 0, 0, false
	}
	if !isoASCII(r) {
		return 0, 0, 0, false
	}
	if year, ok = isoNumber(r, 0, 4); !ok {
		return 0, 0, 0, false
	}
	dashed := r[4] == '-'
	at := 4
	if dashed {
		at++
	}
	if at < len(r) && r[at] == 'W' {
		week, ok := isoNumber(r, at+1, 2)
		if !ok {
			return 0, 0, 0, false
		}
		at += 3
		weekday := 1
		if len(r) > at {
			if (r[at] == '-') != dashed {
				return 0, 0, 0, false
			}
			if dashed {
				at++
			}
			if weekday, ok = isoNumber(r, at, 1); !ok {
				return 0, 0, 0, false
			}
		}
		return isoWeek(year, week, weekday)
	}
	if month, ok = isoNumber(r, at, 2); !ok {
		return 0, 0, 0, false
	}
	at += 2
	if (at < len(r) && r[at] == '-') != dashed {
		return 0, 0, 0, false
	}
	if dashed {
		at++
	}
	if day, ok = isoNumber(r, at, 2); !ok {
		return 0, 0, 0, false
	}
	return year, month, day, true
}

// isoWeek returns the date of the weekday in the ISO week of year, where week 1 is the week with the year's first Thursday. Week 53
// exists only in a year that starts on a Thursday, and in a leap year that starts on a Wednesday
func isoWeek(year, week, weekday int) (int, int, int, bool) {
	if year < 1 || year > 9999 {
		return 0, 0, 0, false
	}
	first := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	long := first.Weekday() == time.Thursday || first.Weekday() == time.Wednesday && isoLeap(year)
	if week < 1 || week > 53 || week == 53 && !long || weekday < 1 || weekday > 7 {
		return 0, 0, 0, false
	}
	fromMonday := (int(first.Weekday()) + 6) % 7
	monday := first.AddDate(0, 0, -fromMonday)
	if fromMonday > 3 {
		monday = monday.AddDate(0, 0, 7)
	}
	date := monday.AddDate(0, 0, (week-1)*7+weekday-1)
	return date.Year(), int(date.Month()), date.Day(), true
}

// isoTime reads the time half of an ISO 8601 text: the clock, then a Z or an offset. The first dash, else the first plus, else the
// first Z starts the offset, as datetime.fromisoformat looks for it
func isoTime(r []rune) (isoClock, bool) {
	var clock isoClock
	if len(r) < 2 || !isoASCII(r) {
		return clock, false
	}
	mark := 0
	for _, sign := range [...]rune{'-', '+', 'Z'} {
		if i := slices.Index(r, sign); i >= 0 {
			mark = i + 1
			break
		}
	}
	fields := r
	if mark > 0 {
		fields = r[:mark-1]
	}
	parts, ok := isoFields(fields)
	if !ok {
		return clock, false
	}
	clock.hour, clock.minute, clock.second, clock.micro = parts[0], parts[1], parts[2], parts[3]
	if clock.hour == 24 {
		if clock.minute != 0 || clock.second != 0 || clock.micro != 0 {
			return clock, false
		}
		clock.hour, clock.nextDay = 0, true
	}
	switch {
	case mark == len(r) && r[len(r)-1] == 'Z':
		clock.zoned = true
	case mark > 0:
		zone := r[mark:]
		if n := len(zone); n == 0 || n == 1 || n == 3 || r[mark-1] == 'Z' {
			return clock, false
		}
		parts, ok := isoFields(zone)
		if !ok {
			return clock, false
		}
		offset := time.Duration(parts[0])*time.Hour + time.Duration(parts[1])*time.Minute + time.Duration(parts[2])*time.Second +
			time.Duration(parts[3])*time.Microsecond
		if offset >= 24*time.Hour {
			return clock, false
		}
		if r[mark-1] == '-' {
			offset = -offset
		}
		clock.zoned, clock.offset = true, offset
	}
	return clock, true
}

// isoFields reads HH, HH:MM or HHMM, or HH:MM:SS or HHMMSS with an optional fraction after a dot or a comma, into the hours, minutes,
// seconds and microseconds. The first six digits of the fraction count and the digits past them must still be digits
func isoFields(r []rune) ([4]int, bool) {
	var parts [4]int
	at, colons := 0, false
	for i := range 3 {
		value, ok := isoNumber(r, at, 2)
		if !ok {
			return parts, false
		}
		parts[i] = value
		at += 2
		if i == 0 {
			colons = at < len(r) && r[at] == ':'
		}
		if at >= len(r) || i == 2 {
			break
		}
		if colons {
			if r[at] != ':' {
				return parts, false
			}
			at++
		}
	}
	if at < len(r) {
		if r[at] != '.' && r[at] != ',' {
			return parts, false
		}
		digits := r[at+1:]
		if len(digits) == 0 || slices.ContainsFunc(digits, func(c rune) bool { return !isoDigit(c) }) {
			return parts, false
		}
		take := min(len(digits), 6)
		micro, _ := isoNumber(digits, 0, take)
		for range 6 - take {
			micro *= 10
		}
		parts[3] = micro
	}
	return parts, true
}

// isoNumber reads the count ASCII digits of r that start at from as a decimal number, and false when r holds fewer or a character
// that is not one
func isoNumber(r []rune, from, count int) (int, bool) {
	if from < 0 || from+count > len(r) {
		return 0, false
	}
	value := 0
	for _, c := range r[from : from+count] {
		if !isoDigit(c) {
			return 0, false
		}
		value = value*10 + int(c-'0')
	}
	return value, true
}

// isoDigit reports whether c is an ASCII digit
func isoDigit(c rune) bool {
	return c >= '0' && c <= '9'
}

// isoASCII reports whether every code point of r is ASCII
func isoASCII(r []rune) bool {
	return !slices.ContainsFunc(r, func(c rune) bool { return c > 0x7f })
}

// isoLeap reports whether year is a leap year of the Gregorian calendar
func isoLeap(year int) bool {
	return year%4 == 0 && (year%100 != 0 || year%400 == 0)
}

// isoDays returns the days in month of year
func isoDays(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// isoLocal returns the Unix second at which the clock of local reads wall, given as seconds since 1970 on that clock, the way Python's
// datetime.timestamp picks it for a time without an offset: of two readings the earlier, and for a reading the clock skips, the one
// the offset before the change gives
func isoLocal(wall int64, local *time.Location) int64 {
	reading := func(u int64) int64 {
		_, offset := time.Unix(u, 0).In(local).Zone()
		return u + int64(offset)
	}
	a := reading(wall) - wall
	u1 := wall - a
	t1 := reading(u1)
	var b int64
	if t1 == wall {
		// One reading found, so look a day earlier for the offset of an earlier reading
		u2 := u1 - 24*60*60
		b = reading(u2) - u2
		if a == b {
			return u1
		}
	} else {
		b = t1 - u1
	}
	u2 := wall - b
	if reading(u2) == wall {
		return u2
	}
	if t1 == wall {
		return u1
	}
	// Neither offset gives a reading of wall, so the clock skips it
	return max(u1, u2)
}
