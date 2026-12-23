package detect

import (
	"bytes"
	endian "encoding/binary"
	"encoding/xml"
	"html"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// A command that hands a service manager, a scheduler or a launcher a definition is judged by what the definition runs, never by where
// the file lies or what its name or its comments say: a folder named icebath holding a user's own unit runs no icebath server, while a
// unit of any name whose ExecStart runs the icebath program starts one.

// reading names what the walk reads a file as: a script a shell runs, or a definition another program runs commands from.
type reading int

const (
	// A shell script
	asScript reading = iota
	// A systemd unit file or one of its drop-ins
	asUnit
	// A launchd property list, in its XML or binary form
	asPlist
	// A crontab
	asTable
	// A file in the launcher folder, run by its bare name
	asLauncher
	// A Windows Script Host file (VBScript or JScript)
	asHost
	// A Windows scheduled task in XML
	asTask
)

// script is a file the walk reads, whether the command runs what it holds (rather than only naming it), and what it is read as.
type script struct {
	path string
	runs bool
	as   reading
}

// Largest launcher, environment file or other small definition part the guard reads. A larger program in the launcher folder is any
// other program on the PATH, which the guard does not open.
const maxLauncherBytes = 64 << 10

// Most entries the guard reads of one folder of drop-ins, wanted units or plists.
const maxListed = 512

// The comment that starts every service definition icebath writes (install.ownedMark), the comment line of every profile launcher icebath
// writes (profile.aliasMarker), and the description of every scheduled task icebath creates.
var (
	ownedDefinition = native(`(?m)^[ \t]*(?:#|'|<!--)[ \t]*Written by icebath\b`)
	ownedLauncher   = native(`(?im)^[ \t]*(?:#|rem\b|::)[ \t]*icebath launcher \S+ in `)
	ownedTask       = native(`(?is)<Description>[^<]*Written by icebath\b`)
)

// definitionsIn returns the definitions the commands of command start, enable, load, schedule or run, each to be read for what it runs:
// the unit files and drop-ins of the units systemctl starts, reloads, enables, links or adds to a target, the plists launchctl loads or
// starts, the crontab crontab installs from a file, the script at runs with -f, the script a Windows script host runs, the XML a
// scheduled task is created from, and the program a bare command name runs from the launcher folder.
func (b *budget) definitionsIn(command, cwd string, runs bool) []script {
	var out []script
	for _, segment := range lifecycleSegments(command) {
		index, ok := commandIndex(segment)
		if !ok {
			continue
		}
		for _, at := range commandStarts(segment, index) {
			if at < len(segment) {
				out = append(out, b.definitionsAt(segment, at, cwd, runs)...)
			}
		}
	}
	return out
}

// definitionsAt returns the definitions the command at segment[at] runs (see definitionsIn).
func (b *budget) definitionsAt(segment []string, at int, cwd string, runs bool) []script {
	word := segment[at]
	name := strings.TrimSuffix(pythonLowerName(executableName(word)), ".exe")
	args := segment[at+1:]
	named := func(file string, as reading) []script {
		if p, ok := candidate(file, cwd); ok {
			return []script{{path: p, runs: runs, as: as}}
		}
		return nil
	}
	var out []script
	switch name {
	case "systemctl":
		for _, unit := range systemctlUnits(args) {
			out = append(out, b.unitScripts(unit, cwd, runs)...)
		}
	case "launchctl":
		out = b.plists(args, cwd, runs)
	case "crontab":
		if table := crontabTable(args); table != "" && table != "-" {
			out = named(table, asTable)
		}
	case "at", "batch":
		if file, _ := atInput(args); file != "" {
			out = named(file, asScript)
		}
	case "wscript", "cscript":
		if file := hostScript(args); file != "" {
			out = named(file, asHost)
		}
	case "schtasks":
		if file := taskXML(args); file != "" {
			out = named(file, asTask)
		}
	}
	return append(out, b.launcherAt(word, runs)...)
}

// launcherAt returns the file a bare command name runs from the launcher folder, the folder icebath writes its profile launchers to (with
// .bat or .cmd after the name on Windows, where a bare name runs either), or nothing. A launcher run by its path is read like any other
// script the command runs.
func (b *budget) launcherAt(word string, runs bool) []script {
	folder := b.guard.Launchers
	if folder == "" || word == "" || strings.ContainsAny(word, `/\`) || word == "." || word == ".." {
		return nil
	}
	names := []string{word}
	if runtime.GOOS == "windows" && filepath.Ext(word) == "" {
		names = append(names, word+".bat", word+".cmd")
	}
	var out []script
	for _, name := range names {
		if p := filepath.Join(folder, name); b.present(p) {
			out = append(out, script{path: p, runs: runs, as: asLauncher})
		}
	}
	return out
}

// present reports whether path is a regular file on this computer, or a file a heredoc earlier in the command writes.
func (b *budget) present(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if len(b.written[writtenKey(path, "")]) > 0 {
		return true
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// listed returns the names of the entries of folder on this computer, at most maxListed, or none when it cannot be read.
func listed(folder string) []string {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries[:min(len(entries), maxListed)] {
		out = append(out, entry.Name())
	}
	return out
}

// readAs reads the file s names the way the walk reads it: a property list as its bytes, in its XML or binary form; a launcher no larger
// than maxLauncherBytes, passing a larger or unreadable one as any program on the PATH; anything else as a script.
func (b *budget) readAs(s script) (string, bool, string) {
	switch s.as {
	case asPlist:
		data, present, reason := readFile(s.path, b.bytes)
		return string(data), present, reason
	case asLauncher:
		text, present, _ := readScript(s.path, min(b.bytes, maxLauncherBytes))
		return text, present, ""
	}
	return readScript(s.path, b.bytes)
}

// defined returns the commands the file s runs, given what it holds: a script's text itself; the commands of a definition, one to a
// line; with the definitions those lead to (the units a unit wants, requires, binds to or activates). A definition icebath wrote is a
// start of an icebath server whatever program it names, since an icebath server embedded in another program writes that program.
func (b *budget) defined(s script, text string) (run string, more []script, hit Target) {
	switch s.as {
	case asLauncher:
		if ownedLauncher().MatchString(text) || ownedDefinition().MatchString(text) {
			return "", nil, TargetStart
		}
		return text, nil, ""
	case asHost:
		if ownedDefinition().MatchString(text) {
			return "", nil, TargetStart
		}
		return hostRuns(text), nil, ""
	case asUnit:
		if ownedDefinition().MatchString(text) {
			return "", nil, TargetStart
		}
		u := readUnit(text, unitOf(s.path))
		for _, dep := range u.deps {
			more = append(more, b.unitScripts(dep, "", s.runs)...)
		}
		return b.unitRun(u), more, ""
	case asPlist:
		if ownedDefinition().MatchString(text) {
			return "", nil, TargetStart
		}
		return plistRuns([]byte(text)), nil, ""
	case asTable:
		return cronRuns(text), nil, ""
	case asTask:
		if ownedTask().MatchString(text) {
			return "", nil, TargetStart
		}
		return taskRuns(text), nil, ""
	}
	return text, nil, ""
}

// Verbs of systemctl that run the commands of the units they name now or when the system or the session next starts, or that make a
// unit file one a later start finds: start, restart or reload a unit, isolate a target, enable or link a unit, add one to a target.
var systemctlRuns = strs.Set("start", "restart", "try-restart", "condrestart", "reload", "condreload", "force-reload",
	"reload-or-restart", "try-reload-or-restart", "reload-or-try-restart", "isolate", "enable", "reenable", "link", "add-wants",
	"add-requires")

// Options of systemctl that take the next word as their value.
var systemctlValues = strs.Set("-H", "--host", "-M", "--machine", "-C", "--capsule", "-t", "--type", "-p", "--property", "-P", "-s",
	"--signal", "-n", "--lines", "-o", "--output", "--root", "--image", "--image-policy", "--job-mode", "--kill-whom", "--kill-value",
	"--what", "--state", "--message", "--timestamp", "--when", "--boot-loader-menu", "--boot-loader-entry", "--reboot-argument",
	"--preset-mode", "--drop-in", "--check-inhibitors")

// systemctlUnits returns the units or unit files a systemctl command runs or makes runnable (see systemctlRuns), or none.
func systemctlUnits(args []string) []string {
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			words = append(words, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			if !strings.Contains(arg, "=") && systemctlValues[arg] {
				i++
			}
			continue
		}
		words = append(words, arg)
	}
	if len(words) < 2 || !systemctlRuns[strings.ToLower(words[0])] {
		return nil
	}
	units := words[1:]
	// add-wants and add-requires name the target first, then the units it gains.
	if verb := strings.ToLower(words[0]); verb == "add-wants" || verb == "add-requires" {
		units = units[1:]
	}
	return units
}

// Unit types systemd knows; a unit name without one of them is a service.
var unitTypes = strs.Set("service", "socket", "device", "mount", "automount", "swap", "target", "path", "timer", "slice", "scope")

// unitName returns the full name of unit, with .service after a name of no known type.
func unitName(unit string) string {
	if dot := strings.LastIndexByte(unit, '.'); dot > 0 && unitTypes[unit[dot+1:]] {
		return unit
	}
	return unit + ".service"
}

// unitOf returns the name of the unit a unit file or drop-in at path belongs to.
func unitOf(path string) string {
	if dir := filepath.Base(filepath.Dir(path)); strings.HasSuffix(dir, ".d") && filepath.Ext(path) == ".conf" {
		return strings.TrimSuffix(dir, ".d")
	}
	return filepath.Base(path)
}

// unitScripts returns the files systemd reads unit (a name, or a path to a unit file) from in every folder it searches: the unit file,
// the template of an instance, every drop-in, and those of the units the unit's .wants, .requires and .upholds folders add. Each unit is
// looked up once in a walk, which ends a chain of units that want each other.
func (b *budget) unitScripts(unit, cwd string, runs bool) []script {
	if unit == "" || strings.ContainsAny(unit, "*?[") || strings.Contains(unit, "%") {
		return nil
	}
	var out []script
	name := unit
	if strings.ContainsAny(unit, `/\`) {
		if p, ok := candidate(unit, cwd); ok {
			out = append(out, script{path: p, runs: runs, as: asUnit})
		}
		name = executableName(unit)
	}
	name = unitName(name)
	if b.units[name] {
		return out
	}
	b.units[name] = true
	files := []string{name}
	stem, kind := name[:strings.LastIndexByte(name, '.')], name[strings.LastIndexByte(name, '.')+1:]
	if at := strings.IndexByte(stem, '@'); at >= 0 && at < len(stem)-1 {
		files = append(files, stem[:at+1]+"."+kind)
	}
	for _, folder := range unitFolders() {
		for _, file := range files {
			if p := filepath.Join(folder, file); b.present(p) {
				out = append(out, script{path: p, runs: runs, as: asUnit})
			}
		}
		for _, dir := range dropinDirs(stem, kind) {
			for _, entry := range listed(filepath.Join(folder, dir)) {
				if p := filepath.Join(folder, dir, entry); strings.HasSuffix(entry, ".conf") && b.present(p) {
					out = append(out, script{path: p, runs: runs, as: asUnit})
				}
			}
		}
		for _, wants := range []string{".wants", ".requires", ".upholds"} {
			for _, entry := range listed(filepath.Join(folder, name+wants)) {
				out = append(out, b.unitScripts(entry, "", runs)...)
			}
		}
	}
	return out
}

// dropinDirs returns the drop-in folders systemd reads for the unit stem.kind: its own, its template's, those of every dash prefix of
// its name (a-b-.service.d for a-b-c.service), and the one of every unit of its type (service.d).
func dropinDirs(stem, kind string) []string {
	dirs := []string{stem + "." + kind + ".d"}
	if at := strings.IndexByte(stem, '@'); at >= 0 && at < len(stem)-1 {
		dirs = append(dirs, stem[:at+1]+"."+kind+".d")
	}
	for i := len(stem) - 2; i > 0; i-- {
		if stem[i] == '-' {
			dirs = append(dirs, stem[:i+1]+"."+kind+".d")
		}
	}
	return append(dirs, kind+".d")
}

// unitFolders returns every folder systemd reads units from, for the user's manager and the system's, in their order of precedence.
func unitFolders() []string {
	home, _ := os.UserHomeDir()
	settled := func(name, fallback string) string {
		if value := os.Getenv(name); filepath.IsAbs(value) {
			return value
		}
		return fallback
	}
	listOf := func(name, fallback string) []string {
		value := os.Getenv(name)
		if value == "" {
			value = fallback
		}
		return filepath.SplitList(value)
	}
	settings := settled("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	data := settled("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	run := settled("XDG_RUNTIME_DIR", "")
	var out []string
	add := func(folders ...string) {
		for _, folder := range folders {
			if folder != "" && filepath.IsAbs(folder) && !slices.Contains(out, folder) {
				out = append(out, folder)
			}
		}
	}
	at := func(root string, parts ...string) string {
		if root == "" {
			return ""
		}
		return filepath.Join(append([]string{root}, parts...)...)
	}
	add(at(settings, "systemd", "user.control"), at(run, "systemd", "user.control"), at(run, "systemd", "transient"),
		at(run, "systemd", "generator.early"), at(settings, "systemd", "user"))
	for _, folder := range listOf("XDG_CONFIG_DIRS", "/etc/xdg") {
		add(at(folder, "systemd", "user"))
	}
	add("/etc/systemd/user", at(run, "systemd", "user"), "/run/systemd/user", at(run, "systemd", "generator"),
		at(data, "systemd", "user"))
	for _, folder := range listOf("XDG_DATA_DIRS", "/usr/local/share"+string(filepath.ListSeparator)+"/usr/share") {
		add(at(folder, "systemd", "user"))
	}
	add("/usr/local/lib/systemd/user", "/usr/lib/systemd/user", at(run, "systemd", "generator.late"))
	add("/etc/systemd/system.control", "/run/systemd/system.control", "/run/systemd/transient", "/run/systemd/generator.early",
		"/etc/systemd/system", "/etc/systemd/system.attached", "/run/systemd/system", "/run/systemd/system.attached",
		"/run/systemd/generator", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system",
		"/run/systemd/generator.late")
	return out
}

// Keys of a unit whose values are commands systemd runs, and keys whose values name units systemd starts with the unit, after it, when
// it fails or succeeds, enables with it, or that a timer, a path or a socket unit activates.
var (
	unitCommands = strs.Set("ExecStart", "ExecStartPre", "ExecStartPost", "ExecCondition", "ExecReload", "ExecStop", "ExecStopPre",
		"ExecStopPost")
	unitStarts = strs.Set("Wants", "Requires", "Requisite", "BindsTo", "Upholds", "OnSuccess", "OnFailure", "Also",
		"PropagatesReloadTo", "Unit", "Service")
)

// unitFile is what a unit file or drop-in sets that decides what it runs.
type unitFile struct {
	// Values of its command keys, as written
	commands []string
	// NAME=value assignments of Environment, in order
	env []string
	// Files EnvironmentFile names
	files []string
	// Units it leads systemd to start
	deps []string
}

// readUnit reads a unit file or drop-in of the unit name: its commands, environment and the units it leads to, the service a timer,
// a path or a socket unit activates by default among them.
func readUnit(text, name string) unitFile {
	var u unitFile
	var lines []string
	var current strings.Builder
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasSuffix(line, `\`) {
			current.WriteString(strings.TrimSuffix(line, `\`) + " ")
			continue
		}
		current.WriteString(line)
		lines = append(lines, current.String())
		current.Reset()
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	activates, accept := false, false
	for _, line := range lines {
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "[") {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case unitCommands[key]:
			if value != "" {
				u.commands = append(u.commands, value)
			}
		case key == "Environment":
			u.env = append(u.env, unitWords(value)...)
		case key == "EnvironmentFile":
			if file := strings.TrimPrefix(value, "-"); file != "" {
				u.files = append(u.files, file)
			}
		case unitStarts[key]:
			u.deps = append(u.deps, strings.Fields(value)...)
			activates = activates || key == "Unit" || key == "Service"
		case key == "Accept":
			accept = slices.Contains([]string{"yes", "true", "on", "1"}, strings.ToLower(value))
		}
	}
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && !activates {
		switch stem := name[:dot]; name[dot+1:] {
		case "timer", "path":
			u.deps = append(u.deps, stem+".service")
		case "socket":
			u.deps = append(u.deps, stem+".service")
			if accept {
				u.deps = append(u.deps, stem+"@.service")
			}
		}
	}
	return u
}

// unitRun returns the commands of u, one to a line, with the values its EnvironmentFile and Environment settings give substituted the
// way systemd substitutes them, and its specifiers for folders resolved.
func (b *budget) unitRun(u unitFile) string {
	values := map[string]string{}
	set := func(assignment string) {
		if name, value, ok := strings.Cut(assignment, "="); ok && environmentName().MatchString(name) {
			values[name] = value
		}
	}
	for _, assignment := range u.env {
		set(assignment)
	}
	for _, file := range u.files {
		if text, present, _ := readScript(specifiers(file), min(b.bytes, maxLauncherBytes)); present {
			for _, assignment := range environmentFile(text) {
				set(assignment)
			}
		}
	}
	var lines []string
	for _, value := range u.commands {
		lines = append(lines, unitCommand(specifiers(value), values)...)
	}
	return strings.Join(lines, "\n")
}

// A name a variable may have.
var environmentName = native(`^[A-Za-z_][A-Za-z0-9_]*$`)

// environmentFile returns the NAME=value assignments of an environment file, its comments and blank lines skipped, an export before a
// name and quotes around a value removed.
func environmentFile(text string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		if name, value, ok := strings.Cut(line, "="); ok {
			out = append(out, strings.TrimSpace(name)+"="+unquoted(strings.TrimSpace(value)))
		}
	}
	return out
}

// unquoted returns value without one pair of matching single or double quotes around it.
func unquoted(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// specifiers resolves the specifiers of a unit setting that name folders (%h home, %E settings, %t runtime) and %% (a percent sign).
func specifiers(value string) string {
	if !strings.Contains(value, "%") {
		return value
	}
	home, _ := os.UserHomeDir()
	settings := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(settings) && home != "" {
		settings = filepath.Join(home, ".config")
	}
	run := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(run) {
		run = "/run"
	}
	return strings.NewReplacer("%%", "%", "%h", home, "%E", settings, "%t", run).Replace(value)
}

// unitCommand returns the commands one command setting of a unit runs, each joined for the walk: the setting's prefixes removed (with @,
// the word after the program is the name it runs under, not an argument), its commands split at a lone semicolon, ${NAME} replaced
// within a word and a lone $NAME replaced by the words of its value. A command with the | prefix is a shell command line, kept as written.
func unitCommand(value string, values map[string]string) []string {
	var out []string
	var command []string
	flush := func() {
		if len(command) == 0 {
			return
		}
		first, named := command[0], false
		for first != "" && strings.IndexByte("@-:+!|", first[0]) >= 0 {
			named = named || first[0] == '@'
			first = first[1:]
		}
		words := append([]string{first}, command[1:]...)
		if first == "" {
			words = words[1:]
		}
		if named && len(words) > 1 {
			words = append(words[:1], words[2:]...)
		}
		var expanded []string
		for _, word := range words {
			if name, ok := strings.CutPrefix(word, "$"); ok && environmentName().MatchString(name) {
				if value, known := values[name]; known {
					expanded = append(expanded, strings.Fields(value)...)
					continue
				}
			}
			expanded = append(expanded, os.Expand(word, func(name string) string {
				if value, known := values[name]; known {
					return value
				}
				return "${" + name + "}"
			}))
		}
		if len(expanded) > 0 {
			out = append(out, shell.Join(expanded...))
		}
		command = nil
	}
	trimmed := strings.TrimLeft(value, "@-:+!")
	if strings.HasPrefix(trimmed, "|") {
		return []string{strings.TrimPrefix(trimmed, "|")}
	}
	for _, word := range unitWords(value) {
		switch word {
		case ";":
			flush()
		case `\;`:
			command = append(command, ";")
		default:
			command = append(command, word)
		}
	}
	flush()
	return out
}

// unitWords splits a unit setting into words the way systemd does: at blanks outside quotes, with quotes removed and a backslash
// keeping the character after it (an escaped semicolon is kept escaped, so it does not end a command).
func unitWords(value string) []string {
	var out []string
	var word strings.Builder
	open := false
	quote := byte(0)
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case quote != 0:
			switch {
			case c == quote:
				quote = 0
			case c == '\\' && i+1 < len(value):
				i++
				word.WriteByte(value[i])
			default:
				word.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote, open = c, true
		case c == ' ' || c == '\t':
			if open {
				out = append(out, word.String())
				word.Reset()
				open = false
			}
		case c == '\\' && i+1 < len(value):
			i++
			if value[i] == ';' {
				word.WriteByte('\\')
			}
			word.WriteByte(value[i])
			open = true
		default:
			word.WriteByte(c)
			open = true
		}
	}
	if open {
		out = append(out, word.String())
	}
	return out
}

// Verbs of launchctl that load a job's plist, enable a job to load, or start a loaded job by its label. launchctl submit is refused
// whatever its job (ContainsLaunchctlSubmit).
var launchctlRuns = strs.Set("load", "bootstrap", "enable", "kickstart", "start")

// Options of launchctl load that take the next word as their value.
var launchctlValues = strs.Set("-S", "-D")

// Domains a launchctl service target names before the label, as in gui/501/label.
var launchdDomains = strs.Set("system", "gui", "user", "login", "pid")

// plists returns the plists a launchctl command loads, enables or starts: those it names by path (every plist of a folder it names), and
// the plist of each label it names in the folders launchd loads jobs from.
func (b *budget) plists(args []string, cwd string, runs bool) []script {
	var words []string
	for i := 0; i < len(args); i++ {
		if arg := args[i]; strings.HasPrefix(arg, "-") && len(arg) > 1 {
			if launchctlValues[arg] {
				i++
			}
			continue
		}
		words = append(words, args[i])
	}
	if len(words) < 2 || !launchctlRuns[strings.ToLower(words[0])] {
		return nil
	}
	targets := words[1:]
	// launchctl bootstrap names the domain first, then the plists.
	if strings.EqualFold(words[0], "bootstrap") {
		targets = targets[1:]
	}
	home, _ := os.UserHomeDir()
	folders := []string{filepath.Join(home, "Library", "LaunchAgents"), "/Library/LaunchAgents", "/Library/LaunchDaemons",
		"/System/Library/LaunchAgents", "/System/Library/LaunchDaemons"}
	var out []script
	for _, target := range targets {
		domain, _, _ := strings.Cut(target, "/")
		label := strings.Contains(target, "/") && launchdDomains[strings.ToLower(domain)] ||
			!strings.ContainsAny(target, `/\`) && !strings.HasSuffix(strings.ToLower(target), ".plist")
		if label {
			name := target[strings.LastIndex(target, "/")+1:]
			for _, folder := range folders {
				if p := filepath.Join(folder, name+".plist"); b.present(p) {
					out = append(out, script{path: p, runs: runs, as: asPlist})
				}
			}
			continue
		}
		p, ok := candidate(target, cwd)
		if !ok {
			continue
		}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			for _, entry := range listed(p) {
				if strings.HasSuffix(strings.ToLower(entry), ".plist") {
					out = append(out, script{path: filepath.Join(p, entry), runs: runs, as: asPlist})
				}
			}
			continue
		}
		out = append(out, script{path: p, runs: runs, as: asPlist})
	}
	return out
}

// plistValue is a value of a property list's top dictionary the guard reads: a string, an array of strings, or a dictionary of strings.
type plistValue struct {
	text string
	list []string
	dict map[string]string
}

// plistRuns returns the command a launchd plist runs (its Program, else the first of its ProgramArguments, with the rest of its
// ProgramArguments), after the variables its EnvironmentVariables set.
func plistRuns(data []byte) string {
	read := xmlPlist
	if bytes.HasPrefix(data, []byte("bplist00")) {
		read = binaryPlist
	}
	values := read(data)
	var lines []string
	env := values["EnvironmentVariables"].dict
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if environmentName().MatchString(name) {
			lines = append(lines, "export "+name+"="+shell.Join(env[name]))
		}
	}
	argv := values["ProgramArguments"].list
	if program := values["Program"].text; program != "" {
		if len(argv) > 0 {
			argv = append([]string{program}, argv[1:]...)
		} else {
			argv = []string{program}
		}
	}
	if len(argv) > 0 {
		lines = append(lines, shell.Join(argv...))
	}
	return strings.Join(lines, "\n")
}

// xmlPlist returns the strings, arrays of strings and dictionaries of strings of the top dictionary of an XML property list, by key.
func xmlPlist(data []byte) map[string]plistValue {
	out := map[string]plistValue{}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = false
	for {
		token, err := decoder.Token()
		if err != nil {
			return out
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "dict" {
			break
		}
	}
	key := ""
	for {
		token, err := decoder.Token()
		if err != nil {
			return out
		}
		switch element := token.(type) {
		case xml.EndElement:
			if element.Name.Local == "dict" {
				return out
			}
		case xml.StartElement:
			switch element.Name.Local {
			case "key":
				key = ""
				if decoder.DecodeElement(&key, &element) != nil {
					return out
				}
				key = strings.TrimSpace(key)
				continue
			case "string":
				var value string
				if decoder.DecodeElement(&value, &element) != nil {
					return out
				}
				out[key] = plistValue{text: value}
			case "array":
				var array struct {
					Strings []string `xml:"string"`
				}
				if decoder.DecodeElement(&array, &element) != nil {
					return out
				}
				out[key] = plistValue{list: array.Strings}
			case "dict":
				var dict struct {
					Entries []struct {
						XMLName xml.Name
						Value   string `xml:",chardata"`
					} `xml:",any"`
				}
				if decoder.DecodeElement(&dict, &element) != nil {
					return out
				}
				pairs := map[string]string{}
				name := ""
				for _, entry := range dict.Entries {
					switch entry.XMLName.Local {
					case "key":
						name = strings.TrimSpace(entry.Value)
						continue
					case "string":
						if name != "" {
							pairs[name] = entry.Value
						}
					}
					name = ""
				}
				out[key] = plistValue{dict: pairs}
			default:
				if decoder.Skip() != nil {
					return out
				}
			}
			key = ""
		}
	}
}

// binaryPlist returns the strings, arrays of strings and dictionaries of strings of the top dictionary of a binary property list
// (bplist00), by key. Every offset and length is checked against the data, since the file is the agent's and untrusted.
func binaryPlist(data []byte) map[string]plistValue {
	out := map[string]plistValue{}
	size := uint64(len(data))
	if size < 8+32 {
		return out
	}
	trailer := data[size-32:]
	offsetSize, refSize := int(trailer[6]), int(trailer[7])
	count := endian.BigEndian.Uint64(trailer[8:16])
	top := endian.BigEndian.Uint64(trailer[16:24])
	table := endian.BigEndian.Uint64(trailer[24:32])
	if offsetSize < 1 || offsetSize > 8 || refSize < 1 || refSize > 8 || count == 0 || count > size || top >= count || table >= size ||
		count > (size-32-table)/uint64(offsetSize) {
		return out
	}
	number := func(at uint64, width int) (uint64, bool) {
		if at > size || uint64(width) > size-at {
			return 0, false
		}
		var n uint64
		for _, b := range data[at : at+uint64(width)] {
			n = n<<8 | uint64(b)
		}
		return n, true
	}
	offset := func(ref uint64) (uint64, bool) {
		if ref >= count {
			return 0, false
		}
		at, ok := number(table+ref*uint64(offsetSize), offsetSize)
		return at, ok && at < size-32
	}
	// length returns the count an object's marker holds, read from the integer object after it when the marker's low half is 15, and
	// where the object's content starts.
	length := func(at uint64) (uint64, uint64, bool) {
		if low := uint64(data[at] & 0x0f); low != 0x0f {
			return low, at + 1, true
		}
		if at+1 >= size || data[at+1]>>4 != 0x1 || data[at+1]&0x0f > 3 {
			return 0, 0, false
		}
		width := 1 << (data[at+1] & 0x0f)
		n, ok := number(at+2, width)
		return n, at + 2 + uint64(width), ok && n <= size
	}
	text := func(ref uint64) (string, bool) {
		at, ok := offset(ref)
		if !ok {
			return "", false
		}
		n, start, ok := length(at)
		if !ok || start > size {
			return "", false
		}
		switch data[at] >> 4 {
		case 0x5:
			if n > size-start {
				return "", false
			}
			return string(data[start : start+n]), true
		case 0x6:
			if n > (size-start)/2 {
				return "", false
			}
			units := make([]uint16, n)
			for i := range units {
				units[i] = endian.BigEndian.Uint16(data[start+2*uint64(i):])
			}
			return string(utf16.Decode(units)), true
		}
		return "", false
	}
	// refs returns the references an array (marker 0xA) or a dictionary (marker 0xD, its keys then its values) at ref holds.
	refs := func(ref uint64, marker byte) ([]uint64, bool) {
		at, ok := offset(ref)
		if !ok || data[at]>>4 != marker {
			return nil, false
		}
		n, start, ok := length(at)
		if !ok || start > size {
			return nil, false
		}
		if marker == 0xD {
			n *= 2
		}
		if n > (size-start)/uint64(refSize) {
			return nil, false
		}
		list := make([]uint64, 0, n)
		for i := range n {
			r, ok := number(start+i*uint64(refSize), refSize)
			if !ok {
				return nil, false
			}
			list = append(list, r)
		}
		return list, true
	}
	pairs, ok := refs(top, 0xD)
	if !ok {
		return out
	}
	half := len(pairs) / 2
	for i := range half {
		key, ok := text(pairs[i])
		if !ok {
			continue
		}
		value := pairs[half+i]
		if s, ok := text(value); ok {
			out[key] = plistValue{text: s}
			continue
		}
		if items, ok := refs(value, 0xA); ok {
			var list []string
			for _, item := range items {
				if s, ok := text(item); ok {
					list = append(list, s)
				}
			}
			out[key] = plistValue{list: list}
			continue
		}
		if inner, ok := refs(value, 0xD); ok {
			dict := map[string]string{}
			for j := range len(inner) / 2 {
				name, ok1 := text(inner[j])
				entry, ok2 := text(inner[len(inner)/2+j])
				if ok1 && ok2 {
					dict[name] = entry
				}
			}
			out[key] = plistValue{dict: dict}
		}
	}
	return out
}

// crontabTable returns the table a crontab command installs: the file it names, "-" when it reads the table on standard input (named
// "-" or not named), or "" when it lists, removes, edits or checks a table instead.
func crontabTable(args []string) string {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-u" || arg == "-x":
			i++
		case arg == "-":
			return "-"
		case arg == "-l" || arg == "-r" || arg == "-e" || arg == "-T" || arg == "-V" || arg == "-c" || arg == "-n" || arg == "--help" ||
			arg == "--version":
			return ""
		case strings.HasPrefix(arg, "-") && len(arg) > 1:
			// A combined or attached option (-ir, -ualice) installs nothing when it asks for a listing, a removal or an edit.
			if strings.HasPrefix(arg, "-u") || strings.HasPrefix(arg, "-x") {
				continue
			}
			if strings.ContainsAny(arg[1:], "lreTVcn") {
				return ""
			}
		default:
			return arg
		}
	}
	return "-"
}

// Schedule of a crontab line (one of the @ names, or the five time fields) and a line that sets a variable.
var (
	cronSchedule = native(`^(?:@(?:reboot|yearly|annually|monthly|weekly|daily|midnight|hourly)|(?:[\w*/,-]+[ \t]+){4}[\w*/,-]+)[ \t]+`)
	cronVariable = native(`^[A-Za-z_][A-Za-z0-9_]*[ \t]*=`)
)

// cronRuns returns the commands a crontab runs, one to a line, after the variables it sets. The text after a command's first unescaped
// percent sign is fed to the command on standard input, a line for each further percent sign, as cron feeds it.
func cronRuns(table string) string {
	var env, commands []string
	for _, line := range strings.Split(strings.ReplaceAll(table, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case cronVariable().MatchString(line):
			name, value, _ := strings.Cut(line, "=")
			env = append(env, "export "+strings.TrimSpace(name)+"="+shell.Join(unquoted(strings.TrimSpace(value))))
		default:
			if loc := cronSchedule().FindStringIndex(line); loc != nil {
				commands = append(commands, cronCommand(line[loc[1]:]))
			}
		}
	}
	return strings.Join(append(env, commands...), "\n")
}

// cronCommand returns the shell text one crontab command runs: the command, with the text after its first unescaped percent sign as a
// here-document on its standard input.
func cronCommand(command string) string {
	var head, fed strings.Builder
	target, split := &head, false
	for i := 0; i < len(command); i++ {
		switch c := command[i]; {
		case c == '\\' && i+1 < len(command) && command[i+1] == '%':
			target.WriteByte('%')
			i++
		case c == '%' && !split:
			target, split = &fed, true
		case c == '%':
			target.WriteByte('\n')
		default:
			target.WriteByte(c)
		}
	}
	if !split {
		return head.String()
	}
	const end = "ICEBATH_CRON_INPUT"
	return strings.TrimRight(head.String(), " \t") + " <<'" + end + "'\n" + fed.String() + "\n" + end
}

// atInput returns the file at or batch reads the job's commands from (-f), and whether it reads them on standard input instead; neither
// when it lists, removes or shows jobs.
func atInput(args []string) (file string, stdin bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || len(arg) < 2 {
			continue
		}
	options:
		for j := 1; j < len(arg); j++ {
			switch arg[j] {
			case 'l', 'r', 'd', 'c':
				return "", false
			case 'f':
				if j+1 < len(arg) {
					file = arg[j+1:]
				} else if i+1 < len(args) {
					i++
					file = args[i]
				}
				break options
			case 'q', 't':
				if j+1 == len(arg) {
					i++
				}
				break options
			}
		}
	}
	return file, file == ""
}

// hostScript returns the script a Windows script host (wscript, cscript) runs: its first word that is not a host option (//B, //E:...).
func hostScript(args []string) string {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "//") {
			return arg
		}
	}
	return ""
}

// The command line a Windows Script Host file runs through WScript.Shell Run or Exec, or the program and arguments it runs through
// Shell.Application ShellExecute.
var hostCall = native(`(?i)\.(Run|Exec|ShellExecute)\b[ \t]*\(?[ \t]*("(?:[^"\r\n]|"")*")(?:[ \t]*,[ \t]*("(?:[^"\r\n]|"")*"))?`)

// hostRuns returns the commands a Windows Script Host file runs, one to a line, its Windows paths written with forward slashes.
func hostRuns(text string) string {
	var out []string
	for _, m := range hostCall().FindAllStringSubmatch(text, -1) {
		line := windowsCommand(scriptString(m[2]))
		if strings.EqualFold(m[1], "ShellExecute") {
			line = shell.Join(windowsCommand(scriptString(m[2])))
			if m[3] != "" {
				line += " " + windowsCommand(scriptString(m[3]))
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// scriptString returns the text of a VBScript string literal: its quotes removed and each doubled quote made one.
func scriptString(literal string) string {
	return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(literal, `"`), `"`), `""`, `"`)
}

// windowsCommand returns a Windows command line with its backslashes written as forward slashes, so the walk, which reads every command
// the POSIX way, reads C:\Tools\icebath.exe as a path ending in icebath.exe rather than as escapes.
func windowsCommand(line string) string {
	return strings.ReplaceAll(line, `\`, "/")
}

// taskXML returns the XML file a schtasks command creates a task from (/XML), or "".
func taskXML(args []string) string {
	for i, arg := range args {
		if (strings.EqualFold(arg, "/xml") || strings.EqualFold(arg, "-xml")) && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// The actions of a scheduled task in XML, and the program and the arguments of one.
var (
	taskExec      = native(`(?is)<Exec\b[^>]*>(.*?)</Exec>`)
	taskProgram   = native(`(?is)<Command\b[^>]*>(.*?)</Command>`)
	taskArguments = native(`(?is)<Arguments\b[^>]*>(.*?)</Arguments>`)
)

// taskRuns returns the commands the actions of a scheduled task in XML run, one to a line.
func taskRuns(text string) string {
	var out []string
	for _, action := range taskExec().FindAllStringSubmatch(text, -1) {
		program := taskProgram().FindStringSubmatch(action[1])
		if program == nil || strings.TrimSpace(program[1]) == "" {
			continue
		}
		line := shell.Join(windowsCommand(html.UnescapeString(strings.TrimSpace(program[1]))))
		if arguments := taskArguments().FindStringSubmatch(action[1]); arguments != nil {
			line += " " + windowsCommand(html.UnescapeString(strings.TrimSpace(arguments[1])))
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}
