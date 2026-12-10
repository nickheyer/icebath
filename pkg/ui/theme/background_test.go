package theme

import "testing"

func TestAnsweredBackground(t *testing.T) {
	for reply, light := range map[string]bool{
		// Full OSC 10/11 replies from xterm, kitty, foot, Ghostty, and other terminals with BEL or ST terminators.
		"\x1b]11;rgb:ffff/ffff/ffff\x1b\\": true,
		"\x1b]11;rgb:0000/0000/0000\a":     false,
		"\x1b]11;rgb:1e1e/1e1e/1e1e\a":     false,
		"\x9d11;rgb:fdfd/f6f6/e3e3\x9c":    true,
		// Body-only color values across 1-to-4-digit hex parts (1- and 3-digit parts scale like X11).
		"rgb:f/f/f":                true,
		"rgb:fff/fff/fff":          true,
		"rgb:ff/ff/ff":             true,
		"rgb:00/2b/36":             false,
		"rgb:8/8/8":                false,
		"rgb:c0/c0/c0":             true,
		"RGB:FFFF/FFFF/FFFF":       true,
		"rgba:ffff/ffff/ffff/ffff": true,
		"rgbi:1/1/1":               true,
		"rgbi:0.1/0.1/0.1":         false,
		"#fff":                     true,
		"#fdf6e3":                  true,
		"#002b36":                  false,
		"#ffffffffffff":            true,
		"#000000000":               false,
		"\x1b]10;rgb:0/0/0\a":      false,
	} {
		got, ok := Answered(reply)
		if !ok || got != light {
			t.Errorf("%q parsed as light=%v, ok=%v; want light=%v", reply, got, ok, light)
		}
	}
	for _, malformed := range []string{"", "\x1b]11;\a", "\x1b]11;?\a", "rgb:", "rgb:ff/ff", "rgb:ff/ff/ff/ff", "rgb:gg/ff/ff",
		"rgb:fffff/ffff/ffff", "rgb:/ff/ff", "rgb:-1/0/0", "rgb:0x1/0/0", "rgba:ff/ff/ff", "rgbi:2/0/0", "rgbi:NaN/0/0", "rgbi:a/b/c",
		"#ff", "#fffff", "#fffffffffffffff", "#ggg", "white", "11;white", "\x1b]11;cmyk:0/0/0/0\a"} {
		if _, ok := Answered(malformed); ok {
			t.Errorf("%q unexpectedly parsed as a valid color", malformed)
		}
	}
	for value, want := range map[string][2]bool{"15;0": {false, true}, "0;15": {true, true}, "0;7": {true, true}, "7;default;0": {false, true},
		"15;8": {false, true}, "": {false, false}, "15;default": {false, false}, "0;16": {false, false}} {
		if light, ok := FromColorFGBG(value); light != want[0] || ok != want[1] {
			t.Errorf("COLORFGBG %q parsed as %v, %v; want %v, %v", value, light, ok, want[0], want[1])
		}
	}
	if c, _ := ColorAnswered("rgb:0/0/0"); !Black(c) {
		t.Error("expected pure black to be detected as black")
	}
	if c, _ := ColorAnswered("rgb:0/0/1"); Black(c) {
		t.Error("expected non-black color not to be reported as black")
	}
}
