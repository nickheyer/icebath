package config

import (
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/language"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/languages"
)

// fallbackRegion is the default search region when no locale matches.
const fallbackRegion = "us-en"

// Locale registers the fact holding the default search region, derived from the system locale for when Region is unset, and returns the
// key of that fact. Register reads it while declaring the settings.
func Locale() string {
	return config.Fact("ddgs_region", func() any { return RegionOf(languages.Told()) })
}

// regionAliases maps standard locale codes to DuckDuckGo region codes, built on first use.
var regionAliases = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"gb-en": "uk-en", "jp-ja": "jp-jp", "kr-ko": "kr-kr", "tw-zh": "tw-tzh", "hk-zh": "hk-tzh", "si-sl": "sl-sl", "es-ca": "ct-ca",
		"us-es": "ue-es", "ad-ca": "ct-ca",
	}
})

// regionOfLanguage maps language codes without a country to default DuckDuckGo region codes, built on first use.
var regionOfLanguage = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"en": "us-en", "ar": "xa-ar", "es": "es-es", "pt": "pt-pt", "fr": "fr-fr", "de": "de-de", "it": "it-it", "nl": "nl-nl", "zh": "cn-zh",
		"ja": "jp-jp", "ko": "kr-kr", "ca": "ct-ca", "sv": "se-sv", "da": "dk-da", "cs": "cz-cs", "el": "gr-el", "he": "il-he", "uk": "ua-uk",
		"vi": "vn-vi", "et": "ee-et", "sl": "sl-sl", "ms": "my-ms", "tl": "ph-tl", "nb": "no-no", "nn": "no-no", "no": "no-no",
	}
})

// RegionOf returns the DuckDuckGo region code matching locale (such as de_DE.UTF-8 or en-GB), falling back to the language default or us-en.
func RegionOf(locale string) string {
	// Strip encoding (.UTF-8) and modifier (@euro) from POSIX locale strings.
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
		if alias, ok := regionAliases()[code]; ok {
			code = alias
		}
		if listed(code) {
			return code
		}
	}
	if code := regionOfLanguage()[spoken]; listed(code) {
		return code
	}
	if code := spoken + "-" + spoken; listed(code) {
		return code
	}
	return fallbackRegion
}
