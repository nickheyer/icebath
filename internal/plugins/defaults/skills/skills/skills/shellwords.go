package skills

import (
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Wrapper commands that execute a trailing command argument; missing an entry suppresses
// argument exemptions conservatively, whereas adding one keeps findings active.
var transparentPrefixes = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"sudo": true, "doas": true, "su": true, "runuser": true, "env": true, "nohup": true, "nice": true, "ionice": true, "time": true,
		"timeout": true, "stdbuf": true, "chrt": true, "taskset": true, "setsid": true, "unbuffer": true, "exec": true, "command": true,
		"builtin": true, "eval": true, "xargs": true, "parallel": true, "watch": true, "strace": true, "ltrace": true, "nsenter": true,
		"chroot": true, "flock": true, "firejail": true, "proxychains": true, "proxychains4": true, "torsocks": true, "busybox": true,
		"ssh": true, "docker": true, "podman": true, "kubectl": true, "systemd-run": true, "caffeinate": true,
	}
})

// Shell reserved keywords that do not represent executed commands.
var shellKeywords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"if": true, "then": true, "else": true, "elif": true, "fi": true, "do": true, "done": true, "while": true, "until": true, "!": true,
		"{": true, "}": true, "esac": true, "coproc": true,
	}
})

// assignmentWord matches leading shell variable assignments such as NAME=, NAME+=, or NAME[key]=.
var assignmentWord = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*(?:\[[^\]]*\])?\+?=`)

// lowerWord lowercases word using Unicode rules matching Python str.lower.
func lowerWord(word string) string {
	for i := 0; i < len(word); i++ {
		if word[i] >= utf8.RuneSelf {
			return cases.Lower(language.Und).String(word)
		}
	}
	return strings.ToLower(word)
}

// shellWords tracks words in a backslash-continued shell command across lines.
// Unquoted whitespace delimits tokens, separators reset command state, and redirects skip targets;
// broken marks unparsed constructs such as comments or double-quoted command substitutions.
type shellWords struct {
	words []string
	word  []rune
	// True once a token starts, including empty quoted strings like "".
	inWord bool
	// Active quote character, or 0 when unquoted.
	quote rune
	// True while waiting for the next token to consume a redirect target.
	redirect bool
	broken   bool
}

// feed parses another backslash-continued line fragment.
func (s *shellWords) feed(text string) {
	runes := []rune(text)
	for i := 0; i < len(runes) && !s.broken; {
		if s.quote != 0 {
			i = s.quoted(runes, i)
		} else {
			i = s.bare(runes, i)
		}
	}
}

// argumentNext reports whether the leading token on line is an argument to a prior command.
func (s *shellWords) argumentNext(line string) bool {
	first, _ := utf8.DecodeRuneInString(line)
	if s.broken || s.quote != 0 || s.redirect || s.inWord && (line == "" || !strs.Space(first)) {
		return false
	}
	words := s.words
	if s.inWord {
		words = append(words[:len(words):len(words)], string(s.word))
	}
	for _, word := range words {
		if assignmentWord().MatchString(word) || shellKeywords()[word] {
			continue
		}
		return !transparentPrefixes()[lowerWord(word[strings.LastIndex(word, "/")+1:])]
	}
	return false
}

func (s *shellWords) add(r ...rune) {
	s.word = append(s.word, r...)
	s.inWord = true
}

// endWord commits the current token unless it belongs to a pending redirect target.
func (s *shellWords) endWord() {
	if s.inWord && !s.redirect {
		s.words = append(s.words, string(s.word))
	} else if s.inWord {
		s.redirect = false
	}
	s.word, s.inWord = nil, false
}

// bare scans unquoted shell runes starting at i and returns the next index.
func (s *shellWords) bare(text []rune, i int) int {
	switch ch := text[i]; {
	case ch == '\\':
		s.add(text[i+1 : min(i+2, len(text))]...)
		return i + 2
	case ch == '\'' || ch == '"':
		s.quote, s.inWord = ch, true
		return i + 1
	case ch == ' ' || ch == '\t':
		s.endWord()
		return i + 1
	case ch == '#' && !s.inWord:
		// Bash comments cannot span line continuations, so terminate tracking.
		s.broken = true
		return len(text)
	case ch == '<' || ch == '>' || ch == '&' && i+1 < len(text) && text[i+1] == '>':
		if !strs.Digits(string(s.word)) {
			s.endWord()
		}
		s.word, s.inWord, s.redirect = nil, false, true
		j := i + 1
		for j < len(text) && strings.ContainsRune("<>&|", text[j]) {
			j++
		}
		return j
	case strings.ContainsRune(";&|()`", ch):
		s.words, s.word, s.inWord, s.redirect = nil, nil, false, false
		return i + 1
	default:
		s.add(ch)
		return i + 1
	}
}

// quoted scans quoted shell runes starting at i and returns the next index.
func (s *shellWords) quoted(text []rune, i int) int {
	switch ch := text[i]; {
	case ch == s.quote:
		s.quote = 0
		return i + 1
	case s.quote == '"' && (ch == '`' || ch == '$' && i+1 < len(text) && text[i+1] == '('):
		s.broken = true
		return len(text)
	case ch == '\\' && s.quote == '"':
		s.add(text[i+1 : min(i+2, len(text))]...)
		return i + 2
	default:
		s.add(ch)
		return i + 1
	}
}

// continuedLines returns 1-based line numbers where the leading token continues as an argument
// to a preceding command via trailing backslashes, letting rules drop false-positive command-position hits.
func continuedLines(lines []string) map[int]bool {
	out := map[int]bool{}
	words, continued := &shellWords{}, false
	for i, line := range lines {
		if !continued {
			words = &shellWords{}
		} else if words.argumentNext(line) {
			out[i+1] = true
		}
		continued = (len(line)-len(strings.TrimRight(line, `\`)))%2 == 1
		if continued {
			words.feed(line[:len(line)-1])
		}
	}
	return out
}
