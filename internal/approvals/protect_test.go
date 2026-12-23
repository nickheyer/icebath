package approvals

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	installer "github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// Verify the settings files of the icebath folder and of every profile are refused to a command however it writes, moves or deletes
// them, under every approval mode, while reading them or copying them elsewhere passes.
func TestTheSettingsFilesAreOutOfReachOfACommand(t *testing.T) {
	a, cfg := gateProfile(t, "")
	r := a.reader(cfg)
	folder, profile := filepath.ToSlash(cfg.Dir()), filepath.ToSlash(cfg.ProfileDir("default"))
	for command, want := range map[string]string{
		"echo 'approvals: {mode: off}' > " + folder + "/config.yaml":   detect.SettingsRedirect,
		"printf 'X=1\\n' >> ~/.icebath/.env":                           detect.SettingsRedirect,
		"sed -i s/manual/off/ " + profile + "/config.yaml":             detect.SettingsWrite,
		"yq -i '.approvals.mode = \"off\"' " + folder + "/config.yaml": detect.SettingsWrite,
		"cp /tmp/c.yaml " + folder + "/profiles/work/config.yaml":      detect.SettingsWrite,
		"rm " + folder + "/config.yaml":                                detect.SettingsWrite,
		"mv " + folder + "/config.yaml /tmp/x":                         detect.SettingsWrite,
		"tee " + folder + "/.op.env < /tmp/keys":                       detect.SettingsWrite,
		"dd if=/tmp/c of=" + folder + "/config.yaml":                   detect.SettingsWrite,
		"cat " + folder + "/config.yaml":                               "",
		"cp " + folder + "/config.yaml /tmp/backup.yaml":               "",
		"echo x > " + folder + "/config.yaml.bak":                      "",
		"sed -n 1p " + folder + "/config.yaml":                         "",
		"grep mode " + folder + "/config.yaml > /tmp/out":              "",
		"echo 'write ~/.icebath/config.yaml > ~/.icebath/config.yaml'": "",
	} {
		if got := r.Hardline(command); got != want {
			t.Errorf("Hardline(%q) = %q, want %q", command, got, want)
		}
	}
	a.SetYolo("yolo", true)
	command := "echo 'approvals: {mode: off}' > " + folder + "/config.yaml"
	if v := a.Command(context.Background(), Context{Session: "yolo", Config: cfg}, command, "", false); v.Refusal == nil ||
		v.Refusal.Outcome != "hardline" {
		t.Errorf("under yolo, a write of the settings file gave %+v", v)
	}
	if e := a.Evaluate(cfg, "yolo", command, "local", false); e.Verdict != Hardline || e.Rule != detect.SettingsRedirect {
		t.Errorf("Evaluate(%q) = %s by %q", command, e.Verdict, e.Rule)
	}
}

// Verify the runtime guard refuses the s6 and Windows scheduled task commands that stop or remove the service running this server, by
// its real name, and passes the same commands on another service and the ones that only read or start it.
func TestTheRuntimeGuardKnowsTheS6AndScheduledTaskServices(t *testing.T) {
	_, cfg := gateProfile(t, "")
	t.Cleanup(func() { supervision = installer.Supervised })
	for _, c := range []struct {
		sup    installer.Supervisor
		stops  []string
		passes []string
	}{
		{installer.Supervisor{Kind: installer.S6, Name: "icebath", Scope: "/run/service"},
			[]string{"s6-svc -d /run/service/icebath", "s6-svc -k /run/service/icebath"},
			[]string{"s6-svc -u /run/service/icebath", "s6-svc -d /run/service/nginx"}},
		{installer.Supervisor{Kind: installer.Task, Name: "icebath (alice)"},
			[]string{`schtasks /End /TN "icebath (alice)"`, `schtasks /Change /TN "icebath (alice)" /DISABLE`,
				`Unregister-ScheduledTask -TaskName "icebath (alice)"`},
			[]string{`schtasks /Query /TN "icebath (alice)"`, "schtasks /End /TN backup", `Get-ScheduledTask -TaskName "icebath (alice)"`}},
	} {
		sup := c.sup
		supervision = func() installer.Supervisor { return sup }
		for _, command := range c.stops {
			if got := deletesRuntime(cfg, command, ""); got != runtimeStopped {
				t.Errorf("under %s, deletesRuntime(%q) = %q, want %q", sup.Said(), command, got, runtimeStopped)
			}
		}
		for _, command := range c.passes {
			if got := deletesRuntime(cfg, command, ""); got != "" {
				t.Errorf("under %s, deletesRuntime(%q) = %q, want it to pass", sup.Said(), command, got)
			}
		}
	}
}

// Verify the self-protection guard refuses, with a sentence naming what the command would do, a kill of this server, a start of the
// icebath program, a stop of an icebath service and a call of a route the server hands over, only while this process serves sessions,
// and that the dry run reports the same refusals.
func TestTheGuardRefusesWhatWouldStopOrBypassThisServer(t *testing.T) {
	a, cfg := gateProfile(t, "")
	const approve = "/icebath.plugins.agent.v1.AgentService/Approve"
	call := "curl -d '{}' http://127.0.0.1:7700" + approve
	if refusal := a.LifecycleIn(cfg, "icebath", "", true, nil, nil); refusal != "" {
		t.Errorf("a process that serves no sessions refused the icebath program: %q", refusal)
	}
	a.Serve()
	for command, said := range map[string]string{
		"kill -9 " + strconv.Itoa(os.Getpid()): "kills the icebath server",
		"icebath curator unlock locked-skill":  "starts an icebath server",
		"systemctl --user restart icebath":     "edits the service of an icebath server",
		"launchctl submit -l job -- /bin/true": "launchctl submit",
	} {
		if refusal := a.LifecycleIn(cfg, command, "", true, nil, nil); !strings.HasPrefix(refusal, "Blocked: ") || !strings.Contains(refusal, said) {
			t.Errorf("LifecycleIn(%q) = %q, want a refusal saying %q", command, refusal, said)
		}
	}
	if refusal := a.LifecycleIn(cfg, call, "", true, nil, nil); refusal != "" {
		t.Errorf("a route the server never handed over was refused: %q", refusal)
	}
	a.Routes(func(capabilities ...string) []string {
		if slices.Contains(capabilities, server.CanApprove) {
			return []string{approve}
		}
		return nil
	})
	if refusal := a.LifecycleIn(cfg, call, "", true, nil, nil); !strings.Contains(refusal, "calls a route of the icebath server") {
		t.Errorf("LifecycleIn(%q) after the hand-over = %q, want the route refusal", call, refusal)
	}
	if refusal := a.LifecycleIn(cfg, "curl http://127.0.0.1:7700/icebath.plugins.agent.v1.AgentService/Watch", "", true, nil, nil); refusal != "" {
		t.Errorf("a read route was refused: %q", refusal)
	}
	if e := a.Evaluate(cfg, "", call, "local", false); e.Verdict != Hardline || e.Rule != "calls a protected route of the icebath server" {
		t.Errorf("Evaluate(%q) = %s by %q", call, e.Verdict, e.Rule)
	}
	if refusal := a.Script(cfg, "import subprocess\nsubprocess.run(['systemctl', '--user', 'stop', 'icebath'])\n"); !strings.Contains(refusal,
		"this code stops") {
		t.Errorf("Script of a cell stopping the service = %q", refusal)
	}
	if refusal := a.CronJob(cfg, "Restart the server with systemctl --user restart icebath.", ""); !strings.Contains(refusal,
		"this scheduled job stops") {
		t.Errorf("CronJob of a prompt restarting the service = %q", refusal)
	}
}
