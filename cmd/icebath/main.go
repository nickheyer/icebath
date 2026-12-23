// The icebath program runs the icebath server of a settings folder until a termination signal or its service manager stops it: the
// folder ICEBATH_HOME names, or the icebath folder in the user config folder, on the profile ICEBATH_PROFILE names or the folder starts
// on. It takes no arguments. Clients reach it through the folder's control channel on this computer and at its address with its
// password from any computer, and a Go program runs the same server in its own process with the icebath package.
package main

import "github.com/lotekrelay/icebath/v2"

func main() {
	icebath.Main()
}
