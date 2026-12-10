package server

import (
	"testing"

	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// storedResult settles a synthetic turn exit and returns the stored turn result alongside the end report.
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

// Truncated or mid-call dropped turns that cannot continue end incomplete (partial=true, completed=false, failed=false) with retryable reason.
// normal stop completions succeed with completed=true.
func TestACutReplyThatCouldNotGoOnEndsUnfinished(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	for _, c := range []struct {
		name, exit, reason string
		partial            bool
	}{
		{"reply cut at output limit", agentfailure.ExitTruncated, "truncated", true},
		{"stream dropped mid tool call", agentfailure.ExitCallDropped, "timeout", true},
		{"normal stop completion", "text_response(finish_reason=stop)", "", false},
	} {
		value, _ := storedResult(t, rig, r, "The first half of the answer", c.exit, nil)
		if value["final_response"] != "The first half of the answer" || value["failed"] != false || value["turn_exit_reason"] != c.exit {
			t.Errorf("%s: got result %v", c.name, value)
		}
		if completed := value["completed"] == true; completed == c.partial {
			t.Errorf("%s: got completed=%v", c.name, value["completed"])
		}
		if partial, _ := value["partial"].(bool); partial != c.partial {
			t.Errorf("%s: got partial=%v, want %v", c.name, value["partial"], c.partial)
		}
		if c.reason == "" {
			if _, ok := value["failure_reason"]; ok {
				t.Errorf("%s: unexpected failure_reason %v", c.name, value["failure_reason"])
			}
			continue
		}
		if value["failure_reason"] != c.reason || value["failure_retryable"] != true {
			t.Errorf("%s: got failure_reason=%v, retryable=%v; want %s, retryable=true", c.name, value["failure_reason"],
				value["failure_retryable"], c.reason)
		}
	}
}

// Verifies agentfailure.Verdict maps truncation and mid-call drop exit reasons to retryable, non-failing verdicts.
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
			t.Errorf("%s: got verdict %+v (%v); want code=%s, retryable=true, fails=false", c.exit, verdict, ok, c.code)
		}
	}
}

// Provider-failed turns store the reason code and retryability from their failure card (e.g. non-retryable auth).
func TestAProviderFailedTurnStoresTheVerdictOfItsCard(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	refused := &provider.APIError{Provider: "acme", Model: "a1", StatusCode: 401, Kind: provider.ErrAuth, Reason: provider.ReasonAuth,
		Message: "The key was refused."}
	value, report := storedResult(t, rig, r, "", failedExit(refused, 1), refused)
	if report.card == nil {
		t.Fatal("expected failure card for auth error")
	}
	if report.card.GetCode() != string(provider.ReasonAuth) || report.card.GetRetryable() {
		t.Errorf("got card code=%s, retryable=%v", report.card.GetCode(), report.card.GetRetryable())
	}
	if value["failure_reason"] != report.card.GetCode() || value["failure_retryable"] != report.card.GetRetryable() {
		t.Errorf("got result reason=%v, retryable=%v; want card %s, %v", value["failure_reason"], value["failure_retryable"],
			report.card.GetCode(), report.card.GetRetryable())
	}
	if value["completed"] != false || value["failed"] != true {
		t.Errorf("got completed=%v, failed=%v for failed turn", value["completed"], value["failed"])
	}
}
