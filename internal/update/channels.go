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

// Built-in update channels.
const (
	Stable = "stable"
	Main   = "main"
)

// channelName matches lowercase alphanumeric words separated by hyphens.
var channelName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// devices lists reserved Windows device names disallowed as channel names.
var devices = []string{"con", "prn", "aux", "nul", "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9", "lpt1", "lpt2",
	"lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9"}

// validChannel checks whether name is a valid channel identifier.
func validChannel(name string) error {
	if !channelName.MatchString(name) || len(name) > 32 || slices.Contains(devices, name) {
		return fmt.Errorf("%q is not a valid channel name. Use lowercase letters, digits, and hyphens, up to 32 characters "+
			"(for example stable, main, or canary).", name)
	}
	return nil
}

// following records the active update channel and its selection source.
type following struct {
	Channel string
	// Chosen is true when the channel was selected explicitly (unchosen defaults never downgrade).
	Chosen bool
	// From identifies the selection source (record, stamp, asked, or default).
	From string
}

// Selection sources for following.From.
const (
	fromRecord  = "record"
	fromStamp   = "stamp"
	fromAsked   = "asked"
	fromDefault = "default"
)

// records returns configured install records indexed by install ID.
func records(cfg *config.Config) map[string]map[string]any {
	out := map[string]map[string]any{}
	for id, value := range cast.ToStringMap(cfg.Get(updatesconfig.Installs)) {
		if record, ok := value.(map[string]any); ok {
			out[id] = record
		}
	}
	return out
}

// following resolves the update channel from the explicit override, install config, installer stamp, or default.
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

// defaultChannel returns stable for official releases and source checkouts, and main otherwise.
func (u *Updater) defaultChannel(in install.Install) string {
	if repo, err := parseRepo(u.repository(in)); err == nil && repo.official() && (install.Running().Published() || in.Method == install.Checkout) {
		return Stable
	}
	return Main
}

// repository returns the configured release repository, installer stamp repo, or default repo.
func (u *Updater) repository(in install.Install) string {
	return cmp.Or(strings.TrimSpace(u.config.GetString(updatesconfig.Repository)), in.Stamp.Repository, install.Repository)
}

// SetChannel saves the target update channel for this installation.
func (u *Updater) SetChannel(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if err := validChannel(name); err != nil {
		return "", err
	}
	in := install.Current()
	if refusal := refusal(in, u.config); refusal != nil && refusal.Code != codeFolder {
		return "", errors.New("Cannot configure channels for this installation. " + refusal.Words)
	}
	if in.Program == "" {
		return "", errors.New("The icebath binary path cannot be found, so the channel cannot be saved.")
	}
	record := map[string]any{updatesconfig.InstallPath: filepath.Dir(in.Program), updatesconfig.InstallChannel: name}
	if err := u.config.Set(updatesconfig.Installs+"."+install.ID(), record); err != nil {
		return "", err
	}
	said := "Now following the " + name + " channel. Run /update to install the latest build."
	switch name {
	case Main:
		said += " Main builds may use newer data formats incompatible with older releases, so create a backup before downgrading."
	case Stable:
		said += " Older stable releases may not read newer data, so updates will stay on this build until a newer release is published."
	default:
		said += " Builds from " + name + " may use data formats incompatible with stable releases, so back up before switching back."
	}
	return said, nil
}

// adopt updates the stored channel to destination when a retired channel redirects, unless already changed.
func (u *Updater) adopt(id, program, retired, destination string) (bool, error) {
	if record, ok := records(u.config)[id]; ok {
		if current := cast.ToString(record[updatesconfig.InstallChannel]); current != "" && current != retired {
			return false, nil
		}
	}
	record := map[string]any{updatesconfig.InstallPath: filepath.Dir(program), updatesconfig.InstallChannel: destination}
	return true, u.config.Set(updatesconfig.Installs+"."+id, record)
}

// Stale describes an install record with a missing binary or directory.
type Stale struct {
	ID, Path, Channel string
	// Why explains why the record is stale.
	Why string
}

// StaleRecords returns stale install records sorted by install ID.
func StaleRecords(cfg *config.Config) []Stale {
	var out []Stale
	all := records(cfg)
	for _, id := range slices.Sorted(maps.Keys(all)) {
		record := all[id]
		path := cast.ToString(record[updatesconfig.InstallPath])
		stale := Stale{ID: id, Path: path, Channel: cast.ToString(record[updatesconfig.InstallChannel])}
		switch program := filepath.Join(path, install.ProgramName(runtime.GOOS)); {
		case path == "":
			stale.Why = "Missing installation directory."
		case !exists(path):
			stale.Why = "Directory " + path + " no longer exists."
		case !exists(program):
			stale.Why = "Directory " + path + " does not contain an icebath binary."
		default:
			if _, err := install.Read(program); err != nil {
				stale.Why = "The binary in " + path + " is not a valid icebath binary."
			}
		}
		if stale.Why != "" {
			out = append(out, stale)
		}
	}
	return out
}

// ForgetRecords deletes install records for the given IDs.
func ForgetRecords(cfg *config.Config, ids []string) error {
	var errs []error
	for _, id := range ids {
		errs = append(errs, cfg.Set(updatesconfig.Installs+"."+id, nil))
	}
	return errors.Join(errs...)
}

// exists reports whether path exists.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
