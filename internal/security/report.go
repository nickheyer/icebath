package security

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Report contains the results of a profile security audit.
type Report struct {
	Profile string    `json:"profile"`
	At      time.Time `json:"at"`
	// Checks lists every check in registration order, including skipped and failed checks.
	Checks []Ran `json:"checks"`
	// Findings lists open findings sorted by severity, followed by dismissed findings.
	Findings []Found `json:"findings"`
}

// Ran records the execution outcome of a single security check.
type Ran struct {
	Name   string `json:"name"`
	Title  string `json:"title"`
	Global bool   `json:"global,omitempty"`
	Online bool   `json:"online,omitempty"`
	// Looked summarizes what the check inspected.
	Looked string `json:"looked,omitempty"`
	// Failure and Skipped record why a check failed or was skipped, both empty when it ran.
	Failure string `json:"failure,omitempty"`
	Skipped string `json:"skipped,omitempty"`
	// Findings is the number of findings reported by the check.
	Findings int `json:"findings"`
}

// Found represents a single persisted security finding.
type Found struct {
	// ID combines Check and Key with a slash for dismissing or repairing.
	ID         string   `json:"id"`
	Check      string   `json:"check"`
	CheckTitle string   `json:"check_title"`
	Key        string   `json:"key,omitempty"`
	Severity   Severity `json:"severity"`
	Title      string   `json:"title"`
	About      string   `json:"about,omitempty"`
	Fix        string   `json:"fix,omitempty"`
	// Slash and Setting are the slash command and the setting key that fix the issue (Finding.Slash, Finding.Setting).
	Slash   string `json:"slash,omitempty"`
	Setting string `json:"setting,omitempty"`
	// Repairs describes the automatic fix, or "" if manual remediation is required.
	Repairs string `json:"repairs,omitempty"`
	// Dismissed excludes the finding from failure thresholds and counts.
	Dismissed bool `json:"dismissed,omitempty"`
	// Global indicates a host-wide or cross-profile check.
	Global bool `json:"global,omitempty"`
}

// order sorts findings with open findings first (highest severity first), then by check and key.
func (r *Report) order() {
	slices.SortStableFunc(r.Findings, func(a, b Found) int {
		if a.Dismissed != b.Dismissed {
			if a.Dismissed {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.Severity, a.Severity), strings.Compare(a.Check, b.Check), strings.Compare(a.Key, b.Key))
	})
}

// Standing returns all non-dismissed findings.
func (r Report) Standing() []Found {
	return slices.DeleteFunc(slices.Clone(r.Findings), func(f Found) bool { return f.Dismissed })
}

// Counts returns open finding counts grouped by severity.
func (r Report) Counts() map[Severity]int {
	out := map[Severity]int{}
	for _, found := range r.Standing() {
		out[found.Severity]++
	}
	return out
}

// Failed reports whether any open finding meets or exceeds threshold.
func (r Report) Failed(threshold Severity) bool {
	return slices.ContainsFunc(r.Standing(), func(f Found) bool { return f.Severity >= threshold })
}

// Find resolves a finding by 1-based list number, exact ID, or unique ID prefix.
func (r Report) Find(word string) (Found, error) {
	word = strings.TrimSpace(word)
	if n, err := strconv.Atoi(strings.TrimPrefix(word, "#")); err == nil {
		if n < 1 || n > len(r.Findings) {
			return Found{}, fmt.Errorf("The report lists %s, so it has no finding %d.", strs.Count(len(r.Findings), "finding"), n)
		}
		return r.Findings[n-1], nil
	}
	var found []Found
	for _, f := range r.Findings {
		if f.ID == word {
			return f, nil
		}
		if strings.HasPrefix(f.ID, word) {
			found = append(found, f)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return Found{}, fmt.Errorf("No finding matching %s in the last audit. Run /security to see numbered findings.", word)
	}
	return Found{}, fmt.Errorf("Multiple findings start with %s. Specify its number or a longer ID.", word)
}

// reportPath returns the JSON cache path for a profile's security audit report.
func reportPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "security_audit.json")
}

// save writes the audit report to disk with mode 0600.
func save(cfg *config.Config, report Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(reportPath(cfg), data, 0o600); err != nil {
		return fmt.Errorf("Failed to save the security audit report: %w", err)
	}
	return nil
}

// load reads the profile's last persisted security audit report.
func load(cfg *config.Config) (Report, bool) {
	data, err := os.ReadFile(reportPath(cfg))
	if err != nil {
		return Report{}, false
	}
	var report Report
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF")), &report) != nil {
		return Report{}, false
	}
	return report, true
}

// toldPath returns the JSON path tracking when findings were last notified.
func toldPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "security_told.json")
}

// told loads the map of finding IDs to last notification timestamps.
func told(cfg *config.Config) map[string]time.Time {
	out := map[string]time.Time{}
	data, err := os.ReadFile(toldPath(cfg))
	if err != nil {
		return out
	}
	if json.Unmarshal(data, &out) != nil {
		return map[string]time.Time{}
	}
	return out
}

// tellingKept prunes old notification timestamps before since and persists the map.
func tellingKept(cfg *config.Config, times map[string]time.Time, since time.Time) error {
	for id, at := range times {
		if at.Before(since) {
			delete(times, id)
		}
	}
	data, err := json.Marshal(times)
	if err != nil {
		return err
	}
	return fsx.Write(toldPath(cfg), data, 0o600)
}
