package sessions

import (
	"errors"
	"maps"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// ErrClientEnv reports a client environment that is not a map of variable names to text values
var ErrClientEnv = errors.New("The client environment must map each variable name to a text value, so none of it was kept.")

// Frozen has the three texts that a session froze when a create made it. They decide whether a later create with the same request id
// is an exact retry, and a later change to the profile or to the credential fragments never changes that verdict.
type Frozen struct {
	// Request is the create request the client sent, as JSON text without its request id, key and client environment
	Request string
	// Env is the kept client environment as JSON text, nil when the create came without a client environment
	Env *string
	// Rules is the JSON text for the rules that kept Env, with the behaviour, names, prefixes and secret lists that tools.Client has. Nil
	// means the create kept Env without rules, which keeps every variable
	Rules *string
}

// SameCreateRetry reports whether a create that reuses an existing session's request id repeats exactly the create that made the
// session. The retried request text must match saved.Request by SameCreateRequest. The client environment in request, which has the
// decoded create parameters, must then match saved by SameClientEnv, and a request text that differs skips that check. A stored text
// or a retried request that does not decode returns a storage_unavailable refusal.
func SameCreateRetry(saved Frozen, retry string, request any) (bool, error) {
	same, err := SameCreateRequest(saved.Request, retry)
	if err != nil || !same {
		return false, err
	}
	return SameClientEnv(saved, request)
}

// SameCreateRequest reports whether retry, the request text of a retried create, carries the frozen request text in saved. Both sides
// first lose desktop_local, a mark that an earlier owner added and the client never sent. When a side has model_requested, the typed
// model name, that side also loses model and the resolved route fields: the fields that route_derived in saved lists, or base_url when
// saved has no route_derived. Without route_derived in saved, both sides also lose route_derived. When the two sides then differ, a
// retry with model_requested equal to its model loses model_requested and route_derived and must equal saved in full, which keeps the
// exact retry for a session frozen before a same-name alias got model_requested. Values compare with Python equality on the decoded
// JSON. A text that does not decode to an object, or a route_derived value that is not a list of field names, returns a
// storage_unavailable refusal.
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

// SameClientEnv reports whether the client environment that a retried create sent matches the environment frozen in saved. The request
// has the decoded create parameters, and a nil request has no parameters. A session frozen without an environment matches only a retry
// without client_env, and a frozen environment needs a retry with client_env, where an empty map counts as sent. The sent environment,
// kept by the frozen rules, must then equal the frozen environment in full: a variable the rules drop never counts, while an added
// variable they keep, a missing variable or a changed value makes the retry differ. A sent value that NormaliseClientEnv refuses differs,
// and so does a saved.Rules text that does not decode. A saved.Env text that does not decode, frozen rules that a sent variable needs
// and that are not the four tools.Client lists, or a request that is not a map return a storage_unavailable refusal.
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

// NormaliseClientEnv returns the client environment in value, the decoded client_env that a create sent, kept by rules. Nil rules keep
// every variable, which is how an environment frozen without rules is read. The value must map variable names to text values in a
// *jsonx.Object, a map[string]any or a map[string]string: ErrClientEnv reports any other value, and tools.ErrClient reports more
// variables or characters than a session takes, counted before the rules apply.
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

// retryParam returns the value at key in request, the decoded create parameters, and whether request has the key. A nil request has no
// parameters, and a request that is not a map returns a storage_unavailable refusal.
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
	return nil, false, retryRefusal("client_request", "The create parameters are not a map.")
}

// retryTexts returns value as a map of variable names to text values. It returns false when value is not a map or has a value that is
// not text.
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

// retryText returns v as text, and false when v is not text
func retryText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// retryObject decodes text, a create request text, into an object. Text that does not decode, or that decodes to a value other than an
// object, returns a storage_unavailable refusal for field.
func retryObject(text, field string) (*jsonx.Object, error) {
	decoded, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		return nil, retryRefusal(field, err.Error())
	}
	request, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, retryRefusal(field, "The create request is not a JSON object.")
	}
	return request, nil
}

// retrySent returns the create request in text the way the client sent it: without desktop_local and, when derived is nil, without
// route_derived. A request with model_requested also loses model and the fields that derived lists, or base_url when derived is nil.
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

// retryDerived returns the field names in a route_derived value the way Python iterates the value: each character in a text, each text
// item in a list, and each key in an object. A number, a bool or null in a list is skipped, because no field name equals it. A list or
// an object in a list, and a number or a bool in place of the whole value, return a storage_unavailable refusal.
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
				return nil, retryRefusal("request_json", "The route_derived list has a list or an object in place of a field name.")
			}
		}
		return fields, nil
	}
	return nil, retryRefusal("request_json", "The route_derived value is not a list of field names.")
}

// retryChars splits text into the characters that Python iterates: each UTF-8 character, each lone surrogate in its three-byte form,
// and each other byte.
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

// retryRules reads decoded frozen rules into a tools.Client. The rules must be an object with behaviour, names and prefixes lists of
// text, and a secret list of text or null, where null applies the current credential fragments. Any other shape returns a
// storage_unavailable refusal.
func retryRules(decoded any) (*tools.Client, error) {
	rules, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, retryRefusal("client_env_rules_json", "The frozen rules are not a JSON object.")
	}
	out := &tools.Client{}
	for _, part := range []struct {
		key  string
		into *[]string
	}{{"behaviour", &out.Behaviour}, {"names", &out.Names}, {"prefixes", &out.Prefixes}, {"secret", &out.Secret}} {
		value, ok := rules.Get(part.key)
		switch {
		case !ok:
			return nil, retryRefusal("client_env_rules_json", "The frozen rules have no "+part.key+" list.")
		case value == nil && part.key == "secret":
			continue
		}
		list, ok := value.([]any)
		if !ok {
			return nil, retryRefusal("client_env_rules_json", "The frozen rules have a "+part.key+" value that is not a list.")
		}
		texts := make([]string, 0, len(list))
		for _, item := range list {
			text, ok := retryText(item)
			if !ok {
				return nil, retryRefusal("client_env_rules_json", "The frozen "+part.key+" list has a value that is not text.")
			}
			texts = append(texts, text)
		}
		*part.into = texts
	}
	return out, nil
}

// retryRefusal returns the storage_unavailable refusal for a frozen text or a retried request that cannot be read, with the field
// and the problem
func retryRefusal(field, detail string) error {
	return fault.Refuse(fault.ReasonStorageUnavailable, field, detail)
}
