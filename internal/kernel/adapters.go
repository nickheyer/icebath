package kernel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/state"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

const ownedSessionsTimeout = 5 * time.Second

type backupProfileAdapter struct {
	profiles *profile.Profiles
}

func (a backupProfileAdapter) Names() ([]string, error) {
	return profile.Names(a.profiles.Config())
}

func (a backupProfileAdapter) Exists(name string) bool {
	return a.profiles.Exists(name)
}

func (a backupProfileAdapter) Hold(names []string, window string, others bool, work func() error) (int, error) {
	return a.profiles.Hold(names, profile.Asking{Window: window, Others: others}, work)
}

type backupScheduleAdapter struct {
	runner *runner.Runner
}

func (a backupScheduleAdapter) HasScheduled() bool {
	return len(a.runner.Scheduled()) > 0
}

type uninstallProfileAdapter struct {
	profiles *profile.Profiles
}

func (a uninstallProfileAdapter) List() ([]string, error) {
	return a.profiles.List()
}

func (a uninstallProfileAdapter) Dir(name string) string {
	return a.profiles.Dir(name)
}

func (a uninstallProfileAdapter) Stop(name string) error {
	return a.profiles.Registry.Stop(name)
}

func (a uninstallProfileAdapter) DeleteData(name string) error {
	return a.profiles.Registry.Delete(name)
}

func (a uninstallProfileAdapter) Delete(name, window string) (string, []string, error) {
	done, err := a.profiles.Delete(name, profile.Asking{Window: window, Others: true})
	return done.Failure, done.Failed, err
}

// WarningRouter routes startup and runtime warnings to the place the user reads: notices and the log when serving, the frontend when a
// window runs, or stderr for a command. Until the run is known to be a window or a command, warnings wait.
type WarningRouter struct {
	serving bool
	notices *server.Notices
	mask    func(profile, text string) string
	mu      sync.Mutex
	// Whether warnings go to stderr, which stays true after a command started
	printed bool
	// Shows a warning in the frontend, nil until a window runs
	say func(text string)
	// Warnings that arrived before the run was known to be a window or a command
	waiting []string
}

func (w *WarningRouter) Tell(profileName, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if w.serving {
		// The notice is kept for every client of the server, so it is masked before it is kept, as the log line is by the logs
		w.notices.Tell(profileName, w.mask(profileName, text))
		log.Warn().Str("profile", profileName).Msg(text)
		return
	}
	// A warning can quote a setting, a path or what another program wrote, so after the mask it loses every escape sequence and control
	// character that could clear the screen, retitle the window or hide a line, in stderr and in the frontend alike
	text = strings.TrimSpace(term.SanitizeDisplay(w.mask(profileName, text)))
	if text == "" {
		return
	}
	w.mu.Lock()
	printed, say := w.printed, w.say
	if !printed && say == nil {
		w.waiting = append(w.waiting, text)
	}
	w.mu.Unlock()
	switch {
	case printed:
		fmt.Fprintln(os.Stderr, "⚠ "+text)
	case say != nil:
		say(text)
	}
}

// SwitchToCommand sends the waiting warnings and every later warning to stderr.
func (w *WarningRouter) SwitchToCommand() {
	w.mu.Lock()
	w.printed = true
	waiting := w.waiting
	w.waiting = nil
	w.mu.Unlock()
	for _, text := range waiting {
		fmt.Fprintln(os.Stderr, "⚠ "+text)
	}
}

// Window sends the waiting warnings and every later warning to the frontend through say. It changes nothing after a command started,
// because that command's warnings already go to stderr.
func (w *WarningRouter) Window(say func(text string)) {
	w.mu.Lock()
	if w.printed {
		w.mu.Unlock()
		return
	}
	w.say = say
	waiting := w.waiting
	w.waiting = nil
	w.mu.Unlock()
	for _, text := range waiting {
		say(text)
	}
}

// FormatErrors flattens err into the lines a command prints for it: a refusal gives its message without the code before it, or its code
// alone when it has no message, a joined error gives the lines for each error in it, and any other error gives its text. An error can
// quote a stored title, a path or what a peer sent, so every line goes through term.SanitizeDisplay and can never clear the screen,
// retitle the window or hide behind a carriage return, and loses its Unicode TAG characters, which a terminal shows as nothing. Line
// breaks stay, and an error with no text left after that is skipped.
func FormatErrors(err error) []string {
	if failure, ok := err.(*connect.Error); ok {
		if text := term.StripTags(term.SanitizeDisplay(failure.Message())); text != "" {
			return []string{text}
		}
		return []string{failure.Code().String()}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var lines []string
		for _, child := range joined.Unwrap() {
			lines = append(lines, FormatErrors(child)...)
		}
		return lines
	}
	if text := term.StripTags(term.SanitizeDisplay(err.Error())); text != "" {
		return []string{text}
	}
	return nil
}

func wrapBackendError(err error, backend string) error {
	if err == nil || backend == "" {
		return err
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Errorf("icebath can't reach the server at %s. Start icebath server on that computer, or open icebath and change the "+
			"server in /server.", state.Address(backend))
	}
	if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeUnauthenticated &&
		strings.HasPrefix(failure.Message(), "HTTP status 401") {
		return fmt.Errorf("The server at %s refused the password. Copy the password from that computer's Server page into /server here.",
			state.Address(backend))
	}
	return err
}

func ownedSessions(s *sessions.Sessions, profileName string) []*sessionsv1.Session {
	ctx, cancel := context.WithTimeout(context.Background(), ownedSessionsTimeout)
	defer cancel()
	var out []*sessionsv1.Session
	seen := map[string]bool{}
	for name, store := range s.Registry.Stores() {
		owned, err := store.Owned(ctx, profileName)
		if err != nil {
			log.Debug().Str("storage", name).Err(err).Msg("The sessions live processes run could not be listed")
			continue
		}
		for _, session := range owned {
			if !seen[session.GetId()] {
				seen[session.GetId()] = true
				out = append(out, session)
			}
		}
	}
	return out
}
