# The program in each tier added to a package set, as pkgs.icebath, pkgs.icebath-noextras and pkgs.icebath-core
{ inputs, ... }:
{
  flake.overlays.default = final: _: {
    inherit (inputs.self.packages.${final.stdenv.hostPlatform.system}) icebath icebath-noextras icebath-core;
  };
}
