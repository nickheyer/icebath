package terminal

import (
	"context"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// AskpassTimeoutToken stands for the askpass watchdog's seconds in a prologue until Execute knows the command's timeout.
const AskpassTimeoutToken = "__ICEBATH_SUDO_ASKPASS_T__"

// Extra seconds the askpass watchdog serves a backgrounded sudo past the command's own timeout.
const askpassSlack = 30 * time.Second

// askpassPrefix and askpassSuffix mark a counted sudo in the askpass form. The suffix expands to -A once the helper is set up, and to
// -S with an empty prompt when setup failed at run time, so the command then reads its password lines from stdin exactly as the stdin form does.
const (
	askpassPrefix = `SUDO_ASKPASS="$__icebath_sudo_dir/a" `
	askpassSuffix = ` "${__icebath_sudo_o[@]}"`
)

// prologueHead starts every askpass prologue; FillAskpassTimeout touches only a command that starts with it.
const prologueHead = "__icebath_sudo_pw=; __icebath_sudo_o=(-S -p '')\n"

// prologueTemplate is the shell text run before an askpass-rewritten command, in bash 3.2 syntax. It reads the single password line the
// caller prepends to stdin, keeps it in a detached writer that serves it through a FIFO once per counted sudo, and tears everything down
// when the command's shell (and every child holding descriptor 19) exits, or a timeout after that when a counted sudo runs in the
// background. Setup comes before any read of stdin: when a step fails, the password lines stay on stdin and every counted sudo keeps
// -S with an empty prompt, which is the stdin form. \command and \builtin keep aliases and functions from the snapshot from shadowing what it relies
// on, and exec is written \exec because bash 3.2's command exec keeps saved copies of redirected descriptors open. The helper takes an
// O_EXCL lock file for its whole exchange, so helpers of sudos asking at once are served one after another.
const prologueTemplate = prologueHead +
	`__icebath_sudo_dir=$(\builtin umask 077 && \command mktemp -d "${TMPDIR:-/tmp}/icebath-sudo.XXXXXXXXXX" 2>/dev/null) || __icebath_sudo_dir=` + "\n" +
	`case $__icebath_sudo_dir in *[\"\\\$\` + "`" + `]*) \command rm -rf -- "$__icebath_sudo_dir" 2>/dev/null; __icebath_sudo_dir= ;; esac` + "\n" +
	`if \builtin test -n "$__icebath_sudo_dir" &&` + "\n" +
	"@SUDO_CHECKS@" +
	`  \builtin test -x /bin/cat && \builtin test -x /bin/rm && \builtin test -x /bin/sleep &&` + "\n" +
	`  \command mkfifo "$__icebath_sudo_dir/p" "$__icebath_sudo_dir/l" 2>/dev/null &&` + "\n" +
	`  \builtin printf '#!/bin/sh\nexit 0\n' > "$__icebath_sudo_dir/a" 2>/dev/null &&` + "\n" +
	`  \command chmod 700 "$__icebath_sudo_dir/a" 2>/dev/null &&` + "\n" +
	`  "$__icebath_sudo_dir/a" </dev/null >/dev/null 2>&1 &&` + "\n" +
	`  \builtin printf '#!/bin/sh\nd="%s"\nuntil (set -C; : > "$d/k") 2>/dev/null; do [ -d "$d" ] || exit 1; /bin/sleep 0.1 2>/dev/null || /bin/sleep 1; done\n` +
	`/bin/cat -- "$d/p" 2>/dev/null; r=$?\n/bin/rm -f "$d/k"\nexit $r\n' "$__icebath_sudo_dir"` +
	` >| "$__icebath_sudo_dir/a" 2>/dev/null && \command chmod 700 "$__icebath_sudo_dir/a" 2>/dev/null &&` + "\n" +
	`  \exec 19<>"$__icebath_sudo_dir/l"; then` + "\n" +
	`  IFS= \builtin read -r __icebath_sudo_pw || \builtin :` + "\n" +
	"  __icebath_sudo_i=1\n" +
	`  while \builtin test "$__icebath_sudo_i" -lt @COUNT@; do` + "\n" +
	`    IFS= \builtin read -r __icebath_sudo_x || \builtin break; __icebath_sudo_i=$((__icebath_sudo_i + 1))` + "\n" +
	"  done\n" +
	`  \builtin unset __icebath_sudo_x __icebath_sudo_i` + "\n" +
	"  __icebath_sudo_o=(-A)\n" +
	`( ( \exec 8<"$__icebath_sudo_dir/l" 19>&- </dev/null >/dev/null 2>&1` + "\n" +
	`    \builtin trap '' HUP PIPE; \builtin trap '\builtin :' TERM` + "\n" +
	"    __icebath_sudo_n=@COUNT@\n" +
	"    { __icebath_sudo_i=0\n" +
	`  while \builtin test "$__icebath_sudo_i" -lt "$__icebath_sudo_n"; do` + "\n" +
	"    __icebath_sudo_i=$((__icebath_sudo_i + 1))\n" +
	`    { if \builtin test "$__icebath_sudo_i" -lt "$__icebath_sudo_n"; then` + "\n" +
	`        ( \command mkfifo "$__icebath_sudo_dir/q" ) && ( \command mv -f "$__icebath_sudo_dir/q" "$__icebath_sudo_dir/p" )` + "\n" +
	`      else ( \command rm -f "$__icebath_sudo_dir/p" ); fi >/dev/null 2>&1` + "\n" +
	`      \builtin printf '%s\n' "$__icebath_sudo_pw"; } > "$__icebath_sudo_dir/p" || \builtin break` + "\n" +
	"  done; } 8<&- &\n" +
	"    __icebath_sudo_w=$!\n" +
	`    \builtin unset __icebath_sudo_pw` + "\n" +
	"    __icebath_sudo_t=@TIMEOUT@; __icebath_sudo_g=0\n" +
	`    while \builtin :; do` + "\n" +
	`      SECONDS=0; \builtin read -r -t 2 __icebath_sudo_x <&8; __icebath_sudo_r=$?` + "\n" +
	`      if \builtin test "$__icebath_sudo_r" -le 128 && \builtin test "$SECONDS" -lt 1; then \builtin break; fi` + "\n" +
	`      if \builtin kill -0 $$ 2>/dev/null; then \builtin continue; fi` + "\n" +
	`      if \builtin test @BG@ -eq 0; then \builtin break; fi` + "\n" +
	"      __icebath_sudo_g=$((__icebath_sudo_g + 2))\n" +
	`      if \builtin test "$__icebath_sudo_g" -ge "$__icebath_sudo_t"; then \builtin break; fi` + "\n" +
	"    done\n" +
	`\builtin kill "$__icebath_sudo_w" 2>/dev/null` + "\n" +
	`\exec 7<>"$__icebath_sudo_dir/p" 2>/dev/null` + "\n" +
	`\command rm -rf "$__icebath_sudo_dir"` + "\n" +
	`\exec 7>&-` + "\n" +
	"  ) & )\n" +
	"else\n" +
	`  \builtin test -z "$__icebath_sudo_dir" || \command rm -rf -- "$__icebath_sudo_dir" 2>/dev/null` + "\n" +
	"  __icebath_sudo_dir=\n" +
	"fi\n" +
	`\builtin unset __icebath_sudo_pw` + "\n"

// askpassCheck confirms one sudo word accepts -A (-V authenticates nothing and reads no stdin). It runs whatever the command runs for the
// word, a function or alias from the snapshot included, in a subshell so an exec or exit there ends only the check.
const askpassCheck = "  ( SUDO_ASKPASS=/bin/false %s -A -V ) </dev/null >/dev/null 2>&1 &&\n"

// askpassProbe exits 0 only when sudo accepts -A and a 0700 helper in a mktemp -d under ${TMPDIR:-/tmp} runs next to a FIFO the shell
// can open read and write. The prologue repeats the sudo and tool checks at run time, so a passing probe only selects the form.
const askpassProbe = "SUDO_ASKPASS=/bin/false sudo -A -V >/dev/null 2>&1 || exit 1\n" +
	`for t in /bin/cat /bin/rm /bin/sleep; do [ -x "$t" ] || exit 1; done` + "\n" +
	`d=$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/icebath-sudo.XXXXXXXXXX" 2>/dev/null) || exit 1` + "\n" +
	`case $d in *[\"\\\$\` + "`" + `]*) rm -rf -- "$d"; exit 1 ;; esac` + "\n" +
	"r=1\n" +
	`if mkfifo "$d/l" 2>/dev/null && printf '#!/bin/sh\nexec /bin/cat -- /dev/null\n' > "$d/a" && chmod 700 "$d/a"; then` + "\n" +
	`  ( exec 3<>"$d/l" ) 2>/dev/null && "$d/a" </dev/null >/dev/null 2>&1 && r=0` + "\n" +
	"fi\n" +
	`rm -rf -- "$d"` + "\n" +
	"exit $r\n"

// AskpassPrologue returns the shell text that serves the password read from stdin to count askpass helper calls. timeout is how long a
// backgrounded sudo is still served after the command's shell exited: a number of seconds, or AskpassTimeoutToken for
// FillAskpassTimeout to replace. Without background, serving stops with the shell. words are the sudo command words the counted
// invocations run, each checked for -A support so setup falls back to stdin when one lacks it.
func AskpassPrologue(count int, timeout string, background bool, words []string) string {
	var checks strings.Builder
	for _, word := range words {
		checks.WriteString(strings.Replace(askpassCheck, "%s", word, 1))
	}
	bg := "0"
	if background {
		bg = "1"
	}
	return strings.NewReplacer("@SUDO_CHECKS@", checks.String(), "@COUNT@", strconv.Itoa(count), "@TIMEOUT@", timeout, "@BG@", bg).
		Replace(prologueTemplate)
}

// FillAskpassTimeout replaces the prologue's timeout token with the command timeout plus 30 seconds. Only a command that starts with the
// prologue is touched, and only its one token.
func FillAskpassTimeout(command string, timeout time.Duration) string {
	if !strings.HasPrefix(command, prologueHead) {
		return command
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return strings.Replace(command, AskpassTimeoutToken, strconv.Itoa(int((timeout+askpassSlack)/time.Second)), 1)
}

// RewriteSudoAskpass marks each counted sudo for the askpass form and returns the rewrite count.
func RewriteSudoAskpass(command string) (string, int) {
	return rewriteSudo(command, true)
}

// sudo options that take a separate value word (sudo 1.9 and sudo-rs).
var (
	sudoValueShort = "ugpCDrtUTRhc"
	sudoValueLong  = map[string]bool{"--user": true, "--group": true, "--prompt": true, "--close-from": true, "--chdir": true, "--chroot": true,
		"--role": true, "--type": true, "--other-user": true, "--command-timeout": true, "--host": true, "--login-class": true}
	redirection     = regexp.MustCompile(`^[0-9]*(?:[<>]|&>)`)
	bareRedirection = regexp.MustCompile(`^[0-9]*(?:<<<|<<-?|<>|>>|>\||<|>)$`)
)

// carriesOwnInput reports whether sudo's option words, up to its command, include a stdin or askpass option. An expansion could produce
// one, so it counts too.
func carriesOwnInput(words []string) bool {
	skip := false
	for _, raw := range words {
		if skip {
			skip = false
			continue
		}
		if redirection.MatchString(raw) {
			skip = bareRedirection.MatchString(raw)
			continue
		}
		if strings.ContainsAny(raw, "$`") {
			return true
		}
		parsed, err := strs.Shell(raw)
		if err != nil || len(parsed) != 1 {
			return true
		}
		word := parsed[0]
		switch {
		case word == "--stdin" || word == "--askpass":
			return true
		case word == "--" || !strings.HasPrefix(word, "-") || word == "-":
			return false
		case strings.HasPrefix(word, "--"):
			skip = sudoValueLong[word]
			continue
		}
		for i, ch := range word[1:] {
			if ch == 'S' || ch == 'A' {
				return true
			}
			if strings.ContainsRune(sudoValueShort, ch) {
				skip = i == len(word)-2
				break
			}
		}
	}
	return false
}

// OwnSudoInput reports whether any counted sudo already carries its own stdin or askpass option; such a command keeps the stdin form,
// since sudo rejects -A with -S.
func OwnSudoInput(command string) bool {
	_, lists := countedSudoWords(command)
	for _, words := range lists {
		if len(words) > 2 && carriesOwnInput(words[2:]) {
			return true
		}
	}
	return false
}

// countedSudoWords returns the askpass rewrite count and the words of each counted sudo after its marker: the sudo word, the option
// word, then its own options. Text that happens to contain the marker adds a list, so the lists can outnumber the count.
func countedSudoWords(command string) (int, [][]string) {
	marked, count := rewriteSudo(command, true)
	if count == 0 {
		return 0, nil
	}
	var lists [][]string
	chunks := strings.Split(marked, askpassPrefix)
	for _, chunk := range chunks[1:] {
		var words []string
		for _, ev := range scan(chunk, false) {
			text := chunk[ev.start:ev.end]
			if ev.kind == "op" && text == "&" && (ev.start > 0 && (chunk[ev.start-1] == '<' || chunk[ev.start-1] == '>') ||
				ev.end < len(chunk) && chunk[ev.end] == '>') {
				continue
			}
			if ev.kind == "op" || ev.kind == "comment" || ev.kind == "ws" && chunk[ev.start] == '\n' {
				break
			}
			if ev.kind == "word" {
				words = append(words, text)
			}
		}
		lists = append(lists, words)
	}
	return count, lists
}

// SudoWords returns the distinct sudo command words of the counted invocations as written, which the prologue checks for -A support. It
// returns false when the words cannot be collected or one holds an expansion that could differ; the caller then uses the stdin form.
func SudoWords(command string) ([]string, bool) {
	count, lists := countedSudoWords(command)
	if count == 0 || len(lists) != count {
		return nil, false
	}
	var words []string
	for _, list := range lists {
		if len(list) == 0 {
			return nil, false
		}
		word := list[0]
		if strings.ContainsAny(word, "$`") {
			return nil, false
		}
		if !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return words, true
}

// BackgroundSudo reports whether a counted sudo may still ask after the command's shell exited: one followed by a background & in the
// same list, or one inside a group, subshell or function body with a background & anywhere after it. A case or coproc word counts too,
// since the list tracking does not model them. It errs toward true, because a miss would stop serving a backgrounded sudo.
func BackgroundSudo(command string) bool {
	marked, count := rewriteSudo(command, true)
	if count == 0 {
		return false
	}
	events := scan(marked, false)
	for _, ev := range events {
		if word := marked[ev.start:ev.end]; ev.kind == "word" && (word == "case" || word == "coproc") {
			return true
		}
	}
	prefix := strings.TrimSpace(askpassPrefix)
	depth := 0
	inList, inGroup := false, false
	for _, ev := range events {
		text := marked[ev.start:ev.end]
		switch {
		case ev.kind == "op" && text == "(":
			depth++
		case ev.kind == "op" && text == ")":
			depth = max(0, depth-1)
		case ev.kind == "op" && text == "&":
			if ev.start > 0 && (marked[ev.start-1] == '<' || marked[ev.start-1] == '>') || ev.end < len(marked) && marked[ev.end] == '>' {
				continue
			}
			if inList || inGroup {
				return true
			}
		case ev.kind == "op" && (text == ";" || text == ";;") && depth == 0:
			inList = false
		case ev.kind == "ws" && text == "\n" && depth == 0:
			inList = false
		case ev.kind == "word" && text == "{":
			depth++
		case ev.kind == "word" && text == "}":
			depth = max(0, depth-1)
		case ev.kind == "word" && text == prefix:
			inList = true
			inGroup = inGroup || depth > 0
		}
	}
	return false
}

// Askpasser is an Environment that can tell whether its sudo accepts an askpass helper.
type Askpasser interface {
	SudoAskpass(ctx context.Context) bool
}

// SudoAskpass reports, once per environment, whether sudo inside it can take the password through an askpass helper. A backend that
// checks at run time answers true without probing, since the prologue makes the same checks inside each command and falls back to stdin
// there. Otherwise only a backend that opts in to in-sandbox sudo probes runs the capability probe, and never this computer on Windows.
func (s *Shell) SudoAskpass(ctx context.Context) bool {
	s.askpass.once.Do(func() {
		switch {
		case s.opts.AskpassChecked:
			s.askpass.ok = true
		case !s.opts.SudoProbe || s.opts.HostFiles && runtime.GOOS == "windows":
			s.askpass.ok = false
		default:
			p, err := s.runner.Run(ctx, askpassProbe, false, sudoProbeTimeout, nil)
			s.askpass.ok = err == nil && s.wait(ctx, p, wait{timeout: sudoProbeTimeout}).Code == 0
		}
	})
	return s.askpass.ok
}
