package sessions

import (
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// payloadBase is 2026-01-01 12:00:00 UTC in Unix seconds.
const payloadBase = 1767268800.0

// payloadMiB is one mebibyte in bytes.
const payloadMiB = 1 << 20

// payloadWindow is the expected error suffix for out-of-range timestamps.
const payloadWindow = " must be a Unix time in seconds from 0 to 4,200,000,000."

// payloadMessage builds a test message object with a relative timestamp offset.
func payloadMessage(role string, content any, offset float64, pairs ...any) *jsonx.Object {
	return jsonx.NewObject(append([]any{"role", role, "content", content, "timestamp", payloadBase + offset}, pairs...)...)
}

// payloadSession builds a test session object, applying extra key-value pairs in order.
func payloadSession(id any, messages []any, pairs ...any) *jsonx.Object {
	return jsonx.NewObject(append([]any{"id", id, "source", "cli", "started_at", payloadBase, "messages", messages}, pairs...)...)
}

// payloadRepeat returns a slice of n references to message.
func payloadRepeat(message *jsonx.Object, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = message
	}
	return out
}

// payloadFailed validates entries and maps session IDs to their error strings.
func payloadFailed(entries ...any) map[string]string {
	_, problems := ValidateImport(entries)
	out := map[string]string{}
	for _, problem := range problems {
		out[problem.SessionID] = problem.Error
	}
	return out
}

// payloadProblems asserts exact equality between got and want ImportProblem slices.
func payloadProblems(t *testing.T, got, want []ImportProblem) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("problems = %#v, want %#v", got, want)
	}
}

// payloadTexts asserts exact equality between got and want error maps.
func payloadTexts(t *testing.T, got, want map[string]string) {
	t.Helper()
	for id, text := range want {
		if got[id] != text {
			t.Errorf("problem for %q = %q, want %q", id, got[id], text)
		}
	}
	for id, text := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("unexpected problem for %q: %q", id, text)
		}
	}
}

// TestImportNormalizes verifies normalized field shapes, timings exclusion from size checks, and input immutability.
func TestImportNormalizes(t *testing.T) {
	first := payloadMessage("user", "hi", 0, "token_count", "3", "reasoning_details", `[{"k": 1}]`)
	second := payloadMessage("assistant", []any{jsonx.NewObject("type", "text", "text", "x")}, 1)
	timings := jsonx.NewObject("pad", strings.Repeat("x", 6*payloadMiB))
	raw := payloadSession(" a ", []any{first, second}, "timings", timings, "model_config", jsonx.NewObject("_branched_from", "p"))
	items, problems := ValidateImport([]any{raw})
	payloadProblems(t, problems, nil)
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	item := items[0]
	if item.Index != 0 {
		t.Errorf("index = %d, want 0", item.Index)
	}
	session := item.Session
	if id := session.Value("id"); id != "a" {
		t.Errorf("id = %#v, want %q", id, "a")
	}
	if config := session.Value("model_config"); config != `{"_branched_from": "p"}` {
		t.Errorf("model_config = %#v, want serialized JSON", config)
	}
	for _, field := range []string{"title", "parent_session_id", "project_id"} {
		if value, ok := session.Get(field); !ok || value != nil {
			t.Errorf("%s = %#v (present=%v), want present nil", field, value, ok)
		}
	}
	if _, ok := session.Get("messages"); ok {
		t.Error("normalized session retained raw messages key")
	}
	if session.Value("timings") != timings {
		t.Error("timings value was not preserved")
	}
	if len(item.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(item.Messages))
	}
	opening := item.Messages[0]
	if count := opening.Value("token_count"); count != int64(3) {
		t.Errorf("token_count = %#v, want int64(3)", count)
	}
	if name, ok := opening.Get("tool_name"); !ok || name != nil {
		t.Errorf("tool_name = %#v (present=%v), want present nil", name, ok)
	}
	if details := opening.Value("reasoning_details"); details != `[{"k": 1}]` {
		t.Errorf("reasoning_details = %#v, want unchanged string", details)
	}
	reply := item.Messages[1]
	if !jsonx.Equal(reply.Value("content"), []any{jsonx.NewObject("type", "text", "text", "x")}) {
		t.Errorf("content = %#v, want unchanged content parts", reply.Value("content"))
	}
	if count, ok := reply.Get("token_count"); !ok || count != nil {
		t.Errorf("token_count = %#v (present=%v), want present nil", count, ok)
	}
	if raw.Value("id") != " a " || first.Value("token_count") != "3" || opening == first {
		t.Error("validation mutated input or aliased message objects")
	}
	if _, ok := first.Get("tool_name"); ok {
		t.Error("validation mutated input message")
	}
}

// TestImportIDs verifies duplicate, missing, non-object, and coerced session IDs.
func TestImportIDs(t *testing.T) {
	const duplicate = "Duplicate session id in import. Each session must have a unique id."
	_, problems := ValidateImport([]any{payloadSession("a", nil), payloadSession("a", nil), payloadSession(" a ", nil)})
	payloadProblems(t, problems, []ImportProblem{
		{Index: 1, Error: duplicate, SessionID: "a"},
		{Index: 2, Error: duplicate, SessionID: "a"},
	})
	const object = "The session must be a JSON object."
	const missing = "The session is missing an id. Every imported session requires an id."
	_, problems = ValidateImport([]any{"text", int64(5), nil, payloadSession("", nil), jsonx.NewObject("source", "cli"),
		payloadSession(" ", nil), payloadSession(int64(0), nil), payloadSession(false, nil)})
	payloadProblems(t, problems, []ImportProblem{
		{Index: 0, Error: object},
		{Index: 1, Error: object},
		{Index: 2, Error: object},
		{Index: 3, Error: missing},
		{Index: 4, Error: missing},
		{Index: 5, Error: missing},
		{Index: 6, Error: missing},
		{Index: 7, Error: missing},
	})
	items, problems := ValidateImport([]any{payloadSession(int64(42), nil), payloadSession(true, nil), payloadSession(1.5, nil)})
	payloadProblems(t, problems, nil)
	var ids []any
	for _, item := range items {
		ids = append(ids, item.Session.Value("id"))
	}
	if !reflect.DeepEqual(ids, []any{"42", "True", "1.5"}) {
		t.Errorf("ids = %#v, want Python string forms", ids)
	}
	huge := new(big.Int).Exp(big.NewInt(10), big.NewInt(4999), nil)
	_, problems = ValidateImport([]any{payloadSession(huge, nil)})
	payloadProblems(t, problems, []ImportProblem{
		{Index: 0, Error: "Invalid session id: integer has 5000 digits, exceeding the 4300-digit limit"},
	})
}

// TestImportMessageShape verifies message list validation and falsy values mapping to empty lists.
func TestImportMessageShape(t *testing.T) {
	payloadTexts(t, payloadFailed(payloadSession("a", nil, "messages", "nope")), map[string]string{
		"a": "session.messages must be a list.",
	})
	payloadTexts(t, payloadFailed(payloadSession("a", []any{payloadMessage("user", "x", 0), "string message"})), map[string]string{
		"a": "Every message in the session must be a JSON object.",
	})
	payloadTexts(t, payloadFailed(payloadSession("many", payloadRepeat(payloadMessage("user", "m", 0), ImportMaxMessages+1))),
		map[string]string{"many": "The session exceeds the limit of 10,000 messages per imported session."})
	payloadTexts(t, payloadFailed(payloadSession("full", payloadRepeat(payloadMessage("user", "m", 0), ImportMaxMessages))),
		map[string]string{})
	items, problems := ValidateImport([]any{payloadSession("none", nil, "messages", nil), payloadSession("text", nil, "messages", ""),
		payloadSession("zero", nil, "messages", int64(0)), payloadSession("false", nil, "messages", false),
		payloadSession("dict", nil, "messages", jsonx.NewObject())})
	payloadProblems(t, problems, nil)
	if len(items) != 5 {
		t.Fatalf("items = %d, want 5", len(items))
	}
	for _, item := range items {
		if len(item.Messages) != 0 {
			t.Errorf("%v has %d messages, want 0", item.Session.Value("id"), len(item.Messages))
		}
	}
}

// TestImportSizeLimits verifies per-session and total byte limits.
func TestImportSizeLimits(t *testing.T) {
	const single = "The session exceeds the 5 MB size limit per imported session."
	const total = "Import size exceeds the 25 MB total limit."
	large := payloadSession("big", []any{payloadMessage("user", strings.Repeat("x", 5*payloadMiB+10), 0)})
	items, problems := ValidateImport([]any{large, payloadSession("after", nil)})
	payloadProblems(t, problems, []ImportProblem{{Index: 0, Error: single, SessionID: "big"}})
	if len(items) != 1 || items[0].Index != 1 {
		t.Errorf("items = %#v, want only index 1", items)
	}
	piece := strings.Repeat("y", 4*payloadMiB+500*1024)
	var seven []any
	for i := range 7 {
		seven = append(seven, payloadSession("t"+strconv.Itoa(i), []any{payloadMessage("user", piece, 0)}))
	}
	_, problems = ValidateImport(seven)
	payloadProblems(t, problems, []ImportProblem{
		{Index: 5, Error: total, SessionID: "t5"},
		{Index: 6, Error: total, SessionID: "t6"},
	})
	entries := []any{large}
	for i := range 5 {
		entries = append(entries, payloadSession("u"+strconv.Itoa(i), []any{payloadMessage("user", piece, 0)}))
	}
	_, problems = ValidateImport(entries)
	payloadProblems(t, problems, []ImportProblem{{Index: 0, Error: single, SessionID: "big"}})
}

// TestImportTotalMessages verifies the cumulative message limit and that field-check failures do not increment the count.
func TestImportTotalMessages(t *testing.T) {
	const total = "Import exceeds the 50,000 total message limit."
	perSession := 9000
	if perSession*5 > ImportMaxTotalMessages || perSession*6 <= ImportMaxTotalMessages {
		t.Fatalf("%d messages per session must fit 5 sessions under %d but not 6", perSession, ImportMaxTotalMessages)
	}
	plain := payloadMessage("user", "m", 0)
	var entries []any
	for i := range 6 {
		entries = append(entries, payloadSession("n"+strconv.Itoa(i), payloadRepeat(plain, perSession)))
	}
	entries = append(entries, payloadSession("n6", []any{plain}))
	_, problems := ValidateImport(entries)
	payloadProblems(t, problems, []ImportProblem{
		{Index: 5, Error: total, SessionID: "n5"},
		{Index: 6, Error: total, SessionID: "n6"},
	})
	entries = entries[:5]
	refused := append([]any{payloadMessage("", "m", 0)}, payloadRepeat(plain, perSession-1)...)
	entries = append(entries, payloadSession("refused", refused), payloadSession("last", payloadRepeat(plain, 5000)))
	_, problems = ValidateImport(entries)
	payloadProblems(t, problems, []ImportProblem{
		{Index: 5, Error: "session.messages[0].role must be a non-empty string.", SessionID: "refused"},
	})
}

// TestImportIntegerBounds verifies int64 bounds and token_count normalization.
func TestImportIntegerBounds(t *testing.T) {
	over := new(big.Int).Lsh(big.NewInt(1), 63)
	under := new(big.Int).Sub(new(big.Int).Neg(over), big.NewInt(1))
	counted := func(value any) []any { return []any{payloadMessage("user", "x", 0, "token_count", value)} }
	const notInteger = "session.messages[0].token_count must be an integer or null."
	const tokenRange = "session.messages[0].token_count must fit in a signed 64-bit integer."
	payloadTexts(t, payloadFailed(
		payloadSession("tok-hi", counted(over)),
		payloadSession("tok-max", counted(int64(math.MaxInt64))),
		payloadSession("tok-lo", counted(under)),
		payloadSession("content-hi", []any{payloadMessage("user", over, 0)}),
		payloadSession("content-bool", []any{payloadMessage("user", true, 0)}),
		payloadSession("in-hi", nil, "input_tokens", over),
		payloadSession("in-max", nil, "input_tokens", int64(math.MaxInt64)),
		payloadSession("api-lo", nil, "api_call_count", under),
		payloadSession("api-float", nil, "api_call_count", 1e30),
		payloadSession("tok-text", counted("seven")),
		payloadSession("tok-inf", counted(math.Inf(1))),
		payloadSession("tok-nan", counted(math.NaN())),
		payloadSession("tok-list", counted([]any{})),
	), map[string]string{
		"tok-hi":     tokenRange,
		"tok-lo":     tokenRange,
		"content-hi": "session.messages[0].content must fit in a signed 64-bit integer.",
		"in-hi":      "session.input_tokens must fit in a signed 64-bit integer.",
		"api-lo":     "session.api_call_count must fit in a signed 64-bit integer.",
		"tok-text":   notInteger,
		"tok-inf":    notInteger,
		"tok-nan":    notInteger,
		"tok-list":   notInteger,
	})
	items, problems := ValidateImport([]any{payloadSession("counts", []any{
		payloadMessage("user", "x", 0, "token_count", 3.7),
		payloadMessage("user", "x", 1, "token_count", true),
		payloadMessage("user", "x", 2, "token_count", " 4 "),
		payloadMessage("user", "x", 3, "token_count", int64(math.MaxInt64)),
	})})
	payloadProblems(t, problems, nil)
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	for i, want := range []int64{3, 1, 4, math.MaxInt64} {
		if got := items[0].Messages[i].Value("token_count"); got != want {
			t.Errorf("token_count %d = %#v, want int64 %d", i, got, want)
		}
	}
}

// TestImportNonFinite verifies NaN/Inf detection and walk order.
func TestImportNonFinite(t *testing.T) {
	payloadTexts(t, payloadFailed(
		payloadSession("cfg", nil, "model_config", `{"a": 1e309}`),
		payloadSession("cfg-dict", nil, "model_config", jsonx.NewObject("x", jsonx.NewObject("y", math.NaN()))),
		payloadSession("ended", nil, "ended_at", math.Inf(1)),
		payloadSession("cost", nil, "estimated_cost_usd", math.NaN()),
		payloadSession("cost-text", nil, "actual_cost_usd", "nan"),
		payloadSession("content", []any{payloadMessage("user", math.NaN(), 0)}),
		payloadSession("content-part", []any{payloadMessage("user", []any{jsonx.NewObject("type", "text", "score", math.Inf(-1))}, 0)}),
		payloadSession("sidecar", []any{payloadMessage("user", "x", 0, "reasoning_details", "[1e999]")}),
		payloadSession("sidecar-obj", []any{payloadMessage("user", "x", 0, "codex_reasoning_items",
			[]any{jsonx.NewObject("v", math.Inf(1))})}),
		payloadSession("sidecar-order", []any{payloadMessage("user", "x", 0, "tool_call_uids", "[NaN, Infinity]")}),
	), map[string]string{
		"cfg":           "session.model_config.a must be a finite number.",
		"cfg-dict":      "session.model_config.x.y must be a finite number.",
		"ended":         "session.ended_at must be a finite number.",
		"cost":          "session.estimated_cost_usd must be a finite number.",
		"content":       "session.messages[0].content must be a finite number.",
		"sidecar":       "session.messages[0].reasoning_details[0] must be a finite number.",
		"sidecar-obj":   "session.messages[0].codex_reasoning_items[0].v must be a finite number.",
		"sidecar-order": "session.messages[0].tool_call_uids[1] must be a finite number.",
	})
	// NaN/Inf inside structured content parts is preserved without error.
	items, problems := ValidateImport([]any{payloadSession("content-part", []any{payloadMessage("user",
		[]any{jsonx.NewObject("type", "text", "score", math.Inf(-1))}, 0)})})
	payloadProblems(t, problems, nil)
	if len(items) != 1 || len(items[0].Messages) != 1 {
		t.Fatalf("items = %#v, want 1 item with 1 message", items)
	}
	parts, _ := items[0].Messages[0].Value("content").([]any)
	part, _ := parts[0].(*jsonx.Object)
	if score, _ := part.Value("score").(float64); !math.IsInf(score, -1) {
		t.Errorf("part score = %#v, want -Inf", part.Value("score"))
	}
}

// TestImportFields verifies JSON, text, role, and non-serializable field validation.
func TestImportFields(t *testing.T) {
	const role = "session.messages[0].role must be a non-empty string."
	payloadTexts(t, payloadFailed(
		payloadSession("cfg-list", nil, "model_config", "[1]"),
		payloadSession("cfg-bad", nil, "model_config", "{nope"),
		payloadSession("cfg-dict", nil, "model_config", jsonx.NewObject("_branched_from", "x")),
		payloadSession("cfg-type", nil, "model_config", int64(5)),
		payloadSession("title", nil, "title", int64(5)),
		payloadSession("parent", nil, "parent_session_id", int64(7)),
		payloadSession("sidecar-bad", []any{payloadMessage("user", "x", 0, "reasoning_details", "{nope")}),
		payloadSession("sidecar-digits", []any{payloadMessage("user", "x", 0, "reasoning_details", "["+strings.Repeat("1", 4301)+"]")}),
		payloadSession("tool-name", []any{payloadMessage("tool", "x", 0, "tool_name", int64(3))}),
		payloadSession("role", []any{jsonx.NewObject("content", "x")}),
		payloadSession("role-empty", []any{payloadMessage("", "x", 0)}),
		payloadSession("role-type", []any{jsonx.NewObject("role", int64(1), "content", "x")}),
		payloadSession("bytes", []any{payloadMessage("user", []byte("raw"), 0)}),
	), map[string]string{
		"cfg-list":       "session.model_config must be a JSON object.",
		"cfg-bad":        "session.model_config must be valid JSON: invalid JSON: expected quoted key at byte 1",
		"cfg-type":       "session.model_config must be a JSON object.",
		"title":          "session.title must be a string or null.",
		"parent":         "session.parent_session_id must be a string or null.",
		"sidecar-digits": "session.messages[0].reasoning_details contains unreadable JSON: integer has 4301 digits, exceeding the 4300-digit limit",
		"tool-name":      "session.messages[0].tool_name must be a string or null.",
		"role":           role,
		"role-empty":     role,
		"role-type":      role,
		// Raw bytes fail JSON serialization during size measurement before content checks run.
		"bytes": "Failed to serialize session as JSON: bytes are not JSON serializable",
	})
	items, problems := ValidateImport([]any{
		payloadSession("cfg-text", nil, "model_config", `{"b":  [1, 2]}`),
		payloadSession("sidecar-bad", []any{payloadMessage("user", "x", 0, "reasoning_details", "{nope")}),
	})
	payloadProblems(t, problems, nil)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if config := items[0].Session.Value("model_config"); config != `{"b":  [1, 2]}` {
		t.Errorf("model_config = %#v, want unchanged string", config)
	}
	if details := items[1].Messages[0].Value("reasoning_details"); details != "{nope" {
		t.Errorf("reasoning_details = %#v, want malformed string preserved", details)
	}
}

// TestImportTrustWindow verifies timestamp trust bounds for message timestamps and started_at.
func TestImportTrustWindow(t *testing.T) {
	stamped := func(value any) []any {
		return []any{jsonx.NewObject("role", "user", "content", "x", "timestamp", value)}
	}
	const message = "session.messages[0].timestamp" + payloadWindow
	const started = "session.started_at" + payloadWindow
	payloadTexts(t, payloadFailed(
		payloadSession("ts-neg", []any{payloadMessage("user", "x", -payloadBase-5)}),
		payloadSession("ts-text", stamped("soon")),
		payloadSession("ts-numeric-text", stamped("1700000000")),
		payloadSession("ts-huge", stamped(new(big.Int).Exp(big.NewInt(10), big.NewInt(400), nil))),
		payloadSession("ts-edge", []any{payloadMessage("user", "x", InstantCeiling-payloadBase)}),
		payloadSession("ts-none", stamped(nil)),
		payloadSession("start-empty", nil, "started_at", ""),
		payloadSession("start-text", nil, "started_at", "abc"),
		payloadSession("start-far", nil, "started_at", 5e12),
		payloadSession("start-past", nil, "started_at", InstantCeiling+1),
		payloadSession("start-none", nil, "started_at", nil),
		payloadSession("start-zero", nil, "started_at", int64(0)),
	), map[string]string{
		"ts-neg":      message,
		"ts-text":     message,
		"ts-huge":     message,
		"start-empty": started,
		"start-text":  started,
		"start-far":   started,
		"start-past":  started,
	})
}

// TestImportNotJSON verifies non-serializable entries fail individually without blocking subsequent entries.
func TestImportNotJSON(t *testing.T) {
	items, problems := ValidateImport([]any{payloadSession("set", nil, "extra", make(chan int)), payloadSession("lone", nil, "title",
		"\xed\xa0\x80"), payloadSession("ok-after", nil)})
	payloadProblems(t, problems, []ImportProblem{
		{Index: 0, Error: "Failed to serialize session as JSON: value is not JSON serializable", SessionID: "set"},
		{Index: 1, Error: "Failed to serialize session as JSON: Contains invalid UTF-8 text.", SessionID: "lone"},
	})
	if len(items) != 1 || items[0].Session.Value("id") != "ok-after" {
		t.Errorf("items = %#v, want only ok-after", items)
	}
}

// TestImportGoValues verifies Go map key sorting and typed slice handling.
func TestImportGoValues(t *testing.T) {
	entry := map[string]any{"title": nil, "id": " m ", "messages": []map[string]any{{"role": "user", "content": "x",
		"timestamp": payloadBase}}}
	items, problems := ValidateImport([]any{entry})
	payloadProblems(t, problems, nil)
	if len(items) != 1 || len(items[0].Messages) != 1 {
		t.Fatalf("items = %#v, want 1 item with 1 message", items)
	}
	keys := items[0].Session.Keys()
	if len(keys) < 3 || keys[0] != "id" || keys[1] != "title" || keys[2] != "model_config" {
		t.Errorf("keys = %v, want id, title, then normalized fields", keys)
	}
	if items[0].Session.Value("id") != "m" || items[0].Messages[0].Value("role") != "user" {
		t.Errorf("item = %#v, want id m and user message", items[0])
	}
	if entry["id"] != " m " {
		t.Error("validation mutated input map")
	}
}

// TestImportCheckStreams verifies sequential indexing and duplicate tracking in ImportCheck.
func TestImportCheckStreams(t *testing.T) {
	var check ImportCheck
	first, problem := check.Check(payloadSession("a", nil))
	if problem != nil || first.Index != 0 {
		t.Fatalf("first = %#v, %#v, want index 0 accepted", first, problem)
	}
	_, problem = check.Check(payloadSession("a", nil))
	want := ImportProblem{Index: 1, Error: "Duplicate session id in import. Each session must have a unique id.", SessionID: "a"}
	if problem == nil || *problem != want {
		t.Errorf("second = %#v, want %#v", problem, want)
	}
	third, problem := check.Check(payloadSession("b", nil))
	if problem != nil || third.Index != 2 {
		t.Errorf("third = %#v, %#v, want index 2 accepted", third, problem)
	}
	var next ImportCheck
	if _, problem := next.Check(payloadSession("a", nil)); problem != nil {
		t.Errorf("fresh ImportCheck rejected a: %#v", problem)
	}
}

// TestStoredInstant verifies timestamp parsing, trust bounds, and -0.0 normalization.
func TestStoredInstant(t *testing.T) {
	cases := []struct {
		value any
		epoch float64
		ok    bool
	}{
		{nil, 0, false},
		{"", 0, false},
		{int64(0), 0, true},
		{math.Copysign(0, -1), 0, true},
		{InstantCeiling, InstantCeiling, true},
		{InstantCeiling + 1, 0, false},
		{-1.0, 0, false},
		{math.NaN(), 0, false},
		{math.Inf(1), 0, false},
		{"1700000000", 1.7e9, true},
		{" 1_700_000_000 ", 1.7e9, true},
		{"١٧٠٠٠٠٠٠٠٠", 1.7e9, true},
		{"soon", 0, false},
		{"inf", 0, false},
		{true, 1, true},
		{false, 0, true},
		{new(big.Int).Exp(big.NewInt(10), big.NewInt(400), nil), 0, false},
		{time.Unix(1700000000, 500000000), 1700000000.5, true},
		{time.Date(1969, time.December, 31, 0, 0, 0, 0, time.UTC), 0, false},
		{[]any{}, 0, false},
		{jsonx.NewObject(), 0, false},
	}
	for _, c := range cases {
		epoch, ok := StoredInstant(c.value, "session-a", "timestamp")
		if epoch != c.epoch || ok != c.ok || math.Signbit(epoch) {
			t.Errorf("StoredInstant(%#v) = %v, %v, want %v, %v", c.value, epoch, ok, c.epoch, c.ok)
		}
	}
	if !Trusted(InstantFloor) || !Trusted(InstantCeiling) || Trusted(math.Nextafter(InstantFloor, -1)) ||
		Trusted(math.Nextafter(InstantCeiling, math.Inf(1))) || Trusted(math.NaN()) {
		t.Error("Trusted does not match [InstantFloor, InstantCeiling]")
	}
}

// TestImportSaid verifies Said drops blank and scaffolding-only user text and keeps assistant text as written.
func TestImportSaid(t *testing.T) {
	for _, text := range []string{"  ", "<environment_context>cwd</environment_context>", "\n <System-Reminder>x"} {
		if got := Said("user", text, ""); got != nil {
			t.Errorf("Said(user, %q) = %v, want nil", text, got)
		}
	}
	if got := Said("user", "hello", ""); len(got) != 1 || got[0].GetRole() != sessionsv1.Role_ROLE_USER || got[0].GetText() != "hello" {
		t.Errorf("Said(user, hello) = %v, want one user message", got)
	}
	got := Said("assistant", "<environment_context>", "why")
	if len(got) != 1 || got[0].GetRole() != sessionsv1.Role_ROLE_ASSISTANT || got[0].GetText() != "<environment_context>" ||
		got[0].GetReasoning() != "why" {
		t.Errorf("Said(assistant) = %v, want one assistant message with its text and reasoning", got)
	}
}

// TestImportSettleTitle verifies an imported session takes its title from the request after a "My request:" heading.
func TestImportSettleTitle(t *testing.T) {
	for text, want := range map[string]string{
		"# Files\n- a.go\n- b.go\n\n## My request:\nRename the helper\nand more": "Rename the helper",
		"# Fix the parser\nDetails follow":                                       "Fix the parser",
	} {
		f := &Imported{Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: text}}}
		f.Settle()
		if f.Title != want {
			t.Errorf("Settle title for %q = %q, want %q", text, f.Title, want)
		}
	}
}
