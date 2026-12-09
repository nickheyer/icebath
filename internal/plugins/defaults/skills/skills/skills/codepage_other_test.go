//go:build !windows

package skills

import "testing"

// mbcs, oem and the code pages Windows decodes are no codecs outside Windows, as in CPython there, so a coding line naming one
// makes CPython refuse the file: no view and no flag
func TestCodePagesOutsideWindows(t *testing.T) {
	for _, name := range []string{"mbcs", "oem", "ansi", "dbcs", "cp65000", "cp28591", "cp20127"} {
		if _, ok := lookupCodec(name); ok {
			t.Errorf("%s names a codec", name)
		}
		if texts, findings := decodedViews([]byte("# coding: "+name+"\nx = '\xe9'\n"), "run.py", ".py"); len(texts) != 1 ||
			len(findings) != 1 || findings[0].PatternID != "invalid_utf8" {
			t.Errorf("%s: %q %+v", name, texts, findings)
		}
	}
}
