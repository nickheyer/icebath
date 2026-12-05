package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Asks for a command and the place it runs, where this profile runs commands unless another is chosen, then shows what the approval rules
// do with it there, the command never run
func (p *page) check() tea.Cmd {
	p.hub.Busy("Reading where commands run...")
	return tui.Call(p.hub, func() (*terminalv1.BackendsResponse, error) {
		return p.backends.Backends(p.kit.Env.Ctx, &terminalv1.BackendsRequest{Profile: p.profile})
	}, func(listed *terminalv1.BackendsResponse) tea.Cmd {
		p.hub.Quiet()
		place := cards.Field{ID: "place", Label: "Where", Kind: cards.FieldChoice, Help: "The place the command would run, which decides the rules."}
		for _, backend := range listed.GetBackends() {
			place.Choices = append(place.Choices, cards.Choice{Value: backend.GetName(), Label: backend.GetTitle(), Meaning: backend.GetAbout()})
			if backend.GetSelected() {
				place.Value = backend.GetName()
			}
		}
		fields := []cards.Field{{ID: "command", Label: "Command", Required: true, Help: "The command to check. It is not run."}}
		if len(place.Choices) > 1 {
			fields = append(fields, place)
		}
		f := p.kit.Flow(p.hub, "Check")
		return f.Ask("", fields, "Check", func(values map[string]string) tea.Cmd {
			command := strings.TrimSpace(values["command"])
			if command == "" {
				return nil
			}
			request := &approvalsv1.TestRequest{Profile: p.profile, Command: command}
			if chosen := values["place"]; chosen != "" && chosen != place.Value {
				request.Backend = chosen
			}
			return p.test(f, request)
		})
	})
}

// test shows what the approval rules do with the request's command as the check's next step, so going back asks again.
func (p *page) test(f *tui.Flow, request *approvalsv1.TestRequest) tea.Cmd {
	p.hub.Busy("Checking...")
	return tui.Call(p.hub, func() (*approvalsv1.TestResponse, error) {
		return p.service.Test(p.kit.Env.Ctx, request)
	}, func(v *approvalsv1.TestResponse) tea.Cmd {
		p.hub.Quiet()
		facts := []render.Fact{{Label: "Rule", Value: v.GetRule()}, {Label: "Runs", Value: where(v.GetBackend())}}
		return f.Show(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Check", Key: "approvals:check", Lines: func(w int) []string {
			look := p.kit.Env.Theme
			verdicts := []string{verdict(v.GetVerdict(), look)}
			if v.GetDetail() != "" {
				verdicts = append(verdicts, render.Dim(v.GetDetail(), look))
			}
			return render.Blocks([]string{render.Heading(v.GetCommand(), look)}, verdicts, render.Facts(facts, w, look),
				render.Section("How the rules read it", v.GetVariants(), look))
		}}))
	})
}

// Where a command runs, in words
func where(backend string) string {
	switch backend {
	case "", "local":
		return "On this computer"
	case "docker":
		return "In a Docker sandbox"
	case "ssh":
		return "On another computer, over SSH"
	}
	return strs.Capital(backend)
}

// verdict describes what the approval rules do with a command.
func verdict(v string, look theme.Theme) string {
	switch v {
	case "allow":
		return render.Good("It runs without asking.", look)
	case "ask-approval":
		return render.Warm("The agent asks you before it runs.", look)
	case "hardline-deny":
		return render.Bad("It is always blocked by a rule built into icebath.", look)
	case "user-deny":
		return render.Bad("It matches a command in Blocked.", look)
	}
	return strs.Capital(v) + "."
}
