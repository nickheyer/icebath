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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How often the profile is written whole again, so a process that is killed leaves a whole profile of all but its last seconds
const rotation = 2 * time.Second

// The profile of the processor time of this process, written into its file whole every rotation
type cpuProfile struct {
	path string
	// Lets go of the lock that keeps another process from writing the same file
	release func()
	// The part of the profile being taken, and every part taken so far added up
	part   bytes.Buffer
	merged *merger
}

// Starts the profile of the processor time into the file, held under a lock so two icebath processes never write one file: a file another
// process writes already gives way to one beside it named with this process's number
func startProfile(path string) (*cpuProfile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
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
			return nil, errors.Join(err, errors.New("another process writes the profile"))
		}
	}
	p := &cpuProfile{path: path, release: release, merged: newMerger()}
	if err := pprof.StartCPUProfile(&p.part); err != nil {
		release()
		return nil, err
	}
	log.Info().Str("file", path).Msg("The processor time of icebath is profiled")
	return p, nil
}

// Writes the profile whole every rotation until the context ends, then a last time
func (p *cpuProfile) run(ctx context.Context) {
	defer p.release()
	tick := time.NewTicker(rotation)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			p.rotate(false)
			return
		case <-tick.C:
			if !p.rotate(true) {
				return
			}
		}
	}
}

// Ends the part being taken, adds it to the file and starts the next part when asked. Whether profiling goes on
func (p *cpuProfile) rotate(again bool) bool {
	pprof.StopCPUProfile()
	part := bytes.Clone(p.part.Bytes())
	p.part.Reset()
	if again {
		if err := pprof.StartCPUProfile(&p.part); err != nil {
			log.Warn().Err(err).Msg("The CPU profile could not continue")
			again = false
		}
	}
	if err := p.fold(part); err != nil {
		log.Warn().Str("file", p.path).Err(err).Msg("The CPU profile could not be written")
		if again {
			pprof.StopCPUProfile()
		}
		return false
	}
	return again
}

// Adds a finished part to the profile and writes the file again with all of it
func (p *cpuProfile) fold(part []byte) error {
	if err := p.merged.add(part); err != nil {
		return err
	}
	data, err := p.merged.encode()
	if err != nil {
		return err
	}
	return fsx.Write(p.path, data, 0o644)
}
