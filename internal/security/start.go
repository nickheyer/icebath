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

// remind is the minimum interval between repeated notifications for the same finding.
const remind = 24 * time.Hour

// Start runs periodic background security audits for profiles with an audit interval configured.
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
		log.Warn().Err(err).Msg("Failed to list profiles; background security audit disabled")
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

// soonest returns the earliest scheduled audit time in due.
func soonest(due map[string]time.Time) (time.Time, bool) {
	var next time.Time
	for _, at := range due {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, !next.IsZero()
}

// round audits each due profile with an interval set, and schedules its next audit.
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
		if err != nil {
			continue
		}
		every := cfg.GetDuration(securityconfig.Interval)
		if every <= 0 {
			continue
		}
		report, err := s.Audit(ctx, cfg, Audit{})
		if err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("Failed to save security audit report")
		}
		s.said(cfg, report, logged)
		due[name] = time.Now().Add(every)
	}
}

// said logs open findings and notifies the user once per remind interval for findings meeting the notify threshold.
func (s *Security) said(cfg *config.Config, report Report, logged map[string]bool) {
	for _, check := range report.Checks {
		if check.Failure != "" && !logged["failed:"+check.Name] {
			logged["failed:"+check.Name] = check.Global
			log.Warn().Str("profile", cfg.Profile()).Str("check", check.Name).Msg("Security check failed: " + check.Failure)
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
		log.Debug().Err(err).Msg("Failed to save security notification timestamp")
	}
}

// Told formats a concise notification message for background audit findings.
func Told(findings []Found, standing int) string {
	first := slices.MaxFunc(findings, func(a, b Found) int { return int(a.Severity) - int(b.Severity) })
	text := fmt.Sprintf("Security audit found a %s issue: %s.", first.Severity, strs.Lower(first.Title))
	if more := standing - 1; more > 0 {
		text += fmt.Sprintf(" %s also found.", strs.Count(more, "more issue"))
	}
	return text + " Type /security to review remediation steps."
}
