package authority

import (
	"maps"
	"slices"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// bindStampAt is the routing entry stamp of the bindings that the binding tests build
const bindStampAt = "2026-09-16T10:00:00+00:00"

// bindGood returns a local binding that Validate accepts, the binding the upstream contract suite starts every case from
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

// bindAPIGood returns an API binding that Validate accepts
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

// bindRefusedAt reports whether err is a refusal with reason for field
func bindRefusedAt(err error, reason, field string) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == reason && refusal.Field == field
}

// TestNewBindingRefuses checks that every identity text and every key the store reads is checked before a store is touched, each
// refusal invalid_params for its field and the identity texts first.
func TestNewBindingRefuses(t *testing.T) {
	if err := bindGood().Validate(); err != nil {
		t.Fatalf("the good binding failed Validate: %v", err)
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
		{"no policy source", "policy.source", func(b *NewBinding) {
			b.Policy = map[string]any{"model": "m", "cwd": "/w", "request_json": "{}"}
		}},
		{"empty policy source", "policy.source", func(b *NewBinding) { b.Policy["source"] = "" }},
		{"policy source not text", "policy.source", func(b *NewBinding) { b.Policy["source"] = 7 }},
		{"no request_json", "policy.request_json", func(b *NewBinding) {
			b.Policy = map[string]any{"source": "cli", "model": "m", "cwd": "/w"}
		}},
		{"request_json not text", "policy.request_json", func(b *NewBinding) { b.Policy["request_json"] = map[string]any{} }},
		{"no model", "policy.model", func(b *NewBinding) { b.Policy = map[string]any{"source": "cli", "request_json": "{}"} }},
		{"no cwd", "policy.cwd", func(b *NewBinding) { delete(b.Policy, "cwd") }},
		{"model not text", "policy.model", func(b *NewBinding) { b.Policy["model"] = 3 }},
		{"cwd not text", "policy.cwd", func(b *NewBinding) { b.Policy["cwd"] = []any{"/w"} }},
		{"entry of another session", "entry.session_id", func(b *NewBinding) { b.Entry["session_id"] = "someone-else" }},
		{"entry without a session", "entry.session_id", func(b *NewBinding) { delete(b.Entry, "session_id") }},
		{"no entry", "entry.session_id", func(b *NewBinding) { b.Entry = nil }},
		{"created_at not a time", "entry.created_at", func(b *NewBinding) { b.Entry["created_at"] = "not-a-timestamp" }},
		{"created_at not text", "entry.created_at", func(b *NewBinding) { b.Entry["created_at"] = 1789533000 }},
		{"updated_at missing", "entry.updated_at", func(b *NewBinding) { delete(b.Entry, "updated_at") }},
		{"empty origin", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{} }},
		{"origin chat id zero", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": 0} }},
		{"origin chat id empty", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": ""} }},
		{"origin chat id false", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": false} }},
		{"origin chat id null", "entry.origin", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": nil} }},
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

// TestNewBindingAccepts checks the bindings the contract accepts: no creation surface, a naive stamp, null model and cwd, any chat id
// Python reads as true, an origin read from JSON and the adoption arm.
func TestNewBindingAccepts(t *testing.T) {
	cases := []struct {
		name   string
		change func(*NewBinding)
	}{
		{"no creation surface", func(b *NewBinding) { b.CreatedSource = "" }},
		{"naive created_at", func(b *NewBinding) { b.Entry["created_at"] = "2026-09-16T10:00:00" }},
		{"date only updated_at", func(b *NewBinding) { b.Entry["updated_at"] = "2026-09-16" }},
		{"null model and cwd", func(b *NewBinding) { b.Policy["model"], b.Policy["cwd"] = nil, nil }},
		{"empty request_json", func(b *NewBinding) { b.Policy["request_json"] = "" }},
		{"number chat id", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": 7} }},
		{"true chat id", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": true} }},
		{"list chat id", func(b *NewBinding) { b.Entry["origin"] = map[string]any{"chat_id": []any{7}} }},
		{"origin read from JSON", func(b *NewBinding) { b.Entry["origin"] = jsonx.NewObject("chat_id", "s-bind-1") }},
		{"adoption arm", func(b *NewBinding) { b.Adopted, b.Lineage = b.Session, []string{b.Session} }},
	}
	for _, c := range cases {
		binding := bindGood()
		c.change(&binding)
		if err := binding.Validate(); err != nil {
			t.Errorf("%s: Validate = %v, want nil", c.name, err)
		}
	}
}

// TestNewAPIBindingValidate checks the checks an API binding passes before a store is touched, and that a room binding carries its
// title.
func TestNewAPIBindingValidate(t *testing.T) {
	if err := bindAPIGood().Validate(); err != nil {
		t.Fatalf("the good API binding failed Validate: %v", err)
	}
	cases := []struct {
		name, field string
		change      func(*NewAPIBinding)
	}{
		{"empty session", "session_id", func(b *NewAPIBinding) { b.Session = "" }},
		{"empty route", "route", func(b *NewAPIBinding) { b.Route = "" }},
		{"empty source", "storage_source", func(b *NewAPIBinding) { b.Source = "" }},
		{"room without a title", "title", func(b *NewAPIBinding) { b.Source = RoomSource }},
		{"origin without a user", "origin.user_id", func(b *NewAPIBinding) { b.Origin = map[string]any{"chat_id": "api-1"} }},
		{"origin user not text", "origin.user_id", func(b *NewAPIBinding) { b.Origin = map[string]any{"user_id": 7} }},
		{"entry of another session", "entry.session_id", func(b *NewAPIBinding) {
			b.Entry = map[string]any{"session_id": "other", "created_at": bindStampAt, "updated_at": bindStampAt}
		}},
		{"created_at not a time", "entry.created_at", func(b *NewAPIBinding) {
			b.Entry = map[string]any{"session_id": "api-1", "created_at": "nope", "updated_at": bindStampAt}
		}},
		{"no updated_at", "entry.updated_at", func(b *NewAPIBinding) {
			b.Entry = map[string]any{"session_id": "api-1", "created_at": bindStampAt}
		}},
		{"receipt of another session", "receipt.session_id", func(b *NewAPIBinding) { b.Receipt = map[string]any{"session_id": "other"} }},
		{"receipt under another declared key", "receipt.declared_key", func(b *NewAPIBinding) {
			b.Declared, b.Receipt = "conv-1", map[string]any{"session_id": b.Session, "declared_key": "conv-2"}
		}},
		{"receipt under a key nobody declared", "receipt.declared_key", func(b *NewAPIBinding) {
			b.Receipt = map[string]any{"session_id": b.Session, "declared_key": "conv-1"}
		}},
		{"receipt declared key not text", "receipt.declared_key", func(b *NewAPIBinding) {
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
		t.Errorf("a room binding with its title failed Validate: %v", err)
	}
	// A receipt names the declared key, leaves it out, or holds null or the empty key of a binding that declares none
	for name, change := range map[string]func(*NewAPIBinding){
		"the declared key":       func(b *NewAPIBinding) { b.Declared, b.Receipt["declared_key"] = "conv-1", "conv-1" },
		"a null declared key":    func(b *NewAPIBinding) { b.Declared, b.Receipt["declared_key"] = "conv-1", nil },
		"no declared key":        func(b *NewAPIBinding) { b.Declared = "conv-1" },
		"an empty key, none set": func(b *NewAPIBinding) { b.Receipt["declared_key"] = "" },
	} {
		binding := bindAPIGood()
		binding.Receipt = maps.Clone(binding.Receipt)
		change(&binding)
		if err := binding.Validate(); err != nil {
			t.Errorf("a receipt with %s failed Validate: %v", name, err)
		}
	}
}

// TestReadAPIBinding checks the stored API receipt reader: the defaults of an absent or null optional key, a room member's identity and
// generation, Python's int for the generation, and storage_unavailable for every receipt the reader cannot hold.
func TestReadAPIBinding(t *testing.T) {
	plain, err := ReadAPIBinding(`{"profile_id":"default","session_id":"api-1","route":"r","entry":{"session_id":"api-1",` +
		`"origin":{"user_id":"api"},"tags":["a"]}}`)
	if err != nil {
		t.Fatalf("ReadAPIBinding = %v", err)
	}
	if plain.Profile != "default" || plain.Session != "api-1" || plain.Route != "r" || plain.Declared != "" || plain.Source != APISource ||
		plain.Room != nil || plain.RoomGeneration != 0 {
		t.Errorf("ReadAPIBinding = %+v, want the defaults", plain)
	}
	origin, ok := plain.Entry["origin"].(map[string]any)
	if tags, listed := plain.Entry["tags"].([]any); !ok || origin["user_id"] != "api" || !listed || len(tags) != 1 {
		t.Errorf("the entry does not read as plain maps and lists: %#v", plain.Entry)
	}
	room, err := ReadAPIBinding(`{"profile_id":"default","session_id":"room_x","route":"r","entry":{},"declared_key":"conv-1",` +
		`"storage_source":"bot_room","room_identity":["home","room","member","default"],"room_generation":2}`)
	if err != nil {
		t.Fatalf("ReadAPIBinding of a room = %v", err)
	}
	if room.Declared != "conv-1" || room.Source != RoomSource || room.Room == nil ||
		*room.Room != [4]string{"home", "room", "member", "default"} || room.RoomGeneration != 2 {
		t.Errorf("ReadAPIBinding of a room = %+v", room)
	}
	with := func(extra string) string {
		return `{"profile_id":"p","session_id":"s","route":"r","entry":{}` + extra + `}`
	}
	nulls, err := ReadAPIBinding(with(`,"declared_key":null,"room_identity":null`))
	if err != nil || nulls.Declared != "" || nulls.Source != APISource || nulls.Room != nil {
		t.Errorf("null optional keys read as %+v, %v, want the defaults", nulls, err)
	}
	// Python's dict.get gives the default only for an absent key, so a stored null is no source and never reads as an API server's
	unsourced, err := ReadAPIBinding(with(`,"storage_source":null`))
	if err != nil || unsourced.Source != "" {
		t.Errorf("a stored null storage source reads as %q, %v, want no source", unsourced.Source, err)
	}
	for text, want := range map[string]int{`"3"`: 3, `" 4 "`: 4, `2.9`: 2, `true`: 1, `-1`: -1} {
		got, err := ReadAPIBinding(with(`,"room_generation":` + text))
		if err != nil || got.RoomGeneration != want {
			t.Errorf("room_generation %s reads as %d, %v, want %d", text, got.RoomGeneration, err, want)
		}
	}
	if empty, err := ReadAPIBinding(with(`,"storage_source":""`)); err != nil || empty.Source != "" {
		t.Errorf("a stored empty storage source reads as %q, %v, want it kept", empty.Source, err)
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

// TestBindingTarget checks that the current transcript is the entry's session id as Python's str writes it, and none without one.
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
			t.Errorf("Target of %v = %q, want %q", c.entry, got, c.want)
		}
	}
}

// TestBindingReceipt checks the JSON form of a receipt: the identity, the entry and the policy as plain copies, the lineage only when it
// is not the session alone and the adopted id only when set, and that ReadBinding reads it back, also through its stored text.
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
		t.Errorf("the receipt entry origin is %#v, want a plain map", entry["origin"])
	}
	if tags, ok := receipt["policy"].(map[string]any)["tags"].([]any); !ok || len(tags) != 1 || tags[0] != "a" {
		t.Errorf("the receipt policy tags are %#v, want a plain list", receipt["policy"])
	}
	entry["session_id"] = "changed"
	if binding.Entry["session_id"] != "s-1" {
		t.Error("a change to the receipt changed the binding")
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
		t.Errorf("a moved and adopted receipt is %v", receipt)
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
		t.Errorf("ReadBinding of the stored text = %+v, %v", back, err)
	}
	unlined := binding
	unlined.Lineage = nil
	if back, err := ReadBinding(unlined.Receipt()); err != nil || back.Lineage == nil || len(back.Lineage) != 0 {
		t.Errorf("a receipt without segments reads back as %v, %v, want an empty lineage", back.Lineage, err)
	}
}

// TestReadBindingRefuses checks that a receipt that does not read is storage_unavailable for the key that fails.
func TestReadBindingRefuses(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"profile_id": "p", "principal_id": "u", "request_id": "r", "session_id": "s", "route": "x",
			"entry": map[string]any{"session_id": "s"}, "policy": map[string]any{}}
	}
	if _, err := ReadBinding(good()); err != nil {
		t.Fatalf("ReadBinding of the good receipt = %v", err)
	}
	if binding, err := ReadBinding(func() map[string]any { r := good(); r["adopted_session_id"] = nil; return r }()); err != nil ||
		binding.Adopted != "" {
		t.Errorf("a null adopted id reads as %q, %v", binding.Adopted, err)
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
		t.Errorf("ReadBinding of a list = %v, want storage_unavailable", err)
	}
}

// TestParseISOForms checks every form datetime.fromisoformat reads, with naive times read on a UTC clock: the three date forms and the
// week dates, every time form with a dot or a comma fraction cut to six digits, any separator character, and hour 24.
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

// TestParseISOOffsets checks a Z and every offset form: the instant, the zone of a whole-second offset, UTC for a zero or a fractional
// one, and offsets up to just below 24 hours.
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
			t.Errorf("ParseISO(%q) has offset %d, want %d", c.text, offset, c.offset)
		}
	}
}

// TestParseISORefuses checks texts datetime.fromisoformat refuses: short and mixed dates, dates and times out of range, malformed
// fractions and separators, hour 24 with anything after it, malformed offsets and offsets of 24 hours, and digits past ASCII.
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
	} {
		if got, err := ParseISO(text); !bindRefusedAt(err, fault.ReasonInvalidParams, "") {
			t.Errorf("ParseISO(%q) = %v, %v, want an invalid_params refusal", text, got, err)
		}
	}
}

// TestParseISOLocal checks that a time without an offset is read on the local clock the way Python's datetime.timestamp reads it: the
// instant upstream pins for Asia/Kolkata, the earlier of the two readings when the clock goes back, the offset before the change for a
// time the clock skips, and that ParseISO reads on time.Local.
func TestParseISOLocal(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("LoadLocation = %v", err)
	}
	if got, ok := isoParse(isoRunes("2026-09-16T10:00:00"), kolkata); !ok || got.Unix() != 1789533000 || got.Location() != kolkata {
		t.Errorf("a naive time in Asia/Kolkata = %v, %v, want 1789533000", got, ok)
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
			t.Errorf("isoParse(%q) in America/New_York = %v, %v, want %v", c.text, got, ok, c.want)
		}
	}
	if got, err := ParseISO("2026-09-16T10:00:00"); err != nil || got.Location() != time.Local {
		t.Errorf("ParseISO of a naive time = %v, %v, want a time on the local clock", got, err)
	}
}
