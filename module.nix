# NixOS module: services.chit-host runs chit host for one user, so that the
# chit hub can run that user's agents on this machine. The hub itself is a
# Cloudflare Worker (see hub/) and isn't part of NixOS.
self:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.chit-host;
  home = config.users.users.${cfg.user}.home;
  # Non-secret settings; the hub and token come from the environment.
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
    hub = lib.mkOption {
      type = lib.types.str;
      example = "https://chit.example.com";
      description = "The hub's URL.";
    };
    tokenFile = lib.mkOption {
      type = lib.types.str;
      example = "/run/secrets/chit-host-token";
      description = ''
        A file that holds this machine's token, from the hub's web app
        (Machines, +). It must be readable by the user; a sops-nix secret with
        owner set to the user works.
      '';
    };
    accessEnvironmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/chit-access.env";
      description = ''
        If the hub is behind Cloudflare Access, an environment file that sets
        CHIT_ACCESS_CLIENT_ID and CHIT_ACCESS_CLIENT_SECRET for a service token.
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
        CHIT_HUB = cfg.hub;
        CHIT_HOST_TOKEN_FILE = cfg.tokenFile;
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
        ExecStart = "${lib.getExe cfg.package} host --config ${configFile}";
        EnvironmentFile = lib.optional (cfg.accessEnvironmentFile != null) cfg.accessEnvironmentFile;
        Restart = "always";
        RestartSec = 5;
        # Let agents finish writing before they're stopped.
        KillMode = "mixed";
        TimeoutStopSec = 30;
      };
    };
  };
}
