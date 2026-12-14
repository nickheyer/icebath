//go:build darwin

package install

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Exit codes of launchctl.
const (
	// The domain does not hold the job: 3 and 113 say the service is not found, 125 that the domain does not support the action.
	launchctlGone   = 3
	launchctlAbsent = 113
	launchctlNoUse  = 125
	// bootstrap refuses a label that is still registered, such as while its last process drains (EIO). A second refusal, like 125,
	// can also mean the domain cannot run jobs at all.
	launchctlBusy = 5
)

// unloaded reports whether launchctl failed because the domain does not hold the job.
func unloaded(code int) bool {
	return code == launchctlGone || code == launchctlAbsent || code == launchctlNoUse
}

// agentExitMost is the longest stop launchd allows a job of an account's own domain, whatever its property list asks for.
const agentExitMost = 60 * time.Second

// osascript is Apple's script runner, which starts the server of an agent so macOS lets the server reach the local network.
const osascript = "/usr/bin/osascript"

// reloadRetry is the pause between two loads of a property list that launchd has not taken yet.
const reloadRetry = 2 * time.Second

// unsupportedMark is the file, inside the settings folder, that remembers launchd refused to run the job in the domain of a sign-in,
// so a later report explains why the service is not running.
var unsupportedMark = filepath.Join("service", "launchd-unsupported")

// reloadLog is the file, inside the settings folder, the reload of a job's definition writes what happened to.
var reloadLog = filepath.Join("service", "launchd-reload.log")

// job is what a launchd property list says about the process it starts.
type job struct {
	label, program, user string
	// printed is the file launchd writes the job's error output to.
	printed string
	// args is the command line of the server, raw the program arguments as the file lists them: they differ for a job that starts the
	// server through the local network wrapper.
	args, raw []string
	env       map[string]string
	// exit is how long launchd lets the job stop, zero when the file does not say.
	exit             time.Duration
	disabled, atLoad bool
	owned            bool
}

// plistNode is one value of a property list: a string, a number, a boolean, an array or a dictionary.
type plistNode struct {
	text  string
	truth bool
	list  []plistNode
	dict  map[string]plistNode
}

// plistValue reads the value that starts at the element start.
func plistValue(decoder *xml.Decoder, start xml.StartElement) (plistNode, error) {
	var node plistNode
	switch start.Name.Local {
	case "true", "false":
		node.truth = start.Name.Local == "true"
		return node, decoder.Skip()
	case "array", "dict":
		key := ""
		if start.Name.Local == "dict" {
			node.dict = map[string]plistNode{}
		}
		for {
			token, err := decoder.Token()
			if err != nil {
				return node, err
			}
			switch element := token.(type) {
			case xml.EndElement:
				return node, nil
			case xml.StartElement:
				if element.Name.Local == "key" && node.dict != nil {
					if err := decoder.DecodeElement(&key, &element); err != nil {
						return node, err
					}
					continue
				}
				value, err := plistValue(decoder, element)
				if err != nil {
					return node, err
				}
				if node.dict != nil {
					node.dict[key] = value
				} else {
					node.list = append(node.list, value)
				}
			}
		}
	}
	return node, decoder.DecodeElement(&node.text, &start)
}

// readJob parses an XML launchd property list. It returns false for a file that is not a readable XML property list with a label.
func readJob(file string) (job, bool) {
	var parsed job
	data, ok := readDefinition(file)
	if !ok {
		return parsed, false
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = false
	for {
		token, err := decoder.Token()
		if err != nil {
			return parsed, false
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "dict" {
			continue
		}
		root, err := plistValue(decoder, start)
		if err != nil && !errors.Is(err, io.EOF) {
			return parsed, false
		}
		parsed = job{label: root.dict["Label"].text, program: root.dict["Program"].text, user: root.dict["UserName"].text,
			printed:  root.dict["StandardErrorPath"].text,
			disabled: root.dict["Disabled"].truth, atLoad: root.dict["RunAtLoad"].truth, env: map[string]string{},
			owned: bytes.Contains(data, []byte("<!-- "+ownedMark))}
		for _, argument := range root.dict["ProgramArguments"].list {
			parsed.raw = append(parsed.raw, argument.text)
		}
		parsed.args = parsed.raw
		if inner, ok := unwrapped(parsed.raw); ok {
			parsed.args = inner
		}
		if n, err := strconv.Atoi(strings.TrimSpace(root.dict["ExitTimeOut"].text)); err == nil && n > 0 {
			parsed.exit = time.Duration(n) * time.Second
		}
		for key, value := range root.dict["EnvironmentVariables"].dict {
			parsed.env[key] = value.text
		}
		return parsed, parsed.label != ""
	}
}

// wrapped returns the program arguments that start exe under a launchd agent via osascript. macOS Local Network Privacy attributes an
// agent's sockets to the root process launchd spawns and blocks LAN connections from binaries without an application identity. Because
// osascript is an Apple platform binary, spawning the server through NSTask preserves local network access. osascript ignores stop
// signals, waits on a kernel event queue without polling WindowServer, forwards SIGTERM to the server until the queue reports the
// server's exit, which ends the wait whether or not NSTask has noticed it yet, and maps HeldExit to 0 so KeepAlive leaves a held
// settings folder stopped.
func wrapped(exe, out, errs string) []string {
	held := strconv.Itoa(HeldExit)
	script := `ObjC.import("Foundation"); ObjC.import("stdlib"); ` +
		`ObjC.bindFunction("signal", ["unsigned long", ["int", "unsigned long"]]); ` +
		`ObjC.bindFunction("kill", ["int", ["int", "int"]]); ` +
		`ObjC.bindFunction("kqueue", ["int", []]); ` +
		`ObjC.bindFunction("kevent", ["int", ["int", "void *", "int", "void *", "int", "unsigned long"]]); ` +
		`function ev(id, f, ff) { return [id & 255, (id >>> 8) & 255, (id >>> 16) & 255, (id >>> 24) & 255, 0, 0, 0, 0, ` +
		`f & 255, (f >>> 8) & 255, 1, 0, ff & 255, (ff >>> 8) & 255, (ff >>> 16) & 255, (ff >>> 24) & 255, ` +
		`0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]; } ` +
		`function bytes(b) { const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"; let s = ""; ` +
		`for (let i = 0; i < b.length; i += 3) { const n = (b[i] << 16) | ((b[i + 1] || 0) << 8) | (b[i + 2] || 0); ` +
		`s += a[(n >> 18) & 63] + a[(n >> 12) & 63] + (i + 1 < b.length ? a[(n >> 6) & 63] : "=") + (i + 2 < b.length ? a[n & 63] : "="); } ` +
		`return $.NSData.alloc.initWithBase64EncodedStringOptions($(s), 0); } ` +
		`function filter(d) { const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"; ` +
		`const s = ObjC.unwrap(d.base64EncodedStringWithOptions(0)); return ((a.indexOf(s[10]) << 6) | a.indexOf(s[11])) & 255; } ` +
		`function logHandle(path) { const fm = $.NSFileManager.defaultManager; const p = $(path); ` +
		`if (!fm.fileExistsAtPath(p)) fm.createFileAtPathContentsAttributes(p, $.NSData.data, null); ` +
		`const h = $.NSFileHandle.fileHandleForWritingAtPath(p); if (h && !h.isNil()) h.seekToEndOfFile(); return h; } ` +
		`function run(argv) { const kq = $.kqueue(); const task = $.NSTask.alloc.init; ` +
		`task.launchPath = $(argv[0]); task.arguments = $(["server"]); ` +
		`if (argv[1]) { const h = logHandle(argv[1]); if (h && !h.isNil()) task.standardOutput = h; } ` +
		`if (argv[2]) { const h = logHandle(argv[2]); if (h && !h.isNil()) task.standardError = h; } ` +
		`try { task.launch(); } catch (e) { $.exit(1); } ` +
		`const pid = task.processIdentifier; $.signal(15, 1); $.signal(2, 1); $.signal(1, 1); ` +
		`if (kq >= 0 && pid > 0) { const buf = $.NSMutableData.dataWithLength(32); ` +
		`const watched = bytes(ev(15, -6, 0).concat(ev(2, -6, 0), ev(1, -6, 0), ev(pid, -5, 0x80000000))); ` +
		`if ($.kevent(kq, watched.bytes, 4, buf.mutableBytes, 0, 0) === 0) { for (;;) { ` +
		`const n = $.kevent(kq, buf.mutableBytes, 0, buf.mutableBytes, 1, 0); if (n < 0 || n > 0 && filter(buf) === 251) break; ` +
		`if (n > 0) $.kill(pid, 15); } } } ` +
		`task.waitUntilExit(); const status = task.terminationStatus; ` +
		`const code = task.terminationReason === 2 ? 128 + status : status; $.exit(code === ` + held + ` ? 0 : code); }`
	return []string{osascript, "-l", "JavaScript", "-e", script, exe, out, errs}
}

// wrappedDaemon returns the program arguments that start exe under a system launchd daemon: the shell forwards stop signals to the
// server, waits for it to finish draining, and maps HeldExit to 0 so KeepAlive leaves a held settings folder stopped. A trapped signal
// ends a wait early with a status above 128, so the shell waits again while the server runs, and the status is taken from the wait that
// saw the server end, since a shell may not answer a second wait for a child it already reaped.
func wrappedDaemon(exe string) []string {
	script := `trap 'kill -TERM "$p" 2>/dev/null' TERM INT HUP; "$1" server & p=$!; ` +
		`while :; do wait "$p"; c=$?; [ "$c" -gt 128 ] && kill -0 "$p" 2>/dev/null || break; done; ` +
		`[ "$c" -eq ` + strconv.Itoa(HeldExit) + ` ] && exit 0; exit "$c"`
	return []string{"/bin/sh", "-c", script, "_", exe}
}

// unwrapped extracts the inner server command line from program arguments built by wrapped or wrappedDaemon, returning false for other
// command lines.
func unwrapped(raw []string) ([]string, bool) {
	switch {
	case len(raw) == 8 && raw[0] == osascript && raw[1] == "-l" && raw[2] == "JavaScript" && raw[3] == "-e" && raw[5] != "":
		return []string{raw[5], "server"}, true
	case len(raw) == 5 && raw[0] == "/bin/sh" && raw[1] == "-c" && raw[3] == "_" && raw[4] != "":
		return []string{raw[4], "server"}, true
	}
	return nil, false
}

// shellQuoted writes value as one single-quoted word of a POSIX shell.
func shellQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func serviceCommand(ctx context.Context, argv ...string) *exec.Cmd {
	return proc.Helper(ctx, nil, argv...)
}

// launchctl runs launchctl and returns its output and exit code.
func launchctl(ctx context.Context, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	argv := append([]string{"/bin/launchctl"}, args...)
	out, err := serviceCommand(ctx, argv...).CombinedOutput()
	if err == nil {
		return string(out), 0, nil
	}
	code := -1
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exit.ExitCode()
	}
	return string(out), code, managerError(argv, out, err)
}

// domains lists the launchd domains a job of this account can be loaded in: the desktop session first, then the account's
// background domain, which is the only one a remote sign-in has.
func domains() []string {
	uid := strconv.Itoa(os.Getuid())
	return []string{"gui/" + uid, "user/" + uid}
}

// agentDomain returns the domain an agent with label is loaded in, else the one a load from this sign-in goes to: the desktop session
// when launchd manages one for it, else the account's background domain.
func agentDomain(ctx context.Context, label string) string {
	for _, domain := range domains() {
		if _, code, _ := launchctl(ctx, "print", domain+"/"+label); code == 0 {
			return domain
		}
	}
	if manager, _, err := launchctl(ctx, "managername"); err == nil && strings.Contains(manager, "Aqua") {
		return domains()[0]
	}
	return domains()[1]
}

// loadedJob is what launchd holds for a loaded job, from launchctl print: the process it runs, the program arguments and environment of the
// definition it loaded.
type loadedJob struct {
	pid  int
	args []string
	env  map[string]string
	// state is the job's state line, and program its program line.
	state, program string
}

// readHeld parses what launchctl print said about a job. Its blocks open with a "name = {" line and close with "}".
func readHeld(printed string) loadedJob {
	var found loadedJob
	block := ""
	for line := range strings.Lines(printed) {
		trimmed := strings.TrimSpace(line)
		depth := len(line) - len(strings.TrimLeft(line, "\t"))
		switch {
		case block != "" && trimmed == "}" && depth == 1:
			block = ""
		case block == "arguments" && depth == 2:
			found.args = append(found.args, trimmed)
		case block == "environment" && depth == 2:
			if key, value, ok := strings.Cut(trimmed, " => "); ok {
				found.env[key] = value
			}
		case block != "" || depth != 1:
		case strings.HasSuffix(trimmed, " = {"):
			block = strings.TrimSuffix(trimmed, " = {")
			if block == "environment" && found.env == nil {
				found.env = map[string]string{}
			}
		default:
			key, value, ok := strings.Cut(trimmed, " = ")
			if !ok {
				continue
			}
			switch key {
			case "pid":
				found.pid, _ = strconv.Atoi(value)
			case "state":
				found.state = value
			case "program":
				found.program = value
			}
		}
	}
	return found
}

// disabledIn reports whether launchctl disable turned label off in domain.
func disabledIn(ctx context.Context, domain, label string) bool {
	listed, _, _ := launchctl(ctx, "print-disabled", domain)
	return strings.Contains(listed, `"`+label+`" => disabled`) || strings.Contains(listed, `"`+label+`" => true`)
}

func units(ctx context.Context, dir string) ([]Unit, error) {
	account, err := user.Current()
	if err != nil {
		return nil, nil
	}
	own := domains()
	if os.Geteuid() == 0 {
		own = []string{"system"}
	}
	var out []Unit
	for _, place := range []struct {
		folder  string
		domains []string
		// manual marks the folder of jobs launchd never loads by itself, which run only when started.
		manual bool
	}{
		{filepath.Join(account.HomeDir, "Library", "LaunchAgents"), domains(), false},
		{"/Library/LaunchAgents", domains(), false},
		{"/Library/LaunchDaemons", []string{"system"}, false},
		{filepath.Join(dir, manualFolder), own, true},
	} {
		files, _ := filepath.Glob(filepath.Join(place.folder, "*.plist"))
		for _, file := range files {
			parsed, ok := readJob(file)
			if !ok || !serves(parsed.args) {
				continue
			}
			runs := account
			if place.domains[0] == "system" {
				who := parsed.user
				if who == "" {
					who = "root"
				}
				if runs, err = user.Lookup(who); err != nil {
					continue
				}
			}
			folder, ok := folderOf(func(key string) string { return parsed.env[key] }, runs.HomeDir)
			if !ok || folded(folder) != folded(dir) {
				continue
			}
			unit := Unit{Supervisor: Supervisor{Kind: Launchd, Name: parsed.label, Scope: place.domains[0]}, File: file,
				Program: parsed.args[0], Folder: folder, Owned: parsed.owned, State: UnitStopped, Lingers: place.domains[0] == "system",
				Manual: place.manual && parsed.owned, printed: parsed.printed, search: parsed.env["PATH"], grace: parsed.exit}
			if runs.Uid != account.Uid {
				unit.Account = runs.Username
			}
			loaded := false
			for _, domain := range place.domains {
				printed, code, err := launchctl(ctx, "print", domain+"/"+parsed.label)
				if unloaded(code) {
					continue
				}
				if err != nil {
					return nil, refused(ManagerUnavailable, "launchd did not answer about the job "+parsed.label+", which runs the icebath "+
						"server for this settings folder. "+err.Error())
				}
				each := unit
				each.Scope, each.loaded = domain, true
				if err := each.launchdState(ctx, printed, parsed); err != nil {
					return nil, err
				}
				each.Enabled = each.Enabled && !place.manual
				out, loaded = append(out, each), true
			}
			if !loaded {
				unit.Enabled = parsed.atLoad && !parsed.disabled && !place.manual && !disabledIn(ctx, place.domains[0], parsed.label)
				out = append(out, unit)
			}
		}
	}
	return out, nil
}

// launchdState reads the state of a loaded job from what launchctl print said about it, and whether launchd holds another definition
// than the file, which a rewrite of the file leaves until the job is loaded again.
func (u *Unit) launchdState(ctx context.Context, printed string, parsed job) error {
	found := readHeld(printed)
	switch found.state {
	case "running":
		u.State = UnitRunning
	case "spawn scheduled":
		u.State = UnitStarting
	}
	if found.program != "" && folded(found.program) != folded(parsed.raw[0]) &&
		(parsed.program == "" || folded(found.program) != folded(parsed.program)) {
		return refused(ServiceUnverified, "The launchd job "+u.Name+" runs "+found.program+", which is not the program its file "+u.File+
			" names. Load the file again with launchctl bootout "+u.Scope+"/"+u.Name+" and launchctl bootstrap "+u.Scope+" "+u.File+".")
	}
	if found.args != nil && !slices.Equal(found.args, parsed.raw) {
		u.outdated = true
	}
	if found.env != nil {
		for _, key := range []string{"ICEBATH_HOME", "PATH"} {
			if found.env[key] != parsed.env[key] {
				u.outdated = true
			}
		}
	}
	u.Enabled = parsed.atLoad && !parsed.disabled && !disabledIn(ctx, u.Scope, u.Name)
	return nil
}

// output returns the end of the file launchd writes the job's error output to.
func (u Unit) output(context.Context) string {
	if u.printed == "" {
		return ""
	}
	return fileTail(u.printed)
}

// pid returns the process launchd runs for the loaded job, or zero.
func (u Unit) pid(ctx context.Context) int {
	printed, _, err := launchctl(ctx, "print", u.Scope+"/"+u.Name)
	if err != nil {
		return 0
	}
	return readHeld(printed).pid
}

// mine reports whether the job runs this very process, which an unload of the job would end.
func (u Unit) mine() bool {
	self := Supervised()
	return self.Kind == Launchd && self.Name == u.Name
}

func (u Unit) start(ctx context.Context) error {
	if !u.loaded {
		return u.load(ctx)
	}
	if u.outdated {
		return u.reload(ctx)
	}
	_, code, err := launchctl(ctx, "kickstart", u.Scope+"/"+u.Name)
	if err != nil && unloaded(code) {
		return u.load(ctx)
	}
	if err == nil {
		os.Remove(filepath.Join(u.Folder, unsupportedMark))
	}
	return err
}

// bootstrap hands the property list to launchd in domain. A label launchd still holds, such as one whose last process ended without
// the job being unloaded, refuses the load, so it is unloaded and loaded once more. It returns launchctl's exit code.
func (u Unit) bootstrap(ctx context.Context, domain string) (int, error) {
	_, code, err := launchctl(ctx, "bootstrap", domain, u.File)
	if err != nil && code == launchctlBusy {
		launchctl(ctx, "bootout", domain+"/"+u.Name)
		_, code, err = launchctl(ctx, "bootstrap", domain, u.File)
	}
	return code, err
}

// load hands the property list of an unloaded job to launchd, which starts it at once as RunAtLoad says, trying the account's
// background domain after the desktop session, the only domain a remote sign-in has. A domain launchd cannot run jobs in at all, as on
// recent macOS versions in a session without a desktop, is remembered for the report and refused with what to do instead.
func (u Unit) load(ctx context.Context) error {
	if !u.Enabled && !u.Manual {
		return refused(ServiceDisabled, "launchd has the job "+u.Name+" turned off, so it does not run it. Turn it on with launchctl enable "+
			u.Scope+"/"+u.Name+", then start the service again.")
	}
	tried := []string{u.Scope}
	if strings.HasPrefix(u.Scope, "gui/") {
		tried = append(tried, "user/"+strings.TrimPrefix(u.Scope, "gui/"))
	}
	var code int
	var err error
	for _, domain := range tried {
		if code, err = u.bootstrap(ctx, domain); err == nil {
			launchctl(ctx, "kickstart", domain+"/"+u.Name)
			os.Remove(filepath.Join(u.Folder, unsupportedMark))
			return nil
		}
	}
	if code == launchctlBusy || code == launchctlNoUse {
		fsx.Write(filepath.Join(u.Folder, unsupportedMark), []byte(strings.Join(tried, " ")+"\n"+time.Now().Format(time.RFC3339)+"\n"), 0o600)
		return refused(ServiceUnsupported, "launchd cannot run the job "+u.Name+" in this sign-in ("+strings.Join(tried, ", ")+"), which recent "+
			"macOS versions refuse in a session without a desktop. Start the service from a desktop sign-in, or keep an icebath server "+
			"running yourself with the command icebath server.")
	}
	return err
}

// remembered says why launchd did not run the service the last time it was asked, when it refused the domain of that sign-in.
func remembered(dir string) []string {
	data, ok := readDefinition(filepath.Join(dir, unsupportedMark))
	if !ok {
		return nil
	}
	where, when, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
	said := "launchd refused to run the service in " + strings.Join(strings.Fields(where), ", ")
	if at, err := time.Parse(time.RFC3339, strings.TrimSpace(when)); err == nil {
		said += " on " + at.Local().Format("January 2 at 15:04")
	}
	return []string{said + ", which recent macOS versions do in a session without a desktop. Start the service from a desktop sign-in, " +
		"or keep an icebath server running yourself with the command icebath server."}
}

func (u Unit) stop(ctx context.Context) error {
	if !u.loaded {
		return nil
	}
	_, code, err := launchctl(ctx, "bootout", u.Scope+"/"+u.Name)
	if unloaded(code) {
		return nil
	}
	return err
}

func (u Unit) restart(ctx context.Context) error {
	if !u.loaded {
		return u.load(ctx)
	}
	if u.outdated {
		// launchd restarts a job from the definition it holds, so a rewritten file takes effect only once the job is loaded again.
		if u.mine() {
			return u.reloadLater(ctx)
		}
		return u.reload(ctx)
	}
	_, code, err := launchctl(ctx, "kickstart", "-k", u.Scope+"/"+u.Name)
	if err != nil && unloaded(code) {
		return u.load(ctx)
	}
	return err
}

// reloadBudget is how long a reload waits for the old process to go and for launchd to take the job again.
func (u Unit) reloadBudget() time.Duration {
	return max(30*time.Second, cmp.Or(u.grace, defaultStop)) + 10*time.Second
}

// reload unloads the job and loads its property list file again so launchd applies the updated definition on disk. Because launchd
// rejects a load while the previous process is still draining, reload waits for old processes to exit, bootstraps the property list once
// launchd accepts it, and kickstarts the job without unloading a spawning process. Diagnostic lines are appended to the settings
// folder's reload log.
func (u Unit) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, u.reloadBudget())
	defer cancel()
	target := u.Scope + "/" + u.Name
	var old []int
	if pid := u.pid(ctx); pid > 0 {
		old = append(old, pid)
	}
	for _, process := range OfSettings(Processes(), u.Folder) {
		if process.Purpose == Server && u.runs(process) && process.PID > 0 && !slices.Contains(old, process.PID) {
			old = append(old, process.PID)
		}
	}
	launchctl(ctx, "bootout", target)
	for _, pid := range old {
		if !awaitExit(ctx, pid) {
			u.note("Old process " + strconv.Itoa(pid) + " for " + target + " was still running when reload stopped waiting.")
		}
	}
	outcome := "launchctl bootstrap accepted " + target + ", but launchd did not start a process for it"
	for attempt := 1; ; attempt++ {
		_, code, err := launchctl(ctx, "bootstrap", u.Scope, u.File)
		if err == nil {
			break
		}
		if _, printedCode, _ := launchctl(ctx, "print", target); printedCode == 0 {
			break
		}
		outcome = err.Error() + " (exit code " + strconv.Itoa(code) + ")"
		u.note("Bootstrap attempt " + strconv.Itoa(attempt) + " for " + target + ": " + strings.TrimSuffix(outcome, "."))
		if pause(ctx, reloadRetry) != nil {
			u.note("launchd did not load " + target + " again within " + u.reloadBudget().String() + ".")
			return refused(ServiceCommandFailed, "launchd did not start the job "+u.Name+" after reloading its definition: "+
				strings.TrimSuffix(outcome, ".")+". Read "+filepath.Join(u.Folder, reloadLog)+", then start the service again.")
		}
	}
	for attempt := 0; ; attempt++ {
		if attempt%4 == 0 {
			launchctl(ctx, "kickstart", target)
		}
		if pid := u.pid(ctx); pid > 0 && !slices.Contains(old, pid) {
			os.Remove(filepath.Join(u.Folder, unsupportedMark))
			return nil
		}
		if pause(ctx, 500*time.Millisecond) != nil {
			u.note("launchd did not start " + target + " again within " + u.reloadBudget().String() + ".")
			return refused(ServiceCommandFailed, "launchd did not start the job "+u.Name+" after reloading its definition: "+
				strings.TrimSuffix(outcome, ".")+". Read "+filepath.Join(u.Folder, reloadLog)+", then start the service again.")
		}
	}
}

// reloadLater delegates reloading this process's own launchd job to a separate transient launchd job, because unloading the active job
// terminates this process. The transient job deletes its own property list first, waits for the old process to exit, bootstraps the
// updated property list, kickstarts and waits for launchd to spawn the new process, logs any failure, and unloads itself.
func (u Unit) reloadLater(ctx context.Context) error {
	target, log := u.Scope+"/"+u.Name, filepath.Join(u.Folder, reloadLog)
	self := os.Getpid()
	old := u.pid(ctx)
	if old <= 0 {
		old = self
	}
	helper := u.Name + ".reload"
	defined := filepath.Join(u.Folder, manualFolder, helper+".plist")
	script := u.reloadLaterScript(target, defined, log, helper, old, self)
	if err := os.MkdirAll(filepath.Dir(defined), 0o700); err != nil {
		return refused(ServiceCommandFailed, "The folder "+filepath.Dir(defined)+" could not be created: "+err.Error()+".")
	}
	text := func(value string) string { return html.EscapeString(value) }
	sessions := ""
	if u.Scope != "system" {
		sessions = "\t<key>LimitLoadToSessionType</key>\n\t<array>\n\t\t<string>Aqua</string>\n\t\t<string>Background</string>\n\t</array>\n"
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
		`<plist version="1.0">` + "\n<dict>\n" +
		"\t<key>Label</key>\n\t<string>" + text(helper) + "</string>\n" +
		"\t<key>ProgramArguments</key>\n\t<array>\n\t\t<string>/bin/sh</string>\n\t\t<string>-c</string>\n\t\t<string>" + text(script) +
		"</string>\n\t</array>\n" + sessions +
		"\t<key>RunAtLoad</key>\n\t<true/>\n" +
		"\t<key>KeepAlive</key>\n\t<false/>\n" +
		"\t<key>LaunchOnlyOnce</key>\n\t<true/>\n" +
		"\t<key>StandardOutPath</key>\n\t<string>" + text(log) + "</string>\n" +
		"\t<key>StandardErrorPath</key>\n\t<string>" + text(log) + "</string>\n" +
		"</dict>\n</plist>\n"
	if err := fsx.Write(defined, []byte(plist), 0o644); err != nil {
		return refused(ServiceCommandFailed, "The reload helper "+defined+" could not be written: "+err.Error()+".")
	}
	launchctl(ctx, "bootout", u.Scope+"/"+helper)
	u.note("Reloading " + target + " through the helper job " + helper + " once this process ends.")
	if _, _, err := launchctl(ctx, "bootstrap", u.Scope, defined); err != nil {
		os.Remove(defined)
		return err
	}
	return nil
}

// reloadLaterScript returns the shell script executed by the transient reload job, with every path and job target single-quoted.
func (u Unit) reloadLaterScript(target, defined, log, helper string, old, self int) string {
	budget := strconv.Itoa(int(u.reloadBudget() / time.Second))
	quotedTarget, quotedLog := shellQuoted(target), shellQuoted(log)
	runs := "/bin/launchctl print " + quotedTarget + " 2>/dev/null | grep -q '^[[:space:]]*pid = [1-9]'"
	loaded := "/bin/launchctl print " + quotedTarget + " >/dev/null 2>&1"
	note := func(format string) string {
		return "printf '[%s] " + format + "\\n' \"$(date '+%Y-%m-%d %H:%M:%S %z')\" " + quotedTarget + " >> " + quotedLog
	}
	return "/bin/rm -f " + shellQuoted(defined) + "; sleep 2; /bin/launchctl bootout " + quotedTarget + " 2>/dev/null; " +
		"end=$(($(date +%s) + " + budget + ")); " +
		"while kill -0 " + strconv.Itoa(old) + " 2>/dev/null || kill -0 " + strconv.Itoa(self) + " 2>/dev/null; do " +
		"if [ $(date +%s) -ge $end ]; then " +
		note("the old process "+strconv.Itoa(old)+" is still running; loading %s anyway") + "; " +
		"break; fi; sleep 1; done; " +
		"sleep 1; end=$(($(date +%s) + " + budget + ")); " +
		"while ! " + loaded + "; do /bin/launchctl bootstrap " + shellQuoted(u.Scope) + " " + shellQuoted(u.File) + " 2>/dev/null && break; " +
		"if " + loaded + "; then break; fi; " +
		note("launchd has not loaded %s yet; trying again") + "; " +
		"if [ $(date +%s) -ge $end ]; then break; fi; sleep 2; done; " +
		"if " + loaded + "; then while :; do /bin/launchctl kickstart " + quotedTarget + " 2>/dev/null; " +
		"for _ in 1 2 3 4; do if " + runs + "; then break 2; fi; sleep 1; done; " +
		"if [ $(date +%s) -ge $end ]; then break; fi; " +
		note("launchd does not run %s yet; kickstarting it again") + "; done; fi; " +
		"if ! " + runs + "; then " + note("launchd did not run %s again; start the service again") + "; fi; " +
		"/bin/launchctl bootout " + shellQuoted(u.Scope+"/"+helper) + " 2>/dev/null; exit 0"
}

// note appends a line to the reload log of the settings folder.
func (u Unit) note(line string) {
	path := filepath.Join(u.Folder, reloadLog)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	file.WriteString("[" + time.Now().Format("2006-01-02 15:04:05 -0700") + "] " + line + "\n")
}

// rewritable reports whether enroll would write this very definition: a daemon of the system as root, an agent of this account
// otherwise.
func (u Unit) rewritable() bool {
	return (u.Scope == "system") == (os.Geteuid() == 0)
}

func backend() (string, string) {
	return Launchd, ""
}

// manualFolder is the folder, inside the settings folder, that holds the property list of a job that runs only when started. launchd
// loads the property lists of the LaunchAgents and LaunchDaemons folders at sign-in or boot, and never one kept here.
const manualFolder = "service"

// enroll writes the definition.
func enroll(ctx context.Context, dir, exe string, s shape) (Unit, []string, error) {
	account, err := user.Current()
	if err != nil {
		return Unit{}, nil, refused(ServiceCommandFailed, "The account of this process could not be read: "+err.Error()+".")
	}
	label := "app.icebath.server" + strings.ReplaceAll(strings.TrimPrefix(unitName(dir), "icebath"), "-", ".")
	system := os.Geteuid() == 0
	unit := Unit{Supervisor: Supervisor{Kind: Launchd, Name: label, Scope: "system"},
		File:    filepath.Join("/Library/LaunchDaemons", label+".plist"),
		Program: exe, Folder: dir, Owned: true, State: UnitStopped, Enabled: true, Lingers: true, grace: s.stop}
	logs := "/Library/Logs"
	if !system {
		unit.Scope, unit.File, unit.Lingers = agentDomain(ctx, label), filepath.Join(account.HomeDir, "Library", "LaunchAgents", label+".plist"), false
		logs = filepath.Join(account.HomeDir, "Library", "Logs")
	}
	// A job that runs only when started keeps its property list where launchd does not load it by itself. The property list of the
	// other kind an earlier install wrote goes, so the folder has one job.
	other := filepath.Join(dir, manualFolder, label+".plist")
	if s.manual {
		unit.File, other = other, unit.File
		unit.Enabled, unit.Manual = false, true
	}
	existing, ok := readJob(unit.File)
	if ok && !existing.owned || !ok && fsx.Lexists(unit.File) {
		return unit, nil, refused(ServiceForeign, "The file "+unit.File+" exists and was not written by icebath. Move it away, then install "+
			"the service again.")
	}
	if ok {
		if err := another(unit.File, existing.env["ICEBATH_HOME"], dir); err != nil {
			return unit, nil, err
		}
	}
	var lines []string
	if existing, ok := readJob(other); ok && existing.owned {
		if err := another(other, existing.env["ICEBATH_HOME"], dir); err != nil {
			return unit, nil, err
		}
		if err := os.Remove(other); err != nil && !errors.Is(err, os.ErrNotExist) {
			return unit, nil, refused(ServiceCommandFailed, "The file "+other+" an earlier install wrote could not be removed: "+err.Error()+".")
		}
		lines = append(lines, "Removed "+other+".")
	}
	text := func(value string) string { return html.EscapeString(value) }
	// The job names the settings folder and the search path this process runs with, so the service finds the same folder and the
	// same programs whatever environment launchd starts it in. Each job writes log files of its own, so the services of two settings
	// folders never write into one file.
	search := strings.TrimSpace(s.search)
	variables := "\t\t<key>ICEBATH_HOME</key>\n\t\t<string>" + text(dir) + "</string>\n"
	if search != "" {
		variables += "\t\t<key>PATH</key>\n\t\t<string>" + text(search) + "</string>\n"
	}
	out, errs := filepath.Join(logs, label+".log"), filepath.Join(logs, label+".err.log")
	unit.printed = errs
	if err := os.MkdirAll(logs, 0o755); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The folder "+logs+" could not be created: "+err.Error()+".")
	}
	// An agent starts the server through osascript for local network access, while a system daemon uses wrappedDaemon to forward stop
	// signals and map HeldExit to 0. launchd caps an agent's stop timeout at agentExitMost.
	arguments, exit, sessions := wrappedDaemon(exe), s.stop, ""
	if !system {
		arguments, exit = wrapped(exe, out, errs), min(s.stop, agentExitMost)
		// An agent loads in the desktop session and in the background domain of a sign-in without one.
		sessions = "\t<key>LimitLoadToSessionType</key>\n\t<array>\n\t\t<string>Aqua</string>\n\t\t<string>Background</string>\n\t</array>\n"
	}
	listed := ""
	for _, argument := range arguments {
		listed += "\t\t<string>" + text(argument) + "</string>\n"
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		"<!-- " + ownedMark + ". Installing the service again rewrites this file. -->\n" +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
		`<plist version="1.0">` + "\n<dict>\n" +
		"\t<key>Label</key>\n\t<string>" + text(label) + "</string>\n" +
		"\t<key>ProgramArguments</key>\n\t<array>\n" + listed + "\t</array>\n" +
		"\t<key>WorkingDirectory</key>\n\t<string>" + text(account.HomeDir) + "</string>\n" +
		"\t<key>EnvironmentVariables</key>\n\t<dict>\n" + variables + "\t</dict>\n" + sessions +
		"\t<key>RunAtLoad</key>\n\t<true/>\n" +
		"\t<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t\t<key>Crashed</key>\n\t\t<true/>\n\t</dict>\n" +
		// A server that keeps failing is started again at most every half minute, so a crash loop cannot flood launchd.
		"\t<key>ThrottleInterval</key>\n\t<integer>30</integer>\n" +
		"\t<key>ExitTimeOut</key>\n\t<integer>" + seconds(exit) + "</integer>\n" +
		"\t<key>StandardOutPath</key>\n\t<string>" + text(out) + "</string>\n" +
		"\t<key>StandardErrorPath</key>\n\t<string>" + text(errs) + "</string>\n" +
		"</dict>\n</plist>\n"
	// A refresh leaves a property list that already reads as this build writes it, so launchd holds on to what it loaded.
	if data, ok := readDefinition(unit.File); s.refresh && ok && string(data) == plist {
		return unit, lines, nil
	}
	if err := os.MkdirAll(filepath.Dir(unit.File), 0o755); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The folder "+filepath.Dir(unit.File)+" could not be created: "+err.Error()+".")
	}
	if err := fsx.Write(unit.File, []byte(plist), 0o644); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The file "+unit.File+" could not be written: "+err.Error()+".")
	}
	lines = append(lines, "Wrote "+unit.File+".")
	if printed, code, _ := launchctl(ctx, "print", unit.Scope+"/"+label); code == 0 {
		unit.loaded = true
		found := readHeld(printed)
		if found.args != nil && !slices.Equal(found.args, arguments) {
			unit.outdated = true
		}
		if found.env != nil && (found.env["ICEBATH_HOME"] != dir || found.env["PATH"] != search) {
			unit.outdated = true
		}
	}
	if s.off {
		unit.Enabled = false
		return unit, append(lines, "Left the launchd job "+label+" turned off, as it was."), nil
	}
	launchctl(ctx, "enable", unit.Scope+"/"+label)
	if unit.outdated {
		lines = append(lines, "launchd still holds the earlier definition of "+label+" and takes this one when the service restarts.")
	}
	switch {
	case s.manual:
		lines = append(lines, "launchd runs the service only when it is started, never at sign-in or boot.")
	case system:
		lines = append(lines, "launchd starts the service when this computer starts.")
	case s.boot:
		lines = append(lines, "launchd starts the service when you sign in. A service of your account cannot run while you are signed out "+
			"on macOS. Install it as root to run it from the moment this computer starts.")
	default:
		lines = append(lines, "launchd starts the service when you sign in.")
	}
	return unit, lines, nil
}

func (u Unit) remove(ctx context.Context) ([]string, error) {
	if err := os.Remove(u.File); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, refused(ServiceCommandFailed, "The file "+u.File+" could not be removed: "+err.Error()+".")
	}
	lines := []string{"Removed " + u.File + "."}
	// Unloading comes last, because it ends this process when this process is the job.
	return lines, u.stop(ctx)
}

// advice has nothing to add on macOS: the report already says when launchd holds an earlier definition or refused the domain.
func advice(Unit) []string {
	return nil
}

// awaken has nothing to bring up on macOS: launchd runs in every sign-in.
func awaken(context.Context) string {
	return ""
}
