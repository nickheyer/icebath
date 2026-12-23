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
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Dot-separated request field keys tracked in Facts.Refused alongside provider reasoning fields.
// Paths traversing slices (such as "messages") apply to each element.
const (
	// FieldCacheMarkers controls prompt cache_control markers (remedy: drop).
	FieldCacheMarkers = "cache_control"
	// FieldCacheTTL controls cache marker TTL values (remedy: provider-supported value such as "5m").
	FieldCacheTTL = "cache_control.ttl"
	// FieldToolCallIDs controls replayed tool call ID normalization (remedy: "<n>" alphanumeric chars, defaulting to 24).
	FieldToolCallIDs = "messages.tool_calls.id"
	// FieldToolSchema controls strict tool parameter JSON schema simplification (remedy: off).
	FieldToolSchema = "tools.function.parameters"
)

// EchoField returns the Facts.Refused key requiring replayed assistant turns to echo field (e.g. "messages.reasoning_content").
func EchoField(field string) string {
	return "messages." + field
}

// Lesson represents a parameter adaptation or model constraint extracted from a provider refusal.
type Lesson struct {
	// Field is the dot-separated field path and Remedy is the provider.RemedyOf-encoded action.
	Field, Remedy string
	// MaxOutput is the maximum output token limit reported by the refusal, or 0 if unset.
	MaxOutput int
	// MinOutput is the minimum output token limit reported by the refusal, or 0 if unset.
	MinOutput int
	// NoTools indicates the model does not support tool calling.
	NoTools bool
}

// String formats l for structured logging.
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

// teach applies the lesson to facts.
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

// known reports whether facts already reflect the lesson.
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

// Reader parses wire-specific lessons from a failed request and sent body, returning nil if inapplicable.
type Reader func(failure *provider.APIError, sent map[string]any, facts provider.Facts) []Lesson

// refusalOf returns failure if it is a provider request-shape refusal (400, 404, 422, or statusless request/overflow error).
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

// Core request fields that are never removed by automated refusal lessons.
var essential = []string{"model", "messages", "input", "contents", "prompt", "stream", "tools", "toolconfig", "system", "instructions"}

// Reasoning carrier fields that providers may require echoed on replayed assistant messages.
var echoCarriers = []string{"reasoning_content", "reasoning_details", "reasoning"}

// echoNamed matches each of echoCarriers as a whole word, in the same order.
var echoNamed = eachWord(echoCarriers, func(carrier string) string { return `\b` + carrier + `\b` })

// JSON schema keywords beyond the basic subset (schemaWords require quoting to avoid prose false positives).
var (
	schemaKeywords = []string{"anyof", "oneof", "allof", "$ref", "$defs", "additionalproperties", "patternproperties", "minlength", "maxlength",
		"minitems", "maxitems", "prefixitems"}
	schemaWords = []string{"definitions", "pattern", "format", "const", "minimum", "maximum", "default", "examples", "nullable", "not", "if",
		"then", "else"}
	// keywordNamed matches each of schemaKeywords between non-word characters and wordQuoted each of schemaWords inside quotes, both
	// ignoring case and in the order of their lists.
	keywordNamed = eachWord(schemaKeywords, func(keyword string) string {
		return `(?i)(?:^|[^A-Za-z0-9_])` + regexp.QuoteMeta(keyword) + `(?:$|[^A-Za-z0-9_])`
	})
	wordQuoted = eachWord(schemaWords, func(word string) string { return `(?i)[\x60'"]` + regexp.QuoteMeta(word) + `[\x60'"]` })
)

// Substrings indicating a rejected parameter or value.
var refusalWords = []string{"not supported", "unsupported", "unknown", "unrecognized", "unrecognised", "not permitted", "not allowed",
	"extra inputs", "unexpected", "extraneous", "invalid", "deprecated", "does not support", "doesn't support", "not available", "cannot" + " be",
	"can't" + " be", "is not valid", "not a valid", "cannot find field", "no longer supported"}

var (
	quoted        = compiled("[`'\"\u2018\u2019\u201c\u201d]([A-Za-z_$#/][A-Za-z0-9_$.\\[\\]/#-]*)[`'\"\u2018\u2019\u201c\u201d]")
	namedField    = compiled("(?i)(?:unsupported|unknown|unrecognized|unrecognised|unexpected|extraneous|invalid|extra)\\s+(?:request\\s+)?(?:parameter|argument|field|key|property|name|input)s?(?:\\s+supplied)?\\s*[:=]?\\s*[\\[`'\"]?([A-Za-z_$][A-Za-z0-9_$.\\[\\]-]*)")
	fieldRefused  = compiled("(?i)[\\[`'\"]([A-Za-z_$][A-Za-z0-9_$.\\[\\]-]*)[\\]`'\"]\\s+(?:is|are|was|were)\\s+(?:not supported|unsupported|not permitted|not allowed|deprecated|not a valid|invalid|unknown|unrecognized|not available|no longer supported)")
	pathMessage   = compiled("(?im)^\\s*([A-Za-z_][A-Za-z0-9_.\\[\\]]*):\\s*(?:extra inputs are not permitted|extra fields not permitted|input should be|unexpected|unknown|not supported|unsupported|is not supported)")
	unknownNameAt = compiled("(?i)unknown name \"([^\"]+)\"(?:\\s+at\\s+'([^']+)')?")
	extraneousKey = compiled("(?i)extraneous key \\[([^\\]]+)\\] is not permitted")
	pointer       = compiled("#(/[A-Za-z0-9_/-]+)")
	valueRefused  = compiled("(?i)[`'\"]([A-Za-z_][A-Za-z0-9_.\\[\\]]*)[`'\"]\\s+does not support\\s+[`'\"]?([^`'\"\\s]+)")
	supported     = compiled("(?i)(?:supported values (?:are|is)|supported values:|must be one of|expected one of|should be one of|allowed values (?:are|is)|allowed values:|one of the following|input should be|permitted values (?:are|is)|valid values (?:are|is))\\s*:?\\s*([^.\\n]*)")
	onlyDefault   = compiled("(?i)only the default \\(?\\s*([^)\\s]+)\\s*\\)?\\s*value")
	insteadUse    = compiled("(?i)use\\s+[`'\"]([A-Za-z_][A-Za-z0-9_.]*)[`'\"]\\s+instead")
	lengthOf      = compiled("(?i)(?:length of|exactly|be)\\s+(\\d{1,3})(?:\\s+characters)?|(\\d{1,3})\\s+characters")
	toolIDWords   = compiled("(?i)tool[ _.]call[ _.]?ids?|tool_call_id|function call id")
	// Quoted items in a list of supported values.
	quotedValue = compiled("[`'\"]([^`'\"]+)[`'\"]")
)

// Lessons extracts field remedies and model constraints from failure and sent without relying on provider or model names.
func Lessons(failure *provider.APIError, sent map[string]any, facts provider.Facts) []Lesson {
	if failure == nil {
		return nil
	}
	r := newReading(failure, sent, facts)
	// Evaluate narrower parsers before broader fallbacks.
	for _, read := range []func() []Lesson{r.alternation, r.leastOutput, r.outputCap, r.toolPartMarkers, r.cacheMarkers, r.tier, r.mandatory,
		r.echo, r.carriers, r.toolIDs, r.roles, r.schema, r.param, r.located, r.named, r.tools} {
		if lessons := r.keep(read()); len(lessons) > 0 {
			return lessons
		}
	}
	return nil
}

// reading stores normalized text, error code, and param metadata extracted from a failure.
type reading struct {
	failure *provider.APIError
	sent    map[string]any
	facts   provider.Facts
	// Concatenated unique refusal messages and lowercase copy.
	text, lower string
	// Lowercase messages plus serialized error body for validation-location matching.
	whole string
	code  string
	// Error param path, if provided.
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

// violation describes a structured validation error path and constraint.
type violation struct {
	path, message, kind string
	expected            string
}

// violations extracts Pydantic loc/msg details and Google fieldViolations entries from body.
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

// has reports whether r.lower contains any of phrases.
func (r *reading) has(phrases ...string) bool {
	for _, phrase := range phrases {
		if strings.Contains(r.lower, phrase) {
			return true
		}
	}
	return false
}

// refuses reports whether the message or code indicates an unsupported, unknown, or invalid field/value.
func (r *reading) refuses() bool {
	return r.has(refusalWords...) || strings.Contains(r.code, "unsupported") || strings.Contains(r.code, "unknown") ||
		strings.Contains(r.code, "invalid")
}

// keep filters out essential-field drops, rewrites message carrier drops (skipping required echo fields), and deduplicates lessons.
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

// alternation detects role-alternation refusals when adjacent user messages can be merged.
func (r *reading) alternation() []Lesson {
	if r.failure.Reason != provider.ReasonRoleAlternation || !adjacentUsers(r.sent) {
		return nil
	}
	return []Lesson{{Field: provider.FieldAlternation, Remedy: provider.RemedyOn}}
}

// Output token cap field names across supported API modes.
var capKeys = []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "maxoutputtokens", "maxtokens"}

// Regexes matching minimum output token limit error messages.
var (
	leastValue   = compiled(`(?:>=|\x{2265}|greater than or equal to|(?:must|should|needs to) be at least|(?:no|not) less than)\s*(\d+)`)
	aboveValue   = compiled(`(?:must|should) be greater than\s*(\d+)`)
	leastUnnamed = compiled(`expected a value\s*(?:>=|\x{2265})\s*(\d+)`)
)

// leastOutput extracts minimum required output token bounds, ignoring prompt-size room errors.
func (r *reading) leastOutput() []Lesson {
	asked, ok := sentCap(r.sent)
	if !ok || r.has("context", "prompt", "in the messages", "input tokens", "input length") {
		return nil
	}
	least := 0
	switch {
	case r.namesCap():
		if match := leastValue().FindStringSubmatch(r.lower); match != nil {
			least, _ = strconv.Atoi(match[1])
		} else if match := aboveValue().FindStringSubmatch(r.lower); match != nil {
			if above, err := strconv.Atoi(match[1]); err == nil {
				least = above + 1
			}
		}
	case r.namesNoField():
		if match := leastUnnamed().FindStringSubmatch(r.lower); match != nil {
			least, _ = strconv.Atoi(match[1])
		}
	}
	if least <= asked || r.facts.MaxOutput > 0 && least > r.facts.MaxOutput {
		return nil
	}
	return []Lesson{{MinOutput: least}}
}

// sentCap extracts the output token limit from body, or returns false if absent.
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

// namesCap reports whether the refusal references an output cap field in param, violations, or text.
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

// isCapPath reports whether the final segment of path is an output cap key.
func isCapPath(path string) bool {
	keys := pathKeys(path)
	if len(keys) == 0 {
		return false
	}
	last := keys[len(keys)-1]
	return slices.Contains(capKeys, normalKey(last)) || slices.Contains(capKeys, strings.ToLower(last))
}

// namesNoField reports whether the refusal omits param, validation violations, and quoted sent body keys.
func (r *reading) namesNoField() bool {
	if r.field != "" || len(violations(r.failure.Body)) > 0 {
		return false
	}
	for _, match := range quoted().FindAllStringSubmatch(r.text, -1) {
		if _, _, ok := bodyPath(r.sent, match[1], false); ok {
			return false
		}
	}
	return true
}

// outputCap extracts the model's maximum output token ceiling when rejected above that limit, ignoring remaining-context errors.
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

// toolPartMarkers detects refusals of cache_control markers on tool result content parts.
func (r *reading) toolPartMarkers() []Lesson {
	if !toolPartMarked(r.sent) || !r.says("cache_control", "cache control", "cachecontrol") || !r.says("tool_result", "tool result", "toolresult") {
		return nil
	}
	return []Lesson{{Field: provider.FieldToolPartMarkers, Remedy: provider.RemedyDrop}}
}

// toolPartMarked reports whether any tool message in body contains cache_control on a content part.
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

// cacheMarkers detects rejections of cache_control markers or their TTL.
func (r *reading) cacheMarkers() []Lesson {
	if !r.has("cache_control", "cache control", "cachecontrol", "cachepoint", "cache point") {
		return nil
	}
	if r.has("ttl") && r.facts.Sends(FieldCacheTTL) {
		return []Lesson{{Field: FieldCacheTTL, Remedy: provider.UseValue("5m")}}
	}
	return []Lesson{{Field: FieldCacheMarkers, Remedy: provider.RemedyDrop}}
}

// tier detects rejections of the requested service_tier or speed tier.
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

// Reasoning config structs across supported API modes, copied from package provider on first use.
var reasoningFields = sync.OnceValue(func() []provider.ReasoningFields {
	return []provider.ReasoningFields{provider.ChatFields, provider.ResponsesFields, provider.ToggleFields, provider.AnthropicFields,
		provider.GeminiFields}
})

// mandatory detects refusals requiring reasoning to stay enabled on models where it cannot be disabled.
func (r *reading) mandatory() []Lesson {
	if !r.has("mandatory", "cannot be disabled", "can't be disabled", "cannot disable", "must be enabled", "cannot be turned off",
		"is required for this model", "always on") || !r.has("reason", "think") {
		return nil
	}
	for _, fields := range reasoningFields() {
		for _, field := range []string{fields.Switch, fields.Effort} {
			if value, ok := valueAt(r.sent, field); ok && offValue(value) {
				return []Lesson{{Field: field, Remedy: provider.RemedyOn}}
			}
		}
	}
	return nil
}

// echo detects provider errors requiring replayed assistant messages to include a reasoning carrier field.
func (r *reading) echo() []Lesson {
	if !r.has("missing", "must be passed", "must be provided", "must be included", "must include", "must contain", "is required",
		"are required", "required field", "should be passed", "needs to be passed") {
		return nil
	}
	if !carriesRole(r.sent, "assistant") {
		return nil
	}
	for i, carrier := range echoCarriers {
		if echoNamed()[i].MatchString(r.lower) {
			return []Lesson{{Field: EchoField(carrier), Remedy: provider.RemedyOn}}
		}
	}
	return nil
}

// Patterns for unknown or colliding reasoning carrier fields on replayed assistant messages.
var (
	unknownFieldWords = []string{"extra inputs are not permitted", "is unsupported", "no such field", "unknown field",
		"unrecognized request argument", "unrecognized field", "unknown parameter", "unexpected field", "additional propert", "unknown key"}
	duplicateField   = compiled(`duplicate field[^a-z0-9_]{0,4}([a-z_][a-z0-9_]*)`)
	keylessCollision = "use one reasoning field per message"
	// Match carrier keys as whole words (bare "reasoning" is restricted to messages paths to avoid matching top-level "reasoning").
	carrierNamed = sync.OnceValue(func() map[string]*regexp.Regexp {
		return map[string]*regexp.Regexp{
			"reasoning_content": regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])reasoning_content(?:[^\p{L}\p{N}_]|$)`),
			"reasoning_details": regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])reasoning_details(?:[^\p{L}\p{N}_]|$)`),
			"reasoning":         regexp.MustCompile(`messages[^\n]{0,79}[^\p{L}\p{N}_\n]reasoning(?:[^\p{L}\p{N}_]|$)`),
		}
	})
)

// carriers detects rejected or colliding reasoning carrier fields on replayed assistant messages,
// skipping any field required by EchoField.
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
			if carrierNamed()[key].MatchString(r.whole) {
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

// collides reports whether the refusal reports duplicate reasoning_content or reasoning fields.
func (r *reading) collides() bool {
	for _, match := range duplicateField().FindAllStringSubmatch(r.whole, -1) {
		if match[1] == "reasoning_content" || match[1] == "reasoning" {
			return true
		}
	}
	return false
}

// echoes reports whether facts require echoing key on replayed assistant messages.
// Only provider-spec or refusal-learned echo rules block dropping, not user config alone.
func (r *reading) echoes(key string) bool {
	remedy, ok := r.facts.Remedy(EchoField(key))
	return ok && remedy.Kind == provider.RemedyOn
}

// says reports whether r.whole contains any of phrases.
func (r *reading) says(phrases ...string) bool {
	for _, phrase := range phrases {
		if strings.Contains(r.whole, phrase) {
			return true
		}
	}
	return false
}

// toolIDs detects rejections of replayed tool call ID format or length.
func (r *reading) toolIDs() []Lesson {
	if !toolIDWords().MatchString(r.text) || !r.has("must", "length", "character", "a-z", "format", "invalid") {
		return nil
	}
	if !carriesKey(r.sent, "tool_calls") && !carriesKey(r.sent, "tool_call_id") {
		return nil
	}
	length := 0
	if match := lengthOf().FindStringSubmatch(r.text); match != nil {
		length, _ = strconv.Atoi(firstNonEmpty(match[1], match[2]))
	}
	return []Lesson{{Field: FieldToolCallIDs, Remedy: provider.UseValue(length)}}
}

// Instruction roles that can be renamed or folded into user messages when rejected.
var instructionRoles = []string{"developer", "system"}

// roleNamed matches each of instructionRoles as a word, quoted or not, ignoring case and in the same order.
var roleNamed = eachWord(instructionRoles, func(role string) string { return "(?i)[`'\"]?\\b" + role + "\\b[`'\"]?" })

// roles detects rejections of instruction message roles (developer or system).
func (r *reading) roles() []Lesson {
	if !r.has("role") || !r.refuses() {
		return nil
	}
	for i, role := range instructionRoles {
		if !carriesRole(r.sent, role) || !roleNamed()[i].MatchString(r.text) {
			continue
		}
		var allowed []string
		if match := supported().FindStringSubmatch(r.text); match != nil {
			for _, item := range quoted().FindAllStringSubmatch(match[1], -1) {
				allowed = append(allowed, strings.ToLower(item[1]))
			}
		}
		for _, other := range instructionRoles {
			if other != role && slices.Contains(allowed, other) {
				return []Lesson{{Field: provider.RoleField(role), Remedy: provider.UseValue(other)}}
			}
		}
		if match := insteadUse().FindStringSubmatch(r.text); match != nil && slices.Contains(instructionRoles, strings.ToLower(match[1])) &&
			strings.ToLower(match[1]) != role {
			return []Lesson{{Field: provider.RoleField(role), Remedy: provider.UseValue(strings.ToLower(match[1]))}}
		}
		return []Lesson{{Field: provider.RoleField(role), Remedy: provider.RemedyDrop}}
	}
	return nil
}

// schema detects refusals of advanced JSON schema keywords in tool parameters.
func (r *reading) schema() []Lesson {
	if !r.has("schema", "parameters", "tool", "function") || !r.refuses() || !carriesKey(r.sent, "parameters") && !carriesKey(r.sent, "input_schema") &&
		!carriesKey(r.sent, "inputSchema") {
		return nil
	}
	for _, pattern := range keywordNamed() {
		if pattern.MatchString(r.text) {
			return []Lesson{{Field: FieldToolSchema, Remedy: provider.RemedyOff}}
		}
	}
	for _, pattern := range wordQuoted() {
		if pattern.MatchString(r.text) {
			return []Lesson{{Field: FieldToolSchema, Remedy: provider.RemedyOff}}
		}
	}
	return nil
}

// param inspects the failure's structured param path.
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

// located inspects paths from structured validation violations, Unknown name errors, and extraneous key errors.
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
	for _, match := range unknownNameAt().FindAllStringSubmatch(r.text, -1) {
		at := match[1]
		if match[2] != "" {
			at = match[2] + "." + match[1]
		}
		if path, value, ok := bodyPath(r.sent, at, true); ok {
			out = append(out, r.refusal(path, value, false)...)
		}
	}
	for _, match := range extraneousKey().FindAllStringSubmatch(r.text, -1) {
		at := match[1]
		if where := pointer().FindStringSubmatch(r.text); where != nil {
			at = where[1] + "/" + match[1]
		}
		if path, value, ok := bodyPath(r.sent, at, true); ok {
			out = append(out, r.refusal(path, value, false)...)
		}
	}
	return out
}

// named extracts field paths referenced by error text or quoted keys.
func (r *reading) named() []Lesson {
	if !r.refuses() {
		return nil
	}
	if match := valueRefused().FindStringSubmatch(r.text); match != nil {
		if path, value, ok := bodyPath(r.sent, match[1], true); ok {
			return r.refusal(path, value, true)
		}
	}
	var names []string
	for _, pattern := range []*regexp.Regexp{namedField(), fieldRefused(), pathMessage()} {
		for _, match := range pattern.FindAllStringSubmatch(r.text, -1) {
			names = append(names, match[1])
		}
	}
	for _, name := range names {
		if path, value, ok := bodyPath(r.sent, name, true); ok {
			return r.refusal(path, value, false)
		}
	}
	for _, match := range quoted().FindAllStringSubmatch(r.text, -1) {
		if path, value, ok := bodyPath(r.sent, match[1], false); ok {
			return r.refusal(path, value, false)
		}
	}
	return nil
}

// tools detects refusals indicating the model does not support tool calling.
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

// refusal builds the Lesson for path based on whether its value was rejected or the field itself was unsupported.
func (r *reading) refusal(path string, value any, ofValue bool) []Lesson {
	if field, ok := reasoningParent(path); ok && !ofValue && path == provider.FieldReasoningObjectEffort {
		return []Lesson{{Field: field, Remedy: provider.RemedyDrop}}
	}
	if ofValue || r.has("only the default") {
		return []Lesson{{Field: path, Remedy: r.valueRemedy(value)}}
	}
	if match := insteadUse().FindStringSubmatch(r.text); match != nil && match[1] != path {
		if _, _, there := bodyPath(r.sent, match[1], true); !there {
			return []Lesson{{Field: path, Remedy: provider.Rename(match[1])}}
		}
	}
	return []Lesson{{Field: path, Remedy: provider.RemedyDrop}}
}

// valueRemedy selects the remedy for a rejected field value (enabling off values, defaults, allowed enum lists, or dropping).
func (r *reading) valueRemedy(value any) string {
	if offValue(value) {
		return provider.RemedyOn
	}
	if match := onlyDefault().FindStringSubmatch(r.text); match != nil {
		if number, err := strconv.ParseFloat(match[1], 64); err == nil {
			return provider.UseValue(number)
		}
		return provider.UseValue(strings.Trim(match[1], "`'\""))
	}
	if match := supported().FindStringSubmatch(r.text); match != nil {
		var values []string
		for _, item := range quotedValue().FindAllStringSubmatch(match[1], -1) {
			if value := strings.TrimSpace(item[1]); value != "" && !slices.Contains(values, value) {
				values = append(values, value)
			}
		}
		if len(values) > 0 {
			return provider.OneOf(values...)
		}
	}
	if match := insteadUse().FindStringSubmatch(r.text); match != nil {
		return provider.UseValue(match[1])
	}
	return provider.RemedyDrop
}

// reasoningParent returns the parent switch field when path is a nested reasoning effort key.
func reasoningParent(path string) (string, bool) {
	for _, fields := range reasoningFields() {
		if path == fields.Effort && strings.HasPrefix(fields.Effort, fields.Switch+".") {
			return fields.Switch, true
		}
	}
	return "", false
}

// offValue reports whether value disables a feature (false, zero, "none"/"disabled"/"off", or disabled map).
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

// numberOf converts numeric values to float64, returning 0 otherwise.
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

// normalKey normalizes a key for case- and separator-insensitive comparison.
func normalKey(key string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
}

// pathKeys splits dot, bracket, or JSON-pointer paths into normalized segments.
func pathKeys(raw string) []string {
	raw = strings.Trim(strings.TrimSpace(raw), "`'\"[]")
	raw = strings.TrimPrefix(raw, "#")
	if strings.HasPrefix(raw, "/") {
		return strings.FieldsFunc(raw, func(r rune) bool { return r == '/' })
	}
	return strings.FieldsFunc(raw, func(r rune) bool { return r == '.' || r == '[' || r == ']' })
}

// bodyPath resolves raw against sent and returns the canonical dot-joined path (without array indices) and value.
// When deep is true, a single top-level key absent from sent is located via breadth-first search.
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

// locate performs a breadth-first search for key through maps and slices, returning its value and key path.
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

// child looks up key in a map or slice element using exact then normalized matching.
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

// valueAt resolves a dot-joined path through maps and slices.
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

// findKey returns the first matching value for any of keys in node.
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

// carriesKey reports whether key exists anywhere in body.
func carriesKey(body map[string]any, key string) bool {
	_, ok := findKey(body, []string{normalKey(key)})
	return ok
}

// carriesRole reports whether any message in messages, input, or contents has the given role.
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
