package shell

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// Every $'...' span the shell decodes is written as the single-quoted literal it makes, and every other quote, comment and escape stays
// as written
func TestExpandANSIC(t *testing.T) {
	home := "/home/ansi-user/*"
	var encoded strings.Builder
	for _, c := range []byte(home) {
		fmt.Fprintf(&encoded, `\x%02x`, c)
	}
	for text, want := range map[string]string{
		`$'\x72\x6d' -rf /`:                       `'rm' -rf /`,
		`$'\162\155' -rf /`:                       `'rm' -rf /`,
		`$'\u0072m' -rf /`:                        `'rm' -rf /`,
		`r$'m' -rf /`:                             `r'm' -rf /`,
		`rm -rf $'\x2f'`:                          `rm -rf '/'`,
		`rm -rf $'/'`:                             `rm -rf '/'`,
		`$'\x72\x6d' -rf $'\x2f'`:                 `'rm' -rf '/'`,
		`$'\x72\x6d' -rf ~`:                       `'rm' -rf ~`,
		`echo "$($'\x72\x6d' -rf /)"`:             `echo "$('rm' -rf /)"`,
		`$"rm" -rf /`:                             `"rm" -rf /`,
		`echo $'\'' ; rm -rf /`:                   `echo ''"'"'' ; rm -rf /`,
		"echo $'\\''\nrm -rf /":                   "echo ''\"'\"''\nrm -rf /",
		`echo $$'\'; mkfs.ext4 /dev/sda; echo ''`: `echo $$'\'; mkfs.ext4 /dev/sda; echo ''`,
		`echo $$'\' ; rm -rf / ; echo ''`:         `echo $$'\' ; rm -rf / ; echo ''`,
		`kill $$'\';rm -rf /;'`:                   `kill $$'\';rm -rf /;'`,
		`$'\ud800rm' -rf /`:                       `'\ud800rm' -rf /`,
		"rm -rf $'" + encoded.String() + "'":      "rm -rf '" + home + "'",
		`echo $'\x72\x6d' -rf /`:                  `echo 'rm' -rf /`,
		`echo $'(reboot)'`:                        `echo '(reboot)'`,
		`echo $'\x28reboot\x29'`:                  `echo '(reboot)'`,
		`git commit -m $'subj\n\nrm -rf /'`:       "git commit -m 'subj\n\nrm -rf /'",
		`echo '$'\x72\x6d'' -rf /`:                `echo '$'\x72\x6d'' -rf /`,
		`echo $'unterminated -rf /`:               `echo $'unterminated -rf /`,
		`echo "$'\x72\x6d -rf /'"`:                `echo "$'\x72\x6d -rf /'"`,
		"$\\\n'\\x72\\x6d' -rf /":                 `'rm' -rf /`,
		"$\\\n\\\n'\\x72\\x6d' -rf /":             `'rm' -rf /`,
		`echo \ # $'\'' ; rm -rf /`:               `echo \ # ''"'"'' ; rm -rf /`,
		`echo \\ # $'\'' ; rm -rf /`:              `echo \\ # $'\'' ; rm -rf /`,
		`bash -c "$'\\x72\\x6d' -rf /"`:           `bash -c "$'\\x72\\x6d' -rf /"`,
		`bash -c "'rm' -rf /"`:                    `bash -c "'rm' -rf /"`,
		"echo " + strings.Repeat("$''(", 120) + "rm -rf /" + strings.Repeat(")", 120): "echo " + strings.Repeat("''(", 120) + "rm -rf /" +
			strings.Repeat(")", 120),
		`rm $'-rf' scratch/x`:            `rm '-rf' scratch/x`,
		`env --unset=$'\U00110000' x`:    `env --unset='\U00110000' x`,
		`$'a\0b'`:                        `'a'`,
		`$'\400x'`:                       `''`,
		`$'\1234'`:                       `'S4'`,
		`$'\x41BC'`:                      `'ABC'`,
		`$'\xff'`:                        "'\u00ff'",
		`$'\U0001F600'`:                  "'\U0001F600'",
		`$'\u12345'`:                     "'\u1234" + "5'",
		`$'\e[1m\E'`:                     "'\x1b[1m\x1b'",
		`$'\a\b\f\n\r\t\v'`:              "'\a\b\f\n\r\t\v'",
		`$'\\ \" \?'`:                    `'\ " ?'`,
		`$'\cA\c?\c` + "\n'":             "'\x01\x1f\x0a'",
		`$'\c'`:                          `'\c'`,
		`$'\x \u \U \8 \q \` + "\u00e9'": "'\\x \\u \\U \\8 \\q \\\u00e9'",
		`$'it\'s'`:                       `'it'"'"'s'`,
		"$'a\nb'":                        "'a\nb'",
		`$'a'$'b'`:                       `'a''b'`,
		`$$$'\x41'`:                      `$$'A'`,
		"$\\\n$'x'":                      `$$'x'`,
		`echo "a$(echo $'\x41')b"`:       `echo "a$(echo 'A')b"`,
		"echo \"`echo $'\\x41'`\"":       "echo \"`echo 'A'`\"",
		"echo \"$((1+2)) $'x'\"":         "echo \"$((1+2)) $'x'\"",
		`echo "$(echo ")") $'x'"`:        `echo "$(echo ")") $'x'"`,
		`echo "$(echo "(") $'x'" $'y'`:   `echo "$(echo "(") $'x'" 'y'`,
		`echo $'\x41' # $'\x42'`:         `echo 'A' # $'\x42'`,
		"echo # $'x'\n$'\\x41'":          "echo # $'x'\n'A'",
		"echo \\\n$'x'":                  `echo 'x'`,
		`a\$'x'`:                         `a\$'x'`,
		"echo hi":                        "echo hi",
		`echo \`:                         `echo \`,
		`$`:                              `$`,
	} {
		if got := ExpandANSIC(text); got != want {
			t.Errorf("%q expands to %q, want %q", text, got, want)
		}
	}
}

// bash writes a surrogate escape as raw bytes, never a character, so the rewrite keeps it as written and the text stays valid UTF-8
func TestExpandANSICKeepsSurrogatesEncoded(t *testing.T) {
	for text, escape := range map[string]string{
		`$'\ud800rm' -rf /`: `\ud800`,
		`$'\udfff'`:         `\udfff`,
		`$'\U0000d800'`:     `\U0000d800`,
		`$'\U00110000'`:     `\U00110000`,
		`$'\UFFFFFFFF'`:     `\UFFFFFFFF`,
	} {
		got := ExpandANSIC(text)
		if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
			t.Errorf("%q expands to %q, which is no valid text", text, got)
		}
		if !strings.HasPrefix(got, "'"+escape) {
			t.Errorf("%q expands to %q, which lost the escape %s as written", text, got, escape)
		}
	}
}
