//go:build !windows

package skills

import "testing"

// Verify mbcs, oem, and Windows cpXXXX names do not resolve on non-Windows platforms.
func TestCodePagesOutsideWindows(t *testing.T) {
	for _, name := range []string{"mbcs", "oem", "ansi", "dbcs", "cp65000", "cp28591", "cp20127"} {
		if _, ok := lookupCodec(name); ok {
			t.Errorf("%s unexpectedly resolved to a codec", name)
		}
		if texts, findings := decodedViews([]byte("# coding: "+name+"\nx = '\xe9'\n"), "run.py", ".py"); len(texts) != 1 ||
			len(findings) != 1 || findings[0].PatternID != "invalid_utf8" {
			t.Errorf("%s: %q %+v", name, texts, findings)
		}
	}
}
