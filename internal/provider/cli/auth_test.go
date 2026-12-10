package cli

import (
	"bytes"
	"testing"
)

// TestAuthFailuresPrintSafely verifies fail strips Unicode TAG characters and terminal escape sequences.
func TestAuthFailuresPrintSafely(t *testing.T) {
	var errw bytes.Buffer
	a := &auth{errw: &errw}
	if err := a.fail("%s", hostile); err == nil {
		t.Fatal("fail returned nil, expected non-nil exit error")
	}
	if got, want := errw.String(), "✗ "+calm+"\n"; got != want {
		t.Fatalf("fail printed %q, want %q", got, want)
	}
}
