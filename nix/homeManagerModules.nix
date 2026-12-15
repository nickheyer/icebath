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
                # Match the systemd unit settings installed by icebath itself (internal/install/unit_linux.go).
                Unit = {
                  Description = "icebath server";
                  After = [ "default.target" ];
                  # Disable start-rate limiting so systemd keeps restarting the server after repeated failures.
                  StartLimitIntervalSec = 0;
                };
                Install.WantedBy = [ "default.target" ];
                Service = {
                  # Notify systemd when ready and send watchdog keepalives (internal/server/systemd.go)
                  # so dependent units wait for readiness and hung servers are automatically restarted.
                  Type = "notify";
                  NotifyAccess = "main";
                  WatchdogSec = 120;
                  Environment =
                    (lib.mapAttrsToList (k: v: "${k}=${lib.escapeShellArg v}") processEnvironment) ++ [ "PATH=${unitPath}" ];
                  ExecStart = lib.escapeShellArgs argv;
                  WorkingDirectory = cfg.workingDirectory;
                  Restart = cfg.restart;
                  # Always restart on launch.RestartExit (stalled start, stray signal, or /restart) without counting as failure.
                  RestartForceExitStatus = "75";
                  SuccessExitStatus = "75";
                  # Do not restart when another server already owns this settings folder (install.HeldExit).
                  RestartPreventExitStatus = "69";
                  RestartSec = cfg.restartSec;
                  # Allow active runs to drain gracefully before systemd kills remaining processes (install.defaultStop).
                  KillMode = "mixed";
                  TimeoutStopSec = 120;
                  ExecStopPost = common.cgroupReaper;
                  UMask = "0077";
                  NoNewPrivileges = true;
                  PrivateTmp = true;
                };
              };
            })

            (lib.mkIf (isDarwin && cfg.service.enable) (
              let
                outLog = "${config.home.homeDirectory}/Library/Logs/icebath.log";
                errLog = "${config.home.homeDirectory}/Library/Logs/icebath.err.log";
              in
              {
                launchd.agents.icebath = {
                  enable = true;
                  config = {
                    Label = "app.icebath.server";
                    # Launch through the shared osascript wrapper (internal/install/launchd-agent.js) to preserve
                    # macOS Local Network Privacy access, forward stop signals, and map install.HeldExit to exit 0
                    # so KeepAlive does not respawn a server whose settings folder is already owned.
                    ProgramArguments = [
                      "/usr/bin/osascript"
                      "-l"
                      "JavaScript"
                      "-e"
                      (builtins.readFile ../internal/install/launchd-agent.js)
                      "${package}/bin/icebath"
                      outLog
                      errLog
                      # Exit code indicating another server owns this settings folder (install.HeldExit).
                      "69"
                    ];
                    EnvironmentVariables = processEnvironment // {
                      PATH = "${unitPath}:/usr/bin:/bin:/usr/sbin:/sbin";
                    };
                    WorkingDirectory = cfg.workingDirectory;
                    RunAtLoad = true;
                    # Any restart policy other than "no" restarts after crashes or non-zero exits (excluding exit 0).
                    KeepAlive =
                      if cfg.restart == "no" then
                        false
                      else
                        {
                          SuccessfulExit = false;
                          Crashed = true;
                        };
                    # Enforce launchd's 30-second minimum throttle interval to avoid tight crash loops.
                    ThrottleInterval = lib.max 30 cfg.restartSec;
                    # Maximum stop timeout launchd allows for user agents (install.agentExitMost).
                    ExitTimeOut = 60;
                    # Capture early stdout/stderr before the server opens its own log files.
                    StandardOutPath = outLog;
                    StandardErrorPath = errLog;
                    ProcessType = "Background";
                  };
                };
              }
            ))
          ]
        ))
      ];
    };
}
