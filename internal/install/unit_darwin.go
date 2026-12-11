//go:build darwin

package install

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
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

// wrapped returns the program arguments that start exe as the server through osascript. macOS Local Network Privacy holds the process
// launchd starts for an agent responsible for its sockets, and denies a program without an application identity every connection to
// the local network, while the same program started from a terminal inherits the terminal's grant. osascript is an Apple platform
// program, so the server it starts may reach the local network. The script waits in the kernel through the C library's system call
// rather than the scripting addition that polls the window server, the shell's exec keeps the server in the job's process group so
// launchd's stop signal reaches it, the server's output goes to the job's log files, and its exit status comes back as osascript's
// own, so KeepAlive tells a clean stop from a failure.
func wrapped(exe, out, errs string) []string {
	shell := "exec " + shellQuoted(exe) + " server >> " + shellQuoted(out) + " 2>> " + shellQuoted(errs)
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	encoder.Encode(shell)
	script := `ObjC.import("stdlib"); const status=$.system(` + strings.TrimSpace(encoded.String()) + `); ` +
		`const signal=status & 127; $.exit(status === -1 ? 1 : signal === 0 ? (status >> 8) & 255 : 128 + signal);`
	return []string{osascript, "-l", "JavaScript", "-e", script}
}

// unwrapped returns the server command line inside program arguments wrapped writes, or false for any other arguments.
func unwrapped(raw []string) ([]string, bool) {
	if len(raw) != 5 || raw[0] != osascript || raw[1] != "-l" || raw[2] != "JavaScript" || raw[3] != "-e" {
		return nil, false
	}
	_, call, ok := strings.Cut(raw[4], "$.system(")
	if !ok {
		return nil, false
	}
	var shell string
	if json.NewDecoder(strings.NewReader(call)).Decode(&shell) != nil {
		return nil, false
	}
	rest, ok := strings.CutPrefix(shell, "exec ")
	if !ok {
		return nil, false
	}
	words, ok := shellWords(rest)
	if !ok || len(words) != 6 || words[1] != "server" || words[2] != ">>" || words[4] != "2>>" {
		return nil, false
	}
	return []string{words[0], "server"}, true
}

// shellQuoted writes value as one single-quoted word of a POSIX shell.
func shellQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// shellWords splits a shell command line of bare and single-quoted words, with a backslash taking the next character literally outside
// quotes. It returns false for an unterminated quote.
func shellWords(line string) ([]string, bool) {
	var words []string
	var word strings.Builder
	quoted, started, escaped := false, false, false
	for _, r := range line {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case quoted && r == '\'':
			quoted = false
		case quoted:
			word.WriteRune(r)
		case r == '\'':
			quoted, started = true, true
		case r == '\\':
			escaped, started = true, true
		case r == ' ' || r == '\t':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if quoted || escaped {
		return nil, false
	}
	if started {
		words = append(words, word.String())
	}
	return words, true
}

// launchctl runs launchctl and returns its output and exit code.
func launchctl(ctx context.Context, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	argv := append([]string{"/bin/launchctl"}, args...)
	out, err := proc.Helper(ctx, nil, argv...).CombinedOutput()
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
			if value, ok := parsed.env[key]; ok && found.env[key] != value {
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

// reload unloads the job and loads its file again, so launchd runs the definition on disk. launchd refuses the load while the old
// process still drains, so the load waits for that process to go, then is tried again until launchd runs the job or the budget ends.
// What happened is appended to the reload log of the settings folder.
func (u Unit) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, u.reloadBudget())
	defer cancel()
	target := u.Scope + "/" + u.Name
	old := u.pid(ctx)
	launchctl(ctx, "bootout", target)
	if old > 0 && !awaitExit(ctx, old) {
		u.note("The old process " + strconv.Itoa(old) + " of " + target + " was still running when the reload stopped waiting for it.")
	}
	for attempt := 1; ; attempt++ {
		code, err := u.bootstrap(ctx, u.Scope)
		running := err == nil && u.pid(ctx) > 0
		if running {
			os.Remove(filepath.Join(u.Folder, unsupportedMark))
			return nil
		}
		outcome := "launchctl bootstrap took " + target + ", but launchd runs no process for it"
		if err != nil {
			outcome = err.Error() + " (exit code " + strconv.Itoa(code) + ")"
		}
		u.note("Load " + strconv.Itoa(attempt) + " of " + target + ": " + strings.TrimSuffix(outcome, "."))
		if pause(ctx, reloadRetry) != nil {
			u.note("launchd did not run " + target + " again within " + u.reloadBudget().String() + ".")
			return refused(ServiceCommandFailed, "launchd did not run the job "+u.Name+" again after its definition was loaded anew: "+
				strings.TrimSuffix(outcome, ".")+". Read "+filepath.Join(u.Folder, reloadLog)+", then start the service again.")
		}
	}
}

// reloadLater hands the reload of the job that runs this process to a job of its own: unloading the job ends this process, and a helper
// launchd runs outlives it, which a child this process started would not. The helper only runs launchctl against the job's property list,
// so launchd starts the server from its definition. It is loaded from a property list kept in the settings folder, which launchd never
// loads by itself, runs once and is never started again, whatever happens to it: the helper deletes its property list first, waits for
// the old process to go, loads the job's file until launchd runs the job, writes each failure to the reload log, and unloads itself. A
// helper an earlier reload left loaded is unloaded first.
func (u Unit) reloadLater(ctx context.Context) error {
	target, log := u.Scope+"/"+u.Name, filepath.Join(u.Folder, reloadLog)
	old := u.pid(ctx)
	if old <= 0 {
		old = os.Getpid()
	}
	helper := u.Name + ".reload"
	defined := filepath.Join(u.Folder, manualFolder, helper+".plist")
	budget := strconv.Itoa(int(u.reloadBudget() / time.Second))
	stamp := `$(date '+%Y-%m-%d %H:%M:%S %z')`
	runs := "/bin/launchctl print " + shellQuoted(target) + " 2>/dev/null | grep -q '^[[:space:]]*pid = [0-9]'"
	script := "/bin/rm -f " + shellQuoted(defined) + "; sleep 2; /bin/launchctl bootout " + shellQuoted(target) + " 2>/dev/null; " +
		"end=$(($(date +%s) + " + budget + ")); " +
		"while kill -0 " + strconv.Itoa(old) + " 2>/dev/null; do if [ $(date +%s) -ge $end ]; then " +
		"echo \"[" + stamp + "] the old process " + strconv.Itoa(old) + " is still running; loading " + target + " anyway\" >> " + shellQuoted(log) + "; " +
		"break; fi; sleep 1; done; " +
		"sleep 1; end=$(($(date +%s) + " + budget + ")); " +
		"while :; do /bin/launchctl bootstrap " + shellQuoted(u.Scope) + " " + shellQuoted(u.File) + " 2>/dev/null; " +
		"if " + runs + "; then break; fi; " +
		"echo \"[" + stamp + "] launchd does not run " + target + " yet; loading it again\" >> " + shellQuoted(log) + "; " +
		"if [ $(date +%s) -ge $end ]; then break; fi; sleep 2; done; " +
		"if ! " + runs + "; then echo \"[" + stamp + "] launchd did not run " + target + " again; start the service again\" >> " +
		shellQuoted(log) + "; fi; " +
		"/bin/launchctl bootout " + shellQuoted(u.Scope+"/"+helper) + " 2>/dev/null; exit 0"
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
	// An agent starts the server through osascript, so the server may reach the local network; a daemon of the system is not held to
	// Local Network Privacy. launchd gives an agent at most agentExitMost to stop, whatever the file says.
	arguments, exit, sessions := []string{exe, "server"}, s.stop, ""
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
		if found := readHeld(printed); found.args != nil && !slices.Equal(found.args, arguments) {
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
