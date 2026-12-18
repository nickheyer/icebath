package toolsearch

import (
	"strings"
	"sync"
)

// Special-case words handled directly before applying Porter2 rules, built on first use.
var stemExceptions = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"skis": "ski", "skies": "sky", "dying": "die", "lying": "lie", "tying": "tie",
		"idly": "idl", "gently": "gentl", "ugly": "ugli", "early": "earli", "only": "onli",
		"singly": "singl", "sky": "sky", "news": "news", "howe": "howe", "atlas": "atlas",
		"cosmos": "cosmos", "bias": "bias", "andes": "andes",
	}
})

// stemExceptionAfter1a reports whether w is returned unchanged after Step 1a.
func stemExceptionAfter1a(w string) bool {
	switch w {
	case "inning", "outing", "canning", "herring", "earring", "proceed", "exceed", "succeed":
		return true
	}
	return false
}

var stemDoubles = []string{"bb", "dd", "ff", "gg", "mm", "nn", "pp", "rr", "tt"}

// Valid preceding characters for stripping a trailing "li" in Step 2.
const stemLiEndings = "cdeghkmnrt"

// Maximum cached stems before resetting the memo map.
const stemMemo = 16384

// stems memoizes Porter2 stems under stemsMu. The map is made on the first write.
var (
	stemsMu sync.Mutex
	stems   map[string]string
)

// Stem returns the cached Porter2 stem of a lowercase token.
func Stem(token string) string {
	stemsMu.Lock()
	if stem, ok := stems[token]; ok {
		stemsMu.Unlock()
		return stem
	}
	stemsMu.Unlock()
	stem := porter2(token)
	stemsMu.Lock()
	if stems == nil || len(stems) >= stemMemo {
		stems = map[string]string{}
	}
	stems[token] = stem
	stemsMu.Unlock()
	return stem
}

func stemVowel(b byte) bool {
	switch b {
	case 'a', 'e', 'i', 'o', 'u', 'y':
		return true
	}
	return false
}

// stemRegion returns the start index of the region after the first vowel followed by a non-vowel, starting at from.
func stemRegion(w string, from int) int {
	for i := from; i+1 < len(w); i++ {
		if stemVowel(w[i]) && !stemVowel(w[i+1]) {
			return i + 2
		}
	}
	return len(w)
}

// stemShortSyllable reports whether w ends in a short syllable.
func stemShortSyllable(w string) bool {
	n := len(w)
	if n == 2 {
		return stemVowel(w[0]) && !stemVowel(w[1])
	}
	if n < 3 {
		return false
	}
	c := w[n-1]
	if stemVowel(c) || c == 'w' || c == 'x' || c == 'Y' {
		return false
	}
	return stemVowel(w[n-2]) && !stemVowel(w[n-3])
}

func stemHasVowel(s string) bool {
	for i := 0; i < len(s); i++ {
		if stemVowel(s[i]) {
			return true
		}
	}
	return false
}

// stemLongest returns the longest suffix matching the end of w, or "" if none match.
func stemLongest(w string, suffixes []string) string {
	best := ""
	for _, s := range suffixes {
		if strings.HasSuffix(w, s) && len(s) > len(best) {
			best = s
		}
	}
	return best
}

// porter2 computes the Porter2 English stem of a lowercase word.
func porter2(word string) string {
	if len(word) <= 2 {
		return word
	}
	w := strings.TrimPrefix(word, "'")
	if stem, ok := stemExceptions()[w]; ok {
		return stem
	}
	b := []byte(w)
	for i := range b {
		if b[i] == 'y' && (i == 0 || stemVowel(b[i-1])) {
			b[i] = 'Y'
		}
	}
	w = string(b)
	r1 := stemRegion(w, 0)
	for _, prefix := range []string{"gener", "commun", "arsen"} {
		if strings.HasPrefix(w, prefix) {
			r1 = len(prefix)
			break
		}
	}
	r2 := stemRegion(w, r1)
	inR1 := func(suffix string) bool { return len(w)-len(suffix) >= r1 }
	inR2 := func(suffix string) bool { return len(w)-len(suffix) >= r2 }

	// Step 0: possessives
	if s := stemLongest(w, []string{"'", "'s", "'s'"}); s != "" {
		w = w[:len(w)-len(s)]
	}

	// Step 1a: plurals
	switch s := stemLongest(w, []string{"sses", "ied", "ies", "s", "us", "ss"}); s {
	case "sses":
		w = w[:len(w)-2]
	case "ied", "ies":
		if len(w)-len(s) > 1 {
			w = w[:len(w)-len(s)] + "i"
		} else {
			w = w[:len(w)-len(s)] + "ie"
		}
	case "s":
		if len(w) >= 3 && stemHasVowel(w[:len(w)-2]) {
			w = w[:len(w)-1]
		}
	}
	if stemExceptionAfter1a(w) {
		return w
	}

	// Step 1b: past tenses and gerunds
	switch s := stemLongest(w, []string{"eed", "eedly", "ed", "edly", "ing", "ingly"}); s {
	case "eed", "eedly":
		if inR1(s) {
			w = w[:len(w)-len(s)] + "ee"
		}
	case "ed", "edly", "ing", "ingly":
		stem := w[:len(w)-len(s)]
		if stemHasVowel(stem) {
			w = stem
			switch {
			case strings.HasSuffix(w, "at") || strings.HasSuffix(w, "bl") || strings.HasSuffix(w, "iz"):
				w += "e"
			case stemLongest(w, stemDoubles) != "":
				w = w[:len(w)-1]
			case stemShortSyllable(w) && r1 >= len(w):
				w += "e"
			}
		}
	}

	// Step 1c: a final y after a consonant
	if n := len(w); n >= 3 && (w[n-1] == 'y' || w[n-1] == 'Y') && !stemVowel(w[n-2]) {
		w = w[:n-1] + "i"
	}

	// Step 2
	step2 := []string{"tional", "enci", "anci", "abli", "entli", "izer", "ization", "ational",
		"ation", "ator", "alism", "aliti", "alli", "fulness", "ousli", "ousness", "iveness",
		"iviti", "biliti", "bli", "ogi", "fulli", "lessli", "li"}
	if s := stemLongest(w, step2); s != "" && inR1(s) {
		stem := w[:len(w)-len(s)]
		switch s {
		case "tional":
			w = stem + "tion"
		case "enci":
			w = stem + "ence"
		case "anci":
			w = stem + "ance"
		case "abli":
			w = stem + "able"
		case "entli":
			w = stem + "ent"
		case "izer", "ization":
			w = stem + "ize"
		case "ational", "ation", "ator":
			w = stem + "ate"
		case "alism", "aliti", "alli":
			w = stem + "al"
		case "fulness":
			w = stem + "ful"
		case "ousli", "ousness":
			w = stem + "ous"
		case "iveness", "iviti":
			w = stem + "ive"
		case "biliti", "bli":
			w = stem + "ble"
		case "ogi":
			if strings.HasSuffix(stem, "l") {
				w = stem + "og"
			}
		case "fulli":
			w = stem + "ful"
		case "lessli":
			w = stem + "less"
		case "li":
			if len(stem) > 0 && strings.IndexByte(stemLiEndings, stem[len(stem)-1]) >= 0 {
				w = stem
			}
		}
	}

	// Step 3
	step3 := []string{"tional", "ational", "alize", "icate", "iciti", "ical", "ful", "ness", "ative"}
	if s := stemLongest(w, step3); s != "" && inR1(s) {
		stem := w[:len(w)-len(s)]
		switch s {
		case "tional":
			w = stem + "tion"
		case "ational":
			w = stem + "ate"
		case "alize":
			w = stem + "al"
		case "icate", "iciti", "ical":
			w = stem + "ic"
		case "ful", "ness":
			w = stem
		case "ative":
			if inR2(s) {
				w = stem
			}
		}
	}

	// Step 4
	step4 := []string{"al", "ance", "ence", "er", "ic", "able", "ible", "ant", "ement", "ment",
		"ent", "ism", "ate", "iti", "ous", "ive", "ize", "ion"}
	if s := stemLongest(w, step4); s != "" && inR2(s) {
		stem := w[:len(w)-len(s)]
		if s != "ion" || strings.HasSuffix(stem, "s") || strings.HasSuffix(stem, "t") {
			w = stem
		}
	}

	// Step 5
	if strings.HasSuffix(w, "e") {
		if inR2("e") || inR1("e") && !stemShortSyllable(w[:len(w)-1]) {
			w = w[:len(w)-1]
		}
	} else if strings.HasSuffix(w, "l") && inR2("l") && strings.HasSuffix(w[:len(w)-1], "l") {
		w = w[:len(w)-1]
	}
	return strings.ReplaceAll(w, "Y", "y")
}
