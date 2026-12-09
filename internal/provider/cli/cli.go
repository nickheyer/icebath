package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

type commands struct {
	signins *SignIns
}

func Register(host *cli.CLI, signins *SignIns) {
	host.Register(commands{signins: signins})
}

func (c commands) Commands(conn *connect.Client) []*cobra.Command {
	service := providerv1connect.NewProviderServiceClient(conn)
	providers := &cobra.Command{
		Use:     "providers",
		GroupID: cli.GroupModels,
		Short:   "List your providers and whether each is connected",
		Long: "A provider is a company or server that runs models. providers lists this profile's " +
			"providers with their kind, account and API key, and the source for each key.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.List(cmd.Context(), &providerv1.ListRequest{})
			if err != nil {
				return err
			}
			console := cli.NewConsole(cmd)
			if len(response.GetProviders()) == 0 {
				console.Say("No providers yet. Add a provider with `icebath providers add <kind>` or `icebath auth add <kind>`.")
				return nil
			}
			var rows [][]string
			var waiting []string
			for _, entry := range response.GetProviders() {
				state, account := entry.GetState(), ""
				if using := entry.GetUsing(); using != "" {
					account = provider.AccountTitle(entry, using)
				}
				if !entry.GetReady() {
					waiting = append(waiting, entry.GetDisplayName()+": "+term.StripTags(term.SanitizeDisplay(entry.GetWhy())))
				}
				rows = append(rows, []string{entry.GetName(), entry.GetSpec(), entry.GetDisplayName(), state, account,
					credential(entry.GetCredentialOrigin(), entry.GetCredentialSource(), entry.GetLocal()), entry.GetBaseUrl()})
			}
			console.Table([]string{"Name", "Kind", "Title", "State", "Account", "API key", "Address"}, rows)
			for _, line := range waiting {
				console.Say(line)
			}
			return nil
		},
	}
	var name, title string
	add := &cobra.Command{
		Use:   "add <kind>",
		Short: "Add a provider to the profile",
		Long: "Adds a provider with a kind from providers kinds to this profile and prints its command name. " +
			"--title sets its display name, and --name sets its command name, which otherwise follows the title.",
		Example: "  icebath providers add <kind>\n  icebath providers add <kind> --name work --title \"Work account\"",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Add(cmd.Context(), &providerv1.AddRequest{Spec: args[0], Name: name, Title: title})
			if err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+reason(cmd, err)+" Run `icebath providers kinds` to see the kinds you can add.")
				return cli.Exit(1)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), response.GetProvider().GetName())
			return err
		},
	}
	add.Flags().StringVar(&name, "name", "", "Command name for the provider (default: derived from its title or kind)")
	add.Flags().StringVar(&title, "title", "", "Display name for the provider")
	providers.AddCommand(
		&cobra.Command{
			Use:   "kinds",
			Short: "List the kinds of provider you can add",
			Long: "Lists every provider kind that icebath can add, whether an API key was found for it, and your providers with " +
				"that kind.",
			Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				response, err := service.Specs(cmd.Context(), &providerv1.SpecsRequest{})
				if err != nil {
					return err
				}
				var rows [][]string
				for _, spec := range response.GetSpecs() {
					rows = append(rows, []string{spec.GetName(), spec.GetDisplayName(), spec.GetDescription(), formats[spec.GetApiMode()],
						credential(spec.GetDetectedOrigin(), spec.GetDetectedSource(), spec.GetLocal()), strings.Join(spec.GetProviders(), ", ")})
				}
				cli.NewConsole(cmd).Table([]string{"Kind", "Title", "Description", "Request format", "API key", "Your providers"}, rows)
				return nil
			},
		},
		add,
		&cobra.Command{
			Use:   "remove <name>",
			Short: "Remove a provider and its accounts from the profile",
			Long:  "Removes the provider from this profile, with every account kept for it, and clears every setting and session that named it.",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				removed, err := service.Remove(cmd.Context(), &providerv1.RemoveRequest{Provider: args[0]})
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+reason(cmd, err))
					return cli.Exit(1)
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "✓ "+removed.GetSaid())
				return err
			},
		},
		&cobra.Command{
			Use:   "rename <name> <title>",
			Short: "Rename a provider",
			Long: "Sets the provider's display name. Its command name follows the title, and every setting and session is updated " +
				"to match. An empty title resets it to the kind's name.",
			Example: "  icebath providers rename custom \"My server\"",
			Args:    cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				renamed, err := service.Rename(cmd.Context(), &providerv1.RenameRequest{Provider: args[0], Title: args[1]})
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+reason(cmd, err))
					return cli.Exit(1)
				}
				entry := renamed.GetProvider()
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "✓ Renamed the provider to %s. Commands know it as %s.\n", entry.GetDisplayName(), entry.GetName())
				return err
			},
		},
	)
	var refresh, details bool
	modelsCmd := &cobra.Command{
		Use:     "models <provider>",
		GroupID: cli.GroupModels,
		Short:   "List a provider's models",
		Long: "Lists the models that the provider offers. With --details, models also shows each model's context window, output limit, " +
			"prices and abilities.",
		Example: "  icebath models <provider> --details",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Models(cmd.Context(), &providerv1.ModelsRequest{Provider: args[0], Refresh: refresh})
			if err != nil {
				return err
			}
			if !details {
				for _, model := range response.GetModels() {
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), model); err != nil {
						return err
					}
				}
				return nil
			}
			var rows [][]string
			for _, model := range response.GetDetails() {
				rows = append(rows, []string{model.GetId(), models.Tokens(model.GetContext()), models.Tokens(model.GetMaxOutput()),
					price(model.GetInputPrice()), price(model.GetOutputPrice()), price(model.GetCacheReadPrice()), model.GetAbilities(),
					model.GetNote()})
			}
			cli.NewConsole(cmd).Table([]string{"Model", "Context window", "Max output", "Input per million", "Output per million", "Cached per million",
				"Can do", "Note"}, rows)
			return nil
		},
	}
	modelsCmd.Flags().BoolVar(&refresh, "refresh", false, "Read the lists of models again instead of the copies kept")
	modelsCmd.Flags().BoolVar(&details, "details", false, "Show each model's context window, output limit, prices and abilities")
	var usageProvider string
	var document bool
	usage := &cobra.Command{
		Use:     "usage",
		GroupID: cli.GroupModels,
		Short:   "Show your account's usage limits",
		Long:    "Shows how much of your account's usage limits you have used and when they reset, as /usage does, without starting a session.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.Usage(cmd.Context(), &providerv1.UsageRequest{Provider: usageProvider})
			if err == nil && response.GetUsage() == nil {
				err = fmt.Errorf("icebath can't get your usage for %s. It may have no account, no way to report usage, or "+
					"it did not answer.", cmp.Or(usageProvider, "your providers"))
			}
			if err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+reason(cmd, err))
				return cli.Exit(1)
			}
			reading := response.GetUsage()
			if document {
				encoded, err := json.MarshalIndent(usageDocument(reading), "", "  ")
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.Join(provider.UsageOf(reading).Lines(false), "\n"))
			return err
		},
	}
	usage.Flags().StringVar(&usageProvider, "provider", "", "Provider to ask, instead of the first connected one that can tell")
	usage.Flags().BoolVar(&document, "json", false, "Print the result as JSON")
	return append([]*cobra.Command{providers, modelsCmd, usage}, authCommands(conn, c.signins)...)
}

// reason words a failed call for the error stream: the server's reason without the escape sequences, control characters and Unicode TAG
// characters a provider or a remote server could put in it, as a failure a command returns is printed
func reason(cmd *cobra.Command, err error) string {
	return term.StripTags(term.SanitizeDisplay(rpcerr.Reason(cmd.Context(), err)))
}

// price returns the dollars for a million tokens, empty while the price is not known.
func price(text string) string {
	switch text = models.PerMillion(text); {
	case strings.TrimSpace(text) == "":
		return ""
	case text == "free":
		return "Free"
	}
	return text
}

// Request formats in words, by the name a kind gives
var formats = map[string]string{string(provider.ModeChatCompletions): "Chat completions", string(provider.ModeAnthropicMessages): "Anthropic messages",
	string(provider.ModeCodexResponses): "OpenAI responses", string(provider.ModeGeminiNative): "Google generateContent",
	string(provider.ModeBedrockConverse): "Bedrock Converse", string(provider.ModeACP): "Agent Client Protocol"}

// The icebath usage --json document. Its keys stay and only grow
func usageDocument(reading *providerv1.AccountUsage) map[string]any {
	nullable := func(text string) any {
		if text == "" {
			return nil
		}
		return text
	}
	windows := []any{}
	for _, window := range reading.GetWindows() {
		var used, resets any
		if window.Used != nil {
			used = window.GetUsed()
		}
		if window.GetResets() != nil {
			resets = window.GetResets().AsTime().Format("2006-01-02T15:04:05.000000Z07:00")
		}
		windows = append(windows, map[string]any{"label": window.GetLabel(), "used_percent": used, "resets_at": resets, "detail": window.GetDetail()})
	}
	return map[string]any{"provider": reading.GetProvider(), "source": reading.GetSource(), "title": reading.GetTitle(), "plan": nullable(reading.GetPlan()),
		"fetched_at": reading.GetFetched().AsTime().Format("2006-01-02T15:04:05.000000Z07:00"), "windows": windows,
		"details": append([]string{}, reading.GetDetails()...), "unavailable_reason": nullable(reading.GetUnavailable())}
}

// Where a credential comes from: saved, the variable or program that gives it, or not needed
func credential(origin providerv1.Origin, source string, local bool) string {
	switch origin {
	case providerv1.Origin_ORIGIN_SAVED:
		return "Kept by icebath"
	case providerv1.Origin_ORIGIN_ENVIRONMENT, providerv1.Origin_ORIGIN_EXTERNAL:
		return source
	case providerv1.Origin_ORIGIN_UNNEEDED:
		return "Not needed"
	}
	if local {
		return "Not needed"
	}
	return ""
}
