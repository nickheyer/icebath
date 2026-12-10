package transport

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Request fields the wires keep a learned refusal of in Facts.Refused, beside the reasoning fields of internal/provider. Each is a path of
// keys joined by dots; a path that runs through a list, such as messages, names the key in every item of it, and the wire that builds the
// list reads the remedy itself.
const (
	// FieldCacheMarkers is the cache markers a request places on its blocks. Remedy drop: the request carries none.
	FieldCacheMarkers = "cache_control"
	// FieldCacheTTL is the lifetime a cache marker asks. Remedy value: the lifetime the provider takes, such as "5m".
	FieldCacheTTL = "cache_control.ttl"
	// FieldToolCallIDs is the id of each tool call a request replays. Remedy value:<n>: ids are sent as n letters and digits, 24 when n is 0.
	FieldToolCallIDs = "messages.tool_calls.id"
	// FieldToolSchema is the JSON schema of each tool's parameters. Remedy off: the schemas are sent in a plain subset of JSON schema, with
	// nullable unions collapsed, a type on every node, empty enum values left out and every object given its list of required fields.
	FieldToolSchema = "tools.function.parameters"
)

// EchoField returns the path a provider's demand that every replayed assistant turn carries the reasoning field is kept under, such as
// messages.reasoning_content. Remedy on: every replayed assistant turn carries the field, empty when its reply had none.
func EchoField(field string) string {
	return "messages." + field
}

// Lesson is one thing a provider's refusal taught about a model: a request field it refused and the remedy, as Facts.Refused keeps them, or
// a fact the refusal stated.
type Lesson struct {
	// Field is the path of the refused field, and Remedy the remedy text, as provider.RemedyOf reads it.
	Field, Remedy string
	// MaxOutput is the most output tokens the refusal says the model writes, 0 for none.
	MaxOutput int
	// MinOutput is the least output cap in tokens the refusal says the model takes, 0 for none.
	MinOutput int
	// NoTools reports that the refusal says the model takes no tools.
	NoTools bool
}

// String returns the lesson as a log line reads it.
func (l Lesson) String() string {
	switch {
	case l.MaxOutput > 0:
		return fmt.Sprintf("max_output=%d", l.MaxOutput)
	case l.MinOutput > 0:
		return fmt.Sprintf("min_output=%d", l.MinOutput)
	case l.NoTools:
		return "tools=no"
	}
	return l.Field + "=" + l.Remedy
}

// teach makes the lesson's change to the facts.
func (l Lesson) teach(facts *provider.Facts) {
	switch {
	case l.MaxOutput > 0:
		facts.MaxOutput = l.MaxOutput
	case l.MinOutput > 0:
		facts.MinOutput = max(facts.MinOutput, l.MinOutput)
	case l.NoTools:
		facts.Tools = provider.No
	case l.Field != "":
		facts.Refuse(l.Field, l.Remedy)
	}
}

// known reports whether the facts already hold what the lesson teaches.
func (l Lesson) known(facts provider.Facts) bool {
	switch {
	case l.MaxOutput > 0:
		return facts.MaxOutput > 0 && facts.MaxOutput <= l.MaxOutput
	case l.MinOutput > 0:
		return facts.MinOutput >= l.MinOutput
	case l.NoTools:
		return facts.Tools == provider.No
	case l.Field == "":
		return true
	}
	held, ok := facts.Refused[l.Field]
	return ok && provider.RemedyOf(l.Field, held).String() == provider.RemedyOf(l.Field, l.Remedy).String()
}

// Reader reads a refusal for what only one wire knows of its requests, given the body sent and the facts the request was built from. nil
// when it reads nothing.
type Reader func(failure *provider.APIError, sent map[string]any, facts provider.Facts) []Lesson

// refusalOf returns the failure when it is the provider refusing what the request asked, which a change of the request can fix: a 400,
// 404 or 422 reply, or an error in the stream that names no status and refuses the request.
func refusalOf(err error) (*provider.APIError, bool) {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.Own {
		return nil, false
	}
	switch failure.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return failure, true
	case 0:
		return failure, failure.Kind == provider.ErrInvalidRequest || failure.Kind == provider.ErrContextOverflow
	}
	return nil, false
}

// Keys a refusal never takes out of a request, which carry what it asks
var essential = []string{"model", "messages", "input", "contents", "prompt", "stream", "tools", "toolconfig", "system", "instructions"}

// Fields whose text carries a model's reasoning in a reply and that a provider may want back with every replayed turn
var echoCarriers = []string{"reasoning_content", "reasoning_details", "reasoning"}

// Keywords of JSON schema beyond the plain subset of types, properties, items, required fields and enums: those no other text uses, read
// anywhere in a refusal, and those that are words of plain English too, read only in quotes
var (
	schemaKeywords = []string{"anyof", "oneof", "allof", "$ref", "$defs", "additionalproperties", "patternproperties", "minlength", "maxlength",
		"minitems", "maxitems", "prefixitems"}
	schemaWords = []string{"definitions", "pattern", "format", "const", "minimum", "maximum", "default", "examples", "nullable", "not", "if",
		"then", "else"}
)

// Words of a refusal that turns a field or a value down
var refusalWords = []string{"not supported", "unsupported", "unknown", "unrecognized", "unrecognised", "not permitted", "not allowed",
	"extra inputs", "unexpected", "extraneous", "invalid", "deprecated", "does not support", "doesn't support", "not available", "cannot be",
	"can't be", "is not valid", "not a valid", "cannot find field", "no longer supported"}

var (
	quoted        = regexp.MustCompile("[`'\"\u2018\u2019\u201c\u201d]([A-Za-z_$#/][A-Za-z0-9_$.\\[\\]/#-]*)[`'\"\u2018\u2019\u201c\u201d]")
	namedField    = regexp.MustCompile("(?i)(?:unsupported|unknown|unrecognized|unrecognised|unexpected|extraneous|invalid|extra)\\s+(?:request\\s+)?(?:parameter|argument|field|key|property|name|input)s?(?:\\s+supplied)?\\s*[:=]?\\s*[\\[`'\"]?([A-Za-z_$][A-Za-z0-9_$.\\[\\]-]*)")
	fieldRefused  = regexp.MustCompile("(?i)[\\[`'\"]([A-Za-z_$][A-Za-z0-9_$.\\[\\]-]*)[\\]`'\"]\\s+(?:is|are|was|were)\\s+(?:not supported|unsupported|not permitted|not allowed|deprecated|not a valid|invalid|unknown|unrecognized|not available|no longer supported)")
	pathMessage   = regexp.MustCompile("(?im)^\\s*([A-Za-z_][A-Za-z0-9_.\\[\\]]*):\\s*(?:extra inputs are not permitted|extra fields not permitted|input should be|unexpected|unknown|not supported|unsupported|is not supported)")
	unknownNameAt = regexp.MustCompile("(?i)unknown name \"([^\"]+)\"(?:\\s+at\\s+'([^']+)')?")
	extraneousKey = regexp.MustCompile("(?i)extraneous key \\[([^\\]]+)\\] is not permitted")
	pointer       = regexp.MustCompile("#(/[A-Za-z0-9_/-]+)")
	valueRefused  = regexp.MustCompile("(?i)[`'\"]([A-Za-z_][A-Za-z0-9_.\\[\\]]*)[`'\"]\\s+does not support\\s+[`'\"]?([^`'\"\\s]+)")
	supported     = regexp.MustCompile("(?i)(?:supported values (?:are|is)|supported values:|must be one of|expected one of|should be one of|allowed values (?:are|is)|allowed values:|one of the following|input should be|permitted values (?:are|is)|valid values (?:are|is))\\s*:?\\s*([^.\\n]*)")
	onlyDefault   = regexp.MustCompile("(?i)only the default \\(?\\s*([^)\\s]+)\\s*\\)?\\s*value")
	insteadUse    = regexp.MustCompile("(?i)use\\s+[`'\"]([A-Za-z_][A-Za-z0-9_.]*)[`'\"]\\s+instead")
	lengthOf      = regexp.MustCompile("(?i)(?:length of|exactly|be)\\s+(\\d{1,3})(?:\\s+characters)?|(\\d{1,3})\\s+characters")
	toolIDWords   = regexp.MustCompile("(?i)tool[ _.]call[ _.]?ids?|tool_call_id|function call id")
)

// Lessons reads a provider's refusal of a request whose body was sent, given the facts the request was built from: the fields it refused
// and what to send in their place, read from the refusal's structured parts first (the field its param names, the locations of a
// validation error, the field a message quotes) and from its words about them, never from the provider's or the model's name. Empty when
// the refusal says nothing a change of the request answers.
func Lessons(failure *provider.APIError, sent map[string]any, facts provider.Facts) []Lesson {
	if failure == nil {
		return nil
	}
	r := newReading(failure, sent, facts)
	// Each reader that reads a narrower refusal runs before every reader that would take that refusal for a broader one
	for _, read := range []func() []Lesson{r.alternation, r.leastOutput, r.outputCap, r.toolPartMarkers, r.cacheMarkers, r.tier, r.mandatory,
		r.echo, r.carriers, r.toolIDs, r.roles, r.schema, r.param, r.located, r.named, r.tools} {
		if lessons := r.keep(read()); len(lessons) > 0 {
			return lessons
		}
	}
	return nil
}

// reading is one refusal as the reader takes it apart.
type reading struct {
	failure *provider.APIError
	sent    map[string]any
	facts   provider.Facts
	// text is every message the refusal gives, and lower the same in lower case
	text, lower string
	// whole is lower with the refusal's whole error body after it, also in lower case, where the locations of a validation error show
	whole string
	code  string
	// field is the field the refusal's param names, empty when it names none
	field string
}

func newReading(failure *provider.APIError, sent map[string]any, facts provider.Facts) *reading {
	r := &reading{failure: failure, sent: sent, facts: facts}
	texts := []string{failure.Message}
	body := failure.Body
	inner := errorObject(body)
	texts = append(texts, messages(body)...)
	if metadata, ok := inner["metadata"].(map[string]any); ok {
		if raw, ok := metadata["raw"].(string); ok {
			texts = append(texts, raw, scalar(errorObject(object(raw))["message"]))
		}
	}
	for _, violation := range violations(body) {
		texts = append(texts, violation.message)
	}
	var kept []string
	for _, text := range texts {
		if text = strings.TrimSpace(text); text != "" && !slices.Contains(kept, text) {
			kept = append(kept, text)
		}
	}
	r.text = strings.Join(kept, "\n")
	r.lower = strings.ToLower(r.text)
	r.whole = r.lower
	if encoded, err := json.Marshal(body); err == nil && len(body) > 0 {
		r.whole += "\n" + strings.ToLower(string(encoded))
	}
	r.code = strings.ToLower(strings.TrimSpace(firstNonEmpty(failure.Code, scalar(inner["code"]), scalar(inner["type"]), scalar(body["code"]))))
	r.field = strings.TrimSpace(firstNonEmpty(scalar(inner["param"]), scalar(body["param"])))
	return r
}

func firstNonEmpty(texts ...string) string {
	for _, text := range texts {
		if strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

// violation is one location a validation error names and what it says of it.
type violation struct {
	path, message, kind string
	expected            string
}

// violations returns the locations a validation error names: a list of details with a loc and a msg, as servers validating with pydantic
// give them, and the field violations of a bad request's details.
func violations(body map[string]any) []violation {
	var out []violation
	var details []any
	if list, ok := body["detail"].([]any); ok {
		details = append(details, list...)
	}
	if list, ok := errorObject(body)["details"].([]any); ok {
		details = append(details, list...)
	}
	for _, item := range details {
		detail, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if loc, ok := detail["loc"].([]any); ok {
			var keys []string
			for _, key := range loc {
				keys = append(keys, scalar(key))
			}
			if len(keys) > 0 && keys[0] == "body" {
				keys = keys[1:]
			}
			expected := ""
			if ctx, ok := detail["ctx"].(map[string]any); ok {
				expected = scalar(ctx["expected"])
			}
			out = append(out, violation{path: strings.Join(keys, "."), message: scalar(detail["msg"]), kind: scalar(detail["type"]),
				expected: expected})
		}
		if fields, ok := detail["fieldViolations"].([]any); ok {
			for _, field := range fields {
				if f, ok := field.(map[string]any); ok {
					out = append(out, violation{path: scalar(f["field"]), message: scalar(f["description"])})
				}
			}
		}
	}
	return out
}

// has reports whether the refusal's words hold any of the phrases.
func (r *reading) has(phrases ...string) bool {
	for _, phrase := range phrases {
		if strings.Contains(r.lower, phrase) {
			return true
		}
	}
	return false
}

// refuses reports whether the refusal's words turn something down.
func (r *reading) refuses() bool {
	return r.has(refusalWords...) || strings.Contains(r.code, "unsupported") || strings.Contains(r.code, "unknown") ||
		strings.Contains(r.code, "invalid")
}

// keep returns the lessons that name a field the body carries or a fact, without the ones that would take an essential field out. A drop of
// a reasoning key of the messages is kept as the refusal of that carrier, which the wire that builds the messages applies, and is left out
// for a key every replayed turn must carry.
func (r *reading) keep(lessons []Lesson) []Lesson {
	var out []Lesson
	for _, lesson := range lessons {
		if lesson.Field != "" && lesson.Remedy == provider.RemedyDrop && !strings.Contains(lesson.Field, ".") &&
			slices.Contains(essential, strings.ToLower(lesson.Field)) {
			continue
		}
		if key, ok := strings.CutPrefix(lesson.Field, "messages."); ok && lesson.Remedy == provider.RemedyDrop && slices.Contains(echoCarriers, key) {
			if r.echoes(key) {
				continue
			}
			lesson.Field = provider.CarrierField(key)
		}
		if !slices.Contains(out, lesson) {
			out = append(out, lesson)
		}
	}
	return out
}

// alternation reads a refusal that the classifier read as two messages in a row of one role, of a body whose messages hold two user
// messages in a row that merge: the next requests send each run of user messages as one message.
func (r *reading) alternation() []Lesson {
	if r.failure.Reason != provider.ReasonRoleAlternation || !adjacentUsers(r.sent) {
		return nil
	}
	return []Lesson{{Field: provider.FieldAlternation, Remedy: provider.RemedyOn}}
}

// Keys an output cap goes under, as each wire names it
var capKeys = []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "maxoutputtokens", "maxtokens"}

// Words that state the least value a field takes, those of a bound just above a value, and the words a refusal that names no field states
// the least output cap in
var (
	leastValue   = regexp.MustCompile(`(?:>=|\x{2265}|greater than or equal to|(?:must|should|needs to) be at least|(?:no|not) less than)\s*(\d+)`)
	aboveValue   = regexp.MustCompile(`(?:must|should) be greater than\s*(\d+)`)
	leastUnnamed = regexp.MustCompile(`expected a value\s*(?:>=|\x{2265})\s*(\d+)`)
)

// leastOutput reads a refusal of an output cap below the least the model takes, which states that least: a refusal that names the cap
// field, or one that names no field the body carries and says it expected a value of at least the least. A refusal of the room the prompt
// leaves is left to the session.
func (r *reading) leastOutput() []Lesson {
	asked, ok := sentCap(r.sent)
	if !ok || r.has("context", "prompt", "in the messages", "input tokens", "input length") {
		return nil
	}
	least := 0
	switch {
	case r.namesCap():
		if match := leastValue.FindStringSubmatch(r.lower); match != nil {
			least, _ = strconv.Atoi(match[1])
		} else if match := aboveValue.FindStringSubmatch(r.lower); match != nil {
			if above, err := strconv.Atoi(match[1]); err == nil {
				least = above + 1
			}
		}
	case r.namesNoField():
		if match := leastUnnamed.FindStringSubmatch(r.lower); match != nil {
			least, _ = strconv.Atoi(match[1])
		}
	}
	if least <= asked || r.facts.MaxOutput > 0 && least > r.facts.MaxOutput {
		return nil
	}
	return []Lesson{{MinOutput: least}}
}

// sentCap returns the output cap the body sent, under any key a wire names it. ok is false when the body sent no cap.
func sentCap(body map[string]any) (int, bool) {
	value, found := findKey(body, capKeys)
	if !found {
		return 0, false
	}
	switch typed := value.(type) {
	case float64:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case json.Number:
		if n, err := typed.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

// namesCap reports whether the refusal names an output cap field: as its param, at a location of a validation error, or in its words.
func (r *reading) namesCap() bool {
	if isCapPath(r.field) {
		return true
	}
	for _, violation := range violations(r.failure.Body) {
		if isCapPath(violation.path) {
			return true
		}
	}
	return r.has(capKeys...)
}

// isCapPath reports whether the last key of a path a refusal writes is an output cap.
func isCapPath(path string) bool {
	keys := pathKeys(path)
	if len(keys) == 0 {
		return false
	}
	last := keys[len(keys)-1]
	return slices.Contains(capKeys, normalKey(last)) || slices.Contains(capKeys, strings.ToLower(last))
}

// namesNoField reports whether the refusal names no field the body carries: no param, no location of a validation error, no quoted key.
func (r *reading) namesNoField() bool {
	if r.field != "" || len(violations(r.failure.Body)) > 0 {
		return false
	}
	for _, match := range quoted.FindAllStringSubmatch(r.text, -1) {
		if _, _, ok := bodyPath(r.sent, match[1], false); ok {
			return false
		}
	}
	return true
}

// outputCap reads a refusal of an output cap above the most the model writes, which states that most. A refusal of a cap above what is left
// of the window after the prompt states the room of one request, not the model's ceiling, and is left to the session.
func (r *reading) outputCap() []Lesson {
	if !models.OutputCapError(r.text) || r.has("context", "prompt", "input", "available", "in the messages", "remaining") {
		return nil
	}
	n, ok := models.OutputBudget(r.text)
	if !ok {
		return nil
	}
	if sent, found := findKey(r.sent, capKeys); !found || numberOf(sent) <= float64(n) {
		return nil
	}
	return []Lesson{{MaxOutput: n}}
}

// toolPartMarkers reads a refusal of the cache markers on the content parts of tool messages, which a proxy that copies the parts into a
// tool result as they are hands to a provider that takes no marker there. The next requests leave the markers off tool messages only.
func (r *reading) toolPartMarkers() []Lesson {
	if !toolPartMarked(r.sent) || !r.says("cache_control", "cache control", "cachecontrol") || !r.says("tool_result", "tool result", "toolresult") {
		return nil
	}
	return []Lesson{{Field: provider.FieldToolPartMarkers, Remedy: provider.RemedyDrop}}
}

// toolPartMarked reports whether a tool message of the body carries a cache marker on a part of its content.
func toolPartMarked(body map[string]any) bool {
	for _, message := range messageRows(body["messages"]) {
		if role, _ := message["role"].(string); role != "tool" {
			continue
		}
		parts, _ := listParts(message["content"])
		for _, part := range parts {
			if item, ok := part.(map[string]any); ok {
				if _, marked := item["cache_control"]; marked {
					return true
				}
			}
		}
	}
	return false
}

// cacheMarkers reads a refusal of the cache markers the request carried, or of the lifetime they asked.
func (r *reading) cacheMarkers() []Lesson {
	if !r.has("cache_control", "cache control", "cachecontrol", "cachepoint", "cache point") {
		return nil
	}
	if r.has("ttl") && r.facts.Sends(FieldCacheTTL) {
		return []Lesson{{Field: FieldCacheTTL, Remedy: provider.UseValue("5m")}}
	}
	return []Lesson{{Field: FieldCacheMarkers, Remedy: provider.RemedyDrop}}
}

// tier reads a refusal of the speed or service tier the request asked for, which then goes at the usual tier.
func (r *reading) tier() []Lesson {
	tier := r.facts.AskedTier(r.sent)
	if tier == "" || !r.refuses() {
		return nil
	}
	named := r.has("service_tier", "service tier", "servicetier", "tier")
	if _, speed := r.sent["speed"]; speed && r.has("speed", "fast mode") {
		named = true
	}
	if !named && !strings.Contains(strings.ToLower(r.field), "tier") {
		return nil
	}
	return []Lesson{{Field: provider.TierRefusal(tier), Remedy: provider.RemedyDrop}}
}

// Reasoning fields of every wire, by where they turn reasoning on or off
var reasoningFields = []provider.ReasoningFields{provider.ChatFields, provider.ResponsesFields, provider.ToggleFields,
	provider.AnthropicFields, provider.GeminiFields}

// mandatory reads a refusal of reasoning turned off for a model that always reasons.
func (r *reading) mandatory() []Lesson {
	if !r.has("mandatory", "cannot be disabled", "can't be disabled", "cannot disable", "must be enabled", "cannot be turned off",
		"is required for this model", "always on") || !r.has("reason", "think") {
		return nil
	}
	for _, fields := range reasoningFields {
		for _, field := range []string{fields.Switch, fields.Effort} {
			if value, ok := valueAt(r.sent, field); ok && offValue(value) {
				return []Lesson{{Field: field, Remedy: provider.RemedyOn}}
			}
		}
	}
	return nil
}

// echo reads a provider's demand that a replayed assistant turn carries the reasoning field its reply had.
func (r *reading) echo() []Lesson {
	if !r.has("missing", "must be passed", "must be provided", "must be included", "must include", "must contain", "is required",
		"are required", "required field", "should be passed", "needs to be passed") {
		return nil
	}
	if !carriesRole(r.sent, "assistant") {
		return nil
	}
	for _, carrier := range echoCarriers {
		if regexp.MustCompile(`\b` + carrier + `\b`).MatchString(r.lower) {
			return []Lesson{{Field: EchoField(carrier), Remedy: provider.RemedyOn}}
		}
	}
	return nil
}

// Words of a refusal of a key that the schema of a message does not know, and of a schema that reads reasoning as another name of
// reasoning_content and refuses a message that carries both, with the key named and without
var (
	unknownFieldWords = []string{"extra inputs are not permitted", "is unsupported", "no such field", "unknown field",
		"unrecognized request argument", "unrecognized field", "unknown parameter", "unexpected field", "additional propert", "unknown key"}
	duplicateField   = regexp.MustCompile(`duplicate field[^a-z0-9_]{0,4}([a-z_][a-z0-9_]*)`)
	keylessCollision = "use one reasoning field per message"
	// A reasoning key a refusal names as a whole word; the bare reasoning only on a path of the messages, since a request has a reasoning
	// field of its own
	carrierNamed = map[string]*regexp.Regexp{
		"reasoning_content": regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])reasoning_content(?:[^\p{L}\p{N}_]|$)`),
		"reasoning_details": regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])reasoning_details(?:[^\p{L}\p{N}_]|$)`),
		"reasoning":         regexp.MustCompile(`messages[^\n]{0,79}[^\p{L}\p{N}_\n]reasoning(?:[^\p{L}\p{N}_]|$)`),
	}
)

// carriers reads a refusal of the reasoning keys that replayed assistant messages carried beside their text. A schema that knows no such
// key refuses the one it names and the keys it would refuse next: every key the messages carried when it names reasoning_content, the other
// two otherwise. A schema that reads reasoning as another name of reasoning_content refuses only the keys that rode beside
// reasoning_content in one message: reasoning when it names the key twice, any other key when it names none. A key every replayed turn
// must carry is never refused.
func (r *reading) carriers() []Lesson {
	const content, alias = "reasoning_content", "reasoning"
	var replayed []map[string]any
	for _, message := range messageRows(r.sent["messages"]) {
		if role, _ := message["role"].(string); role == "assistant" {
			replayed = append(replayed, message)
		}
	}
	holds := func(message map[string]any, key string) bool {
		_, ok := message[key]
		return ok
	}
	refused := map[string]bool{}
	switch {
	case r.says(keylessCollision):
		for _, message := range replayed {
			for _, key := range echoCarriers {
				if key != content && holds(message, content) && holds(message, key) {
					refused[key] = true
				}
			}
		}
	case r.collides():
		for _, message := range replayed {
			if holds(message, content) && holds(message, alias) {
				refused[alias] = true
			}
		}
	case r.says(unknownFieldWords...):
		sent, named := map[string]bool{}, map[string]bool{}
		for _, message := range replayed {
			for _, key := range echoCarriers {
				if holds(message, key) {
					sent[key] = true
				}
			}
		}
		for key := range sent {
			if carrierNamed[key].MatchString(r.whole) {
				named[key] = true
			}
		}
		for key := range sent {
			if len(named) > 0 && (named[content] || key != content) {
				refused[key] = true
			}
		}
	}
	var out []Lesson
	for _, key := range echoCarriers {
		if refused[key] && !r.echoes(key) {
			out = append(out, Lesson{Field: provider.CarrierField(key), Remedy: provider.RemedyDrop})
		}
	}
	return out
}

// collides reports whether the refusal names reasoning_content or reasoning as a key a message carries twice.
func (r *reading) collides() bool {
	for _, match := range duplicateField.FindAllStringSubmatch(r.whole, -1) {
		if match[1] == "reasoning_content" || match[1] == "reasoning" {
			return true
		}
	}
	return false
}

// echoes reports whether every replayed assistant turn must carry the reasoning key, as the kind states it or a refusal taught it. A key
// the user's setting alone has every turn carry is not one: a schema that refuses it wins over the setting
func (r *reading) echoes(key string) bool {
	remedy, ok := r.facts.Remedy(EchoField(key))
	return ok && remedy.Kind == provider.RemedyOn
}

// says reports whether the refusal's words or its error body hold any of the phrases.
func (r *reading) says(phrases ...string) bool {
	for _, phrase := range phrases {
		if strings.Contains(r.whole, phrase) {
			return true
		}
	}
	return false
}

// toolIDs reads a refusal of the shape of the tool call ids the request replayed.
func (r *reading) toolIDs() []Lesson {
	if !toolIDWords.MatchString(r.text) || !r.has("must", "length", "character", "a-z", "format", "invalid") {
		return nil
	}
	if !carriesKey(r.sent, "tool_calls") && !carriesKey(r.sent, "tool_call_id") {
		return nil
	}
	length := 0
	if match := lengthOf.FindStringSubmatch(r.text); match != nil {
		length, _ = strconv.Atoi(firstNonEmpty(match[1], match[2]))
	}
	return []Lesson{{Field: FieldToolCallIDs, Remedy: provider.UseValue(length)}}
}

// Roles a request may carry whose refusal can be answered: the instructions' roles
var instructionRoles = []string{"developer", "system"}

// roles reads a refusal of the role the request's instructions went under.
func (r *reading) roles() []Lesson {
	if !r.has("role") || !r.refuses() {
		return nil
	}
	for _, role := range instructionRoles {
		if !carriesRole(r.sent, role) || !regexp.MustCompile("(?i)[`'\"]?\\b"+role+"\\b[`'\"]?").MatchString(r.text) {
			continue
		}
		var allowed []string
		if match := supported.FindStringSubmatch(r.text); match != nil {
			for _, item := range quoted.FindAllStringSubmatch(match[1], -1) {
				allowed = append(allowed, strings.ToLower(item[1]))
			}
		}
		for _, other := range instructionRoles {
			if other != role && slices.Contains(allowed, other) {
				return []Lesson{{Field: provider.RoleField(role), Remedy: provider.UseValue(other)}}
			}
		}
		if match := insteadUse.FindStringSubmatch(r.text); match != nil && slices.Contains(instructionRoles, strings.ToLower(match[1])) &&
			strings.ToLower(match[1]) != role {
			return []Lesson{{Field: provider.RoleField(role), Remedy: provider.UseValue(strings.ToLower(match[1]))}}
		}
		return []Lesson{{Field: provider.RoleField(role), Remedy: provider.RemedyDrop}}
	}
	return nil
}

// schema reads a refusal of a keyword of the tools' parameter schemas.
func (r *reading) schema() []Lesson {
	if !r.has("schema", "parameters", "tool", "function") || !r.refuses() || !carriesKey(r.sent, "parameters") && !carriesKey(r.sent, "input_schema") &&
		!carriesKey(r.sent, "inputSchema") {
		return nil
	}
	for _, keyword := range schemaKeywords {
		if regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])` + regexp.QuoteMeta(keyword) + `(?:$|[^A-Za-z0-9_])`).MatchString(r.text) {
			return []Lesson{{Field: FieldToolSchema, Remedy: provider.RemedyOff}}
		}
	}
	for _, word := range schemaWords {
		if regexp.MustCompile(`(?i)[\x60'"]` + regexp.QuoteMeta(word) + `[\x60'"]`).MatchString(r.text) {
			return []Lesson{{Field: FieldToolSchema, Remedy: provider.RemedyOff}}
		}
	}
	return nil
}

// param reads the field the refusal's param names.
func (r *reading) param() []Lesson {
	if r.field == "" {
		return nil
	}
	path, value, ok := bodyPath(r.sent, r.field, true)
	if !ok {
		return nil
	}
	return r.refusal(path, value, strings.Contains(r.code, "value") || r.has("unsupported value", "invalid value", "does not support '",
		"does not support \"", "supported values"))
}

// located reads the fields a validation error locates.
func (r *reading) located() []Lesson {
	var out []Lesson
	for _, violation := range violations(r.failure.Body) {
		path, value, ok := bodyPath(r.sent, violation.path, true)
		if !ok {
			continue
		}
		reading := *r
		if violation.expected != "" {
			reading.text = r.text + "\nsupported values are: " + violation.expected
			reading.lower = strings.ToLower(reading.text)
		}
		kind := strings.ToLower(violation.kind)
		out = append(out, reading.refusal(path, value, strings.Contains(kind, "literal") || strings.Contains(kind, "enum") ||
			strings.Contains(kind, "value"))...)
	}
	for _, match := range unknownNameAt.FindAllStringSubmatch(r.text, -1) {
		at := match[1]
		if match[2] != "" {
			at = match[2] + "." + match[1]
		}
		if path, value, ok := bodyPath(r.sent, at, true); ok {
			out = append(out, r.refusal(path, value, false)...)
		}
	}
	for _, match := range extraneousKey.FindAllStringSubmatch(r.text, -1) {
		at := match[1]
		if where := pointer.FindStringSubmatch(r.text); where != nil {
			at = where[1] + "/" + match[1]
		}
		if path, value, ok := bodyPath(r.sent, at, true); ok {
			out = append(out, r.refusal(path, value, false)...)
		}
	}
	return out
}

// named reads the fields the refusal's words name.
func (r *reading) named() []Lesson {
	if !r.refuses() {
		return nil
	}
	if match := valueRefused.FindStringSubmatch(r.text); match != nil {
		if path, value, ok := bodyPath(r.sent, match[1], true); ok {
			return r.refusal(path, value, true)
		}
	}
	var names []string
	for _, pattern := range []*regexp.Regexp{namedField, fieldRefused, pathMessage} {
		for _, match := range pattern.FindAllStringSubmatch(r.text, -1) {
			names = append(names, match[1])
		}
	}
	for _, name := range names {
		if path, value, ok := bodyPath(r.sent, name, true); ok {
			return r.refusal(path, value, false)
		}
	}
	for _, match := range quoted.FindAllStringSubmatch(r.text, -1) {
		if path, value, ok := bodyPath(r.sent, match[1], false); ok {
			return r.refusal(path, value, false)
		}
	}
	return nil
}

// tools reads a refusal of tools for a model that takes none.
func (r *reading) tools() []Lesson {
	if !carriesKey(r.sent, "tools") && !carriesKey(r.sent, "toolConfig") {
		return nil
	}
	if r.has("no endpoints found that support tool use") || r.has("support tool", "support function calling", "support tool use",
		"support tool calling", "support tools") && r.has("not support", "doesn't support", "does not support", "don't support", "unsupported") {
		return []Lesson{{NoTools: true}}
	}
	return nil
}

// refusal returns what a refusal of the field at the path, whose value was sent, asks: for a value turned down, the remedy its words
// name; for a field turned down, the field it says to use instead, otherwise no field.
func (r *reading) refusal(path string, value any, ofValue bool) []Lesson {
	if field, ok := reasoningParent(path); ok && !ofValue && path == provider.FieldReasoningObjectEffort {
		return []Lesson{{Field: field, Remedy: provider.RemedyDrop}}
	}
	if ofValue || r.has("only the default") {
		return []Lesson{{Field: path, Remedy: r.valueRemedy(value)}}
	}
	if match := insteadUse.FindStringSubmatch(r.text); match != nil && match[1] != path {
		if _, _, there := bodyPath(r.sent, match[1], true); !there {
			return []Lesson{{Field: path, Remedy: provider.Rename(match[1])}}
		}
	}
	return []Lesson{{Field: path, Remedy: provider.RemedyDrop}}
}

// valueRemedy returns the remedy of a value turned down: on for an off form, the values the refusal lists, the default it names, the
// value it says to use instead, otherwise no field.
func (r *reading) valueRemedy(value any) string {
	if offValue(value) {
		return provider.RemedyOn
	}
	if match := onlyDefault.FindStringSubmatch(r.text); match != nil {
		if number, err := strconv.ParseFloat(match[1], 64); err == nil {
			return provider.UseValue(number)
		}
		return provider.UseValue(strings.Trim(match[1], "`'\""))
	}
	if match := supported.FindStringSubmatch(r.text); match != nil {
		var values []string
		for _, item := range regexp.MustCompile("[`'\"]([^`'\"]+)[`'\"]").FindAllStringSubmatch(match[1], -1) {
			if value := strings.TrimSpace(item[1]); value != "" && !slices.Contains(values, value) {
				values = append(values, value)
			}
		}
		if len(values) > 0 {
			return provider.OneOf(values...)
		}
	}
	if match := insteadUse.FindStringSubmatch(r.text); match != nil {
		return provider.UseValue(match[1])
	}
	return provider.RemedyDrop
}

// reasoningParent returns the switch field of the reasoning fields a path is under.
func reasoningParent(path string) (string, bool) {
	for _, fields := range reasoningFields {
		if path == fields.Effort && strings.HasPrefix(fields.Effort, fields.Switch+".") {
			return fields.Switch, true
		}
	}
	return "", false
}

// offValue reports whether a value turns its feature off in a shape a wire writes.
func offValue(value any) bool {
	switch typed := value.(type) {
	case bool:
		return !typed
	case string:
		return strings.EqualFold(typed, "none") || strings.EqualFold(typed, "disabled") || strings.EqualFold(typed, "off")
	case float64:
		return typed == 0
	case int:
		return typed == 0
	case map[string]any:
		if kind, ok := typed["type"].(string); ok && strings.EqualFold(kind, "disabled") {
			return true
		}
		if enabled, ok := typed["enabled"].(bool); ok && !enabled {
			return true
		}
		if effort, ok := typed["effort"].(string); ok && strings.EqualFold(effort, "none") {
			return true
		}
		for _, budget := range []string{"budget_tokens", "thinkingBudget", "thinking_budget"} {
			if n, ok := typed[budget]; ok && offValue(n) {
				return true
			}
		}
	}
	return false
}

// numberOf returns a JSON number as a float, 0 for anything else.
func numberOf(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	}
	return 0
}

// normalKey returns a key as a refusal may spell it in another case, with or without underscores and dashes.
func normalKey(key string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
}

// pathKeys splits a path as a refusal writes it, with dots, brackets or a JSON pointer, into its keys; indices stay as their numbers.
func pathKeys(raw string) []string {
	raw = strings.Trim(strings.TrimSpace(raw), "`'\"[]")
	raw = strings.TrimPrefix(raw, "#")
	if strings.HasPrefix(raw, "/") {
		return strings.FieldsFunc(raw, func(r rune) bool { return r == '/' })
	}
	return strings.FieldsFunc(raw, func(r rune) bool { return r == '.' || r == '[' || r == ']' })
}

// bodyPath returns the path of the field a refusal names, in the body's own keys joined by dots without the indices of lists, and the value
// the body sent there. A key matches in any case, with or without underscores and dashes; a key under a list is looked for in each of its
// items; with deep set, a first key the top of the body lacks is looked for in the shallowest table below that has it. ok is false when
// the body carries no such field.
func bodyPath(body map[string]any, raw string, deep bool) (string, any, bool) {
	keys := pathKeys(raw)
	if len(keys) > 0 && keys[0] == "body" {
		if _, own := body["body"]; !own {
			keys = keys[1:]
		}
	}
	if len(keys) == 0 {
		return "", nil, false
	}
	var current any = body
	var path []string
	for _, key := range keys {
		if index, err := strconv.Atoi(key); err == nil {
			list, ok := current.([]any)
			if !ok || index < 0 || index >= len(list) {
				return "", nil, false
			}
			current = list[index]
			continue
		}
		next, name, ok := child(current, key)
		if !ok && deep && len(path) == 0 {
			var above []string
			next, above, ok = locate(current, key)
			path = append(path, above...)
			name = ""
			if ok {
				name, path = path[len(path)-1], path[:len(path)-1]
			}
		}
		if !ok {
			return "", nil, false
		}
		current = next
		path = append(path, name)
	}
	if len(path) == 0 {
		return "", nil, false
	}
	return strings.Join(path, "."), current, true
}

// locate returns the value under the key in the shallowest table below the node that holds it, through tables and lists, with the path of
// keys to it, the key as the table spells it last.
func locate(node any, key string) (any, []string, bool) {
	type step struct {
		node any
		path []string
	}
	queue := []step{{node: node}}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		switch typed := at.node.(type) {
		case map[string]any:
			if value, name, ok := child(typed, key); ok {
				return value, append(slices.Clone(at.path), name), true
			}
			for _, name := range slices.Sorted(maps.Keys(typed)) {
				queue = append(queue, step{node: typed[name], path: append(slices.Clone(at.path), name)})
			}
		case []any:
			for _, item := range typed {
				queue = append(queue, step{node: item, path: at.path})
			}
		case []map[string]any:
			for _, item := range typed {
				queue = append(queue, step{node: item, path: at.path})
			}
		}
	}
	return nil, nil, false
}

// child returns the value under the key in a table, or in the first item of a list that has it, with the key as the table spells it.
func child(node any, key string) (any, string, bool) {
	switch typed := node.(type) {
	case map[string]any:
		if value, ok := typed[key]; ok {
			return value, key, true
		}
		for _, name := range slices.Sorted(maps.Keys(typed)) {
			if normalKey(name) == normalKey(key) {
				return typed[name], name, true
			}
		}
	case []any:
		for _, item := range typed {
			if value, name, ok := child(item, key); ok {
				return value, name, true
			}
		}
	case []map[string]any:
		for _, item := range typed {
			if value, name, ok := child(item, key); ok {
				return value, name, true
			}
		}
	}
	return nil, "", false
}

// valueAt returns the value at a path of keys joined by dots, looking through lists.
func valueAt(body map[string]any, path string) (any, bool) {
	var current any = body
	for _, key := range strings.Split(path, ".") {
		next, _, ok := child(current, key)
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}

// findKey returns the value of the first of the keys found anywhere in the body.
func findKey(node any, keys []string) (any, bool) {
	switch typed := node.(type) {
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(typed)) {
			if slices.Contains(keys, normalKey(name)) || slices.Contains(keys, strings.ToLower(name)) {
				return typed[name], true
			}
		}
		for _, name := range slices.Sorted(maps.Keys(typed)) {
			if value, ok := findKey(typed[name], keys); ok {
				return value, true
			}
		}
	case []any:
		for _, item := range typed {
			if value, ok := findKey(item, keys); ok {
				return value, true
			}
		}
	case []map[string]any:
		for _, item := range typed {
			if value, ok := findKey(item, keys); ok {
				return value, true
			}
		}
	}
	return nil, false
}

// carriesKey reports whether the key is anywhere in the body.
func carriesKey(body map[string]any, key string) bool {
	_, ok := findKey(body, []string{normalKey(key)})
	return ok
}

// carriesRole reports whether a message of the body, in a messages or input list, has the role.
func carriesRole(body map[string]any, role string) bool {
	for _, list := range []string{"messages", "input", "contents"} {
		items, _ := body[list].([]any)
		for _, item := range items {
			if message, ok := item.(map[string]any); ok && strings.EqualFold(scalar(message["role"]), role) {
				return true
			}
		}
		if typed, ok := body[list].([]map[string]any); ok {
			for _, message := range typed {
				if strings.EqualFold(scalar(message["role"]), role) {
					return true
				}
			}
		}
	}
	if role == "assistant" {
		return carriesRole(body, "model")
	}
	return false
}
