package slash

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Permission states by their short names.
const (
	stateGranted   = computerusev1.PermissionState_PERMISSION_STATE_GRANTED
	stateDenied    = computerusev1.PermissionState_PERMISSION_STATE_DENIED
	stateUnknown   = computerusev1.PermissionState_PERMISSION_STATE_UNKNOWN
	stateNotNeeded = computerusev1.PermissionState_PERMISSION_STATE_NOT_NEEDED
)

// headline says in one line which driver the profile selected and whether it is ready.
func headline(st *computerusev1.DriverStatus) string {
	switch {
	case st.GetProblem() != "":
		return cua.Sentence(st.GetProblem())
	case !st.GetBuiltin() && st.GetReady():
		return fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it can run.", st.GetTitle(), st.GetName(),
			st.GetExtensionTitle())
	case !st.GetBuiltin():
		return fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it cannot run right now. Check the extension "+
			"with /extensions, or set %s to another driver.", st.GetTitle(), st.GetName(), st.GetExtensionTitle(), cuconfig.Backend)
	case !st.GetSupported():
		return "Computer use does not work on " + cua.System(st.GetPlatform()) + "."
	case st.GetSandboxed():
		return "This profile's sessions run cua-driver inside the profile's sandboxed desktop, which brings its own copy."
	case !st.GetInstalled():
		return "cua-driver is not installed. Install it with /programs install cua-driver, or let /doctor install it."
	}
	program := strings.TrimSpace("cua-driver " + st.GetVersion())
	if st.GetReady() {
		return program + " is installed and ready."
	}
	return program + " is installed but not ready."
}

// statused says what /computer status reports: the selected driver, its program, the version and runtime contract the program
// reports, its macOS privacy permissions, and whether its servers answer.
func statused(st *computerusev1.DriverStatus) string {
	lines := []string{headline(st)}
	switch {
	case st.GetProblem() != "":
	case !st.GetBuiltin() && st.GetRunning() == computerusev1.Serving_SERVING_UP:
		lines = append(lines, "The "+st.GetExtensionTitle()+" extension is running.")
	case !st.GetBuiltin() && st.GetRunning() == computerusev1.Serving_SERVING_DOWN:
		lines = append(lines, "The "+st.GetExtensionTitle()+" extension is not running. It starts when a session needs the driver.")
	case st.GetBuiltin() && st.GetSupported() && st.GetInstalled() && st.GetSandboxed():
		lines = append(lines, "The program on the server's computer, which these sessions do not use:")
		lines = append(lines, programmed(st)...)
	case st.GetBuiltin() && st.GetSupported() && st.GetInstalled():
		lines = append(lines, programmed(st)...)
	}
	return strings.Join(lines, "\n")
}

// programmed says where the built-in driver's program is, who updates it, whether it meets the runtime contract, whether it has the
// macOS privacy permissions, and whether its servers answer.
func programmed(st *computerusev1.DriverStatus) []string {
	lines := []string{"Program: " + st.GetProgram()}
	if st.GetCustom() {
		lines = append(lines, "The setting "+cuconfig.DriverCommand+" chooses this program, and icebath does not update it.")
	} else {
		lines = append(lines, "icebath installed this program, and /programs update cua-driver updates it.")
	}
	contract := st.GetContract()
	unmet := "✗ It does not meet the runtime contract: " + strs.Sentence(cmp.Or(contract.GetReason(), "missing required capabilities"))
	switch {
	case contract.GetMet():
		lines = append(lines, "✓ It meets the runtime contract, which needs cua-driver "+contract.GetMinimum()+" or newer.")
	case st.GetCustom():
		lines = append(lines, unmet, "  Update the program "+cuconfig.DriverCommand+" chooses, or clear that setting and install cua-driver "+
			"with /programs install cua-driver.")
	default:
		lines = append(lines, unmet, "  Run /programs update cua-driver, or /programs check cua-driver to reinstall it.")
	}
	if p := st.GetPermissions(); p != nil && p.GetAccessibility() != stateNotNeeded {
		if problem := p.GetProblem(); problem != "" {
			lines = append(lines, "⚠ "+cua.Sentence(problem))
		} else {
			lines = append(lines, permission("Accessibility", p.GetAccessibility()), permission("Screen Recording", p.GetScreenRecording()))
		}
		for _, fix := range p.GetFixes() {
			lines = append(lines, "  "+fix)
		}
	}
	switch st.GetRunning() {
	case computerusev1.Serving_SERVING_UP:
		lines = append(lines, "✓ A cua-driver server runs on the default socket.")
	case computerusev1.Serving_SERVING_DOWN:
		lines = append(lines, "No cua-driver server runs on the default socket.")
	case computerusev1.Serving_SERVING_UNKNOWN:
		lines = append(lines, "⚠ Whether a cua-driver server runs on the default socket is unknown.")
	}
	for _, daemon := range st.GetDaemons() {
		lines = append(lines, served(daemon)...)
	}
	return lines
}

// served says whether one background service answers, and how to check a service that does not.
func served(daemon *computerusev1.Daemon) []string {
	where := cmp.Or(daemon.GetSocket(), "the default socket")
	switch daemon.GetState() {
	case computerusev1.Serving_SERVING_UP:
		return []string{"✓ Background service " + daemon.GetUnit() + " answers on " + where + "."}
	case computerusev1.Serving_SERVING_DOWN:
		fix := "  It starts when you sign in, from " + daemon.GetPath() + "."
		if strings.HasSuffix(daemon.GetUnit(), ".service") {
			fix = "  Check it with systemctl --user status " + daemon.GetUnit() + ". Reinstalling the driver does not start this service."
		}
		return []string{"✗ Background service " + daemon.GetUnit() + " does not answer on " + where + ".", fix}
	}
	return []string{"⚠ Whether background service " + daemon.GetUnit() + " answers on " + where + " is unknown."}
}

// reported says what /computer health reports: the verdict, the program and versions the checks ran with, where they ran, and each
// check.
func reported(r *computerusev1.DoctorResponse) string {
	if r.GetVerdict() == computerusev1.Verdict_VERDICT_UNAVAILABLE {
		return unavailable(r)
	}
	lines := []string{verdict(r)}
	if program := r.GetProgram(); program != "" {
		lines = append(lines, "Program: "+program)
	}
	if r.GetVersionMismatch() {
		lines = append(lines, fmt.Sprintf("⚠ The program says it is %s, and its health report says %s. Trust the program: on Windows the "+
			"health report can give a cached version.", r.GetProgramVersion(), r.GetReportVersion()))
	}
	if env := r.GetEnvironment(); env != nil {
		lines = append(lines, environed(env))
	}
	if r.GetSynthesized() {
		lines = append(lines, "The driver did not give a health report, so icebath built these checks from its other answers.")
	}
	for _, c := range r.GetChecks() {
		lines = append(lines, checked(c)...)
	}
	return strings.Join(lines, "\n")
}

// verdict says in one line which driver was checked and how it fares.
func verdict(r *computerusev1.DoctorResponse) string {
	who := r.GetDriver()
	if who == cuconfig.Cua {
		who = "cua-driver"
	}
	if version := cmp.Or(r.GetProgramVersion(), r.GetReportVersion()); version != "" && version != "?" {
		who += " " + version
	}
	if platform := r.GetPlatform(); platform != "" {
		who += " on " + cua.System(platform)
	}
	switch r.GetVerdict() {
	case computerusev1.Verdict_VERDICT_OK:
		return "✓ " + who + " is working."
	case computerusev1.Verdict_VERDICT_DEGRADED:
		return "⚠ " + who + " is partially working."
	case computerusev1.Verdict_VERDICT_FAILED:
		return "✗ " + who + " is not working."
	}
	if word := r.GetReported(); word != "" {
		return who + " reported the status " + word + "."
	}
	return who + " did not give a verdict."
}

// checked says one check's outcome, with its fix when it failed and the measurements it took.
func checked(c *computerusev1.Check) []string {
	said := c.GetName() + ": " + c.GetDetail()
	switch c.GetStatus() {
	case computerusev1.CheckStatus_CHECK_STATUS_PASS:
		said = "✓ " + said
	case computerusev1.CheckStatus_CHECK_STATUS_WARN:
		said = "⚠ " + said
	case computerusev1.CheckStatus_CHECK_STATUS_FAIL:
		said = "✗ " + said
	case computerusev1.CheckStatus_CHECK_STATUS_SKIP:
		said = "Skipped " + said
	default:
		if word := c.GetReported(); word != "" {
			said = c.GetName() + " (" + word + "): " + c.GetDetail()
		}
	}
	lines := []string{said}
	if fix := c.GetFix(); fix != "" {
		lines = append(lines, "  "+fix)
	}
	data := c.GetData()
	for _, key := range slices.Sorted(maps.Keys(data)) {
		lines = append(lines, "  "+key+": "+data[key])
	}
	return lines
}

// environed says where the health checks ran on Linux with a Wayland display.
func environed(env *computerusev1.Environment) string {
	said := "The checks ran inside the icebath server with the environment computer use sessions use, which can differ from a client's " +
		"shell. Wayland display: " + env.GetWaylandDisplay()
	if x11 := env.GetX11Display(); x11 != "" {
		said += ", X11 display: " + x11
	}
	if env.GetNativeWayland() {
		said += ", connecting to Wayland directly"
	}
	return said + "."
}

// unavailable says why a driver's health checks could not run, and the steps that fix it.
func unavailable(r *computerusev1.DoctorResponse) string {
	lines := []string{"✗ " + cua.Sentence(r.GetProblem())}
	for _, fix := range r.GetFixes() {
		lines = append(lines, "  "+cua.Sentence(fix))
	}
	return strings.Join(lines, "\n")
}

// failing says a driver's overall verdict and each check that did not pass, with its fix.
func failing(r *computerusev1.DoctorResponse) []string {
	if r.GetVerdict() == computerusev1.Verdict_VERDICT_UNAVAILABLE {
		return []string{unavailable(r)}
	}
	lines := []string{verdict(r)}
	for _, c := range r.GetChecks() {
		switch c.GetStatus() {
		case computerusev1.CheckStatus_CHECK_STATUS_PASS, computerusev1.CheckStatus_CHECK_STATUS_SKIP:
		default:
			lines = append(lines, checked(c)...)
		}
	}
	return lines
}

// permitted says what /computer permissions reports: whether the driver has Accessibility and Screen Recording, whether macOS lets it
// capture windows, and how to get a permission it lacks.
func permitted(p *computerusev1.DriverPermissions) string {
	if p.GetAccessibility() == stateNotNeeded {
		return "The server's operating system does not ask for the Accessibility or Screen Recording permission, so the driver needs neither."
	}
	var lines []string
	if problem := p.GetProblem(); problem != "" {
		lines = append(lines, "⚠ "+cua.Sentence(problem))
	}
	if p.GetProblem() == "" || p.GetAccessibility() != stateUnknown || p.GetScreenRecording() != stateUnknown {
		lines = append(lines, permission("Accessibility", p.GetAccessibility()), permission("Screen Recording", p.GetScreenRecording()))
	}
	if p.GetScreenRecording() == stateGranted {
		switch p.GetCapture() {
		case stateGranted:
			lines = append(lines, "✓ macOS lets the driver capture windows.")
		case stateDenied:
			lines = append(lines, "✗ macOS refuses window captures even though Screen Recording is granted.")
		}
	}
	if app := p.GetApp(); app != "" {
		lines = append(lines, "The grants belong to the app "+app+".")
	}
	if source := p.GetSource(); len(source) > 0 {
		var pairs []string
		for _, key := range slices.Sorted(maps.Keys(source)) {
			pairs = append(pairs, key+" "+source[key])
		}
		lines = append(lines, "Source: "+strings.Join(pairs, ", ")+".")
	}
	for _, fix := range p.GetFixes() {
		lines = append(lines, "  "+fix)
	}
	return strings.Join(lines, "\n")
}

// permission says whether the driver has one macOS permission.
func permission(name string, state computerusev1.PermissionState) string {
	switch state {
	case stateGranted:
		return "✓ " + name + " is granted."
	case stateDenied:
		return "✗ " + name + " is not granted."
	}
	return "⚠ Whether " + name + " is granted is unknown."
}

// granted says the permissions the driver has once a grant request ended.
func granted(p *computerusev1.DriverPermissions) string {
	if p.GetProblem() != "" || p.GetAccessibility() == stateNotNeeded {
		return permitted(p)
	}
	return "macOS was asked for each permission the driver lacked.\n" + permitted(p)
}

// drivered lists the drivers a profile can select, the selected one first, and whether each can run.
func drivered(listed *computerusev1.DriversResponse) string {
	lines := []string{"The selected driver is " + listed.GetSelected() + "."}
	if problem := listed.GetProblem(); problem != "" {
		lines = append(lines, strs.Full(problem))
	}
	for _, d := range listed.GetDrivers() {
		state := "cannot run right now"
		if d.GetAvailable() {
			state = "can run"
		}
		from := "built in"
		if !d.GetBuiltin() {
			from = "from the " + d.GetExtension() + " extension"
		}
		line := fmt.Sprintf("- %s (%s), %s, %s", d.GetTitle(), d.GetName(), from, state)
		if about := strings.TrimSuffix(strings.TrimSpace(d.GetAbout()), "."); about != "" {
			line += ": " + about
		}
		lines = append(lines, line+".")
	}
	return strings.Join(append(lines, "", "The setting "+cuconfig.Backend+" selects the driver."), "\n")
}
