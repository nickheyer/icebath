package botdesktop

import (
	"slices"
	"strings"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs sent to the agent desktop. Status.Actions lists those that apply now, and DesktopService and /desktop use the same words.
const (
	// Starting the desktop
	ActStart = "start"
	// Taking control for a viewer, which pauses the agent's desktop actions
	ActTake = "take"
	// Giving control back to the agent
	ActRelease = "release"
	// Saving a screenshot in the profile's image cache
	ActShot = "shot"
	// Installing the desktop packages on the server's computer
	ActInstall = "install"
	// Moving the sandbox to an image with a desktop
	ActSwitch = "switch"
	// Keeping the sandbox on its image, which has no desktop
	ActKeep = "keep"
	// Giving control back to the agent and stopping the desktop
	ActStop = "stop"
)

// Acts returns every verb in the order a client offers them.
func Acts() []string {
	return []string{ActStart, ActTake, ActRelease, ActShot, ActInstall, ActSwitch, ActKeep, ActStop}
}

// Actions returns the verbs that apply to the desktop now for viewer, in the order Acts gives. While the desktop runs it can stop, the
// viewer can take control from the agent or from another viewer, and a screenshot is possible while the agent has control. A stopped
// desktop can start unless a pending image switch, a computer without Linux, missing packages or a placement that runs it nowhere comes
// first. A launcher that is still starting can stop, and a viewer with control can give it back in every state.
func (s Status) Actions(viewer string) []string {
	applies := map[string]bool{}
	controls := s.Lease.Controls(viewer)
	switch {
	case s.Running:
		applies[ActTake] = !controls
		applies[ActShot] = s.Lease.Holder != Human
		applies[ActStop] = true
	case s.PID != 0:
		applies[ActStop] = true
	case s.Nowhere, !s.Supported:
	case s.Switch != nil:
		applies[ActSwitch], applies[ActKeep] = true, true
	case s.Sandboxed && len(s.Missing) > 0:
		// The sandbox image lacks the desktop's programs, so another image or another placement is the way on.
	case !s.Installed && !s.Sandboxed:
		applies[ActInstall] = s.Install != ""
	default:
		applies[ActStart] = true
	}
	applies[ActRelease] = controls
	return slices.DeleteFunc(Acts(), func(verb string) bool { return !applies[verb] })
}

// Applies reports whether verb applies to the desktop now for viewer: Actions lists it, or it gives control back with force, which
// applies in every state.
func (s Status) Applies(verb, viewer string, force bool) bool {
	return verb == ActRelease && force || slices.Contains(s.Actions(viewer), verb)
}

// Said returns the desktop's state for viewer in one or two sentences: whether it runs, who has control and why, or what keeps it from
// running.
func (s Status) Said(viewer string) string {
	why := ""
	if reason := strings.TrimSpace(s.Lease.Reason); reason != "" {
		why = " (" + reason + ")"
	}
	controls, human := s.Lease.Controls(viewer), s.Lease.Holder == Human
	switch {
	case s.Running && controls:
		return "Running. You have control" + why + ", and the agent waits."
	case s.Running && human:
		return "Running. A human has control" + why + ", and the agent waits."
	case s.Running:
		return "Running. The agent is in control."
	case s.PID != 0:
		return "Starting."
	}
	said := "Stopped. It starts when a tool needs it, or with /desktop start."
	switch {
	case s.Nowhere:
		said = "Cannot run. " + strs.Full(s.Blocker)
	case !s.Supported:
		said = "Unsupported here. The agent desktop runs only on Linux."
	case s.Switch != nil:
		said = "Stopped. The sandbox runs " + s.Switch.Current + ", which has no desktop."
	case s.Sandboxed && len(s.Missing) > 0:
		said = "Stopped. The sandbox lacks " + lacking(s.Missing) + "."
	case !s.Installed && !s.Sandboxed && s.Install == "":
		said = "Not installed. Missing " + lacking(s.Missing) + ", and the server's computer has neither apt-get, dnf nor pacman to " +
			"install them."
	case !s.Installed && !s.Sandboxed:
		said = "Not installed. Missing " + lacking(s.Missing) + "."
	case !s.Sandboxed:
		said = "Stopped. It starts when a tool needs it while " + bdconfig.AutoStart + " is on, or with /desktop start."
	}
	switch {
	case controls:
		said += " You still have control" + why + ", and the agent waits until you give it back with /desktop release."
	case human:
		said += " A human still has control" + why + ", and the agent waits until it returns. /desktop release force returns it now."
	}
	return said
}

// Runs says where the desktop runs, in words for a person reading it.
func (s Status) Runs() string {
	switch {
	case s.Nowhere:
		return "Nowhere, since the " + s.Sandbox + " sandbox has no desktop support"
	case s.Sandboxed:
		return "In the " + s.Sandbox + " sandbox, with the agent's commands"
	case s.Placement == "":
		return ""
	}
	return "On the server's computer"
}

// lacking joins the names of the missing programs, or says "the packages it needs" for an empty list.
func lacking(names []string) string {
	if len(names) == 0 {
		return "the packages it needs"
	}
	return strs.And(names)
}
