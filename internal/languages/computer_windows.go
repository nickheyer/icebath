package languages

import "golang.org/x/sys/windows"

// The first language of the user's preferred languages of Windows
func system() string {
	languages, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil || len(languages) == 0 {
		return ""
	}
	return languages[0]
}

// Windows answers directly, with no program run
func direct() string { return system() }
