package redact

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	// Commands that print the environment, whose output is all assignments
	envDumps = map[string]bool{"env": true, "printenv": true, "set": true, "export": true, "declare": true}
	// Commands that print the files they are given, PowerShell's Get-Content and its gc alias among them, and those of them whose first
	// argument is a pattern or a program rather than a file
	fileReaders = map[string]bool{"cat": true, "head": true, "tail": true, "type": true, "bat": true, "less": true, "more": true, "nl": true,
		"zcat": true, "tac": true, "view": true, "batcat": true, "grep": true, "awk": true, "sed": true, "get-content": true, "gc": true}
	patternFirst = map[string]bool{"grep": true, "awk": true, "sed": true}
	// Shell startup files, which export secrets as often as a .env does
	shellRC = map[string]bool{".bashrc": true, ".bash_profile": true, ".bash_login": true, ".profile": true, ".zshrc": true, ".zprofile": true,
		".zlogin": true, ".zshenv": true}
	// Credential stores a home folder keeps as single files: curl's and git's netrc, _netrc on Windows, and those of libpq, npm, PyPI and
	// git's credential helper
	homeCredentials = map[string]bool{".netrc": true, "_netrc": true, ".pgpass": true, ".npmrc": true, ".pypirc": true, ".git-credentials": true}
)

// Project env files that hold secrets, by base name
var EnvFiles = map[string]bool{".env": true, ".env.local": true, ".env.development": true, ".env.production": true, ".env.test": true,
	".env.staging": true, ".envrc": true}

// Output of a shell command as the mode masks it for the profile. When the command dumps the environment, or prints a file that holds
// secrets as secretFile judges each path it names, the values of secret named assignments are masked, and the lines of a credential
// store too for a file. Any other output is read as code, so source and config it prints keep their fixtures, and only the credential
// fields of the Python diagnostics on its pytest failure and exception lines are masked besides the shapes. A nil secretFile judges by
// SecretFile with no folder of icebath's own
func Command(profile, output, command string, m Mode, secretFile func(path string) bool) string {
	if output == "" {
		return output
	}
	if secretFile == nil {
		secretFile = func(path string) bool { return SecretFile(path, nil, nil) }
	}
	m.Secret = m.Secret || readsSecret(command, secretFile)
	m.Code = !m.Secret && !EnvDump(command)
	redacted := Text(profile, output, m)
	if code := (m.Code || m.Read) && !m.Secret; code && (m.Force || !m.Off) && strings.Contains(redacted, ":") &&
		strings.ContainsAny(redacted, `'"`) {
		redacted = diagnostics(redacted)
	}
	return redacted
}

// Output of a script the code tool ran as the mode masks it for the profile: read as code, so source it prints keeps its fixtures, with
// every whole line shaped like a line of an environment dump, NAME=value or export NAME=value, read as one assignment whose value runs to
// the end of the line, so DB_PASSWORD=first second is masked whole. A line whose value the assignment policy keeps has the NAME=value
// assignments in it weighed one by one instead
func Code(profile, output string, m Mode) string {
	m.Code = true
	redacted := Text(profile, output, m)
	if redacted == "" || !strings.Contains(redacted, "=") || m.Off && !m.Force {
		return redacted
	}
	var b strings.Builder
	b.Grow(len(redacted))
	for line := range strings.SplitAfterSeq(redacted, "\n") {
		body, broken := strings.CutSuffix(line, "\n")
		if prefix, key, value, ok := dumpLine(body); ok {
			body = maskedDumpLine(body, prefix, key, value)
		}
		b.WriteString(body)
		if broken {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Parts of a line shaped like a line of an environment dump: an export and the blanks after it or nothing, an upper case name, and after
// its = a value that starts with no blank and runs to the end of the line
func dumpLine(line string) (prefix, key, value string, ok bool) {
	rest := line
	if after, found := strings.CutPrefix(line, "export"); found && after != "" && (after[0] == ' ' || after[0] == '\t') {
		rest = strings.TrimLeft(after, " \t")
		prefix = line[:len(line)-len(rest)]
	}
	if rest == "" || rest[0] < 'A' || rest[0] > 'Z' {
		return "", "", "", false
	}
	end := 1
	for end < len(rest) && (rest[end] >= 'A' && rest[end] <= 'Z' || rest[end] >= '0' && rest[end] <= '9' || rest[end] == '_') {
		end++
	}
	if end >= len(rest) || rest[end] != '=' {
		return "", "", "", false
	}
	value = rest[end+1:]
	if first, _ := utf8.DecodeRuneInString(value); value == "" || strs.Space(first) {
		return "", "", "", false
	}
	return prefix, rest[:end], value, true
}

// A line of an environment dump with its value masked by its ends inside the quotes around it when the assignment policy says it is a
// secret, otherwise with each NAME=value assignment to a secret name in it masked
func maskedDumpLine(line, prefix, key, value string) string {
	quote, inner := "", value
	if len(value) > 1 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
		quote, inner = value[:1], value[1:len(value)-1]
	}
	if secretAssignment(key, inner, true) {
		return prefix + key + "=" + quote + Ends(inner) + quote
	}
	return envAssignments(line, Ends)
}

// Pipeline and sequence segments of a command, split on the pipes, semicolons and ampersands outside quotes, each without the blanks
// around it. A backslash escapes nothing, so a Windows path stays whole
func segments(command string) []string {
	var out []string
	var quote byte
	start := 0
	flush := func(end int) {
		if segment := strings.TrimFunc(command[start:end], strs.Space); segment != "" {
			out = append(out, segment)
		}
	}
	for i := 0; i < len(command); i++ {
		switch c := command[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '|' || c == ';' || c == '&':
			flush(i)
			start = i + 1
		}
	}
	flush(len(command))
	return out
}

// Whether any segment of the command starts with a command that prints the environment
func EnvDump(command string) bool {
	for _, segment := range segments(command) {
		if envDumps[firstWord(segment)] {
			return true
		}
	}
	return false
}

// Blanks the shell words of a segment are split at, as Python's shlex reads them
const shellBlanks = " \t\r\n"

// First word of a shell segment as Python's shlex.split reads it, its quotes and escapes taken out; "" for a segment of no words. When a
// quote or an escape is left open anywhere in the segment, its first run of non blanks as written
func firstWord(segment string) string {
	var word strings.Builder
	first, got := "", false
	// ' ' between words, 'a' inside one, a quote inside a quoted part of one, '\\' after an escape. A word is only ever left from 'a', which
	// an empty quoted word, '', reaches too
	state, escapedIn := byte(' '), byte(0)
	emit := func() {
		if !got {
			first, got = word.String(), true
		}
		word.Reset()
	}
	for i := 0; i < len(segment); i++ {
		c := segment[i]
		switch state {
		case ' ', 'a':
			switch {
			case strings.IndexByte(shellBlanks, c) >= 0:
				if state == 'a' {
					emit()
				}
				state = ' '
			case c == '\\':
				state, escapedIn = '\\', 'a'
			case c == '\'' || c == '"':
				state = c
			default:
				word.WriteByte(c)
				state = 'a'
			}
		case '\\':
			// Inside double quotes only a quote or a backslash is escaped: any other character keeps the backslash before it
			if escapedIn == '"' && c != '\\' && c != '"' {
				word.WriteByte('\\')
			}
			word.WriteByte(c)
			state = escapedIn
		default:
			switch {
			case c == state:
				state = 'a'
			case c == '\\' && state == '"':
				state, escapedIn = '\\', '"'
			default:
				word.WriteByte(c)
			}
		}
	}
	switch state {
	case 'a':
		emit()
	case ' ':
	default:
		// A quote or an escape left open: the segment is split at its blanks as it is written
		if fields := strings.FieldsFunc(segment, strs.Space); len(fields) > 0 {
			return fields[0]
		}
		return ""
	}
	return first
}

// Whether a segment of the command prints a file that holds secrets, as secretFile judges each path the reader is given. A path is a word
// that is no option, or the value PowerShell binds to an option with a colon (Get-Content -Path:~\_netrc); a reader whose first argument
// is a pattern or a program has it passed over
func readsSecret(command string, secretFile func(path string) bool) bool {
	for _, segment := range segments(command) {
		words := strings.FieldsFunc(segment, strs.Space)
		if len(words) == 0 {
			continue
		}
		reader := pyLower(words[0][strings.LastIndex(words[0], "/")+1:])
		if !fileReaders[reader] {
			continue
		}
		var paths []string
		for _, word := range words[1:] {
			if !strings.HasPrefix(word, "-") {
				paths = append(paths, word)
			} else if value, ok := colonBound(word); ok && !patternFirst[reader] {
				paths = append(paths, value)
			}
		}
		if patternFirst[reader] && len(paths) > 0 {
			paths = paths[1:]
		}
		if slices.ContainsFunc(paths, secretFile) {
			return true
		}
	}
	return false
}

// Value PowerShell binds to an option written with a colon, -Name:value, the name being letters
func colonBound(word string) (string, bool) {
	name := 1
	for name < len(word) && (word[name] >= 'A' && word[name] <= 'Z' || word[name] >= 'a' && word[name] <= 'z') {
		name++
	}
	if name == 1 || name >= len(word)-1 || word[name] != ':' {
		return "", false
	}
	return word[name+1:], true
}

// Whether a path names a file whose reads need the assignment passes: a project env file, a shell startup file or a credential store of
// a home folder anywhere, credentials or config only in a .aws folder, and a config.yaml of icebath's own, or a .good. or .corrupt. copy
// of one, in a .icebath folder, under $ICEBATH_HOME or under one of the icebath folders given, which is how one in a folder of another
// name is known. Quotes around the path go, either kind of slash parts its folders, and a path holding a variable it can't read is none
func SecretFile(path string, icebath []string, under func(path, root string) bool) bool {
	written := strings.Trim(path, `"'`)
	p := strings.ReplaceAll(written, `\`, "/")
	own := false
	for _, prefix := range []string{"$ICEBATH_HOME/", "${ICEBATH_HOME}/"} {
		if rest, ok := strings.CutPrefix(p, prefix); ok {
			p, own = rest, true
			break
		}
	}
	for _, prefix := range []string{"$HOME/", "${HOME}/"} {
		if rest, ok := strings.CutPrefix(p, prefix); ok {
			p = rest
			written = "~/" + written[len(prefix):]
			break
		}
	}
	if strings.Contains(p, "$") {
		return false
	}
	var parts []string
	for part := range strings.SplitSeq(p, "/") {
		if part != "" {
			parts = append(parts, pyLower(part))
		}
	}
	if len(parts) == 0 {
		return false
	}
	last := parts[len(parts)-1]
	if EnvFiles[last] || shellRC[last] || homeCredentials[last] {
		return true
	}
	if len(parts) >= 2 && parts[len(parts)-2] == ".aws" && (last == "credentials" || last == "config") {
		return true
	}
	if last != "config.yaml" && !strings.HasPrefix(last, "config.yaml.good.") && !strings.HasPrefix(last, "config.yaml.corrupt.") {
		return false
	}
	if own || slices.Contains(parts[:len(parts)-1], ".icebath") {
		return true
	}
	return under != nil && slices.ContainsFunc(icebath, func(root string) bool { return under(written, root) })
}

// Credential fields of the mapping reprs, and bare numbers under credential keys, masked on pytest failure lines and Python exception
// lines, every other line kept as it is. Lines are split where Python splits them, each keeping its ending
func diagnostics(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, line := range pyLines(text) {
		body, ending := line, ""
		switch {
		case strings.HasSuffix(line, "\r\n"):
			body, ending = line[:len(line)-2], "\r\n"
		case strings.HasSuffix(line, "\n") || strings.HasSuffix(line, "\r"):
			body, ending = line[:len(line)-1], line[len(line)-1:]
		}
		if prefix, rest, ok := diagnosticLine(body); ok {
			body = prefix + numericFields(reprFields(rest))
		}
		b.WriteString(body)
		b.WriteString(ending)
	}
	return b.String()
}

// The text split into lines as Python's str.splitlines keeps their ends: after a line feed, a carriage return and a line feed, a lone
// carriage return, a vertical tab, a form feed, a file, group or record separator, a next line, or a line or paragraph separator
func pyLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\r':
			if i+1 < len(text) && text[i+1] == '\n' {
				size = 2
			}
			fallthrough
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, text[start:i+size])
			start = i + size
		}
		i += size
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

// The lead and the rest of a pytest failure line, blanks, an E and two blanks or more, or of a Python exception line, a dotted name whose
// last part ends in Error, Exception or Warning after a character of its own, a colon and the blanks after it
func diagnosticLine(line string) (prefix, rest string, ok bool) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i < len(line) && line[i] == 'E' {
		j := i + 1
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j-i-1 >= 2 {
			return line[:j], line[j:], true
		}
	}
	name := strings.IndexFunc(line, func(r rune) bool { return r != '.' && !pyIdentRune(r) })
	if name <= 0 || line[name] != ':' {
		return "", "", false
	}
	parts := strings.Split(line[:name], ".")
	for _, part := range parts {
		if part == "" || !(part[0] == '_' || part[0] >= 'A' && part[0] <= 'Z' || part[0] >= 'a' && part[0] <= 'z') {
			return "", "", false
		}
	}
	lastPart := parts[len(parts)-1]
	if !slices.ContainsFunc([]string{"Error", "Exception", "Warning"}, func(suffix string) bool {
		return len(lastPart) > len(suffix) && strings.HasSuffix(lastPart, suffix)
	}) {
		return "", "", false
	}
	end := name + 1
	for end < len(line) && (line[end] == ' ' || line[end] == '\t') {
		end++
	}
	return line[:end], line[end:], true
}

// Whether a character continues an identifier as Python's \w reads one: a letter, a number or _
func pyIdentRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
