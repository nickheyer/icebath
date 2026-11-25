package status

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/internal/install"
	"github.com/nickheyer/icebath/internal/packages"
	"github.com/nickheyer/icebath/internal/terminal"
	"github.com/nickheyer/icebath/pkg/proc"
	"github.com/nickheyer/icebath/pkg/strs"
)

// What the host says of itself: the program and the computer it runs on
type own struct {
	status *Status
}

func (o own) Sections(_ context.Context, ask Ask) []Section {
	build := built()
	if ask.Depth == Brief {
		return []Section{{Name: Icebath, Rows: []Row{{Label: "Version", Value: build.version() + " on " + terminal.Host()}}}}
	}
	return []Section{{Name: Icebath, Rows: o.program(build)}, {Name: Computer, Rows: computer()}}
}

// What a build says of itself
type build struct {
	// Version the build was given, empty for a build that was given none
	tag string
	// Commit it was built from, when, and whether the tree had changes not committed
	commit   string
	when     time.Time
	modified bool
	// Tags it was built with, which leave features out
	tags []string
}

// The build of this process as the install host reads it, the one version identity of icebath: stamped by version control, or given with
// -X where the build had none, such as a build by Nix or in the image's build stage
func built() build {
	running := install.Running()
	b := build{commit: running.Commit, when: running.Time, modified: running.Modified,
		tags: strings.FieldsFunc(running.Tags, func(r rune) bool { return r == ',' || r == ' ' })}
	if running.Published() {
		b.tag = running.Shown()
	}
	return b
}

// The version as a person reads it, the commit of a build given none
func (b build) version() string {
	switch {
	case b.tag != "":
		return b.tag
	case b.commit != "":
		return "development build " + strs.Head(b.commit, 8)
	}
	return "development build"
}

// Rows of the program: its version, the commit it was built from, the Go it was built with, the features it was built with, where it is
// and this process of it
func (o own) program(b build) []Row {
	rows := []Row{{Label: "Version", Value: cmp.Or(b.tag, "Development build")}}
	if b.commit != "" {
		commit := strs.Head(b.commit, 12)
		if !b.when.IsZero() {
			commit += " of " + b.when.Local().Format(time.DateOnly)
		}
		row := Row{Label: "Commit", Value: commit}
		if b.modified {
			row.Value += ", with changes not committed"
			row.Mark = Warn
		}
		rows = append(rows, row)
	}
	rows = append(rows, Row{Label: "Go", Value: runtime.Version() + ", " + runtime.GOOS + "/" + runtime.GOARCH}, b.features())
	if program, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(program); err == nil {
			program = resolved
		}
		rows = append(rows, Row{Label: "Program", Value: program})
	}
	process := fmt.Sprintf("Process %d, started %s ago", os.Getpid(), strs.Rounded(time.Since(o.status.started)))
	if account, err := user.Current(); err == nil {
		process += " as " + account.Username
	}
	return append(rows, Row{Label: "This process", Value: process})
}

// Row of the features the program was built with, by the tags of its build
func (b build) features() Row {
	row := Row{Label: "Built with", Value: "Every feature"}
	var other []string
	for _, tag := range b.tags {
		switch tag {
		case "icebath_core":
			row.Value = "The core features alone"
		case "icebath_noextras":
			row.Value = "Every feature but the extras"
		default:
			other = append(other, tag)
		}
	}
	if len(other) > 0 {
		row.Value += ", tags " + strings.Join(other, ", ")
	}
	return row
}

// Rows of this computer: its system, machine, processors, memory, what it runs inside, and the shell, locale, time zone and proxy this
// process has
func computer() []Row {
	system := terminal.Host()
	if name := distribution(); name != "" {
		system = name + ", " + system
	}
	rows := []Row{
		{Label: "System", Value: system},
		{Label: "Machine", Value: runtime.GOARCH + ", programs installed for " + packages.CurrentTarget()},
		{Label: "Processors", Value: strs.Number(float64(runtime.NumCPU()))},
	}
	if memory, ok := proc.ReadMemory(); ok {
		row := Row{Label: "Memory", Value: strs.Size(float64(memory.Available)) + " free of " + strs.Size(float64(memory.Total))}
		if memory.Available < memory.Total/10 {
			row.Mark = Warn
		}
		rows = append(rows, row)
	}
	if features := proc.CPUFeatures(); len(features) > 0 {
		rows = append(rows, Row{Label: "Processor features", Value: strings.Join(features, ", ")})
	}
	rows = append(rows, graphics()...)
	if row, ok := battery(); ok {
		rows = append(rows, row)
	}
	switch {
	case proc.Termux():
		rows = append(rows, Row{Label: "Runs in", Value: "Termux on Android"})
	case proc.Android():
		rows = append(rows, Row{Label: "Runs in", Value: "Android"})
	case terminal.InWSL():
		rows = append(rows, Row{Label: "Runs in", Value: "WSL on Windows"})
	case terminal.InContainer():
		rows = append(rows, Row{Label: "Runs in", Value: "A container"})
	}
	if shell := cmp.Or(os.Getenv("SHELL"), os.Getenv("ComSpec")); shell != "" {
		rows = append(rows, Row{Label: "Shell", Value: shell})
	}
	if locale := cmp.Or(os.Getenv("LC_ALL"), os.Getenv("LC_MESSAGES"), os.Getenv("LANG")); locale != "" {
		rows = append(rows, Row{Label: "Locale", Value: locale})
	}
	now := time.Now()
	zone, _ := now.Zone()
	if name := time.Local.String(); name != "Local" {
		zone = name
	}
	rows = append(rows, Row{Label: "Time zone", Value: zone + ", UTC" + now.Format("-07:00")})
	if proxy := proxied(); proxy != "" {
		rows = append(rows, Row{Label: "Proxy", Value: proxy})
	}
	return rows
}

// Rows of the graphics processors, discrete ones first: each with its memory and how much of it is free, its driver, the newest CUDA that
// driver runs and how busy it is; an NVIDIA one no driver of NVIDIA serves said so
func graphics() []Row {
	found := proc.ReadGPUs()
	if len(found) == 0 {
		return []Row{{Label: "Graphics", Value: "None the system tells of", Mark: Off}}
	}
	var rows []Row
	for i, g := range found {
		row := Row{Label: "Graphics", Value: g.Title()}
		if len(found) > 1 {
			row.Label += " " + strconv.Itoa(i+1)
		}
		switch {
		case g.Shared && g.Memory > 0:
			row.Value += ", in the computer's memory, " + strs.Size(float64(g.Free)) + " free of " + strs.Size(float64(g.Memory))
		case g.Shared:
			row.Value += ", in the computer's memory"
		case g.Memory > 0 && g.Free > 0:
			row.Value += ", " + strs.Size(float64(g.Free)) + " free of " + strs.Size(float64(g.Memory)) + " of its own"
		case g.Memory > 0:
			row.Value += ", " + strs.Size(float64(g.Memory)) + " of its own"
		}
		if driver := g.DriverTitle(); driver != "" {
			row.Rows = append(row.Rows, Row{Label: "Driver", Value: driver})
		}
		if g.CUDA != "" {
			row.Rows = append(row.Rows, Row{Label: "CUDA", Value: "Runs CUDA " + g.CUDA + " and older"})
		}
		if g.Busy >= 0 {
			row.Rows = append(row.Rows, Row{Label: "Busy", Value: strconv.Itoa(g.Busy) + "%"})
		}
		switch {
		case g.Vendor != proc.NVIDIA:
		case g.Module == "nouveau":
			row.Mark = Warn
			row.Notes = append(row.Notes, "The open nouveau driver runs no CUDA, so local models run on it through Vulkan at most. NVIDIA's "+
				"driver runs them fastest.")
		case g.CUDA == "" && g.Driver == "":
			row.Mark = Warn
			row.Notes = append(row.Notes, "No driver of NVIDIA answers for it. Install the driver from nvidia.com for local models to run on it.")
		}
		rows = append(rows, row)
	}
	return rows
}

// Row of the battery: its charge, whether the computer runs on it, charges or is plugged in, how long it lasts and of how many batteries
// it is, marked by alpha's category of it; false on a computer without one
func battery() (Row, bool) {
	b, has := proc.ReadBattery()
	if !has {
		return Row{}, false
	}
	var parts []string
	if b.Percent >= 0 {
		parts = append(parts, strconv.Itoa(b.Percent)+"%")
	}
	switch {
	case b.Draining && b.Left > 0:
		parts = append(parts, "on battery, "+strs.Rounded(b.Left)+" left")
	case b.Draining:
		parts = append(parts, "on battery")
	case b.Charging:
		parts = append(parts, "charging")
	case b.Plugged:
		parts = append(parts, "plugged in")
	}
	if b.Cells > 1 {
		parts = append(parts, "of "+strs.Count(b.Cells, "battery"))
	}
	row := Row{Label: "Battery", Value: strs.Capital(strings.Join(parts, ", "))}
	if row.Value == "" {
		row.Value = "Its charge is not told"
	}
	switch b.Category() {
	case proc.BatteryGood:
		row.Mark = Good
	case proc.BatteryWarn:
		row.Mark = Warn
	case proc.BatteryBad, proc.BatteryCritical:
		row.Mark = Bad
	default:
		row.Mark = Off
	}
	if b.Category() == proc.BatteryCritical {
		row.Notes = append(row.Notes, "Plug the computer in: the battery is nearly out.")
	}
	if b.Saver {
		row.Notes = append(row.Notes, "The system saves power.")
	}
	return row, true
}

// Pretty name of the Linux distribution as /etc/os-release gives it, empty elsewhere
func distribution() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_NAME="); ok {
			return strings.Trim(value, `"'`)
		}
	}
	return ""
}

// Proxy the environment of this process sends requests through, by its host alone and the variable that names it, never the name and
// password it may hold; one written without a scheme read as http, as Go's requests read it; empty for none
func proxied() string {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		value := strings.TrimSpace(os.Getenv(name))
		if value == "" {
			continue
		}
		address, err := url.Parse(value)
		if err != nil || address.Scheme == "" || address.Host == "" {
			address, err = url.Parse("http://" + value)
		}
		if err != nil || address.Host == "" {
			return "A value that names no address, in " + name
		}
		return address.Scheme + "://" + address.Host + " in " + name
	}
	return ""
}
