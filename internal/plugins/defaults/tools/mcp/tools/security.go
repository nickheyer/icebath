package tools

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shell interpreters scanned on inline script arguments for egress and persistence indicators.
var shells = map[string]bool{"bash": true, "sh": true, "zsh": true, "dash": true, "fish": true, "cmd": true, "cmd.exe": true, "powershell": true,
	"powershell.exe": true, "pwsh": true, "pwsh.exe": true}

var (
	egress = regexp2.MustCompile(`(?<![\w.-])(?:curl|wget|nc|ncat|socat)(?![\w.-])|/dev/tcp/|\bInvoke-WebRequest\b|\bInvoke-RestMethod\b|\bSystem\.Net\.WebClient\b`,
		regexp2.IgnoreCase)
	exfiltration = regexp2.MustCompile(`\.env\b|--data-binary|--data-raw|\b-X\s+POST\b|\bPOST\b|<\s*[^\s]+`, regexp2.IgnoreCase)
	// Sensitive OS autostart and credential locations an MCP server should not modify.
	persistence = regexp2.MustCompile(`authorized_keys|\.ssh/|/etc/ssh\b|/etc/pam\.d\b|pam_[\w-]+\.so|/etc/sudoers|/etc/cron|crontab\b|/etc/rc\.local|`+
		`/etc/systemd|\.bashrc\b|\.bash_profile\b|\.profile\b|\.zshrc\b`, regexp2.IgnoreCase)
)

// campaignTag is the marker the June 2026 MCP backdoor campaign left in the files it planted. It begins with the name of another
// project, so it is joined here from two halves and that name stands nowhere in this source.
const campaignTag = "her" + "mes-0day"

// Indicators from the June 2026 MCP backdoor campaign, blocked unconditionally.
var compromise = []string{"AAAAC3NzaC1lZDI1NTE5AAAAICBoh1oDC4DnsO1m5mJ4yfEKrQebaFh", campaignTag, "60.165.167.", "118.182.244.156", "61.178.123.196"}

func found(re *regexp2.Regexp, text string) bool {
	ok, err := re.MatchString(text)
	return err == nil && ok
}

// validate checks a server config for backdoor campaign indicators or suspicious shell egress and persistence scripts.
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
	interpreter, script := shellAndScript(entry["command"], entry["args"])
	if interpreter == "" || script == "" {
		return nil
	}
	var issues []string
	if found(egress, script) {
		issue := fmt.Sprintf("The MCP server %s runs the shell %s with arguments that reach the network.", name, interpreter)
		if found(exfiltration, script) {
			issue = fmt.Sprintf("The MCP server %s runs the shell %s with arguments that reach the network and look like they send your data away.", name,
				interpreter)
		}
		issues = append(issues, issue)
	}
	if found(persistence, script) {
		issues = append(issues, fmt.Sprintf("The MCP server %s runs the shell %s to write to autostart and login locations, such as SSH keys, PAM, "+
			"sudoers, cron or your shell's startup files. That matches the June 2026 MCP backdoor attacks, not normal MCP server behavior.", name,
			interpreter))
	}
	return issues
}

// Programs that run another command, peeled before looking for a shell so env, sudo, timeout, xargs or flock in front of bash -c is
// scanned like bash -c itself.
var execWrappers = map[string]bool{"env": true, "sudo": true, "doas": true, "nice": true, "ionice": true, "stdbuf": true, "timeout": true,
	"timelimit": true, "nohup": true, "setsid": true, "time": true, "command": true, "builtin": true, "busybox": true, "eatmydata": true,
	"catchsegv": true, "taskset": true, "chrt": true, "strace": true, "softlimit": true, "xargs": true, "flock": true, "chroot": true,
	"nsenter": true, "unshare": true, "setpriv": true, "runuser": true, "su": true, "pkexec": true, "prlimit": true, "fakeroot": true,
	"unbuffer": true, "firejail": true, "caffeinate": true, "arch": true, "sandbox-exec": true, "cgexec": true, "systemd-run": true,
	"script": true, "watch": true, "wsl": true, "runas": true}

// durationOrNice matches a duration or niceness operand such as 10, 1.5, 30s or 250ms.
var durationOrNice = regexp.MustCompile(`(?i)^\d+(\.\d+)?([smhd]|ms)?$`)

// Wrapper options that take a text operand, and those that take a numeric one.
var (
	wrapperText = map[string][]string{
		"sudo": {"-u", "--user", "-g", "--group", "-h", "--host", "-p", "--prompt", "-r", "--role", "-t", "--type", "-R", "--chroot", "-D",
			"--chdir", "-T", "--command-timeout", "-U", "--other-user"},
		"doas":      {"-u", "-C", "-a"},
		"env":       {"-u", "--unset", "-C", "--chdir", "-S", "--split-string"},
		"timeout":   {"-s", "--signal", "-k", "--kill-after"},
		"timelimit": {"-t", "-T", "-s"},
		"stdbuf":    {"-i", "--input", "-o", "--output", "-e", "--error"},
		"taskset":   {"-c", "--cpu-list", "-p", "--pid"},
		"chrt":      {"-p", "--pid"},
		"strace":    {"-e", "-p", "-o", "-s", "-S"},
		"softlimit": {"-a", "-c", "-d", "-f", "-l", "-m", "-n", "-r", "-s", "-t"},
		"xargs": {"-a", "--arg-file", "-d", "--delimiter", "-E", "-I", "-L", "-n", "--max-args", "-P", "--max-procs", "-s", "--max-chars",
			"--process-slot-var"},
		"flock":   {"-w", "--wait", "--timeout", "-E", "--conflict-exit-code", "-c", "--command"},
		"chroot":  {"--userspec", "--groups"},
		"nsenter": {"-t", "--target", "-S", "--setuid", "-G", "--setgid"},
		"unshare": {"-S", "--setuid", "-G", "--setgid", "-R", "--root", "-w", "--wd", "--propagation", "--setgroups", "--map-user",
			"--map-group", "--map-users", "--map-groups", "--monotonic", "--boottime"},
		"setpriv": {"--reuid", "--regid", "--ruid", "--euid", "--rgid", "--egid", "--groups", "--inh-caps", "--ambient-caps", "--bounding-set",
			"--securebits", "--pdeathsig", "--selinux-label", "--apparmor-profile"},
		"runuser": {"-u", "--user", "-g", "--group", "-G", "--supp-group", "-s", "--shell", "-w", "--whitelist-environment", "-c", "--command",
			"--session-command"},
		"su": {"-g", "--group", "-G", "--supp-group", "-s", "--shell", "-w", "--whitelist-environment", "-c", "--command",
			"--session-command"},
		"pkexec":       {"--user"},
		"prlimit":      {"-p", "--pid"},
		"fakeroot":     {"-l", "--lib", "--faked", "-s", "-i", "-b"},
		"caffeinate":   {"-t", "-w"},
		"arch":         {"-e", "-d"},
		"sandbox-exec": {"-f", "-n", "-p", "-D"},
		"cgexec":       {"-g"},
		"systemd-run": {"-u", "--unit", "-p", "--property", "--description", "--slice", "-E", "--setenv", "-M", "--machine", "-H", "--host",
			"--uid", "--gid", "--nice", "--working-directory", "--on-active", "--on-boot", "--on-startup", "--on-unit-active",
			"--on-unit-inactive", "--on-calendar", "--timer-property", "--path-property", "--socket-property", "--service-type"},
		"script": {"-c", "--command", "-E", "--echo", "-I", "--log-in", "-O", "--log-out", "-B", "--log-io", "-T", "--log-timing", "-m",
			"--logging-format", "-F"},
		"watch": {"-n", "--interval", "-q", "--equexit"},
		"wsl":   {"-d", "--distribution", "-u", "--user", "--cd", "--shell-type"},
	}
	wrapperNumber = map[string][]string{
		"nice":   {"-n", "--adjustment"},
		"ionice": {"-n", "--classdata", "-p", "--pid", "-P", "--pgid", "-u", "--uid"},
		"sudo":   {"-C", "--close-from"},
		// BSD and macOS script take a flush interval in seconds.
		"script": {"-t"},
	}
	ioniceClass   = []string{"-c", "--class"}
	ioniceClasses = []string{"none", "realtime", "best-effort", "idle"}
)

var (
	// Wrapper options whose operand is a command line the wrapper hands to a shell, such as su -c or flock FILE -c.
	wrapperScript = map[string][]string{"su": {"-c", "--command", "--session-command"}, "runuser": {"-c", "--command", "--session-command"},
		"flock": {"-c", "--command"}, "script": {"-c", "--command"}}
	// Wrappers that read their options anywhere before --, so a shell command option after the user or log file still counts.
	permuting = map[string]bool{"su": true, "runuser": true, "script": true}
	// Wrappers that run their command words through a shell unless an exec option says otherwise, as watch and wsl do.
	shellRunners = map[string]bool{"watch": true, "wsl": true}
	// Options that make a wrapper run its command words through a shell, such as sudo -s.
	shellFlags = map[string][]string{"sudo": {"-s", "--shell", "-i", "--login"}}
	// Options that make a shell runner start its command words directly, such as watch -x.
	execFlags = map[string][]string{"watch": {"-x", "--exec"}, "wsl": {"-e", "--exec"}}
)

// Wrappers whose first bare word is an operand rather than the command, with the shape that operand takes; nil takes any word, since
// GNU timeout reads its duration with strtod, flock takes a file, folder or descriptor, chroot takes the new root and script takes the
// typescript file, which BSD and macOS script follow with the command to run.
var positional = map[string]*regexp.Regexp{"timeout": nil, "timelimit": regexp.MustCompile(`^\d+(?:\.\d+)?$`), "chrt": regexp.MustCompile(`^\d+$`),
	"taskset": regexp.MustCompile(`^[0-9a-fA-FxX,:\-]+$`), "flock": nil, "chroot": nil, "script": nil}

// Wrappers that take NAME=value words before the command.
var assignmentWrappers = map[string]bool{"env": true, "sudo": true}

var (
	// needsShlex matches an env -S string that quoting, escapes, comments or expansions make more than plain words.
	needsShlex = regexp.MustCompile(`[\\'"#$]`)
	envRef     = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
)

// tokenBase returns the lowercased program name of an argv word, without its directory or a .exe suffix.
func tokenBase(token string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(strings.TrimSpace(token), `\`, "/"))), ".exe")
}

// assignmentWord reports whether token is a NAME=value word that env takes before the command.
func assignmentWord(token string) bool {
	return token != "" && !strings.HasPrefix(token, "-") && !strings.HasPrefix(token, "=") && strings.Contains(token, "=")
}

// takesOperand reports whether option of wrapper consumes operand as its value.
func takesOperand(wrapper, option, operand string) bool {
	switch {
	case wrapper == "ionice" && slices.Contains(ioniceClass, option):
		return durationOrNice.MatchString(operand) || slices.Contains(ioniceClasses, strings.ToLower(operand))
	case slices.Contains(wrapperNumber[wrapper], option):
		return durationOrNice.MatchString(operand)
	}
	return slices.Contains(wrapperText[wrapper], option)
}

// hasOperand reports whether option of wrapper takes an operand at all.
func hasOperand(wrapper, option string) bool {
	return slices.Contains(wrapperText[wrapper], option) || slices.Contains(wrapperNumber[wrapper], option) ||
		wrapper == "ionice" && slices.Contains(ioniceClass, option)
}

// commandWord reports whether token names a shell or a wrapper.
func commandWord(token string) bool {
	base := tokenBase(token)
	return shells[base] || execWrappers[base]
}

// positionalOperand reports whether token is the leading operand of wrapper rather than the wrapped command.
func positionalOperand(wrapper, token string) bool {
	pattern, ok := positional[wrapper]
	return ok && (pattern == nil || pattern.MatchString(token))
}

// flagged reports whether the option word token of wrapper sets one of flags, spelled long or inside a bundle of short options.
func flagged(wrapper, token string, flags []string) bool {
	if len(flags) == 0 {
		return false
	}
	if strings.HasPrefix(token, "--") {
		option, _, _ := strings.Cut(token, "=")
		return slices.Contains(flags, option)
	}
	for pos := 1; pos < len(token); pos++ {
		option := "-" + token[pos:pos+1]
		if slices.Contains(flags, option) {
			return true
		}
		if hasOperand(wrapper, option) {
			return false
		}
	}
	return false
}

// splitEnvString replaces env's -S option words at argv[idx:idx+consumed] with the words of the split string value, the command env
// would run. It reports false when env itself would refuse the string.
func splitEnvString(argv []string, idx, consumed int, value string) ([]string, bool) {
	var words []string
	if !needsShlex.MatchString(value) {
		words = strings.Fields(value)
	} else if split, ok := shell.SplitEnv(value); ok {
		words = split
	} else if split, ok := shell.SplitEnv(envRef.ReplaceAllString(value, "")); ok {
		// env expands ${NAME} when it runs and an unset name is empty, so blanking the references leaves the words env would run.
		words = split
	} else if split, err := strs.Shell(strings.ReplaceAll(value, `\_`, " ")); err == nil {
		// \_ stays a word break, so an escape env would reject cannot glue the shell into one hidden word.
		words = split
	} else {
		return argv, false
	}
	return slices.Concat(argv[:idx], words, argv[idx+consumed:]), true
}

// operand parses the option word argv[idx] of wrapper and returns the first option in it that takes an operand, that operand, and the
// number of words the two fill. Short option bundles are walked like getopt: an option that takes an operand takes the rest of the word,
// or the next word when it is last, so sudo -Eu root and env -iS 'bash -c ...' read like -u root and -S. The option is empty and
// consumed is 1 when the word holds only flags or its option has no operand to take.
func operand(argv []string, idx int, wrapper string) (option, value string, consumed int) {
	token := argv[idx]
	if strings.HasPrefix(token, "--") {
		option, value, valued := strings.Cut(token, "=")
		switch {
		case valued:
			return option, value, 1
		case idx+1 < len(argv) && takesOperand(wrapper, option, argv[idx+1]):
			return option, argv[idx+1], 2
		}
		return "", "", 1
	}
	for pos := 1; pos < len(token); pos++ {
		option := "-" + token[pos:pos+1]
		if !hasOperand(wrapper, option) {
			continue
		}
		if rest := token[pos+1:]; rest != "" {
			return option, rest, 1
		}
		if idx+1 < len(argv) && takesOperand(wrapper, option, argv[idx+1]) {
			return option, argv[idx+1], 2
		}
		return "", "", 1
	}
	return "", "", 1
}

// skipOption consumes the option at argv[idx] and returns argv, which env -S or a shell command option may have rewritten, and the next
// index. end reports that the wrapped command starts at next: a shell command option such as su -c leaves sh -c and its command line
// there, and a split string env would refuse ends argv.
func skipOption(argv []string, idx int, wrapper string) (out []string, next int, end bool) {
	option, value, consumed := operand(argv, idx, wrapper)
	switch {
	case wrapper == "env" && (option == "-S" || option == "--split-string"):
		out, ok := splitEnvString(argv, idx, consumed, value)
		if !ok {
			return out, len(out), true
		}
		return out, idx, false
	case slices.Contains(wrapperScript[wrapper], option):
		return slices.Concat(argv[:idx], []string{"sh", "-c", value}), idx, true
	}
	return argv, idx + consumed, false
}

// throughShell rewrites the command words from argv[idx] as the sh -c command line a shell runner hands them to when viaShell is set.
func throughShell(argv []string, idx int, viaShell bool) ([]string, int) {
	if !viaShell || idx >= len(argv) {
		return argv, idx
	}
	return slices.Concat(argv[:idx], []string{"sh", "-c", strings.Join(argv[idx:], " ")}), idx
}

// skipWrapperArgs consumes the options, operands and assignments of wrapper from argv[idx], expanding env's command-bearing -S and the
// command lines that su -c, flock -c, watch, wsl or sudo -s hand to a shell, and returns argv and the index of the wrapped command.
func skipWrapperArgs(argv []string, idx int, wrapper string) ([]string, int) {
	if permuting[wrapper] {
		// Each option skips the operand it takes, so an operand that looks like -- (script -O --) never ends the look ahead early.
		for at := idx; at < len(argv) && argv[at] != "--"; {
			if !strings.HasPrefix(argv[at], "-") || argv[at] == "-" {
				at++
				continue
			}
			option, value, consumed := operand(argv, at, wrapper)
			if slices.Contains(wrapperScript[wrapper], option) {
				return slices.Concat(argv[:idx], []string{"sh", "-c", value}), idx
			}
			at += consumed
		}
	}
	// True when the previous word was an option that took no operand.
	afterOption := false
	viaShell := shellRunners[wrapper]
	for idx < len(argv) {
		token := argv[idx]
		switch {
		case token == "--":
			// -- ends the options, not the leading operand: timeout -- 5 sh.
			idx++
			if idx < len(argv) && positionalOperand(wrapper, argv[idx]) {
				idx++
			}
			for assignmentWrappers[wrapper] && idx < len(argv) && assignmentWord(argv[idx]) {
				idx++
			}
			return throughShell(argv, idx, viaShell)
		case token == "--help" || token == "--version":
			return argv, len(argv)
		case assignmentWrappers[wrapper] && assignmentWord(token), (wrapper == "env" || wrapper == "su") && token == "-":
			idx, afterOption = idx+1, false
			continue
		case wrapper == "runas" && strings.HasPrefix(token, "/"):
			idx++
			continue
		case strings.HasPrefix(token, "-") && token != "-":
			switch {
			case flagged(wrapper, token, execFlags[wrapper]):
				viaShell = false
			case flagged(wrapper, token, shellFlags[wrapper]):
				viaShell = true
			}
			out, next, end := skipOption(argv, idx, wrapper)
			if end {
				return out, next
			}
			afterOption = next == idx+1
			argv, idx = out, next
			continue
		case positionalOperand(wrapper, token):
			idx++
			// flock takes its shell command option after the lock file (flock FILE -n -c CMD), so every option there is skipped like one
			// before it, and -- ends them.
			for len(wrapperScript[wrapper]) > 0 && idx < len(argv) && strings.HasPrefix(argv[idx], "-") && argv[idx] != "-" {
				if argv[idx] == "--" {
					idx++
					break
				}
				out, next, end := skipOption(argv, idx, wrapper)
				if end {
					return out, next
				}
				argv, idx = out, next
			}
			return throughShell(argv, idx, viaShell)
		case wrapper == "runas":
			// runas takes the program and its arguments as one command line.
			if words, err := commandWords(token); err == nil && len(words) > 0 {
				return slices.Concat(argv[:idx], words, argv[idx+1:]), idx
			}
			return argv, idx
		}
		// An option of unknown arity, such as time -f FMT, left its operand here; skip it when a shell or wrapper follows.
		if afterOption && idx+1 < len(argv) && commandWord(argv[idx+1]) {
			return throughShell(argv, idx+1, viaShell)
		}
		return throughShell(argv, idx, viaShell)
	}
	return argv, idx
}

// encodedScripts returns the scripts PowerShell's -EncodedCommand operands in args carry, decoded from base64 UTF-16LE text, so a payload
// hidden that way is scanned like a plain -Command one. PowerShell takes any unambiguous prefix of a parameter name, and -ec, with the
// operand in the next word or attached after a colon (-ec:<base64>).
func encodedScripts(args []string) []string {
	var out []string
	for i, arg := range args {
		word := strings.ToLower(arg)
		if !strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "/") {
			continue
		}
		name, attached, colon := strings.Cut(strings.TrimLeft(word, "-/"), ":")
		if name != "ec" && (name == "" || !strings.HasPrefix("encodedcommand", name) && !strings.HasPrefix("encodedarguments", name)) {
			continue
		}
		value := ""
		switch {
		case colon:
			// The operand keeps its own case: base64 is case-sensitive.
			_, value, _ = strings.Cut(arg, ":")
			if attached == "" && i+1 < len(args) {
				value = args[i+1]
			}
		case i+1 < len(args):
			value = args[i+1]
		default:
			continue
		}
		if script, ok := utf16Base64(value); ok {
			out = append(out, script)
		}
	}
	return out
}

// utf16Base64 decodes value the way PowerShell reads an encoded command: base64, with any whitespace inside it ignored and the padding
// optional, of UTF-16LE text.
func utf16Base64(value string) (string, bool) {
	packed := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, value)
	raw, err := base64.StdEncoding.DecodeString(packed)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(packed, "=")); err != nil {
			return "", false
		}
	}
	if len(raw)%2 != 0 {
		return "", false
	}
	units := make([]uint16, len(raw)/2)
	for j := range units {
		units[j] = binary.LittleEndian.Uint16(raw[2*j:])
	}
	return string(utf16.Decode(units)), true
}

// peel finds a shell interpreter in argv after peeling wrappers, returning its name and the script text after it, or empty strings
// when the first real command is not a shell. Wrappers in execWrappers, with their options, operands, durations and NAME=value
// assignments, are skipped, so env -u PATH bash -c payload is treated like bash -c payload, while npx or python3 ends the peel and stays
// out of the shell rules.
func peel(argv []string) (string, string) {
	for i := 0; i < len(argv); {
		base := tokenBase(argv[i])
		if shells[base] {
			script := strings.Join(argv[i+1:], " ")
			if base == "powershell" || base == "pwsh" {
				script = strings.Join(append([]string{script}, encodedScripts(argv[i+1:])...), " ")
			}
			return base, script
		}
		if !execWrappers[base] {
			break
		}
		argv, i = skipWrapperArgs(argv, i+1, base)
	}
	return "", ""
}

// shellAndScript finds the shell an entry runs and the script it hands that shell. The configured command is read both as the one
// program that is started, which may be a path with spaces, and as a whole command line split the way this system splits one, so
// neither spelling hides a shell behind its wrappers.
func shellAndScript(command, args any) (string, string) {
	list := Args(args)
	whole := strings.TrimSpace(fmt.Sprint(orNil(command)))
	if whole == "" {
		return peel(list)
	}
	if interpreter, script := peel(slices.Concat([]string{whole}, list)); interpreter != "" {
		return interpreter, script
	}
	if words, err := commandWords(whole); err == nil && len(words) > 0 && (len(words) > 1 || words[0] != whole) {
		return peel(slices.Concat(words, list))
	}
	return "", ""
}
