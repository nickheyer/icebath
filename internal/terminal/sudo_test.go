package terminal

import "testing"

func TestWhatSudoSaysOfAPasswordIsRead(t *testing.T) {
	for output, want := range map[string]struct{ wrong, headless bool }{
		"Sorry, try again.\nsudo: no password was provided\nsudo: 1 incorrect password attempt":      {wrong: true},
		"sudo: 1 incorrect password attempt":                                                         {wrong: true},
		"Sorry, try again.\nSorry, try again.\nsudo: 3 incorrect password attempts":                  {wrong: true},
		"sudo: Authentication failed, try again.\nsudo: Maximum 3 incorrect authentication attempts": {wrong: true},
		"[sudo] password for alice: Sorry, try again.":                                               {wrong: true},
		"sudo-rs: Incorrect authentication attempt":                                                  {wrong: true},
		"Reading lists\n  sudo: 2 incorrect password attempts":                                       {wrong: true},
		"Dec  1 10:00:00 host sudo[42]: sudo: 3 incorrect password attempts":                         {},
		"grep: sorry, try again":                                                                     {},
		"sudo: a password is required":                                                               {headless: true},
		"sudo: interactive authentication is required":                                               {headless: true},
		"sudo: a terminal is required to read the password; either use the -S option":                {headless: true},
		"Reading package lists... Done\n0 upgraded, 1 newly installed":                               {},
		"alice is not in the sudoers file.":                                                          {},
	} {
		if got := SudoWrongPassword(output); got != want.wrong {
			t.Errorf("SudoWrongPassword(%q) = %v, want %v", output, got, want.wrong)
		}
		if got := SudoHeadless(output); got != want.headless {
			t.Errorf("SudoHeadless(%q) = %v, want %v", output, got, want.headless)
		}
	}
}

// TestRewriteSudoThroughEnvOptions verifies RewriteSudo finds sudo behind env's GNU option prefixes, grouped
// short options, lone "-", assignments, and chained env wrappers while leaving non-command or ambiguous cases untouched.
func TestRewriteSudoThroughEnvOptions(t *testing.T) {
	cases := []struct {
		in    string
		want  string
		count int
	}{
		{
			in:    "env --uns V sudo x",
			want:  "env --uns V sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env -iu V sudo x",
			want:  "env -iu V sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env - sudo x",
			want:  "env - sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env --unset=V sudo x",
			want:  "env --unset=V sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env --chdir /tmp FOO=1 sudo x",
			want:  "env --chdir /tmp FOO=1 sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env -C /tmp -u FOO BAR=2 sudo x",
			want:  "env -C /tmp -u FOO BAR=2 sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env -- sudo x",
			want:  "env -- sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "env -i env --uns V sudo x",
			want:  "env -i env --uns V sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "/usr/bin/env -u V /usr/bin/sudo x",
			want:  "/usr/bin/env -u V /usr/bin/sudo -S -p '' x",
			count: 1,
		},
		{
			in:    "A=1 env -i sudo x && env - sudo y",
			want:  "A=1 env -i sudo -S -p '' x && env - sudo -S -p '' y",
			count: 2,
		},
		{
			in:    "env --frob V sudo x",
			want:  "env --frob V sudo x",
			count: 0,
		},
		{
			in:    "env -S 'sudo x'",
			want:  "env -S 'sudo x'",
			count: 0,
		},
		{
			in:    "env FOO=sudo printenv FOO",
			want:  "env FOO=sudo printenv FOO",
			count: 0,
		},
		{
			in:    "env echo sudo",
			want:  "env echo sudo",
			count: 0,
		},
		{
			in:    "env -- - sudo x",
			want:  "env -- - sudo x",
			count: 0,
		},
		{
			in:    "env --help sudo x",
			want:  "env --help sudo x",
			count: 0,
		},
		{
			in:    "env $FLAGS sudo x",
			want:  "env $FLAGS sudo x",
			count: 0,
		},
	}
	for _, tc := range cases {
		got, count := RewriteSudo(tc.in)
		if got != tc.want || count != tc.count {
			t.Errorf("RewriteSudo(%q) = (%q, %d), want (%q, %d)", tc.in, got, count, tc.want, tc.count)
		}
	}
}
