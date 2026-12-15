# NixOS module for the icebath system service (native or Docker/Podman container).
{ inputs, ... }:
{
  flake.nixosModules.default =
    {
      config,
      lib,
      options,
      pkgs,
      ...
    }:

    let
      cfg = config.services.icebath;
      common = import ./common.nix { inherit lib; };

      icebath = inputs.self.packages.${pkgs.stdenv.hostPlatform.system}.default;

      # Package the service runs, carrying services.icebath.extraPythonPackages.
      package = common.effectivePackage cfg;

      icebathHome = "${cfg.stateDir}/icebath";

      managedDir = "/run/icebath/managed";

      declarer = {
        by = "NixOS";
        settings = "services.icebath.settings";
        environment = "services.icebath.environment";
        apply = "nixos-rebuild switch";
        enable = "services.icebath.enable";
      };

      processEnvironment = {
        ICEBATH_HOME = icebathHome;
        ICEBATH_MANAGED_DIR = managedDir;
      };

      containerName = "icebath";
      containerBin = if cfg.container.backend == "docker" then "${pkgs.docker}/bin/docker" else "${pkgs.podman}/bin/podman";

      # Hash container inputs so changes trigger container recreation.
      containerIdentity = builtins.hashString "sha256" (
        builtins.toJSON {
          schema = 1;
          image = cfg.container.image;
          program = if cfg.container.package then "${package}" else null;
          inherit (cfg.container) extraVolumes extraOptions dockerSocket;
          inherit (cfg) stateDir workingDirectory;
        }
      );
      identityFile = "${cfg.stateDir}/.container-identity";

      hostUserHome = user: config.users.users.${user}.home;
    in
    {
      options.services.icebath =
        common.sharedOptions {
          defaultPackage = icebath;
          defaultPackageText = lib.literalExpression "icebath.packages.\${system}.default";
          defaultWorkingDirectory = "${cfg.stateDir}/workspace";
          defaultWorkingDirectoryText = lib.literalExpression ''"''${config.services.icebath.stateDir}/workspace"'';
        }
        // (
          with lib;
          {
            user = mkOption {
              type = types.str;
              default = "icebath";
              description = "Service system user.";
            };

            group = mkOption {
              type = types.str;
              default = "icebath";
              description = "Service system group for managed settings and shared state.";
            };

            createUser = mkOption {
              type = types.bool;
              default = true;
              description = "Create service system user and group.";
            };

            stateDir = mkOption {
              type = types.str;
              default = "/var/lib/icebath";
              description = "Base state directory (service home, icebath data at stateDir/icebath, and default workspace).";
            };

            openFirewall = mkOption {
              type = types.bool;
              default = false;
              description = "Open the configured listen port in firewall.";
            };

            addToSystemPackages = mkOption {
              type = types.bool;
              default = false;
              description = ''
                Install icebath system-wide and export the service ICEBATH_HOME and ICEBATH_MANAGED_DIR in shell environments.
              '';
            };

            hostUsers = mkOption {
              type = types.listOf types.str;
              default = [ ];
              description = ''
                Host users added to the service group with ~/.config/icebath symlinked to the service data directory
                (backing up any existing directory).
              '';
            };

            container = {
              enable = mkEnableOption "containerized icebath server (Docker or Podman)";

              backend = mkOption {
                type = types.enum [
                  "docker"
                  "podman"
                ];
                default = "docker";
                description = "Container runtime backend.";
              };

              image = mkOption {
                type = types.str;
                default = "ghcr.io/nickheyer/icebath:latest";
                description = "Container image reference to pull and run.";
              };

              package = mkOption {
                type = types.bool;
                default = true;
                description = ''
                  Mount /nix/store read-only and use the Nix-built icebath binary instead of the image's bundled binary.
                '';
              };

              dockerSocket = mkOption {
                type = types.bool;
                default = false;
                description = ''
                  Mount /var/run/docker.sock into the container for Docker-based sandboxes. Grants container-level host control to the service.
                '';
              };

              extraVolumes = mkOption {
                type = types.listOf types.str;
                default = [ ];
                description = "Additional bind mounts in host:container:mode format.";
                example = [ "/home/user/projects:/projects:rw" ];
              };

              extraOptions = mkOption {
                type = types.listOf types.str;
                default = [ ];
                description = "Additional flags passed to container creation.";
              };
            };
          }
        );

      config = lib.mkIf cfg.enable (
        lib.mkMerge [
          (lib.mkIf cfg.createUser {
            users.groups.${cfg.group} = { };
            users.users.${cfg.user} = {
              isSystemUser = true;
              group = cfg.group;
              home = cfg.stateDir;
              createHome = true;
              shell = pkgs.bashInteractive;
            };
          })

          (lib.mkIf (cfg.hostUsers != [ ]) {
            users.users = lib.genAttrs cfg.hostUsers (_user: {
              extraGroups = [ cfg.group ];
            });
          })

          (lib.mkIf cfg.addToSystemPackages {
            environment.systemPackages = [ package ];
            environment.variables = processEnvironment;
          })

          (lib.mkIf cfg.openFirewall {
            networking.firewall.allowedTCPPorts = [ (common.portOf cfg.address) ];
          })

          (lib.mkIf (cfg.extraPackages != [ ]) {
            users.users.${cfg.user}.packages = cfg.extraPackages;
          })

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

            systemd.tmpfiles.rules = [
              "d ${cfg.stateDir} 2770 ${cfg.user} ${cfg.group} - -"
              "d ${icebathHome} 2770 ${cfg.user} ${cfg.group} - -"
              "d ${cfg.workingDirectory} 2770 ${cfg.user} ${cfg.group} - -"
            ];

            system.activationScripts.icebath =
              lib.stringAfter ([ "users" ] ++ lib.optional (config.system.activationScripts ? setupSecrets) "setupSecrets")
                ''
                  ${common.mkStateScript {
                    inherit pkgs cfg icebathHome managedDir declarer;
                    owner = "${cfg.user}:${cfg.group}";
                    managedGroup = cfg.group;
                    modes = {
                      managedDir = "0750";
                      env = "0640";
                      document = "0640";
                    };
                  }}
                  chmod 2770 ${lib.escapeShellArgs [ cfg.stateDir icebathHome cfg.workingDirectory ]}

                  ${lib.concatMapStringsSep "\n" (user: ''
                    home=${lib.escapeShellArg (hostUserHome user)}
                    link="$home/.config/icebath"
                    if [ -e "$link" ] && [ ! -L "$link" ]; then
                      mv "$link" "$link.bak.$(date +%s)"
                    fi
                    install -d -o ${user} "$home/.config"
                    ln -sfn ${lib.escapeShellArg icebathHome} "$link"
                    chown -h ${user}:${cfg.group} "$link"
                  '') cfg.hostUsers}
                '';
          }

          (lib.mkIf (!cfg.container.enable) {
            systemd.services.icebath = {
              description = "icebath server";
              wantedBy = [ "multi-user.target" ];
              after = [ "network-online.target" ];
              wants = [ "network-online.target" ];
              environment = processEnvironment // {
                HOME = cfg.stateDir;
              };
              path = [
                package
                pkgs.bash
                pkgs.coreutils
                pkgs.git
              ]
              ++ cfg.extraPackages;
              # Match the systemd unit settings installed by icebath itself (internal/install/unit_linux.go).
              # Disable start-rate limiting so systemd keeps restarting the server after repeated failures.
              unitConfig.StartLimitIntervalSec = 0;
              serviceConfig = {
                # Notify systemd when ready and send watchdog keepalives (internal/server/systemd.go)
                # so dependent units wait for readiness and hung servers are automatically restarted.
                Type = "notify";
                NotifyAccess = "main";
                WatchdogSec = 120;
                User = cfg.user;
                Group = cfg.group;
                WorkingDirectory = cfg.workingDirectory;
                ExecStart = "${package}/bin/icebath server";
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
                UMask = "0007";
                NoNewPrivileges = true;
                ProtectSystem = "strict";
                ProtectHome = false;
                ReadWritePaths = [
                  cfg.stateDir
                  cfg.workingDirectory
                ];
                PrivateTmp = true;
              };
            };
          })

          (lib.mkIf cfg.container.enable {
            virtualisation.docker.enable = lib.mkDefault (cfg.container.backend == "docker");

            systemd.services.icebath = {
              description = "icebath containerized server";
              wantedBy = [ "multi-user.target" ];
              after = [ "network-online.target" ] ++ lib.optional (cfg.container.backend == "docker") "docker.service";
              wants = [ "network-online.target" ];
              requires = lib.optional (cfg.container.backend == "docker") "docker.service";

              preStart = ''
                ${lib.optionalString cfg.container.package ''
                  ${pkgs.nix}/bin/nix-store --add-root ${cfg.stateDir}/.gc-root --indirect -r ${package} >/dev/null
                ''}
                create=false
                if ! ${containerBin} inspect ${containerName} >/dev/null 2>&1; then
                  create=true
                elif [ ! -f ${identityFile} ] || [ "$(cat ${identityFile})" != "${containerIdentity}" ]; then
                  echo "Container configuration changed; recreating container."
                  ${containerBin} rm -f ${containerName} || true
                  create=true
                fi
                if [ "$create" = true ]; then
                  ${containerBin} pull ${lib.escapeShellArg cfg.container.image}
                  ${containerBin} create \
                    --name ${containerName} \
                    --network=host \
                    --volume /nix/store:/nix/store:ro \
                    --volume ${lib.escapeShellArg "${icebathHome}:/opt/data"} \
                    --volume ${lib.escapeShellArg "${cfg.workingDirectory}:${cfg.workingDirectory}"} \
                    --volume ${lib.escapeShellArg "${managedDir}:${managedDir}:ro"} \
                    ${lib.optionalString cfg.container.dockerSocket "--volume /var/run/docker.sock:/var/run/docker.sock"} \
                    ${lib.concatMapStringsSep " " (v: "--volume ${lib.escapeShellArg v}") cfg.container.extraVolumes} \
                    --env ICEBATH_UID="$(${pkgs.coreutils}/bin/id -u ${cfg.user})" \
                    --env ICEBATH_GID="$(${pkgs.coreutils}/bin/id -g ${cfg.user})" \
                    --env ICEBATH_MANAGED_DIR=${managedDir} \
                    ${lib.optionalString cfg.container.package "--entrypoint ${package}/bin/icebath"} \
                    ${lib.escapeShellArgs cfg.container.extraOptions} \
                    ${lib.escapeShellArg cfg.container.image} \
                    server
                  echo "${containerIdentity}" > ${identityFile}
                fi
              '';

              script = ''
                exec ${containerBin} start -a ${containerName}
              '';

              preStop = ''
                ${containerBin} stop -t 60 ${containerName} || true
              '';

              serviceConfig = {
                Type = "simple";
                Restart = cfg.restart;
                # `start -a` is the main process, so Type stays "simple" and inherits the container's exit status.
                # Always restart on launch.RestartExit without counting it as a failure.
                RestartForceExitStatus = "75";
                SuccessExitStatus = "75";
                # Do not restart when another server already owns this settings folder (install.HeldExit).
                RestartPreventExitStatus = "69";
                RestartSec = cfg.restartSec;
                TimeoutStartSec = 900;
                TimeoutStopSec = 90;
              };
            };
          })
        ]
      );
    };
}
