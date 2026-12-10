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
