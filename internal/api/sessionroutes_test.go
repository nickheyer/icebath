package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestSessionsOfAProfile(t *testing.T) {
	a, cfg, agent, at := answering(t)
	holder := &answerer{}
	a.Register(holder)
	one := func(got map[string]any) map[string]any {
		t.Helper()
		session, _ := got["session"].(map[string]any)
		if got["object"] != "icebath.session" || session == nil {
			t.Fatalf("a session is answered as %v", got)
		}
		return session
	}
	// A program makes a session, has the agent answer in it, and reads what was said
	status, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Trip plans"}, nil)
	session := one(made)
	id, _ := session["id"].(string)
	if status != http.StatusCreated || id == "" || session["title"] != "Trip plans" || session["source"] != Source || session["message_count"] != float64(0) {
		t.Fatalf("making a session gave %d %v", status, session)
	}
	status, headers, said := call(t, http.MethodPost, at+"/api/sessions/"+id+"/chat", map[string]any{"message": "Where to?", "system_message": "Be brief."}, nil)
	if status != http.StatusOK || said["object"] != "icebath.session.chat.completion" || said["status"] != "completed" || said["session_id"] != id ||
		said["message"].(map[string]any)["content"] != "You said: Where to?" || said["usage"].(map[string]any)["total_tokens"] != float64(18) ||
		headers.Get("X-Icebath-Session-Id") != id {
		t.Fatalf("answering in the session gave %d %v", status, said)
	}
	// The message is admitted for the API client, here with no key id, as the routes are served without the server's key check
	if drove := agent.runs(); len(drove) != 1 || drove[0].Session != id || drove[0].Text != "Where to?" || drove[0].Instructions != "Be brief." || !drove[0].Unattended ||
		drove[0].Principal != authority.PrincipalAPI.With("") {
		t.Fatalf("the agent was asked %+v", drove)
	}
	status, _, listed := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages", nil, nil)
	messages, _ := listed["data"].([]any)
	if status != http.StatusOK || listed["session_id"] != id || len(messages) != 2 || messages[0].(map[string]any)["role"] != "user" ||
		messages[1].(map[string]any)["content"] != "You said: Where to?" || listed["pagination"].(map[string]any)["returned"] != float64(2) {
		t.Fatalf("the messages of the session are %d %v", status, listed)
	}
	if _, _, page := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages?limit=1&order=desc", nil, nil); len(page["data"].([]any)) != 1 ||
		page["data"].([]any)[0].(map[string]any)["role"] != "assistant" || page["pagination"].(map[string]any)["has_more"] != true {
		t.Errorf("the newest message alone is %v", page)
	}
	// A program names the session it makes when it wants, and says what the agent is told in it for every answer
	status, _, made = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"session_id": "trip-2", "title": "Trip plans", "system_prompt": "Answer in French.",
		"directory": "/tmp/trips"}, nil)
	if own := one(made); status != http.StatusCreated || own["id"] != "trip-2" || own["title"] != "Trip plans #2" || own["has_system_prompt"] != true ||
		own["directory"] != "/tmp/trips" {
		t.Fatalf("a session under an id of the program's own is %d %v", status, own)
	}
	if session["has_system_prompt"] != false {
		t.Errorf("a session nobody told the agent anything for says %v", session)
	}
	call(t, http.MethodPost, at+"/api/sessions/trip-2/chat", map[string]any{"message": "Bonjour"}, nil)
	call(t, http.MethodPost, at+"/api/sessions/trip-2/chat", map[string]any{"message": "Hello", "instructions": "Answer in English."}, nil)
	call(t, http.MethodPatch, at+"/api/sessions/trip-2", map[string]any{"system_prompt": nil}, nil)
	call(t, http.MethodPost, at+"/api/sessions/trip-2/chat", map[string]any{"message": "Hi"}, nil)
	if drove := agent.runs(); len(drove) != 4 || drove[1].Session != "trip-2" || drove[1].Instructions != "Answer in French." ||
		drove[2].Instructions != "Answer in English." || drove[3].Instructions != "" {
		t.Errorf("the agent was told %q, %q and %q in the session", drove[1].Instructions, drove[2].Instructions, drove[3].Instructions)
	}
	for what, wanted := range map[string]struct {
		body   map[string]any
		status int
		code   string
	}{"an id that is taken": {map[string]any{"id": "trip-2"}, http.StatusConflict, "session_exists"},
		"an id that names a file elsewhere": {map[string]any{"id": "../trip"}, http.StatusBadRequest, "invalid_session_id"},
		"an id that is no word":             {map[string]any{"id": 7}, http.StatusBadRequest, "invalid_session_id"},
		"a prompt that is no text":          {map[string]any{"system_prompt": []string{"x"}}, http.StatusBadRequest, "invalid_system_prompt"},
		"a title too long to keep":          {map[string]any{"title": strings.Repeat("t", 2000)}, http.StatusBadRequest, "invalid_title"}} {
		if status, _, told := call(t, http.MethodPost, at+"/api/sessions", wanted.body, nil); status != wanted.status ||
			told["error"].(map[string]any)["code"] != wanted.code {
			t.Errorf("%s gave %d %v", what, status, told)
		}
	}
	if status, _, _ := call(t, http.MethodDelete, at+"/api/sessions/trip-2", nil, nil); status != http.StatusOK {
		t.Errorf("deleting the named session gave %d", status)
	}
	// The sessions of the one a program talks for are found by the key it sends for them, however they were made
	call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "For Ada")}, map[string]string{"X-Icebath-Session-Key": "ada"})
	_, _, made = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Ada's notes"}, map[string]string{"X-Icebath-Session-Key": "ada"})
	notes := one(made)
	_, _, hers := call(t, http.MethodGet, at+"/api/sessions?user_id=ada", nil, nil)
	if found := hers["data"].([]any); len(found) != 2 || notes["user_id"] != "ada" || found[0].(map[string]any)["user_id"] != "ada" {
		t.Errorf("the sessions of the one the key names are %v", hers)
	}
	for _, found := range hers["data"].([]any) {
		call(t, http.MethodDelete, at+"/api/sessions/"+found.(map[string]any)["id"].(string), nil, nil)
	}
	// It is told as it stands, and what a program may change of it is changed
	_, _, got := call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["message_count"] != float64(2) || now["input_tokens"] != float64(11) || now["pinned"] != false {
		t.Errorf("the session stands as %v", now)
	}
	status, _, got = call(t, http.MethodPatch, at+"/api/sessions/"+id, map[string]any{"title": "Trip to Rome", "pinned": true}, nil)
	if now := one(got); status != http.StatusOK || now["title"] != "Trip to Rome" || now["pinned"] != true {
		t.Errorf("changing the session gave %d %v", status, now)
	}
	for _, unread := range []bool{true, false} {
		status, _, got = call(t, http.MethodPatch, at+"/api/sessions/"+id, map[string]any{"unread": unread}, nil)
		if now := one(got); status != http.StatusOK || now["unread"] != unread {
			t.Errorf("marking the session unread %v gave %d %v", unread, status, now)
		}
	}
	for what, body := range map[string]map[string]any{"a field nobody changes": {"source": "elsewhere"}, "a flag that is none": {"pinned": "yes"},
		"a title that says nothing": {"title": "  "}} {
		if status, _, told := call(t, http.MethodPatch, at+"/api/sessions/"+id, body, nil); status != http.StatusBadRequest {
			t.Errorf("%s gave %d %v", what, status, told)
		}
	}
	// It is listed among the sessions of the profile, and a branch of it holds what was said so far
	status, _, got = call(t, http.MethodPost, at+"/api/sessions/"+id+"/fork", map[string]any{"title": "Trip to Paris"}, nil)
	branch := one(got)
	branched, _ := branch["id"].(string)
	if status != http.StatusCreated || branched == "" || branched == id || branch["title"] != "Trip to Paris" || branch["message_count"] != float64(2) ||
		branch["parent_session_id"] != id {
		t.Fatalf("branching gave %d %v", status, branch)
	}
	_, _, all := call(t, http.MethodGet, at+"/api/sessions?limit=10", nil, nil)
	var titles []string
	for _, listed := range all["data"].([]any) {
		titles = append(titles, listed.(map[string]any)["title"].(string))
	}
	if all["object"] != "list" || all["limit"] != float64(10) || len(titles) != 2 || !strings.Contains(strings.Join(titles, ","), "Trip to Rome") ||
		!strings.Contains(strings.Join(titles, ","), "Trip to Paris") {
		t.Errorf("the sessions of the profile are %v", all)
	}
	if _, _, pinned := call(t, http.MethodGet, at+"/api/sessions?title=Trip+to+Rome", nil, nil); len(pinned["data"].([]any)) != 1 {
		t.Errorf("the session of a title is %v", pinned)
	}
	// The agent answers in it as it writes too, telling what it does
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
			t.Errorf("the answer ended as %v", data)
		}
	}
	want := "run.started message.started assistant.commentary tool.started tool.completed assistant.delta assistant.delta assistant.completed run.completed done"
	if strings.Join(names, " ") != want || text != "In May." {
		t.Errorf("the stream wrote %q as %q", text, names)
	}
	// A session is held to a model the profile lets programs pick: a name of the profile's own, or any model once the profile says so
	lock := func(body map[string]any) (int, map[string]any) {
		status, _, told := call(t, http.MethodPost, at+"/api/sessions/"+id+"/model", body, nil)
		return status, told
	}
	if status, told := lock(map[string]any{"model": "big", "provider": "acme"}); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "model_lock_unavailable" {
		t.Errorf("holding the session to a model no program may pick gave %d %v", status, told)
	}
	if status, told := lock(map[string]any{}); status != http.StatusBadRequest || told["error"].(map[string]any)["code"] != "missing_model" {
		t.Errorf("holding the session to no model gave %d %v", status, told)
	}
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{apiconfig.RouteProvider: "acme", apiconfig.RouteModel: "a-mini"}}); err != nil {
		t.Fatal(err)
	}
	status, locked := lock(map[string]any{"model": "fast"})
	if runtime := locked["runtime"].(map[string]any); status != http.StatusOK || locked["object"] != "icebath.session.model_lock" ||
		runtime["model"] != "a-mini" || runtime["provider"] != "acme" || runtime["route_source"] != "model_route" {
		t.Errorf("holding the session to a name of the profile's own gave %d %v", status, locked)
	}
	_, _, got = call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["model"] != "a-mini" || now["provider"] != "acme" || now["has_model_config"] != true {
		t.Errorf("the session held to a model stands as %v", now)
	}
	if err := cfg.Set(apiconfig.DirectModels, true); err != nil {
		t.Fatal(err)
	}
	if status, locked := lock(map[string]any{"model": "big", "provider": "acme"}); status != http.StatusOK ||
		locked["runtime"].(map[string]any)["model"] != "big" || locked["runtime"].(map[string]any)["route_source"] != "request" {
		t.Errorf("holding the session to any model gave %d %v", status, locked)
	}
	// The name the agent goes by lets go of the hold, and a session can be made held to a model
	if status, locked := lock(map[string]any{"model": "icebath-agent"}); status != http.StatusOK || locked["runtime"].(map[string]any)["route_source"] != "global" {
		t.Errorf("letting go of the hold gave %d %v", status, locked)
	}
	_, _, got = call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["model"] == "big" || now["has_model_config"] != false {
		t.Errorf("the session let go of stands as %v", now)
	}
	if status, told := lock(map[string]any{"model": "broken"}); status != http.StatusConflict ||
		!strings.Contains(told["error"].(map[string]any)["message"].(string), "lists no model named broken") {
		t.Errorf("a model the agent can't hold the session to gave %d %v", status, told)
	}
	if held := holder.holds[id]; held != (Hold{}) {
		t.Errorf("the session let go of is held to %+v", held)
	}
	// A hold says how hard the model thinks and how fast it answers too, over what the name of the model stands for
	if status, locked := lock(map[string]any{"model": "fast", "model_options": map[string]any{"reasoning": map[string]any{"effort": "High"}, "fast": true}}); status != http.StatusOK ||
		locked["runtime"].(map[string]any)["reasoning_effort"] != "high" || locked["runtime"].(map[string]any)["service_tier"] != "fast" {
		t.Errorf("a hold with an effort and a speed gave %d %v", status, locked)
	}
	if held := holder.holds[id]; held != (Hold{Provider: "acme", Model: "a-mini", Effort: "high", Speed: "fast"}) {
		t.Errorf("the session is held to %+v", held)
	}
	_, _, got = call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
	if now := one(got); now["reasoning_effort"] != "high" || now["service_tier"] != "fast" || now["model"] != "a-mini" {
		t.Errorf("the session held to an effort and a speed stands as %v", now)
	}
	if status, told := lock(map[string]any{"model": "fast", "reasoning_effort": "enormous"}); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_reasoning_effort" {
		t.Errorf("a hold to an effort nobody may choose gave %d %v", status, told)
	}
	lock(map[string]any{"model": "icebath-agent"})
	status, _, got = call(t, http.MethodPost, at+"/api/sessions", map[string]any{"model": "fast"}, nil)
	if held := one(got); status != http.StatusCreated || held["model"] != "a-mini" || held["provider"] != "acme" {
		t.Errorf("a session made held to a model is %d %v", status, held)
	}
	call(t, http.MethodDelete, at+"/api/sessions/"+one(got)["id"].(string), nil, nil)
	status, _, gone := call(t, http.MethodDelete, at+"/api/sessions/"+branched, nil, nil)
	if status != http.StatusOK || gone["object"] != "icebath.session.deleted" || gone["deleted"] != true || gone["id"] != branched {
		t.Errorf("deleting the branch gave %d %v", status, gone)
	}
	for _, request := range [][2]string{{http.MethodGet, "/api/sessions/" + branched}, {http.MethodGet, "/api/sessions/" + branched + "/messages"},
		{http.MethodPost, "/api/sessions/" + branched + "/chat"}} {
		if status, _, told := call(t, request[0], at+request[1], map[string]any{"message": "Hi"}, nil); status != http.StatusNotFound ||
			told["error"].(map[string]any)["code"] != "session_not_found" {
			t.Errorf("%s %s gave %d %v", request[0], request[1], status, told)
		}
	}
	// A delete of a session the store does not have is done already (upstream delete_session_endpoint)
	if status, _, told := call(t, http.MethodDelete, at+"/api/sessions/nothing-of-the-kind", nil, nil); status != http.StatusOK ||
		told["already_absent"] != true || told["deleted"] != false {
		t.Errorf("deleting a session nobody has gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/api/sessions/"+id+"/chat", map[string]any{"message": ""}, nil); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_message" {
		t.Errorf("answering nothing gave %d %v", status, told)
	}
}

// A change a program makes to a session is receipted: the same change sent again under its request id answers from its receipt and moves
// no revision, a change under a revision the session moved past is refused with revision_conflict, and a delete sent again after the
// session went answers the ids its receipt holds (upstream _mutate_session_request and delete_session_endpoint)
func TestSessionChangesAreReceipted(t *testing.T) {
	_, _, _, at := answering(t)
	_, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": "Receipts"}, nil)
	id, _ := made["session"].(map[string]any)["id"].(string)
	revision := func() float64 {
		t.Helper()
		_, _, got := call(t, http.MethodGet, at+"/api/sessions/"+id, nil, nil)
		n, ok := got["session"].(map[string]any)["runtime_revision"].(float64)
		if !ok {
			t.Fatalf("the session is told without its runtime revision: %v", got)
		}
		return n
	}
	before := revision()
	change := map[string]any{"title": "Renamed", "pinned": true, "request_id": "patch-1", "expected_revision": before}
	status, _, got := call(t, http.MethodPatch, at+"/api/sessions/"+id, change, nil)
	if now := got["session"].(map[string]any); status != http.StatusOK || now["title"] != "Renamed" || now["pinned"] != true {
		t.Fatalf("the receipted change gave %d %v", status, got)
	}
	after := revision()
	if after <= before {
		t.Fatalf("the change left the revision at %v from %v", after, before)
	}
	if status, _, got := call(t, http.MethodPatch, at+"/api/sessions/"+id, change, nil); status != http.StatusOK || revision() != after {
		t.Fatalf("the same change sent again gave %d %v and moved the revision to %v from %v", status, got, revision(), after)
	}
	stale := map[string]any{"pinned": false, "request_id": "patch-2", "expected_revision": before}
	if status, _, told := call(t, http.MethodPatch, at+"/api/sessions/"+id, stale, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "revision_conflict" {
		t.Fatalf("a change under a revision the session moved past gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPatch, at+"/api/sessions/"+id, map[string]any{"pinned": false, "expected_revision": -1}, nil); status !=
		http.StatusBadRequest || told["error"].(map[string]any)["field"] != "expected_revision" {
		t.Fatalf("a revision below 0 gave %d %v", status, told)
	}
	status, _, gone := call(t, http.MethodDelete, at+"/api/sessions/"+id+"?request_id=delete-1", nil, nil)
	if ids, _ := gone["sessions"].([]any); status != http.StatusOK || gone["deleted"] != true || len(ids) != 1 || ids[0] != id {
		t.Fatalf("the receipted delete gave %d %v", status, gone)
	}
	status, _, again := call(t, http.MethodDelete, at+"/api/sessions/"+id+"?request_id=delete-1", nil, nil)
	if ids, _ := again["sessions"].([]any); status != http.StatusOK || len(ids) != 1 || ids[0] != id {
		t.Fatalf("the delete sent again after the session went gave %d %v, want the ids of its receipt", status, again)
	}
	for _, query := range []string{"", "?request_id=delete-2"} {
		if status, _, told := call(t, http.MethodDelete, at+"/api/sessions/"+id+query, nil, nil); status != http.StatusOK ||
			told["already_absent"] != true {
			t.Errorf("a delete%s of the gone session with no receipt gave %d %v, want it already absent", query, status, told)
		}
	}
}

// A program reads a session a page at a time: the prompts of its timeline, the page that starts at one of them, one message whole, and
// the stored transcript, polled forward from its cursor (upstream get_session_timeline, get_session_messages_around, get_session_message,
// session.transcript)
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
		t.Fatalf("the timeline is %d %v", status, timeline)
	}
	row := strconv.FormatFloat(entries[1].(map[string]any)["row_id"].(float64), 'f', -1, 64)
	status, _, around := call(t, http.MethodGet, at+"/api/sessions/"+id+"/prompts/"+row+"/page", nil, nil)
	data, _ := around["data"].([]any)
	if status != http.StatusOK || len(data) != 2 || data[0].(map[string]any)["content"] != "Second" ||
		around["pagination"].(map[string]any)["has_older"] != true {
		t.Fatalf("the page of the second prompt is %d %v", status, around)
	}
	reply := strconv.FormatFloat(data[1].(map[string]any)["id"].(float64), 'f', -1, 64)
	if status, _, one := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages/"+reply, nil, nil); status != http.StatusOK ||
		one["message"].(map[string]any)["content"] != "You said: Second" {
		t.Fatalf("the reply read whole is %d %v", status, one)
	}
	for _, path := range []string{"/messages/999999", "/prompts/999999/page"} {
		if status, _, told := call(t, http.MethodGet, at+"/api/sessions/"+id+path, nil, nil); status != http.StatusNotFound {
			t.Errorf("%s gave %d %v", path, status, told)
		}
	}
	status, _, first := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript?limit=2", nil, nil)
	rows, _ := first["rows"].([]any)
	if status != http.StatusOK || len(rows) != 2 || rows[0].(map[string]any)["content"] != "First" || rows[0].(map[string]any)["row_kind"] !=
		"message" || first["reset"] != true || first["next_cursor"] == nil {
		t.Fatalf("the first page of the stored transcript is %d %v", status, first)
	}
	cursor, _ := first["next_cursor"].(string)
	status, _, next := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript?limit=2&cursor="+cursor, nil, nil)
	if rows, _ := next["rows"].([]any); status != http.StatusOK || len(rows) != 2 || rows[0].(map[string]any)["content"] != "Second" ||
		next["reset"] != false {
		t.Fatalf("the page polled from the cursor is %d %v", status, next)
	}
	for _, query := range []string{"?order=sideways", "?limit=0", "?limit=501", "?cursor=nonsense"} {
		if status, _, told := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript"+query, nil, nil); status != http.StatusBadRequest {
			t.Errorf("the transcript read %s gave %d %v", query, status, told)
		}
	}
	if _, _, told := call(t, http.MethodGet, at+"/api/sessions/"+id+"/transcript?order=sideways", nil, nil); told["error"].(map[string]any)["detail"] !=
		"order must be one of: oldest, latest" {
		t.Errorf("an order of neither kind is told %v", told)
	}
}

// The stored transcript shows each image by its type and keeps its bytes only when inline_images asks, while the message read whole
// carries them, and a compaction row names the count of messages it summarized (upstream session.transcript inline_images,
// session_transcript_rows compacted_messages)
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
			t.Fatalf("the transcript read%s is %d %v", tc.query, status, page)
		}
		media, _ := rows[0].(map[string]any)["media"].([]any)
		if len(media) != 1 || media[0].(map[string]any)["mime_type"] != "image/png" || media[0].(map[string]any)["url"] != tc.want {
			t.Errorf("the transcript read%s tells the image as %v, want the url %v", tc.query, media, tc.want)
		}
		message := strconv.FormatFloat(rows[0].(map[string]any)["id"].(float64), 'f', -1, 64)
		_, _, whole := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages/"+message, nil, nil)
		if kept, _ := whole["message"].(map[string]any)["media"].([]any); len(kept) != 1 || kept[0].(map[string]any)["url"] != url {
			t.Errorf("the message read whole tells the image as %v", kept)
		}
	}
	if told := messageTold(id, &sessionsv1.Message{Id: 9, Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Shipped it.", Display: "compaction",
		CompactedMessages: 12}); told["compacted_messages"] != int32(12) {
		t.Errorf("a compaction row is told as %v", told)
	}
	if _, told := messageTold(id, &sessionsv1.Message{Id: 10, Role: sessionsv1.Role_ROLE_USER, Text: "plain"})["compacted_messages"]; told {
		t.Error("a message that is no compaction row is told with a compacted count")
	}
}

// A message the store read cut short is told with content_truncated and the size of its whole content in bytes and characters, and a
// whole message is told with none of the three (upstream TranscriptRow.as_wire_row)
func TestMessageToldSaysAContentCutShort(t *testing.T) {
	cut := messageTold("s1", &sessionsv1.Message{Id: 3, Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", ToolName: "terminal",
		Text: "the first part", Truncated: true, ContentBytes: 5000, ContentChars: 4200})
	if cut["content_truncated"] != true || cut["content_bytes"] != int64(5000) || cut["content_chars"] != int64(4200) ||
		cut["content"] != "the first part" || cut["tool_call_id"] != "c1" {
		t.Fatalf("a message cut short is told as %v", cut)
	}
	whole := messageTold("s1", &sessionsv1.Message{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "all of it", ContentBytes: 9, ContentChars: 9})
	for _, key := range []string{"content_truncated", "content_bytes", "content_chars"} {
		if _, told := whole[key]; told {
			t.Errorf("a whole message is told with %s: %v", key, whole)
		}
	}
	if whole["content"] != "all of it" || whole["role"] != "assistant" {
		t.Errorf("a whole message is told as %v", whole)
	}
}

// A program reads what the sessions of the profile used over the last days, each list under its name, and the days it asks for are kept
// between 1 and 365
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
		t.Fatalf("the usage of the profile is %d %v", status, told)
	}
	for _, list := range []string{"by_model", "routes", "route_tool_calls", "call_routes", "by_task"} {
		if _, ok := told[list].([]any); !ok {
			t.Fatalf("the usage has no list %s: %v", list, told)
		}
	}
	for asked, want := range map[string]float64{"7": 7, "0": 1, "5000": 365, "x": 30} {
		if _, _, told := call(t, http.MethodGet, at+"/api/analytics/usage?days="+asked, nil, nil); told["period_days"] != want {
			t.Fatalf("days=%s read %v days, want %v", asked, told["period_days"], want)
		}
	}
}
