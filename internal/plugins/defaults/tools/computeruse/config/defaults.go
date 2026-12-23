package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// Register adds the computer use settings, listing the selectable drivers through drivers.
func Register(cfg *config.Config, drivers func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Computer use",
		About:  "Screenshots, mouse and keyboard control for the agent",
		Area:   true,
		Group:  config.GroupAbilities,
		Order:  60,
		Settings: []config.Setting{
			{Key: PermissionMode, Title: "Access", About: "Limits on the agent's computer access.",
				Help: "Bypassing approvals removes this access limit.", Default: Standard, Options: config.Options(
					config.Option{Value: Standard, Title: "Standard", About: "Use the driver's default approval behavior"},
					config.Option{Value: Bounded, Title: "Bounded", About: "Restrict actions to the capability file"},
				)},
			{Key: CaptureAfterMode, Title: "Capture", About: "Capture format returned after an action.",
				Default: "som", Options: config.Options(
					config.Option{Value: "som", Title: "Labeled", About: "A screenshot with numbered elements"},
					config.Option{Value: "vision", Title: "Screenshot", About: "A plain screenshot"},
					config.Option{Value: "ax", Title: "Elements", About: "Text list of screen elements"},
				)},
			{Key: NoOverlay, Title: "Overlay", About: "Show or hide the agent's cursor overlay.", Default: OverlayAuto, Options: config.Options(
				config.Option{Value: OverlayAuto, Title: "Automatic", About: "Hidden on macOS, and on Linux without Wayland"},
				config.Option{Value: OverlayOff, Title: "Hidden"},
				config.Option{Value: OverlayOn, Title: "Shown"},
			)},
			{Key: Autostart, Title: "Autostart", About: "Start the driver each time you sign in to Windows.", Default: false},
			{Key: Telemetry, Title: "Telemetry", About: "Share driver usage data with the developers.", Default: false},
			{Key: Backend, Title: "Driver", About: "Driver for screen control.", Help: "Extensions can add more drivers.", Default: Cua,
				OptionsOf: drivers, Advanced: true},
			{Key: CapabilityManifest, Title: "Capabilities", About: "File defining permitted driver actions.",
				Help: "Required for Bounded access.", Default: "", Empty: true, Advanced: true,
				Path: &config.Path{Kind: config.PathFile, Exists: true}},
			{Key: DriverCommand, Title: "Custom driver", About: "Custom driver executable to use.",
				Help: "Leave blank to use the installed driver.", Default: "", Empty: true, Env: []string{DriverCommandEnv}, Advanced: true,
				Path: &config.Path{Kind: config.PathProgram, Exists: true}},
			{Key: AllowUnsignedDriver, Title: "Allow unsigned", About: "Allow a driver without a publisher signature.",
				Help: "For locally built macOS drivers only.", Default: false, Advanced: true},
			{Key: AXMaxElements, Title: "Elements", About: "Maximum elements returned in a screen listing.", Default: 200,
				Empty: true, Counts: "elements", Least: config.Num(1), Advanced: true},
			{Key: MaxImageDimension, Title: "Resolution", About: "Maximum screenshot dimension sent to the model.",
				Help: "Leave blank to let the driver choose.", Default: 1456, Empty: true, Counts: "pixels", Least: config.Num(1), Advanced: true},
			{Key: NativeWayland, Title: "Wayland", About: "Use Wayland directly instead of the X11 layer.", Default: false, Advanced: true},
		},
	}})
}
