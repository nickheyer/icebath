package tools

import (
	"cmp"
	"encoding"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

// SavedFormat is the JSON Schema format of a string result field naming a file the call saved on the server for a person to read in
// full, such as the whole output of a command, a stored page or a generated image. The typed result lists such a file in
// ToolResult.saved, and ToolService.Saved reads it.
const SavedFormat = "icebath-saved-file"

// SavedFile returns the JSON Schema of a string result field naming a file the call saved on the server (SavedFormat). A list of such
// files is an array whose items are SavedFile.
func SavedFile(description string) map[string]any {
	return map[string]any{"type": "string", "format": SavedFormat, "description": description}
}

// Returned returns the JSON Schema of the object a successful result holds, for Def.Returns: its properties, and the names of those
// every such result carries. An empty description is left out.
func Returned(description string, required []string, properties map[string]any) map[string]any {
	if required == nil {
		required = []string{}
	}
	if properties == nil {
		properties = map[string]any{}
	}
	schema := map[string]any{"type": "object", "properties": properties, "required": required}
	if description != "" {
		schema["description"] = description
	}
	return schema
}

// Saver is implemented by registrants whose tools save files a result names in a folder of the profile beyond the cache folders every
// sandbox shares, such as the media an MCP server returned. Each folder is relative to the profile folder and written with slashes.
// ToolService.Saved reads a file a stored result names only from those folders.
type Saver interface {
	SavedFolders() []string
}

// SavedFolders returns the folders the Saver registrants of r and of its nested registries name, each once, in registration order.
func (r *Registry) SavedFolders() []string {
	var folders []string
	for _, registrant := range r.registrants {
		var named []string
		switch saver := registrant.(type) {
		case *Registry:
			named = saver.SavedFolders()
		case Saver:
			named = saver.SavedFolders()
		}
		for _, folder := range named {
			if !slices.Contains(folders, folder) {
				folders = append(folders, folder)
			}
		}
	}
	return folders
}

// Shape returns the JSON Schema of the JSON value encoding/json writes for a value of sample's type, for Def.Returns, so a tool whose
// result is a Go type declares exactly what it writes. A struct is an object with a property for every field JSON writes, under the
// name JSON gives it, required unless it is omitempty, described by the field's `about` tag when it has one. A string field tagged
// `tools:"saved"`, or a list of such strings, names a file the call saved on the server (SavedFormat). A pointer field without
// omitempty can be null, a map is an object of values of its element type, []byte is base64 text, time.Time is a date-time string, an
// interface or a type that writes its own JSON holds any value, and a type met again inside itself is an open object.
func Shape(sample any) map[string]any {
	return shapeOf(reflect.TypeOf(sample), false, map[reflect.Type]bool{})
}

// shapeOf returns the JSON Schema of t. saved marks a string, or the strings of a list, as files the call saved. seen holds the
// struct types being described, so a type that holds itself ends in an open object. A type that writes its own JSON (time.Time,
// json.RawMessage, any json.Marshaler) is read by what it writes rather than by its fields.
func shapeOf(t reflect.Type, saved bool, seen map[reflect.Type]bool) map[string]any {
	if t == nil {
		return map[string]any{}
	}
	writes := func(method reflect.Type) bool {
		return t.Implements(method) || t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(method)
	}
	switch {
	case t == reflect.TypeFor[time.Time]():
		return map[string]any{"type": "string", "format": "date-time"}
	case writes(reflect.TypeFor[json.Marshaler]()):
		return map[string]any{}
	case writes(reflect.TypeFor[encoding.TextMarshaler]()):
		return map[string]any{"type": "string"}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return shapeOf(t.Elem(), saved, seen)
	case reflect.Struct:
		if seen[t] {
			return map[string]any{"type": "object"}
		}
		seen[t] = true
		defer delete(seen, t)
		properties, required := map[string]any{}, []string{}
		shapeFields(t, properties, &required, seen)
		slices.Sort(required)
		return map[string]any{"type": "object", "properties": properties, "required": required}
	case reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{"type": "array", "items": shapeOf(t.Elem(), saved, seen)}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": shapeOf(t.Elem(), false, seen)}
	case reflect.String:
		if saved {
			return map[string]any{"type": "string", "format": SavedFormat}
		}
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32,
		reflect.Uint64, reflect.Uintptr:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	}
	return map[string]any{}
}

// shapeFields adds the properties of struct type t to properties, and the names of those JSON always writes to required, following
// encoding/json: an embedded struct without a JSON name lends its fields, a field named "-" and an unexported field are left out.
func shapeFields(t reflect.Type, properties map[string]any, required *[]string, seen map[reflect.Type]bool) {
	for i := range t.NumField() {
		field := t.Field(i)
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		inner := field.Type
		if inner.Kind() == reflect.Pointer {
			inner = inner.Elem()
		}
		if field.Anonymous && name == "" && inner.Kind() == reflect.Struct {
			shapeFields(inner, properties, required, seen)
			continue
		}
		if !field.IsExported() {
			continue
		}
		name = cmp.Or(name, field.Name)
		omitted := slices.Contains(strings.Split(options, ","), "omitempty") || slices.Contains(strings.Split(options, ","), "omitzero")
		schema := shapeOf(field.Type, field.Tag.Get("tools") == "saved", seen)
		if slices.Contains(strings.Split(options, ","), "string") {
			schema = map[string]any{"type": "string"}
		}
		if field.Type.Kind() == reflect.Pointer && !omitted {
			if kind, ok := schema["type"].(string); ok {
				schema["type"] = []any{kind, "null"}
			}
		}
		if about := field.Tag.Get("about"); about != "" {
			schema["description"] = about
		}
		properties[name] = schema
		if !omitted {
			*required = append(*required, name)
		}
	}
}

// declaredFiles lists the files the fields returns marks SavedFormat name in data, the decoded JSON value of a result, each with the
// dotted path of its field. A schema built with Go slices or typed maps goes through JSON first, so it is read as JSON reads it.
func declaredFiles(returns map[string]any, data any) []*toolsv1.SavedFile {
	encoded, err := json.Marshal(returns)
	if err != nil {
		return nil
	}
	var schema map[string]any
	if json.Unmarshal(encoded, &schema) != nil {
		return nil
	}
	var files []*toolsv1.SavedFile
	seen := map[string]bool{}
	walkSaved(schema, data, "", func(field, path string) {
		if key := field + "\x00" + path; !seen[key] {
			seen[key] = true
			files = append(files, &toolsv1.SavedFile{Path: path, Kind: toolsv1.SavedKind_SAVED_KIND_DECLARED, Field: field})
		}
	})
	return files
}

// walkSaved calls found for every string in value that schema marks SavedFormat, with the dotted path at which it sits. Every
// alternative of anyOf, oneOf and allOf is followed.
func walkSaved(schema map[string]any, value any, at string, found func(field, path string)) {
	if schema == nil {
		return
	}
	for _, combined := range []string{"anyOf", "oneOf", "allOf"} {
		alternatives, _ := schema[combined].([]any)
		for _, alternative := range alternatives {
			if sub, ok := alternative.(map[string]any); ok {
				walkSaved(sub, value, at, found)
			}
		}
	}
	switch v := value.(type) {
	case map[string]any:
		properties, _ := schema["properties"].(map[string]any)
		others, _ := schema["additionalProperties"].(map[string]any)
		for _, key := range slices.Sorted(maps.Keys(v)) {
			sub, ok := properties[key].(map[string]any)
			if !ok {
				sub = others
			}
			walkSaved(sub, v[key], dotted(at, key), found)
		}
	case []any:
		items, _ := schema["items"].(map[string]any)
		for i, item := range v {
			walkSaved(items, item, dotted(at, strconv.Itoa(i)), found)
		}
	case string:
		if format, _ := schema["format"].(string); format == SavedFormat && strings.TrimSpace(v) != "" {
			found(at, strings.TrimSpace(v))
		}
	}
}

// dotted joins key onto the dotted path at.
func dotted(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}
