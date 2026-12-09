package authority

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// TestVocabularyValues pins the shared values for admissions, workers and the gateway.
func TestVocabularyValues(t *testing.T) {
	if QueueMax != 32 {
		t.Errorf("QueueMax = %d, want 32", QueueMax)
	}
	if RetryHorizon != 7*24*time.Hour || RetryHorizon.Seconds() != 604800 {
		t.Errorf("RetryHorizon = %v, want seven days", RetryHorizon)
	}
	if Steering != "steering" {
		t.Errorf("Steering = %q, want steering", Steering)
	}
	if CronPrincipal != "cron-owner" || CronRequestPrefix != "cron:" {
		t.Errorf("CronPrincipal, CronRequestPrefix = %q, %q, want cron-owner, cron:", CronPrincipal, CronRequestPrefix)
	}
	if SurfaceKey != "surface_v1" || ClientKey != "client" {
		t.Errorf("SurfaceKey, ClientKey = %q, %q, want surface_v1, client", SurfaceKey, ClientKey)
	}
}

// TestAdmittedConflict checks that the refusal proving an admitted request carries the request_id field and its detail, and that
// errors.Is tells it from every other admission conflict by that field.
func TestAdmittedConflict(t *testing.T) {
	refusal := AdmittedConflict()
	if refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "request_id" ||
		refusal.Detail != "this request id was already admitted with another payload" {
		t.Fatalf("AdmittedConflict = %+v, want admission_conflict on request_id with the admitted detail", refusal)
	}
	if !errors.Is(AdmittedConflict(), AdmittedConflict()) {
		t.Error("errors.Is does not match AdmittedConflict against itself")
	}
	if errors.Is(fault.Refuse(fault.ReasonAdmissionConflict, "route", "the route belongs to another session"), AdmittedConflict()) {
		t.Error("errors.Is matches a route conflict against AdmittedConflict")
	}
	if !errors.Is(AdmittedConflict(), fault.Refuse(fault.ReasonAdmissionConflict, "", "")) {
		t.Error("AdmittedConflict is not an admission_conflict refusal")
	}
}

// TestRetryInputStripsTheStamp checks that the client stamp leaves the retry identity, that surface_v1 goes when nothing else is left in
// it, and that a stamped payload and the same payload without a stamp have one fingerprint.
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
		{"stamp with a null value", map[string]any{"surface_v1": map[string]any{"client": nil}}, map[string]any{}},
		{"ordered object", jsonx.NewObject("text", "x", "surface_v1", jsonx.NewObject("client", "c")), jsonx.NewObject("text", "x")},
	}
	for _, c := range cases {
		got := RetryInput(c.payload)
		if !jsonx.Equal(got, c.want) {
			t.Errorf("%s: RetryInput = %v, want %v", c.name, got, c.want)
		}
		if reflect.TypeOf(got) != reflect.TypeOf(c.want) {
			t.Errorf("%s: RetryInput returned a %T, want a %T", c.name, got, c.want)
		}
	}

	stamped := map[string]any{"text": "same words", "surface_v1": map[string]any{"client": "desktop-1"}}
	typed := map[string]any{"text": "same words"}
	RetryInput(stamped)
	if surface, ok := stamped["surface_v1"].(map[string]any); !ok || surface["client"] != "desktop-1" {
		t.Errorf("RetryInput changed the stored payload: %v", stamped)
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
		t.Errorf("a stamped input and the same input without a stamp have fingerprints %s and %s, want one", first, second)
	}
}

// TestRetryInputKeepsOrder checks that an ordered object keeps its key order, with surface_v1 moved last the way upstream rebuilds it.
func TestRetryInputKeepsOrder(t *testing.T) {
	payload := jsonx.NewObject("surface_v1", jsonx.NewObject("client", "c", "note", "n"), "text", "x", "a", int64(1))
	got, ok := RetryInput(payload).(*jsonx.Object)
	if !ok {
		t.Fatalf("RetryInput returned a %T, want a *jsonx.Object", RetryInput(payload))
	}
	if keys := got.Keys(); !slices.Equal(keys, []string{"text", "a", "surface_v1"}) {
		t.Errorf("RetryInput keys = %v, want text, a, surface_v1", keys)
	}
	surface, ok := got.Value("surface_v1").(*jsonx.Object)
	if !ok || !slices.Equal(surface.Keys(), []string{"note"}) {
		t.Errorf("RetryInput surface_v1 = %v, want an ordered object with only the note key", got.Value("surface_v1"))
	}
	if keys := payload.Keys(); !slices.Equal(keys, []string{"surface_v1", "text", "a"}) {
		t.Errorf("RetryInput changed the payload keys to %v", keys)
	}
}

// TestRetryInputReadsMaps checks that a named map type and a pointer to a map are objects too.
func TestRetryInputReadsMaps(t *testing.T) {
	type fields map[string]any
	want := map[string]any{"text": "x"}
	for name, payload := range map[string]any{
		"named map":             fields{"text": "x", "surface_v1": fields{"client": "c"}},
		"pointer to a map":      &map[string]any{"text": "x", "surface_v1": map[string]any{"client": "c"}},
		"string map inside":     map[string]any{"text": "x", "surface_v1": map[string]string{"client": "c"}},
		"ordered object inside": map[string]any{"text": "x", "surface_v1": jsonx.NewObject("client", "c")},
	} {
		if got := RetryInput(payload); !jsonx.Equal(got, want) {
			t.Errorf("%s: RetryInput = %v, want %v", name, got, want)
		}
	}
}

// TestRetryInputLeavesUnstamped checks that a payload without a stamp comes back as the very same value.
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
		{"surface is a list", map[string]any{"surface_v1": []any{"client"}}},
		{"surface is null", map[string]any{"surface_v1": nil}},
		{"surface without a client", map[string]any{"surface_v1": map[string]any{"note": "n"}}},
		{"ordered surface without a client", ordered},
		{"nil ordered object", (*jsonx.Object)(nil)},
	}
	for _, c := range cases {
		if got := RetryInput(c.payload); !sameValue(got, c.payload) {
			t.Errorf("%s: RetryInput = %v, want the payload itself", c.name, got)
		}
	}
}

// sameValue reports whether a and b are one value: the same map, pointer or slice, or equal plain values.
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

// TestLocalSources checks the local surface labels and that each call returns a fresh list.
func TestLocalSources(t *testing.T) {
	want := []string{"tui", "cli", "oneshot", "local", "desktop", "acp"}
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
		t.Error("a change to one LocalSources result reached the next call")
	}
}
