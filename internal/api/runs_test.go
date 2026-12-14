package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// answerer mocks the Agent interface for run control and session model lock tests.
type answerer struct {
	mu    sync.Mutex
	asked []string
	// Per-session model overrides keyed by session ID.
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
		return errors.New("session is not accepting steering")
	}
	n.keep("steer " + text + " in " + session)
	return nil
}

func (n *answerer) Main(*config.Config) (string, string) { return "acme", "a1" }

func (n *answerer) Hold(_ context.Context, session string, to Hold) error {
	if to.Model == "broken" {
		return errors.New("Provider has no model named broken.")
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

// listened consumes run SSE events starting after last until the stream closes.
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
		t.Fatalf("GET run events returned %d", response.StatusCode)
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
				t.Fatalf("invalid event JSON %q: %v", line, err)
			}
			event["id"], id = id, ""
			out = append(out, event)
		}
	}
	return out, closed
}

// standing polls GET /v1/runs/{id} until status matches one of wanted.
func standing(t *testing.T, at, id string, wanted ...string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		status, _, told := call(t, http.MethodGet, at+"/v1/runs/"+id, nil, nil)
		if status != http.StatusOK {
			t.Fatalf("GET run status returned %d %v", status, told)
		}
		for _, one := range wanted {
			if told["status"] == one {
				return told
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for status %q, got %v", wanted, told)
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
	// Start an async run and verify the immediate 202 Accepted response.
	status, _, started := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Check the disk", "instructions": "Be brief.", "model": "helper"},
		map[string]string{"Idempotency-Key": "disk-check"})
	id, _ := started["run_id"].(string)
	initialStatus, _ := started["status"].(string)
	if status != http.StatusAccepted || !strings.HasPrefix(id, "run_") ||
		!slices.Contains([]string{runQueued, runRunning, runWaiting}, initialStatus) || started["replayed"] != false {
		t.Fatalf("POST /v1/runs returned %d %v", status, started)
	}
	// Idempotency-Key replays the same run_id for matching payloads and rejects mismatched payloads.
	status, headers, again := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Check the disk", "instructions": "Be brief.", "model": "helper"},
		map[string]string{"Idempotency-Key": "disk-check"})
	if status != http.StatusAccepted || again["run_id"] != id || again["replayed"] != true || headers.Get("Idempotency-Replayed") != "true" {
		t.Errorf("replayed POST /v1/runs returned %d %v", status, again)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Something else"}, map[string]string{"Idempotency-Key": "disk-check"}); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "idempotency_key_conflict" {
		t.Errorf("conflicting Idempotency-Key returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Hi"}, map[string]string{"Idempotency-Key": "two words"}); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_idempotency_key" {
		t.Errorf("whitespace Idempotency-Key returned %d %v", status, told)
	}
	// Verify pending approvals appear in run status.
	waits := standing(t, at, id, "waiting_for_approval")
	session, _ := waits["session_id"].(string)
	if waits["object"] != "icebath.run" || waits["model"] != "helper" || session == "" || len(waits["approvals"].([]any)) != 2 {
		t.Fatalf("unexpected waiting run status: %v", waits)
	}
	if drove := agent.runs(); len(drove) != 1 || drove[0].Session != session || drove[0].Unattended || drove[0].Instructions != "Be brief." ||
		drove[0].Model != "helper" {
		t.Fatalf("unexpected agent request: %+v", drove)
	}
	// Resolve approvals, clarification questions, and steering input.
	approve := func(body map[string]any) (int, map[string]any) {
		status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/approval", body, nil)
		return status, told
	}
	if status, told := approve(map[string]any{"choice": "Approve"}); status != http.StatusOK || told["resolved"] != float64(1) || told["choice"] != "once" ||
		told["object"] != "icebath.run.approval" {
		t.Errorf("approval returned %d %v", status, told)
	}
	if status, told := approve(map[string]any{"choice": "deny", "request_id": "ap-2"}); status != http.StatusOK || told["resolved"] != float64(1) {
		t.Errorf("targeted denial returned %d %v", status, told)
	}
	if status, told := approve(map[string]any{"choice": "always", "all": true}); status != http.StatusOK || told["resolved"] != float64(2) {
		t.Errorf("approve-all returned %d %v", status, told)
	}
	for code, body := range map[string]map[string]any{"invalid_approval_choice": {"choice": "maybe"}, "approval_not_active": {"choice": "once", "request_id": "ap-9"},
		"invalid_approval_request": {"choice": "once", "request_id": 7}} {
		if status, told := approve(body); status/100 != 4 || told["error"].(map[string]any)["code"] != code {
			t.Errorf("%v returned %d %v, want code %s", body, status, told, code)
		}
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/clarify", map[string]any{"answer": "b"}, nil); status != http.StatusOK || told["question_id"] != "q1" {
		t.Errorf("clarify returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/steer", map[string]any{"message": "Only the root disk."}, nil); status != http.StatusOK ||
		told["accepted"] != true || told["object"] != "icebath.run.steer" {
		t.Errorf("steer returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/steer", map[string]any{"text": "  "}, nil); status != http.StatusBadRequest ||
		told["error"].(map[string]any)["code"] != "invalid_steer_input" {
		t.Errorf("empty steer returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/steer", map[string]any{"input": "refuse me"}, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "steer_not_accepted" {
		t.Errorf("rejected steer returned %d %v", status, told)
	}
	want := []string{"approve ap-1 once in " + session, "approve ap-2 deny in " + session, "approve ap-1 always in " + session, "approve ap-2 always in " + session,
		"answer set-1/q1 b in " + session, "steer Only the root disk. in " + session}
	if heard := prompts.heard(); strings.Join(heard, " | ") != strings.Join(want, " | ") {
		t.Errorf("recorded agent interactions = %q", heard)
	}
	// Stream run SSE events until completion.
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
			t.Errorf("event %d = %v", i, event)
		}
	}
	order := "run.queued run.started reasoning.available message.interim tool.started approval.request clarify.request approval.responded approval.responded " +
		"approval.responded clarify.responded run.steered run.completed"
	if strings.Join(names, " ") != order {
		t.Fatalf("run event order = %q", names)
	}
	last := events[len(events)-1]
	if last["output"] != "The disk is 42% full." || last["completed"] != true || last["usage"].(map[string]any)["total_tokens"] != float64(18) {
		t.Errorf("final run event = %v", last)
	}
	// Reconnecting with Last-Event-ID replays only subsequent events; finished runs reject mutations.
	later, closed := listened(t, at+"/v1/runs/"+id+"/events", "10")
	if len(later) != 2 || later[0]["event"] != "run.steered" || later[0]["seq"] != float64(11) || !closed {
		t.Errorf("resumed events after seq 10 = %v, closed=%v", later, closed)
	}
	done := standing(t, at, id, "completed")
	if done["output"] != "The disk is 42% full." || done["completed"] != true || done["last_event"] != "run.completed" {
		t.Errorf("completed run status = %v", done)
	}
	for _, path := range []string{"/approval", "/steer", "/clarify"} {
		if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+path, map[string]any{"choice": "once", "text": "x", "answer": "x"}, nil); status != http.StatusConflict ||
			told["error"].(map[string]any)["code"] != "run_not_active" {
			t.Errorf("%s on finished run returned %d %v", path, status, told)
		}
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+id+"/stop", nil, nil); status != http.StatusOK || told["status"] != "completed" {
		t.Errorf("stop on finished run returned %d %v", status, told)
	}
	// Runs evicted from in-memory tracking fall back to runner recent history (without usage) and replay their terminal SSE event.
	a.mu.Lock()
	delete(a.live, id)
	a.mu.Unlock()
	kept := standing(t, at, id, "completed")
	if _, measured := kept["usage"]; kept["output"] != "The disk is 42% full." || kept["session_id"] != session || measured {
		t.Errorf("fallback run status = %v", kept)
	}
	replayed, replayedClosed := listened(t, at+"/v1/runs/"+id+"/events", "")
	if !replayedClosed || len(replayed) != 1 || replayed[0]["event"] != "run.completed" || replayed[0]["output"] != "The disk is 42% full." {
		t.Errorf("reconstructed run events = %v, closed=%v", replayed, replayedClosed)
	}
	if status, _, told := call(t, http.MethodGet, at+"/v1/runs/run_nothing", nil, nil); status != http.StatusNotFound || told["error"].(map[string]any)["code"] != "run_not_found" {
		t.Errorf("missing run returned %d %v", status, told)
	}
	// Runs targeting a session ID execute in that session and can be stopped mid-flight.
	agent.mu.Lock()
	agent.hold = make(chan struct{})
	agent.mu.Unlock()
	_, _, next := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": []any{map[string]any{"role": "user", "content": "And the memory?"}}, "session_id": session}, nil)
	slow := next["run_id"].(string)
	for deadline := time.Now().Add(10 * time.Second); len(agent.runs()) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second run to start")
		}
	}
	if drove := agent.runs(); drove[1].Session != session || drove[1].Text != "And the memory?" {
		t.Errorf("second run request = %+v", drove[1])
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+slow+"/stop", nil, nil); status != http.StatusOK || told["status"] != "stopping" {
		t.Errorf("stop returned %d %v", status, told)
	}
	if stopped := standing(t, at, slow, "cancelled"); stopped["interrupted"] != true || stopped["completed"] != false {
		t.Errorf("stopped run status = %v", stopped)
	}
	// resolve-unknown succeeds for finished runs.
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/"+slow+"/resolve-unknown", map[string]any{}, nil); status != http.StatusOK ||
		told["status"] != "cancelled" || told["resolved"] != true {
		t.Errorf("resolve-unknown returned %d %v", status, told)
	}
	// Explicit conversation_history seeds a new session rather than reusing session_id.
	agent.mu.Lock()
	agent.hold = nil
	agent.mu.Unlock()
	_, _, told := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "And now?", "session_id": session,
		"conversation_history": []any{map[string]any{"role": "user", "content": "Earlier"}, map[string]any{"role": "assistant", "content": "Indeed."}}}, nil)
	fresh := standing(t, at, told["run_id"].(string), "completed")
	if fresh["session_id"] == session || fresh["output"] != "You said: And now?" {
		t.Errorf("explicit history run status = %v", fresh)
	}
	// Runs owned by another live process report running, reject steer/resolve-unknown, and forward stop signals.
	other := filepath.Join(a.config.ProfileDir("default"), "runs", "live")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	record, _ := json.Marshal(runner.Record{ID: "elsewhere1", Source: Source, Profile: "default", State: "running", Session: session, Started: time.Now(), PID: 1})
	os.WriteFile(filepath.Join(other, "elsewhere1.json"), record, 0o600)
	// The other process recorded the run's owner in the profile's shared API state, as every API run does; the caller here owns it.
	a.own(a.config.In("default"), "run_elsewhere1", owned{Scope: a.kept(a.config.In("default")).Owners[id].Scope})
	held, free, err := fsx.TryLock(filepath.Join(other, "elsewhere1.lock"))
	if err != nil || !free {
		t.Fatalf("failed to lock mock remote run: %v", err)
	}
	if going := standing(t, at, "run_elsewhere1", "running"); going["session_id"] != session {
		t.Errorf("remote live run status = %v", going)
	}
	remoteEvents := make(chan []map[string]any, 1)
	go func() {
		ev, _ := listened(t, at+"/v1/runs/run_elsewhere1/events", "")
		remoteEvents <- ev
	}()
	time.Sleep(50 * time.Millisecond)
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/run_elsewhere1/steer", map[string]any{"text": "Faster"}, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "run_elsewhere" {
		t.Errorf("steering remote run returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/run_elsewhere1/resolve-unknown", nil, nil); status != http.StatusConflict ||
		told["error"].(map[string]any)["code"] != "run_not_unknown" {
		t.Errorf("resolve-unknown on live run returned %d %v", status, told)
	}
	if status, _, told := call(t, http.MethodPost, at+"/v1/runs/run_elsewhere1/stop", nil, nil); status != http.StatusOK || told["status"] != "stopping" {
		t.Errorf("stopping remote run returned %d %v", status, told)
	}
	if asked, err := os.ReadFile(filepath.Join(other, "elsewhere1.stop")); err != nil || len(asked) == 0 {
		t.Errorf("missing stop marker file for remote run: %q, %v", asked, err)
	}
	// Once the remote process lock is released, the orphaned run resolves as cancelled and closes any open SSE stream.
	held()
	if lost := standing(t, at, "run_elsewhere1", "cancelled"); lost["interrupted"] != true || !strings.HasPrefix(lost["error"].(string), "You stopped the run. ") ||
		!strings.Contains(lost["error"].(string), "exited before the run finished") {
		t.Errorf("orphaned run status = %v", lost)
	}
	select {
	case gotRemote := <-remoteEvents:
		if len(gotRemote) == 0 || gotRemote[0]["event"] != "run.started" || gotRemote[len(gotRemote)-1]["event"] != "run.cancelled" {
			t.Errorf("remote orphaned run SSE events = %v", gotRemote)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for remote live run SSE stream to close")
	}
	// A remote live run that completes normally in its owning process also delivers its terminal SSE event and closes the stream.
	record2, _ := json.Marshal(runner.Record{ID: "elsewhere2", Source: Source, Profile: "default", State: "running", Session: session, Started: time.Now(), PID: 1})
	os.WriteFile(filepath.Join(other, "elsewhere2.json"), record2, 0o600)
	a.own(a.config.In("default"), "run_elsewhere2", owned{Scope: a.kept(a.config.In("default")).Owners[id].Scope})
	held2, free2, err := fsx.TryLock(filepath.Join(other, "elsewhere2.lock"))
	if err != nil || !free2 {
		t.Fatalf("failed to lock second mock remote run: %v", err)
	}
	remoteDone := make(chan []map[string]any, 1)
	go func() {
		ev, _ := listened(t, at+"/v1/runs/run_elsewhere2/events", "")
		remoteDone <- ev
	}()
	time.Sleep(50 * time.Millisecond)
	ended2, _ := json.Marshal(runner.Record{ID: "elsewhere2", Source: Source, Profile: "default", State: runner.Done, Session: session,
		Started: time.Now().Add(-time.Second), Ended: time.Now(), Reply: runner.Reply{Session: session, Text: "Remote finished."}})
	os.WriteFile(filepath.Join(a.config.ProfileDir("default"), "runs", "elsewhere2.json"), ended2, 0o600)
	os.Remove(filepath.Join(other, "elsewhere2.json"))
	os.Remove(filepath.Join(other, "elsewhere2.lock"))
	held2()
	select {
	case gotDone := <-remoteDone:
		if len(gotDone) != 2 || gotDone[0]["event"] != "run.started" || gotDone[1]["event"] != "run.completed" ||
			gotDone[1]["output"] != "Remote finished." {
			t.Errorf("remote completed run SSE events = %v", gotDone)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for completed remote run SSE stream")
	}
	if status, _, _ := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"input": "Hi", "session_id": "no-such-session"}, nil); status != http.StatusNotFound {
		t.Errorf("unknown session_id returned %d", status)
	}
	if status, _, _ := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"instructions": "Be brief."}, nil); status != http.StatusBadRequest {
		t.Errorf("missing input returned %d", status)
	}
}

// jsonNumber formats an integer as its JSON string representation for SSE event ID comparison.
func jsonNumber(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}
