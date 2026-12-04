package pet

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Fields of pet.json this package reads and writes. A pet.json may hold others, which are kept as they are
const (
	fieldID          = "id"
	fieldDisplayName = "displayName"
	fieldDescription = "description"
	fieldSheet       = "spritesheetPath"
	fieldCreatedBy   = "createdBy"
)

// What createdBy says of a pet that /hatch made
const Generator = "generator"

// Field of pet.json that says which layout of petdex the sheet is of, 2 for the second, whose pet looks around
const VersionField = "spriteVersionNumber"

// File of a pet's folder that says what the pet is
const ManifestName = "pet.json"

// What pet.json says of a pet, every field it holds kept in the order it was written
type Manifest struct {
	fields *jsonx.Object
}

// Manifest of a new pet: its name, its title, what it is and its sheet's file
func NewManifest(name, title, about, sheet string) Manifest {
	return Manifest{fields: jsonx.NewObject(fieldID, name, fieldDisplayName, title, fieldDescription, about, fieldSheet, sheet)}
}

// Manifest the text of a pet.json holds, a byte order mark before it allowed
func ReadManifest(data []byte) (Manifest, error) {
	value, err := jsonx.Decode(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if err != nil {
		return Manifest{}, fmt.Errorf("pet.json is not JSON: %w", err)
	}
	fields, ok := value.(*jsonx.Object)
	if !ok {
		return Manifest{}, errors.New("pet.json is not a JSON object")
	}
	return Manifest{fields: fields}, nil
}

// Text of a field, empty when it is missing or holds no text
func (m Manifest) text(key string) string {
	value, _ := m.fields.Get(key)
	text, _ := value.(string)
	return text
}

func (m Manifest) ID() string          { return m.text(fieldID) }
func (m Manifest) DisplayName() string { return m.text(fieldDisplayName) }
func (m Manifest) Description() string { return m.text(fieldDescription) }
func (m Manifest) Sheet() string       { return m.text(fieldSheet) }
func (m Manifest) CreatedBy() string   { return m.text(fieldCreatedBy) }

// Copy of the manifest with the field set, its place kept when it was there and last otherwise
func (m Manifest) With(key string, value any) Manifest {
	fields := jsonx.NewObject()
	if m.fields != nil {
		fields = m.fields.Clone()
	}
	fields.Set(key, value)
	return Manifest{fields: fields}
}

// Copy of the manifest naming the pet, its title, its sheet's file and who made it, whatever it said of them before. A field given empty
// is left as it was
func (m Manifest) Named(name, title, sheet, maker string) Manifest {
	for _, field := range [][2]string{{fieldID, name}, {fieldDisplayName, title}, {fieldSheet, sheet}, {fieldCreatedBy, maker}} {
		if field[1] != "" {
			m = m.With(field[0], field[1])
		}
	}
	return m
}

// Text of pet.json, indented by two and every character past ASCII escaped, as petdex writes it
func (m Manifest) JSON() ([]byte, error) {
	fields := m.fields
	if fields == nil {
		fields = jsonx.NewObject()
	}
	data, err := jsonx.Indent(fields, true)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}
