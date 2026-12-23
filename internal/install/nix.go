package install

import "github.com/lotekrelay/icebath/v2/internal/config"

// nixRemoval explains how to remove icebath from a declarative Nix config or Nix profile.
func nixRemoval() string {
	if d, ok := config.Declared(); ok && d.Enable != "" {
		return d.By + " removes it when " + d.Enable + " is false."
	}
	return removedBy("Nix", "nix profile remove icebath", false)
}

// nixUpdating returns update instructions for declarative Nix or Nix profile installations.
func nixUpdating() string {
	if d, ok := config.Declared(); ok && d.Apply != "" {
		return d.By + " installed icebath, so update the icebath input in the flake that builds your " + d.By + " configuration, such as " +
			"with nix flake update icebath, then run " + d.Apply + "."
	}
	return "Nix installed icebath. Update the flake input and rebuild, such as with nix profile upgrade, nixos-rebuild switch or " +
		"home-manager switch."
}
