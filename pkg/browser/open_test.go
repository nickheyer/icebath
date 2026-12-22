package browser

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// TestABrowserEntryNeverNamesATextBrowser verifies BROWSER entries become launchers with the URL placeholder and the background mark,
// and that an entry naming a browser that would take over the terminal, or naming nothing, is passed over.
func TestABrowserEntryNeverNamesATextBrowser(t *testing.T) {
	for entry, want := range map[string]*Launcher{
		"firefox":                {Args: []string{"firefox", "%s"}},
		"firefox --new-tab %s &": {Args: []string{"firefox", "--new-tab", "%s"}, Background: true},
		"lynx":                   nil,
		"w3m %s":                 nil,
		"links2 &":               nil,
		"ELinks.exe":             nil,
		"   ":                    nil,
		"&":                      nil,
	} {
		got, ok := parseEntry(entry)
		switch {
		case want == nil && ok:
			t.Errorf("parseEntry(%q) = %+v, want it passed over", entry, got)
		case want != nil && (!ok || !slices.Equal(got.Args, want.Args) || got.Background != want.Background):
			t.Errorf("parseEntry(%q) = %+v, %v, want %+v", entry, got, ok, *want)
		}
	}
}

// TestOnlyAbsoluteWebURLsOpen verifies Open refuses anything but an absolute http or https URL before it starts any program.
func TestOnlyAbsoluteWebURLsOpen(t *testing.T) {
	for _, target := range []string{"", "file:///etc/passwd", "javascript:alert(1)", " https://example.com", "https://", "example.com/path"} {
		if err := Open(context.Background(), target); !errors.Is(err, ErrUnsafeURL) {
			t.Errorf("Open(%q) = %v, want ErrUnsafeURL", target, err)
		}
	}
	for _, target := range []string{"https://example.com/sign-in?state=a&code=b", "HTTP://127.0.0.1:8080/"} {
		if !Openable(target) {
			t.Errorf("Openable(%q) = false, want true", target)
		}
	}
}

// TestTheURLIsQuotedForTheProgramThatReadsIt verifies a URL reaches a shell only through a variable, reaches PowerShell as a quoted
// literal, is refused for cmd.exe when cmd.exe would read its characters as syntax, and reaches any other program as it is.
func TestTheURLIsQuotedForTheProgramThatReadsIt(t *testing.T) {
	target := "https://example.com/?q='a'&next=$(rm)"
	argv, env, err := Launcher{Args: []string{"sh", "-c", "open %s"}}.command(target)
	if err != nil || argv[2] != `open "${BROWSER_URL}"` || len(env) == 0 || env[0] != "BROWSER_URL="+target {
		t.Errorf("sh command = %q, env %q, %v", argv, env, err)
	}
	argv, env, err = Launcher{Args: []string{"fish", "-c", "open '%s'"}}.command(target)
	if err != nil || argv[2] != `open ''"$BROWSER_URL"''` || len(env) == 0 || env[0] != "BROWSER_URL="+target {
		t.Errorf("fish command = %q, env %q, %v", argv, env, err)
	}
	argv, env, err = Launcher{Args: []string{"pwsh", "-Command", "Start-Process %s"}}.command(target)
	if err != nil || argv[2] != `Start-Process 'https://example.com/?q=''a''&next=$(rm)'` || env != nil {
		t.Errorf("pwsh command = %q, env %q, %v", argv, env, err)
	}
	if _, _, err := (Launcher{Args: []string{"cmd", "/c", "start", "%s"}}).command(target); !errors.Is(err, errCmdSyntax) {
		t.Errorf("cmd command with URL syntax = %v, want errCmdSyntax", err)
	}
	argv, _, err = Launcher{Args: []string{"cmd", "/c", "start", "%s"}}.command("https://example.com/")
	if err != nil || argv[3] != "https://example.com/" {
		t.Errorf("cmd command = %q, %v", argv, err)
	}
	argv, env, err = Launcher{Args: []string{"firefox", "%s"}}.command(target)
	if err != nil || !slices.Equal(argv, []string{"firefox", target}) || env != nil {
		t.Errorf("firefox command = %q, env %q, %v", argv, env, err)
	}
}
