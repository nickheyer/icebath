package install

import (
	"os"
	"strconv"
)

// supervisor detects the launchd job from XPC_SERVICE_NAME and determines its gui or system domain.
func supervisor() Supervisor {
	label := os.Getenv("XPC_SERVICE_NAME")
	if label == "" || label == "0" {
		return Supervisor{}
	}
	scope := "gui/" + strconv.Itoa(os.Getuid())
	if os.Getuid() == 0 {
		scope = "system"
	}
	return Supervisor{Kind: Launchd, Name: label, Scope: scope}
}
