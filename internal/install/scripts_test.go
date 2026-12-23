package install

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/launch"
)

func readNixFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "nix", name))
	if err != nil {
		t.Fatalf("read nix/%s: %v", name, err)
	}
	return string(data)
}

func TestLaunchdAgentScriptAndNixHeldExitMatch(t *testing.T) {
	held := strconv.Itoa(HeldExit)
	for _, want := range []string{
		"const held = parseInt(argv[3], 10)",
		"code === held ? 0 : code",
		"$.kill(pid, 15)",
	} {
		if !strings.Contains(agentScript, want) {
			t.Errorf("launchd-agent.js missing %q", want)
		}
	}
	if strings.Contains(agentScript, held) {
		t.Errorf("launchd-agent.js hardcodes held exit status %s", held)
	}

	homeMgr := readNixFile(t, "homeManagerModules.nix")
	nixos := readNixFile(t, "nixosModules.nix")

	if !strings.Contains(homeMgr, "../internal/install/launchd-agent.js") {
		t.Error("nix/homeManagerModules.nix does not read ../internal/install/launchd-agent.js")
	}
	start := strings.Index(homeMgr, "ProgramArguments = [")
	if start < 0 {
		t.Fatal("nix/homeManagerModules.nix missing ProgramArguments block")
	}
	rest := homeMgr[start:]
	end := strings.Index(rest, "];")
	if end < 0 {
		t.Fatal("nix/homeManagerModules.nix missing end of ProgramArguments block")
	}
	var lastArg string
	for line := range strings.Lines(rest[:end]) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "ProgramArguments") {
			continue
		}
		lastArg = trimmed
	}
	if lastArg != `"`+held+`"` {
		t.Errorf("last ProgramArguments entry in nix/homeManagerModules.nix = %q, want %q", lastArg, `"`+held+`"`)
	}

	prevent := `RestartPreventExitStatus = "` + held + `"`
	if n := strings.Count(homeMgr, prevent); n != 1 {
		t.Errorf("nix/homeManagerModules.nix has %d occurrences of %q, want 1", n, prevent)
	}
	if n := strings.Count(nixos, prevent); n != 2 {
		t.Errorf("nix/nixosModules.nix has %d occurrences of %q, want 2 (native and container)", n, prevent)
	}
}

func TestCgroupReaperAndNixSystemdUnitsMatch(t *testing.T) {
	wantReaper := `-/bin/sh -c 'c=; while IFS= read -r l; do case $$l in 0::*) c=$${l#0::};; esac; done < /proc/self/cgroup; case $$c in */*.service) while read -r p; do [ "$$p" = "$$$$" ] || kill -9 "$$p" 2>/dev/null; done < "/sys/fs/cgroup$$c/cgroup.procs";; esac; exit 0'`
	if cgroupReaper() != wantReaper {
		t.Fatalf("cgroupReaper =\n%s\nwant:\n%s", cgroupReaper(), wantReaper)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(cgroupReaper(), "-/bin/sh -c '"), "'")
	for _, bad := range []string{"%", "\n", "'"} {
		if strings.Contains(body, bad) {
			t.Errorf("cgroupReaper script body contains forbidden %q: %s", bad, body)
		}
	}

	common := readNixFile(t, "common.nix")
	if !strings.Contains(common, "../internal/install/cgroup-reaper.sh") {
		t.Error("nix/common.nix does not read ../internal/install/cgroup-reaper.sh")
	}

	restart := strconv.Itoa(launch.RestartExit)
	held := strconv.Itoa(HeldExit)
	stopSecs := strconv.Itoa(int(defaultStop.Seconds()))
	nativeKeys := []string{
		`Type = "notify"`,
		`NotifyAccess = "main"`,
		`WatchdogSec = 120`,
		`RestartForceExitStatus = "` + restart + `"`,
		`SuccessExitStatus = "` + restart + `"`,
		`RestartPreventExitStatus = "` + held + `"`,
		`TimeoutStopSec = ` + stopSecs,
		`StartLimitIntervalSec = 0`,
		`ExecStopPost = common.cgroupReaper`,
	}

	homeMgr := readNixFile(t, "homeManagerModules.nix")
	for _, key := range nativeKeys {
		if !strings.Contains(homeMgr, key) {
			t.Errorf("nix/homeManagerModules.nix missing %q", key)
		}
	}

	nixos := readNixFile(t, "nixosModules.nix")
	nativeStart := strings.Index(nixos, "lib.mkIf (!cfg.container.enable)")
	containerStart := strings.Index(nixos, "lib.mkIf cfg.container.enable")
	if nativeStart < 0 || containerStart < 0 || containerStart <= nativeStart {
		t.Fatalf("could not locate native (%d) and container (%d) blocks in nix/nixosModules.nix", nativeStart, containerStart)
	}
	nativeBlock := nixos[nativeStart:containerStart]
	containerBlock := nixos[containerStart:]

	for _, key := range nativeKeys {
		if !strings.Contains(nativeBlock, key) {
			t.Errorf("nix/nixosModules.nix native service missing %q", key)
		}
	}
	for _, key := range []string{
		`RestartForceExitStatus = "` + restart + `"`,
		`SuccessExitStatus = "` + restart + `"`,
		`RestartPreventExitStatus = "` + held + `"`,
	} {
		if !strings.Contains(containerBlock, key) {
			t.Errorf("nix/nixosModules.nix container service missing %q", key)
		}
	}
	if strings.Contains(containerBlock, `Type = "notify"`) {
		t.Error("nix/nixosModules.nix container service must not set Type = \"notify\"")
	}
}
