# NixOS module: services.chit-host runs chit host for one user, so that the
# chit hub can run that user's agents on this machine. The hub itself is a
# Cloudflare Worker (see hub/) and isn't part of NixOS.
self:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.chit-host;
  home = config.users.users.${cfg.user}.home;
  # Non-secret settings; the hub and the credentials come from the join code.
  configFile = pkgs.writeText "chit-host.json" (builtins.toJSON {
    roots = if cfg.roots == [ ] then [ home ] else cfg.roots;
    idle_timeout = cfg.idleTimeout;
  });
in
{
  options.services.chit-host = {
    enable = lib.mkEnableOption "chit host, which runs this machine's agents for a chit hub";
    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      description = "The chit package to use.";
    };
    user = lib.mkOption {
      type = lib.types.str;
      example = "alice";
      description = ''
        The user whose agents this runs. Agents use this user's home, Claude Code
        login and ~/.claude, so log in to Claude Code as this user first.
      '';
    };
    joinCodeFile = lib.mkOption {
      type = lib.types.str;
      example = "/run/secrets/chit-join-code";
      description = ''
        A file that holds this machine's join code, from the hub's web app
        (Machines, +). It has the hub's address and the machine's credentials,
        so it must be readable by the user and nobody else; a sops-nix secret
        owned by the user works. chit reads it each time it starts and never
        writes it: after rotating the machine's tokens, put the new code here.
      '';
    };
    roots = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      example = [ "/home/alice/projects" ];
      description = "Folders that agents may run in. Empty means the user's home.";
    };
    idleTimeout = lib.mkOption {
      type = lib.types.str;
      default = "30m";
      description = ''
        How long an idle agent's process keeps running before it's stopped; its
        next message resumes it. An agent with background tasks still running
        isn't idle. "0" never stops it.
      '';
    };
    autoUpdate = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Keep the host on the hub's release: when the hub runs a newer chit and
        the agents are idle, the host builds it with Nix (from
        github:adamtopaz/chit) and runs it in its own place. The build is kept
        in the user's ~/.local/state/chit, so a restart starts on it.
      '';
    };
    path = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      example = lib.literalExpression "[ pkgs.claude-code pkgs.git ]";
      description = ''
        Packages on the agents' PATH. The user's profiles and the system's
        packages are on it too.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    environment.systemPackages = [ cfg.package ];

    systemd.services.chit-host = {
      description = "chit host for ${cfg.user}";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      environment = {
        CHIT_JOIN_FILE = cfg.joinCodeFile;
        HOME = home;
        # Agents run commands, so give them roughly the user's own PATH.
        PATH = lib.mkForce (lib.concatStringsSep ":" [
          (lib.makeBinPath cfg.path)
          "/etc/profiles/per-user/${cfg.user}/bin"
          "${home}/.nix-profile/bin"
          "/run/wrappers/bin"
          "/run/current-system/sw/bin"
        ]);
      };
      serviceConfig = {
        User = cfg.user;
        WorkingDirectory = home;
        ExecStart = "${lib.getExe cfg.package} host --config ${configFile}" + lib.optionalString cfg.autoUpdate " --auto-update";
        Restart = "always";
        RestartSec = 5;
        # Let agents finish writing before they're stopped.
        KillMode = "mixed";
        TimeoutStopSec = 30;
      };
    };
  };
}
