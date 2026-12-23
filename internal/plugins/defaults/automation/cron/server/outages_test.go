package server

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Test credentials and signed URL for verifying persisted error redaction.
var (
	quotedKey  = "ghp_" + strings.Repeat("Z", 36)
	signedHook = "https://hooks.example.com/deliver?token=opaque-token-456&state=keep"
)

// TestKeptErrorMasksAndBoundsTheFailure verifies that keptError masks API keys and URL tokens and truncates to keptErrorChars.
func TestKeptErrorMasksAndBoundsTheFailure(t *testing.T) {
	cfg := config.New(t.TempDir())
	failure := "The provider refused the key " + quotedKey + " posting to " + signedHook + ". " + strings.Repeat("x", 3*keptErrorChars)
	kept := keptError(cfg, failure)
	for _, leaked := range []string{quotedKey, "opaque-token-456"} {
		if strings.Contains(kept, leaked) {
			t.Errorf("kept error still contains %q: %s", leaked, kept)
		}
	}
	for _, said := range []string{"The provider refused the key", "token=***", "state=keep"} {
		if !strings.Contains(kept, said) {
			t.Errorf("kept error missing %q: %s", said, kept)
		}
	}
	if n := utf8.RuneCountInString(kept); n != keptErrorChars {
		t.Errorf("kept error has %d characters, want %d", n, keptErrorChars)
	}
	if got := keptError(cfg, ""); got != "" {
		t.Errorf("keptError(\"\") = %q, want empty", got)
	}
	short := "The provider limited the requests."
	if got := keptError(cfg, short); got != short {
		t.Errorf("keptError(%q) = %q, want unchanged", short, got)
	}
}

// TestScrubbedMasksForTheProfile verifies that scrubbed masks API keys and vault-backed secrets.
func TestScrubbedMasksForTheProfile(t *testing.T) {
	cfg := config.New(t.TempDir()).In("cron-scrubbed")
	filledValue := "vault-filled-cron-value-8812"
	redact.Fill("cron-scrubbed", filledValue)
	t.Cleanup(func() { redact.Forget("cron-scrubbed") })
	got := scrubbed(cfg, "auth failed for "+quotedKey+" with "+filledValue, redact.Mode{Force: true})
	for _, leaked := range []string{quotedKey, filledValue} {
		if strings.Contains(got, leaked) {
			t.Errorf("scrubbed error still contains %q: %s", leaked, got)
		}
	}
	if !strings.HasPrefix(got, "auth failed for ") {
		t.Errorf("scrubbed error missing expected prefix: %s", got)
	}
}

// TestFailureNoticeSaysTheCauseAndWhatToDo verifies that a provider failure notice names the cause, tells a pinned job whose failure may
// pass that it runs again, and gives the fix for a failure that lasts.
func TestFailureNoticeSaysTheCauseAndWhatToDo(t *testing.T) {
	cfg := config.New(t.TempDir())
	s := New(cfg, nil, nil, nil)
	job := &Job{ID: "job-a", Name: "Digest", Provider: "vendor"}
	for reason, want := range map[provider.Reason]string{
		provider.ReasonTimeout: `Job "Digest" failed: the connection to the provider failed or timed out. It runs again at its next ` +
			"scheduled time; /cron run job-a tries now. Run history: /cron runs job-a.",
		provider.ReasonBilling: `Job "Digest" failed: the provider account is out of credit or over its quota. Top up the account or ` +
			"wait for the limit to reset, or pin another provider with /cron edit job-a provider=<name>. Run history: /cron runs job-a.",
	} {
		ran := &runner.Run{Reply: runner.Reply{Reason: string(reason)}}
		if got := s.failureNotice(cfg, job, outcome{}, ran); got != want {
			t.Errorf("failureNotice for %s = %q, want %q", reason, got, want)
		}
	}
}

// TestOnlyADispatchWriteProbesTheStore verifies that a failed write outside dispatch leaves the store outage unprobed, and a failed
// dispatch write marks it probed.
func TestOnlyADispatchWriteProbesTheStore(t *testing.T) {
	cfg := config.New(t.TempDir())
	s := New(cfg, nil, nil, nil)
	failure := errors.New("The disk is full.")
	dir := storeKey(storeOf(cfg).dir)
	s.failedWrite(cfg, failure, "a finished run was not booked on its job", "finish", nil)
	if record := s.health.down[dir]; record == nil || !record.probed.IsZero() {
		t.Fatalf("outage after a failed finish write = %+v, want one not probed", record)
	}
	s.failedWrite(cfg, failure, "due runs were not started", "advance", nil)
	if record := s.health.down[dir]; record == nil || record.probed.IsZero() {
		t.Fatalf("outage after a failed advance write = %+v, want one probed", record)
	}
}
