package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Binary name searched on PATH for advisory checks.
	evaluator = "skillevaluator"
	// tier1Checks lists deterministic checks executed at install without API keys.
	tier1Checks = "pii,unicode,lint,license,security"
	// Maximum execution time for a single evaluator run.
	tier1Timeout = 120 * time.Second
)

// secretChecks lists check names indicating potentially exposed credentials.
var secretChecks = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"database_credentials": true, "hardcoded_secrets": true, "jwt_tokens": true, "webhook_urls": true,
		"aws_identifiers": true, "github_tokens": true, "private_keys": true}
})

// tier1Finding stores a single SkillEvaluator diagnostic displayed during install.
type tier1Finding struct {
	check, validator, severity, message, file string
	line                                      int64
}

func (f tier1Finding) secret() bool { return secretChecks()[f.check] }

// location formats the finding as file:line, file alone, or "?" when unavailable.
func (f tier1Finding) location() string {
	switch {
	case f.file != "" && f.line != 0:
		return f.file + ":" + strconv.FormatInt(f.line, 10)
	case f.file != "":
		return f.file
	}
	return "?"
}

// tier1Report stores parsed findings and incomplete validator names from one run.
type tier1Report struct {
	findings []tier1Finding
	// Validators that did not complete.
	incomplete []string
}

// ordered returns findings sorted with potential credential findings first.
func (r tier1Report) ordered() []tier1Finding {
	secrets := slices.DeleteFunc(slices.Clone(r.findings), func(f tier1Finding) bool { return !f.secret() })
	return append(secrets, slices.DeleteFunc(slices.Clone(r.findings), tier1Finding.secret)...)
}

// tier1 runs deterministic SkillEvaluator checks on dir inside a temporary scratch directory.
// It returns available=false when the tool is missing or fails to produce a report,
// and an error only when the generated report contains invalid UTF-8.
func tier1(ctx context.Context, dir, scratch string, env map[string]string) (tier1Report, bool, string, error) {
	path, _ := terminal.PathKey(env)
	program := packages.Which(evaluator, env[path])
	if program == "" {
		return tier1Report{}, false, "scanner not on PATH", nil
	}
	out, err := os.MkdirTemp(scratch, "se-tier1-")
	if err != nil {
		return tier1Report{}, false, "", err
	}
	defer os.RemoveAll(out)
	_, err = terminal.Capture(ctx, []string{program, "validate", dir, "--checks", tier1Checks, "--no-dedup", "-r", "json", "-o", out}, tier1Timeout,
		proc.Environ(env))
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		return tier1Report{}, false, fmt.Sprintf("scan timed out after %ds", int(tier1Timeout.Seconds())), nil
	case err != nil:
		return tier1Report{}, false, fmt.Sprintf("scanner failed to launch: %v", err), nil
	}
	reports, _ := filepath.Glob(filepath.Join(out, "skillevaluator-output-*.json"))
	if len(reports) == 0 {
		return tier1Report{}, false, "scanner did not produce a JSON report", nil
	}
	slices.Sort(reports)
	data, err := os.ReadFile(reports[len(reports)-1])
	if err != nil {
		return tier1Report{}, false, fmt.Sprintf("unparseable report: %v", err), nil
	}
	data = bytes.TrimPrefix(data, []byte("\uFEFF"))
	if !utf8.Valid(data) {
		return tier1Report{}, false, "", errors.New("SkillEvaluator report is not valid UTF-8")
	}
	var doc struct {
		Results []struct {
			Validator *string `json:"validator"`
			Status    any     `json:"status"`
			Passed    *bool   `json:"passed"`
			Findings  []any   `json:"findings"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return tier1Report{}, false, fmt.Sprintf("unparseable report: %v", err), nil
	}
	var report tier1Report
	for _, result := range doc.Results {
		validator := "unknown"
		if result.Validator != nil {
			validator = *result.Validator
		}
		if strings.ToLower(fmt.Sprint(result.Status)) == "incomplete" {
			report.incomplete = append(report.incomplete, validator)
		}
		for _, raw := range result.Findings {
			f, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			text := func(key string) string {
				if v, ok := f[key]; ok && v != nil {
					return fmt.Sprint(v)
				}
				return ""
			}
			line, _ := f["line_number"].(float64)
			severity := strings.ToLower(text("severity"))
			if _, ok := f["severity"]; !ok || f["severity"] == nil {
				severity = "info"
			}
			report.findings = append(report.findings, tier1Finding{check: text("check_name"), validator: validator, severity: severity,
				message: text("message"), file: text("file_path"), line: int64(line)})
		}
	}
	return report, true, "", nil
}

// text formats the advisory report for terminal display with possible secrets first.
func (r tier1Report) text() string {
	var lines []string
	if len(r.findings) == 0 {
		if len(r.incomplete) > 0 {
			lines = append(lines, "Advisory check found no issues in completed checks.")
		} else {
			lines = append(lines, "Advisory check found no issues.")
		}
	} else {
		lines = append(lines, fmt.Sprintf("Advisory check found %s. Review these warnings before relying on this skill.", strs.Count(len(r.findings), "item")))
		shown := r.ordered()
		for _, f := range shown {
			label := strs.Capital(f.severity) + " risk"
			if f.secret() {
				label = "Possible secret"
			}
			lines = append(lines, fmt.Sprintf("  %s at %s: %s", label, f.location(), f.message))
		}
	}
	if len(r.incomplete) > 0 {
		lines = append(lines, fmt.Sprintf("  Incomplete checks (skipped or failed): %s.", strings.Join(r.incomplete, ", ")))
	}
	return strings.Join(lines, "\n")
}

// advise prints the non-blocking advisory SkillEvaluator report for a quarantined skill when enabled.
func (r *run) advise(ctx context.Context, dir string) {
	if !r.cfg.GetBool(skillsconfig.Tier1Advisory) {
		return
	}
	report, available, _, err := tier1(ctx, dir, r.dir(), r.environ())
	if err != nil || !available {
		return
	}
	text := report.text()
	if len(report.findings) == 0 {
		r.line(Detail, text)
		return
	}
	tone := Warn
	secrets := slices.ContainsFunc(report.findings, tier1Finding.secret)
	if secrets {
		tone = Bad
	}
	// The summary line carries the report's tone, and the individual findings follow as one plain line.
	r.line(Heading, "Advisory check")
	found, findings, _ := strings.Cut(text, "\n")
	r.line(tone, found)
	if findings != "" {
		r.line(Plain, findings)
	}
	if secrets {
		r.line(Bad, "Lines above may contain secrets. Review them before using this skill.")
	}
}
