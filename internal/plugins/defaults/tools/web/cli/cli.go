// Package cli implements the icebath web command for inspecting and choosing web search backends.
package cli

import (
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	webv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/web/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/web/v1/webv1connect"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

// uses returns the webv1.Use enum value for a --for flag value. It reports false when the value is not both, searches or pages.
func uses(value string) (webv1.Use, bool) {
	switch value {
	case "both":
		return webv1.Use_USE_BOTH, true
	case "searches":
		return webv1.Use_USE_SEARCH, true
	case "pages":
		return webv1.Use_USE_PAGES, true
	}
	return webv1.Use_USE_UNSPECIFIED, false
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := webv1connect.NewWebServiceClient(conn)
	var profile string
	root := &cobra.Command{
		Use:     "web",
		GroupID: cli.GroupAbilities,
		Short:   "Show which services search the web and read pages",
		Long: "Lists the services that search the web and read pages for the agent, with each service's status and the active service. use picks a " +
			"service for searches and pages, or for one of them. use free sends both to the free services, and automatic to the first " +
			"service you have a key for.",
		Example: "  icebath web\n  icebath web use brave-free --for searches\n  icebath web use exa --plan free\n  icebath web automatic",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return list(cmd, service, profile) },
	}
	root.PersistentFlags().StringVar(&profile, "profile", "", "Target icebath profile (defaults to active profile)")
	var use, plan string
	choose := &cobra.Command{
		Use:   "use <service>",
		Short: "Choose web search and page retrieval services",
		Long: "Selects a service for searches and page reads (or one via --for), clearing conflicting overrides. --plan sets the tier " +
			"(free, paid, or auto).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := &webv1.ChooseRequest{Profile: named(cmd, profile), Backend: strings.ToLower(args[0]), Plan: plan}
			if use != "" {
				chosen, ok := uses(use)
				if !ok {
					return errors.New("--for takes both, searches or pages, not " + use + ".")
				}
				request.Use = chosen
			} else if plan == "" {
				request.Use = webv1.Use_USE_BOTH
			}
			if plan != "" && plan != webconfig.Free && plan != webconfig.Paid && plan != webconfig.Auto {
				return errors.New("--plan takes free, paid or auto, not " + plan + ".")
			}
			return say(cmd, service, request)
		},
	}
	choose.Flags().StringVar(&use, "for", "", "Purpose: both, searches or pages")
	choose.Flags().StringVar(&plan, "plan", "", "Service plan: free, paid or auto")
	root.AddCommand(choose, &cobra.Command{
		Use:   "automatic",
		Short: "Select web services automatically from available credentials",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return say(cmd, service, &webv1.ChooseRequest{Profile: named(cmd, profile), Backend: webconfig.Auto})
		},
	})
	return []*cobra.Command{root}
}

// say applies a backend choice and prints the resulting configuration note.
func say(cmd *cobra.Command, service webv1connect.WebServiceClient, request *webv1.ChooseRequest) error {
	c := cli.NewConsole(cmd)
	response, err := service.Choose(cmd.Context(), request)
	if err != nil {
		return err
	}
	c.Say(c.Tick() + " " + response.GetNote())
	return nil
}

// list prints a table of available web backends and active selections.
func list(cmd *cobra.Command, service webv1connect.WebServiceClient, profile string) error {
	c := cli.NewConsole(cmd)
	listed, err := service.List(cmd.Context(), &webv1.ListRequest{Profile: named(cmd, profile)})
	if err != nil {
		return err
	}
	mark := func(on bool) string {
		if on {
			return c.Paint("●", cli.Green)
		}
		return ""
	}
	rows := [][]string{{mark(listed.GetBackend() == webconfig.Free), "Free", webconfig.Free, ""},
		{mark(listed.GetBackend() == webconfig.Auto), "Automatic", webconfig.Auto, ""}}
	for _, s := range listed.GetBackends() {
		chosen := listed.GetBackend() == s.GetName() || listed.GetSearchBackend() == s.GetName() || listed.GetExtractBackend() == s.GetName()
		state := s.GetState()
		switch {
		case s.GetSearching() || s.GetReading():
			state = c.Paint(state, cli.Green)
		case !s.GetUsable():
			state = c.Paint(state, cli.Yellow)
		}
		rows = append(rows, []string{mark(chosen), s.GetTitle(), s.GetName(), state})
	}
	c.Table([]string{"", "Service", "Name", "State"}, rows)
	if serving := listed.GetServing(); serving != "" {
		c.Blank()
		c.Say(serving)
	}
	if !listed.GetAvailable() {
		c.Blank()
		c.Warning("The agent can't search the web until a service is ready. Choose a service with icebath web use <service>.")
	}
	return nil
}

// named returns the explicit --profile flag value (empty lets the server resolve the active profile).
func named(_ *cobra.Command, flag string) string {
	return flag
}
