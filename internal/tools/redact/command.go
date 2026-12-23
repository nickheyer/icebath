package redact

import (
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// Commands that print environment variables.
	envDumps = sync.OnceValue(func() map[string]bool {
		return map[string]bool{"env": true, "printenv": true, "set": true, "export": true, "declare": true}
	})
	// File-reading commands (including PowerShell Get-Content / gc), plus commands taking a pattern or script as their first non-flag argument.
	fileReaders = sync.OnceValue(func() map[string]bool {
		return map[string]bool{"cat": true, "head": true, "tail": true, "type": true, "bat": true, "less": true, "more": true, "nl": true,
			"zcat": true, "tac": true, "view": true, "batcat": true, "grep": true, "awk": true, "sed": true, "get-content": true,
			"gc": true}
	})
	patternFirst = sync.OnceValue(func() map[string]bool { return map[string]bool{"grep": true, "awk": true, "sed": true} })
	// Shell startup files that commonly export secrets.
	shellRC = sync.OnceValue(func() map[string]bool {
		return map[string]bool{".bashrc": true, ".bash_profile": true, ".bash_login": true, ".profile": true, ".zshrc": true,
			".zprofile": true, ".zlogin": true, ".zshenv": true}
	})
	// Single-file home-directory credential stores (netrc, pgpass, npmrc, pypirc, git-credentials).
	homeCredentials = sync.OnceValue(func() map[string]bool {
		return map[string]bool{".netrc": true, "_netrc": true, ".pgpass": true, ".npmrc": true, ".pypirc": true, ".git-credentials": true}
	})
)

// envTemplates are the suffix words of environment files that document the variables a project needs, or hold its defaults, without
// holding secret values.
var envTemplates = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"example": true, "sample": true, "template": true, "dist": true, "defaults": true, "schema": true}
})

// EnvFile reports whether name, a file's base name, is an environment file that holds secrets: .env, the direnv .envrc, or .env for an
// environment (.env.local, .env.production), but not a template (.env.example, .env.sample, .env.template, .env.dist, .env.local.example).
// Names are compared without case.
func EnvFile(name string) bool {
	name = strings.ToLower(name)
	if name == ".env" || name == ".envrc" {
		return true
	}
	rest, ok := strings.CutPrefix(name, ".env.")
	if !ok || rest == "" {
		return false
	}
	return !slices.ContainsFunc(strings.Split(rest, "."), func(word string) bool { return envTemplates()[word] })
}

// Command redacts shell command output for profile.
// Environment dumps and secret-file reads enable full assignment and store redaction;
// other output is treated as code, masking shapes and Python diagnostic credential fields.
// If secretFile is nil, SecretFile is used with no custom icebath directories.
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

// Code redacts script execution output in code mode, preserving code fixtures while masking full-line
// environment assignments (NAME=value or export NAME=value) to the end of the line.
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

// dumpLine splits a line shaped like an environment dump entry into optional "export " prefix, uppercase key, and non-blank-leading value.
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

// maskedDumpLine masks an environment dump line if policy flags it as secret, or falls back to per-assignment masking.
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

// segments splits a command string on unquoted pipes, semicolons, and ampersands.
// Backslashes do not escape delimiters so Windows paths stay intact.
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

// EnvDump reports whether any segment of command invokes an environment-printing command.
func EnvDump(command string) bool {
	for _, segment := range segments(command) {
		if envDumps()[firstWord(segment)] {
			return true
		}
	}
	return false
}

// Whitespace delimiters used when splitting shell words like Python's shlex.
const shellBlanks = " \t\r\n"

// firstWord returns the unquoted first word of a shell segment using Python shlex rules,
// falling back to whitespace splitting if quotes or escapes are unclosed.
func firstWord(segment string) string {
	var word strings.Builder
	first, got := "", false
	// State machine: ' ' between words, 'a' inside a word, quote char inside quotes, '\\' after an escape.
	// Words only terminate from 'a' (reached by empty quotes '' as well).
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
			// Inside double quotes, only backslash and double quote are escaped, and other backslashes are literal.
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
		// Unclosed quote or escape: fall back to whitespace splitting on the raw segment.
		if fields := strings.FieldsFunc(segment, strs.Space); len(fields) > 0 {
			return fields[0]
		}
		return ""
	}
	return first
}

// readsSecret reports whether any segment in command reads a file classified as secret by secretFile.
func readsSecret(command string, secretFile func(path string) bool) bool {
	for _, segment := range segments(command) {
		words := strings.FieldsFunc(segment, strs.Space)
		if len(words) == 0 {
			continue
		}
		reader := pyLower(words[0][strings.LastIndex(words[0], "/")+1:])
		if !fileReaders()[reader] {
			continue
		}
		pattern := patternFirst()[reader]
		var paths []string
		for _, word := range words[1:] {
			if !strings.HasPrefix(word, "-") {
				paths = append(paths, word)
			} else if value, ok := colonBound(word); ok && !pattern {
				paths = append(paths, value)
			}
		}
		if pattern && len(paths) > 0 {
			paths = paths[1:]
		}
		if slices.ContainsFunc(paths, secretFile) {
			return true
		}
	}
	return false
}

// colonBound extracts the value from a PowerShell colon-bound parameter (-Name:value).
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

// SecretFile reports whether path refers to a known secret file: env files, shell startup files,
// home credential stores, .aws/credentials or config, or icebath config.yaml files (including backups).
// Unresolved variables other than $ICEBATH_HOME and $HOME return false.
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
	if EnvFile(last) || shellRC()[last] || homeCredentials()[last] {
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

// diagnostics masks Python mapping credential fields and numeric credentials on pytest failure and exception lines.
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

// pyLines splits text into lines with trailing line endings preserved, matching Python's str.splitlines.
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

// diagnosticLine splits a pytest failure line ("E  ...") or a Python exception/warning line ("pkg.MyError: ...") into prefix and payload.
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

// pyIdentRune reports whether r matches Python's \w identifier character class.
func pyIdentRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
