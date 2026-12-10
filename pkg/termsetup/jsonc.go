package termsetup

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
)

// stringEnd returns the index after the JSON string starting at open, or len(content) if unterminated.
func stringEnd(content string, open int) int {
	j := open + 1
	for j < len(content) {
		if content[j] == '\\' {
			j += 2
			continue
		}
		j++
		if content[j-1] == '"' {
			break
		}
	}
	return min(j, len(content))
}

// stripComments removes JSONC comments and trailing commas outside string literals.
func stripComments(content string) string {
	var out strings.Builder
	for i := 0; i < len(content); {
		switch {
		case content[i] == '"':
			j := stringEnd(content, i)
			out.WriteString(content[i:j])
			i = j
		case strings.HasPrefix(content[i:], "//"):
			if eol := strings.IndexByte(content[i:], '\n'); eol >= 0 {
				i += eol
			} else {
				i = len(content)
			}
		case strings.HasPrefix(content[i:], "/*"):
			if end := strings.Index(content[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = len(content)
			}
		default:
			out.WriteByte(content[i])
			i++
		}
	}
	bare := out.String()
	out.Reset()
	for i := 0; i < len(bare); {
		switch {
		case bare[i] == '"':
			j := stringEnd(bare, i)
			out.WriteString(bare[i:j])
			i = j
			continue
		case bare[i] == ',':
			if rest := strings.TrimLeftFunc(bare[i+1:], unicode.IsSpace); strings.HasPrefix(rest, "}") || strings.HasPrefix(rest, "]") {
				i++
				continue
			}
		}
		out.WriteByte(bare[i])
		i++
	}
	return out.String()
}

// codeIndex returns the index of the first byte matching want outside strings and comments, or -1 if absent.
func codeIndex(content string, want byte) int {
	for i := 0; i < len(content); {
		switch {
		case content[i] == '"':
			i = stringEnd(content, i)
		case strings.HasPrefix(content[i:], "//"):
			eol := strings.IndexByte(content[i:], '\n')
			if eol < 0 {
				return -1
			}
			i += eol
		case strings.HasPrefix(content[i:], "/*"):
			end := strings.Index(content[i+2:], "*/")
			if end < 0 {
				return -1
			}
			i += end + 4
		case content[i] == want:
			return i
		default:
			i++
		}
	}
	return -1
}

// encode marshals v to JSON without HTML-escaping characters like '&' in when clauses.
func encode(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimRight(buf.String(), "\n")
}

// text unmarshals raw as a JSON string, returning nil for non-strings.
func text(raw json.RawMessage) *string {
	var s string
	if json.Unmarshal(raw, &s) != nil || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) {
		return nil
	}
	return &s
}

// entriesBlock formats entries as a marked JSON array block inserted right after '['.
func entriesBlock(entries []string, more bool) string {
	var lines []string
	for i, entry := range entries {
		if i < len(entries)-1 || more {
			entry += ","
		}
		lines = append(lines, "  "+entry)
	}
	return "\n" + strings.Join(marked("  //", lines...), "\n")
}
