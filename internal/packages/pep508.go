package packages

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// requirement is a parsed PEP 508 dependency specifier.
type requirement struct {
	// Distribution name as written, and its normalized form.
	name, key string
	// Requested optional features (the bracketed extras).
	extras []string
	// Comma-separated PEP 440 version clauses, or "" for any version.
	specifier string
	// Direct reference URL, for name @ url requirements.
	url string
	// Environment marker expression, or "" when unconditional.
	marker string
}

// requirementSyntax splits a PEP 508 specifier into name, extras, version or URL, and marker.
var requirementSyntax = lazyRegexp(`^\s*([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(?:\[([^\]]*)\])?\s*(?:@\s*(\S+)|\(?\s*([^;()]*?)\s*\)?)\s*(?:;\s*(.*))?$`)

// parseRequirement parses a PEP 508 dependency specifier.
func parseRequirement(spec string) (requirement, error) {
	m := requirementSyntax().FindStringSubmatch(spec)
	if m == nil {
		return requirement{}, fmt.Errorf("%q is not a valid requirement", spec)
	}
	r := requirement{name: m[1], key: normalName(m[1]), url: m[3], specifier: strings.TrimSpace(m[4]), marker: strings.TrimSpace(m[5])}
	for _, extra := range strings.Split(m[2], ",") {
		if extra = strings.TrimSpace(extra); extra != "" {
			r.extras = append(r.extras, normalName(extra))
		}
	}
	return r, nil
}

// String renders the requirement without its marker.
func (r requirement) String() string {
	var b strings.Builder
	b.WriteString(r.name)
	if len(r.extras) > 0 {
		b.WriteByte('[')
		b.WriteString(strings.Join(r.extras, ","))
		b.WriteByte(']')
	}
	switch {
	case r.url != "":
		b.WriteString(" @ ")
		b.WriteString(r.url)
	case r.specifier != "":
		b.WriteString(r.specifier)
	}
	return b.String()
}

// applies evaluates the requirement's marker against env, treating an unconditional requirement as applying.
func (r requirement) applies(env map[string]string) (bool, error) {
	if r.marker == "" {
		return true, nil
	}
	return evalMarker(r.marker, env)
}

// specifierClause splits one PEP 440 clause into operator and version.
var specifierClause = lazyRegexp(`^\s*(~=|===|==|!=|<=|>=|<|>)\s*(\S+)\s*$`)

// satisfies reports whether version meets every clause of a PEP 440 specifier, allowing prereleases. A version or clause that
// cannot be parsed is not provably wrong, so it satisfies.
func satisfies(version, specifier string) bool {
	if strings.TrimSpace(specifier) == "" {
		return true
	}
	have, ok := parseVersion(version)
	if !ok {
		return true
	}
	clausePattern := specifierClause()
	for _, clause := range strings.Split(specifier, ",") {
		m := clausePattern.FindStringSubmatch(clause)
		if m == nil {
			continue
		}
		op, want := m[1], m[2]
		if op == "===" {
			if !strings.EqualFold(strings.TrimSpace(version), want) {
				return false
			}
			continue
		}
		if prefix, wild := strings.CutSuffix(want, ".*"); wild && (op == "==" || op == "!=") {
			base, ok := parseVersion(prefix)
			if !ok {
				continue
			}
			if have.matchesPrefix(base) != (op == "==") {
				return false
			}
			continue
		}
		target, ok := parseVersion(want)
		if !ok {
			continue
		}
		if !have.meets(op, target) {
			return false
		}
	}
	return true
}

// pep440 is a parsed PEP 440 version.
type pep440 struct {
	epoch   int
	release []int
	// Pre-release phase (0 alpha, 1 beta, 2 release candidate) and number. The phase is -1 for a final release.
	phase, pre int
	// Post-release and development release numbers, -1 when absent.
	post, dev int
	// Local version label, lower case, or "".
	local string
}

// versionSyntax is PEP 440's permissive version grammar, applied to the lower-cased text.
var versionSyntax = lazyRegexp(`^v?(?:(\d+)!)?(\d+(?:\.\d+)*)(?:[-_.]?(a|b|c|rc|alpha|beta|pre|preview)[-_.]?(\d+)?)?` +
	`(?:-(\d+)|[-_.]?(post|rev|r)[-_.]?(\d+)?)?(?:[-_.]?(dev)[-_.]?(\d+)?)?(?:\+([a-z0-9]+(?:[-_.][a-z0-9]+)*))?$`)

// parseVersion parses a PEP 440 version.
func parseVersion(text string) (pep440, bool) {
	m := versionSyntax().FindStringSubmatch(strings.ToLower(strings.TrimSpace(text)))
	if m == nil {
		return pep440{}, false
	}
	number := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	v := pep440{epoch: number(m[1]), phase: -1, post: -1, dev: -1, local: m[10]}
	for _, part := range strings.Split(m[2], ".") {
		v.release = append(v.release, number(part))
	}
	switch m[3] {
	case "":
	case "a", "alpha":
		v.phase, v.pre = 0, number(m[4])
	case "b", "beta":
		v.phase, v.pre = 1, number(m[4])
	default:
		v.phase, v.pre = 2, number(m[4])
	}
	switch {
	case m[5] != "":
		v.post = number(m[5])
	case m[6] != "":
		v.post = number(m[7])
	}
	if m[8] != "" {
		v.dev = number(m[9])
	}
	return v, true
}

// public returns v without its local label.
func (v pep440) public() pep440 {
	v.local = ""
	return v
}

// prerelease reports whether v is a pre-release or a development release.
func (v pep440) prerelease() bool { return v.phase >= 0 || v.dev >= 0 }

// compareRelease compares two release segments, padding the shorter with zeros.
func compareRelease(a, b []int) int {
	for i := range max(len(a), len(b)) {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return cmp.Compare(x, y)
		}
	}
	return 0
}

// ComparePython compares two versions of a Python package the way PEP 440 orders them: negative when a comes before b, zero when
// they are the same release, positive when a comes after. It reports false when either text is not a version in that form.
func ComparePython(a, b string) (int, bool) {
	first, ok := parseVersion(a)
	if !ok {
		return 0, false
	}
	second, ok := parseVersion(b)
	if !ok {
		return 0, false
	}
	return first.compare(second), true
}

// compare orders two versions the way PEP 440 does: epoch, release, then pre-release (a development release of a final release
// sorts before its pre-releases), post-release, development release, and local label.
func (v pep440) compare(o pep440) int {
	if c := cmp.Compare(v.epoch, o.epoch); c != 0 {
		return c
	}
	if c := compareRelease(v.release, o.release); c != 0 {
		return c
	}
	// Ranks place a bare development release first and a final release after every pre-release.
	pre := func(x pep440) [2]int {
		switch {
		case x.phase < 0 && x.post < 0 && x.dev >= 0:
			return [2]int{-1, 0}
		case x.phase < 0:
			return [2]int{3, 0}
		}
		return [2]int{x.phase, x.pre}
	}
	pa, pb := pre(v), pre(o)
	if c := cmp.Compare(pa[0], pb[0]); c != 0 {
		return c
	}
	if c := cmp.Compare(pa[1], pb[1]); c != 0 {
		return c
	}
	if c := cmp.Compare(v.post, o.post); c != 0 {
		return c
	}
	// A release without a development segment sorts after its development releases.
	dev := func(x pep440) int {
		if x.dev < 0 {
			return math.MaxInt
		}
		return x.dev
	}
	if c := cmp.Compare(dev(v), dev(o)); c != 0 {
		return c
	}
	return compareLocal(v.local, o.local)
}

// compareLocal orders local labels: none sorts first, and segment by segment a number sorts after text and numbers compare by value.
func compareLocal(a, b string) int {
	if a == "" || b == "" {
		return cmp.Compare(len(a), len(b))
	}
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '-' || r == '_' })
	}
	as, bs := split(a), split(b)
	for i := range min(len(as), len(bs)) {
		x, xErr := strconv.Atoi(as[i])
		y, yErr := strconv.Atoi(bs[i])
		switch {
		case xErr == nil && yErr == nil:
			if c := cmp.Compare(x, y); c != 0 {
				return c
			}
		case xErr == nil:
			return 1
		case yErr == nil:
			return -1
		default:
			if c := strings.Compare(as[i], bs[i]); c != 0 {
				return c
			}
		}
	}
	return cmp.Compare(len(as), len(bs))
}

// matchesPrefix reports whether v matches the prefix clause ==base.*: same epoch, and v's release starts with base's release once v
// is padded to base's length.
func (v pep440) matchesPrefix(base pep440) bool {
	if v.epoch != base.epoch {
		return false
	}
	for i, n := range base.release {
		have := 0
		if i < len(v.release) {
			have = v.release[i]
		}
		if have != n {
			return false
		}
	}
	return true
}

// meets reports whether v satisfies the clause op target, with pre-releases allowed, following PEP 440's version matching and
// exclusive ordered comparison rules.
func (v pep440) meets(op string, target pep440) bool {
	// A clause without a local label matches any local build of the version it names.
	candidate := v
	if target.local == "" {
		candidate = v.public()
	}
	switch op {
	case "==":
		return candidate.compare(target) == 0
	case "!=":
		return candidate.compare(target) != 0
	case "<=":
		return v.public().compare(target) <= 0
	case ">=":
		return v.public().compare(target) >= 0
	case "<":
		// <V excludes pre-releases of V itself unless V is one.
		if v.public().compare(target) >= 0 {
			return false
		}
		return target.prerelease() || !v.prerelease() || compareRelease(v.release, target.release) != 0 || v.epoch != target.epoch
	case ">":
		// >V excludes post-releases and local builds of V itself unless V is a post-release.
		if v.public().compare(target) <= 0 {
			return false
		}
		if target.post < 0 && v.post >= 0 && v.epoch == target.epoch && compareRelease(v.release, target.release) == 0 && v.phase == target.phase &&
			v.pre == target.pre {
			return false
		}
		return true
	case "~=":
		// A compatible-release clause needs at least two release segments. A shorter one is malformed and judges nothing.
		if len(target.release) < 2 {
			return true
		}
		if v.public().compare(target) < 0 {
			return false
		}
		prefix := target
		prefix.release = target.release[:len(target.release)-1]
		return v.matchesPrefix(prefix)
	}
	return false
}

// withExtra returns a copy of env whose extra marker variable is name.
func withExtra(env map[string]string, name string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	out["extra"] = name
	return out
}

// featureRequirements returns what a distribution requires only for feature, judged by markers that mention that extra.
func featureRequirements(requires []string, feature string, env map[string]string) []requirement {
	var out []requirement
	for _, spec := range requires {
		r, err := parseRequirement(spec)
		if err != nil || r.marker == "" {
			continue
		}
		always, err1 := r.applies(withExtra(env, ""))
		selected, err2 := r.applies(withExtra(env, feature))
		if err1 != nil || err2 != nil || always || !selected {
			continue
		}
		// The marker only selected the requirement for the feature, and what remains of it is unconditional.
		r.marker = ""
		out = append(out, r)
	}
	return out
}
