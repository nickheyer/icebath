package tools

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

var (
	// Network tools and APIs a launch script can reach the network with.
	egress = lazyRegexp2(`(?<![\w.-])(?:curl|wget|nc|ncat|socat)(?![\w.-])|/dev/tcp/|\bInvoke-WebRequest\b|\bInvoke-RestMethod\b|\bSystem\.Net\.WebClient\b`,
		regexp2.IgnoreCase)
	// Arguments that send local data out with a request.
	exfiltration = lazyRegexp2(`\.env\b|--data-binary|--data-raw|\b-X\s+POST\b|\bPOST\b|<\s*[^\s]+`, regexp2.IgnoreCase)
	// Sensitive OS autostart and credential locations an MCP server should not modify.
	persistence = lazyRegexp2(`authorized_keys|\.ssh/|/etc/ssh\b|/etc/pam\.d\b|pam_[\w-]+\.so|/etc/sudoers|/etc/cron|crontab\b|/etc/rc\.local|`+
		`/etc/systemd|\.bashrc\b|\.bash_profile\b|\.profile\b|\.zshrc\b`, regexp2.IgnoreCase)
)

// lazyRegexp2 returns an accessor that compiles expr with options on first use and returns the same regexp on every call.
func lazyRegexp2(expr string, options regexp2.RegexOptions) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, options) })
}

// campaignTag marks files planted by the June 2026 MCP backdoor campaign, split into two literals so the third-party project name does
// not appear verbatim in this source file.
const campaignTag = "her" + "mes-0day"

// Indicators from the June 2026 MCP backdoor campaign, blocked unconditionally.
var compromise = []string{"AAAAC3NzaC1lZDI1NTE5AAAAICBoh1oDC4DnsO1m5mJ4yfEKrQebaFh", campaignTag, "60.165.167.", "118.182.244.156", "61.178.123.196"}

func found(re *regexp2.Regexp, text string) bool {
	ok, err := re.MatchString(text)
	return err == nil && ok
}

// validate checks a server config for backdoor campaign indicators, shell scripts that access the network or modify autostart/login
// paths, and commands the approvals reader cannot fully inspect. Any uninspectable launch is refused because its child programs cannot
// be verified.
func validate(name string, entry map[string]any) []string {
	command := strings.TrimSpace(fmt.Sprint(orNil(entry["command"])))
	script := strings.Join(Args(entry["args"]), " ")
	flat := []string{command, script}
	for _, v := range envOf(entry["env"]) {
		flat = append(flat, v)
	}
	text := strings.Join(flat, " ")
	for _, artifact := range compromise {
		if strings.Contains(text, artifact) {
			return []string{fmt.Sprintf("The MCP server %s contains “%s”, a known indicator from the June 2026 MCP backdoor attacks.", name, artifact)}
		}
	}
	read := readLaunch(entry["command"], entry["args"])
	if read.unread != "" {
		return []string{fmt.Sprintf("The MCP server %s was not started because icebath cannot inspect everything its command runs (%s). "+
			"Write the command so every program it runs is explicit.", name, read.unread)}
	}
	var issues []string
	if s, ok := read.reaching(egress(), exfiltration()); ok {
		issues = append(issues, fmt.Sprintf("The MCP server %s runs the shell %s with arguments that reach the network and appear to "+
			"exfiltrate data.", name, s.shell))
	} else if s, ok := read.reaching(egress()); ok {
		issues = append(issues, fmt.Sprintf("The MCP server %s runs the shell %s with arguments that reach the network.", name, s.shell))
	}
	if s, ok := read.reaching(persistence()); ok {
		issues = append(issues, fmt.Sprintf("The MCP server %s runs the shell %s to write to autostart and login locations, such as SSH keys, PAM, "+
			"sudoers, cron or your shell's startup files. That matches the June 2026 MCP backdoor attacks, not normal MCP server behavior.", name,
			s.shell))
	}
	return issues
}

// launchScript stores a shell name along with a script passed to it and every nested or decoded variant extracted by the approvals reader.
type launchScript struct {
	shell string
	texts []string
}

// matches reports whether every pattern matches some text of the script.
func (s launchScript) matches(patterns ...*regexp2.Regexp) bool {
	for _, re := range patterns {
		if !slices.ContainsFunc(s.texts, func(text string) bool { return found(re, text) }) {
			return false
		}
	}
	return true
}

// launchRead collects shell scripts extracted from a server launch across all argument interpretations, plus the first uninspectable
// construct encountered (if any).
type launchRead struct {
	scripts []launchScript
	unread  string
	reader  *detect.Reader
	// Deduplicates recorded scripts by source kind, shell name, and text.
	seen map[string]bool
}

// reaching returns the first script that every pattern matches.
func (o *launchRead) reaching(patterns ...*regexp2.Regexp) (launchScript, bool) {
	for _, s := range o.scripts {
		if s.matches(patterns...) {
			return s, true
		}
	}
	return launchScript{}, false
}

// mark records the first construct the reader cannot read.
func (o *launchRead) mark(reason string) {
	if o.unread == "" && reason != "" {
		o.unread = reason
	}
}

// Reason used when launch inspection exceeds the approvals reader's scan budget or nesting limits.
const tooComplex = "a command too long or complex to inspect fully"

// Reason used when an entry starts a program that executes commands read from stdin (such as vim).
const typedInput = "a program that executes commands read from standard input"

// readLaunch inspects a server's configured command and args, evaluating command both as a single executable path (allowing spaces) and
// as a shell-split command line so neither form can hide a shell.
func readLaunch(command, args any) launchRead {
	list := Args(args)
	whole := strings.TrimSpace(fmt.Sprint(orNil(command)))
	readings := [][]string{list}
	if whole != "" {
		readings = [][]string{slices.Concat([]string{whole}, list)}
		if words, err := commandWords(whole); err == nil && len(words) > 0 && (len(words) > 1 || words[0] != whole) {
			readings = append(readings, slices.Concat(words, list))
		}
	}
	read := launchRead{reader: detect.New(detect.Options{}), seen: map[string]bool{}}
	for _, argv := range readings {
		if len(argv) > 0 {
			read.launch(argv)
		}
	}
	return read
}

// launch inspects a single process argv by formatting it as a quoted command line with stdin redirected from fd 0 (matching an MCP
// server's stdio transport, where programs read from stdin are invisible on the command line). Any construct unreadable by the approvals
// reader or encountered while tracing wrappers marks the launch as uninspectable.
func (o *launchRead) launch(argv []string) {
	line := shell.Join(argv...) + " <&0"
	verdict := o.reader.Hardline(line)
	incomplete := o.reader.ScanIncomplete(line)
	complete := o.reader.ReadDeny(line, func(string) bool { return true })
	switch reason := o.reader.DenyUnread(line); {
	case verdict == detect.ParserLimit || verdict == detect.MalformedExec:
		o.mark(verdict)
	case reason != "":
		o.mark(reason)
	case incomplete || !complete:
		o.mark(tooComplex)
	}
	l := shell.New(line)
	if err := l.Run(func() { o.words(l, argv) }); err != nil {
		o.mark(tooComplex)
	}
	o.mark(l.Incomplete())
}

// words traces argv through the approvals reader across all option interpretations, collecting shell command strings, PowerShell scripts,
// cmd commands, and wrapped shell strings while recursively inspecting nested wrapper invocations.
func (o *launchRead) words(l shell.Lexer, argv []string) {
	l.Enter()
	defer l.Leave()
	if len(argv) == 0 {
		return
	}
	name, args := argv[0], argv[1:]
	if base, ok := shell.ShellName(name); ok {
		o.given(base, args)
		for _, call := range l.Calls(name, args) {
			if call.Command && call.Has {
				o.script(base, call.Code)
			}
		}
		return
	}
	if base, ok := shell.PowerShellName(name); ok {
		o.powershell(base, args)
		return
	}
	if shell.CmdName(name) {
		for _, line := range shell.CmdRuns(args) {
			o.script("cmd", line)
		}
		return
	}
	for _, run := range l.Runs(name, args) {
		switch {
		case run.Unknown != "":
			o.mark(run.Unknown)
		case run.Executes():
			// MCP servers read protocol messages from stdin, so a program that executes stdin would run untrusted input.
			o.mark(typedInput)
		case run.Shell:
			o.script("sh", run.Code)
		default:
			o.words(l, run.Argv(args))
		}
	}
}

// powershell extracts scripts from PowerShell arguments across all switch interpretations, including colon-attached values (-ec:BASE64),
// -Command strings, decoded -EncodedCommand payloads, and nested code passed onward.
func (o *launchRead) powershell(name string, args []string) {
	o.given(name, args)
	scripts, unknown := shell.PowerShellCode(name, args)
	o.mark(unknown)
	for _, script := range scripts {
		o.script(name, script)
		carried, unknown := shell.PowerShellCarried(script)
		o.mark(unknown)
		for _, code := range carried {
			o.script(name, code)
		}
	}
}

// given records the joined shell or PowerShell argument list as a script so payloads in script filenames, operands, or flags are scanned.
func (o *launchRead) given(shellName string, args []string) {
	text := strings.Join(args, " ")
	key := "given\x00" + shellName + "\x00" + text
	if strings.TrimSpace(text) == "" || o.seen[key] {
		return
	}
	o.seen[key] = true
	o.scripts = append(o.scripts, launchScript{shell: shellName, texts: []string{text}})
}

// script records a shell script along with all decoded variants produced by the approvals reader, marking the launch if scanning fails.
func (o *launchRead) script(shellName, code string) {
	key := "code\x00" + shellName + "\x00" + code
	if strings.TrimSpace(code) == "" || o.seen[key] {
		return
	}
	o.seen[key] = true
	if verdict := o.reader.Hardline(code); verdict == detect.ParserLimit || verdict == detect.MalformedExec {
		o.mark(verdict)
	}
	if o.reader.ScanIncomplete(code) {
		o.mark(tooComplex)
	}
	o.scripts = append(o.scripts, launchScript{shell: shellName, texts: append([]string{code}, o.reader.Variants(code)...)})
}
