package authority

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// TestVocabularyValues pins shared constants for admissions, workers, and the gateway.
func TestVocabularyValues(t *testing.T) {
	if QueueMax != 32 {
		t.Errorf("QueueMax = %d, want 32", QueueMax)
	}
	if RetryHorizon != 7*24*time.Hour || RetryHorizon.Seconds() != 604800 {
		t.Errorf("RetryHorizon = %v, want 7 days", RetryHorizon)
	}
	if Steering != "steering" {
		t.Errorf("Steering = %q, want steering", Steering)
	}
	if CronPrincipal != "cron-owner" || CronRequestPrefix != "cron:" {
		t.Errorf("CronPrincipal=%q CronRequestPrefix=%q, want cron-owner, cron:", CronPrincipal, CronRequestPrefix)
	}
	if SurfaceKey != "surface_v1" || ClientKey != "client" {
		t.Errorf("SurfaceKey=%q ClientKey=%q, want surface_v1, client", SurfaceKey, ClientKey)
	}
}

// TestAdmittedConflict verifies the request_id field, detail, and errors.Is matching on AdmittedConflict.
func TestAdmittedConflict(t *testing.T) {
	refusal := AdmittedConflict()
	if refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "request_id" ||
		refusal.Detail != "this request id was already admitted with another payload" {
		t.Fatalf("AdmittedConflict = %+v, want admission_conflict on request_id", refusal)
	}
	if !errors.Is(AdmittedConflict(), AdmittedConflict()) {
		t.Error("AdmittedConflict did not match itself via errors.Is")
	}
	if errors.Is(fault.Refuse(fault.ReasonAdmissionConflict, "route", "route belongs to another session"), AdmittedConflict()) {
		t.Error("route conflict unexpectedly matched AdmittedConflict")
	}
	if !errors.Is(AdmittedConflict(), fault.Refuse(fault.ReasonAdmissionConflict, "", "")) {
		t.Error("AdmittedConflict did not match ReasonAdmissionConflict")
	}
}

// TestRetryInputStripsTheStamp verifies that RetryInput removes surface_v1.client without mutating the input and yields matching fingerprints.
func TestRetryInputStripsTheStamp(t *testing.T) {
	cases := []struct {
		name    string
		payload any
		want    any
	}{
		{"stamp only", map[string]any{"text": "same words", "surface_v1": map[string]any{"client": map[string]any{"name": "desktop"}}},
			map[string]any{"text": "same words"}},
		{"stamp beside other keys", map[string]any{"text": "x", "surface_v1": map[string]any{"client": "c", "note": "n"}},
			map[string]any{"text": "x", "surface_v1": map[string]any{"note": "n"}}},
		{"null stamp", map[string]any{"surface_v1": map[string]any{"client": nil}}, map[string]any{}},
		{"ordered object", jsonx.NewObject("text", "x", "surface_v1", jsonx.NewObject("client", "c")), jsonx.NewObject("text", "x")},
	}
	for _, c := range cases {
		got := RetryInput(c.payload)
		if !jsonx.Equal(got, c.want) {
			t.Errorf("%s: RetryInput = %v, want %v", c.name, got, c.want)
		}
		if reflect.TypeOf(got) != reflect.TypeOf(c.want) {
			t.Errorf("%s: RetryInput returned %T, want %T", c.name, got, c.want)
		}
	}

	stamped := map[string]any{"text": "same words", "surface_v1": map[string]any{"client": "desktop-1"}}
	typed := map[string]any{"text": "same words"}
	RetryInput(stamped)
	if surface, ok := stamped["surface_v1"].(map[string]any); !ok || surface["client"] != "desktop-1" {
		t.Errorf("RetryInput mutated input payload: %v", stamped)
	}
	first, err := Fingerprint("s", map[string]any{"input": RetryInput(stamped), "intent": "queue"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Fingerprint("s", map[string]any{"input": RetryInput(typed), "intent": "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Errorf("stamped and unstamped fingerprints differ: %s vs %s", first, second)
	}
}

// TestRetryInputKeepsOrder verifies key ordering when RetryInput rebuilds a *jsonx.Object.
func TestRetryInputKeepsOrder(t *testing.T) {
	payload := jsonx.NewObject("surface_v1", jsonx.NewObject("client", "c", "note", "n"), "text", "x", "a", int64(1))
	got, ok := RetryInput(payload).(*jsonx.Object)
	if !ok {
		t.Fatalf("RetryInput returned %T, want *jsonx.Object", RetryInput(payload))
	}
	if keys := got.Keys(); !slices.Equal(keys, []string{"text", "a", "surface_v1"}) {
		t.Errorf("RetryInput keys = %v, want [text a surface_v1]", keys)
	}
	surface, ok := got.Value("surface_v1").(*jsonx.Object)
	if !ok || !slices.Equal(surface.Keys(), []string{"note"}) {
		t.Errorf("RetryInput surface_v1 = %v, want object with only note key", got.Value("surface_v1"))
	}
	if keys := payload.Keys(); !slices.Equal(keys, []string{"surface_v1", "text", "a"}) {
		t.Errorf("RetryInput mutated original keys to %v", keys)
	}
}

// TestRetryInputReadsMaps verifies support for named map types and pointers to maps.
func TestRetryInputReadsMaps(t *testing.T) {
	type fields map[string]any
	want := map[string]any{"text": "x"}
	for name, payload := range map[string]any{
		"named map":             fields{"text": "x", "surface_v1": fields{"client": "c"}},
		"pointer to map":        &map[string]any{"text": "x", "surface_v1": map[string]any{"client": "c"}},
		"string map inside":     map[string]any{"text": "x", "surface_v1": map[string]string{"client": "c"}},
		"ordered object inside": map[string]any{"text": "x", "surface_v1": jsonx.NewObject("client", "c")},
	} {
		if got := RetryInput(payload); !jsonx.Equal(got, want) {
			t.Errorf("%s: RetryInput = %v, want %v", name, got, want)
		}
	}
}

// TestRetryInputLeavesUnstamped verifies that unstamped values are returned identically without allocation.
func TestRetryInputLeavesUnstamped(t *testing.T) {
	ordered := jsonx.NewObject("surface_v1", jsonx.NewObject("note", "n"))
	cases := []struct {
		name    string
		payload any
	}{
		{"nil", nil},
		{"text", "hello"},
		{"list", []any{map[string]any{"surface_v1": map[string]any{"client": "c"}}}},
		{"no surface", map[string]any{"text": "x"}},
		{"surface is text", map[string]any{"surface_v1": "client"}},
		{"surface is list", map[string]any{"surface_v1": []any{"client"}}},
		{"surface is null", map[string]any{"surface_v1": nil}},
		{"surface without client", map[string]any{"surface_v1": map[string]any{"note": "n"}}},
		{"ordered surface without client", ordered},
		{"nil ordered object", (*jsonx.Object)(nil)},
	}
	for _, c := range cases {
		if got := RetryInput(c.payload); !sameValue(got, c.payload) {
			t.Errorf("%s: RetryInput returned a copy instead of the original value", c.name)
		}
	}
}

// sameValue reports whether a and b reference the same map, pointer, or slice, or are equal scalars.
func sameValue(a, b any) bool {
	ra, rb := reflect.ValueOf(a), reflect.ValueOf(b)
	if !ra.IsValid() || !rb.IsValid() {
		return ra.IsValid() == rb.IsValid()
	}
	if ra.Type() != rb.Type() {
		return false
	}
	switch ra.Kind() {
	case reflect.Map, reflect.Pointer, reflect.Slice:
		return ra.UnsafePointer() == rb.UnsafePointer()
	}
	return a == b
}

// TestLocalSources verifies the local source labels, which are the direct surfaces of internal/surface, and that the list is a copy.
func TestLocalSources(t *testing.T) {
	// Every client a person reaches icebath through directly counts, under each name it goes by, with the command line and an editor.
	want := []string{"tui", "web", "webapp", "desktop", "gui", "mobile", "local", "cli", "oneshot", "acp"}
	if got := LocalSources(); !slices.Equal(got, want) {
		t.Errorf("LocalSources = %v, want %v", got, want)
	}
	for _, source := range want {
		if !LocalSource(source) {
			t.Errorf("LocalSource(%q) = false, want true", source)
		}
	}
	for _, source := range []string{"", "telegram", "api_server", "cron", "subagent", "TUI", "import"} {
		if LocalSource(source) {
			t.Errorf("LocalSource(%q) = true, want false", source)
		}
	}
	changed := LocalSources()
	changed[0] = "telegram"
	if LocalSource("telegram") || !LocalSource("tui") {
		t.Error("mutating LocalSources result affected subsequent calls")
	}
}
