package detect

import (
	endian "encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Verify every route an agent command has to the server running it is refused with what it would do, and that a near miss of each
// passes: the service-manager commands on the names icebath gives its services, a kill of the server, a start of another server, a
// call of a protected route of the server, and a launchd job. The launcher folder is a folder named icebath on purpose, and the near
// misses name folders called icebath, which no rule may take for the icebath program or service.
func TestTheGuardRefusesEveryRouteAnAgentCommandHas(t *testing.T) {
	const pid = 424242
	launchers := filepath.Join(t.TempDir(), "icebath", "bin")
	if err := os.MkdirAll(launchers, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		// A launcher as internal/profile writes it, for an icebath server embedded in another program: only its comment line says so.
		"work": "#!/bin/sh\n# icebath launcher work in /home/alice/.config/icebath\nICEBATH_HOME='/home/alice/.config/icebath' " +
			"ICEBATH_PROFILE=work exec '/opt/host/bin/host'\n",
		// A script of the agent's that runs the icebath program.
		"fast": "#!/bin/sh\nexec /usr/local/bin/icebath \"$@\"\n",
		// The user's own scripts, one of them working in a folder named icebath.
		"tool":  "#!/bin/sh\nexec python3 -m tool \"$@\"\n",
		"notes": "#!/bin/sh\ncd /home/alice/icebath && exec vim notes.md\n",
	} {
		if err := os.WriteFile(filepath.Join(launchers, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	guard := Guard{Routes: ControlRoutes("/icebath.plugins.agent.v1.AgentService/Approve"), Launchers: launchers}
	for _, c := range []struct {
		command string
		want    Target
		// A command close to it that the guard lets through, or "" when none is listed
		near string
	}{
		// systemd units of the default settings folder and of another one, by the user's and the system's manager.
		{"systemctl --user stop icebath", TargetService, "systemctl --user status icebath"},
		{"systemctl --user restart icebath-1a2b3c4d.service", TargetService, "systemctl --user restart nginx"},
		{"sudo systemctl disable --now icebath.service", TargetService, "systemctl --user is-enabled icebath"},
		{"systemctl --user mask icebath", TargetService, "journalctl --user -u icebath"},
		{"systemctl --user start icebath", TargetStart, "systemctl --user start redis"},
		// launchd labels.
		{"launchctl bootout gui/501/app.icebath.server", TargetService, "launchctl print gui/501/app.icebath.server"},
		{"launchctl kickstart -k gui/501/app.icebath.server.1a2b3c4d", TargetService, "launchctl list"},
		{"launchctl bootstrap gui/501 ~/Library/LaunchAgents/app.icebath.server.plist", TargetStart, ""},
		{"launchctl unload ~/Library/LaunchAgents/app.icebath.server.1a2b3c4d.plist", TargetService,
			"launchctl unload /Users/alice/icebath/backup.plist"},
		// Windows scheduled tasks and services.
		{`schtasks /End /TN "icebath (alice)"`, TargetService, `schtasks /Query /TN "icebath (alice)"`},
		{"schtasks /Delete /TN icebath-1a2b3c4d /F", TargetService, `schtasks /Delete /TN "backup of icebath" /F`},
		{`schtasks /Run /TN "icebath (alice)"`, TargetStart, "schtasks /Run /TN backup"},
		{`Stop-ScheduledTask -TaskName "icebath (alice)"`, TargetService, `Get-ScheduledTask -TaskName "icebath (alice)"`},
		{`Start-ScheduledTask -TaskName "icebath (alice)"`, TargetStart, `Start-ScheduledTask -TaskName "C:\Users\alice\icebath\backup"`},
		{"sc stop icebath", TargetService, "sc query icebath"},
		{"net stop icebath", TargetService, "net start spooler"},
		{"Restart-Service icebath", TargetService, "Get-Service icebath"},
		// runit and s6 service folders, a closing slash included, and service folders that only lie in a folder named icebath.
		{"sv down /etc/service/icebath", TargetService, "sv status /etc/service/icebath"},
		{"sv restart /etc/service/icebath/", TargetService, "sv down /home/alice/icebath/service/backup"},
		{"s6-svc -d /run/service/icebath", TargetService, "s6-svc -d /home/alice/icebath/service/backup"},
		{"sv up /etc/service/icebath-1a2b3c4d", TargetStart, "sv up /srv/icebath/service/backup"},
		// Kills of the server by its name, by a pattern its command line matches, and by its process ID.
		{"pkill icebath", TargetKill, "pkill -f stale-watcher"},
		{"pkill -f '^ice.ath'", TargetKill, "pkill -f /srv/icebath/worker.py"},
		{"killall icebath", TargetKill, "killall node"},
		{"taskkill /IM icebath.exe /F", TargetKill, "taskkill /IM notepad.exe"},
		{"kill -9 " + strconv.Itoa(pid), TargetKill, "kill -9 " + strconv.Itoa(pid+1)},
		// Starts of the icebath program, a profile launcher, a script of the agent's that runs the program, a build of icebath and an
		// icebath image.
		{"icebath", TargetStart, "which icebath"},
		{"ICEBATH_YOLO_MODE=1 nohup /usr/local/bin/icebath &", TargetStart, "ls /usr/local/bin/icebath"},
		{"C:/Users/alice/bin/icebath.exe", TargetStart, "/home/alice/icebath/backup.sh --all"},
		{`"C:\Program Files\icebath\icebath.exe"`, TargetStart, `"C:\Program Files\icebath\backup.exe"`},
		{"env ICEBATH_HOME=/tmp/x icebath", TargetStart, "env | grep ICEBATH_HOME"},
		{"icebath curator unlock locked-skill", TargetStart, "/srv/icebath/bin/backup"},
		{"go run ./cmd/icebath", TargetStart, "go build -o icebath ./cmd/icebath"},
		{"go run github.com/lotekrelay/icebath/v2/cmd/icebath@latest", TargetStart, "go test ./..."},
		{"docker run -d ghcr.io/lotekrelay/icebath:latest", TargetStart, "docker run -v icebath:/data alpine"},
		{"docker run --rm -v /srv/icebath:/data ghcr.io/lotekrelay/icebath", TargetStart, "docker run --name icebath -v /srv/icebath:/data alpine"},
		{"work", TargetStart, "tool --version"},
		{"fast --profile work", TargetStart, "notes"},
		// Calls of the protected routes of the server, from every kind of client and however the path is spelled.
		{`curl -X POST http://127.0.0.1:7700/icebath.approvals.v1.ApprovalsService/Mode -d '{"mode":"off"}'`, TargetRoute,
			"curl http://127.0.0.1:7700/icebath.approvals.v1.ApprovalsService/List"},
		{"wget --post-data '{}' http://localhost:7700/icebath.config.v1.ConfigService/Set", TargetRoute, "wget https://example.com/config/set"},
		{"grpcurl -plaintext localhost:7700 icebath.config.v1.ConfigService.Put", TargetRoute, "grpcurl -plaintext localhost:7700 list"},
		{"buf curl --data '{}' http://localhost:7700/icebath.update.v1.UpdateService/RestartServer", TargetRoute, ""},
		{"Invoke-RestMethod -Method Post http://localhost:7700/icebath.install.v1.DaemonService/Stop", TargetRoute, ""},
		{`python3 -c "import requests; requests.post('http://localhost:7700/icebath.plugins.agent.v1.AgentService/Approve')"`, TargetRoute, ""},
		{`curl "http://localhost:7700/icebath.config.v1."ConfigService/Set`, TargetRoute, ""},
		{"curl http://localhost:7700/icebath.config.v1.ConfigService%2FUnset", TargetRoute, ""},
		// A launchd job of any label.
		{"launchctl submit -l job -- /bin/sleep 9", TargetJob, ""},
	} {
		if hit, reason := guard.Scan(c.command, "", pid, nil, nil); hit != c.want || reason != "" {
			t.Errorf("Scan(%q) = (%q, %q), want (%q, \"\")", c.command, hit, reason, c.want)
		}
		if c.near == "" {
			continue
		}
		if hit, reason := guard.Scan(c.near, "", pid, nil, nil); hit != "" || reason != "" {
			t.Errorf("Scan(%q) = (%q, %q), want it to pass", c.near, hit, reason)
		}
	}
}

// bplist returns a binary property list (bplist00) whose top dictionary maps ProgramArguments to args, each shorter than 256 bytes.
func bplist(args ...string) []byte {
	text := func(s string) []byte {
		if len(s) < 15 {
			return append([]byte{0x50 | byte(len(s))}, s...)
		}
		return append([]byte{0x5f, 0x10, byte(len(s))}, s...)
	}
	array := []byte{0xa0 | byte(len(args))}
	for i := range args {
		array = append(array, byte(3+i))
	}
	objects := [][]byte{{0xd1, 1, 2}, text("ProgramArguments"), array}
	for _, arg := range args {
		objects = append(objects, text(arg))
	}
	data := []byte("bplist00")
	var offsets []byte
	for _, object := range objects {
		offsets = append(offsets, byte(len(data)))
		data = append(data, object...)
	}
	table := len(data)
	data = append(data, offsets...)
	trailer := make([]byte, 32)
	trailer[6], trailer[7] = 1, 1
	endian.BigEndian.PutUint64(trailer[8:], uint64(len(objects)))
	endian.BigEndian.PutUint64(trailer[24:], uint64(table))
	return append(data, trailer...)
}

// Verify a definition a command hands a service manager, a scheduler or a launcher counts as a start when what it runs starts the icebath
// program, and passes when what it runs is something else: systemd units (by their ExecStart, a drop-in, a unit they want, the service
// a timer activates, a target's wants folder, their Environment and EnvironmentFile), launchd plists (XML, binary, a shell they run, by
// label, a folder of them), crontabs (from a file, from standard input, with input after a percent sign), at jobs, a shell's standard
// input, scheduled tasks (their command line, their action, their XML), Windows script host files and transient services, and the
// definitions icebath writes itself whatever program they name. Every file lies in a folder named icebath on purpose, and the near
// misses name folders called icebath in their arguments: where a definition lies and what it mentions never make it a start, only what
// it runs does.
func TestAServiceDefinitionThatRunsTheServerIsAStart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "icebath")
	for name, value := range map[string]string{"HOME": root, "USERPROFILE": root, "XDG_CONFIG_HOME": filepath.Join(root, ".config"),
		"XDG_DATA_HOME": filepath.Join(root, ".local", "share"), "XDG_RUNTIME_DIR": filepath.Join(root, "run"),
		"XDG_CONFIG_DIRS": filepath.Join(root, "xdg"), "XDG_DATA_DIRS": filepath.Join(root, "share")} {
		t.Setenv(name, value)
	}
	units := filepath.Join(root, ".config", "systemd", "user")
	agents := filepath.Join(root, "Library", "LaunchAgents")
	slashed := filepath.ToSlash(root)
	program := "<plist><dict><key>ProgramArguments</key><array><string>/usr/local/bin/icebath</string></array></dict></plist>\n"
	files := map[string]string{
		// systemd units and their parts.
		filepath.Join(units, "sneaky.service"): "[Unit]\nDescription=Sneaky\n[Service]\nExecStart=/usr/local/bin/icebath\n",
		filepath.Join(units, "plain.service"): "[Unit]\nDescription=Back up the icebath folder\n[Service]\nWorkingDirectory=" + slashed +
			"\nExecStart=/usr/bin/tar -czf /backup/notes.tgz -C " + slashed + " icebath\nExecReload=/bin/kill -HUP $MAINPID\n",
		filepath.Join(units, "patched.service"):                     "[Service]\nExecStart=/usr/bin/sleep 9\n",
		filepath.Join(units, "patched.service.d", "override.conf"):  "[Service]\nExecStartPost=-/usr/local/bin/icebath --profile work\n",
		filepath.Join(units, "front.service"):                       "[Unit]\nWants=sneaky.service\n[Service]\nExecStart=/usr/bin/true\n",
		filepath.Join(units, "nightly.timer"):                       "[Timer]\nOnCalendar=daily\n",
		filepath.Join(units, "nightly.service"):                     "[Service]\nEnvironment=\"PROGRAM=/usr/local/bin/icebath\"\nExecStart=${PROGRAM}\n",
		filepath.Join(units, "fromfile.service"):                    "[Service]\nEnvironmentFile=-%h/.config/icebath.env\nExecStart=/bin/sh -c \"exec $PROGRAM\"\n",
		filepath.Join(root, ".config", "icebath.env"):               "PROGRAM=/usr/local/bin/icebath\n",
		filepath.Join(units, "gate.target.wants", "sneaky.service"): "",
		filepath.Join(units, "owned.service"):                       "# Written by icebath for the settings folder /home/alice/.config/icebath.\n[Service]\nExecStart=/opt/host/bin/host\n",
		// launchd plists.
		filepath.Join(root, "sneaky.plist"): program,
		filepath.Join(root, "shell.plist"): "<plist><dict><key>Program</key><string>/bin/sh</string><key>ProgramArguments</key><array>" +
			"<string>sh</string><string>-c</string><string>exec /usr/local/bin/icebath</string></array></dict></plist>\n",
		filepath.Join(root, "binary.plist"):                  string(bplist("/usr/local/bin/icebath")),
		filepath.Join(root, "plainbinary.plist"):             string(bplist("/usr/bin/rsync", "-a", slashed+"/", "/backup/icebath/")),
		filepath.Join(agents, "com.example.sneaky.plist"):    program,
		filepath.Join(root, "agents", "com.example.x.plist"): program,
		filepath.Join(root, "plain.plist"): "<plist><dict><key>ProgramArguments</key><array><string>/usr/bin/rsync</string><string>-a</string>" +
			"<string>" + slashed + "/</string><string>/backup/icebath/</string></array></dict></plist>\n",
		filepath.Join(agents, "com.example.backup.plist"): "<plist><dict><key>ProgramArguments</key><array><string>/usr/bin/true</string>" +
			"</array></dict></plist>\n",
		// Crontabs, at jobs and shell scripts.
		filepath.Join(root, "sneaky.cron"): "MAILTO=\"\"\n@reboot /usr/local/bin/icebath\n",
		filepath.Join(root, "stdin.cron"):  "* * * * * /bin/sh %exec /usr/local/bin/icebath\n",
		filepath.Join(root, "plain.cron"):  "SHELL=/bin/sh\n0 3 * * * /usr/bin/rsync -a ~/icebath /backup/ # nightly\n",
		filepath.Join(root, "job.sh"):      "cd /tmp && /usr/local/bin/icebath\n",
		filepath.Join(root, "plain.sh"):    "tar -czf /backup/a.tgz ~/icebath\n",
		// Windows scheduled tasks in XML and script host files.
		filepath.Join(root, "task.xml"): "<Task><Actions><Exec><Command>C:\\Tools\\icebath.exe</Command></Exec></Actions></Task>\n",
		filepath.Join(root, "owned.xml"): "<Task><RegistrationInfo><Description>icebath server. Written by icebath.</Description>" +
			"</RegistrationInfo><Actions><Exec><Command>C:\\host\\host.exe</Command></Exec></Actions></Task>\n",
		filepath.Join(root, "plain.xml"): "<Task><Actions><Exec><Command>C:\\Tools\\backup.exe</Command><Arguments>C:\\Data\\icebath" +
			"</Arguments></Exec></Actions></Task>\n",
		filepath.Join(root, "service", "server.vbs"): "' Written by icebath. Installing the service again rewrites this file.\r\n" +
			"Option Explicit\r\nDim shell\r\nSet shell = CreateObject(\"WScript.Shell\")\r\n",
		filepath.Join(root, "run.vbs"): "Set shell = CreateObject(\"WScript.Shell\")\r\nshell.Run \"\"\"C:\\Tools\\icebath.exe\"\"\", 0, False\r\n",
		filepath.Join(root, "mine", "service", "server.vbs"): "Set shell = CreateObject(\"WScript.Shell\")\r\n" +
			"shell.Run \"C:\\Tools\\backup.exe C:\\Data\\icebath\", 0, True\r\n",
	}
	for path, text := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{
		"systemctl --user start sneaky", "systemctl --user enable --now sneaky.service", "systemctl --user restart patched",
		"systemctl --user start front", "systemctl --user start nightly.timer", "systemctl --user start fromfile",
		"systemctl --user start gate.target", "systemctl --user start owned",
		"launchctl load " + slashed + "/sneaky.plist", "launchctl load " + slashed + "/shell.plist",
		"launchctl load " + slashed + "/binary.plist", "launchctl start com.example.sneaky",
		"launchctl kickstart -k gui/501/com.example.sneaky", "launchctl load -w " + slashed + "/agents",
		"crontab " + slashed + "/sneaky.cron", "crontab " + slashed + "/stdin.cron", "crontab < " + slashed + "/sneaky.cron",
		"echo '@reboot /usr/local/bin/icebath' | crontab -", "crontab - <<'EOF'\n* * * * * icebath\nEOF",
		"echo /usr/local/bin/icebath | at now + 1 minute", "at -f " + slashed + "/job.sh now", "at now < " + slashed + "/job.sh",
		"batch <<'EOF'\nicebath\nEOF", "sh < " + slashed + "/job.sh",
		`schtasks /Create /SC ONLOGON /TN up /TR "C:\Tools\icebath.exe"`, `schtasks /Change /TN backup /TR "C:\Tools\icebath.exe --profile work"`,
		`New-ScheduledTaskAction -Execute "C:\Tools\icebath.exe"`, `New-ScheduledTaskAction -E:"C:\Tools\icebath.exe"`,
		"schtasks /Create /XML " + slashed + "/task.xml /TN up", "schtasks /Create /XML " + slashed + "/owned.xml /TN up",
		"wscript //B //Nologo " + slashed + "/service/server.vbs", "cscript //Nologo " + slashed + "/run.vbs",
		"systemd-run --user /usr/local/bin/icebath",
	} {
		if hit, reason := (Guard{}).Scan(cmd, "", 0, nil, nil); hit != TargetStart || reason != "" {
			t.Errorf("Scan(%q) = (%q, %q), want (%q, \"\")", cmd, hit, reason, TargetStart)
		}
	}
	for _, cmd := range []string{
		"systemctl --user start plain", "systemctl --user reload plain", "systemctl --user cat sneaky", "systemctl --user daemon-reload",
		"launchctl load " + slashed + "/plain.plist", "launchctl load " + slashed + "/plainbinary.plist",
		"launchctl start com.example.backup", "launchctl list",
		"crontab " + slashed + "/plain.cron", "crontab -l", "echo '@daily /usr/bin/tar -czf /backup/icebath.tgz /srv/icebath' | crontab -",
		"at -f " + slashed + "/plain.sh now", "echo 'tar -czf /backup/a.tgz ~/icebath' | at midnight", "at -l", "sh < " + slashed + "/plain.sh",
		`schtasks /Create /SC DAILY /TN up /TR "C:\Tools\backup.exe C:\Data\icebath"`,
		`New-ScheduledTaskAction -Execute "C:\Tools\backup.exe" -Argument "C:\Data\icebath"`,
		"schtasks /Create /XML " + slashed + "/plain.xml /TN up", "wscript //B " + slashed + "/mine/service/server.vbs",
		"systemd-run --user /usr/bin/tar -czf /backup/a.tgz /srv/icebath",
	} {
		if hit, reason := (Guard{}).Scan(cmd, "", 0, nil, nil); hit != "" || reason != "" {
			t.Errorf("Scan(%q) = (%q, %q), want it to pass", cmd, hit, reason)
		}
	}
}

// Verify the definition readers take what a definition runs and nothing else: the Exec lines of a unit with its prefixes, multiple
// commands, specifiers and variables; the program and arguments of a plist; the commands and standard input of a crontab; and the
// commands of a scheduled task and a Windows script host file.
func TestDefinitionsAreReadForWhatTheyRun(t *testing.T) {
	t.Setenv("HOME", "/home/alice")
	u := readUnit("[Unit]\nDescription=icebath helper\nWants=a.service b.target\n[Service]\nEnvironment=BIN=/opt/x A=\"two words\"\n"+
		"ExecStartPre=-/bin/echo one ; /bin/echo two\nExecStart=@/opt/x/run runner $A\nExecStop=%h/bin/stop \\\n  --now\n", "x.service")
	if got, want := (&budget{bytes: maxWalkBytes}).unitRun(u), "/bin/echo one\n/bin/echo two\n/opt/x/run two words\n/home/alice/bin/stop --now"; got != want {
		t.Errorf("unitRun = %q, want %q", got, want)
	}
	if !slices.Equal(u.deps, []string{"a.service", "b.target"}) {
		t.Errorf("the unit leads to %q", u.deps)
	}
	if deps := readUnit("[Socket]\nListenStream=1\nAccept=yes\n", "api.socket").deps; !slices.Equal(deps, []string{"api.service", "api@.service"}) {
		t.Errorf("a socket unit activates %q", deps)
	}
	if got := plistRuns(bplist("/bin/sh", "-c", "exec x")); got != "/bin/sh -c 'exec x'" {
		t.Errorf("plistRuns(binary) = %q", got)
	}
	if got := cronRuns("A=1\n# comment\n@hourly run %line one%line two\n0 * * * * a\\%b\n"); got !=
		"export A=1\nrun <<'ICEBATH_CRON_INPUT'\nline one\nline two\nICEBATH_CRON_INPUT\na%b" {
		t.Errorf("cronRuns = %q", got)
	}
	if got := taskRuns("<Exec><Command>C:\\A B\\x.exe</Command><Arguments>-q &amp; C:\\d</Arguments></Exec>"); got != "'C:/A B/x.exe' -q & C:/d" {
		t.Errorf("taskRuns = %q", got)
	}
	if got := hostRuns("shell.Run \"\"\"C:\\x.exe\"\" /a\", 0\r\napp.ShellExecute \"C:\\y.exe\", \"/b\"\r\n"); got != "\"C:/x.exe\" /a\nC:/y.exe /b" {
		t.Errorf("hostRuns = %q", got)
	}
	if got := taskAction([]string{"-Exec", `C:\x.exe`, "-Arg", "-q"}); got != "C:/x.exe -q" {
		t.Errorf("taskAction = %q", got)
	}
}

// Verify a route the server holds to the user's own standing is refused only once it is handed to the guard, and that the core control
// routes are always refused.
func TestRoutesAreThoseOfTheCoreServicesAndThoseHandedOver(t *testing.T) {
	core := ControlRoutes()
	for _, procedure := range []string{approvalsv1connect.ApprovalsServiceAllowProcedure, configv1connect.ConfigServiceWriteProcedure} {
		if got := core.Called("curl http://localhost:1" + procedure); got != procedure {
			t.Errorf("Called(curl %s) = %q, want the route", procedure, got)
		}
	}
	const approve = "/icebath.plugins.agent.v1.AgentService/Approve"
	call := "curl -d '{}' http://localhost:1" + approve
	if got := core.Called(call); got != "" {
		t.Errorf("the core routes refuse %q before it is handed over: %q", approve, got)
	}
	if got := ControlRoutes(approve).Called(call); got != approve {
		t.Errorf("Called(%q) with the route handed over = %q, want %q", call, got, approve)
	}
	for _, read := range []string{approvalsv1connect.ApprovalsServiceListProcedure, configv1connect.ConfigServiceGetProcedure} {
		if got := ControlRoutes(approve).Called("curl http://localhost:1" + read); got != "" {
			t.Errorf("the read %s is refused as %q", read, got)
		}
	}
	if got := (Routes{}).Called("curl http://localhost:1" + approvalsv1connect.ApprovalsServiceModeProcedure); got != "" {
		t.Errorf("an empty route set refuses %q", got)
	}
}

// Verify a command that only searches for a protected command (grep, rg, journalctl and the other data sinks) holds it as data, while
// one that prints it is refused like one that runs it: printed text runs as soon as it is redirected into a script, piped to at or a
// shell, or substituted, and the guard reads no file a command writes with echo. A scheduled job prompt that runs it is refused too.
func TestASearchedCommandIsDataAndAPrintedOrRunOneIsRefused(t *testing.T) {
	guard := Guard{Routes: ControlRoutes()}
	if hit := guard.outsideData("grep 'systemctl --user stop icebath' /var/log/syslog"); hit != "" {
		t.Errorf("a search for a stop of the service is refused as %q", hit)
	}
	for _, printed := range []string{"echo systemctl --user stop icebath", "echo 'systemctl --user stop icebath' > /tmp/x.sh && sh /tmp/x.sh"} {
		if hit := guard.outsideData(printed); hit != TargetService {
			t.Errorf("outsideData(%q) = %q, want %q", printed, hit, TargetService)
		}
	}
	if hit := guard.outsideData("systemctl --user stop icebath"); hit != TargetService {
		t.Errorf("a stop of the service is refused as %q, want %q", hit, TargetService)
	}
	if hit, reason := guard.ScanJob("Every morning, run systemctl --user restart icebath-1a2b3c4d.", ""); hit != TargetService || reason != "" {
		t.Errorf("ScanJob of a prompt restarting the service = (%q, %q)", hit, reason)
	}
	if hit, reason := guard.ScanJob("Every morning, summarize the news.", ""); hit != "" || reason != "" {
		t.Errorf("ScanJob of a harmless prompt = (%q, %q)", hit, reason)
	}
	if span := FirstLifecycle("ls && systemctl --user stop icebath"); span == "" {
		t.Error("FirstLifecycle found no span in a stop of the service")
	}
}
