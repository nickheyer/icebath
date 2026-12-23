package approvals

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Verify OwnSudoInput detects -S/--stdin/-A/--askpass across clusters, abbreviations, wrappers, and compound lists (X435 item 1).
func TestOwnSudoInputReadsSudoOptionsThroughTheSharedReader(t *testing.T) {
	for _, cmd := range []string{
		"sudo --stdin x",
		"sudo -kS x",
		"sudo -u app -A x",
		"sudo --std x",
		"sudo --askpass x",
		"sudo -h host -S x",
		"env -i sudo -S x",
		"ls; sudo -n true && sudo -S x",
	} {
		if !terminal.OwnSudoInput(cmd) {
			t.Errorf("OwnSudoInput(%q) = false, want true", cmd)
		}
	}
	for _, cmd := range []string{
		"sudo -u app x",
		"sudo x -S",
		"sudo -- -S",
		"sudo -p -S x",
		"sudo",
		"echo sudo -S x",
	} {
		if terminal.OwnSudoInput(cmd) {
			t.Errorf("OwnSudoInput(%q) = true, want false", cmd)
		}
	}
}

// Verify OwnSudoInput skips redirections around sudo options and stops at redirected command words (X435 item 2).
func TestOwnSudoInputSkipsRedirections(t *testing.T) {
	for _, cmd := range []string{
		"sudo 2>/dev/null -S x",
		"sudo 2> /dev/null -S x",
		"sudo 2>&1 -S x",
	} {
		if !terminal.OwnSudoInput(cmd) {
			t.Errorf("OwnSudoInput(%q) = false, want true", cmd)
		}
	}
	for _, cmd := range []string{
		"sudo ls>out -S",
		"sudo -u app x 2>&1",
		"sudo -u app x >-S",
	} {
		if terminal.OwnSudoInput(cmd) {
			t.Errorf("OwnSudoInput(%q) = true, want false", cmd)
		}
	}
}

// Verify OwnSudoInput treats runtime-expanded words in sudo option position conservatively while allowing expansions in option values and
// operands (X435 item 3).
func TestOwnSudoInputCountsWordsFilledInAtRunTime(t *testing.T) {
	for _, cmd := range []string{
		"sudo $OPTS x",
		"sudo -n $OPTS x",
		"sudo `opts` x",
		"sudo -{S,n} x",
		"sudo -[S] x",
		`sudo "$OPTS" x`,
		"sudo 'unclosed x",
	} {
		if !terminal.OwnSudoInput(cmd) {
			t.Errorf("OwnSudoInput(%q) = false, want true", cmd)
		}
	}
	for _, cmd := range []string{
		"sudo -u $USER x",
		`sudo -u "$(id -un)" x`,
		"sudo -p '[sudo] *: ' x",
		"sudo --prompt='[sudo] *: ' x",
		"sudo ~/bin/tool",
		"sudo ./*.sh",
		"sudo [ -f /etc/synthetic ]",
		"sudo x $ARGS",
	} {
		if terminal.OwnSudoInput(cmd) {
			t.Errorf("OwnSudoInput(%q) = true, want false", cmd)
		}
	}
}

// Verify SudoWords returns the distinct counted sudo words as written (X435 item 4).
func TestSudoWordsAreTheCountedWordsAsWritten(t *testing.T) {
	if got, ok := terminal.SudoWords("sudo a; /usr/bin/sudo b; 'sudo' c; sudo d"); !ok || !slices.Equal(got, []string{"sudo", "/usr/bin/sudo", "'sudo'"}) {
		t.Errorf("SudoWords(distinct) = (%q, %v), want ([sudo /usr/bin/sudo 'sudo'], true)", got, ok)
	}
	if got, ok := terminal.SudoWords("echo sudo"); ok || got != nil {
		t.Errorf("SudoWords(echo sudo) = (%q, %v), want (nil, false)", got, ok)
	}
	if got, ok := terminal.SudoWords("env -i sudo x"); !ok || !slices.Equal(got, []string{"sudo"}) {
		t.Errorf("SudoWords(env -i sudo x) = (%q, %v), want ([sudo], true)", got, ok)
	}
	cmd := `sudo echo 'SUDO_ASKPASS="$__icebath_sudo_dir/a" '`
	if got, ok := terminal.SudoWords(cmd); !ok || !slices.Equal(got, []string{"sudo"}) {
		t.Errorf("SudoWords(quoted marker) = (%q, %v), want ([sudo], true)", got, ok)
	}
}

// Verify RewriteSudo and RewriteSudoAskpass return matching counts and insert the askpass marker once per counted sudo (X435 item 5).
func TestRewriteSudoCountsMatchTheAskpassForm(t *testing.T) {
	const marker = `SUDO_ASKPASS="$__icebath_sudo_dir/a" `
	for _, cmd := range []string{
		"sudo x",
		"A=1 sudo x",
		"env A=1 sudo x && sudo y",
		"echo sudo",
	} {
		_, plainCount := terminal.RewriteSudo(cmd)
		askpass, askCount := terminal.RewriteSudoAskpass(cmd)
		if plainCount != askCount {
			t.Errorf("%q: RewriteSudo count=%d != RewriteSudoAskpass count=%d", cmd, plainCount, askCount)
		}
		if got := strings.Count(askpass, marker); got != askCount {
			t.Errorf("%q: askpass %q contains marker %d times, want %d", cmd, askpass, got, askCount)
		}
	}
}
