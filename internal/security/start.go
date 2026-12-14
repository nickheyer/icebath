package security

import (
	"context"
	"fmt"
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

// Start runs periodic background security audits, dynamically arming and disarming timers as profile audit intervals change.
func (s *Security) Start(ctx context.Context) {
	s.mu.Lock()
	began := s.started
	s.started = true
	s.mu.Unlock()
	if began {
		return
	}
	changed := make(chan struct{}, 1)
	wake := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	stopRoot := s.config.Follow(wake)
	defer stopRoot()
	watching := map[string]func(){}
	defer func() {
		for _, stop := range watching {
			stop()
		}
	}()
	last := map[string]time.Time{}
	for {
		next, ok := s.round(ctx, last, watching, wake)
		if ctx.Err() != nil {
			return
		}
		var timer *time.Timer
		var fire <-chan time.Time
		if ok {
			timer = time.NewTimer(max(time.Until(next), 0))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-changed:
			if timer != nil {
				timer.Stop()
			}
		case <-fire:
		}
	}
}

// round audits each due profile with an interval configured, updates per-profile config watchers, and returns the earliest next deadline.
func (s *Security) round(ctx context.Context, last map[string]time.Time, watching map[string]func(), wake func()) (time.Time, bool) {
	names, err := profile.Names(s.config)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list profiles during background security audit")
		if active := s.config.Profile(); active != "" {
			names = []string{active}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for name, stop := range watching {
		if !slices.Contains(names, name) {
			stop()
			delete(watching, name)
			delete(last, name)
		}
	}
	logged := map[string]bool{}
	var earliest time.Time
	for _, name := range names {
		if ctx.Err() != nil {
			return time.Time{}, false
		}
		cfg, err := s.config.Of(name)
		if err != nil {
			continue
		}
		if _, ok := watching[name]; !ok {
			watching[name] = cfg.Follow(wake)
		}
		every := cfg.GetDuration(securityconfig.Interval)
		if every <= 0 {
			delete(last, name)
			continue
		}
		now := time.Now()
		dueAt := now
		if ranAt, ok := last[name]; ok {
			dueAt = ranAt.Add(every)
		}
		if !now.Before(dueAt) {
			report, err := s.Audit(ctx, cfg, Audit{})
			if err != nil {
				log.Warn().Str("profile", name).Err(err).Msg("Failed to save security audit report")
			}
			s.said(cfg, report, logged)
			ranAt := time.Now()
			last[name] = ranAt
			every = cfg.GetDuration(securityconfig.Interval)
			if every <= 0 {
				delete(last, name)
				continue
			}
			dueAt = ranAt.Add(every)
		}
		if earliest.IsZero() || dueAt.Before(earliest) {
			earliest = dueAt
		}
	}
	return earliest, !earliest.IsZero()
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
