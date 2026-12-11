// Package wire speaks the relay connector contract: the WebSocket frame protocol, the capability descriptor, the per-gateway
// upgrade token, and the connector's HTTP routes for media, provisioning, relevance policy and account linking.
package wire

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// object is a JSON object read leniently: a missing, null or wrongly typed field reads as its zero value, so malformed connector
// input never breaks delivery of the rest of a frame.
type object map[string]json.RawMessage

// parse decodes data as a JSON object, or returns nil when it is not one.
func parse(data []byte) object {
	var o object
	if json.Unmarshal(data, &o) != nil {
		return nil
	}
	return o
}

// has reports whether key is present and not null.
func (o object) has(key string) bool {
	raw, ok := o[key]
	return ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// text returns a string field, or a number field in its JSON spelling (connectors may send numeric IDs), or "" for anything else.
func (o object) text(key string) string {
	raw := bytes.TrimSpace(o[key])
	switch {
	case len(raw) == 0:
		return ""
	case raw[0] == '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	case raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9':
		var n json.Number
		if json.Unmarshal(raw, &n) == nil {
			return n.String()
		}
	}
	return ""
}

// flag returns a field's truthiness: true for true, a non-zero number, a non-empty string, list or object.
func (o object) flag(key string) bool {
	raw := bytes.TrimSpace(o[key])
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case 't':
		return string(raw) == "true"
	case 'f', 'n':
		return false
	case '"':
		var s string
		return json.Unmarshal(raw, &s) == nil && s != ""
	case '[':
		var list []json.RawMessage
		return json.Unmarshal(raw, &list) == nil && len(list) > 0
	case '{':
		var o object
		return json.Unmarshal(raw, &o) == nil && len(o) > 0
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	return err == nil && n != 0
}

// number returns a numeric field, accepting a numeric string the way the connector's peers coerce one, and whether it parsed.
func (o object) number(key string) (float64, bool) {
	raw := bytes.TrimSpace(o[key])
	if len(raw) == 0 {
		return 0, false
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0, false
		}
		raw = []byte(strings.TrimSpace(s))
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	return n, err == nil
}

// object returns a nested object field, or nil.
func (o object) object(key string) object {
	return parse(o[key])
}

// list returns the elements of a list field, or nil.
func (o object) list(key string) []json.RawMessage {
	var list []json.RawMessage
	if json.Unmarshal(o[key], &list) != nil {
		return nil
	}
	return list
}

// strings returns the non-empty string elements of a list field, skipping anything else.
func (o object) strings(key string) []string {
	var out []string
	for _, raw := range o.list(key) {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			out = append(out, s)
		}
	}
	return out
}
