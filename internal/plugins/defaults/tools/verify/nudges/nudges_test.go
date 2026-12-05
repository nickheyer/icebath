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
			t.Errorf("Check %q in a chat app %v: %v, want %v", c.mode, c.chatApp, got, c.want)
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
		{"code and configuration, the default", []string{Code, Config}, []string{"Dockerfile", "app.ts", "config.yaml", "main.go"}},
		{"code alone", []string{Code}, []string{"app.ts", "main.go"}},
		{"prose too", []string{Code, Config, Prose}, []string{"Dockerfile", "LICENSE", "README.md", "app.ts", "config.yaml",
			"docs/guide.rst", "main.go"}},
		{"none, so nothing is ever checked", nil, nil},
	}
	for _, c := range cases {
		if got := Due(changed, c.kinds); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// A turn that changed only prose asks for no check while prose is not among the kinds
	if got := Due([]string{"CHANGELOG", "notes.txt"}, []string{Code, Config}); len(got) != 0 {
		t.Fatalf("a prose-only change asked for checks %v", got)
	}
}

func TestWhichWordsTheAgentIsTold(t *testing.T) {
	const builtIn = "Run the relevant verification command now."
	for _, c := range []struct {
		name, project, own, want string
	}{
		{"the built-in words", "", "", builtIn},
		{"the user's", "", "Run make test and say what failed.", "Run make test and say what failed."},
		{"the project's over the user's", "Run ./check.sh first.", "Run make test.", "Run ./check.sh first."},
		{"a project file of blanks", "  \n ", "Run make test.", "Run make test."},
	} {
		if got := Words(c.project, c.own, builtIn); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
