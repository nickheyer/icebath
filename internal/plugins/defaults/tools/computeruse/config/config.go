package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".computer_use"
	// Screen control backend.
	Backend = Key + ".backend"
	// Screen access policy and capability manifest file path.
	PermissionMode     = Key + ".permission_mode"
	CapabilityManifest = Key + ".capability_manifest"
	// Capture format returned after an action.
	CaptureAfterMode = Key + ".capture_after_mode"
	// Custom driver executable path overriding the managed driver.
	DriverCommand = Key + ".driver_command"
	// Allow locally built unsigned CuaDriver.app on macOS.
	AllowUnsignedDriver = Key + ".allow_unsigned_driver"
	// Launch the driver on Windows sign-in.
	Autostart = Key + ".autostart"
	// Maximum accessibility elements per listing and maximum screenshot edge length.
	AXMaxElements     = Key + ".ax_max_elements"
	MaxImageDimension = Key + ".max_image_dimension"
	// Allow driver telemetry.
	Telemetry = Key + ".cua_telemetry"
	// Connect directly to Wayland instead of X11 via XWayland.
	NativeWayland = Key + ".native_wayland"
	// Cursor overlay visibility mode.
	NoOverlay = Key + ".no_overlay"
)

// Built-in driver backend name.
const Cua = "cua"

// Permission modes: driver defaults, capability manifest ceiling, or unrestricted when approvals are bypassed.
const (
	Standard     = "standard"
	Bounded      = "bounded"
	Unrestricted = "unrestricted"
)

// Cursor overlay visibility options.
const (
	OverlayAuto = "auto"
	OverlayOff  = "true"
	OverlayOn   = "false"
)

// DriverCommandEnv overrides the custom driver setting via environment variable.
const DriverCommandEnv = "ICEBATH_CUA_DRIVER_CMD"

// Folder under the profile that keeps shareable capture screenshots, and the file name prefix shared by every capture. A capture file
// is the prefix, 32 lowercase hexadecimal digits, and a .png or .jpg extension, so its name alone identifies it.
const (
	CaptureDir    = "cache/images"
	CapturePrefix = "computer_use_"
)
