package term

import (
	"os"
	"testing"
)

// Verify the pane token is taken out of the environment on the first claim and kept for the process: every later claim returns it, a
// valid value set since replaces it, and a malformed value is removed without replacing it.
func TestResumeTokenIsKeptForTheProcess(t *testing.T) {
	const first, second = "0123456789abcdef012345", "ABCDEFGHIJKLMNOPQRSTUV"
	forget := func() {
		resumeMu.Lock()
		claimed = ""
		resumeMu.Unlock()
	}
	forget()
	t.Cleanup(forget)
	unset := func(when string) {
		t.Helper()
		if _, present := os.LookupEnv(ResumeVariable); present {
			t.Fatalf("%s the variable is still set, so a child process would inherit it", when)
		}
	}
	t.Setenv(ResumeVariable, first)
	if got := ClaimResumeToken(); got != first {
		t.Fatalf("the first claim returned %q, want the pane token %q", got, first)
	}
	unset("after the first claim")
	if got := ClaimResumeToken(); got != first {
		t.Fatalf("the second claim returned %q, want the token the process holds, %q", got, first)
	}
	unset("after the second claim")
	t.Setenv(ResumeVariable, "bad token")
	if got := ClaimResumeToken(); got != first {
		t.Fatalf("a claim over a malformed value returned %q, want the earlier token %q", got, first)
	}
	unset("after a malformed value")
	t.Setenv(ResumeVariable, second)
	if got := ClaimResumeToken(); got != second {
		t.Fatalf("a claim over a newer valid value returned %q, want %q", got, second)
	}
	unset("after a newer value")
	if got := ClaimResumeToken(); got != second {
		t.Fatalf("the claim after a newer value returned %q, want %q", got, second)
	}
}

// Verify a malformed value alone gives no token and is still removed from the environment.
func TestMalformedResumeTokenIsDropped(t *testing.T) {
	resumeMu.Lock()
	claimed = ""
	resumeMu.Unlock()
	t.Setenv(ResumeVariable, "bad token")
	if got := ClaimResumeToken(); got != "" {
		t.Fatalf("a malformed pane token was accepted as %q", got)
	}
	if _, present := os.LookupEnv(ResumeVariable); present {
		t.Fatal("the malformed value is still set, so a child process would inherit it")
	}
}
