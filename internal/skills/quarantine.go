package skills

import (
	"context"
	"path/filepath"

	"github.com/rs/zerolog/log"
)

// projectSource is the scan source identifier for project-local skills.
const projectSource = "project-local"

// quarantined reports whether a trusted project skill is blocked by a dangerous verdict or scan failure.
func (s *Scope) quarantined(skillMD string) bool {
	scanner, ok := capability[Scanner](s.registry)
	if !ok {
		return false
	}
	dir := filepath.Dir(skillMD)
	verdict, err := scanner.Scan(context.Background(), s.Config, ScanRequest{Dir: dir, Source: projectSource, Skill: true})
	switch {
	case err != nil:
		if s.registry.first("scan failed\x00" + dir) {
			log.Warn().Str("skill", dir).AnErr("err", err).Msg("skills: project skill scan failed, quarantining skill")
		}
		return true
	case verdict.Level == "dangerous":
		if s.registry.first("quarantined\x00" + dir) {
			log.Warn().Str("skill", dir).Str("reason", verdict.Reason).Msg("skills: dangerous project skill quarantined")
		}
		return true
	}
	return false
}

// unquarantined filters files to project skills that pass the security scan.
func (s *Scope) unquarantined(files []string) []string {
	var out []string
	for _, skillMD := range files {
		if !s.quarantined(skillMD) {
			out = append(out, skillMD)
		}
	}
	return out
}
