package proc

import (
	"os"
	"strings"
	"sync"
)

// Whether this process runs in a container: a Docker or Podman marker file, a Kubernetes pod, a container runtime in the first process's
// control group or under the root mount. Looked at once, as where a process runs does not change while it runs
func Contained() bool {
	return contained()
}

// Whether this process runs in a container, looked at the first time it is asked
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
