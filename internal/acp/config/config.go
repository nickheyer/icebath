package config

const (
	Key = "acp"
	// Whether the profile answers the editors that reach it
	Enabled = Key + ".enabled"
	// How the agent asks before it changes a file in a session an editor makes, until the editor says otherwise for the session
	Edits = Key + ".edits"
	// Most characters an editor is shown of one result of a tool
	ToolOutputLimit = Key + ".tool_output_max_chars"
)
