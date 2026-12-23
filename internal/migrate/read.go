package migrate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// UTF-8 byte order mark.
var bom = []byte{0xef, 0xbb, 0xbf}

// Home returns the user's home directory from cfg's environment.
func Home(cfg *config.Config) string {
	return fsx.ExpandFrom("~", cfg.Getenv)
}

// ReadText reads a file as valid UTF-8 with normalized \n line endings and any BOM removed.
func ReadText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	data = bytes.TrimPrefix(data, bom)
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.ToValidUTF8(string(data), "")), nil
}

// ReadJSON parses a JSON/JSONC object from path, returning nil without error if the file does not exist.
func ReadJSON(path string) (map[string]any, error) {
	text, err := ReadText(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(text), &object); err == nil {
		return object, nil
	}
	if err := json.Unmarshal([]byte(Plain(text)), &object); err != nil {
		return nil, fmt.Errorf("Failed to parse JSON in %s: %s", filepath.Clean(path), err)
	}
	return object, nil
}

// Plain strips comments and trailing commas from JSONC text while preserving strings.
func Plain(text string) string {
	var b strings.Builder
	runes := []rune(text)
	inString, escaped := false, false
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case inString:
			b.WriteRune(r)
			switch {
			case escaped:
				escaped = false
			case r == '\\':
				escaped = true
			case r == '"':
				inString = false
			}
		case r == '"':
			inString = true
			b.WriteRune(r)
		case r == '/' && i+1 < len(runes) && runes[i+1] == '/':
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
			b.WriteRune('\n')
		case r == '/' && i+1 < len(runes) && runes[i+1] == '*':
			i += 2
			for i+1 < len(runes) && (runes[i] != '*' || runes[i+1] != '/') {
				i++
			}
			i++
		case r == ',':
			j := i + 1
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			if j < len(runes) && (runes[j] == '}' || runes[j] == ']') {
				continue
			}
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ReadTOML parses a TOML table from path, returning nil without error if the file does not exist.
func ReadTOML(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var table map[string]any
	if err := toml.Unmarshal(bytes.TrimPrefix(data, bom), &table); err != nil {
		return nil, fmt.Errorf("Failed to parse TOML in %s: %s", filepath.Clean(path), err)
	}
	return table, nil
}

// Table returns the nested map at object[key], or nil if absent or not a map.
func Table(object map[string]any, key string) map[string]any {
	table, _ := object[key].(map[string]any)
	return table
}

// Text converts a decoded string, bool, or number to trimmed text, returning "" otherwise.
func Text(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case bool:
		return strconv.FormatBool(v)
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e15 {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(v, 10)
	case int:
		return strconv.Itoa(v)
	}
	return ""
}

// Texts converts a string or slice into non-empty trimmed strings.
func Texts(value any) []string {
	var out []string
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if text := Text(item); text != "" {
				out = append(out, text)
			}
		}
	case []string:
		for _, item := range v {
			if text := strings.TrimSpace(item); text != "" {
				out = append(out, text)
			}
		}
	case string:
		if text := strings.TrimSpace(v); text != "" {
			out = []string{text}
		}
	}
	return out
}

// Strings converts a map's values to strings, omitting non-convertible entries.
func Strings(value any) map[string]string {
	table, _ := value.(map[string]any)
	if len(table) == 0 {
		return nil
	}
	out := map[string]string{}
	for name, v := range table {
		if text, ok := v.(string); ok {
			out[name] = text
		} else if text := Text(v); text != "" {
			out[name] = text
		}
	}
	return out
}

// Number converts a decoded numeric or numeric-string value to float64.
func Number(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	case int:
		return float64(v), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	}
	return 0, false
}

// Truth reports whether value represents true (bool true, non-zero number, or affirmative string).
func Truth(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return config.Yes(v)
	}
	n, ok := Number(value)
	return ok && n != 0
}

// Frontmatter extracts leading YAML front matter fields and the remaining Markdown body.
func Frontmatter(text string) (map[string]any, string) {
	text = strings.TrimPrefix(text, string(bom))
	if !strings.HasPrefix(text, "---") {
		return nil, text
	}
	rest := strings.TrimLeft(text[3:], " \t")
	if !strings.HasPrefix(rest, "\n") {
		return nil, text
	}
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil, text
	}
	var fields map[string]any
	if yaml.Unmarshal([]byte(rest[1:end]), &fields) != nil {
		fields = nil
	}
	body := rest[end+4:]
	if at := strings.IndexByte(body, '\n'); at >= 0 && strings.TrimSpace(body[:at]) == "" {
		body = body[at+1:]
	} else if strings.TrimSpace(body) == "" {
		body = ""
	}
	return fields, body
}

var (
	headingLine = lazyRegexp(`^(#{1,6})\s+(.*\S)\s*$`)
	bullet      = lazyRegexp(`^\s*(?:[-*+]|\d+[.)])\s+(.*\S)\s*$`)
	// Context file headings that add no semantic grouping to entries beneath them.
	fileHeading = lazyRegexp(`(?i)\b(MEMORY|USER|SOUL|AGENTS|TOOLS|IDENTITY|CLAUDE)\.md\b`)
	spaces      = lazyRegexp(`\s+`)
)

// Entries splits a Markdown document into deduplicated memory entries prefixed by their heading path, excluding code blocks and tables.
func Entries(text string) []string {
	_, text = Frontmatter(text)
	var entries, headings, paragraph []string
	add := func(content string) {
		var kept []string
		fileHeadingPattern := fileHeading()
		for _, h := range headings {
			if h != "" && !fileHeadingPattern.MatchString(h) {
				kept = append(kept, h)
			}
		}
		if prefix := strings.Join(kept, " > "); prefix != "" {
			content = prefix + ": " + content
		}
		entries = append(entries, content)
	}
	flush := func() {
		if block := strings.TrimSpace(strings.Join(paragraph, " ")); block != "" {
			add(block)
		}
		paragraph = paragraph[:0]
	}
	code := false
	headingPattern := headingLine()
	bulletPattern := bullet()
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimRightFunc(raw, unicode.IsSpace)
		stripped := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(stripped, "```") || strings.HasPrefix(stripped, "~~~"):
			code = !code
			flush()
		case code:
		case headingPattern.MatchString(stripped):
			flush()
			m := headingPattern.FindStringSubmatch(stripped)
			level := utf8.RuneCountInString(m[1])
			if level-1 < len(headings) {
				headings = headings[:level-1]
			}
			for len(headings) < level-1 {
				headings = append(headings, "")
			}
			headings = append(headings, strings.TrimSpace(m[2]))
		case bulletPattern.MatchString(line):
			flush()
			add(strings.TrimSpace(bulletPattern.FindStringSubmatch(line)[1]))
		case stripped == "" || strings.HasPrefix(stripped, "|") && strings.HasSuffix(stripped, "|"):
			flush()
		default:
			paragraph = append(paragraph, stripped)
		}
	}
	flush()
	var out []string
	seen := map[string]bool{}
	spacePattern := spaces()
	for _, entry := range entries {
		key := strings.ToLower(spacePattern.ReplaceAllString(strings.TrimSpace(entry), " "))
		if key != "" && !seen[key] {
			seen[key] = true
			out = append(out, strings.TrimSpace(entry))
		}
	}
	return out
}

// Slug normalizes name to lowercase ASCII alphanumerics and dashes, capped at 64 characters (the Agent Skills name limit),
// returning fallback if empty.
func Slug(name, fallback string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteRune('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 64 {
		slug = strings.Trim(slug[:64], "-")
	}
	if slug == "" {
		return fallback
	}
	return slug
}

// TreeDigest hashes relative paths and file contents under dir, excluding names in left.
func TreeDigest(dir string, left ...string) string {
	sum, err := fsx.TreeDigest(os.DirFS(dir), func(name string) bool { return slices.Contains(left, filepath.Base(name)) })
	if err != nil {
		return ""
	}
	return sum
}

// Stamps hashes file paths and modification timestamps without reading contents, for large session sets.
func Stamps(paths []string) string {
	var lines []string
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			lines = append(lines, path+" "+info.ModTime().UTC().Format(time.RFC3339Nano))
		}
	}
	return Digest(lines)
}

// FilesDigest hashes an in-memory file map using the same traversal order as TreeDigest.
func FilesDigest(files map[string]string) string {
	type node struct {
		children map[string]*node
		data     []byte
		file     bool
	}
	root := &node{children: map[string]*node{}}
	for name, text := range files {
		parts := strings.Split(strings.Trim(filepath.ToSlash(name), "/"), "/")
		at := root
		for i, part := range parts {
			child := at.children[part]
			if child == nil {
				child = &node{children: map[string]*node{}}
				at.children[part] = child
			}
			if i == len(parts)-1 {
				child.data, child.file = []byte(text), true
			}
			at = child
		}
	}
	h := sha256.New()
	// Match directory traversal order: sorted entries, descending into subdirectories in name order.
	var walk func(at *node, prefix string)
	walk = func(at *node, prefix string) {
		for _, name := range slices.Sorted(maps.Keys(at.children)) {
			child, full := at.children[name], path.Join(prefix, name)
			if !child.file {
				walk(child, full)
				continue
			}
			sum := sha256.Sum256(child.data)
			h.Write([]byte(full))
			h.Write([]byte{0})
			h.Write(sum[:])
		}
	}
	walk(root, "")
	return hex.EncodeToString(h.Sum(nil))
}

// SkillFolders finds sorted directories under root containing SKILL.md, resolving symlinks to avoid duplicates.
func SkillFolders(root string, nested bool) []string {
	var found []string
	seen := map[string]bool{}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		real := fsx.Resolved(dir)
		if seen[real] {
			return
		}
		seen[real] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		if dir != root && fsx.IsFile(filepath.Join(dir, "SKILL.md")) {
			found = append(found, dir)
			return
		}
		if dir != root && !nested || depth > 6 {
			return
		}
		for _, entry := range entries {
			if path := filepath.Join(dir, entry.Name()); !strings.HasPrefix(entry.Name(), ".") && fsx.IsDir(path) {
				walk(path, depth+1)
			}
		}
	}
	walk(root, 0)
	slices.Sort(found)
	return found
}
