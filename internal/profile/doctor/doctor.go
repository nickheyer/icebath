package doctor

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	profiles *profile.Profiles
}

// Registers the checks of the folder of the profile, of the other profiles of this computer, and of what the start in the container image
// made of the account and the data volume
func Register(host *doctor.Doctor, pr *profile.Profiles) {
	host.Register(checks{profiles: pr})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "profile.folder", Title: "Folder of the profile", Area: doctor.AreaStorage, Order: 1, Run: folder},
		{Name: "profile.access", Title: "Access to the icebath folder", Area: doctor.AreaStorage, Order: 2, Limit: accessLimit, Run: access},
		{Name: "profile.others", Title: "Other profiles", Area: doctor.AreaProfiles, Order: 10, Run: others},
		{Name: "profile.image", Title: "Start in the container image", Area: doctor.AreaSystem, Order: 30, Run: c.image},
	}
}

// Most entries of another owner the look through the data volume counts before it stops
const foreignMost = 1000

// What the start in the container image made of the container and how this process works there: what went wrong in the start of the
// process that prepared the container and in this one's, and files of the data volume another user holds where this process is the
// account; nothing outside the image
func (c checks) image(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	own := c.profiles.Boot()
	if !own.Marked {
		return nil, nil
	}
	problems := own.Problems
	if prepared, ok := c.profiles.Prepared(); ok && !own.Prepares {
		for _, problem := range prepared.Problems {
			if !slices.ContainsFunc(problems, func(p profile.Problem) bool { return p.Key == problem.Key }) {
				problems = append(problems, problem)
			}
		}
	}
	var out []doctor.Finding
	for _, problem := range problems {
		text, fix := worded(problem.Key)
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: text, Detail: problem.Text, Fix: fix, Key: problem.Key})
	}
	if account := own.Account; account.Named() && os.Getuid() == account.UID {
		if found, first := profile.Foreign(ctx, cfg.Dir(), account.UID, foreignMost); found > 0 {
			count, verb := strs.Count(found, "entry"), "belong"
			if found == 1 {
				verb = "belongs"
			}
			if found >= foreignMost {
				count = "At least " + count
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Capital(count) + " of the data volume " + verb + " to another user",
				Detail: first, Key: "foreign", Fix: "Start the container as root, the default, and the image hands them to its account as it " +
					"starts. Until then icebath can't change them."})
		}
	}
	if len(out) == 0 {
		account := own.Account
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The account of the image holds the data volume and its runtime folder",
			Detail: account.Name + ", uid " + strconv.Itoa(account.UID) + ", gid " + strconv.Itoa(account.GID)})
	}
	return out, nil
}

// Line and fix of a problem of the start in the image, by its key
func worded(key string) (string, string) {
	kind, _, _ := strings.Cut(key, ":")
	switch kind {
	case "uid", "gid":
		return "An id asked for the account of the image is not one", "Set ICEBATH_UID and ICEBATH_GID, or PUID and PGID, to numbers from 1 " +
			"to 65534, such as those id -u and id -g print on your computer."
	case "account":
		return "The image has no account for icebath to work as", "Build the image from icebath's Dockerfile, which makes the account icebath."
	case "remap":
		return "The account of the image could not take the ids asked for", "Start the container as root, the default, and without " +
			"--read-only, so its /etc/passwd and /etc/group can change."
	case "user":
		return "This process runs as a user of the image that is not its account", "Run icebath in the container as its account, such as " +
			"with docker exec -u icebath, or as root, which becomes the account."
	case "ids":
		return "The ids asked for were not given, as the container started as the account itself", "Start the container as root, the " +
			"default, so the image gives its account the ids ICEBATH_UID and ICEBATH_GID ask for."
	case "volume":
		return "The data volume was not handed to the account of the image", "Mount the volume at a path whose folders belong to root, with " +
			"no link among them, and start the container as root."
	case "files":
		return "Some entries of the data volume were left with another owner", "Give them to the account of the image yourself, or take out " +
			"the files with more than one name that belong to others, then start the container again."
	case "group":
		return "The account of the image did not join the group of a socket it uses", "Start the container as root, the default, and " +
			"without --read-only, so /etc/group can change."
	case "runtime":
		return "A runtime folder of the account was not used", "Point XDG_RUNTIME_DIR at a folder that is no link and belongs to the " +
			"account, or that is not there yet, and start the container as root."
	case "prepare":
		return "Something a feature does as the container starts was not done", "Start the container as root, the default, and without " +
			"--read-only; the detail says what was not done and why."
	}
	return "The start in the image went wrong", ""
}

// Whether the folder of the profile is there and takes files, as everything the profile keeps is written in it; and what the variables of
// the icebath folder ask that is not taken, or not put in force on its folders
func folder(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := cfg.ProfileDir(cfg.Profile())
	if !fsx.IsDir(dir) {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of the profile is gone", Detail: dir, Key: "gone",
			Fix: "Start icebath again, which makes it, or restore it from a backup."}}, nil
	}
	probe, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of the profile takes no files", Detail: doctor.Said(err), Key: "unwritable",
			Fix: "Give the user icebath runs as the right to write in " + dir + ", or free some disk space. " + fsx.Remedy(dir)}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	out := []doctor.Finding{{Status: doctor.Good, Text: "The folder of the profile takes files", Detail: dir}}
	return append(out, homeFindings(ctx, cfg)...), nil
}

// Most folders of another mode than the home's the doctor names
const unsettledMost = 5

// Longest the look at who may use the icebath folder takes, and the most entries it looks at
const (
	accessLimit = time.Minute
	accessMost  = 20000
)

// Whether the user of this process may use every entry of the icebath folder, as a run of Windows as administrator can leave entries to
// the administrators alone: those the user lacks, with a repair that gives them back, which itself needs a run as administrator when the
// administrators hold them. Nothing on another system, where root's files are the owner's to judge (profile.folder)
func access(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if runtime.GOOS != "windows" {
		return nil, nil
	}
	dir := cfg.Dir()
	real, seen, err := fsx.Survey(dir, accessMost)
	if err != nil {
		return nil, err
	}
	plan := fsx.Plan(dir, real, seen)
	repair := func(context.Context) (string, error) {
		done, err := fsx.RepairTree(dir)
		switch {
		case errors.Is(err, fsx.ErrNotElevated):
			return "", errors.New(fsx.ErrNotElevated.Error() + " Start icebath as administrator and repair again, or " +
				strings.ToLower(fsx.Remedy(dir)[:1]) + fsx.Remedy(dir)[1:])
		case err != nil:
			return "", err
		}
		said := strs.Capital(strs.Count(done.Granted, "entry")) + " given back to your user."
		if len(done.Failed) > 0 {
			said += " " + strs.Capital(strs.Count(len(done.Failed), "entry")) + " not: " + done.Failed[0].Path + ", " + done.Failed[0].Why
		}
		return said, nil
	}
	var out []doctor.Finding
	if len(plan.Grants) > 0 {
		first := plan.Grants[0].Path
		fix := "Repair gives them back to your user."
		if !fsx.Elevated() {
			fix = "Repair gives them back; as the administrators hold them, it needs icebath run as administrator. Or " +
				strings.ToLower(fsx.Remedy(dir)[:1]) + fsx.Remedy(dir)[1:]
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Your user may not use " + strs.Count(len(plan.Grants), "entry") + " of the " +
			"icebath folder", Detail: first, Key: "lacked", Fix: fix, Repair: repair})
	}
	if len(plan.Skips) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Links in the icebath folder are left as they are by its repairs",
			Detail: plan.Skips[0].Path + ": " + plan.Skips[0].Why, Key: "links"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Your user may use every entry of the icebath folder",
			Detail: strs.Count(len(seen), "entry") + " looked at"})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, nil
}

// What the variables of the home ask that is not taken, and folders of the icebath folder whose mode or owner is not the one the home asks,
// which a repair puts right
func homeFindings(ctx context.Context, cfg *config.Config) []doctor.Finding {
	settled := profile.Settled(cfg)
	var out []doctor.Finding
	for i, refused := range settled.Refused {
		variable, _, _ := strings.Cut(refused, " ")
		fix := "Set " + variable + " as the detail says, or unset it."
		if !strings.HasPrefix(variable, "ICEBATH_") && variable != "PUID" && variable != "PGID" {
			fix = refused
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A variable of the icebath folder is not taken", Detail: refused,
			Key: "variable:" + variable + ":" + strconv.Itoa(i), Fix: fix})
	}
	repair := func(context.Context) (string, error) {
		changed, problems := profile.Settle(cfg)
		if len(problems) > 0 {
			return "", errors.New(strings.Join(problems, " "))
		}
		return strs.Capital(strs.Count(changed, "entry")) + " took the mode and the owner the icebath folder asks.", nil
	}
	if unsettled := profile.Unsettled(cfg, unsettledMost); len(unsettled) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Folders of icebath are not made as the icebath folder asks",
			Detail: strings.Join(unsettled, ", ") + " not " + home.Octal(settled.Mode), Key: "modes", Repair: repair,
			Fix: "Repair gives them the mode " + home.Octal(settled.Mode) + "; icebath does as it starts."})
	}
	if settled.Owned() && os.Geteuid() == 0 && settled.UID >= 0 {
		if found, first := profile.Foreign(ctx, cfg.Dir(), settled.UID, foreignMost); found > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Entries of the icebath folder are not the owner's " + settled.By +
				" names", Detail: first, Key: "owner", Repair: repair, Fix: "Repair gives them to " + strconv.Itoa(settled.UID) + "."})
		}
	}
	return out
}

// Whether every other profile of this computer can be worked on: its settings and its keys file read
func others(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	fine := 0
	for _, name := range names {
		if name == cfg.Profile() {
			continue
		}
		if err := cfg.Usable(name); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Profile " + name + " can't be worked on", Detail: doctor.Said(err),
				Fix: strs.Full(err.Error()), Key: "unusable:" + name})
			continue
		}
		fine++
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "other profile", "reads", "read") + " well"})
	}
	return out, nil
}
