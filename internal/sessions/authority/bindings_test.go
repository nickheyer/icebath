package authority

import (
	"maps"
	"slices"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// bindStampAt is the default routing timestamp for binding tests.
const bindStampAt = "2026-09-16T10:00:00+00:00"

// bindGood returns a baseline valid NewBinding.
func bindGood() NewBinding {
	return NewBinding{
		Profile: "default", Principal: "user-1", Request: "req-1", Session: "s-bind-1", Route: "route-bind-1",
		Entry: map[string]any{
			"session_key": "route-bind-1", "session_id": "s-bind-1", "created_at": bindStampAt, "updated_at": bindStampAt,
			"origin": map[string]any{"chat_id": "s-bind-1", "chat_type": "dm", "user_id": "user-1", "platform": "local"},
		},
		Policy:        map[string]any{"source": "cli", "model": "model-a", "cwd": "/workspace", "request_json": `{"kind":"launch","n":1}`},
		CreatedSource: "cli",
	}
}

// bindAPIGood returns a baseline valid NewAPIBinding.
func bindAPIGood() NewAPIBinding {
	route := "agent:main:api_server:dm:api-1"
	origin := map[string]any{"platform": "api_server", "chat_id": "api-1", "user_id": "api", "chat_type": "dm"}
	entry := map[string]any{"session_key": route, "session_id": "api-1", "created_at": "2026-09-25T10:00:00",
		"updated_at": "2026-09-25T10:00:00", "origin": origin}
	return NewAPIBinding{
		Session: "api-1", Route: route, Source: APISource, Origin: origin, Entry: entry,
		Receipt: map[string]any{"profile_id": "default", "session_id": "api-1", "route": route, "entry": entry},
		Started: time.Unix(1790330400, 0),
	}
}

// bindRefusedAt reports whether err is a refusal matching reason and field.
func bindRefusedAt(err error, reason, field string) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == reason && refusal.Field == field
}

// TestNewBindingRefuses verifies invalid_params errors and validation ordering in NewBinding.Validate.
func TestNewBindingRefuses(t *testing.T) {
	if err := bindGood().Validate(); err != nil {
		t.Fatalf("bindGood().Validate() = %v", err)
	}
	cases := []struct {
		name, field string
		change      func(*NewBinding)
	}{
		{"empty route", "route", func(b *NewBinding) { b.Route = "" }},
		{"empty principal", "principal_id", func(b *NewBinding) { b.Principal = "" }},
		{"empty request id", "request_id", func(b *NewBinding) { b.Request = "" }},
		{"empty profile", "profile_id", func(b *NewBinding) { b.Profile = "" }},
		{"empty session", "session_id", func(b *NewBinding) { b.Session = "" }},
		{"identity before policy", "route", func(b *NewBinding) { b.Route, b.Policy = "", nil }},
		{"missing policy source", "policy.source", func(b *NewBinding) {
			b.Policy = map[string]any{"model": "m", "cwd": "/w", "request_json": "{}"}
		}},
		{"empty policy source", "policy.source", func(b *NewBinding) { b.Policy["source"] = "" }},
		{"non-string policy source", "policy.source", func(b *NewBinding) { b.Policy["source"] = 7 }},
		{"missing request_json", "policy.request_json", func(b *NewBinding) {
			b.Policy = map[string]any{"source": "cli", "model": "m", "cwd": "/w"}
		}},
		{"non-string request_json", "policy.request_json", func(b *NewBinding) { b.Policy["request_json"] = map[string]any{} }},
		{"missing model", "policy.model", func(b *NewBinding) { b.Policy = map[string]any{"source": "cli", "request_json": "{}"} }},
		{"missing cwd", "policy.cwd", func(b *NewBinding) { delete(b.Policy, "cwd") }},
		{"non-string model", "policy.model", func(b *NewBinding) { b.Policy["model"] = 3 }},
		{"non-string cwd", "policy.cwd", func(b *NewBinding) { b.Policy["cwd"] = []any{"/w"} }},
		{"mismatched entry session_id", "entry.session_id", func(b *NewBinding) { b.Entry["session_id"] = "someone-else" }},
		{"missing entry session_id", "entry.session_id", func(b *NewBinding) { delete(b.Entry, "session_id") }},
		{"nil entry", "entry.session_id", func(b *NewBinding) { b.Entry = nil }},
		{"invalid created_at", "entry.created_at", func(b *NewBinding) { b.Entry["created_at"] = "not-a-timestamp" }},
		{"non-string created_at", "entry.created_at", func(b *NewBinding) { b.Entry["created_at"] = 1789533000 }},
		{"missing updated_at", "entry.updated_at", func(b *NewBinding) { delete(b.Entry, "updated_at") }},
		{"empty origin", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{} }},
		{"origin chat_id zero", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": 0} }},
		{"origin chat_id empty", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": ""} }},
		{"origin chat_id false", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": false} }},
		{"origin chat_id null", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": nil} }},
		{"origin not an object", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = "s-bind-1" }},
		{"empty lineage", "lineage", func(b *NewBinding) { b.Lineage = []string{} }},
	}
	for _, c := range cases {
		binding := bindGood()
		c.change(&binding)
		if err := binding.Validate(); !bindRefusedAt(err, fault.ReasonInvalidParams, c.field) {
			t.Errorf("%s: Validate = %v, want invalid_params for %s", c.name, err, c.field)
		}
	}
}

// TestNewBindingAccepts verifies accepted edge cases in NewBinding.Validate.
func TestNewBindingAccepts(t *testing.T) {
	cases := []struct {
		name   string
		change func(*NewBinding)
	}{
		{"empty creation source", func(b *NewBinding) { b.CreatedSource = "" }},
		{"naive created_at", func(b *NewBinding) { b.Entry["created_at"] = "2026-09-16T10:00:00" }},
		{"date-only updated_at", func(b *NewBinding) { b.Entry["updated_at"] = "2026-09-16" }},
		{"null model and cwd", func(b *NewBinding) { b.Policy["model"], b.Policy["cwd"] = nil, nil }},
		{"empty request_json", func(b *NewBinding) { b.Policy["request_json"] = "" }},
		{"numeric chat_id", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": 7} }},
		{"bool chat_id", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": true} }},
		{"list chat_id", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": []any{7}} }},
		{"jsonx.Object origin", func(b *NewBinding) { b.Entry["origin"] = jsonx.NewObject("chat_id", "s-bind-1") }},
		{"adoption fields", func(b *NewBinding) { b.Adopted, b.Lineage = b.Session, []string{b.Session} }},
	}
	for _, c := range cases {
		binding := bindGood()
		c.change(&binding)
		if err := binding.Validate(); err != nil {
			t.Errorf("%s: Validate = %v, want nil", c.name, err)
		}
	}
}

// TestNewAPIBindingValidate verifies validation rules for NewAPIBinding, including RoomSource title and declared_key matching.
func TestNewAPIBindingValidate(t *testing.T) {
	if err := bindAPIGood().Validate(); err != nil {
		t.Fatalf("bindAPIGood().Validate() = %v", err)
	}
	cases := []struct {
		name, field string
		change      func(*NewAPIBinding)
	}{
		{"empty session", "session_id", func(b *NewAPIBinding) { b.Session = "" }},
		{"empty route", "route", func(b *NewAPIBinding) { b.Route = "" }},
		{"empty source", "storage_source", func(b *NewAPIBinding) { b.Source = "" }},
		{"room missing title", "title", func(b *NewAPIBinding) { b.Source = RoomSource }},
		{"origin missing user_id", "origin.user_id", func(b *NewAPIBinding) { b.Origin = map[string]any{"chat_id": "api-1"} }},
		{"origin user_id non-string", "origin.user_id", func(b *NewAPIBinding) { b.Origin = map[string]any{"user_id": 7} }},
		{"mismatched entry session_id", "entry.session_id", func(b *NewAPIBinding) {
			b.Entry = map[string]any{"session_id": "other", "created_at": bindStampAt, "updated_at": bindStampAt}
		}},
		{"invalid entry created_at", "entry.created_at", func(b *NewAPIBinding) {
			b.Entry = map[string]any{"session_id": "api-1", "created_at": "nope", "updated_at": bindStampAt}
		}},
		{"missing entry updated_at", "entry.updated_at", func(b *NewAPIBinding) {
			b.Entry = map[string]any{"session_id": "api-1", "created_at": bindStampAt}
		}},
		{"mismatched receipt session_id", "receipt.session_id", func(b *NewAPIBinding) { b.Receipt = map[string]any{"session_id": "other"} }},
		{"mismatched receipt declared_key", "receipt.declared_key", func(b *NewAPIBinding) {
			b.Declared, b.Receipt = "conv-1", map[string]any{"session_id": b.Session, "declared_key": "conv-2"}
		}},
		{"unexpected receipt declared_key", "receipt.declared_key", func(b *NewAPIBinding) {
			b.Receipt = map[string]any{"session_id": b.Session, "declared_key": "conv-1"}
		}},
		{"non-string receipt declared_key", "receipt.declared_key", func(b *NewAPIBinding) {
			b.Declared, b.Receipt = "7", map[string]any{"session_id": b.Session, "declared_key": 7}
		}},
	}
	for _, c := range cases {
		binding := bindAPIGood()
		c.change(&binding)
		if err := binding.Validate(); !bindRefusedAt(err, fault.ReasonInvalidParams, c.field) {
			t.Errorf("%s: Validate = %v, want invalid_params for %s", c.name, err, c.field)
		}
	}
	room := bindAPIGood()
	room.Source, room.Title, room.Declared, room.Caller = RoomSource, "Group: r", "conv-1", "my-key"
	room.Origin = map[string]any{"user_id": ""}
	if err := room.Validate(); err != nil {
		t.Errorf("valid room binding failed Validate: %v", err)
	}
	for name, change := range map[string]func(*NewAPIBinding){
		"matching declared_key": func(b *NewAPIBinding) { b.Declared, b.Receipt["declared_key"] = "conv-1", "conv-1" },
		"null declared_key":     func(b *NewAPIBinding) { b.Declared, b.Receipt["declared_key"] = "conv-1", nil },
		"omitted declared_key":  func(b *NewAPIBinding) { b.Declared = "conv-1" },
		"empty declared_key":    func(b *NewAPIBinding) { b.Receipt["declared_key"] = "" },
	} {
		binding := bindAPIGood()
		binding.Receipt = maps.Clone(binding.Receipt)
		change(&binding)
		if err := binding.Validate(); err != nil {
			t.Errorf("%s failed Validate: %v", name, err)
		}
	}
}

// TestReadAPIBinding verifies ReadAPIBinding defaults, room metadata decoding, and storage_unavailable errors.
func TestReadAPIBinding(t *testing.T) {
	plain, err := ReadAPIBinding(`{"profile_id":"default","session_id":"api-1","route":"r","entry":{"session_id":"api-1",` +
		`"origin":{"user_id":"api"},"tags":["a"]}}`)
	if err != nil {
		t.Fatalf("ReadAPIBinding = %v", err)
	}
	if plain.Profile != "default" || plain.Session != "api-1" || plain.Route != "r" || plain.Declared != "" || plain.Source != APISource ||
		plain.Room != nil || plain.RoomGeneration != 0 {
		t.Errorf("ReadAPIBinding = %+v, want defaults", plain)
	}
	origin, ok := plain.Entry["origin"].(map[string]any)
	if tags, listed := plain.Entry["tags"].([]any); !ok || origin["user_id"] != "api" || !listed || len(tags) != 1 {
		t.Errorf("entry did not decode to plain maps/slices: %#v", plain.Entry)
	}
	room, err := ReadAPIBinding(`{"profile_id":"default","session_id":"room_x","route":"r","entry":{},"declared_key":"conv-1",` +
		`"storage_source":"bot_room","room_identity":["home","room","member","default"],"room_generation":2}`)
	if err != nil {
		t.Fatalf("ReadAPIBinding(room) = %v", err)
	}
	if room.Declared != "conv-1" || room.Source != RoomSource || room.Room == nil ||
		*room.Room != [4]string{"home", "room", "member", "default"} || room.RoomGeneration != 2 {
		t.Errorf("ReadAPIBinding(room) = %+v", room)
	}
	with := func(extra string) string {
		return `{"profile_id":"p","session_id":"s","route":"r","entry":{}` + extra + `}`
	}
	nulls, err := ReadAPIBinding(with(`,"declared_key":null,"room_identity":null`))
	if err != nil || nulls.Declared != "" || nulls.Source != APISource || nulls.Room != nil {
		t.Errorf("null optional keys = %+v, %v; want defaults", nulls, err)
	}
	// Only an omitted storage_source defaults to APISource; explicit null preserves empty source.
	unsourced, err := ReadAPIBinding(with(`,"storage_source":null`))
	if err != nil || unsourced.Source != "" {
		t.Errorf("null storage_source = %q, %v; want empty string", unsourced.Source, err)
	}
	for text, want := range map[string]int{`"3"`: 3, `" 4 "`: 4, `2.9`: 2, `true`: 1, `-1`: -1} {
		got, err := ReadAPIBinding(with(`,"room_generation":` + text))
		if err != nil || got.RoomGeneration != want {
			t.Errorf("room_generation %s = %d, %v; want %d", text, got.RoomGeneration, err, want)
		}
	}
	if empty, err := ReadAPIBinding(with(`,"storage_source":""`)); err != nil || empty.Source != "" {
		t.Errorf("empty storage_source = %q, %v; want empty string", empty.Source, err)
	}
	refused := []struct{ text, field string }{
		{`not json`, "receipt_json"},
		{`[1]`, "receipt_json"},
		{`{"session_id":"s","route":"r","entry":{}}`, "profile_id"},
		{`{"profile_id":"p","session_id":"s","route":7,"entry":{}}`, "route"},
		{`{"profile_id":"p","session_id":"s","route":"r","entry":"x"}`, "entry"},
		{`{"profile_id":"p","session_id":"s","route":"r"}`, "entry"},
		{with(`,"declared_key":5`), "declared_key"},
		{with(`,"storage_source":false`), "storage_source"},
		{with(`,"room_identity":["a"]`), "room_identity"},
		{with(`,"room_identity":"abcd"`), "room_identity"},
		{with(`,"room_identity":[1,2,3,4]`), "room_identity"},
		{with(`,"room_generation":"x"`), "room_generation"},
		{with(`,"room_generation":null`), "room_generation"},
		{with(`,"room_generation":[1]`), "room_generation"},
		{with(`,"room_generation":1180591620717411303424`), "room_generation"},
	}
	for _, c := range refused {
		if _, err := ReadAPIBinding(c.text); !bindRefusedAt(err, fault.ReasonStorageUnavailable, c.field) {
			t.Errorf("ReadAPIBinding(%s) = %v, want storage_unavailable for %s", c.text, err, c.field)
		}
	}
}

// TestBindingTarget verifies Binding.Target formatting across string, numeric, and missing session IDs.
func TestBindingTarget(t *testing.T) {
	cases := []struct {
		entry map[string]any
		want  string
	}{
		{map[string]any{"session_id": "seg-2"}, "seg-2"},
		{map[string]any{"session_id": 7}, "7"},
		{map[string]any{"session_id": nil}, ""},
		{map[string]any{}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := (Binding{Entry: c.entry}).Target(); got != c.want {
			t.Errorf("Target(%v) = %q, want %q", c.entry, got, c.want)
		}
	}
}

// TestBindingReceipt verifies Binding.Receipt deep copying, lineage/adoption omission, and ReadBinding round-tripping.
func TestBindingReceipt(t *testing.T) {
	binding := Binding{
		Profile: "default", Principal: "user-1", Request: "req-1", Session: "s-1", Route: "r-1",
		Entry:   map[string]any{"session_id": "s-1", "origin": jsonx.NewObject("chat_id", "s-1")},
		Policy:  map[string]any{"source": "cli", "tags": []string{"a"}},
		Lineage: []string{"s-1"},
	}
	receipt := binding.Receipt()
	keys := []string{"entry", "policy", "principal_id", "profile_id", "request_id", "route", "session_id"}
	if got := slices.Sorted(maps.Keys(receipt)); !slices.Equal(got, keys) {
		t.Errorf("Receipt keys = %v, want %v", got, keys)
	}
	if receipt["principal_id"] != "user-1" || receipt["session_id"] != "s-1" {
		t.Errorf("Receipt identity = %v", receipt)
	}
	entry := receipt["entry"].(map[string]any)
	if origin, ok := entry["origin"].(map[string]any); !ok || origin["chat_id"] != "s-1" {
		t.Errorf("receipt entry.origin = %#v, want plain map", entry["origin"])
	}
	if tags, ok := receipt["policy"].(map[string]any)["tags"].([]any); !ok || len(tags) != 1 || tags[0] != "a" {
		t.Errorf("receipt policy.tags = %#v, want plain slice", receipt["policy"])
	}
	entry["session_id"] = "changed"
	if binding.Entry["session_id"] != "s-1" {
		t.Error("mutating Receipt mutated source Binding")
	}
	back, err := ReadBinding(binding.Receipt())
	if err != nil {
		t.Fatalf("ReadBinding = %v", err)
	}
	if back.Profile != binding.Profile || back.Principal != binding.Principal || back.Request != binding.Request ||
		back.Session != binding.Session || back.Route != binding.Route || back.Adopted != "" ||
		!slices.Equal(back.Lineage, []string{"s-1"}) || !jsonx.Equal(back.Entry, binding.Entry) ||
		!jsonx.Equal(back.Policy, binding.Policy) {
		t.Errorf("ReadBinding(Receipt()) = %+v, want %+v", back, binding)
	}
	moved := binding
	moved.Entry, moved.Lineage, moved.Adopted = map[string]any{"session_id": "seg-2"}, []string{"s-1", "seg-2"}, "s-1"
	receipt = moved.Receipt()
	if !jsonx.Equal(receipt["lineage"], []any{"s-1", "seg-2"}) || receipt["adopted_session_id"] != "s-1" {
		t.Errorf("moved/adopted receipt = %v", receipt)
	}
	stored, err := StoredObject(receipt)
	if err != nil {
		t.Fatalf("StoredObject = %v", err)
	}
	value, err := jsonx.DecodeLoose([]byte(stored))
	if err != nil {
		t.Fatalf("DecodeLoose = %v", err)
	}
	back, err = ReadBinding(value)
	if err != nil || back.Target() != "seg-2" || back.Adopted != "s-1" || !slices.Equal(back.Lineage, moved.Lineage) {
		t.Errorf("ReadBinding(stored) = %+v, %v", back, err)
	}
	unlined := binding
	unlined.Lineage = nil
	if back, err := ReadBinding(unlined.Receipt()); err != nil || back.Lineage == nil || len(back.Lineage) != 0 {
		t.Errorf("empty lineage round-trip = %v, %v; want non-nil empty slice", back.Lineage, err)
	}
}

// TestReadBindingRefuses verifies storage_unavailable errors for malformed receipts in ReadBinding.
func TestReadBindingRefuses(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"profile_id": "p", "principal_id": "u", "request_id": "r", "session_id": "s", "route": "x",
			"entry": map[string]any{"session_id": "s"}, "policy": map[string]any{}}
	}
	if _, err := ReadBinding(good()); err != nil {
		t.Fatalf("ReadBinding(good) = %v", err)
	}
	if binding, err := ReadBinding(func() map[string]any { r := good(); r["adopted_session_id"] = nil; return r }()); err != nil ||
		binding.Adopted != "" {
		t.Errorf("null adopted_session_id = %q, %v", binding.Adopted, err)
	}
	cases := []struct {
		field  string
		change func(map[string]any)
	}{
		{"principal_id", func(r map[string]any) { delete(r, "principal_id") }},
		{"session_id", func(r map[string]any) { r["session_id"] = 7 }},
		{"entry", func(r map[string]any) { r["entry"] = "s" }},
		{"policy", func(r map[string]any) { delete(r, "policy") }},
		{"lineage", func(r map[string]any) { r["lineage"] = nil }},
		{"lineage", func(r map[string]any) { r["lineage"] = []any{"s", 1} }},
		{"lineage", func(r map[string]any) { r["lineage"] = "s" }},
		{"adopted_session_id", func(r map[string]any) { r["adopted_session_id"] = 5 }},
	}
	for _, c := range cases {
		receipt := good()
		c.change(receipt)
		if _, err := ReadBinding(receipt); !bindRefusedAt(err, fault.ReasonStorageUnavailable, c.field) {
			t.Errorf("ReadBinding(%v) = %v, want storage_unavailable for %s", receipt, err, c.field)
		}
	}
	if _, err := ReadBinding([]any{"s"}); !bindRefusedAt(err, fault.ReasonStorageUnavailable, "receipt") {
		t.Errorf("ReadBinding(list) = %v, want storage_unavailable", err)
	}
}

// TestParseISOForms verifies ISO 8601 date, week-date, time, fractional-second, and hour-24 parsing.
func TestParseISOForms(t *testing.T) {
	day := func(y int, m time.Month, d, h, mi, s, micro int) time.Time {
		return time.Date(y, m, d, h, mi, s, micro*1000, time.UTC)
	}
	cases := []struct {
		text string
		want time.Time
	}{
		{"2026-09-16", day(2026, 9, 16, 0, 0, 0, 0)},
		{"20260916", day(2026, 9, 16, 0, 0, 0, 0)},
		{"2026-09-16T", day(2026, 9, 16, 0, 0, 0, 0)},
		{"2026-W38", day(2026, 9, 14, 0, 0, 0, 0)},
		{"2026W38", day(2026, 9, 14, 0, 0, 0, 0)},
		{"2026-W38-3", day(2026, 9, 16, 0, 0, 0, 0)},
		{"2026W383", day(2026, 9, 16, 0, 0, 0, 0)},
		{"2026-W01-1", day(2025, 12, 29, 0, 0, 0, 0)},
		{"2026-W53-7", day(2027, 1, 3, 0, 0, 0, 0)},
		{"2020-W53-1", day(2020, 12, 28, 0, 0, 0, 0)},
		{"2026-W38-3T10:30", day(2026, 9, 16, 10, 30, 0, 0)},
		{"2026W383T10", day(2026, 9, 16, 10, 0, 0, 0)},
		{"2026-09-16T10", day(2026, 9, 16, 10, 0, 0, 0)},
		{"2026-09-16T1030", day(2026, 9, 16, 10, 30, 0, 0)},
		{"2026-09-16T10:30", day(2026, 9, 16, 10, 30, 0, 0)},
		{"2026-09-16T103045", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16T10:30:45", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16T10:30:45.5", day(2026, 9, 16, 10, 30, 45, 500000)},
		{"2026-09-16T10:30:45,123", day(2026, 9, 16, 10, 30, 45, 123000)},
		{"2026-09-16T10:30:45.1234567", day(2026, 9, 16, 10, 30, 45, 123456)},
		{"2026-09-16T103045.000001", day(2026, 9, 16, 10, 30, 45, 1)},
		{"2026-09-16 10:30:45", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16é10:30:45", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16\U0001F40D10:30:45", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16\xed\xa0\x8010:30:45", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16\xff10:30:45", day(2026, 9, 16, 10, 30, 45, 0)},
		{"2026-09-16T24:00", day(2026, 9, 17, 0, 0, 0, 0)},
		{"2026-02-28T24:00:00", day(2026, 3, 1, 0, 0, 0, 0)},
		{"2026-12-31T24:00:00.000", day(2027, 1, 1, 0, 0, 0, 0)},
		{"0001-01-01", day(1, 1, 1, 0, 0, 0, 0)},
		{"9999-12-31T23:59:59.999999", day(9999, 12, 31, 23, 59, 59, 999999)},
	}
	for _, c := range cases {
		got, ok := isoParse(isoRunes(c.text), time.UTC)
		if !ok || !got.Equal(c.want) || got.Location() != time.UTC {
			t.Errorf("isoParse(%q) = %v, %v, want %v", c.text, got, ok, c.want)
		}
	}
}

// TestParseISOOffsets verifies Z and numeric UTC offset parsing and resulting Location zones.
func TestParseISOOffsets(t *testing.T) {
	ten := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		text   string
		want   time.Time
		offset int
	}{
		{"2026-09-16T10:00:00Z", ten, 0},
		{"2026-09-16T10:00:00+00:00", ten, 0},
		{"2026-09-16T10:00:00-00:00", ten, 0},
		{"2026-09-16T15:30:00+05:30", ten, 19800},
		{"2026-09-16T05:00:00-0500", ten, -18000},
		{"2026-09-16T12+02", ten, 7200},
		{"2026-09-16T10:00:15+00:00:15", ten, 15},
		{"2026-09-16T10:00:15+000015", ten, 15},
		{"2026-09-16T10:00:00.5+00:00:00.5", ten, 0},
		{"2026-09-16T10:00:00.5+000000,5", ten, 0},
		{"2026-09-17T09:59:59.999999+23:59:59.999999", ten, 0},
		{"2026-09-16T24:00+01:00", time.Date(2026, 9, 16, 23, 0, 0, 0, time.UTC), 3600},
	}
	for _, c := range cases {
		got, err := ParseISO(c.text)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("ParseISO(%q) = %v, %v, want %v", c.text, got, err, c.want)
			continue
		}
		if _, offset := got.Zone(); offset != c.offset {
			t.Errorf("ParseISO(%q) offset = %d, want %d", c.text, offset, c.offset)
		}
	}
}

// TestParseISORefuses verifies invalid_params errors on malformed ISO 8601 strings.
func TestParseISORefuses(t *testing.T) {
	for _, text := range []string{
		"", "nope", "2026", "2026-09", "2026-9-16", "2026-0916", "202609-16", "not-a-timestamp", "2026-13-01", "2026-02-30",
		"2026-00-10", "2026-09-00", "0000-01-01", "2026-W54", "2025-W53", "2026-W00", "2026-W38-8", "2026-W38-0", "2026-W38-",
		"2026-09-16T1", "2026-09-16T10:", "2026-09-16T10:00:", "2026-09-16T10:00:00.", "2026-09-16T10.5", "2026-09-16T1030.5",
		"2026-09-16T10:0030", "2026-09-16T25:00", "2026-09-16T10:60", "2026-09-16T10:00:60", "2026-09-16T24:30",
		"2026-09-16T24:00:00.1", "2026-09-16T10:00:00+24:00", "2026-09-16T10:00:00-24", "2026-09-16T10:00:00+05:3",
		"2026-09-16T10:00:00+5", "2026-09-16T10:00:00+053", "2026-09-16T10:00:00ZZ", "2026-09-16T10:00:00Z+05",
		"2026-09-16T10:00:00+", "2026-09-16T10:30-0", "2026-09-16T10:00:00+05:30x", "２０２６-09-16", "2026-09-16T１0:00",
		"2026-09-16\xff\xff10:00", "2026-09-16T10:00:00.12a",
		"2026-09-00T24:00", "0000-12-31T24:00", "9999-12-31T24:00", "2026-09-15T12:00+00:99", "2026-09-15T12:00+01:00:99",
	} {
		if got, err := ParseISO(text); !bindRefusedAt(err, fault.ReasonInvalidParams, "") {
			t.Errorf("ParseISO(%q) = %v, %v; want invalid_params", text, got, err)
		}
	}
}

// TestParseISOLocal verifies naive timestamp resolution in local timezones across DST folds and gaps.
func TestParseISOLocal(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("LoadLocation = %v", err)
	}
	if got, ok := isoParse(isoRunes("2026-09-16T10:00:00"), kolkata); !ok || got.Unix() != 1789533000 || got.Location() != kolkata {
		t.Errorf("Asia/Kolkata naive time = %v, %v; want 1789533000", got, ok)
	}
	york, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation = %v", err)
	}
	cases := []struct {
		text string
		want time.Time
	}{
		{"2026-11-01T01:30:00", time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)},
		{"2026-11-01T00:59:59", time.Date(2026, 11, 1, 4, 59, 59, 0, time.UTC)},
		{"2026-11-01T02:00:00", time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)},
		{"2026-03-08T02:30:00", time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC)},
		{"2026-03-08T03:00:00", time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC)},
		{"2026-03-08T01:59:59", time.Date(2026, 3, 8, 6, 59, 59, 0, time.UTC)},
		{"2026-07-01T12:00:00", time.Date(2026, 7, 1, 16, 0, 0, 0, time.UTC)},
		{"2026-12-01T12:00:00.25", time.Date(2026, 12, 1, 17, 0, 0, 250000000, time.UTC)},
	}
	for _, c := range cases {
		if got, ok := isoParse(isoRunes(c.text), york); !ok || !got.Equal(c.want) || got.Location() != york {
			t.Errorf("isoParse(%q) in America/New_York = %v, %v; want %v", c.text, got, ok, c.want)
		}
	}
	if got, err := ParseISO("2026-09-16T10:00:00"); err != nil || got.Location() != time.Local {
		t.Errorf("ParseISO naive time = %v, %v; want time.Local", got, err)
	}
}
