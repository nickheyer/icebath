package install

import (
	"context"
	"os"
	"strings"
)

// supervisor detects the launchd job that runs this process. launchd names the job of every process it starts in XPC_SERVICE_NAME, an
// application's included, and a process a terminal application started inherits the application's, so the job counts only when launchd
// runs this very process for it: the server itself, or the osascript an agent starts the server through. Its domain is the one launchd
// holds the job in.
func supervisor() Supervisor {
	label := os.Getenv("XPC_SERVICE_NAME")
	if label == "" || label == "0" || strings.HasPrefix(label, "application.") {
		return Supervisor{}
	}
	tried := append(domains(), "system")
	if os.Getuid() == 0 {
		tried = []string{"system"}
	}
	for _, domain := range tried {
		ctx, cancel := context.WithTimeout(context.Background(), managerWait)
		printed, _, err := launchctl(ctx, "print", domain+"/"+label)
		cancel()
		if err != nil {
			continue
		}
		if pid := readHeld(printed).pid; pid > 0 && (pid == os.Getpid() || pid == os.Getppid()) {
			return Supervisor{Kind: Launchd, Name: label, Scope: domain}
		}
	}
	return Supervisor{}
}
