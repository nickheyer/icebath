package tools

import "testing"

// TestTypedSessionsAreSeenBehindWrappers verifies that a line typed into a background process that starts a shell or a session marks
// the input after it as read by another process, behind every wrapper the approvals reader reads: a versioned shell name, a wrapper's
// abbreviated long option, wrappers the simulation's own list never held, and a wrapper given no command, which starts its own shell.
// Lines that start no shell leave it unmarked.
func TestTypedSessionsAreSeenBehindWrappers(t *testing.T) {
	for _, line := range []string{
		"zsh-5.9.2\r",
		"env --uns V bash\r",
		"timeout 60 bash\r",
		"sudo -u root bash\r",
		"/usr/bin/env -i PATH=/bin sh\r",
		"sudo -i\r",
		"nice -n 5 ssh host-a\r",
		"env nice nohup env nice nohup env nice nohup env bash\r",
	} {
		if !typed("", line, surroundings{}).tainted {
			t.Errorf("typed(%q) left the input after it unmarked", line)
		}
	}
	for _, line := range []string{
		"ls -la\r",
		"env FOO=1 printenv FOO\r",
		"timeout 5 make test\r",
		"nice -n 5 make\r",
		"env nice nohup env nice nohup env nice nohup env make test\r",
	} {
		if typed("", line, surroundings{}).tainted {
			t.Errorf("typed(%q) marked the input after it as read by another process", line)
		}
	}
}

// TestKeysBoundToEditorFunctionsAreFollowed verifies that a key bound in inputrc to a readline function the simulation knows is followed,
// whether the function moves the cursor or changes nothing, and that a key bound to a function it does not know marks the simulation lost.
func TestKeysBoundToEditorFunctionsAreFollowed(t *testing.T) {
	for function, lost := range map[string]bool{"beginning-of-line": false, "redisplay": false, "no-such-widget": true} {
		if got := typed("", "ls\x14\r", surroundings{inputrc: `"\C-t": ` + function}).lost; got != lost {
			t.Errorf("typed with C-t bound to %s gave lost=%v, want %v", function, got, lost)
		}
	}
}
