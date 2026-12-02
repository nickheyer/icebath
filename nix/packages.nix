# The program for every system the flake serves, in each tier: icebath (every part, the default), icebath-noextras and icebath-core
{ inputs, ... }:
{
  perSystem =
    { pkgs, ... }:
    let
      rev = inputs.self.rev or null;
      build = tier: pkgs.callPackage ./package.nix { inherit rev tier; };
      icebath = build "full";
    in
    {
      packages = {
        default = icebath;
        inherit icebath;
        icebath-noextras = build "noextras";
        icebath-core = build "core";
      };
    };
}
