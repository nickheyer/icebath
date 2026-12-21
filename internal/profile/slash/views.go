package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	profiles *profile.Profiles
	// told is the profiles host's own status, which /profiles ends with.
	told status.Registrant
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		slash.View("profiles", "[<profile>]", "Switch between separate sets of settings", c.listed),
		slash.View("export", "[<profile>]", "Save a profile to a shareable archive", c.export),
	}
}

// listed names the profiles this server lists to the connection, marks the active one, and adds what the profiles host reports about
// them. A connection whose ticket reaches one profile is told about that one alone, as ProfileService.List tells it.
func (c commands) listed(ctx context.Context, call *slash.Call) (string, error) {
	active := call.Config.Profile()
	names, err := profile.Names(call.Config)
	if err != nil {
		return "", fmt.Errorf("The profiles could not be listed. %s", strs.Full(err.Error()))
	}
	names = slices.DeleteFunc(c.profiles.Scoped(names), func(name string) bool { return !server.Reaches(ctx, name) })
	slices.Sort(names)
	listed := make([]string, len(names))
	for i, name := range names {
		listed[i] = name
		if name == active {
			listed[i] += " [active]"
		}
	}
	said := "Profiles: " + strings.Join(listed, ", ") + "."
	if more := status.Said(ctx, call.Config, c.told); more != "" {
		said += "\n" + more
	}
	return said, nil
}

// export says which profile the export view saves, the named one or the caller's, and what its archive holds. The archive itself
// goes to a client through ProfileService.Export, which the export view calls to save it where the person chooses, so it is never
// built here: building it reads and compresses the whole profile folder in memory.
func (c commands) export(ctx context.Context, call *slash.Call) (string, error) {
	name := strings.TrimPrefix(strs.First(strings.Fields(call.Argument)), "@")
	if name == "" {
		name = call.Config.Profile()
	}
	canon, err := profile.Canon(name)
	if err != nil {
		return "", err
	}
	if !server.Reaches(ctx, canon) {
		return "", errors.New("This connection cannot access profile " + canon + ".")
	}
	if !c.profiles.Exists(canon) {
		return "", fmt.Errorf("Profile %s does not exist. See your profiles in /profiles.", canon)
	}
	return "Profile " + canon + " exports as a .tar.gz archive of its folder, without its credentials and without its installs, tools " +
		"and cache. The export view saves the archive to a file you choose.", nil
}
