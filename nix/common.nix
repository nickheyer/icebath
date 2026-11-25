# What the NixOS and Home Manager modules of icebath share: their options, and how what they declare reaches the program. Declared settings
# are the administrator's settings of icebath: a folder holding config.yaml (pinned over every profile's settings), .env (variables over
# every other) and managed.json (who declares them, so a refusal names the option and the command that applies a change), which
# ICEBATH_MANAGED_DIR names. Every setting the module does not declare stays the person's, changed in the app
{ lib }:
let
  inherit (lib) literalExpression mkOption types;

  # Settings as an attribute set, the definitions of every module merged deeply
  deepConfigType = types.mkOptionType {
    name = "icebath-settings";
    description = "icebath settings, an attribute set merged deeply";
    check = builtins.isAttrs;
    merge = _loc: defs: lib.foldl' lib.recursiveUpdate { } (map (d: d.value) defs);
  };

  # Files by their path below a folder, each given as text or as a file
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
        description = "The icebath program the server runs: icebath, icebath-noextras or icebath-core of this flake.";
      };

      workingDirectory = mkOption {
        type = types.str;
        default = defaultWorkingDirectory;
        defaultText = defaultWorkingDirectoryText;
        description = ''
          The folder the server starts in, which the module declares as terminal.cwd, the folder the agent's commands start in.
        '';
      };

      address = mkOption {
        type = types.str;
        default = "127.0.0.1:7433";
        description = ''
          The address and port the server and its HTTP API listen on, declared as server.address. Only this computer reaches an address
          that starts with 127.
        '';
      };

      settings = mkOption {
        type = deepConfigType;
        default = { };
        description = ''
          Settings of icebath the module declares, as an attribute set by their keys, every module's definitions merged deeply. They stand
          over the settings of every profile, so the app shows them locked and says where they are declared; every setting not declared
          here is the person's to change in the app, kept in their own config.yaml as before.
        '';
        example = literalExpression ''
          {
            agent.model = "anthropic/claude-sonnet-4.5";
            approvals.mode = "smart";
          }
        '';
      };

      configFile = mkOption {
        type = types.nullOr types.path;
        default = null;
        description = ''
          A whole config.yaml to declare in place of settings, mcpServers, workingDirectory and address. Every key it holds stands over
          every profile's settings.
        '';
      };

      environment = mkOption {
        type = types.attrsOf types.str;
        default = { };
        description = ''
          Variables that are no secret, which icebath reads over every other variable of every profile. Every user may read the Nix store,
          so keys go in environmentFiles.
        '';
      };

      environmentFiles = mkOption {
        type = types.listOf types.str;
        default = [ ];
        description = ''
          Files of NAME=value lines, such as API keys a secret manager writes, joined at each activation into the .env of the declared
          settings, which only the service's user and group read. A file read later wins over one read before.
        '';
        example = literalExpression ''[ config.sops.secrets."icebath/env".path ]'';
      };

      mcpServers = mkOption {
        type = types.attrsOf deepConfigType;
        default = { };
        description = ''
          MCP servers declared by name, merged into settings as tools.mcp.servers. Each takes the fields of a server of the MCP page:
          command and args (a list, or the words as a shell writes them), env, url, headers, auth, enabled, timeout and the rest.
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
          Files put into workingDirectory at each activation, by their path below it, such as AGENTS.md and notes the agent reads where
          it works.
        '';
        example = literalExpression ''{ "AGENTS.md" = ./AGENTS.md; }'';
      };

      homeFiles = mkOption {
        type = documentsType;
        default = { };
        description = ''
          Files put into the icebath folder at each activation, by their path below it, such as profiles/default/SOUL.md, the identity the
          agent of the default profile starts from.
        '';
        example = literalExpression ''{ "profiles/default/SOUL.md" = "You are the on-call assistant of the infrastructure team."; }'';
      };

      extensions = mkOption {
        type = types.attrsOf types.path;
        default = { };
        description = ''
          Extension folders linked into the extensions folder of the profile named by extensionsProfile, by the name each is installed
          under. A link the module made that is no longer declared goes at the next activation.
        '';
      };

      extensionsProfile = mkOption {
        type = types.str;
        default = "default";
        description = "The profile whose extensions folder the declared extensions are linked into.";
      };

      extraPackages = mkOption {
        type = types.listOf types.package;
        default = [ ];
        description = "More programs on the PATH of the server, which the agent's commands can run.";
      };

      restart = mkOption {
        type = types.str;
        default = "always";
        description = "When systemd starts the server again after it ends, as its Restart= takes. launchd keeps it running when always.";
      };

      restartSec = mkOption {
        type = types.int;
        default = 5;
        description = "Seconds before the server starts again.";
      };
    };

  # A server of mcpServers as tools.mcp.servers keeps it: arguments given as a list written as a shell writes them
  mcpServer =
    server:
    server
    // lib.optionalAttrs (server ? args && builtins.isList server.args) {
      args = lib.escapeShellArgs server.args;
    };

  # Settings the module declares: the working folder and the address, then settings, then the MCP servers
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

  # Port of an address such as 127.0.0.1:7433
  portOf = address: builtins.fromJSON (lib.last (lib.splitString ":" address));

  # The store's part of the declared settings: config.yaml (JSON, which YAML reads) and managed.json, which names who declares them, the
  # options they are declared in and the command that applies a change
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

  # Writes the .env of the declared settings: the variables of environment, then each file of environmentFiles, the file made anew so a
  # variable taken out of them goes too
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
          echo "icebath: environmentFiles names $file, which can't be read" >&2
        fi
      done
      mv -f "$tmp" "$dest"
    '';

  # Files of documents or homeFiles in the store, at their paths below its root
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

  # Shell that puts the declared settings in place at activation: the administrator's folder (the store's config.yaml and managed.json
  # linked, the .env written), the documents, the files of the icebath folder and the extensions. run is the prefix of each command that
  # changes something, owner the user:group the files of the icebath folder belong to, modes the modes of what it writes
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
    deepConfigType
    declaredSettings
    mkManaged
    mkStateScript
    portOf
    sharedOptions
    ;
}
