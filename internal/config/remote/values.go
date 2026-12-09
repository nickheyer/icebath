package remote

import (
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config/credential"
)

// Largest integer a JSON number carries exactly
const maxSafeInteger = 1<<53 - 1

// Value the plane refuses to store, nothing sent
type ValueError struct{ Message string }

func (e *ValueError) Error() string { return e.Message }

func shownPath(path Path) string {
	if len(path) == 0 {
		return "The top of the settings"
	}
	return Encode(path)
}

func extend(path Path, seg string) Path {
	return append(append(Path{}, path...), seg)
}

// Value as the plane stores it in JSON, a ValueError naming the key when it has no such form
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
			return nil, &ValueError{shownPath(path) + " holds a number that is not finite, which the remote settings can't keep."}
		}
		return v, nil
	case time.Time:
		// A YAML timestamp, as text with its microseconds when it has any and its zone offset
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
				return nil, &ValueError{fmt.Sprintf("%s can't be saved in the remote settings, because two of its names both become %s.", Encode(extend(path, key)), strconv.Quote(key))}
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
	return nil, &ValueError{fmt.Sprintf("%s is %s, which remote settings can't store.", shownPath(path), kind)}
}

// Integer as JSON carries it exactly, a decimal string with a warning beyond what a JSON number holds
func wireInt(n *big.Int, path Path) any {
	if n.IsInt64() && n.Int64() >= -maxSafeInteger && n.Int64() <= maxSafeInteger {
		return int(n.Int64())
	}
	log.Warn().Msgf("config path %s: integer %s is outside ±(2^53-1), sent as a decimal string", shownPath(path), n.String())
	return n.String()
}

// Key of a mapping as the plane stores it, a ValueError for a key that is neither text nor a whole number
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
	return "", &ValueError{fmt.Sprintf("%s has the name %v, which remote settings can't store unquoted. Put the name in quotes.", shownPath(path), key)}
}

// The only value besides nothing that a part holding a secret may have on the plane: a reference to a variable
var reference = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

// Whether the part at the path holds a secret by its name alone, as the plane judges a write: credential.Secret of the key its parts spell,
// so only a key at the top reads as a variable of the .env
func byName(path []string) bool {
	return credential.Secret(strings.Join(path, "."))
}

// Visits the value and everything inside it, items of a list taking the key of their list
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

// First key at or under the path of a set whose value is a secret itself rather than a reference to one, false when none is. The test says
// which parts hold a secret, handed the parts of a key with an item of a list under the key of its list; nil judges each part by its name
func secretLiteral(path Path, value any, secret func(path []string) bool) (Path, bool) {
	if secret == nil {
		secret = byName
	}
	var found Path
	walk(value, path, func(p Path, node any) bool {
		switch n := node.(type) {
		case nil, bool, map[string]any, []any:
			return true
		case string:
			if n == "" || reference.MatchString(n) {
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
