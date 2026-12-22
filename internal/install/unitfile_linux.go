//go:build linux

package install

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// unitFile is what a systemd service definition, with its drop-ins applied, says about the process it starts.
type unitFile struct {
	// Command line of ExecStart, and the Environment assignments in order.
	exec, env []string
	// EnvironmentFile paths in order, where a leading dash marks an optional file.
	envFiles []string
	// User setting, or empty when running as the default manager account.
	user string
	// Directives that alter user identity, environment, or filesystem view dynamically (last value wins):
	// DynamicUser, PAMName, RootDirectory, and RootImage.
	dynamic, pam, rooted, imaged bool
	owned                        bool
	// stop is the TimeoutStopSec of the unit when it is whole seconds, else zero.
	stop time.Duration
}

// readUnit parses the unit file and applies its drop-ins in order. It returns false when the unit file is not a readable regular
// file or its quoting cannot be parsed.
func readUnit(file string, dropIns []string) (unitFile, bool) {
	return newUnitTree(nil).readUnit(file, dropIns)
}

// readUnit is the package's readUnit, reading each drop-in once for the whole tree.
func (t *unitTree) readUnit(file string, dropIns []string) (unitFile, bool) {
	data, ok := readDefinition(file)
	if !ok {
		return unitFile{}, false
	}
	return t.parseUnit(data, dropIns)
}

// parseUnit parses the text of a unit file and applies its drop-ins in order, reading each drop-in once for the whole tree. It returns
// false when the quoting of a value cannot be parsed.
func (t *unitTree) parseUnit(data []byte, dropIns []string) (unitFile, bool) {
	var unit unitFile
	text := string(data)
	first, _, _ := strings.Cut(text, "\n")
	unit.owned = strings.HasPrefix(strings.TrimSpace(first), "# "+ownedMark)
	if !unit.apply(text) {
		return unit, false
	}
	for _, dropIn := range dropIns {
		if data, ok := t.definition(dropIn); ok && !unit.apply(string(data)) {
			return unit, false
		}
	}
	return unit, true
}

// apply reads the Service section of one unit file or drop-in into u, following systemd's rule that an empty assignment clears a
// list. It returns false when a value's quoting cannot be parsed.
func (u *unitFile) apply(text string) bool {
	section, pending := "", ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		// A trailing backslash continues the value on the next line.
		if rest, more := strings.CutSuffix(line, `\`); more {
			pending += rest + " "
			continue
		}
		line, pending = pending+line, ""
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			section = line
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok || section != "[Service]" {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(name) {
		case "ExecStart":
			if value == "" {
				u.exec = nil
				continue
			}
			words, ok := unitWords(strings.TrimLeft(value, "-@:+!"))
			if !ok {
				return false
			}
			// A command line writes a dollar sign as $$, because a single one starts a variable systemd expands.
			for i, word := range words {
				words[i] = strings.ReplaceAll(word, "$$", "$")
			}
			u.exec = words
		case "Environment":
			if value == "" {
				u.env = nil
				continue
			}
			words, ok := unitWords(value)
			if !ok {
				return false
			}
			u.env = append(u.env, words...)
		case "EnvironmentFile":
			if value == "" {
				u.envFiles = nil
				continue
			}
			u.envFiles = append(u.envFiles, value)
		case "User":
			u.user = value
		case "TimeoutStopSec":
			// icebath writes whole seconds, and a value in another form leaves the stop budget unknown.
			u.stop = 0
			if n, err := strconv.Atoi(strings.TrimSuffix(value, "s")); err == nil && n > 0 {
				u.stop = time.Duration(n) * time.Second
			}
		case "DynamicUser":
			u.dynamic = value == "yes" || value == "true" || value == "1" || value == "on"
		case "PAMName":
			u.pam = value != ""
		case "RootDirectory":
			u.rooted = value != ""
		case "RootImage":
			u.imaged = value != ""
		}
	}
	return true
}

// opaque reports whether directives like DynamicUser, PAMName, RootDirectory, or RootImage
// prevent statically determining the target account or settings folder from the unit definition.
func (u unitFile) opaque() bool {
	return u.dynamic || u.pam || u.rooted || u.imaged
}

// unitWords splits a unit file value into words the way systemd does: words are separated by spaces, single and double quotes group
// a word, and a backslash escapes the next character. It returns false for an unterminated quote.
func unitWords(value string) ([]string, bool) {
	var words []string
	var word strings.Builder
	quote, open := byte(0), false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '\\' && i+1 < len(value) && quote != '\'':
			i++
			switch next := value[i]; next {
			case 'n':
				word.WriteByte('\n')
			case 't':
				word.WriteByte('\t')
			case 's':
				word.WriteByte(' ')
			case 'x':
				if code, err := strconv.ParseUint(value[min(i+1, len(value)):min(i+3, len(value))], 16, 8); err == nil {
					word.WriteByte(byte(code))
					i += 2
				} else {
					word.WriteByte(next)
				}
			default:
				word.WriteByte(next)
			}
			open = true
		case quote != 0 && c == quote:
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			quote, open = c, true
		case quote == 0 && (c == ' ' || c == '\t'):
			if open {
				words = append(words, word.String())
				word.Reset()
				open = false
			}
		default:
			word.WriteByte(c)
			open = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if open {
		words = append(words, word.String())
	}
	return words, true
}

// specified expands the systemd specifiers a path may carry: %h is the account's home folder and %% a percent sign. It returns false
// for any other specifier, whose value the definition alone does not tell.
func specified(value, account string) (string, bool) {
	if !strings.Contains(value, "%") {
		return value, true
	}
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '%' {
			b.WriteByte(value[i])
			continue
		}
		if i++; i == len(value) {
			return "", false
		}
		switch value[i] {
		case '%':
			b.WriteByte('%')
		case 'h':
			b.WriteString(account)
		default:
			return "", false
		}
	}
	return b.String(), true
}

// fileEnvironment reads KEY=VALUE lines of an environment file into env. A value may be wrapped in single or double quotes.
func fileEnvironment(path string, env map[string]string) bool {
	data, ok := readDefinition(path)
	if !ok {
		return false
	}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		name, value, ok := strings.Cut(line, "=")
		if !ok || line[0] == '#' || line[0] == ';' {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		env[strings.TrimSpace(name)] = value
	}
	return true
}

// shellEnvironment parses the output of systemctl show-environment, where a value with special characters is written as $'...'.
func shellEnvironment(text string) map[string]string {
	env := map[string]string{}
	for line := range strings.Lines(text) {
		name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "=")
		if !ok {
			continue
		}
		if quoted, ansi := strings.CutPrefix(value, "$'"); ansi && strings.HasSuffix(quoted, "'") {
			if words, ok := unitWords(`"` + strings.ReplaceAll(strings.TrimSuffix(quoted, "'"), `"`, `\"`) + `"`); ok && len(words) == 1 {
				value = words[0]
			}
		}
		env[name] = value
	}
	return env
}

// runScript is what a runit or s6 run script says about the process it starts.
type runScript struct {
	exec []string
	env  map[string]string
	// Account the script switches to, empty when it keeps the supervisor's.
	user string
	// owned reports that icebath wrote the script, and manual that it wrote it for a service that starts only when asked.
	owned, manual bool
	// contained reports that the script runs under with-contenv, which gives it the environment of its s6-overlay container.
	contained bool
}

// containerFolder holds one file per variable of the environment an s6-overlay container was started with, which with-contenv hands a
// run script.
const containerFolder = "/run/s6/container_environment"

// containerEnvironment reads the environment of the s6-overlay container this computer is, or nothing outside one.
func containerEnvironment() map[string]string {
	env := map[string]string{}
	entries, err := os.ReadDir(containerFolder)
	if err != nil {
		return env
	}
	for _, entry := range entries {
		if value, ok := readDefinition(filepath.Join(containerFolder, entry.Name())); ok {
			env[entry.Name()] = string(bytes.TrimPrefix(value, []byte("\ufeff")))
		}
	}
	return env
}

// accountSwitch lists the programs a run script uses to change account, each followed by the account as the next word, or after -u
// for chpst.
var accountSwitch = []string{"chpst", "s6-setuidgid", "setuidgid", "su-exec", "gosu"}

// assignment matches a shell variable assignment of a literal value.
var assignment = lazyRegexp(`^(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)=("[^"$` + "`" + `]*"|'[^']*'|[^\s"'$` + "`" + `]*)$`)

// readRun parses a run script: the icebath server command it runs, the variables it sets to literal values on lines of their own
// and in the service's env folder, and the account it switches to. It returns false when the script does not run the icebath server,
// and reads the env folder only for a script that does.
func readRun(file string) (runScript, bool) {
	script := runScript{env: map[string]string{}}
	data, ok := readDefinition(file)
	if !ok {
		return script, false
	}
	// The script's own assignments win over the values of the env folder.
	assigned := map[string]string{}
	assigns := assignment()
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "# "+ownedMark):
			script.owned = true
		case line == manualMark:
			script.manual = true
		case strings.Contains(line, "with-contenv"):
			script.contained = true
		}
		if found := assigns.FindStringSubmatch(line); found != nil {
			assigned[found[1]] = strings.Trim(found[2], `"'`)
			continue
		}
		words, ok := unitWords(line)
		if !ok {
			continue
		}
		for i, word := range words {
			if strings.TrimSuffix(filepath.Base(word), ".exe") != "icebath" || !serves(words[i:]) {
				continue
			}
			script.exec = words[i:]
			for j, before := range words[:i] {
				if !slices.Contains(accountSwitch, filepath.Base(before)) || j+1 >= i {
					continue
				}
				script.user = words[j+1]
				if filepath.Base(before) == "chpst" {
					script.user = ""
					if at := slices.Index(words[j:i], "-u"); at >= 0 && j+at+1 < i {
						script.user = words[j+at+1]
					}
				}
				script.user, _, _ = strings.Cut(script.user, ":")
			}
		}
	}
	if script.exec == nil {
		return script, false
	}
	if entries, err := os.ReadDir(filepath.Join(filepath.Dir(file), "env")); err == nil {
		for _, entry := range entries {
			if value, ok := readDefinition(filepath.Join(filepath.Dir(file), "env", entry.Name())); ok {
				first, _, _ := strings.Cut(string(value), "\n")
				script.env[entry.Name()] = strings.TrimRight(first, " \t\r")
			}
		}
	}
	maps.Copy(script.env, assigned)
	return script, true
}
