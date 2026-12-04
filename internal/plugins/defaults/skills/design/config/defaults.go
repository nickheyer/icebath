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
		About:  "Skills for interface design and document review",
		Order:  45,
		Settings: []config.Setting{
			{Key: EGM, Title: "Elephant-Goldfish Model", About: "Enable Google's design-document drafting and independent review skills.",
				Help: "Use /egm:egm-draft or /egm:egm-review. Each reviewer runs in a subagent without the session history.", Default: true},
			{Key: Hallmark, Title: "Hallmark", About: "Enable Hallmark for page design.",
				Help: "/hallmark-install checks themes and references before enabling Hallmark.", Default: true},
			{Key: HallmarkLint, Title: "Global linting",
				About: "Check generated pages against Hallmark rules in all projects.",
				Help:  "Checks Hallmark HTML and CSS, plus JSX, TSX, Vue, Svelte, and Astro in projects with a .hallmark folder. Reports issues without blocking edits.", Default: false},
			{Key: HallmarkLintProjects, Title: "Linted projects", About: "Projects where Hallmark checks run.",
				Help: "/hallmark-install-hook adds the current project.", Default: []string{}, Entry: &config.Entry{Noun: "project"},
				Split: config.SplitLines, Advanced: true},
			{Key: Impeccable, Title: "Impeccable", About: "Enable Impeccable and /impeccable for interface design, critique, and refinement.",
				Default: true},
			{Key: ImpeccableHooks, Title: "Design checks",
				About: "Run Impeccable checks after page edits and before replies finish.",
				Help:  "Requires the Impeccable engine. Set IMPECCABLE_HOOK_DISABLED=1 to disable checks.", Default: true},
			{Key: ImpeccableEngine, Title: "Engine executable", About: "Custom Impeccable executable. Leave empty to find or download and verify one.",
				Default: "", Empty: true, Env: []string{EngineEnv}, Path: &config.Path{Kind: config.PathProgram, Exists: true},
				Advanced: true},
			{Key: ImpeccableHome, Title: "Engine folder", About: "Engine installation folder, shared with Impeccable launchers.",
				Help: "Leave empty to use ~/.impeccable.", Default: "", Empty: true, Env: []string{HomeEnv},
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		},
	}})
}
