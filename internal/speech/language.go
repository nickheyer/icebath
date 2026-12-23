package speech

import (
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// languageAliases maps Chinese script names to their ISO 639-1 code.
var languageAliases = sync.OnceValue(func() map[string]string {
	return map[string]string{"繁體中文": "zh", "繁体中文": "zh", "简体中文": "zh", "簡體中文": "zh"}
})

// longCodes lists three-letter language codes accepted by local engines.
var longCodes = setOf("haw", "yue")

// fold is the Unicode case folding caser, which is stateless and safe to share.
var fold = sync.OnceValue(func() cases.Caser { return cases.Fold() })

// setOf returns an accessor that builds the lookup set of items on first use and returns the same set on every call.
func setOf(items ...string) func() map[string]bool {
	return sync.OnceValue(func() map[string]bool { return strs.Set(items...) })
}

// LanguageCode normalizes a language hint (such as en-US) for local engines,
// returning empty with a warning if invalid or unsupported.
func LanguageCode(language string, supported []string) string {
	raw := strings.TrimSpace(language)
	if raw == "" {
		return ""
	}
	candidate, aliased := languageAliases()[raw]
	if !aliased {
		candidate = strings.SplitN(strings.ReplaceAll(fold().String(raw), "_", "-"), "-", 2)[0]
	}
	letters := candidate != "" && !strings.ContainsFunc(candidate, func(r rune) bool { return r >= utf8.RuneSelf || !unicode.IsLetter(r) })
	if !letters || utf8.RuneCountInString(candidate) != 2 && !longCodes()[candidate] {
		log.Warn().Msgf("Local STT language %q is not a language code, using fallback", raw)
		return ""
	}
	if supported != nil && !slices.ContainsFunc(supported, func(code string) bool { return fold().String(code) == candidate }) {
		log.Warn().Msgf("Local STT language %q is unsupported, using fallback", raw)
		return ""
	}
	return candidate
}
