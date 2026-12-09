package skills

import (
	"context"
	"path/filepath"

	"github.com/rs/zerolog/log"
)

// Source a trusted project's skills are scanned as
const projectSource = "project-local"

// Whether a trusted project's skill is held back: scanned as dangerous, or the scan failed, which holds it back too. Without a scanner
// the user's trust in the project is what lets its skills load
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
			log.Warn().Str("skill", dir).AnErr("err", err).Msg("skills: a project skill could not be scanned, so it is held back")
		}
		return true
	case verdict.Level == "dangerous":
		if s.registry.first("quarantined\x00" + dir) {
			log.Warn().Str("skill", dir).Str("reason", verdict.Reason).Msg("skills: a project skill scanned as dangerous is held back")
		}
		return true
	}
	return false
}

// The SKILL.md files of a trusted project that are not held back
func (s *Scope) unquarantined(files []string) []string {
	var out []string
	for _, skillMD := range files {
		if !s.quarantined(skillMD) {
			out = append(out, skillMD)
		}
	}
	return out
}
