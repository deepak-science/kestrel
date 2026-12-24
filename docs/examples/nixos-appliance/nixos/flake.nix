{
  description = "myapp appliance host";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
    # Pin a release; kest.nixosModules.host ships from v1.8.0.
    kest.url = "github:deepak-science/kestrel/v1.8.0";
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
