package provider

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Remedies stored in Facts.Refused by dotted field path and applied via RemedyOf:
//   - drop: omit the field from requests;
//   - rename:<field>: move the field's value to <field>;
//   - value:<JSON>: replace the field's value with <JSON>;
//   - oneof:<a>,<b>,...: clamp or map the value onto the allowed values;
//   - on: omit the field when disabled because the provider rejects the off form;
//   - off: force the field to its disabled form;
//   - until:<RFC 3339 time>: omit the field until the specified timestamp.
const (
	RemedyDrop   = "drop"
	RemedyRename = "rename"
	RemedyValue  = "value"
	RemedyOneOf  = "oneof"
	RemedyOn     = "on"
	RemedyOff    = "off"
	RemedyUntil  = "until"
)

// Dotted JSON paths for request body fields tracked in Facts.Refused.
const (
	// FieldTemperature is the sampling temperature across wire formats.
	FieldTemperature = "temperature"
	// FieldReasoningEffort is the effort field in OpenAI-compatible chat requests.
	FieldReasoningEffort = "reasoning_effort"
	// FieldReasoning is the reasoning object in Responses and router requests, and FieldReasoningObjectEffort is its effort key.
	FieldReasoning             = "reasoning"
	FieldReasoningObjectEffort = "reasoning.effort"
	// FieldThinking is the thinking object in Anthropic Messages requests, FieldThinkingBudget is its token budget, and FieldOutputEffort is adaptive effort.
	FieldThinking       = "thinking"
	FieldThinkingBudget = "thinking.budget_tokens"
	FieldOutputEffort   = "output_config.effort"
	// FieldThinkingConfig is the thinking config object in Gemini requests, with FieldThinkingLevel and FieldThinkingTokens.
	FieldThinkingConfig = "thinkingConfig"
	FieldThinkingLevel  = "thinkingConfig.thinkingLevel"
	FieldThinkingTokens = "thinkingConfig.thinkingBudget"
)

// Message-level refusal keys handled directly by message builders rather than ApplyRefused.
const (
	// FieldAlternation controls message role alternation. Remedy on merges adjacent user messages.
	FieldAlternation = "messages.alternate"
	// FieldToolPartMarkers controls cache markers on tool result parts. Remedy drop omits them.
	FieldToolPartMarkers = "messages.tool.cache_control"
)

// RoleField returns the refusal key for a message role (e.g. messages.role.system).
func RoleField(role string) string {
	return "messages.role." + role
}

// CarrierField returns the refusal key for a replayed message metadata carrier (e.g. messages.carrier.reasoning_content).
func CarrierField(name string) string {
	return "messages.carrier." + name
}

// TierRefusal returns the Facts.Refused key for a rejected speed or service tier (e.g. tier:flex).
func TierRefusal(tier string) string {
	return "tier:" + tier
}

// Remedy represents a parsed field mutation learned from a provider refusal.
type Remedy struct {
	// Field is the rejected request field's dotted path.
	Field string
	// Kind is one of the Remedy constants, or empty if unparsed.
	Kind string
	// To is the target field path for RemedyRename.
	To string
	// Value is the decoded JSON replacement for RemedyValue.
	Value any
	// Values lists allowed values for RemedyOneOf.
	Values []string
	// At is the expiration timestamp for RemedyUntil.
	At time.Time
}

// RemedyOf parses a stored refusal string for field into a Remedy.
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

// Holds reports whether the remedy is currently active (always true except for expired RemedyUntil).
func (r Remedy) Holds(now time.Time) bool {
	return r.Kind != "" && (r.Kind != RemedyUntil || now.Before(r.At))
}

// String encodes r into the format stored in Facts.Refused.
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

// Rename returns a remedy string that moves a field to field.
func Rename(field string) string {
	return RemedyRename + ":" + field
}

// UseValue returns a remedy string that replaces a field's value with value.
func UseValue(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return RemedyDrop
	}
	return RemedyValue + ":" + string(encoded)
}

// Until returns a remedy string that suppresses a field until the given time.
func Until(at time.Time) string {
	return RemedyUntil + ":" + at.UTC().Format(time.RFC3339)
}

// OneOf returns a remedy string restricting a field to values.
func OneOf(values ...string) string {
	return RemedyOneOf + ":" + strings.Join(values, ",")
}

// Remedy returns the active learned Remedy for field, or false if none is active.
func (f Facts) Remedy(field string) (Remedy, bool) {
	text, ok := f.Refused[field]
	if !ok {
		return Remedy{}, false
	}
	remedy := RemedyOf(field, text)
	return remedy, remedy.Holds(time.Now())
}

// Refuse records a learned refusal remedy for field on f.
func (f *Facts) Refuse(field, remedy string) {
	if f.Refused == nil {
		f.Refused = map[string]string{}
	}
	f.Refused[field] = remedy
}

// Sends reports whether field is permitted (not suppressed by RemedyDrop).
func (f Facts) Sends(field string) bool {
	remedy, ok := f.Remedy(field)
	return !ok || remedy.Kind != RemedyDrop
}

// Apply mutates body according to r and reports whether body changed.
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

// ApplyRefused applies all non-tier learned field remedies in f to body in sorted field order.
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

// fieldOf resolves the parent map and final key for a dotted path, or false if missing.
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

// made resolves the parent map and final key for a dotted path, creating intermediate maps as needed.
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

// onto maps value onto allowed (exact match, clamped reasoning effort, or nearest numeric candidate).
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

// textOf formats scalar values as strings, or empty for maps and slices.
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

// offForm reports whether value represents a disabled feature state.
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

// turnedOff returns the disabled equivalent of value while preserving its structure, or false if unsupported.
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
