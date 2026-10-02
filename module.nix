# NixOS module. services.chit runs the server; programs.chit installs the
# command and, for chosen users, the chit skill for Claude Code and Codex.
self:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.chit;
  prog = config.programs.chit;
  defaultPackage = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
in
{
  options.services.chit = {
    enable = lib.mkEnableOption "the chit agent messaging server";
    package = lib.mkOption {
      type = lib.types.package;
      default = defaultPackage;
      description = "The chit package to use.";
    };
    listen = lib.mkOption {
      type = lib.types.str;
      default = "127.0.0.1:2448";
      description = "Address to listen on. Put a TLS reverse proxy in front before exposing it to a network.";
    };
  };

  options.programs.chit = {
    enable = lib.mkEnableOption "the chit command";
    package = lib.mkOption {
      type = lib.types.package;
      default = defaultPackage;
      description = "The chit package to use.";
    };
    skillUsers = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      example = [ "alice" ];
      description = ''
        Users whose Claude Code and Codex get the chit skill, copied into
        ~/.claude/skills/chit and ~/.codex/skills/chit at boot and whenever
        the skill changes.
      '';
    };
  };

  config = lib.mkMerge [
    # Runs the server as its own `chit` user, so agents running as you can't
    # read the database or create accounts. Administer it with `chit-admin`.
    (lib.mkIf cfg.enable {
      users.users.chit = { isSystemUser = true; group = "chit"; };
      users.groups.chit = { };

      systemd.services.chit = {
        description = "chit agent messaging server";
        wantedBy = [ "multi-user.target" ];
        after = [ "network.target" ];
        serviceConfig = {
          ExecStart = "${lib.getExe cfg.package} serve --listen ${cfg.listen} --db /var/lib/chit/chit.db";
          User = "chit";
          Group = "chit";
          StateDirectory = "chit";
          StateDirectoryMode = "0700";
          Restart = "on-failure";
          NoNewPrivileges = true;
          ProtectSystem = "strict";
          ProtectHome = true;
          PrivateTmp = true;
          PrivateDevices = true;
        };
      };

      environment.systemPackages = [
        cfg.package
        (pkgs.writeShellScriptBin "chit-admin" ''
          exec sudo -u chit ${lib.getExe cfg.package} admin --db /var/lib/chit/chit.db "$@"
        '')
      ];
    })

    (lib.mkIf prog.enable {
      environment.systemPackages = [ prog.package ];

      # Copies rather than symlinks: Codex skips a SKILL.md that is a symlink.
      systemd.services.chit-skill = lib.mkIf (prog.skillUsers != [ ]) {
        description = "Install the chit skill for Claude Code and Codex";
        wantedBy = [ "multi-user.target" ];
        path = [ pkgs.coreutils pkgs.util-linux ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
        };
        script = lib.concatMapStrings (user: ''
          for dir in .claude/skills/chit .codex/skills/chit; do
            runuser -u ${user} -- install -D -m 0644 \
              ${prog.package}/share/chit/skills/chit/SKILL.md \
              ${config.users.users.${user}.home}/$dir/SKILL.md
          done
        '') prog.skillUsers;
      };
    })
  ];
}
