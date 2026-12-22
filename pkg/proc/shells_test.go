package proc

import (
	"slices"
	"testing"
)

// Verify each kind of shell is given the arguments that make it run one command line and exit, whatever its path looks like.
func TestShellArgsRunOneLineInEveryKindOfShell(t *testing.T) {
	for path, want := range map[string][]string{
		"/bin/bash":                              {"-c", "ls"},
		"/usr/bin/fish":                          {"-c", "ls"},
		"zsh":                                    {"-c", "ls"},
		`C:\Windows\System32\cmd.exe`:            {"/C", "ls"},
		"CMD.EXE":                                {"/C", "ls"},
		`C:\Program Files\PowerShell\7\pwsh.exe`: {"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "ls"},
		"powershell":                             {"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "ls"},
		`C:\Program Files\Git\bin\bash.exe`:      {"-c", "ls"},
	} {
		if got := ShellArgs(path, "ls"); !slices.Equal(got, want) {
			t.Errorf("ShellArgs(%q) = %q, want %q", path, got, want)
		}
	}
	if ShellKind("/usr/bin/pwsh") != ShellPowerShell || ShellKind("cmd") != ShellCmd || ShellKind("/bin/sh") != ShellPosix {
		t.Error("ShellKind misread a shell")
	}
}
