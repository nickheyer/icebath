package config

const (
	Key = "acp"
	// Enable editor connections over ACP.
	Enabled = Key + ".enabled"
	// Default edit approval policy for new editor sessions.
	Edits = Key + ".edits"
	// Maximum characters per tool result sent to editors.
	ToolOutputLimit = Key + ".tool_output_max_chars"
)
