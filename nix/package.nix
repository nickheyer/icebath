# Build icebath with the goolm tag using Nix's Go and C toolchains.
# Source has no .git directory, so commit metadata is injected via -X into install.built.
{
  lib,
  buildGoModule,
  rev ? null,
}:
let
  built = "github.com/nickheyer/icebath/v2/internal/install.built";
in
buildGoModule {
  pname = "icebath";
  version = if rev != null then "0-unstable-${builtins.substring 0 12 rev}" else "0-unstable";
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../assets
      ../cmd
      ../internal
      ../pkg
      ../LICENSE
      ../README.md
    ];
  };
  # Updated automatically by .github/workflows/nix.yml when go.sum changes.
  vendorHash = lib.replaceStrings [ "\n" ] [ "" ] (builtins.readFile ./vendor-hash);
  subPackages = [ "cmd/icebath" ];
  tags = [ "goolm" ];
  ldflags = [
    "-s"
    "-w"
  ]
  ++ lib.optional (rev != null) "-X ${built}=icebath-build,,${rev},,";
  # Write Nix install metadata alongside the binary for self-update/uninstall detection.
  postInstall = ''
    {
      echo method=nix
      echo repository=https://github.com/nickheyer/icebath
      ${lib.optionalString (rev != null) "echo commit=${rev}"}
    } > $out/bin/.icebath-install
    install -Dm644 LICENSE $out/share/licenses/icebath/LICENSE
    install -Dm644 README.md $out/share/doc/icebath/README.md
  '';
  doCheck = false;
  meta = {
    description = "A tiling agentic harness and netrunner toolkit for a deep dive beyond the blackwall";
    homepage = "https://icebath.app";
    license = lib.licenses.mit;
    mainProgram = "icebath";
  };
}
