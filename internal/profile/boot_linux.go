//go:build linux

package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Booted inspects container image configuration before initialization.
// When prepares is true and running as root, it remaps the image account UID/GID from environment variables
// and prepares the login environment before dropping privileges in Hand. When prepares is false it only reads, and changes neither the
// accounts nor the environment of the process.
func Booted(prepares bool) (Boot, error) {
	if !imaged() {
		return Boot{}, nil
	}
	boot := Boot{Marked: true, Prepares: prepares, Root: os.Geteuid() == 0, Defaults: imageDefaults, At: time.Now(), First: firstStarted()}
	var warning string
	if boot.UID, warning = asked(uidVariables); warning != "" {
		boot.problem("uid", warning)
	}
	if boot.GID, warning = asked(gidVariables); warning != "" {
		boot.problem("gid", warning)
	}
	account, found, err := lookup(imageAccount)
	switch {
	case err != nil:
		return boot, fmt.Errorf("cannot read container image accounts: %w", err)
	case !found && boot.Root && !config.Yes(os.Getenv(server.StayRoot)):
		return boot, fmt.Errorf("icebath is running in its container image as root, and the image has no %s account to drop privileges to. "+
			"Build the image from icebath's Dockerfile, or set %s=1 to run as root.", imageAccount,
			server.StayRoot)
	case !found:
		boot.problem("account", "Container image has no "+imageAccount+" account, so icebath is running as the current user.")
		return boot, nil
	}
	boot.Account, boot.before = account, account
	if !boot.Root {
		return boot, boot.unrooted()
	}
	if config.Yes(os.Getenv(server.StayRoot)) {
		boot.Stays = true
		log.Warn().Msg("icebath is running as root in its container image because " + server.StayRoot + " is set, so files will be owned by root")
		return boot, nil
	}
	if prepares && (boot.UID > 0 || boot.GID > 0) {
		done, err := remap(imageAccount, boot.UID, boot.GID)
		for _, line := range done {
			boot.did(line)
		}
		if err != nil {
			boot.problem("remap", "Could not apply requested UID/GID to "+imageAccount+", keeping existing IDs: "+err.Error())
		}
		if again, found, err := lookup(imageAccount); err == nil && found {
			boot.Account = again
		}
	}
	if prepares {
		// Only a process that prepares the account takes its login environment. A program that runs an icebath server in its own
		// process keeps its own environment.
		login(boot.Account)
	}
	return boot, nil
}

// Hand prepares container resources (socket groups, data volume ownership, feature preparation, and runtime dir)
// and returns the target account for privilege drop, or a zero account if no privilege drop is needed. A container started as its image
// account does not need root for its runtime dir, so Hand leaves that dir to Runtime, which runs before the first reader of
// XDG_RUNTIME_DIR.
func (p *Profiles) Hand(ctx context.Context, boot Boot) server.Account {
	due := false
	defer func() {
		p.mu.Lock()
		p.boot, p.runtimeDue = boot, due
		p.mu.Unlock()
	}()
	if !boot.Marked || !boot.Account.Named() || boot.Stays {
		return server.Account{}
	}
	if !boot.Root {
		due = os.Geteuid() == boot.Account.UID
		return server.Account{}
	}
	if boot.Prepares {
		boot.join(p.Registry.Joins())
		boot.volume(ctx, p.config.Dir())
		done, err := p.Registry.Prepare(boot.Account)
		for _, line := range done {
			boot.did(line)
		}
		if err != nil {
			boot.problem("prepare", "Some container startup preparation steps failed: "+err.Error())
		}
	}
	boot.Account.Runtime = boot.runtime()
	return boot.Account
}

// Runtime prepares the runtime dir Hand leaves for later: running from the container image as its own account, the private
// XDG_RUNTIME_DIR, set in the environment once it is ready or unset when no safe folder can be made, and recorded as the account's
// runtime dir. It runs once and is safe from any goroutine: a concurrent call returns once the folder is ready. It does nothing in every
// other case, since Hand prepares the folder itself in a container started as root and nothing needs one outside the image.
func (p *Profiles) Runtime() {
	p.runtimeMu.Lock()
	defer p.runtimeMu.Unlock()
	p.mu.Lock()
	due, boot := p.runtimeDue, p.boot
	p.runtimeDue = false
	p.mu.Unlock()
	if !due {
		return
	}
	staged := Boot{Account: boot.Account, before: boot.before}
	path := staged.runtime()
	p.mu.Lock()
	p.boot.Account.Runtime = path
	p.boot.Problems = append(p.boot.Problems, staged.Problems...)
	p.mu.Unlock()
}

// join adds the image account to the group owning each mounted socket in joins (including GID 0 for Docker Desktop).
func (b *Boot) join(joins []Socket) {
	for _, wanted := range joins {
		info, err := os.Stat(wanted.Path)
		if err != nil || info.Mode()&fs.ModeSocket == 0 {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		gid := int(st.Gid)
		if gid == b.Account.GID || slices.Contains(b.Account.Groups, gid) {
			continue
		}
		name, err := addMember(b.Account.Name, gid, wanted.Group)
		if err != nil {
			b.problem("group:"+wanted.Path, "Failed to add "+b.Account.Name+" to group for "+wanted.Title+" ("+wanted.Path+"): "+err.Error())
			continue
		}
		line := fmt.Sprintf("Added %s to group %s (GID %d) for %s (%s).", b.Account.Name, name, gid, wanted.Title,
			wanted.Path)
		if gid == 0 {
			line += " GID 0 is the root group (used by Docker Desktop sockets), granting group access to root-owned group files in the container."
		}
		b.did(line)
		b.Account.Groups = append(b.Account.Groups, gid)
	}
}

// volume transfers ownership of data volume dir to the image account while renewing the context's startup lease.
func (b *Boot) volume(ctx context.Context, dir string) {
	began := time.Now()
	h, err := hand(dir, b.Account.UID, b.Account.GID, b.before.UID, b.before.GID, 0o700, volumePhase, launch.StartupOf(ctx))
	if err != nil {
		b.problem("volume", "Failed to transfer ownership of data volume "+dir+" to "+b.Account.Name+". "+strs.Full(err.Error()))
		return
	}
	b.did(fmt.Sprintf("Transferred data volume %s to %s (%s updated in %s).", dir, b.Account.Name, strs.Count(h.changed, "entry"), took(began)))
	if left := h.leftover(); left != "" {
		b.problem("files", "In data volume "+dir+", "+left)
	}
}

// Mounted reports whether path is an active mount point in /proc/self/mountinfo.
func Mounted(path string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	path = filepath.Clean(path)
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) >= 5 && unescape(fields[4]) == path {
			return true
		}
	}
	return false
}

// startRecord is written inside the account runtime directory for peer processes in the container.
const startRecord = "icebath-start.json"

// record saves the container startup record after privileges have been dropped to the image account. Prepared accepts the record only
// while the PID 1 that wrote it still runs, and a system crash restarts PID 1, so the record never needs to survive a crash and is
// published without waiting for the disk. The boot sentinel bootLog writes stays durable, since the next start reads it after a crash.
func (p *Profiles) record() {
	if !p.Boot().Prepares {
		return
	}
	// The record lives in the runtime dir, which a container started as its image account prepares here.
	p.Runtime()
	boot := p.Boot()
	if !boot.Marked || boot.Account.Runtime == "" || os.Getuid() != boot.Account.UID {
		return
	}
	data, err := json.Marshal(boot)
	if err == nil {
		err = fsx.Publish(filepath.Join(boot.Account.Runtime, startRecord), data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to write container start record for peer processes")
	}
	if err := p.bootLog(boot); err != nil {
		log.Warn().Err(err).Msg("Failed to append to the container boot log")
	}
}

// bootLogMost is the size at which the container boot log moves to its .1 copy, about a year of daily restarts with five profiles.
const bootLogMost = 256 << 10

// bootState is the sentinel in the data volume that tells the next container start how this one ended: it reads running from start
// until a clean stop, so a container killed by a signal, the OOM killer or a host crash leaves it running.
const bootState = "container-boot.json"

// bootSentinel is the content of bootState.
type bootSentinel struct {
	State string    `json:"state"`
	At    time.Time `json:"at"`
}

// Sentinel states, and the prior_exit labels the boot log derives from them.
const (
	bootRunning = "running"
	bootClean   = "clean"
	bootUnclean = "unclean"
	bootUnknown = "unknown"
)

// bootLog appends one line per profile to logs/container-boot.log in the data volume, so "why did my profile not come back" has a
// searchable answer across container restarts: whether this start serves the profile or skips it because a plugin runs it elsewhere,
// and whether the previous container start stopped cleanly. It then marks this start as running in the sentinel.
func (p *Profiles) bootLog(boot Boot) error {
	dir := filepath.Join(p.config.Dir(), "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, "container-boot.log")
	if info, err := os.Stat(path); err == nil && info.Size() >= bootLogMost {
		if err := os.Rename(path, path+".1"); err != nil {
			log.Warn().Err(err).Msg("Failed to rotate the container boot log")
		}
	}
	prior := bootUnknown
	if last, err := fsx.ReadJSON[bootSentinel](filepath.Join(dir, bootState)); err == nil {
		switch last.State {
		case bootRunning:
			prior = bootUnclean
		case bootClean:
			prior = bootClean
		}
	}
	names, err := p.List()
	if err != nil {
		return err
	}
	var lines strings.Builder
	stamp := boot.At.Format(time.RFC3339)
	for _, name := range names {
		action := "served"
		if p.Away(name) != nil {
			action = "skipped"
		}
		fmt.Fprintf(&lines, "%s profile=%s action=%s prior_exit=%s\n", stamp, name, action, prior)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(lines.String())
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return errors.Join(err, writeBootState(dir, bootRunning))
}

// writeBootState records state in the boot sentinel of the logs folder dir.
func writeBootState(dir, state string) error {
	data, err := json.Marshal(bootSentinel{State: state, At: time.Now().UTC()})
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(dir, bootState), data, 0o600)
}

// leftBoot marks a clean stop in the boot sentinel when this process started the container's volume, so the next start logs
// prior_exit=clean.
func (p *Profiles) leftBoot() {
	p.mu.Lock()
	boot := p.boot
	p.mu.Unlock()
	if !boot.Marked || !boot.Prepares || boot.Account.Runtime == "" || os.Getuid() != boot.Account.UID {
		return
	}
	if err := writeBootState(filepath.Join(p.config.Dir(), "logs"), bootClean); err != nil {
		log.Warn().Err(err).Msg("Failed to record the clean container stop")
	}
}

// Prepared returns the startup record saved by the container initialization process, or false if unavailable or stale.
func (p *Profiles) Prepared() (Boot, bool) {
	folder := os.Getenv("XDG_RUNTIME_DIR")
	if folder == "" {
		return Boot{}, false
	}
	data, err := os.ReadFile(filepath.Join(folder, startRecord))
	if err != nil {
		return Boot{}, false
	}
	var boot Boot
	if json.Unmarshal(data, &boot) != nil || boot.First == "" || boot.First != firstStarted() {
		return Boot{}, false
	}
	return boot, true
}

// unrooted validates non-root container startup, refusing mismatched users when initialization is required.
func (b *Boot) unrooted() error {
	uid := os.Geteuid()
	if uid != b.Account.UID {
		if b.Prepares {
			return fmt.Errorf("icebath's container was started as UID %d instead of image account %s, so startup failed: "+
				"that user does not own the data volume or runtime directory, and only root can initialize them.\n"+
				"To have icebath files owned by your host user, start the container as root (the default) and pass your IDs:\n"+
				"    docker run -e ICEBATH_UID=$(id -u) -e ICEBATH_GID=$(id -g) ...\n"+
				"NAS systems such as Synology, unRAID, and UGOS use PUID and PGID:\n"+
				"    docker run -e PUID=$(id -u) -e PGID=$(id -g) ...\n"+
				"At startup, the container assigns those IDs to its account and transfers the data volume instead of using --user.", uid,
				imageAccount)
		}
		b.problem("user", fmt.Sprintf("Running as UID %d instead of image account %s, so files written by this process will be owned by UID %d.", uid, imageAccount, uid))
		return nil
	}
	if b.UID > 0 && b.UID != b.Account.UID || b.GID > 0 && b.GID != b.Account.GID {
		b.problem("ids", "Container started as "+imageAccount+", so requested ICEBATH_UID/ICEBATH_GID values were not applied. "+
			"Start the container as root (the default) to remap account IDs.")
	}
	return nil
}

// asked parses the first set ID variable in names, returning a warning if out of range or invalid. The warning names the variable and
// not its value, because the profile doctor and status report it to clients that may be on another computer.
func asked(names []string) (int, string) {
	for _, name := range names {
		text := strings.TrimSpace(os.Getenv(name))
		if text == "" {
			continue
		}
		id, err := strconv.Atoi(text)
		if err != nil || strings.Trim(text, "0123456789") != "" || id < leastID || id > mostID {
			return 0, fmt.Sprintf("%s holds no account ID between %d and %d, so it is ignored. Set it to a whole number in that range.", name,
				leastID, mostID)
		}
		return id, ""
	}
	return 0, ""
}

// login configures environment variables for account and clears sudo environment leftovers.
func login(account server.Account) {
	os.Setenv("HOME", account.Home)
	os.Setenv("USER", account.Name)
	os.Setenv("LOGNAME", account.Name)
	if account.Shell != "" {
		os.Setenv("SHELL", account.Shell)
	}
	for _, name := range []string{"SUDO_USER", "SUDO_UID", "SUDO_GID", "SUDO_COMMAND", "SUDO_HOME", "SUDO_PS1"} {
		os.Unsetenv(name)
	}
}

// firstStarted identifies the life of PID 1 to detect container restarts: its start time in clock ticks from /proc/1/stat, after the
// host boot ID when the kernel offers it. Ticks count from the host boot, so a PID 1 started after a reboot can match the ticks of the
// PID 1 before it, and the boot ID tells the two apart.
func firstStarted() string {
	data, err := os.ReadFile("/proc/1/stat")
	if err != nil {
		return ""
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return ""
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 {
		return ""
	}
	if boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil && len(bytes.TrimSpace(boot)) > 0 {
		return string(bytes.TrimSpace(boot)) + ":" + fields[19]
	}
	return fields[19]
}
