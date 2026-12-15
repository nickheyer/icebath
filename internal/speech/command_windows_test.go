//go:build windows

package speech

import "testing"

func TestShellWindowsCommandLine(t *testing.T) {
	cmd := shell("echo hi")
	want := `/d /v:off /s /c "echo hi"`
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CmdLine != want {
		t.Fatalf("Windows shell CmdLine = %+v, want %q", cmd.SysProcAttr, want)
	}
}
