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

// Register adds checks for the profile directory, other local profiles, and container image startup state.
func Register(host *doctor.Doctor, pr *profile.Profiles) {
	host.Register(checks{profiles: pr})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "profile.folder", Title: "Profile folder", Area: doctor.AreaStorage, Order: 1, Run: folder},
		{Name: "profile.access", Title: "Access to icebath folder", Area: doctor.AreaStorage, Order: 2, Limit: accessLimit, Run: access},
		{Name: "profile.others", Title: "Other profiles", Area: doctor.AreaProfiles, Order: 10, Run: others},
		{Name: "profile.image", Title: "Container image startup", Area: doctor.AreaSystem, Order: 30, Run: c.image},
	}
}

// foreignMost caps the number of foreign-owned entries counted in the data volume.
const foreignMost = 1000

// image checks container image startup errors and data volume entries owned by other users.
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Capital(count) + " in the data volume " + verb + " to another user",
				Detail: first, Key: "foreign", Fix: "Start the container as root, the default, so the image updates ownership on " +
					"startup. Until then, icebath cannot modify them."})
		}
	}
	if len(out) == 0 {
		account := own.Account
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The image account owns the data volume and runtime folder",
			Detail: account.Name + ", uid " + strconv.Itoa(account.UID) + ", gid " + strconv.Itoa(account.GID)})
	}
	return out, nil
}

// worded returns a summary and fix for a container startup problem key.
func worded(key string) (string, string) {
	kind, _, _ := strings.Cut(key, ":")
	switch kind {
	case "uid", "gid":
		return "Invalid UID or GID requested for the image account", "Set ICEBATH_UID and ICEBATH_GID, or PUID and PGID, to numbers from 1 " +
			"to 65534, matching id -u and id -g on your host."
	case "account":
		return "The image is missing the icebath user account", "Build the image from the icebath Dockerfile, which creates the icebath account."
	case "remap":
		return "Could not update image account IDs", "Start the container as root, the default, and without " +
			"--read-only so /etc/passwd and /etc/group can be updated."
	case "user":
		return "This process is running as the wrong container user", "Run icebath as the image account, such as " +
			"with docker exec -u icebath, or as root."
	case "ids":
		return "Requested UID/GID ignored because the container started as the image account", "Start the container as root, the " +
			"default, so the image applies ICEBATH_UID and ICEBATH_GID to its account."
	case "volume":
		return "The container user could not take ownership of the data volume", "Mount the volume under root-owned directories without symlinks, then start the container as root."
	case "files":
		return "Some data volume entries still belong to another user", "Change ownership to the container user, or remove hard-linked files owned by other users, then restart the container."
	case "group":
		return "The container user could not join a required socket group", "Start the container as root without --read-only so /etc/group can be updated."
	case "runtime":
		return "The user runtime folder could not be used", "Set XDG_RUNTIME_DIR to a folder owned by the container user, or a path that does not exist yet. Avoid symlinks and start the container as root."
	case "prepare":
		return "Container startup preparation failed", "Start the container as root without --read-only. Check the error details for the failed step."
	}
	return "Container image startup failed", ""
}

// folder verifies that the profile folder exists, is writable, and matches configured permissions and ownership.
func folder(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := cfg.ProfileDir(cfg.Profile())
	for _, path := range []string{cfg.Dir(), dir} {
		if path == "" {
			continue
		}
		if found, err := profile.Links(path); err != nil {
			storageErr := &profile.StorageError{Path: path, Links: found, Err: err}
			return []doctor.Finding{{Status: doctor.Fail, Text: "The icebath storage folder is unavailable",
				Detail: storageErr.Error(), Key: "unavailable",
				Fix: "Check the symlink target and verify its drive is mounted. Your settings were not changed."}}, nil
		}
	}
	if !fsx.IsDir(dir) {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The profile folder is missing", Detail: dir, Key: "gone",
			Fix: "Restart icebath to recreate it, or restore it from a backup."}}, nil
	}
	probe, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The profile folder is not writable", Detail: doctor.Said(err), Key: "unwritable",
			Fix: "Grant write permission on " + dir + " to the user running icebath, or free disk space. " + fsx.Remedy(dir)}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	out := []doctor.Finding{{Status: doctor.Good, Text: "The profile folder is writable", Detail: dir}}
	return append(out, homeFindings(ctx, cfg)...), nil
}

// unsettledMost caps the number of folders with mismatched permissions listed by the check.
const unsettledMost = 5

// accessLimit and accessMost bound the Windows ACL scan.
const (
	accessLimit = time.Minute
	accessMost  = 20000
)

// access checks Windows ACL permissions across the icebath folder and repairs entries restricted to administrators.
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
			return "", errors.New(fsx.ErrNotElevated.Error() + " Start icebath as administrator and run repair again, or " +
				strings.ToLower(fsx.Remedy(dir)[:1]) + fsx.Remedy(dir)[1:])
		case err != nil:
			return "", err
		}
		said := "Restored access to " + strs.Count(done.Granted, "entry") + " for your user."
		if len(done.Failed) > 0 {
			said += " Failed on " + strs.Count(len(done.Failed), "entry") + ": " + done.Failed[0].Path + ", " + done.Failed[0].Why
		}
		return said, nil
	}
	var out []doctor.Finding
	if len(plan.Grants) > 0 {
		first := plan.Grants[0].Path
		fix := "Run repair to restore access for your user."
		if !fsx.Elevated() {
			fix = "Run repair as administrator to restore access to administrator-owned entries, or " +
				strings.ToLower(fsx.Remedy(dir)[:1]) + fsx.Remedy(dir)[1:]
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Your user cannot access " + strs.Count(len(plan.Grants), "entry") + " in the " +
			"icebath folder", Detail: first, Key: "lacked", Fix: fix, Repair: repair})
	}
	if len(plan.Skips) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Symlinks in the icebath folder are skipped during repair",
			Detail: plan.Skips[0].Path + ": " + plan.Skips[0].Why, Key: "links"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Your user has access to every entry in the icebath folder",
			Detail: "Checked " + strs.Count(len(seen), "entry")})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, nil
}

// homeFindings reports ignored home environment variables and folders with mismatched permissions or ownership.
func homeFindings(ctx context.Context, cfg *config.Config) []doctor.Finding {
	settled := profile.Settled(cfg)
	var out []doctor.Finding
	for i, refused := range settled.Refused {
		variable, _, _ := strings.Cut(refused, " ")
		fix := "Set " + variable + " to a valid value as described in the detail, or unset it."
		if !strings.HasPrefix(variable, "ICEBATH_") && variable != "PUID" && variable != "PGID" {
			fix = refused
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "An icebath folder environment variable was ignored", Detail: refused,
			Key: "variable:" + variable + ":" + strconv.Itoa(i), Fix: fix})
	}
	repair := func(context.Context) (string, error) {
		changed, problems := profile.Settle(cfg, nil)
		if len(problems) > 0 {
			return "", errors.New(strings.Join(problems, " "))
		}
		return "Updated permissions and ownership on " + strs.Count(changed, "entry") + ".", nil
	}
	if unsettled := profile.Unsettled(cfg, unsettledMost); len(unsettled) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Some icebath folders do not have the configured permissions",
			Detail: strings.Join(unsettled, ", ") + " (expected " + home.Octal(settled.Mode) + ")", Key: "modes", Repair: repair,
			Fix: "Run repair to set mode " + home.Octal(settled.Mode) + ". icebath also applies this on startup."})
	}
	if settled.Owned() && os.Geteuid() == 0 && settled.UID >= 0 {
		if found, first := profile.Foreign(ctx, cfg.Dir(), settled.UID, foreignMost); found > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Some entries in the icebath folder do not match the owner set by " +
				settled.By, Detail: first, Key: "owner", Repair: repair, Fix: "Run repair to change ownership to UID " + strconv.Itoa(settled.UID) + "."})
		}
	}
	return out
}

// others verifies that every other profile's settings and keys can be loaded.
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Profile " + name + " cannot be loaded", Detail: doctor.Said(err),
				Fix: strs.Full(err.Error()), Key: "unusable:" + name})
			continue
		}
		fine++
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "other profile", "loads", "load") + " cleanly"})
	}
	return out, nil
}
