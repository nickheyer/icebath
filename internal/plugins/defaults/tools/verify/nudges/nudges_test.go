package nudges

import (
	"slices"
	"testing"
)

func TestWhenATurnIsSentBackToCheck(t *testing.T) {
	cases := []struct {
		mode    string
		chatApp bool
		want    bool
	}{
		{On, false, true}, {On, true, true},
		{Auto, false, true}, {Auto, true, false},
		{Off, false, false}, {Off, true, false},
		{"", false, false}, {" ON ", true, true},
	}
	for _, c := range cases {
		if got := Checking(c.mode, c.chatApp); got != c.want {
			t.Errorf("Checking(%q, chatApp=%v) = %v, want %v", c.mode, c.chatApp, got, c.want)
		}
	}
}

func TestWhichChangedFilesAskForACheck(t *testing.T) {
	changed := []string{"main.go", "README.md", "config.yaml", "Dockerfile", "LICENSE", "main.go", "", "docs/guide.rst", "app.ts"}
	cases := []struct {
		name  string
		kinds []string
		want  []string
	}{
		{"code and config (default)", []string{Code, Config}, []string{"Dockerfile", "app.ts", "config.yaml", "main.go"}},
		{"code only", []string{Code}, []string{"app.ts", "main.go"}},
		{"all kinds including prose", []string{Code, Config, Prose}, []string{"Dockerfile", "LICENSE", "README.md", "app.ts", "config.yaml",
			"docs/guide.rst", "main.go"}},
		{"empty kinds", nil, nil},
	}
	for _, c := range cases {
		if got := Due(changed, c.kinds); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// Prose-only edits should not trigger checks when Prose is disabled.
	if got := Due([]string{"CHANGELOG", "notes.txt"}, []string{Code, Config}); len(got) != 0 {
		t.Fatalf("prose-only change unexpectedly triggered checks: %v", got)
	}
}

func TestWhichWordsTheAgentIsTold(t *testing.T) {
	const builtIn = "Run the relevant verification command now."
	for _, c := range []struct {
		name, project, own, want string
	}{
		{"built-in default", "", "", builtIn},
		{"user custom setting", "", "Run make test and report any failures.", "Run make test and report any failures."},
		{"project override over user", "Run ./check.sh first.", "Run make test.", "Run ./check.sh first."},
		{"whitespace-only project file", "  \n ", "Run make test.", "Run make test."},
	} {
		if got := Words(c.project, c.own, builtIn); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
