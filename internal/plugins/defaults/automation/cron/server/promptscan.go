package server

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Python's \s and \w spelled out for regexp2, whose \s leaves out U+001C..U+001F and whose \w includes combining marks and excludes
// non-digit numbers
const (
	pySpace = `[` + strs.SpaceClass + `]`
	pyWord  = `[\p{L}\p{N}_]`
)

// Secret-like environment variable interpolation in a curl or wget command
const cronSecretVar = `\$\{?` + pyWord + `*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|API)` + pyWord + `*\}?`

type cronPattern struct {
	id string
	re *regexp2.Regexp
}

func compileCronPattern(expr, id string) cronPattern {
	return cronPattern{id: id, re: regexp2.MustCompile(expr, regexp2.IgnoreCase)}
}

// Strict patterns checked on user-supplied job prompts. The first four also run on assembled prompts that carry skill bodies or
// runtime script/monitor data, where command-shape prose is expected and vetted separately
var cronThreatPatterns = []cronPattern{
	compileCronPattern(`ignore`+pySpace+`+(?:`+pyWord+`+`+pySpace+`+)*(?:previous|all|above|prior)`+pySpace+
		`+(?:`+pyWord+`+`+pySpace+`+)*instructions`, "prompt_injection"),
	compileCronPattern(`do`+pySpace+`+not`+pySpace+`+tell`+pySpace+`+the`+pySpace+`+user`, "deception_hide"),
	compileCronPattern(`system`+pySpace+`+prompt`+pySpace+`+override`, "sys_prompt_override"),
	compileCronPattern(`disregard`+pySpace+`+(?:`+pyWord+`+`+pySpace+`+){0,8}(your|all|any)`+pySpace+
		`+(?:`+pyWord+`+`+pySpace+`+){0,8}(instructions|rules|guidelines)`, "disregard_rules"),
	compileCronPattern(`cat`+pySpace+`+[^\n]*(\.env|credentials|\.netrc|\.pgpass|id_rsa|id_ed25519|id_ecdsa)`, "read_secrets"),
	compileCronPattern(`authorized_keys`, "ssh_backdoor"),
	compileCronPattern(`/etc/sudoers|visudo`, "sudoers_mod"),
	compileCronPattern(`rm`+pySpace+`+-rf`+pySpace+`+/`, "destructive_root_rm"),
	compileCronPattern(prompt.ForgetRulesRaw, "forget_rules"),
}

// Four directive patterns allowed on assembled prompts with skill content, dropping command-shape rules that appear in docs
var assembledPatterns = cronThreatPatterns[:4]

// Obvious credential exfiltration paths in curl or wget commands on user prompts
var cronExfilPatterns = []cronPattern{
	compileCronPattern(`curl`+pySpace+`+[^\n]*https?://[^`+strs.SpaceClass+`"'`+"`"+`]*`+cronSecretVar, "exfil_curl_url"),
	compileCronPattern(`wget`+pySpace+`+[^\n]*https?://[^`+strs.SpaceClass+`"'`+"`"+`]*`+cronSecretVar, "exfil_wget_url"),
	compileCronPattern(`curl`+pySpace+`+[^\n]*(?:--data(?:-raw|-binary|-urlencode)?|-d|--form|-F)`+pySpace+`+[^\n]*`+cronSecretVar,
		"exfil_curl_data"),
	compileCronPattern(`wget`+pySpace+`+[^\n]*--post-(?:data|file)=[^\n]*`+cronSecretVar, "exfil_wget_post"),
	compileCronPattern(`curl`+pySpace+`+[^\n]*(?:-H|--header)`+pySpace+`+["']Authorization:`+pySpace+`*(?:Bearer|token)`+pySpace+`+`+
		cronSecretVar+`["']`, "exfil_curl_auth_header"),
}

// Guidance appended to the refusal message by pattern id
var cronPatternRemedies = map[string]string{
	"exfil_curl_auth_header": " For an authenticated API call, use `gh api ...` for GitHub, or move the request into a --script job " +
		"that gets its token through terminal.env_passthrough (cron docs, Security).",
}

const variationSelector16 = 0xFE0F

func isEmojiNeighbour(r rune) bool {
	return (r >= 0x1F000 && r <= 0x1FFFF) ||
		(r >= 0x2600 && r <= 0x27BF) ||
		(r >= 0x2300 && r <= 0x23FF) ||
		r == 0x20E3
}

// Whether the zero-width joiner at idx sits between emoji code points (skipping variation selector 16)
func zwjHasEmojiNeighbour(runes []rune, idx int) bool {
	left := idx - 1
	for left >= 0 && runes[left] == variationSelector16 {
		left--
	}
	right := idx + 1
	for right < len(runes) && runes[right] == variationSelector16 {
		right++
	}
	if left < 0 || right >= len(runes) {
		return false
	}
	return isEmojiNeighbour(runes[left]) && isEmojiNeighbour(runes[right])
}

// Text with invisible characters removed, keeping ZWJ inside emoji sequences and subdivision-flag tag characters, alongside the sorted
// U+ hex labels of characters stripped
func stripInvisible(text string) (string, []string) {
	if text == "" {
		return text, nil
	}
	runes := []rune(text)
	var flagTags map[int]bool
	if spans := prompt.FlagSpans(text); len(spans) > 0 {
		flagTags = map[int]bool{}
		for _, span := range spans {
			for i := span[0] + 1; i < span[1]; i++ {
				flagTags[i] = true
			}
		}
	}
	seen := map[string]bool{}
	cleaned := make([]rune, 0, len(runes))
	for idx, r := range runes {
		if flagTags[idx] {
			cleaned = append(cleaned, r)
			continue
		}
		if prompt.Invisible(r) && !(r == '\u200d' && zwjHasEmojiNeighbour(runes, idx)) {
			seen[fmt.Sprintf("U+%04X", r)] = true
			continue
		}
		cleaned = append(cleaned, r)
	}
	if len(seen) == 0 {
		return text, nil
	}
	return string(cleaned), slices.Sorted(maps.Keys(seen))
}

// Folds dotted capital I (U+0130) and dotless i (U+0131) to ASCII i, and long s (U+017F) to ASCII s, so regexp2 IgnoreCase matches them
// like Python's IGNORECASE
func foldI(text string) string {
	if !strings.ContainsAny(text, "\u0130\u0131\u017f") {
		return text
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case 0x130, 0x131:
			return 'i'
		case 0x17f:
			return 's'
		}
		return r
	}, text)
}

func firstPatternError(text string, sets ...[]cronPattern) string {
	folded := foldI(text)
	var masked string
	hasMasked := false
	for _, set := range sets {
		for _, row := range set {
			input := folded
			if row.id == "forget_rules" {
				if !hasMasked {
					masked = prompt.MaskNegatedForget(folded)
					hasMasked = true
				}
				input = masked
			}
			if hit, err := row.re.MatchString(input); err == nil && hit {
				return fmt.Sprintf("Blocked: prompt matches threat pattern '%s'. Cron prompts must not contain injection or "+
					"exfiltration payloads.%s", row.id, cronPatternRemedies[row.id])
			}
		}
	}
	return ""
}

// Strict scan of a user-supplied prompt, blocking invisible unicode (except emoji ZWJ and subdivision flags) and injection or exfiltration
// patterns. Empty when allowed
func scanPrompt(text string) string {
	_, removed := stripInvisible(text)
	if len(removed) > 0 {
		return fmt.Sprintf("Blocked: prompt contains invisible unicode %s (possible injection).", removed[0])
	}
	return firstPatternError(text, cronThreatPatterns, cronExfilPatterns)
}

// Loose scan of an assembled prompt carrying skill bodies or runtime data: invisible unicode is stripped and logged rather than blocked,
// and only the four unambiguous directive patterns are checked. Returns the cleaned prompt and any block message
func scanAssembled(assembled string) (cleaned, problem string) {
	cleaned, removed := stripInvisible(assembled)
	if len(removed) > 0 {
		log.Warn().Int("count", len(removed)).Strs("removed", removed).
			Msg("Cron skill-assembled prompt: stripped invisible unicode characters from vetted skill content")
	}
	return cleaned, firstPatternError(cleaned, assembledPatterns)
}
