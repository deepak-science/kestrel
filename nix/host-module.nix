# kest.nixosModules.host: what a host needs before kest can deploy it.
# `packages` is the flake's packages output, keyed by system.
{ packages }:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.kest;
  # One list for both, so a host on sudo-rs (which turns security.sudo off) keeps the rule.
  sudoRules = [
    {
      users = [ cfg.user ];
      commands = [
        {
          command = "/run/current-system/sw/bin/systemd-run";
          options = [ "NOPASSWD" ];
        }
        {
          command = "/run/current-system/sw/bin/kest-activate";
          options = [ "NOPASSWD" ];
        }
      ];
    }
  ];
in
{
  options.kest = {
    package = lib.mkOption {
      type = lib.types.package;
      default = packages.${pkgs.stdenv.hostPlatform.system}.kest-activate;
      defaultText = lib.literalMD "kest's `kest-activate` for the host's system";
      description = "The kest-activate package installed in the system closure.";
    };
    user = lib.mkOption {
      type = lib.types.str;
      default = "kest";
      description = "The user kest connects as over SSH.";
    };
    createUser = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Create `kest.user` as a system user. Set to false to use a user the
        host's config already declares.
      '';
    };
  };

  config = {
    environment.systemPackages = [ cfg.package ];

    users.users = lib.mkIf cfg.createUser {
      ${cfg.user} = {
        isSystemUser = true;
        group = cfg.user;
        # A system user's default shell is nologin, which would refuse SSH.
        useDefaultShell = true;
      };
    };
    users.groups = lib.mkIf cfg.createUser { ${cfg.user} = { }; };

    # `nix copy --to ssh-ng://` needs the SSH user trusted by the daemon.
    nix.settings.trusted-users = [ cfg.user ];

    # The switch runs kest-activate as root in a transient unit, and confirm and
    # record run it as root over SSH.
    security.sudo.extraRules = sudoRules;
    security.sudo-rs.extraRules = sudoRules;

    systemd.tmpfiles.rules = [
      "d /var/lib/kest 0755 root root -"
      "d /nix/var/nix/gcroots/kest 0755 root root -"
    ];
  };
}
