//go:build linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime

package server

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"github.com/ebitengine/purego"
)

// Parameter of mallopt that caps the arenas the allocator of glibc makes
const arenaMax = -8

// Most a cap on arenas may be, the largest count a C int holds
const arenasMost = 1<<31 - 1

// Caps the arenas the allocator of glibc makes for this process, where the process holds that allocator: at what MALLOC_ARENA_MAX or the
// arena tunable of GLIBC_TUNABLES says when one was set after the process started, else at the setting. One the process started with is
// glibc's own to read, which it did, so it is said and left as it is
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
			limits.ArenasWhy = "MALLOC_ARENA_MAX holds " + strconv.Quote(now) + ", which is no count of arenas, so the arenas of glibc are not capped."
			return
		}
		asked, by = count, byVariable
	}
	if asked <= 0 {
		return
	}
	// Both are C ints, the parameter a negative one, handed over as the registers take them
	param, count := int32(arenaMax), int32(asked)
	if done, _, _ := purego.SyscallN(mallopt, uintptr(param), uintptr(count)); int32(done) == 0 {
		limits.ArenasWhy = "glibc refused to cap the arenas of its allocator at " + strconv.Itoa(asked) + "."
		return
	}
	limits.Arenas, limits.ArenasBy = asked, by
}

// Value of the arena cap a lookup of the environment gives: the arena tunable of GLIBC_TUNABLES first, as glibc reads it, then
// MALLOC_ARENA_MAX
func arenaVariable(lookup func(name string) (string, bool)) (string, bool) {
	tunables, _ := lookup("GLIBC_TUNABLES")
	for item := range strings.SplitSeq(tunables, ":") {
		if name, value, ok := strings.Cut(item, "="); ok && name == "glibc.malloc.arena_max" {
			return value, true
		}
	}
	return lookup(byVariable)
}

// Count of arenas a value holds, false for one that is no whole number from 1 up to what a C int holds
func arenaCount(value string) (int, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n <= 0 || n > arenasMost {
		return 0, false
	}
	return int(n), true
}

// Variables the process started with, as the kernel kept them; nil where they can't be read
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
