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

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// ImportMaxSessions caps the sessions in one import payload. ValidateImport leaves this cap to its caller, which refuses a larger
	// payload before it validates any entry
	ImportMaxSessions = 500
	// ImportMaxMessages caps the messages in one imported session
	ImportMaxMessages = 10_000
	// ImportMaxTotalMessages caps the messages across every session in one import payload
	ImportMaxTotalMessages = 50_000
	// ImportMaxSessionBytes caps the compact JSON size for one imported session without its timings
	ImportMaxSessionBytes = 5 << 20
	// ImportMaxTotalBytes caps the compact JSON size across every session in one import payload
	ImportMaxTotalBytes = 25 << 20
)

const (
	// InstantFloor is the trust window's lower bound in Unix seconds: the start of 1970
	InstantFloor = 0.0
	// InstantCeiling is the trust window's upper bound in Unix seconds: a moment early in 2103. Every platform decodes it, because it fits
	// in an unsigned 32-bit integer
	InstantCeiling = 4_200_000_000.0
)

var (
	// importSessionText lists the session fields that must be text or null, parent_session_id first and then the session text fields
	importSessionText = []string{"parent_session_id", "source", "user_id", "model", "system_prompt", "end_reason", "cwd", "git_branch",
		"git_repo_root", "billing_provider", "billing_base_url", "billing_mode", "cost_status", "cost_source", "pricing_version", "title",
		"project_id"}
	// importMessageText lists the message fields that must be text or null. The role has its own stricter check
	importMessageText = []string{"tool_call_id", "tool_name", "effect_disposition", "finish_reason", "reasoning", "reasoning_content",
		"platform_message_id", "message_id"}
	// importMessageJSON lists the message fields that carry JSON, either as JSON text or as a decoded value
	importMessageJSON = []string{"reasoning_details", "codex_reasoning_items", "codex_message_items", "absorbed_message_uids",
		"tool_call_uids"}
	// importInts lists the session counters that must fit in a signed 64-bit integer when they are integers
	importInts = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "api_call_count"}
	// importFloats lists the session numbers that must be finite when they are floats
	importFloats = []string{"ended_at", "estimated_cost_usd", "actual_cost_usd"}
)

// ImportItem is an import payload entry that passed every check, normalized for the store. Index is the entry's place in the payload,
// from zero. Session has the entry's keys in their order, except messages: id is the trimmed id text, model_config is JSON text or nil,
// every checked text field is present as text or nil, and timings keeps the value given. Messages has the normalized messages in
// payload order, with every checked text field present as text or nil and token_count as an int64 or nil. Every other value is an
// *jsonx.Object, a []any, an int64, a *big.Int, a float64, a string, a bool or nil, the types from DecodeLoose.
type ImportItem struct {
	Index    int
	Session  *jsonx.Object
	Messages []*jsonx.Object
}

// ImportProblem reports an import payload entry that failed a check. Index is the entry's place in the payload, from zero, and Error is
// the sentence for the failed check. SessionID is the trimmed id text, and it stays empty when the entry has no usable id.
type ImportProblem struct {
	Index     int    `json:"index"`
	Error     string `json:"error"`
	SessionID string `json:"session_id,omitempty"`
}

// ImportCheck validates import payload entries in order. It keeps the accepted ids and the message and byte totals across entries,
// so a caller that reads a payload one entry at a time calls Check for each entry. The zero value is ready to use, and a new payload
// starts with a new ImportCheck.
type ImportCheck struct {
	seen     map[string]bool
	count    int
	messages int
	bytes    int
}

// ValidateImport validates a whole import payload before anything is written and returns the normalized items with every problem.
// An entry that fails a check never stops the entries after it, so the problems list every refused entry. The caller refuses the whole
// payload when any entry has a problem, and checks ImportMaxSessions first.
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

// Check validates the next entry and returns it normalized, or returns the problem that refused it. Check numbers the entries from
// zero in call order and counts refused entries too. The checks run in a fixed order, and the first failure decides the problem: an
// object, a usable id, an id new to the payload, a message list of objects within ImportMaxMessages, a JSON form within
// ImportMaxSessionBytes, a payload within ImportMaxTotalBytes, the field checks, and a payload within ImportMaxTotalMessages. Bytes
// count toward the total once an entry passes the size check, and messages once it passes the field checks. Neither total drops when a
// later check refuses the entry. Check never changes its argument.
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

// entry runs the checks on one entry with the trimmed id text, in Check's order, and returns the normalized item
func (c *ImportCheck) entry(raw *jsonx.Object, isObject bool, id string) (ImportItem, error) {
	switch {
	case !isObject:
		return ImportItem{}, errors.New("The session must be a JSON object.")
	case id == "":
		return ImportItem{}, errors.New("The session has no id. Every imported session needs an id.")
	case c.seen[id]:
		return ImportItem{}, errors.New("An earlier session in the import has the same id. Give each session its own id.")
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
		return ImportItem{}, fmt.Errorf("The session has more than %s messages, the import limit for one session.",
			strs.Number(ImportMaxMessages))
	case slices.ContainsFunc(messages, func(message any) bool { return jsonx.KindOf(message) != jsonx.KindDict }):
		return ImportItem{}, errors.New("Every message in the session must be a JSON object.")
	}
	decoded, size, err := importMeasure(raw)
	if err != nil {
		return ImportItem{}, fmt.Errorf("The session cannot be written as JSON. %s", err)
	}
	if size > ImportMaxSessionBytes {
		return ImportItem{}, fmt.Errorf("The session is larger than %s, the import limit for one session.", strs.Bytes(ImportMaxSessionBytes))
	}
	c.bytes += size
	if c.bytes > ImportMaxTotalBytes {
		return ImportItem{}, fmt.Errorf("This session takes the import past %s, the size limit for one import.",
			strs.Bytes(ImportMaxTotalBytes))
	}
	session := jsonx.NewObject()
	for _, key := range raw.Keys() {
		switch key {
		case "messages":
			// The normalized messages come back in ImportItem.Messages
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
		return ImportItem{}, fmt.Errorf("This session takes the import past %s messages, the limit for one import.",
			strs.Number(ImportMaxTotalMessages))
	}
	return item, nil
}

// importMeasure writes the entry without its timings the way json.dumps writes it with ensure_ascii off and compact separators. It
// returns the text decoded by DecodeLoose and the UTF-8 length of the text. Text that is not valid UTF-8, such as a lone surrogate,
// fails the way the UTF-8 encode step fails in Python.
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
		return nil, 0, errors.New("It has text that is not valid UTF-8.")
	}
	decoded, err := jsonx.DecodeLoose(data)
	if err != nil {
		return nil, 0, err
	}
	// Dumps writes an object for an object, so DecodeLoose returns an *jsonx.Object for the text
	object, _ := decoded.(*jsonx.Object)
	return object, len(data), nil
}

// importSession normalizes the session fields and then each message, in the upstream order: the id, model_config, the text fields,
// started_at, the float fields, the integer fields and the messages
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

// importMessage normalizes one message in the upstream order: the role, the text fields, token_count, the timestamp, the content and
// the JSON fields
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
		// PyInt refuses an infinity with ErrOverflow, where Python raises an OverflowError out of the whole validation. Here the
		// infinity refuses the entry with the same problem as text that is not an integer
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
	// Only content given as one number is checked, as upstream checks it: a store binds that number as it is, while a list or an object
	// of parts is kept as text, so a NaN inside the parts reads back as the text NaN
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

// importText checks that the value at key is text or nil, and sets the key to that value so a missing field comes back as nil
func importText(object *jsonx.Object, key, path string) error {
	value := object.Value(key)
	if _, ok := value.(string); !ok && value != nil {
		return fmt.Errorf("%s must be a string or null.", path)
	}
	object.Set(key, value)
	return nil
}

// importConfig checks model_config and returns it as JSON text. Text must parse as a JSON object with only finite numbers and comes
// back unchanged, an object with only finite numbers comes back the way json.dumps writes it, and nil stays nil
func importConfig(value any) (any, error) {
	const path = "session.model_config"
	switch config := value.(type) {
	case nil:
		return nil, nil
	case string:
		parsed, err := jsonx.DecodeLoose([]byte(config))
		if err != nil {
			return nil, fmt.Errorf("%s must be valid JSON. %s", path, err)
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
			return nil, fmt.Errorf("%s cannot be written as JSON. %s", path, err)
		}
		return string(data), nil
	}
	return nil, fmt.Errorf("%s must be a JSON object.", path)
}

// importSidecar checks a message's JSON field. Text that does not parse stays verbatim, because a reader falls back to the raw
// text. Text that parses and every decoded value must have only finite numbers, and an integer past 4300 digits or nesting past 10000
// levels inside the text refuses the entry.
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
		return fmt.Errorf("%s has JSON text that cannot be read. %s", path, err)
	}
	if found, ok := nonFinitePath(parsed, path); ok {
		return notFinite(found)
	}
	return nil
}

// nonFinitePath returns the path to a NaN or an infinity inside value, with an object key after a dot and a list index in brackets.
// The walk pops its pending values from the end and pushes each container's children in order, so the last child comes first, like
// upstream. It runs on a stack and not by recursion, so deep nesting cannot exhaust the call stack.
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

// notFinite returns the problem for a NaN or an infinity at path
func notFinite(path string) error {
	return fmt.Errorf("%s must be a finite number.", path)
}

// outOfRange returns the problem for an integer at path outside the signed 64-bit integer range
func outOfRange(path string) error {
	return fmt.Errorf("%s must fit in a signed 64-bit integer.", path)
}

// untrusted returns the problem for a timestamp at path outside the trust window
func untrusted(path string) error {
	return fmt.Errorf("%s must be a Unix time in seconds from %s to %s.", path, strs.Number(InstantFloor), strs.Number(InstantCeiling))
}

// importID returns the entry's id the way str(raw.get("id") or "").strip() reads it in Python. A missing or false id gives empty text,
// and any other id gives its Python text without the spaces at both ends
func importID(object *jsonx.Object) (string, error) {
	id := object.Value("id")
	if !importTruthy(id) {
		return "", nil
	}
	text, err := jsonx.PyStr(id)
	if err != nil {
		return "", fmt.Errorf("The session id cannot be read as text. %s", err)
	}
	return jsonx.PyStrip(text), nil
}

// importObject returns v as an object when json.loads gives a dict for it. An *jsonx.Object comes back unchanged, and a Go map comes
// back as a new object with sorted keys and the same values. Any other value gives false.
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

// importItems returns the items in v and true when json.loads gives a list for v. Any other value gives false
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

// importTruthy reports whether v counts as true the way Python tests it. None, false, a zero number, empty text and an empty list,
// object, byte slice or map count as false, and every other value counts as true.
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

// StoredInstant reads a timestamp value as Unix seconds and reports whether the value can be trusted. A number, a bool and numeric
// text convert the way Python's float() converts them, a time.Time gives its Unix seconds, and the result must lie inside the trust
// window from InstantFloor to InstantCeiling. Nil and empty text mean unset and give false without a log line. Any other value, a NaN,
// an infinity, an integer past the float range and an instant outside the window give false after a warning that identifies the field
// and the session, when session is not empty. A negative zero comes back as zero.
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
		warning.Msg("A time outside the trusted range was ignored")
		return 0, false
	}
	if epoch == 0 {
		// A negative zero compares equal to zero, and the assignment gives the positive zero
		epoch = 0
	}
	return epoch, true
}

// Trusted reports whether seconds lie inside the trust window from InstantFloor to InstantCeiling. A NaN lies outside it.
func Trusted(seconds float64) bool {
	return seconds >= InstantFloor && seconds <= InstantCeiling
}

// shownValue returns v the way a log line shows it: text in quotes, any other value in its Python repr, and at most 200 characters
// before a cut marked with three periods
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
