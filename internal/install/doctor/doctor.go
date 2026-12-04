package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/install"
)

type checks struct{}

// Registers the checks of how icebath came onto this computer: the package a package manager keeps it in, and the image it runs from
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "install.package", Title: "icebath package", Area: doctor.AreaInstall, Order: 40, Run: held},
		{Name: "install.image", Title: "Image of icebath", Area: doctor.AreaInstall, Order: 45, Run: image},
	}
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
