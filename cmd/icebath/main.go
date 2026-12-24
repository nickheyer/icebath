// The icebath program takes no arguments. Started in a terminal it opens the terminal client, joining the saved remote server,
// the settings folder's local server, or an embedded in-process server. Started without a terminal it runs the headless icebath
// server until signaled to stop.
package main

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/term"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/ui"
)

func main() {
	if !interactive() {
		icebath.Main()
		return
	}
	if err := ui.Run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}
