package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/security"
	securityconfig "github.com/nickheyer/icebath/v2/internal/security/config"
)

type checks struct {
	security *security.Security
}

// Every check of the security audit is a check of Doctor too, under Safety, so /doctor shows what the audit finds and each check is
// written once
func Register(host *doctor.Doctor, audit *security.Security) {
	host.Register(checks{security: audit})
}

// The checks of the audit for the profile of the settings as Doctor runs them, named security and the check's own name, those the audit
// skips left out
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	skips := cfg.GetStringSlice(securityconfig.Skip)
	var out []doctor.Check
	for i, check := range c.security.Checks(cfg) {
		if security.Skipped(check.Name, skips) {
			continue
		}
		reach, limit := doctor.Local, time.Duration(0)
		if check.Online {
			reach, limit = doctor.Online, 3*time.Minute
		}
		out = append(out, doctor.Check{Name: "security." + strings.TrimPrefix(check.Name, "security."), Title: check.Title,
			Area: doctor.AreaSafety, Order: 100 + i, Reach: reach, Limit: limit, Run: c.run(check)})
	}
	return out
}

// What the check of the audit found, as Doctor reads it: critical and high findings fail, medium ones warn, the rest are notes, and one
// the person dismissed in the audit is a note that says so
func (c checks) run(check security.Check) func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	return func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
		found, err := check.Run(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return []doctor.Finding{{Status: doctor.Good, Text: "Nothing unsafe found"}}, nil
		}
		dismissed := cfg.GetStringSlice(securityconfig.Dismissed)
		var out []doctor.Finding
		for _, finding := range found {
			status := doctor.Note
			switch finding.Severity {
			case security.Critical, security.High:
				status = doctor.Fail
			case security.Medium:
				status = doctor.Warn
			}
			detail := finding.Severity.Title()
			for _, id := range dismissed {
				if id == security.ID(check.Name, finding.Key) {
					status, detail = doctor.Note, finding.Severity.Title()+", dismissed in /security"
				}
			}
			out = append(out, doctor.Finding{Status: status, Text: finding.Title, Detail: detail, Fix: finding.Fix, Repair: finding.Repair,
				Key: finding.Key})
		}
		return out, nil
	}
}
