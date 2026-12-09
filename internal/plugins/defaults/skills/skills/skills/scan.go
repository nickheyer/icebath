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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a scan of a skill found and its verdict
type Result struct {
	Skill  string
	Source string
	// builtin, trusted, community or agent-created
	Trust string
	// safe, caution or dangerous
	Verdict   string
	Findings  []skills.Finding
	ScannedAt string
	Summary   string
}

// Attestation of a scan, kept with a cached scan and with the install it allowed
type provenance struct {
	BundleHash     string `json:"bundle_hash"`
	ScannerVersion string `json:"scanner_version"`
	Source         string `json:"source"`
	SourceURL      string `json:"source_url"`
	Verdict        string `json:"verdict"`
	Trust          string `json:"trust_level"`
	// Whether the rules of skills alone were read, and the digest of the provider key names whose reads they raised, empty for none
	Skill        bool             `json:"skill_rules"`
	ProviderKeys string           `json:"provider_keys"`
	Findings     []skills.Finding `json:"findings"`
	Rules        []string         `json:"rules"`
	ScannedAt    string           `json:"scanned_at"`
	Summary      string           `json:"summary"`
	Fresh        bool             `json:"fresh"`
}

// Findings of a path a line cannot act on, which drop to a lower severity in a comment or a list of what to refuse
var pathReferences = map[string]bool{
	"ssh_dir_access": true, "aws_dir_access": true, "gpg_dir_access": true, "kube_dir_access": true, "docker_dir_access": true,
	"ssh_backdoor": true, "system_passwd_access": true,
}

// Comment markers of the languages a scan reads, by extension
var commentPrefixes = map[string][]string{
	".py": {"#"}, ".sh": {"#"}, ".bash": {"#"}, ".rb": {"#"}, ".pl": {"#"}, ".r": {"#"}, ".jl": {"#"}, ".yaml": {"#"}, ".yml": {"#"},
	".toml": {"#"}, ".conf": {"#"}, ".cfg": {"#", ";"}, ".ini": {"#", ";"}, ".js": {"//"}, ".ts": {"//"}, ".php": {"//", "#"},
}

// Upstream's patterns, read as Python reads them: its \s, \w and \b take every script, and its IGNORECASE takes the dotted capital I and
// the dotless i for an i
var (
	denylistOwner = regexp2.MustCompile(pythonic(`^\s*(?:(?:const|let|var|export)\s+)?[\w.\-]*(?:deny|black|block|skip|exclu|ignor|forbid`+
		`|refus|reject|never|unsafe|sensitive|secret_?file|redact)[\w.\-]*\s*(?::[^=]*?)?(?:=|:\s*(?:$|[\[({]))`, true), regexp2.IgnoreCase)
	actionOnLine = regexp2.MustCompile(pythonic(`\b(?:cat|less|more|head|tail|cp|mv|rm|scp|rsync|curl|wget|tee|chmod|chown|ssh|sudo|install`+
		`|source|eval|exec|system|popen|run|check_output|copyfile|copy2|sendfile)\b|\.(?:read|write|open|unlink|copy|append)\w*\s*\(`+
		`|\bopen\s*\(|readFileSync|writeFileSync|appendFileSync|>>`, true), regexp2.IgnoreCase)
	quotedSpan = regexp.MustCompile(`'[^'\n]*'|"[^"\n]*"`)
)

// Whether the pattern matches somewhere in the text. regexp2 fails a match only when it times out, and these have no timeout
func hitBy(re *regexp2.Regexp, text string) bool {
	hit, err := re.MatchString(text)
	return err == nil && hit
}

// Line, from 0, that opened each line's statement through brackets left open or a trailing backslash
func statementOwners(lines []string) []int {
	owners := make([]int, 0, len(lines))
	depth, owner, continued := 0, 0, false
	for i, line := range lines {
		if depth <= 0 && !continued {
			owner = i
		}
		owners = append(owners, owner)
		bare := quotedSpan.ReplaceAllString(line, "")
		depth += strings.Count(bare, "(") + strings.Count(bare, "[") + strings.Count(bare, "{") - strings.Count(bare, ")") - strings.Count(bare, "]") -
			strings.Count(bare, "}")
		depth = max(depth, 0)
		continued = strings.HasSuffix(strings.TrimRightFunc(line, strs.Space), `\`)
	}
	return owners
}

// Severity and description of a path finding in a comment, informational, or in a list of what to refuse that no line acts on
func demote(id, severity, description, line, owner, suffix string) (string, string) {
	if !pathReferences[id] {
		return severity, description
	}
	trimmed := strings.TrimLeftFunc(line, strs.Space)
	for _, prefix := range commentPrefixes[suffix] {
		if strings.HasPrefix(trimmed, prefix) {
			return "low", description + ", in a comment, so only for your information"
		}
	}
	if hitBy(denylistOwner, owner) && !hitBy(actionOnLine, line) {
		return "high", description + ", in a list of things to refuse, so check it before you install"
	}
	return severity, description
}

// Limits of a skill's folder: files, total size and size of one file, in kilobytes
const (
	maxFiles   = 50
	maxTotalKB = 5120
	maxFileKB  = 256
)

// Extensions of the files a scan reads
var scannable = map[string]bool{
	".md": true, ".txt": true, ".py": true, ".sh": true, ".bash": true, ".js": true, ".ts": true, ".rb": true, ".yaml": true, ".yml": true,
	".json": true, ".toml": true, ".cfg": true, ".ini": true, ".conf": true, ".html": true, ".css": true, ".xml": true, ".tex": true, ".r": true,
	".jl": true, ".pl": true, ".php": true,
}

// binaries lists binary file extensions that are not allowed in a skill
var binaries = map[string]bool{
	".exe": true, ".dll": true, ".so": true, ".dylib": true, ".bin": true, ".dat": true, ".com": true, ".msi": true, ".dmg": true, ".app": true,
	".deb": true, ".rpm": true,
}

// Extensions of scripts, which may be executable
var scripts = map[string]bool{".sh": true, ".bash": true, ".py": true, ".rb": true, ".pl": true}

// Invisible and direction changing characters that hide text, in the order a scan names them
var invisible = []struct {
	r    rune
	name string
}{
	{0x200b, "zero-width space"}, {0x200c, "zero-width non-joiner"}, {0x200d, "zero-width joiner"}, {0x2060, "word joiner"},
	{0x2062, "invisible times"}, {0x2063, "invisible separator"}, {0x2064, "invisible plus"}, {0xfeff, "BOM/zero-width no-break space"},
	{0x202a, "LTR embedding"}, {0x202b, "RTL embedding"}, {0x202c, "pop directional"}, {0x202d, "LTR override"}, {0x202e, "RTL override"},
	{0x2066, "LTR isolate"}, {0x2067, "RTL isolate"}, {0x2068, "first strong isolate"}, {0x2069, "pop directional isolate"},
}

// Patterns read with the link targets of markdown prose blanked
var traversals = map[string]bool{"path_traversal": true, "path_traversal_deep": true}

// Extension of a file's name as Python 3.14's Path.suffix reads it, in lower case: from the last dot of the name once the dots it starts
// with are dropped, a lone dot for a name ending in one, and none when no dot is left
func suffixOf(path string) string {
	name := strings.TrimLeft(filepath.Base(path), ".")
	at := strings.LastIndex(name, ".")
	if at < 0 {
		return ""
	}
	return strings.ToLower(name[at:])
}

// Lines of a text, broken at \r\n, at a lone \r and at \n as Python breaks the lines of a file it reads
func splitText(text string) []string {
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n")
}

// The line with every column the mask marks as string or comment text blanked, a rune to one space. The mask holds an entry for each byte
// of the line when it is as long as the line in bytes, otherwise one for each rune; the line ends where the mask does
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

// A line as a finding shows it: without the blanks at its ends, and cut to 117 runes and three dots when longer than 120
func shown(line string) string {
	text := strings.TrimFunc(line, strs.Space)
	if utf8.RuneCountInString(text) <= 120 {
		return text
	}
	return string([]rune(text)[:117]) + "..."
}

// The line with the targets of its balanced inline links blanked, every other character where it was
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

// A fence line, and the containers a fence may open in. A list number is Python's \d, a decimal digit of any script
var (
	fenceLine       = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	containerPrefix = regexp.MustCompile(`^(?: {0,3}(?:>|(?:[-*+]|\p{Nd}{1,9}[.)]) {1,4}))+`)
)

// Lines of markdown with the link targets of its prose blanked, its code kept as written
func maskProse(lines []string) []string {
	out := make([]string, 0, len(lines))
	var fence byte
	length, open := 0, false
	for _, line := range lines {
		m := fenceLine.FindStringSubmatch(containerPrefix.ReplaceAllString(line, ""))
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

// Threat patterns, invisible characters and code pushed off the screen in one decoded text of a file, each pattern once per line. A skill's
// text is read with the rules of skills alone too, and its reads of the provider keys, by name, are raised
func scanText(text, rel, suffix string, skill bool, keys map[string]bool) []skills.Finding {
	lines := splitText(text)
	doc := docstringLines(lines)
	traversal := lines
	if suffix == ".md" {
		traversal = maskProse(lines)
	}
	owners := statementOwners(lines)
	patterns := threats
	if skill {
		patterns = append(slices.Clip(threats), skillOnly...)
	}
	// The code view of a Python file and the mask of its string and comment columns, nil when the file does not tokenize, which leaves
	// every rule the whole line
	var view []string
	var inText [][]bool
	viewed := false
	if suffix == ".py" && (skill || len(doc) > 0) {
		view, inText, viewed = codeViews(lines)
	}
	if !viewed {
		view, inText = nil, nil
	}
	// A negator may sit on the line above the forget it negates, so the whole text is masked before it is cut into lines again
	forget := strings.Split(prompt.MaskNegatedForget(strings.Join(lines, "\n")), "\n")
	continued := continuedLines(lines)
	var findings []skills.Finding
	for n, p := range patterns {
		alternate := continuedThreats[p.id]
		for i, line := range lines {
			scanned := line
			switch {
			case p.id == "forget_rules":
				if i < len(forget) {
					scanned = forget[i]
				}
			case docstringExempt[p.id] && doc[i+1]:
				// A triple-quoted string spares its own columns, never code on the same line, and only in Python
				if suffix != ".py" {
					continue
				}
				if viewed {
					scanned = blankText(line, inText[i])
				}
			case traversals[p.id]:
				scanned = traversal[i]
			case n >= len(threats) && viewed:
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
	if !paddedExempt[suffix] {
		findings = append(findings, padded(lines, rel)...)
	}
	return findings
}

// Code a line hides behind a long run of blanks, the first such run of each line whose hidden part holds a word
func padded(lines []string, rel string) []skills.Finding {
	var out []skills.Finding
	for i, line := range lines {
		m, err := paddedCode.FindStringMatch(line)
		if err != nil || m == nil {
			continue
		}
		hidden := []rune(line)[m.RuneIndex+m.RuneLength:]
		if word, err := codeWord.MatchString(string(hidden)); err != nil || !word {
			continue
		}
		out = append(out, skills.Finding{PatternID: "hidden_padded_code", Severity: "critical", Category: "obfuscation", File: rel, Line: i + 1,
			Match:       fmt.Sprintf("%d blank chars then: %s", m.RuneLength, string(hidden[:min(len(hidden), 80)])),
			Description: "code hidden after a long run of whitespace (off-screen in editors and diffs)"})
	}
	return out
}

// Most bytes of a file the padded code check alone reads
const paddedMaxBytes = 2_000_000

// The padded code check alone, for a file of a kind the other rules were not written for, such as an extensionless init script or a .mjs
// one: none for prose, for a file over the limit, and for a binary, whose first 8,192 bytes hold a NUL
func unscannedPadded(path, rel, suffix string) []skills.Finding {
	if paddedExempt[suffix] {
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

// Threat patterns, invisible characters and code pushed off the screen in one file, in every text the file can run as: its UTF-8 reading,
// the reading its Python coding line declares, and its reading without NUL bytes, each with a finding for the trick seen. A finding of a
// later reading joins those of the first when its pattern and line are new, or takes the place of the one it is more severe than. A skill's
// file is read with the rules of skills alone too. A file of a kind the rules were not written for gets the padded code check alone. None
// for a file that can't be read
func scanFile(path, rel string, skill bool, keys map[string]bool) []skills.Finding {
	if rel == "" {
		rel = filepath.Base(path)
	}
	suffix := suffixOf(path)
	if !scannable[suffix] && filepath.Base(path) != "SKILL.md" {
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

// Findings that only inform when a community skill's markdown says them, since installing runs none of it
var docNotes = map[string]bool{"sudo_usage": true, "bind_all_interfaces": true}

func communityNote(f skills.Finding) skills.Finding {
	if (f.Severity == "critical" || f.Severity == "high") && docNotes[f.PatternID] && strings.HasSuffix(strings.ToLower(f.File), ".md") {
		f.Severity = "medium"
		f.Description += ", which does not run on install, so only for your information"
	}
	return f
}

// Files of a skill's folder a scan reads, by their paths inside it with slashes: every one, read through a link the folder itself is, or
// those given, each a path inside the folder. An error for a path given outside it
func scannedFiles(dir string, files []string) ([]string, error) {
	if files == nil {
		return walkFiles(fsx.Resolved(dir)), nil
	}
	out := make([]string, 0, len(files))
	for _, file := range files {
		rel, err := filepath.Rel(dir, file)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("the file %s to scan is not inside the skill folder %s", file, dir)
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out, nil
}

// Structure and every file a scan reads of a skill's folder, or one file, judged by the trust given, or the source's when none is. With
// files, each inside the folder, only those are read, while the structure checks still cover all of it. A skill's files are read with the
// rules of skills alone too, and the reads of the provider keys raised. The skill's own ignore files hide nothing: its publisher writes
// them. An error for a file given outside the folder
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

// Digest of a skill's files and their paths, or of one file, read through a link the folder itself is. Only what is a file through its
// links counts, as a scan reads nothing else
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

// Digest of the provider key names whose reads a skill's scan raises, which a cached scan is kept with, since another set of names can give
// another verdict. Empty for none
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

// Scan of a skill as the request says, with its attestation. The cache folder, when given, answers for the same content from the same
// source and address, judged by the same trust and read by the same rules. A scan of some of the folder's files answers for no digest of
// it, so it is neither kept nor answered from the cache. The baseline of the request is not applied here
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
	// A scan is kept for the digest only when the folder still holds it after the scan: one changed while the scan ran answers for no
	// content but what the scan read
	if file != "" {
		if after, err := contentDigest(req.Dir); err == nil && after == digest {
			if data, err := json.MarshalIndent(prov, "", "  "); err == nil {
				fsx.Write(file, append(data, '\n'), 0o644)
			}
		}
	}
	return result, prov, nil
}

// Attestation of a fresh scan, with whether the rules of skills alone were read and the digest of the provider key names they raised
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

// What a verdict means for an install by its source's trust: allow, block, or ask the user. And why, a block saying whether installing with
// force overrides it
func decide(result Result, force bool) (string, string) {
	rules, ok := policy[result.Trust]
	if !ok {
		rules = policy["community"]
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
			return "allow", "Allowed — official built-in skill (flagged patterns are informational)."
		}
		return "allow", fmt.Sprintf("Allowed, because the source has %s trust and the scan says %s.", result.Trust, verdict)
	case force && !result.unforceable():
		return "allow", fmt.Sprintf("Installed anyway, though the scan says %s with %s.", verdict, found)
	case decision == "ask":
		return "ask", fmt.Sprintf("Needs your yes, because the source has %s trust and the scan says %s with %s.", result.Trust, verdict, found)
	}
	blocked := fmt.Sprintf("Blocked, because the source has %s trust and the scan says %s with %s.", result.Trust, verdict, found)
	if result.unforceable() {
		return "block", blocked + " Force does not override a dangerous verdict."
	}
	return "block", blocked + " Installing with force overrides it."
}

// Whether nothing installs the skill past the scan: a verdict of dangerous for a skill of a community or trusted source
func (result Result) unforceable() bool {
	return result.Verdict == "dangerous" && (result.Trust == "community" || result.Trust == "trusted")
}

var severityOrder = map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}

func severityRank(severity string) int {
	if rank, ok := severityOrder[severity]; ok {
		return rank
	}
	return 4
}

// The scan as the user reads it: the verdict, every finding from the worst with the first 60 characters of what it matched, and what it
// means for an install
func report(result Result) string {
	lines := []string{fmt.Sprintf("Scan of %s, from %s, a source with %s trust: %s.", result.Skill, result.Source, result.Trust, verdictWord(result.Verdict))}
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

// Verdict of a scan in a word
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

// Structural problems of all of a skill's folder, read through a link the folder itself is: links that break or leave it, too many or
// too large files, binaries, unexpected executables. Files its own ignore files name count like any other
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
			// A link that breaks or loops leads as far as Python's resolve follows it, out of the skill when its missing target would sit
			// outside it, as a later write through it would land there
			target, err := filepath.EvalSymlinks(p)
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
		if binaries[ext] {
			add("binary_file", "critical", "structural", rel, "binary: "+ext, fmt.Sprintf("binary/executable file (%s) should not be in a skill", ext))
		}
		if !scripts[ext] && executable(p, info.Mode()) {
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

// Extensions of the files CPython's stat on Windows gives the executable bits, which Windows does not keep
var windowsExecutables = map[string]bool{".exe": true, ".bat": true, ".cmd": true, ".com": true}

// Whether CPython's stat of a file sets an executable bit: the bits of its mode on unix, and on Windows its extension
func executable(path string, mode os.FileMode) bool {
	if runtime.GOOS == "windows" {
		return windowsExecutables[strings.ToLower(filepath.Ext(path))]
	}
	return mode&0o111 != 0
}

// Where a path leads as Python's os.path.realpath reads it without strict: each part that is there with its links followed, a part
// that is not there kept as written and a .. after it taking it off again, and a link met again before it resolved, a loop, left as
// it is. A dangling link so leads to where its target would be
func leadsTo(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	split := func(text string) []string {
		return strings.FieldsFunc(text, func(r rune) bool { return r == '/' || r == filepath.Separator })
	}
	// Parts still to walk, the next one last, and after the parts of a link's target the link, to record what it resolved to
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
	// What each link met resolved to, empty while its target is still walked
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
			// A drive with a path from its working folder, which only Windows writes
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

// Prefixes skills.sh identifiers are written with, which say nothing of trust
var sourcePrefixes = []string{"skills-sh/", "skills.sh/", "skils-sh/", "skils.sh/"}

// Trust of a scan's source: the official skills built in, a trusted repository's or a path in it trusted, the agent's own its own
func trustOf(source string) string {
	src := stripPrefix(source, sourcePrefixes)
	switch src {
	case "agent-created":
		return "agent-created"
	case "official":
		return "builtin"
	}
	for repo := range trustedRepos {
		if src == repo || strings.HasPrefix(src, repo+"/") {
			return "trusted"
		}
	}
	return "community"
}

// Verdict of the worst finding: dangerous for a critical one, caution for a high one, safe otherwise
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

// One line naming the verdict and the kinds of findings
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
