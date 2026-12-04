package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What answers the prompts of runs in the tests, keeping what it was asked
type answerer struct {
	mu    sync.Mutex
	asked []string
	// What each session is held to
	holds map[string]Hold
}

func (n *answerer) Routes() []Route { return nil }

func (n *answerer) keep(line string) {
	n.mu.Lock()
	n.asked = append(n.asked, line)
	n.mu.Unlock()
}

func (n *answerer) Approve(_ context.Context, session, id, choice string) error {
	n.keep("approve " + id + " " + choice + " in " + session)
	return nil
}

func (n *answerer) Answer(_ context.Context, session, set, question string, values []string) error {
	n.keep("answer " + set + "/" + question + " " + strings.Join(values, ",") + " in " + session)
	return nil
}

func (n *answerer) Steer(_ context.Context, session, text string) error {
	if text == "refuse me" {
		return errors.New("the session takes no guidance now")
	}
	n.keep("steer " + text + " in " + session)
	return nil
}

func (n *answerer) Main(*config.Config) (string, string) { return "acme", "a1" }

func (n *answerer) Hold(_ context.Context, session string, to Hold) error {
	if to.Model == "broken" {
		return errors.New("The provider lists no model named broken.")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.holds == nil {
		n.holds = map[string]Hold{}
	}
	n.holds[session] = to
	return nil
}

func (n *answerer) Held(session *sessionsv1.Session) Hold {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.holds[session.GetId()]
}

func (n *answerer) heard() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.asked...)
}

// The events of a run from the one after the last a program read, each as its number and what it holds, until the stream closes
func listened(t *testing.T, at, last string) ([]map[string]any, bool) {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, at, nil)
	if last != "" {
		request.Header.Set("Last-Event-ID", last)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the events of the run gave %d", response.StatusCode)
	}
	var out []map[string]any
	id, closed := "", false
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		switch line := scanner.Text(); {
		case line == ": stream closed":
			closed = true
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			var event map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
				t.Fatalf("an event holds %q: %v", line, err)
			}
			event["id"], id = id, ""
			out = append(out, event)
		}
	}
	return out, closed
}

// Waits until the run stands as wanted, and gives what it tells of itself then
func standing(t *testing.T, at, id string, wanted ...string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		status, _, told := call(t, http.MethodGet, at+"/v1/runs/"+id, nil, nil)
		if status != http.StatusOK {
			t.Fatalf("asking how the run stands gave %d %v", status, told)
		}
		for _, one := range wanted {
			if told["status"] == one {
				return told
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run never stood as %q, but as %v", wanted, told)
		}
	}
}

func TestRuns(t *testing.T) {
	a, _, agent, at := answering(t)
	prompts := &answerer{}
	a.Register(prompts)
	agent.does["Check the disk"] = []runner.Step{
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Looking.", Reasoning: "The disk first.",
			ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: `{"command":"df"}`}}}},
		{Prompted: true, Approvals: []runner.Approval{{ID: "ap-1", Command: "df", Reason: "reads the disk"}, {ID: "ap-2", Command: "du"}}},
		{Asked: true, Questions: &runner.Questions{ID: "set-1", Questions: []runner.Question{{ID: "q1", Text: "Which disk?", Choices: []string{"a", "b"}}}}},
	}
	agent.ends["Check the disk"] = runner.Reply{Text: "The disk is 42% full."}
	agent.mu.Lock()
	agent.linger = make(chan struct{})
	agent.mu.Unlock()
	// A run starts and answers at once with its id
	status, _, started := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Check the disk", "instructions": "Be brief.", "model": "helper"},
		map[string]string{"Idempotency-Key": "disk-check"})
	id, _ := started["run_id"].(string)
	if status != http.StatusAccepted || !strings.HasPrefix(id, "run_") || started["status"] != "started" || started["replayed"] != false {
		t.Fatalf("starting a run gave %d %v", status, started)
	}
	// Started again under the same key it is the same run, and another request under the key is refused
	status, headers, again := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Check the disk", "instructions": "Be brief.", "model": "helper"},
		map[string]string{"Idempotency-Key": "disk-check"})
	if status != http.StatusAccepted || again["run_id"] != id || again["replayed"] != true || headers.Get("Idempotency-Replayed") != "true" {
		t.Errorf("starting it again gave %d %v", status, again)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Something else"}, map[string]string{"Idempotency-Key": "disk-check"}); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "idempotency_key_conflict" {
		t.Errorf("another request under the key gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Hi"}, map[string]string{"Idempotency-Key": "two words"}); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_idempotency_key" {
		t.Errorf("a key with a space in it gave %d %v", status, told)
	}
	// While it waits on a person it says so, with what it waits on
	waits := standing(t, at, id, "waiting_for_approval")
	session, _ := waits["session_id"].(string)
	if waits["object"] != "icebath.run" || waits["model"] != "helper" || session == "" || len(waits["approvals"].([]any)) != 2 {
		t.Fatalf("the run tells of itself as %v", waits)
	}
	if drove := agent.runs(); len(drove) != 1 || drove[0].Session != session || drove[0].Unattended || drove[0].Instructions != "Be brief." {
		t.Fatalf("the run was driven as %+v", drove)
	}
	// Its prompts are answered, its questions too, and its reply takes guidance
	approve := func(body map[string]any) (int, map[string]any) {
		status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/approval", body, nil)
		return status, told
	}
	if status, told := approve(map[string]any{"choice": "Approve"}); status != http.StatusOK || told["resolved"] != float64(1) || told["choice"] != "once" ||
		told["object"] != "icebath.run.approval" {
		t.Errorf("approving gave %d %v", status, told)
	}
	if status, told := approve(map[string]any{"choice": "deny", "request_id": "ap-2"}); status != http.StatusOK || told["resolved"] != float64(1) {
		t.Errorf("denying one prompt by its id gave %d %v", status, told)
	}
	if status, told := approve(map[string]any{"choice": "always", "all": true}); status != http.StatusOK || told["resolved"] != float64(2) {
		t.Errorf("answering every prompt gave %d %v", status, told)
	}
	for code, body := range map[string]map[string]any{"invalid_approval_choice": {"choice": "maybe"}, "approval_not_active": {"choice": "once", "request_id": "ap-9"},
		"invalid_approval_request": {"choice": "once", "request_id": 7}} {
		if status, told := approve(body); status/100 != 4 || told["error"].(map[string]any)["code"] != code {
			t.Errorf("%v gave %d %v, want %s", body, status, told, code)
		}
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/clarify", map[string]any{"answer": "b"}, nil); status != http.StatusOK || told["question_id"] != "q1" {
		t.Errorf("answering the question gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/steer", map[string]any{"message": "Only the root disk."}, nil); status != http.StatusOK ||
		told["accepted"] != true || told["object"] != "icebath.run.steer" {
		t.Errorf("steering gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/steer", map[string]any{"text": "  "}, nil); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_steer_input" {
		t.Errorf("steering with nothing gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/steer", map[string]any{"input": "refuse me"}, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "steer_not_accepted" {
		t.Errorf("guidance the session refused gave %d %v", status, told)
	}
	want := []string{"approve ap-1 once in " + session, "approve ap-2 deny in " + session, "approve ap-1 always in " + session, "approve ap-2 always in " + session,
		"answer set-1/q1 b in " + session, "steer Only the root disk. in " + session}
	if heard := prompts.heard(); strings.Join(heard, " | ") != strings.Join(want, " | ") {
		t.Errorf("the agent was asked %q", heard)
	}
	// What it does is read as it happens, and it ends once the agent answered
	read := make(chan []map[string]any, 1)
	go func() {
		events, _ := listened(t, at+"/v1/runs/"+id+"/events", "")
		read <- events
	}()
	time.Sleep(100 * time.Millisecond)
	close(agent.linger)
	agent.mu.Lock()
	agent.linger = nil
	agent.mu.Unlock()
	events := <-read
	var names []string
	for i, event := range events {
		names = append(names, event["event"].(string))
		if event["seq"] != float64(i) || event["id"] != strings.TrimSuffix(strings.TrimSuffix(jsonNumber(i), ".0"), "") || event["run_id"] != id {
			t.Errorf("event %d is %v", i, event)
		}
	}
	order := "run.queued run.started reasoning.available message.interim tool.started approval.request clarify.request approval.responded approval.responded " +
		"approval.responded clarify.responded run.steered run.completed"
	if strings.Join(names, " ") != order {
		t.Fatalf("the run told %q", names)
	}
	last := events[len(events)-1]
	if last["output"] != "The disk is 42% full." || last["completed"] != true || last["usage"].(map[string]any)["total_tokens"] != float64(18) {
		t.Errorf("the run ended as %v", last)
	}
	// A program that comes back reads what followed the last event it read, and a run that ended tells how it ended
	later, closed := listened(t, at+"/v1/runs/"+id+"/events", "10")
	if len(later) != 2 || later[0]["event"] != "run.steered" || later[0]["seq"] != float64(11) || !closed {
		t.Errorf("coming back after event 10 read %v, closed %v", later, closed)
	}
	done := standing(t, at, id, "completed")
	if done["output"] != "The disk is 42% full." || done["completed"] != true || done["last_event"] != "run.completed" {
		t.Errorf("the run that ended tells of itself as %v", done)
	}
	for _, path := range []string{"/approval", "/steer", "/clarify"} {
		if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+path, map[string]any{"choice": "once", "text": "x", "answer": "x"}, nil); status != http.StatusConflict ||
			told["error"].(map[string]any)["code"] != "run_not_active" {
			t.Errorf("%s of a run that ended gave %d %v", path, status, told)
		}
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/stop", nil, nil); status != http.StatusOK || told["status"] != "completed" {
		t.Errorf("stopping a run that ended gave %d %v", status, told)
	}
	// A run this icebath no longer follows is told from what the profile keeps of its runs
	a.mu.Lock()
	delete(a.live, id)
	a.mu.Unlock()
	kept := standing(t, at, id, "completed")
	if _, measured := kept["usage"]; kept["output"] != "The disk is 42% full." || kept["session_id"] != session || measured {
		t.Errorf("a run told from the records is %v", kept)
	}
	if status, _, told := call(t, http.MethodGet, at+"/v1/runs/run_nothing", nil, nil); status != http.StatusNotFound || told["error"].(map[string]any)["code"] != "run_not_found" {
		t.Errorf("a run that is not there gave %d %v", status, told)
	}
	// A run goes on in the session a program names, and stops when it is told to
	agent.mu.Lock()
	agent.hold = make(chan struct{})
	agent.mu.Unlock()
	_, _, next := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": []any{map[string]any{"role": "user", "content": "And the memory?"}}, "session_id": session}, nil)
	slow := next["run_id"].(string)
	for deadline := time.Now().Add(10 * time.Second); len(agent.runs()) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second run never reached the agent")
		}
	}
	if drove := agent.runs(); drove[1].Session != session || drove[1].Text != "And the memory?" {
		t.Errorf("the run in a named session was driven as %+v", drove[1])
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+slow+"/stop", nil, nil); status != http.StatusOK || told["status"] != "stopping" {
		t.Errorf("stopping gave %d %v", status, told)
	}
	if stopped := standing(t, at, slow, "cancelled"); stopped["interrupted"] != true || stopped["completed"] != false {
		t.Errorf("the stopped run tells of itself as %v", stopped)
	}
	// No run stays of unknown fate: one that ended is told as it ended, and one that goes on is not lost
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+slow+"/resolve-unknown", map[string]any{}, nil); status != http.StatusOK ||
		told["status"] != "cancelled" || told["resolved"] != true {
		t.Errorf("settling a run that ended gave %d %v", status, told)
	}
	// What was said before can be told with the run, which then starts a session that begins with it
	agent.mu.Lock()
	agent.hold = nil
	agent.mu.Unlock()
	_, _, told := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "And now?", "session_id": session,
		"conversation_history": []any{map[string]any{"role": "user", "content": "Earlier"}, map[string]any{"role": "assistant", "content": "Indeed."}}}, nil)
	fresh := standing(t, at, told["run_id"].(string), "completed")
	if fresh["session_id"] == session || fresh["output"] != "You said: And now?" {
		t.Errorf("a run that tells what was said before ended as %v", fresh)
	}
	// A run another icebath of this computer answers is told as going on, stopped by asking that icebath, and answered there alone
	other := filepath.Join(a.config.ProfileDir("default"), "runs", "live")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	record, _ := json.Marshal(runner.Record{ID: "elsewhere1", Source: Source, Profile: "default", State: "running", Session: session, Started: time.Now(), PID: 1})
	os.WriteFile(filepath.Join(other, "elsewhere1.json"), record, 0o600)
	held, free, err := fsx.TryLock(filepath.Join(other, "elsewhere1.lock"))
	if err != nil || !free {
		t.Fatalf("the lock of the other icebath's run could not be taken: %v", err)
	}
	if going := standing(t, at, "run_elsewhere1", "running"); going["session_id"] != session {
		t.Errorf("a run of another icebath is told as %v", going)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/run_elsewhere1/steer", map[string]any{"text": "Faster"}, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "run_elsewhere" {
		t.Errorf("steering a run of another icebath gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/run_elsewhere1/resolve-unknown", nil, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "run_not_unknown" {
		t.Errorf("settling a run that goes on gave %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/run_elsewhere1/stop", nil, nil); status != http.StatusOK || told["status"] != "stopping" {
		t.Errorf("stopping a run of another icebath gave %d %v", status, told)
	}
	if asked, err := os.ReadFile(filepath.Join(other, "elsewhere1.stop")); err != nil || len(asked) == 0 {
		t.Errorf("the other icebath was not asked to stop its run: %q, %v", asked, err)
	}
	// Once that icebath is gone with the run not ended, the run is kept as one that was cut short, told with the stop that was asked of it
	// and with its end that nobody saw
	held()
	if lost := standing(t, at, "run_elsewhere1", "cancelled"); lost["interrupted"] != true || !strings.HasPrefix(lost["error"].(string), "You stopped the run. ") ||
		!strings.Contains(lost["error"].(string), "exited before the run finished") {
		t.Errorf("a run whose icebath ended first is told as %v", lost)
	}
	if status, _, _ := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Hi", "session_id": "no-such-session"}, nil); status != http.StatusNotFound {
		t.Errorf("a run in a session that is not there gave %d", status)
	}
	if status, _, _ := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"instructions": "Be brief."}, nil); status != http.StatusBadRequest {
		t.Errorf("a run with nothing to answer gave %d", status)
	}
}

// The number as an id of an event writes it
func jsonNumber(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}
