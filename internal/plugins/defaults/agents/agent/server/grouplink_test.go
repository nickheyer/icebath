package server

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configslash "github.com/lotekrelay/icebath/v2/internal/config/slash"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// A client that cannot show the settings where the subagent tools are managed offers the link's slash command instead. That command has
// to be one the server runs for such a client, and it has to open the section the link names.
func TestTheSubagentToolLinkOffersACommandThatOpensItsSection(t *testing.T) {
	w := newWindowRig(t)
	commands := slash.New()
	configslash.Register(&commands.Registry, nil)
	w.cfg.Register(config.Sections{{Key: delegationconfig.Key, Title: "Subagents", About: "Subagent models and limits"}})
	cfg := w.cfg.In("default")
	groups := delegates{w.a}.Groups()
	if len(groups) != 1 || groups[0].Link == nil {
		t.Fatalf("delegate Groups = %+v, want one group with a link", groups)
	}
	link := groups[0].Link
	if !strings.Contains(link.Guidance, "/"+link.SlashCommand) {
		t.Errorf("the link's guidance %q does not name the command it offers, /%s", link.Guidance, link.SlashCommand)
	}
	command, argument, ok := commands.Registry.Command(cfg, "/"+link.SlashCommand)
	if !ok {
		t.Fatalf("the link offers /%s, which is no command", link.SlashCommand)
	}
	client := surface.Client{Surface: surface.Web, Kind: surface.Webapp}
	if why := command.Refusal(cfg, client, ""); why != "" {
		t.Fatalf("/%s is refused to a web client: %s", link.SlashCommand, why)
	}
	call := &slash.Call{Argument: argument, Platform: surface.Web, Client: client, Config: cfg}
	if _, err := command.Run(t.Context(), call); err != nil {
		t.Fatalf("/%s failed: %v", link.SlashCommand, err)
	}
	if call.UiAction == nil || call.UiAction.Kind != slash.UiActionOpenArea || call.UiAction.Target != link.ConfigSection {
		t.Fatalf("/%s asked the client for %+v, want the settings section %s opened", link.SlashCommand, call.UiAction, link.ConfigSection)
	}
}
