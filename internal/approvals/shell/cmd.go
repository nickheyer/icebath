package shell

import "strings"

// cmd.exe read the way it parses its own command line: switches after / in any case, glued to each other or to their text, and /c, /k
// or /r taking the rest of the line as the command it runs.

// CmdName reports whether word names cmd.exe (cmd or cmd.exe, any case, any folder).
func CmdName(word string) bool {
	return strings.TrimSuffix(lowerName(lastPiece(word)), ".exe") == "cmd"
}

// CmdRuns returns command lines executed by cmd for unquoted args. /c, /k, and /r consume the remaining arguments even when attached
// (/c"shutdown /s", /cdir); /q, /d, /a, /u, /s, /x, and /y are flags; and /t:, /e:, /f:, and /v: take colon values. Because cmd strips
// outer quotes (always with /s, or when starting with a quote), both the outer-unquoted and raw joined forms are returned with unquoted '^'
// escapes removed. Returns nil if cmd never executes a command.
func CmdRuns(args []string) []string {
	for i, word := range args {
		if !strings.HasPrefix(word, "/") {
			continue
		}
		// Each switch runs from its / to the next one; /c, /k and /r take everything after their letter.
		for part := word[1:]; part != ""; {
			switch strings.ToLower(part[:1]) {
			case "c", "k", "r":
				rest := append([]string{}, args[i+1:]...)
				if glued := part[1:]; glued != "" {
					rest = append([]string{glued}, rest...)
				}
				if len(rest) == 0 {
					return nil
				}
				var out []string
				for _, line := range []string{Join(rest...), strings.Join(rest, " ")} {
					if line = cmdCaret(line); strings.TrimSpace(line) != "" && (len(out) == 0 || out[0] != line) {
						out = append(out, line)
					}
				}
				return out
			}
			next := strings.IndexByte(part, '/')
			if next < 0 {
				break
			}
			part = part[next+1:]
		}
	}
	return nil
}

// cmdCaret removes cmd's ^ escapes outside double quotes, keeping the character each one escapes.
func cmdCaret(line string) string {
	if !strings.Contains(line, "^") {
		return line
	}
	var b strings.Builder
	quoted := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '"':
			quoted = !quoted
		case c == '^' && !quoted && i+1 < len(line):
			i++
			c = line[i]
		}
		b.WriteByte(c)
	}
	return b.String()
}
