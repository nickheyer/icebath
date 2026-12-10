//go:build linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime

package server

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"github.com/ebitengine/purego"
)

// arenaMax is the mallopt parameter (M_ARENA_MAX) that caps glibc allocator arenas.
const arenaMax = -8

// arenasMost is the maximum arena cap supported by a C int.
const arenasMost = 1<<31 - 1

// capArenas limits glibc allocator arenas for this process unless already configured at startup.
// Values set in GLIBC_TUNABLES or MALLOC_ARENA_MAX before startup take precedence. Post-startup env values or setting apply via mallopt.
func capArenas(setting int, limits *Limits) {
	if version, err := purego.Dlsym(purego.RTLD_DEFAULT, "gnu_get_libc_version"); err != nil || version == 0 {
		return
	}
	mallopt, err := purego.Dlsym(purego.RTLD_DEFAULT, "mallopt")
	if err != nil || mallopt == 0 {
		return
	}
	limits.Glibc = true
	now, set := arenaVariable(os.LookupEnv)
	started, setAtStart := now, set
	if environ := startEnviron(); environ != nil {
		started, setAtStart = arenaVariable(func(name string) (string, bool) {
			value, ok := environ[name]
			return value, ok
		})
	}
	if setAtStart && (!set || now == started) {
		if count, ok := arenaCount(started); ok {
			limits.Arenas, limits.ArenasBy = count, byVariable
		}
		return
	}
	asked, by := setting, bySetting
	if set {
		count, ok := arenaCount(now)
		if !ok {
			limits.ArenasWhy = "MALLOC_ARENA_MAX is " + strconv.Quote(now) + ", which is not a valid arena count, so glibc arenas were not capped."
			return
		}
		asked, by = count, byVariable
	}
	if asked <= 0 {
		return
	}
	// Both arguments are C ints, and mallopt expects a negative parameter code.
	param, count := int32(arenaMax), int32(asked)
	if done, _, _ := purego.SyscallN(mallopt, uintptr(param), uintptr(count)); int32(done) == 0 {
		limits.ArenasWhy = "glibc refused to cap allocator arenas at " + strconv.Itoa(asked) + "."
		return
	}
	limits.Arenas, limits.ArenasBy = asked, by
}

// arenaVariable reads the arena limit from GLIBC_TUNABLES (glibc.malloc.arena_max) first, then MALLOC_ARENA_MAX.
func arenaVariable(lookup func(name string) (string, bool)) (string, bool) {
	tunables, _ := lookup("GLIBC_TUNABLES")
	for item := range strings.SplitSeq(tunables, ":") {
		if name, value, ok := strings.Cut(item, "="); ok && name == "glibc.malloc.arena_max" {
			return value, true
		}
	}
	return lookup(byVariable)
}

// arenaCount parses a positive arena count within C int range.
func arenaCount(value string) (int, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n <= 0 || n > arenasMost {
		return 0, false
	}
	return int(n), true
}

// startEnviron reads the initial process environment from /proc/self/environ, returning nil if unreadable.
func startEnviron() map[string]string {
	data, err := os.ReadFile("/proc/self/environ")
	if err != nil {
		return nil
	}
	environ := map[string]string{}
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		if name, value, ok := strings.Cut(string(entry), "="); ok && name != "" {
			environ[name] = value
		}
	}
	return environ
}
