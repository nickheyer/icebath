package cli

import (
	"bytes"
	"testing"
)

// A failed sign-in command prints the reason a provider or the server gave without its hidden TAG characters and escape sequences
func TestAuthFailuresPrintSafely(t *testing.T) {
	var errw bytes.Buffer
	a := &auth{errw: &errw}
	if err := a.fail("%s", hostile); err == nil {
		t.Fatal("fail returned no error, want the exit of the command")
	}
	if got, want := errw.String(), "✗ "+calm+"\n"; got != want {
		t.Fatalf("fail printed %q, want %q", got, want)
	}
}
