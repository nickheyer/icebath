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

// Local session bindings reserve the session row, routing key, and launch policy atomically as a creation receipt.
// API bindings link an API route and optional declared conversation key; history-control bindings authorize unreceipted sessions.

// APISource and RoomSource identify API server sessions and hosted room member sessions (hidden along with the room title).
// Stored API receipts missing storage_source default to APISource.
const (
	APISource  = "api_server"
	RoomSource = "bot_room"
)

// NewBinding stores the inputs Reserve saves for a local session creation receipt.
// Stores read source, model, cwd, request_json, client_env_json, and client_env_rules_json from Policy, and session_id, created_at,
// updated_at, and origin.chat_id from Entry, preserving all other caller fields verbatim.
type NewBinding struct {
	// Profile is the owning profile ID.
	Profile string
	// Principal is the sender reserving the session.
	Principal Principal
	// Request is the creation request ID.
	Request string
	// Session is the creation session ID (LocalID for new sessions, or the adopted session ID).
	Session string
	// Route is the routing key assigned to the session.
	Route string
	// Entry is the routing entry stored under Route, with session_id equal to Session.
	Entry map[string]any
	// Policy is the frozen launch policy stored with the session.
	Policy map[string]any
	// CreatedSource overrides Policy["source"] as the creation surface label when non-empty.
	CreatedSource string
	// Adopted is set only during adoption to the unreceipted local session ID (matching Session).
	Adopted string
	// Lineage is set only during adoption to initialize the session chain; non-nil empty slices are rejected.
	Lineage []string
	// Settings supplies initial model settings for newly inserted rows (e.g. client shell under sessions.ClientKey); ignored on replay or adoption.
	Settings map[string]any
}

// Validate checks identity fields, Policy keys, Entry session_id/timestamps/origin, and Lineage before opening a transaction.
func (b NewBinding) Validate() error {
	identity := [...]struct{ field, value string }{
		{"profile_id", b.Profile}, {"principal_id", string(b.Principal)}, {"request_id", b.Request}, {"session_id", b.Session},
		{"route", b.Route},
	}
	for _, text := range identity {
		if text.value == "" {
			return fault.Refuse(fault.ReasonInvalidParams, text.field, "value is empty")
		}
	}
	if source, ok := bindText(b.Policy["source"]); !ok || source == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.source", "policy source must be a non-empty string")
	}
	if _, ok := bindText(b.Policy["request_json"]); !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.request_json",
			"policy.request_json must be a string")
	}
	for _, name := range [...]string{"model", "cwd"} {
		value, present := b.Policy[name]
		if !present {
			return fault.Refuse(fault.ReasonInvalidParams, "policy."+name, "policy."+name+" must be present as string or null")
		}
		if _, ok := bindText(value); !ok && jsonx.KindOf(value) != jsonx.KindNone {
			return fault.Refuse(fault.ReasonInvalidParams, "policy."+name, "value must be string or null")
		}
	}
	if !jsonx.Equal(b.Entry["session_id"], b.Session) {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.session_id",
			"entry.session_id must equal session_id")
	}
	if err := bindStamp(b.Entry["created_at"], "entry.created_at"); err != nil {
		return err
	}
	if err := bindStamp(b.Entry["updated_at"], "entry.updated_at"); err != nil {
		return err
	}
	if _, get, ok := jsonObject(b.Entry["origin"]); !ok || !bindChat(get) {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.origin", "entry.origin must be an object with a truthy chat_id")
	}
	if b.Lineage != nil && len(b.Lineage) == 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "lineage", "lineage cannot be empty when set")
	}
	return nil
}

// Binding represents a stored local creation receipt; Entry.session_id advances as compression and resets append to Lineage.
type Binding struct {
	// Profile is the owning profile ID.
	Profile string
	// Principal is the sender that reserved the session.
	Principal Principal
	// Request is the creation request ID.
	Request string
	// Session is the root creation ID identifying the local conversation.
	Session string
	// Route is the conversation routing key.
	Route string
	// Entry is the routing entry pointing to the active transcript via session_id.
	Entry map[string]any
	// Policy is the frozen launch policy.
	Policy map[string]any
	// Lineage lists session IDs from Session to the active transcript (defaults to [Session] if omitted).
	Lineage []string
	// Adopted is the adopted session ID (matching Session), or empty if created fresh.
	Adopted string
}

// Target returns Entry["session_id"] formatted via Python str semantics, or "" if missing or null.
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

// Receipt returns a deep-copied JSON map representation of b suitable for ReadBinding round-tripping.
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

// ReadBinding decodes a JSON receipt object into a Binding, returning storage_unavailable if required fields or types are invalid.
func ReadBinding(receipt any) (Binding, error) {
	_, get, ok := jsonObject(receipt)
	if !ok {
		return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "stored receipt is not an object")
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
			return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, text.key, "stored receipt field must be a string")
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
			return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, object.key, "stored receipt field must be an object")
		}
	}
	adopted, _, ok := bindOptional(get, "adopted_session_id")
	if !ok {
		return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "adopted_session_id",
			"adopted_session_id must be string or null")
	}
	binding.Adopted = adopted
	binding.Lineage = []string{binding.Session}
	if lineage, found := get("lineage"); found {
		segments, ok := bindList(lineage)
		if !ok {
			return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "stored lineage must be a list of strings")
		}
		binding.Lineage = make([]string, len(segments))
		for i, segment := range segments {
			if binding.Lineage[i], ok = bindText(segment); !ok {
				return Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "stored lineage must be a list of strings")
			}
		}
	}
	return binding, nil
}

// Reserved is returned by Reserve with the stored Binding and Created indicating whether a new receipt was inserted.
type Reserved struct {
	Binding Binding
	Created bool
}

// Lineage pairs a receipt's root creation ID (Owner) with its ordered session Segments.
type Lineage struct {
	Owner    string
	Segments []string
}

// Marks summarizes creation receipt, adoption binding, and lineage owner metadata for a session.
type Marks struct {
	// Receipt indicates a creation receipt exists for the session.
	Receipt bool
	// Adopted indicates an adoption binding exists for the session.
	Adopted bool
	// Owner is the lineage owner of the queried session when requested and Receipt or Adopted is true.
	Owner string
}

// Adoptable lists unrouted local sessions eligible for native resume adoption alongside already-bound IDs.
type Adoptable struct {
	// IDs lists LocalSources sessions ordered by start time then ID.
	IDs []string
	// Bound contains session IDs with an existing creation receipt or adoption binding.
	Bound map[string]bool
}

// HandedOff identifies a receipt released to a chat lane (Row) and the lane's source label.
type HandedOff struct {
	Row, Source string
}

// HistoryCheck configures authorization parameters for AuthorizeHistory.
type HistoryCheck struct {
	// Session is the target session ID.
	Session string
	// Profile is the caller's active profile, stored beside Subject when writing a history-control binding.
	Profile string
	// Subject is the caller's owner stamp.
	Subject string
	// MayCreate reports whether the caller may create sessions, required for unreceipted history without a binding.
	MayCreate bool
	// Native contains the native transport claim check result, or nil to skip the claim check (as in session listings).
	Native *bool
}

// NewAPIBinding stores the parameters for BindAPI to bind an API or room session route.
type NewAPIBinding struct {
	// Session is the target session ID.
	Session string
	// Route is the routing key assigned to the session.
	Route string
	// Source is APISource or RoomSource.
	Source string
	// Title is the room title (required for RoomSource bindings).
	Title string
	// Declared is the declared conversation key from the request, or empty.
	Declared string
	// Caller is the verified session key used to adopt an existing row matching that key, or empty.
	Caller string
	// Origin provides origin.user_id for newly inserted rows.
	Origin map[string]any
	// Entry is the routing entry stored under Route, with session_id equal to Session.
	Entry map[string]any
	// Receipt is the JSON binding receipt; BindAPI populates declared_key from Declared if omitted.
	Receipt map[string]any
	// Started is the start timestamp assigned when inserting a new row.
	Started time.Time
}

// Validate checks required strings, RoomSource title, origin.user_id, Entry fields, and Receipt fields before BindAPI writes.
func (b NewAPIBinding) Validate() error {
	identity := [...]struct{ field, value string }{{"session_id", b.Session}, {"route", b.Route}, {"storage_source", b.Source}}
	for _, text := range identity {
		if text.value == "" {
			return fault.Refuse(fault.ReasonInvalidParams, text.field, "value is empty")
		}
	}
	if b.Source == RoomSource && b.Title == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "title", "room binding requires a title")
	}
	if _, ok := bindText(b.Origin["user_id"]); !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "origin.user_id", "origin.user_id must be a string")
	}
	if !jsonx.Equal(b.Entry["session_id"], b.Session) {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.session_id", "entry.session_id must equal session_id")
	}
	if err := bindStamp(b.Entry["created_at"], "entry.created_at"); err != nil {
		return err
	}
	if err := bindStamp(b.Entry["updated_at"], "entry.updated_at"); err != nil {
		return err
	}
	if !jsonx.Equal(b.Receipt["session_id"], b.Session) {
		return fault.Refuse(fault.ReasonInvalidParams, "receipt.session_id", "receipt.session_id must equal session_id")
	}
	if declared := b.Receipt["declared_key"]; jsonx.KindOf(declared) != jsonx.KindNone && !jsonx.Equal(declared, b.Declared) {
		return fault.Refuse(fault.ReasonInvalidParams, "receipt.declared_key", "receipt.declared_key must match declared key")
	}
	return nil
}

// APIBinding is a decoded API binding receipt returned by ReadAPIBinding.
type APIBinding struct {
	Profile, Session, Route string
	Entry                   map[string]any
	// Declared is the declared conversation key, or empty if unset.
	Declared string
	// Source is the storage source (defaults to APISource when absent; empty when stored as null).
	Source string
	// Room stores the 4-part hosted room identity used by RoomID, or nil if absent.
	Room *[4]string
	// RoomGeneration is the room member session generation (0 when absent).
	RoomGeneration int
}

// ReadAPIBinding decodes a stored JSON API binding receipt, returning storage_unavailable if invalid.
func ReadAPIBinding(stored string) (APIBinding, error) {
	value, err := jsonx.DecodeLoose([]byte(stored))
	if err != nil {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "stored API binding receipt is not valid JSON")
	}
	_, get, ok := jsonObject(value)
	if !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json",
			"stored API binding receipt is not an object")
	}
	var binding APIBinding
	texts := [...]struct {
		key  string
		into *string
	}{{"profile_id", &binding.Profile}, {"session_id", &binding.Session}, {"route", &binding.Route}}
	for _, text := range texts {
		found, _ := get(text.key)
		if *text.into, ok = bindText(found); !ok {
			return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, text.key, "stored API binding field must be a string")
		}
	}
	entry, _ := get("entry")
	if binding.Entry, ok = bindPlain(entry, 0).(map[string]any); !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "entry", "stored API binding entry must be an object")
	}
	declared, _, ok := bindOptional(get, "declared_key")
	if !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "declared_key", "declared_key must be string or null")
	}
	binding.Declared = declared
	source, _, ok := bindOptional(get, "storage_source")
	if !ok {
		return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "storage_source", "storage_source must be string or null")
	}
	// Missing storage_source defaults to APISource; an explicit null means no source.
	binding.Source = source
	if _, named := get("storage_source"); !named {
		binding.Source = APISource
	}
	if identity, found := get("room_identity"); found && jsonx.KindOf(identity) != jsonx.KindNone {
		parts, ok := bindList(identity)
		if !ok || len(parts) != 4 {
			return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "room_identity",
				"room_identity must be a list of four strings")
		}
		var room [4]string
		for i, part := range parts {
			if room[i], ok = bindText(part); !ok {
				return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "room_identity",
					"room_identity must be a list of four strings")
			}
		}
		binding.Room = &room
	}
	if generation, found := get("room_generation"); found {
		n, err := jsonx.PyInt(generation)
		if err != nil || !n.IsInt64() || int64(int(n.Int64())) != n.Int64() {
			return APIBinding{}, fault.Refuse(fault.ReasonStorageUnavailable, "room_generation", "room_generation must be an int")
		}
		binding.RoomGeneration = int(n.Int64())
	}
	return binding, nil
}

// Bindings manages receipted local creation bindings, API route bindings, and history-control bindings.
// Every method runs in a single transaction; fenced writes check the caller's epoch first and reject stale epochs with *fault.Stale.
type Bindings interface {
	// Reserve atomically reserves a local session row, route, and creation receipt, replaying matching retries with Created=false.
	// When Adopted is set, it binds an existing unrouted local session under owner (strict matching when owner is nil).
	Reserve(ctx context.Context, epoch Epoch, binding NewBinding, request map[string]any, owner *OwnerRule) (Reserved, error)
	// AdoptCompression appends unreceipted compression steps past expected's tip to the receipt and routing entry in one transaction.
	AdoptCompression(ctx context.Context, epoch Epoch, session string, expected Binding) error
	// ResetTarget performs a local /new reset from parent to the child session in entry, advancing lineage and runtime generation.
	ResetTarget(ctx context.Context, epoch Epoch, parent string, entry map[string]any) error
	// EndIdle sets ended_at and reason on target only if session has no pending admissions and neither ID has active workers, returning 0 or 1.
	EndIdle(ctx context.Context, epoch Epoch, session, target, reason string) (int, error)
	// BindAPI binds an API or room route, verifying epoch, gate, retired generations (walkedFrom), declared keys, and route ownership.
	BindAPI(ctx context.Context, epoch Epoch, binding NewAPIBinding, gate Gate, walkedFrom string) error
	// ReleaseHandedOff releases local receipts with target rows moved to a chat lane source in lanes, returning released IDs by owner.
	ReleaseHandedOff(ctx context.Context, epoch Epoch, lanes []string) (map[string]HandedOff, error)

	// HasHistory reports whether session has any messages, admissions, worker executions, or child sessions.
	HasHistory(ctx context.Context, session string) (bool, error)
	// Receipt returns the stored creation receipt for session, or storage_unavailable if missing or unreadable.
	Receipt(ctx context.Context, session string) (Binding, error)
	// LocalIDs returns all session IDs with a creation receipt in store order.
	LocalIDs(ctx context.Context) ([]string, error)
	// Lineages returns the owner ID and segments of every receipt storing a readable lineage.
	Lineages(ctx context.Context) ([]Lineage, error)
	// Marks reads receipt/adoption markers for session and, if lineageOf is non-empty and a marker exists, the lineage owner of lineageOf.
	Marks(ctx context.Context, session, lineageOf string) (Marks, error)
	// LineageOwner returns the creation ID with a receipt lineage containing session, or session itself if unreceipted.
	LineageOwner(ctx context.Context, session string) (string, error)
	// ConversationIDs returns deduplicated session IDs in session's local conversation, or [session] if unreceipted.
	ConversationIDs(ctx context.Context, session string) ([]string, error)
	// ValidateLineage verifies receipt's LocalID or adoption binding and lineage continuity against stored rows, returning its tip ID.
	ValidateLineage(ctx context.Context, receipt Binding) (string, error)
	// CompressionAdoptable reports whether AdoptCompression would append any compression steps for receipt.
	CompressionAdoptable(ctx context.Context, receipt Binding) (bool, error)
	// Restorable returns receipt with any adoptable compression steps appended and validated without modifying the store.
	Restorable(ctx context.Context, receipt Binding) (Binding, error)
	// AuthorizeHistory checks whether check may edit session's history under owner, running the native claim check when check.Native is non-nil.
	AuthorizeHistory(ctx context.Context, check HistoryCheck, owner *OwnerRule) (bool, error)
	// APIBinding returns the decoded API binding receipt for session, or nil if absent.
	APIBinding(ctx context.Context, session string) (*APIBinding, error)
	// DeclaredSession returns the session registered to declared conversation key, or false if unregistered.
	DeclaredSession(ctx context.Context, key string) (string, bool, error)
	// DeclaredGenerations returns all live declared conversation generations for base mapped by generation number.
	DeclaredGenerations(ctx context.Context, base string) (map[int]string, error)
	// AdoptionScan returns unrouted LocalSources candidates ordered by start time then ID, plus the already-bound session ID set.
	AdoptionScan(ctx context.Context) (Adoptable, error)
	// HistoryBinding returns the raw ControlBinding string for session, or false if absent.
	HistoryBinding(ctx context.Context, session string) (string, bool, error)
	// HandoffHead returns the local owner and compression tip session ID moved by /handoff of session.
	HandoffHead(ctx context.Context, session string) (owner, head string, err error)
	// BootIDs returns receipt IDs to restore at boot (open/missing/compressed targets, pending admissions, or stored viewer closes).
	BootIDs(ctx context.Context) ([]string, error)
}

// ParseISO parses an ISO 8601 date/time string using Python datetime.fromisoformat rules.
// Timestamps without an offset resolve in time.Local using earlier-reading / pre-transition DST semantics, returning invalid_params on failure.
func ParseISO(text string) (time.Time, error) {
	if at, ok := isoParse(isoRunes(text), time.Local); ok {
		return at, nil
	}
	return time.Time{}, fault.Refuse(fault.ReasonInvalidParams, "", "invalid ISO 8601 date/time: "+text)
}

// plainDepth caps bindPlain recursion depth to match jsonx decoding limits.
const plainDepth = 10000

// bindText returns v as a string if v is a JSON string.
func bindText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// bindTruthy reports Python truthiness for v (false for None, False, 0, and empty strings, lists, or objects).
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

// bindChat reports whether the origin object has a truthy chat_id.
func bindChat(get func(string) (any, bool)) bool {
	chat, _ := get("chat_id")
	return bindTruthy(chat)
}

// bindStamp validates that v is an ISO 8601 timestamp string, returning invalid_params for field otherwise.
func bindStamp(v any, field string) error {
	text, ok := bindText(v)
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, field, "value must be an ISO 8601 timestamp string")
	}
	if _, err := ParseISO(text); err != nil {
		return fault.Refuse(fault.ReasonInvalidParams, field, "invalid ISO 8601 timestamp: "+text)
	}
	return nil
}

// bindOptional reads key as an optional string (present=false for absent or null; ok=false for non-string non-null values).
func bindOptional(get func(string) (any, bool), key string) (text string, present, ok bool) {
	value, found := get(key)
	if !found || jsonx.KindOf(value) == jsonx.KindNone {
		return "", false, true
	}
	text, ok = bindText(value)
	return text, ok, ok
}

// bindList extracts slice elements when v is a JSON list.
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

// bindPlain deep-copies objects as map[string]any and lists as []any up to plainDepth.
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

// isoClock represents the parsed time-of-day and timezone offset components of an ISO 8601 timestamp.
type isoClock struct {
	hour, minute, second, micro int
	// zoned is true when Z or a numeric offset is present.
	zoned  bool
	offset time.Duration
	// nextDay is true for hour 24:00:00, which rolls over to 00:00:00 of the next day.
	nextDay bool
}

// isoRunes converts text to runes, decoding 3-byte surrogates and mapping invalid UTF-8 bytes to U+DCxx (Python surrogateescape).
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

// isoParse parses an ISO 8601 rune slice using local for naive timestamps.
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
		// Roll 24:00 forward only when the base date is valid.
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

// isoSeparator locates the date/time separator index using Python datetime.fromisoformat rules.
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

// isoDate parses a 7-, 8-, or 10-character ASCII date (standard or ISO week) into year, month, and day.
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

// isoWeek converts an ISO year, week, and weekday (Monday=1..Sunday=7) into a calendar date.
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

// isoTime parses the time-of-day and optional Z or +/- offset suffix from an ISO 8601 timestamp.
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

// isoFields parses HH, HH:MM, HHMM, HH:MM:SS, or HHMMSS with optional dot/comma fractional seconds (first 6 digits used).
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

// isoNumber parses count ASCII decimal digits starting at from.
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

// isoDigit reports whether c is an ASCII decimal digit.
func isoDigit(c rune) bool {
	return c >= '0' && c <= '9'
}

// isoASCII reports whether all runes in r are ASCII.
func isoASCII(r []rune) bool {
	return !slices.ContainsFunc(r, func(c rune) bool { return c > 0x7f })
}

// isoLeap reports whether year is a Gregorian leap year.
func isoLeap(year int) bool {
	return year%4 == 0 && (year%100 != 0 || year%400 == 0)
}

// isoDays returns the number of days in month of year.
func isoDays(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// isoLocal resolves wall-clock seconds in local using Python datetime.timestamp rules (earlier offset on fold, pre-transition on gap).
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
		// Check 24h earlier to detect a DST fold and prefer the earlier occurrence.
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
	// Neither offset resolves wall directly (DST gap).
	return max(u1, u2)
}
