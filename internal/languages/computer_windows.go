package languages

import "golang.org/x/sys/windows"

// system returns the user's primary Windows UI language.
func system() string {
	languages, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil || len(languages) == 0 {
		return ""
	}
	return languages[0]
}

// direct queries the Windows UI language API without spawning an external process.
func direct() string { return system() }
