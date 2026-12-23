package kernel

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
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

// FormatErrors converts err into sanitized display lines, unwrapping joined errors and stripping escape sequences, control characters,
// and Unicode TAG characters while preserving line breaks. Empty lines are skipped.
func FormatErrors(err error) []string {
	if failure, ok := err.(*connect.Error); ok {
		if text := safetext.StripTags(safetext.SanitizeDisplay(failure.Message())); text != "" {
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
	if text := safetext.StripTags(safetext.SanitizeDisplay(err.Error())); text != "" {
		return []string{text}
	}
	return nil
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
