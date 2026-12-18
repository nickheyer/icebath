// Package renamed says messages through the language libraries imported under names of its own
package renamed

import (
	speech "github.com/nickheyer/icebath/v2/pkg/lang"
	kit "github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// A language kept by the package
var spoken = speech.English()

func renamed(name string, n int) []string {
	said := []string{spoken.T("Renamed.")} // want message "Renamed."

	said = append(said, kit.T("Kit text.")) // want message "Kit text."

	said = append(said, kit.N(n, "a window", "%d windows", n)) // want plural "a window" "%d windows"

	said = append(said, kit.Window().As("kit", "Window text.")) // want context "kit" "Window text."

	return append(said, spoken.T(name)) // want loose
}

func failed() error {
	return speech.Errorf("Renamed failure.") // want message "Renamed failure."
}
