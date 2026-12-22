//go:build darwin

package install

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLaunchdWrappersAndReloadLaterQuoting(t *testing.T) {
	exe := "/Applications/My Apps/icebath"
	agent := wrapped(exe, "/Users/nick/Library/Logs/out.log", "/Users/nick/Library/Logs/err.log")
	got, ok := unwrapped(agent)
	if !ok || !slices.Equal(got, []string{exe}) {
		t.Fatalf("unwrapped(wrapped) = (%q, %v), want ([%q], true)", got, ok, exe)
	}
	if agent[8] != strconv.Itoa(HeldExit) || !strings.Contains(agent[4], "const held = parseInt(argv[3], 10)") ||
		!strings.Contains(agent[4], "code === held ? 0 : code") || !strings.Contains(agent[4], "$.kill(pid, 15)") {
		t.Errorf("agent wrapper missing HeldExit->0 mapping or SIGTERM forwarding: %q then %s", agent[5:], agent[4])
	}

	daemon := wrappedDaemon(exe)
	got, ok = unwrapped(daemon)
	if !ok || !slices.Equal(got, []string{exe}) {
		t.Fatalf("unwrapped(wrappedDaemon) = (%q, %v), want ([%q], true)", got, ok, exe)
	}
	if !strings.Contains(daemon[2], "-eq "+strconv.Itoa(HeldExit)) || !strings.Contains(daemon[2], "kill -TERM") {
		t.Errorf("daemon wrapper missing HeldExit->0 mapping or SIGTERM trap: %s", daemon[2])
	}

	folder := t.TempDir()
	u := Unit{
		Supervisor: Supervisor{Kind: Launchd, Name: "app.icebath.$(touch /tmp/pwn)';`id`", Scope: "gui/501"},
		File:       filepath.Join(folder, "agent.plist"),
		Folder:     folder,
	}
	target := u.Scope + "/" + u.Name
	script := u.reloadLaterScript(target, filepath.Join(folder, "helper.plist"), filepath.Join(folder, "reload.log"), u.Name+".reload", 42, 43)
	if !strings.Contains(script, "/bin/launchctl kickstart "+shellQuoted(target)) {
		t.Errorf("reloadLaterScript missing kickstart with quoted target: %s", script)
	}
	// Every appearance of target in the script must be single-quoted via shellQuoted.
	cleaned := strings.ReplaceAll(script, shellQuoted(target), "")
	cleaned = strings.ReplaceAll(cleaned, shellQuoted(u.Scope+"/"+u.Name+".reload"), "")
	if strings.Contains(cleaned, "$(touch") || strings.Contains(cleaned, "`id`") {
		t.Errorf("reloadLaterScript left unquoted shell metacharacters from target: %s", cleaned)
	}
}

func TestEnrollLaunchdAgentPlistParsesBack(t *testing.T) {
	dir := t.TempDir()
	exe := "/Applications/My Apps/icebath"
	unit, _, err := enroll(t.Context(), dir, exe, shape{manual: true, off: true, stop: defaultStop})
	if err != nil {
		t.Fatalf("enroll failed: %v", err)
	}
	parsed, ok := readJob(unit.File)
	if !ok {
		t.Fatalf("readJob(%s) returned false", unit.File)
	}
	if !parsed.owned {
		t.Error("parsed plist not marked owned")
	}
	if !slices.Equal(parsed.args, []string{exe}) {
		t.Errorf("parsed args = %q, want [%q]", parsed.args, exe)
	}
	if !serves(parsed.args) || len(arguments(parsed.args)) != 0 {
		t.Errorf("the job icebath writes = %q, want one that starts icebath with no arguments", parsed.args)
	}
	if old := append(slices.Clone(parsed.args), "server"); !serves(old) || !slices.Equal(arguments(old), []string{"server"}) {
		t.Errorf("a job that passes server = %q, want it found with the argument kept", old)
	}
	wantExit := min(defaultStop, agentExitMost)
	if os.Geteuid() == 0 {
		wantExit = defaultStop
	}
	if parsed.exit != wantExit {
		t.Errorf("parsed exit timeout = %v, want %v", parsed.exit, wantExit)
	}
	if parsed.env["ICEBATH_HOME"] != dir {
		t.Errorf("parsed ICEBATH_HOME = %q, want %q", parsed.env["ICEBATH_HOME"], dir)
	}
}
