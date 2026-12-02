package status

import (
	"context"
	"os"
	"path/filepath"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	profiles *profile.Profiles
}

func Register(host *status.Status, pr *profile.Profiles) {
	host.Register(report{profiles: pr})
}

// The profile the report is of among the others: its name and how many there are in the brief report; the icebath folder with the room
// left on its disk, the profile's own folder and files, the distribution it came from, every other profile with its model, and in the
// container image the account and the data volume, in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	name := ask.Config.Profile()
	names, err := r.profiles.List()
	if err != nil {
		return []status.Section{{Name: status.Profiles, Rows: []status.Row{{Label: "Profiles", Value: "Can't be listed", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	current := status.Row{Label: "Profile", Value: name}
	if len(names) > 1 {
		current.Value += ", one of " + strs.Count(len(names), "profile")
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Profiles, Rows: []status.Row{current}}}
	}
	folder := status.Row{Label: "icebath folder", Value: ask.Config.Dir()}
	if free, total, ok := fsx.Disk(ask.Config.Dir()); ok {
		folder.Value += ", " + strs.Size(float64(free)) + " free of " + strs.Size(float64(total))
		if free < 1<<30 {
			folder.Mark = status.Warn
			folder.Notes = []string{"The disk of the icebath folder is nearly full, which stops sessions, logs and settings from being saved."}
		}
	}
	settled := profile.Settled(ask.Config)
	folder.Rows = append(folder.Rows, homeRows(settled)...)
	if fsx.Elevated() {
		folder.Rows = append(folder.Rows, status.Row{Label: "Run as administrator", Value: "Yes, and what it makes there is given back to your user",
			Mark: status.Warn})
	}
	if len(settled.Refused) > 0 {
		folder.Mark = status.Warn
		folder.Notes = append(folder.Notes, settled.Refused...)
	}
	rows := []status.Row{current, folder}
	info, err := r.profiles.Info(name)
	if err != nil {
		rows = append(rows, status.Row{Label: "This profile", Value: "Can't be read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}})
		return []status.Section{{Name: status.Profiles, Rows: rows}}
	}
	own := status.Row{Label: "Its folder", Value: info.Path}
	marks := []string{}
	if info.Default {
		marks = append(marks, "the default profile")
	}
	if info.Sticky {
		marks = append(marks, "the one icebath opens with")
	}
	if len(marks) > 0 {
		own.Notes = []string{strs.Full(name + " is " + strs.And(marks))}
	}
	env := status.Row{Label: ".env", Value: filepath.Join(info.Path, ".env"), Mark: status.Good}
	if !info.HasEnv {
		env = status.Row{Label: ".env", Value: "None", Mark: status.Off}
	}
	own.Rows = append(own.Rows, env)
	if info.HasSoul {
		own.Rows = append(own.Rows, status.Row{Label: "SOUL.md", Value: "Gives the agent its persona"})
	}
	if info.Distribution != "" {
		own.Rows = append(own.Rows, status.Row{Label: "Distribution", Value: info.Distribution + " " + info.DistributionVersion + " from " +
			info.DistributionSource})
	}
	if info.Bundled {
		own.Rows = append(own.Rows, status.Row{Label: "Bundled skills", Value: "Every skill that comes with icebath"})
	}
	if info.SyncImports {
		own.Rows = append(own.Rows, status.Row{Label: "Imports", Value: "Kept in step with what other profiles import"})
	}
	rows = append(rows, own)
	if len(names) > 1 {
		others := status.Row{Label: "Other profiles", Value: strs.Count(len(names)-1, "profile")}
		for _, other := range names {
			if other == name {
				continue
			}
			row := status.Row{Label: other}
			if info, err := r.profiles.Info(other); err == nil {
				row.Value = strs.Filled(info.Model, "No model set")
				if info.Provider != "" {
					row.Value += " on " + info.Provider
				}
				if info.Sticky {
					row.Value += ", opened first"
				}
			}
			others.Rows = append(others.Rows, row)
		}
		rows = append(rows, others)
	}
	sections := []status.Section{{Name: status.Profiles, Rows: rows}}
	if image := r.image(ask.Config.Dir()); len(image) > 0 {
		sections = append(sections, status.Section{Name: status.Computer, Rows: image})
	}
	return sections
}

// In the container image of icebath, among the rows of this computer: the account this process works as and how it came to, and the data
// volume, whether it is mounted into the container and whose it is; none outside the image
func (r report) image(dir string) []status.Row {
	boot := r.profiles.Boot()
	if !boot.Marked {
		return nil
	}
	uid := os.Getuid()
	who := status.Row{Label: "Account", Value: "The user " + strconv.Itoa(uid), Mark: status.Warn,
		Notes: []string{"It is not the account of the image, so what icebath writes is that user's."}}
	switch account := boot.Account; {
	case uid == 0:
		who = status.Row{Label: "Account", Value: "root", Mark: status.Warn,
			Notes: []string{"icebath stays root in its image, as " + server.StayRoot + " asks, so what it writes is root's."}}
	case account.Named() && uid == account.UID:
		who = status.Row{Label: "Account", Value: account.Name + ", uid " + strconv.Itoa(account.UID) + ", gid " + strconv.Itoa(account.GID),
			Mark: status.Good}
		if boot.Root {
			who.Value += ", which this process became as it started as root"
		}
	}
	volume := status.Row{Label: "Data volume", Value: dir + ", part of the container", Mark: status.Warn,
		Notes: []string{"What icebath keeps there is lost when the container is made again. Mount a volume at " + dir + "."}}
	if profile.Mounted(dir) {
		volume = status.Row{Label: "Data volume", Value: dir + ", mounted into the container", Mark: status.Good}
	}
	if owner, ok := profile.OwnerOf(dir); ok && owner != uid {
		volume.Mark = status.Warn
		volume.Notes = append(volume.Notes, "It belongs to the user "+strconv.Itoa(owner)+", not to the one icebath works as.")
	}
	return []status.Row{who, volume}
}

// What the variables of the home make of the icebath folder: the suffix of its name, the mode its folders are made with or who decides
// it instead, and the owner a process running as root gives them to
func homeRows(h home.Home) []status.Row {
	var rows []status.Row
	if h.Suffix != "" {
		rows = append(rows, status.Row{Label: "Name suffix", Value: h.Suffix + ", as " + home.SuffixVariable + " asks"})
	}
	mode := status.Row{Label: "Folders made", Value: home.Octal(h.Mode) + ", the owner's alone"}
	switch {
	case h.Kept != "":
		mode.Value = "Left to " + h.Kept
	case h.ModeAsked && h.Open():
		mode = status.Row{Label: "Folders made", Value: home.Octal(h.Mode) + ", as " + home.ModeVariable + " asks", Mark: status.Warn,
			Notes: []string{"Others than the owner may list or open the folders of icebath. The files that hold keys stay the owner's alone."}}
	case h.ModeAsked:
		mode.Value = home.Octal(h.Mode) + ", as " + home.ModeVariable + " asks"
	}
	rows = append(rows, mode)
	if h.Owned() {
		owner := strconv.Itoa(h.UID) + ":" + strconv.Itoa(h.GID)
		if h.UID < 0 {
			owner = "the group " + strconv.Itoa(h.GID)
		} else if h.GID < 0 {
			owner = "the user " + strconv.Itoa(h.UID)
		}
		rows = append(rows, status.Row{Label: "Given to", Value: owner + ", from " + h.By})
	}
	return rows
}
