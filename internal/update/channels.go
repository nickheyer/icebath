package update

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
)

// Channels every install has: the latest stable release, and the newest build of the main branch
const (
	Stable = "stable"
	Main   = "main"
)

// Name of a channel: lower case letters and digits in words joined by dashes
var channelName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// Names Windows keeps for its devices, which no channel takes so its file may be written there
var devices = []string{"con", "prn", "aux", "nul", "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9", "lpt1", "lpt2",
	"lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9"}

// Why the text is no channel name, nil when it is one
func validChannel(name string) error {
	if !channelName.MatchString(name) || len(name) > 32 || slices.Contains(devices, name) {
		return fmt.Errorf("%q is not a channel name. A channel name uses lower case letters and digits joined by dashes, 32 characters at most, "+
			"such as stable, main or canary.", name)
	}
	return nil
}

// The channel an install follows, and why
type following struct {
	Channel string
	// The user chose it: kept for the install, given by its installer, or named for this update. A channel nobody chose never moves back
	Chosen bool
	// Where it was chosen: the install's record, the installer's stamp, the words of this update, or the default
	From string
}

// Where the channel of an install comes from
const (
	fromRecord  = "record"
	fromStamp   = "stamp"
	fromAsked   = "asked"
	fromDefault = "default"
)

// The record of each install, by its id
func records(cfg *config.Config) map[string]map[string]any {
	out := map[string]map[string]any{}
	for id, value := range cast.ToStringMap(cfg.Get(updatesconfig.Installs)) {
		if record, ok := value.(map[string]any); ok {
			out[id] = record
		}
	}
	return out
}

// Channel the install follows: the one named for this update, otherwise the one kept for it, otherwise the one its installer was given,
// otherwise the default. An error a user reads for a name that is no channel
func (u *Updater) following(in install.Install, asked string) (following, error) {
	if asked = strings.TrimSpace(asked); asked != "" {
		return following{Channel: asked, Chosen: true, From: fromAsked}, validChannel(asked)
	}
	if record, ok := records(u.config)[install.ID()]; ok {
		if name := cast.ToString(record[updatesconfig.InstallChannel]); name != "" {
			return following{Channel: name, Chosen: true, From: fromRecord}, validChannel(name)
		}
	}
	if in.Stamp.Channel != "" {
		return following{Channel: in.Stamp.Channel, Chosen: true, From: fromStamp}, validChannel(in.Stamp.Channel)
	}
	return following{Channel: u.defaultChannel(in), From: fromDefault}, nil
}

// defaultChannel returns the channel for an install without a chosen channel: stable for official icebath releases and checkouts, main
// for any other build
func (u *Updater) defaultChannel(in install.Install) string {
	if repo, err := parseRepo(u.repository(in)); err == nil && repo.official() && (install.Running().Published() || in.Method == install.Checkout) {
		return Stable
	}
	return Main
}

// repository returns the install's release repository: the setting, or the installer's record, or icebath's address.
func (u *Updater) repository(in install.Install) string {
	return cmp.Or(strings.TrimSpace(u.config.GetString(updatesconfig.Repository)), in.Stamp.Repository, install.Repository)
}

// Keeps the channel this install follows from now on, refusing an install whose updates are not icebath's. What to know of the change
func (u *Updater) SetChannel(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if err := validChannel(name); err != nil {
		return "", err
	}
	in := install.Current()
	if refusal := refusal(in, u.config); refusal != nil && refusal.Code != codeFolder {
		return "", errors.New("Channels don't apply to this icebath. " + refusal.Words)
	}
	if in.Program == "" {
		return "", errors.New("This icebath's program file can't be found, so its channel can't be saved.")
	}
	record := map[string]any{updatesconfig.InstallPath: filepath.Dir(in.Program), updatesconfig.InstallChannel: name}
	if err := u.config.Set(updatesconfig.Installs+"."+install.ID(), record); err != nil {
		return "", err
	}
	said := "This icebath follows the " + name + " channel from now on. /update installs its newest build."
	switch name {
	case Main:
		said += " Builds of main may keep things in a way an older release can't read: a backup before each update keeps a way back."
	case Stable:
		said += " A stable release older than this build may not be able to read this build's data, so updates stay on this build " +
			"until a newer release is out."
	default:
		said += " Builds of " + name + " may keep things in a way a stable release can't read: back up before you switch back."
	}
	return said, nil
}

// Keeps the channel a retired one sends its followers to as the install's, unless the user chose another meanwhile. Whether it was kept
func (u *Updater) adopt(id, program, retired, destination string) (bool, error) {
	if record, ok := records(u.config)[id]; ok {
		if current := cast.ToString(record[updatesconfig.InstallChannel]); current != "" && current != retired {
			return false, nil
		}
	}
	record := map[string]any{updatesconfig.InstallPath: filepath.Dir(program), updatesconfig.InstallChannel: destination}
	return true, u.config.Set(updatesconfig.Installs+"."+id, record)
}

// A record of an install that is no more: its folder is gone, or holds no program of icebath
type Stale struct {
	ID, Path, Channel string
	// Why it is stale, in a sentence
	Why string
}

// Records of installs that are no more, by id
func StaleRecords(cfg *config.Config) []Stale {
	var out []Stale
	all := records(cfg)
	for _, id := range slices.Sorted(maps.Keys(all)) {
		record := all[id]
		path := cast.ToString(record[updatesconfig.InstallPath])
		stale := Stale{ID: id, Path: path, Channel: cast.ToString(record[updatesconfig.InstallChannel])}
		switch program := filepath.Join(path, install.ProgramName(runtime.GOOS)); {
		case path == "":
			stale.Why = "It has no folder."
		case !exists(path):
			stale.Why = "Its folder " + path + " is gone."
		case !exists(program):
			stale.Why = "Its folder " + path + " no longer has an icebath program."
		default:
			if _, err := install.Read(program); err != nil {
				stale.Why = "The program in " + path + " is not icebath."
			}
		}
		if stale.Why != "" {
			out = append(out, stale)
		}
	}
	return out
}

// Forgets the records of installs, by id
func ForgetRecords(cfg *config.Config, ids []string) error {
	var errs []error
	for _, id := range ids {
		errs = append(errs, cfg.Set(updatesconfig.Installs+"."+id, nil))
	}
	return errors.Join(errs...)
}

// Whether the file or folder is there
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
