# Home Manager module for the icebath CLI and user service (systemd on Linux, launchd on macOS).
{ inputs, ... }:
{
  flake.homeManagerModules.default =
    {
      config,
      lib,
      options,
      pkgs,
      ...
    }:

    let
      cfg = config.services.icebath;
      cfgPrograms = config.programs.icebath;
      common = import ./common.nix { inherit lib; };

      icebath = inputs.self.packages.${pkgs.stdenv.hostPlatform.system}.default;

      # Package the service runs, carrying services.icebath.extraPythonPackages.
      package = common.effectivePackage cfg;

      inherit (pkgs.stdenv.hostPlatform) isDarwin isLinux;

      defaultHome =
        if isDarwin then
          "${config.home.homeDirectory}/Library/Application Support/icebath"
        else
          "${config.home.homeDirectory}/.config/icebath";

      declarer = {
        by = "Home Manager";
        settings = "services.icebath.settings";
        environment = "services.icebath.environment";
        apply = "home-manager switch";
        enable = "programs.icebath.enable and services.icebath.enable";
      };

      processEnvironment = {
        ICEBATH_HOME = cfg.icebathHome;
        ICEBATH_MANAGED_DIR = cfg.managedDir;
      };
      unitPath = lib.makeBinPath (
        [
          package
          pkgs.bash
          pkgs.coreutils
          pkgs.git
        ]
        ++ cfg.extraPackages
      );
      argv = [
        "${package}/bin/icebath"
        "server"
      ];
    in
    {
      options.programs.icebath = {
        enable = lib.mkEnableOption ''
          the icebath CLI on PATH with session ICEBATH_HOME and ICEBATH_MANAGED_DIR pointing to services.icebath
        '';

        package = lib.mkOption {
          type = lib.types.package;
          default = package;
          defaultText = lib.literalExpression "config.services.icebath.package";
          description = ''
            icebath package installed on PATH (defaults to services.icebath.package with services.icebath.extraPythonPackages added).
          '';
        };
      };

      options.services.icebath =
        common.sharedOptions {
          defaultPackage = icebath;
          defaultPackageText = lib.literalExpression "icebath.packages.\${system}.default";
          defaultWorkingDirectory = config.home.homeDirectory;
          defaultWorkingDirectoryText = lib.literalExpression "config.home.homeDirectory";
        }
        // {
          icebathHome = lib.mkOption {
            type = lib.types.str;
            default = defaultHome;
            defaultText = lib.literalExpression ''"''${config.home.homeDirectory}/.config/icebath" (on macOS, Library/Application Support/icebath)'';
            description = "Data directory for settings, profiles, and state (ICEBATH_HOME).";
          };

          managedDir = lib.mkOption {
            type = lib.types.str;
            default = "${cfg.icebathHome}-managed";
            defaultText = lib.literalExpression ''"''${config.services.icebath.icebathHome}-managed"'';
            description = ''
              Managed settings directory (ICEBATH_MANAGED_DIR) containing symlinked config.yaml and managed.json,
              plus an activation-generated .env readable only by the user.
            '';
          };

          service.enable = lib.mkEnableOption "icebath server user service";
        };

      config = lib.mkMerge [
        (lib.mkIf cfgPrograms.enable {
          home.packages = [ cfgPrograms.package ];
          home.sessionVariables = processEnvironment;
        })

        (lib.mkIf cfg.enable (
          lib.mkMerge [
            {
              assertions = [
                {
                  assertion = cfg.documents == { } || options.services.icebath.workingDirectory.highestPrio < (lib.mkOptionDefault null).priority;
                  message = ''
                    services.icebath.documents requires services.icebath.workingDirectory to be set explicitly.
                  '';
                }
                (common.pythonAssertion { inherit cfg pkgs; })
              ];

              home.activation.icebath = lib.hm.dag.entryAfter [ "writeBoundary" "linkGeneration" ] (
                common.mkStateScript {
                  inherit pkgs cfg declarer;
                  inherit (cfg) icebathHome managedDir;
                  run = "$DRY_RUN_CMD ";
                  modes = {
                    managedDir = "0700";
                    env = "0600";
                    document = "0600";
                  };
                }
              );
            }

            (lib.mkIf cfgPrograms.enable {
              home.packages = cfg.extraPackages;
            })

            (lib.mkIf (isLinux && cfg.service.enable) {
              systemd.user.services.icebath = {
                Unit = {
                  Description = "icebath server";
                  After = [ "default.target" ];
                };
                Install.WantedBy = [ "default.target" ];
                Service = {
                  Type = "simple";
                  Environment =
                    (lib.mapAttrsToList (k: v: "${k}=${lib.escapeShellArg v}") processEnvironment) ++ [ "PATH=${unitPath}" ];
                  ExecStart = lib.escapeShellArgs argv;
                  WorkingDirectory = cfg.workingDirectory;
                  Restart = cfg.restart;
                  RestartSec = cfg.restartSec;
                  # Allow active runs to drain gracefully before systemd kills remaining processes.
                  KillMode = "mixed";
                  TimeoutStopSec = 90;
                  UMask = "0077";
                  NoNewPrivileges = true;
                  PrivateTmp = true;
                };
              };
            })

            (lib.mkIf (isDarwin && cfg.service.enable) {
              launchd.agents.icebath = {
                enable = true;
                config = {
                  Label = "app.icebath.server";
                  ProgramArguments = argv;
                  EnvironmentVariables = processEnvironment // {
                    PATH = "${unitPath}:/usr/bin:/bin:/usr/sbin:/sbin";
                  };
                  WorkingDirectory = cfg.workingDirectory;
                  RunAtLoad = true;
                  KeepAlive =
                    if cfg.restart == "always" then
                      true
                    else
                      {
                        SuccessfulExit = false;
                        Crashed = true;
                      };
                  ThrottleInterval = cfg.restartSec;
                  # Capture early stdout/stderr before the server opens its own log files.
                  StandardOutPath = "${config.home.homeDirectory}/Library/Logs/icebath.log";
                  StandardErrorPath = "${config.home.homeDirectory}/Library/Logs/icebath.err.log";
                  ProcessType = "Background";
                };
              };
            })
          ]
        ))
      ];
    };
}
