# Flake packages output.
{ inputs, ... }:
{
  perSystem =
    { pkgs, ... }:
    let
      rev = inputs.self.rev or null;
      icebath = pkgs.callPackage ./package.nix { inherit rev; };
    in
    {
      packages = {
        default = icebath;
        inherit icebath;
      };
    };
}
