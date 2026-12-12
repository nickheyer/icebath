package tools

import (
	"context"
	"maps"
	"slices"
	"testing"
)

// TestHeldLeavesOutToolsThatJoin verifies that every complete tool waits for the tool set to change before it joins a session's
// carried tool list, except one whose check follows the moment, and that a tool with no schema or no handler is not counted.
func TestHeldLeavesOutToolsThatJoin(t *testing.T) {
	answers := func(context.Context, *Call) string { return "" }
	schema := map[string]any{"description": "Do a thing."}
	nested := &Registry{}
	nested.Register(toolsAlone{{Name: "nested_thing", Schema: schema, Handler: answers}})
	r := &Registry{}
	r.Register(toolsAlone{
		{Name: "steady_thing", Schema: schema, Handler: answers},
		{Name: "checked_thing", Schema: schema, Handler: answers, Check: func(*Env) bool { return false }},
		{Name: "joining_thing", Schema: schema, Handler: answers, Check: func(*Env) bool { return false }, Joins: true},
		{Name: "unhandled_thing", Schema: schema},
		{Name: "shapeless_thing", Handler: answers},
	})
	r.Register(nested)
	want := []string{"checked_thing", "nested_thing", "steady_thing"}
	if got := slices.Sorted(maps.Keys(r.Held())); !slices.Equal(got, want) {
		t.Errorf("Held() = %v, want %v", got, want)
	}
}
