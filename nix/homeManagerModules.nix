# Home Manager module putting the icebath program on the user's PATH and running its server as a user service, under systemd on Linux and
# launchd on macOS. What it declares reaches the program as the administrator's settings of icebath, in a folder ICEBATH_MANAGED_DIR names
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

      inherit (pkgs.stdenv.hostPlatform) isDarwin isLinux;

      # The folder icebath uses on the system when nothing names another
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

      # Variables every process of the service has, and the user's shells
      processEnvironment = {
        ICEBATH_HOME = cfg.icebathHome;
        ICEBATH_MANAGED_DIR = cfg.managedDir;
      };
      unitPath = lib.makeBinPath (
        [
          cfg.package
          pkgs.bash
          pkgs.coreutils
          pkgs.git
        ]
        ++ cfg.extraPackages
      );
      argv = [
        "${cfg.package}/bin/icebath"
        "server"
      ];
    in
    {
      options.programs.icebath = {
        enable = lib.mkEnableOption ''
          the icebath program on the PATH, with ICEBATH_HOME and ICEBATH_MANAGED_DIR of services.icebath in the session, so the app a
          person opens works on the server's folder and its declared settings
        '';

        package = lib.mkOption {
          type = lib.types.package;
          default = cfg.package;
          defaultText = lib.literalExpression "config.services.icebath.package";
          description = "The icebath program put on the PATH, the server's own unless another is named.";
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
            description = "The icebath folder, ICEBATH_HOME: the settings, the profiles and their data.";
          };

          managedDir = lib.mkOption {
            type = lib.types.str;
            default = "${cfg.icebathHome}-managed";
            defaultText = lib.literalExpression ''"''${config.services.icebath.icebathHome}-managed"'';
            description = ''
              The folder of the declared settings, ICEBATH_MANAGED_DIR: config.yaml and managed.json linked from the store, and the .env
              written at each activation, readable by the user alone.
            '';
          };

          service.enable = lib.mkEnableOption "the icebath server as a user service, which serves the chat apps, the jobs and the HTTP API";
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
                    services.icebath.documents needs services.icebath.workingDirectory set, so the files go into a folder you chose.
                  '';
                }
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
                  # The server lets the runs going on finish and stops its services before it ends, then systemd ends what is left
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
                  # The server's own log files are in the icebath folder; these keep what the process says before they open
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
