# Shared NixOS and Home Manager module options and managed state helpers.
{ lib }:
let
  inherit (lib) literalExpression mkOption types;

  deepConfigType = types.mkOptionType {
    name = "icebath-settings";
    description = "deep-merged icebath settings attribute set";
    check = builtins.isAttrs;
    merge = _loc: defs: lib.foldl' lib.recursiveUpdate { } (map (d: d.value) defs);
  };

  documentsType = types.attrsOf (types.either types.str types.path);

  sharedOptions =
    {
      defaultPackage,
      defaultPackageText,
      defaultWorkingDirectory,
      defaultWorkingDirectoryText,
    }:
    {
      enable = lib.mkEnableOption "the icebath server";

      package = mkOption {
        type = types.package;
        default = defaultPackage;
        defaultText = defaultPackageText;
        description = "icebath package run by the server.";
      };

      workingDirectory = mkOption {
        type = types.str;
        default = defaultWorkingDirectory;
        defaultText = defaultWorkingDirectoryText;
        description = ''
          Working directory where the server and agent commands start (sets terminal.cwd).
        '';
      };

      address = mkOption {
        type = types.str;
        default = "127.0.0.1:7433";
        description = ''
          Listen address and port for the server and HTTP API (sets server.address). Loopback addresses (127.*) accept local connections only.
        '';
      };

      settings = mkOption {
        type = deepConfigType;
        default = { };
        description = ''
          Declarative icebath settings merged across modules. These override per-profile settings, and ConfigService reports them
          as managed and refuses changes to them. Options left unset stay editable in config.yaml.
        '';
        example = literalExpression ''
          {
            agent.model = "vendor/model-a";
            approvals.mode = "smart";
          }
        '';
      };

      configFile = mkOption {
        type = types.nullOr types.path;
        default = null;
        description = ''
          Complete config.yaml file overriding settings, mcpServers, workingDirectory, and address. All keys override per-profile settings.
        '';
      };

      environment = mkOption {
        type = types.attrsOf types.str;
        default = { };
        description = ''
          Non-secret environment variables that override profile environment settings. Values are world-readable in the Nix store;
          use environmentFiles for secrets.
        '';
      };

      environmentFiles = mkOption {
        type = types.listOf types.str;
        default = [ ];
        description = ''
          Paths to NAME=value files (for example, secret-manager outputs) concatenated on activation into the managed .env file,
          readable only by the service user and group. Later files override earlier ones.
        '';
        example = literalExpression ''[ config.sops.secrets."icebath/env".path ]'';
      };

      mcpServers = mkOption {
        type = types.attrsOf deepConfigType;
        default = { };
        description = ''
          MCP servers keyed by name and merged into tools.mcp.servers. Each entry accepts command, args (list or shell-quoted string),
          env, url, headers, auth, enabled, timeout, and other standard MCP server fields.
        '';
        example = literalExpression ''
          {
            github = {
              command = "npx";
              args = [ "-y" "@modelcontextprotocol/server-github" ];
              env.GITHUB_TOKEN = "''${GITHUB_TOKEN}";
            };
            docs.url = "https://example.com/mcp";
          }
        '';
      };

      documents = mkOption {
        type = documentsType;
        default = { };
        description = ''
          Files written into workingDirectory on activation, keyed by relative path (for example, AGENTS.md).
        '';
        example = literalExpression ''{ "AGENTS.md" = ./AGENTS.md; }'';
      };

      homeFiles = mkOption {
        type = documentsType;
        default = { };
        description = ''
          Files written into the icebath data directory on activation, keyed by relative path (for example, profiles/default/SOUL.md).
        '';
        example = literalExpression ''{ "profiles/default/SOUL.md" = "You are the infrastructure team's on-call assistant."; }'';
      };

      extensions = mkOption {
        type = types.attrsOf types.path;
        default = { };
        description = ''
          Extension directories symlinked into the target profile's extensions directory, keyed by extension name.
          Stale symlinks created by this module are removed on activation.
        '';
      };

      extensionsProfile = mkOption {
        type = types.str;
        default = "default";
        description = "Target profile name for extension symlinks.";
      };

      extraPackages = mkOption {
        type = types.listOf types.package;
        default = [ ];
        description = "Extra packages on server PATH for agent commands.";
      };

      extraPythonPackages = mkOption {
        type = types.functionTo (types.listOf types.package);
        default = _: [ ];
        defaultText = literalExpression "ps: [ ]";
        description = ''
          Python packages (as a function of the Python package set) added to the icebath package's Python environment.
          When configured, Python features use this environment instead of creating per-feature virtualenvs, and
          features with missing dependencies are rejected. When empty, Python features build their own environments
          as usual.
        '';
        example = literalExpression "ps: [ ps.numpy ps.pillow ]";
      };

      restart = mkOption {
        type = types.str;
        # Matches the systemd unit installed by icebath itself (internal/install/unit_linux.go).
        default = "on-failure";
        description = ''
          systemd Restart= policy. Two exit codes apply under every policy: exit 69 (another server already owns the
          settings folder) never restarts, and exit 75 (stalled start or /restart) always restarts. On macOS, launchd
          maps "no" to KeepAlive = false and any other value to restarting after crashes or non-zero exits.
        '';
      };

      restartSec = mkOption {
        type = types.int;
        default = 5;
        description = "Restart delay in seconds. On macOS, launchd enforces a minimum throttle interval of 30 seconds.";
      };
    };

  mcpServer =
    server:
    server
    // lib.optionalAttrs (server ? args && builtins.isList server.args) {
      args = lib.escapeShellArgs server.args;
    };

  declaredSettings =
    cfg:
    lib.foldl' lib.recursiveUpdate { } [
      {
        terminal.cwd = cfg.workingDirectory;
        server.address = cfg.address;
      }
      cfg.settings
      (lib.optionalAttrs (cfg.mcpServers != { }) {
        tools.mcp.servers = lib.mapAttrs (_: mcpServer) cfg.mcpServers;
      })
    ];

  portOf = address: builtins.fromJSON (lib.last (lib.splitString ":" address));

  # ExecStopPost command that kills any orphan processes left in the unit cgroup after the server exits.
  # Built from internal/install/cgroup-reaper.sh (shared with install.cgroupReaper) with escaped "$" for systemd
  # and a leading "-" so cleanup errors do not fail unit stop.
  cgroupReaper =
    "-/bin/sh -c '"
    + lib.replaceStrings [ "$" ] [ "$$" ] (lib.removeSuffix "\n" (builtins.readFile ../internal/install/cgroup-reaper.sh))
    + "'";

  # Check whether cfg.package supports overriding extraPythonPackages (from package.nix via callPackage).
  takesPython = cfg: cfg.package ? override && lib.functionArgs cfg.package.override ? extraPythonPackages;

  # Package used by the service, merging the module's extraPythonPackages onto any already on cfg.package.
  effectivePackage =
    cfg:
    if takesPython cfg then
      cfg.package.override (prev: {
        extraPythonPackages = ps: (prev.extraPythonPackages or (_: [ ])) ps ++ cfg.extraPythonPackages ps;
      })
    else
      cfg.package;

  # Ensure extraPythonPackages is only set when cfg.package supports overriding it.
  pythonAssertion =
    { cfg, pkgs }:
    {
      assertion = cfg.extraPythonPackages (cfg.package.passthru.python or pkgs.python3).pkgs == [ ] || takesPython cfg;
      message = ''
        services.icebath.extraPythonPackages requires services.icebath.package to be built from package.nix via callPackage
        so Python packages can be added to its Python environment.
      '';
    };

  mkManaged =
    {
      pkgs,
      cfg,
      declarer,
    }:
    pkgs.runCommand "icebath-managed"
      {
        settings = builtins.toJSON (declaredSettings cfg);
        declarer = builtins.toJSON declarer;
        passAsFile = [
          "settings"
          "declarer"
        ];
      }
      ''
        mkdir -p $out
        ${
          if cfg.configFile != null then
            "cp ${cfg.configFile} $out/config.yaml"
          else
            ''cp "$settingsPath" $out/config.yaml''
        }
        cp "$declarerPath" $out/managed.json
      '';

  # Build managed .env atomically so removed variables are dropped.
  mkEnvScript =
    { pkgs, environment }:
    let
      base = pkgs.writeText "icebath-env" (
        lib.concatStringsSep "\n" (lib.mapAttrsToList (k: v: "${k}=${v}") environment)
        + lib.optionalString (environment != { }) "\n"
      );
    in
    pkgs.writeShellScript "icebath-env" ''
      set -eu
      dest="$1"
      mode="$2"
      shift 2
      tmp="$dest.tmp"
      rm -f "$tmp"
      install -m "$mode" ${base} "$tmp"
      for file in "$@"; do
        if [ -r "$file" ]; then
          printf '\n' >> "$tmp"
          cat "$file" >> "$tmp"
        else
          echo "icebath: unreadable environmentFiles entry: $file" >&2
        fi
      done
      mv -f "$tmp" "$dest"
    '';

  mkDocumentTree =
    { pkgs, documents }:
    pkgs.runCommand "icebath-documents" { } (
      ''
        mkdir -p $out
      ''
      + lib.concatStringsSep "\n" (
        lib.mapAttrsToList (
          name: value:
          let
            dir = builtins.dirOf name;
            mkdir = lib.optionalString (dir != ".") "mkdir -p $out/${dir}";
          in
          if builtins.isPath value || lib.isStorePath value then
            "${mkdir}\ncp ${value} $out/${name}"
          else
            "${mkdir}\ncat > $out/${name} <<'ICEBATH_DOC_EOF'\n${value}\nICEBATH_DOC_EOF"
        ) documents
      )
    );

  # Activation script that links managed config, writes .env, installs documents, and updates extension symlinks.
  mkStateScript =
    {
      pkgs,
      cfg,
      icebathHome,
      managedDir,
      declarer,
      run ? "",
      owner ? null,
      managedGroup ? null,
      modes,
    }:
    let
      managed = mkManaged { inherit pkgs cfg declarer; };
      envScript = mkEnvScript {
        inherit pkgs;
        inherit (cfg) environment;
      };
      documentTree = mkDocumentTree {
        inherit pkgs;
        inherit (cfg) documents;
      };
      homeTree = mkDocumentTree {
        inherit pkgs;
        documents = cfg.homeFiles;
      };
      ownerFlags = lib.optionalString (owner != null) (
        let
          parts = lib.splitString ":" owner;
        in
        "-o ${lib.head parts} -g ${lib.last parts}"
      );
      managedFlags = lib.optionalString (managedGroup != null) "-g ${managedGroup}";
      inst = "${run}install ${ownerFlags}";
      extensionsDir = "${icebathHome}/profiles/${cfg.extensionsProfile}/extensions";
      installDocuments =
        tree: root: docs:
        lib.concatStringsSep "\n" (
          lib.mapAttrsToList (
            name: _value: "${inst} -m ${modes.document} -D ${lib.escapeShellArg "${tree}/${name}"} ${lib.escapeShellArg "${root}/${name}"}"
          ) docs
        );
    in
    ''
      ${run}mkdir -p ${lib.escapeShellArgs [ icebathHome cfg.workingDirectory ]}
      ${run}install -d -m ${modes.managedDir} ${managedFlags} ${lib.escapeShellArg managedDir}
      ${run}ln -sfn ${managed}/config.yaml ${lib.escapeShellArg "${managedDir}/config.yaml"}
      ${run}ln -sfn ${managed}/managed.json ${lib.escapeShellArg "${managedDir}/managed.json"}
      ${run}${envScript} ${lib.escapeShellArg "${managedDir}/.env"} ${modes.env} ${lib.escapeShellArgs cfg.environmentFiles}
      ${lib.optionalString (managedGroup != null) "${run}chgrp ${managedGroup} ${lib.escapeShellArg "${managedDir}/.env"}"}

      ${installDocuments documentTree cfg.workingDirectory cfg.documents}
      ${installDocuments homeTree icebathHome cfg.homeFiles}

      ${run}mkdir -p ${lib.escapeShellArg extensionsDir}
      for link in ${lib.escapeShellArg extensionsDir}/*; do
        [ -L "$link" ] || continue
        case "$(readlink "$link")" in
          /nix/store/*)
            case " ${lib.concatStringsSep " " (lib.attrNames cfg.extensions)} " in
              *" $(basename "$link") "*) ;;
              *) ${run}rm -f "$link" ;;
            esac
            ;;
        esac
      done
      ${lib.concatStringsSep "\n" (
        lib.mapAttrsToList (
          name: path: "${run}ln -sfn ${path} ${lib.escapeShellArg "${extensionsDir}/${name}"}"
        ) cfg.extensions
      )}
      ${lib.optionalString (owner != null) ''
        ${run}chown ${owner} ${lib.escapeShellArgs [ icebathHome cfg.workingDirectory ]}
        ${run}chown ${owner} ${lib.escapeShellArg "${icebathHome}/profiles"} ${lib.escapeShellArg "${icebathHome}/profiles/${cfg.extensionsProfile}"} ${lib.escapeShellArg extensionsDir}
        ${run}chown -h ${owner} ${lib.escapeShellArg extensionsDir}/* 2>/dev/null || true
      ''}
    '';
in
{
  inherit
    cgroupReaper
    deepConfigType
    declaredSettings
    effectivePackage
    mkManaged
    mkStateScript
    portOf
    pythonAssertion
    sharedOptions
    ;
}
