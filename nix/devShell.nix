# Development shell with Go toolchain, gopls, buf, and goreleaser.
{ ... }:
{
  perSystem =
    { pkgs, self', ... }:
    {
      devShells.default = pkgs.mkShell {
        inputsFrom = [ self'.packages.icebath ];
        packages = with pkgs; [
          go
          gopls
          buf
          goreleaser
        ];
      };
    };
}
