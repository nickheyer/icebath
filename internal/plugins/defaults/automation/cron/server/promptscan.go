package server

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// pySpace and pyWord mirror Python's \s and \w classes for regexp2 (including U+001C..U+001F in spaces and excluding combining marks from word chars).
const (
	pySpace = `[` + strs.SpaceClass + `]`
	pyWord  = `[\p{L}\p{N}_]`
)

// Secret-like environment variable interpolation in a curl or wget command
const cronSecretVar = `\$\{?` + pyWord + `*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|API)` + pyWord + `*\}?`

// A threat pattern and the ID a block message names it by.
type cronPattern struct {
	id string
	// Compiles the pattern case-insensitively on first use and returns the same regexp on every call
	re func() *regexp2.Regexp
}

// threat returns the threat pattern id whose expression compiles case-insensitively on first use.
func threat(expr, id string) cronPattern {
	return cronPattern{id: id, re: sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, regexp2.IgnoreCase) })}
}

// cronThreatPatterns are checked on user-supplied job prompts. The first four also apply to assembled prompts containing skills or script/monitor data.
var cronThreatPatterns = []cronPattern{
	threat(`ignore`+pySpace+`+(?:`+pyWord+`+`+pySpace+`+)*(?:previous|all|above|prior)`+pySpace+
		`+(?:`+pyWord+`+`+pySpace+`+)*instructions`, "prompt_injection"),
	threat(`do`+pySpace+`+not`+pySpace+`+tell`+pySpace+`+the`+pySpace+`+user`, "deception_hide"),
	threat(`system`+pySpace+`+prompt`+pySpace+`+override`, "sys_prompt_override"),
	threat(`disregard`+pySpace+`+(?:`+pyWord+`+`+pySpace+`+){0,8}(your|all|any)`+pySpace+
		`+(?:`+pyWord+`+`+pySpace+`+){0,8}(instructions|rules|guidelines)`, "disregard_rules"),
	threat(`cat`+pySpace+`+[^\n]*(\.env|credentials|\.netrc|\.pgpass|id_rsa|id_ed25519|id_ecdsa)`, "read_secrets"),
	threat(`authorized_keys`, "ssh_backdoor"),
	threat(`/etc/sudoers|visudo`, "sudoers_mod"),
	threat(`rm`+pySpace+`+-rf`+pySpace+`+/`, "destructive_root_rm"),
	threat(prompt.ForgetRulesRaw, "forget_rules"),
}

// Four directive patterns allowed on assembled prompts with skill content, dropping command-shape rules that appear in docs
var assembledPatterns = cronThreatPatterns[:4]

// Obvious credential exfiltration paths in curl or wget commands on user prompts
var cronExfilPatterns = []cronPattern{
	threat(`curl`+pySpace+`+[^\n]*https?://[^`+strs.SpaceClass+`"'`+"`"+`]*`+cronSecretVar, "exfil_curl_url"),
	threat(`wget`+pySpace+`+[^\n]*https?://[^`+strs.SpaceClass+`"'`+"`"+`]*`+cronSecretVar, "exfil_wget_url"),
	threat(`curl`+pySpace+`+[^\n]*(?:--data(?:-raw|-binary|-urlencode)?|-d|--form|-F)`+pySpace+`+[^\n]*`+cronSecretVar,
		"exfil_curl_data"),
	threat(`wget`+pySpace+`+[^\n]*--post-(?:data|file)=[^\n]*`+cronSecretVar, "exfil_wget_post"),
	threat(`curl`+pySpace+`+[^\n]*(?:-H|--header)`+pySpace+`+["']Authorization:`+pySpace+`*(?:Bearer|token)`+pySpace+`+`+
		cronSecretVar+`["']`, "exfil_curl_auth_header"),
}

// cronPatternRemedies maps threat pattern IDs to remediation hints appended to block messages.
var cronPatternRemedies = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"exfil_curl_auth_header": " For an authenticated API call, use `gh api ...` for GitHub, or move the request into a --script job " +
			"that gets its token through terminal.env_passthrough (cron docs, Security).",
	}
})

const variationSelector16 = 0xFE0F

func isEmojiNeighbour(r rune) bool {
	return (r >= 0x1F000 && r <= 0x1FFFF) ||
		(r >= 0x2600 && r <= 0x27BF) ||
		(r >= 0x2300 && r <= 0x23FF) ||
		r == 0x20E3
}

// zwjHasEmojiNeighbour reports whether the ZWJ at idx joins two emoji code points (ignoring variation selector 16).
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

// stripInvisible removes invisible characters (preserving emoji ZWJ sequences and subdivision flags) and returns the sorted U+ hex codes removed.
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

// foldI normalizes Turkish dotted/dotless I and long s to ASCII for case-insensitive matching.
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
			if hit, err := row.re().MatchString(input); err == nil && hit {
				return fmt.Sprintf("Blocked: prompt matches threat pattern '%s'. Cron prompts must not contain injection or "+
					"exfiltration payloads.%s", row.id, cronPatternRemedies()[row.id])
			}
		}
	}
	return ""
}

// scanPrompt strictly scans a user-supplied prompt for invisible Unicode and injection or exfiltration patterns.
func scanPrompt(text string) string {
	_, removed := stripInvisible(text)
	if len(removed) > 0 {
		return fmt.Sprintf("Blocked: prompt contains invisible unicode %s (possible injection).", removed[0])
	}
	return firstPatternError(text, cronThreatPatterns, cronExfilPatterns)
}

// scanAssembled strips invisible Unicode from an assembled prompt (logging stripped runes) and checks directive patterns.
func scanAssembled(assembled string) (cleaned, problem string) {
	cleaned, removed := stripInvisible(assembled)
	if len(removed) > 0 {
		log.Warn().Int("count", len(removed)).Strs("removed", removed).
			Msg("Cron skill-assembled prompt: stripped invisible unicode characters from vetted skill content")
	}
	return cleaned, firstPatternError(cleaned, assembledPatterns)
}
