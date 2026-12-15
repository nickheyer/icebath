package tools

import "testing"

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
