# kastl user guide

This guide explains how to work with kastl day to day: setting up a project, reviewing what
happens in the VM, editors, remote access, Claude Code, Codex, network rules, host-only settings and GPU
passthrough. For installation and the list of commands see the [README](../README.md); for how
kastl works inside see [architecture.md](architecture.md).

## Projects

A project needs two files in `.kastl/`: `config.yaml` and a Containerfile. All options of the
config are in [.kastl/config.sample.yaml](../.kastl/config.sample.yaml), those of the local override
(per VM, on your computer only) in [.kastl/override.sample.yaml](../.kastl/override.sample.yaml).

The image must contain:

- `openssh-server` and `git`,
- `git-lfs` if the repository uses Git LFS (kastl brings its own `git-lfs-transfer` server and
  `e2fsck`),
- for rootless podman in the VM: `podman` with `newuidmap`/`newgidmap` (Alpine: `shadow-uidmap`).
  kastl assigns subordinate IDs to the login user if the image has none.

The project must be a Git repository with a checked out branch that has at least one commit. In a
new project, run `git init && git add -A && git commit -m Initial`. `kastl start` copies that
branch into the VM and refuses to boot without it. Uncommitted changes stay on the host.

Each project folder gets its own VM. Several clones of the same repository (same `name`) get the
VM IDs `name`, `name-2`, … (see `kastl list`), each with its own data disk and SSH port.

The image build never sees the host repository. Every `.git` in the build context is hidden, also
from `RUN --mount`, so build steps cannot run `git describe` or read submodule metadata. Mount
points inside the context appear empty. The context and the Containerfile must not lie in a
writable mount.

`/home` lives on the data disk, which is filled from the image's `/home` on the first start only.
Later changes to `/home` in the Containerfile (dotfiles, tools installed into `~/.local`, …) do not
reach an existing VM; `kastl start` and `kastl status` warn when the image's `/home` differs from
the one the data disk was created with. Install tools system-wide, or start over with
`kastl destroy --recreate` (VM commits are backed up, everything else in the VM is lost).

> [!IMPORTANT]
> The config is part of the repository, so it comes back from the VM and is treated as untrusted.
> It cannot run host commands, substitute host variables or reference host paths outside the
> project folder. Settings only the host may make go into the [local override](#local-override).

## Selecting a VM

Commands work on the project that contains the current directory, also from subdirectories. From
anywhere else, select the VM by its ID (see `kastl list`) with `--vm`/`-v`, before or after the
command. The VM must have been started in its project once.

```sh
kastl --vm myproj status
kastl fetch -v myproj
kastl exec -v myproj -- go test ./...
```

## Pushing host commits

`kastl push [branch...]` pushes host commits into the VM (default: the current branch), together
with the host's tags on those branches. A tag that exists in the VM under the same name but points
elsewhere is never replaced.

A push updates the VM repository, but the VM keeps the branch it has checked out. `kastl push
--switch [branch]` also checks the pushed branch out in the VM, if nothing gets lost or hidden by
that: the VM has no uncommitted changes to tracked files and every commit of its branch is in the
pushed one. Otherwise it says why not and leaves the VM as it is. Untracked files and the branch the
VM worked on stay as they are.

`kastl push --force [-y]` recreates the VM repository from the host, like a new `kastl start`. It
first shows VM-only commits and uncommitted changes, and backs the commits up (see
[Backups](#backups)).

## Reviewing VM commits

Commits made in the VM come back to the host for review. The VM has no credentials and never
pushes anywhere itself: `git push` in the VM explains this, and its `origin` is only a hint.

`kastl merge` opens the review UI in a terminal: commits, files, and a syntax-highlighted unified or
side-by-side diff.

- Files that run or are evaluated on the host (build files, scripts, CI, editor settings,
  `.kastl/` …) are marked ⚠. They lock the merge until you have seen each diff and marked the file
  with space. `A` marks all files at once, after a confirmation.
- Without a terminal, or with `--plain`, `kastl merge` prints a text summary with a warning for
  those files instead.

`kastl merge <branch>` fast-forwards the branch checked out on the host to `vm/<branch>`. The VM
keeps working on whatever branch it has checked out, even after you merged and deleted that branch
on the host. `kastl fetch` lists new commits on every VM branch and says how to merge each one,
e.g. `kastl merge dev` while the host is on `main`. In `kastl ui`, `m` offers such branches too and
asks which one to review if there are several.

Without a branch, `kastl merge` takes `vm/<current branch>`. If that has nothing new and exactly one
VM branch has commits the host lacks, the host has no branch of that name and the current branch can
be fast-forwarded to it, `kastl merge` takes that branch instead and says so, in the summary and in
the confirmation. With several such branches it lists them and you name one.

After merging a VM branch into a host branch of another name, the VM still works on its branch, so
its next commits would land there again. `kastl merge` and `kastl ui` then ask whether to push the
host branch and switch the VM to it (`kastl push --switch`, see
[Pushing host commits](#pushing-host-commits)); with `-y`, `kastl merge` only names the command.

### Diverged branches

If both the host and the VM committed on a branch, neither side can fast-forward. `kastl push` still
puts your branch into the VM as `host/<branch>` (it does so on every push), so the VM can catch up:

```sh
kastl push                   # rejected, but the VM now has host/<branch>
kastl shell                  # git rebase host/<branch>  (or ask Claude in the VM)
kastl fetch && kastl merge   # fast-forward again
```

### Backups

Before `kastl push --force` or `kastl destroy` would lose VM commits that the host does not have,
kastl saves them under `refs/kastl-backup/<time>/<branch>`:

```sh
kastl backups                        # list: time, branch, commits only in the backup, last commit
kastl backups show <id>              # review like 'kastl merge', then fast-forward the branch
kastl backups restore <id> [branch]  # create a branch from it (default: <branch>-<time>)
kastl backups prune [-n] [-f]        # delete redundant backups (all commits on a branch)
kastl backups prune --older-than 30d # ... and old ones; --all deletes all (their commits are lost)
```

`kastl ui` shows ⟲n for projects with backups whose commits are on no branch.

## Copying files into the VM

`kastl cp` copies host files and directories into the running VM, e.g. data or references that do
not belong in the repository:

```sh
kastl cp ~/datasets/sample data/             # into the directory data/ of the VM repository
kastl cp notes.md /tmp/notes.md              # a single file to an absolute path
kastl cp -L docs/ ../shared/ refs/           # several sources; -L follows symlinks inside them
```

It works like `cp -r`. A relative destination is relative to the VM repository. With a single
source, the source becomes the destination, unless the destination is an existing directory or
ends with `/` (then the source goes into it, and a missing directory is created). Existing files are
overwritten. Symlinks are copied as links, also a symlink you name as a source (a note says so).
`-L` copies the target instead: of a source that is a symlink, and of links whose target lies inside
the copied tree. Permissions are kept without setuid, setgid and sticky bits, and the files belong to
the login user. Devices, sockets and FIFOs are skipped.

Copying goes from the host into the VM only: changes come back as commits through `kastl fetch` and
the review. kastl refuses to copy its own directories (VM keys, local overrides, Claude and Codex logins), and
does not write into the repository's `.git`. The image must have been built by a kastl that knows
`kastl cp` (`kastl restart --rebuild` otherwise).

## Mounting host folders on the fly

`kastl mount` shares a host directory read-only with the running VM, e.g. documentation or another
project as a reference for an agent, without restarting it and without a config change:

```sh
kastl mount ~/src/other-project        # at /mnt/host/other-project in the VM
kastl mount -n docs /usr/share/doc     # at /mnt/host/docs
kastl mount                            # list them
kastl unmount docs                     # remove one (or: kastl unmount /mnt/host/docs)
```

Nothing is stored: the mount is gone when the VM stops or restarts. For a mount on every start, use
`mounts` of the [local override](#mounts). The name defaults to the directory's name (lowercase
letters, digits and `-`, at most 32 characters). At most 8 such mounts exist at a time. Host changes
show up in the VM like in other mounts; the VM cannot write to them.

The same rules as for mounts of the override apply: never the project folder, its `.git` or
`.kastl`, kastl's own directories, or a source inside a writable mount of the VM. Only the host
adds these mounts, the VM cannot ask for one.

`kastl unmount` keeps a mount that the VM reports in use (a process has its working directory or an
open file there) and says so; `--force` detaches it anyway, and programs using it get errors. The
in-use check runs in the VM and is advisory: the VM can answer what it likes, and a file opened just
after the check is not noticed. Removing a mount never depends on the VM: if it does not answer,
kastl removes the device and stops the share on the host anyway.

In `kastl ui`, `M` opens a dialog for the directory (absolute or `~/…`) and an optional name, `U`
removes one; the details [2] list them. The image must have been built by a kastl that knows
`kastl mount` (`kastl restart --rebuild` otherwise), and a VM started by an older kastl needs a
`kastl restart`. A custom `vm.kernel` needs PCI hot-plug (`CONFIG_HOTPLUG_PCI_ACPI`).

## Running VMs

VM data lives outside the project:

| What | Where |
| --- | --- |
| disks and keys | `~/.local/share/kastl/vms/<vm-id>/` |
| sockets and logs | `$XDG_RUNTIME_DIR/kastl/<vm-id>/` |
| images | the podman storage |
| extracted assets | `~/.cache/kastl/` |

With a systemd user manager, each VM runs in its own transient user unit
`kastl-vm-<vm-id>.service` (see `kastl status`). It shuts down cleanly when the host shuts down or
reboots, and when you log out (unless `loginctl enable-linger` keeps your user manager running).

> [!WARNING]
> Without systemd (or with `KASTL_NO_SYSTEMD=1`) the VM runs as a detached process. Run
> `kastl stop` before shutting down the host, otherwise the guest loses its last writes.

Each VM has two logs: `daemon.log` (kastl's daemon on the host and the processes it runs) and
`console.log` (the VM's serial console: kernel and kastl's init in the VM). Each start begins
both afresh and keeps those of the boot before as `daemon.log.prev` and `console.log.prev`, so a
failed boot's logs survive the start after it. `kastl status` shows their paths, `l` in
`kastl ui` cycles through them. Each log is limited to 16 MiB: beyond that it keeps its beginning
and the newest output, with a line saying how much was dropped in between.

`kastl start` on a running VM whose start was interrupted finishes the setup. `kastl list` flags
daemons that died without cleaning up, and cloud-hypervisor processes still running without a
daemon.

`kastl prune` removes VMs whose project is gone or renamed; images, SSH entries and local overrides
without a VM; and unneeded GPU bundles. It keeps VMs whose project is on an unmounted drive, and VMs
another kastl command is busy with.

`kastl --vm <id> destroy` deletes a single VM whose project is gone or unreachable (e.g. on an
unmounted drive), also a running one. Its commits cannot be backed up then.

## The overview UI

`kastl ui` (also plain `kastl` in a terminal) shows all VMs with their details (SSH, forwards,
mounts, new VM commits), their output and logs. Single keys or the mouse run the actions: start,
stop, restart, build, destroy, shell, Zed, push, fetch, review & merge, the local
override, prune, `git push` to origin (`P`, after a confirmation), and
[mounts on the fly](#mounting-host-folders-on-the-fly) (`M` mount, `U` unmount). Run inside a
project, it starts with that project's VM selected; `kastl --vm <id>` selects that VM instead.

- A running start, build, fetch, push or zed can be cancelled with `a` (like Ctrl-C).
- `git push` runs on the terminal, so passphrase prompts work; Ctrl-C stops it.
- `?` lists all keys.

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
| ↻ | running VM whose CPUs, memory, nesting, mounts, internet access, `allowPrivate`, credentials, host ports, GPUs or data disk change on restart |
| ⚠ | guest warnings |
| GPU | a GPU passed through or assigned |

`kastl ui --host <host>` shows the UI of another computer (a host of `~/.ssh/config`) in this
terminal over SSH, the same as `ssh -t <host> kastl ui`. `kastl` must be in the `PATH` of the login
shell there. Over SSH without a display, Zed is not offered: it would open on that computer, not on
yours.

## Zed

`kastl zed` opens the VM repository in Zed over SSH. Enable binary upload over SSH in Zed's
`settings.json`:

```jsonc
"ssh_connections": [
  { "host": "kastl-<vm-id>", "upload_binary_over_ssh": true }
]
```

## Access from another computer

The VMs run on one computer, say the desktop; from another one, say a laptop, you work with them
over SSH. VM ports are never opened to the network: everything goes through an SSH login on the
desktop, e.g. over a VPN such as NetBird. Whoever may log in to the desktop reaches every VM there
anyway, so that login is the only gate.

**Terminal only:** nothing to set up. `kastl ui --host desktop` (or `ssh -t desktop kastl ui`)
shows the UI of the desktop, including shell and the merge review. Forwarded ports
(`network.forwardPorts`) listen on the desktop's `127.0.0.1`; reach them with
`ssh -N -L 8080:127.0.0.1:8080 desktop`.

**Zed and other SSH tools on the laptop** connect to the VM directly. Set this up once, on the
laptop:

```sh
kastl remote add desktop
```

`desktop` must be an alias without dots in `~/.ssh/config` (so `*.desktop` catches no other host),
and `kastl` must be in the `PATH` of your login shell on the desktop. The command:

- creates a key of the laptop (`~/.local/share/kastl/remote/id_ed25519`),
- adds it to `~/.config/kastl/authorized_keys` on the desktop,
- writes `~/.ssh/config.d/kastl-remote@desktop.conf`, which reaches every VM of the desktop as
  `<vm>.desktop`.

`ssh` then logs in to the desktop and runs `kastl __proxy` there, which connects to the VM's SSH
server through its vsock socket. Inside that, SSH runs end to end with the VM. The login user of
each VM is taken from the desktop: the most common one for all, others per VM. A VM created later
with another user is reported when you connect; `ssh <user>@<vm>.desktop` works, or run
`kastl remote add desktop` again.

```sh
ssh myproj.desktop                              # shell in the VM
zed ssh://myproj.desktop/home/dev/src/myproj    # Zed (ssh_connections entry for "myproj.desktop")
ssh -N -L 3000:127.0.0.1:3000 myproj.desktop    # any port of the VM, also unforwarded ones
```

VMs pick up a new key at their next start; `kastl remote add` lists the running ones. A VM that
does not run is reported, not started. The connection runs `kastl` on the desktop in a non-login
shell: if you set `XDG_RUNTIME_DIR` or `XDG_DATA_HOME` only in a login profile there, set them for
SSH commands too.

To lock a device out, delete its line in `~/.config/kastl/authorized_keys` on the desktop; VMs drop
it at their next start. Removing its key from the desktop's `~/.ssh/authorized_keys` locks it out
at once. To remove the access on the laptop, delete `~/.ssh/config.d/kastl-remote@desktop.conf`.

## Claude Code in the VM

Run [Claude Code](https://code.claude.com/docs) in the VM like any other tool: `kastl shell`, then
`claude`, or without a terminal `kastl exec claude -p "…" < file`. It must be installed in the
image, and the VM needs the internet (with a [host list](#only-some-hosts), the hosts of a
`claude` credential are always allowed). On Alpine:

```dockerfile
# Claude Code from Anthropic's apk repository (key pinned by SHA256).
# Log in with your subscription kept on the host (credentials, see below).
RUN wget -q -O /etc/apk/keys/claude-code.rsa.pub \
        https://downloads.claude.ai/keys/claude-code.rsa.pub \
    && echo "395759c1f7449ef4cdef305a42e820f3c766d6090d142634ebdb049f113168b6  /etc/apk/keys/claude-code.rsa.pub" \
        | sha256sum -c - \
    && echo "https://downloads.claude.ai/claude-code/apk/stable" >> /etc/apk/repositories \
    && apk add --no-cache claude-code
```

> [!TIP]
> Install Claude Code system-wide (package or `npm install -g`), not with the native installer
> into `~/.local`: `/home` is copied into the data disk only on the first start, so later image
> builds would not update it. `kastl build --no-cache` updates it (a cached build reuses the
> installed version).

The easiest and safest way to log in is your Claude subscription through kastl. Add a credential
to the [local override](#local-override) (`kastl config edit`):

```yaml
credentials:
  claude:
    service: claude
```

Then `kastl restart`, run `claude` in `kastl shell` and log in once with `/login`: open the printed URL on the
host and paste the code back. The login stays on the host (`~/.local/share/kastl/credentials/`),
shared by all your VMs that have this credential. The VM only gets placeholder tokens and the name of your plan, and kastl's
[egress proxy](#credentials) puts the real token into Claude's requests on the way out. A VM, even
one taken over completely, can use the login only through the proxy while it runs; it can never
read or copy it. Without the credential, the login is kept in `~/.claude` on the data disk of the
VM.

Once the host holds a login, a `/login` in a VM just gets that login again, so no VM can replace
the account the others use. To switch accounts, delete
`~/.local/share/kastl/credentials/claude.json` on the host and log in again. kastl also removes it
by itself when Anthropic rejects its refresh token (logged out, revoked).

> [!NOTE]
> Log in for kastl separately from Claude Code on the host. A login's refresh token changes with
> every refresh, so two places sharing one login would log each other out. This relies on how
> Claude Code stores and refreshes its login: if an update of Claude Code changes that, `/login` in
> the VM works again only after an update of kastl (`kastl status` shows the state as
> `Inject: claude`).

Alternatively, create a token on the host with `claude setup-token` (valid for one year) and put it
into the local override, never into `.kastl/config.yaml`. This token is visible inside the VM:

```yaml
env:
  CLAUDE_CODE_OAUTH_TOKEN: "…"
```

> [!CAUTION]
> The VM is untrusted: repository content can steer claude and use whatever it can reach. With a
> token in `env`, use a separate token per VM and revoke it after `kastl destroy`. What claude
> changes still comes back only through `kastl fetch` and `kastl merge`.

## Codex in the VM

OpenAI's [Codex](https://developers.openai.com/codex) works the same way with your ChatGPT plan.
Install it in the image, system-wide as well (e.g. `npm install -g @openai/codex`), and add the
credential to the [local override](#local-override):

```yaml
credentials:
  codex:
    service: codex
```

Then `kastl restart` and log in once. The browser on the host has to reach Codex in the VM at the
end of the login, so forward its port meanwhile:

```sh
ssh -N -L 1455:127.0.0.1:1455 kastl-<vm>   # on the host, until you are logged in
codex login                                # in kastl shell: open the printed URL on the host
```

`codex login --device-auth` needs no port, but a ChatGPT workspace may not allow it. If the port
cannot be forwarded, copy the `http://127.0.0.1:1455/…` address the browser fails to open and run
`curl -L '<address>'` in a second `kastl shell`.

As with Claude, the login stays on the host, shared by all your VMs with this credential; the VM
gets placeholder tokens and the name of your plan. To switch accounts, delete
`~/.local/share/kastl/credentials/codex/codex.json` on the host and log in again; other running VMs
then use the new account too, but show its plan only after a `kastl restart`. `codex logout` in a VM
does not end the login of the others.

Codex reaches its models and your usage limits, not the rest of your ChatGPT account: its plugins
and connected apps do not work and give a warning at the start. Codex talks HTTPS instead of
WebSockets, and realtime voice does not work. For an API key instead of the plan, use the
[`openai`](#credentials) credential.

> [!NOTE]
> This relies on how Codex stores and refreshes its login. If an update of Codex changes that, the
> login works again only after an update of kastl. ChatGPT workspaces that use another server than
> chatgpt.com are not supported (`kastl status` tells so at `Inject: codex`).

## Network

`network.internet` decides what the VM reaches:

| Setting | The VM reaches |
| --- | --- |
| `true` (default) | the internet through passt, but nothing on your networks |
| a list of hosts | [only these hosts](#only-some-hosts), through kastl's egress proxy |
| `false` | nothing: the VM has no network device at all |

SSH, forwarded ports and [host ports](#host-ports) work in every case, because they use vsock.
[Credentials](#credentials) let the VM use API tokens and your Claude or Codex login without ever
holding them.

### What is blocked

- Private and reserved ranges: LAN (10/8, 172.16/12, 192.168/16), VPNs such as NetBird or Tailscale
  (100.64/10, `fc00::/7`), link-local addresses including cloud metadata services, loopback,
  multicast; all of these also as NAT64 addresses.
- Everything the host does not route to the internet: on start, kastl reads the host's routing
  tables and also blocks on-link networks (a LAN with global IPv6 addresses), VPN routes (also to
  public addresses and in policy routing tables), container bridges and the host's own addresses.
- Changes of the host's routes while the VM runs: a VPN connected or a network joined later is
  blocked within seconds. If following the routes fails, `kastl status` warns; `kastl restart`
  helps.

passt runs in a network namespace of its own, connected to the host network by `pasta`, with an
nftables filter and prohibit routes. This needs no root and works with SELinux confining pasta
(Fedora). Internal DNS names still resolve in the VM, since DNS goes to the host's resolver, but
they are unreachable without an exception.

### Exceptions

Exceptions, e.g. an internal server behind the VPN, are listed in `network.allowPrivate`:

- in `.kastl/config.yaml`, for everyone working on the project,
- or in the local override, added to those of the project (e.g. your own NAS).

Entries are IP addresses, CIDR prefixes up to /8 (IPv6: /16; NAT64 prefixes count as the IPv4 they
translate to), or host names.

> [!WARNING]
> The config comes back from the VM, so a VM could add exceptions by a commit. `kastl merge` marks
> every change under `.kastl/` with ⚠: review those.

Host names (e.g. the NetBird DNS name of a server) are resolved on the host when the VM starts. All
their addresses are allowed, and `kastl status` shows them. A name that does not resolve is a
warning, and the VM starts without that exception. Addresses the VM cannot use, such as 0.0.0.0
from a DNS block list or loopback, are ignored. A changed address applies after `kastl restart`.

With a [host list](#only-some-hosts), the egress proxy connects by name: list an internal server in
both `network.allowPrivate` (the filter) and `network.internet` (the list). `kastl start` warns
about names missing from the list.

### Only some hosts

A list in `network.internet` lets the VM reach only these hosts, e.g. for an agent that should
fetch dependencies but send nothing anywhere else:

```yaml
network:
  internet:
    - github.com
    - "*.githubusercontent.com"   # any subdomain (not githubusercontent.com itself)
    - registry.npmjs.org
    - proxy.golang.org
```

Entries are host names; `*.` matches subdomains at any depth. The list may be in
`.kastl/config.yaml` (for everyone on the project) and in the [local override](#local-override).
With both, a host must be on both lists, so a commit of the VM can never widen your list. In the
override, `internet: false` turns the internet off whatever the project says.

> [!IMPORTANT]
> A list only in `.kastl/config.yaml` comes back with `kastl fetch` like the rest of the config (⚠
> in the merge review). To enforce a list, put it into the override.

With a list, the VM has no network device. kastl's guest agent sends every TCP connection and DNS
query over vsock to the egress proxy, a process of the VM's daemon on the host. The proxy runs
behind the same filter of private networks as passt (see [What is blocked](#what-is-blocked)):

- DNS answers only names on the list; others do not exist for the VM.
- HTTPS and other TLS connections pass if the server name in the TLS handshake is on the list. The
  proxy resolves the name itself and connects there. The address the VM chose does not matter, so
  a VM cannot reach another server by pretending a listed name.
- Plain HTTP (port 80) passes by its `Host` header, checked for every request on a connection; a
  refused request gets a 403 that names the host.
- Everything else (SSH, other protocols without TLS, UDP other than DNS, ICMP) is refused. Git over
  SSH does not work; use HTTPS remotes.

The list limits where connections go, not what a listed server passes on. A listed host that
serves many sites behind one front end (a CDN) can route an HTTPS request to another of its sites,
which the proxy cannot see inside TLS. List specific hosts rather than shared front ends when the
VM must not send data elsewhere.

> [!TIP]
> `kastl status` lists the hosts the VM was refused recently (`Blocked:`). That is the quickest way
> to complete a list: add them and `kastl restart`.

IPv6 is not used inside the VM; the proxy connects to IPv6 servers on its own. A listed host with
only IPv6 addresses gets the stand-in address 198.51.100.1 in the VM; the proxy still connects to it
by name.

### Credentials

Credentials give the VM API tokens without the token ever entering the VM. The VM gets a
placeholder (`kastl_<name>_placeholder`) in its environment. When a request to one of the
credential's hosts carries it, the egress proxy replaces it with the real secret on the way out,
and replaces the secret with the placeholder again in what comes back. Credentials can only be set
in the [local override](#local-override):

```yaml
credentials:
  claude:
    service: claude        # your Claude subscription, see Claude Code in the VM
  codex:
    service: codex         # your ChatGPT plan, see Codex in the VM
  github:
    service: github        # GH_TOKEN and GITHUB_TOKEN, secret from 'gh auth token'
  openai:
    service: openai        # OPENAI_API_KEY
    command: [pass, show, openai]   # a command printing the secret (no shell), or
    # file: ~/.config/openai.key    # a file holding it
  gitea:
    service: gitea         # GITEA_TOKEN and GITEA_INSTANCE_URL (tea), your Gitea/Forgejo
    hosts: [git.example.com]
    file: ~/.secrets/gitea-token
  internal-api:            # any other HTTPS service
    hosts: [api.example.com]
    env: [EXAMPLE_TOKEN]   # set to the placeholder in the VM
    headers: [Private-Token]   # besides Authorization and X-Api-Key
    file: ~/.secrets/example
```

| Service | Hosts | Environment | Secret by default |
| --- | --- | --- | --- |
| `claude` | api.anthropic.com, claude.ai, console.anthropic.com, mcp-proxy.anthropic.com, platform.claude.com | (Claude Code's own login) | your login with `/login`; one `claude` credential per VM; with `anthropic` too, Claude Code uses the API key (`start` warns) |
| `codex` | auth.openai.com, chatgpt.com (only what Codex needs) | (Codex's own login) | your login with `codex login`; one `codex` credential per VM, also next to `claude` |
| `anthropic` | api.anthropic.com | `ANTHROPIC_API_KEY` | `command` or `file` needed |
| `github` | github.com, api.github.com, uploads.github.com | `GH_TOKEN`, `GITHUB_TOKEN` | `gh auth token` |
| `openai` | api.openai.com | `OPENAI_API_KEY` | `command` or `file` needed |
| `gitea` | your server: set `hosts` (Gitea, Forgejo, Codeberg) | `GITEA_TOKEN`, `GITEA_INSTANCE_URL` (`https://<host>`, with one host) | `command` or `file` needed; also logs podman and docker into the server (`registry`) |

`hosts`, `env` and `headers` add to those of the service. The secret comes from:

- `file`: read again every minute,
- or `command`: an argument list run without a shell, with empty stdin and 30 s at most; run again
  every hour, and right away when the service answers 401.

A secret that could not be read (not logged in on this computer, password manager locked) is tried
again after a minute, then after twice as long each time. Until then the VM keeps using the secret
read last, if there is one; `kastl status` shows the failure. To take a secret away from a running
VM, remove the credential from the override and restart the VM.

`refresh: 10m` changes the interval. `kastl start` runs each command once in your terminal first,
so a password manager can ask to be unlocked. `kastl status` shows each credential and whether its
secret is ready (`Inject:`).

How it works and what it covers:

- The secret is put into the `Authorization` and `X-Api-Key` headers and the configured `headers`,
  also inside Basic credentials as git sends them
  (`https://x-access-token:$GH_TOKEN@github.com/…`). This happens only for HTTPS on port 443 to the
  credential's hosts. Nothing else is changed, the URL and the request body never.
- git sends the placeholder once it is the password for the server. For Gitea, for example, run
  once in the VM: `git config --global credential.https://git.example.com.helper '!f() { echo
  username=<your user>; echo "password=$GITEA_TOKEN"; }; f'`. `tea` works without `tea login` (it
  reads `GITEA_TOKEN` with `GITEA_INSTANCE_URL`), as do API calls with `$GITEA_TOKEN`
  (`Authorization: token …` or `Bearer`).
- For these hosts the proxy terminates TLS with a certificate authority of its own per VM, which
  the VM trusts (installed into the system store, `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE` and
  `REQUESTS_CA_BUNDLE`). Its name constraints limit it to the credential hosts and their
  subdomains, and its key stays on the host. Programs with their own CA list (e.g. pinned
  certificates) fail for these hosts; images without a CA store need `ca-certificates`.
- In answers from these hosts, the secret is replaced by the placeholder again. WebSocket
  connections that carry a credential are refused, since the proxy cannot check them.
- Credentials turn on the egress proxy also without a host list: the VM then reaches all hosts as
  with `internet: true`, the credential hosts through the proxy. With a host list, the credential
  hosts are reachable even if the list does not name them.
- Requests that carry credentials of their own instead of the placeholder pass unchanged: a
  credential keeps your secret out of the VM, it does not restrict which account the VM uses on
  its hosts.

> [!WARNING]
> The VM can use a credential while it runs (send requests to its hosts), but not read or copy it.
> Grant only what the VM needs: for example a fine-grained GitHub token for one repository rather
> than your `gh` login.

#### Container registries

With `registry: true` (default for `gitea`), podman, buildah, skopeo and docker in the VM are
logged into the credential's hosts. kastl writes `~/.config/containers/auth.json` and
`~/.docker/config.json` with the placeholder as password, so `podman pull` and `podman push` work
without `podman login`:

```yaml
credentials:
  gitea:
    service: gitea
    hosts: [git.example.com]       # Gitea's registry runs on the same host
    file: ~/.secrets/gitea-token   # a token with the package scope (read, or write to push)
  harbor:                          # any registry with token authentication
    hosts: [harbor.example.com]
    registry: true
    username: robot$ci             # sent with the secret; default kastl
    file: ~/.secrets/harbor
```

Registries trade the credentials for a token of their own (Gitea's is valid for 24 hours). That
token would be a credential in the VM too, so the proxy keeps it on the host as well: the VM gets a
placeholder for it, which the proxy replaces on the way to the registry.

- Your other entries in these files stay; kastl's own entries go when the credential goes.
- A `credsStore` in `~/.docker/config.json` makes docker ignore them.
- The registry must use HTTPS on port 443, like every credential. If its token endpoint (the
  `realm` of its 401 answer) is on another host, e.g. Docker Hub's auth.docker.io, put that host
  into `hosts` as well.

### Host ports

`network.hostPorts` in the local override lets the VM reach services on your computer's
`127.0.0.1`, e.g. a local LLM server, at `host.kastl.internal`:

```yaml
network:
  hostPorts: [11434]     # in the VM: http://host.kastl.internal:11434
```

Only the listed ports are reachable (never the SSH and forwarded ports of any kastl VM), with or
without internet. Containers inside the VM do not see the name; they can use the VM's network
(`--network host`).

> [!WARNING]
> A host port that leads to a proxy lets the VM past the host list.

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
  internet: [github.com, registry.npmjs.org]  # only these hosts (see Only some hosts)
  forwardPorts: [3000, "9000-9010"]  # in addition to the project's ports (ranges inclusive)
  hostPorts: [11434]       # your computer's 127.0.0.1 at host.kastl.internal (see Host ports)
  allowPrivate:            # private/VPN destinations the VM may reach (see Network)
    - git.intern           # host name (resolved on the host at start), IP address or
    - 192.168.1.0/24       # CIDR prefix
env:
  GOMAXPROCS: "8"          # merged with the project's env, these values win
credentials:               # tokens the VM uses without holding them (see Credentials)
  claude:
    service: claude
mounts:                    # in addition to the project's mounts
  - source: ~/datasets     # any host directory (absolute or ~/), must exist
    target: /data          # absolute, or relative to the repository in the VM
```

What the override can do:

- **override:** `vm.cpus`, `vm.memory`, `vm.rootDisk`, `vm.dataDisk`, `vm.gpus` ([GPU
  passthrough](#gpu-passthrough-nvidia)), `ssh.port`, `network.internet` (a list or `false`, see
  [Only some hosts](#only-some-hosts)), `network.forwardPorts`, `network.allowPrivate` (added to
  the project's) and `env`;
- **add** (only here, never in the project): `mounts`, `network.hostPorts` and `credentials`.

All options with explanations, including every credential setting:
[.kastl/override.sample.yaml](../.kastl/override.sample.yaml).

Changes apply on the next `kastl start` or `kastl restart`.

An active override is shown by `kastl list` (column OVERRIDE), `kastl status`, `kastl start` and
`kastl ui` (⚙, edit with `c`). ↻ in `kastl ui` and "Pending" in `kastl status` mark a running VM
whose CPUs, memory, nesting, mounts, internet access, `allowPrivate`, credentials, host ports, GPUs
or data disk change on restart. An invalid override stops `kastl start` and `kastl build` until it
is fixed. `kastl destroy` keeps the override; `kastl prune`, and `kastl destroy` of a VM without a
project, remove it.

An override belongs to its project folder, recorded next to it as `<vm-id>.workspace`. If another
project later gets the same VM ID (same `name` after a `kastl destroy`), the override is not
applied, and `kastl start` stops until `kastl config edit` takes it over: it may hold secrets in
`env`.

### Data disk size

A larger `vm.dataDisk` in the override grows the existing data disk on the next start; the VM
extends `/home` on boot. Disks never shrink.

A larger value in `.kastl/config.yaml` grows the disk only once you confirm it: it may come from a
commit of the VM, and it bounds how much host disk space the VM may fill. `kastl start` and
`kastl restart` ask in a terminal (`--grow-data-disk 10G` confirms that size without asking,
`--keep-data-disk` keeps the size); `kastl ui` asks in a dialog.

### Mounts

Mounts of the override may share host directories outside the project, read-only by default. They
must not be the project folder, contain it or lie in its `.git` or `.kastl`. Nor may they be,
contain or lie in kastl's own directories (`~/.local/share/kastl`, `~/.config/kastl`,
`~/.cache/kastl`, the runtime directory).

> [!WARNING]
> A writable mount must not contain a git repository: the VM could plant hooks that git runs on
> the host. `kastl start` refuses a mount that contains a `.git`, a bare repository or a worktree.
> While the VM runs, kastl renames repositories that appear in it (`.git` → `.git.kastl-blocked`,
> the `HEAD` of a bare one → `HEAD.kastl-blocked`) and warns in `kastl status` and `kastl ui`. This
> also happens when you create one there yourself: kastl cannot tell who did.

kastl watches every directory of a mount with inotify to pass host changes to the VM. For large
trees, raise `fs.inotify.max_user_watches`. The limit is shared with editors and other tools; when
it is reached, further directories are not reported, and `daemon.log` says so.

## GPU passthrough (NVIDIA)

A VM can get an NVIDIA GPU of the host (Turing or newer: RTX 20xx, T4 and later) for CUDA, Vulkan
and video (NVENC/NVDEC). The project only declares the need; the host decides which GPU a VM gets:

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
(`kastl config edit`: `vm.gpus: ["02:00.0"]`), never in the repository. A GPU goes to one running
VM at a time.

The pool is what root bound to `vfio-pci`. A commit can ask for a GPU (`vm.gpu`, flagged in the
merge review as a change in `.kastl/`), but it can never reach a device you did not set up.

### Image and driver

The image needs glibc (Debian, Ubuntu, Fedora …) and brings the CUDA toolkit or runtime it wants,
e.g. a `pytorch/pytorch:*-cuda*` or `nvidia/cuda` image (see
[examples/pytorch-cuda/](../examples/pytorch-cuda/)), but **no NVIDIA driver package**.

The driver comes from kastl: one pinned driver version (newer drivers run older CUDA versions),
whose open kernel modules are built and signed together with the guest kernel, plus the CUDA,
Vulkan, OpenGL/EGL and NVENC/NVDEC driver libraries, `nvidia-smi` and the GSP firmware. Together
they form the GPU bundle, a squashfs image that the VM gets read-only at `/usr/local/nvidia`. That
is the layout of the NVIDIA Container Toolkit, so CUDA images find `lib64/` through their
`LD_LIBRARY_PATH`; kastl also registers it with `ldconfig` and links `nvidia-smi` into
`/usr/local/bin`.

#### Vulkan and OpenGL

For graphics the image brings only the loaders and the two X11 libraries NVIDIA's Vulkan driver
links against, also without any display (Debian: `libvulkan1`, `libegl1`, `libgl1`, `libx11-6`,
`libxext6`; `vulkan-tools` for `vulkaninfo --summary`, which should list the NVIDIA driver; if it
lists only `llvmpipe`, `VK_LOADER_DEBUG=driver vulkaninfo` names a missing library). On every
boot kastl links the Vulkan ICD (`/etc/vulkan/icd.d/kastl-nvidia.json`) and the EGL vendor file
(`/etc/glvnd/egl_vendor.d/10_kastl-nvidia.json`) into the image; both name the libraries in the
bundle by their absolute path. If the driver did not load (`kastl status` shows a GPU warning),
they are left out and Vulkan and EGL fall back to Mesa. Do not add an `nvidia_icd.json` of your
own: the GPU would be listed twice.

- Vulkan works with and without a display: offscreen, and presenting to an X server in the VM
  (Xvfb, a VNC server). The VM has no monitor output.
- EGL works without a display (device or surfaceless platform: headless rendering).
- GLX (OpenGL through an X server) follows the X server, and the X servers in a VM are not
  NVIDIA's: OpenGL windows render in software (Mesa). Use Vulkan for the GPU.
- `nvidia-drm` is not part of the bundle (the guest kernel has no DRM): no Wayland compositor and
  no GBM on the GPU.

#### Containers

Containers in the VM (podman 4.3 or newer, also rootless) get the GPU through CDI; the image needs
no `nvidia-container-toolkit`. On every boot kastl writes the spec
`/var/run/cdi/kastl-nvidia.json` (device nodes, the bundle read-only at `/usr/local/nvidia` and
the Vulkan and EGL files at the paths above):

```sh
podman run --rm --device nvidia.com/gpu=all docker.io/nvidia/cuda:13.0.0-base-ubuntu24.04 nvidia-smi
```

`nvidia.com/gpu=0` selects one GPU by its minor. CUDA images (`nvidia/cuda`, `pytorch/pytorch`)
find the libraries and `nvidia-smi` through their `LD_LIBRARY_PATH` and `PATH`; other glibc images
need `-e LD_LIBRARY_PATH=/usr/local/nvidia/lib64` and `/usr/local/nvidia/bin/nvidia-smi`, also
for Vulkan and EGL (the loader finds the driver, the driver its own libraries only through the
path), plus the loaders and X11 libraries above.

### The GPU bundle

The bundle (~270 MiB) is not part of the `kastl` binary. kastl uses only the bundle whose SHA256 is
built into it, and looks for it in this order:

1. `/usr/lib/kastl/gpu/` (installed by the host OS) or `~/.local/share/kastl/gpu/`;
2. next to the `kastl` binary (`task build` puts it into `bin/`), from where it is copied to
   `~/.local/share/kastl/gpu/`;
3. for a released `kastl`, downloaded from its release on `kastl start` (`kastl gpu fetch` does so
   explicitly; `KASTL_GPU_BUNDLE_URL` sets another URL).

Size and SHA256 are checked before the bundle is used. `kastl prune` removes bundles of other builds
from `~/.local/share/kastl/gpu/` (and its own when `/usr/lib/kastl/gpu/` has it); `kastl start` and
`kastl gpu fetch` only remove leftovers of interrupted downloads.

A self-built `kastl` has no release to download from. Installed elsewhere than `bin/`, it finds its
bundle only if you install that too:
`sudo install -D -m 0644 -t /usr/lib/kastl/gpu bin/kastl-gpu-*.img`.

### Host setup

Once: enable the IOMMU (`intel_iommu=on` or `amd_iommu=on` on the kernel command line, VT-d/AMD-Vi
in the firmware), be in the group `kvm`, then run:

```sh
sudo kastl gpu setup 02:00.0          # --undo gives it back (also when the GPU is gone)
```

Run it again after updating kastl, so the rules are rewritten. Log in again afterwards.

> [!IMPORTANT]
> As root, kastl only runs a root-owned binary, e.g. `/usr/local/bin/kastl` after
> `sudo install -m 0755 bin/kastl /usr/local/bin/kastl`. A binary that your user, or a VM through a
> writable mount like `bin/` of a build, can replace would get root with the next `sudo`.

What it does:

- Binds the GPU and every other device of its IOMMU group (e.g. its HDMI audio) to `vfio-pci`, now
  and from boot on (udev rule with `driver_override`, `vfio-pci` in `modules-load.d`). While the GPU
  is in use (monitor, sound server on its HDMI audio, display manager, `nvidia-persistenced`, CUDA
  programs), it only writes the files, and the binding follows with the next reboot.
- Gives the group `kvm` access to `/dev/iommu` and `/dev/vfio/devices/vfio*`.
- Lifts the locked-memory limit (`limits.d`, `LimitMEMLOCK` of the systemd user manager): the whole
  VM memory is pinned for DMA, so `vm.memory` is fully used from the start.
- Makes sure no other driver grabs the devices first. Before any driver that could take one of them
  loads (nvidia, nouveau, nova_core and whatever matches the devices, e.g. `snd_hda_intel`), a
  `softdep` in `modprobe.d` sets their `driver_override`, whichever way the driver is loaded
  (`modules-load.d`, udev, a dependency). The udev rule alone would come too late when the driver
  loads before the device's own udev event.
- Only changes files it wrote itself: `/etc/udev/rules.d/90-kastl-gpu.rules`,
  `/etc/modules-load.d/kastl-gpu.conf`, `/etc/modprobe.d/kastl-gpu.conf`,
  `/etc/security/limits.d/90-kastl-gpu.conf`,
  `/etc/systemd/system/user@.service.d/90-kastl-gpu.conf`.

Caveats:

- A driver it cannot cover (loaded by the initramfs, e.g. nvidia with early KMS, or built into the
  kernel) takes the GPU first. The udev rule then rebinds it during boot, which can hang while
  something (plymouth) already uses the GPU: keep GPU drivers out of the initramfs. A device that
  was probed before the rule and left without a driver is probed again.
- An unused GPU stays powered (`vfio-pci disable_idle_d3=1`, `d3cold_allowed=0`, a few watts):
  some boards and NVIDIA GPUs never wake up from D3cold, and the VM then gets a GPU that reads as
  absent. The module option applies to every device at `vfio-pci` on the host; if your initramfs
  loads `vfio-pci`, regenerate it after the setup.
- Take a GPU without a monitor: the host cannot use it any more.
- `kastl gpu list` and `kastl start` say what is missing, including a GPU that lost power and no
  longer responds (reboot the host).

### Security

The guest controls the GPU, isolated by the IOMMU. Its kernel only loads modules signed during
kastl's build (the private key is deleted right after signing), and module loading is locked once
they are loaded; VMs without a GPU lock it before boot.
