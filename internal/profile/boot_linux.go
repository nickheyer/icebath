//go:build linux

package profile

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What this process finds as it starts from the container image of icebath, before anything else of it runs. A process that prepares the
// container, the first of it or a server, refuses to start as a user of the image that is not its account, which could prepare nothing;
// started as root, it first gives the account the ids ICEBATH_UID and ICEBATH_GID ask for (PUID and PGID where those are not set). Any
// process started as root takes the login environment of the account from here, so every folder it works out is the account's, and
// becomes the account once Hand handed it what it needs. One that ICEBATH_DOCKER_EXEC_AS_ROOT keeps root changes nothing. The zero Boot
// outside the image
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
		return boot, fmt.Errorf("icebath can't read its image's accounts: %w", err)
	case !found && boot.Root && !config.Yes(os.Getenv(server.StayRoot)):
		return boot, fmt.Errorf("icebath runs from its container image as root, and the image has no account named %s to become, so it "+
			"did not start rather than run as root. Build the image from icebath's Dockerfile, or set %s=1 to run as root.", imageAccount,
			server.StayRoot)
	case !found:
		boot.problem("account", "The image has no account named "+imageAccount+", so icebath works as the user it was started as.")
		return boot, nil
	}
	boot.Account, boot.before = account, account
	if !boot.Root {
		return boot, boot.unrooted()
	}
	if config.Yes(os.Getenv(server.StayRoot)) {
		boot.Stays = true
		log.Warn().Msg("icebath runs as root in its container image because " + server.StayRoot + " is set, so root owns the files it writes")
		return boot, nil
	}
	if prepares && (boot.UID > 0 || boot.GID > 0) {
		done, err := remap(imageAccount, boot.UID, boot.GID)
		for _, line := range done {
			boot.did(line)
		}
		if err != nil {
			boot.problem("remap", "The account "+imageAccount+" could not take the ids asked for, so it keeps its own: "+err.Error())
		}
		if again, found, err := lookup(imageAccount); err == nil && found {
			boot.Account = again
		}
	}
	login(boot.Account)
	return boot, nil
}

// Hands the account of the image what it needs before this process becomes it. Where a process started as root prepares the container, the
// account joins the groups of the sockets the features reach (Joins), the data volume, the settings folder of this process, is handed to it
// with its runtime files, and each feature that prepares the container does so (Prepare). Then its runtime folder is made private to it,
// which a process started as the account makes itself. The account this process becomes, the zero one for a process that becomes no one:
// outside the image, started as a user of it, or kept root. The hand-over of the data volume leases the startup watchdog of the context
func (p *Profiles) Hand(ctx context.Context, boot Boot) server.Account {
	defer func() {
		p.mu.Lock()
		p.boot = boot
		p.mu.Unlock()
	}()
	if !boot.Marked || !boot.Account.Named() || boot.Stays {
		return server.Account{}
	}
	if !boot.Root {
		if os.Geteuid() == boot.Account.UID {
			boot.Account.Runtime = boot.runtime()
		}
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
			boot.problem("prepare", "Some of what the features do as the container starts was not done: "+err.Error())
		}
	}
	boot.Account.Runtime = boot.runtime()
	return boot.Account
}

// Has the account join the group of each socket a feature reaches that is mounted into the container: a gid the image has no group of
// gets one of the name the feature gives. Root's group too, as Docker Desktop gives its socket that group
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
			b.problem("group:"+wanted.Path, "The account "+b.Account.Name+" did not join the group of "+wanted.Title+", "+wanted.Path+", so it "+
				"can't use it: "+err.Error())
			continue
		}
		line := fmt.Sprintf("The account %s joins the group %s, gid %d, which owns %s, %s.", b.Account.Name, name, gid, wanted.Title,
			wanted.Path)
		if gid == 0 {
			line += " That is root's group, as Docker Desktop gives its socket, so the account may read and write what root's group may in " +
				"the container."
		}
		b.did(line)
		b.Account.Groups = append(b.Account.Groups, gid)
	}
}

// Hands the data volume to the account, made should it be missing, its runtime files and everything else below it, never through a link,
// under a progress lease of the startup watchdog the context carries
func (b *Boot) volume(ctx context.Context, dir string) {
	began := time.Now()
	h, err := hand(dir, b.Account.UID, b.Account.GID, b.before.UID, b.before.GID, 0o700, volumePhase, launch.StartupOf(ctx))
	if err != nil {
		b.problem("volume", "The data volume "+dir+" was not given to "+b.Account.Name+". "+strs.Full(err.Error()))
		return
	}
	b.did(fmt.Sprintf("The data volume %s now belongs to %s: %s changed owner in %s.", dir, b.Account.Name, strs.Count(h.changed, "entry"), took(began)))
	if left := h.leftover(); left != "" {
		b.problem("files", "In the data volume "+dir+", "+left)
	}
}

// Whether the folder is a mount point of its own, such as the data volume of a container, as this process sees them in /proc/self/mountinfo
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

// File in the runtime folder of the account where the process that prepared the container keeps what its start did, for the other
// processes of the container to read
const startRecord = "icebath-start.json"

// record saves this process's start record for the container's other processes, when this process prepared the container. The record is
// written as the account, after the process switched to it, into the account's runtime folder
func (p *Profiles) record() {
	p.mu.Lock()
	boot := p.boot
	p.mu.Unlock()
	if !boot.Marked || !boot.Prepares || boot.Account.Runtime == "" || os.Getuid() != boot.Account.UID {
		return
	}
	data, err := json.Marshal(boot)
	if err == nil {
		err = fsx.Write(filepath.Join(boot.Account.Runtime, startRecord), data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("A container's start record could not be saved for its other processes")
	}
}

// Prepared returns the start record that the process which prepared this container saved in the account's runtime folder. It returns
// false when this container has no saved record, such as when the record is from before a restart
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

// A process started as a user of the image rather than as root: the account itself goes on, with a warning should ids have been asked that
// only a start as root gives it. Another user is refused where the process prepares the container, and noted elsewhere
func (b *Boot) unrooted() error {
	uid := os.Geteuid()
	if uid != b.Account.UID {
		if b.Prepares {
			return fmt.Errorf("icebath's container was started as the user %d, not as the image account %s, so it did not "+
				"start: that user owns neither the data volume nor the runtime folder, and only a root start can prepare them.\n"+
				"To make icebath's files belong to your own user, start the container as root, the default, and pass your ids:\n"+
				"    docker run -e ICEBATH_UID=$(id -u) -e ICEBATH_GID=$(id -g) ...\n"+
				"NAS systems such as Synology, unRAID and UGOS call them PUID and PGID:\n"+
				"    docker run -e PUID=$(id -u) -e PGID=$(id -g) ...\n"+
				"On start, the image assigns those ids to its account and gives it the data volume, which replaces --user.", uid,
				imageAccount)
		}
		b.problem("user", fmt.Sprintf("This process runs as the user %d, not as the image account %s, so that user owns the files "+
			"it writes.", uid, imageAccount))
		return nil
	}
	if b.UID > 0 && b.UID != b.Account.UID || b.GID > 0 && b.GID != b.Account.GID {
		b.problem("ids", "The container was started as "+imageAccount+" itself, so the ids ICEBATH_UID and ICEBATH_GID ask for were not "+
			"given to it. Start the container as root, the default, for the image to give them.")
	}
	return nil
}

// Id the first of the variables that is set asks for, zero for none, and why a value is not taken: one outside leastID to mostID
func asked(names []string) (int, string) {
	for _, name := range names {
		text := strings.TrimSpace(os.Getenv(name))
		if text == "" {
			continue
		}
		id, err := strconv.Atoi(text)
		if err != nil || strings.Trim(text, "0123456789") != "" || id < leastID || id > mostID {
			return 0, fmt.Sprintf("%s is %q, but an account id must be a number from %d to %d, so it is ignored.", name, text, leastID,
				mostID)
		}
		return id, ""
	}
	return 0, ""
}

// Sets the environment a sign-in of the account has, so every folder this process works out before it becomes the account is the
// account's: its home, its name and its shell. What sudo leaves behind goes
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

// Start of the first process of the container in ticks of the system, which a restart of the container changes. Empty when it can't be read
func firstStarted() string {
	data, err := os.ReadFile("/proc/1/stat")
	if err != nil {
		return ""
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return ""
	}
	if fields := strings.Fields(string(data[end+1:])); len(fields) > 19 {
		return fields[19]
	}
	return ""
}
