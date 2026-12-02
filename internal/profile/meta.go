package profile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File in a profile's folder that tells about the profile: what it is for, the name it shows, the names it had
const metaFile = "profile.yaml"

// What profile.yaml tells about a profile
type Meta struct {
	Description string
	// Description written by the helper model rather than a person
	DescriptionAuto bool
	DisplayName     string
	// It is one of the bots of icebath, and the title its bot shows, kept by the bots of icebath
	Bot      bool
	BotTitle string
	// Names it had before it was renamed, oldest first
	PreviousNames []string
}

// Fields of profile.yaml to change, nil keeping what it holds
type MetaUpdate struct {
	Description     *string
	DescriptionAuto *bool
	DisplayName     *string
	PreviousNames   *[]string
	// Whether it is one of the bots of icebath, false taking the block of the bots out, and the title its bot shows
	Bot      *bool
	BotTitle *string
}

// Key of profile.yaml under which the apps of icebath keep what they know of a profile, and the block of the bots within it
const (
	uiMeta  = "ui_meta"
	botMeta = "icebath-bots"
)

var bom = []byte("\xef\xbb\xbf")

// Mapping a YAML file holds, nil when it is not there, does not read or holds no mapping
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

// Whether a YAML value is set: not null, false, a zero number, or an empty text, list or mapping
func truthy(v any) bool {
	if v == nil {
		return false
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Bool:
		return value.Bool()
	case reflect.String, reflect.Slice, reflect.Map:
		return value.Len() > 0
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return value.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return value.Uint() != 0
	case reflect.Float32, reflect.Float64:
		return value.Float() != 0
	}
	return true
}

// Text of a YAML value that is set, empty for one that is not
func text(v any) string {
	if !truthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// Names of a list of previous names, trimmed and each once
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

// What the profile folder's profile.yaml tells, empty for one missing or broken
func ReadMeta(dir string) Meta {
	path := filepath.Join(dir, metaFile)
	meta, _ := keptMeta.of(path, func() (Meta, error) {
		data := readYAML(path)
		meta := Meta{Description: strings.TrimSpace(text(data["description"])), DescriptionAuto: truthy(data["description_auto"]),
			DisplayName: strings.TrimSpace(text(data["display_name"])), PreviousNames: cleanNames(data["previous_names"])}
		if ui, ok := data[uiMeta].(map[string]any); ok {
			if bots, ok := ui[botMeta].(map[string]any); ok {
				meta.Bot, meta.BotTitle = true, strings.TrimSpace(text(bots["title"]))
			}
		}
		return meta, nil
	})
	meta.PreviousNames = slices.Clone(meta.PreviousNames)
	return meta
}

// What the profile.yaml files read told, kept until a file changes
var keptMeta kept[Meta]

// How long after a change of a file its size and time of change may still not tell it from a change right after it, as a file system may
// keep the time of change to the second or two
const settling = 2 * time.Second

// What tells whether a file was written since it was read: the file as it stood just before it was read, and when it was read
type stamp struct {
	file os.FileInfo
	read time.Time
}

// Whether the file is the one read and unchanged since: the same file of the same size and time of change, read long enough after that
// change that no later one could keep its time. A file read within that time, or before its time of change as a clock set back has it, is
// read again
func (s stamp) same(info os.FileInfo) bool {
	return s.file != nil && os.SameFile(s.file, info) && info.Size() == s.file.Size() && info.ModTime().Equal(s.file.ModTime()) &&
		s.read.Sub(s.file.ModTime()) >= settling
}

// Most files whose readings one memo keeps
const keptFiles = 256

// What was made of files by their paths, each kept with the stamp of its file and made again once the file changed. Every caller shares a
// value kept, so a caller that changes what it got changes a copy of it
type kept[T any] struct {
	mu    sync.Mutex
	files map[string]keptFile[T]
}

type keptFile[T any] struct {
	stamp stamp
	value T
}

// What read makes of the file at the path, made again only once the file changed since; read runs each time for a file that is not there,
// saying what that is, and a failure of read is never kept
func (k *kept[T]) of(path string, read func() (T, error)) (T, error) {
	info, err := os.Stat(path)
	if err != nil {
		return read()
	}
	k.mu.Lock()
	found, ok := k.files[path]
	k.mu.Unlock()
	if ok && found.stamp.same(info) {
		return found.value, nil
	}
	at := time.Now()
	value, err := read()
	if err != nil {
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
	k.files[path] = keptFile[T]{stamp: stamp{file: info, read: at}, value: value}
	return value, nil
}

// Top mapping of a YAML file as a node, so a change keeps the order and comments of the rest; an empty one for a file missing, broken or
// holding no mapping
func mappingNode(path string) *yaml.Node {
	var doc yaml.Node
	data, err := os.ReadFile(path)
	if err == nil && utf8.Valid(data) && yaml.Unmarshal(bytes.TrimPrefix(data, bom), &doc) == nil && len(doc.Content) == 1 &&
		doc.Content[0].Kind == yaml.MappingNode {
		return doc.Content[0]
	}
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
}

// Sets the key of a mapping node to the value, in its place when it is there and last when not; nil removes it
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

// Whether the mapping node holds the key
func holds(mapping *yaml.Node, key string) bool {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return true
		}
	}
	return false
}

// Mapping node the key of a mapping node holds: the one there, an empty one in place of anything else it holds, else an empty one made
// last in the mapping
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

// Changes the fields given of the profile folder's profile.yaml, keeping everything else it holds in its order
func WriteMeta(dir string, update MetaUpdate) error {
	if !fsx.IsDir(dir) {
		return &NotFoundError{fmt.Sprintf("The folder of the profile, %s, does not exist.", dir)}
	}
	path := filepath.Join(dir, metaFile)
	mapping := mappingNode(path)
	var errs []error
	if update.Description != nil {
		errs = append(errs, put(mapping, "description", strings.TrimSpace(*update.Description)))
	}
	if update.DescriptionAuto != nil {
		errs = append(errs, put(mapping, "description_auto", *update.DescriptionAuto))
	}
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
	switch {
	case update.Bot != nil && !*update.Bot:
		// The block of the bots goes, and the key of the apps with it once nothing else is under it
		if holds(mapping, uiMeta) {
			ui := nested(mapping, uiMeta)
			errs = append(errs, put(ui, botMeta, nil))
			if len(ui.Content) == 0 {
				errs = append(errs, put(mapping, uiMeta, nil))
			}
		}
	case update.Bot != nil, update.BotTitle != nil && holds(mapping, uiMeta) && holds(nested(mapping, uiMeta), botMeta):
		// What else the block holds, such as what another app of icebath keeps there, stays as it is
		bots := nested(nested(mapping, uiMeta), botMeta)
		if update.BotTitle != nil {
			var value any
			if title := strings.TrimSpace(*update.BotTitle); title != "" {
				value = title
			}
			errs = append(errs, put(bots, "title", value))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	out, err := yaml.Marshal(mapping)
	if err != nil {
		return err
	}
	return fsx.Replace(path, out, 0o644)
}
