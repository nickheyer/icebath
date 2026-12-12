package terminal

import (
	"path"
	"strings"
	"testing"
)

// The dump subshell picks the exports it sends to the secret channel with compgen -X, which ignores nocasematch on bash 3.2, so a
// managed secret exported in lowercase or mixed case must match a candidate glob through its letter classes, or export -p writes its
// value to the snapshot on disk.
func TestManagedSecretsOfAnyCaseReachTheSecretChannel(t *testing.T) {
	snippet := handoffSnippet([]string{"ZORBLE_VALUE"}, "1")
	_, list, ok := strings.Cut(snippet, "-X '!@(")
	if !ok {
		t.Fatalf("no compgen candidate list in %q", snippet)
	}
	if list, _, ok = strings.Cut(list, ")'"); !ok {
		t.Fatalf("unterminated compgen candidate list in %q", snippet)
	}
	globs := strings.Split(list, "|")
	for _, name := range []string{"ZORBLE_VALUE", "zorble_value", "Zorble_Value", "zORBLE_vALUE"} {
		matched := false
		for _, glob := range globs {
			if hit, err := path.Match(glob, name); err == nil && hit {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("no compgen candidate glob matches the managed secret exported as %s: %q", name, globs)
		}
	}
	for _, glob := range globs {
		if hit, _ := path.Match(glob, "plain_setting"); hit {
			t.Errorf("the candidate glob %q takes the ordinary export plain_setting for a secret", glob)
		}
	}
}
