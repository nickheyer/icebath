package prompt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// DeviceHeader opens the system prompt section about the user's own computer.
const DeviceHeader = "## User's computer"

// DeviceArgument is the tool parameter that sends a call to the user's computer with the value "user" and keeps it on the agent's
// machine with "agent".
const DeviceArgument = "device"

// Values of DeviceArgument.
const (
	DeviceAgent = "agent"
	DeviceUser  = "user"
)

// Property returns the device parameter a device-capable tool's schema gains for d. agentSide is false for a tool this machine cannot
// run itself, such as computer use without a driver here, which then works only with device="user".
func (d *Device) Property(agentSide bool) map[string]any {
	agent := `"agent" (default): the machine you run on (` + d.Host + ")"
	if !agentSide {
		agent = `"agent" (default) does not work for this tool here: the machine you run on has no computer-use driver`
	}
	system := d.OSVersion
	if system == "" {
		system = d.OS
	}
	return map[string]any{
		"type": "string",
		"enum": []string{DeviceAgent, DeviceUser},
		"description": "Which computer to act on. " + agent + `. "user": the user's own computer (` + system + `, through their app; see "User's ` +
			`computer" in the system prompt).`,
	}
}

// DeviceTools returns the offered tools that take device="user", in offer order.
func (e *Env) DeviceTools() []string {
	var names []string
	for _, definition := range e.Definitions {
		function, _ := definition["function"].(map[string]any)
		parameters, _ := function["parameters"].(map[string]any)
		properties, _ := parameters["properties"].(map[string]any)
		property, _ := properties[DeviceArgument].(map[string]any)
		name, _ := function["name"].(string)
		if name == "" || property == nil {
			continue
		}
		switch values := property["enum"].(type) {
		case []string:
			if slices.Contains(values, DeviceUser) {
				names = append(names, name)
			}
		case []any:
			if slices.Contains(values, any(DeviceUser)) {
				names = append(names, name)
			}
		}
	}
	return names
}

// Device is the user's own computer a session's tools can act on with device="user", as the client that offers it declared it.
type Device struct {
	ID string
	// windows, macos or linux, and the version as a person names it.
	OS, OSVersion string
	Arch          string
	Hostname      string
	Username      string
	// Native home folder.
	Home string
	// The shell commands run with there, and whether one was found at all.
	Shell          string
	ShellAvailable bool
	// Starting folder, in the form that shell understands.
	Cwd string
	// The computer can drive its own desktop apps.
	ComputerUse bool
	// The machine the agent's own tools act on, in a few words. It names the agent's side, so it is not part of the fingerprint.
	Host string
}

// Fingerprint is a stable digest of the fields the agent's tools and prompt are built from, or "" without a device. The client's ask or
// always mode is not among them: the client enforces it on every action, so switching it must not rebuild a session's prompt.
func (d *Device) Fingerprint() string {
	if d == nil {
		return ""
	}
	blob, err := json.Marshal([]any{d.ID, d.OS, d.OSVersion, d.Arch, d.Hostname, d.Username, d.Home, d.Shell, d.ShellAvailable, d.Cwd,
		d.ComputerUse})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:8])
}

// Windows reports whether the computer runs Windows, where its shell is Git Bash and paths take the /c/Users form.
func (d *Device) Windows() bool {
	return d != nil && d.OS == "windows"
}

// Block renders the section that tells the model about the computer, naming the tools that take a device parameter. It is rendered from
// fingerprinted fields and the agent's host only, so its bytes stay the same for the same computer and the prompt cache holds.
func (d *Device) Block(tools []string) string {
	shell := `- Shell for device="user": ` + d.Shell + " (POSIX shell)"
	switch {
	case !d.ShellAvailable && d.Windows():
		shell = `- Shell for device="user": none. Commands and file tools cannot run on this computer until Git for Windows (which provides Git ` +
			"Bash) is installed; tell the user if they ask for it."
	case !d.ShellAvailable:
		shell = `- Shell for device="user": none was found, so commands cannot run there.`
	case d.Windows():
		shell = `- Shell for device="user": ` + d.Shell + " (POSIX shell; on Windows paths look like /c/Users/<user>, and PowerShell runs via " +
			"`powershell.exe -NoProfile -Command ...`)"
	}
	return strings.Join([]string{
		DeviceHeader,
		"The user is chatting from an app on their own computer, which is connected and lets you act on it. You run on " + d.Host + ". Tools " +
			"with a `device` parameter (" + strings.Join(tools, ", ") + `) act on your machine by default; pass device="user" to act on the ` +
			"user's computer:",
		"- OS: " + d.OSVersion + " (" + d.Arch + "); hostname " + d.Hostname + "; user " + d.Username + "; home " + d.Home,
		shell,
		"- Starting directory: " + d.Cwd,
		`Use device="user" when the user asks about or wants something done on their own computer, files or apps, or when the task needs ` +
			"their local machine. Files, processes and installed programs on the two machines are separate. Actions on the user's computer " +
			"may wait for the user to approve them.",
	}, "\n")
}
