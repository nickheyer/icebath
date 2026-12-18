package tools

import (
	"strings"
	"testing"
)

// TestServerMentionsAreReadThroughWrappers verifies that a command that only mentions a server is excused behind every wrapper the
// approvals reader reads, under each reading of the wrapper's options: an abbreviated long option, wrappers the old prefix list never
// held, a valued option spelled with =, and a command string a shell under a versioned name runs. A wrapper that starts a server, and
// one whose options some reading takes to start one, is still refused.
func TestServerMentionsAreReadThroughWrappers(t *testing.T) {
	for _, command := range []string{
		"env --uns V grep -rn uvicorn .",
		"nice -n 5 grep -rn uvicorn .",
		"sudo --user=www grep -rn uvicorn .",
		"timeout --signal=KILL 5 grep -rn uvicorn .",
		"zsh-5.9.2 -c ls uvicorn",
		"/usr/bin/env -i PATH=/bin cat uvicorn.log",
	} {
		if startsServer(unquoted(command)) {
			t.Errorf("startsServer(%q) refused a command that starts no server", command)
		}
	}
	for _, command := range []string{
		"env --uns V npm run dev",
		"nice -n 5 uvicorn app:main",
		"sudo --user=www uvicorn app:main",
		"sudo --not-an-option grep uvicorn app:main",
		"timeout 30 nodemon server.js",
		"./sudo grep -rn uvicorn .",
	} {
		if !startsServer(unquoted(command)) {
			t.Errorf("startsServer(%q) excused a command that may start a server", command)
		}
	}
}

// TestExcusesReadEachCommandByItsArguments verifies the word sets and patterns behind the excuses: a data command stops being data when an
// argument makes it run a command or never exit, a package tool counts only with a data subcommand after options that never take a value, a
// sleep returns promptly only for durations, a docker report returns promptly past compose's valued options, a log follower is found
// behind compose's file option or a glued redirect, a vite build is bounded only when vite itself runs it unwatched, and a redirect to
// /dev/null is blanked only where it ends.
func TestExcusesReadEachCommandByItsArguments(t *testing.T) {
	for _, c := range []struct {
		line string
		data bool
	}{
		{"python3 -m pip install requests", true},
		{"npm -g install nodemon", true},
		{"npm --prefix install run dev", false},
		{"npm run dev", false},
		{"find . -name uvicorn", true},
		{"find . -exec uvicorn ;", false},
		{"tail --fol app.log", false},
		{"tar -I zstd -xf a.tar", false},
		{"tar -xf a.tar", true},
		{"git -c alias.x=!sh x", false},
		{"git --no-pager log", true},
		{"git rebase -x make", false},
		{"sleep 5", false},
		{"command -v uvicorn", true},
	} {
		words := strings.Fields(c.line)
		if got := dataCommand(words[0], words[1:]); got != c.data {
			t.Errorf("dataCommand(%q) = %v, want %v", c.line, got, c.data)
		}
	}
	for _, c := range []struct {
		line   string
		prompt bool
	}{
		{"sleep 5 1.5m", true},
		{"sleep infinity", false},
		{"sleep", false},
		{"docker compose -f a.yml ps", true},
		{"docker ps", true},
		{"docker compose up", false},
	} {
		words := strings.Fields(c.line)
		if got := returnsPromptly(words[0], words[1:]); got != c.prompt {
			t.Errorf("returnsPromptly(%q) = %v, want %v", c.line, got, c.prompt)
		}
	}
	for line, follows := range map[string]bool{
		"docker compose -f a.yml logs -f": true,
		"docker compose -f a.yml up":      false,
		"tail -f>out.txt app.log":         true,
		"tail -n 5 app.log":               false,
		"journalctl -u app --follow":      true,
	} {
		if got := followsLogs(strings.Fields(line)); got != follows {
			t.Errorf("followsLogs(%q) = %v, want %v", line, got, follows)
		}
	}
	for line, bounded := range map[string]bool{
		"npx vite build":                         true,
		"NODE_ENV=production vite build":         true,
		"NODE_ENV=production vite build --watch": false,
		"nodemon --exec vite build":              false,
		"vite":                                   false,
	} {
		if got := viteOneShot(strings.Fields(line)); got != bounded {
			t.Errorf("viteOneShot(%q) = %v, want %v", line, got, bounded)
		}
	}
	for text, want := range map[string]string{
		"echo uvicorn 2>/dev/null": "echo uvicorn  ",
		"(echo x >/dev/null)":      "(echo x  )",
		"echo x >/dev/nullx":       "echo x >/dev/nullx",
	} {
		if got := withoutNullRedirects(text); got != want {
			t.Errorf("withoutNullRedirects(%q) = %q, want %q", text, got, want)
		}
	}
}

// TestDetachersAreFoundInsideSubstitutionsAndBehindPaths verifies that a detacher is found when a segment runs it, inside a command
// substitution and under a system folder, and that a quoted mention or an argument to another command hides it.
func TestDetachersAreFoundInsideSubstitutionsAndBehindPaths(t *testing.T) {
	for command, detached := range map[string]bool{
		"echo $(nohup sleep 1)":   true,
		"/usr/bin/setsid ./serve": true,
		"ls; disown":              true,
		"grep -rn 'nohup' .":      false,
		"echo nohup":              false,
	} {
		if got := detaches(unquoted(command)); got != detached {
			t.Errorf("detaches(%q) = %v, want %v", command, got, detached)
		}
	}
	if got := openSubstitutions("a $(b) <(c) >(d)"); got != "a ;b) ;c) ;d)" {
		t.Errorf("openSubstitutions = %q, want every opener turned into a separator", got)
	}
}
