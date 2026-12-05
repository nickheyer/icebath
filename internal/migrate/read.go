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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Byte order mark some programs write at the start of a text file
var bom = []byte{0xef, 0xbb, 0xbf}

// Finds the home folder of the user as the environment of the profile names it
func Home(cfg *config.Config) string {
	return fsx.ExpandFrom("~", cfg.Getenv)
}

// Text of a file as UTF-8 with its line ends made \n, a byte order mark and bytes that are no UTF-8 dropped
func ReadText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	data = bytes.TrimPrefix(data, bom)
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.ToValidUTF8(string(data), "")), nil
}

// ReadJSON returns a JSON file's object, read the way programs that allow comments and trailing commas read their files. A missing file
// gives nil and no error.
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
		return nil, fmt.Errorf("%s is not JSON that reads: %s", filepath.Clean(path), err)
	}
	return object, nil
}

// JSON with its comments and the commas before a closing bracket left out, strings left as they are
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

// ReadTOML returns a TOML file's table. A missing file gives nil and no error.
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
		return nil, fmt.Errorf("%s is not TOML that reads: %s", filepath.Clean(path), err)
	}
	return table, nil
}

// Reads the table under a key of a decoded object, nil when it holds none
func Table(object map[string]any, key string) map[string]any {
	table, _ := object[key].(map[string]any)
	return table
}

// Reads a value of a decoded object as text: a string trimmed, a number or a boolean as written, empty for anything else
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

// Reads a list value as texts, the empty ones left out. A single text as a list of it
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

// Texts of a table of names and values, the values that are no text left out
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

// Reads a decoded value as a number, false for one that is none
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

// Whether a decoded value says yes: true, a number that is not zero, or a word that says so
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

// The fields of the YAML front matter a markdown file opens with, and the text after it. No fields for a file with none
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
	heading = regexp.MustCompile(`^(#{1,6})\s+(.*\S)\s*$`)
	bullet  = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(.*\S)\s*$`)
	// Headings that name a context file, which say nothing of an entry under them
	fileHeading = regexp.MustCompile(`(?i)\b(MEMORY|USER|SOUL|AGENTS|TOOLS|IDENTITY|CLAUDE)\.md\b`)
	spaces      = regexp.MustCompile(`\s+`)
)

// Entries splits a markdown file into memory entries: each bullet and paragraph is its own entry, after the headings above it, without code
// and tables, and each entry appears once.
func Entries(text string) []string {
	_, text = Frontmatter(text)
	var entries, headings, paragraph []string
	add := func(content string) {
		var kept []string
		for _, h := range headings {
			if h != "" && !fileHeading.MatchString(h) {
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
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimRightFunc(raw, unicode.IsSpace)
		stripped := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(stripped, "```") || strings.HasPrefix(stripped, "~~~"):
			code = !code
			flush()
		case code:
		case heading.MatchString(stripped):
			flush()
			m := heading.FindStringSubmatch(stripped)
			level := utf8.RuneCountInString(m[1])
			if level-1 < len(headings) {
				headings = headings[:level-1]
			}
			for len(headings) < level-1 {
				headings = append(headings, "")
			}
			headings = append(headings, strings.TrimSpace(m[2]))
		case bullet.MatchString(line):
			flush()
			add(strings.TrimSpace(bullet.FindStringSubmatch(line)[1]))
		case stripped == "" || strings.HasPrefix(stripped, "|") && strings.HasSuffix(stripped, "|"):
			flush()
		default:
			paragraph = append(paragraph, stripped)
		}
	}
	flush()
	var out []string
	seen := map[string]bool{}
	for _, entry := range entries {
		key := strings.ToLower(spaces.ReplaceAllString(strings.TrimSpace(entry), " "))
		if key != "" && !seen[key] {
			seen[key] = true
			out = append(out, strings.TrimSpace(entry))
		}
	}
	return out
}

// Slug returns a name of lower case letters, digits and dashes for a skill, a server or a folder, or the fallback when no usable character
// is left. It keeps at most 64 characters, the Agent Skills specification's limit for a skill name, which skill_manage enforces.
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

// Digest of a folder: the path and the bytes of every file in it, the folders and files named left out
func TreeDigest(dir string, left ...string) string {
	sum, err := fsx.TreeDigest(os.DirFS(dir), func(name string) bool { return slices.Contains(left, filepath.Base(name)) })
	if err != nil {
		return ""
	}
	return sum
}

// Digest of files by their paths and when each last changed, which tells a later reading whether any changed or came, without reading
// them: for a program's sessions, which are many and large
func Stamps(paths []string) string {
	var lines []string
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			lines = append(lines, path+" "+info.ModTime().UTC().Format(time.RFC3339Nano))
		}
	}
	return Digest(lines)
}

// Digest of files by their slash separated paths, as TreeDigest gives it of a folder that holds them, so a skill written out compares
// with one kept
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
	// The order a walk of the folder takes: each folder's entries by name, a folder inside walked where its name falls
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

// Folders below the root that hold a SKILL.md, a skill's folder not entered further, each folder once whatever links lead to it, sorted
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
