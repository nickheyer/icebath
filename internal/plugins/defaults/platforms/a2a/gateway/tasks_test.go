package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
)

// TestAdmitLetsOneOfManyResendsRun verifies that concurrent admissions of the same inbound message create exactly one task, and every
// other admission is handed that task.
func TestAdmitLetsOneOfManyResendsRun(t *testing.T) {
	s := newTasks()
	input := admission("ctx-a", "msg-a")
	const callers = 16
	priors := make([]string, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			priors[i], _ = s.admit(input, fresh("task"), "ctx-a", "peer-a", nil)
		})
	}
	wg.Wait()
	// The one admission that created the task gets no prior task back, and every other one is handed that task.
	creators, created := 0, ""
	for _, prior := range priors {
		switch {
		case prior == "":
			creators++
		case created != "" && prior != created:
			t.Errorf("admission attached to %s, want %s", prior, created)
		default:
			created = prior
		}
	}
	if creators != 1 || created == "" {
		t.Fatalf("%d of %d concurrent admissions of one message created a task (the others got %q), want exactly one", creators, callers,
			created)
	}
	if page, _, total := s.list("ctx-a", "", 100, 0); total != 1 || page[0].ID != created {
		t.Errorf("tasks after concurrent admissions = %+v, want only %s", page, created)
	}
	// A refused request is forgotten, so the next resend is judged again.
	s.unadmit(input)
	if prior, seen := s.admit(input, "task-b", "ctx-a", "peer-a", nil); prior != "" || seen {
		t.Errorf("admit after unadmit = %q, %v, want a fresh admission", prior, seen)
	}
}

// TestResendWhileAdmittedRunsOneTurn verifies that two concurrent SendMessage requests carrying the same message ID dispatch one turn
// and both answer with that task.
func TestResendWhileAdmittedRunsOneTurn(t *testing.T) {
	a, heard, address := served(t, nil)
	results := make(chan object, 2)
	for range 2 {
		go func() {
			_, got := ask(t, address, "", "SendMessage", saying("only once", "ctx-once"))
			results <- got
		}()
	}
	got := heard.Next(t)
	a.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "Done once.", Role: gateway.Answer})
	a.Finished(context.Background(), got.Chat)
	first, second := <-results, <-results
	one, _ := first["result"].(object)["task"].(object)
	two, _ := second["result"].(object)["task"].(object)
	if one["id"] != got.ID || two["id"] != got.ID || one["status"].(object)["state"] != completed ||
		two["status"].(object)["state"] != completed {
		t.Errorf("concurrent resends = %v and %v, want both completed as %s", first, second, got.ID)
	}
	if extra := len(heard.Messages); extra != 0 {
		t.Errorf("concurrent resends dispatched %d extra turns", extra)
	}
}

// TestInputRequiredIsNoOrphan verifies that a task waiting for the peer's input is never failed as an orphan and settles its watchers
// at once, while a working task with no waiter still fails.
func TestInputRequiredIsNoOrphan(t *testing.T) {
	s := newTasks()
	s.create("task-a", "ctx-a", "peer-a", nil)
	s.complete("task-a", inputRequired, "Which one?")
	s.create("task-b", "ctx-b", "peer-a", nil)
	s.set("task-b", working)
	stale, _ := s.orphans(0, func(string) bool { return false })
	if len(stale) != 1 || stale[0] != "task-b" {
		t.Errorf("orphans = %v, want only task-b", stale)
	}
	if asking, _ := s.get("task-a"); asking.State != inputRequired || asking.Reply != "Which one?" {
		t.Errorf("input-required task = %+v, want it kept", asking)
	}
	select {
	case <-s.watch("task-a"):
	default:
		t.Error("watch on an input-required task did not settle at once")
	}
}

// TestSubscribeToAnInputRequiredTaskEndsAtOnce verifies that SubscribeToTask on a task waiting for input streams its state and ends
// rather than holding the stream open until the reply timeout.
func TestSubscribeToAnInputRequiredTaskEndsAtOnce(t *testing.T) {
	a, heard, address := served(t, nil)
	done := make(chan gateway.Message, 1)
	go func() { done <- answer(t, a, heard, "", "[INPUT_REQUIRED] Which one?") }()
	_, got := ask(t, address, "", "SendMessage", saying("pick one", "ctx-pick"))
	<-done
	task := got["result"].(object)["task"].(object)
	if task["status"].(object)["state"] != inputRequired {
		t.Fatalf("SendMessage = %v, want input required", got)
	}
	body, _ := json.Marshal(object{"jsonrpc": "2.0", "id": 9, "method": "SubscribeToTask", "params": object{"id": task["id"]}})
	client := &http.Client{Timeout: 10 * time.Second}
	stream, err := client.Post(address, "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	state := ""
	lines := bufio.NewScanner(stream.Body)
	for lines.Scan() {
		line := lines.Text()
		if line == ": done" {
			break
		}
		if data, found := strings.CutPrefix(line, "data: "); found {
			var event object
			json.Unmarshal([]byte(data), &event)
			if update, ok := event["result"].(object)["statusUpdate"].(object); ok {
				state = text(update["status"].(object)["state"])
			}
		}
	}
	if err := lines.Err(); err != nil || state != inputRequired {
		t.Errorf("SubscribeToTask streamed state %q, err %v, want %s", state, err, inputRequired)
	}
}

// TestCallerLeavingKeepsTheTurn verifies that a caller going away leaves the task running, and the answer that arrives later settles
// it as completed rather than failed.
func TestCallerLeavingKeepsTheTurn(t *testing.T) {
	a, _, _ := served(t, nil)
	a.tasks.create("task-left", "ctx-left", "peer-a", nil)
	a.tasks.set("task-left", working)
	w := a.await("task-left", "ctx-left", "peer-a")
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, ok := a.answered(gone, w, nil, nil); ok {
		t.Fatal("answered reported an answer for a caller that went away")
	}
	if found, _ := a.tasks.get("task-left"); found.State != working || !a.waits("task-left") {
		t.Fatalf("task after the caller left = %+v, waited %v, want it still working", found, a.waits("task-left"))
	}
	go a.settle(w)
	w.resolve(completed, "Kept going.")
	select {
	case <-a.tasks.watch("task-left"):
	case <-time.After(10 * time.Second):
		t.Fatal("the task never settled after the agent answered")
	}
	if found, _ := a.tasks.get("task-left"); found.State != completed || found.Reply != "Kept going." {
		t.Errorf("task after a late answer = %+v, want completed", found)
	}
}

// TestResendAfterRestartTellsTheRealState verifies that a resend found only in the transcript answers with the state its task settled
// in, failed or input-required, without dispatching another turn.
func TestResendAfterRestartTellsTheRealState(t *testing.T) {
	a, heard, address := served(t, nil)
	for state, told := range map[string]string{failed: "[agent did not reply]", inputRequired: "Which one?"} {
		talk, words := "ctx-"+strings.ToLower(state), "before the restart "+state
		input := admission(talk, "msg-"+words)
		a.records.keep(talk, "user", words, "task-old", input, "")
		a.records.keep(talk, "agent", told, "task-old", "", state)
		if accepted, kept, back := a.records.admitted(talk, input); !accepted || kept != state || back != told {
			t.Fatalf("admitted = %v %q %q, want %s %q", accepted, kept, back, state, told)
		}
		_, got := ask(t, address, "", "SendMessage", saying(words, talk))
		status := got["result"].(object)["task"].(object)["status"].(object)
		if status["state"] != state || said(object{"message": status["message"]}) != told {
			t.Errorf("resend after restart = %v, want %s with %q", got, state, told)
		}
	}
	// A legacy transcript entry with an agent answer and no state field still settles as completed instead of re-running.
	legacyTalk, legacyWords := "ctx-legacy", "before state was recorded"
	legacyInput := admission(legacyTalk, "msg-"+legacyWords)
	a.records.keep(legacyTalk, "user", legacyWords, "task-legacy", legacyInput, "")
	a.records.keep(legacyTalk, "agent", "Legacy answer.", "task-legacy", "", "")
	_, got := ask(t, address, "", "SendMessage", saying(legacyWords, legacyTalk))
	legacyStatus := got["result"].(object)["task"].(object)["status"].(object)
	if legacyStatus["state"] != completed || said(object{"message": legacyStatus["message"]}) != "Legacy answer." {
		t.Errorf("legacy resend after restart = %v, want %s with %q", got, completed, "Legacy answer.")
	}
	if extra := len(heard.Messages); extra != 0 {
		t.Errorf("resends after restart dispatched %d turns", extra)
	}
}

// TestPushCallbacksStayOffHiddenAddresses verifies that push callbacks written as other IPv4 spellings, metadata names, private or
// loopback addresses or with userinfo are refused at registration and when sending, and that the push clients never use a proxy.
func TestPushCallbacksStayOffHiddenAddresses(t *testing.T) {
	a, heard, address := served(t, map[string]any{a2aconfig.BearerToken: "SHARED"})
	for _, raw := range []string{"http://2852039166/hook", "http://0xa9fea9fe/hook", "http://0251.0376.0251.0376/hook",
		"http://metadata.google.internal/hook", "http://user:secret@site.example.test/hook", "http://127.0.0.1:9/hook",
		"http://0x7f.1/hook", "http://10.0.0.8/hook", "http://[fd00::8]/hook"} {
		if safeCallback(a.link.Config, raw, false) {
			t.Errorf("safeCallback(%q) = true, want false", raw)
		}
		_, got := ask(t, address, "SHARED", "CreateTaskPushNotificationConfig", object{"taskId": "task-x",
			"pushNotificationConfig": object{"url": raw}})
		if problem, _ := got["error"].(object); problem["code"] != float64(errParams) {
			t.Errorf("push config for %q = %v, want invalid params", raw, got)
		}
	}
	if safeCallback(a.link.Config, "http://0x7f.1/hook", true) || !safeCallback(a.link.Config, "http://localhost:9/hook", true) {
		t.Error("local mode must allow loopback names and addresses only as written")
	}
	params := saying("push me", "ctx-push")
	params["configuration"] = object{"taskPushNotificationConfig": object{"url": "http://2852039166/hook"}}
	if _, got := ask(t, address, "SHARED", "SendMessage", params); got["error"].(object)["code"] != float64(errParams) {
		t.Errorf("SendMessage with a metadata callback = %v, want invalid params", got)
	}
	if extra := len(heard.Messages); extra != 0 {
		t.Errorf("a refused callback still dispatched %d turns", extra)
	}
	if a.pushes.Transport.(*http.Transport).Proxy != nil {
		t.Error("the push client has a proxy selector, want none")
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	dial := a.nearby.Transport.(*http.Transport).DialContext
	if _, err := dial(ended, "tcp", "10.0.0.8:80"); err == nil || !strings.Contains(err.Error(), "not a loopback address") {
		t.Errorf("loopback push dial to 10.0.0.8 = %v, want a loopback refusal", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := dial(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("loopback push dial to %s = %v", listener.Addr(), err)
	}
	conn.Close()
}
