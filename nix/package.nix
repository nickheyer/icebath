# The icebath program built from this checkout, one tier of it, with the Makefile's tags: goolm for Matrix encryption, and the tag of the
# tier. Nix's own Go and C toolchain link it, so it starts on NixOS. The source has no repository in it, so the commit is given with -X, as
# install.Running reads a build with no stamp of version control
{
  lib,
  buildGoModule,
  rev ? null,
  tier ? "full",
}:
let
  # Build tags of each tier beside goolm, as the Makefile's build-full, build-noextras and build-core give them
  tierTags = {
    full = [ ];
    noextras = [ "icebath_noextras" ];
    core = [ "icebath_core" ];
  };
  suffix = lib.optionalString (tier != "full") "-${tier}";
  stamp = "github.com/nickheyer/icebath/internal/install";
in
buildGoModule {
  pname = "icebath${suffix}";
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
  tags = [ "goolm" ] ++ tierTags.${tier};
  ldflags = [
    "-s"
    "-w"
  ]
  ++ lib.optional (rev != null) "-X ${stamp}.revision=${rev}";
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
