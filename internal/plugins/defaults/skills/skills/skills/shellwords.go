package skills

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words that run their arguments as a command, so after them, with any options or values, the next word may be one. The list is
// closed on purpose: a word missing here excuses an argument a rule flagged, a word added only keeps the finding
var transparentPrefixes = map[string]bool{
	"sudo": true, "doas": true, "su": true, "runuser": true, "env": true, "nohup": true, "nice": true, "ionice": true, "time": true,
	"timeout": true, "stdbuf": true, "chrt": true, "taskset": true, "setsid": true, "unbuffer": true, "exec": true, "command": true,
	"builtin": true, "eval": true, "xargs": true, "parallel": true, "watch": true, "strace": true, "ltrace": true, "nsenter": true,
	"chroot": true, "flock": true, "firejail": true, "proxychains": true, "proxychains4": true, "torsocks": true, "busybox": true,
	"ssh": true, "docker": true, "podman": true, "kubectl": true, "systemd-run": true, "caffeinate": true,
}

// Reserved words of the shell, which are never the command a line runs
var shellKeywords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "fi": true, "do": true, "done": true, "while": true, "until": true, "!": true,
	"{": true, "}": true, "esac": true, "coproc": true,
}

// A variable assignment at the start of a word, such as NAME=, NAME+= or NAME[key]=
var assignmentWord = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\[[^\]]*\])?\+?=`)

// Lower case of a word as Python's str.lower gives it
func lowerWord(word string) string {
	for i := 0; i < len(word); i++ {
		if word[i] >= utf8.RuneSelf {
			return cases.Lower(language.Und).String(word)
		}
	}
	return strings.ToLower(word)
}

// The words of the simple command a chain of backslash continued lines is building, read one line at a time. Unquoted text splits
// on blanks; ; & | ( ) and backticks start a new command; a redirect and its target are not words. broken marks what the reader does
// not follow, a comment or a substitution inside double quotes, and every state it cannot settle answers that a command may follow
type shellWords struct {
	words []string
	word  []rune
	// A word started, though it may still be empty, as after ""
	inWord bool
	// The quote open, 0 for none
	quote rune
	// A redirect waits for its target
	redirect bool
	broken   bool
}

// Reads one more piece of the chain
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

// Whether the first word of the line, continued onto the chain, is an argument of a real command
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
		if assignmentWord.MatchString(word) || shellKeywords[word] {
			continue
		}
		return !transparentPrefixes[lowerWord(word[strings.LastIndex(word, "/")+1:])]
	}
	return false
}

func (s *shellWords) add(r ...rune) {
	s.word = append(s.word, r...)
	s.inWord = true
}

// Ends the word read so far, which was the target of a redirect waiting for one
func (s *shellWords) endWord() {
	if s.inWord && !s.redirect {
		s.words = append(s.words, string(s.word))
	} else if s.inWord {
		s.redirect = false
	}
	s.word, s.inWord = nil, false
}

// Reads unquoted text at the index and returns the index after what it read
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
		// A comment, which bash does not continue, so the chain ends here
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

// Reads quoted text at the index and returns the index after what it read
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

// Lines, from 1, whose first word is an argument of the command a backslash at the end of the line above continues. A rule whose
// line start alternative stands for a command scans such a line without that alternative, so the excuse only clears a finding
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
