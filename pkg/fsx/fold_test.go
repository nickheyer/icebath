package fsx

import "testing"

// Verify FoldAll gives one form to names that a case-insensitive or normalizing volume stores as one, on every platform, and keeps
// different names apart. The accented names are built from code points: a decomposed e with a combining acute accent against a
// precomposed capital E with acute, and a sharp s against its full case folding.
func TestFoldAllJoinsNamesAVolumeCouldStoreAsOne(t *testing.T) {
	decomposed := "cafe" + string(rune(0x301)) + "/notes.md"
	precomposed := "CAF" + string(rune(0xc9)) + "/NOTES.md"
	for a, b := range map[string]string{
		".USAGE.json":      ".usage.json",
		"Ops/LOCKED-SKILL": "ops/locked-skill",
		"STRASSE":          "stra" + string(rune(0xdf)) + "e",
		decomposed:         precomposed,
	} {
		if FoldAll(a) != FoldAll(b) {
			t.Errorf("FoldAll(%q) = %q and FoldAll(%q) = %q, want one form", a, FoldAll(a), b, FoldAll(b))
		}
	}
	for a, b := range map[string]string{".usage.json": ".usage.json.bak", "locked-skill": "locked-skill-2"} {
		if FoldAll(a) == FoldAll(b) {
			t.Errorf("FoldAll(%q) and FoldAll(%q) are both %q", a, b, FoldAll(a))
		}
	}
}
