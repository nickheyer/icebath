package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Verbatim wraps an error string meant to be returned to the model without a prefix.
type Verbatim string

func (v Verbatim) Error() string { return string(v) }

// Failure formats a backend error for the model, returning Verbatim errors unmodified.
func Failure(title, kind string, err error) string {
	if text, ok := errors.AsType[Verbatim](err); ok {
		return string(text)
	}
	return fmt.Sprintf("%s %s failed: %v", title, kind, err)
}

// JSON value kind descriptions used in error messages.
const (
	KindList    = "a list"
	KindMapping = "a mapping"
)

// Kind returns a human-readable type name for a raw JSON value.
func Kind(data []byte) string {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return "nothing"
	}
	switch data[0] {
	case 'n':
		return "nothing"
	case 't', 'f':
		return "true or false"
	case '"':
		return "text"
	case '[':
		return KindList
	case '{':
		return KindMapping
	}
	return "a number"
}

// Holds reports whether a raw JSON value is non-empty (not null, false, zero, or an empty string/array/object).
func Holds(data []byte) bool {
	data = bytes.TrimSpace(data)
	switch {
	case len(data) == 0:
		return false
	case data[0] == '"':
		return len(data) > 2
	case data[0] == '[' || data[0] == '{':
		return len(bytes.TrimSpace(data[1:len(data)-1])) > 0
	case data[0] == 't':
		return true
	case data[0] == 'f' || data[0] == 'n':
		return false
	}
	n, _ := strconv.ParseFloat(string(data), 64)
	return n != 0
}

// Object unmarshals a JSON object into v, returning a type mismatch error if data is not an object.
func Object(data []byte, v any) error {
	if got := Kind(data); got != KindMapping {
		return fmt.Errorf("expected a mapping, got %s", got)
	}
	return json.Unmarshal(data, v)
}

// Texts decodes a JSON array or single value into non-empty strings.
type Texts []string

func (t *Texts) UnmarshalJSON(data []byte) error {
	// Unmarshal into a fresh slice to avoid overwriting the input buffer.
	var items []json.RawMessage
	if Kind(data) == KindList {
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
	} else {
		items = []json.RawMessage{data}
	}
	*t = nil
	for _, item := range items {
		if !Holds(item) {
			continue
		}
		var value Text
		if err := json.Unmarshal(item, &value); err != nil {
			return err
		}
		*t = append(*t, value.String())
	}
	return nil
}
