# NixOS module running the icebath server as a system service, or in the icebath image under Docker or Podman. What it declares reaches the
# program as the administrator's settings of icebath, in a folder ICEBATH_MANAGED_DIR names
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

      # The icebath folder of the service: its settings, profiles and data
      icebathHome = "${cfg.stateDir}/icebath";

      # The administrator's folder of icebath this module writes at each activation
      managedDir = "/run/icebath/managed";

      declarer = {
        by = "NixOS";
        settings = "services.icebath.settings";
        environment = "services.icebath.environment";
        apply = "nixos-rebuild switch";
        enable = "services.icebath.enable";
      };

      # Variables every process of the service has, and every shell when addToSystemPackages is on
      processEnvironment = {
        ICEBATH_HOME = icebathHome;
        ICEBATH_MANAGED_DIR = managedDir;
      };

      containerName = "icebath";
      containerBin = if cfg.container.backend == "docker" then "${pkgs.docker}/bin/docker" else "${pkgs.podman}/bin/podman";

      # What the container is made from: when it changes, the container is made anew
      containerIdentity = builtins.hashString "sha256" (
        builtins.toJSON {
          schema = 1;
          image = cfg.container.image;
          program = if cfg.container.package then "${cfg.package}" else null;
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
              description = "The user the server runs as.";
            };

            group = mkOption {
              type = types.str;
              default = "icebath";
              description = "The group the server runs as, which reads the declared settings and shares its folder with hostUsers.";
            };

            createUser = mkOption {
              type = types.bool;
              default = true;
              description = "Make the user and the group.";
            };

            stateDir = mkOption {
              type = types.str;
              default = "/var/lib/icebath";
              description = "The folder of the service: its home, the icebath folder (stateDir/icebath) and the working folder.";
            };

            openFirewall = mkOption {
              type = types.bool;
              default = false;
              description = "Open the port of address in the firewall, for an address other computers reach.";
            };

            addToSystemPackages = mkOption {
              type = types.bool;
              default = false;
              description = ''
                Put the icebath program on every user's PATH, with ICEBATH_HOME and ICEBATH_MANAGED_DIR of the service in every shell,
                so the app a person opens works on the service's folder and its declared settings.
              '';
            };

            hostUsers = mkOption {
              type = types.listOf types.str;
              default = [ ];
              description = ''
                Users who share the service's icebath folder: they join its group, and their ~/.config/icebath is a link to it (a folder
                of theirs there is kept beside it as ~/.config/icebath.bak.<time>).
              '';
            };

            container = {
              enable = mkEnableOption "the server in a container of the icebath image, under Docker or Podman";

              backend = mkOption {
                type = types.enum [
                  "docker"
                  "podman"
                ];
                default = "docker";
                description = "The program that runs the container.";
              };

              image = mkOption {
                type = types.str;
                default = "ghcr.io/nickheyer/icebath:latest";
                description = "The image the container is made from, pulled by the container program.";
              };

              package = mkOption {
                type = types.bool;
                default = true;
                description = ''
                  Run the module's package from the Nix store inside the image (the store mounted read-only), rather than the program the
                  image carries, so the container runs the icebath this flake pins.
                '';
              };

              dockerSocket = mkOption {
                type = types.bool;
                default = false;
                description = ''
                  Mount the Docker socket into the container, for the Docker terminal, whose sandboxes then run on this computer's Docker.
                  Whoever reaches the socket controls every container here.
                '';
              };

              extraVolumes = mkOption {
                type = types.listOf types.str;
                default = [ ];
                description = "More mounts of the container, as host:container:mode.";
                example = [ "/home/user/projects:/projects:rw" ];
              };

              extraOptions = mkOption {
                type = types.listOf types.str;
                default = [ ];
                description = "More flags of the run of the container.";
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
            environment.systemPackages = [ cfg.package ];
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
                  services.icebath.documents needs services.icebath.workingDirectory set, so the files go into a folder you chose.
                '';
              }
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
                cfg.package
                pkgs.bash
                pkgs.coreutils
                pkgs.git
              ]
              ++ cfg.extraPackages;
              serviceConfig = {
                Type = "simple";
                User = cfg.user;
                Group = cfg.group;
                WorkingDirectory = cfg.workingDirectory;
                ExecStart = "${cfg.package}/bin/icebath server";
                Restart = cfg.restart;
                RestartSec = cfg.restartSec;
                # The server lets the runs going on finish and stops its services before it ends, then systemd ends what is left
                KillMode = "mixed";
                TimeoutStopSec = 90;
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
              description = "icebath server, in a container of the icebath image";
              wantedBy = [ "multi-user.target" ];
              after = [ "network-online.target" ] ++ lib.optional (cfg.container.backend == "docker") "docker.service";
              wants = [ "network-online.target" ];
              requires = lib.optional (cfg.container.backend == "docker") "docker.service";

              preStart = ''
                ${lib.optionalString cfg.container.package ''
                  ${pkgs.nix}/bin/nix-store --add-root ${cfg.stateDir}/.gc-root --indirect -r ${cfg.package} >/dev/null
                ''}
                create=false
                if ! ${containerBin} inspect ${containerName} >/dev/null 2>&1; then
                  create=true
                elif [ ! -f ${identityFile} ] || [ "$(cat ${identityFile})" != "${containerIdentity}" ]; then
                  echo "The settings of the container changed, so it is made anew."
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
                    ${lib.optionalString cfg.container.package "--entrypoint ${cfg.package}/bin/icebath"} \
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
