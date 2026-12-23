# Build icebath with the goolm tag using Nix's Go and C toolchains.
# Source has no .git directory, so commit metadata is injected via -X into install.built.
{
  lib,
  buildGoModule,
  python3,
  rev ? null,
  # Python packages (as a function of the Python package set, e.g. ps: [ ps.numpy ]) included in icebath's
  # Python environment. When non-empty, Python features run against this environment instead of creating
  # virtualenvs. When empty, Python features build their own environments as usual.
  extraPythonPackages ? (_: [ ]),
}:
let
  built = "github.com/lotekrelay/icebath/v2/internal/install.built";
  pythonEnv = python3.withPackages extraPythonPackages;
  # Site directories the environment imports from, in import order.
  pythonPath = [ "${pythonEnv}/${python3.sitePackages}" ];
  # The Go files of the module root: the icebath package, which cmd/icebath runs.
  rootPackage = map (name: ../. + "/${name}") (
    builtins.filter (name: lib.hasSuffix ".go" name) (
      builtins.attrNames (lib.filterAttrs (_: type: type == "regular") (builtins.readDir ../.))
    )
  );
in
buildGoModule {
  pname = "icebath";
  version = if rev != null then "0-unstable-${builtins.substring 0 12 rev}" else "0-unstable";
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions (
      [
        ../go.mod
        ../go.sum
        ../cmd
        ../internal
        ../pkg
        ../LICENSE
        ../THIRD_PARTY_NOTICES
        ../README.md
      ]
      ++ rootPackage
    );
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
  # Write Nix install metadata alongside the binary for update/uninstall detection and record the
  # closed-over Python environment so Python features use it (and Nix GC keeps it alive).
  postInstall = ''
    {
      echo method=nix
      echo repository=https://github.com/lotekrelay/icebath
      ${lib.optionalString (rev != null) "echo commit=${rev}"}
      ${lib.optionalString (extraPythonPackages python3.pkgs != [ ]) ''
        echo python=${pythonEnv}/bin/python3
        ${lib.concatMapStringsSep "\n" (site: "echo pythonpath=${site}") pythonPath}
      ''}
    } > $out/bin/.icebath-install
    install -Dm644 LICENSE $out/share/licenses/icebath/LICENSE
    install -Dm644 THIRD_PARTY_NOTICES $out/share/licenses/icebath/THIRD_PARTY_NOTICES
    install -Dm644 README.md $out/share/doc/icebath/README.md
  '';
  doCheck = false;
  passthru = {
    # Interpreter the Python environment is built for. Extra packages come from its package set.
    python = python3;
    inherit pythonEnv;
  };
  meta = {
    description = "A headless agentic harness and netrunner toolkit for a deep dive beyond the blackwall";
    homepage = "https://icebath.app";
    license = lib.licenses.mit;
    mainProgram = "icebath";
  };
}
