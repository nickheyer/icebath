package botdesktop

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	cgroupV2 = "/sys/fs/cgroup"
	cgroupV1 = "/sys/fs/cgroup/memory"
	mib      = 1 << 20
)

// Memory reports available and limit memory in MiB (-1 if unknown).
type Memory struct {
	Available, Limit int
}

func trimmed(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(string(b), "\xef\xbb\xbf")), true
}

// fileInt parses a non-negative integer from a file, returning false for non-numeric values like "max".
func fileInt(path string) (int64, bool) {
	text, ok := trimmed(path)
	if !ok || text == "" || strings.Trim(text, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil
}

// meminfo parses byte values from /proc/meminfo.
func meminfo() map[string]int64 {
	text, ok := trimmed("/proc/meminfo")
	out := map[string]int64{}
	if !ok {
		return out
	}
	for _, line := range strings.Split(text, "\n") {
		key, rest, _ := strings.Cut(line, ":")
		if parts := strings.Fields(rest); len(parts) > 0 {
			if n, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
				out[key] = n * 1024
			}
		}
	}
	return out
}

// statValue reads a numeric field from a cgroup memory.stat file.
func statValue(path, key string) (int64, bool) {
	text, ok := trimmed(path)
	if !ok {
		return 0, false
	}
	for _, line := range strings.Split(text, "\n") {
		if name, rest, _ := strings.Cut(line, " "); name == key {
			n, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// cgroup reads the process cgroup memory limit and working-set usage.
func cgroup() (limit, usage int64, hasLimit, hasUsage bool) {
	limit, hasLimit = fileInt(filepath.Join(cgroupV2, "memory.max"))
	usage, hasUsage = fileInt(filepath.Join(cgroupV2, "memory.current"))
	cache, hasCache := statValue(filepath.Join(cgroupV2, "memory.stat"), "inactive_file")
	if !hasLimit && !hasUsage {
		limit, hasLimit = fileInt(filepath.Join(cgroupV1, "memory.limit_in_bytes"))
		usage, hasUsage = fileInt(filepath.Join(cgroupV1, "memory.usage_in_bytes"))
		cache, hasCache = statValue(filepath.Join(cgroupV1, "memory.stat"), "total_inactive_file")
		if hasLimit && limit >= 1<<60 {
			hasLimit = false
		}
	}
	if hasUsage && hasCache && cache != 0 {
		usage = max(usage-cache, 0)
	}
	return limit, usage, hasLimit, hasUsage
}

// memory returns the tighter of host available memory and cgroup headroom.
func memory() Memory {
	info := meminfo()
	limit, usage, hasLimit, hasUsage := cgroup()
	available, hasAvailable := info["MemAvailable"]
	if hasLimit && hasUsage {
		if headroom := limit - usage; !hasAvailable || headroom < available {
			available, hasAvailable = headroom, true
		}
	}
	if !hasLimit {
		limit, hasLimit = info["MemTotal"]
	}
	out := Memory{Available: -1, Limit: -1}
	if hasAvailable {
		out.Available = int(max(0, available) / mib)
	}
	if hasLimit {
		out.Limit = int(limit / mib)
	}
	return out
}

// minFree returns the configured minimum free memory in MB (0 disables the check).
func minFree(cfg *config.Config) int {
	return max(cfg.GetInt(bdconfig.MinFreeMemory), 0)
}

// tight returns the low-memory warning threshold (33% above the floor).
func tight(floor int) int { return floor + floor/3 }

// blocker returns an error message if available memory is below need, or empty if startup can proceed.
func blocker(m Memory, need int) string {
	if need == 0 || m.Available < 0 || m.Available >= need {
		return ""
	}
	limit := ""
	if m.Limit > 0 {
		limit = " of " + strs.Counted(float64(m.Limit), "MB")
	}
	return fmt.Sprintf("Not enough free memory for the agent desktop: %s free%s, %s required. Free some memory, or lower %s.",
		strs.Counted(float64(m.Available), "MB"), limit, strs.Counted(float64(need), "MB"), bdconfig.MinFreeMemory)
}
