package gateway

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// macros returns the map from LaTeX macro names to the Unicode symbols they name.
var macros = sync.OnceValue(func() map[string]string {
	return map[string]string{
		// Arrows.
		"to": "→", "rightarrow": "→", "leftarrow": "←", "gets": "←", "leftrightarrow": "↔", "Rightarrow": "⇒", "Leftarrow": "⇐",
		"Leftrightarrow": "⇔", "longrightarrow": "⟶", "longleftarrow": "⟵", "Longrightarrow": "⟹", "Longleftarrow": "⟸", "implies": "⟹",
		"iff": "⟺", "mapsto": "↦", "uparrow": "↑", "downarrow": "↓", "nearrow": "↗", "searrow": "↘",
		// Relations.
		"leq": "≤", "le": "≤", "geq": "≥", "ge": "≥", "neq": "≠", "ne": "≠", "approx": "≈", "equiv": "≡", "sim": "∼", "simeq": "≃",
		"cong": "≅", "propto": "∝", "ll": "≪", "gg": "≫", "perp": "⊥", "parallel": "∥",
		// Operators.
		"times": "×", "div": "÷", "pm": "±", "mp": "∓", "cdot": "·", "circ": "∘", "bullet": "•", "star": "⋆", "oplus": "⊕", "otimes": "⊗",
		// Sets and logic.
		"in": "∈", "notin": "∉", "ni": "∋", "subset": "⊂", "supset": "⊃", "subseteq": "⊆", "supseteq": "⊇", "cup": "∪", "cap": "∩",
		"forall": "∀", "exists": "∃", "nexists": "∄", "emptyset": "∅", "varnothing": "∅", "setminus": "∖", "land": "∧", "wedge": "∧",
		"lor": "∨", "vee": "∨", "neg": "¬", "lnot": "¬", "top": "⊤", "bot": "⊥",
		// Calculus.
		"infty": "∞", "partial": "∂", "nabla": "∇", "sum": "∑", "prod": "∏", "int": "∫", "oint": "∮", "sqrt": "√",
		// Greek letters.
		"alpha": "α", "beta": "β", "gamma": "γ", "delta": "δ", "epsilon": "ε", "varepsilon": "ε", "zeta": "ζ", "eta": "η", "theta": "θ",
		"vartheta": "ϑ", "iota": "ι", "kappa": "κ", "lambda": "λ", "mu": "μ", "nu": "ν", "xi": "ξ", "pi": "π", "rho": "ρ", "sigma": "σ",
		"tau": "τ", "upsilon": "υ", "phi": "φ", "varphi": "φ", "chi": "χ", "psi": "ψ", "omega": "ω", "Gamma": "Γ", "Delta": "Δ",
		"Theta": "Θ", "Lambda": "Λ", "Xi": "Ξ", "Pi": "Π", "Sigma": "Σ", "Upsilon": "Υ", "Phi": "Φ", "Psi": "Ψ", "Omega": "Ω",
		// Other symbols.
		"ldots": "\u2026", "cdots": "⋯", "dots": "\u2026", "langle": "⟨", "rangle": "⟩", "lceil": "⌈", "rceil": "⌉", "lfloor": "⌊", "rfloor": "⌋",
		"angle": "∠", "hbar": "ℏ", "ell": "ℓ", "aleph": "ℵ", "dagger": "†", "checkmark": "✓", "degree": "°",
	}
})

// mathBodyMost caps the length of an inline $...$ span the macro pass reads as math.
const mathBodyMost = 120

// addressed matches link targets and bare URLs, which are addresses and never prose: "?q=\to" must reach the server verbatim.
var addressed = lazyRegexp(`(?i)\]\([^()\n]*(?:\([^()\n]*\)[^()\n]*)*\)|\]\([^)\n]*\)|(?:https?|ftp)://[^\s<>]+|www\.[^\s<>]+`)

// macroAt returns the end of the known macro whose backslash is at byte i of s, or i when none starts there. A macro is a backslash word
// that no further letter extends.
func macroAt(s string, i int) int {
	if i >= len(s) || s[i] != '\\' {
		return i
	}
	end := letterRun(s, i+1)
	if _, ok := macros()[s[i+1:end]]; !ok || end == i+1 {
		return i
	}
	return end
}

// macroSymbols replaces every macro in a run of known macros with its symbol.
func macroSymbols(run string) string {
	var out strings.Builder
	symbols := macros()
	for i := 0; i < len(run); {
		end := macroAt(run, i)
		out.WriteString(symbols[run[i+1:end]])
		i = end
	}
	return out.String()
}

// proseMacros maps runs of known macros in prose to Unicode. A run never follows a word, a drive, a slash, a dot, a tilde, or %VAR%, and
// never precedes a letter, a hyphen, or a \dir that is no macro, so paths such as C:\in, a/\to, and %APPDATA%\top stay as written; a path
// the guard refuses is left whole, never shortened to its leading macros.
func proseMacros(text string) string {
	if !strings.Contains(text, `\`) {
		return text
	}
	var out strings.Builder
	last := 0
	for i := 0; i < len(text); {
		if text[i] != '\\' {
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
			continue
		}
		end := i
		for next := macroAt(text, end); next > end; next = macroAt(text, end) {
			end = next
		}
		prev := runeBefore(text, i)
		if end == i || wordRune(prev) || strings.ContainsRune(`:/\.~%`, prev) || !macroEnds(text, end) {
			i++
			continue
		}
		out.WriteString(text[last:i])
		out.WriteString(macroSymbols(text[i:end]))
		last, i = end, end
	}
	out.WriteString(text[last:])
	return out.String()
}

// macroEnds reports whether a macro run may end at byte end of s: no letter or hyphen follows, nor a backslash word that is no macro.
func macroEnds(s string, end int) bool {
	if end >= len(s) {
		return true
	}
	if isASCIILetter(s[end]) || s[end] == '-' {
		return false
	}
	if s[end] == '\\' {
		next, _ := runeAt(s, end+1)
		return !wordRune(next)
	}
	return true
}

// outsideAddresses applies transform to each stretch of text between link targets and bare URLs.
func outsideAddresses(text string, transform func(string) string) string {
	var out strings.Builder
	pos := 0
	for _, found := range addressed().FindAllStringIndex(text, -1) {
		out.WriteString(transform(text[pos:found[0]]))
		out.WriteString(text[found[0]:found[1]])
		pos = found[1]
	}
	out.WriteString(transform(text[pos:]))
	return out.String()
}

// mathMacros maps every known macro in a confirmed $...$ body, where a macro may follow a letter ($x\leq y$), and reports whether any did.
func mathMacros(body string) (string, bool) {
	var out strings.Builder
	found, last := false, 0
	symbols := macros()
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i > 0 && body[i-1] == '\\' {
			continue
		}
		if end := macroAt(body, i); end > i {
			out.WriteString(body[last:i])
			out.WriteString(symbols[body[i+1:end]])
			found, last = true, end
			i = end - 1
		}
	}
	out.WriteString(body[last:])
	return out.String(), found
}

// inlineMacros rewrites each $...$ span holding a known macro: the macros become symbols, and the dollar signs go once no backslash or
// brace is left. Two amounts on one line ($5 \to $ 10) are currency and stay as written.
func inlineMacros(text string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(text); {
		end, ok := inlineSpan(text, i)
		if !ok {
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
			continue
		}
		body := text[i+1 : end-1]
		first, _ := utf8.DecodeRuneInString(body)
		after, size := runeAt(text, end)
		amount := unicode.IsDigit(after)
		if after == ' ' || after == '\t' {
			beyond, _ := runeAt(text, end+size)
			amount = unicode.IsDigit(beyond)
		}
		if converted, found := mathMacros(body); found && !(unicode.IsDigit(first) && amount) {
			out.WriteString(text[last:i])
			if strings.ContainsAny(converted, `\{`) {
				out.WriteString("$" + converted + "$")
			} else {
				out.WriteString(strings.TrimSpace(converted))
			}
			last = end
		}
		i = end
	}
	out.WriteString(text[last:])
	return out.String()
}

// inlineSpan matches an inline $...$ span at byte i of s: a dollar no backslash, dollar, or word precedes, one to mathBodyMost characters
// on one line, and a closing dollar no word or dollar follows.
func inlineSpan(s string, i int) (int, bool) {
	if s[i] != '$' {
		return 0, false
	}
	if prev := runeBefore(s, i); prev == '\\' || prev == '$' || wordRune(prev) {
		return 0, false
	}
	close := strings.IndexByte(s[i+1:], '$')
	if close <= 0 {
		return 0, false
	}
	close += i + 1
	body := s[i+1 : close]
	if strings.Contains(body, "\n") || utf8.RuneCountInString(body) > mathBodyMost {
		return 0, false
	}
	if after, _ := runeAt(s, close+1); wordRune(after) || after == '$' {
		return 0, false
	}
	return close + 1, true
}

// normalizeLatex maps known LaTeX macros in prose (code already excluded by the caller) to Unicode for formats without math rendering.
func normalizeLatex(prose string) string {
	if !strings.Contains(prose, `\`) {
		return prose
	}
	return outsideAddresses(prose, func(part string) string { return proseMacros(inlineMacros(part)) })
}

// macrosOutside maps known macros in prose outside the sorted kept spans, which hold the math a rich client typesets itself.
func macrosOutside(prose string, kept []span) string {
	replace := func(text string) string {
		if !strings.Contains(text, `\`) {
			return text
		}
		return outsideAddresses(text, proseMacros)
	}
	var out strings.Builder
	pos := 0
	for _, keep := range kept {
		if keep.start < pos {
			continue
		}
		out.WriteString(replace(prose[pos:keep.start]))
		out.WriteString(prose[keep.start:keep.end])
		pos = keep.end
	}
	out.WriteString(replace(prose[pos:]))
	return out.String()
}

// latexPlain maps LaTeX macros outside code to Unicode before rendering Markdown as Telegram HTML, which has no math.
func latexPlain(markdown string) string {
	if !strings.Contains(markdown, `\`) {
		return markdown
	}
	return outsideCode(markdown, normalizeLatex)
}
