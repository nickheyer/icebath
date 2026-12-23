package remote

import (
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config/credential"
)

// maxSafeInteger is the largest integer representable exactly in IEEE-754 float64 / JSON.
const maxSafeInteger = 1<<53 - 1

// ValueError reports a value that cannot be serialized for Remote Config.
type ValueError struct{ Message string }

func (e *ValueError) Error() string { return e.Message }

func shownPath(path Path) string {
	if len(path) == 0 {
		return "The root settings object"
	}
	return Encode(path)
}

func extend(path Path, seg string) Path {
	return append(append(Path{}, path...), seg)
}

// toWire converts value into a JSON-compatible representation, returning *ValueError if unsupported.
func toWire(value any, path Path) (any, error) {
	switch v := value.(type) {
	case nil, string, bool:
		return v, nil
	case int:
		return wireInt(big.NewInt(int64(v)), path), nil
	case int64:
		return wireInt(big.NewInt(v), path), nil
	case uint64:
		return wireInt(new(big.Int).SetUint64(v), path), nil
	case float32:
		return toWire(float64(v), path)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, &ValueError{shownPath(path) + " contains a non-finite number, which remote settings cannot store."}
		}
		return v, nil
	case time.Time:
		// Format YAML timestamps as RFC 3339 strings, preserving microsecond precision when non-zero.
		text := v.Format("2006-01-02T15:04:05")
		if micro := v.Nanosecond() / 1000; micro != 0 {
			text += fmt.Sprintf(".%06d", micro)
		}
		return text + v.Format("-07:00"), nil
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			wire, err := toWire(item, path)
			if err != nil {
				return nil, err
			}
			out[i] = wire
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			wire, err := toWire(item, extend(path, key))
			if err != nil {
				return nil, err
			}
			out[key] = wire
		}
		return out, nil
	case map[any]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			key, err := wireKey(k, path)
			if err != nil {
				return nil, err
			}
			if _, dup := out[key]; dup {
				return nil, &ValueError{fmt.Sprintf("%s cannot be saved in remote settings because two keys normalize to %s.", Encode(extend(path, key)), strconv.Quote(key))}
			}
			wire, err := toWire(item, extend(path, key))
			if err != nil {
				return nil, err
			}
			out[key] = wire
		}
		return out, nil
	}
	if rv := reflect.ValueOf(value); rv.CanInt() {
		return wireInt(big.NewInt(rv.Int()), path), nil
	} else if rv.CanUint() {
		return wireInt(new(big.Int).SetUint64(rv.Uint()), path), nil
	}
	kind := fmt.Sprintf("a %T value", value)
	if _, binary := value.([]byte); binary {
		kind = "raw bytes"
	}
	return nil, &ValueError{fmt.Sprintf("%s is %s, which remote settings cannot store.", shownPath(path), kind)}
}

// wireInt returns n as an int if within JSON safe-integer bounds, or logs a warning and returns a decimal string.
func wireInt(n *big.Int, path Path) any {
	if n.IsInt64() && n.Int64() >= -maxSafeInteger && n.Int64() <= maxSafeInteger {
		return int(n.Int64())
	}
	log.Warn().Msgf("config path %s: integer %s is outside ±(2^53-1), sent as a decimal string", shownPath(path), n.String())
	return n.String()
}

// wireKey converts a map key to a string, rejecting non-string, non-integer keys.
func wireKey(key any, path Path) (string, error) {
	switch k := key.(type) {
	case string:
		return k, nil
	case int:
		return strconv.Itoa(k), nil
	case int64:
		return strconv.FormatInt(k, 10), nil
	case uint64:
		return strconv.FormatUint(k, 10), nil
	}
	return "", &ValueError{fmt.Sprintf("%s has unquoted key %v, which remote settings cannot store. Quote the key name.", shownPath(path), key)}
}

// reference matches an environment variable reference allowed in place of a raw secret.
var reference = lazyRegexp(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

// byName checks whether path identifies a credential using credential.Secret.
func byName(path []string) bool {
	return credential.Secret(strings.Join(path, "."))
}

// walk traverses value in deterministic order, propagating list parent keys to list elements.
func walk(value any, path Path, visit func(Path, any) bool) bool {
	if !visit(path, value) {
		return false
	}
	switch v := value.(type) {
	case map[string]any:
		for _, k := range sorted(v) {
			if !walk(v[k], extend(path, k), visit) {
				return false
			}
		}
	case []any:
		for _, item := range v {
			if !walk(item, path, visit) {
				return false
			}
		}
	}
	return true
}

// secretLiteral returns the first path under value containing a literal secret rather than an empty value or ${VAR} reference.
func secretLiteral(path Path, value any, secret func(path []string) bool) (Path, bool) {
	if secret == nil {
		secret = byName
	}
	var found Path
	referenced := reference()
	walk(value, path, func(p Path, node any) bool {
		switch n := node.(type) {
		case nil, bool, map[string]any, []any:
			return true
		case string:
			if n == "" || referenced.MatchString(n) {
				return true
			}
		}
		if len(p) == 0 || !secret(slices.Clone(p)) {
			return true
		}
		found = p
		return false
	})
	return found, found != nil
}
