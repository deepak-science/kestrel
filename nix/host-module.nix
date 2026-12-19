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
    checks = {
      units = lib.mkOption {
        type = lib.types.listOf lib.types.str;
        default = [ ];
        example = [ "myapp.service" ];
        description = ''
          Units that must already be active when kest-healthy.service starts
          (`Requisite=` and `After=`). The check fails if one isn't, and
          never starts one itself. A unit is only as ready as its own
          readiness signal (`Type=notify`, `ExecStartPost=`).
        '';
      };
      http = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        example = "http://127.0.0.1:8080/health";
        description = "A URL kest-healthy.service polls from the host until it answers 2xx.";
      };
      timeout = lib.mkOption {
        type = lib.types.str;
        default = "2min";
        description = "kest-healthy.service's `TimeoutStartSec=`, a finite systemd time span.";
      };
    };
    confirmTimeout = lib.mkOption {
      type = lib.types.str;
      default = "2min";
      description = ''
        How long, once the checks are done, kest has to confirm a switch
        over a new SSH connection before the host switches back, as a
        finite systemd time span. The revert timer is armed at the switch
        for `kest.checks.timeout` plus this, so both must be finite.
      '';
    };
    rollbackOnFailure = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Switch back to the previous system when the switch or
        kest-healthy.service fails. Leave off on a host whose app makes
        one-way state changes, such as a schema migration on start.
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

    # Read by `kest-activate switch` from the closure it switches to.
    environment.etc."kest/host.json".text = builtins.toJSON {
      inherit (cfg) rollbackOnFailure confirmTimeout;
      checksTimeout = cfg.checks.timeout;
    };

    # Started on the current system before the switch; the host makes units
    # requiredBy it. StopWhenUnneeded lets the next switch start it again.
    systemd.targets.kest-pre-switch = {
      description = "Work before kest switches the system";
      unitConfig.StopWhenUnneeded = true;
    };

    systemd.services.kest-healthy = {
      description = "Checks after kest switches the system";
      requisite = cfg.checks.units;
      after = cfg.checks.units;
      serviceConfig = {
        Type = "oneshot";
        TimeoutStartSec = cfg.checks.timeout;
      };
      script =
        if cfg.checks.http == null then
          "true"
        else
          ''
            while :; do
              code=$(${lib.getExe pkgs.curl} -s -o /dev/null -w '%{http_code}' --max-time 5 ${lib.escapeShellArg cfg.checks.http}) || true
              case "$code" in 2??) exit 0 ;; esac
              sleep 1
            done
          '';
    };
  };
}
