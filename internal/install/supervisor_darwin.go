package install

import (
	"os"
	"strconv"
)

// The launchd job that runs this process: launchd hands a job its label as XPC_SERVICE_NAME, and the domain is the user's session or the
// system's for root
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
