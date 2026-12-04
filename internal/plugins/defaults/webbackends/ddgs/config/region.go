package config

import (
	"slices"
	"strings"

	"golang.org/x/text/language"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
)

// The region searches take when no other fits, the one the engines know best
const fallbackRegion = "us-en"

// Locale is the region searches take while Region is left empty: the country and language this computer is set to, as far as it tells
// them with no program run
var Locale = config.Fact("ddgs_region", func() any { return RegionOf(languages.Told()) })

// Regions DuckDuckGo names its own way, by the country and language a computer names them
var regionAliases = map[string]string{
	"gb-en": "uk-en", "jp-ja": "jp-jp", "kr-ko": "kr-kr", "tw-zh": "tw-tzh", "hk-zh": "hk-tzh", "si-sl": "sl-sl", "es-ca": "ct-ca",
	"us-es": "ue-es", "ad-ca": "ct-ca",
}

// Regions a language is searched in when the computer names no country of its own that has one
var regionOfLanguage = map[string]string{
	"en": "us-en", "ar": "xa-ar", "es": "es-es", "pt": "pt-pt", "fr": "fr-fr", "de": "de-de", "it": "it-it", "nl": "nl-nl", "zh": "cn-zh",
	"ja": "jp-jp", "ko": "kr-kr", "ca": "ct-ca", "sv": "se-sv", "da": "dk-da", "cs": "cz-cs", "el": "gr-el", "he": "il-he", "uk": "ua-uk",
	"vi": "vn-vi", "et": "ee-et", "sl": "sl-sl", "ms": "my-ms", "tl": "ph-tl", "nb": "no-no", "nn": "no-no", "no": "no-no",
}

// RegionOf returns the region of the list that fits a locale such as de_DE.UTF-8 or en-GB: the one of its country and language, otherwise
// the one its language is searched in, otherwise United States.
func RegionOf(locale string) string {
	// A POSIX locale carries its encoding after a dot and a modifier after an at sign
	locale, _, _ = strings.Cut(locale, ".")
	locale, _, _ = strings.Cut(locale, "@")
	tag, err := language.Parse(strings.ReplaceAll(strings.TrimSpace(locale), "_", "-"))
	if err != nil {
		return fallbackRegion
	}
	base, _ := tag.Base()
	spoken := base.String()
	listed := func(code string) bool {
		return slices.ContainsFunc(regions, func(region config.Option) bool { return region.Value == code })
	}
	if territory, confidence := tag.Region(); confidence == language.Exact {
		code := strings.ToLower(territory.String()) + "-" + spoken
		if alias, ok := regionAliases[code]; ok {
			code = alias
		}
		if listed(code) {
			return code
		}
	}
	if code := regionOfLanguage[spoken]; listed(code) {
		return code
	}
	if code := spoken + "-" + spoken; listed(code) {
		return code
	}
	return fallbackRegion
}
