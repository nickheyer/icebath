# A shell to work on icebath in: the Go toolchain icebath builds with and its language server, buf for make gen, goreleaser for releases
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
