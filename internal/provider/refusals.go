package provider

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Remedies a refusal of a request field can teach, as Facts.Refused keeps them under the field's path. Every wire reads and applies them
// through RemedyOf, so all wires agree on what each one changes:
//   - drop: send the request without the field;
//   - rename:<field>: send the field's value under the other field;
//   - value:<JSON>: send the field with the value instead of the one asked;
//   - oneof:<a>,<b>,...: the field takes only the values named, so the value asked is moved onto them;
//   - on: the provider refuses the field's off form, so the field is never sent turned off;
//   - off: the provider refuses the field's feature, so the field is sent only in its off form;
//   - until:<RFC 3339 time>: the provider refused the field for a while, such as a faster tier with no room on the account, so the field is
//     left out until the time and sent again after it.
const (
	RemedyDrop   = "drop"
	RemedyRename = "rename"
	RemedyValue  = "value"
	RemedyOneOf  = "oneof"
	RemedyOn     = "on"
	RemedyOff    = "off"
	RemedyUntil  = "until"
)

// Request fields the host's own request code reads remedies of, each as a path of keys joined by dots from the top of the body. A wire
// that teaches a remedy of one of these keeps it under the same path.
const (
	// FieldTemperature is the sampling temperature of every wire.
	FieldTemperature = "temperature"
	// FieldReasoningEffort is the effort of an OpenAI compatible chat request.
	FieldReasoningEffort = "reasoning_effort"
	// FieldReasoning is the reasoning object of a Responses request and of a router's chat request, and FieldReasoningObjectEffort the
	// effort in it.
	FieldReasoning             = "reasoning"
	FieldReasoningObjectEffort = "reasoning.effort"
	// FieldThinking is the thinking object of an Anthropic Messages request, FieldThinkingBudget its token budget, and FieldOutputEffort
	// the effort of its adaptive thinking.
	FieldThinking       = "thinking"
	FieldThinkingBudget = "thinking.budget_tokens"
	FieldOutputEffort   = "output_config.effort"
	// FieldThinkingConfig is the thinking config of a Gemini request, FieldThinkingLevel its level and FieldThinkingTokens its budget.
	FieldThinkingConfig = "thinkingConfig"
	FieldThinkingLevel  = "thinkingConfig.thinkingLevel"
	FieldThinkingTokens = "thinkingConfig.thinkingBudget"
)

// Request fields of the messages a wire builds, kept under a path that names the messages list and no key in a body, so ApplyRefused
// leaves them alone and the wire that builds the messages applies each remedy itself.
const (
	// FieldAlternation is the order of the messages' roles. Remedy on: adjacent user messages are sent merged into one.
	FieldAlternation = "messages.alternate"
	// FieldToolPartMarkers is the cache markers on the content parts of tool messages. Remedy drop: tool messages carry no part marker.
	FieldToolPartMarkers = "messages.tool.cache_control"
)

// RoleField returns the path a refusal of the message role is kept under, such as messages.role.system. Remedy value:"<role>": the
// messages are sent with that role instead; drop: their text goes at the start of the first user message.
func RoleField(role string) string {
	return "messages.role." + role
}

// CarrierField returns the path a refusal of a key that replayed messages carry beside their text is kept under, such as
// messages.carrier.reasoning_content. Remedy drop: the wire that owns the key sends no message with it.
func CarrierField(name string) string {
	return "messages.carrier." + name
}

// TierRefusal returns the key that Facts.Refused keeps a refused speed or service tier under, such as tier:flex. Its remedy is drop for a
// tier the provider does not serve the model at, which then goes at the usual tier, or until for a tier with no room at the moment.
func TierRefusal(tier string) string {
	return "tier:" + tier
}

// Remedy is the change a learned refusal makes to a request field.
type Remedy struct {
	// Field is the path of the field the provider refused.
	Field string
	// Kind is one of the Remedy constants. It is empty for text that names no remedy, which changes nothing.
	Kind string
	// To is the field a rename sends the value under.
	To string
	// Value is the value a value remedy sends, decoded from its JSON.
	Value any
	// Values are the values a oneof remedy lets through.
	Values []string
	// At is the time an until remedy lasts to.
	At time.Time
}

// RemedyOf returns the change that a refusal of the field, kept with the remedy text, makes to a request.
func RemedyOf(field, remedy string) Remedy {
	kind, rest, _ := strings.Cut(strings.TrimSpace(remedy), ":")
	out := Remedy{Field: field}
	switch kind = strings.ToLower(strings.TrimSpace(kind)); kind {
	case RemedyDrop, RemedyOn, RemedyOff:
		out.Kind = kind
	case RemedyRename:
		if to := strings.TrimSpace(rest); to != "" && to != field {
			out.Kind, out.To = kind, to
		}
	case RemedyValue:
		var value any
		if err := json.Unmarshal([]byte(rest), &value); err == nil {
			out.Kind, out.Value = kind, value
		}
	case RemedyOneOf:
		for _, value := range strings.Split(rest, ",") {
			if value = strings.TrimSpace(value); value != "" && !slices.Contains(out.Values, value) {
				out.Values = append(out.Values, value)
			}
		}
		if len(out.Values) > 0 {
			out.Kind = kind
		}
	case RemedyUntil:
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(rest)); err == nil {
			out.Kind, out.At = kind, at
		}
	}
	return out
}

// Holds reports whether the remedy still changes a request: every remedy does, but an until remedy only before its time.
func (r Remedy) Holds(now time.Time) bool {
	return r.Kind != "" && (r.Kind != RemedyUntil || now.Before(r.At))
}

// String returns the remedy as Facts.Refused keeps it.
func (r Remedy) String() string {
	switch r.Kind {
	case RemedyRename:
		return Rename(r.To)
	case RemedyValue:
		return UseValue(r.Value)
	case RemedyOneOf:
		return OneOf(r.Values...)
	case RemedyUntil:
		return Until(r.At)
	}
	return r.Kind
}

// Rename returns the remedy text that sends a refused field's value under the field given.
func Rename(field string) string {
	return RemedyRename + ":" + field
}

// UseValue returns the remedy text that sends a refused field with the value given.
func UseValue(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return RemedyDrop
	}
	return RemedyValue + ":" + string(encoded)
}

// Until returns the remedy text that leaves a refused field out until the time.
func Until(at time.Time) string {
	return RemedyUntil + ":" + at.UTC().Format(time.RFC3339)
}

// OneOf returns the remedy text that lets a refused field take only the values given.
func OneOf(values ...string) string {
	return RemedyOneOf + ":" + strings.Join(values, ",")
}

// Remedy returns what a refusal of the field taught about the model. ok is false when nothing did, and once an until remedy passed its
// time.
func (f Facts) Remedy(field string) (Remedy, bool) {
	text, ok := f.Refused[field]
	if !ok {
		return Remedy{}, false
	}
	remedy := RemedyOf(field, text)
	return remedy, remedy.Holds(time.Now())
}

// Refuse records that the provider refused the field for the model, with the remedy text. It is what a wire hands Models.Learn after a
// refusal it read.
func (f *Facts) Refuse(field, remedy string) {
	if f.Refused == nil {
		f.Refused = map[string]string{}
	}
	f.Refused[field] = remedy
}

// Sends reports whether a request may carry the field: false once the provider refused it with the remedy drop.
func (f Facts) Sends(field string) bool {
	remedy, ok := f.Remedy(field)
	return !ok || remedy.Kind != RemedyDrop
}

// Apply makes the remedy's change to the body, each field a path of keys joined by dots, and reports whether it changed anything. A body
// without the field is left as it is.
func (r Remedy) Apply(body map[string]any) bool {
	parent, key, ok := fieldOf(body, r.Field)
	if !ok {
		return false
	}
	value := parent[key]
	switch r.Kind {
	case RemedyDrop:
		delete(parent, key)
	case RemedyUntil:
		if !r.Holds(time.Now()) {
			return false
		}
		delete(parent, key)
	case RemedyRename:
		delete(parent, key)
		target, last := made(body, r.To)
		target[last] = value
	case RemedyValue:
		parent[key] = r.Value
	case RemedyOneOf:
		if slices.Contains(r.Values, strings.TrimSpace(textOf(value))) {
			return false
		}
		moved, ok := onto(value, r.Values)
		if !ok {
			delete(parent, key)
			return true
		}
		parent[key] = moved
	case RemedyOn:
		if !offForm(value) {
			return false
		}
		delete(parent, key)
	case RemedyOff:
		off, ok := turnedOff(value)
		if !ok {
			delete(parent, key)
			return true
		}
		parent[key] = off
	default:
		return false
	}
	return true
}

// ApplyRefused makes in the body the change of every refusal the model's facts learned, in the order of the fields' paths, and returns the
// body. Refused tiers are left to the tier code.
func (f Facts) ApplyRefused(body map[string]any) map[string]any {
	for _, field := range slices.Sorted(maps.Keys(f.Refused)) {
		if strings.HasPrefix(field, "tier:") {
			continue
		}
		if remedy, ok := f.Remedy(field); ok {
			remedy.Apply(body)
		}
	}
	return body
}

// fieldOf returns the table that holds the last key of the path and that key. ok is false when the body lacks the path.
func fieldOf(body map[string]any, path string) (map[string]any, string, bool) {
	keys := strings.Split(path, ".")
	table := body
	for _, key := range keys[:len(keys)-1] {
		inner, ok := table[key].(map[string]any)
		if !ok {
			return nil, "", false
		}
		table = inner
	}
	last := keys[len(keys)-1]
	if _, ok := table[last]; !ok || last == "" {
		return nil, "", false
	}
	return table, last, true
}

// made returns the table that holds the last key of the path, each table on the way made when the body lacks it, and that key.
func made(body map[string]any, path string) (map[string]any, string) {
	keys := strings.Split(path, ".")
	table := body
	for _, key := range keys[:len(keys)-1] {
		inner, ok := table[key].(map[string]any)
		if !ok {
			inner = map[string]any{}
			table[key] = inner
		}
		table = inner
	}
	return table, keys[len(keys)-1]
}

// onto returns the value moved onto the values a field takes: as it is when allowed, an effort clamped onto the allowed efforts, a number
// to the nearest allowed number. ok is false when nothing allowed stands in for it.
func onto(value any, allowed []string) (any, bool) {
	text := strings.TrimSpace(textOf(value))
	if slices.Contains(allowed, text) {
		return value, true
	}
	if Rung(strings.ToLower(text)) >= 0 {
		if clamped := ClampEffort(strings.ToLower(text), allowed, nil); slices.Contains(allowed, clamped) {
			return clamped, true
		}
	}
	if number, err := strconv.ParseFloat(text, 64); err == nil {
		best, found := 0.0, false
		for _, candidate := range allowed {
			if n, err := strconv.ParseFloat(candidate, 64); err == nil && (!found || abs(n-number) < abs(best-number)) {
				best, found = n, true
			}
		}
		if found {
			return best, true
		}
	}
	return nil, false
}

func abs(n float64) float64 {
	if n < 0 {
		return -n
	}
	return n
}

// textOf returns a value as text, empty for a table or a list.
func textOf(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	}
	return ""
}

// offForm reports whether a value turns its feature off in any shape a wire writes: false, an effort of none, a budget of 0, or a table
// with type disabled, enabled false, an effort of none or a budget of 0.
func offForm(value any) bool {
	switch typed := value.(type) {
	case bool:
		return !typed
	case string:
		return strings.EqualFold(typed, "none") || strings.EqualFold(typed, "disabled")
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
			if n, ok := typed[budget]; ok && offForm(n) {
				return true
			}
		}
	}
	return false
}

// turnedOff returns a value in its off form, in the shape the value has: false, none, 0, or a table with its type disabled, enabled false,
// its effort none or its budget 0. ok is false for a value with no off form, which is then left out.
func turnedOff(value any) (any, bool) {
	switch typed := value.(type) {
	case bool:
		return false, true
	case string:
		return "none", true
	case float64, int:
		return 0, true
	case map[string]any:
		off := maps.Clone(typed)
		switch {
		case typed["type"] != nil:
			off = map[string]any{"type": "disabled"}
		case typed["enabled"] != nil:
			off = map[string]any{"enabled": false}
		case typed["effort"] != nil:
			off = map[string]any{"effort": "none"}
		default:
			changed := false
			for _, budget := range []string{"budget_tokens", "thinkingBudget", "thinking_budget"} {
				if _, ok := off[budget]; ok {
					off[budget], changed = 0, true
				}
			}
			if !changed {
				return nil, false
			}
		}
		return off, true
	}
	return nil, false
}
