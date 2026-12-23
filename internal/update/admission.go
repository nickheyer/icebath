package update

import (
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/install"
)

// refused explains why self-update is blocked and what to do instead.
type refused struct {
	Code  string
	Words string
}

func (r *refused) Error() string { return r.Words }

// Self-update refusal codes.
const (
	// Binary path cannot be determined.
	codeNoProgram = "no-program"
	// Build is pinned or managed by a package manager or container.
	codeSteward = "steward"
	// System settings are managed externally.
	codeManaged = "managed"
	// Source build with a missing checkout directory.
	codeLoose = "loose"
	// Program directory is not writable.
	codeFolder = "folder"
	// The process is a program that runs an icebath server in its own process, which carries icebath inside it.
	codeEmbedded = "embedded"
)

// Self-update routes.
const (
	// Download published releases.
	routeRelease = "release"
	// Rebuild from the local source checkout.
	routeCheckout = "checkout"
)

// refusal checks whether self-update is allowed for the installation. A program that runs an icebath server in its own process is never
// updated by icebath: icebath is a part of that program, and only a new build of the program brings a new icebath.
func (u *Updater) refusal(in install.Install) *refused {
	if here := u.presence(); here != nil && here.Self().Purpose == install.Embedded {
		return &refused{Code: codeEmbedded, Words: "This icebath server runs inside another program, which carries its own copy of " +
			"icebath. Update that program to update icebath."}
	}
	cfg := u.config
	b := install.Running()
	switch {
	case in.Program == "":
		return &refused{Code: codeNoProgram, Words: "The icebath binary path cannot be found, so self-update is unavailable."}
	case in.Updating() != "":
		return &refused{Code: codeSteward, Words: in.Updating()}
	case cfg.ManagedSystem() != "":
		return &refused{Code: codeManaged, Words: "System settings are managed by " + cfg.ManagedSystem() +
			", which handles icebath updates. Update through it instead."}
	case in.Method == install.Loose && !b.Published():
		return &refused{Code: codeLoose, Words: "This icebath was built from source (" + b.Shown() + ") without an adjacent checkout, " +
			"so it cannot self-update. Rebuild from your checkout or install a release with the install script: " + install.Installer()}
	}
	if err := writable(filepath.Dir(in.Program)); err != nil {
		return &refused{Code: codeFolder, Words: "Cannot write to the program directory " + filepath.Dir(in.Program) + " (" +
			err.Error() + "). Update from the account that installed it, or reinstall with the install script: " + install.Installer()}
	}
	return nil
}

// route returns checkout for source checkouts, otherwise release.
func route(in install.Install) string {
	if in.Method == install.Checkout {
		return routeCheckout
	}
	return routeRelease
}

// writable tests whether files can be created and removed in dir.
func writable(dir string) error {
	probe, err := os.CreateTemp(dir, ".icebath-update-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	probe.Close()
	return os.Remove(name)
}
