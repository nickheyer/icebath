package skills

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Scanner scans skill directories for security threats and structural issues.
type Scanner interface {
	// Scan evaluates a directory according to req and its source trust level.
	Scan(ctx context.Context, cfg *config.Config, req ScanRequest) (Verdict, error)
}

// ScanRequest configures a skill or plugin directory security scan.
type ScanRequest struct {
	Dir string
	// Origin identifier such as "agent-created", "project-local", or a hub identifier.
	Source string
	// Optional trust level override (e.g. "community"); empty uses the source default.
	Trust string
	// Specific files under Dir to scan for patterns; nil scans all files. Structural checks always inspect all of Dir.
	Files []string
	// Pre-existing finding counts excluded from the verdict; nil counts all findings.
	Baseline map[FindingKey]int
	// Enables skill-specific rules such as credential access checks; disabled for plugin bundles.
	Skill bool
}

// Verdict summarizes the result of a security scan.
type Verdict struct {
	// Severity level: safe, caution, or dangerous.
	Level string
	// True if the scanned content may remain on disk.
	Allowed bool
	// Concise summary of why the scan blocked, if disallowed.
	Reason string
	// Formatted report of findings.
	Report string
	// All detected findings prior to baseline subtraction.
	Findings []Finding
}

// Finding describes a single threat pattern or structural issue detected during a scan.
type Finding struct {
	PatternID string `json:"pattern_id"`
	// Severity: critical, high, medium, or low.
	Severity string `json:"severity"`
	Category string `json:"category"`
	// Slash-separated path relative to the scanned directory.
	File string `json:"file"`
	// 1-based line number, or 0 for structural findings.
	Line int `json:"line"`
	// Matched line excerpt, truncated if long.
	Match       string `json:"match"`
	Description string `json:"description"`
}

// errNoScanner is returned when a required scan cannot run because no Scanner is registered.
var errNoScanner = errors.New("No skills scanner is registered.")

// Scan scans a plugin or generic directory without skill-specific rules, returning false if no Scanner is registered.
func (r *Registry) Scan(ctx context.Context, cfg *config.Config, dir, source string) (Verdict, bool, error) {
	return r.scanRequest(ctx, cfg, ScanRequest{Dir: dir, Source: source})
}

// ScanExcept scans dir like Scan, leaving the baseline findings, counted per key, out of the verdict, so findings catalog maintainers
// reviewed never decide how severe the scan is. It returns false if no Scanner is registered.
func (r *Registry) ScanExcept(ctx context.Context, cfg *config.Config, dir, source string, baseline map[FindingKey]int) (Verdict, bool,
	error) {
	return r.scanRequest(ctx, cfg, ScanRequest{Dir: dir, Source: source, Baseline: baseline})
}

// ScanSkill scans a skill directory with skill-specific rules and optional trust override, failing if no Scanner is registered.
func (r *Registry) ScanSkill(ctx context.Context, cfg *config.Config, dir, source, trust string) (Verdict, error) {
	return r.mustScan(ctx, cfg, ScanRequest{Dir: dir, Source: source, Trust: trust, Skill: true})
}

// scanRequest dispatches req to the registered Scanner, returning false if none is registered.
func (r *Registry) scanRequest(ctx context.Context, cfg *config.Config, req ScanRequest) (Verdict, bool, error) {
	scanner, ok := capability[Scanner](r)
	if !ok {
		return Verdict{}, false, nil
	}
	verdict, err := scanner.Scan(ctx, cfg, req)
	return verdict, true, err
}

// mustScan runs a required scan and returns errNoScanner if no Scanner is registered.
func (r *Registry) mustScan(ctx context.Context, cfg *config.Config, req ScanRequest) (Verdict, error) {
	verdict, ran, err := r.scanRequest(ctx, cfg, req)
	if err == nil && !ran {
		err = errNoScanner
	}
	return verdict, err
}
