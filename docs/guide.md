# kastl user guide

The details behind the commands in the [README](../README.md). How kastl works inside is in
[architecture.md](architecture.md).

## Projects

A project needs `.kastl/config.yaml` and a Containerfile; all options are in
[.kastl/config.sample.yaml](../.kastl/config.sample.yaml). The image must contain `openssh-server`
and `git`, and `git-lfs` if the repository uses Git LFS (kastl installs its own `git-lfs-transfer`
server and `e2fsck`). For rootless podman in the VM, install `podman` with `newuidmap`/`newgidmap`
(Alpine: `shadow-uidmap`); kastl assigns the subordinate IDs of the login user if the image has
none.

The project must be a Git repository with a checked out branch that has at least one commit
(`git init && git add -A && git commit -m Initial` in a new project): `kastl start` copies that
branch into the VM and refuses to boot otherwise. Uncommitted changes stay on the host.

Each project folder gets its own VM. Several clones of the same repository (same `name`) get the
VM IDs `name`, `name-2`, … (see `kastl list`), each with its own data disk and SSH port.

The image build never sees the host repository: every `.git` in the build context is hidden (also
from `RUN --mount`), so build steps cannot run `git describe` or read submodule metadata, and mount
points inside the context appear empty. The context and the Containerfile must not lie in a
writable mount.

`/home` lives on the data disk, which is initialized from the image's `/home` on the first start
only. Later changes to `/home` in the Containerfile (dotfiles, tools installed into `~/.local`, …)
do not reach an existing VM: `kastl start` and `kastl status` warn when the image's `/home` differs
from the one the data disk was created with. Install tools system-wide, or start over with
`kastl destroy --recreate` (VM commits are backed up, everything else in the VM is lost).

The config is part of the repository and therefore comes back from the VM: it is treated as
untrusted. It cannot run host commands, substitute host variables or reference host paths outside
the project folder. Settings only the host may make go into the [local override](#local-override).

## Selecting a VM

Commands work on the project containing the current directory (also from subdirectories). From
anywhere else, select the VM by its ID (see `kastl list`) with `--vm`/`-v`, before or after the
command; the VM must have been started in its project once:

```sh
kastl --vm myproj status
kastl fetch -v myproj
kastl exec -v myproj -- go test ./...
```

## Pushing host commits

`kastl push [branch...]` pushes host commits into the VM (default: the current branch), with the
host tags on those branches; a tag the VM has under the same name pointing elsewhere is never
replaced. `kastl push --force [-y]` recreates the VM repository from the host, like a new
`kastl start`: it shows VM-only commits and uncommitted changes first and backs the commits up
(see [Backups](#backups)).

## Reviewing VM commits

Commits made in the VM come back to the host for review; the VM has no credentials and never
pushes anywhere itself (`git push` in the VM explains this; its `origin` is only a hint).

`kastl merge` opens the review UI in a terminal: commits, files and a syntax-highlighted unified or
side-by-side diff. Files that run or are evaluated on the host (build files, scripts, CI, editor
settings, `.kastl/` …) are marked ⚠ and lock the merge until each is marked as seen with space,
after its diff was shown. `A` marks all files at once after a confirmation. Without a terminal, or
with `--plain`, `kastl merge` prints a text summary with a warning for those files instead.

`kastl merge <branch>` fast-forwards the branch checked out on the host to `vm/<branch>`. The VM
keeps working on whatever branch it has checked out, even after you merged and deleted that branch
on the host; `kastl fetch` lists new commits on every VM branch and says how to merge each one,
e.g. `kastl merge dev` while the host is on `main`. In `kastl ui`, `m` offers such branches too and
asks which one to review if there are several.

### Diverged branches

If host and VM both committed on a branch, neither side fast-forwards. `kastl push` then still puts
your branch into the VM as `host/<branch>` (it does so on every push), so the VM can catch up:

```sh
kastl push                   # rejected, but the VM now has host/<branch>
kastl shell                  # git rebase host/<branch>  (or ask Claude in the VM)
kastl fetch && kastl merge   # fast-forward again
```

### Backups

`kastl push --force` and `kastl destroy` save VM commits missing on the host under
`refs/kastl-backup/<time>/<branch>` before they would be lost:

```sh
kastl backups                        # list: time, branch, commits only in the backup, last commit
kastl backups show <id>              # review like 'kastl merge', then fast-forward the branch
kastl backups restore <id> [branch]  # create a branch from it (default: <branch>-<time>)
kastl backups prune [-n] [-f]        # delete redundant backups (all commits on a branch)
kastl backups prune --older-than 30d # ... and old ones; --all deletes all (their commits are lost)
```

`kastl ui` shows ⟲n for projects with backups whose commits are on no branch.

## Running VMs

VM data lives outside the project: disks and keys in `~/.local/share/kastl/vms/<vm-id>/`, sockets
and logs in `$XDG_RUNTIME_DIR/kastl/<vm-id>/`, images in the podman storage, extracted assets in
`~/.cache/kastl/`.

With a systemd user manager, each VM runs in its own transient user unit
`kastl-vm-<vm-id>.service` (see `kastl status`) and shuts down cleanly when the host shuts down or
reboots, and when you log out (unless `loginctl enable-linger` keeps your user manager running).
Without systemd (or with `KASTL_NO_SYSTEMD=1`) the VM runs as a detached process: run `kastl stop`
before shutting down the host, otherwise the guest loses its last writes.

`kastl start` on a running VM whose start was interrupted finishes the setup. `kastl list` flags
daemons that died without cleaning up and cloud-hypervisors still running without a daemon.

`kastl prune` removes VMs whose project is gone or renamed, and images, SSH entries and local
overrides without a VM, and unneeded GPU bundles. It keeps VMs whose project is on an unmounted
drive, and VMs another kastl command is busy with. `kastl --vm <id> destroy` deletes a single VM
whose project is gone or unreachable (e.g. on an unmounted drive), also a running one; its commits
cannot be backed up then.

## The overview UI

`kastl ui` (also plain `kastl` in a terminal) shows all VMs with details (SSH, forwards, mounts,
new VM commits) and the output and logs, and runs the actions with single keys or the mouse:
start, stop, restart, build, destroy, shell, Claude Code (`C`), Zed, push, fetch, review & merge,
the local override, prune, and `git push` to origin (`P`, after a confirmation). A running start,
build, fetch, push or zed can be cancelled with `a` (like Ctrl-C). `git push` runs on the terminal,
so passphrase prompts work; Ctrl-C stops it. `?` lists all keys.

| Badge | Meaning |
|---|---|
| ✎ / ✎h | uncommitted changes in the VM / on the host |
| ↓? | VM commits not fetched yet |
| ↓n | fetched VM commits to review |
| ↓br | fetched VM commits on another VM branch |
| ↑n / ↑new | host commits to push into the VM / branch not in the VM yet |
| ↑tag | host tags on the branch the VM does not have |
| ⇡n / ⇡new | not pushed to origin / no upstream yet |
| ⟲n | backups whose commits are on no branch |
| ⚙ | local override active |
| ↻ | running VM whose CPUs, memory, nesting, mounts, `allowPrivate`, GPUs or data disk change on restart |
| ⚠ | guest warnings |
| GPU | a GPU passed through or assigned |

`kastl ui --host <host>` shows the UI of another computer (a host of `~/.ssh/config`) in this
terminal, over SSH (same as `ssh -t <host> kastl ui`); `kastl` must be in the `PATH` of the login
shell there. Over SSH without a display, Zed is not offered: it would open on that computer, not
on yours.

## Zed

`kastl zed` opens the VM repository in Zed over SSH. Enable binary upload over SSH in Zed's
`settings.json`:

```jsonc
"ssh_connections": [
  { "host": "kastl-<vm-id>", "upload_binary_over_ssh": true }
]
```

## Access from another computer

The VMs run on one computer (say the desktop); from another one (a laptop) you work with them over
SSH. VM ports are never opened to the network: everything goes through an SSH login on the
desktop, e.g. over a VPN such as NetBird. Whoever may log in to the desktop reaches every VM there
anyway, so that login is the only gate.

**Terminal only:** nothing to set up. `kastl ui --host desktop` (or `ssh -t desktop kastl ui`)
shows the UI of the desktop, including shell, Claude Code and the merge review. Forwarded ports
(`network.forwardPorts`) listen on the desktop's `127.0.0.1`:
`ssh -N -L 8080:127.0.0.1:8080 desktop`.

**Zed and other SSH tools on the laptop** connect to the VM directly. Once, on the laptop
(`desktop` is an alias without dots in `~/.ssh/config`, so `*.desktop` catches no other host, and
`kastl` must be in the `PATH` of your login shell there):

```sh
kastl remote add desktop
```

This creates a key of the laptop (`~/.local/share/kastl/remote/id_ed25519`), adds it to
`~/.config/kastl/authorized_keys` on the desktop and writes
`~/.ssh/config.d/kastl-remote@desktop.conf`, which reaches every VM of the desktop as
`<vm>.desktop`: `ssh` logs in to the desktop and runs `kastl __proxy` there, which connects to the
SSH server of the VM through its vsock socket. Inside, SSH runs end to end with the VM. The login
user of each VM is taken from the desktop: the most common one for all, others per VM. A VM
created later with another user is reported when you connect (`ssh <user>@<vm>.desktop` works, or
run `kastl remote add desktop` again).

```sh
ssh myproj.desktop                              # shell in the VM
zed ssh://myproj.desktop/home/dev/src/myproj    # Zed (ssh_connections entry for "myproj.desktop")
ssh -N -L 3000:127.0.0.1:3000 myproj.desktop    # any port of the VM, also unforwarded ones
```

VMs pick up a new key at their next start (`kastl remote add` lists the running ones); a VM that
does not run is reported, not started. The connection runs `kastl` on the desktop in a non-login
shell: if you set `XDG_RUNTIME_DIR` or `XDG_DATA_HOME` only in a login profile there, set them for
SSH commands too.

To lock a device out, delete its line in `~/.config/kastl/authorized_keys` on the desktop (VMs drop
it at their next start); removing its key from the desktop's `~/.ssh/authorized_keys` locks it out
at once. To remove the access on the laptop, delete `~/.ssh/config.d/kastl-remote@desktop.conf`.

## Claude Code in the VM

`kastl claude` runs [Claude Code](https://code.claude.com/docs) in the VM repository. If the image
has `tmux`, claude runs in the tmux session `claude`: closing the terminal (or `Ctrl-b d`) only
detaches, the next `kastl claude` attaches again. Arguments go to claude after `--`
(`kastl claude -- --continue`); they are ignored when attaching to a running session, and
`--no-tmux` starts claude directly instead. Without a terminal (`kastl claude -- -p "…" < file`)
claude always runs directly.

Claude Code must be installed in the image, and the VM needs `network.internet: true`. On Alpine:

```dockerfile
# Claude Code for 'kastl claude', from Anthropic's apk repository (key pinned by SHA256).
# tmux keeps the session alive when the terminal closes; 'kastl claude' attaches again.
# Login once in 'kastl claude', or CLAUDE_CODE_OAUTH_TOKEN in the local override (see below).
RUN wget -q -O /etc/apk/keys/claude-code.rsa.pub \
        https://downloads.claude.ai/keys/claude-code.rsa.pub \
    && echo "395759c1f7449ef4cdef305a42e820f3c766d6090d142634ebdb049f113168b6  /etc/apk/keys/claude-code.rsa.pub" \
        | sha256sum -c - \
    && echo "https://downloads.claude.ai/claude-code/apk/stable" >> /etc/apk/repositories \
    && apk add --no-cache claude-code tmux
```

Install it system-wide (package or `npm install -g`), not with the native installer into
`~/.local`: `/home` is copied into the data disk only on the first start, so later image builds
would not update it. `kastl build --no-cache` updates it (a cached build reuses the installed
version).

Log in once inside `kastl claude`: open the printed URL on the host and paste the code back; the
login is kept in `~/.claude` on the data disk. Alternatively create a token on the host with
`claude setup-token` (valid one year) and put it into the [local override](#local-override), never
into `.kastl/config.yaml`:

```yaml
env:
  CLAUDE_CODE_OAUTH_TOKEN: "…"
```

The VM is untrusted: repository content can steer claude and read its credentials. Use a separate
token per VM and revoke it after `kastl destroy`. What claude changes still comes back only through
`kastl fetch` and `kastl merge`.

## Network

With `network.internet: true` (the default) the VM reaches the internet through passt, but nothing
else. With `network.internet: false` the VM has no network device at all. SSH and forwarded ports
work either way: they use vsock.

### What is blocked

- Private and reserved ranges: LAN (10/8, 172.16/12, 192.168/16), VPNs such as NetBird or Tailscale
  (100.64/10, `fc00::/7`), link-local addresses including cloud metadata services, loopback,
  multicast; all of these also as NAT64 addresses.
- Everything the host does not route to the internet: on start, kastl reads the host's routing
  tables and also blocks on-link networks (a LAN with global IPv6 addresses), VPN routes (also to
  public addresses and in policy routing tables), container bridges and the host's own addresses.
- kastl follows changes of the host's routes while the VM runs: a VPN connected or a network joined
  later is blocked within seconds (if that fails, `kastl status` warns; `kastl restart` helps).

passt runs in a network namespace of its own, connected to the host network by `pasta`, with an
nftables filter and prohibit routes; this needs no root and works with SELinux confining pasta
(Fedora). Internal DNS names still resolve in the VM (DNS goes to the host's resolver), but are
unreachable without an exception.

### Exceptions

Exceptions, e.g. an internal server behind the VPN, are listed in `network.allowPrivate`: in
`.kastl/config.yaml` for everyone working on the project, or in the local override (added to those
of the project; e.g. your own NAS). Entries are IP addresses, CIDR prefixes up to /8 (IPv6: /16;
NAT64 prefixes count as the IPv4 they translate to), or host names.

The config comes back from the VM, so a VM could add exceptions by a commit: `kastl merge` marks
every change under `.kastl/` with ⚠, review those.

Host names (e.g. the NetBird DNS name of a server) are resolved on the host when the VM starts; all
their addresses are allowed and `kastl status` shows them. A name that does not resolve is a
warning (the VM starts without that exception); addresses the VM cannot use, such as 0.0.0.0 from
a DNS block list or loopback, are ignored. A changed address applies after `kastl restart`.

## Local override

Settings for one VM that should not be committed, e.g. more CPUs on a bigger machine, go into a
host-local override outside the repository: `~/.config/kastl/vms/<vm-id>.yaml` (per project folder,
see `kastl list`). Neither the VM nor a commit can create or change it.

```sh
kastl config edit            # create (from a template) and edit the override in $VISUAL/$EDITOR
kastl config show            # effective settings and the active override
```

```yaml
vm:
  cpus: 8
  memory: 16G
network:
  forwardPorts: [3000, "9000-9010"]  # in addition to the project's ports (ranges inclusive)
  allowPrivate:            # private/VPN destinations the VM may reach (see Network)
    - git.intern           # host name (resolved on the host at start), IP address or
    - 192.168.1.0/24       # CIDR prefix
env:
  GOMAXPROCS: "8"          # merged with the project's env, these values win
mounts:                    # in addition to the project's mounts
  - source: ~/datasets     # any host directory (absolute or ~/), must exist
    target: /data          # absolute, or relative to the repository in the VM
```

Only `vm.cpus`, `vm.memory`, `vm.rootDisk`, `vm.dataDisk`, `vm.gpus` ([GPU
passthrough](#gpu-passthrough-nvidia)), `ssh.port`, `network.forwardPorts`, `network.allowPrivate`
(added to the project's) and `env` can be overridden, and `mounts` added. Changes apply on the next
`kastl start` or `kastl restart`.

An active override is shown by `kastl list` (column OVERRIDE), `kastl status`, `kastl start` and
`kastl ui` (⚙, edit with `c`; ↻ and "Pending" in `kastl status` mark a running VM whose CPUs,
memory, nesting, mounts, `allowPrivate`, GPUs or data disk change on restart). An invalid one
stops `kastl start` and `kastl build` until it is fixed. `kastl destroy` keeps the override;
`kastl prune` and `kastl destroy` of a VM without project remove it.

An override belongs to its project folder (recorded next to it as `<vm-id>.workspace`). If another
project later gets the same VM ID (same `name` after a `kastl destroy`), the override is not
applied and `kastl start` stops until `kastl config edit` takes it over: it may hold secrets in
`env`.

### Data disk size

A larger `vm.dataDisk` in the override grows the existing data disk on the next start (the VM
extends `/home` on boot; disks never shrink). A larger value in `.kastl/config.yaml` grows the disk
only once you confirm it, as it may come from a commit of the VM and bounds how much host disk
space the VM may fill: `kastl start` and `kastl restart` ask in a terminal (`--grow-data-disk 10G`
confirms that size without asking, `--keep-data-disk` keeps the size), `kastl ui` asks in a dialog.

### Mounts

Mounts of the override may share host directories outside the project, read-only by default. They
must not be the project folder, contain it or lie in its `.git` or `.kastl`, nor be, contain or lie
in kastl's own directories (`~/.local/share/kastl`, `~/.config/kastl`, `~/.cache/kastl`, the runtime
directory).

A writable mount must not contain a git repository: the VM could plant hooks that git runs on the
host. `kastl start` refuses one that contains a `.git`, a bare repository or a worktree, and while
the VM runs, kastl renames repositories that appear in it (`.git` → `.git.kastl-blocked`, the
`HEAD` of a bare one → `HEAD.kastl-blocked`) and warns in `kastl status` and `kastl ui` (also when
you create one there yourself: kastl cannot tell who did).

kastl watches every directory of a mount with inotify to pass host changes to the VM. For large
trees raise `fs.inotify.max_user_watches` (the limit is shared with editors and other tools; when
it is reached, further directories are not reported and `daemon.log` says so).

## GPU passthrough (NVIDIA)

A VM can get an NVIDIA GPU of the host (Turing or newer: RTX 20xx, T4 and later) for CUDA. The
project only declares the need; which GPU a VM gets is decided on the host:

```yaml
# .kastl/config.yaml (repository)
vm:
  gpu: true
```

```sh
sudo kastl gpu setup 02:00.0 # once per GPU: reserve it for VMs (see host setup below)
kastl start                  # picks a free GPU that is set up ("… (picked automatically)")
kastl exec nvidia-smi
kastl gpu list               # GPUs of the host, readiness for passthrough, VM using them
```

`kastl start` takes the first GPU (by address) that is ready for passthrough and not used by
another running VM, for this start only. To pin one, set it in the local override
(`kastl config edit`: `vm.gpus: ["02:00.0"]`, never in the repository). The pool is what root bound
to `vfio-pci`: a commit can ask for a GPU (`vm.gpu`, flagged in the merge review as a change in
`.kastl/`), but never reach a device you did not set up. A GPU goes to one running VM at a time.

### Image and driver

The image needs glibc (Debian, Ubuntu, Fedora …) and brings the CUDA toolkit or runtime it wants
(e.g. a `pytorch/pytorch:*-cuda*` or `nvidia/cuda` image, see
[examples/pytorch-cuda/](../examples/pytorch-cuda/)), but **no NVIDIA driver package**. The driver
comes from kastl: one pinned driver version (newer drivers run older CUDA versions), whose open
kernel modules are built and signed together with the guest kernel, plus the CUDA driver libraries,
`nvidia-smi` and the GSP firmware. They form the GPU bundle, a squashfs image that the VM gets
read-only at `/usr/local/nvidia` (the layout of the NVIDIA Container Toolkit, so CUDA images find
`lib64/` through their `LD_LIBRARY_PATH`; kastl also registers it with `ldconfig` and links
`nvidia-smi` into `/usr/local/bin`).

Containers in the VM (podman 4.3 or newer, also rootless) get the GPU through CDI; the image needs
no `nvidia-container-toolkit`. On every boot kastl writes the spec `/var/run/cdi/kastl-nvidia.json`
(device nodes plus the bundle read-only at `/usr/local/nvidia`):

```sh
podman run --rm --device nvidia.com/gpu=all docker.io/nvidia/cuda:13.0.0-base-ubuntu24.04 nvidia-smi
```

`nvidia.com/gpu=0` selects one GPU by its minor. CUDA images (`nvidia/cuda`, `pytorch/pytorch`)
find the libraries and `nvidia-smi` through their `LD_LIBRARY_PATH` and `PATH`; other glibc images
need `-e LD_LIBRARY_PATH=/usr/local/nvidia/lib64` and `/usr/local/nvidia/bin/nvidia-smi`.

### The GPU bundle

The bundle (~210 MiB) is not part of the `kastl` binary. kastl uses only the bundle whose SHA256 it
has built in, from `/usr/lib/kastl/gpu/` (installed by the host OS) or `~/.local/share/kastl/gpu/`.
Otherwise it copies the one next to the `kastl` binary (`task build` puts it into `bin/`) there, or
a released `kastl` downloads it from its release on `kastl start` (`kastl gpu fetch` does so
explicitly; `KASTL_GPU_BUNDLE_URL` sets another URL); size and SHA256 are checked before it is
used. `kastl prune` removes bundles of other builds from `~/.local/share/kastl/gpu/` (and its own
when `/usr/lib/kastl/gpu/` has it); `kastl start` and `kastl gpu fetch` only remove leftovers of
interrupted downloads.

A self-built `kastl` has no release to download from. Installed elsewhere than `bin/`, it finds
its bundle only if you install that too:
`sudo install -D -m 0644 -t /usr/lib/kastl/gpu bin/kastl-gpu-*.img`.

### Host setup

Once: enable the IOMMU (`intel_iommu=on` or `amd_iommu=on` on the kernel command line, VT-d/AMD-Vi
in the firmware), be in the group `kvm`, then

```sh
sudo kastl gpu setup 02:00.0          # --undo gives it back (also when the GPU is gone)
```

As root it only runs a root-owned `kastl` (e.g. `/usr/local/bin/kastl` after
`sudo install -m 0755 bin/kastl /usr/local/bin/kastl`): a binary your user, or a VM through a
writable mount like `bin/` of a build, can replace would get root with the next `sudo`. Run it
again after updating kastl, so the rules are rewritten. Log in again afterwards.

What it does:

- Binds the GPU and every other device of its IOMMU group (e.g. its HDMI audio) to `vfio-pci`, now
  and from boot on (udev rule with `driver_override`, `vfio-pci` in `modules-load.d`). While the GPU
  is in use (monitor, sound server on its HDMI audio, display manager, `nvidia-persistenced`, CUDA
  programs) it only writes the files and the binding follows with the next reboot.
- Gives the group `kvm` access to `/dev/iommu` and `/dev/vfio/devices/vfio*`.
- Lifts the locked-memory limit (`limits.d`, `LimitMEMLOCK` of the systemd user manager): the whole
  VM memory is pinned for DMA, so `vm.memory` is fully used from the start.
- Before any driver that could take one of the devices loads (nvidia, nouveau, nova_core and
  whatever matches the devices, e.g. `snd_hda_intel`), a `softdep` in `modprobe.d` sets their
  `driver_override` first, whichever way the driver is loaded (`modules-load.d`, udev, a
  dependency): the udev rule alone would come too late when the driver loads before the device's
  own udev event.
- It only changes files it wrote itself: `/etc/udev/rules.d/90-kastl-gpu.rules`,
  `/etc/modules-load.d/kastl-gpu.conf`, `/etc/modprobe.d/kastl-gpu.conf`,
  `/etc/security/limits.d/90-kastl-gpu.conf`,
  `/etc/systemd/system/user@.service.d/90-kastl-gpu.conf`.

Caveats:

- A driver it cannot cover (loaded by the initramfs, e.g. nvidia with early KMS, or built into the
  kernel) takes the GPU first; the udev rule then rebinds it during boot, which can hang while
  something (plymouth) already uses the GPU: keep GPU drivers out of the initramfs. A device that
  was probed before the rule and left without a driver is probed again.
- An unused GPU stays powered (`vfio-pci disable_idle_d3=1`, `d3cold_allowed=0`, a few watts): some
  boards and NVIDIA GPUs never wake up from D3cold, the VM then gets a GPU that reads as absent. The
  module option applies to every device at `vfio-pci` on the host; if your initramfs loads
  `vfio-pci`, regenerate it after the setup.
- Take a GPU without a monitor: the host cannot use it any more.
- `kastl gpu list` and `kastl start` say what is missing, also a GPU that lost power and no longer
  responds (reboot the host).

### Security

The guest controls the GPU, isolated by the IOMMU. Its kernel only loads modules signed during
kastl's build (the private key is deleted right after signing), and module loading is locked once
they are loaded; VMs without a GPU lock it before boot.
