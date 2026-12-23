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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// own reports host program and computer diagnostics.
type own struct {
	status *Status
}

func (o own) Sections(_ context.Context, ask Ask) []Section {
	build := built()
	if ask.Depth == Brief {
		return []Section{{Name: Icebath, Rows: []Row{{Label: "Version", Value: build.version() + " on " + terminal.Host()}}}}
	}
	return []Section{{Name: Icebath, Rows: o.program(build)}, {Name: Computer, Rows: computer(ask.Config)}}
}

// build stores version and VCS metadata for the running binary.
type build struct {
	// Release version tag, or empty for untagged builds
	tag string
	// Git commit, build timestamp, and dirty working tree flag
	commit   string
	when     time.Time
	modified bool
	// Build tags that exclude optional features
	tags []string
}

// built reads build metadata from install.Running.
func built() build {
	running := install.Running()
	b := build{commit: running.Commit, when: running.Time, modified: running.Modified,
		tags: strings.FieldsFunc(running.Tags, func(r rune) bool { return r == ',' || r == ' ' })}
	if running.Published() {
		b.tag = running.Shown()
	}
	return b
}

// version returns the release tag or a short development build label.
func (b build) version() string {
	switch {
	case b.tag != "":
		return b.tag
	case b.commit != "":
		return "development build " + strs.Head(b.commit, 7)
	}
	return "development build"
}

// program builds rows for version, commit, Go runtime, build tags, executable path, and process info.
func (o own) program(b build) []Row {
	rows := []Row{{Label: "Version", Value: cmp.Or(b.tag, "Development build")}}
	if b.commit != "" {
		commit := b.commit
		if !b.when.IsZero() {
			commit += " of " + b.when.Local().Format(time.DateOnly)
		}
		row := Row{Label: "Commit", Value: commit}
		if b.modified {
			row.Value += ", with uncommitted changes"
			row.Mark = Warn
		}
		rows = append(rows, row)
	}
	rows = append(rows, Row{Label: "Go", Value: runtime.Version() + ", " + runtime.GOOS + "/" + runtime.GOARCH}, b.features())
	if program, err := os.Executable(); err == nil {
		if resolved, err := fsx.Real(program); err == nil {
			program = resolved
		}
		rows = append(rows, Row{Label: "Program", Value: program})
	}
	process := fmt.Sprintf("Process %d, started %s ago", os.Getpid(), strs.Rounded(time.Since(o.status.started)))
	if account, err := user.Current(); err == nil {
		process += " as " + account.Username
	}
	return append(rows, Row{Label: "This process", Value: process}, processName())
}

// processName returns the row with the name system tools such as ps, top and the task manager show for this process: the title icebath
// gave it, or the program's own name when icebath gave it none, as a program that runs an icebath server inside its own process keeps.
func processName() Row {
	name, taken := proc.Titled()
	program := "icebath"
	if path, err := os.Executable(); err == nil {
		program = filepath.Base(path)
	}
	switch {
	case taken && runtime.GOOS == "darwin":
		return Row{Label: "Process name", Value: name, Notes: []string{"macOS shows the executable name in ps and top. This title appears " +
			"in samples and crash reports."}}
	case taken:
		return Row{Label: "Process name", Value: name}
	case name == "":
		return Row{Label: "Process name", Value: program}
	}
	return Row{Label: "Process name", Value: program, Notes: []string{"This system shows the executable name instead of " + name + "."}}
}

// features returns a row listing active build tags.
func (b build) features() Row {
	row := Row{Label: "Built with", Value: "Every feature"}
	if len(b.tags) > 0 {
		row.Value += ", tags " + strings.Join(b.tags, ", ")
	}
	return row
}

// computer builds rows for OS, architecture, CPU, memory, GPUs, battery, runtime environment, shell, locale, time zone, and proxy.
func computer(cfg *config.Config) []Row {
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
	if shell := cmp.Or(env(cfg, "SHELL"), env(cfg, "ComSpec")); shell != "" {
		rows = append(rows, Row{Label: "Shell", Value: shell})
	}
	if locale := cmp.Or(env(cfg, "LC_ALL"), env(cfg, "LC_MESSAGES"), env(cfg, "LANG")); locale != "" {
		rows = append(rows, Row{Label: "Locale", Value: locale})
	}
	now := time.Now()
	zone, _ := now.Zone()
	if name := time.Local.String(); name != "Local" {
		zone = name
	}
	rows = append(rows, Row{Label: "Time zone", Value: zone + ", UTC" + now.Format("-07:00")})
	if proxy := proxied(cfg); proxy != "" {
		rows = append(rows, Row{Label: "Proxy", Value: proxy})
	}
	return rows
}

// graphics builds rows for detected GPUs, VRAM, drivers, CUDA version, and utilization.
func graphics() []Row {
	found := proc.ReadGPUs()
	if len(found) == 0 {
		return []Row{{Label: "Graphics", Value: "None detected", Mark: Off}}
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
			row.Value += ", " + strs.Size(float64(g.Free)) + " free of " + strs.Size(float64(g.Memory)) + " dedicated"
		case g.Memory > 0:
			row.Value += ", " + strs.Size(float64(g.Memory)) + " dedicated"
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
			row.Notes = append(row.Notes, "The open nouveau driver does not support CUDA, so local models can only use Vulkan. NVIDIA's "+
				"proprietary driver runs them fastest.")
		case g.CUDA == "" && g.Driver == "":
			row.Mark = Warn
			row.Notes = append(row.Notes, "No NVIDIA driver detected. Install the driver from nvidia.com to run local models on this GPU.")
		}
		rows = append(rows, row)
	}
	return rows
}

// battery builds a status row for battery charge, power state, and health, or returns false if no battery exists.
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
		row.Value = "Charge unknown"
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
		row.Notes = append(row.Notes, "Plug in the computer: the battery is critically low.")
	}
	if b.Saver {
		row.Notes = append(row.Notes, "Power saver mode is active.")
	}
	return row, true
}

// distribution returns the Linux distribution PRETTY_NAME from /etc/os-release, or an empty string.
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

// env looks up an environment variable via cfg.Getenv when cfg is present, falling back to os.Getenv.
func env(cfg *config.Config, name string) string {
	if cfg != nil {
		return cfg.Getenv(name)
	}
	return os.Getenv(name)
}

// proxied returns the active HTTP/HTTPS proxy scheme, host, and environment variable name without credentials.
func proxied(cfg *config.Config) string {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		value := strings.TrimSpace(env(cfg, name))
		if value == "" {
			continue
		}
		address, err := url.Parse(value)
		if err != nil || address.Scheme == "" || address.Host == "" {
			address, err = url.Parse("http://" + value)
		}
		if err != nil || address.Host == "" {
			return "An invalid address in " + name
		}
		return address.Scheme + "://" + address.Host + " in " + name
	}
	return ""
}
