//go:build !windows

package kernel

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	// stacksLog is the file in the logs folder that receives goroutine dumps asked for with SIGUSR2.
	stacksLog = "stacks.log"
	// stacksLogMost is the size past which stacksLog moves to stacksLog.1 before the next dump, so repeated dumps keep at most two files
	stacksLogMost = 4 << 20
)

// dumpOnSignal appends every goroutine's stack to stacksLog in folder each time the process receives SIGUSR2, until the returned stop is
// called. The process keeps running, so an operator can look inside a server or a stop that seems stuck without ending it, and service
// managers that drop standard error still get the dump.
func dumpOnSignal(folder string) (stop func()) {
	asked := make(chan os.Signal, 1)
	quit := make(chan struct{})
	done := make(chan struct{})
	signal.Notify(asked, syscall.SIGUSR2)
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-asked:
				dumpStacks(folder)
			}
		}
	}()
	return func() {
		signal.Stop(asked)
		close(quit)
		<-done
	}
}

// dumpStacks appends a dump of every goroutine to stacksLog in folder, first moving a file past stacksLogMost aside. The file is private
// to this account: a stack holds function names and argument words, never more of this process's memory.
func dumpStacks(folder string) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		log.Warn().Err(err).Msg("Failed to create the logs folder for a requested goroutine dump")
		return
	}
	path := filepath.Join(folder, stacksLog)
	if info, err := os.Stat(path); err == nil && info.Size() > stacksLogMost {
		if err := os.Rename(path, path+".1"); err != nil {
			log.Debug().Err(err).Msg("Failed to move the full goroutine dump file aside")
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to open the file for a requested goroutine dump")
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "=== goroutine dump asked for with SIGUSR2 at %s (pid %d) ===\n", time.Now().UTC().Format(time.RFC3339), os.Getpid())
	pprof.Lookup("goroutine").WriteTo(f, 2)
	fmt.Fprintln(f, "=== end dump ===")
	log.Info().Str("dump", path).Msg("Wrote every goroutine's stack because SIGUSR2 asked for it")
}
