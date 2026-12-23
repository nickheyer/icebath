// Package browser opens http and https URLs in the person's web browser through BROWSER entries and platform launchers.
//
// The server opens one on its own computer for a credential that asks for it, and a client program opens the links a sign-in sends it
// on the computer it runs on. A browser always starts detached from the process that opens it, with no standard streams of its own: a
// text browser that would take over the process's terminal is passed over.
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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Launcher configures a browser command or, when Args is empty, the OS URL handler.
type Launcher struct {
	Args       []string // Command and arguments, where %s stands for the URL, quoted for the program that reads it
	Background bool     // True for BROWSER entries ending in "&" that return immediately after launch
}

var (
	// ErrUnsafeURL rejects URLs that are not absolute http or https URLs with a host.
	ErrUnsafeURL = errors.New("not an absolute http or https URL")
	// ErrNoBrowser indicates every configured and platform browser launcher failed.
	ErrNoBrowser = errors.New("no browser opened the URL")
)

// settle is how long a launched GUI browser must stay running before Open treats it as successful.
const settle = time.Second

// textBrowser reports whether program is a browser that draws in the terminal it starts from, which a process that opens a URL never
// hands its standard streams to.
func textBrowser(program string) bool {
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(program)), ".exe") {
	case "w3m", "lynx", "links", "links2", "elinks", "www-browser", "browsh", "carbonyl":
		return true
	}
	return false
}

// Open opens an absolute http or https URL in the user's browser, trying BROWSER entries then platform launchers.
func Open(ctx context.Context, target string) error {
	if !Openable(target) {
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

// Openable reports whether target is a link Open opens: an absolute http or https URL with a host and no surrounding whitespace. A
// program that opens links with an opener of its own checks them with it the same way.
func Openable(target string) bool {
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
// An entry that names a text browser is passed over.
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
	if len(args) == 0 || textBrowser(args[0]) {
		return Launcher{}, false
	}
	if !slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "%s") }) {
		args = append(args, "%s")
	}
	return Launcher{Args: args, Background: background}, true
}

// open launches target using l, detached and with no standard streams, and checks briefly that the browser did not exit at once with
// an error.
func (l Launcher) open(ctx context.Context, target string) error {
	if len(l.Args) == 0 {
		return systemOpen(target)
	}
	argv, env, err := l.command(target)
	if err != nil {
		return fmt.Errorf("%s: %w", l.Args[0], err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = detachAttr()
	if interpreterOf(cmd.Path) == cmdShell && strings.ContainsAny(target, cmdSyntax) {
		return fmt.Errorf("%s: %w", argv[0], errCmdSyntax)
	}
	// Start the user's browser with the process environment rather than profile-specific variables. A terminal pane's OSC 7577
	// credential belongs to the program the pane runs, and the server password a launch gives (ICEBATH_SERVER_TOKEN) to the server,
	// never to a browser icebath opens.
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "OSC7577_TOKEN") || strings.EqualFold(name, "ICEBATH_SERVER_TOKEN")
	}), env...)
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
