package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Metadata filename in each profile directory.
const metaFile = "profile.yaml"

// Meta stores display name, bot identity, and previous names from profile.yaml.
type Meta struct {
	DisplayName string
	// True if this profile is managed by icebath-bots, along with its bot title.
	Bot      bool
	BotTitle string
	// Previous names from past renames, oldest first.
	PreviousNames []string
	// Description says what the profile is good at for orchestrators that route work; Generated marks one the describer wrote.
	Description string
	Generated   bool
	// UI holds client display metadata, one JSON document per key, and Revisions the write revision of each key, which outlives the
	// key so a client holding a stale copy cannot recreate it.
	UI        map[string]string
	Revisions map[string]int64
}

// MetaUpdate specifies fields to update in profile.yaml; nil fields are left unchanged.
type MetaUpdate struct {
	DisplayName   *string
	PreviousNames *[]string
	// Setting Bot to false removes the bot block; non-nil true or BotTitle updates it.
	Bot      *bool
	BotTitle *string
	// Description replaces the description (empty removes it) and Generated records whether the describer wrote it.
	Description *string
	Generated   *bool
}

// YAML keys in profile.yaml for UI metadata, the write revision of each of its keys, and bot metadata.
const (
	uiMeta      = "ui_meta"
	uiRevisions = "_ui_meta_revisions"
	botMeta     = "icebath-bots"
)

var bom = []byte("\xef\xbb\xbf")

// readYAML parses a YAML mapping file, returning nil if missing, invalid, or not a mapping.
func readYAML(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return nil
	}
	var doc any
	if yaml.Unmarshal(bytes.TrimPrefix(data, bom), &doc) != nil {
		return nil
	}
	if doc == nil {
		return map[string]any{}
	}
	m, _ := doc.(map[string]any)
	return m
}

// truthy reports whether a decoded YAML value is non-null, non-false, and non-zero/non-empty.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case map[any]any:
		return len(v) > 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case uint64:
		return v != 0
	case float64:
		return v != 0
	}
	return true
}

// revisions reads a _ui_meta_revisions mapping, keeping non-negative integer revisions and clamping negative ones to zero.
func revisions(raw any) map[string]int64 {
	held, _ := raw.(map[string]any)
	out := make(map[string]int64, len(held))
	for key, value := range held {
		switch n := value.(type) {
		case int:
			out[key] = max(int64(n), 0)
		case int64:
			out[key] = max(n, 0)
		case uint64:
			out[key] = int64(min(n, math.MaxInt64))
		}
	}
	return out
}

// uiDocuments renders each ui_meta key as one JSON document, turning YAML-only values (timestamps, non-string keys) into JSON ones.
func uiDocuments(raw any) map[string]string {
	held, _ := raw.(map[string]any)
	if len(held) == 0 {
		return nil
	}
	out := make(map[string]string, len(held))
	for key, value := range held {
		if data, err := json.Marshal(jsonable(value)); err == nil {
			out[key] = string(data)
		}
	}
	return out
}

// jsonable converts a decoded YAML value into one encoding/json can write.
func jsonable(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = jsonable(item)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[fmt.Sprint(key)] = jsonable(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = jsonable(item)
		}
		return out
	case time.Time:
		if v.Equal(v.Truncate(24*time.Hour)) && v.Location() == time.UTC {
			return v.Format(time.DateOnly)
		}
		return v.Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return strconv.FormatFloat(v, 'g', -1, 64)
		}
	}
	return v
}

// text returns v as a non-empty string if truthy, or empty otherwise.
func text(v any) string {
	if !truthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// cleanNames trims and deduplicates a list of previous profile names.
func cleanNames(raw any) []string {
	items, _ := raw.([]any)
	var out []string
	for _, item := range items {
		if name := strings.TrimSpace(text(item)); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// ReadMeta reads profile.yaml from dir, returning an empty Meta if missing or invalid.
func ReadMeta(dir string) Meta {
	path := filepath.Join(dir, metaFile)
	meta, _ := keptMeta.of(path, func() (Meta, error) {
		data := readYAML(path)
		meta := Meta{DisplayName: strings.TrimSpace(text(data["display_name"])), PreviousNames: cleanNames(data["previous_names"]),
			Description: strings.TrimSpace(text(data["description"])), Generated: truthy(data["description_auto"]),
			UI: uiDocuments(data[uiMeta]), Revisions: revisions(data[uiRevisions])}
		if ui, ok := data[uiMeta].(map[string]any); ok {
			if bots, ok := ui[botMeta].(map[string]any); ok {
				meta.Bot, meta.BotTitle = true, strings.TrimSpace(text(bots["title"]))
			}
		}
		return meta, nil
	})
	meta.PreviousNames = slices.Clone(meta.PreviousNames)
	meta.UI, meta.Revisions = maps.Clone(meta.UI), maps.Clone(meta.Revisions)
	return meta
}

// keptMeta caches parsed profile.yaml metadata until the file changes.
var keptMeta kept[Meta]

// stamp records the settled version stamp and read time of a cached file.
type stamp struct {
	version string
	read    time.Time
}

// keptFiles is the maximum number of entries cached in kept.
const keptFiles = 256

// kept caches derived file values by path and invalidates them when the file version changes.
// Callers share cached values and must copy any mutable slices before modifying them.
type kept[T any] struct {
	mu    sync.Mutex
	files map[string]keptFile[T]
}

type keptFile[T any] struct {
	stamp stamp
	value T
}

// of returns the cached value for path if its settled version is unchanged, otherwise recomputing via read.
// Errors and unsettled files are not cached.
func (k *kept[T]) of(path string, read func() (T, error)) (T, error) {
	version, settled := fsx.Settled(path)
	if version == "" {
		return read()
	}
	k.mu.Lock()
	found, ok := k.files[path]
	k.mu.Unlock()
	if ok && settled && found.stamp.version == version {
		return found.value, nil
	}
	at := time.Now()
	value, err := read()
	if err != nil || !settled {
		return value, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.files == nil {
		k.files = map[string]keptFile[T]{}
	}
	if _, ok := k.files[path]; !ok && len(k.files) >= keptFiles {
		oldest := ""
		for other, file := range k.files {
			if oldest == "" || file.stamp.read.Before(k.files[oldest].stamp.read) {
				oldest = other
			}
		}
		delete(k.files, oldest)
	}
	k.files[path] = keptFile[T]{stamp: stamp{version: version, read: at}, value: value}
	return value, nil
}

// mappingNode parses data into its root YAML mapping node, preserving key order and comments, or returns an empty mapping.
func mappingNode(data []byte) *yaml.Node {
	var doc yaml.Node
	if utf8.Valid(data) && yaml.Unmarshal(bytes.TrimPrefix(data, bom), &doc) == nil && len(doc.Content) == 1 &&
		doc.Content[0].Kind == yaml.MappingNode {
		// The fields are found by the text of the key node.
		config.PlainKeys(doc.Content[0])
		return doc.Content[0]
	}
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
}

// put sets key in mapping to value (or removes it if value is nil), updating in place or appending at the end.
func put(mapping *yaml.Node, key string, value any) error {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value != key {
			continue
		}
		if value == nil {
			mapping.Content = slices.Delete(mapping.Content, i, i+2)
			return nil
		}
		return mapping.Content[i+1].Encode(value)
	}
	if value == nil {
		return nil
	}
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return err
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &node)
	return nil
}

// holds reports whether mapping contains key.
func holds(mapping *yaml.Node, key string) bool {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return true
		}
	}
	return false
}

// nested returns the mapping node at key in mapping, creating or replacing it with an empty mapping if missing or non-mapping.
func nested(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value != key {
			continue
		}
		if mapping.Content[i+1].Kind != yaml.MappingNode {
			mapping.Content[i+1] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		return mapping.Content[i+1]
	}
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, node)
	return node
}

// WriteMeta updates the specified fields in dir/profile.yaml under a file lock while preserving other keys and ordering.
func WriteMeta(dir string, update MetaUpdate) error {
	if !fsx.IsDir(dir) {
		return &NotFoundError{fmt.Sprintf("Profile directory %s does not exist.", dir)}
	}
	return fsx.Update(filepath.Join(dir, metaFile), 0o644, func(data []byte) ([]byte, error) {
		return changedMeta(data, update)
	})
}

// changedMeta applies update to raw profile.yaml bytes and marshals the result.
func changedMeta(data []byte, update MetaUpdate) ([]byte, error) {
	mapping := mappingNode(data)
	var errs []error
	if update.DisplayName != nil {
		var value any
		if name := strings.TrimSpace(*update.DisplayName); name != "" {
			value = name
		}
		errs = append(errs, put(mapping, "display_name", value))
	}
	if update.PreviousNames != nil {
		items := make([]any, len(*update.PreviousNames))
		for i, name := range *update.PreviousNames {
			items[i] = name
		}
		var value any
		if names := cleanNames(items); len(names) > 0 {
			value = names
		}
		errs = append(errs, put(mapping, "previous_names", value))
	}
	if update.Description != nil {
		var value any
		if described := strings.TrimSpace(*update.Description); described != "" {
			value = described
		}
		errs = append(errs, put(mapping, "description", value))
		if value == nil {
			errs = append(errs, put(mapping, "description_auto", nil))
		}
	}
	if update.Generated != nil && (update.Description == nil || strings.TrimSpace(*update.Description) != "") {
		errs = append(errs, put(mapping, "description_auto", *update.Generated))
	}
	switch {
	case update.Bot != nil && !*update.Bot:
		// Remove the bot metadata block, and prune ui_meta if it becomes empty.
		if holds(mapping, uiMeta) && holds(nested(mapping, uiMeta), botMeta) {
			ui := nested(mapping, uiMeta)
			errs = append(errs, put(ui, botMeta, nil), bump(mapping, botMeta))
			if len(ui.Content) == 0 {
				errs = append(errs, put(mapping, uiMeta, nil))
			}
		}
	case update.Bot != nil, update.BotTitle != nil && holds(mapping, uiMeta) && holds(nested(mapping, uiMeta), botMeta):
		// Preserve any sibling keys inside ui_meta.
		bots := nested(nested(mapping, uiMeta), botMeta)
		if update.BotTitle != nil {
			var value any
			if title := strings.TrimSpace(*update.BotTitle); title != "" {
				value = title
			}
			errs = append(errs, put(bots, "title", value))
		}
		// The bot block is a ui_meta key, so a client comparing its revision sees this server-side write.
		errs = append(errs, bump(mapping, botMeta))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return yaml.Marshal(mapping)
}

// storedRevisions reads the _ui_meta_revisions mapping of a profile.yaml root mapping.
func storedRevisions(mapping *yaml.Node) map[string]int64 {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == uiRevisions {
			var raw any
			if mapping.Content[i+1].Decode(&raw) == nil {
				return revisions(raw)
			}
			break
		}
	}
	return map[string]int64{}
}

// bump raises the stored write revision of the ui_meta keys in a profile.yaml root mapping by one each.
func bump(mapping *yaml.Node, keys ...string) error {
	held := storedRevisions(mapping)
	for _, key := range keys {
		held[key]++
	}
	return put(mapping, uiRevisions, held)
}
