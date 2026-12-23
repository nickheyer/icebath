package doctor

import (
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/install"
)

// Explanation appended to Windows service recovery fixes.
const onlyRestart = "The startup watchdog terminates a stalled server start, and only the service manager restarts it."

type checks struct{}

// Register adds install, image, and Windows service checks to host.
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "install.package", Title: "icebath package", Area: doctor.AreaInstall, Order: 40, Run: held},
		{Name: "install.image", Title: "Container image", Area: doctor.AreaInstall, Order: 45, Run: image},
		{Name: "install.service", Title: "Windows service recovery", Area: doctor.AreaInstall, Order: 46, Run: recovery},
	}
}

// recovery checks whether the supervising Windows service restarts icebath on failure.
func recovery(context.Context, *config.Config) ([]doctor.Finding, error) {
	return judged(install.Supervised(), restartsOnFailure), nil
}

// judged evaluates Windows service recovery configuration for s using restarts.
func judged(s install.Supervisor, restarts func(name string) (bool, error)) []doctor.Finding {
	if s.Kind != install.Service {
		return nil
	}
	if s.Name == "" {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Cannot read the supervising Windows service name to check recovery actions",
			Key: "unnamed", Fix: `Run tasklist /svc /fi "pid eq ` + strconv.Itoa(os.Getpid()) + `" ` +
				"in a Command Prompt to find the service name, then run sc.exe qfailure with that name and verify every failure " +
				"action is RESTART. " + onlyRestart}}
	}
	restarted, err := restarts(s.Name)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Cannot read recovery actions for Windows service " + s.Name,
			Detail: doctor.Said(err), Key: "unread", Fix: "Run sc.exe qfailure " + argument(s.Name) + " in a Command Prompt and verify " +
				"every failure action is RESTART. " + onlyRestart}}
	case !restarted:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Windows service " + s.Name + " does not restart icebath on every failure",
			Key: "recovery", Fix: "Run sc.exe failure " + argument(s.Name) + " reset= 86400 actions= restart/5000 from an " +
				"administrator Command Prompt to set RESTART for every failure. " + onlyRestart}}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Windows service " + s.Name + " restarts icebath on failure"}}
}

// argument quotes and escapes a Windows service name for sc.exe inside cmd.exe.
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

// held checks that an externally managed package still tracks icebath and matches the running binary.
func held(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	in := install.Current()
	h, ok := in.Held()
	if !ok {
		return nil, nil
	}
	var out []doctor.Finding
	if h.Lost {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " no longer lists icebath", Detail: h.Folder, Key: "lost",
			Fix: h.By + " will skip icebath during updates and package removal. " + h.Repair})
	}
	if h.Unusable != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " cannot update or remove icebath", Detail: h.Folder,
			Key: "unusable", Fix: h.Unusable + " " + h.Repair})
	}
	disk, err := install.Read(in.Program)
	if err != nil {
		return append(out, doctor.Finding{Status: doctor.Fail, Text: "Binary installed by " + h.By + " is not a valid icebath binary", Detail: doctor.Said(err),
			Key: "unreadable", Fix: h.Repair}), nil
	}
	if h.Version != "" && disk.Version != "" && install.Compare(h.Version, disk.Version) != 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " records icebath " + h.Version + ", but disk binary is " +
			disk.Shown(), Detail: in.Program, Key: "version", Fix: h.By + " bases updates on its recorded version. " + h.Repair})
	}
	running := install.Running()
	if disk.Version != running.Version || disk.Commit != running.Commit {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: h.By + " updated binary to " + disk.Shown() + ", while this process still " +
			"runs " + running.Shown(), Detail: in.Program, Key: "restart",
			Fix: "Restart the icebath server, and every program that runs one, to run the new binary."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: h.By + " manages icebath " + disk.Shown(), Detail: h.Folder})
	}
	return out, nil
}
