package redact

import (
	"slices"
	"strings"
	"testing"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// madeUp are token shapes that stand in for what plugins declare. None belongs to a real service; each has the structure of a kind
// of key real services use: a prefix led by a digit with slashes in it, a dotted prefix with an optional one-letter segment, short
// segments before a long body, a prefix that a longer built-in prefix shares, and prefixes that mask even when glued to a name.
var madeUp = []Shape{
	{Expr: `9//9[A-Za-z0-9_-]{20,}`, Glued: true},
	{Expr: `zq47\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, Glued: true},
	{Expr: `ZQCSPX-[A-Za-z0-9_-]{8,}`, Glued: true},
	{Expr: `ZQ\.[A-Za-z0-9_-]{40,}`},
	{Expr: `zapp-\p{Nd}+-[A-Za-z0-9-]{10,}`},
	{Expr: `zox[baprs]-[A-Za-z0-9-]{10,}`},
	{Expr: `zvly-(?:[A-Za-z0-9]{1,8}-){0,3}[A-Za-z0-9]{10,}`},
	{Expr: `zf_[A-Za-z0-9]{10,}`},
	{Expr: `zsk_[A-Za-z0-9]{10,}`},
	{Expr: `zxa_[A-Za-z0-9]{10,}`},
	{Expr: `zc-[A-Za-z0-9]{10,}`},
	{Expr: `rk_[A-Za-z0-9_]{10,}`},
	{Expr: `zw-[A-Za-z0-9]{30,}`},
	{Expr: `zw_[A-Za-z0-9]{30,}`},
	{Expr: `zpk_[A-Za-z0-9]{30,}`},
	{Expr: `zzi-[A-Za-z0-9]{30,}`},
	{Expr: `zk-lf-[A-Za-z0-9\-]{8,}`},
}

// Made-up keys no fixed prefix marks, one for each way a plugin can declare such a key: one that a fixed run opens even in the middle
// of a word, one whose first part is a run of hex digits a streamed reply has to hold back, and one an ordinary labelled value can
// look like, whose number stays readable.
var (
	madeUpOpened   = regexp2.MustCompile(`(?<![A-Za-z0-9_.-])wfa\.[A-Za-z0-9_-]{84}(?![A-Za-z0-9_-])`, regexp2.None)
	madeUpHex      = regexp2.MustCompile(`(?<![A-Za-z0-9_.~-])[0-9a-f]{24}~[A-Za-z0-9]{12,}(?![A-Za-z0-9_.~-])`, regexp2.None)
	madeUpNumbered = regexp2.MustCompile(`(?<![A-Za-z_\d])(\d{8,})!([-A-Za-z0-9_]{30,})`, regexp2.None)
)

// madeUpMasks are the declarations of the made-up keys no prefix marks.
var madeUpMasks = []Shape{
	{Title: "Made-up key that opens mid-word", Opens: []string{"wfa."}, Mask: func(text string, with func(string) string) string {
		return Replace(madeUpOpened, text, func(m *regexp2.Match) string { return with(m.String()) })
	}},
	{Title: "Made-up key that starts with hex digits", Begins: madeUpHexTail, Mask: func(text string, with func(string) string) string {
		return Replace(madeUpHex, text, func(m *regexp2.Match) string { return with(m.String()) })
	}},
	{Title: "Made-up numbered key", Loose: true, Mask: func(text string, _ func(string) string) string {
		return Replace(madeUpNumbered, text, func(m *regexp2.Match) string { return m.GroupByNumber(1).String() + "!***" })
	}},
}

// madeUpHexTail reports whether tail ends with 8 to 24 lowercase hex digits that stand apart from a longer name.
func madeUpHexTail(tail string) bool {
	run := len(tail) - len(strings.TrimRight(tail, "0123456789abcdef"))
	if run < 8 || run > 24 {
		return false
	}
	return run == len(tail) || !asciiAlnum(tail[len(tail)-run-1])
}

// madeUpAddresses are made-up URL forms that are themselves credentials, with the structures real services use: a path that ends in
// a number and then the secret, a path that ends in the secret, an optional subdomain, a secret that runs to the end of the path, and
// a secret carried as a query parameter behind bounded path segments.
var madeUpAddresses = []Shape{
	{Address: `(https?://hooks\.chat(?:-gov)?\.example\.?(?::\d+)?/workflows/[A-Z0-9]+/[A-Z0-9]+/\d+/)([A-Za-z0-9]{8,})`},
	{Address: `(https?://hooks\.chat(?:-gov)?\.example\.?(?::\d+)?/(?:services|workflows|triggers)/[A-Z0-9]+/[A-Z0-9]+/)(?!\d+/)([A-Za-z0-9]{8,})`},
	{Address: `(https?://(?:canary\.|ptb\.|www\.)?talk(?:app)?\.example\.?(?::\d+)?/api/(?:v\d+/)?webhooks/\d+/)([` + pyWord + `-]{8,})`},
	{Address: `(https?://[A-Za-z0-9.-]*\.?(?:webhook\.suite\.example\.?(?::\d+)?/webhookb2|outlook\.suite\.example\.?(?::\d+)?/webhook)/)` +
		`([` + pyWord + `@/%+=-]{8,})`},
	{Address: `(https?://[A-Za-z0-9.-]+\.(?:logic\.cloud\.example|api\.flowplatform\.example)\.?(?::\d+)?/` +
		`(?:[^?#"'<>/` + strs.SpaceClass + `]{1,128}/){0,8}workflows/[^?#"'<>` + strs.SpaceClass + `]{1,512}?\?` +
		`(?:[^#"'<>` + strs.SpaceClass + `]{0,1024}?&)?sig=)([A-Za-z0-9_%-]{8,})`},
}

// declare makes the masker take shapes, or every made-up one when none are given, as what plugins declare for the length of the
// test. It goes through the entry point the kernel uses, and fails the test when the masker refuses one.
func declare(t *testing.T, shapes ...Shape) {
	t.Helper()
	if len(shapes) == 0 {
		shapes = slices.Concat(madeUp, madeUpMasks, madeUpAddresses)
	}
	was := inForceMatcher.Load()
	t.Cleanup(func() { inForceMatcher.Store(was) })
	masks := New()
	masks.Declaring(func() []Shape { return shapes })
	masks.Refresh()
	for _, listed := range masks.Listed() {
		if listed.Declared && listed.Refused != "" {
			t.Fatalf("the masker refused the declared shape %s: %s", listed.Expr, listed.Refused)
		}
	}
}
