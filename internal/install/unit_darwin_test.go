//go:build darwin

package install

import (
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
	if !ok || !slices.Equal(got, []string{exe, "server"}) {
		t.Fatalf("unwrapped(wrapped) = (%q, %v), want ([%q server], true)", got, ok, exe)
	}
	if !strings.Contains(agent[4], "code === "+strconv.Itoa(HeldExit)+" ? 0 : code") || !strings.Contains(agent[4], "$.kill(pid, 15)") {
		t.Errorf("agent wrapper missing HeldExit->0 mapping or SIGTERM forwarding: %s", agent[4])
	}

	daemon := wrappedDaemon(exe)
	got, ok = unwrapped(daemon)
	if !ok || !slices.Equal(got, []string{exe, "server"}) {
		t.Fatalf("unwrapped(wrappedDaemon) = (%q, %v), want ([%q server], true)", got, ok, exe)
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
