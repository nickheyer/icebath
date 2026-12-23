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

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// State files used by the desktop launcher for idle checks and abandoned lease handback.
const (
	idleFile     = "idle"
	handbackFile = "handback"
)

// Minimum interval between launcher idle checks and fallback interval when idle stop is disabled.
const (
	minCheck = 30 * time.Second
	offCheck = bdconfig.DefaultIdleStop * time.Minute
)

// Minimum interval between idle-rule updates sent to a sandbox launcher.
const sandboxEvery = 5 * time.Second

// telling caches the last idle-stop rule sent to a launcher.
type telling struct {
	rule string
	at   time.Time
}

func seconds(d time.Duration) int64 { return int64(math.Ceil(d.Seconds())) }

// rule builds the key=value idle configuration read by the desktop launcher.
func (d *Desktop) rule(cfg *config.Config) string {
	limit := max(cfg.GetDuration(bdconfig.IdleStop), 0)
	rule := fmt.Sprintf("limit=%d\nkeep=%d\nwatched=%d\nleast=%d\noff=%d\n", seconds(limit),
		seconds(max(limit*abandonedWindows, abandonedMin)), seconds(watchedFor), seconds(minCheck), seconds(offCheck))
	if l := d.Lease(cfg); l.Holder == Human {
		rule += fmt.Sprintf("held=%d\n", l.Epoch)
	}
	return rule
}

// inform sends updated idle-stop rules to the running launcher (via local file or sandbox command).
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
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Failed to write idle stop rule for agent desktop launcher")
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
		dir, err := d.remoteDir(env, cfg)
		if err != nil {
			return err
		}
		running, record, err := d.sandboxInform(env, dir, rule)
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
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Failed to update idle stop rule for sandbox agent desktop launcher")
	}
}

// sandboxInform writes the idle rule inside the sandbox and checks whether the launcher is still running.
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
	return true, "", errors.New("Failed to update idle stop rule for sandbox agent desktop launcher: " +
		strings.TrimSpace(text(out.Stderr)))
}

// letGo removes stale host-side state files for a sandbox desktop that stopped externally.
func letGo(cfg *config.Config, asked time.Time) {
	for _, path := range []string{markerPath(cfg), filepath.Join(StateDir(cfg), "env"), filepath.Join(StateDir(cfg), "activity")} {
		if st, err := os.Stat(path); err == nil && st.ModTime().Before(asked) {
			os.Remove(path)
		}
	}
}

// abandoned releases an abandoned human lease recorded by a local launcher after an idle stop.
func (d *Desktop) abandoned(cfg *config.Config) {
	path := filepath.Join(StateDir(cfg), handbackFile)
	record, ok := trimmed(path)
	if !ok || os.Remove(path) != nil {
		return
	}
	d.handBack(cfg, record)
}

// handBack releases an abandoned human lease if the epoch still matches.
func (d *Desktop) handBack(cfg *config.Config, record string) {
	epoch, err := strconv.ParseInt(strings.TrimSpace(record), 10, 64)
	if err != nil {
		return
	}
	log.Info().Msgf("Agent desktop for profile %s stopped after a while unused, so its abandoned lease goes back to the agent", cfg.Profile())
	if _, err := d.Release(cfg, Handback{Epoch: &epoch}); err != nil {
		log.Warn().Msgf("Agent desktop for profile %s stopped, but its abandoned lease could not be released: %s", cfg.Profile(), err)
	}
}
