package config

const (
	Key    = "app"
	Keys   = Key + ".keys"
	Option = Key + ".option_as_alt"
	// Whether the message box of every session and room window edits with vi keys
	Vim = Key + ".vim"
	// How long the leader shortcut menu waits for the next key before it closes automatically. Zero waits until a key is pressed
	LeaderWait = Key + ".leader_wait"
	// How the app draws its frames: the frame rate readout on the bar, the log of slow frames, the time a frame must take to be logged,
	// and the file it is logged to
	Frames        = Key + ".frames"
	FrameRate     = Frames + ".readout"
	FrameLog      = Frames + ".log"
	FrameLogFloor = Frames + ".threshold"
	FrameLogFile  = Frames + ".file"
	// How the app handles the mouse: the mouse events that the app follows, and the Termux layout, which leaves the mouse to Termux
	Mouse        = Key + ".mouse"
	Tracking     = Mouse + ".tracking"
	TermuxLayout = Mouse + ".termux"
)

// Theme settings, which have their own section in the settings menu: the app style, and whether the app draws right to left for a
// right-to-left language
const (
	Theme     = "theme"
	Style     = Theme + ".style"
	Direction = Theme + ".direction"
	// Symbols that every app spinner cycles through while something works
	Indicator = Theme + ".indicator"
)

// Window settings for what the app reports to the terminal: the title for the terminal window and tab, whether the active session is
// working or waiting for the user, and the desktop notifications that the app sends through the terminal
const (
	TerminalTitle  = Window + ".title"
	TerminalStatus = Window + ".status"
	Notify         = Window + ".notify"
)

// Direction value that keeps the app left to right for every language
const LeftToRight = "ltr"

// DirectionAuto draws the app right to left for a right-to-left language.
const DirectionAuto = "auto"

// Picker kind for the style settings. The app registers its style picker with this kind, and the picker lists the styles from the kit,
// the profile and its extensions
const PickStyle = "style"
