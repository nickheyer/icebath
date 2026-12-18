// Package cli registers the voice CLI subcommands.
package cli

import (
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/cli"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := speechv1connect.NewSpeechServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	var profile string
	root := &cobra.Command{
		Use:     "voice",
		GroupID: cli.GroupAbilities,
		Short:   "List microphones for wake word detection",
		Long: "List microphones on the icebath server with names accepted by the " + speechconfig.WakeInput +
			" setting, marking the active input.",
		Example: "  icebath voice microphones\n  icebath config set " + speechconfig.WakeInput + " \"USB Microphone\"",
		Args:    cobra.NoArgs,
		// Running voice on its own only shows its help.
		Annotations: map[string]string{cli.Inert: "true"},
		RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.PersistentFlags().StringVar(&profile, "profile", "", "Profile to use instead of the active profile")
	root.AddCommand(&cobra.Command{
		Use:     "microphones",
		Aliases: []string{"mics"},
		Short:   "List server microphones",
		Long:    "Lists microphones on the icebath server and marks the wake-word input. Select a microphone with: icebath config set " + speechconfig.WakeInput + " <name>.",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return microphones(cmd, service, settings, profile) },
	})
	return []*cobra.Command{root}
}

// microphones prints server microphones and marks the one matching the profile's Microphone setting.
func microphones(cmd *cobra.Command, service speechv1connect.SpeechServiceClient, settings configv1connect.ConfigServiceClient,
	profile string) error {
	c := cli.NewConsole(cmd)
	listed, err := service.Microphones(cmd.Context(), &speechv1.MicrophonesRequest{})
	if err != nil {
		return err
	}
	if failure := listed.GetError(); failure != "" {
		return c.Fail("Could not list microphones. " + strs.Full(failure))
	}
	found := listed.GetMicrophones()
	if len(found) == 0 {
		c.Say("No microphones found on this computer.")
		return nil
	}
	// Read the resolved setting for matching and the raw YAML value for warnings without expanding env vars.
	held, written := "", ""
	if voice, err := service.Voice(cmd.Context(), &speechv1.VoiceRequest{Profile: named(cmd, profile)}); err == nil {
		held = strings.TrimSpace(voice.GetWake().GetInputDevice())
	}
	asked := &configv1.GetRequest{Key: speechconfig.WakeInput, Profile: named(cmd, profile)}
	if setting, err := settings.Get(cmd.Context(), asked); err == nil {
		var value any
		if yaml.Unmarshal([]byte(setting.GetSetting().GetValue()), &value) == nil {
			written = strings.TrimSpace(cast.ToString(value))
		}
	}
	if strings.EqualFold(held, "true") || strings.EqualFold(held, "false") {
		held = ""
	}
	_, numbered := strconv.Atoi(held)
	used, fits := inUse(found, held)
	var rows [][]string
	for i, m := range found {
		mark := ""
		if i == used && (held == "" || numbered != nil) {
			mark = c.Paint("●", cli.Green)
		}
		about := m.GetHost()
		if m.GetDefault() {
			about = strings.TrimPrefix(about+" · default", " · ")
		}
		rows = append(rows, []string{mark, m.GetValue(), about})
	}
	c.Table([]string{"", "Name", "Sound system"}, rows)
	switch {
	case held == "" || written == "":
	case numbered == nil:
		c.Blank()
		c.Say("The Microphone setting uses device index " + written + ", which cannot be marked here. Set it to a device name from the list above.")
	case fits == 0:
		c.Blank()
		c.Warning("The Microphone setting is “" + written + "”, which does not match any listed device. Wake word detection requires a valid device.")
	case used < 0:
		c.Blank()
		c.Warning("The Microphone setting “" + written + "” matches " + strconv.Itoa(fits) + " devices. Set it to an exact device name from the list above.")
	}
	return nil
}

// inUse returns the index of the microphone matching held and the total match count, or -1 if unmatched or ambiguous.
func inUse(found []*speechv1.Microphone, held string) (int, int) {
	if held == "" {
		for i, m := range found {
			if m.GetDefault() {
				return i, 1
			}
		}
		return -1, 0
	}
	words := strings.Fields(strings.ToLower(held))
	var hits, exact []int
	for i, m := range found {
		rest, all := strings.ToLower(m.GetName()+", "+m.GetHost()), true
		for _, word := range words {
			at := strings.Index(rest, word)
			if at < 0 {
				all = false
				break
			}
			rest = rest[at+len(word):]
		}
		if !all {
			continue
		}
		hits = append(hits, i)
		if strings.EqualFold(m.GetName(), held) {
			exact = append(exact, i)
		}
	}
	switch {
	case len(hits) == 1:
		return hits[0], 1
	case len(exact) == 1:
		return exact[0], len(hits)
	}
	return -1, len(hits)
}

// named returns the explicit profile flag, or empty to use the server's active profile.
func named(_ *cobra.Command, flag string) string {
	return flag
}
