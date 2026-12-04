package install

import "github.com/nickheyer/icebath/v2/internal/config"

// Words of what removes a program of the Nix store: the options of the system that declares icebath when one does, otherwise the flake or
// the profile that holds it
func nixRemoval() string {
	if d, ok := config.Declared(); ok && d.Enable != "" {
		words := d.By + " installed icebath, and the Nix store can't be changed. Set " + d.Enable + " to false in your " + d.By +
			" configuration"
		if d.Apply != "" {
			words += ", then run " + d.Apply
		}
		return words + "."
	}
	return "Nix installed icebath, and its store can't be changed. Remove icebath from your flake or profile, such as with nix profile " +
		"remove icebath, then rebuild."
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
