package proc

import (
	"os"
	"strings"
	"sync"
)

// Contained reports whether this process is running inside a container, cached after the first check.
func Contained() bool {
	return contained()
}

// contained caches container environment detection.
var contained = sync.OnceValue(func() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	if data, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		for _, marker := range []string{"docker", "podman", "/lxc/", "kubepods", "containerd", "crio"} {
			if strings.Contains(string(data), marker) {
				return true
			}
		}
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 5 && fields[4] == "/" {
			for _, marker := range []string{"kubepods", "containerd", "crio"} {
				if strings.Contains(line, marker) {
					return true
				}
			}
		}
	}
	return false
})
