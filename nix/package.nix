# Build icebath with the goolm tag using Nix's Go and C toolchains.
# Source has no .git directory, so commit metadata is injected via -X into install.built.
{
  lib,
  buildGoModule,
  python3,
  rev ? null,
  # Python packages, as a function of the Python package set (ps: [ ps.numpy ]), that form the Python environment icebath's Python
  # features run in. A Nix install never builds Python environments itself: each feature is admitted when this environment meets its
  # requirements. With no packages the install builds them as any other install does.
  extraPythonPackages ? (_: [ ]),
}:
let
  built = "github.com/nickheyer/icebath/v2/internal/install.built";
  pythonEnv = python3.withPackages extraPythonPackages;
  # Site directories the environment imports from, in import order.
  pythonPath = [ "${pythonEnv}/${python3.sitePackages}" ];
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
  # Write Nix install metadata alongside the binary for self-update/uninstall detection, and name the Python environment the package
  # closes over so Python features are admitted against it (the store path in the stamp also keeps the environment alive).
  postInstall = ''
    {
      echo method=nix
      echo repository=https://github.com/nickheyer/icebath
      ${lib.optionalString (rev != null) "echo commit=${rev}"}
      ${lib.optionalString (extraPythonPackages python3.pkgs != [ ]) ''
        echo python=${pythonEnv}/bin/python3
        ${lib.concatMapStringsSep "\n" (site: "echo pythonpath=${site}") pythonPath}
      ''}
    } > $out/bin/.icebath-install
    install -Dm644 LICENSE $out/share/licenses/icebath/LICENSE
    install -Dm644 README.md $out/share/doc/icebath/README.md
  '';
  doCheck = false;
  passthru = {
    # Interpreter the Python environment is built for; take extra packages from its package set.
    python = python3;
    inherit pythonEnv;
  };
  meta = {
    description = "A tiling agentic harness and netrunner toolkit for a deep dive beyond the blackwall";
    homepage = "https://icebath.app";
    license = lib.licenses.mit;
    mainProgram = "icebath";
  };
}
