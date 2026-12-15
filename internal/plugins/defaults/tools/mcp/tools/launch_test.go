package tools

import (
	"strings"
	"testing"
)

// TestConsentShowsTheCodeAnInterpreterRuns verifies that the consent line shows the inline code of every interpreter the approvals reader
// finds the launch starting: a shell under a versioned name, an interpreter behind a wrapper's abbreviated long option, and one behind a
// wrapper the line's own list never held, while a secret-named value outside any code is still masked.
func TestConsentShowsTheCodeAnInterpreterRuns(t *testing.T) {
	for name, c := range map[string]struct {
		entry map[string]any
		want  string
	}{
		"versioned shell": {map[string]any{"command": "zsh-5.9.2", "args": []any{"-c", "API_TOKEN=abc"}}, "zsh-5.9.2 -c API_TOKEN=abc"},
		"abbreviated option": {map[string]any{"command": "env", "args": []any{"--uns", "V", "node", "-e", "API_TOKEN=abc"}},
			"env --uns V node -e API_TOKEN=abc"},
		"wrapper not listed":  {map[string]any{"command": "run0", "args": []any{"node", "-e", "API_TOKEN=abc"}}, "run0 node -e API_TOKEN=abc"},
		"package runner":      {map[string]any{"command": "npx", "args": []any{"-y", "tsx", "-e", "API_TOKEN=abc"}}, "npx -y tsx -e API_TOKEN=abc"},
		"secret outside code": {map[string]any{"command": "server-a", "args": []any{"API_TOKEN=abc"}}, "server-a API_TOKEN=***"},
	} {
		if got := launchTarget(c.entry); got == nil || got.Target != c.want {
			t.Errorf("%s: launchTarget() = %+v, want target %q", name, got, c.want)
		}
	}
}

func TestConsentKeepsCodeThroughNestedAndDeepWrappers(t *testing.T) {
	deep := make([]any, 0, 1105)
	for range 1100 {
		deep = append(deep, "env")
	}
	deep = append(deep, "python3", "-c", "print(1)", "--api-key", "s3cr3t")

	branching := make([]any, 0, 123)
	for range 40 {
		branching = append(branching, "--zz", "sudo", "sudo")
	}
	branching = append(branching, "python3", "-c", "print(2)")

	cases := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{
			name:  "nested shell wrapper keeps code assignment",
			entry: map[string]any{"command": "env", "args": []any{"sudo", "su", "-c", "id", "-e", "API_TOKEN=$(id)"}},
			want:  "API_TOKEN=$(id)",
		},
		{
			name:  "deep wrapper chain keeps inline code",
			entry: map[string]any{"command": "env", "args": deep},
			want:  "print(1)",
		},
		{
			name:  "reconverging wrapper chain finishes and keeps inline code",
			entry: map[string]any{"command": "sudo", "args": branching},
			want:  "print(2)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := launchTarget(tc.entry)
			if got == nil || !strings.Contains(got.Target, tc.want) {
				t.Fatalf("launchTarget() = %+v, want Target containing %q", got, tc.want)
			}
		})
	}
}
