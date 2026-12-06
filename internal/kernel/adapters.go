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

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/state"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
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

// WarningRouter routes startup and runtime warnings to the active UI surface:
// notices + log when serving, window toast in TUI mode, or stderr for CLI commands.
type WarningRouter struct {
	serving bool
	app     *app.App
	notices *server.Notices
	mask    func(profile, text string) string
	mu      sync.Mutex
	printed bool
}

func (w *WarningRouter) Tell(profileName, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if w.serving {
		w.notices.Tell(profileName, text)
		log.Warn().Str("profile", profileName).Msg(text)
		return
	}
	text = w.mask(profileName, text)
	w.mu.Lock()
	printed := w.printed
	w.mu.Unlock()
	if printed {
		fmt.Fprintln(os.Stderr, "⚠ "+text)
		return
	}
	w.app.Say(text)
}

func (w *WarningRouter) SwitchToCommand() {
	w.mu.Lock()
	w.printed = true
	w.mu.Unlock()
	for _, text := range w.app.Unsaid() {
		fmt.Fprintln(os.Stderr, "⚠ "+text)
	}
}

// FormatErrors flattens err into user-facing error lines, stripping Connect error code prefixes when a message is present.
func FormatErrors(err error) []string {
	if failure, ok := err.(*connect.Error); ok && failure.Message() != "" {
		return []string{failure.Message()}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var lines []string
		for _, child := range joined.Unwrap() {
			lines = append(lines, FormatErrors(child)...)
		}
		return lines
	}
	if text := err.Error(); text != "" {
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
