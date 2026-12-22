package languages

import "golang.org/x/sys/windows"

// systems returns the user's Windows UI languages, most preferred first.
func systems() []string {
	languages, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil {
		return nil
	}
	return languages
}

// direct queries the Windows UI language API without spawning an external process.
func direct() string { return first(systems()) }
