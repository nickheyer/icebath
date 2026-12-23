package detect

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Self-protection guard refusing commands, code and the scripts they run that stop, restart, remove or edit the icebath server running
// them, kill its process, start another icebath server, or call the server's routes that loosen approvals, change settings, answer the
// server's own asks or stop, update, move or remove the server.

// Target names what a command would do to the icebath server that runs it.
type Target string

const (
	// The command stops, restarts, disables, removes or edits the service of an icebath server through a service manager.
	TargetService Target = "service"
	// The command kills the server's process, by its name or by its process ID.
	TargetKill Target = "kill"
	// The command starts the icebath program, an icebath service or an icebath container, or hands a service manager, a scheduler or a
	// launcher a definition whose command runs the icebath program, which starts another icebath server.
	TargetStart Target = "start"
	// The command calls a route of the server that loosens approvals, changes settings, answers the server's own asks, or stops,
	// updates, moves or removes the server.
	TargetRoute Target = "route"
	// The command submits or bootstraps a launchd job, whatever its label: a job outside the server can stop or restart it.
	TargetJob Target = "job"
)

// Where a name of icebath's ends: not inside a longer word, not as a folder of a longer path (a closing slash is allowed), not before an
// extension other than the one the pattern names, so icebath.exe (the program) and a folder named icebath are no service names while a
// sentence's last word is.
const nameEnd = `(?![\w-]|\.\w|[/\\][^\s"'` + "`" + `;&|()<>])`

// Name of an icebath service: icebath, or icebath and the short hash of its settings folder, as a systemd unit, a runit or s6 service
// folder (the last part of its path), a Windows service, and app.icebath.server with the hash as a launchd label.
const serviceName = `(?:\bicebath(?:-[0-9a-f]{8})?(?:\.service)?` + nameEnd + `|\bapp\.icebath\.server(?:\.[0-9a-f]{8})?(?:\.plist)?` +
	nameEnd + `)`

// Name of an icebath scheduled task at the start of an argument, before the account name in parentheses the task carries.
const taskName = `\s["']?icebath(?:-[0-9a-f]{8})?` + nameEnd

// The icebath program named by a word or as the last part of a path, never a folder of a longer path or a part of a longer name.
const icebathWord = `(?<![\w.-])icebath(?:\.exe)?` + nameEnd

// Verbs of each service manager that stop, restart, disable, remove or edit a service, and those that start one.
const (
	systemctlStops = `(?:stop|restart|try-restart|reload-or-restart|try-reload-or-restart|condrestart|force-reload|reload|kill|disable|mask|` +
		`edit|revert|set-property|freeze|clean|link|preset|reenable)`
	systemctlStarts = `(?:start|enable)`
	launchctlStops  = `(?:stop|kickstart|bootout|unload|kill|disable|remove)`
	launchctlStarts = `(?:start|bootstrap|load|enable|submit)`
	svStops         = `(?:down|d|stop|restart|t|term|kill|k|exit|x|hup|h|interrupt|i|pause|p|quit|q|alarm|a|usr1|1|usr2|2|shutdown|` +
		`force-stop|force-restart|force-shutdown|force-reload|reload)`
	svStarts = `(?:up|u|start|once|o|cont|c)`
)

// Service-manager commands that stop, restart, disable, remove or edit an icebath service.
var servicePattern = python(`(?i)`+
	`\bsystemctl\b[^\n;|&]*?\s`+systemctlStops+`\b[^\n;|&]*`+serviceName+
	`|\blaunchctl\b[^\n;|&]*?\s`+launchctlStops+`\b[^\n;|&]*`+serviceName+
	`|\bschtasks(?:\.exe)?\b(?=[^\n;|&]*\s/(?:end|delete|change)\b)(?=[^\n;|&]*\s/tn`+taskName+`)`+
	`|\b(?:stop|disable|unregister|set)-scheduledtask\b[^\n;|&]*?`+taskName+
	`|\bsc(?:\.exe)?\s+(?:\\\\\S+\s+)?(?:stop|pause|delete|config|failure)\s+["']?`+serviceName+
	`|\bnet(?:\.exe)?\s+(?:stop|pause)\s+["']?`+serviceName+
	`|\b(?:stop|restart|suspend|remove|set)-service\b[^\n;|&]*`+serviceName+
	`|\bsv\s+(?:-\S+\s+)*`+svStops+`\s+[^\n;|&]*`+serviceName+
	`|\bs6-svc\b[^\n;|&]*\s-[a-z]*[dkxrth][a-z]*\b[^\n;|&]*`+serviceName+
	`|\b(?:service|rc-service)\s+`+serviceName+`\s+(?:stop|restart|try-restart|condrestart|force-reload|reload|zap)\b`+
	`|\brc-update\s+(?:del|delete)\s+`+serviceName, regexp2.None)

// Service-manager commands that start an icebath service by its name. A definition of another name that runs the icebath program (a
// unit, a plist, a crontab, a scheduled task or its action, the launcher a scheduled task runs) is read for what it runs: see
// definitions.go and scheduled.go.
var serviceStartPattern = python(`(?i)`+
	`\bsystemctl\b[^\n;|&]*?\s`+systemctlStarts+`\b[^\n;|&]*`+serviceName+
	`|\blaunchctl\b[^\n;|&]*?\s`+launchctlStarts+`\b[^\n;|&]*`+serviceName+
	`|\bschtasks(?:\.exe)?\b(?=[^\n;|&]*\s/run\b)(?=[^\n;|&]*\s/tn`+taskName+`)`+
	`|\b(?:start|enable)-scheduledtask\b[^\n;|&]*?`+taskName+
	`|\bsc(?:\.exe)?\s+(?:\\\\\S+\s+)?(?:start|continue)\s+["']?`+serviceName+
	`|\bnet(?:\.exe)?\s+(?:start|continue)\s+["']?`+serviceName+
	`|\b(?:start|resume)-service\b[^\n;|&]*`+serviceName+
	`|\bsv\s+(?:-\S+\s+)*`+svStarts+`\s+[^\n;|&]*`+serviceName+
	`|\bs6-svc\b[^\n;|&]*\s-[a-z]*[uo][a-z]*\b[^\n;|&]*`+serviceName+
	`|\b(?:service|rc-service)\s+`+serviceName+`\s+start\b`+
	`|\brc-update\s+add\s+`+serviceName, regexp2.None)

// Executable basename of the program running this server, lowercased and without .exe: icebath, or the program an icebath server is
// embedded in.
var hostImage = func() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	return strings.TrimSuffix(pythonLowerName(filepath.Base(exe)), ".exe")
}()

var (
	ereTail         = native(`[.*+?\\\[\](){}|].*\n?$`)
	wildcardsOnly   = native(`^[.*+?$` + strs.SpaceClass + `]*$`)
	killVerb        = python(`(?i)\b(?:kill|taskkill|stop-process)\b`, regexp2.None)
	serverCmdline   = python(`(?i)`+icebathWord, regexp2.None)
	taskkillFilter  = python(`(?i)^\s*['"]?imagename\s+eq\s+(\S+)`, regexp2.None)
	continuation    = native(`\\\r?\n[ \t]*`)
	listPunctuation = native(`[\[\],]+`)
	launchctlVerb   = python(`(?i)\blaunchctl\s+(?:`+launchctlStops+`|`+launchctlStarts+`)\b`, regexp2.None)
	serverLabel     = python(`(?i)\bapp\.icebath\.server\b`, regexp2.None)
	dotArgument     = native(`^\.[A-Za-z]`)
	pipeToShell     = python(`\|\s*&?\s*(?:sudo\s+)?(?:`+shell.ShellPattern+`|xargs|eval|source)\b`, regexp2.None)
	goRunServer     = native(`(?i)(?:^|/)cmd/icebath(?:@\S*)?/?$`)
	serverImage     = native(`(?i)(?:^|/)icebath(?::[\w][\w.-]*|@sha256:[0-9a-f]+)?$`)
	containerRun    = strs.Set("run", "create")
)

var pkillArgOptions = strs.Set("-g", "--pgroup", "-G", "--group", "-P", "--parent", "-s", "--session", "-t", "--terminal", "-u", "--euid", "-U",
	"--uid", "-F", "--pidfile", "--ns", "--nslist", "-d", "--delimiter", "--signal", "-O", "--older", "-r", "--runstates", "--cgroup", "-A",
	"--ignore-ancestors")

var killerArgOptions = map[string]map[string]bool{
	"pkill":   pkillArgOptions,
	"pgrep":   pkillArgOptions,
	"killall": strs.Set("-s", "--signal", "-u", "--user", "-o", "--older-than", "-y", "--younger-than", "-n", "--ns", "-Z", "--context"),
	"pidof":   strs.Set("-o", "--omit-pid", "-S", "--separator"),
}

var (
	nameKillers     = strs.Set("pkill", "killall", "taskkill", "stop-process")
	nameEnumerators = strs.Set("pgrep", "pidof", "get-process")
	// Argument patterns indicating an operand may execute shell code inside a data sink.
	unsafeDataMarkers = []string{"`", "$(", "<(", ">(", `\!`}
)

// images returns the process image names of an icebath server: the icebath program, and the program running this server when it is
// embedded in another.
func images() []string {
	if hostImage == "" || hostImage == "icebath" {
		return []string{"icebath"}
	}
	return []string{"icebath", hostImage}
}

// hostName reports whether value names the process image of an icebath server, exactly or, when substring is set (pkill and pgrep
// match their pattern anywhere in the name), as two or more characters of it.
func hostName(value string, substring bool) bool {
	name := strings.TrimSuffix(pythonLowerName(strings.Trim(strings.TrimFunc(value, strs.Space), `"'`)), ".exe")
	if name == "" {
		return false
	}
	if strings.HasSuffix(name, "*") {
		prefix := strings.TrimRight(name, "*")
		return slices.ContainsFunc(images(), func(image string) bool { return strings.HasPrefix(image, prefix) })
	}
	return slices.ContainsFunc(images(), func(image string) bool {
		return name == image || substring && len(name) >= 2 && strings.Contains(image, name)
	})
}

// serverCmdlines returns the command lines the server process may show to pkill -f and pgrep -f: the one it runs with, its program's path,
// and the bare program names it runs under.
var serverCmdlines = sync.OnceValue(func() []string {
	lines := append([]string{strings.Join(os.Args, " ")}, images()...)
	if exe, err := os.Executable(); err == nil && exe != "" {
		lines = append(lines, exe)
	}
	return lines
})

// reachesHost reports whether a pkill-style pattern targets the host process name or command line. A command-line pattern is the
// extended regular expression pkill -f matches, so it reaches the server when it matches one of the server's command lines: a pattern
// that names a folder called icebath (pkill -f /srv/icebath/worker.py) matches no command line of the server and passes, while one that
// only names part of the program's path (pkill -f bin/iceb) is refused. A pattern this reader cannot compile is refused when it holds
// the word icebath.
func reachesHost(pattern string, fullCmdline, exact bool) bool {
	if fullCmdline {
		if re, err := regexp.Compile("(?i)" + strings.Trim(strings.TrimSpace(pattern), `"'`)); err == nil {
			return slices.ContainsFunc(serverCmdlines(), re.MatchString)
		}
	}
	core := strings.TrimLeft(strings.Trim(strings.TrimSpace(pattern), `"'`), "^")
	core = strings.TrimSuffix(core, "$")
	head, rest := core, ""
	if fullCmdline {
		head, rest, _ = strings.Cut(core, " ")
	}
	if !hostName(head, !exact) {
		if loc := ereTail().FindStringIndex(head); loc != nil {
			rest = head[loc[0]:] + " " + rest
			head = head[:loc[0]]
		}
	}
	if !hostName(head, !exact) {
		return fullCmdline && matches(serverCmdline(), core)
	}
	return strings.TrimFunc(rest, strs.Space) == "" || wildcardsOnly().MatchString(rest) || strings.Contains(pythonLowerName(rest), "icebath")
}

// killerReachesHost reports whether a process killer or enumerator targets the host process.
func killerReachesHost(name string, args []string) bool {
	switch name {
	case "pkill", "pgrep", "killall", "pidof":
		has := func(options ...string) bool {
			return slices.ContainsFunc(args, func(arg string) bool { return slices.Contains(options, arg) })
		}
		exact := name == "pidof" || (name == "killall") != has("-r", "--regexp", "-x", "--exact")
		full := (name == "pkill" || name == "pgrep") && has("-f", "--full")
		var operands []string
		for i := 0; i < len(args); {
			arg := args[i]
			if arg == "--" {
				operands = append(operands, args[i+1:]...)
				break
			}
			if killerArgOptions[name][arg] {
				i += 2
				continue
			}
			if !strings.HasPrefix(arg, "-") {
				operands = append(operands, arg)
			}
			i++
		}
		return slices.ContainsFunc(operands, func(op string) bool { return reachesHost(op, full, exact) })
	case "taskkill":
		for i := 0; i+1 < len(args); i++ {
			option, value := strings.TrimLeft(pythonLowerName(args[i]), "/-"), args[i+1]
			if option == "im" && hostName(value, false) {
				return true
			}
			if m, _ := taskkillFilter().FindStringMatch(value); option == "fi" && m != nil && hostName(m.GroupByNumber(1).String(), false) {
				return true
			}
		}
		return false
	}
	var values []string
	for i, arg := range args {
		option, inline, _ := strings.Cut(arg, ":")
		switch lower := pythonLowerName(option); {
		case lower == "-name" || lower == "-processname" || lower == "-n":
			switch {
			case inline != "":
				values = append(values, inline)
			case i+1 < len(args):
				values = append(values, args[i+1])
			default:
				values = append(values, "")
			}
		case name == "get-process" && !strings.HasPrefix(arg, "-") && (i == 0 || !strings.HasPrefix(args[i-1], "-")):
			values = append(values, arg)
		}
	}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if hostName(part, false) {
				return true
			}
		}
	}
	return false
}

// segmentKillsHost reports whether a command segment invokes a process killer against the host process, either directly or behind
// wrapper commands across all wrapper option interpretations.
func segmentKillsHost(tokens []string, killers map[string]bool) bool {
	var candidates []int
	if index, ok := commandIndex(tokens); ok {
		candidates = append(candidates, commandStarts(tokens, index)...)
	}
	for i, token := range tokens {
		if killers[strings.TrimSuffix(pythonLowerName(executableName(token)), ".exe")] {
			candidates = append(candidates, i)
		}
	}
	for _, at := range candidates {
		if at >= len(tokens) {
			continue
		}
		name := strings.TrimSuffix(pythonLowerName(executableName(tokens[at])), ".exe")
		if killers[name] && killerReachesHost(name, tokens[at+1:]) {
			return true
		}
	}
	return false
}

// ContainsHostKill reports whether text contains a process-killing command targeting the host process.
func ContainsHostKill(text string) bool {
	normalized := continuation().ReplaceAllString(text, " ")
	verb := matches(killVerb(), normalized)
	for _, segment := range lifecycleSegments(normalized) {
		joined := strings.Join(segment, " ")
		candidates := [][]string{segment}
		if stripped := listPunctuation().ReplaceAllString(joined, " "); stripped != joined {
			candidates = append(candidates, strings.Fields(stripped))
		}
		for _, tokens := range candidates {
			if segmentKillsHost(tokens, nameKillers) || verb && segmentKillsHost(tokens, nameEnumerators) {
				return true
			}
		}
	}
	return false
}

// Guard holds what the self-protection scan reads commands and code against besides their own text.
type Guard struct {
	// Routes of the server a command never calls
	Routes Routes
	// Folder of the profile launchers, scripts that start the icebath server of a settings folder on a profile, "" when unknown. A bare
	// command name found there is read by the walk for what it runs.
	Launchers string
}

// Aimed returns what text would do to the icebath server running it, or "" when it does none of the things the guard refuses. Only cat
// heredoc bodies are treated as passive data, whereas python and osascript heredocs may execute shell commands.
func (g Guard) Aimed(text string) Target {
	if text == "" {
		return ""
	}
	normalized := continuation().ReplaceAllString(shell.StripDataHeredocs(text), " ")
	if pattern, target := firstService(normalized); pattern != "" {
		return target
	}
	switch {
	// The two lookups run over the whole text, so a label built earlier in the command still counts.
	case matches(launchctlVerb(), normalized) && matches(serverLabel(), normalized):
		return TargetService
	case ContainsHostKill(normalized):
		return TargetKill
	case g.startsServer(normalized):
		return TargetStart
	case g.Routes.Called(normalized) != "":
		return TargetRoute
	}
	return ""
}

// Contains reports whether text does one of the things the guard refuses.
func (g Guard) Contains(text string) bool {
	return g.Aimed(text) != ""
}

// firstService returns the first span of text, or of one of its shell-tokenized segments, that stops or starts an icebath service, with
// its target, or "" when none does.
func firstService(text string) (string, Target) {
	candidates := []string{text}
	for _, segment := range lifecycleSegments(text) {
		joined := strings.Join(segment, " ")
		candidates = append(candidates, joined)
		if stripped := listPunctuation().ReplaceAllString(joined, " "); stripped != joined {
			candidates = append(candidates, stripped)
		}
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if m, err := servicePattern().FindStringMatch(candidate); err == nil && m != nil {
			return m.String(), TargetService
		}
		if m, err := serviceStartPattern().FindStringMatch(candidate); err == nil && m != nil {
			return m.String(), TargetStart
		}
	}
	return "", ""
}

// FirstLifecycle returns the command-shaped span of text that stops or starts an icebath service, for refusal text, or "" when the guard
// fired on something else (a kill, a start of the icebath program, a route, or a launchd label built apart from its verb).
func FirstLifecycle(text string) string {
	span, _ := firstService(continuation().ReplaceAllString(shell.StripDataHeredocs(text), " "))
	return span
}

// startsServer reports whether text runs the icebath program, builds and runs icebath with go run, or runs an icebath container image,
// directly or behind wrapper commands. A launcher, a service definition or a scheduled job is read for what it runs by the walk
// (definitions.go), which this text-only check does not open.
func (g Guard) startsServer(text string) bool {
	for _, segment := range lifecycleSegments(text) {
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, at := range commandStarts(segment, index) {
			if at < len(segment) && g.startsAt(segment, at) {
				return true
			}
		}
	}
	return false
}

// startsAt reports whether the command at segment[at] starts an icebath server.
func (g Guard) startsAt(segment []string, at int) bool {
	word := segment[at]
	name := strings.TrimSuffix(pythonLowerName(executableName(word)), ".exe")
	args := segment[at+1:]
	switch name {
	case "icebath":
		return true
	case "go":
		return len(args) > 0 && args[0] == "run" && slices.ContainsFunc(args[1:], func(arg string) bool { return goRunServer().MatchString(arg) })
	case "docker", "podman", "nerdctl":
		run := slices.IndexFunc(args, func(arg string) bool { return containerRun[arg] })
		return run >= 0 && slices.ContainsFunc(containerImages(args[run+1:]), imageReference)
	}
	return false
}

// Options of docker, podman and nerdctl run and create that take no value, and the letters of the short ones, which cluster (-dit).
var (
	containerFlags = strs.Set("-d", "--detach", "-i", "--interactive", "-t", "--tty", "--rm", "--init", "--privileged", "--read-only",
		"-P", "--publish-all", "-q", "--quiet", "--no-healthcheck", "--oom-kill-disable", "--disable-content-trust", "--help",
		"--replace", "--rmi", "--no-hosts", "--http-proxy", "--sig-proxy", "--tls-verify", "--read-only-tmpfs", "--env-host",
		"--passwd", "--rootfs")
	containerFlagLetters = "ditPq"
)

// Options of docker, podman and nerdctl run and create that take the next word as their value.
var containerValues = strs.Set("-a", "--attach", "--add-host", "--annotation", "--arch", "--authfile", "--blkio-weight",
	"--blkio-weight-device", "--cap-add", "--cap-drop", "--cgroup-parent", "--cgroupns", "--cgroups", "--chrootdirs", "--cidfile",
	"--conmon-pidfile", "--cpu-period", "--cpu-quota", "--cpu-rt-period", "--cpu-rt-runtime", "--cpu-shares", "-c", "--cpus",
	"--cpuset-cpus", "--cpuset-mems", "--detach-keys", "--device", "--device-cgroup-rule", "--device-read-bps", "--device-read-iops",
	"--device-write-bps", "--device-write-iops", "--dns", "--dns-option", "--dns-opt", "--dns-search", "--domainname", "-e", "--env",
	"--entrypoint", "--env-file", "--env-merge", "--expose", "--gidmap", "--gpus", "--group-add", "--group-entry", "--health-cmd",
	"--health-interval", "--health-retries", "--health-start-period", "--health-timeout", "--health-on-failure",
	"--health-startup-cmd", "--health-startup-interval", "--health-startup-retries", "--health-startup-success",
	"--health-startup-timeout", "-h", "--hostname", "--hostuser", "--image-volume", "--init-path", "--ip", "--ip6", "--ipc",
	"--isolation", "--kernel-memory", "-l", "--label", "--label-file", "--link", "--link-local-ip", "--log-driver", "--log-opt",
	"--mac-address", "-m", "--memory", "--memory-reservation", "--memory-swap", "--memory-swappiness", "--mount", "--name",
	"--network", "--net", "--network-alias", "--oom-score-adj", "--os", "--passwd-entry", "--personality", "--pid", "--pidfile",
	"--pids-limit", "--platform", "--pod", "--pod-id-file", "--preserve-fds", "-p", "--publish", "--pull", "--rdt-class",
	"--requires", "--restart", "--runtime", "--sdnotify", "--seccomp-policy", "--secret", "--security-opt", "--shm-size",
	"--shm-size-systemd", "--stop-signal", "--stop-timeout", "--storage-opt", "--subgidname", "--subuidname", "--sysctl",
	"--systemd", "--timeout", "--tmpfs", "--tz", "--uidmap", "--ulimit", "--umask", "--unsetenv", "-u", "--user", "--userns",
	"--uts", "--variant", "-v", "--volume", "--volume-driver", "--volumes-from", "-w", "--workdir", "--snapshotter", "--namespace",
	"-n", "--cni-path", "--cosign-key", "--verify")

// containerImages returns the words a run or create command's arguments may name its image by: the first word that is neither an option
// nor the value of one, and, after an option this reader does not know, the word after it too, since it is either that option's value
// or the image itself. The words after the image are the command the container runs, never an image.
func containerImages(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			if i+1 < len(args) {
				out = append(out, args[i+1])
			}
			return out
		case !strings.HasPrefix(arg, "-") || len(arg) == 1:
			return append(out, arg)
		case strings.Contains(arg, "=") || containerFlags[arg] ||
			arg[1] != '-' && strings.Trim(arg[1:], containerFlagLetters) == "":
		case containerValues[arg]:
			i++
		case i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
			i++
			out = append(out, args[i])
		}
	}
	return out
}

// imageReference reports whether arg names an icebath container image (icebath, a registry path ending in icebath, with a tag or a
// digest), never a file path, a volume or a folder named icebath.
func imageReference(arg string) bool {
	if arg == "" || strings.ContainsAny(arg[:1], `/.~\`) || strings.Contains(arg, `\`) || strings.Contains(arg, ":/") {
		return false
	}
	return serverImage().MatchString(arg)
}

// logicalLines splits text at unquoted newlines.
func logicalLines(text string) []string {
	var lines []string
	var current strings.Builder
	single, double, escape := false, false, false
	for _, ch := range text {
		switch {
		case escape:
			escape = false
		case ch == '\\':
			escape = true
		case ch == '\'' && !double:
			single = !single
		case ch == '"' && !single:
			double = !double
		case ch == '\n' && !single && !double:
			lines = append(lines, current.String())
			current.Reset()
			continue
		}
		current.WriteRune(ch)
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	return lines
}

// lifecycleTokens splits line into words and ; & | ( ) runs, dropping every redirection with its target the way the shell removes it
// before it runs a command, so bash -c >/dev/null 'x' reads as bash -c 'x' and the & of 2>&1 separates nothing.
func lifecycleTokens(line string) ([]string, error) {
	return shell.SplitCommands(line, true)
}

func control(token string) bool {
	return token != "" && strings.Trim(token, ";&|()") == ""
}

// splitSegments splits tokens on control operators, optionally keeping operators as standalone segments.
func splitSegments(tokens []string, keep bool) [][]string {
	var out [][]string
	var segment []string
	for _, token := range tokens {
		if !control(token) {
			segment = append(segment, token)
			continue
		}
		if len(segment) > 0 {
			out = append(out, segment)
			segment = nil
		}
		if keep {
			out = append(out, []string{token})
		}
	}
	if len(segment) > 0 {
		out = append(out, segment)
	}
	return out
}

// lifecycleSegments splits command into word segments, falling back per physical line on unclosed quotes.
func lifecycleSegments(command string) [][]string {
	var out [][]string
	for _, line := range logicalLines(strings.ReplaceAll(command, "\\\n", "")) {
		tokens, err := lifecycleTokens(line)
		if err == nil {
			out = append(out, splitSegments(tokens, false)...)
			continue
		}
		for _, physical := range strings.Split(line, "\n") {
			if physical == "" {
				continue
			}
			if tokens, err := lifecycleTokens(physical); err == nil {
				out = append(out, splitSegments(tokens, false)...)
			}
		}
	}
	return out
}

// executableName returns the base name of token, split at a slash or a backslash whatever the system (a Windows path such as
// C:\Tools\icebath.exe names its program the same on every server), or token itself when empty or root.
func executableName(token string) string {
	trimmed := strings.TrimRight(token, `/\`)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return token
	}
	if name := trimmed[strings.LastIndexAny(trimmed, `/\`)+1:]; name != "." {
		return name
	}
	return token
}

// wrappedStarts returns segment indices for every command that the wrapper at index may invoke as an argument vector, plus any command
// strings passed to a shell across all option interpretations.
func wrappedStarts(segment []string, index int) (starts []int, codes []string) {
	if index >= len(segment) {
		return nil, nil
	}
	for _, run := range shell.Runs(segment[index], segment[index+1:]) {
		switch {
		case run.Shell:
			codes = append(codes, run.Code)
		case run.Fill != "":
			codes = append(codes, shell.Join(run.Argv(segment[index+1:])...))
		default:
			starts = append(starts, index+1+run.At)
		}
	}
	return starts, codes
}

// commandIndex returns the index of the first non-assignment token in segment.
func commandIndex(segment []string) (int, bool) {
	for i, token := range segment {
		if !shell.Assigns(token) {
			return i, true
		}
	}
	return 0, false
}

// ContainsLaunchctlSubmit reports whether command runs launchctl submit or bootstrap, either directly or behind wrapper commands across
// all wrapper option interpretations.
func ContainsLaunchctlSubmit(command string) bool {
	for _, segment := range lifecycleSegments(command) {
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, at := range commandStarts(segment, index) {
			if at+1 < len(segment) && executableName(segment[at]) == "launchctl" {
				if verb := pythonLowerName(segment[at+1]); verb == "submit" || verb == "bootstrap" {
					return true
				}
			}
		}
	}
	return false
}

// maskDataArguments replaces passive data-sink arguments with "arg" unless they contain shell execution markers.
func maskDataArguments(text string) string {
	lines := strings.Split(text, "\n")
	if text != "" && strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	var out []string
	changed := false
	for _, line := range lines {
		if matches(pipeToShell(), line) {
			out = append(out, line)
			continue
		}
		tokens, err := lifecycleTokens(line)
		if err != nil {
			out = append(out, line)
			continue
		}
		var rebuilt []string
		for _, segment := range splitSegments(tokens, true) {
			index, ok := commandIndex(segment)
			if ok && shell.DataSinks[filepath.Base(segment[index])] {
				args := segment[index+1:]
				unsafe := slices.ContainsFunc(args, func(arg string) bool {
					return dotArgument().MatchString(arg) || slices.ContainsFunc(unsafeDataMarkers, func(m string) bool { return strings.Contains(arg, m) })
				})
				if !unsafe {
					changed = true
					rebuilt = append(rebuilt, segment[:index+1]...)
					for range args {
						rebuilt = append(rebuilt, "arg")
					}
					continue
				}
			}
			rebuilt = append(rebuilt, segment...)
		}
		out = append(out, strings.Join(rebuilt, " "))
	}
	if !changed {
		return text
	}
	return strings.Join(out, "\n")
}

// outsideData returns what text does to the server, ignoring matches inside passive data-sink arguments.
func (g Guard) outsideData(text string) Target {
	target := g.Aimed(text)
	if target == "" || g.Aimed(maskDataArguments(continuation().ReplaceAllString(text, " "))) == "" {
		return ""
	}
	return target
}

// direct returns what text itself does to the server, a launchctl submit or bootstrap of any job included.
func (g Guard) direct(text string) Target {
	if target := g.outsideData(text); target != "" {
		return target
	}
	if ContainsLaunchctlSubmit(text) {
		return TargetJob
	}
	return ""
}

// Script size, recursion depth, and binary sniffing limits.
const (
	maxScriptBytes = 1024 * 1024
	maxScriptDepth = 8
	sniffBytes     = 4096
)

// Resource limits for a single lifecycle walk.
const (
	maxWalkBytes     = maxScriptBytes
	maxWalkLines     = 16384
	maxWalkLineBytes = 64 * 1024
	maxWalkPaths     = 1024
	maxRemoteReads   = 64
)

var (
	cloudMarkers = strs.Set("Mobile Documents", "CloudStorage")
	binaryMagics = [][]byte{[]byte("\x7fELF"), {0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe},
		{0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe}, []byte("MZ"), []byte("!<arch>"), {0x1f, 0x8b}, []byte("PK\x03\x04")}
)

// budget tracks remaining scan capacity and any fail-closed refusal reason during a walk.
type budget struct {
	bytes, lines, paths, remote int
	refusal                     string
	// Heredoc bodies already scanned once for free, since each is a substring of text already charged.
	scanned map[string]bool
	// Bodies that heredocs anywhere in the walk wrote to each path, shared by every depth so a nested payload that runs the path still
	// reads the body its parent wrote.
	written map[string][]string
	// Process id of the running server, whose literal kill the walk refuses (0 skips that check).
	pid int
	// Routes and launcher folder the walk reads commands against
	guard Guard
	// What the first refused command does, empty while nothing was refused
	hit Target
	// The walk reads a command about to run rather than a job's prompt, so a program on it the reader cannot see fails closed.
	strict bool
	// Shell state the command starts in from the session's earlier commands, or nil
	carried *shell.Carried
	// systemd units already looked up, so units that want each other end their chain
	units map[string]bool
}

func newBudget() *budget {
	return &budget{bytes: maxWalkBytes, lines: maxWalkLines, paths: maxWalkPaths, remote: maxRemoteReads, scanned: map[string]bool{},
		written: map[string][]string{}, units: map[string]bool{}}
}

// text charges text against the budget and returns false if any limit is exceeded. A written heredoc body is a substring of text
// already charged, so only its first scan is free: one tee body written to many paths is charged again for every further path.
func (b *budget) text(text string, body bool) bool {
	if body && !b.scanned[text] {
		b.scanned[text] = true
		return true
	}
	lines := strings.Count(text, "\n") + 1
	if len(text) > b.bytes || lines > b.lines {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		if utf8Len(line) > maxWalkLineBytes {
			return false
		}
	}
	b.bytes -= len(text)
	b.lines -= lines
	return true
}

func utf8Len(s string) int { return len([]rune(s)) }

// WithinBudget reports whether text fits within a fresh lifecycle scan budget.
func WithinBudget(text string) bool {
	return newBudget().text(text, false)
}

func (b *budget) exhausted(what string, depth int) bool {
	log.Warn().Str("what", what).Int("depth", depth).Msg("lifecycle guard scan budget exhausted, failing closed")
	b.refusal = fmt.Sprintf("scan budget exhausted (%s at depth %d)", what, depth)
	return true
}

func (b *budget) unreadable(path, reason string) bool {
	log.Warn().Str("path", path).Str("reason", reason).Msg("lifecycle guard cannot scan referenced script, failing closed")
	b.refusal = reason
	return true
}

// liveDatabaseReason explains why a live SQLite database or sidecar file cannot be scanned.
func liveDatabaseReason(path string) string {
	return fmt.Sprintf("`%s` is open in this process as a live database, and reading it could drop that connection's locks", path)
}

// cloudPath reports whether path is inside a macOS FileProvider directory where reading cloud-only files can hang.
func cloudPath(path string) bool {
	inside := func(p string) bool {
		parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
		for i := 1; i < len(parts); i++ {
			if parts[i-1] == "Library" && cloudMarkers[parts[i]] {
				return true
			}
		}
		return false
	}
	return inside(path) || strings.IndexByte(path, 0) < 0 && inside(fsx.Resolved(path))
}

// candidate resolves word relative to cwd (leaving it relative if cwd is empty) and returns false on empty or NUL-containing input.
func candidate(word, cwd string) (string, bool) {
	if word == "" || strings.IndexByte(word, 0) >= 0 {
		return "", false
	}
	path := fsx.ExpandHome(word)
	// Resolve relative paths only against the session's cwd, never the server process directory.
	if filepath.IsAbs(path) || cwd == "" || foreignPath(path) {
		return path, true
	}
	return filepath.Join(cwd, path), true
}

// A Windows drive path: a drive letter, a colon and a slash or a backslash.
var drivePath = native(`^[A-Za-z]:[\\/]`)

// foreignPath reports whether path is a Windows drive path on a server that is not Windows: a file of a Windows machine (a scheduled
// task's program, the script a Windows script host runs), which this server reads only through the backend and never resolves against
// a folder of its own.
func foreignPath(path string) bool {
	return runtime.GOOS != "windows" && drivePath().MatchString(path)
}

// scriptsAt returns script paths executed by the command at segment[index] (via source/., shell operand, or direct path).
func scriptsAt(segment []string, index int, cwd string) []string {
	if index >= len(segment) {
		return nil
	}
	executable := segment[index]
	name := executableName(executable)
	add := func(word string) []string {
		if p, ok := candidate(word, cwd); ok {
			return []string{p}
		}
		return nil
	}
	switch {
	case name == "." || name == "source":
		if len(segment) > index+1 {
			return add(segment[index+1])
		}
		return nil
	case isShell(executable):
		args := segment[index+1:]
		var out []string
		for _, call := range shell.Calls(executable, args) {
			if script, ok := call.Script(args); ok {
				for _, p := range add(script) {
					if !slices.Contains(out, p) {
						out = append(out, p)
					}
				}
			}
		}
		return out
	case strings.Trim(executable, "/") != "" && (strings.Contains(executable, "/") || strings.HasSuffix(executable, ".sh") ||
		strings.HasSuffix(executable, ".bash") || strings.HasSuffix(executable, ".zsh")):
		return add(executable)
	}
	return nil
}

// referencedScripts collects script paths referenced directly or behind wrapper commands (across all wrapper option interpretations),
// plus startup files sourced via BASH_ENV and ENV.
func referencedScripts(command, cwd string) []string {
	var out []string
	for _, segment := range lifecycleSegments(command) {
		// A shell sources the file BASH_ENV (bash) or ENV (sh, dash, ksh) names as it starts, set before it or through env.
		for _, token := range segment {
			if name, value, _ := strings.Cut(token, "="); shell.Assigns(token) && (name == "BASH_ENV" || name == "ENV") && value != "" {
				if p, ok := candidate(value, cwd); ok {
					out = append(out, p)
				}
			}
		}
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, at := range commandStarts(segment, index) {
			out = append(out, scriptsAt(segment, at, cwd)...)
		}
	}
	return out
}

// commandStarts returns index along with the segment index of every wrapped command reachable from index across all option interpretations.
func commandStarts(segment []string, index int) []int {
	starts := []int{index}
	known := map[int]bool{index: true}
	// Each index of the segment is a start at most once, so the walk ends after at most one pass per word.
	for k := 0; k < len(starts); k++ {
		next, _ := wrappedStarts(segment, starts[k])
		for _, at := range next {
			if !known[at] {
				known[at] = true
				starts = append(starts, at)
			}
		}
	}
	return starts
}

// shellPayloads extracts inline command strings executed by command: shell -c strings across all applicable option grammars and command
// strings passed to shells by wrappers (su -c, env -S, flock -c, watch, ssh, script -c, tmux, etc.) across all option interpretations.
func shellPayloads(command string) []string {
	out, _, _ := readPayloads(command, nil)
	return out
}

// readPayloads combines shellPayloads with every other executed payload found by the approvals reader (stdin programs, inline interpreter
// commands, encoded/carried PowerShell, cmd /c, xargs items, expanded variants, carried shell state commands, and eval code), returning
// any unanalyzable construct reason (or "") and whether the command runs a program (shell.RunsProgram). Pass nil for carried when starting fresh.
func readPayloads(command string, carried *shell.Carried) (out []string, unread string, runs bool) {
	seen := map[string]bool{}
	keep := func(payload string) {
		if payload != "" && !seen[payload] {
			seen[payload] = true
			out = append(out, payload)
		}
	}
	l := shell.NewIn(command, carried)
	if err := l.Run(func() {
		runs = l.RunsProgram(command)
		for f := range execFindings(l, command) {
			if f.has {
				keep(f.payload)
			}
		}
		for _, resolved := range l.Resolved(command) {
			keep(resolved)
		}
		eachEval(l, command, func(code string) bool {
			keep(code)
			return true
		})
	}); err != nil {
		unread, runs = "the command is too long or complex to read fully", true
	}
	// Lifecycle scanning must inspect every executed program, including downloaded pipes that also raise remote-content findings.
	unread = cmp.Or(unread, l.Unseen())
	for _, segment := range lifecycleSegments(command) {
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, at := range commandStarts(segment, index) {
			if at >= len(segment) {
				continue
			}
			if isShell(segment[at]) {
				for _, call := range shell.Calls(segment[at], segment[at+1:]) {
					if call.Has {
						keep(call.Code)
					}
				}
			}
			_, codes := wrappedStarts(segment, at)
			for _, code := range codes {
				keep(code)
			}
		}
	}
	return out, unread, runs
}

// isShell reports whether word is a shell recognized by shell.Calls, regardless of path prefix, case, version, or restricted spelling.
func isShell(word string) bool {
	_, ok := shell.ShellName(word)
	return ok
}

// binary reports whether data begins with a known executable/archive magic header (shebangs are treated as scripts).
func binary(data []byte) bool {
	if bytes.HasPrefix(data, []byte("#!")) {
		return false
	}
	return slices.ContainsFunc(binaryMagics, func(magic []byte) bool { return bytes.HasPrefix(data, magic) })
}

// readScript reads a regular script file up to limit bytes, returning its text, whether it was present, and any fail-closed refusal
// reason. Directories and compiled binaries are ignored while devices, live databases, oversized files, and cloud paths fail closed.
func readScript(path string, limit int) (string, bool, string) {
	data, present, reason := readFile(path, limit)
	if !present {
		return "", false, reason
	}
	return terminal.Decode(bytes.ReplaceAll(data, []byte{0}, nil)), true, ""
}

// readFile is readScript returning the file's bytes as they are, for a format that is not text (a binary property list).
func readFile(path string, limit int) ([]byte, bool, string) {
	limit = min(max(limit, 0), maxScriptBytes)
	if cloudPath(path) {
		return nil, false, fmt.Sprintf("`%s` is in a cloud-synced directory (iCloud Drive / ~/Library/CloudStorage) that cannot be safely opened", path)
	}
	if strings.IndexByte(path, 0) >= 0 {
		return nil, false, ""
	}
	// A shared read-descriptor table serves every reader in this process (sqlitex): files currently open by an active SQLite connection are
	// skipped, and other files are opened without disrupting POSIX locks while keeping database descriptors cached across readers. Empty
	// files (which cannot execute commands and may be newly created SQLite databases), directories, pipes, and devices are not opened.
	if sqlitex.HeldOpen(path) {
		return nil, false, liveDatabaseReason(path)
	}
	f, st, err := sqlitex.OpenRegular(path)
	switch {
	case errors.Is(err, sqlitex.ErrNotRegular):
		if st != nil && st.IsDir() {
			return nil, false, ""
		}
		return nil, false, fmt.Sprintf("`%s` is not a regular file", path)
	case err != nil:
		return nil, false, ""
	}
	defer f.Close()
	// Reads use ReadAt because cached database file descriptors are shared across concurrent readers.
	buf := make([]byte, sniffBytes)
	n, err := f.ReadAt(buf, 0)
	if err != nil && n == 0 && !errors.Is(err, io.EOF) {
		return nil, false, ""
	}
	data := buf[:n]
	if binary(data) {
		return nil, false, ""
	}
	if st.Size() > int64(limit) {
		return nil, false, fmt.Sprintf("`%s` exceeds the scan limit (%d bytes) or remaining budget", path, maxScriptBytes)
	}
	rest, _ := io.ReadAll(io.NewSectionReader(f, int64(n), int64(limit+1-n)))
	if data = append(data, rest...); len(data) > limit {
		return nil, false, fmt.Sprintf("`%s` exceeds the scan limit (%d bytes) or remaining budget", path, maxScriptBytes)
	}
	return data, true, ""
}

// walk recursively inspects command, inline payloads, and referenced scripts for what the guard refuses, recording the first hit. A
// heredoc body written to a path stands for that script when a later command runs the path, since the file does not exist yet when the
// guard reads it. body marks command as such a body, whose first scan is free.
func (b *budget) walk(command, cwd string, depth int, visited map[string]bool, read func(string) (string, bool), runs, body bool) bool {
	if !b.text(command, body) {
		return runs && b.exhausted("text", depth)
	}
	// Collected before the PID check, so a kill payload it rescans resolves a written path to its body.
	b.collectWritten(command, cwd)
	recurse := func(text, dir string, runs, body bool) bool {
		return b.walk(text, dir, depth+1, visited, read, runs, body)
	}
	if target := b.guard.direct(command); target != "" {
		b.hit = cmp.Or(b.hit, target)
		return true
	}
	if runs && b.pid > 0 && targetsPID(command, b.pid, depth, func(text string) bool { return recurse(text, cwd, true, false) }) {
		b.hit = cmp.Or(b.hit, TargetKill)
		return true
	}
	if depth >= maxScriptDepth {
		return runs && b.unreadable("", fmt.Sprintf("the command and the scripts it runs nest more than %d levels deep", maxScriptDepth))
	}
	plain := shell.StripInertHeredocs(command)
	// The commands the carried state runs and makes programs run are read once, with the top-level command.
	carried := b.carried
	if depth > 0 {
		carried = carried.Nested()
	}
	payloads, unread, programs := readPayloads(plain, carried)
	for _, payload := range payloads {
		if recurse(payload, cwd, runs, false) {
			return true
		}
	}
	var scripts []script
	if depth == 0 && programs {
		// Every shell the command starts sources the startup file the carried BASH_ENV or ENV names.
		for _, startup := range b.carried.Startup() {
			if p, ok := candidate(startup, cwd); ok {
				scripts = append(scripts, script{path: p, runs: runs})
			}
		}
	}
	for _, p := range referencedScripts(plain, cwd) {
		scripts = append(scripts, script{path: p, runs: runs})
	}
	// The definitions the command hands a service manager, a scheduler or a launcher, and the files a program reads what it runs from on
	// standard input, are read for the commands they run.
	scripts = append(scripts, b.definitionsIn(plain, cwd, runs)...)
	for _, fed := range fedFiles(plain, carried) {
		if p, ok := candidate(fed.path, cwd); ok {
			scripts = append(scripts, script{path: p, runs: runs, as: fed.as})
		}
	}
	if plain != command {
		for _, p := range referencedScripts(command, cwd) {
			scripts = append(scripts, script{path: p})
		}
	}
	// A definition read can lead to more (the units a unit wants), so the list grows while it is read.
	for i := 0; i < len(scripts); i++ {
		s := scripts[i]
		if bodies := b.written[writtenKey(s.path, cwd)]; len(bodies) > 0 {
			delete(b.written, writtenKey(s.path, cwd))
			runsOf := bodies
			if s.as != asScript {
				runsOf = nil
				for _, body := range bodies {
					run, more, hit := b.defined(s, body)
					if hit != "" {
						b.hit = cmp.Or(b.hit, hit)
						return true
					}
					scripts = append(scripts, more...)
					runsOf = append(runsOf, run+"\n")
				}
			}
			if b.scanWritten(runsOf, recurse, cwd, s.runs) {
				return true
			}
		}
		// Relative paths without a known cwd must be fetched via the remote backend, and so must a Windows drive path on another system.
		foreign := foreignPath(s.path)
		unanchored := cwd == "" && !filepath.IsAbs(s.path) && !foreign
		if cloudPath(s.path) {
			if s.runs {
				return b.unreadable(s.path, fmt.Sprintf("`%s` is in a cloud-synced directory (iCloud Drive / ~/Library/CloudStorage) that cannot be safely opened", s.path))
			}
			continue
		}
		resolved := s.path
		if !unanchored && !foreign && strings.IndexByte(resolved, 0) < 0 {
			resolved = fsx.Resolved(resolved)
		}
		if visited[resolved] {
			continue
		}
		if b.paths <= 0 {
			if s.runs {
				return b.exhausted("paths", depth)
			}
			break
		}
		b.paths--
		visited[resolved] = true
		text, present, reason := "", false, ""
		if !unanchored && !foreign {
			text, present, reason = b.readAs(s)
		}
		if reason != "" {
			if s.runs {
				return b.unreadable(s.path, reason)
			}
			continue
		}
		// A launcher is a file of this computer's launcher folder, never one of the backend's.
		if !present && read != nil && s.as != asLauncher {
			if b.remote <= 0 {
				if s.runs {
					return b.exhausted("remote reads", depth)
				}
				break
			}
			b.remote--
			remote, ok := read(s.path)
			switch {
			case !ok || remote == "" || strings.IndexByte(remote, 0) >= 0:
				text, present = "", false
			case len(remote) > min(max(b.bytes, 0), maxScriptBytes):
				if s.runs {
					return b.unreadable(s.path, fmt.Sprintf("`%s` from the backend exceeds the scan limit (%d bytes) or remaining budget", s.path, maxScriptBytes))
				}
				continue
			default:
				text, present = remote, true
			}
		}
		if !present && unanchored && read == nil && s.runs {
			return b.unreadable(s.path, fmt.Sprintf("`%s` is a relative path without a known working directory", s.path))
		}
		if !present || text == "" {
			continue
		}
		run, more, hit := b.defined(s, text)
		if hit != "" {
			b.hit = cmp.Or(b.hit, hit)
			return true
		}
		scripts = append(scripts, more...)
		if run == "" {
			continue
		}
		dir := cwd
		if filepath.IsAbs(resolved) {
			dir = filepath.Dir(resolved)
		}
		if recurse(run, dir, s.runs, false) {
			return true
		}
	}
	// Any uninspected command (such as a piped download or dynamic eval) could stop the server just like an unreadable script.
	if unread != "" && runs && depth == 0 && b.strict {
		return b.unreadable("", "the command runs a program the guard cannot read ("+unread+")")
	}
	return false
}

// collectWritten records every heredoc body command writes to a path. Every body is kept, not the last: the script may run between two
// writes (an overwrite after a run) or hold several appended bodies.
func (b *budget) collectWritten(command, cwd string) {
	for unit, body := range shell.HeredocWrites(command) {
		for _, target := range writeTargets(unit) {
			if path, ok := candidate(target, cwd); ok {
				key := writtenKey(path, cwd)
				if !slices.Contains(b.written[key], body) {
					b.written[key] = append(b.written[key], body)
				}
			}
		}
	}
}

// scanWritten scans the bodies written to one run path. Each body is one possible file version, and their concatenation is the file
// appends build; joined overwrites could form a masked heredoc around a command the file really runs, so the join is scanned too and,
// being new text, charged like any other.
func (b *budget) scanWritten(bodies []string, recurse func(text, dir string, runs, body bool) bool, cwd string, runs bool) bool {
	var unique []string
	for _, body := range bodies {
		if body != "" && !slices.Contains(unique, body) {
			unique = append(unique, body)
		}
	}
	for _, body := range unique {
		if recurse(body, cwd, runs, true) {
			return true
		}
	}
	return len(unique) > 1 && recurse(strings.Join(unique, ""), cwd, runs, false)
}

// writtenKey is the lookup key of a script path: resolved when it is anchored, as given when it is relative without a known cwd.
func writtenKey(path, cwd string) string {
	if cwd == "" && !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return path
	}
	return fsx.Resolved(path)
}

// Redirections that send a heredoc command's output to a file.
var fileRedirects = strs.Set(">", ">>", ">|", "&>", "&>>")

// writeTargets returns the paths a cat or tee heredoc command line writes its body to (cat > P <<'EOF', cat <<'EOF' | tee -a P).
// Redirect operators tokenize apart from words, so attached spellings (cat >P<<'EOF', cat <<'EOF'>P) yield P too.
func writeTargets(unit string) []string {
	tokens, err := shell.SplitPunct(unit, ";&|()<>", true)
	if err != nil {
		return nil
	}
	var out []string
	for _, segment := range splitSegments(tokens, false) {
		first, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, index := range commandStarts(segment, first) {
			if index >= len(segment) {
				continue
			}
			name := executableName(segment[index])
			if name != "cat" && name != "tee" {
				continue
			}
			operator := ""
			for _, token := range segment[index+1:] {
				switch {
				case operator != "":
					if fileRedirects[operator] {
						out = append(out, token)
					}
					operator = ""
				case strings.Trim(token, "<>|&") == "":
					operator = token
				case name == "tee" && !strings.HasPrefix(token, "-"):
					out = append(out, token)
				}
			}
		}
	}
	return out
}

// Cloud reports whether path lies on a cloud-synced FileProvider path (iCloud Drive, ~/Library/CloudStorage), which the guard never
// opens because an evicted placeholder can hang the read.
func Cloud(path string) bool { return cloudPath(path) }

// ScanJob returns what a scheduled job's prompt or script would do to the server, scanning the prompt and the script text together so
// a command cannot slip through split across the two. script is the job script's resolved path, or "". A Python script runs through
// its interpreter, never a shell, so only the direct scan applies to it (the shell reference walk is a false-positive source on
// Python), charged against the walk budget. An unscannable script fails closed: hit is empty and refusal gives the reason.
func (g Guard) ScanJob(prompt, script string) (hit Target, refusal string) {
	combined := prompt
	if script != "" {
		text, present, reason := readScript(script, maxScriptBytes)
		if reason != "" {
			return "", reason
		}
		if present && text != "" {
			combined += "\n" + text
		}
		if strings.EqualFold(filepath.Ext(script), ".py") {
			b := newBudget()
			if !b.text(combined, false) {
				b.exhausted("text", 0)
				return "", b.refusal
			}
			return g.outsideData(combined), ""
		}
		return g.scan(combined, filepath.Dir(script), 0, nil, false, nil)
	}
	return g.scan(combined, "", 0, nil, false, nil)
}

// Scan returns what command, or any script it runs, would do to the server running it, or an empty hit with refusal explaining why it
// fails closed when the guard cannot read it, or two empty strings. read fetches scripts via the session backend when unavailable
// locally. pid is the server's own process id when the command runs in this process's PID namespace (so literal kills targeting it are
// refused), or 0 when running in a sandbox, remote host, or scheduled job. carried supplies prior session shell state (nil when
// starting fresh), evaluating its variables, functions, aliases, startup scripts (BASH_ENV/ENV), and inline commands alongside command.
func (g Guard) Scan(command, cwd string, pid int, read func(string) (string, bool), carried *shell.Carried) (hit Target, refusal string) {
	return g.scan(command, cwd, pid, read, true, carried)
}

// scan is Scan, with strict set for a command about to run and clear for a scheduled job's prompt, which is prose for the agent rather
// than a command.
func (g Guard) scan(command, cwd string, pid int, read func(string) (string, bool), strict bool, carried *shell.Carried) (hit Target,
	refusal string) {
	b := newBudget()
	b.guard, b.pid, b.strict, b.carried = g, pid, strict, carried
	defer func() {
		if p := recover(); p != nil {
			log.Warn().Str("panic", fmt.Sprint(p)).Msg("Self-protection guard referenced-script walk failed, falling back to direct-scan verdict")
			hit, refusal = g.direct(command), ""
			if hit == "" && pid > 0 && targetsPID(command, pid, 0, nil) {
				hit = TargetKill
			}
		}
	}()
	if !b.walk(command, cwd, 0, map[string]bool{}, read, true, false) {
		return "", ""
	}
	if b.hit == "" && b.refusal == "" {
		return "", "the guard could not finish reading the command"
	}
	return b.hit, b.refusal
}
