package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// runtimeTitles returns the display label of a runtime ID, or an empty string for an unknown runtime.
func runtimeTitles(runtime string) string {
	switch runtime {
	case "node24":
		return "Node.js 24"
	case "node22":
		return "Node.js 22"
	case "python3.13":
		return "Python 3.13"
	}
	return ""
}

func Register(cfg *config.Config) {
	var runtimes []config.Option
	for _, runtime := range Runtimes {
		title := runtimeTitles(runtime)
		if title == "" {
			title = runtime
		}
		runtimes = append(runtimes, config.Option{Value: runtime, Title: title, About: "Vercel's " + title + " runtime instead of a container image"})
	}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: terminalconfig.Key,
		Title:  "Vercel Sandbox",
		About:  "Vercel cloud sandboxes with persistent snapshots",
		Order:  60,
		Settings: []config.Setting{
			{Key: Token, Title: "Token", About: "Your Vercel access token.", Help: "Set Project and Team as well.", Default: "",
				Env: []string{"VERCEL_TOKEN"}, Secret: true},
			{Key: ProjectID, Title: "Project", About: "Vercel project ID for new sandboxes.", Help: "Use projectId from .vercel/project.json.",
				Default: "", Env: []string{"VERCEL_PROJECT_ID"}},
			{Key: TeamID, Title: "Team", About: "Vercel team ID for the project.", Help: "Use orgId from .vercel/project.json.", Default: "",
				Env: []string{"VERCEL_TEAM_ID"}},
			{Key: Image, Title: "Image", About: "Base image for Vercel sandboxes.", Help: "Use a Vercel-managed image or VCR repository[:tag].",
				Default: DefaultImage, Env: []string{"TERMINAL_VERCEL_IMAGE"}},
			{Key: Runtime, Title: "Runtime", About: "Language runtime to use instead of a container image.",
				Help: "Vercel no longer recommends runtimes.", Default: "", Empty: true, Env: []string{"TERMINAL_VERCEL_RUNTIME"},
				Options: config.Options(runtimes...), Advanced: true},
			{Key: OIDCToken, Title: "OIDC", About: "Vercel OIDC token for local use.",
				Help: "Replaces the access token and includes its own project and team.", Default: "", Env: []string{"VERCEL_OIDC_TOKEN"},
				Secret: true, Advanced: true},
		},
	}})
}
