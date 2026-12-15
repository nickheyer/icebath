package shell

import (
	"slices"
	"strings"
	"testing"
)

// Verify PowerShell -switch:value colon syntax, abbreviations, operands with colons, and pwsh vs powershell positional defaults (X433, X400).
func TestPowerShellSwitchColonSyntax(t *testing.T) {
	b64 := encoded("shutdown /s /t 0")
	runs := PowerShellRuns("powershell", []string{"-ec:" + b64})
	if !slices.ContainsFunc(runs, func(r PowerShellRun) bool {
		return r.Kind == "encoded" && r.Joined && slices.Equal(r.Value([]string{"-ec:" + b64}), []string{b64})
	}) {
		t.Errorf("PowerShellRuns(powershell, -ec:<b64>) = %+v, want joined encoded run with %q", runs, b64)
	}

	scripts, unknown := PowerShellCode("powershell", []string{"-Command:dir", "c", "d"})
	if unknown != "" || !slices.Contains(scripts, "dir c d") {
		t.Errorf("PowerShellCode(-Command:dir c d) = %q, %q; want script \"dir c d\"", scripts, unknown)
	}

	fileArgs := []string{"-File:x.ps1", "a"}
	fileRuns := PowerShellRuns("powershell", fileArgs)
	if !slices.ContainsFunc(fileRuns, func(r PowerShellRun) bool {
		return r.Kind == "file" && r.Joined && slices.Equal(r.Value(fileArgs), []string{"x.ps1", "a"})
	}) {
		t.Errorf("PowerShellRuns(-File:x.ps1 a) = %+v, want file run with [x.ps1 a]", fileRuns)
	}

	scripts, unknown = PowerShellCode("powershell", []string{"-NoProfile:$false", "-Command", "dir"})
	if unknown != "" || !slices.Contains(scripts, "dir") {
		t.Errorf("PowerShellCode(-NoProfile:$false -Command dir) = %q, %q; want \"dir\"", scripts, unknown)
	}

	// An operand with a Windows drive colon is not treated as a -switch:value option.
	driveArgs := []string{`C:\x.ps1`}
	for _, r := range PowerShellRuns("pwsh", driveArgs) {
		if r.Joined {
			t.Errorf("PowerShellRuns(pwsh, C:\\x.ps1) marked operand as joined switch: %+v", r)
		}
	}

	// pwsh treats a bare positional operand as a script file, while Windows PowerShell treats it as a command.
	pwshRuns := PowerShellRuns("pwsh", []string{"/tmp/x.ps1"})
	if !slices.ContainsFunc(pwshRuns, func(r PowerShellRun) bool { return r.Kind == "file" && r.At == 0 }) {
		t.Errorf("PowerShellRuns(pwsh, [/tmp/x.ps1]) = %+v, want file reading at 0", pwshRuns)
	}
	psRuns := PowerShellRuns("powershell", []string{"/tmp/x.ps1"})
	if slices.ContainsFunc(psRuns, func(r PowerShellRun) bool { return r.Kind == "file" }) {
		t.Errorf("PowerShellRuns(powershell, [/tmp/x.ps1]) = %+v, should not have a file reading", psRuns)
	}

	for _, args := range [][]string{
		{"-e", "X"},
		{"-ec", "X"},
		{"-en", "X"},
		{"-enco", "X"},
		{"-EncodedCommand:X"},
		{"-ea", "X"},
		{"-encodeda:X"},
	} {
		if !PowerShellEncoded("powershell", args) {
			t.Errorf("PowerShellEncoded(%q) = false, want true", args)
		}
	}
	for _, args := range [][]string{
		{"-ex", "bypass", "-File", "build.ps1"},
		{"-ep", "bypass"},
		{"-NoProfile", "-File", "build.ps1"},
	} {
		if PowerShellEncoded("powershell", args) {
			t.Errorf("PowerShellEncoded(%q) = true, want false", args)
		}
	}
}

// Verify Start-Process colon-bound switches are extracted and deeply nested parentheses in psLiteral stay bounded.
func TestPowerShellStartProcessColonAndParensBound(t *testing.T) {
	cases := []struct {
		script string
		want   string
	}{
		{"Start-Process -FilePath:cmd -ArgumentList:'/c shutdown /s /t 0'", "cmd /c shutdown /s /t 0"},
		{"Start-Process -FilePath:sh -Args:'-c','mkfs.ext4 /dev/sda1'", "sh -c mkfs.ext4 /dev/sda1"},
		{"saps -FilePath:'powershell' -ArgumentList:'-Command','reboot'", "powershell -Command reboot"},
	}
	for _, c := range cases {
		carried, unknown := PowerShellCarried(c.script)
		if unknown != "" || !slices.Contains(carried, c.want) {
			t.Errorf("PowerShellCarried(%q) = (%q, %q), want %q with no unknown", c.script, carried, unknown, c.want)
		}
	}

	deep := strings.Repeat("(", 500) + "'echo hi'" + strings.Repeat(")", 500)
	if val, ok := psLiteral(deep); ok || val != "" {
		t.Errorf("psLiteral(500 parens) = (%q, %v), want (\"\", false) past nesting cap", val, ok)
	}
	shallow := strings.Repeat("(", 5) + "'echo hi'" + strings.Repeat(")", 5)
	if val, ok := psLiteral(shallow); !ok || val != "echo hi" {
		t.Errorf("psLiteral(5 parens) = (%q, %v), want (\"echo hi\", true)", val, ok)
	}
}
