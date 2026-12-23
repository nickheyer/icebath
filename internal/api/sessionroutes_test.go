package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

func TestSessionsOfAProfile(t *testing.T) {
	a, cfg, agent, at := answering(t)
	holder := &answerer{}
	a.Register(holder)
	one := func(got map[string]any) map[string]any {
		t.Helper()
		session, _ := got["session"].(map[string]any)
		if got["object"] != "icebath.session" || session == nil {
			t.Fatalf("unexpected session envelope: %v", got)
		}
		return session
	}
	// Create a session, send a chat prompt, and read messages back.
	status, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Trip plans"}, nil)
	session := one(made)
	id, _ := session["id"].(string)
	if status != http.StatusCreated || id == "" || session["title"] != "Trip plans" || session["source"] != Source || session["message_count"] != float64(0) {
		t.Fatalf("POST /api/sessions returned %d %v", status, session)
	}
	status, headers, said := call(t, http.MethodPost, at+"/api/sessions/"+id+"/chat", map[string]any{"message": "Where to?", "system_message": "Be brief."}, nil)
	if status != http.StatusOK || said["object"] != "icebath.session.chat.completion" || said["status"] != "completed" || said["session_id"] != id ||
		said["message"].(map[string]any)["content"] != "You said: Where to?" || said["usage"].(map[string]any)["total_tokens"] != float64(18) ||
		headers.Get("X-Icebath-Session-Id") != id {
		t.Fatalf("POST chat returned %d %v", status, said)
	}
	// Principal defaults to the API principal without a key ID when auth middleware is bypassed in tests.
	if drove := agent.runs(); len(drove) != 1 || drove[0].Session != id || drove[0].Text != "Where to?" || drove[0].Instructions != "Be brief." || !drove[0].Unattended ||
		drove[0].Principal != authority.PrincipalAPI.With("") {
		t.Fatalf("unexpected agent request: %+v", drove)
	}
	status, _, listed := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages", nil, nil)
	messages, _ := listed["data"].([]any)
	if status != http.StatusOK || listed["session_id"] != id || len(messages) != 2 || messages[0].(map[string]any)["role"] != "user" ||
		messages[1].(map[string]any)["content"] != "You said: Where to?" || listed["pagination"].(map[string]any)["returned"] != float64(2) {
		t.Fatalf("GET messages returned %d %v", status, listed)
	}
	if _, _, page := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages?limit=1&order=desc", nil, nil); len(page["data"].([]any)) != 1 ||
		page["data"].([]any)[0].(map[string]any)["role"] != "assistant" || page["pagination"].(map[string]any)["has_more"] != true {
		t.Errorf("desc limit=1 page = %v", page)
	}
	// Create a session with custom ID, deduplicated title, directory, and persistent system prompt.
	status, _, made = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"session_id": "trip-2", "title": "Trip plans", "system_prompt": "Answer in French.",
		"directory": "/tmp/trips"}, nil)
	if own := one(made); status != http.StatusCreated || own["id"] != "trip-2" || own["title"] != "Trip plans #2" || own["has_system_prompt"] != true ||
		own["directory"] != "/tmp/trips" {
		t.Fatalf("custom session returned %d %v", status, own)
	}
	if session["has_system_prompt"] != false {
		t.Errorf("expected has_system_prompt=false on initial session, got %v", session)
	}
	call(t, http.MethodPost, at+"/api/sessions/trip-2/chat", map[string]any{"message": "Bonjour"}, nil)
	call(t, http.MethodPost, at+"/api/sessions/trip-2/chat", map[string]any{"message": "Hello", "instructions": "Answer in English."}, nil)
	call(t, http.MethodPatch, at+"/api/sessions/trip-2", map[string]any{"system_prompt": nil}, nil)
	call(t, http.MethodPost, at+"/api/sessions/trip-2/chat", map[string]any{"message": "Hi"}, nil)
	if drove := agent.runs(); len(drove) != 4 || drove[1].Session != "trip-2" || drove[1].Instructions != "Answer in French." ||
		drove[2].Instructions != "Answer in English." || drove[3].Instructions != "" {
		t.Errorf("session instructions = %q, %q, %q", drove[1].Instructions, drove[2].Instructions, drove[3].Instructions)
	}
	for what, wanted := range map[string]struct {
		body   map[string]any
		status int
		code   string
	}{"duplicate id": {map[string]any{"id": "trip-2"}, http.StatusConflict, "session_exists"},
		"path traversal id": {map[string]any{"id": "../trip"}, http.StatusBadRequest, "invalid_session_id"},
		"non-string id":     {map[string]any{"id": 7}, http.StatusBadRequest, "invalid_session_id"},
		"non-string prompt": {map[string]any{"system_prompt": []string{"x"}}, http.StatusBadRequest, "invalid_system_prompt"},
		"oversized title":   {map[string]any{"title": strings.Repeat("t", 2000)}, http.StatusBadRequest, "invalid_title"}} {
		if status, _, told := call(t, http.MethodPost, at+"/api/sessions", wanted.body, nil); status != wanted.status ||
			told["error"].(map[string]any)["code"] != wanted.code {
			t.Errorf("%s returned %d %v", what, status, told)
		}
	}
	if status, _, _ := call(t, http.MethodDelete, at+"/api/sessions/trip-2", nil, nil); status != http.StatusOK {
		t.Errorf("DELETE custom session returned %d", status)
	}
	// Sessions created with X-Icebath-Session-Key are queryable by user_id.
	call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "For Ada")}, map[string]string{"X-Icebath-Session-Key": "ada"})
	_, _, made = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Ada's notes"}, map[string]string{"X-Icebath-Session-Key": "ada"})
	notes := one(made)
	_, _, hers := call(t, http.MethodGet, at+"/api/sessions?user_id=ada", nil, nil)
	if found := hers["data"].([]any); len(found) != 2 || notes["user_id"] != "ada" || found[0].(map[string]any)["user_id"] != "ada" {
		t.Errorf("user_id=ada sessions = %v", hers)
	}
	for _, found := range hers["data"].([]any) {
		call(t, http.MethodDelete, at+"/api/sessions/"+found.(map[string]any)["id"].(string), nil, nil)
	}
	// Verify session retrieval and PATCH updates.
	_, _, got := call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["message_count"] != float64(2) || now["input_tokens"] != float64(11) || now["pinned"] != false {
		t.Errorf("GET session = %v", now)
	}
	status, _, got = call(t, http.MethodPatch, at+"/api/sessions/"+id, map[string]any{"title": "Trip to Rome", "pinned": true}, nil)
	if now := one(got); status != http.StatusOK || now["title"] != "Trip to Rome" || now["pinned"] != true {
		t.Errorf("PATCH session returned %d %v", status, now)
	}
	for _, unread := range []bool{true, false} {
		status, _, got = call(t, http.MethodPatch, at+"/api/sessions/"+id, map[string]any{"unread": unread}, nil)
		if now := one(got); status != http.StatusOK || now["unread"] != unread {
			t.Errorf("PATCH unread=%v returned %d %v", unread, status, now)
		}
	}
	for what, body := range map[string]map[string]any{"unsupported field": {"source": "elsewhere"}, "non-boolean flag": {"pinned": "yes"},
		"blank title": {"title": "  "}} {
		if status, _, told := call(t, http.MethodPatch, at+"/api/sessions/"+id, body, nil); status != http.StatusBadRequest {
			t.Errorf("%s returned %d %v", what, status, told)
		}
	}
	// Verify session forking, listing, and title filtering.
	status, _, got = call(t, http.MethodPost, at+"/api/sessions/"+id+"/fork", map[string]any{"title": "Trip to Paris"}, nil)
	branch := one(got)
	branched, _ := branch["id"].(string)
	if status != http.StatusCreated || branched == "" || branched == id || branch["title"] != "Trip to Paris" || branch["message_count"] != float64(2) ||
		branch["parent_session_id"] != id {
		t.Fatalf("POST fork returned %d %v", status, branch)
	}
	_, _, all := call(t, http.MethodGet, at+"/api/sessions?limit=10", nil, nil)
	var titles []string
	for _, listed := range all["data"].([]any) {
		titles = append(titles, listed.(map[string]any)["title"].(string))
	}
	if all["object"] != "list" || all["limit"] != float64(10) || len(titles) != 2 || !strings.Contains(strings.Join(titles, ","), "Trip to Rome") ||
		!strings.Contains(strings.Join(titles, ","), "Trip to Paris") {
		t.Errorf("GET /api/sessions = %v", all)
	}
	if _, _, pinned := call(t, http.MethodGet, at+"/api/sessions?title=Trip+to+Rome", nil, nil); len(pinned["data"].([]any)) != 1 {
		t.Errorf("title filter returned %v", pinned)
	}
	// Verify streaming session chat emits commentary, tool, delta, and completion events.
	agent.does["And when?"] = []runner.Step{
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Checking.", ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "calendar", Arguments: "{}"}}}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", ToolName: "calendar", Text: "May is free"}},
		{Delta: "In "}, {Delta: "May."},
	}
	agent.ends["And when?"] = runner.Reply{Text: "In May."}
	_, events := streamed(t, at+"/api/sessions/"+id+"/chat/stream", map[string]any{"message": "And when?"})
	var names []string
	text := ""
	for _, event := range events {
		names = append(names, event[0])
		var data map[string]any
		json.Unmarshal([]byte(event[1]), &data)
		if event[0] == "assistant.delta" {
			text += data["delta"].(string)
		}
		if event[0] == "run.completed" && (data["session_id"] != id || len(data["messages"].([]any)) != 2 || data["usage"].(map[string]any)["total_tokens"] != float64(18)) {
			t.Errorf("run.completed payload = %v", data)
		}
	}
	want := "run.started message.started assistant.commentary tool.started tool.completed assistant.delta assistant.delta assistant.completed run.completed done"
	if strings.Join(names, " ") != want || text != "In May." {
		t.Errorf("stream events = %q text=%q", names, text)
	}
	// Verify session model locking via native bare models, explicit providers, configured aliases, and global reset.
	lock := func(body map[string]any) (int, map[string]any) {
		status, _, told := call(t, http.MethodPost, at+"/api/sessions/"+id+"/model", body, nil)
		return status, told
	}
	if status, told := lock(map[string]any{"model": "moa/missing"}); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "model_lock_unavailable" {
		t.Errorf("unconfigured mixture model lock returned %d %v", status, told)
	}
	if status, locked := lock(map[string]any{"model": "bare-model"}); status != http.StatusOK ||
		locked["runtime"].(map[string]any)["model"] != "bare-model" || locked["runtime"].(map[string]any)["route_source"] != "request" {
		t.Errorf("native bare model lock while DirectModels=false returned %d %v", status, locked)
	}
	if status, locked := lock(map[string]any{"model": "big", "provider": "acme"}); status != http.StatusOK ||
		locked["runtime"].(map[string]any)["model"] != "big" || locked["runtime"].(map[string]any)["provider"] != "acme" ||
		locked["runtime"].(map[string]any)["route_source"] != "request" {
		t.Errorf("explicit provider model lock while DirectModels=false returned %d %v", status, locked)
	}
	if status, told := lock(map[string]any{}); status != http.StatusBadRequest || told["error"].(map[string]any)["code"] != "missing_model" {
		t.Errorf("empty model lock returned %d %v", status, told)
	}
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{apiconfig.RouteProvider: "acme", apiconfig.RouteModel: "a-mini"}}); err != nil {
		t.Fatal(err)
	}
	status, locked := lock(map[string]any{"model": "fast"})
	if runtime := locked["runtime"].(map[string]any); status != http.StatusOK || locked["object"] != "icebath.session.model_lock" ||
		runtime["model"] != "a-mini" || runtime["provider"] != "acme" || runtime["route_source"] != "model_route" {
		t.Errorf("alias model lock returned %d %v", status, locked)
	}
	_, _, got = call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["model"] != "a-mini" || now["provider"] != "acme" || now["has_model_config"] != true {
		t.Errorf("locked session = %v", now)
	}
	if err := cfg.Set(apiconfig.DirectModels, true); err != nil {
		t.Fatal(err)
	}
	if status, locked := lock(map[string]any{"model": "big", "provider": "acme"}); status != http.StatusOK ||
		locked["runtime"].(map[string]any)["model"] != "big" || locked["runtime"].(map[string]any)["route_source"] != "request" {
		t.Errorf("direct model lock returned %d %v", status, locked)
	}
	// Passing the agent name clears the session model lock.
	if status, locked := lock(map[string]any{"model": "icebath-agent"}); status != http.StatusOK || locked["runtime"].(map[string]any)["route_source"] != "global" {
		t.Errorf("clearing model lock returned %d %v", status, locked)
	}
	_, _, got = call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["model"] == "big" || now["has_model_config"] != false {
		t.Errorf("unlocked session = %v", now)
	}
	if status, told := lock(map[string]any{"model": "broken"}); status != http.StatusConflict ||
		!strings.Contains(told["error"].(map[string]any)["message"].(string), "no model named broken") {
		t.Errorf("invalid model lock returned %d %v", status, told)
	}
	if held := holder.holds[id]; held != (Hold{}) {
		t.Errorf("expected empty hold after unlock, got %+v", held)
	}
	// Reasoning effort and speed overrides apply on top of the selected model alias.
	if status, locked := lock(map[string]any{"model": "fast", "model_options": map[string]any{"reasoning": map[string]any{"effort": "High"}, "fast": true}}); status != http.StatusOK ||
		locked["runtime"].(map[string]any)["reasoning_effort"] != "high" || locked["runtime"].(map[string]any)["service_tier"] != "fast" {
		t.Errorf("tuned model lock returned %d %v", status, locked)
	}
	if held := holder.holds[id]; held != (Hold{Provider: "acme", Model: "a-mini", Effort: "high", Speed: "fast"}) {
		t.Errorf("stored hold = %+v", held)
	}
	_, _, got = call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["reasoning_effort"] != "high" || now["service_tier"] != "fast" || now["model"] != "a-mini" {
		t.Errorf("session with tuned hold = %v", now)
	}
	if status, told := lock(map[string]any{"model": "fast", "reasoning_effort": "enormous"}); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_reasoning_effort" {
		t.Errorf("invalid effort lock returned %d %v", status, told)
	}
	lock(map[string]any{"model": "icebath-agent"})
	status, _, got = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"model": "fast"}, nil)
	if held := one(got); status != http.StatusCreated || held["model"] != "a-mini" || held["provider"] != "acme" {
		t.Errorf("session created with model lock = %d %v", status, held)
	}
	call(t, http.MethodDelete, at+"/api/sessions/"+one(got)["id"].(string), nil, nil)
	// Creating a session with only model_options (omitting model and provider) applies effort and speed without pinning a model route.
	status, _, got = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Tuned only",
		"model_options": map[string]any{"reasoning": map[string]any{"effort": "High"}, "fast": true}}, nil)
	tunedSession := one(got)
	if status != http.StatusCreated || tunedSession["reasoning_effort"] != "high" || tunedSession["service_tier"] != "fast" ||
		tunedSession["has_model_config"] != true || tunedSession["model"] != "" || tunedSession["provider"] != "" {
		t.Fatalf("session created with only model_options = %d %v", status, tunedSession)
	}
	tunedID := tunedSession["id"].(string)
	call(t, http.MethodPost, at+"/api/sessions/"+tunedID+"/chat", map[string]any{"message": "Use options"}, nil)
	if last := agent.runs()[len(agent.runs())-1]; last.Session != tunedID || last.Effort != "high" || last.Speed != "fast" || last.Pinned {
		t.Errorf("turn on model_options-only session = %+v", last)
	}
	call(t, http.MethodDelete, at+"/api/sessions/"+tunedID, nil, nil)
	status, _, gone := call(t, http.MethodDelete, at+"/api/sessions/"+branched, nil, nil)
	if status != http.StatusOK || gone["object"] != "icebath.session.deleted" || gone["deleted"] != true || gone["id"] != branched {
		t.Errorf("DELETE branch returned %d %v", status, gone)
	}
	for _, request := range [][2]string{{http.MethodGet, "/api/sessions/" + branched}, {http.MethodGet, "/api/sessions/" + branched + "/messages"},
		{http.MethodPost, "/api/sessions/" + branched + "/chat"}} {
		if status, _, told := call(t, request[0], at+request[1], map[string]any{"message": "Hi"}, nil); status != http.StatusNotFound ||
			told["error"].(map[string]any)["code"] != "session_not_found" {
			t.Errorf("%s %s on deleted session returned %d %v", request[0], request[1], status, told)
		}
	}
	// Deleting a nonexistent session is idempotent and returns already_absent (upstream delete_session_endpoint).
	if status, _, told := call(t, http.MethodDelete, at+"/api/sessions/nonexistent-session", nil, nil); status != http.StatusOK ||
		told["already_absent"] != true || told["deleted"] != false {
		t.Errorf("DELETE nonexistent session returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/api/sessions/"+id+"/chat", map[string]any{"message": ""}, nil); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_message" {
		t.Errorf("empty chat message returned %d %v", status, told)
	}
}

// TestSessionChangesAreReceipted verifies idempotent request_id receipts, revision conflict detection, and post-delete receipt replays
// (upstream _mutate_session_request and delete_session_endpoint).
func TestSessionChangesAreReceipted(t *testing.T) {
	_, _, _, at := answering(t)
	_, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Receipts"}, nil)
	id, _ := made["session"].(map[string]any)["id"].(string)
	revision := func() float64 {
		t.Helper()
		_, _, got := call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
		n, ok := got["session"].(map[string]any)["runtime_revision"].(float64)
		if !ok {
			t.Fatalf("session missing runtime_revision: %v", got)
		}
		return n
	}
	before := revision()
	change := map[string]any{"title": "Renamed", "pinned": true, "request_id": "patch-1", "expected_revision": before}
	status, _, got := call(t, http.MethodPatch, at+"/api/sessions/"+id, change, nil)
	if now := got["session"].(map[string]any); status != http.StatusOK || now["title"] != "Renamed" || now["pinned"] != true {
		t.Fatalf("receipted PATCH returned %d %v", status, got)
	}
	after := revision()
	if after <= before {
		t.Fatalf("expected revision to advance past %v, got %v", before, after)
	}
	if status, _, got := call(t, http.MethodPatch, at+"/api/sessions/"+id, change, nil); status != http.StatusOK || revision() != after {
		t.Fatalf("replayed PATCH returned %d %v with revision %v (want %v)", status, got, revision(), after)
	}
	stale := map[string]any{"pinned": false, "request_id": "patch-2", "expected_revision": before}
	if status, _, told := call(t, http.MethodPatch, at+"/api/sessions/"+id, stale, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "revision_conflict" {
		t.Fatalf("stale revision PATCH returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPatch, at+"/api/sessions/"+id, map[string]any{"pinned": false, "expected_revision": -1}, nil); status !=
		http.StatusBadRequest || told["error"].(map[string]any)["field"] != "expected_revision" {
		t.Fatalf("negative expected_revision returned %d %v", status, told)
	}
	patch := func(body map[string]any, want int) map[string]any {
		t.Helper()
		status, _, response := call(t, http.MethodPatch, at+"/api/sessions/"+id, body, nil)
		if status != want {
			t.Fatalf("PATCH %v returned %d %v, want %d", body, status, response, want)
		}
		session, _ := response["session"].(map[string]any)
		return session
	}
	patch(map[string]any{"pinned": false, "system_prompt": "old", "end_reason": "invalid"}, http.StatusBadRequest)
	patch(map[string]any{"unread": nil, "system_prompt": "old"}, http.StatusBadRequest)
	if got := revision(); got != after {
		t.Fatalf("invalid PATCH advanced revision from %v to %v", after, got)
	}
	edit := map[string]any{"system_prompt": "new", "request_id": "prompt"}
	if got := patch(edit, http.StatusOK); got["has_system_prompt"] != true || got["pinned"] != true || revision() != after+1 {
		t.Fatalf("prompt-only PATCH did not advance once or changed pin: %v", got)
	}
	patch(map[string]any{"system_prompt": nil, "expected_revision": after}, http.StatusConflict)
	combined := map[string]any{"system_prompt": nil, "pinned": false, "request_id": "combined", "expected_revision": after + 1}
	patch(combined, http.StatusOK)
	patch(combined, http.StatusOK)
	combined["system_prompt"] = "different"
	patch(combined, http.StatusConflict)
	if got := patch(edit, http.StatusOK); got["has_system_prompt"] != false || got["pinned"] != false || revision() != after+2 {
		t.Fatalf("replayed prompt overwrote a later edit: %v", got)
	}
	status, _, gone := call(t, http.MethodDelete, at+"/api/sessions/"+id+"?request_id=delete-1", nil, nil)
	if ids, _ := gone["sessions"].([]any); status != http.StatusOK || gone["deleted"] != true || len(ids) != 1 || ids[0] != id {
		t.Fatalf("receipted DELETE returned %d %v", status, gone)
	}
	status, _, again := call(t, http.MethodDelete, at+"/api/sessions/"+id+"?request_id=delete-1", nil, nil)
	if ids, _ := again["sessions"].([]any); status != http.StatusOK || len(ids) != 1 || ids[0] != id {
		t.Fatalf("replayed DELETE returned %d %v, want receipt session IDs", status, again)
	}
	for _, query := range []string{"", "?request_id=delete-2"} {
		if status, _, told := call(t, http.MethodDelete, at+"/api/sessions/"+id+query, nil, nil); status != http.StatusOK ||
			told["already_absent"] != true {
			t.Errorf("DELETE%s on deleted session without matching receipt returned %d %v, want already_absent", query, status, told)
		}
	}
}

// TestSessionReadsPage verifies timeline, prompt jump pages, message expansion, and cursor-polled transcript reads
// (upstream get_session_timeline, get_session_messages_around, get_session_message, session.transcript).
func TestSessionReadsPage(t *testing.T) {
	_, _, _, at := answering(t)
	_, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Pages"}, nil)
	id, _ := made["session"].(map[string]any)["id"].(string)
	for _, said := range []string{"First", "Second"} {
		call(t, http.MethodPost, at+"/api/sessions/"+id+"/chat", map[string]any{"message": said}, nil)
	}
	status, _, timeline := call(t, http.MethodGet, at+"/api/sessions/"+id+"/timeline", nil, nil)
	entries, _ := timeline["entries"].([]any)
	if status != http.StatusOK || timeline["object"] != "icebath.session.timeline" || len(entries) != 2 ||
		entries[1].(map[string]any)["preview"] != "Second" || timeline["pagination"].(map[string]any)["limit"] != float64(500) {
		t.Fatalf("GET timeline returned %d %v", status, timeline)
	}
	row := strconv.FormatFloat(entries[1].(map[string]any)["row_id"].(float64), 'f', -1, 64)
	status, _, around := call(t, http.MethodGet, at+"/api/sessions/"+id+"/prompts/"+row+"/page", nil, nil)
	data, _ := around["data"].([]any)
	if status != http.StatusOK || len(data) != 2 || data[0].(map[string]any)["content"] != "Second" ||
		around["pagination"].(map[string]any)["has_older"] != true {
		t.Fatalf("GET prompt page returned %d %v", status, around)
	}
	reply := strconv.FormatFloat(data[1].(map[string]any)["id"].(float64), 'f', -1, 64)
	if status, _, one := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages/"+reply, nil, nil); status != http.StatusOK ||
		one["message"].(map[string]any)["content"] != "You said: Second" {
		t.Fatalf("GET expanded message returned %d %v", status, one)
	}
	for _, path := range []string{"/messages/999999", "/prompts/999999/page"} {
		if status, _, told := call(t, http.MethodGet, at+"/api/sessions/"+id+path, nil, nil); status != http.StatusNotFound {
			t.Errorf("GET %s returned %d %v", path, status, told)
		}
	}
	status, _, first := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript?limit=2", nil, nil)
	rows, _ := first["rows"].([]any)
	if status != http.StatusOK || len(rows) != 2 || rows[0].(map[string]any)["content"] != "First" || rows[0].(map[string]any)["row_kind"] !=
		"message" || first["reset"] != true || first["next_cursor"] == nil {
		t.Fatalf("GET transcript first page returned %d %v", status, first)
	}
	cursor, _ := first["next_cursor"].(string)
	status, _, next := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript?limit=2&cursor="+cursor, nil, nil)
	if rows, _ := next["rows"].([]any); status != http.StatusOK || len(rows) != 2 || rows[0].(map[string]any)["content"] != "Second" ||
		next["reset"] != false {
		t.Fatalf("GET transcript cursor page returned %d %v", status, next)
	}
	for _, query := range []string{"?order=sideways", "?limit=0", "?limit=501", "?cursor=nonsense"} {
		if status, _, told := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript"+query, nil, nil); status != http.StatusBadRequest {
			t.Errorf("GET transcript%s returned %d %v", query, status, told)
		}
	}
	if _, _, told := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript?order=sideways", nil, nil); told["error"].(map[string]any)["detail"] !=
		"order must be one of: oldest, latest" {
		t.Errorf("invalid order error = %v", told)
	}
}

// TestSessionTranscriptShowsImagesInlineOnlyWhenAsked verifies inline_images filtering on /transcript, full image retrieval on
// /messages/{message}, and compacted_messages on compaction rows (upstream session.transcript inline_images,
// session_transcript_rows compacted_messages).
func TestSessionTranscriptShowsImagesInlineOnlyWhenAsked(t *testing.T) {
	a, cfg, _, at := answering(t)
	_, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Pictures"}, nil)
	id, _ := made["session"].(map[string]any)["id"].(string)
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	defer store.Disown(context.Background(), id)
	if err := store.Append(t.Context(), id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look",
		Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte("png bytes")}}}); err != nil {
		t.Fatal(err)
	}
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png bytes"))
	for _, tc := range []struct {
		query string
		want  any
	}{{"", nil}, {"?inline_images=false", nil}, {"?inline_images=true", url}} {
		status, _, page := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript"+tc.query, nil, nil)
		rows, _ := page["rows"].([]any)
		if status != http.StatusOK || len(rows) != 1 {
			t.Fatalf("GET transcript%s returned %d %v", tc.query, status, page)
		}
		media, _ := rows[0].(map[string]any)["media"].([]any)
		if len(media) != 1 || media[0].(map[string]any)["mime_type"] != "image/png" || media[0].(map[string]any)["url"] != tc.want {
			t.Errorf("transcript%s media = %v, want url %v", tc.query, media, tc.want)
		}
		message := strconv.FormatFloat(rows[0].(map[string]any)["id"].(float64), 'f', -1, 64)
		_, _, whole := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages/"+message, nil, nil)
		if kept, _ := whole["message"].(map[string]any)["media"].([]any); len(kept) != 1 || kept[0].(map[string]any)["url"] != url {
			t.Errorf("expanded message media = %v", kept)
		}
	}
	if told := messageTold(id, &sessionsv1.Message{Id: 9, Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Shipped it.", Display: "compaction",
		CompactedMessages: 12}); told["compacted_messages"] != int32(12) {
		t.Errorf("compaction row = %v", told)
	}
	if _, told := messageTold(id, &sessionsv1.Message{Id: 10, Role: sessionsv1.Role_ROLE_USER, Text: "plain"})["compacted_messages"]; told {
		t.Error("non-compaction row should not include compacted_messages")
	}
}

// TestMessageToldSaysAContentCutShort verifies truncation metadata on truncated messages and its absence on full messages
// (upstream TranscriptRow.as_wire_row).
func TestMessageToldSaysAContentCutShort(t *testing.T) {
	cut := messageTold("s1", &sessionsv1.Message{Id: 3, Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", ToolName: "terminal",
		Text: "the first part", Truncated: true, ContentBytes: 5000, ContentChars: 4200})
	if cut["content_truncated"] != true || cut["content_bytes"] != int64(5000) || cut["content_chars"] != int64(4200) ||
		cut["content"] != "the first part" || cut["tool_call_id"] != "c1" {
		t.Fatalf("truncated message = %v", cut)
	}
	whole := messageTold("s1", &sessionsv1.Message{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "all of it", ContentBytes: 9, ContentChars: 9})
	for _, key := range []string{"content_truncated", "content_bytes", "content_chars"} {
		if _, told := whole[key]; told {
			t.Errorf("non-truncated message unexpectedly includes %s: %v", key, whole)
		}
	}
	if whole["content"] != "all of it" || whole["role"] != "assistant" {
		t.Errorf("full message = %v", whole)
	}
}

// TestMessageToldCarriesTheTypedResult verifies that a tool result goes out with its typed result in protobuf JSON, under the field
// names of icebath.tools.v1.ToolResult, and that a message without one has no tool_result.
func TestMessageToldCarriesTheTypedResult(t *testing.T) {
	told := messageTold("s1", &sessionsv1.Message{Id: 5, Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c2", ToolName: "terminal",
		Text: "boom", Failed: true, Result: &toolsv1.ToolResult{Kind: toolsv1.ToolViewKind_TOOL_VIEW_KIND_TERMINAL, Error: "The command failed.",
			Repeats: "c1"}})
	raw, ok := told["tool_result"].(json.RawMessage)
	if !ok {
		t.Fatalf("tool_result = %#v, want the typed result as JSON", told["tool_result"])
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result["kind"] != "TOOL_VIEW_KIND_TERMINAL" || result["error"] != "The command failed." || result["repeats"] != "c1" {
		t.Errorf("tool_result = %v, want kind, error and repeats under their proto names", result)
	}
	if _, has := messageTold("s1", &sessionsv1.Message{Id: 6, Role: sessionsv1.Role_ROLE_USER, Text: "hi"})["tool_result"]; has {
		t.Errorf("a message with no typed result carries tool_result")
	}
}

// TestUsageAnalyticsOfAProfile verifies usage analytics breakdowns and period_days clamping to [1, 365].
func TestUsageAnalyticsOfAProfile(t *testing.T) {
	_, _, _, at := answering(t)
	_, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Usage"}, nil)
	started, _ := made["session"].(map[string]any)["started_at"].(float64)
	status, _, told := call(t, http.MethodGet, at+"/api/analytics/usage", nil, nil)
	daily, _ := told["daily"].([]any)
	totals, _ := told["totals"].(map[string]any)
	if status != http.StatusOK || told["object"] != "icebath.analytics.usage" || told["profile"] != "default" || told["period_days"] != float64(30) ||
		len(daily) != 1 || daily[0].(map[string]any)["day"] != time.Unix(int64(started), 0).Local().Format(time.DateOnly) ||
		daily[0].(map[string]any)["sessions"] != float64(1) || totals["total_sessions"] != float64(1) || totals["total_input"] != float64(0) {
		t.Fatalf("GET usage analytics returned %d %v", status, told)
	}
	for _, list := range []string{"by_model", "routes", "route_tool_calls", "call_routes", "by_task"} {
		if _, ok := told[list].([]any); !ok {
			t.Fatalf("usage analytics missing %s: %v", list, told)
		}
	}
	for asked, want := range map[string]float64{"7": 7, "0": 1, "5000": 365, "x": 30} {
		if _, _, told := call(t, http.MethodGet, at+"/api/analytics/usage?days="+asked, nil, nil); told["period_days"] != want {
			t.Fatalf("days=%s returned period_days=%v, want %v", asked, told["period_days"], want)
		}
	}
}

type readerTool struct{}

func (readerTool) Tools() []tools.Def {
	paths := func(*tools.Env, map[string]any) ([]string, bool) { return nil, false }
	return []tools.Def{
		{Name: "read_file", Toolset: "fs", Effect: tools.ReadOnly, Paths: paths,
			Schema: map[string]any{}, Handler: func(context.Context, *tools.Call) string { return "" }},
		{Name: "write_file", Toolset: "fs", Effect: tools.Mutates, Paths: paths,
			Schema: map[string]any{}, Handler: func(context.Context, *tools.Call) string { return "" }},
	}
}

func TestSubagentTouchedSortsBeforeCompacting(t *testing.T) {
	a, cfg, _, _ := answering(t)
	a.tools.Register(readerTool{})
	read, written := a.touched(cfg, []hooks.Step{
		{Tool: "read_file", Status: "ok", Input: map[string]any{"targets": map[string]any{"path": []string{"b.go", "a.go", "b.go"}}}},
		{Tool: "write_file", Status: "ok", Input: map[string]any{"targets": map[string]any{"path": []string{"z.go", "m.go", "z.go"}}}},
	})
	if !slices.Equal(read, []string{"a.go", "b.go"}) || !slices.Equal(written, []string{"m.go", "z.go"}) {
		t.Fatalf("touched() = read %v, written %v", read, written)
	}
}
