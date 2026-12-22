package icebath

// Request headers a client puts on the calls it makes, which every icebath server reads. A client in any language sends the same ones.
const (
	// HeaderProfile carries the profile a call works in. A call without it works in the server's active profile.
	HeaderProfile = "Icebath-Profile"
	// HeaderWindow carries the window ID: 16 to 64 lowercase hexadecimal characters, fixed while one view a client program shows lives.
	// The server keeps presence, write ownership, prompt delivery and what a ticket proves per window.
	HeaderWindow = "Icebath-Window"
	// HeaderLanguage carries the language ID the window speaks, such as en or pt-BR.
	HeaderLanguage = "Icebath-Language"
	// HeaderYolo, set to 1, says that the sessions the window creates start with approvals off.
	HeaderYolo = "Icebath-Yolo"
	// HeaderTicket carries a single-use ticket minted over the settings folder's private control channel. A client on the server's
	// computer sends it in place of the server password.
	HeaderTicket = "Icebath-Ticket"
)

// Request kinds: the requests a server sends a window that declared it answers them (ClientOptions.Handles).
const (
	// RequestApproval asks the user to approve a risky tool call.
	RequestApproval = "approval"
	// RequestBrowserCode asks the user for a code a website sent while an agent drives a browser.
	RequestBrowserCode = "browser_code"
	// RequestClarify asks the user a question the agent needs answered to go on.
	RequestClarify = "clarify"
	// RequestDoctor asks the client to plan, run and repair its own doctor checks (Own).
	RequestDoctor = "doctor"
	// RequestSecret asks the user for a secret value, such as an API key.
	RequestSecret = "secret"
	// RequestStatus asks the client to build its own status report sections (Own).
	RequestStatus = "status"
	// RequestSudo asks the user for the password a sudo command needs.
	RequestSudo = "sudo"
)

// Requests returns every request kind a server sends to a window that answers server requests, in sorted order.
func Requests() []string {
	return []string{RequestApproval, RequestBrowserCode, RequestClarify, RequestDoctor, RequestSecret, RequestStatus, RequestSudo}
}

// Client kinds a client program declares in Label.Kind. A server lists a window under its kind and picks the prompts that fit it.
const (
	// KindDesktop is a desktop app.
	KindDesktop = "desktop"
	// KindWebapp is a client that runs in a web browser.
	KindWebapp = "webapp"
	// KindTUI is a client that draws itself in a terminal.
	KindTUI = "tui"
	// KindMobile is a phone or tablet app.
	KindMobile = "mobile"
	// KindCLI is a program that runs one request from a shell and ends.
	KindCLI = "cli"
)

// Kinds returns the client kinds a server takes, in the order a server lists them. A server keeps any other kind off the label.
func Kinds() []string {
	return []string{KindDesktop, KindWebapp, KindTUI, KindMobile, KindCLI}
}

// Device modes: how this computer is offered to the agents a server on another computer runs (DeviceOptions).
const (
	// DeviceOff offers nothing. A server learns only that the device is off.
	DeviceOff = "off"
	// DeviceAsk asks the user before every action a remote agent wants to take on this computer.
	DeviceAsk = "ask"
	// DeviceAlways lets a remote agent act on this computer without asking.
	DeviceAlways = "always"
)

// DeviceBridge is the feature a server names in its hello when it takes a device a client declares and serves its requests.
const DeviceBridge = "device_bridge"
