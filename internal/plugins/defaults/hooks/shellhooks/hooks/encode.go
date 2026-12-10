package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf16"
)

// ordered represents a JSON object that preserves field insertion order.
type ordered []field

type field struct {
	key   string
	value any
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := raw(f.key)
		if err != nil {
			return nil, err
		}
		value, err := raw(f.value)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// with returns a copy of o with key set to value, updating in place or appending.
func (o ordered) with(key string, value any) ordered {
	out := append(ordered(nil), o...)
	for i := range out {
		if out[i].key == key {
			out[i].value = value
			return out
		}
	}
	return append(out, field{key, value})
}

// raw encodes value as compact JSON without HTML escaping.
func raw(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// encode formats value as single-line JSON with spaced separators, optionally escaping non-ASCII characters.
func encode(value any, ascii bool) (string, error) {
	compact, err := raw(value)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	in, escaped := false, false
	for _, r := range string(compact) {
		if in {
			switch {
			case escaped:
				escaped = false
			case r == '\\':
				escaped = true
			case r == '"':
				in = false
			}
			if ascii && r > 0x7f {
				for _, unit := range utf16.Encode([]rune{r}) {
					fmt.Fprintf(&out, `\u%04x`, unit)
				}
				continue
			}
			out.WriteRune(r)
			continue
		}
		switch r {
		case '"':
			in = true
		case ',':
			out.WriteString(", ")
			continue
		case ':':
			out.WriteString(": ")
			continue
		}
		out.WriteRune(r)
	}
	return out.String(), nil
}
