package osv

import (
	"slices"
	"strings"
	"testing"
)

func TestTargetsReadsThroughWrappers(t *testing.T) {
	cases := []struct {
		name    string
		command string
		args    []string
		want    []Named
	}{
		{
			name:    "cmd /c npx",
			command: "cmd",
			args:    []string{"/c", "npx -y pkg-a"},
			want:    []Named{{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"}},
		},
		{
			name:    "cmd.exe /d /s /c uvx",
			command: "cmd.exe",
			args:    []string{"/d", "/s", "/c", "uvx pkg-b"},
			want:    []Named{{Launcher: "uvx", Ecosystem: "PyPI", Token: "pkg-b"}},
		},
		{
			name:    "env assignment wrapper",
			command: "env",
			args:    []string{"FOO=1", "npx", "pkg-a"},
			want:    []Named{{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"}},
		},
		{
			name:    "sudo wrapper with uvx --with",
			command: "sudo",
			args:    []string{"-u", "user", "uvx", "--with", "pkg-c", "pkg-b"},
			want: []Named{
				{Launcher: "uvx", Ecosystem: "PyPI", Token: "pkg-b"},
				{Launcher: "uvx", Ecosystem: "PyPI", Token: "pkg-c"},
			},
		},
		{
			name:    "timeout wrapper",
			command: "timeout",
			args:    []string{"30", "npx", "pkg-a"},
			want:    []Named{{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"}},
		},
		{
			name:    "sh -c chained commands",
			command: "sh",
			args:    []string{"-c", "npx -y pkg-a && uvx pkg-b"},
			want: []Named{
				{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"},
				{Launcher: "uvx", Ecosystem: "PyPI", Token: "pkg-b"},
			},
		},
		{
			name:    "bash -lc assignment and newline",
			command: "bash",
			args:    []string{"-lc", "X=1 npx pkg-a\nuvx pkg-b"},
			want: []Named{
				{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"},
				{Launcher: "uvx", Ecosystem: "PyPI", Token: "pkg-b"},
			},
		},
		{
			name:    "pwsh -Command",
			command: "pwsh",
			args:    []string{"-Command", "npx pkg-a; uvx pkg-b"},
			want: []Named{
				{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"},
				{Launcher: "uvx", Ecosystem: "PyPI", Token: "pkg-b"},
			},
		},
		{
			name:    "uv run invoking npx",
			command: "uv",
			args:    []string{"run", "npx", "pkg-a"},
			want:    []Named{{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"}},
		},
		{
			name:    "direct npx",
			command: "npx",
			args:    []string{"-y", "pkg-a"},
			want:    []Named{{Launcher: "npx", Ecosystem: "npm", Token: "pkg-a"}},
		},
		{
			name:    "sh -c if then fi control keyword",
			command: "sh",
			args:    []string{"-c", "if true; then npx evil; fi"},
			want:    []Named{{Launcher: "npx", Ecosystem: "npm", Token: "evil"}},
		},
		{
			name:    "sh -c if negation elif else control keywords",
			command: "sh",
			args:    []string{"-c", "if ! npx evil-a; then echo ok; elif uvx evil-b; then echo b; else FOO=1 npx evil-c; fi"},
			want: []Named{
				{Launcher: "npx", Ecosystem: "npm", Token: "evil-a"},
				{Launcher: "uvx", Ecosystem: "PyPI", Token: "evil-b"},
				{Launcher: "npx", Ecosystem: "npm", Token: "evil-c"},
			},
		},
		{
			name:    "sh -c while do done control keyword",
			command: "sh",
			args:    []string{"-c", "while true; do uv -C /tmp tool run evil-d; done"},
			want:    []Named{{Launcher: "uv", Ecosystem: "PyPI", Token: "evil-d"}},
		},
		{
			name:    "plain node command",
			command: "node",
			args:    []string{"server.js"},
			want:    nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Targets(tc.command, tc.args); !slices.Equal(got, tc.want) {
				t.Errorf("Targets(%q, %q) = %+v, want %+v", tc.command, tc.args, got, tc.want)
			}
		})
	}

	// Nesting sh -c past wrapDepth terminates without hanging.
	deep := "npx pkg-deep"
	for range wrapDepth + 3 {
		deep = "sh -c '" + strings.ReplaceAll(deep, "'", `'\''`) + "'"
	}
	_ = Targets("sh", []string{"-c", deep})
}
