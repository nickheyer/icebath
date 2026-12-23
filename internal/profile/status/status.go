package status

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	profiles *profile.Profiles
}

func Register(host *status.Status, pr *profile.Profiles) status.Registrant {
	told := report{profiles: pr}
	host.Register(told)
	return told
}

// Sections builds the profile, storage, and container image status sections. The other profiles it counts and names are those this
// server lists to the connection, as ProfileService.List lists them: an isolated server lists its own, and a connection whose ticket
// reaches one profile is told about that one alone.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	name := ask.Config.Profile()
	names, err := r.profiles.List()
	if err != nil {
		return []status.Section{{Name: status.Profiles, Rows: []status.Row{{Label: "Profiles", Value: "Cannot be listed", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	scope := r.profiles.Scope()
	names = slices.DeleteFunc(names, func(other string) bool {
		return other != name && (scope != "" && other != scope || !server.Reaches(ctx, other))
	})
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
			folder.Notes = []string{"The disk containing the icebath folder is nearly full, preventing sessions, logs, and settings from being saved."}
		}
	}
	settled := profile.Settled(ask.Config)
	folder.Rows = append(folder.Rows, homeRows(settled)...)
	if fsx.Elevated() {
		folder.Rows = append(folder.Rows, status.Row{Label: "Run as administrator", Value: "Yes, newly created files are reassigned to your user",
			Mark: status.Warn})
	}
	if len(settled.Refused) > 0 {
		folder.Mark = status.Warn
		folder.Notes = append(folder.Notes, settled.Refused...)
	}
	rows := []status.Row{current, folder}
	info, err := r.profiles.Info(name)
	if err != nil {
		rows = append(rows, status.Row{Label: "Current profile", Value: "Cannot be read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}})
		return []status.Section{{Name: status.Profiles, Rows: rows}}
	}
	own := status.Row{Label: "Profile folder", Value: info.Path}
	marks := []string{}
	if info.Default {
		marks = append(marks, "the default profile")
	}
	if info.Sticky {
		marks = append(marks, "default")
	}
	if len(marks) > 0 {
		own.Notes = []string{strs.Full(name + " is " + strs.And(marks))}
	}
	env := status.Row{Label: ".env", Value: filepath.Join(info.Path, ".env"), Mark: status.Good}
	if !info.HasEnv {
		env = status.Row{Label: ".env", Mark: status.Off}
	}
	own.Rows = append(own.Rows, env)
	if info.HasSoul {
		own.Rows = append(own.Rows, status.Row{Label: "SOUL.md", Value: "Defines agent persona"})
	}
	if info.Distribution != "" {
		own.Rows = append(own.Rows, status.Row{Label: "Distribution", Value: info.Distribution + " " + info.DistributionVersion + " from " +
			info.DistributionSource})
	}
	if info.Bundled {
		own.Rows = append(own.Rows, status.Row{Label: "Bundled skills", Value: "All built-in skills included"})
	}
	if info.SyncImports {
		own.Rows = append(own.Rows, status.Row{Label: "Imports", Value: "Synced with other profiles"})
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
				row.Value = strs.Filled(info.Model, info.Provider)
				if info.Model != "" && info.Provider != "" {
					row.Value = info.Model + " on " + info.Provider
				}
				if info.Sticky {
					row.Value += ", startup default"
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

// image returns container account and data volume status rows when running inside the icebath image.
func (r report) image(dir string) []status.Row {
	boot := r.profiles.Boot()
	if !boot.Marked {
		return nil
	}
	uid := os.Getuid()
	who := status.Row{Label: "Account", Value: "UID " + strconv.Itoa(uid), Mark: status.Warn,
		Notes: []string{"Not the image account, so this user owns files written by icebath."}}
	switch account := boot.Account; {
	case uid == 0:
		who = status.Row{Label: "Account", Value: "root", Mark: status.Warn,
			Notes: []string{"icebath stays root in its image because " + server.StayRoot + " is set, so root owns written files."}}
	case account.Named() && uid == account.UID:
		who = status.Row{Label: "Account", Value: account.Name + ", uid " + strconv.Itoa(account.UID) + ", gid " + strconv.Itoa(account.GID),
			Mark: status.Good}
		if boot.Root {
			who.Value += ", dropped from root"
		}
	}
	volume := status.Row{Label: "Data volume", Value: dir + ", inside container layer", Mark: status.Warn,
		Notes: []string{"Data stored here is lost when the container is recreated. Mount a volume at " + dir + "."}}
	if profile.Mounted(dir) {
		volume = status.Row{Label: "Data volume", Value: dir + ", mounted volume", Mark: status.Good}
	}
	if owner, ok := profile.OwnerOf(dir); ok && owner != uid {
		volume.Mark = status.Warn
		volume.Notes = append(volume.Notes, "Owned by UID "+strconv.Itoa(owner)+", not the icebath user.")
	}
	return []status.Row{who, volume}
}

// homeRows formats resolved home directory suffix, mode, and ownership settings.
func homeRows(h home.Home) []status.Row {
	var rows []status.Row
	if h.Suffix != "" {
		rows = append(rows, status.Row{Label: "Name suffix", Value: h.Suffix + ", from " + home.SuffixVariable})
	}
	mode := status.Row{Label: "Folder mode", Value: home.Octal(h.Mode) + ", owner only"}
	switch {
	case h.Kept != "":
		mode.Value = "Managed by " + h.Kept
	case h.ModeAsked && h.Open():
		mode = status.Row{Label: "Folder mode", Value: home.Octal(h.Mode) + ", from " + home.ModeVariable, Mark: status.Warn,
			Notes: []string{"Other users can list or open icebath folders. Key files remain owner-readable only."}}
	case h.ModeAsked:
		mode.Value = home.Octal(h.Mode) + ", from " + home.ModeVariable
	}
	rows = append(rows, mode)
	if h.Owned() {
		owner := strconv.Itoa(h.UID) + ":" + strconv.Itoa(h.GID)
		if h.UID < 0 {
			owner = "group " + strconv.Itoa(h.GID)
		} else if h.GID < 0 {
			owner = "user " + strconv.Itoa(h.UID)
		}
		rows = append(rows, status.Row{Label: "Owner", Value: owner + ", from " + h.By})
	}
	return rows
}
