package icebath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Values a setting takes in the grammar of ConfigService.Set, SetAll and Validate beside the ones EncodeValue writes.
const (
	// ResetValue resets a setting to its default, removing it from the settings file
	ResetValue = "null"
	// BlankValue stores empty text
	BlankValue = "''"
)

// Encoded is a value already written in the grammar of ConfigService.Set, which EncodeValue passes on as it is: a value a setting was
// listed with (Setting.value, which holds the mask in place of a secret that is set, and which keeps that secret when sent back), a
// value a picker sets beside its own (Option.sets), or a value a person typed in the grammar.
type Encoded string

// EncodeValue writes value in the grammar ConfigService.Set takes: one line of YAML. Nil resets the setting (ResetValue). Text stays
// text however it reads, so "yes", "50" and "null" are sent quoted, and empty text is BlankValue. A bool, a number and a time.Duration
// (as its text, such as 1m30s) are written as they are, a slice or an array as a flow list, a map with text keys as a flow mapping, a
// pointer as what it points at, and Encoded as it is, also inside a list or a mapping. Any other value, such as a struct, is written as
// its JSON form reads. Text that is no valid UTF-8, and a map whose keys are not text, cannot be written.
func EncodeValue(value any) (string, error) {
	var b strings.Builder
	if err := writeValue(&b, value, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

// valueDepth bounds how deep EncodeValue follows lists and mappings, which a value that holds itself would otherwise follow forever.
const valueDepth = 64

// writeValue writes value to b in the grammar of ConfigService.Set, at depth levels of lists and mappings.
func writeValue(b *strings.Builder, value any, depth int) error {
	if depth > valueDepth {
		return errors.New("The value holds lists or mappings more than 64 levels deep, so it cannot be written as a setting value.")
	}
	switch v := value.(type) {
	case nil:
		b.WriteString(ResetValue)
		return nil
	case Encoded:
		if strings.ContainsAny(string(v), "\r\n") {
			return errors.New("A setting value is one line, and this encoded value holds a line break.")
		}
		b.WriteString(string(v))
		return nil
	case string:
		return writeText(b, v)
	case time.Duration:
		return writeText(b, v.String())
	case bool:
		b.WriteString(strconv.FormatBool(v))
		return nil
	case json.Number:
		b.WriteString(v.String())
		return nil
	case float32:
		writeFloat(b, float64(v), 32)
		return nil
	case float64:
		writeFloat(b, v, 64)
		return nil
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(reflected.Int(), 10))
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		b.WriteString(strconv.FormatUint(reflected.Uint(), 10))
		return nil
	case reflect.String:
		return writeText(b, reflected.String())
	case reflect.Bool:
		b.WriteString(strconv.FormatBool(reflected.Bool()))
		return nil
	case reflect.Float32, reflect.Float64:
		writeFloat(b, reflected.Float(), reflected.Type().Bits())
		return nil
	case reflect.Pointer, reflect.Interface:
		if reflected.IsNil() {
			b.WriteString(ResetValue)
			return nil
		}
		return writeValue(b, reflected.Elem().Interface(), depth+1)
	case reflect.Slice, reflect.Array:
		if reflected.Kind() == reflect.Slice && reflected.IsNil() {
			b.WriteString("[]")
			return nil
		}
		b.WriteByte('[')
		for i := range reflected.Len() {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := writeValue(b, reflected.Index(i).Interface(), depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case reflect.Map:
		if reflected.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("A setting value maps text to values, and this map has keys of type %s.", reflected.Type().Key())
		}
		keys := reflected.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := writeText(b, key.String()); err != nil {
				return err
			}
			b.WriteString(": ")
			if err := writeValue(b, reflected.MapIndex(key).Interface(), depth+1); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("The value cannot be written as a setting value: %w.", err)
	}
	var plain any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&plain); err != nil {
		return fmt.Errorf("The value cannot be written as a setting value: %w.", err)
	}
	return writeValue(b, plain, depth+1)
}

// writeText writes text to b as a double-quoted YAML scalar, which stays text whatever it reads like, and empty text as BlankValue.
func writeText(b *strings.Builder, text string) error {
	if !utf8.ValidString(text) {
		return errors.New("A setting value holds text, and this text is no valid UTF-8.")
	}
	if text == "" {
		b.WriteString(BlankValue)
		return nil
	}
	// Every escape strconv.Quote writes for valid UTF-8 (\a \b \f \n \r \t \v \\ \" \u and \U) means the same in YAML.
	b.WriteString(strconv.Quote(text))
	return nil
}

// writeFloat writes f to b as YAML reads a float, with the precision of bits.
func writeFloat(b *strings.Builder, f float64, bits int) {
	switch {
	case math.IsNaN(f):
		b.WriteString(".nan")
	case math.IsInf(f, 1):
		b.WriteString(".inf")
	case math.IsInf(f, -1):
		b.WriteString("-.inf")
	default:
		b.WriteString(strconv.FormatFloat(f, 'g', -1, bits))
	}
}

// DecodeValue reads a value written in the grammar of ConfigService.Set, such as Setting.value, Option.sets or ValidateResponse.value,
// as YAML 1.2 reads it: nil for null, a string, a bool, an int, a float64, a []any for a list and a map[string]any for a mapping. An
// unquoted yes is the text yes: a toggle setting lists its value as true or false.
func DecodeValue(value string) (any, error) {
	var out any
	if err := yaml.Unmarshal([]byte(value), &out); err != nil {
		return nil, fmt.Errorf("The setting value %q is not valid YAML: %s.", value, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	return out, nil
}

// ValueText returns the text a value in the grammar of ConfigService.Set holds: its text, a toggle or a number as it reads, and empty
// text for null, a list, a mapping and a value that does not read.
func ValueText(value string) string {
	decoded, err := DecodeValue(value)
	if err != nil {
		return ""
	}
	return scalarText(decoded)
}

// scalarText returns the text of a decoded scalar, and empty text for null and a collection.
func scalarText(decoded any) string {
	switch v := decoded.(type) {
	case string:
		return v
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(v)
	}
	return ""
}

// ValueList returns the items of a list value in the grammar of ConfigService.Set as text, each as ValueText reads a scalar, and nil
// for a value that is no list.
func ValueList(value string) []string {
	decoded, err := DecodeValue(value)
	if err != nil {
		return nil
	}
	items, ok := decoded.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, scalarText(item))
	}
	return out
}

// SettingKey joins segments into a setting key, each segment a name of its own whose dots are written "\.", as the key grammar of
// ConfigService takes it: SettingKey("api", "prod.eu", "client_id") is api.prod\.eu.client_id.
func SettingKey(segments ...string) string {
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		escaped[i] = config.Escape(segment)
	}
	return strings.Join(escaped, ".")
}

// EntryKey returns the key of the entry named entry of the table setting table, or of its declared field when field is given, as Get,
// Set and Rename name it: the table key, the entry name with its dots written "\.", then the field, such as providers.openai.base_url.
// table and field are keys as ConfigService declares them, a field of a group of fields being group.field.
func EntryKey(table, entry string, field ...string) string {
	return strings.Join(append([]string{table, config.Escape(entry)}, field...), ".")
}

// KeySegments splits a setting key into its segments, a segment written with "\." holding a dot of its own.
func KeySegments(key string) []string {
	return config.Parts(key)
}

// SettingText returns the value of the setting key in profile, the window's profile when empty, as text: the text of a text setting,
// unmasked, with the variables it names expanded, and any other value as its JSON. found is false, with empty text, while the setting has
// no value. A key may also name a variable of the profile's keys file.
func (c *Client) SettingText(ctx context.Context, key, profile string) (text string, found bool, err error) {
	value, found, err := c.Value(ctx, key, profile)
	if err != nil || !found {
		return "", false, err
	}
	if json.Unmarshal([]byte(value), &text) != nil {
		return value, true, nil
	}
	return text, true, nil
}

// SettingValue is one key a save writes and the value it gets.
type SettingValue struct {
	// Key is the setting, entry, field, section or keys file variable, as ConfigService.Set names it (SettingKey, EntryKey)
	Key string
	// Value is what the key gets, written by EncodeValue: nil resets it, text stays text, an Encoded value goes as it is
	Value any
	// Tag is the unit a bare number counts in, as Setting.input_tag names it, such as GiB, % or min. Empty counts in the setting's own
	// unit
	Tag string
}

// SettingsSave is one write of several settings, all saved or none.
type SettingsSave struct {
	// Profile is the profile whose settings are written, the window's profile when empty
	Profile string
	// Values are the keys and values to write, in order. A key given twice, in any letter case, is refused
	Values []SettingValue
	// Consented says the person confirmed the consent text of every toggle the values turn on (Setting.consent)
	Consented bool
}

// SavedSettings is what a save wrote, read back as the server stores it.
type SavedSettings struct {
	// Note is what the program tells the person after the save: where a secret went, a variable or an administrator that overrides a
	// value, or when the change applies
	Note string
	// Settings are every setting the save wrote, read back as ConfigService.Get builds them, then each table that holds an entry or a
	// field written. A secret that is set reads as the mask
	Settings []*configv1.Setting
}

// Of returns the setting key read back by the save, matching declared segments in any letter case, or nil when the save wrote no such
// setting. Its value decodes with DecodeValue.
func (s *SavedSettings) Of(key string) *configv1.Setting {
	if s == nil {
		return nil
	}
	if i := slices.IndexFunc(s.Settings, func(setting *configv1.Setting) bool { return setting.GetKey() == key }); i >= 0 {
		return s.Settings[i]
	}
	if i := slices.IndexFunc(s.Settings, func(setting *configv1.Setting) bool { return strings.EqualFold(setting.GetKey(), key) }); i >= 0 {
		return s.Settings[i]
	}
	return nil
}

// SaveSettings writes every value of save in one write (ConfigService.SetAll) and returns the settings read back. The server decides
// everything about the write: every value passes the rules Set applies, a picker's choice is saved together with the values it sets
// beside it when the program sends them in one save (Picker.beside, Option.sets), and nothing is saved when one value is refused. A
// refusal is the server's error, which RefusalOf reads (DetailConfigConsent, DetailConfigLocked and the like). A save with no values
// writes nothing and returns an empty answer.
func (c *Client) SaveSettings(ctx context.Context, save SettingsSave) (*SavedSettings, error) {
	if len(save.Values) == 0 {
		return &SavedSettings{}, nil
	}
	request := &configv1.SetAllRequest{Profile: save.Profile, Consented: save.Consented}
	for _, each := range save.Values {
		encoded, err := EncodeValue(each.Value)
		if err != nil {
			return nil, fmt.Errorf("The value for %s cannot be sent, so nothing was saved. %w", each.Key, err)
		}
		request.Values = append(request.Values, &configv1.KeyValue{Key: each.Key, Value: encoded, Tag: each.Tag})
	}
	answer, err := configv1connect.NewConfigServiceClient(c.conn).SetAll(ctx, request)
	if err != nil {
		return nil, err
	}
	return &SavedSettings{Note: answer.GetNote(), Settings: answer.GetSettings()}, nil
}
