package sessions

import (
	"reflect"
	"slices"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Capabilities and the Capabilities message carry the same ten facts in the upstream order, each a bool, so the Stats answer can pass
// every fact a store declares on to clients
func TestCapabilitiesMatchTheWire(t *testing.T) {
	want := []string{"FullText", "Substring", "Claims", "CrossProcess", "Remote", "Reopen", "Fences", "Admissions", "Receipts", "Admin"}
	var host, wire []string
	for field := range reflect.TypeFor[Capabilities]().Fields() {
		if field.Type.Kind() != reflect.Bool {
			t.Errorf("the %s fact is a %s, and every fact is a bool", field.Name, field.Type)
		}
		host = append(host, field.Name)
	}
	for field := range reflect.TypeFor[sessionsv1.Capabilities]().Fields() {
		if !field.IsExported() {
			continue
		}
		if field.Type.Kind() != reflect.Bool {
			t.Errorf("the %s fact on the wire is a %s, and every fact is a bool", field.Name, field.Type)
		}
		wire = append(wire, field.Name)
	}
	if !slices.Equal(host, want) {
		t.Errorf("Capabilities has the fields %v, and the facts are %v", host, want)
	}
	if !slices.Equal(wire, want) {
		t.Errorf("the Capabilities message has the fields %v, and the facts are %v", wire, want)
	}
}
