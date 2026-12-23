package sessions

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// ImportMaxSessions caps sessions per import payload (enforced by callers before entry validation).
	ImportMaxSessions = 500
	// ImportMaxMessages caps messages per imported session.
	ImportMaxMessages = 10_000
	// ImportMaxTotalMessages caps total messages across all sessions in an import payload.
	ImportMaxTotalMessages = 50_000
	// ImportMaxSessionBytes caps compact JSON size per imported session (excluding timings).
	ImportMaxSessionBytes = 5 << 20
	// ImportMaxTotalBytes caps compact JSON size across an entire import payload.
	ImportMaxTotalBytes = 25 << 20
)

const (
	// InstantFloor is the timestamp trust window lower bound (1970-01-01 UTC).
	InstantFloor = 0.0
	// InstantCeiling is the timestamp trust window upper bound (early 2103, fitting in uint32).
	InstantCeiling = 4_200_000_000.0
)

var (
	// importSessionText lists session fields that must be strings or nil.
	importSessionText = []string{"parent_session_id", "source", "user_id", "model", "system_prompt", "end_reason", "cwd", "git_branch",
		"git_repo_root", "billing_provider", "billing_base_url", "billing_mode", "cost_status", "cost_source", "pricing_version", "title",
		"project_id"}
	// importMessageText lists message fields that must be strings or nil (role has its own non-empty check).
	importMessageText = []string{"tool_call_id", "tool_name", "effect_disposition", "finish_reason", "reasoning", "reasoning_content",
		"platform_message_id", "message_id"}
	// importMessageJSON lists message fields containing JSON strings or decoded JSON values.
	importMessageJSON = []string{"reasoning_details", "codex_reasoning_items", "codex_message_items", "absorbed_message_uids",
		"tool_call_uids"}
	// importInts lists session counter fields that must fit in int64 when integral.
	importInts = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "api_call_count"}
	// importFloats lists session numeric fields that must be finite when floats.
	importFloats = []string{"ended_at", "estimated_cost_usd", "actual_cost_usd"}
)

// ImportItem represents a validated and normalized import payload entry ready for storage.
type ImportItem struct {
	Index    int
	Session  *jsonx.Object
	Messages []*jsonx.Object
}

// ImportProblem describes a validation error for a single import payload entry.
type ImportProblem struct {
	Index     int    `json:"index"`
	Error     string `json:"error"`
	SessionID string `json:"session_id,omitempty"`
}

// ImportCheck validates import payload entries sequentially while tracking seen IDs and cumulative message/byte totals.
type ImportCheck struct {
	seen     map[string]bool
	count    int
	messages int
	bytes    int
}

// ValidateImport validates all entries in an import payload without mutating inputs, returning normalized items and all problems found.
func ValidateImport(entries []any) ([]ImportItem, []ImportProblem) {
	var check ImportCheck
	var items []ImportItem
	var problems []ImportProblem
	for _, raw := range entries {
		item, problem := check.Check(raw)
		if problem != nil {
			problems = append(problems, *problem)
			continue
		}
		items = append(items, item)
	}
	return items, problems
}

// Check validates and normalizes the next entry in order, updating cumulative byte and message totals as checks pass.
func (c *ImportCheck) Check(raw any) (ImportItem, *ImportProblem) {
	index := c.count
	c.count++
	object, isObject := importObject(raw)
	var id string
	var err error
	if isObject {
		id, err = importID(object)
	}
	var item ImportItem
	if err == nil {
		item, err = c.entry(object, isObject, id)
	}
	if err != nil {
		return ImportItem{}, &ImportProblem{Index: index, Error: err.Error(), SessionID: id}
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[id] = true
	item.Index = index
	return item, nil
}

// entry validates a single entry against object, ID, message list, size, and field rules.
func (c *ImportCheck) entry(raw *jsonx.Object, isObject bool, id string) (ImportItem, error) {
	switch {
	case !isObject:
		return ImportItem{}, errors.New("The session must be a JSON object.")
	case id == "":
		return ImportItem{}, errors.New("The session is missing an id. Every imported session requires an id.")
	case c.seen[id]:
		return ImportItem{}, errors.New("Duplicate session id in import. Each session must have a unique id.")
	}
	listed := raw.Value("messages")
	if !importTruthy(listed) {
		listed = []any{}
	}
	messages, ok := importItems(listed)
	switch {
	case !ok:
		return ImportItem{}, errors.New("session.messages must be a list.")
	case len(messages) > ImportMaxMessages:
		return ImportItem{}, fmt.Errorf("The session exceeds the limit of %s messages per imported session.",
			strs.Number(ImportMaxMessages))
	case slices.ContainsFunc(messages, func(message any) bool { return jsonx.KindOf(message) != jsonx.KindDict }):
		return ImportItem{}, errors.New("Every message in the session must be a JSON object.")
	}
	decoded, size, err := importMeasure(raw)
	if err != nil {
		return ImportItem{}, fmt.Errorf("Failed to serialize session as JSON: %s", err)
	}
	if size > ImportMaxSessionBytes {
		return ImportItem{}, fmt.Errorf("The session exceeds the %s size limit per imported session.", strs.Bytes(ImportMaxSessionBytes))
	}
	c.bytes += size
	if c.bytes > ImportMaxTotalBytes {
		return ImportItem{}, fmt.Errorf("Import size exceeds the %s total limit.",
			strs.Bytes(ImportMaxTotalBytes))
	}
	session := jsonx.NewObject()
	for _, key := range raw.Keys() {
		switch key {
		case "messages":
			// Normalized messages are returned separately in ImportItem.Messages.
		case "timings":
			session.Set(key, raw.Value(key))
		default:
			session.Set(key, decoded.Value(key))
		}
	}
	var normalized []any
	if len(messages) > 0 {
		normalized, _ = decoded.Value("messages").([]any)
	}
	item, err := importSession(session, id, normalized)
	if err != nil {
		return ImportItem{}, err
	}
	c.messages += len(item.Messages)
	if c.messages > ImportMaxTotalMessages {
		return ImportItem{}, fmt.Errorf("Import exceeds the %s total message limit.",
			strs.Number(ImportMaxTotalMessages))
	}
	return item, nil
}

// importMeasure serializes raw (excluding timings) as compact UTF-8 JSON to measure byte size and re-decodes it via DecodeLoose.
func importMeasure(raw *jsonx.Object) (*jsonx.Object, int, error) {
	measured := jsonx.NewObject()
	for _, key := range raw.Keys() {
		if key != "timings" {
			measured.Set(key, raw.Value(key))
		}
	}
	data, err := jsonx.Dumps(measured, jsonx.Style{Compact: true, Unicode: true})
	if err != nil {
		return nil, 0, err
	}
	if !utf8.Valid(data) {
		return nil, 0, errors.New("Contains invalid UTF-8 text.")
	}
	decoded, err := jsonx.DecodeLoose(data)
	if err != nil {
		return nil, 0, err
	}
	object, _ := decoded.(*jsonx.Object)
	return object, len(data), nil
}

// importSession validates and normalizes session fields and messages in fixed validation order.
func importSession(session *jsonx.Object, id string, messages []any) (ImportItem, error) {
	session.Set("id", id)
	config, err := importConfig(session.Value("model_config"))
	if err != nil {
		return ImportItem{}, err
	}
	session.Set("model_config", config)
	for _, field := range importSessionText {
		if err := importText(session, field, "session."+field); err != nil {
			return ImportItem{}, err
		}
	}
	if at := session.Value("started_at"); at != nil {
		if _, ok := StoredInstant(at, id, "session.started_at"); !ok {
			return ImportItem{}, untrusted("session.started_at")
		}
	}
	for _, field := range importFloats {
		if f, ok := session.Value(field).(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
			return ImportItem{}, notFinite("session." + field)
		}
	}
	for _, field := range importInts {
		if n, ok := session.Value(field).(*big.Int); ok && !n.IsInt64() {
			return ImportItem{}, outOfRange("session." + field)
		}
	}
	out := make([]*jsonx.Object, len(messages))
	for i, raw := range messages {
		message, _ := raw.(*jsonx.Object)
		if err := importMessage(message, i, id); err != nil {
			return ImportItem{}, err
		}
		out[i] = message
	}
	return ImportItem{Session: session, Messages: out}, nil
}

// importMessage validates and normalizes a single message in fixed validation order.
func importMessage(message *jsonx.Object, index int, session string) error {
	path := "session.messages[" + strconv.Itoa(index) + "]"
	if role, ok := message.Value("role").(string); !ok || role == "" {
		return fmt.Errorf("%s.role must be a non-empty string.", path)
	}
	for _, field := range importMessageText {
		if err := importText(message, field, path+"."+field); err != nil {
			return err
		}
	}
	count := message.Value("token_count")
	if count != nil {
		// PyInt rejects infinity with ErrOverflow, so treat it like any other non-integer token_count.
		n, err := jsonx.PyInt(count)
		if err != nil {
			return fmt.Errorf("%s.token_count must be an integer or null.", path)
		}
		if !n.IsInt64() {
			return outOfRange(path + ".token_count")
		}
		count = n.Int64()
	}
	message.Set("token_count", count)
	if at := message.Value("timestamp"); at != nil {
		if _, ok := StoredInstant(at, session, path+".timestamp"); !ok {
			return untrusted(path + ".timestamp")
		}
	}
	// Validate numeric content only when scalar; list/object parts are stored as text.
	switch content := message.Value("content").(type) {
	case *big.Int:
		if !content.IsInt64() {
			return outOfRange(path + ".content")
		}
	case float64:
		if math.IsNaN(content) || math.IsInf(content, 0) {
			return notFinite(path + ".content")
		}
	}
	for _, field := range importMessageJSON {
		if err := importSidecar(message.Value(field), path+"."+field); err != nil {
			return err
		}
	}
	return nil
}

// importText verifies that key's value is a string or nil and ensures key is explicitly set on object.
func importText(object *jsonx.Object, key, path string) error {
	value := object.Value(key)
	if _, ok := value.(string); !ok && value != nil {
		return fmt.Errorf("%s must be a string or null.", path)
	}
	object.Set(key, value)
	return nil
}

// importConfig validates model_config as a JSON object with finite numbers and returns it as JSON text or nil.
func importConfig(value any) (any, error) {
	const path = "session.model_config"
	switch config := value.(type) {
	case nil:
		return nil, nil
	case string:
		parsed, err := jsonx.DecodeLoose([]byte(config))
		if err != nil {
			return nil, fmt.Errorf("%s must be valid JSON: %s", path, err)
		}
		if found, ok := nonFinitePath(parsed, path); ok {
			return nil, notFinite(found)
		}
		if _, ok := parsed.(*jsonx.Object); !ok {
			return nil, fmt.Errorf("%s must be a JSON object.", path)
		}
		return config, nil
	case *jsonx.Object:
		if found, ok := nonFinitePath(config, path); ok {
			return nil, notFinite(found)
		}
		data, err := jsonx.Dumps(config, jsonx.Style{})
		if err != nil {
			return nil, fmt.Errorf("Failed to serialize %s as JSON: %s", path, err)
		}
		return string(data), nil
	}
	return nil, fmt.Errorf("%s must be a JSON object.", path)
}

// importSidecar validates a message JSON sidecar field for finite numbers and integer/nesting limits.
// Unparseable JSON text is preserved verbatim for fallback handling.
func importSidecar(value any, path string) error {
	text, ok := value.(string)
	if !ok {
		if found, ok := nonFinitePath(value, path); ok {
			return notFinite(found)
		}
		return nil
	}
	parsed, err := jsonx.DecodeLoose([]byte(text))
	if _, malformed := errors.AsType[*jsonx.DecodeError](err); malformed {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s contains unreadable JSON: %s", path, err)
	}
	if found, ok := nonFinitePath(parsed, path); ok {
		return notFinite(found)
	}
	return nil
}

// nonFinitePath iteratively walks value and returns the dot/bracket path to the first NaN or Inf encountered.
func nonFinitePath(value any, path string) (string, bool) {
	type pending struct {
		value any
		path  string
	}
	stack := []pending{{value, path}}
	for len(stack) > 0 {
		at := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch x := at.value.(type) {
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return at.path, true
			}
		case *jsonx.Object:
			for _, key := range x.Keys() {
				stack = append(stack, pending{x.Value(key), at.path + "." + key})
			}
		case []any:
			for i, child := range x {
				stack = append(stack, pending{child, at.path + "[" + strconv.Itoa(i) + "]"})
			}
		}
	}
	return "", false
}

func notFinite(path string) error {
	return fmt.Errorf("%s must be a finite number.", path)
}

func outOfRange(path string) error {
	return fmt.Errorf("%s must fit in a signed 64-bit integer.", path)
}

func untrusted(path string) error {
	return fmt.Errorf("%s must be a Unix time in seconds from %s to %s.", path, strs.Number(InstantFloor), strs.Number(InstantCeiling))
}

// importID extracts and strips the session id matching Python's str(raw.get("id") or "").strip().
func importID(object *jsonx.Object) (string, error) {
	id := object.Value("id")
	if !importTruthy(id) {
		return "", nil
	}
	text, err := jsonx.PyStr(id)
	if err != nil {
		return "", fmt.Errorf("Invalid session id: %s", err)
	}
	return jsonx.PyStrip(text), nil
}

// importObject converts a dict-like value into a *jsonx.Object (with sorted keys for Go maps).
func importObject(v any) (*jsonx.Object, bool) {
	if jsonx.KindOf(v) != jsonx.KindDict {
		return nil, false
	}
	r := reflect.ValueOf(v)
	for r.Kind() == reflect.Pointer || r.Kind() == reflect.Interface {
		if object, ok := r.Interface().(*jsonx.Object); ok {
			return object, true
		}
		r = r.Elem()
	}
	keys := r.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
	object := jsonx.NewObject()
	for _, key := range keys {
		object.Set(key.String(), r.MapIndex(key).Interface())
	}
	return object, true
}

// importItems converts a list-like value into a []any slice.
func importItems(v any) ([]any, bool) {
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
	out := make([]any, r.Len())
	for i := range out {
		out[i] = r.Index(i).Interface()
	}
	return out, true
}

// importTruthy evaluates Python truthiness for v.
func importTruthy(v any) bool {
	switch jsonx.KindOf(v) {
	case jsonx.KindNone:
		return false
	case jsonx.KindBool, jsonx.KindInt:
		n, err := jsonx.PyInt(v)
		return err == nil && n.Sign() != 0
	case jsonx.KindFloat:
		f, err := jsonx.PyFloat(v)
		return err == nil && f != 0
	case jsonx.KindStr:
		text, err := jsonx.PyStr(v)
		return err == nil && text != ""
	case jsonx.KindList:
		items, _ := importItems(v)
		return len(items) > 0
	case jsonx.KindDict:
		object, _ := importObject(v)
		return object.Len() > 0
	}
	r := reflect.ValueOf(v)
	for r.Kind() == reflect.Pointer || r.Kind() == reflect.Interface {
		r = r.Elem()
	}
	switch r.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return r.Len() > 0
	}
	return true
}

// StoredInstant parses value in Unix seconds and verifies that it falls within [InstantFloor, InstantCeiling].
// Nil and empty strings return false silently, while invalid or out-of-range values log a warning and return false. Negative zero normalizes to 0.
func StoredInstant(value any, session, field string) (float64, bool) {
	var epoch float64
	var err error
	switch at := value.(type) {
	case time.Time:
		epoch = float64(at.Unix()) + float64(at.Nanosecond())/1e9
	default:
		switch jsonx.KindOf(value) {
		case jsonx.KindNone:
			return 0, false
		case jsonx.KindStr:
			if text, _ := jsonx.PyStr(value); text == "" {
				return 0, false
			}
		}
		epoch, err = jsonx.PyFloat(value)
	}
	if err != nil || !Trusted(epoch) {
		warning := log.Warn().Str("field", field).Str("value", shownValue(value))
		if session != "" {
			warning = warning.Str("session", session)
		}
		warning.Msg("Ignored timestamp outside trusted range")
		return 0, false
	}
	if epoch == 0 {
		// Normalize -0.0 to +0.0.
		epoch = 0
	}
	return epoch, true
}

// Trusted reports whether seconds is within [InstantFloor, InstantCeiling] (returns false for NaN).
func Trusted(seconds float64) bool {
	return seconds >= InstantFloor && seconds <= InstantCeiling
}

// shownValue formats v for logging, truncated to 200 characters with "...".
func shownValue(v any) string {
	var text string
	if s, ok := v.(string); ok {
		text = strconv.Quote(s)
	} else if repr, err := jsonx.PyStr(v); err == nil {
		text = repr
	} else {
		text = err.Error()
	}
	count := 0
	for i := range text {
		if count == 200 {
			return text[:i] + "..."
		}
		count++
	}
	return text
}
