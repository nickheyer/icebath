package server

import (
	"testing"

	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// The result a settled turn stores for the exit it ended on, with what its end tells: the result, then the verdict laid into it as the
// turn's claim settles it
func storedResult(t *testing.T, rig *ledgerRig, r *run, reply, exit string, err error) (map[string]any, endReport) {
	t.Helper()
	r.mu.Lock()
	r.turnExit = exit
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.turnExit = ""
		r.mu.Unlock()
	})
	outcome := authority.OutcomeCompleted
	if err != nil {
		outcome = authority.OutcomeFailed
	}
	result := resultOf(reply, outcome, nil, r)
	report := rig.a.reported(r, err, false, exit, nil)
	turnKept{reason: report.reason, retryable: report.retryable}.into(result)
	value, _ := result["result"].(map[string]any)
	return value, report
}

// A reply cut at its output limit that could not be continued ends unfinished, whatever came of it: the stored result keeps the partial
// reply, is not completed, is partial and not failed, and says the failure was a truncation, or a timeout for a stream that kept dropping
// mid tool call, either worth sending again (upstream turn_truncation.py end_turn and partial_result); a turn that ended on its own answer
// completes with no failure
func TestACutReplyThatCouldNotGoOnEndsUnfinished(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	for _, c := range []struct {
		name, exit, reason string
		partial            bool
	}{
		{"a reply cut at its output limit", agentfailure.ExitTruncated, "truncated", true},
		{"a stream that kept dropping mid tool call", agentfailure.ExitCallDropped, "timeout", true},
		{"a reply that ended on its own", "text_response(finish_reason=stop)", "", false},
	} {
		value, _ := storedResult(t, rig, r, "The first half of the answer", c.exit, nil)
		if value["final_response"] != "The first half of the answer" || value["failed"] != false || value["turn_exit_reason"] != c.exit {
			t.Errorf("%s: the result keeps %v", c.name, value)
		}
		if completed := value["completed"] == true; completed == c.partial {
			t.Errorf("%s: the result is completed %v", c.name, value["completed"])
		}
		if partial, _ := value["partial"].(bool); partial != c.partial {
			t.Errorf("%s: the result is partial %v, want %v", c.name, value["partial"], c.partial)
		}
		if c.reason == "" {
			if _, ok := value["failure_reason"]; ok {
				t.Errorf("%s: the result names the failure %v", c.name, value["failure_reason"])
			}
			continue
		}
		if value["failure_reason"] != c.reason || value["failure_retryable"] != true {
			t.Errorf("%s: the result names the failure %v, retryable %v, want %s and retryable", c.name, value["failure_reason"],
				value["failure_retryable"], c.reason)
		}
	}
}

// The verdict of a truncation exit is the one every reader of a turn's end hears: truncated or timeout, worth sending again, and no
// failure of the turn in its own right, for the exit alone or with the words that follow it
func TestTheTruncationExitsCarryARetryableVerdict(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		exit, code string
	}{
		{agentfailure.ExitTruncated, "truncated"},
		{agentfailure.ExitTruncated + "(the reply hit its output limit)", "truncated"},
		{agentfailure.ExitCallDropped, "timeout"},
	} {
		verdict, ok := agentfailure.Verdict(c.exit)
		if !ok || verdict.Code != c.code || !verdict.Retryable || verdict.Fails {
			t.Errorf("%s carries the verdict %+v (%v), want %s, retryable, not failing the turn", c.exit, verdict, ok, c.code)
		}
	}
}

// A turn a provider failed stores the reason and retry verdict its failure card shows: a refused sign-in is stored as auth, not to be sent
// again as it is, never as a server error worth retrying (the exit of a provider failure names no verdict of its own)
func TestAProviderFailedTurnStoresTheVerdictOfItsCard(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	refused := &provider.APIError{Provider: "acme", Model: "a1", StatusCode: 401, Kind: provider.ErrAuth, Reason: provider.ReasonAuth,
		Message: "The key was refused."}
	value, report := storedResult(t, rig, r, "", failedExit(refused, 1), refused)
	if report.card == nil {
		t.Fatal("a refused sign-in drew no failure card")
	}
	if report.card.GetCode() != string(provider.ReasonAuth) || report.card.GetRetryable() {
		t.Errorf("the card says %s, retryable %v", report.card.GetCode(), report.card.GetRetryable())
	}
	if value["failure_reason"] != report.card.GetCode() || value["failure_retryable"] != report.card.GetRetryable() {
		t.Errorf("the stored result says %v, retryable %v, the card %s, retryable %v", value["failure_reason"], value["failure_retryable"],
			report.card.GetCode(), report.card.GetRetryable())
	}
	if value["completed"] != false || value["failed"] != true {
		t.Errorf("the failed turn is stored completed %v, failed %v", value["completed"], value["failed"])
	}
}
