package botdesktop

import (
	"slices"
	"strings"
	"testing"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// TestEachStateOffersTheVerbsThatApplyNow verifies the desktop's state machine for every state a client meets: the verbs Actions lists
// for the viewer that has control, another viewer and a caller with no window, that Applies agrees with it and lets a forced release
// through in every state, and the sentence Said gives.
func TestEachStateOffersTheVerbsThatApplyNow(t *testing.T) {
	const mine, theirs = "0000000000000a01", "0000000000000b02"
	agent := Lease{Holder: Agent, Epoch: 1}
	held := Lease{Holder: Human, Viewer: mine, Reason: "typing a password", Epoch: 2}
	taken := Lease{Holder: Human, Viewer: theirs, Epoch: 3}
	damaged := Lease{Holder: Human, Viewer: unreadableViewer, Reason: "lease file corrupt", Epoch: 4}
	here := func(l Lease) Status {
		return Status{Profile: "default", Supported: true, Installed: true, Placement: Gateway, Available: -1, Limit: -1, Lease: l}
	}
	running := func(l Lease) Status {
		st := here(l)
		st.Running, st.PID, st.Display = true, 42, ":20"
		return st
	}
	boxed := func(l Lease) Status {
		return Status{Profile: "default", Supported: true, Installed: true, Placement: Terminal + ":docker", Sandbox: "Docker",
			Sandboxed: true, Available: -1, Limit: -1, Lease: l}
	}
	starting := here(agent)
	starting.PID = 42
	bare := here(agent)
	bare.Installed, bare.Missing, bare.Install = false, []string{"Xvnc", "xfwm4"}, "sudo apt-get install -y tigervnc-standalone-server"
	stranded := bare
	stranded.Install = ""
	foreign := here(agent)
	foreign.Supported, foreign.Installed, foreign.Missing = false, false, slices.Clone(Required)
	switching := boxed(agent)
	switching.Missing, switching.Switch = []string{"Xvnc"}, &terminal.Switch{Current: "old-image", Target: "desktop-image"}
	plain := boxed(agent)
	plain.Missing = []string{"Xvnc"}
	nowhere := here(agent)
	nowhere.Nowhere, nowhere.Placement, nowhere.Sandbox = true, Refused+":modal", "Modal"
	nowhere.Blocker = "Agent commands run in Modal, which has no desktop support."
	stoppedHeld := here(held)
	stoppedTaken := here(taken)
	for _, c := range []struct {
		name   string
		status Status
		// Verbs for the viewer mine, for the viewer theirs, and for a caller with no window
		mine, theirs, none []string
		// The sentence Said gives the viewer mine
		said string
	}{
		{"running with the agent in control", running(agent), []string{ActTake, ActShot, ActStop},
			[]string{ActTake, ActShot, ActStop}, []string{ActTake, ActShot, ActStop}, "Running. The agent is in control."},
		{"running under this viewer's control", running(held), []string{ActRelease, ActStop}, []string{ActTake, ActStop},
			[]string{ActTake, ActStop}, "Running. You have control (typing a password), and the agent waits."},
		{"running under another viewer's control", running(taken), []string{ActTake, ActStop}, []string{ActRelease, ActStop},
			[]string{ActTake, ActStop}, "Running. A human has control, and the agent waits."},
		{"running with a damaged lease file", running(damaged), []string{ActTake, ActStop}, []string{ActTake, ActStop},
			[]string{ActTake, ActStop}, "Running. A human has control (lease file corrupt), and the agent waits."},
		{"launcher still starting", starting, []string{ActStop}, []string{ActStop}, []string{ActStop}, "Starting."},
		{"stopped on the server's computer", here(agent), []string{ActStart}, []string{ActStart}, []string{ActStart},
			"Stopped. It starts when a tool needs it while " + bdconfig.AutoStart + " is on, or with /desktop start."},
		{"stopped in a sandbox", boxed(agent), []string{ActStart}, []string{ActStart}, []string{ActStart},
			"Stopped. It starts when a tool needs it, or with /desktop start."},
		{"stopped while this viewer keeps control", stoppedHeld, []string{ActStart, ActRelease}, []string{ActStart}, []string{ActStart},
			"You still have control (typing a password), and the agent waits until you give it back with /desktop release."},
		{"stopped while another viewer keeps control", stoppedTaken, []string{ActStart}, []string{ActStart, ActRelease},
			[]string{ActStart}, "A human still has control, and the agent waits until it returns. /desktop release force returns it now."},
		{"packages missing", bare, []string{ActInstall}, []string{ActInstall}, []string{ActInstall},
			"Not installed. Missing Xvnc and xfwm4."},
		{"packages missing with no package manager", stranded, nil, nil, nil,
			"Not installed. Missing Xvnc and xfwm4, and the server's computer has neither apt-get, dnf nor pacman to install them."},
		{"a computer without Linux", foreign, nil, nil, nil, "Unsupported here. The agent desktop runs only on Linux."},
		{"a pending image switch", switching, []string{ActSwitch, ActKeep}, []string{ActSwitch, ActKeep}, []string{ActSwitch, ActKeep},
			"Stopped. The sandbox runs old-image, which has no desktop."},
		{"a sandbox image without the desktop's programs", plain, nil, nil, nil, "Stopped. The sandbox lacks Xvnc."},
		{"a placement that runs it nowhere", nowhere, nil, nil, nil,
			"Cannot run. Agent commands run in Modal, which has no desktop support."},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, viewer := range []struct {
				id   string
				want []string
			}{{mine, c.mine}, {theirs, c.theirs}, {"", c.none}} {
				got := c.status.Actions(viewer.id)
				if !slices.Equal(got, viewer.want) {
					t.Errorf("Actions(%q) = %v, want %v", viewer.id, got, viewer.want)
				}
				for _, verb := range Acts() {
					if applies := c.status.Applies(verb, viewer.id, false); applies != slices.Contains(viewer.want, verb) {
						t.Errorf("Applies(%s, %q) = %v, want %v", verb, viewer.id, applies, !applies)
					}
				}
				if !c.status.Applies(ActRelease, viewer.id, true) {
					t.Errorf("a forced release for %q does not apply, want it to apply in every state", viewer.id)
				}
			}
			if said := c.status.Said(mine); !strings.Contains(said, c.said) {
				t.Errorf("Said = %q, want it to contain %q", said, c.said)
			}
		})
	}
}

// TestRunsSaysWhereTheDesktopRuns verifies the words for where the desktop runs: the server's computer, the agent's command sandbox by
// its title, nowhere, and an empty string without a placement.
func TestRunsSaysWhereTheDesktopRuns(t *testing.T) {
	for _, c := range []struct {
		status Status
		want   string
	}{
		{Status{Placement: Gateway}, "On the server's computer"},
		{Status{Placement: Terminal + ":local", Sandbox: "This computer"}, "On the server's computer"},
		{Status{Placement: Terminal + ":docker", Sandbox: "Docker", Sandboxed: true}, "In the Docker sandbox, with the agent's commands"},
		{Status{Placement: Refused + ":modal", Sandbox: "Modal", Nowhere: true}, "Nowhere, since the Modal sandbox has no desktop support"},
		{Status{}, ""},
	} {
		if got := c.status.Runs(); got != c.want {
			t.Errorf("Runs(%s) = %q, want %q", c.status.Placement, got, c.want)
		}
	}
}

// TestEveryVerbIsInTheVocabularyOnce verifies Acts lists each verb once, so a client offering them in that order offers each verb once.
func TestEveryVerbIsInTheVocabularyOnce(t *testing.T) {
	acts := Acts()
	if len(acts) != 8 {
		t.Fatalf("Acts() = %v, want the eight verbs", acts)
	}
	for i, verb := range acts {
		if slices.Contains(acts[i+1:], verb) {
			t.Errorf("Acts() lists %q twice", verb)
		}
	}
}
