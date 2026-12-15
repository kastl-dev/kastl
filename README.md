<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/kastl-lockup-slogan-color-on-dark.svg">
    <img alt="kastl: Kastl zua – Ruah is" src="docs/kastl-lockup-slogan-color.svg" height="64">
  </picture>
</h1>

*Kastl zua – Ruah is*: Austrian dialect for “box closed – peace and quiet”.

Per-project development VMs based on [Cloud Hypervisor](https://www.cloudhypervisor.org/), rootless.
The repository lives in the VM as a git copy; what is done there comes back to the host only
through `git fetch` and a review before the merge.

**[kastl.dev](https://kastl.dev)** · [User guide](docs/guide.md) ·
[Architecture](docs/architecture.md) · [Contributing](CLAUDE.md) (security model in full,
conventions)

## Install

Linux on x86_64 with KVM. Download `kastl`, `SHA256SUMS` and `SHA256SUMS.sig` from the
[latest release](https://github.com/kastl-dev/kastl/releases/latest), then verify the release
signature (SSH key `SHA256:p4h61dytz4gZ13wKtlb2h5eCefpq2KPhXQH5ellJLJs`, also in
[release-signers](release-signers)) and the checksums:

```sh
echo 'kastl-release ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBujRfshC2pp2xHseOMsJYuCVeag3UPwISUob9e84JbM' > kastl-signers
ssh-keygen -Y verify -f kastl-signers -I kastl-release -n file -s SHA256SUMS.sig < SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS
sudo install -m 0755 kastl /usr/local/bin/kastl
kastl setup                  # once: include the kastl hosts in ~/.ssh/config
```

Install it root-owned: `sudo kastl gpu setup` ([GPU passthrough](docs/guide.md#host-setup)) runs
only such a `kastl`, one your user can replace would get root with the next `sudo`.
cloud-hypervisor, the guest kernel and `e2fsck` are embedded in `kastl`; the GPU bundle is
downloaded on the first start of a VM with a GPU.

## Requirements

- `/dev/kvm` (user in group `kvm`), kernel 5.11 or newer
- `podman`, `mkfs.ext4` (e2fsprogs), `unshare`, `mount` (util-linux), `find`, `ssh`, `git`
- with `network.internet: true`: a recent `passt` (provides `pasta` too; `passt --help` must list
  `--dns-host`), nftables support in the kernel
- with mounts (also `kastl mount`): `virtiofsd`

`kastl build` and `kastl start` check these and report everything missing at once.

## Quick start

In a Git repository with at least one commit:

```sh
mkdir .kastl
cat > .kastl/config.yaml <<'EOF'
name: myproj
EOF
cat > .kastl/Containerfile <<'EOF'
FROM docker.io/library/alpine:3.24
RUN apk add --no-cache openssh-server git \
    && adduser -D -s /bin/sh dev
USER dev
EOF
kastl start                  # build the image, boot the VM, copy the repository
kastl shell                  # work in the VM (or: kastl zed, kastl claude)
kastl merge                  # review the VM's commits, then fast-forward
```

All options: [.kastl/config.sample.yaml](.kastl/config.sample.yaml); local overrides (per VM, with
credentials and host ports): [.kastl/override.sample.yaml](.kastl/override.sample.yaml).

## Commands

Commands use the project of the current directory; `--vm <id>` selects any VM (see `kastl list`).

```sh
# Lifecycle
kastl start                  # build if needed, boot, copy the repository
kastl stop | restart [--rebuild] | status
kastl build                  # rebuild the root disk from the Containerfile
kastl destroy [--recreate]   # delete the VM (alias rm); VM commits are backed up first
kastl prune [--dry-run]      # remove VMs whose project is gone, unused images and bundles

# Access
kastl shell [name]           # login shell in the VM repository
kastl exec -- <cmd>          # run a command there
kastl cp <path>... <dest>    # copy host files into the VM (relative: to the repository)
kastl mount [path] [-n name] # mount a host folder read-only at /mnt/host/<name> until stop
kastl unmount <name> [-f]    # remove it again (without a path, mount lists them)
kastl zed                    # open it in Zed over SSH
kastl claude [-- args]       # Claude Code in a tmux session that survives disconnects
kastl ssh-config             # SSH config of the VM

# Repository
kastl push [--force] [branch...]  # host commits (and tags) into the VM; --force recreates it
kastl push --switch [branch] # … and check the branch out in the VM (clean, merged VM branch only)
kastl fetch                  # VM commits into vm/<branch>, lists new ones on every branch
kastl log | diff [branch]    # review what exists only in the VM
kastl merge [branch]         # review UI (space: seen, A: all seen, m: merge), fast-forward
kastl merge --plain [-y]     # text summary instead of the UI
kastl backups [show|restore|prune]  # VM commits saved by push --force and destroy

# Overview and setup
kastl ui [--host <host>]     # TUI of all VMs (also plain 'kastl'); ? lists the keys
kastl list                   # all VMs (alias ls)
kastl config show | edit     # effective config, host-local override
kastl remote add <host>      # reach the VMs of another computer as <vm>.<host>
kastl gpu list | fetch       # NVIDIA GPUs of the host, GPU bundle
sudo kastl gpu setup <addr>  # once per GPU: reserve it for VMs (--undo gives it back)
kastl version
```

## Security model

- The VM and everything from it is untrusted: commits, branch names, and `.kastl/config.yaml`
  itself (it comes back with `kastl fetch`). The config cannot run host commands, read host
  variables or reach host paths outside the project.
- The VM holds no credentials and never pushes; its hooks and git config never run on the host.
  API tokens, container registry logins and your Claude login stay on the host: the VM only gets
  placeholders, which kastl replaces with the secret on the way out
  ([credentials](docs/guide.md#credentials)).
- `kastl merge` marks files that run on the host (build files, scripts, CI, `.kastl/` …) with ⚠
  and locks the merge until they were reviewed.
- The VM reaches the internet only, never the LAN, VPNs or the host
  ([exceptions](docs/guide.md#exceptions)), or [only the hosts you list](docs/guide.md#only-some-hosts).
  SSH and forwarded ports use vsock, not the network.
- Host-only settings (resources, secrets, extra mounts, GPUs) live in a
  [local override](docs/guide.md#local-override) no commit can change.
- Mounts are read-only by default; a writable mount must not contain a git repository.
  `kastl mount` adds read-only mounts from the host only, never stored, gone when the VM stops.

## Build from source

Needs `task`, `go`, `git`, `podman`, `curl`, `gpg`, `xz`. The first build downloads the pinned
kernel and e2fsprogs tarballs from kernel.org (~160 MB; checked against their SHA256 pins, GPG
signatures and release commits) and the NVIDIA driver (~550 MB, for the GPU bundle) into `build/`.

```sh
task build                   # kernel + cloud-hypervisor in pinned containers, then bin/kastl
task test                    # Go tests, embedded assets, end-to-end tests with real VMs
task third-party:pin         # after bumping the kernel or e2fsprogs: verify, print SHA256 pins
task third-party:vendor      # after bumping cloud-hypervisor in third_party/Taskfile.yml

sudo install -m 0755 bin/kastl /usr/local/bin/kastl
sudo install -D -m 0644 -t /usr/lib/kastl/gpu bin/kastl-gpu-*.img   # for GPU passthrough
```

A self-built `kastl` has no release to download the GPU bundle from: install the bundle of the
same build with it.

## License

Copyright (C) 2026 Roland Singer

kastl is free software: you can redistribute it and/or modify it under the terms of the GNU General
Public License version 3 as published by the Free Software Foundation. See [LICENSE](LICENSE) for
the full text.
