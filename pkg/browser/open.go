package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Launcher configures a browser command or, when Args is empty, the OS URL handler.
type Launcher struct {
	Args       []string // Command and arguments; %s is replaced by a safely quoted or literal URL.
	Terminal   bool     // True for interactive terminal browsers where Open waits for exit.
	Background bool     // True for BROWSER entries ending in "&" that return immediately after launch.
}

var (
	// ErrUnsafeURL rejects URLs that are not absolute http or https URLs with a host.
	ErrUnsafeURL = errors.New("not an absolute http or https URL")
	// ErrNoBrowser indicates every configured and platform browser launcher failed.
	ErrNoBrowser = errors.New("no browser opened the URL")
)

// settle is how long a launched GUI browser must stay running before Open treats it as successful.
const settle = time.Second

// textBrowser reports whether name is a CLI browser that requires the current terminal.
func textBrowser(name string) bool {
	switch name {
	case "w3m", "lynx", "links", "links2", "elinks", "www-browser", "browsh", "carbonyl":
		return true
	}
	return false
}

// Open opens an absolute http or https URL in the user's browser, trying BROWSER entries then platform launchers.
func Open(ctx context.Context, target string) error {
	if !webURL(target) {
		return fmt.Errorf("%w: %q", ErrUnsafeURL, target)
	}
	var failures []string
	for _, l := range Launchers() {
		err := l.open(ctx, target)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		failures = append(failures, err.Error())
	}
	if len(failures) == 0 {
		return ErrNoBrowser
	}
	return fmt.Errorf("%w: %s", ErrNoBrowser, strings.Join(failures, "; "))
}

// webURL reports whether target is an absolute http or https URL with a host and no surrounding whitespace.
func webURL(target string) bool {
	if target == "" || strings.TrimSpace(target) != target {
		return false
	}
	u, err := url.Parse(target)
	return err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https"))
}

// Launchers returns the browser launchers Open tries in order: BROWSER entries followed by platform defaults.
func Launchers() []Launcher {
	var out []Launcher
	for entry := range strings.SplitSeq(os.Getenv("BROWSER"), string(os.PathListSeparator)) {
		if l, ok := parseEntry(entry); ok {
			out = append(out, l)
		}
	}
	return append(out, platformLaunchers()...)
}

// parseEntry parses one BROWSER entry as an executable path or shell command line, appending %s if absent and detecting trailing "&".
func parseEntry(entry string) (Launcher, bool) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return Launcher{}, false
	}
	var args []string
	if fsx.IsFile(entry) {
		args = []string{entry}
	} else {
		words, err := splitCommandLine(entry)
		if err != nil {
			return Launcher{}, false
		}
		args = words
	}
	background := false
	if n := len(args); n > 0 && args[n-1] == "&" {
		background, args = true, args[:n-1]
	}
	if len(args) == 0 {
		return Launcher{}, false
	}
	if !slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "%s") }) {
		args = append(args, "%s")
	}
	return Launcher{Args: args, Terminal: !background && isTextBrowser(args[0]), Background: background}, true
}

// isTextBrowser reports whether program is an interactive terminal browser.
func isTextBrowser(program string) bool {
	name := strings.ToLower(filepath.Base(program))
	return textBrowser(strings.TrimSuffix(name, ".exe"))
}

// open launches target using l, waiting for terminal browsers or checking briefly for immediate exit on GUI browsers.
func (l Launcher) open(ctx context.Context, target string) error {
	if len(l.Args) == 0 {
		return systemOpen(target)
	}
	argv, env, err := l.command(target)
	if err != nil {
		return fmt.Errorf("%s: %w", l.Args[0], err)
	}
	var cmd *exec.Cmd
	if l.Terminal {
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	} else {
		cmd = exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = detachAttr()
	}
	if interpreterOf(cmd.Path) == cmdShell && strings.ContainsAny(target, cmdSyntax) {
		return fmt.Errorf("%s: %w", argv[0], errCmdSyntax)
	}
	// Start the user's browser with the host terminal environment rather than profile-specific variables.
	cmd.Env = append(os.Environ(), env...)
	if l.Terminal {
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", argv[0], err)
		}
		return nil
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", argv[0], err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	if l.Background {
		return nil
	}
	timer := time.NewTimer(settle)
	defer timer.Stop()
	select {
	case err := <-exited:
		if err != nil {
			return fmt.Errorf("%s: %w", argv[0], err)
		}
		return nil
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
