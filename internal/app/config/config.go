package config

const (
	Key    = "app"
	Keys   = Key + ".keys"
	Option = Key + ".option_as_alt"
	// How long the keys after the leader key wait to be pressed before they close by themselves, zero for until a key
	LeaderWait = Key + ".leader_wait"
	// How the app draws its frames: the frame rate readout in the corner, the log of slow frames, the time a frame must take to be logged,
	// and the file it is logged to
	Frames        = Key + ".frames"
	FrameRate     = Frames + ".readout"
	FrameLog      = Frames + ".log"
	FrameLogFloor = Frames + ".threshold"
	FrameLogFile  = Frames + ".file"
	// How the app takes the mouse: what of it the app follows, and the layout of Termux, which leaves the mouse to Termux
	Mouse        = Key + ".mouse"
	Tracking     = Mouse + ".tracking"
	TermuxLayout = Mouse + ".termux"
)

// Settings of how the app looks, an area of the settings menu of their own: the style it draws with, and whether it is drawn right to
// left for a language written so
const (
	Theme     = "theme"
	Style     = Theme + ".style"
	Direction = Theme + ".direction"
	// Symbols every spinner of the app turns through while something works
	Indicator = Theme + ".indicator"
)

// What the window tells the terminal of itself, in Window: the title of the terminal's window and tab, whether the session in front works
// or waits on the person, and what it has the terminal show as a notification of the desktop
const (
	TerminalTitle  = Window + ".title"
	TerminalStatus = Window + ".status"
	Notify         = Window + ".notify"
)

// Value of Direction that keeps the app left to right whatever the language
const LeftToRight = "ltr"

// DirectionAuto draws the app right to left for a right-to-left language.
const DirectionAuto = "auto"

// Kind of thing the style setting names, which the app registers its picker under: the styles it draws with, those of the kit and those
// the profile and its extensions bring
const PickStyle = "style"
