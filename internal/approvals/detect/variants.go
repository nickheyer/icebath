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
	// An rm command word and its flags, whose operands the floors read with their quotes removed
	rmPrefix = regexp2.MustCompile(dialect(rmFlags), regexp2.IgnoreCase|regexp2.Singleline)
)

// Every spelling of the command the rules read, in the order they read them, each once. Eval code past maxEvalNesting goes into capped
func (r *Reader) variants(l shell.Lexer, command string, depth int, capped *[]string, floor bool) []string {
	return slices.Collect(r.variantSeq(l, command, depth, capped, floor))
}

// The spellings of variants, made as they are read so a rule that matches early stops the work. They are read over each source
// heredocSources gives: the command with heredoc bodies that are data dropped, since a quote in a body (it's) would put every quote aware
// pass out of step and hide the command after the heredoc; the floors read the raw command as well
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

// The spellings of one source, in order: the normalized command with grep patterns blanked; the Windows path forms; the code each program
// bearing option and eval runs; the code read from the raw command; the command starts marked; the starts marked on the faithful quoting;
// escaped separators joined into their words; option and command words unquoted; command words deobfuscated
func (r *Reader) singleVariants(l shell.Lexer, command string, depth int, capped *[]string, floor bool) iter.Seq[string] {
	return func(yield func(string) bool) {
		// Quoted newlines are masked before normalization, which strips escapes (\" becomes ") and would put the quote tracking out of
		// step. $'...' is rewritten first so the raw command keeps the quoting the shell reads ($'\'' would otherwise desync every pass)
		command = shell.ExpandANSIC(command)
		masked := l.MaskQuotedNewlines(command)
		normalize := func(text string) string { return r.normalize(l, text) }
		normalized := normalize(masked)
		// Only grep pattern operands read with certainty are blanked; malformed or unclear input stays as written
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
		// Normalization strips backslashes as escapes, so del C:\Users\me\.ssh\id_rsa reaches the rules as del C:Usersme.sshid_rsa. With a
		// drive or UNC path in the raw command, the backslashes are made / before normalization too
		if windowsPath.MatchString(command) || windowsDrive.MatchString(command) {
			if slashed := normalize(l.MaskQuotedNewlines(strings.ReplaceAll(command, `\`, "/"))); fresh(slashed) {
				if !yield(slashed) {
					return
				}
				// Its code too: from the normalized text, pwsh -c "ls; ri -r C:\" loses the slash of the root
				pending = append(pending, payload{slashed, depth})
			}
			// Its command starts (a; rd /s /q C:\), marked on the raw command, whose quoting is faithful, then made /
			if marked := normalize(strings.ReplaceAll(l.Mark(masked, " \n", nil), `\`, "/")); fresh(marked) {
				if !yield(marked) {
					return
				}
			}
		}
		// Code a program bearing option runs is read in its own command, so the floors see what runs without promoting similar flags or
		// quoted prose
		for len(pending) > 0 {
			source := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for _, p := range nestedPayloads(l, source.text, source.depth, capped) {
				if !fresh(p.text) {
					continue
				}
				if !yield(p.text) {
					return
				}
				// The code may start with an option looking program and run a hardline command after a separator
				if marked := l.Mark(p.text, "\n", nil); marked != p.text && fresh(marked) {
					if !yield(marked) {
						return
					}
				}
				pending = append(pending, p)
			}
		}
		// The caller refuses what it could not read; the passes below would only read the chain again
		if capped != nil && len(*capped) > 0 {
			return
		}
		// Code read from the normalized text lost its escapes before its own quoting was read (bash -c "$'\\x72\\x6d' -rf /" reached the
		// rules as $'x72x6d'), so the raw code is read as new shell input too; each is shorter than its source, so the recursion ends
		for _, p := range nestedPayloads(l, masked, depth, capped) {
			if p.text != command && !r.nestedVariants(l, p, capped, floor, fresh, yield) {
				return
			}
		}
		// A subshell (cmd) or group { cmd; } puts cmd at a command position the flat rules can't see; a line break at each start the quote
		// aware walk found exposes it without reading quoted prose such as --title "(reboot)" as a command
		if marked := l.Mark(safe, "\n", nil); marked != safe && fresh(marked) {
			if !yield(marked) {
				return
			}
		}
		// The passes above track quotes on normalized text, where \" is already ", so in cat "f\"n.txt"; rm -rf / the start of rm sat inside
		// a phantom quote. Starts marked on the raw command, then normalized; the blank before the line break keeps it from reading as a
		// continuation after a trailing backslash
		if faithful := normalize(l.Mark(masked, " \n", nil)); fresh(faithful) {
			if !yield(faithful) {
				return
			}
		}
		// An escaped separator, blank or quote is part of its word (git push -o ci\;skip -f, git -C my\ repo push -f), but normalization
		// strips the backslash and leaves a real one that ends a segment bounded match
		if joined := joinEscapedWordChars(command); joined != command {
			if variant := normalize(l.MaskQuotedNewlines(joined)); fresh(variant) {
				if !yield(variant) {
					return
				}
			}
		}
		// rm '-rf' X: the shell removes the quotes before rm reads its flags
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

// Hands the spellings of the code to yield as new shell input at its eval depth, one level of nesting deeper; false when yield stopped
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

// Hands yield the normalized command with its command words deobfuscated, since quotes and escapes can spell a program in pieces (r\m,
// r""m); only command words, so arguments stay as written. One variant holds every word of a nesting level: words nest (a backtick word
// and the command inside it), so the spans go in sorted, a span overlapping one applied waits for the next round, and each round is also
// handed with its starts marked, except inside literal heredoc bodies, whose text a non-shell reads as data. False when yield stopped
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
		if fresh(variant) && !yield(variant) {
			return false
		}
		// A dequoted verb after a separator (ls; "reboot") meets the command position only once its start is marked
		if marked := l.Mark(variant, "\n", shell.LiteralHeredocs(variant)); fresh(marked) && !yield(marked) {
			return false
		}
		edits = carry
	}
	return true
}

// The reader as the floors read it: the shell package's carrier walk hands it the commands it finds
type floors struct{ r *Reader }

// Spellings of the command the floors read, the raw command among their sources; eval code left unread goes into capped
func (f floors) Variants(l shell.Lexer, command string, capped *[]string) iter.Seq[string] {
	return f.r.variantSeq(l, command, 0, capped, true)
}

// Non-empty code the command's interpreter, shell and program flags run
func (f floors) Payloads(l shell.Lexer, command string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, found := range execFindings(l, command) {
			if found.has && found.payload != "" && !yield(found.payload) {
				return
			}
		}
	}
}

// Byte offsets just past each rm command word and its flags, left to right, none overlapping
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
