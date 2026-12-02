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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What one audit of a profile found, as every icebath reads it from the profile's folder
type Report struct {
	Profile string    `json:"profile"`
	At      time.Time `json:"at"`
	// Every check, in the order they were registered, those left out with why
	Checks []Ran `json:"checks"`
	// What the checks found, the standing ones most serious first, then the dismissed ones
	Findings []Found `json:"findings"`
}

// One check as an audit ran it
type Ran struct {
	Name   string `json:"name"`
	Title  string `json:"title"`
	Global bool   `json:"global,omitempty"`
	Online bool   `json:"online,omitempty"`
	// What it said it looked at, such as how many packages it asked about
	Looked string `json:"looked,omitempty"`
	// Why it could not look, and why it was left out; both empty for a check that looked
	Failure string `json:"failure,omitempty"`
	Skipped string `json:"skipped,omitempty"`
	// How many things it found
	Findings int `json:"findings"`
}

// One finding as a report keeps it
type Found struct {
	// Name of the check and the key of the finding, a slash between them, the way the person names it to dismiss or repair it
	ID         string   `json:"id"`
	Check      string   `json:"check"`
	CheckTitle string   `json:"check_title"`
	Key        string   `json:"key,omitempty"`
	Severity   Severity `json:"severity"`
	Title      string   `json:"title"`
	About      string   `json:"about,omitempty"`
	Fix        string   `json:"fix,omitempty"`
	// What a repair of it does, empty when only the person can put it right
	Repairs string `json:"repairs,omitempty"`
	// The person looked at it and chose to keep it: it is listed, and counts for nothing
	Dismissed bool `json:"dismissed,omitempty"`
	// Its check looks at this computer or at what every profile shares
	Global bool `json:"global,omitempty"`
}

// Puts the findings in the order a person reads them: those that stand first, most serious first, then by check and key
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

// Findings that stand: those nobody dismissed
func (r Report) Standing() []Found {
	return slices.DeleteFunc(slices.Clone(r.Findings), func(f Found) bool { return f.Dismissed })
}

// How many findings stand at each severity, by severity
func (r Report) Counts() map[Severity]int {
	out := map[Severity]int{}
	for _, found := range r.Standing() {
		out[found.Severity]++
	}
	return out
}

// Whether a finding that stands is at least as serious as the threshold, which programs read as the audit failing
func (r Report) Failed(threshold Severity) bool {
	return slices.ContainsFunc(r.Standing(), func(f Found) bool { return f.Severity >= threshold })
}

// The finding a person names: its number in the report as listed, its id, or the start of one id alone; a sentence saying why when none
// or several are
func (r Report) Find(word string) (Found, error) {
	word = strings.TrimSpace(word)
	if n, err := strconv.Atoi(strings.TrimPrefix(word, "#")); err == nil {
		if n < 1 || n > len(r.Findings) {
			return Found{}, fmt.Errorf("The report lists %d findings, so there is no finding %d.", len(r.Findings), n)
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
		return Found{}, fmt.Errorf("No finding of the last audit is %s. Type /security to see them with their numbers.", word)
	}
	return Found{}, fmt.Errorf("More than one finding starts with %s. Give its number or more of its id.", word)
}

// File the report of the last audit of a profile is kept in
func reportPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "security_audit.json")
}

// Keeps the report in the profile's folder, only its user reading it
func save(cfg *config.Config, report Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(reportPath(cfg), data, 0o600); err != nil {
		return fmt.Errorf("The report of the audit could not be kept: %w.", err)
	}
	return nil
}

// The report kept of the profile's last audit; false when there is none or it does not read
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

// File of when the person on a profile was last told of each finding
func toldPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "security_told.json")
}

// When the person on the profile was last told of each finding, by its id; none when nothing was told or the file does not read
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

// Keeps when the person on the profile was told of each finding, those not told within the last while dropped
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
