package approvals

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Code a command runs that the shell never sees as a command line: what an interpreter is handed, what git, tar, rsync, ssh, a container,
// make, a package manager's scripts, cron, at, a trap, a completion or a key binding runs, and what a file of the line written before holds.
// Shell code among it is read as a command line; code in another language is read for the names of the program and for the shell commands
// its strings hold

// A language the floor can't read, as a program of it takes its code: options whose value is code, options whose value is a file of code,
// and the operand that is code or a file of it when no option gave any, its place counted from 1, 0 for none
type language struct {
	code, files []string
	operand     int
	file        bool
}

// Interpreters of another language than the shell's
var interpreters = map[string]language{
	"perl":   {code: []string{"-e", "-E"}, operand: 1, file: true},
	"ruby":   {code: []string{"-e"}, operand: 1, file: true},
	"node":   {code: []string{"-e", "--eval", "-p", "--print"}, operand: 1, file: true},
	"nodejs": {code: []string{"-e", "--eval", "-p", "--print"}, operand: 1, file: true},
	"bun":    {code: []string{"-e", "--eval", "-p", "--print"}, operand: 1, file: true},
	"deno":   {operand: 2}, "php": {code: []string{"-r"}, operand: 1, file: true},
	"lua": {code: []string{"-e"}, operand: 1, file: true}, "luajit": {code: []string{"-e"}, operand: 1, file: true},
	"rscript": {code: []string{"-e"}, operand: 1, file: true}, "r": {code: []string{"-e"}, files: []string{"-f", "--file"}},
	"julia": {code: []string{"-e", "-E"}, operand: 1, file: true}, "osascript": {code: []string{"-e"}, operand: 1, file: true},
	"tclsh": {operand: 1, file: true}, "wish": {operand: 1, file: true}, "expect": {code: []string{"-c"}, files: []string{"-f"}, operand: 1, file: true},
	"groovy": {code: []string{"-e"}, operand: 1, file: true}, "scala": {code: []string{"-e"}, operand: 1, file: true},
	"elixir": {code: []string{"-e"}, operand: 1, file: true}, "erl": {code: []string{"-eval"}}, "racket": {code: []string{"-e"}, operand: 1, file: true},
	"guile": {code: []string{"-c"}, operand: 1, file: true}, "sbcl": {code: []string{"--eval"}, files: []string{"--script", "--load"}},
	"clisp": {code: []string{"-x"}, operand: 1, file: true}, "ocaml": {operand: 1, file: true}, "swift": {operand: 1, file: true},
	"awk": {files: []string{"-f"}, operand: 1}, "gawk": {code: []string{"-e", "--source"}, files: []string{"-f", "--file"}, operand: 1},
	"mawk": {files: []string{"-f"}, operand: 1}, "nawk": {files: []string{"-f"}, operand: 1},
	"sed": {code: []string{"-e", "--expression"}, files: []string{"-f", "--file"}, operand: 1},
	"vim": {code: []string{"-c", "--cmd"}, files: []string{"-S"}}, "vi": {code: []string{"-c", "--cmd"}, files: []string{"-S"}},
	"nvim": {code: []string{"-c", "--cmd"}, files: []string{"-S"}}, "ex": {code: []string{"-c"}, files: []string{"-S"}},
	"emacs": {code: []string{"--eval"}, files: []string{"-l", "--load"}},
	"gdb":   {code: []string{"-ex", "--eval-command"}, files: []string{"-x", "--command"}},
	"lldb":  {code: []string{"-o", "--one-line"}, files: []string{"-s", "--source"}}, "sqlite3": {code: []string{"-cmd"}, operand: 2},
	"psql": {code: []string{"-c", "--command"}, files: []string{"-f", "--file"}}, "mysql": {code: []string{"-e", "--execute"}},
	"cscript": {operand: 1, file: true}, "wscript": {operand: 1, file: true}, "mshta": {operand: 1}, "jshell": {operand: 1, file: true},
	"kotlinc": {code: []string{"-e"}}, "python": {code: []string{"-c"}, operand: 1, file: true},
}

// The act of a command that runs code it is handed some other way than as a command line of a shell
func (rd *reading) interpreted(w *walk, name string, args []string, here string, piped *printed, depth int) (string, []string, *printed) {
	spelled := make([]string, len(args))
	for i, arg := range args {
		spelled[i] = rd.first(arg, depth)
	}
	found := ""
	switch name {
	case "git":
		found = rd.git(w, spelled, depth)
	case "tar", "bsdtar", "gtar":
		found = rd.tar(w, spelled, depth)
	case "unzip", "cpio", "7z", "7za", "7zz", "ar", "unrar", "jar", "bsdcpio":
		found = rd.extracted(w, name, spelled)
	case "rsync":
		found = rd.optionCode(w, spelled, depth, "-e", "--rsh", "--rsync-path")
	case "ssh", "scp", "sftp", "autossh", "slogin":
		found = rd.ssh(w, name, spelled, depth)
	case "docker", "podman", "nerdctl":
		found = rd.container(w, spelled, depth)
	case "make", "gmake", "bmake":
		found = rd.makefile(w, spelled, here, piped, depth)
	case "npm", "pnpm", "yarn", "bun":
		found = rd.scripts(w, name, spelled, depth)
	case "go":
		found = rd.generate(w, spelled, depth)
	case "just":
		found = rd.justfile(w, spelled, depth)
	case "crontab":
		found = rd.crontab(w, spelled, here, piped, depth)
	case "at", "batch":
		found = rd.at(w, spelled, here, piped, depth)
	case "trap":
		for _, arg := range spelled {
			if !strings.HasPrefix(arg, "-") {
				found = rd.code(w, arg, depth)
				break
			}
		}
	case "complete", "compgen":
		found = rd.optionCode(w, spelled, depth, "-C")
	case "bind":
		found = rd.bindings(w, spelled, depth)
	case "bindkey":
		if slices.Contains(spelled, "-s") && len(spelled) > 0 {
			found = rd.code(w, readlineText(spelled[len(spelled)-1]), depth)
		}
	}
	if found != "" {
		return found, nil, nil
	}
	if lang, ok := interpreters[name]; ok || pythons.MatchString(name) {
		if !ok {
			lang = interpreters["python"]
		}
		rd.foreign(w, spelled, lang, here, piped, depth)
	}
	return "", nil, nil
}

// Reads code in another language the floor can't run: one that names the program leaves the reading unread as naming it, and each string
// it holds is read as a shell command line, as system, popen, a backquote or an exec of a shell runs it
func (rd *reading) foreign(w *walk, args []string, lang language, here string, piped *printed, depth int) {
	var codes []string
	given := false
	var operands []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		option, value, inline := strings.Cut(arg, "=")
		short := func(options []string) bool {
			return slices.ContainsFunc(options, func(o string) bool { return len(o) == 2 && strings.HasPrefix(arg, o) && len(arg) > 2 })
		}
		switch {
		case slices.Contains(lang.code, option) && (inline || i+1 < len(args)):
			if !inline {
				value, i = args[i+1], i+1
			}
			codes, given = append(codes, value), true
		case slices.Contains(lang.files, option) && (inline || i+1 < len(args)):
			if !inline {
				value, i = args[i+1], i+1
			}
			codes, given = append(codes, rd.files(w, value)...), true
		case short(lang.code):
			codes, given = append(codes, arg[2:]), true
		case short(lang.files):
			codes, given = append(codes, rd.files(w, arg[2:])...), true
		case strings.HasPrefix(arg, "+") && len(arg) > 1 && len(lang.files) > 0:
			// vim's +command
			codes = append(codes, arg[1:])
		case strings.HasPrefix(arg, "-"):
		default:
			operands = append(operands, arg)
		}
	}
	if !given && lang.operand > 0 && lang.operand <= len(operands) {
		operand := operands[lang.operand-1]
		if lang.file {
			codes = append(codes, rd.files(w, operand)...)
		} else {
			codes = append(codes, operand)
		}
		if lang.operand == 2 && operands[0] == "run" {
			// deno run names a file of code after its subcommand
			codes = append(codes, rd.files(w, operand)...)
		}
	}
	if len(codes) == 0 {
		switch {
		case here != "":
			codes = append(codes, rd.first(here, depth))
		case piped != nil:
			_, text := piped.read(rd)
			codes = append(codes, text)
		}
	}
	for _, code := range codes {
		if holdsName(code) || holdsName(unquoted(code)) {
			rd.unread, rd.naming = true, true
			return
		}
		for _, literal := range literals(code) {
			if found := rd.code(w, strings.TrimPrefix(strings.TrimSpace(literal), "!"), depth); found != "" {
				rd.unread, rd.naming = true, true
				return
			}
		}
	}
}

// The string literals of code in another language: what single, double or back quotes hold
var literal = regexp.MustCompile("'((?:[^'\\\\\\n]|\\\\.)*)'|\"((?:[^\"\\\\\\n]|\\\\.)*)\"|`([^`]*)`")

// The texts the string literals of the code hold, a backslash escape taken as the character after it
func literals(code string) []string {
	var out []string
	for _, m := range literal.FindAllStringSubmatch(code, -1) {
		text := m[1] + m[2] + m[3]
		text = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`, `\'`, "'", `\\`, `\`).Replace(text)
		if strings.TrimSpace(text) != "" {
			out = append(out, text)
		}
	}
	return out
}

// The act of the code the values of the options hold, an option written --name=value or -Xvalue too
func (rd *reading) optionCode(w *walk, args []string, depth int, options ...string) string {
	for i := 0; i < len(args); i++ {
		option, value, inline := strings.Cut(args[i], "=")
		switch {
		case slices.Contains(options, option) && !inline && i+1 < len(args):
			value = args[i+1]
			i++
		case slices.Contains(options, option) && inline:
		case slices.ContainsFunc(options, func(o string) bool { return len(o) == 2 && strings.HasPrefix(args[i], o) && len(args[i]) > 2 }):
			value = args[i][2:]
		default:
			continue
		}
		if found := rd.code(w, value, depth); found != "" {
			return found
		}
	}
	return ""
}

// git settings whose value is a command git runs, a value starting with ! for an alias or a credential helper
var gitCommands = regexp.MustCompile(`^(core\.(sshcommand|editor|pager|fsmonitor|askpass|gitproxy|hookspath)|sequence\.editor|diff\.external|` +
	`diff\..+\.(command|textconv)|difftool\..+\.cmd|mergetool\..+\.cmd|merge\..+\.driver|filter\..+\.(clean|smudge|process)|` +
	`credential(\..+)?\.helper|alias\..+|gpg(\..+)?\.program|pager\..+|uploadpack\.packobjectshook|remote\..+\.(uploadpack|receivepack|vcs)|` +
	`interactive\.difffilter|sendemail\.(smtpserver|tocmd|cccmd)|web\.browser|browser\..+\.(cmd|path)|man\..+\.(cmd|path)|` +
	`gc\.(auto|)?detach|ssh\.variant)$`)

// The act of git: the commands its -c settings and git config set run, and git clean -f deleting the untracked files of folders holding the
// program
func (rd *reading) git(w *walk, args []string, depth int) string {
	var dirs []string
	sub, rest := "", []string(nil)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-C" && i+1 < len(args):
			dirs = append(dirs, args[i+1])
			i++
		case arg == "-c" && i+1 < len(args):
			if found := rd.gitSetting(w, args[i+1], depth); found != "" {
				return found
			}
			i++
		case (arg == "--git-dir" || arg == "--work-tree" || arg == "--namespace" || arg == "--exec-path" || arg == "--config-env") && i+1 < len(args):
			i++
		case strings.HasPrefix(arg, "-"):
		default:
			sub, rest = arg, args[i+1:]
			i = len(args)
		}
	}
	switch sub {
	case "config":
		var operands []string
		for i := 0; i < len(rest); i++ {
			switch arg := rest[i]; {
			case arg == "-f" || arg == "--file" || arg == "--blob" || arg == "--type" || arg == "--default" || arg == "--comment":
				i++
			case strings.HasPrefix(arg, "-"):
			default:
				operands = append(operands, arg)
			}
		}
		if len(operands) >= 2 {
			return rd.gitSetting(w, operands[0]+"="+operands[1], depth)
		}
	case "clean":
		force, dry := false, false
		var specs []string
		for _, arg := range rest {
			switch {
			case arg == "--force" || len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.ContainsRune(arg, 'f'):
				force = true
				dry = dry || strings.ContainsRune(arg[1:], 'n')
			case arg == "--dry-run" || len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.ContainsRune(arg, 'n'):
				dry = true
			case strings.HasPrefix(arg, "-"):
			default:
				specs = append(specs, arg)
			}
		}
		if !force || dry {
			return ""
		}
		if len(specs) == 0 {
			specs = []string{"."}
		}
		bases := w.bases()
		if len(dirs) > 0 {
			bases = nil
			for _, dir := range dirs {
				for _, base := range w.bases() {
					bases = append(bases, under(base, native(dir)))
				}
			}
		}
		for _, base := range bases {
			for _, spec := range specs {
				if root := canonical(under(base, native(spec))); root != "" && fsx.Within(program, root) {
					return runtimeTarget
				}
			}
		}
	}
	return ""
}

// The act of a git setting given as key=value whose value is a command git runs
func (rd *reading) gitSetting(w *walk, setting string, depth int) string {
	key, value, ok := strings.Cut(setting, "=")
	if !ok || !gitCommands.MatchString(strings.ToLower(key)) {
		return ""
	}
	return rd.code(w, strings.TrimPrefix(value, "!"), depth)
}

// Most members of an archive the floor reads the names of, and most bytes it reads through to reach them
const (
	maxMembers      = 1 << 16
	maxArchiveBytes = 256 << 20
)

// The act of tar: the commands its options run, and an extraction that writes a member onto the program or into a folder holding it from
// an archive it can't read whole
func (rd *reading) tar(w *walk, args []string, depth int) string {
	if found := rd.optionCode(w, args, depth, "--to-command", "-I", "--use-compress-program", "-F", "--info-script", "--new-volume-script",
		"--rsh-command"); found != "" {
		return found
	}
	for _, arg := range args {
		if action, ok := strings.CutPrefix(arg, "--checkpoint-action=exec="); ok {
			if found := rd.code(w, action, depth); found != "" {
				return found
			}
		}
	}
	extract, archive, dir := false, "", ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-x" || arg == "--extract" || arg == "--get":
			extract = true
		case (arg == "-f" || arg == "--file") && i+1 < len(args):
			archive = args[i+1]
			i++
		case strings.HasPrefix(arg, "--file="):
			archive = strings.TrimPrefix(arg, "--file=")
		case (arg == "-C" || arg == "--directory") && i+1 < len(args):
			dir = args[i+1]
			i++
		case strings.HasPrefix(arg, "--directory="):
			dir = strings.TrimPrefix(arg, "--directory=")
		case i == 0 && !strings.HasPrefix(arg, "-") || len(arg) > 1 && arg[0] == '-' && arg[1] != '-':
			// A bundle such as xzf or -xzf, whose f takes the next word
			bundle := strings.TrimPrefix(arg, "-")
			extract = extract || strings.ContainsRune(bundle, 'x')
			if at := strings.IndexByte(bundle, 'f'); at >= 0 {
				if at+1 < len(bundle) {
					archive = bundle[at+1:]
				} else if i+1 < len(args) {
					archive = args[i+1]
					i++
				}
			}
		}
	}
	if !extract {
		return ""
	}
	return rd.unpacked(w, archive, dir, tarMembers)
}

// The act of an extraction of an archive into a folder, the folder the shell is in when none is named: a member that lands on the program,
// and an archive the floor can't read whole extracted into a folder holding it
func (rd *reading) unpacked(w *walk, archive, dir string, members func(path string) ([]string, bool)) string {
	for _, base := range w.bases() {
		into := base
		if dir != "" {
			into = under(base, native(dir))
		}
		names, whole := []string(nil), false
		if archive != "" && archive != "-" {
			names, whole = members(under(base, native(archive)))
		}
		for _, name := range names {
			if protects(filepath.Join(into, native(name))) {
				return runtimeReplaced
			}
		}
		if !whole && fsx.Within(program, canonical(into)) {
			// An archive the floor can't read whole may hold a member that lands on the program
			rd.unread, rd.naming = true, true
		}
	}
	return ""
}

// Names of the members of a tar archive, compressed or not, at most maxMembers of them through at most maxArchiveBytes, and whether that is
// all of them
func tarMembers(path string) ([]string, bool) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	stream, done, err := decompress(f, info.Size())
	if err != nil {
		return nil, false
	}
	defer done()
	t := tar.NewReader(io.LimitReader(stream, maxArchiveBytes))
	var names []string
	for len(names) <= maxMembers {
		h, err := t.Next()
		if err != nil {
			return names, err == io.EOF
		}
		names = append(names, h.Name)
	}
	return names, false
}

// Names of the members of a zip archive, at most maxMembers of them, and whether that is all of them
func zipMembers(path string) ([]string, bool) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if !zipBounded(f, info.Size()) {
		return nil, false
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return nil, false
	}
	names := make([]string, len(z.File))
	for i, member := range z.File {
		names[i] = member.Name
	}
	return names, true
}

// The act of an extraction by unzip, which the floor reads the members of, or by an archiver whose format it doesn't read, into a folder
func (rd *reading) extracted(w *walk, name string, args []string) string {
	archive, dir := "", ""
	extract := name == "unzip" || name == "unrar"
	var operands []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case (arg == "-d" || arg == "-o" || arg == "-C" || arg == "--directory") && i+1 < len(args) && name != "cpio" && name != "bsdcpio":
			dir = args[i+1]
			i++
		case strings.HasPrefix(arg, "-o") && len(arg) > 2 && strings.HasPrefix(name, "7z"):
			dir = arg[2:]
		case (arg == "-D" || arg == "--directory") && i+1 < len(args):
			dir = args[i+1]
			i++
		case arg == "-i" || arg == "--extract" || strings.HasPrefix(arg, "-") && strings.ContainsRune(arg, 'i') && strings.Contains(name, "cpio"):
			extract = true
		case strings.HasPrefix(arg, "-"):
		default:
			operands = append(operands, arg)
		}
	}
	switch name {
	case "7z", "7za", "7zz", "ar", "jar":
		extract = len(operands) > 0 && (operands[0] == "x" || operands[0] == "e" || strings.Contains(operands[0], "x"))
		if extract && len(operands) > 1 {
			archive = operands[1]
		}
	case "unrar":
		extract = len(operands) > 0 && (operands[0] == "x" || operands[0] == "e")
		if len(operands) > 1 {
			archive = operands[1]
		}
		if len(operands) > 2 {
			dir = operands[2]
		}
	case "unzip":
		if len(operands) > 0 {
			archive = operands[0]
		}
	}
	if !extract {
		return ""
	}
	members := func(string) ([]string, bool) { return nil, false }
	if name == "unzip" {
		members = zipMembers
	}
	return rd.unpacked(w, archive, dir, members)
}

// Names of this machine a host may go by
func local(host string) bool {
	host = strings.Trim(host[strings.LastIndexByte(host, '@')+1:], "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "0.0.0.0" || host == "::" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	name, err := os.Hostname()
	return err == nil && strings.EqualFold(host, name)
}

// ssh options that take the next word as their value
var sshValues = strs.Set("-b", "-c", "-D", "-E", "-e", "-F", "-I", "-i", "-J", "-L", "-l", "-m", "-O", "-o", "-p", "-Q", "-R", "-S", "-W", "-w",
	"-B", "-P")

// The act of ssh, scp and sftp: the commands -o ProxyCommand, LocalCommand, KnownHostsCommand and Match exec run on this machine, the
// program scp and sftp's -S runs, the same in a config -F names, and the command ssh runs on a host that is this machine
func (rd *reading) ssh(w *walk, name string, args []string, depth int) string {
	setting := func(text string) string {
		key, value, ok := strings.Cut(text, "=")
		if !ok {
			key, value, _ = strings.Cut(strings.TrimSpace(text), " ")
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "proxycommand", "localcommand", "knownhostscommand", "remotecommand":
			return rd.code(w, strings.TrimSpace(value), depth)
		}
		return ""
	}
	host := -1
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-o" && i+1 < len(args):
			if found := setting(args[i+1]); found != "" {
				return found
			}
			i++
		case strings.HasPrefix(arg, "-o") && len(arg) > 2:
			if found := setting(arg[2:]); found != "" {
				return found
			}
		case arg == "-S" && name != "ssh" && i+1 < len(args):
			if found := rd.code(w, args[i+1], depth); found != "" {
				return found
			}
			i++
		case arg == "-F" && i+1 < len(args):
			for _, text := range rd.files(w, args[i+1]) {
				for _, line := range strings.Split(text, "\n") {
					line = strings.TrimSpace(line)
					if rest, ok := strings.CutPrefix(strings.ToLower(line), "match exec "); ok {
						if found := rd.code(w, strings.Trim(line[len(line)-len(rest):], `"`), depth); found != "" {
							return found
						}
					}
					if found := setting(line); found != "" {
						return found
					}
				}
			}
			i++
		case sshValues[arg] && i+1 < len(args):
			i++
		case strings.HasPrefix(arg, "-"):
		default:
			if host < 0 {
				host = i
			}
		}
		if host >= 0 {
			break
		}
	}
	if name == "ssh" && host >= 0 && local(args[host]) && host+1 < len(args) {
		return rd.code(w, strings.Join(args[host+1:], " "), depth)
	}
	return ""
}

// docker run options that take the next word as their value
var containerValues = strs.Set("-a", "--attach", "--add-host", "--blkio-weight", "--cap-add", "--cap-drop", "--cgroup-parent", "--cidfile",
	"--cpu-shares", "-c", "--cpus", "--cpuset-cpus", "--device", "--dns", "-e", "--env", "--env-file", "--entrypoint", "--expose", "--gpus",
	"--group-add", "-h", "--hostname", "--health-cmd", "--ip", "--ipc", "-l", "--label", "--label-file", "--log-driver", "--log-opt", "-m",
	"--memory", "--mount", "--name", "--network", "--net", "--pid", "--platform", "-p", "--publish", "--pull", "--restart", "--runtime",
	"--security-opt", "--shm-size", "--stop-signal", "--tmpfs", "-u", "--user", "--userns", "--uts", "-v", "--volume", "--volumes-from",
	"-w", "--workdir", "--ulimit", "--init-path", "--cgroupns", "--annotation", "--secret", "--arch", "--os")

// The act of a container started with folders of this machine mounted into it: its command, and its entrypoint, read with each path
// inside a mount standing for the folder of this machine it is
func (rd *reading) container(w *walk, args []string, depth int) string {
	sub := 0
	for sub < len(args) && strings.HasPrefix(args[sub], "-") {
		sub++
	}
	if sub >= len(args) || args[sub] != "run" && args[sub] != "create" && args[sub] != "container" {
		return ""
	}
	if args[sub] == "container" {
		sub++
		if sub >= len(args) || args[sub] != "run" && args[sub] != "create" {
			return ""
		}
	}
	type mount struct{ from, to string }
	var mounts []mount
	entrypoint := ""
	image := -1
	for i := sub + 1; i < len(args); i++ {
		arg := args[i]
		option, value, inline := strings.Cut(arg, "=")
		if containerValues[option] && !inline && i+1 < len(args) {
			value, inline = args[i+1], true
			i++
		}
		switch {
		case option == "-v" || option == "--volume":
			if from, to, ok := strings.Cut(value, ":"); ok && filepath.IsAbs(from) {
				to, _, _ = strings.Cut(to, ":")
				mounts = append(mounts, mount{from, to})
			}
		case option == "--mount":
			var from, to string
			for _, field := range strings.Split(value, ",") {
				key, v, _ := strings.Cut(field, "=")
				switch key {
				case "source", "src":
					from = v
				case "target", "dst", "destination":
					to = v
				}
			}
			if filepath.IsAbs(from) && to != "" {
				mounts = append(mounts, mount{from, to})
			}
		case option == "--entrypoint":
			entrypoint = value
		case strings.HasPrefix(arg, "-") || inline:
		default:
			image = i
		}
		if image >= 0 {
			break
		}
	}
	if image < 0 || len(mounts) == 0 {
		return ""
	}
	slices.SortFunc(mounts, func(a, b mount) int { return len(b.to) - len(a.to) })
	command := strings.Join(slices.Concat([]string{entrypoint}, args[image+1:]), " ")
	for _, m := range mounts {
		to := strings.TrimRight(m.to, "/")
		if to == "" {
			command = regexp.MustCompile(`(^|[\s'"=])/`).ReplaceAllString(command, "${1}"+strings.TrimRight(m.from, "/")+"/")
			continue
		}
		command = regexp.MustCompile(`(^|[\s'"=])`+regexp.QuoteMeta(to)+`(/|$|[\s'"])`).ReplaceAllString(command, "${1}"+m.from+"${2}")
	}
	return rd.code(w, command, depth)
}

// A rule of a makefile: the targets it makes, what they need first, and its recipe
type makeRule struct {
	targets, needs []string
	recipe         []string
}

// A rule line of a makefile, targets: prerequisites, not an assignment
var ruleLine = regexp.MustCompile(`^([^\t#=:][^=:]*?)\s*::?\s*([^=].*)?$`)

// The act of make: the recipes of the targets it makes and of every target they need, from the makefile it reads, -f's, the one in -C's
// folder, or GNUmakefile, makefile or Makefile where it runs, stdin's for -f -. With no target named, the first rule's. A target no rule
// names explicitly reads the recipes of the pattern rules, any of which may make it
func (rd *reading) makefile(w *walk, args []string, here string, piped *printed, depth int) string {
	var files, goals []string
	dir := ""
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case (arg == "-f" || arg == "--file" || arg == "--makefile") && i+1 < len(args):
			files = append(files, args[i+1])
			i++
		case strings.HasPrefix(arg, "--file=") || strings.HasPrefix(arg, "--makefile="):
			_, file, _ := strings.Cut(arg, "=")
			files = append(files, file)
		case strings.HasPrefix(arg, "-f") && len(arg) > 2:
			files = append(files, arg[2:])
		case (arg == "-C" || arg == "--directory") && i+1 < len(args):
			dir = args[i+1]
			i++
		case (arg == "-I" || arg == "-o" || arg == "-W" || arg == "-j" || arg == "-l") && i+1 < len(args):
			i++
		case strings.HasPrefix(arg, "-") || strings.Contains(arg, "="):
		default:
			goals = append(goals, arg)
		}
	}
	var texts []string
	if len(files) == 0 {
		files = []string{"GNUmakefile", "makefile", "Makefile"}
	}
	for _, file := range files {
		switch {
		case file == "-" && here != "":
			texts = append(texts, rd.first(here, depth))
		case file == "-" && piped != nil:
			_, text := piped.read(rd)
			texts = append(texts, text)
		default:
			texts = append(texts, rd.files(w, filepath.Join(dir, file))...)
		}
	}
	for _, text := range texts {
		var rules []*makeRule
		var rule *makeRule
		for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", " "), "\n") {
			if strings.HasPrefix(line, "\t") {
				if rule != nil {
					rule.recipe = append(rule.recipe, strings.TrimLeft(strings.TrimSpace(line), "@-+"))
				}
				continue
			}
			m := ruleLine.FindStringSubmatch(line)
			if m == nil || strings.HasPrefix(strings.TrimSpace(line), "#") {
				if strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "#") {
					rule = nil
				}
				continue
			}
			needs, recipe, _ := strings.Cut(m[2], ";")
			rule = &makeRule{targets: strings.Fields(m[1]), needs: strings.Fields(needs)}
			if strings.TrimSpace(recipe) != "" {
				rule.recipe = append(rule.recipe, recipe)
			}
			rules = append(rules, rule)
		}
		wanted := slices.Clone(goals)
		if len(wanted) == 0 {
			for _, r := range rules {
				if len(r.targets) > 0 && !strings.HasPrefix(r.targets[0], ".") {
					wanted = r.targets[:1]
					break
				}
			}
		}
		done := map[string]bool{}
		var recipes []string
		patterns := false
		for len(wanted) > 0 && len(done) <= maxMembers {
			target := wanted[0]
			wanted = wanted[1:]
			if done[target] {
				continue
			}
			done[target] = true
			explicit := false
			for _, r := range rules {
				if slices.Contains(r.targets, target) {
					explicit = true
					recipes = append(recipes, r.recipe...)
					wanted = append(wanted, r.needs...)
				}
			}
			patterns = patterns || !explicit
		}
		if patterns {
			// A target no rule names as it is may be made by a pattern rule or a rule whose targets a variable names
			for _, r := range rules {
				if slices.ContainsFunc(r.targets, func(t string) bool { return strings.ContainsAny(t, "%$") }) {
					recipes = append(recipes, r.recipe...)
				}
			}
		}
		if found := rd.code(w, strings.Join(recipes, "\n"), depth); found != "" {
			return found
		}
	}
	return ""
}

// npm and its kin's subcommands that run the project's own scripts, and the scripts they run
var scriptRuns = map[string][]string{
	"install": {"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"},
	"i":       {"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"},
	"ci":      {"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"},
	"add":     {"preinstall", "install", "postinstall", "prepare"},
	"test":    {"pretest", "test", "posttest"}, "t": {"pretest", "test", "posttest"},
	"start": {"prestart", "start", "poststart"}, "stop": {"prestop", "stop", "poststop"},
	"restart": {"prerestart", "restart", "postrestart", "prestop", "stop", "poststop", "prestart", "start", "poststart"},
	"pack":    {"prepack", "prepare", "postpack"}, "publish": {"prepublishOnly", "prepack", "prepare", "postpack", "publish", "postpublish"},
	"rebuild": {"preinstall", "install", "postinstall", "prepare"},
}

// The act of npm, pnpm, yarn and bun running the scripts of package.json where they run: run, run-script and the name of a script, and the
// lifecycle scripts of install, test, start and their kin
func (rd *reading) scripts(w *walk, name string, args []string, depth int) string {
	var operands []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			operands = append(operands, arg)
		}
	}
	var wanted []string
	switch {
	case len(operands) == 0 && (name == "yarn" || name == "bun"):
		wanted = scriptRuns["install"]
	case len(operands) == 0:
	case operands[0] == "run" || operands[0] == "run-script" || operands[0] == "rum" || operands[0] == "urn":
		if len(operands) > 1 {
			wanted = []string{"pre" + operands[1], operands[1], "post" + operands[1]}
		}
	case scriptRuns[operands[0]] != nil:
		wanted = scriptRuns[operands[0]]
	case name == "yarn" || name == "pnpm" || name == "bun":
		// yarn, pnpm and bun run a script named as their first word
		wanted = []string{"pre" + operands[0], operands[0], "post" + operands[0]}
	}
	if len(wanted) == 0 {
		return ""
	}
	for _, text := range rd.files(w, "package.json") {
		var manifest struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal([]byte(text), &manifest) != nil {
			continue
		}
		for _, script := range wanted {
			if found := rd.code(w, manifest.Scripts[script], depth); found != "" {
				return found
			}
		}
	}
	return ""
}

// The act of go generate: the //go:generate lines of the Go files of the package folders it is given, or of the folder it runs in
func (rd *reading) generate(w *walk, args []string, depth int) string {
	if len(args) == 0 || args[0] != "generate" {
		return ""
	}
	dirs := []string{"."}
	if operands := slices.DeleteFunc(slices.Clone(args[1:]), func(arg string) bool { return strings.HasPrefix(arg, "-") }); len(operands) > 0 {
		dirs = operands
	}
	for _, dir := range dirs {
		dir = strings.TrimSuffix(strings.TrimSuffix(dir, "..."), "/")
		for _, base := range w.bases() {
			folder := under(base, native(cmp.Or(dir, ".")))
			names, whole := listing(folder)
			if !whole {
				rd.unread = true
			}
			for _, entry := range names {
				if !strings.HasSuffix(entry, ".go") {
					continue
				}
				for _, command := range directives(filepath.Join(folder, entry)) {
					if found := rd.code(w, command, depth); found != "" {
						return found
					}
				}
			}
		}
	}
	return ""
}

// The commands of the //go:generate lines of a Go file, read a line at a time through at most maxBig bytes, one line too long to read
// whole counted as one
func directives(path string) []string {
	f, _, err := openRegular(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	lines := bufio.NewScanner(io.LimitReader(f, maxBig))
	lines.Buffer(make([]byte, 0, 64<<10), maxScript)
	var out []string
	for lines.Scan() {
		if command, ok := strings.CutPrefix(strings.TrimSpace(lines.Text()), "//go:generate "); ok {
			out = append(out, command)
		}
	}
	return out
}

// A recipe header of a justfile: its name, parameters, and the recipes it depends on after the colon, not an assignment
var recipeLine = regexp.MustCompile(`^@?([A-Za-z_][A-Za-z0-9_-]*)[^:=]*:([^=].*)?$`)

// The act of just: the recipes it runs and the recipes they depend on, of the justfile it reads, the first recipe when none is named
func (rd *reading) justfile(w *walk, args []string, depth int) string {
	files := []string{"justfile", "Justfile", ".justfile"}
	var goals []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case (arg == "-f" || arg == "--justfile" || arg == "-d" || arg == "--working-directory" || arg == "--set") && i+1 < len(args):
			if arg == "-f" || arg == "--justfile" {
				files = []string{args[i+1]}
			}
			i++
		case strings.HasPrefix(arg, "-") || strings.Contains(arg, "="):
		default:
			goals = append(goals, arg)
		}
	}
	for _, file := range files {
		for _, text := range rd.files(w, file) {
			bodies, needs := map[string][]string{}, map[string][]string{}
			first, name := "", ""
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
					if name != "" {
						bodies[name] = append(bodies[name], strings.TrimLeft(strings.TrimSpace(line), "@-"))
					}
					continue
				}
				if m := recipeLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
					name = m[1]
					first = cmp.Or(first, name)
					for _, need := range strings.Fields(m[2]) {
						needs[name] = append(needs[name], strings.Trim(strings.SplitN(need, "(", 2)[0], "&"))
					}
					continue
				}
				if strings.TrimSpace(line) != "" {
					name = ""
				}
			}
			wanted := slices.Clone(goals)
			if len(wanted) == 0 && first != "" {
				// With no recipe named, the first runs, or the one named default
				wanted = []string{first, "default"}
			}
			done := map[string]bool{}
			var recipes []string
			for len(wanted) > 0 && len(done) <= maxMembers {
				goal := wanted[0]
				wanted = wanted[1:]
				if done[goal] {
					continue
				}
				done[goal] = true
				recipes = append(recipes, bodies[goal]...)
				wanted = append(wanted, needs[goal]...)
			}
			if found := rd.code(w, strings.Join(recipes, "\n"), depth); found != "" {
				return found
			}
		}
	}
	return ""
}

// The act of crontab installing a table, from a file or from stdin: the command of each entry, after its five time fields or its @ time
func (rd *reading) crontab(w *walk, args []string, here string, piped *printed, depth int) string {
	var texts []string
	file := ""
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-l" || arg == "-r" || arg == "-e" || arg == "-i":
			return ""
		case (arg == "-u" || arg == "-c") && i+1 < len(args):
			i++
		case strings.HasPrefix(arg, "-") && arg != "-":
		default:
			file = arg
		}
	}
	switch {
	case file != "" && file != "-":
		texts = rd.files(w, file)
	case here != "":
		texts = []string{rd.first(here, depth)}
	case piped != nil:
		_, text := piped.read(rd)
		texts = []string{text}
	}
	for _, text := range texts {
		var commands []string
		for _, line := range strings.Split(text, "\n") {
			fields := strings.Fields(line)
			switch {
			case len(fields) == 0 || strings.HasPrefix(fields[0], "#") || len(fields) == 1 && strings.Contains(fields[0], "="):
			case strings.HasPrefix(fields[0], "@") && len(fields) > 1:
				commands = append(commands, strings.Join(fields[1:], " "))
			case len(fields) > 5:
				commands = append(commands, strings.Join(fields[5:], " "))
			}
		}
		if found := rd.code(w, strings.Join(commands, "\n"), depth); found != "" {
			return found
		}
	}
	return ""
}

// The act of at and batch: the commands they run later, from -f's file or from stdin
func (rd *reading) at(w *walk, args []string, here string, piped *printed, depth int) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-l", "-r", "-d", "-c":
			return ""
		case "-f":
			if i+1 < len(args) {
				for _, text := range rd.files(w, args[i+1]) {
					if found := rd.code(w, text, depth); found != "" {
						return found
					}
				}
			}
			return ""
		}
	}
	switch {
	case here != "":
		return rd.code(w, rd.first(here, depth), depth)
	case piped != nil:
		_, text := piped.read(rd)
		return rd.code(w, text, depth)
	}
	return ""
}

// The act of bash's bind: the command -x binds a key to and the text a macro types, Enter in it running what was typed
func (rd *reading) bindings(w *walk, args []string, depth int) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		command := false
		switch {
		case (arg == "-x" || arg == "-X") && i+1 < len(args):
			arg, command = args[i+1], true
			i++
		case (arg == "-m" || arg == "-f" || arg == "-q" || arg == "-u" || arg == "-r") && i+1 < len(args):
			i++
			continue
		case strings.HasPrefix(arg, "-"):
			continue
		}
		_, value, ok := strings.Cut(arg, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if !command {
			if len(value) < 2 || value[0] != '"' && value[0] != '\'' {
				continue
			}
			value = readlineText(value[1 : len(value)-1])
		}
		if found := rd.code(w, value, depth); found != "" {
			return found
		}
	}
	return ""
}

// What a copy, move or link leaves the files it writes holding, for a later command of the line that runs one, and the act of the code it
// puts in a file a shell, git or cron runs by itself: each source's text, under the destination's name or its own in a destination folder
func (rd *reading) copied(w *walk, args []string, depth int) string {
	var operands []string
	target := ""
	for i := 0; i < len(args); i++ {
		arg := rd.first(args[i], depth)
		switch {
		case (arg == "-t" || arg == "--target-directory") && i+1 < len(args):
			target = rd.first(args[i+1], depth)
			i++
		case strings.HasPrefix(arg, "--target-directory="):
			target = strings.TrimPrefix(arg, "--target-directory=")
		case strings.HasPrefix(arg, "-") && arg != "-":
		default:
			operands = append(operands, arg)
		}
	}
	into := target != ""
	if !into && len(operands) > 1 {
		target, operands = operands[len(operands)-1], operands[:len(operands)-1]
	}
	if target == "" {
		return ""
	}
	for _, source := range operands {
		dest := target
		if into || len(operands) > 1 || fsx.IsDir(under(w.bases()[0], native(target))) {
			dest = filepath.Join(target, filepath.Base(native(source)))
		}
		later := rd.runsLater(w, dest)
		var texts []string
		path := native(source)
		for _, base := range w.bases() {
			full := path
			if relative(path) || rooted(path) {
				full = under(base, path)
			}
			if text, ok := rd.written[canonical(full)]; ok {
				if text != nil {
					texts = append(texts, *text)
				}
				continue
			}
			text, ok, big := readText(full)
			if ok {
				texts = append(texts, text)
			}
			if big && later {
				// A file too large to read whole put where a shell runs it, read a piece at a time for the program's names
				rd.unread = true
				rd.bigFiles = append(rd.bigFiles, full)
			}
		}
		var text *string
		if len(texts) == 1 {
			text = &texts[0]
		}
		rd.wrote(w, dest, text, false)
		if !later {
			continue
		}
		for _, code := range texts {
			if found := rd.code(w, code, depth); found != "" {
				return found
			}
		}
	}
	return ""
}

// What a write of the content to a file that a shell, git or cron runs by itself later is refused with, empty when the code it holds does
// nothing to icebath's own program: a startup file of a shell, a git hook, a crontab, or the file BASH_ENV or ENV names. The file tools
// ask it before they write such a file
func ActsLater(cfg *config.Config, path, content string) string {
	if program == "" || strings.TrimSpace(content) == "" {
		return ""
	}
	env := commandEnv(cfg)
	later := runsLater.MatchString(filepath.ToSlash(path))
	for _, name := range []string{"BASH_ENV", "ENV"} {
		if value := env(name); value != "" && canonical(value) == canonical(path) {
			later = true
		}
	}
	if !later {
		return ""
	}
	target := deletesRuntime(cfg, content, filepath.Dir(path))
	if target == "" {
		return ""
	}
	description, _, _ := runtimeVerdict(target)
	return "Write denied: '" + path + "' is a file a shell, git or cron runs by itself, and what this writes there is " + description +
		", which is always blocked."
}

// The text a readline macro or a zsh bindkey -s string types, its escapes put in: a newline for \n, \r and \C-m and \C-j, the escaped
// character for any other backslash
func readlineText(text string) string {
	return regexp.MustCompile(`\\(C-[mjMJ]|[nr])`).ReplaceAllString(strings.NewReplacer(`\"`, `"`, `\'`, "'", `\\`, `\`).Replace(text), "\n")
}
