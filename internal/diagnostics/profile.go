package diagnostics

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// rotation is how often the CPU profile is flushed to disk so crashes retain all but the last two seconds.
const rotation = 2 * time.Second

// cpuProfile writes incremental CPU profile chunks to a single merged pprof file.
type cpuProfile struct {
	path string
	// Releases the file lock preventing concurrent writes by other processes.
	release func()
	// When profiling began
	began time.Time
	// Active capture buffer, only touched by the rotating goroutine
	part bytes.Buffer
	// Guards the cumulative merged profile, which on-demand summaries read while rotation folds chunks into it
	mu     sync.Mutex
	merged *merger
}

// startProfile acquires an exclusive lock (falling back to a PID-suffixed filename if locked by another process) and starts CPU profiling.
func startProfile(path string) (*cpuProfile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	release, ok, err := fsx.TryLock(path + ".lock")
	if err != nil {
		return nil, err
	}
	if !ok {
		extension := filepath.Ext(path)
		path = strings.TrimSuffix(path, extension) + "-" + strconv.Itoa(os.Getpid()) + extension
		if release, ok, err = fsx.TryLock(path + ".lock"); err != nil || !ok {
			return nil, errors.Join(err, errors.New("profile file is locked by another process"))
		}
	}
	p := &cpuProfile{path: path, release: release, began: time.Now(), merged: newMerger()}
	if err := pprof.StartCPUProfile(&p.part); err != nil {
		release()
		return nil, err
	}
	log.Info().Str("file", path).Msg("Started CPU profiling")
	return p, nil
}

// run flushes and rotates the CPU profile on each tick until ctx is canceled.
func (p *cpuProfile) run(ctx context.Context) {
	defer p.release()
	tick := time.NewTicker(rotation)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			p.rotate(false)
			// The text summary is written once at the end, like the profile it describes.
			if _, err := p.summary(); err != nil {
				log.Warn().Str("file", p.path).Err(err).Msg("Failed to write CPU profile summary")
			}
			return
		case <-tick.C:
			if !p.rotate(true) {
				return
			}
		}
	}
}

// rotate stops the active profile, merges it, and optionally restarts profiling. Returns whether profiling continues.
func (p *cpuProfile) rotate(again bool) bool {
	pprof.StopCPUProfile()
	part := bytes.Clone(p.part.Bytes())
	p.part.Reset()
	if again {
		if err := pprof.StartCPUProfile(&p.part); err != nil {
			log.Warn().Err(err).Msg("Failed to restart CPU profile")
			again = false
		}
	}
	if err := p.fold(part); err != nil {
		log.Warn().Str("file", p.path).Err(err).Msg("Failed to write CPU profile")
		if again {
			pprof.StopCPUProfile()
		}
		return false
	}
	return again
}

// fold merges a completed profile chunk into the cumulative profile and writes it to disk.
func (p *cpuProfile) fold(part []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.merged.add(part); err != nil {
		return err
	}
	data, err := p.merged.encode()
	if err != nil {
		return err
	}
	return fsx.Write(p.path, data, 0o600)
}

// summary writes the text summary of the cumulative profile beside it and returns what it holds. Samples taken since the last rotation
// are left for the next one.
func (p *cpuProfile) summary() (Profiled, error) {
	p.mu.Lock()
	data, err := p.merged.encode()
	p.mu.Unlock()
	if err != nil {
		return Profiled{}, err
	}
	var read profile
	if err := read.readZipped(data); err != nil {
		return Profiled{}, err
	}
	out, err := writeSummary(&read, p.path, time.Since(p.began))
	out.Continuous = true
	return out, err
}
