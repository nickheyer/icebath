package botdesktop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	bdconfig "github.com/nickheyer/icebath/v2/internal/botdesktop/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Files of the screen's folder: what the launcher's own idle check reads, and the epoch of a user's hold it judged abandoned as it
// stopped the screen
const (
	idleFile     = "idle"
	handbackFile = "handback"
)

// Shortest wait between two idle checks of the launcher, and its wait while the idle stop is off
const (
	minCheck = 30 * time.Second
	offCheck = bdconfig.DefaultIdleStop * time.Minute
)

// Most often the launcher of a screen in a sandbox is told of a change, each telling a command run in the sandbox
const sandboxEvery = 5 * time.Second

// What the launcher of a watched screen was last told of the idle stop, and when
type telling struct {
	rule string
	at   time.Time
}

func seconds(d time.Duration) int64 { return int64(math.Ceil(d.Seconds())) }

// What the launcher's own idle check reads, one name=value line each that it reads as data and never runs: the idle limit, zero while the
// stop is off, and how long a user's hold keeps an idle screen before it counts as abandoned, in whole seconds. The epoch of a user's
// hold, absent while the agent holds the screen. How long after it was written a running icebath stops the screen itself. And the waits
// between checks
func (d *Desktop) rule(cfg *config.Config) string {
	limit := max(cfg.GetDuration(bdconfig.IdleStop), 0)
	rule := fmt.Sprintf("limit=%d\nkeep=%d\nwatched=%d\nleast=%d\noff=%d\n", seconds(limit),
		seconds(max(limit*abandonedWindows, abandonedMin)), seconds(watchedFor), seconds(minCheck), seconds(offCheck))
	if l := d.Lease(cfg); l.Holder == Human {
		rule += fmt.Sprintf("held=%d\n", l.Epoch)
	}
	return rule
}

// Tells the launcher of the profile's running screen what its idle check reads once that changed, and again within every idle pass so it
// leaves the stop to this watch: by a file of the screen's folder on this machine. For a screen in the sandbox by one command run there, no
// more often than sandboxEvery, which also finds a screen there that stopped outside this process
func (d *Desktop) inform(ctx context.Context, cfg *config.Config) {
	boxed := readMarker(cfg) != nil
	if !boxed {
		if _, ok := live(cfg); !ok {
			return
		}
	}
	rule := d.rule(cfg)
	key := rule
	if boxed {
		unused := ""
		if used, known := lastUse(cfg); known {
			unused = strconv.FormatInt(int64(max(0, time.Since(used))/time.Second), 10)
			key += "used=" + strconv.FormatInt(used.Unix(), 10) + "\n"
		}
		rule += "unused=" + unused + "\n"
	}
	d.mu.Lock()
	last := d.told[cfg.Profile()]
	d.mu.Unlock()
	if since := time.Since(last.at); since < idleEvery && (key == last.rule || boxed && since < sandboxEvery) {
		return
	}
	if !boxed {
		if err := fsx.Write(filepath.Join(StateDir(cfg), idleFile), []byte(rule), 0o600); err != nil {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Bot Desktop launcher did not get the idle stop rule")
			return
		}
		d.mu.Lock()
		d.told[cfg.Profile()] = telling{key, time.Now()}
		d.mu.Unlock()
		return
	}
	asked := time.Now()
	err := d.sandbox(ctx, cfg, false, func(env terminal.Environment) error {
		if env == nil {
			return nil
		}
		running, record, err := d.sandboxInform(env, remoteDir(env, cfg.Profile()), rule)
		if err != nil {
			return err
		}
		d.mu.Lock()
		d.told[cfg.Profile()] = telling{key, time.Now()}
		d.mu.Unlock()
		if !running {
			d.handBack(cfg, record)
			letGo(cfg, asked)
		}
		return nil
	})
	if err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Bot Desktop launcher in the sandbox did not get the idle stop rule")
	}
}

// sandboxInform writes what the launcher's idle check reads into the screen's folder in the sandbox while its launcher runs, and reports
// whether it runs. For a stopped screen, it returns the user hold's epoch that its launcher recorded as abandoned when it stopped the
// screen, and removes that record.
func (d *Desktop) sandboxInform(env terminal.Environment, dir, rule string) (bool, string, error) {
	script := "cd " + strs.Quote(dir) + " 2>/dev/null || exit 3\n" +
		"if kill -0 $(cat launcher.pid 2>/dev/null) 2>/dev/null && test -S rfb.sock; then\n" +
		"cat > ." + idleFile + ".tmp && mv -f ." + idleFile + ".tmp " + idleFile + "; exit\n" +
		"fi\n" +
		"cat " + handbackFile + " 2>/dev/null && rm -f " + handbackFile + "\n" +
		"exit 3\n"
	out, err := d.runIn(env, []string{"bash", "-c", script}, nil, 15*time.Second, []byte(rule))
	if err != nil {
		return false, "", err
	}
	switch out.Code {
	case 0:
		return true, "", nil
	case 3:
		return false, text(out.Stdout), nil
	}
	return true, "", errors.New("The agent desktop launcher in the sandbox did not get the idle stop rule: " +
		strings.TrimSpace(text(out.Stderr)))
}

// Lets go of what this machine keeps of the screen in the sandbox found stopped outside this process, all of it older than the asking that
// found it, so the watch tells of the stop
func letGo(cfg *config.Config, asked time.Time) {
	for _, path := range []string{markerPath(cfg), filepath.Join(StateDir(cfg), "env"), filepath.Join(StateDir(cfg), "activity")} {
		if st, err := os.Stat(path); err == nil && st.ModTime().Before(asked) {
			os.Remove(path)
		}
	}
}

// Hands back the hold of a person that the launcher of the profile's screen on this machine recorded as abandoned when it stopped the
// screen idle, the record then gone
func (d *Desktop) abandoned(cfg *config.Config) {
	path := filepath.Join(StateDir(cfg), handbackFile)
	record, ok := trimmed(path)
	if !ok || os.Remove(path) != nil {
		return
	}
	d.handBack(cfg, record)
}

// Hands the screen back to the agent from a user's hold that a launcher judged abandoned as it stopped the screen idle, the epoch it
// recorded naming the hold: one that changed hands since stays
func (d *Desktop) handBack(cfg *config.Config, record string) {
	epoch, err := strconv.ParseInt(strings.TrimSpace(record), 10, 64)
	if err != nil {
		return
	}
	log.Info().Msgf("Bot Desktop for profile %s stopped itself when idle. Releasing its abandoned lease", cfg.Profile())
	if _, err := d.Release(cfg, Handback{Epoch: &epoch}); err != nil {
		log.Warn().Msgf("Bot Desktop for profile %s stopped, but its abandoned lease was not released: %s", cfg.Profile(), err)
	}
}
