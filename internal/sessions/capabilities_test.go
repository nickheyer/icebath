package sessions

import (
	"reflect"
	"slices"
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestCapabilitiesMatchTheWire verifies Capabilities matches sessionsv1.Capabilities field-for-field.
func TestCapabilitiesMatchTheWire(t *testing.T) {
	want := []string{"FullText", "Substring", "Claims", "CrossProcess", "Remote", "Reopen", "Fences", "Admissions", "Receipts", "Admin"}
	var host, wire []string
	for field := range reflect.TypeFor[Capabilities]().Fields() {
		if field.Type.Kind() != reflect.Bool {
			t.Errorf("Capabilities.%s has type %s, want bool", field.Name, field.Type)
		}
		host = append(host, field.Name)
	}
	for field := range reflect.TypeFor[sessionsv1.Capabilities]().Fields() {
		if !field.IsExported() {
			continue
		}
		if field.Type.Kind() != reflect.Bool {
			t.Errorf("sessionsv1.Capabilities.%s has type %s, want bool", field.Name, field.Type)
		}
		wire = append(wire, field.Name)
	}
	if !slices.Equal(host, want) {
		t.Errorf("Capabilities fields = %v, want %v", host, want)
	}
	if !slices.Equal(wire, want) {
		t.Errorf("sessionsv1.Capabilities fields = %v, want %v", wire, want)
	}
}
