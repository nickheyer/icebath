package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".local"
	// Preserve exported environment variables across commands.
	Persistent = Key + ".persistent"
	// Shell startup files sourced instead of default dotfiles.
	InitFiles = Key + ".shell_init_files"
	// Source ~/.profile, ~/.bash_profile, and ~/.bashrc when InitFiles is empty.
	SourceBashrc = Key + ".auto_source_bashrc"
)
