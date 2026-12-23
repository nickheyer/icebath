package sessions

import (
	"errors"
	"maps"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// ErrClientEnv reports a client environment that is not a map of variable names to string values.
var ErrClientEnv = errors.New("Client environment must map variable names to string values.")

// Frozen holds the create request, client environment, and filtering rules frozen when a session was created.
// They determine whether a retried create with the same request ID is an exact retry regardless of later profile or credential changes.
type Frozen struct {
	// Request is the create request JSON without request ID, key, or client_env.
	Request string
	// Env is the retained client environment JSON, or nil if omitted on create.
	Env *string
	// Rules is the serialized tools.Client filtering rules applied to Env, or nil if all variables were kept.
	Rules *string
}

// SameCreateRetry reports whether a retried create request matches the frozen request and client environment in saved.
// Returns a storage_unavailable refusal if stored or retried data cannot be decoded.
func SameCreateRetry(saved Frozen, retry string, request any) (bool, error) {
	same, err := SameCreateRequest(saved.Request, retry)
	if err != nil || !same {
		return false, err
	}
	return SameClientEnv(saved, request)
}

// SameCreateRequest reports whether retry matches saved after stripping desktop_local and owner-resolved route fields when
// model_requested is set. Falls back to full comparison if model_requested equals model. Values compare using Python JSON equality.
func SameCreateRequest(saved, retry string) (bool, error) {
	frozen, err := retryObject(saved, "request_json")
	if err != nil {
		return false, err
	}
	derived, _ := frozen.Get("route_derived")
	left, err := retrySent(saved, "request_json", derived)
	if err != nil {
		return false, err
	}
	right, err := retrySent(retry, "retry_request_json", derived)
	if err != nil {
		return false, err
	}
	if jsonx.Equal(left, right) {
		return true, nil
	}
	sent, err := retryObject(retry, "retry_request_json")
	if err != nil {
		return false, err
	}
	requested, _ := sent.Get("model_requested")
	model, _ := sent.Get("model")
	if jsonx.Equal(requested, model) {
		sent.Delete("model_requested")
		sent.Delete("route_derived")
	}
	return jsonx.Equal(frozen, sent), nil
}

// SameClientEnv reports whether client_env in request matches saved.Env after applying saved.Rules.
// Missing client_env matches only nil saved.Env; returns storage_unavailable if stored environment or required rules are malformed.
func SameClientEnv(saved Frozen, request any) (bool, error) {
	value, sent, err := retryParam(request, "client_env")
	if err != nil {
		return false, err
	}
	if saved.Env == nil || !sent {
		return saved.Env == nil && !sent, nil
	}
	var rules any
	if saved.Rules != nil {
		decoded, err := jsonx.DecodeLoose([]byte(*saved.Rules))
		switch {
		case errors.Is(err, jsonx.ErrValue):
			return false, nil
		case err != nil:
			return false, retryRefusal("client_env_rules_json", err.Error())
		}
		rules = decoded
	}
	variables, err := NormaliseClientEnv(value, nil)
	if err != nil {
		return false, nil
	}
	if rules != nil && len(variables) > 0 {
		frozen, err := retryRules(rules)
		if err != nil {
			return false, err
		}
		variables = frozen.Kept(variables)
	}
	stored, err := jsonx.DecodeLoose([]byte(*saved.Env))
	if err != nil {
		return false, retryRefusal("client_env_json", err.Error())
	}
	return jsonx.Equal(variables, stored), nil
}

// NormaliseClientEnv validates value as a string-to-string map within tools.CheckClient limits and filters it through rules (or keeps
// all variables when rules is nil).
func NormaliseClientEnv(value any, rules *tools.Client) (map[string]string, error) {
	variables, ok := retryTexts(value)
	if !ok {
		return nil, ErrClientEnv
	}
	if err := tools.CheckClient(variables); err != nil {
		return nil, err
	}
	return rules.Kept(variables), nil
}

// retryParam extracts key from request parameters, returning storage_unavailable if request is not a map.
func retryParam(request any, key string) (any, bool, error) {
	switch x := request.(type) {
	case nil:
		return nil, false, nil
	case *jsonx.Object:
		value, ok := x.Get(key)
		return value, ok, nil
	case map[string]any:
		value, ok := x[key]
		return value, ok, nil
	case map[string]string:
		value, ok := x[key]
		return value, ok, nil
	}
	return nil, false, retryRefusal("client_request", "Create parameters must be a map.")
}

// retryTexts converts value into a string map, returning false if value is not a map or contains non-string values.
func retryTexts(value any) (map[string]string, bool) {
	switch x := value.(type) {
	case *jsonx.Object:
		if x == nil {
			return nil, false
		}
		out := make(map[string]string, x.Len())
		for _, name := range x.Keys() {
			text, ok := retryText(x.Value(name))
			if !ok {
				return nil, false
			}
			out[name] = text
		}
		return out, true
	case map[string]any:
		out := make(map[string]string, len(x))
		for name, item := range x {
			text, ok := retryText(item)
			if !ok {
				return nil, false
			}
			out[name] = text
		}
		return out, true
	case map[string]string:
		out := make(map[string]string, len(x))
		maps.Copy(out, x)
		return out, true
	}
	return nil, false
}

// retryText extracts a string from v, returning false if v is not a string.
func retryText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// retryObject decodes text into a JSON object, returning storage_unavailable on error or non-object values.
func retryObject(text, field string) (*jsonx.Object, error) {
	decoded, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		return nil, retryRefusal(field, err.Error())
	}
	request, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, retryRefusal(field, "Create request must be a JSON object.")
	}
	return request, nil
}

// retrySent normalizes a create request by removing desktop_local, route_derived (if derived is nil), and resolved route fields when
// model_requested is present.
func retrySent(text, field string, derived any) (*jsonx.Object, error) {
	request, err := retryObject(text, field)
	if err != nil {
		return nil, err
	}
	request.Delete("desktop_local")
	if derived == nil {
		request.Delete("route_derived")
	}
	if _, ok := request.Get("model_requested"); !ok {
		return request, nil
	}
	request.Delete("model")
	if derived == nil {
		request.Delete("base_url")
		return request, nil
	}
	fields, err := retryDerived(derived)
	if err != nil {
		return nil, err
	}
	for _, name := range fields {
		request.Delete(name)
	}
	return request, nil
}

// retryDerived extracts field names from route_derived using Python iteration semantics (string chars, object keys, or list strings).
func retryDerived(derived any) ([]string, error) {
	switch x := derived.(type) {
	case string:
		return retryChars(x), nil
	case *jsonx.Object:
		return x.Keys(), nil
	case []any:
		fields := make([]string, 0, len(x))
		for _, item := range x {
			switch name := item.(type) {
			case string:
				fields = append(fields, name)
			case []any, *jsonx.Object:
				return nil, retryRefusal("request_json", "route_derived list cannot contain lists or objects.")
			}
		}
		return fields, nil
	}
	return nil, retryRefusal("request_json", "route_derived must be a list of field names.")
}

// retryChars splits text into Python-iterated code points (including three-byte lone surrogates and raw bytes).
func retryChars(text string) []string {
	out := make([]string, 0, len(text))
	for i := 0; i < len(text); {
		_, size := utf8.DecodeRuneInString(text[i:])
		if size == 1 && i+3 <= len(text) && text[i] == 0xed && text[i+1] >= 0xa0 && text[i+1] <= 0xbf && text[i+2] >= 0x80 &&
			text[i+2] <= 0xbf {
			size = 3
		}
		out = append(out, text[i:i+size])
		i += size
	}
	return out
}

// retryRules decodes frozen client_env filtering rules into a *tools.Client.
func retryRules(decoded any) (*tools.Client, error) {
	rules, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, retryRefusal("client_env_rules_json", "Frozen rules must be a JSON object.")
	}
	out := &tools.Client{}
	for _, part := range []struct {
		key  string
		into *[]string
	}{{"behaviour", &out.Behaviour}, {"names", &out.Names}, {"prefixes", &out.Prefixes}, {"secret", &out.Secret}} {
		value, ok := rules.Get(part.key)
		switch {
		case !ok:
			return nil, retryRefusal("client_env_rules_json", "Frozen rules missing "+part.key+" list.")
		case value == nil && part.key == "secret":
			continue
		}
		list, ok := value.([]any)
		if !ok {
			return nil, retryRefusal("client_env_rules_json", "Frozen rules "+part.key+" must be a list.")
		}
		texts := make([]string, 0, len(list))
		for _, item := range list {
			text, ok := retryText(item)
			if !ok {
				return nil, retryRefusal("client_env_rules_json", "Frozen "+part.key+" list must contain only strings.")
			}
			texts = append(texts, text)
		}
		*part.into = texts
	}
	return out, nil
}

func retryRefusal(field, detail string) error {
	return fault.Refuse(fault.ReasonStorageUnavailable, field, detail)
}
