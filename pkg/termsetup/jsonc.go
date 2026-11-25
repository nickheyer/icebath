package termsetup

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
)

// End of the JSON string that opens at a place, the end of the content for one left open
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

// JSON with the line and block comments and the trailing commas of a settings file of an editor taken out, text inside strings untouched
// (alpha's)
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

// Place of the first byte of the text that is the one given outside strings and comments, -1 for none: where a list or an object opens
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

// A value as JSON the way an editor writes it, the characters of a when clause left as they are
func encode(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimRight(buf.String(), "\n")
}

// Text of a JSON value, nil for anything that is not a string
func text(raw json.RawMessage) *string {
	var s string
	if json.Unmarshal(raw, &s) != nil || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) {
		return nil
	}
	return &s
}

// The lines of a block of entries put into a JSON list right after its opening bracket, each entry on a line of its own indented by two,
// a comma after each that another follows, the last too when the list held entries before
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
