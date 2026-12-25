# CLAUDE.md

`kastl` runs every project in its own [Cloud Hypervisor](https://www.cloudhypervisor.org/) VM.
The repository lives in the VM as a **git copy**; results come back to the host with `git fetch`
over a local SSH port and are merged after review. Editors (Zed) connect via SSH. Everything is
rootless. User docs: [README.md](README.md) and [docs/guide.md](docs/guide.md). Open work:
[TODO.md](TODO.md).

This project is developed inside its own kastl VM (`.kastl/config.yaml` with `vm.nested: true`), so
the end-to-end tests can boot real VMs. Only `bin/` is mounted from the host; everything else in
the VM is the git copy.

## Commands

```sh
task build          # kernel + cloud-hypervisor in pinned containers, then bin/kastl (embedded assets)
task test           # all tests: test:go, test:embedded, test:e2e
task test:go        # go test ./...  (fast, no build, no assets)
task test:e2e       # tests/: boots real VMs (needs /dev/kvm, podman, passt, virtiofsd, internet)
task clean          # remove all build outputs
task third-party:vendor   # only when bumping cloud-hypervisor: fetch source, verify signature, commit
task third-party:pin      # only when bumping kernel/e2fsprogs: verify signature + commit, print SHA256
task release        # bin/release/<version>: kastl + GPU bundle + SHA256SUMS for upload by hand;
                    # version = git tag, plus commit hash if not on the tag or uncommitted changes
task release:sign   # on the host with the release key: SHA256SUMS.sig (ssh-keygen -Y sign,
                    # namespace "file"), checked against release-signers; README pins that key
task website:serve  # kastl.dev on http://127.0.0.1:8080/ (forwarded), rebuilt on reload
task website:test   # website generator tests, link check, pages in headless Chromium
```

The website ([website/README.md](website/README.md), own Go module) renders `docs/guide.md`,
`docs/architecture.md`, `.kastl/config.sample.yaml` and `.kastl/override.sample.yaml` as its docs
pages and deploys on every push to `master` that touches them. Its build fails on relative links
to missing files and on broken anchors, so renaming a heading means updating the links to it. Its landing page repeats parts of
the README (install, commands, security model): change both together. Its command list mirrors
`kastl help`: update it when a command or its description changes.

Release trust: `kastl` holds the GPU bundle's SHA256, so `SHA256SUMS.sig` covers everything. A new
release key must change `release-signers` and the key and fingerprint in the README together (the
website reads both from `release-signers`).

Run a single e2e test: `go test -tags e2e -v -count=1 -run TestVM/push ./tests/`.
`KASTL_E2E_KEEP=1` keeps the temporary home (VM state, logs); `KASTL_E2E_BIN` tests another binary.

## Architecture

The details (daemon, guest agent, networking, repository copy, images, mounts, GPU passthrough,
vendoring, CLI/TUI) are in [docs/architecture.md](docs/architecture.md). Read the section of the
area you change before changing it, and keep it in sync with the code.

```
Host                                          VM (Cloud Hypervisor)
─────────────────────────────────────         ──────────────────────────────
kastl daemon (one per VM, closer-managed)
 ├─ cloud-hypervisor  ── virtio-blk ────────▶ root  (from the Containerfile, rebuilt by kastl build)
 │                    ── virtio-blk ────────▶ data  → /home (persistent, repository copy)
 │                    ── virtio-blk (ro) ───▶ seed  (JSON: user, keys, env, network, mounts …)
 │                    ── virtio-blk (ro) ───▶ GPU bundle → /usr/local/nvidia (only with GPUs)
 │                    ── VFIO (iommufd) ────▶ passed-through NVIDIA GPUs (vm.gpus of the override)
 ├─ pasta ▸ netns+nftables ▸ passt (vhost-user) ▶ eth0 (network.internet: true)
 │                         ▸ egress proxy ◀─ vsock ─ kastl-agent ◀ kastl0 (host list/credentials)
 ├─ TCP 127.0.0.1:<port> ── vsock ─────────▶ kastl-agent ─▶ sshd 127.0.0.1:22 / forwarded ports
 ├─ virtiofsd × n ────── virtiofs ──────────▶ mounts of project subfolders (default read-only)
 └─ control.sock ─ kastl mount ─▶ virtiofsd + vm.add-fs (hot-plug) ▶ /mnt/host/<name> (read-only)
```

## Security model (do not weaken)

The VM and everything coming from it is **untrusted**: repository content, commits, branch names,
guest API answers, and `.kastl/config.yaml` itself (it comes back with `kastl fetch`).

- The repo config can never run host commands (only `run.onCreate`/`run.onStart` in the VM), never
  substitute host variables (`${localEnv:…}` stays literal), and only reference host paths inside
  the project folder, also after resolving symlinks (`build.*`, `vm.kernel`, `mounts[].source`).
- Mounts must not be or contain the project folder itself, `.git` or `.kastl`, nor be, contain or
  lie in kastl's own directories (`workspace.kastlDirs`, also for repo mounts: a project folder may
  contain them, e.g. a project at `$HOME`); absolute targets must not be `/`, `/home` or system
  directories. Names are compared case-insensitively and paths also by identity (`os.SameFile` on
  every ancestor, `config.protectedAncestor`), so `.GIT` on exFAT/NTFS/SMB/casefold or a bind mount
  does not bypass them. Sources (repo and override together) must not be the same if one of them is
  writable, and no source may lie inside a writable one (a writable source inside a read-only one is
  fine; `validateMounts` lexically, `Config.MountSource` resolved). No source may be or lie in any
  `.git`, nested repositories included, also read-only. Writable mounts let the VM change host files
  without review — meant for ignored build output. A Git repository in a writable mount would let
  host tools (prompts, editors) run its VM-written config: `kastl start` refuses writable sources
  with a `.git`, bare repository or worktree (`config.MountSource`, `requireNoRepositories`), and
  the daemon renames those that appear while the VM runs (`internal/gitguard`: `.git` →
  `.git.kastl-blocked` plus its content disarmed, bare `HEAD` → `HEAD.kastl-blocked`; the share root
  is opened once at daemon start without following symlinks (`gitguard.Open`) and all access goes
  via descriptors below it: depth-first, one `openat2` per directory relative to its parent, at most
  32 descriptors, entries read in chunks (getdents64), cancelled with the guard; host mounts inside
  the share are entered (virtiofsd serves them). A directory is a repository if `HEAD` exists plus
  `commondir`, or `objects` and `refs` (any file type: Git only checks `access(X_OK)`); names are
  compared with Unicode simple case folding ignoring zero-width code points, across all case
  variants, and each directory is also probed for the exact names. After 10 numbered
  `.kastl-blocked` names a random `.kastl-blocked-<hex>` is used, so renaming never gives up. A
  directory the host user owns but cannot read or search gets u+rx (u+wx only for the rename,
  restored after), also every owned directory above it; other unreadable ones are probed by name
  with `fstatat` and reported; directories that cannot be opened or read are reported and the check
  goes on, only a failure on the share root ends it; directories whose relative path is 4095 bytes
  or more are neither watched nor checked (Git cannot use them: getcwd fails)) and records a
  warning: renames and failures are one counting warning per share, so guest-triggered warnings
  never crowd out host warnings (the daemon log gets the first 20 per share, then a summary per
  minute; guest-triggered `warnings.json` writes at most once a second). Bare-repository caches
  (Go's VCS cache, cargo `git/db`) therefore do not belong in writable mounts. The guard runs
  independently of change forwarding and until the guest is gone. Once the initial watch walk
  finished (`Tree.Ready`), the daemon checks the whole share once (entries created before their
  directory was watched produce no event). A permission change of a directory (`IN_ATTRIB`) makes it
  check that subtree, and the watch retries the directories below it that it could not open
  (`fswatch`). Event batches that queued up during a check are merged into one round
  (`drainBatches`, ≤ 16384 events): each tree is walked once however often the guest touches it, and
  no time-based limit delays the check; while a watch limit or any directory that cannot be opened
  (no permission) leaves the share incompletely watched (`Tree.Incomplete`), or the watch could not
  start or ended (warning; checked at once then), the daemon checks it completely every 10 s, at
  least 9 times as long as the last check took apart.
- `network.allowPrivate` may also be set in the repo config (a deliberate decision: shared
  exceptions such as the internal Git server for everyone on a project). A VM can therefore add
  exceptions to the private network filter by a commit; the only guard is the ⚠ on `.kastl/` in
  the merge review. Entries are validated strictly (prefixes at most /8 resp. /16; IPv6 entries
  must not contain `::ffff:0:0/96`, `64:ff9b::/96` or `64:ff9b:1::/48`, and entries inside a
  NAT64 range must be at least /104, i.e. an IPv4 /8; host names without wildcards).
- Unknown config keys are rejected. Host-only settings belong in the local override
  (`$XDG_CONFIG_HOME/kastl/vms/<id>.yaml`: `vm.cpus/memory/rootDisk/dataDisk`, `ssh.port`, extra
  `network.forwardPorts`, extra `network.allowPrivate`, a narrowing `network.internet` list or
  `false`, `network.hostPorts`, `credentials`, `env`, extra `mounts`), which neither the VM
  nor a commit can write. Override mounts (`Mount.Host`, `yaml:"-"` so the repo config cannot set
  it) take absolute host sources anywhere (`hostMountSource`: must exist, never the project folder,
  above it or in its `.git`/`.kastl`, never in, at or above kastl's own directories
  (`workspace.kastlDirs`: VM state, runtime, overrides, asset cache; else a VM could edit its
  override and mount anything); writable ones must not contain a git repository). An invalid
  override only blocks `start`/`build`. An override applies only to the project recorded in
  `<id>.workspace` next to it (`config.LoadBoundOverride`): IDs are reused after `destroy`, its
  `env` must not follow.
- Credentials (`credentials`, override only) are the one place where configuration runs host
  commands: `command` is an argument list (no shell, stdin `/dev/null`, timeout) run by the daemon,
  and once by `kastl start` with the terminal attached. That is acceptable only because neither the
  VM nor a commit can write the override; never accept such a setting from the repo config. Secrets
  never enter the VM: it holds placeholders, the egress proxy (a separate process in the sandbox,
  never the daemon, parses the guest's traffic) replaces them only in requests over TLS to the
  credential's hosts (request `Host` must equal the SNI), and masks secrets in answers. The
  proxy's CA is per VM, name-constrained to the credential hosts and their subdomains (critical,
  all IPs excluded; X.509 cannot express exact names), its key stays on the host. Claude and Codex
  logins live in `$XDG_DATA_HOME/kastl/credentials` (inside `kastlDirs`); a VM's login is stored
  only while none is, so a VM cannot swap the account under the others. Codex's access token goes
  only to the paths of chatgpt.com it needs (`codexPathAllowed`), never to the rest of the ChatGPT
  account, and its ID token is never exchanged for an API key. Host-side error details (paths,
  credential command output) stay on the host. Tokens a container registry hands out for a
  secret are kept on the host as well (placeholders in the VM, `egress/registry.go`).
- With a host list the egress proxy decides by host name (SNI, HTTP `Host`), never by the address
  the guest chose, and dials names it resolved itself (without a list, credentials only, it
  connects to the guest's address except for TLS to credential hosts); a host must match every list (repo and override), so a commit
  can only narrow the override's list (a list only in the repo config is the VM's to change, ⚠ in
  the merge review). Exception: the hosts of the override's credentials are always reachable
  (the override names them; a host list need not repeat them). Its status file is untrusted for
  `kastl status` (termsafe).
  `network.hostPorts` never reaches the SSH or forwarded ports of any kastl VM (`start` and the
  daemon per connection, `state.Roots.OtherVMPorts`).
- VM identity is bound to the workspace path (`<data>/workspace`): `name`, `name-2`, … for further
  clones. A bound ID is never handed to another project, so a commit cannot take over a foreign VM.
- Every guest-provided string printed to a terminal (diffs, commit messages, authors, paths, branch
  names, guest warnings) goes through `internal/termsafe` (control and bidi characters → visible
  placeholders; blocks OSC 52, screen faking, Trojan Source). `kastl log`/`kastl diff` render git's
  plain output themselves (`review.Render*`), neutralize every line, add their own colors and
  only then page it, so neither pipes nor pager settings (`LESS=-r`) pass guest sequences through.
- Guest output stored on the host is limited in size: the console log (read by the daemon from
  cloud-hypervisor's console socket, never written to) and the daemon log (the output of the daemon
  and its children, piped through the daemon) go through `internal/logcap` (16 MiB each, beginning
  and newest output kept). Never let a guest-fed file in the runtime directory (a tmpfs) grow
  unbounded.
- Hooks and config of the VM repository never run on the host; the host only fetches.
- SSH: kastl generates client and host keys itself and pins the host key (no TOFU). Generated SSH
  files start with `sshcfg.GeneratedHeader`; cleanup only touches files with that header.
- Keys of other computers come from the host only (`$XDG_CONFIG_HOME/kastl/authorized_keys`,
  written by `kastl __remote-authorize` over an SSH login), never from the repo config; plain keys
  without options. The SSH login on the desktop stays the only gate to its VMs.
- `kastl mount` (runtime mounts at `/mnt/host/<name>`, hot-plugged virtiofs) is host-initiated
  only, over the daemon's control socket (0600, never a `vsock.sock_<port>` name, which a guest
  connection would reach); there is no guest API to request one. Read-only always, never stored,
  at most 8, sources checked like override mounts plus never at or inside a writable share
  (`config.RuntimeMountSource`). Cleanup never depends on the guest: on any timeout, error or wrong
  answer the daemon removes the device, stops virtiofsd and its forwarding itself; device IDs come
  from a counter and are never reused. The agent's in-use answer is advisory, never a guarantee.
- `kastl cp` copies from the host into the VM only (the other direction would bypass the merge
  review) and never hands over kastl's own directories (`config.OutsideKastlDirs`, and by identity
  for every directory of the tree). A source may lie in a folder a VM writes to, so it never goes
  where a symlink leads unasked: symlinks are copied as links, also one named on the command line
  (`-L` copies its target, and follows links only inside the source tree), and every entry is
  reached through an `os.Root` of the source, so a directory swapped for a symlink during the copy
  cannot lead out of it (`internal/filecopy`).
- Device passthrough comes from the host only: GPUs pinned in the override (`vm.gpus`) or picked
  from those root bound to `vfio-pci` (`kastl gpu setup`); the repo config can only declare
  `vm.gpu`, i.e. ask for one of those (a `.kastl/` change, ⚠ in the merge review), never name a
  device. The guest kernel loads only modules signed during
  kastl's build (key deleted after signing) and locks module loading at boot.
  `vm.nested` is still allowed in the repo config.

## Vendoring

All pins are in `third_party/Taskfile.yml`, verified by signature and commit
([docs/architecture.md](docs/architecture.md#vendoring-and-embedding)). cloud-hypervisor is
vendored as source; the kernel.org tarballs (kernel, e2fsprogs) and the NVIDIA runfile are never
committed but downloaded by `task build` into `build/` and checked against their pins (tarballs:
SHA256, GPG signature by a pinned fingerprint, commit; never weaken one of these checks). Bumping a
version: change the pins (kernel/e2fsprogs: version and commit, then `task third-party:pin` prints
the SHA256 to pin after verifying signature and commit; cloud-hypervisor: `task third-party:vendor`),
`task build`, then
`KASTL_CLOUD_HYPERVISOR=internal/embedded/assets/cloud-hypervisor go test ./internal/vm/` (checks
the CLI arguments against the real binary, no KVM needed). The FUSE patch in
`third_party/linux/patches/` must still apply on every kernel bump (the build fails otherwise).

## Code layout

```
cmd/kastl/            CLI (grumble), daemon mode, TUI backend (ui.go)
cmd/agent/            guest init (PID 1), embedded into kastl
cmd/lfs-transfer/     git-lfs-transfer server for the guest, embedded into kastl
cmd/pack-assets/      compresses the embedded assets (task build)
cmd/gpu-bundle/       names the GPU bundle, records its description for kastl (task build)
internal/config/      .kastl/config.yaml and local override: parsing, defaults, validation (untrusted)
internal/state/       data/runtime paths, keys, disks, workspace binding, VM IDs, ports
internal/seed/        seed format host → guest, shared constants
internal/image/       Containerfile → OCI → ext4 root disk, image names/label, kernel selection
internal/vm/          cloud-hypervisor binary selection, arguments, REST client
internal/embedded/    embedded assets (cloud-hypervisor, vmlinux, kastl-agent, git-lfs-transfer, e2fsck)
internal/vmnet/       passt, pasta namespace, blocked ranges   internal/vmfs/   virtiofsd
internal/netfilter/   nftables filter + routes in the passt namespace (not linked into the agent)
internal/egress/      egress proxy (host lists, DNS, credential injection, Claude/Codex login), its CA
internal/vsock/       hybrid vsock dialer and pipe
internal/daemon/      supervisor (closer), port forwarding, host route watcher, mount change watcher
internal/agent/       guest init implementation          internal/agentclient/ host client for it
internal/sshcfg/      SSH config, known_hosts, ssh invocations
internal/gitsync/     repository copy, push/fetch/merge, LFS, upstream status
internal/gitguard/    finds and renames Git repositories in writable mounts (host side)
internal/filecopy/    transfer format of kastl cp: header, tar of host files (host-side checks)
internal/fswatch/     inotify tree watch of mount sources
internal/inventory/   overview of all VMs/images, resources, prune, GPUs in use
internal/gpu/         GPU bundle (find, verify, download), host GPUs for VFIO (sysfs), memlock, root setup
internal/lfstransfer/ git-lfs pure SSH protocol server
internal/review/      review data model: commits, files (sensitivity), diff parser, word diff
internal/termsafe/    neutralizes control/bidi characters in untrusted terminal output
internal/logcap/      size-limited log files (daemon and console log)
internal/tui/         merge review and overview (Bubble Tea)
docs/                 guide.md (user guide), architecture.md (design), logo for the README (copies)
tests/                end-to-end tests with real VMs (build tag e2e)
website/              kastl.dev: static site generator, templates, browser tests (own go.mod)
third_party/          vendored sources, pins, build scripts (kernel, NVIDIA modules + GPU bundle)
```

## Tests

- Unit tests next to the code, table-driven, `testify` (`assert`/`require`). Always test error
  paths. Tests that need real tools are opt-in:
  `KASTL_CLOUD_HYPERVISOR=<binary> go test ./internal/vm/`.
- `tests/` (tag `e2e`) drives the built `bin/kastl` against throwaway projects with a small alpine
  image. `TestMain` points `HOME`, the XDG directories, podman storage and git config to a temp dir,
  so the user's VMs, images and `~/.ssh` are never touched; cleanup uses `podman system reset`.
  Steps of one VM run in order and stop at the first failure; on failure the daemon and console logs
  are printed. Add a step there when a feature can only be verified with a real VM. `TestVM`,
  `TestVMLifecycle`, `TestVMPodman` and `TestVMOffline` run in parallel with their own VMs and
  take about equally long (~40 s); put a new step where it keeps them balanced, and keep new
  top-level tests independent. Package installation lives in cached base images (`TestMain`
  builds them once, saves them to `~/.cache/kastl-e2e-images/`, keyed by their Containerfiles,
  rebuilt after 7 days; `KASTL_E2E_IMAGE_CACHE` moves the cache): project Containerfiles only add
  `USER`/`WORKDIR`, so tests need no package downloads. `TestMain` shortens daemon timers via the
  host env (`KASTL_GUEST_SHUTDOWN_TIMEOUT=10s`, `KASTL_CLOCK_SYNC_INTERVAL=5s`, written into the
  daemon spec by `kastl start`; never config).
  While iterating, run only the affected steps (`-run 'TestVM/(start|<step>)$'`; later steps may
  depend on earlier ones), the full suite once at the end.

## Code conventions

Go (code, comments, commit messages and all docs in English):

- Declare `err` on its own line, never `if err := f(); err != nil`. Wrap with context:
  `fmt.Errorf("read config %q: %w", path, err)`. Ignore errors only with `_ =` and a comment why.
- Doc comments on all exported identifiers, starting with the name. Descriptive names, no
  abbreviations. Small interfaces where they enable tests (e.g. `tui.Backend`, `ImageStore`).
- Imports: stdlib, third-party, local (`github.com/kastl-dev/kastl/...`). No package-level mutable
  state; no `panic` in production code.
- `github.com/desertbit/closer/v4` for lifecycles: embed `closer.Closer` first, take it as the first
  constructor parameter, scope constructors with `closer.HookWithErr`, spawn goroutines with
  `closer.Routine`. Pass the embedded closer (`c.Closer`), not the struct, to `closer.Routine`,
  `closer.Hook` and `closer.Block` — they type-assert and panic otherwise.
- Untrusted output → `termsafe`. New config options: decide whether the VM may set them (repo
  config) or only the host (override); validate strictly.
- Commits: imperative summary line, body explaining why; keep docs/architecture.md and TODO.md in
  sync and tick off TODO items with a note on how they were verified (e.g. "(e2e)").
- Every code change that users can notice (commands, flags, config options, keys, UI actions,
  behavior) updates in the same change: the website (landing page
  `website/site/templates/index.html`; the docs pages come from `docs/guide.md`,
  `docs/architecture.md`, `.kastl/config.sample.yaml` and `.kastl/override.sample.yaml`, which
  `TestSampleOverride` keeps complete; the override template `config.OverrideTemplate` shows the
  same options), the `kastl help` texts of the commands, and the help overviews of the UI (`overviewHelp` in `internal/tui/overview_view.go`,
  `helpLines` in `internal/tui/merge.go`). Then run `task website:test`.
