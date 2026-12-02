package security

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	securityconfig "github.com/nickheyer/icebath/v2/internal/security/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a finding the person was told of goes untold again
const remind = 24 * time.Hour

// Audits every profile whose settings ask for it once a long-lived server starts, in the background, and again every while its settings
// say as long as the server runs: each finding that stands goes to the log, and the person on the profile is told of the serious ones
func (s *Security) Start(ctx context.Context) {
	s.mu.Lock()
	began := s.started
	s.started = true
	s.mu.Unlock()
	if began {
		return
	}
	names, err := profile.Names(s.config)
	if err != nil {
		log.Warn().Err(err).Msg("The profiles could not be listed, so the security audit did not run")
		return
	}
	due := map[string]time.Time{}
	for _, name := range names {
		due[name] = time.Now()
	}
	for {
		s.round(ctx, due)
		next, ok := soonest(due)
		if !ok {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
}

// The soonest time a profile is due to be audited again; false when none is
func soonest(due map[string]time.Time) (time.Time, bool) {
	var next time.Time
	for _, at := range due {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, !next.IsZero()
}

// Audits every profile that is due and whose settings audit it on their own, then sets when each is due again: never for one that audits
// only at start or not at all, or that is gone
func (s *Security) round(ctx context.Context, due map[string]time.Time) {
	logged := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(due)) {
		if ctx.Err() != nil {
			return
		}
		if time.Now().Before(due[name]) {
			continue
		}
		delete(due, name)
		cfg, err := s.config.Of(name)
		if err != nil || !cfg.GetBool(securityconfig.Startup) {
			continue
		}
		report, err := s.Audit(ctx, cfg, Audit{})
		if err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("The security audit could not keep its report")
		}
		s.said(cfg, report, logged)
		if every := cfg.GetDuration(securityconfig.Interval); every > 0 {
			due[name] = time.Now().Add(every)
		}
	}
}

// Says what the audit of a profile found: every finding that stands in the log, those every profile shares once a round, and the serious
// ones the person on the profile was not told of within a day to that person
func (s *Security) said(cfg *config.Config, report Report, logged map[string]bool) {
	for _, check := range report.Checks {
		if check.Failure != "" && !logged["failed:"+check.Name] {
			logged["failed:"+check.Name] = check.Global
			log.Warn().Str("profile", cfg.Profile()).Str("check", check.Name).Msg("A check of the security audit could not look: " + check.Failure)
		}
	}
	standing := report.Standing()
	for _, found := range standing {
		if logged[found.ID] {
			continue
		}
		logged[found.ID] = found.Global
		log.Warn().Str("profile", cfg.Profile()).Str("finding", found.ID).Str("severity", found.Severity.String()).
			Msg("Security audit: " + found.Title + ". " + found.Fix)
	}
	threshold, ok := ParseSeverity(cfg.GetString(securityconfig.Notify))
	if !ok {
		return
	}
	times := told(cfg)
	now := time.Now()
	var telling []Found
	for _, found := range standing {
		if at, ok := times[found.ID]; found.Severity >= threshold && (!ok || now.Sub(at) >= remind) {
			telling = append(telling, found)
		}
	}
	if len(telling) == 0 {
		return
	}
	s.mu.Lock()
	tell := s.tell
	s.mu.Unlock()
	if tell == nil {
		return
	}
	tell(cfg.Profile(), Told(telling, len(standing)))
	for _, found := range telling {
		times[found.ID] = now
	}
	if err := tellingKept(cfg, times, now.Add(-remind)); err != nil {
		log.Debug().Err(err).Msg("When the person was told of the security audit could not be kept")
	}
}

// What the person is told of findings the audit came to on its own, the most serious first: what it is, how many more stand, and where to
// see them all
func Told(findings []Found, standing int) string {
	first := slices.MaxFunc(findings, func(a, b Found) int { return int(a.Severity) - int(b.Severity) })
	text := fmt.Sprintf("The security audit found that %s, which is %s.", strs.Lower(first.Title), first.Severity)
	if more := standing - 1; more > 0 {
		text += fmt.Sprintf(" It found %s besides.", strs.Count(more, "other thing"))
	}
	return text + " Type /security to see what to do about each."
}
