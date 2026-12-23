package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// record describes a launched Chromium instance, its owner process, profile directory, and PID namespace.
type record struct {
	OwnerPID   int     `json:"owner_pid"`
	OwnerStart *int64  `json:"owner_start_time"`
	PID        int     `json:"pid"`
	Start      *int64  `json:"start_time"`
	Dir        string  `json:"user_data_dir"`
	Profile    string  `json:"home_key"`
	Ephemeral  bool    `json:"ephemeral"`
	NS         *string `json:"ns"`
	Devtools   *string `json:"devtools"`
}

// hold represents an active process lease on a shared Chromium instance.
type hold struct {
	HolderPID   int     `json:"holder_pid"`
	HolderStart *int64  `json:"holder_start_time"`
	PID         int     `json:"pid"`
	Start       *int64  `json:"start_time"`
	Dir         string  `json:"user_data_dir"`
	NS          *string `json:"ns"`
}

const holdersLock = ".holders.lock"

// namespace returns the current PID namespace inode combined with the kernel boot ID.
var namespace = sync.OnceValues(func() (string, bool) {
	ino, ok := pidNamespace()
	if !ok {
		return "", false
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%d:%s", ino, strings.TrimSpace(string(boot))), true
})

func nsValue() *string {
	if identity, ok := namespace(); ok {
		return &identity
	}
	return nil
}

// nsTag returns a short hash suffix identifying the current PID namespace, or "" if unavailable.
func nsTag() string {
	identity, ok := namespace()
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(identity))
	return "-n" + hex.EncodeToString(sum[:])[:12]
}

// sameNamespace reports whether ns matches the current PID namespace and boot ID.
func sameNamespace(ns *string) bool {
	identity, ok := namespace()
	if !ok {
		return ns == nil
	}
	return ns != nil && *ns == identity
}

func startOf(pid int) *int64 {
	if v, ok := terminal.StartTime(pid); ok {
		return &v
	}
	return nil
}

func sameStart(a, b *int64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// processAlive reports whether pid is running and matches the recorded start time.
func processAlive(pid int, start *int64) bool {
	if pid <= 0 || !terminal.Running(pid) {
		return false
	}
	return start == nil || sameStart(startOf(pid), start)
}

// loadState reads and unmarshals JSON from path into v, removing unreadable files.
func loadState(path string, v any) bool {
	raw, err := os.ReadFile(path)
	if err == nil && json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), v) == nil {
		return true
	}
	os.Remove(path)
	return false
}

// writeState atomically writes v as JSON to path.
func writeState(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}

// recordsLock acquires an exclusive lock on the launcher state directory across processes.
func recordsLock(records string, blocking bool) (held bool, unlock func(), err error) {
	path := filepath.Join(records, holdersLock)
	if blocking {
		release, err := fsx.Lock(context.Background(), path, -1)
		return err == nil, release, err
	}
	release, ok, err := fsx.TryLock(path)
	if err != nil {
		return false, nil, err
	}
	if !ok {
		release = func() {}
	}
	return ok, release, nil
}

func stem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

func holdPath(record string, holder int) string {
	return filepath.Join(filepath.Dir(record), fmt.Sprintf("%s@%d%s.lease", stem(record), holder, nsTag()))
}

// writeHold records this process's lease on b while holding the records lock.
func writeHold(record string, b *launched) error {
	me := os.Getpid()
	return writeState(holdPath(record, me), hold{HolderPID: me, HolderStart: startOf(me), PID: b.pid, Start: b.start, Dir: b.dir, NS: nsValue()})
}

func dropHold(record string) { os.Remove(holdPath(record, os.Getpid())) }

// holderGone reports whether a hold belongs to this namespace and its holder process has exited.
func holderGone(h hold) bool {
	return sameNamespace(h.NS) && !processAlive(h.HolderPID, h.HolderStart)
}

// otherHolders returns active holds from other processes for the browser in record, pruning dead or stale leases.
func otherHolders(record string, browserStart *int64) []hold {
	prefix := stem(record) + "@"
	entries, _ := os.ReadDir(filepath.Dir(record))
	var paths []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), ".lease") {
			paths = append(paths, filepath.Join(filepath.Dir(record), e.Name()))
		}
	}
	slices.Sort(paths)
	var holders []hold
	for _, path := range paths {
		var h hold
		if !loadState(path, &h) || h.HolderPID == os.Getpid() && sameNamespace(h.NS) {
			continue
		}
		otherLaunch := !sameStart(h.Start, browserStart) && (sameNamespace(h.NS) || h.Start != nil)
		if otherLaunch || holderGone(h) {
			os.Remove(path)
			continue
		}
		holders = append(holders, h)
	}
	return holders
}

// dropDeadHolds removes lease files for exited processes while holding the records lock.
func dropDeadHolds(records string) {
	entries, _ := os.ReadDir(records)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".lease") {
			continue
		}
		path := filepath.Join(records, e.Name())
		var h hold
		if loadState(path, &h) && holderGone(h) {
			os.Remove(path)
		}
	}
}

// successor returns the first live hold in the current PID namespace that can take over ownership.
func successor(holders []hold) *hold {
	for i := range holders {
		if sameNamespace(holders[i].NS) {
			return &holders[i]
		}
	}
	return nil
}

// handOver transfers record ownership to heir so the last holder to exit terminates the browser.
func handOver(path string, rec record, heir *hold) error {
	rec.OwnerPID, rec.OwnerStart = heir.HolderPID, heir.HolderStart
	if err := writeState(path, rec); err != nil {
		return err
	}
	log.Info().
		Msgf("browser: Chromium pid %d is still used by icebath pid %d; transferring ownership instead of stopping", rec.PID, heir.HolderPID)
	return nil
}
