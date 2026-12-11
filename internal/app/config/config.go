package config

const (
	Key    = "app"
	Keys   = Key + ".keys"
	Option = Key + ".option_as_alt"
	// Vim enables vi keybindings in message boxes.
	Vim = Key + ".vim"
	// LeaderWait sets the leader menu timeout, or 0 to wait indefinitely.
	LeaderWait = Key + ".leader_wait"
	// Frame rate readout and slow-frame logging settings.
	Frames        = Key + ".frames"
	FrameRate     = Frames + ".readout"
	FrameLog      = Frames + ".log"
	FrameLogFloor = Frames + ".threshold"
	FrameLogFile  = Frames + ".file"
	// Mouse tracking and Termux touch layout settings.
	Mouse        = Key + ".mouse"
	Tracking     = Mouse + ".tracking"
	TermuxLayout = Mouse + ".termux"
)

// Theme section settings for style, text direction, and spinners.
const (
	Theme     = "theme"
	Style     = Theme + ".style"
	Direction = Theme + ".direction"
	// Indicator selects the spinner symbol set.
	Indicator = Theme + ".indicator"
)

// Terminal window title, status protocol, and notification settings.
const (
	TerminalTitle  = Window + ".title"
	TerminalStatus = Window + ".status"
	Notify         = Window + ".notify"
	// TerminalResume lets a terminal that supports the Program Resume Protocol reopen the window after it restarts.
	TerminalResume = Window + ".resume"
	// Tips shows a tip about a feature when the app starts and when a new session begins.
	Tips = Window + ".tips"
)

// LeftToRight forces left-to-right layout regardless of language.
const LeftToRight = "ltr"

// DirectionAuto draws the app right to left for a right-to-left language.
const DirectionAuto = "auto"

// PickStyle is the picker kind for style selection.
const PickStyle = "style"
