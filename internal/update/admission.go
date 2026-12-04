package update

import (
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
)

// Why an install does not update itself, and the words of what to do instead
type refused struct {
	Code  string
	Words string
}

func (r *refused) Error() string { return r.Words }

// Kinds of refusal
const (
	// The program can't be found
	codeNoProgram = "no-program"
	// A build that never updates, or a package manager or an image owns the program
	codeSteward = "steward"
	// An administrator's package manager keeps the settings of this computer
	codeManaged = "managed"
	// A program built from source whose checkout is not beside it
	codeLoose = "loose"
	// A folder this user can't write
	codeFolder = "folder"
)

// Ways an install updates itself
const (
	// From the releases of its repository
	routeRelease = "release"
	// From the source checkout it was built in
	routeCheckout = "checkout"
)

// How the install updates itself, or why it does not: the refusals in the order they are asked, a build that never updates and the owners
// of the program first
func refusal(in install.Install, cfg *config.Config) *refused {
	b := install.Running()
	switch {
	case in.Program == "":
		return &refused{Code: codeNoProgram, Words: "This icebath's program file can't be found, so it can't update itself."}
	case in.Updating() != "":
		return &refused{Code: codeSteward, Words: in.Updating()}
	case cfg.ManagedSystem() != "":
		return &refused{Code: codeManaged, Words: "This computer's settings are managed by " + cfg.ManagedSystem() + ", which also updates " +
			"icebath. Update it there."}
	case in.Method == install.Loose && !b.Published():
		return &refused{Code: codeLoose, Words: "This icebath was built from source (" + b.Shown() + ") and the checkout it was built in " +
			"is not beside it, so it can't update itself. Build it again in your checkout, or install a release with the install script: " +
			install.Installer()}
	}
	if err := writable(filepath.Dir(in.Program)); err != nil {
		return &refused{Code: codeFolder, Words: "icebath can't write to its program folder, " + filepath.Dir(in.Program) + " (" +
			err.Error() + "), so it can't install a new program there. Update from the account that installed it, or install it again with the " +
			"install script: " + install.Installer()}
	}
	return nil
}

// How the install updates itself: from its checkout, otherwise from releases
func route(in install.Install) string {
	if in.Method == install.Checkout {
		return routeCheckout
	}
	return routeRelease
}

// Whether this process may make and remove files in the folder. Why not when it may not
func writable(dir string) error {
	probe, err := os.CreateTemp(dir, ".icebath-update-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	probe.Close()
	return os.Remove(name)
}
