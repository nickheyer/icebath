# The icebath program built from this checkout with the Makefile's tag, goolm for Matrix encryption. Nix's own Go and C toolchain link it,
# so it starts on NixOS. The source has no repository in it, so the commit is given with -X as install.built takes it, the value a build
# with no stamp of version control is given: the version, the commit and the commit's time, each followed by its comma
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
  # The digest of the Go modules go.sum names, which only a build can work out: .github/workflows/nix.yml writes it whenever go.sum changes
  vendorHash = lib.replaceStrings [ "\n" ] [ "" ] (builtins.readFile ./vendor-hash);
  subPackages = [ "cmd/icebath" ];
  tags = [ "goolm" ];
  ldflags = [
    "-s"
    "-w"
  ]
  ++ lib.optional (rev != null) "-X ${built}=icebath-build,,${rev},,";
  # The stamp beside the program says Nix installed it, so updates and uninstalls give Nix's words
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
