package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	driver *cua.Driver
	// catalog finds the driver the profile selected when it is not the built-in cua-driver, whose checks then do not apply.
	catalog *drivers.Catalog
}

// Register adds /computer to registry. driver reports whether the built-in program that sees and uses the screen is installed and
// permitted, and catalog finds the driver an extension brings when the profile selected one.
func Register(registry *slash.Registry, driver *cua.Driver, catalog *drivers.Catalog) {
	c := commands{driver: driver, catalog: catalog}
	registry.Register(slash.Commands{views.Of("computer", "[@profile]", "Let the agent use the apps on your screen", c.computer)})
}

// computer says whether computer use works on this computer with the driver the profile selected. For the built-in cua-driver that is
// whether the platform has it, whether its program is installed, and what each of its checks found. For a driver an extension brings
// it is whether that driver is there and can run, since the cua-driver checks do not apply to it.
func (c commands) computer(ctx context.Context, cfg *config.Config, _ *slash.Call, _ string) (string, error) {
	if drivers.Selected(cfg) != cuconfig.Cua {
		return c.elsewhere(ctx, cfg), nil
	}
	st, err := c.driver.Status(ctx, cfg, "")
	if err != nil {
		return "", fmt.Errorf("Computer use could not be checked. %s", strs.Full(err.Error()))
	}
	switch {
	case !st.PlatformSupported:
		return "Computer use is not available on " + st.Platform + ".", nil
	case !st.Installed:
		return "The computer use program is not installed. The computer view installs it, and so does /doctor.", nil
	}
	lines := []string{"The computer use program is installed."}
	if st.Version != nil {
		lines[0] = "The computer use program is installed, version " + *st.Version + "."
	}
	if st.Ready != nil {
		if *st.Ready {
			lines = append(lines, "It is ready to use.")
		} else {
			lines = append(lines, "It is not ready to use yet.")
		}
	}
	for _, check := range st.Checks {
		lines = append(lines, "- "+check.Label+": "+strings.TrimSpace(check.Status+" "+check.Message))
	}
	if st.Error != nil {
		lines = append(lines, strs.Full(*st.Error))
	}
	return strings.Join(lines, "\n"), nil
}

// elsewhere says which driver an extension brings for the profile and whether it can run, or why it cannot be found.
func (c commands) elsewhere(ctx context.Context, cfg *config.Config) string {
	d, err := c.catalog.Active(cfg)
	switch {
	case err != nil:
		return strs.Full(err.Error())
	case d.Available != nil && d.Available(ctx, cfg):
		return fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it can run.", d.Title, d.Name, d.From)
	}
	return fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it cannot run right now. Check the extension in "+
		"/extensions, or choose another Driver in computer use settings.", d.Title, d.Name, d.From)
}
