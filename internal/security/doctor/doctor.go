package doctor

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/security"
	securityconfig "github.com/lotekrelay/icebath/v2/internal/security/config"
	securityserver "github.com/lotekrelay/icebath/v2/internal/security/server"
)

type checks struct {
	security *security.Security
}

// Register exposes all security audit checks as Safety checks in Doctor.
func Register(host *doctor.Doctor, audit *security.Security) {
	host.Register(checks{security: audit})
}

// Checks converts enabled security audit checks into Doctor checks.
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

// run adapts a security.Check into a Doctor check runner, mapping severities and dismissed status.
func (c checks) run(check security.Check) func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	return func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
		found, err := check.Run(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return []doctor.Finding{{Status: doctor.Good, Text: "No issues found"}}, nil
		}
		dismissed := security.Dismissed(cfg)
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
			if slices.Contains(dismissed, security.ID(check.Name, finding.Key)) {
				status, detail = doctor.Note, finding.Severity.Title()+", dismissed with /security dismiss"
			}
			// /doctor fix reaches the repair without SecurityService, so it is held to the user of an icebath client here.
			out = append(out, doctor.Finding{Status: status, Text: finding.Title, Detail: detail, Fix: finding.Fix,
				Repair: securityserver.Guarded(finding), Key: finding.Key})
		}
		return out, nil
	}
}
