package tools

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

type approvingGuard struct {
	unwritable func(path string) string
	approval   func(path string) (string, string)
}

func (approvingGuard) Tools() []Def { return nil }

func (g approvingGuard) Unwritable(_ *config.Config, path string) string {
	if g.unwritable != nil {
		return g.unwritable(path)
	}
	return ""
}

func (approvingGuard) Unreadable(*config.Config, string) string { return "" }

func (g approvingGuard) Approval(_ *config.Config, path string) (string, string) {
	if g.approval != nil {
		return g.approval(path)
	}
	return "", ""
}

func TestRegistryApprovalAndUnpromptedGuards(t *testing.T) {
	reg := &Registry{}
	reg.Register(approvingGuard{
		approval: func(path string) (string, string) {
			if path == "/p/x" {
				return "risk-a", "kind-a file"
			}
			return "", ""
		},
	})

	risk, noun := reg.Approval(nil, "/p/x")
	if risk != "risk-a" || noun != "kind-a file" {
		t.Fatalf("Approval(/p/x) = (%q, %q), want (%q, %q)", risk, noun, "risk-a", "kind-a file")
	}
	if got := reg.Unwritable(nil, "/p/x"); got != "" {
		t.Fatalf("Unwritable(/p/x) = %q, want empty", got)
	}
	unprompted := reg.Unprompted(nil, "/p/x")
	wantPrefix := "Write denied: the kind-a file '/p/x'"
	if !strings.HasPrefix(unprompted, wantPrefix) || !strings.HasSuffix(unprompted, ".") {
		t.Fatalf("Unprompted(/p/x) = %q, want prefix %q ending in '.'", unprompted, wantPrefix)
	}
	if got := reg.Unprompted(nil, "/p/y"); got != "" {
		t.Fatalf("Unprompted(/p/y) = %q, want empty", got)
	}

	reg.Register(approvingGuard{
		unwritable: func(path string) string {
			if path == "/p/x" {
				return "hard."
			}
			return ""
		},
	})
	if got := reg.Unprompted(nil, "/p/x"); got != "hard." {
		t.Fatalf("Unprompted(/p/x) with hard refusal = %q, want %q", got, "hard.")
	}
}
