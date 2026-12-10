//go:build windows

package skills

import "testing"

// Verify mbcs, oem, and Windows cpXXXX code page lookup and decoding on Windows.
func TestCodePagesOnWindows(t *testing.T) {
	for _, name := range []string{"mbcs", "oem", "ansi", "dbcs"} {
		c, ok := lookupCodec(name)
		if !ok || c.kind != decodedCodec {
			t.Fatalf("%s did not resolve to a codec", name)
		}
		if d := c.decode([]byte("import os\n")); d.text != "import os\n" || d.strict != noFailure || d.replace != noFailure {
			t.Errorf("%s decodes ASCII to %q, %d, %d", name, d.text, d.strict, d.replace)
		}
	}
	utf7, ok := lookupCodec("CP65_000")
	if !ok {
		t.Fatal("cp65000 did not resolve to a codec")
	}
	if d := utf7.decode([]byte("+AGk-mport os")); d.text != "import os" || d.strict != noFailure {
		t.Errorf("cp65000 decodes to %q, %d", d.text, d.strict)
	}
	// CPython normalizes punctuation runs to underscores and strips leading/trailing punctuation before lookup.
	for _, name := range []string{"cp65--000", "CP65000-", "-cp65000"} {
		if c, ok := lookupCodec(name); !ok || c.decode([]byte("+AGk-")).text != "i" {
			t.Errorf("%s did not resolve to code page 65000", name)
		}
	}
	if _, ok := lookupCodec("cp-65000"); ok {
		t.Error("cp-65000 unexpectedly resolved to a code page")
	}
	if c, ok := lookupCodec("cp65001"); !ok || c.kind != unicodeCodec {
		t.Error("cp65001 did not resolve to UTF-8")
	}
	latin, ok := lookupCodec("cp28591")
	if !ok {
		t.Fatal("cp28591 did not resolve to a codec")
	}
	if d := latin.decode([]byte("caf\xe9")); d.text != "café" || d.strict != noFailure || d.replace != noFailure {
		t.Errorf("cp28591 decodes caf\\xe9 to %q, %d, %d", d.text, d.strict, d.replace)
	}
	for _, name := range []string{"cp_65000", "cp65000_", "cp6__5000", "cp", "cp99999999999", "cp65000x"} {
		if _, ok := codePageNamed(name); ok {
			t.Errorf("%s unexpectedly resolved to a code page", name)
		}
	}
	for text, want := range map[string]bool{"65000": true, "065_000": true, "_1": false, "1_": false, "1__2": false, "": false, "1a": false} {
		if pythonInt(text) != want {
			t.Errorf("pythonInt(%q) = %v", text, !want)
		}
	}
}
