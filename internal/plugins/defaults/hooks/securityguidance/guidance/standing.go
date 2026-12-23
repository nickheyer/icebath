package guidance

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Standing is what one built-in pattern does in a profile.
type Standing struct {
	Rule
	// On is true when the pattern is switched on for the profile.
	On bool
	// Active is true when the pattern checks writes: security guidance is on for the profile, the pattern is on and it compiled.
	Active bool
	// Writes the pattern warned about and refused since the server started, in the profile.
	Warned, Refused int
	// Error from compiling the pattern, empty when it compiled.
	Broken string
}

// Standings returns what every built-in pattern does in cfg's profile, in the order of Rules.
func (g *Guidance) Standings(cfg *config.Config) []Standing {
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	counts := g.Counts(cfg.Profile())
	broken := g.Broken()
	on := On(cfg)
	out := make([]Standing, len(Rules))
	for i, rule := range Rules {
		s := Standing{Rule: rule, On: !slices.Contains(off, rule.Name), Warned: counts[[2]string{rule.Name, Warned}],
			Refused: counts[[2]string{rule.Name, Refused}], Broken: broken[rule.Name]}
		s.Active = on && s.On && s.Broken == ""
		out[i] = s
	}
	return out
}

// Standing returns what the built-in pattern named name does in cfg's profile, matched without regard to letter case.
func (g *Guidance) Standing(cfg *config.Config, name string) (Standing, bool) {
	rule, ok := Find(name)
	if !ok {
		return Standing{}, false
	}
	for _, s := range g.Standings(cfg) {
		if s.Name == rule.Name {
			return s, true
		}
	}
	return Standing{}, false
}

// State is the short state shown beside the pattern: "Pattern failed to compile", the number of matches such as "3 matches", or
// "No matches".
func (s Standing) State() string {
	switch {
	case s.Broken != "":
		return "Pattern failed to compile"
	case s.Warned+s.Refused > 0:
		return strs.Count(s.Warned+s.Refused, "match")
	}
	return "No matches"
}

// Tally is a sentence with the counts since the server started, such as "Since the server started: warned 2, refused 1.", or empty
// with no matches.
func (s Standing) Tally() string {
	if s.Warned == 0 && s.Refused == 0 {
		return ""
	}
	return "Since the server started: warned " + strs.Number(float64(s.Warned)) + ", refused " + strs.Number(float64(s.Refused)) + "."
}

// Counted returns the number of patterns among standings that check writes, and the names of those switched off.
func Counted(standings []Standing) (active int, off []string) {
	for _, s := range standings {
		if s.Active {
			active++
		}
		if !s.On {
			off = append(off, s.Name)
		}
	}
	return active, off
}
