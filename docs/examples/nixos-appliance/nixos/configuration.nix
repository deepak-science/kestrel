# myapp-vm: a VM that runs one app. The app here is a placeholder static file
# server; swap in the real service and keep the kest settings around it.
{
  modulesPath,
  pkgs,
  ...
}:
{
  imports = [ (modulesPath + "/profiles/qemu-guest.nix") ];

  boot.loader.grub.device = "/dev/vda";
  fileSystems."/" = {
    device = "/dev/disk/by-label/nixos";
    fsType = "ext4";
  };
  networking.hostName = "myapp-vm";
  system.stateVersion = "26.11";

  # Key-only SSH. kest connects as kest.user (default "kest"), which the host
  # module creates, gives a sudo rule and makes a Nix trusted user.
  services.openssh = {
    enable = true;
    settings = {
      PasswordAuthentication = false;
      KbdInteractiveAuthentication = false;
      PermitRootLogin = "no";
    };
  };
  users.users.kest.openssh.authorizedKeys.keys = [
    "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample kest-deploy"
  ];

  # kest diff copies closures to the host; gc collects the ones never deployed.
  # Old generations go too, which limits how far --rollback can reach.
  nix.gc = {
    automatic = true;
    options = "--delete-older-than 30d";
  };

  kest = {
    # Requisite= and After= on kest-healthy.service: myapp must already be active.
    checks.units = [ "myapp.service" ];
    # myapp is Type=simple, so "active" only means it started; the HTTP check
    # is what tells it is serving.
    checks.http = "http://127.0.0.1:8080/";
    checks.timeout = "2min";
    confirmTimeout = "2min";
    # myapp's data has no schema to migrate, so a failed check can switch back.
    # Leave this false for an app that migrates its state on start.
    rollbackOnFailure = true;
  };

  systemd.tmpfiles.rules = [
    "d /var/lib/myapp 0755 myapp myapp -"
    "d /var/lib/myapp-secrets 0700 root root -"
    "d /var/backup/myapp 0700 root root -"
  ];

  users.users.myapp = {
    isSystemUser = true;
    group = "myapp";
  };
  users.groups.myapp = { };

  systemd.services.myapp = {
    description = "myapp";
    wantedBy = [ "multi-user.target" ];
    after = [ "network.target" ];
    serviceConfig = {
      Type = "simple";
      User = "myapp";
      # Written by scripts/myapp-secrets.sh before the switch; root-only.
      EnvironmentFile = "/var/lib/myapp-secrets/env";
      ExecStart = "${pkgs.python3}/bin/python3 -m http.server 8080 --directory /var/lib/myapp";
      Restart = "on-failure";
    };
  };
  # The cluster's ingress reaches myapp here.
  networking.firewall.allowedTCPPorts = [ 8080 ];

  # Runs on the current system before every switch; a failure stops the
  # deploy before anything changes. kest never restores it: after a bad
  # deploy, --rollback the system and restore from here by hand.
  systemd.services.myapp-pre-switch-backup = {
    requiredBy = [ "kest-pre-switch.target" ];
    before = [ "kest-pre-switch.target" ];
    path = [
      pkgs.coreutils
      pkgs.findutils
      pkgs.gnutar
      pkgs.gzip
    ];
    serviceConfig.Type = "oneshot";
    script = ''
      tar -C /var/lib/myapp -czf "/var/backup/myapp/pre-switch-$(date -u +%Y%m%dT%H%M%SZ).tar.gz" .
      ls -1t /var/backup/myapp/pre-switch-*.tar.gz | tail -n +6 | xargs -r rm --
    '';
  };
}
