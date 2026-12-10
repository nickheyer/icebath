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

// WarningRouter routes startup and runtime warnings to server notices and the log when serving, to the frontend during a window
// session, or to stderr for a CLI command. Warnings are queued until the run mode is determined.
type WarningRouter struct {
	serving bool
	notices *server.Notices
	mask    func(profile, text string) string
	mu      sync.Mutex
	// printed is true once command mode starts and warnings go to stderr.
	printed bool
	// say displays warnings in the frontend once a window session starts.
	say func(text string)
	// waiting queues warnings received before the run mode is determined.
	waiting []string
}

func (w *WarningRouter) Tell(profileName, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if w.serving {
		// Mask notices before storing them for server clients, matching log redaction.
		w.notices.Tell(profileName, w.mask(profileName, text))
		log.Warn().Str("profile", profileName).Msg(text)
		return
	}
	// Strip escape sequences and control characters from masked warnings before display.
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

// SwitchToCommand flushes queued warnings to stderr and routes later warnings there.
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

// Window flushes queued warnings to say and routes later warnings there unless command mode has already started.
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

// FormatErrors converts err into sanitized display lines, unwrapping joined errors and stripping escape sequences, control characters,
// and Unicode TAG characters while preserving line breaks. Empty lines are skipped.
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
		return fmt.Errorf("Cannot reach the icebath server at %s. Start icebath server on that machine, or update the server in /server.",
			state.Address(backend))
	}
	if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeUnauthenticated &&
		strings.HasPrefix(failure.Message(), "HTTP status 401") {
		return fmt.Errorf("The server at %s rejected the password. Copy the password from that machine's Server page into /server.",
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
			log.Debug().Str("storage", name).Err(err).Msg("Failed to list sessions owned by live processes")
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
