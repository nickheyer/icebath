# Overlay providing pkgs.icebath.
{ inputs, ... }:
{
  flake.overlays.default = final: _: {
    inherit (inputs.self.packages.${final.stdenv.hostPlatform.system}) icebath;
  };
}
