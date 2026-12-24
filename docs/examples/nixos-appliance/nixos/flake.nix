{
  description = "myapp appliance host";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
    # Pin a release that ships kest.nixosModules.host, e.g. github:deepak-science/kestrel/vX.Y.Z.
    kest.url = "github:deepak-science/kestrel";
  };
  outputs =
    {
      self,
      nixpkgs,
      kest,
    }:
    {
      nixosConfigurations.myapp-vm = nixpkgs.lib.nixosSystem {
        modules = [
          kest.nixosModules.host
          ./configuration.nix
          {
            nixpkgs.hostPlatform = "x86_64-linux";
            # The commit on the system itself: nixos-version --configuration-revision.
            system.configurationRevision = self.rev or self.dirtyRev or null;
          }
        ];
      };
    };
}
