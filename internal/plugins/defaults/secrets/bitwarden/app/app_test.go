package app

import "testing"

func TestAddressCheck(t *testing.T) {
	for typed, ok := range map[string]bool{
		"https://vault.example.com":    true,
		"http://localhost:8080":        true,
		"${BW_SERVER}":                 true,
		"https://${BW_HOST}/bitwarden": true,
		"vault.example.com":            false,
		"":                             false,
	} {
		if got := addressCheck(typed); (got == "") != ok {
			t.Fatalf("addressCheck(%q) = %q, want valid=%t", typed, got, ok)
		}
	}
}
