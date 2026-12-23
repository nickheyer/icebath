package config

import skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"

const (
	Key                  = skillsconfig.Key + ".design"
	EGM                  = Key + ".egm"
	Hallmark             = Key + ".hallmark"
	HallmarkLint         = Key + ".hallmark_lint"
	HallmarkLintProjects = Key + ".hallmark_lint_projects"
	Impeccable           = Key + ".impeccable"
	ImpeccableHooks      = Key + ".impeccable_hooks"
	ImpeccableEngine     = Key + ".impeccable_engine"
	ImpeccableHome       = Key + ".impeccable_home"
)

// Environment variables read by Impeccable launchers to locate the engine, set its home folder, and disable checks.
const (
	EngineEnv   = "IMPECCABLE_BIN"
	HomeEnv     = "IMPECCABLE_HOME"
	HooksOffEnv = "IMPECCABLE_HOOK_DISABLED"
)
