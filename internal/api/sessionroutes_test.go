package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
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
	if drove := agent.runs(); len(drove) != 1 || drove[0].Session != id || drove[0].Text != "Where to?" || drove[0].Instructions != "Be brief." || !drove[0].Unattended {
		t.Fatalf("the agent was asked %+v", drove)
	}
	status, _, listed := call(t, http.MethodGet, at+"/api/sessions/"+id+"/messages", nil, nil)
	messages, _ := listed["data"].([]any)
	if status != http.StatusOK || listed["session_id"] != id || len(messages) != 2 || messages[0].(map[string]any)["role"] != "user" ||
		messages[1].(map[string]any)["content"] != "You said: Where to?" || listed["pagination"].(map[string]any)["total"] != float64(2) {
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
		{http.MethodPost, "/api/sessions/" + branched + "/chat"}, {http.MethodDelete, "/api/sessions/nothing-of-the-kind"}} {
		if status, _, told := call(t, request[0], at+request[1], map[string]any{"message": "Hi"}, nil); status != http.StatusNotFound ||
			told["error"].(map[string]any)["code"] != "session_not_found" {
			t.Errorf("%s %s gave %d %v", request[0], request[1], status, told)
		}
	}
	if status, _, told := call(t, http.MethodPost, at+"/api/sessions/"+id+"/chat", map[string]any{"message": ""}, nil); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_message" {
		t.Errorf("answering nothing gave %d %v", status, told)
	}
}
