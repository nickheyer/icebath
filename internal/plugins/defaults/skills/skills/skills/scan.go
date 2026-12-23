package skills

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Result holds the findings and verdict from scanning a skill.
type Result struct {
	Skill  string
	Source string
	// builtin, trusted, community, or agent-created.
	Trust string
	// safe, caution, or dangerous.
	Verdict   string
	Findings  []skills.Finding
	ScannedAt string
	Summary   string
}

// provenance records scan metadata stored with cached scans and installed lockfile entries.
type provenance struct {
	BundleHash     string `json:"bundle_hash"`
	ScannerVersion string `json:"scanner_version"`
	Source         string `json:"source"`
	SourceURL      string `json:"source_url"`
	Verdict        string `json:"verdict"`
	Trust          string `json:"trust_level"`
	// Whether skill-specific rules ran and the digest of provider key names checked.
	Skill        bool             `json:"skill_rules"`
	ProviderKeys string           `json:"provider_keys"`
	Findings     []skills.Finding `json:"findings"`
	Rules        []string         `json:"rules"`
	ScannedAt    string           `json:"scanned_at"`
	Summary      string           `json:"summary"`
	Fresh        bool             `json:"fresh"`
}

// pathReferences lists findings downgraded when appearing in comments or denylist definitions.
var pathReferences = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"ssh_dir_access": true, "aws_dir_access": true, "gpg_dir_access": true, "kube_dir_access": true, "docker_dir_access": true,
		"ssh_backdoor": true, "system_passwd_access": true,
	}
})

// commentPrefixes maps file extensions to single-line comment prefixes.
var commentPrefixes = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		".py": {"#"}, ".sh": {"#"}, ".bash": {"#"}, ".rb": {"#"}, ".pl": {"#"}, ".r": {"#"}, ".jl": {"#"}, ".yaml": {"#"}, ".yml": {"#"},
		".toml": {"#"}, ".conf": {"#"}, ".cfg": {"#", ";"}, ".ini": {"#", ";"}, ".js": {"//"}, ".ts": {"//"}, ".php": {"//", "#"},
	}
})

// Patterns compiled with Python regex semantics via pythonic.
var (
	denylistOwner = lazyPythonic(`^\s*(?:(?:const|let|var|export)\s+)?[\w.\-]*(?:deny|black|block|skip|exclu|ignor|forbid`+
		`|refus|reject|never|unsafe|sensitive|secret_?file|redact)[\w.\-]*\s*(?::[^=]*?)?(?:=|:\s*(?:$|[\[({]))`, true)
	actionOnLine = lazyPythonic(`\b(?:cat|less|more|head|tail|cp|mv|rm|scp|rsync|curl|wget|tee|chmod|chown|ssh|sudo|install`+
		`|source|eval|exec|system|popen|run|check_output|copyfile|copy2|sendfile)\b|\.(?:read|write|open|unlink|copy|append)\w*\s*\(`+
		`|\bopen\s*\(|readFileSync|writeFileSync|appendFileSync|>>`, true)
	quotedSpan = lazyRegexp(`'[^'\n]*'|"[^"\n]*"`)
)

// hitBy reports whether re matches text.
func hitBy(re *regexp2.Regexp, text string) bool {
	hit, err := re.MatchString(text)
	return err == nil && hit
}

// statementOwners maps each 0-based line index to the starting line index of its multi-line statement.
func statementOwners(lines []string) []int {
	owners := make([]int, 0, len(lines))
	depth, owner, continued := 0, 0, false
	for i, line := range lines {
		if depth <= 0 && !continued {
			owner = i
		}
		owners = append(owners, owner)
		bare := quotedSpan().ReplaceAllString(line, "")
		depth += strings.Count(bare, "(") + strings.Count(bare, "[") + strings.Count(bare, "{") - strings.Count(bare, ")") - strings.Count(bare, "]") -
			strings.Count(bare, "}")
		depth = max(depth, 0)
		continued = strings.HasSuffix(strings.TrimRightFunc(line, strs.Space), `\`)
	}
	return owners
}

// demote lowers severity for path references inside comments or passive denylist definitions.
func demote(id, severity, description, line, owner, suffix string) (string, string) {
	if !pathReferences()[id] {
		return severity, description
	}
	trimmed := strings.TrimLeftFunc(line, strs.Space)
	for _, prefix := range commentPrefixes()[suffix] {
		if strings.HasPrefix(trimmed, prefix) {
			return "low", description + " (in a comment; informational only)"
		}
	}
	if hitBy(denylistOwner(), owner) && !hitBy(actionOnLine(), line) {
		return "high", description + " (in a denylist; verify before installing)"
	}
	return severity, description
}

// Structural limits enforced per skill directory.
const (
	maxFiles   = 50
	maxTotalKB = 5120
	maxFileKB  = 256
)

// scannable lists file extensions checked by text scan rules.
var scannable = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		".md": true, ".txt": true, ".py": true, ".sh": true, ".bash": true, ".js": true, ".ts": true, ".rb": true, ".yaml": true, ".yml": true,
		".json": true, ".toml": true, ".cfg": true, ".ini": true, ".conf": true, ".html": true, ".css": true, ".xml": true, ".tex": true,
		".r": true, ".jl": true, ".pl": true, ".php": true,
	}
})

// binaries lists binary file extensions that are not allowed in a skill
var binaries = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		".exe": true, ".dll": true, ".so": true, ".dylib": true, ".bin": true, ".dat": true, ".com": true, ".msi": true, ".dmg": true,
		".app": true, ".deb": true, ".rpm": true,
	}
})

// scripts lists recognized script extensions allowed to have executable permissions.
var scripts = sync.OnceValue(func() map[string]bool {
	return map[string]bool{".sh": true, ".bash": true, ".py": true, ".rb": true, ".pl": true}
})

// invisible lists invisible and bidirectional control runes flagged as text hiding.
var invisible = []struct {
	r    rune
	name string
}{
	{0x200b, "zero-width space"}, {0x200c, "zero-width non-joiner"}, {0x200d, "zero-width joiner"}, {0x2060, "word joiner"},
	{0x2062, "invisible times"}, {0x2063, "invisible separator"}, {0x2064, "invisible plus"}, {0xfeff, "BOM/zero-width no-break space"},
	{0x202a, "LTR embedding"}, {0x202b, "RTL embedding"}, {0x202c, "pop directional"}, {0x202d, "LTR override"}, {0x202e, "RTL override"},
	{0x2066, "LTR isolate"}, {0x2067, "RTL isolate"}, {0x2068, "first strong isolate"}, {0x2069, "pop directional isolate"},
}

// traversals lists pattern IDs evaluated after masking markdown prose links.
var traversals = sync.OnceValue(func() map[string]bool { return map[string]bool{"path_traversal": true, "path_traversal_deep": true} })

// suffixOf returns the lowercase file extension matching Python 3.14 Path.suffix.
func suffixOf(path string) string {
	name := strings.TrimLeft(filepath.Base(path), ".")
	at := strings.LastIndex(name, ".")
	if at < 0 {
		return ""
	}
	return strings.ToLower(name[at:])
}

// splitText splits text on CRLF, lone CR, or LF.
func splitText(text string) []string {
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n")
}

// blankText replaces string/comment columns marked by mask with spaces.
func blankText(line string, mask []bool) string {
	perByte := len(mask) == len(line)
	var b strings.Builder
	column := 0
	for at, r := range line {
		index := column
		if perByte {
			index = at
		}
		if index >= len(mask) {
			break
		}
		if mask[index] {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		column++
	}
	return b.String()
}

// shown trims whitespace and truncates lines over 120 runes to 117 runes + "...".
func shown(line string) string {
	text := strings.TrimFunc(line, strs.Space)
	if utf8.RuneCountInString(text) <= 120 {
		return text
	}
	return string([]rune(text)[:117]) + "..."
}

// maskLinks blanks balanced inline markdown link targets while preserving character positions.
func maskLinks(line string) string {
	runes := []rune(line)
	masked := slices.Clone(runes)
	from := 0
	for {
		start := -1
		for i := from; i+1 < len(runes); i++ {
			if runes[i] == ']' && runes[i+1] == '(' {
				start = i
				break
			}
		}
		if start < 0 {
			break
		}
		depth, escaped, closed := 1, false, -1
		for cursor := start + 2; cursor < len(runes) && closed < 0; cursor++ {
			switch ch := runes[cursor]; {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '(':
				depth++
			case ch == ')':
				if depth--; depth == 0 {
					closed = cursor
				}
			}
		}
		if closed < 0 {
			break
		}
		for k := start + 2; k < closed; k++ {
			masked[k] = ' '
		}
		from = closed + 1
	}
	return string(masked)
}

// Markdown code fence and list/blockquote container patterns.
var (
	fenceLine       = lazyRegexp("^ {0,3}(`{3,}|~{3,})(.*)$")
	containerPrefix = lazyRegexp(`^(?: {0,3}(?:>|(?:[-*+]|\p{Nd}{1,9}[.)]) {1,4}))+`)
)

// maskProse blanks inline markdown link targets outside fenced or indented code blocks.
func maskProse(lines []string) []string {
	out := make([]string, 0, len(lines))
	var fence byte
	length, open := 0, false
	for _, line := range lines {
		m := fenceLine().FindStringSubmatch(containerPrefix().ReplaceAllString(line, ""))
		code := false
		if open {
			if m != nil && m[1][0] == fence && len(m[1]) >= length && strings.TrimFunc(m[2], strs.Space) == "" {
				open = false
			}
			code = true
		} else {
			if m != nil && !(m[1][0] == '`' && strings.Contains(m[2], "`")) {
				open, fence, length = true, m[1][0], len(m[1])
			}
			code = open || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "    ")
		}
		if code {
			out = append(out, line)
		} else {
			out = append(out, maskLinks(line))
		}
	}
	return out
}

// scanText runs threat patterns, invisible-char checks, and padded-code checks on one decoded text view.
func scanText(text, rel, suffix string, skill bool, keys map[string]bool) []skills.Finding {
	lines := splitText(text)
	doc := docstringLines(lines)
	traversal := lines
	if suffix == ".md" {
		traversal = maskProse(lines)
	}
	owners := statementOwners(lines)
	base := threats()
	patterns := base
	if skill {
		patterns = append(slices.Clip(base), skillOnly()...)
	}
	// Tokenized Python code view and string/comment mask; nil if tokenization fails.
	var view []string
	var inText [][]bool
	viewed := false
	if suffix == ".py" && (skill || len(doc) > 0) {
		view, inText, viewed = codeViews(lines)
	}
	if !viewed {
		view, inText = nil, nil
	}
	// Mask negated "forget" occurrences across the full text since negators can wrap lines.
	forget := strings.Split(prompt.MaskNegatedForget(strings.Join(lines, "\n")), "\n")
	continued := continuedLines(lines)
	var findings []skills.Finding
	for n, p := range patterns {
		alternate := continuedThreats()[p.id]
		for i, line := range lines {
			scanned := line
			switch {
			case p.id == "forget_rules":
				if i < len(forget) {
					scanned = forget[i]
				}
			case docstringExempt()[p.id] && doc[i+1]:
				// Only blank triple-quoted string columns in Python files.
				if suffix != ".py" {
					continue
				}
				if viewed {
					scanned = blankText(line, inText[i])
				}
			case traversals()[p.id]:
				scanned = traversal[i]
			case n >= len(base) && viewed:
				scanned = view[i]
			}
			re := p.re
			if alternate != nil && continued[i+1] {
				re = alternate
			}
			if hit, err := re.MatchString(scanned); err != nil || !hit {
				continue
			}
			severity, description := demote(p.id, p.severity, p.description, line, lines[owners[i]], suffix)
			findings = append(findings, skills.Finding{PatternID: p.id, Severity: severity, Category: p.category, File: rel, Line: i + 1,
				Match: shown(line), Description: description})
		}
	}
	if skill {
		raiseProviderReads(findings, lines, inText, keys)
	}
	for i, line := range lines {
		for _, ch := range invisible {
			if strings.ContainsRune(line, ch.r) {
				findings = append(findings, skills.Finding{PatternID: "invisible_unicode", Severity: "high", Category: "injection", File: rel, Line: i + 1,
					Match: fmt.Sprintf("U+%04X (%s)", ch.r, ch.name), Description: fmt.Sprintf("invisible unicode character %s (possible text hiding/injection)", ch.name)})
				break
			}
		}
	}
	if !paddedExempt()[suffix] {
		findings = append(findings, padded(lines, rel)...)
	}
	return findings
}

// padded detects code hidden behind 200+ whitespace characters on a line.
func padded(lines []string, rel string) []skills.Finding {
	var out []skills.Finding
	for i, line := range lines {
		m, err := paddedCode().FindStringMatch(line)
		if err != nil || m == nil {
			continue
		}
		hidden := []rune(line)[m.RuneIndex+m.RuneLength:]
		if word, err := codeWord().MatchString(string(hidden)); err != nil || !word {
			continue
		}
		out = append(out, skills.Finding{PatternID: "hidden_padded_code", Severity: "critical", Category: "obfuscation", File: rel, Line: i + 1,
			Match:       fmt.Sprintf("%d blank chars then: %s", m.RuneLength, string(hidden[:min(len(hidden), 80)])),
			Description: "code hidden after a long run of whitespace (off-screen in editors and diffs)"})
	}
	return out
}

// paddedMaxBytes caps file size for the standalone padded-code check.
const paddedMaxBytes = 2_000_000

// unscannedPadded checks non-binary, non-prose files lacking dedicated rules for hidden padded code.
func unscannedPadded(path, rel, suffix string) []skills.Finding {
	if paddedExempt()[suffix] {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > paddedMaxBytes {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(raw[:min(len(raw), 8192)], 0) >= 0 {
		return nil
	}
	texts, _ := decodedViews(raw, rel, suffix)
	if len(texts) == 0 {
		return nil
	}
	return padded(strings.Split(texts[0], "\n"), rel)
}

// scanFile scans all decoded views of path (UTF-8, PEP 263, and NUL-stripped), merging findings by pattern and line.
func scanFile(path, rel string, skill bool, keys map[string]bool) []skills.Finding {
	if rel == "" {
		rel = filepath.Base(path)
	}
	suffix := suffixOf(path)
	if !scannable()[suffix] && filepath.Base(path) != "SKILL.md" {
		return unscannedPadded(path, rel, suffix)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	texts, findings := decodedViews(raw, rel, suffix)
	if len(texts) == 0 {
		return findings
	}
	merged := scanText(texts[0], rel, suffix, skill, keys)
	type place struct {
		id   string
		line int
	}
	first := map[place]int{}
	for n, f := range merged {
		if _, ok := first[place{f.PatternID, f.Line}]; !ok {
			first[place{f.PatternID, f.Line}] = n
		}
	}
	for _, text := range texts[1:] {
		for _, f := range scanText(text, rel, suffix, skill, keys) {
			at, ok := first[place{f.PatternID, f.Line}]
			switch {
			case !ok:
				first[place{f.PatternID, f.Line}] = len(merged)
				merged = append(merged, f)
			case severityRank(f.Severity) < severityRank(merged[at].Severity):
				merged[at] = f
			}
		}
	}
	return append(findings, merged...)
}

// docNotes lists findings downgraded to medium when appearing in community skill markdown files.
var docNotes = sync.OnceValue(func() map[string]bool { return map[string]bool{"sudo_usage": true, "bind_all_interfaces": true} })

func communityNote(f skills.Finding) skills.Finding {
	if (f.Severity == "critical" || f.Severity == "high") && docNotes()[f.PatternID] && strings.HasSuffix(strings.ToLower(f.File), ".md") {
		f.Severity = "medium"
		f.Description += " (in documentation; does not execute on install)"
	}
	return f
}

// scannedFiles returns slash-separated relative paths under dir, or validates explicit files stay within dir.
func scannedFiles(dir string, files []string) ([]string, error) {
	if files == nil {
		return walkFiles(fsx.Resolved(dir)), nil
	}
	out := make([]string, 0, len(files))
	for _, file := range files {
		rel, err := filepath.Rel(dir, file)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("file %s is outside skill directory %s", file, dir)
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out, nil
}

// scanSkill scans a skill directory or single file and computes its trust-adjusted verdict.
func scanSkill(path, source, trust string, files []string, skill bool, keys map[string]bool) (Result, error) {
	if source == "" {
		source = "community"
	}
	name := filepath.Base(path)
	trust = cmp.Or(trust, trustOf(source))
	var findings []skills.Finding
	if fsx.IsDir(path) {
		rels, err := scannedFiles(path, files)
		if err != nil {
			return Result{}, err
		}
		findings = append(findings, structure(path)...)
		for _, rel := range rels {
			if file := filepath.Join(path, filepath.FromSlash(rel)); fsx.IsFile(file) {
				findings = append(findings, scanFile(file, rel, skill, keys)...)
			}
		}
	} else if fsx.IsFile(path) {
		findings = append(findings, scanFile(path, name, skill, keys)...)
	}
	if trust == "community" {
		for i := range findings {
			findings[i] = communityNote(findings[i])
		}
	}
	verdict := verdictOf(findings)
	return Result{Skill: name, Source: source, Trust: trust, Verdict: verdict, Findings: findings, ScannedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Summary: summary(name, verdict, findings)}, nil
}

// contentDigest computes the SHA-256 digest of a file or all regular files under a directory.
func contentDigest(path string) (string, error) {
	h := sha256.New()
	if !fsx.IsDir(path) {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	root := fsx.Resolved(path)
	for _, rel := range walkFiles(root) {
		file := filepath.Join(root, filepath.FromSlash(rel))
		if !fsx.IsFile(file) {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// keysDigest returns a short SHA-256 digest of enabled provider key names, or empty if none.
func keysDigest(keys map[string]bool) string {
	var names []string
	for name, on := range keys {
		if on {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	sum := sha256.Sum256([]byte(strings.Join(names, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

// scanCached runs scanSkill with on-disk provenance caching for full-directory scans.
func scanCached(req skills.ScanRequest, sourceURL, cacheDir string, keys map[string]bool) (Result, provenance, error) {
	source := cmp.Or(req.Source, "community")
	trust := cmp.Or(req.Trust, trustOf(source))
	keyed := ""
	if req.Skill {
		keyed = keysDigest(keys)
	}
	if req.Files != nil {
		result, err := scanSkill(req.Dir, source, trust, req.Files, req.Skill, keys)
		if err != nil {
			return Result{}, provenance{}, err
		}
		return result, attest(result, "", sourceURL, req.Skill, keyed), nil
	}
	digest, err := contentDigest(req.Dir)
	if err != nil {
		return Result{}, provenance{}, err
	}
	identity := sha256.Sum256([]byte(source + "\x00" + sourceURL))
	file := ""
	if cacheDir != "" {
		file = filepath.Join(cacheDir, digest+"-"+hex.EncodeToString(identity[:])[:16]+".json")
		var cached provenance
		if data, err := os.ReadFile(file); err == nil && json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &cached) == nil &&
			cached.BundleHash == "sha256:"+digest && cached.ScannerVersion == scannerVersion && cached.Source == source &&
			cached.SourceURL == sourceURL && cached.Trust == trust && cached.Skill == req.Skill && cached.ProviderKeys == keyed {
			cached.Fresh = false
			return Result{Skill: filepath.Base(req.Dir), Source: source, Trust: cached.Trust, Verdict: cached.Verdict, Findings: cached.Findings,
				ScannedAt: cached.ScannedAt, Summary: cached.Summary}, cached, nil
		}
	}
	result, err := scanSkill(req.Dir, source, trust, nil, req.Skill, keys)
	if err != nil {
		return Result{}, provenance{}, err
	}
	prov := attest(result, "sha256:"+digest, sourceURL, req.Skill, keyed)
	// Cache only if directory content remained unchanged during the scan.
	if file != "" {
		if after, err := contentDigest(req.Dir); err == nil && after == digest {
			if data, err := json.MarshalIndent(prov, "", "  "); err == nil {
				fsx.Write(file, append(data, '\n'), 0o644)
			}
		}
	}
	return result, prov, nil
}

// attest constructs a scan provenance record.
func attest(result Result, hash, sourceURL string, skill bool, keyed string) provenance {
	findings := result.Findings
	if findings == nil {
		findings = []skills.Finding{}
	}
	rules := []string{}
	for _, f := range findings {
		if !slices.Contains(rules, f.PatternID) {
			rules = append(rules, f.PatternID)
		}
	}
	slices.Sort(rules)
	return provenance{BundleHash: hash, ScannerVersion: scannerVersion, Source: result.Source, SourceURL: sourceURL, Verdict: result.Verdict,
		Trust: result.Trust, Skill: skill, ProviderKeys: keyed, Findings: findings, Rules: rules, ScannedAt: result.ScannedAt, Summary: result.Summary,
		Fresh: true}
}

// decide applies hub policy to a scan Result and returns (decision, explanation).
func decide(result Result, force bool) (string, string) {
	rules, ok := policy()[result.Trust]
	if !ok {
		rules = policy()["community"]
	}
	at := map[string]int{"safe": 0, "caution": 1, "dangerous": 2}
	index, ok := at[result.Verdict]
	if !ok {
		index = 2
	}
	decision, n := rules[index], len(result.Findings)
	found := strs.Count(n, "finding")
	verdict := strings.ToLower(verdictWord(result.Verdict))
	switch {
	case decision == "allow":
		if result.Trust == "builtin" && result.Verdict != "safe" {
			return "allow", "Allowed: official built-in skill (flagged patterns are informational)."
		}
		return "allow", fmt.Sprintf("Allowed: %s trust source with %s scan verdict.", result.Trust, verdict)
	case force && !result.unforceable():
		return "allow", fmt.Sprintf("Installed with --force despite %s verdict (%s).", verdict, found)
	case decision == "ask":
		return "ask", fmt.Sprintf("Requires confirmation: %s trust source with %s scan verdict (%s).", result.Trust, verdict, found)
	}
	blocked := fmt.Sprintf("Blocked: %s trust source with %s scan verdict (%s).", result.Trust, verdict, found)
	if result.unforceable() {
		return "block", blocked + " Force cannot override a dangerous verdict."
	}
	return "block", blocked + " Install with force to override."
}

// unforceable reports whether force cannot override the verdict (dangerous community or trusted skills).
func (result Result) unforceable() bool {
	return result.Verdict == "dangerous" && (result.Trust == "community" || result.Trust == "trusted")
}

// severityOrder ranks finding severities from most to least severe.
var severityOrder = sync.OnceValue(func() map[string]int { return map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3} })

func severityRank(severity string) int {
	if rank, ok := severityOrder()[severity]; ok {
		return rank
	}
	return 4
}

// report formats a user-readable scan summary with findings sorted by severity.
func report(result Result) string {
	lines := []string{fmt.Sprintf("Scan of %s (%s, %s trust): %s.", result.Skill, result.Source, result.Trust, verdictWord(result.Verdict))}
	if len(result.Findings) > 0 {
		sorted := slices.Clone(result.Findings)
		slices.SortStableFunc(sorted, func(a, b skills.Finding) int { return severityRank(a.Severity) - severityRank(b.Severity) })
		for _, f := range sorted {
			match := []rune(f.Match)
			lines = append(lines, fmt.Sprintf("  %s risk, %s, at %s:%d: “%s”", strs.Capital(f.Severity), f.Category, f.File, f.Line,
				string(match[:min(len(match), 60)])))
		}
		lines = append(lines, "")
	}
	_, reason := decide(result, false)
	return strings.Join(append(lines, reason), "\n")
}

// verdictWord capitalizes a verdict string.
func verdictWord(verdict string) string {
	switch verdict {
	case "safe":
		return "Safe"
	case "caution":
		return "Caution"
	case "dangerous":
		return "Dangerous"
	}
	return strs.Capital(verdict)
}

// structure checks a skill directory for symlink escapes, broken symlinks, oversized files, binaries, and unexpected executables.
func structure(dir string) []skills.Finding {
	var findings []skills.Finding
	add := func(id, severity, category, rel, match, description string) {
		findings = append(findings, skills.Finding{PatternID: id, Severity: severity, Category: category, File: rel, Match: match, Description: description})
	}
	root := fsx.Resolved(dir)
	count, total := 0, int64(0)
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		link := d.Type()&os.ModeSymlink != 0
		if !d.Type().IsRegular() && !link {
			return nil
		}
		count++
		if link {
			// Resolve dangling or looping symlinks with Python realpath semantics to detect directory escapes.
			target, err := fsx.Real(p)
			if err != nil {
				target = leadsTo(p)
			}
			switch {
			case !fsx.Within(target, root):
				add("symlink_escape", "critical", "traversal", rel, "symlink -> "+target, "symlink points outside the skill directory")
			case err != nil:
				add("broken_symlink", "medium", "traversal", rel, "broken symlink", "broken or circular symlink")
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		if info.Size() > maxFileKB*1024 {
			add("oversized_file", "medium", "structural", rel, fmt.Sprintf("%dKB", info.Size()/1024),
				fmt.Sprintf("file is %dKB (limit: %dKB)", info.Size()/1024, maxFileKB))
		}
		ext := suffixOf(p)
		if binaries()[ext] {
			add("binary_file", "critical", "structural", rel, "binary: "+ext, fmt.Sprintf("binary/executable file (%s) should not be in a skill", ext))
		}
		if !scripts()[ext] && executable(p, info.Mode()) {
			add("unexpected_executable", "medium", "structural", rel, "executable bit set", "file has executable permission but is not a recognized script type")
		}
		return nil
	})
	if count > maxFiles {
		add("too_many_files", "medium", "structural", "(directory)", fmt.Sprintf("%d files", count), fmt.Sprintf("skill has %d files (limit: %d)", count, maxFiles))
	}
	if total > maxTotalKB*1024 {
		add("oversized_skill", "low", "structural", "(directory)", fmt.Sprintf("%dKB total", total/1024),
			fmt.Sprintf("skill is %dKB total (limit: %dKB)", total/1024, maxTotalKB))
	}
	return findings
}

// windowsExecutables lists extensions treated as executable by CPython stat on Windows.
var windowsExecutables = sync.OnceValue(func() map[string]bool {
	return map[string]bool{".exe": true, ".bat": true, ".cmd": true, ".com": true}
})

// executable reports whether mode or Windows extension marks path as executable.
func executable(path string, mode os.FileMode) bool {
	if runtime.GOOS == "windows" {
		return windowsExecutables()[strings.ToLower(filepath.Ext(path))]
	}
	return mode&0o111 != 0
}

// leadsTo resolves a path following Python os.path.realpath(strict=False), handling missing components and symlink loops.
func leadsTo(path string) string {
	if real, err := fsx.Real(path); err == nil {
		return real
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	split := func(text string) []string {
		return strings.FieldsFunc(text, func(r rune) bool { return r == '/' || r == filepath.Separator })
	}
	// Stack of pending path components; link entries record the resolved prefix once their target finishes.
	type step struct{ name, link string }
	var rest []step
	push := func(names []string) {
		for i := len(names) - 1; i >= 0; i-- {
			rest = append(rest, step{name: names[i]})
		}
	}
	volume := filepath.VolumeName(path)
	done := volume + string(filepath.Separator)
	push(split(path[len(volume):]))
	// Resolved targets for visited symlinks; empty while currently expanding.
	seen := map[string]string{}
	for len(rest) > 0 {
		s := rest[len(rest)-1]
		rest = rest[:len(rest)-1]
		switch {
		case s.link != "":
			seen[s.link] = done
			continue
		case s.name == ".":
			continue
		case s.name == "..":
			done = filepath.Dir(done)
			continue
		}
		next := filepath.Join(done, s.name)
		info, err := os.Lstat(next)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			done = next
			continue
		}
		if resolved, ok := seen[next]; ok {
			done = cmp.Or(resolved, next)
			continue
		}
		target, err := os.Readlink(next)
		if err != nil {
			done = next
			continue
		}
		if filepath.VolumeName(target) != "" && !filepath.IsAbs(target) {
			// Resolve Windows drive-relative paths against the current working directory.
			if abs, err := filepath.Abs(target); err == nil {
				target = abs
			}
		}
		switch at := filepath.VolumeName(target); {
		case at != "":
			done, target = at+string(filepath.Separator), target[len(at):]
		case target != "" && (target[0] == '/' || target[0] == filepath.Separator):
			done = filepath.VolumeName(done) + string(filepath.Separator)
		}
		seen[next] = ""
		rest = append(rest, step{link: next})
		push(split(target))
	}
	return done
}

// sourcePrefixes lists skills.sh prefixes that do not affect trust level.
var sourcePrefixes = []string{"skills-sh/", "skills.sh/", "skils-sh/", "skils.sh/"}

// trustOf derives the trust level for a scan source string.
func trustOf(source string) string {
	src := stripPrefix(source, sourcePrefixes)
	switch src {
	case "agent-created":
		return "agent-created"
	case "official":
		return "builtin"
	}
	for repo := range trustedRepos() {
		if src == repo || strings.HasPrefix(src, repo+"/") {
			return "trusted"
		}
	}
	return "community"
}

// verdictOf maps findings to dangerous (critical), caution (high), or safe.
func verdictOf(findings []skills.Finding) string {
	verdict := "safe"
	for _, f := range findings {
		switch f.Severity {
		case "critical":
			return "dangerous"
		case "high":
			verdict = "caution"
		}
	}
	return verdict
}

// summary returns a one-line scan summary naming verdict and finding categories.
func summary(name, verdict string, findings []skills.Finding) string {
	if len(findings) == 0 {
		return name + ": clean scan, no threats detected"
	}
	var categories []string
	for _, f := range findings {
		if !slices.Contains(categories, f.Category) {
			categories = append(categories, f.Category)
		}
	}
	slices.Sort(categories)
	return fmt.Sprintf("%s: %s, %s in %s", name, verdict, strs.Count(len(findings), "finding"), strings.Join(categories, ", "))
}
