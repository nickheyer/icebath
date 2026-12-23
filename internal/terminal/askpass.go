package terminal

import (
	"context"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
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

// OwnSudoInput reports whether any counted sudo already passes its own stdin or askpass option. Such commands keep the stdin rewrite
// because sudo rejects combining -A and -S. Option parsing delegates to the approvals reader so the rewriter and approval floors agree.
// If a sudo command's words cannot be parsed, it is conservatively treated as managing its own input.
func OwnSudoInput(command string) bool {
	events, _, counted := countedSudos(command)
	l := shell.New(command)
	own := false
	err := l.Run(func() {
		for _, at := range counted {
			words, ok := l.Words(command, events[at].start)
			if args := shell.Arguments(words); !ok || len(args) == 0 || ownInput(l, args[1:]) {
				own = true
				return
			}
		}
	})
	return own || err != nil
}

// ownInput reports whether the arguments after sudo may supply a stdin or askpass option under any option-parsing interpretation,
// or include a dynamic word in option position that could expand to one at runtime.
func ownInput(l shell.Lexer, words []shell.Word) bool {
	args := make([]string, len(words))
	var computed []int
	for i, word := range words {
		args[i] = word.Value
		if optionable(word) {
			// A plain placeholder represents non-option words so option parsing treats them as option values or ends option scanning.
			args[i] = "x"
			computed = append(computed, i)
		}
	}
	for _, reading := range l.Readings("sudo", args) {
		if reading.Has("-S", "--stdin", "-A", "--askpass") || slices.Contains(computed, reading.Rest) {
			return true
		}
	}
	return false
}

// optionable reports whether word could expand at runtime into a leading-dash option (via variable expansion, glob, or brace list).
// Long options with globs or braces only after '=' preserve their option name.
func optionable(word shell.Word) bool {
	if strings.ContainsAny(word.Raw, "$`") {
		return true
	}
	if word.Value == "" {
		return false
	}
	switch word.Value[0] {
	case '-':
		made := strings.IndexAny(word.Value, "*?[{")
		named := strings.HasPrefix(word.Value, "--") && strings.Contains(word.Value[:max(made, 0)], "=")
		return made >= 0 && !named
	case '*', '?':
		return true
	case '[':
		return strings.Contains(word.Value[1:], "]")
	case '{':
		return strings.Contains(word.Value, "}")
	}
	return false
}

// SudoWords returns the distinct literal sudo command words from counted invocations so the prologue can probe -A support,
// or false if no counted sudo appears. Counted words are always literal and cannot change at runtime.
func SudoWords(command string) ([]string, bool) {
	_, texts, counted := countedSudos(command)
	var words []string
	for _, at := range counted {
		if !slices.Contains(words, texts[at]) {
			words = append(words, texts[at])
		}
	}
	return words, len(words) > 0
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
