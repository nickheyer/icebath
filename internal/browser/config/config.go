package config

const (
	Key = "browser"
	// Target browser location: local, or a cloud provider name.
	CloudProvider = Key + ".cloud_provider"
	// Allow remote browsers to open private/local addresses, or fall back to local Chromium.
	PrivateURLs     = Key + ".allow_private_urls"
	LocalForPrivate = Key + ".auto_local_for_private_urls"
	// Existing browser CDP URL to attach to instead of launching a new instance.
	CDPURL = Key + ".cdp_url"
	// Additional command-line flags for local Chromium launches.
	ChromiumArgs = Key + ".chromium_args"
	// Startup and command response timeout in seconds (minimum 5).
	CommandTimeout = Key + ".command_timeout"
	// Handling and timeout for JavaScript alert/confirm/prompt dialogs.
	DialogPolicy  = Key + ".dialog_policy"
	DialogTimeout = Key + ".dialog_timeout_s"
	// Local browser engine: Chromium or Lightpanda.
	Engine = Key + ".engine"
	// Shared workspace directory for browser task files.
	ExecWorkspace = Key + ".exec_workspace"
	// Custom browser executable path overriding bundled Chromium.
	ExecutablePath = Key + ".executable_path"
	// Show the browser window when supported.
	Headed = Key + ".headed"
	// Idle session timeout in seconds (minimum 30).
	InactivityTimeout = Key + ".inactivity_timeout"
	// Real user browser profile cloning and auto-close settings.
	UseRealProfile       = Key + ".use_real_profile"
	RealProfilePin       = Key + ".real_profile_pin"
	RealProfileAutoclose = Key + ".real_profile_autoclose"
	// Mark the agent's active tab.
	TabMarker = Key + ".tab_marker"
	// Snapshot truncation threshold and script evaluation restrictions.
	SnapshotThreshold   = Key + ".snapshot_threshold"
	RestrictEvaluate    = Key + ".restrict_evaluate"
	AllowUnsafeEvaluate = Key + ".allow_unsafe_evaluate"
	// Persistent user data directory shared across sessions.
	UserDataDir = Key + ".user_data_dir"
)

// Cloud provider selection values and display titles.
const (
	Local      = "local"
	LocalTitle = "Local"
	// Auto uses an available cloud provider if configured, otherwise local.
	Auto      = "auto"
	AutoTitle = "Automatic"
)

// Picker identifiers for browser settings.
const (
	PickPlace   = "browser place"
	PickProgram = "browser program"
	PickProfile = "browser profile"
)

// Engines.
const (
	Chromium   = "auto"
	Lightpanda = "lightpanda"
)

// Dialog policies.
const (
	MustRespond = "must_respond"
	AutoDismiss = "auto_dismiss"
	AutoAccept  = "auto_accept"
)

// Environment variable overrides for browser settings.
const (
	CDPURLEnv            = "BROWSER_CDP_URL"
	ExecWorkspaceEnv     = "BH_AGENT_WORKSPACE"
	InactivityTimeoutEnv = "BROWSER_INACTIVITY_TIMEOUT"
	TabMarkerEnv         = "BH_TAB_MARKER"
	// Maximum cloud session duration for providers that support timeouts.
	SessionTimeoutEnv = "BROWSER_SESSION_TIMEOUT"
)
