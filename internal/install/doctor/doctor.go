package doctor

import (
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/install"
)

// The reason every recovery fix gives for why the Windows service must start icebath again
const onlyRestart = "The startup watchdog ends a server start that stalls, and only the service manager starts it again."

type checks struct{}

// Registers the checks of how icebath came onto this computer and what keeps it running: the package a package manager keeps it in, the
// image it runs from, and the Windows service that starts it again
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "install.package", Title: "icebath package", Area: doctor.AreaInstall, Order: 40, Run: held},
		{Name: "install.image", Title: "Image of icebath", Area: doctor.AreaInstall, Order: 45, Run: image},
		{Name: "install.service", Title: "Windows service recovery", Area: doctor.AreaInstall, Order: 46, Run: recovery},
	}
}

// Whether the Windows service that runs this process starts icebath again each time it ends itself, read from the service manager.
// Nothing to say of a process no Windows service runs
func recovery(context.Context, *config.Config) ([]doctor.Finding, error) {
	return judged(install.Supervised(), restartsOnFailure), nil
}

// What the recovery actions of the service that runs this process mean for a server that ends itself. restarts answers whether the
// service with the given name is started again after every failure. The startup watchdog ends a stalled server start with an exit that
// the service manager counts as a failure, and the manager takes one recovery action per failure in turn, repeating the last one. Nothing
// to say for a supervisor other than a Windows service
func judged(s install.Supervisor, restarts func(name string) (bool, error)) []doctor.Finding {
	if s.Kind != install.Service {
		return nil
	}
	if s.Name == "" {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The name of the Windows service that runs icebath can't be read, so its " +
			"recovery actions were not checked", Key: "unnamed", Fix: `Run tasklist /svc /fi "pid eq ` + strconv.Itoa(os.Getpid()) + `" ` +
			"in a Command Prompt to find the name of the service, then sc.exe qfailure with that name, and check that each of its failure " +
			"actions is RESTART. " + onlyRestart}}
	}
	restarted, err := restarts(s.Name)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The recovery actions of the Windows service " + s.Name + " can't be read",
			Detail: doctor.Said(err), Key: "unread", Fix: "Run sc.exe qfailure " + argument(s.Name) + " in a Command Prompt and check that " +
				"each of its failure actions is RESTART. " + onlyRestart}}
	case !restarted:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The Windows service " + s.Name + " does not start icebath again each time it " +
			"ends itself", Key: "recovery", Fix: "Run sc.exe failure " + argument(s.Name) + " reset= 86400 actions= restart/5000 in a " +
			"Command Prompt run as administrator, which makes RESTART the action for every failure. " + onlyRestart}}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The Windows service " + s.Name + " starts icebath again each time it ends itself"}}
}

// A service name written as one argument that a Command Prompt passes to sc.exe. A name with a space, a tab, a quote or a character the
// Command Prompt acts on goes in quotes. A quote inside it is escaped with a backslash, as Windows splits a command line, and a character
// the Command Prompt acts on that falls outside its own count of quotes is escaped with a caret. Service names hold no backslash
func argument(name string) string {
	const acted = "&|<>^"
	if !strings.ContainsAny(name, " \t\""+acted) {
		return name
	}
	var b strings.Builder
	inside := false
	for _, r := range `"` + strings.ReplaceAll(name, `"`, `\"`) + `"` {
		switch {
		case r == '"':
			inside = !inside
		case !inside && strings.ContainsRune(acted, r):
			b.WriteByte('^')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Whether the package manager that holds the program still knows it, records the version in its folder, and whether the program it put
// there since is the one running. Nothing to say of a program no package manager holds
func held(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	in := install.Current()
	h, ok := in.Held()
	if !ok {
		return nil, nil
	}
	var out []doctor.Finding
	if h.Lost {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " no longer lists icebath", Detail: h.Folder, Key: "lost",
			Fix: h.By + " passes icebath by when it updates and leaves it when it removes packages. " + h.Repair})
	}
	if h.Unusable != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " can't update or remove icebath now", Detail: h.Folder,
			Key: "unusable", Fix: h.Unusable + " " + h.Repair})
	}
	disk, err := install.Read(in.Program)
	if err != nil {
		return append(out, doctor.Finding{Status: doctor.Fail, Text: "The program installed by " + h.By + " is not an icebath program", Detail: doctor.Said(err),
			Key: "unreadable", Fix: h.Repair}), nil
	}
	if h.Version != "" && disk.Version != "" && install.Compare(h.Version, disk.Version) != 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " records icebath " + h.Version + ", and its folder holds " +
			disk.Shown(), Detail: in.Program, Key: "version", Fix: h.By + " offers its updates by the version it records. " + h.Repair})
	}
	running := install.Running()
	if disk.Version != running.Version || disk.Commit != running.Commit {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " put icebath " + disk.Shown() + " in place, and this icebath still " +
			"runs " + running.Shown(), Detail: in.Program, Key: "restart",
			Fix: "Close every icebath terminal and open icebath again, and restart the icebath server, so they run the new program."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: h.By + " keeps icebath " + disk.Shown(), Detail: h.Folder})
	}
	return out, nil
}
