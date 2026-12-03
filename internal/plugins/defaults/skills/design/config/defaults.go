package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: skillsconfig.Key,
		Title:  "Design skills",
		About:  "Skill packs that design pages and review specs",
		Order:  45,
		Settings: []config.Setting{
			{Key: EGM, Title: "Elephant-Goldfish Model", About: "Offer Google's skills that draft design documents and review them in fresh subagents.",
				Help: "Start with /egm:egm-draft or /egm:egm-review. Each reviewer runs as a subagent that knows nothing of the session.", Default: true},
			{Key: Hallmark, Title: "Hallmark", About: "Offer the Hallmark skill, which designs new pages that look made by a person.",
				Help: "/hallmark-install checks every theme and reference of Hallmark before it switches this on.", Default: true},
			{Key: HallmarkLint, Title: "Lint in every project",
				About: "Check the pages the agent writes in any project against Hallmark and tell it what fails.",
				Help: "Covers Hallmark .html and .css files, and .jsx, .tsx, .vue, .svelte and .astro files of a project with a .hallmark folder. " +
					"It advises and never blocks.", Default: false},
			{Key: HallmarkLintProjects, Title: "Lint in these projects", About: "Projects whose pages the agent writes are checked against Hallmark.",
				Help: "/hallmark-install-hook adds the project a session works in.", Default: []string{}, Entry: &config.Entry{Noun: "project"},
				Split: config.SplitLines, Advanced: true},
			{Key: Impeccable, Title: "Impeccable", About: "Offer the Impeccable skill and /impeccable, which design, critique and polish interfaces.",
				Default: true},
			{Key: ImpeccableHooks, Title: "Check designs on write",
				About: "Run the checks of Impeccable on each page the agent writes and before a reply ends.",
				Help:  "Once the engine of Impeccable is on this computer. IMPECCABLE_HOOK_DISABLED=1 switches the checks off.", Default: true},
			{Key: ImpeccableEngine, Title: "Engine program", About: "The engine of Impeccable to run, else one found here or downloaded and checked.",
				Default: "", Empty: true, Env: []string{EngineEnv}, Path: &config.Path{Kind: config.PathProgram, Exists: true},
				Advanced: true},
			{Key: ImpeccableHome, Title: "Engine folder", About: "Where a downloaded engine is kept, shared with the launchers Impeccable ships.",
				Help: "Empty uses .impeccable in the home folder.", Default: "", Empty: true, Env: []string{HomeEnv},
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		},
	}})
}
