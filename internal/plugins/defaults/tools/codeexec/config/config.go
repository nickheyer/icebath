package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".code_execution"
	// Maximum execution duration in seconds.
	Timeout = Key + ".timeout"
	// Maximum tool calls per execution.
	MaxToolCalls = Key + ".max_tool_calls"
	// Maximum concurrent session kernels and idle timeout in seconds.
	MaxSessionKernels = Key + ".max_session_kernels"
	KernelIdleTimeout = Key + ".kernel_idle_timeout"
	// Working directory mode for script execution.
	Mode = Key + ".mode"
)

// Working directory modes: the session directory or an isolated scratch directory.
const (
	Project = "project"
	Strict  = "strict"
)
