# Example: a NixOS appliance deployed with `kest deploy`

A single-use appliance: one NixOS VM that runs one app (`myapp`), deployed as
a `nixos:` deploy, plus the route into it from a cluster's ingress as a
manifest deploy. The VM shell (its disk, memory, network) would be a terraform
root beside these; it isn't shown. The guide is
[NixOS appliance hosts](../../deploy.md#nixos-appliance-hosts) in deploy.md.

```
docs/examples/nixos-appliance/
├── .kestconfig                    # host: target, nixos: deploy, manifest route
├── .gitignore                     # .kest/, where kest diff --save writes
├── nixos/
│   ├── flake.nix                  # nixosConfigurations.myapp-vm, importing kest.nixosModules.host
│   └── configuration.nix          # the app, kest.checks.*, a pre-switch backup unit
├── scripts/myapp-secrets.sh       # deploy script: out-of-band secret, before the switch
└── k8s-manifests/myapp-route/     # selector-less Service + EndpointSlice + Ingress
```

The CI side is [`../ci/github-nixos-saved-diff.yml`](../ci/github-nixos-saved-diff.yml):
`kestci diff --save` in one job, `kestci deploy --saved` in another after an
approval.

## What the host's config declares

- `kest.nixosModules.host`: the `kest` deploy user, its sudo rule and Nix
  trust, and `kest-activate` in the system.
- `kest.checks.units = [ "myapp.service" ]` and `kest.checks.http`:
  `kest-healthy.service` passes once `myapp` is active and its URL answers
  2xx. `myapp` is `Type=simple`, so the HTTP check is the one that means it
  is serving.
- `kest.rollbackOnFailure = true`, since the placeholder app migrates
  nothing. Leave it `false` (the default) for an app that changes its data's
  schema on start.
- `myapp-pre-switch-backup`, a oneshot `requiredBy` `kest-pre-switch.target`:
  a tarball of `/var/lib/myapp` before every switch, the newest five kept.
- `system.configurationRevision`, set in `flake.nix` from the flake's commit.

The placeholder app serves `/var/lib/myapp` over HTTP on port 8080. Replace
`systemd.services.myapp` with the real app and keep the rest.

## Placeholders to replace

| Placeholder | Where | What it stands for |
|---|---|---|
| `myapp-vm` | `.kestconfig` `host:` | an SSH destination for the host; a `~/.ssh/config` `Host` with `User kest` |
| `ssh-ed25519 AAAA… kest-deploy` | `configuration.nix` | the public key kest connects with |
| `192.0.2.10` | `10-service.yaml` | the VM's address, as the cluster reaches it |
| `myapp.example.com` | `20-ingress.yaml` | the app's hostname |
| `my-cluster`, `111122223333` | `.kestconfig` | a kube context and an AWS account |
| `/myapp/env` | `myapp-secrets.sh` | the parameter holding the app's environment file |
| `boot.loader`, `fileSystems` | `configuration.nix` | the VM's disk layout |

```
# ~/.ssh/config
Host myapp-vm
  HostName 192.0.2.10
  User kest
```

## Bring a host up

The host has to import `kest.nixosModules.host` before kest can deploy it.

```sh
cd docs/examples/nixos-appliance
nix flake lock ./nixos             # commit nixos/flake.lock

# A new VM: build its first disk image from the same flake, and let the
# terraform root create the VM from it.
# An existing NixOS host: one switch by hand that adds the import, as a
# user that can already sudo there (the kest user doesn't exist yet).
nixos-rebuild switch --flake ./nixos#myapp-vm --target-host admin@myapp-vm --sudo

kest doctor                        # SSH, Nix trust, kest-activate, record owner, flake
```

## Deploy

```sh
kest diff myapp                    # build, copy, dry-activate, closure diff
kest deploy myapp --confirm        # diff, ask, switch to the path the diff built
kest deploy myapp-route            # the Service, EndpointSlice and Ingress
kest deploy --changed              # whichever of the two changed

kest drift                         # CLEAN, CLEAN (reboot pending) or DRIFT
kest status --records              # last deploy, read from the host's record
kest versions myapp                # NixOS release and nixpkgs revision: running vs evaluated
kest deploy myapp --rollback       # the previous generation; data stays as it is
```

A local deploy goes through the guards (CI-only, clean worktree, default
branch); pass `--force` to try the example from a laptop.

## Checked in kest's own CI

`go test ./internal/config` loads this `.kestconfig` with kest's validator,
and the `example-appliance` flake check evaluates `nixosConfigurations.myapp-vm`
against kest's host module, without building it. Neither runs a deploy.
