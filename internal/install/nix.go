package install

import "github.com/nickheyer/icebath/v2/internal/config"

// nixRemoval returns why an uninstall keeps a program in the Nix store, as one statement: the option that removes it when a system
// configuration declares icebath, otherwise the command that removes it from the Nix profile.
func nixRemoval() string {
	if d, ok := config.Declared(); ok && d.Enable != "" {
		return d.By + " removes it when " + d.Enable + " is false."
	}
	return removedBy("Nix", "nix profile remove icebath", false)
}

// Words of what updates a program of the Nix store: the flake input of the system that declares icebath and its command when one does,
// otherwise the ways a flake or a profile is brought forward
func nixUpdating() string {
	if d, ok := config.Declared(); ok && d.Apply != "" {
		return d.By + " installed icebath, so update the icebath input in the flake that builds your " + d.By + " configuration, such as " +
			"with nix flake update icebath, then run " + d.Apply + "."
	}
	return "Nix installed icebath, so update the flake input and rebuild, such as with nix profile upgrade, nixos-rebuild switch or " +
		"home-manager switch."
}
