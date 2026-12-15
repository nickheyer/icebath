package detect

import (
	"cmp"
	"iter"
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
)

var (
	windowsPath  = regexp.MustCompile(`(?:[A-Za-z]:|\\\\)[\\\\]`)
	windowsDrive = regexp.MustCompile(`[A-Za-z]:\\`)
	// Matches rm and its flags so hardline floors can unquote rm operands.
	rmPrefix = regexp2.MustCompile(dialect(rmFlags), regexp2.IgnoreCase|regexp2.Singleline)
)

// variantSeq lazily yields unique command variants across heredoc-filtered sources.
func (r *Reader) variantSeq(l shell.Lexer, command string, depth int, capped *[]string, floor bool) iter.Seq[string] {
	return func(yield func(string) bool) {
		seen := map[string]bool{}
		for _, source := range heredocSources(l, command, floor) {
			for variant := range r.singleVariants(l, source, depth, capped, floor) {
				if seen[variant] {
					continue
				}
				seen[variant] = true
				if !yield(variant) {
					return
				}
			}
		}
	}
}

// singleVariants lazily yields normalized, Windows-slashed, nested-payload, start-marked, escaped-joined, unquoted, and deobfuscated variants.
func (r *Reader) singleVariants(l shell.Lexer, command string, depth int, capped *[]string, floor bool) iter.Seq[string] {
	return func(yield func(string) bool) {
		// Mask quoted newlines before normalization because escape stripping turns \" into " and desyncs quote state;
		// expand $'...' first so $'\'' does not desync subsequent passes.
		command = shell.ExpandANSIC(command)
		normalize := func(text string) string { return r.normalize(l, text) }
		// Mask each raw command independently to match expected scan budget accounting.
		normalized := normalize(l.MaskQuotedNewlines(command))
		// Blank only verified inert grep -P patterns, leaving malformed commands unchanged.
		safe, _ := l.GrepSafe(normalized)
		seen := map[string]bool{safe: true}
		if !yield(safe) {
			return
		}
		fresh := func(variant string) bool {
			if variant == "" || seen[variant] {
				return false
			}
			seen[variant] = true
			return true
		}
		pending := []payload{{normalized, depth}}
		// Normalize Windows backslashes to / before escape stripping when drive or UNC paths appear.
		if windowsPath.MatchString(command) || windowsDrive.MatchString(command) {
			if slashed := normalize(l.MaskQuotedNewlines(strings.ReplaceAll(command, `\`, "/"))); fresh(slashed) {
				if !yield(slashed) {
					return
				}
				// Re-scan slashed text because normalization can strip trailing root slashes in quoted scripts.
				pending = append(pending, payload{slashed, depth})
			}
			// Mark command starts on raw text before replacing backslashes with /.
			if marked := normalize(strings.ReplaceAll(l.Mark(l.MaskQuotedNewlines(command), " \n", nil), `\`, "/")); fresh(marked) {
				if !yield(marked) {
					return
				}
			}
		}
		// Inspect extracted inline payloads in isolation so flags and quoted prose stay distinct.
		for len(pending) > 0 {
			source := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for p := range nestedPayloadSeq(l, source.text, source.depth, capped) {
				if !fresh(p.text) {
					continue
				}
				if !yield(p.text) {
					return
				}
				// Mark command starts inside payloads starting with option-like tokens.
				if marked := l.Mark(p.text, "\n", nil); marked != p.text && fresh(marked) {
					if !yield(marked) {
						return
					}
				}
				pending = append(pending, p)
			}
		}
		// Inspects each expanded command variant (same-line variables, aliases, functions, literal substitutions, and command-position
		// brace expansions) as an independent command.
		for _, resolved := range l.Resolved(command) {
			if !r.nestedVariants(l, payload{resolved, depth}, capped, floor, fresh, yield) {
				return
			}
		}
		// Stop before recursive passes if deep eval nesting already capped scanning.
		if capped != nil && len(*capped) > 0 {
			return
		}
		// Also extract payloads from raw un-normalized text so inner $'...' escapes survive outer normalization.
		for p := range nestedPayloadSeq(l, l.MaskQuotedNewlines(command), depth, capped) {
			if p.text != command && !r.nestedVariants(l, p, capped, floor, fresh, yield) {
				return
			}
		}
		// Insert newlines at quote-aware command starts so subshell/group commands match command-position rules.
		if marked := l.Mark(safe, "\n", nil); marked != safe && fresh(marked) {
			if !yield(marked) {
				return
			}
		}
		// Mark command starts on raw text before normalization strips \" escapes, prepending a space so \ before \n is not a continuation.
		if faithful := normalize(l.Mark(l.MaskQuotedNewlines(command), " \n", nil)); fresh(faithful) {
			if !yield(faithful) {
				return
			}
		}
		// Join escaped separators, spaces, and quotes into underscores before normalization strips backslashes.
		if joined := joinEscapedWordChars(command); joined != command {
			if variant := normalize(l.MaskQuotedNewlines(joined)); fresh(variant) {
				if !yield(variant) {
					return
				}
			}
		}
		// Strip literal quotes from command and option words (e.g., rm '-rf' X).
		if variant := l.UnquotedWords(command, normalize); fresh(variant) {
			if !yield(variant) {
				return
			}
		}
		if !deobfuscatedVariants(l, normalized, fresh, yield) {
			return
		}
	}
}

// nestedVariants recurses into payload p at its eval depth and yields unique variants.
func (r *Reader) nestedVariants(l shell.Lexer, p payload, capped *[]string, floor bool, fresh func(string) bool, yield func(string) bool) bool {
	l.Enter()
	defer l.Leave()
	for variant := range r.variantSeq(l, p.text, p.depth, capped, floor) {
		if fresh(variant) && !yield(variant) {
			return false
		}
	}
	return true
}

// deobfuscatedVariants iteratively deobfuscates command-position words (outermost nesting layer first) and emits both raw and marked forms.
func deobfuscatedVariants(l shell.Lexer, normalized string, fresh func(string) bool, yield func(string) bool) bool {
	var edits []shell.Edit
	for ws := range l.CommandWords(normalized) {
		if plain := l.Deobfuscate(ws.Word); plain != "" && plain != ws.Word {
			edits = append(edits, shell.Edit{Start: ws.Start, End: ws.End, Text: plain})
		}
	}
	slices.SortStableFunc(edits, func(a, b shell.Edit) int { return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End)) })
	for len(edits) > 0 {
		var applied, carry []shell.Edit
		cursor := 0
		for _, e := range edits {
			if e.Start < cursor {
				carry = append(carry, e)
			} else {
				applied = append(applied, e)
				cursor = e.End
			}
		}
		variant := shell.Splice(normalized, applied)
		// Mark command starts so dequoted verbs after separators (e.g., ls; "reboot") match command-position rules.
		marked := l.Mark(variant, "\n", shell.LiteralHeredocs(variant))
		if fresh(variant) && !yield(variant) {
			return false
		}
		if fresh(marked) && !yield(marked) {
			return false
		}
		edits = carry
	}
	return true
}

// floors adapts Reader to shell.Rules for HardlineVariants evaluation. local leaves out programs run on another machine or in a
// container.
type floors struct {
	r     *Reader
	local bool
}

// Local reports whether only programs run on this machine are read.
func (f floors) Local() bool {
	return f.local
}

// Variants yields floor variants of command, appending unread deep-eval sources to capped.
func (f floors) Variants(l shell.Lexer, command string, capped *[]string) iter.Seq[string] {
	return f.r.variantSeq(l, command, 0, capped, true)
}

// Payloads yields non-empty inline payloads from interpreter, shell, and tool execution flags.
func (f floors) Payloads(l shell.Lexer, command string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for found := range execFindings(l, command) {
			if found.has && found.payload != "" && !(f.local && found.remote) && !yield(found.payload) {
				return
			}
		}
	}
}

// RmOperands returns non-overlapping byte offsets immediately past each rm command and its flags.
func (f floors) RmOperands(variant string) []int {
	found, err := rmPrefix.FindAllStringIndex(variant, -1)
	if err != nil {
		return nil
	}
	ends := make([]int, len(found))
	for i, at := range found {
		ends[i] = at[1]
	}
	return ends
}
