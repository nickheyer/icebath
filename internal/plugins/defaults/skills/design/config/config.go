package config

import skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"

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

// Variables of the environment Impeccable's own launchers read, which name the engine and the folder it is kept in, and turn its checks off
const (
	EngineEnv   = "IMPECCABLE_BIN"
	HomeEnv     = "IMPECCABLE_HOME"
	HooksOffEnv = "IMPECCABLE_HOOK_DISABLED"
)
