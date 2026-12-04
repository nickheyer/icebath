package lang

import (
	"slices"
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// A language: its id, what it calls itself, what English calls it (which the model is told) and whether it is written right to left
type Known struct {
	ID      string
	Endonym string
	English string
	RTL     bool
}

// The languages icebath ships catalogs for, English first
var bundled = []Known{
	{"en", "English", "English", false},
	{"af", "Afrikaans", "Afrikaans", false},
	{"ar", "العربية", "Arabic", true},
	{"de", "Deutsch", "German", false},
	{"es", "Español", "Spanish", false},
	{"fr", "Français", "French", false},
	{"ga", "Gaeilge", "Irish", false},
	{"hu", "Magyar", "Hungarian", false},
	{"it", "Italiano", "Italian", false},
	{"ja", "日本語", "Japanese", false},
	{"ko", "한국어", "Korean", false},
	{"pt", "Português", "Portuguese", false},
	{"ru", "Русский", "Russian", false},
	{"tr", "Türkçe", "Turkish", false},
	{"uk", "Українська", "Ukrainian", false},
	{"zh", "简体中文", "Simplified Chinese", false},
	{"zh-hant", "繁體中文", "Traditional Chinese", false},
}

// The languages icebath ships catalogs for, English first: English is said at the sites, the sixteen others from bundled catalogs
func Bundled() []Known { return slices.Clone(bundled) }

// The language of the id, as a bundled one names it, otherwise what the language data of the program knows of it. false for an id that
// names no language
func Describe(id string) (Known, bool) {
	if i := slices.IndexFunc(bundled, func(k Known) bool { return k.ID == id }); i >= 0 {
		return bundled[i], true
	}
	tag, err := language.Parse(id)
	if err != nil {
		return Known{ID: id, Endonym: id, English: id}, false
	}
	known := Known{ID: id, Endonym: display.Self.Name(tag), English: display.English.Languages().Name(tag)}
	if known.Endonym == "" {
		known.Endonym = id
	}
	if known.English == "" {
		known.English = id
	}
	known.RTL = rightToLeft(tag)
	return known, true
}

// Whether the script of the language is written right to left
func rightToLeft(tag language.Tag) bool {
	script, _ := tag.Script()
	switch script.String() {
	case "Arab", "Hebr", "Thaa", "Syrc", "Nkoo", "Adlm", "Rohg", "Mand", "Samr":
		return true
	}
	return false
}

// Other ways people write the ids, by name in English and in the language, and the regional tags that mean one of them
var aliases = map[string]string{
	"english": "en", "en-us": "en", "en-gb": "en",
	"chinese": "zh", "mandarin": "zh", "zh-cn": "zh", "zh-hans": "zh", "zh-sg": "zh", "zh-hans-cn": "zh", "简体中文": "zh", "中文": "zh",
	"traditional-chinese": "zh-hant", "zh-tw": "zh-hant", "zh-hk": "zh-hant", "zh-mo": "zh-hant", "zh-hant-tw": "zh-hant",
	"zh-hant-hk": "zh-hant", "繁體中文": "zh-hant",
	"japanese": "ja", "jp": "ja", "ja-jp": "ja", "日本語": "ja",
	"german": "de", "deutsch": "de", "de-de": "de", "de-at": "de", "de-ch": "de",
	"spanish": "es", "español": "es", "espanol": "es", "es-es": "es", "es-mx": "es", "es-ar": "es",
	"french": "fr", "français": "fr", "francais": "fr", "fr-fr": "fr", "fr-be": "fr", "fr-ca": "fr", "fr-ch": "fr",
	"ukrainian": "uk", "українська": "uk", "uk-ua": "uk", "ua": "uk",
	"turkish": "tr", "türkçe": "tr", "turkce": "tr", "tr-tr": "tr",
	"afrikaans": "af", "af-za": "af",
	"korean": "ko", "한국어": "ko", "ko-kr": "ko",
	"italian": "it", "italiano": "it", "it-it": "it", "it-ch": "it",
	"irish": "ga", "gaeilge": "ga", "ga-ie": "ga",
	"portuguese": "pt", "português": "pt", "portugues": "pt", "pt-pt": "pt", "pt-br": "pt", "brazilian": "pt", "brasileiro": "pt",
	"russian": "ru", "русский": "ru", "ru-ru": "ru",
	"hungarian": "hu", "magyar": "hu", "hu-hu": "hu",
	"arabic": "ar", "العربية": "ar", "ar-sa": "ar", "ar-eg": "ar", "ar-ae": "ar", "ar-ma": "ar", "ar-dz": "ar",
}

// Id as it is compared: lower case, trimmed, underscores as dashes, without the encoding or the modifier a locale names
func Normalize(value string) string {
	value = strings.TrimSpace(value)
	if cut := strings.IndexAny(value, ".@"); cut >= 0 {
		value = value[:cut]
	}
	return strings.ReplaceAll(strings.ToLower(value), "_", "-")
}

// The language a value stands for among those have holds: an id, a name of a language, a regional tag or a locale such as pt_BR.UTF-8,
// a regional tag standing for its base and a tag of Traditional Chinese for zh-hant. False when it stands for none of them
func Resolve(value string, have func(id string) bool) (string, bool) {
	key := Normalize(value)
	if key == "" || key == "c" || key == "posix" {
		return "", false
	}
	if have(key) {
		return key, true
	}
	if id, ok := aliases[key]; ok && have(id) {
		return id, true
	}
	tag, err := language.Parse(key)
	if err != nil {
		return "", false
	}
	base, _ := tag.Base()
	script, _ := tag.Script()
	region, _ := tag.Region()
	if base.String() == "zh" && (script.String() == "Hant" || slices.Contains([]string{"TW", "HK", "MO"}, region.String())) && have("zh-hant") {
		return "zh-hant", true
	}
	for parts := strings.Split(key, "-"); len(parts) > 1; parts = parts[:len(parts)-1] {
		if id := strings.Join(parts[:len(parts)-1], "-"); have(id) {
			return id, true
		}
	}
	if have(base.String()) {
		return base.String(), true
	}
	return "", false
}

// Ids the words of the language are looked for under, the language first and then each shorter tag it falls back to; Traditional
// Chinese never falls to Simplified
func Fallbacks(id string) []string {
	out := []string{id}
	if id == "zh-hant" || strings.HasPrefix(id, "zh-hant-") {
		if id != "zh-hant" {
			out = append(out, "zh-hant")
		}
		return out
	}
	for parts := strings.Split(id, "-"); len(parts) > 1; parts = parts[:len(parts)-1] {
		out = append(out, strings.Join(parts[:len(parts)-1], "-"))
	}
	return out
}

// Whether the value can be the id of a language: a tag the language data of the program reads
func Valid(value string) bool {
	_, err := language.Parse(Normalize(value))
	return err == nil && Normalize(value) != ""
}

// Tag of the id for the language data of the program
func tagOf(id string) language.Tag {
	if id == "zh-hant" {
		return language.TraditionalChinese
	}
	if tag, err := language.Parse(id); err == nil {
		return tag
	}
	return language.English
}
