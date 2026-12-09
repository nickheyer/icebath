package skills

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What scans skills for dangerous content, the guard of the hub. A registrant that scans says so by having this too
type Scanner interface {
	// Scans a folder as the request says, judging it by the trust of its source
	Scan(ctx context.Context, cfg *config.Config, req ScanRequest) (Verdict, error)
}

// What a scan of a folder reads and how it judges it
type ScanRequest struct {
	Dir string
	// Where the folder comes from, such as "agent-created", "project-local" or a hub identifier
	Source string
	// Trust that overrides the one the source gives, such as "community" for a publisher's identifier. Empty uses the source's
	Trust string
	// Files inside Dir whose text is read, each a path that starts with Dir, every file when nil. The structure checks always cover all
	// of Dir
	Files []string
	// Findings the folder held before a write, counted by Keys: each one met again takes one count and does not count toward the verdict.
	// nil counts every finding
	Baseline map[FindingKey]int
	// The folder is a skill, so the rules for skills alone apply too, such as the reads of keys a skill's commands never receive. A
	// plugin's folder is scanned without them
	Skill bool
}

// What a scan found
type Verdict struct {
	// safe, caution or dangerous
	Level string
	// Whether content like this may stay where it was written
	Allowed bool
	// Why it may not, in a few words
	Reason string
	// The findings, as the user and the model read them
	Report string
	// Every finding the scan read, before the baseline took any out
	Findings []Finding
}

// One threat pattern or structural problem a scan found
type Finding struct {
	PatternID string `json:"pattern_id"`
	// critical, high, medium or low
	Severity string `json:"severity"`
	Category string `json:"category"`
	// Path of the file inside the scanned folder, with slashes
	File string `json:"file"`
	// Line from 1, 0 for a finding of no one line, such as one of the folder's structure
	Line int `json:"line"`
	// The line as the scan shows it, cut short when long
	Match       string `json:"match"`
	Description string `json:"description"`
}

// Refusal of a scan that must run where no registrant scans
var errNoScanner = errors.New("No skills guard is installed here, so nothing can scan skills.")

// Scans a folder from the source with the guard of the hub, such as a plugin being installed, without the rules for skills alone: false
// when no registrant scans
func (r *Registry) Scan(ctx context.Context, cfg *config.Config, dir, source string) (Verdict, bool, error) {
	return r.scanRequest(ctx, cfg, ScanRequest{Dir: dir, Source: source})
}

// Scans a skill folder from the source with the guard of the hub, judged by the trust given in place of the source's when there is one,
// such as an installed skill as its record trusts it. An error when no registrant scans
func (r *Registry) ScanSkill(ctx context.Context, cfg *config.Config, dir, source, trust string) (Verdict, error) {
	return r.mustScan(ctx, cfg, ScanRequest{Dir: dir, Source: source, Trust: trust, Skill: true})
}

// Scans as the request says with the guard of the hub, false when no registrant scans
func (r *Registry) scanRequest(ctx context.Context, cfg *config.Config, req ScanRequest) (Verdict, bool, error) {
	scanner, ok := capability[Scanner](r)
	if !ok {
		return Verdict{}, false, nil
	}
	verdict, err := scanner.Scan(ctx, cfg, req)
	return verdict, true, err
}

// Scans as the request says with the guard of the hub, a scan that must run: an error when no registrant scans
func (r *Registry) mustScan(ctx context.Context, cfg *config.Config, req ScanRequest) (Verdict, error) {
	verdict, ran, err := r.scanRequest(ctx, cfg, req)
	if err == nil && !ran {
		err = errNoScanner
	}
	return verdict, err
}
