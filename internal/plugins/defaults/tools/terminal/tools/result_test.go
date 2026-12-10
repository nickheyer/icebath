package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// leased returns a local backend lease for testing.
func leased() *terminal.Lease {
	return &terminal.Lease{Backend: terminal.Backend{Name: "local"}}
}

// reading unmarshals a terminal result JSON payload.
func reading(t *testing.T, raw string) result {
	t.Helper()
	var out result
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("terminal result %q is not valid JSON: %v", raw, err)
	}
	return out
}

// TestNoFragmentOfAHeldValueSurvivesTheOutputCap verifies that secrets are redacted before truncation
// so no 4-character fragment survives across padding offsets.
func TestNoFragmentOfAHeldValueSurvivesTheOutputCap(t *testing.T) {
	r, cfg := sudoing(t)
	if err := cfg.Set(toolsconfig.OutputMaxBytes, 2000); err != nil {
		t.Fatal(err)
	}
	const typed = "Hunter2-typed-sudo-pw"
	terminal.PublishSudo(cfg.Profile(), typed)
	for _, pad := range []int{0, 7, 14} {
		output := strings.Repeat(".", pad) + strings.Repeat(typed, 300)
		out := reading(t, r.finish(context.Background(), calling(cfg, "s1"), leased(), request{}, `sudo true; read -r pw; printf %s "$pw"`, "", "",
			&terminal.Result{Output: output}))
		if !strings.Contains(out.Output, "TRUNCATED") {
			t.Fatalf("output padded by %d was not truncated: %q", pad, out.Output)
		}
		for i := 0; i+4 <= len(typed); i++ {
			if strings.Contains(out.Output, typed[i:i+4]) {
				t.Fatalf("output padded by %d leaked password fragment %q: %q", pad, typed[i:i+4], out.Output)
			}
		}
	}
}

// TestSignalsOfTheCaptureReachTheSudoNotes verifies that pre-redaction sudo failure signals trigger
// cache clearing and auth failure flags even when the visible output is redacted.
func TestSignalsOfTheCaptureReachTheSudoNotes(t *testing.T) {
	r, cfg := sudoing(t)
	r.host.SetSudoPassword(cfg, "s2", "attempt")
	terminal.PublishSudo(cfg.Profile(), "attempt")
	const rejection = "sudo: 1 incorrect password attempt"
	res := &terminal.Result{Output: terminal.Exact(cfg.Profile(), rejection), Code: 1, Signals: []string{rejection}}
	out := reading(t, r.finish(context.Background(), calling(cfg, "s2"), leased(), request{}, "sudo true", "", "", res))
	if !out.SudoAuthFailed || !out.SudoCacheCleared {
		t.Errorf("pre-redaction rejection gave sudo_auth_failed=%v, sudo_cache_cleared=%v", out.SudoAuthFailed,
			out.SudoCacheCleared)
	}
	if kept := r.host.SudoPassword(cfg, "s2"); kept != "" {
		t.Errorf("session retained rejected password %q", kept)
	}
	if strings.Contains(out.Output, rejection) {
		t.Errorf("output exposed unredacted rejection: %q", out.Output)
	}
}

// TestOutputLimitWithNoPositiveCountKeepsTheDefault verifies that a non-positive output limit falls back to 50,000 chars.
func TestOutputLimitWithNoPositiveCountKeepsTheDefault(t *testing.T) {
	r, cfg := sudoing(t)
	if err := cfg.Set(toolsconfig.OutputMaxBytes, 0); err != nil {
		t.Fatal(err)
	}
	if limit := outputLimit(cfg); limit != defaultOutputLimit {
		t.Fatalf("outputLimit(0) = %d, want %d", limit, defaultOutputLimit)
	}
	output := strings.Repeat("line of output\n", 4000)
	out := reading(t, r.finish(context.Background(), calling(cfg, "s1"), leased(), request{}, "cat build.log", "", "",
		&terminal.Result{Output: output}))
	if !strings.Contains(out.Output, "TRUNCATED: 10,000 chars omitted out of 60,000 total") {
		t.Errorf("60,000-char output under limit 0 had len=%d around %q", len(out.Output),
			out.Output[min(len(out.Output), 19_950):min(len(out.Output), 20_100)])
	}
}
