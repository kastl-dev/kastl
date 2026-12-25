# kastl architecture

How kastl works in detail: the host daemon, the guest agent, networking, the repository copy,
images, mounts, GPU passthrough, vendoring and the CLI/TUI. The rules that must hold across all
of it are in the security model in [CLAUDE.md](../CLAUDE.md#security-model-do-not-weaken); user
documentation is in the [README](../README.md) and the [user guide](guide.md).

## Overview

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

- `kastl start` spawns the daemon (`kastl <daemon.Arg> <spec>`) that supervises cloud-hypervisor,
  passt, virtiofsd and the port listeners with `closer`. With a systemd user manager
  it runs in a transient user unit `kastl-vm-<id>.service` (`systemd-run --user`,
  `KillMode=mixed`, `TimeoutStopSec=60`; the caller's environment through a 0600 `EnvironmentFile`
  `<runtime>/daemon.env`, never on the command line, removed by the daemon once it runs, by kastl
  on a systemd-run failure and as a leftover by the next `kastl start`; variables
  systemd cannot represent are skipped with a warning): on host shutdown or logout only
  the daemon gets SIGTERM and stops the guest cleanly. As a plain process in the login session,
  systemd would SIGTERM cloud-hypervisor at the same time (like pulling the plug). Without
  systemd, with `KASTL_NO_SYSTEMD=1`, or if `systemd-run` fails (warning), it is a detached setsid
  process. The kastl VM of this project has no systemd, so e2e tests only cover the detached path.
- `kastl stop`: SIGTERM to the daemon → shutdown via the agent control API (vsock) → ACPI power
  button if the API is unreachable → cloud-hypervisor `vmm.shutdown` / kill.
  cloud-hypervisor runs with `--guest-shutdown-action exit-vmm` and `--guest-reset-action exit-vmm`.
  Budget: repo status 5 s + guest 30 s + VMM 10 s + helpers (stopped concurrently) 5 s = 50 s,
  within `TimeoutStopSec=60`. The agent's own steps (containers ≤ 10 s with `--time 7`, sshd ≤ 5 s,
  SIGTERM ≤ 5 s, SIGKILL ≤ 2 s) fit 22 s of the guest's 30 s and leave ≥ 8 s for sync/unmount
  (`daemonShutdownTimeout` in `internal/agent` mirrors `guestShutdownTimeout`).
- An interrupted boot (Ctrl-C during `kastl start`) waits up to 1m5s for the stop; a second Ctrl-C
  stops waiting.
- passt (through pasta) and virtiofsd are reaped by the daemon (`helper`): if one ends while the VM
  runs, the VM keeps running without that device (cloud-hypervisor does not reconnect vhost-user
  backends), and the daemon records a warning in `$XDG_RUNTIME_DIR/kastl/<id>/warnings.json` (unless
  the VMM exits within 2 s: a guest power off disconnects the backends first; shown by
  `kastl status` and as ⚠ in `kastl ui`; removed when the daemon starts and stops).
- State: `$XDG_DATA_HOME/kastl/vms/<id>/` (disks, keys, known_hosts, ssh_port, workspace binding,
  image.json, guest.json); `$XDG_RUNTIME_DIR/kastl/<id>/` (sockets, PID files, daemon.log,
  console.log, daemon.json); extracted assets in `~/.cache/kastl/embedded/<sha256>/`.
- Logs: the runtime directory is usually a tmpfs and part of each log comes from the guest, so
  both are limited to 16 MiB (`internal/logcap`: once full, the first quarter (ending at a line
  break), a line counting the dropped bytes and the newest half are written to `<log>.tmp` and
  renamed over the log, or, without room for that copy (a full tmpfs), written over the file
  itself; a log changed by someone else (emptied) starts over from its content; writes never
  block or fail their source). cloud-hypervisor serves the serial console on `console.sock`
  (`--serial socket=`); the daemon reads it into `console.log` (`readConsole`, reconnecting
  until the VMM exits) and never writes to it (guest input). cloud-hypervisor keeps up to 1 MiB
  while no reader is connected and drops the oldest output beyond that, so the guest never
  stalls. The daemon makes a pipe its `os.Stdout`/`os.Stderr`, which its logger writes to and
  cloud-hypervisor, passt, virtiofsd and the egress proxy get, and copies it into `daemon.log`
  (`daemon.CaptureOutput`). Its descriptors 1 and 2 go to `/dev/null`: the Go runtime writes a
  fatal error there with the world frozen, so a full pipe would hang the daemon; the error goes
  to the log file directly (`debug.SetCrashOutput`, renewed after each trim). If the daemon is
  killed, its children (stopped with it, `Pdeathsig`) lose their last output. `kastl start`
  renames non-empty logs of the last boot to `*.prev` (`keepPreviousLogs`), so a failed boot
  followed by a restart keeps its logs; `kastl status` and `l` in `kastl ui` show them.
- Disks: `root.img` recreated by every build (built as `root.img.tmp` and renamed once its
  metadata was read, then `image.json` is written; if that fails it is removed, so the metadata
  of the old disk never describes the new one); `data.img` created on the first start and
  initialized with the image's `/home` (content hash `ImageInfo.HomeHash` from the build, recorded
  in `<data>/home-hash`; start/status warn when a rebuilt image's `/home` differs);
  `seed.img` rewritten on every start. A larger `vm.dataDisk` of the local override grows
  `data.img` on start (`Paths.GrowDataDisk`, truncate, never shrinks); the agent extends the
  mounted ext4 with `EXT4_IOC_RESIZE_FS` after a clean `e2fsck` (`growFilesystem`). A larger
  value of the repo config (it may come from a VM commit and bounds the host disk space the VM
  can fill) grows the disk only once confirmed (`confirmDataDiskGrowth`, before build and stop):
  `kastl start`/`restart` ask on a terminal, `--grow-data-disk <size>` confirms without asking
  (must equal the config value, else ignored), `--keep-data-disk` declines silently, `kastl ui`
  asks in a dialog (`Resources.DataDiskGrowTo`, y/n) and passes one of them; otherwise a note.
  Nothing is written to the override: the grown disk is the record (a "no" is asked again).

## Guest agent (`cmd/agent`, PID 1, no systemd)

Static binary embedded into `kastl` and copied into the image. It mounts the API filesystems, reads
the seed, sets hostname/network/DNS, initializes `/home` on first boot, starts sshd, forwards vsock
ports to guest localhost, reaps zombies and shuts down cleanly. It also does what systemd would:
NOFILE limits (children 1024:524288; the agent re-executes itself once so the Go runtime keeps
524288 for itself, see `reexecWithFileLimit`), `/run/user/<uid>` + `XDG_RUNTIME_DIR`, cgroup
delegation to the login user (`kastl.user`), sysctl defaults + the image's `sysctl.d` (unknown keys
ignored), `e2fsck -p` of both disks (see below), tmpfiles, `/dev/log` to the console, `/dev/mqueue`,
a stable `/etc/machine-id`, the host time zone (zone file via seed if the image lacks tzdata),
Ctrl-Alt-Del off, ACPI power button, podman restart policies on boot and `podman stop` on shutdown
(which first lets a still running start at boot end and start nothing further, `containerRestart`),
daily `fstrim`/`/var/tmp` cleanup (depth ≤ 64, entries read in chunks)/logrotate, free page
reporting, zram swap (half the memory, zstd, `vm.swappiness=100`; no swap on disk, which would leave
guest memory on the data disk). Podman drop-in: `cgroupfs`, `file` events, `k8s-file` logs, nftables
firewall driver. Subordinate IDs for rootless podman (`login:100000:65536`, behind existing ranges)
unless `/etc/subuid`/`subgid` already name the user; a warning if podman lacks `newuidmap`.
`/dev/kvm`, `/dev/fuse`, `/dev/net/tun` are made usable by the login user. Image `ENV` goes to
`/etc/profile.d/` and sshd `SetEnv`. The daemon sets the guest clock via the agent (`POST /v1/time`)
after boot, every 60 s and after host resume.

Filesystem checks run in the guest, never on the host: both disks are written by the untrusted VM,
and e2fsck has had memory-safety bugs on crafted images. kastl installs a static e2fsck
(e2fsprogs, built by `task third-party:build:e2fsprogs`) as `/usr/local/sbin/kastl-e2fsck` and only uses that one. The kernel
mounts root read-only (`ro` on the cmdline, needs `CONFIG_BLK_DEV_WRITE_MOUNTED`); the agent mounts
only `/proc`, `/sys`, `/dev`, runs `e2fsck -p` on root and remounts it read-write. If e2fsck
repaired the mounted root (reboot bit), left errors on it (4), or corrected something and then
failed (1 plus a failure bit), whatever the failure bits, the root disk being disposable, the
agent powers off with an error (a guest reboot would end the VMM anyway) and the next start finds
a clean disk (`rootFsckError`). Failures that changed nothing (8, 16, 32, 128) are warnings. The
data disk is checked unmounted before `/home`. Uncorrected errors are warnings; the VM still
boots. Without a GPU bundle the agent removes leftovers of an earlier GPU boot from the root disk
(kastl's ld.so.conf entry + ldconfig, `nvidia-smi` symlink, CDI spec).

Agent HTTP API over vsock, used by the host: health and guest warnings, shutdown, time,
`GET /v1/repo-status?maxAge=…` (branch heads, tags + dirty count of the guest repository for the UI;
`tags` is `{}` without tags and `null` (unknown) with more than 2000 or 256 KiB of them; git runs as
the login user, never root, with `--no-optional-locks`, one at a time, cached ≥ 5 s; `fresh=1`: read
after the request beside the cache and any running read, the working tree status at most 3 s (else
the last count) to fit the 5 s at shutdown, or 503; a complete fresh read also replaces the cache,
never by a read that began earlier (`storeLocked`): `kastl push` asks for one at its end
(`refreshGuestRepoStatus`), so the UI's rescan after the job sees the pushed refs),
`POST /v1/fs/changes` (host changes in mounts, see below). Requests have per-request deadlines (5 s,
repo status 15 s; 5 s at shutdown).

## Networking and ports

- SSH and `forwardPorts` never use the network: the daemon listens on `127.0.0.1:<port>` and
  connects through cloud-hypervisor's hybrid vsock socket (`CONNECT <port>`) to the agent.
  SSH therefore works without a network device. `forwardPorts` entries are ports or inclusive
  ranges (`"3000-3010"`, `config.Ports`), expanded when parsed, at most `config.MaxForwardPorts`
  (1024) in all (repo config and override together; each is a host and a guest listener).
- `internet: true`: passt in vhost-user mode, outbound only, `--no-map-gw` (the guest cannot reach
  host loopback). passt opens host sockets and has no filter, so it runs in a network namespace of
  its own: the daemon starts `kastl __passt-sandbox <spec>` (`vmnet.SandboxCommand`,
  `netfilter.Run`) in new user and network namespaces (`sandboxAttr`: the host user keeps its ID,
  not root, with only ambient `CAP_NET_ADMIN`, which the sandbox drops before passt; passt maps its
  user into a namespace of its own, and mapping uid 0 needs `CAP_SETFCAP`, which SELinux denies
  `passt_t`: "Couldn't write to /proc/<pid>/uid_map"), then `pasta --config-net <sandbox PID>`
  (`vmnet.PastaCommand`: own address 169.254.2.2/30, DNS forward 169.254.1.1, no ports in either
  direction), which joins those namespaces and connects them to the host. pasta writes its `--pid`
  file (`<runtime>/pasta.pid`) only once the namespace is configured (it creates the file empty
  earlier); the daemon then writes one byte to the sandbox's readiness pipe (fd 3,
  `vmnet.SandboxReadyFD`; EOF = pasta failed). The sandbox does nothing that can fail before that
  byte (pasta gets a PID, which must not be reused), then installs an nftables output chain (this
  enforces the filter) plus prohibit routes (a dropped SYN would only time out; with routes connect
  fails at once and the guest sees "Connection refused") and runs passt as its child
  (`PR_SET_PDEATHSIG` SIGKILL) and exits with its code. pasta runs until the daemon stops it
  (`--no-netns-quit`: its namespace watch would open the directory `/proc/<pid>/ns`, which SELinux
  denies). pasta must never run kastl itself: SELinux (Fedora's `pasta_t`) forbids it to execute
  kastl from a home directory, to use nftables and to start passt, but allows joining the namespaces
  of an unconfined process. The daemon watches sandbox and pasta. Blocked: `vmnet.BlockedPrefixes`
  (LAN, CGNAT/NetBird 100.64/10, ULA, link-local, loopback, multicast, reserved; the IPv4 ones also
  as NAT64 `64:ff9b::/96`) plus `netfilter.HostRoutePrefixes`: the daemon reads all host routing
  tables at start and blocks every route that does not go the way of a default route (on-link LANs
  incl. global IPv6, VPN routes, bridges, local addresses; IPv4 ones also as NAT64). The daemon
  keeps them current (`hostRouteWatcher`: netlink route events, 500 ms settle but at most 10 s
  while events keep coming, compared every 10 s anyway) and sends changes to the sandbox over its control socket `<runtime>/netfilter.sock`
  (`netfilter.SendUpdate`, 0600; the daemon cannot enter the namespace itself, setns into a user
  namespace needs a single-threaded process): it replaces the nftables table in one transaction and
  syncs the prohibit routes. A failed update is retried and warned about once. No policy routing
  (the kastl VM kernel lacks it): exceptions get routes via the namespace gateway, IPv6 exceptions
  leave their range to nftables alone. Exceptions from the repo config and the override
  (`network.allowPrivate`, merged; any prefix up to /8 resp. /16, or host names: `Network.Allow`
  parsed into `AllowPrivate`/`AllowHosts`; `kastl start` resolves the names with the host resolver
  (`resolveAllowHosts`, in parallel; a failure is a warning, unspecified/loopback/multicast answers
  are dropped, a cancelled start aborts) into `Spec.AllowHosts`, which the daemon allows as /32
  resp. /128 and status shows; resolved again on every start). The host DNS is trusted, the VM
  cannot influence it. Even with an exception, the host's own IPv6 address stays unreachable (pasta
  copies it into the namespace). `kastl start` checks `passt`/`pasta --help` for the options used
  (`optionsRequirement`).
- `internet: false`: no network device at all.
- Proxy mode (`config.ProxyMode`: `internet` is a host list, in the repo config or the override,
  or there are credentials): no virtio-net device. The sandbox runs `kastl __egress-proxy <spec>`
  (`internal/egress`, a separate process: it parses what the guest sends) instead of passt, so the
  proxy's own connections pass the same nftables filter. The agent creates the TUN `kastl0`
  (192.0.2.15/24, TEST-NET-1, so no real destination equals the guest address; default route via
  192.0.2.1; what reaches it is discarded) and an nftables `ip kastl-egress` table: output and
  prerouting (rootful container bridges; private ranges skipped there) NAT chains send DNS
  (UDP/TCP 53) to its resolver on 192.0.2.15:53 and redirect all other TCP (not 127/8, not the
  guest address) to its transparent listener `:15001`. The agent reads `SO_ORIGINAL_DST` and opens a
  hybrid vsock connection to the host (CID 2, port `seed.EgressConnectPort` 1000; cloud-hypervisor
  connects to the Unix socket `<vsock socket>_1000`) with the line `CONNECT <ip>:<port>`, then the
  stream; DNS queries go to port 1001 framed like DNS over TCP. The guest has no IPv6 route.
  With a host list the proxy decides by name (`Proxy.handleConnect`), never by the address the
  guest chose: port 80 per request by its `Host` header (`plainServer`, a reverse proxy, so a
  kept-alive connection cannot switch to another host; refused: 403 with the reason), other
  ports per connection by the TLS SNI (peeked without consuming: crypto/tls parses the buffered
  ClientHello and stops); allowed names are dialled by name with the namespace resolver
  (169.254.1.1). Without SNI, without TLS on ports other than 80 and for names not on the lists
  the connection is closed and the host recorded. TLS that is not terminated is decided by its
  SNI only: a front end serving many names (CDN) may route a different `Host` inside it
  (domain fronting), which the proxy cannot see. A host
  must match every list (`Policy.Lists`: repo and override list), so a commit can only narrow the
  override's list; credential hosts are always allowed. DNS (`answerDNS`): A records of allowed
  names resolved by the proxy (TTL 60; names with only IPv6 addresses get the stand-in
  198.51.100.1, TEST-NET-2, since the proxy connects by name), NXDOMAIN otherwise, AAAA empty.
  Accept errors (out of descriptors) are retried, never end a listener. In open mode (credentials
  without list) other types are forwarded and connections go to the original address as without
  the proxy (no list to decide by): ports other than 443 without peeking (server-first protocols,
  any protocol on 80), 443 after the SNI peek unless it names a credential host (terminated).
  Log lines the guest triggers (refused or failed connections, DNS errors, TLS handshakes) are
  limited (`egress.GuestLog`: the first 20, then a count per minute). Blocked hosts and credential
  states go to `<runtime>/egress-status.json` (written at most every 250 ms; untrusted for
  `kastl status`, which neutralizes it). Host names of `allowPrivate` must also be on the list (the proxy connects by
  name; `kastl start` warns).
- Credentials (override only, `config.Credential`, presets in `config.CredentialServices`): the VM
  gets `kastl_<name>_placeholder` in its env. For TLS to a credential host on 443 the proxy
  terminates TLS (`mitmServer`, an `http.Server` fed from a channel listener) with a leaf of the
  VM's CA (`EnsureCA`, `<data>/egress-ca.{pem,key}`, ECDSA, critical name constraints: the
  credential hosts and their subdomains, all IP ranges excluded, replaced when the hosts change;
  leaves only in memory),
  requires the request's `Host` to be the SNI (421 otherwise), replaces the placeholder in
  `Authorization`, `X-Api-Key`, configured headers and inside Basic credentials, and forwards with
  `httputil.ReverseProxy` (streaming, `Accept-Encoding` removed so answers are identity-encoded).
  Requests without the placeholder (anonymous, or with credentials of the VM's own) pass
  unchanged, without injection or masking: refusing foreign credentials would not hold (a token
  can travel in a query, cookie or body) and would break anonymous requests. Keeping the secret
  out of the VM is the proxy's job, not deciding which account the VM uses on a reachable host.
  Answers are masked: secrets (and the Basic values sent) are replaced by their placeholders in
  headers and bodies (`maskingReader`, holding back only a tail that may start a secret, so
  streams keep flowing; gzip answers are decoded, other encodings refused with 502), trailers
  (`trailerMasker`, when ReverseProxy closes the body before copying them) and 1xx answers such
  as 103 Early Hints (`maskingTransport`: a client trace composed before ReverseProxy's masks
  their headers in place). Answers without a body (to `HEAD`, 204, 304) keep their
  `Content-Length`; all others lose it, since masking may change the length. Upgrades
  (WebSocket) of requests that carry a secret are refused (501): the raw stream is not masked.
  When a secret is not available, the guest gets a 503 without the host's error text. The daemon
  reads the secrets (`credentialManager`: file, or command as argv without shell, stdin
  `/dev/null`, 30 s, 64 KiB of output, of its error output the first 2 KiB for the message;
  never in the proxy, never in a spec file) and hands them over the
  control socket `<runtime>/egress-control.sock` (JSON lines, not a vsock port); every refresh
  interval and when the proxy reports a 401 or a request for a secret it does not have (at most
  once a minute per credential: the proxy limits itself, and the daemon enforces it on its own,
  `minAskedRefresh`, since the proxy parses guest traffic; names it does not know are ignored).
  A failed fetch is repeated after a minute, then after twice as long each time, at most the
  refresh interval (`retryFailedFetch`). When and what was fetched last is kept across the
  proxy's control connections: a proxy that connects again gets the last results, no new
  fetches, so it cannot make host commands run by reconnecting. Failures are keyed daemon
  warnings. The agent installs the CA (`/usr/local/share/ca-certificates/kastl-egress.crt`,
  `update-ca-certificates` or `update-ca-trust`, else appended between markers to known bundles;
  removed again without credentials) and sets `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE` and
  `REQUESTS_CA_BUNDLE` unless `env` sets them.
- Container registries (`registry`, default for `gitea`, `registry.go`): the seed carries
  `seed.RegistryLogin`s (host, user name, placeholder); the agent merges them into
  `~/.config/containers/auth.json` and `~/.docker/config.json` (descriptors, no symlinks; the
  user's entries stay, kastl's entries of removed credentials go). The proxy learns token
  endpoints from `WWW-Authenticate: Bearer realm=…` of 401 answers (only on the credential's
  hosts, https/443; `/v2/token` always counts, so realms from cached challenges are caught after
  a proxy restart; paths are compared decoded, cleaned and in lower case, `realmPath`, so
  `/v2/%74oken`, `/v2/token/` or `//v2/token` do not get past) and
  answers a request that carries the secret to a realm with `token`/`access_token`/
  `refresh_token` swapped for placeholders `kastl_<name>_registry<hex>_placeholder` (at most 256
  per credential, kept until `expires_in`, else 24 h, in memory only); a realm answer that is no
  JSON object is refused (502). Requests elsewhere with a `service=` query, the token protocol's
  shape, are swapped too if the answer is JSON (`realmLikely`: realms on other paths after a
  proxy restart); other answers pass, since git over HTTPS has that shape as well
  (`info/refs?service=git-upload-pack`). Later requests to the credential's hosts get the real tokens,
  and the tokens a request carried are masked in its answer (not all kept tokens in every
  answer: that would slow layer downloads down). Root disks record `ImageInfo.AgentLevel`; `start` refuses features the
  agent of an older root disk lacks (`seed.*AgentLevel`); a restart checks it before it stops the
  VM (`preflightRestart`).
- Claude subscription (`service: claude`, `claude.go`): the tokens of a login are kept in
  `$XDG_DATA_HOME/kastl/credentials/<name>.json` (0600, `flock` per name, shared by all VMs). The
  proxy answers `POST /v1/oauth/token` on the credential hosts: a refresh with the placeholder
  refresh token is answered from the store while the stored token is valid for more than 5 min,
  else sent upstream with the real refresh token (an `invalid_grant` answer removes the stored
  login; the upstream call is not bound to the guest's request, so the answer is stored also when
  the guest closes its connection: the refresh token may have been replaced by then). A
  successful answer that is no JSON object or larger than 1 MiB is refused (502), like a
  registry's: its tokens could not be kept on the host. While a login is stored, every other
  token request (the code exchange of `/login`, a refresh token of the VM's own) is answered with its placeholders and never stored, so a VM
  cannot swap the account under the other VMs; without one, a successful exchange is stored and
  returned with the placeholders `sk-ant-oat01-kastl-placeholder` /
  `sk-ant-ort01-kastl-placeholder`. API requests get the stored access token. The seed carries the
  placeholders, the real expiry and the plan (`seed.ClaudeLogin`); the agent writes
  `~/.claude/.credentials.json` unless it holds a login of the VM's own (warning), keeping other
  entries of the file, and its plan until the host learned it (`PlanKnown`: an account without a
  plan then clears it, a subscription kastl does not know leaves it). On a root disk whose agent
  predates the plan (`seed.ClaudePlanAgentLevel`)
  `start` only warns: claude works without it. The plan (`subscriptionType`)
  matters to tools on top of Claude Code: Zed's Claude agent takes a login without one for logged
  out. The proxy asks `api.anthropic.com/api/oauth/profile` for it itself (`learnPlan`: after a
  login or refresh, and at its start if it was not learned yet, which reaches the VMs with
  their next start), never taking it from a VM.
- ChatGPT login of Codex (`service: codex`, `codex.go`; `login.go` holds what it shares with
  Claude's: `loginAdapter`, token store, decoding): the logins are in `credentials/codex/<name>.json`,
  apart from Claude's, since VMs may use one credential name for different services
  (`NewTokenStore`). `POST auth.openai.com/oauth/token` works like
  Claude's token endpoint, every other grant is refused (403), above all the exchange of the ID
  token for an API key. `/oauth/revoke` with a placeholder is answered locally, so `codex logout`
  in one VM does not end the login of all. Codex decodes its tokens (JWTs) without checking the
  signature, so the placeholders are unsigned JWTs with the signature `kastl-placeholder`: the ID
  token names plan, user and workspace (`codexIDPlaceholder`, no e-mail address), the access token
  has no expiry and is always the same. Codex therefore does not refresh in time; the proxy does it
  before it uses a token with less than 5 min left or one the backend answered with 401 (at most
  once a minute, a VM can provoke it), under the lock of the store and with a request of its own.
  A refresh token OpenAI calls expired, reused or invalid (`isDeadCodexLogin`) removes the login,
  another refusal only lets a new login replace it once its access token is dead (`replaceable`);
  after other failures a valid token stays in use, and without one `kastl status` names the error.
  A `codex login` refreshes a stored login that is due first, so it replaces a dead one and never
  reports success with one that does not work. Before a refresh (Claude's as well) the proxy
  checks that the store can be written (`checkWritable`): the refresh token may work only once.
  With the token the proxy sets the account
  headers from the stored login (`setAccount`): a running VM may still know the account of an
  earlier one, which the backend would reject.
  chatgpt.com serves the whole ChatGPT account, so the access token goes only to
  `/backend-api/codex/…` and single `/backend-api/wham/…` paths (`codexPathAllowed`; 403 otherwise,
  also for paths a server might normalize). WebSockets are refused with 426, on which Codex changes
  to HTTPS at once (it retries for seconds after the 501 of other credentials). If the account
  check names another backend for the workspace, `kastl status` tells so; the token never goes
  there. The agent writes `~/.codex/auth.json` (`seed.CodexLogin`, `seed.CodexAgentLevel`) unless
  it holds a login of the VM's own.
- Host ports (`network.hostPorts`, override only, every network mode): the agent listens on
  127.0.2.1:<port> (`/etc/hosts`: `host.kastl.internal`) and connects over vsock port 1002 with
  `PORT <n>`; the daemon (`<vsock socket>_1002`) accepts only listed ports that are neither this VM's
  forwards nor those of other VMs (`state.Roots.OtherVMPorts`: stored SSH ports, override
  forwards, forwards in the daemon specs of running VMs, `daemon.Running`: the spec of a stopped
  VM stays; checked by `start`, before a restart stops the VM and per connection)
  and dials 127.0.0.1, then [::1]. Beyond the 16-byte header (10 s deadline) the daemon
  only pipes bytes; refused and failed connections are logged through `egress.GuestLog`.
- SSH port: `ssh.port`, or allocated on first use (next free port in 2200–2999 from a hash of the
  VM ID, not stored by another VM) and kept in `<data>/ssh_port`. `start` checks ports beforehand.
  If another program took the stored automatic port, `start` allocates and stores a new one
  (`replaceBusySSHPort`); for a configured `ssh.port` the error names where it is set.

## Access from another computer (`cmd/kastl/remote.go`)

The SSH login on the desktop is the trust boundary: who may log in there reaches every VM anyway
(VM keys, `kastl shell`), so there are no per-VM grants or distributed host keys.
`Laptop: ssh ⇄ ssh desktop ⇄ kastl __proxy ⇄ vsock.sock ⇄ agent ⇄ sshd of the VM`.

- `kastl remote add <host>` (laptop): key `$XDG_DATA_HOME/kastl/remote/id_ed25519`
  (`remoteKeyPath`), then `ssh -T -- <host> "$SHELL" -lc 'exec kastl __remote-authorize'` with the
  public key on stdin, then `sshcfg.RemoteHost` writes `~/.ssh/config.d/kastl-remote@<host>.conf`.
  The login user differs per VM and only the laptop's ssh can choose it (the proxy sees encrypted
  bytes), so it is detected at `add` (`remoteUsers`): `Host <vm>.<host>` blocks with `User` for VMs
  whose user is not the most common one (tie: `dev`; no VMs: `dev`), first because ssh takes the
  first value, then `Host *.<host>` with the common `User`,
  `ProxyCommand ssh -T -- <host> <kastl path> __proxy %n <host> %r`, host key checking off (the
  outer SSH checks the desktop, the rest is a local Unix socket), written atomically. Host
  (`sshcfg.ValidateRemoteHost`: an alias without dots, else `Host *.<host>` would catch other hosts
  of the domain or another remote) and kastl path (`remoteKastlPathRe`) are checked strictly: both
  run through two shells. No VM name has an `@`, so the file is never a VM entry; `orphanSSHConfigs`
  skips names that are no VM name, so prune leaves it alone.
- `kastl __remote-authorize` (desktop, hidden, handled before grumble): reads exactly one plain
  public key (`parsePublicKeyLine`: no options, no certificate, one line, ≤ 16 KiB; comment kept
  only if a plain word), adds it to `$XDG_CONFIG_HOME/kastl/authorized_keys` under a lock unless the
  key is there, and answers with one JSON line (`authorizeReply`: kastl path, added, running VMs,
  login user per VM from `<data>/ssh_config`, `sshcfg.ReadUser`, `vmUsers`; the VM lists are best
  effort, the key is in already). The kastl path is the `kastl` of the login shell's PATH if it is
  this program (`kastlPath`: a symlink to a versioned install survives updates), else
  `os.Executable` (symlinks resolved); the laptop
  reads the last stdout line (login profiles may print) and drops VM/user names that do not
  validate (they go into ssh_config).
- `kastl start` adds the keys of that file to `seed.AuthorizedKeys` beside the VM's client key; a
  broken line fails the start before the build (`remoteAuthorizedKeys`, also in
  `preflightRestart`), a missing file is fine. Both files lie in `kastlDirs`: no mount exposes them.
- `kastl __proxy <vm>.<host> <host> <user>` (desktop, hidden): name = the alias without `.<host>`
  (VM names may contain dots; compared exactly, ssh host patterns are case-sensitive),
  `config.ValidateName`; a VM that is not running is an error on stderr naming the runtime
  directory looked in (no start: Zed would hang through build and boot; the ProxyCommand runs in
  a non-login shell, so XDG variables only set in a login profile differ from `kastl start`'s); a
  `<user>` (ssh's `%r`) other than the VM's login user is an error naming the right one (new VMs
  after `add`; sshd would only say "Permission denied"); else `CONNECT` to the sshd vsock port
  (Ctrl-C/SIGTERM cancel only the dial, `dialSSH`) and copy stdin/stdout (`pipeStdio`,
  half-close on stdin EOF).
- Ports: `ssh -L` through `<vm>.<host>` reaches any port on the VM's loopback;
  `network.forwardPorts` also work with plain `ssh -L` to the desktop.

## Repository copy and review

- `kastl start` checks before build and boot (`gitsync.Repo.CopyableBranch`, also in
  `preflightRestart`) that the project is in a Git work tree on a branch with a commit.
- First start: `git init` in `~/src/<repo>` with `receive.denyCurrentBranch=updateInstead`, push of
  the current branch, host remote `vm` (`kastl-<id>:src/<repo>`). The host git identity is copied
  into the VM repository on every start. `run.onCreate` runs once after the copy (retried until it
  succeeds), `run.onStart` on every start. After `run.onStart`, `kastl start` records the daemon PID
  in `<runtime>/setup.done`; `kastl start` on a running VM without that record (start interrupted or
  failed after the boot) repeats SSH setup, repository setup and `run.onStart` instead of "already
  running" (`inventory.VM.SetupPending`, `T` in `kastl ui`).
- After a successful `kastl push`, a note if the VM has another branch checked out than the pushed
  ones (`gitsync.Repo.GuestBranch`: `git ls-remote --symref vm HEAD`, current unlike `vm/HEAD`;
  `guestBranchNote`, with other advice if the host has no branch of that name).
  `kastl push --switch [branch]` checks the one pushed host branch out in the VM instead
  (`switchTarget`; not with `--force`): `switchGuestScript` runs over SSH in the VM repository and
  switches only if the VM has a branch checked out, `git status --porcelain --untracked-files=no`
  is empty and `HEAD` is an ancestor of the pushed branch, so no commit and no change gets hidden
  (untracked files stay; git refuses the switch if the branch would overwrite one); the VM's
  branch is never deleted. It answers one word plus the branch the VM had
  (untrusted, `guestSwitchResult` → termsafe); every answer but "switched" and "already on it" is
  an error after the successful push. Running it again after a switch is a no-op (`sshGuest.Run`
  may retry).
- `kastl push`: host commits → VM, then the host tags on the pushed local branches (also at the
  first copy; `gitsync.Repo.pushTags`: `git push --porcelain --no-verify` (the pre-push hook ran for
  the branch push already) without `+`, batches of 500, only tags whose commits the branches carry
  anyway). A VM tag of the same name pointing elsewhere is never replaced, and tags deleted in the
  VM come back with the next push; rejected tags are a warning on the output, not an error (the
  branch is in the VM). Tags flow host → VM only: the `vm` remote has `tagOpt=--no-tags`, so a VM
  tag never reaches the host's `refs/tags` (a later `git push --tags` would publish it).
  `kastl push --force`: recreate the VM repository (fetch without prune, show VM-only commits and
  uncommitted changes, back up VM-only commits under `refs/kastl-backup/<time>/<branch>`). The
  repository is emptied with `find -xdev`, never `rm -rf`: mounts inside the repository must stay
  untouched (rm would delete host files through writable mounts). After the confirmation it takes
  the VM lock, fetches and inspects again (guest heads must match `vm/*`) and aborts if anything
  differs from what was shown: the commits, the list of uncommitted files (`git status`) and a
  fingerprint of their content (`worktreeFingerprintScript`: the tree of `git add -A` into a copy
  of the index, plus the tree of the index), so a file edited again after it was listed counts.
- Diverged branches (commits on both sides): `kastl push` also force-pushes every local branch to
  `refs/remotes/host/<branch>` in the VM (`gitsync.HostRefPrefix`; never read back, fetch takes
  `refs/heads/*` only), also when the branch itself is rejected as non-fast-forward. The push
  then fails with `gitsync.DivergedError` (parsed from git's `[rejected] … (non-fast-forward)`
  lines) and `MergeFastForward` checks `merge-base --is-ancestor` first; both say to rebase in
  the VM onto `host/<branch>`, then fetch and merge. git errors (`gitsync.GitError`) do not repeat
  stderr that was already streamed (multi-line hints would become one long line).
- `kastl fetch` lists new commits on every VM branch, not only the current one
  (`gitsync.Repo.NewInVM`: `OnlyInVM` per branch, current first, at most 50 branches checked, 10
  commits shown each), with advice per branch: `git switch`, or `kastl merge <branch>`
  (fast-forwards the current branch) if the host has no such branch, e.g. after merging and deleting
  the branch the VM still works on; if that branch does not contain HEAD (`Repo.FastForwards`), it
  says to rebase onto host/<current>. `log`/`diff`/`merge` without a branch argument add the same
  hint when `vm/<current>` has nothing new or does not exist (`otherBranchesHint`).
  `kastl merge` without a branch argument takes the same branch as `m` in the UI when there is
  exactly one choice (`soleMergeBranch`: `tui.VMInfo.MergeCandidates` over at most 50 VM branches,
  none unchecked): nothing new on `vm/<current>`, one VM branch without a host branch of its name
  that contains HEAD. It prints which branch it took before the summary or review; with several
  candidates the hint stays and the user names one. After merging a VM branch into a host branch
  of another name while the VM runs and still has that branch checked out (`GuestBranch`),
  `followMerge` asks whether to push the host branch and switch the VM (`pushAndSwitch`, the same
  as `kastl push --switch`); with `-y` or a declined question it prints the command. A failed
  push or switch there is reported, the merge stays successful.
- `kastl fetch` / `log` / `diff` / `merge`: review VM commits (`HEAD..vm/<branch>`), merge with
  fast-forward only. The merge warns about host-sensitive files (`.kastl/`, Taskfile, Makefile,
  scripts, `.envrc`, CI, editor settings, `.git*`, `go.mod`, `package.json`, `third_party/`,
  Python/CMake/Meson/Gradle/Maven/Ruby/Deno build and test files, Dockerfile/Containerfile and
  compose files anywhere …; every file with mode 100755 ("executable" / "becomes executable"); dot
  directories like `.husky` at any depth, the `core.hooksPath` directory, a Containerfile outside
  `.kastl`, and the patterns also below the project folder in a monorepo: `gitsync.SensitivityFor`).
  The text summary and the review UI take the files and their reasons from the same source
  (`review.Source.Files`: also symlinks, submodules and binaries). `MergeFastForward` merges only
  if the branch and the commit that were checked out when the review started still are (another
  branch may point to the same commit), and only the commits pinned then.
  `merge` opens the review UI when stdin and stdout are terminals (`-i` forces it), the text summary
  with `--plain`, with `-y` or without a terminal (`mergeInteractive`); the UI locks the merge until
  every ⚠ file was viewed: a file is marked seen only after its diff was shown, a ⚠ file only in the
  default view (no `-w`, full context) and with its whole diff within the rendering limits (5000
  lines / 2 MiB / 20000 rows; beyond them: `kastl diff`, then `kastl merge --plain`). `A` marks
  every file as seen without viewing it, only after a `y` in a dialog naming the ⚠ count (no
  weaker than `--plain -y`, which skips the UI; the merge itself still asks). Long lines
  soft-wrap (↪), never cut. The VM has no credentials and never pushes anywhere: the guest
  repository gets an `origin` (`gitsync.GuestOriginURL`, `kastl-vm::…`, only if none exists) whose
  remote helper `git-remote-kastl-vm` (`image.NoPushHelper`) explains that on push/fetch/pull;
  `push.default=current` so a plain `git push` reaches it.
- `destroy` backs up VM-only commits (also fetched but unmerged ones) before removing the `vm`
  remote, which deletes `vm/*`. With the VM lock held (after the prompt; `-f` skips the prompt and
  its fetch), it fetches, also a VM started while the prompt was open, removes
  `<data>/repo-status.json`, stops the VM and compares the heads the daemon saved at the stop (fresh
  read, `AtStop`, set by the daemon only; without one: a warning) with `vm/*`; a commit made after
  the fetch aborts with the VM stopped and nothing deleted. The branches to save are determined
  after the stop: if they cannot be listed, the destroy aborts as well (unless the project is in
  no Git repository any more), and a branch whose commits cannot be compared is saved as it is
  (`vmOnlyBranches`). A stopped VM uses the refs fetched
  before; the prompt warns about branches its saved status shows as unfetched. Fetches that must
  keep refs pass `--no-prune` (host `fetch.prune` would prune anyway).
- Git LFS: kastl ships its own `git-lfs-transfer` (`cmd/lfs-transfer`, pure SSH protocol, no
  locking; `lfs.<url>.locksverify=false` for the VM remote), installed to `/usr/local/bin` in the
  image. `kastl push` runs `git lfs push --all vm` explicitly (the pre-push hook skips objects after
  a recreate); `fetch`/`merge` fetch the LFS objects of the vm/* tips and of every VM commit on
  no host branch, tag or other remote, so a later push of the merged commits to another server
  has the objects of intermediate commits too (`git lfs fetch <refs>` alone gets only those at
  the tips; `internal/gitsync/lfsfetch.go`). kastl lists the LFS pointers with their paths
  (`git ls-tree` of the tips, `git log --raw -m` of the new commits, merges against every
  parent; pointer content checked, object ID 64 hex digits) and keeps those whose object is not
  in the host's LFS store. These go at their real paths, so `lfs.fetchinclude`/`fetchexclude`
  still apply, into the trees of unreferenced commits (temporary index, fixed identity,
  unsigned, removed by `git gc`): one per missing version of the most changed file, usually
  one; a path that is a file in one commit and a directory in another also gets its own tree.
  `git lfs fetch vm <commit>` runs once per tree, not at all when nothing is missing. Not
  `--all`: it walks the whole history and fails on old objects neither side has (a clone holds
  only those of its checkout). Not one ref per commit: each call scans a whole tree, and several
  refs in one call fail over the pure SSH protocol (git-lfs 3.7). The VM checks out real files
  only if the image has `git-lfs`.

## Copying files (`kastl cp`)

Host → VM only; a VM → host direction would bypass the merge review. The host builds a tar stream
in Go (`internal/filecopy`) and pipes it over SSH as the login user into the fixed command
`kastl-agent receive` (`seed.ReceiveArg`, dispatched in `agent.Main` before the PID 1 check), so
the image needs no `tar`, `scp` or `sftp-server`. The transfer starts with a header of
length-prefixed fields (destination, repository path, flags), so no path passes through the
guest shell, and ends with a trailer after the archive: `archive/tar` accepts a stream cut off
between two entries as complete, the trailer makes an aborted transfer fail.

- The host side is the boundary. Sources are resolved and refused if they are, contain or lie in
  kastl's own directories (`config.OutsideKastlDirs`, as for override mounts); a scan of the whole
  tree before anything is sent also refuses a directory of the tree that is one of them by identity
  (bind mounts). Symlinks are archived as links (`-L`: followed only if the target lies in the
  source tree; loops skipped), modes without setuid/setgid/sticky, no owners; other file types
  are skipped with a note. The VM's output is passed through `termsafe`.
- A source may lie in a folder a VM writes to (a writable mount, merged files), so the copy never
  goes where a symlink leads unasked. A path given on the command line that is a symlink itself is
  copied as a link with a note (`copySources`, `sourceLink`); only `-L` copies its target, and
  kastl's directories stay refused then. The directories leading to the path are resolved: they
  are the user's own way to it. Every entry is reached through an `os.Root` of the source
  directory (`walker.fs`), never by path, and a directory must still be the one that was listed
  when it is opened (`readDir`, `os.SameFile`): an entry replaced by a symlink while the copy runs
  cannot lead out of the source tree. `-L` resolves a target by path but reads it through the
  same root.
- The receiver unpacks an archive the trusted host built, as the login user: no privilege
  boundary, no `openat2`. It rejects absolute names and `..`, replaces existing files and symlinks
  instead of writing through them, keeps the mode of existing directories and refuses the
  repository's `.git` lexically (an accident guard: the login user can write there anyway).
- Images record the agent level (`seed.CopyAgentLevel`); `kastl cp` refuses older ones up front.
  The fallback for a mismatched image info is the old agent's "must run as PID 1" output.

## Images

- `kastl build`: `podman build` of the project's Containerfile → `localhost/kastl-<id>:base`; a
  second build adds `kastl-agent`, `git-lfs-transfer`, `kastl-e2fsck` and `git-remote-kastl-vm` →
  `localhost/kastl-<id>:latest`; `podman unshare` + `podman image mount` + `mkfs.ext4 -d` produce
  the ext4 root disk with correct UIDs (no root). The image needs `openssh-server` and `git`.
- The base build runs `podman build` via `podman unshare unshare --mount --propagation private`
  on a read-only overlayfs of the context (`image.hideGitScript`): a whiteout layer with one
  whiteout per `.git` found inside the namespace (case-insensitive, no symlinks; podman's
  namespace can read what the user cannot, so the scan runs there and any error fails the
  build) over a non-recursive bind of the context. The ignore file only filters COPY/ADD, while
  `RUN --mount=type=bind,source=.git` and symlinks to `.git` would reach the host repository;
  bind-mounted covers would not do: buildah's `rw` bind mounts are overlays, which ignore
  submounts. Nothing above the context is hidden: podman confines paths to it. The ignore file
  exclusions stay as the first layer; ignore files that are symlinks must resolve inside the
  context, the Containerfile's directory or the project folder, never into a `.git`. Needs
  `unshare`, `mount` and `find`, and kernel ≥ 5.11 (`userxattr`); a context on vfat/exFAT or in
  case-insensitive directories cannot be an overlay layer (clear error). Context and
  Containerfile must not lie in a writable mount source (`Config.ContextPath`/
  `ContainerfilePath`): the VM could swap them for a symlink to any host directory while a
  rebuild runs.
- Build commands run in a process group of their own (`runCmdGroup`). A RUN step runs under
  crun in a session of its own, and podman ends on a signal without removing its build
  container (also with `--force-rm`; build containers carry no label, so kastl cannot find
  them afterwards). Cancelling therefore sends SIGTERM to the step's runtime first
  (`buildah-oci-runtime` in the group: the step fails, podman removes the container and
  exits), then after 10 s SIGTERM to the group, after 5 more SIGKILL (`stopGroup`). The
  output pipe is waited for at most 5 s after the command ended (`WaitDelay`): a RUN step
  outside the group may hold it open.
- Both images carry the label `kastl.vm=<id>` (set with `podman build --label`, a Containerfile
  cannot override it). An image is kastl's only if the label matches and its name is exactly
  `localhost/kastl-<id>:base` or `:latest` — `prune`
  must never delete unrelated `localhost/kastl-*` images. Images built on top of a VM image inherit
  the label; they are not kastl's.

## Mounts (virtiofs)

One `virtiofsd` per mount, inside `unshare -r`, `--sandbox chroot` (blocks `..`/symlink escapes),
guest login user mapped to the host user with `--translate-uid/gid`, read-only by default. Relative
targets are inside the VM repository; the seed passes them relative to the home (`homeTarget`) and
the agent creates missing directories for the login user. Every target (absolute ones from `/`)
is walked component by component without following symlinks (`openDirOwned`): the login user
could plant them; a target path through a symlink fails. The host validates targets assuming the
home `/home/<user>`; the agent checks again with the real home and repository copy
(`checkShareTarget`: never the home, the repository or above them, nothing in its `.git`/`.kastl`).
A failed mount is a warning, not a boot failure. virtiofs does not report host changes: the
daemon watches each source with inotify, batches 100 ms (max 1000 events, else a rescan per
directory), sends them through a non-blocking queue (failed reports back off from 1 s to 30 s;
the Git guard never waits for forwarding) to the agent, which calls
`FUSE_IOC_REMOTE_NOTIFY` (kernel patch `third_party/linux/patches/0001-…`: invalidates the cache
and emits fsnotify events) on the directory opened below the share root without symlinks or
`..`; the root is reached by path and must still be the mount recorded at boot (unique mount ID,
`checkMountRoot`). Echoes of guest writes are suppressed for 2 s. Without the patch
(custom `vm.kernel`) the agent warns and the daemon stops forwarding.

### Mounts on the fly (`kastl mount`)

Read-only shares added to a running VM and removed again, never stored, gone after a stop. Only
the host starts one: `kastl mount`/`kastl unmount` (and `M`/`U` in `kastl ui`) talk to the daemon
over its control socket (`<runtime>/control.sock`, 0600, `daemon/control.go`; never named like
`vsock.sock_<port>`, the hybrid vsock path of guest-initiated connections). There is no guest API
to request one.

- Mount: the daemon validates the name (`seed.ValidateRuntimeMountName`, at most
  `seed.MaxRuntimeMounts` = 8) and the source like an override mount (`config.RuntimeMountSource`:
  absolute, `hostMountSource` rules, and never at or inside a writable share of the VM, whose
  content the VM controls), asks the agent whether the kernel has PCI hot-plug
  (`/sys/bus/pci/slots`; a kernel without it accepts `vm.add-fs` but never sees the device), starts
  a read-only `virtiofsd` (as for boot mounts), calls `vm.add-fs` with a tag `kastl-rt<n>` and a
  device ID from a counter per daemon that is never reused (a removal the guest did not complete
  keeps its ID taken in cloud-hypervisor), and asks the agent to mount the tag at
  `/mnt/host/<name>`. A failed `vm.add-fs` is followed by a removal too: a request that timed out
  or was cancelled may have added the device all the same. Host changes are forwarded as for boot mounts; the Git guard is not needed
  (read-only). The daemon records the mounts in `<runtime>/mounts.json` for `kastl status`
  and `kastl ui`.
- Agent: at boot it mounts a root-owned tmpfs on `/mnt/host` (nosuid, nodev, noexec, 64 KiB);
  `/mnt` and `/mnt/host` are reserved targets for config mounts (host and agent check). It waits up
  to 10 s for the tag in `/sys/fs/virtiofs`, then mounts with the new mount API (`fsopen` …
  `move_mount`, read-only, nosuid, nodev) onto a directory it creates below the tmpfs, reached with
  `openat2` (`RESOLVE_BENEATH|NO_SYMLINKS|NO_XDEV`) from the tmpfs it recorded at boot.
- Unmount: the agent unmounts (`UMOUNT_NOFOLLOW`; `MNT_DETACH` with `--force`) and reports EBUSY
  as in use. That check is advisory: the guest answers what it likes. Cleanup never depends on the
  guest: on a timeout, an error or a wrong answer of the agent, and after an unmount, the daemon
  calls `vm.remove-device`, waits up to 2 s for virtiofsd to exit (the guest releasing the device;
  stopping it earlier makes cloud-hypervisor log a vhost-user reset error), then stops it and
  removes its socket and pid file. A share that ends while the VM runs (the guest ejected the
  device, virtiofsd died) is dropped with one counting warning (`warnings.set`, keyed).
- Stop: the daemon's closer stops every virtiofsd and removes `mounts.json`; a start removes stale
  `runtime*.sock*` files. The guest kernel has `CONFIG_HOTPLUG_PCI` and `CONFIG_HOTPLUG_PCI_ACPI`
  (cloud-hypervisor signals through ACPI GED). Images record `seed.MountAgentLevel`; `kastl mount`
  refuses older ones up front, a daemon without control socket (older kastl) asks for a restart.
- Ejecting boot devices from inside the guest (vsock, data or root disk, a boot share) breaks the
  VM but not the host: `kastl stop` and `kastl destroy` still work and leave no processes (tested
  with a spike, not in the e2e suite; GPUs untested).

## GPU passthrough (NVIDIA)

- The repo config only declares the need (`vm.gpu: true`); devices come only from the host. With
  `vm.gpus` in the local override (`OverrideVM.GPUs` → `Config.VM.GPUs`, `yaml:"-"` in the repo
  config) they are pinned; without, `kastl start` picks one per start (`assignGPU`, before the
  requirements, also in `preflightRestart`): the first GPU by address without `Problems` and not
  used by another VM, never written to the override. `inventory.GPUsInUse` counts the daemon spec of
  a running VM or of a leftover cloud-hypervisor, plus claims `<runtime>/gpu-claim.json` that
  `assignGPU` writes (`inventory.ClaimGPUs`: PID and process start time) under the host-wide lock
  `<data>/.gpu.lock` (`inventory.LockGPUs`), counted while the claiming process lives (same PID and
  start time; other VMs' locks are never probed) and removed when `kastl start` ends
  (`releaseGPUClaim`). VMs without a GPU take neither the lock nor look at other VMs; specs that
  cannot be read (other kastl version) are skipped. The pool is what root bound to `vfio-pci`
  (`kastl gpu setup`). `config.ParsePCIAddress` normalizes addresses (safe as sysfs path and CH
  option). `kastl start` checks them (`gpuRequirements` in `prereq.go`, `internal/gpu`: exists,
  NVIDIA display class, bound to `vfio-pci` with the whole IOMMU group except bridges, `/dev/iommu`
  and `/dev/vfio/devices/vfioN` read/write, `RLIMIT_MEMLOCK` ≥ VM memory, not used by another
  running VM: `inventory.GPUsInUse`, responding: `Device.Unresponsive`, vendor ID in `config` not
  0xffff, read live as the sysfs `vendor` is cached from boot; the daemon checks it again before
  cloud-hypervisor, which would pass a powerless GPU through as an empty slot). These checks run in
  the user's shell, but the daemon runs in a systemd user unit with the groups and limits the user
  manager started with (a group joined later is missing until all sessions ended):
  `checkUserManagerGPUAccess` reads the manager's `/proc/<pid>/status` and `limits`
  (`gpu.ManagerProblems`; nodes with ACLs skipped). `kastl gpu list` shows all NVIDIA GPUs with
  these problems and hints.
- `sudo kastl gpu setup [--undo] <address>` (`setupGPU`, `internal/gpu/setup.go`) does the root part
  once. While the GPU's or group members' DRM/sound/NVIDIA/VFIO nodes are open or a monitor is
  connected (`Host.Users`, reads `/proc/*/fd`; unbinding a driver in use would hang) it only writes
  the files below and the binding follows with the next boot; otherwise it binds the IOMMU group (no
  bridges) to `vfio-pci` via `driver_override`/`unbind`/`drivers_probe` (`Host.RebindAll`: a group
  that fails halfway gets back the bindings it had before; devices already at vfio-pci stay; so
  does one whose files below cannot be written, `Host.BindAllThen`, and the files get their
  previous content), writes
  `gpu.SetupFiles` (udev rule with `driver_override` per address plus access for the group `kvm` to
  `/dev/iommu` and `vfio-dev`, `modules-load.d`, memlock in `limits.d` and the `user@.service`
  drop-in) and chowns the nodes now. The udev rule acts only on the device's own `add` event, but
  systemd-modules-load (nvidia) or another GPU's event can load the driver earlier, which then takes
  every matching device. So `modprobe.d` also gets the pseudo module `kastl_gpu_vfio_override`
  (`install`: `driver_override` + `d3cold_allowed=0` on all configured addresses, errors ignored,
  always exit 0) and `softdep <driver> pre:` it for every driver that could bind a configured device
  (`Host.Drivers`: `modprobe --resolve-alias` of the modalias, plus nvidia, nouveau and nova_core
  for any NVIDIA device: the host image may switch). libkmod runs a softdep on every load path
  (modprobe, udev's kmod builtin, modules-load, as a dependency); an `install` on the driver itself
  would not do, kmod ≤ 34 ignores it for modules with softdeps (nvidia.ko has them) and only the
  first `install` of a module counts. Side effect on kmod ≤ 34: an OS `install <driver>` line of a
  driver without softdeps of its own is then ignored too. `--undo` writes the files before it
  rebinds (the old hook would set the override again if the driver loaded meanwhile; setup writes
  them after) and only warns if the drivers of a remaining device cannot be resolved
  (`undoDrivers`). The udev lines below are the fallback. A second udev line per address rebinds a
  device that a driver of the initramfs (nvidia, early KMS) took before the rule existed: on the
  coldplug `add` event with `DRIVER!="vfio-pci"`, `unbind` + `drivers_probe`. A third line probes a
  device without any driver again (`DRIVER==""`: probed before the rule set `driver_override`,
  vfio-pci already loaded, its own driver declined it). No D3cold: the udev rule sets
  `d3cold_allowed=0`, `Rebind` too, `modprobe.d` (and `loadVFIOModules`) give vfio-pci
  `disable_idle_d3=1` (`gpu.DisableIdleD3Option`): some boards never wake an NVIDIA GPU from D3cold
  ("device inaccessible", the guest sees no device at its slot). It only changes or removes files
  that start with its header; the udev rule is the list of bound addresses. As root it refuses a
  kastl binary that a non-root user could change (file or any directory above not root-owned or
  group/world-writable, which also covers POSIX ACLs through their mask: `checkRootExecutable`, a
  safeguard, not a guarantee; `bin/` is a writable VM mount). `--undo` of a GPU that cannot be
  inspected (gone, no NVIDIA GPU, IOMMU off) only removes it and the other functions of its slot
  from the udev rule (`undoSetupFiles`); giving a GPU back gives back its whole IOMMU group, other
  set-up GPUs in it included (noted).
- cloud-hypervisor: `--platform iommufd=on,vfio_p2p_dma=off`,
  `--device path=/sys/bus/pci/devices/<addr>/`, no `--balloon` (free page reporting would return
  pinned DMA memory). The daemon raises `RLIMIT_MEMLOCK` to its hard limit first
  (`gpu.RaiseMemlock`) and checks that it can open `/dev/iommu` and the VFIO nodes
  (`Host.CheckAccess`), with a clear error instead of cloud-hypervisor's "Permission denied".
- GPU bundle: squashfs (zstd) built by `third_party/scripts/build-nvidia.sh` inside the kernel
  build: the NVIDIA open kernel modules (`nvidia`, `nvidia-uvm`, `nvidia-modeset`; not
  `nvidia-drm`, the guest kernel has no DRM) from the runfile's `kernel-open/` built against the
  guest kernel and signed with the kernel's build key, which `build-kernel.sh` deletes afterwards
  (`CONFIG_MODULE_SIG_FORCE`: nothing else can ever load); the 64-bit userland for CUDA/NVML,
  Vulkan, OpenGL/EGL (without libglvnd itself, `libGLX_indirect` and the EGL platform libraries)
  and NVENC/NVDEC selected from the runfile's `.manifest` by component and type, checked for
  missing `NEEDED` libraries; the Vulkan ICD and EGL vendor JSON of the runfile with absolute
  library paths into the bundle (`share/`), `nvidia-smi`, GSP firmware. `cmd/gpu-bundle` names it
  `kastl-gpu-<driver>-<sha12>.img`, copies it to `bin/` and writes its description (name, SHA256,
  size, driver, kernel, release URL) to `packed/gpu-bundle.json`, which is embedded
  (`embedded.Bundle()`); the image itself is not. `gpu.FindBundle` takes only a file with that
  SHA256 from `gpu.BundleDirs()`: `/usr/lib/kastl/gpu/` (host OS) and `~/.local/share/kastl/gpu/`,
  both out of reach of VMs. The one next to the kastl binary (`bin/`, a writable mount in kastl's
  own VM) is never used in place but copied there (`gpu.CopyBundle`; a VM could swap it between
  check and use); otherwise `kastl start`/`kastl gpu fetch` download it (`gpu.DownloadBundle`). Both
  check size and SHA256 of the bytes written before the rename. Every use removes temp files of
  downloads interrupted over a day ago (`gpu.InterruptedDownloads`); only `kastl prune` removes what
  `~/.local/share/kastl/gpu/` holds besides it (`gpu.StaleBundles`: other builds, a copy of the one
  in use elsewhere): a release and a self-built kastl share the directory. URL: only `task release`
  records one (`<RELEASE_BASE_URL>/<version>/<bundle>`, version from the git tag: kastl and bundle
  are one GitHub release, uploaded by hand, its `SHA256SUMS` signed by `task release:sign` with the
  SSH key in `release-signers`; the bundle needs no own signature, kastl pins its SHA256); a plain
  `task build` has none. `KASTL_GPU_BUNDLE_URL` overrides it. It is attached read-only with serial
  `kastl-gpu`; a custom `vm.kernel` is refused with GPUs.
- Agent (`internal/agent/gpu.go`, before sshd and containers): mounts the bundle at
  `/usr/local/nvidia` (the NVIDIA Container Toolkit layout, CUDA images find `lib64/` via their
  `LD_LIBRARY_PATH`), sets `firmware_class.path`, loads the modules (`finit_module`: `nvidia`,
  `nvidia-uvm`, then `nvidia-modeset`, whose failure only costs graphics), creates
  `/dev/nvidiactl`, `/dev/nvidia<minor>` (GPU minors below 254), `/dev/nvidia-uvm(-tools)` and
  `/dev/nvidia-modeset` (195:254) with mode 0666 (no udev), registers `lib64` with the image's
  `ldconfig` (`/etc/ld.so.conf.d/000-kastl-nvidia.conf`, ahead of e.g. cuda-compat) and links
  `nvidia-smi` into `/usr/local/bin`, the Vulkan ICD to `/etc/vulkan/icd.d/kastl-nvidia.json` and
  the EGL vendor file to `/etc/glvnd/egl_vendor.d/10_kastl-nvidia.json` (`nvidiaLinks`; an existing
  non-symlink is kept, with a warning; the two loader links only if all modules loaded and the
  device nodes exist, else kastl's are removed, so the loaders go straight to Mesa); musl
  images get a warning. Without a bundle,
  `removeNvidiaLeftovers` removes the configuration and only those symlinks that point into it.
  For containers it writes a CDI spec (`/var/run/cdi/kastl-nvidia.json`, kind `nvidia.com/gpu`,
  devices per minor and `all`: the device nodes plus the bundle bind-mounted read-only at
  `/usr/local/nvidia` and, with `nvidia-modeset`, the two JSON files at the same paths,
  `nvidiaCDISpec`), so `podman run --device nvidia.com/gpu=all` works without
  `nvidia-container-toolkit`; CUDA images find it through their `LD_LIBRARY_PATH`. GLX follows
  the X server, and no X server in the VM is NVIDIA's: OpenGL windows use Mesa, Vulkan and EGL
  without a display use the GPU.
  Then it locks module loading (`kernel.modules_disabled=1`). Without the bundle the host locks it
  before init (`sysctl.kernel.modules_disabled=1` in `vm.Cmdline`). Problems are guest warnings.
- e2e (`TestVMGPUBundle`) attaches the bundle without a GPU (`KASTL_GPU_BUNDLE_WITHOUT_GPU=1`, host
  env only): mount, firmware path, the kernel accepts the signature (`NVRM: No NVIDIA GPU found`
  instead of a key error), lock, the loader files in the bundle and no loader links without a
  working driver. Real passthrough needs a host with a GPU (verified by hand, including Vulkan
  presenting to an X server in the VM that is not NVIDIA's, without `nvidia-drm`).

## Vendoring and embedding

- cloud-hypervisor, the guest kernel and a static e2fsck are built from source in this repository
  and embedded into `bin/kastl` (`go:embed`, build tag `embedvm`); nothing is downloaded at runtime,
  except the GPU bundle when no file with its embedded SHA256 is installed (see GPU passthrough).
- `third_party/Taskfile.yml` (namespace `third-party`) holds all pins. Linux `6.18.68` and
  e2fsprogs `1.47.4`: kernel.org release tarballs, not committed (the repository stays small and
  needs no Git LFS) but downloaded at build time (`task third-party:fetch:kernel`/`fetch:e2fsprogs`,
  deps of their build tasks, `scripts/fetch-tarball.sh`, HTTPS only, into `build/downloads/`).
  Every download must pass three checks before it is stored: SHA256 pin, GPG signature (`.tar.sign`
  over the uncompressed tar, verified in an empty temporary keyring) by a pinned primary key
  fingerprint, and the commit pin from the `git archive` header. The signing keys come from the
  kernel.org `pgpkeys` repository instead of WKD (which fails for the kernel's large keys) and are
  trusted only through the fingerprint pin. gpg also accepts signatures by revoked or expired
  keys, so the script requires exactly one `GOODSIG`; `EXPKEYSIG` (key expired since) passes only
  together with the SHA256 pin, never when pinning a new version. A cached tarball is used only if its SHA256 matches the
  pin, and the build containers check it once more before extracting. cloud-hypervisor `v55.0`
  (vendored source tree without `.git`, SSH-signed tag, pinned key and commit). NVIDIA driver
  `620.85.02`: the runfile (~550 MB, proprietary) is not committed either but downloaded at build
  time (`task third-party:fetch:nvidia`, `scripts/fetch-nvidia.sh`, into `build/nvidia/`) and
  checked against the SHA256 pin and NVIDIA's published `.sha256sum` (NVIDIA signs neither). Any
  mismatch aborts the download or vendoring and stores nothing. `task clean` keeps the downloads.
  Builds run in containers pinned by digest; cargo uses `--locked` (crates checked against
  `Cargo.lock`).
- Kernel config `third_party/linux/x86_64.config`: `make allnoconfig` plus a hand-maintained,
  commented fragment; the build fails if a requested option is not active or an excluded one is.
  Deliberately off: kexec, debugfs, `/dev/mem`, SysRq, legacy iptables, module unloading. Modules
  only signed (`MODULE_SIG_FORCE`), i.e. only the NVIDIA ones of the same build. Swap only as zram.
  `CONFIG_ONLY=1` for `build-kernel.sh` writes only the resulting `.config`. The FUSE patch must be
  rebased on every kernel bump (the build fails otherwise). The embedded `vmlinux` is stripped
  (the build checks that notes and program headers, incl. the PVH entry, are unchanged); the
  unstripped one stays in `build/kernel/out/` for debugging.
- Bumping a version: change the pins (kernel/e2fsprogs: version and commit, then
  `task third-party:pin` verifies signature and commit of the new tarballs without a SHA256 pin,
  stores nothing and prints the SHA256 to pin; cloud-hypervisor: `task third-party:vendor`),
  `task build`, then
  `KASTL_CLOUD_HYPERVISOR=internal/embedded/assets/cloud-hypervisor go test ./internal/vm/` (checks
  the CLI arguments against the real binary, no KVM needed).
- Without `embedvm` (`go test`, `go run`) there are no assets: use `KASTL_CLOUD_HYPERVISOR`,
  `KASTL_AGENT`, `KASTL_LFS_TRANSFER`, `KASTL_E2FSCK` (static binaries) and `vm.kernel`. These
  overrides are env vars on purpose, never config (the config comes from the VM).
- Embedded assets are gzip compressed (`cmd/pack-assets`, stdlib only; the SHA256 of the content
  is in the gzip header comment), decompressed by hash into the cache and verified before every
  use; stale hashes are removed.

## CLI and TUI

- grumble CLI with flat commands grouped by `HelpGroup`. `kastl` without a command opens `kastl ui`
  in a terminal and prints the help otherwise.
- Project commands find the workspace by walking up from the current directory, or take the VM ID
  from the global flag `--vm`/`-v` (`loadWorkspace(vmFlag(c))`), resolved through the workspace
  binding (`<data>/workspace`; the ID is validated before it becomes a path). `defaultArgs` moves
  the flag in front of the command (grumble only parses app flags there), never past `--`.
  `kastl ui` passes `--vm` explicitly to every action it runs. It starts with the VM of `--vm`,
  else the first VM bound to the (canonical) project folder of the current directory, selected
  (`tui.Options.SelectVM`/`SelectWorkspace`, applied once, after the first scan that finds VMs).
  A scan shows the inventory at once and collects the VM details (`Backend.Info`, ≤ 2 s each)
  in parallel, each as its own message: a slow VM delays only its own details, which keep the
  previous scan's values until they arrive (dropped if the name now belongs to another project).
- `kastl ui` (Bubble Tea, lazygit-like): panels [1] VMs, [2] details, [3] output/daemon log/console
  log, both also of the previous boot (`l` cycles); single-key actions with a clickable key bar
  that only shows what is possible for the selected VM. `!` releases the mouse to the terminal (`MouseModeNone`, select text without Shift) until
  pressed again; `y` copies all of [3] via OSC 52 (`tea.SetClipboard`), styles stripped and
  neutralized again with `termsafe` so a paste carries no control sequences. The header shows the
  kastl version (`internal/version`: set by `task build` via `-ldflags -X`, else the Go VCS stamp;
  `kastl version`). Actions run the `kastl` binary itself in the background (one job per VM, output
  in [3]); `shell`/`config` suspend the TUI. `kastl ui --host <ssh-host>` only runs
  `ssh -t -- <host> "$SHELL" -lc 'exec kastl ui'` (login shell for `~/.local/bin`; host checked
  against `sshHostPattern`, never starting with `-`): no remote backend, everything stays on that
  host. In an SSH session without `DISPLAY`/`WAYLAND_DISPLAY` (`sshSessionWithoutDisplay`) the UI
  hides `zed` (`tui.Options.WithoutZed`) and `kastl zed` refuses with the `zed ssh://<vm>.<host>…`
  URL for the other computer (after `kastl remote add`): Zed would open on the host. Badges: ✎
  uncommitted in VM, ✎h uncommitted on the host (`git status` in the background, at most one per
  project, a scan waits ≤ 300 ms and otherwise shows the last count, cached 2 s for the selected VM
  and 30 s for the others, at least 9 × as long as the last read took apart: `hostStatusCache`), ↓?
  unfetched VM commits (a guest head not contained in `vm/<branch>`: `BranchesWithUnfetchedCommits`,
  so a status cached before a push shows nothing; with `GIT_NO_LAZY_FETCH=1`, else a guest hash
  would make a partial clone fetch from origin, at most 8 checks per scan (the VM chooses the number
  of branches), more count as unfetched; the checks of `push --force` and `destroy` compare exactly
  with `UnfetchedBranches`), ↓n to review, ↓br fetched VM-only commits on other VM branches
  (`otherVMBranches`, at most 8 checked, cached per project until a host or fetched VM branch head
  or the current branch changes: `otherBranchesCache`, `Repo.BranchesFingerprint`; listed in [2] and
  the stop/destroy dialogs; `m` merges into the current branch `vm/<current>` or a VM branch without
  a host branch of its name that fast-forwards (diverged ones say to rebase):
  `VMInfo.MergeCandidates`; with several it asks which (`pickPrompt`: arrows, 1–9, enter) before the
  fetch, with one it takes it, and the backend checks the choice again after the fetch:
  `uiBackend.Review(vm, branch)`, default `VMInfo.ReviewBranch`; after merging a VM branch into a
  host branch of another name (`ReviewPlan.Branch`/`Into`) of a running VM, `followPrompt` asks
  whether to run `kastl push --switch` as a job (`ActionPushSwitch`; a status hint instead while
  another dialog, a review or a job of the VM is open, as the merge ends at any time)),
  ↑n/↑new to push into the VM, ↑tag
  host tags on the current branch the VM lacks (`gitsync.CompareTags` against the guest's reported
  tags; tags the VM has pointing elsewhere are no badge but a ⚠ in [2], since a push keeps them;
  unknown, so no badge, if the agent reports none; current right after `kastl push`, which refreshes
  the agent's cache; a push from a plain `git push vm` shows within the cache age, ≤ 10 s), ⇡n/⇡new
  not pushed to the host upstream, ⚙ override, ↻ restart needed (also a changed `vm.gpus`;
  `network.internet`, credentials and `hostPorts` compared as `inventory.EgressSettings` of the
  daemon spec and the config), ⚠ guest
  warnings, `GPU` with a passed-through or assigned GPU (model in [2]; `kastl list`: "· GPU", "· GPU
  (auto)" for `vm.gpu` without a pinned one; ↻ not for a picked one). Nothing is fetched
  automatically. [2] lists the newest `tui.MaxNewCommits` fetched VM commits to review, mounts
  (config, like `kastl status`, then those of `kastl mount` from `mounts.json`) and forwards (running: daemon spec, stopped: config); it grows with
  its content, [3] keeps ≥ 1/3.
- Jobs run in their own session (setsid: own process group, no controlling terminal, so nothing can
  prompt on or stop at the TUI terminal). `a` cancels start/build/fetch/push/zed after a
  confirmation: SIGINT to the group (like Ctrl-C; `kastl` cancels its `signalContext`), SIGKILL
  after 10 s; the `after` follow-up is skipped. destroy/recreate/prune/stop/restart are not
  cancelable (half-done state, or the daemon finishes the stop anyway). The VM daemon is detached
  (setsid/systemd unit) and never in the group. Job output comes through a pipe of the UI, so `q`
  with running jobs never just exits (SIGPIPE would kill them halfway): uncancelable jobs block
  quitting, cancelable ones are cancelled after a confirmation and the UI quits when they and any
  merge ended; a job started meanwhile aborts quitting. The merge runs without a timeout; while only
  merges run, a second `q` quits anyway (a hook or LFS download may hang). Quitting never ends an
  open review. Job output: lines over 4 KiB are cut ("(line cut)"), at most 2000 lines / 1 MiB per
  VM. A review loaded in the background opens with `m` only for the same project folder, within 2
  minutes and while the host branch is unchanged; destroy/recreate/fetch/push drop it. The selection
  follows the VM name across scans; dialogs re-check the VM state.
- `M` opens the mount dialog, the UI's only text input (`overview_mount.go`, no bubbles
  dependency): while it is open every key press goes to it with its text (`KeyPressMsg.Text`,
  pastes via `PasteMsg`), control characters dropped, tab switches between directory and name.
  `uiBackend.MountCommand` expands `~/` and refuses relative paths (the UI's working directory
  means nothing to the user), then runs `kastl --vm <id> mount` as a job. `U` lists the mounts of
  `kastl mount` (arrows, 1–9; `f` toggles `--force`) and runs `kastl unmount`.
- `P` runs `git push <remote> <commit>:refs/heads/<b>` (explicit: the confirmed commit to the branch
  of the same name, like push.default=simple; refused if branch, commit or upstream changed, and
  left to the terminal for an upstream of another name or a different pushRemote) after a
  confirmation dialog (outward-facing). It is no background job: the UI suspends and runs it on its
  terminal (`startGitPush`, `terminalCommand`), so ssh and git can ask for a key passphrase, a
  password or a host key; a copy of its output (stdout and stderr through one pipe, ≤ 1 MiB) goes to
  [3] afterwards. Like a shell job it runs in a process group of its own in the terminal's
  foreground (`SysProcAttr.Foreground`), so Ctrl-C/Ctrl-\ never reach the UI or the git it runs
  meanwhile (a merge of another project); it ignores SIGTSTP (`sh` with `trap '' TSTP`, a stopped
  foreground group would hang the terminal), and the UI takes the foreground back with SIGTTOU
  blocked on its thread only (`signal.Ignore` cannot be undone by `signal.Reset` and would be
  inherited by every later command). Output: `WaitDelay` 5 s, so a helper left running with the pipe
  (ssh master, credential daemon) cannot keep the UI suspended.
- `prune` is conservative: only VMs whose workspace is gone or has no `.kastl/config.yaml`, and
  incomplete directories without binding and disks; never running or unclear VMs. A missing
  workspace on a filesystem that is not mounted (mount point recorded in
  `<data>/workspace.mount` on every bind; without a record: below `/media`, `/mnt`,
  `/run/media`) is unknown, not orphaned: an unmounted drive must not cost the VM commits. The
  same holds for a workspace that exists without `.kastl/config.yaml` while its recorded mount
  point is not mounted (the `/media`… fallback applies only to a missing workspace).
  `Plan.Execute` checks each VM again with its VM lock and the allocation lock
  (`Roots.LockAllocation`, against a concurrent `ClaimID`) held and skips busy or changed
  VMs with their override. Orphan overrides are removed under the allocation lock only if their
  ID still has no data or runtime directory. Images from read-only podman stores are ignored.
- `kastl --vm <id> destroy` falls back to `destroyWithoutProject` when the workspace cannot be
  loaded and the VM is not `active` (project gone, no config, unreachable, unbound; never a VM
  whose scan failed): like `prune` for one VM (`Inventory.PlanDestroy`, local override included),
  but it stops a running VM first (with the VM lock) and plans again. No commit backup, the
  project's git remote is left alone. `D` in `kastl ui` offers it for VMs that are not `active`
  (`tui.hasProject`), with a dialog that promises no backup.
- Daemon leftovers (`internal/inventory/runtime.go`): the daemon removes `daemon.pid`/`vmm.pid`
  on every regular exit, so one left behind for a stopped VM means it crashed or was killed
  (`list`: "daemon died", TUI warning). If `vmm.pid` still names a live cloud-hypervisor using
  this VM's API socket (matched by cmdline, not process name), it holds the disks:
  `start`, `build` and `destroy` refuse, `prune` skips the VM.
- `kastl backups` (`internal/gitsync/backups.go`) manages `refs/kastl-backup/<stamp>/<branch>`: a
  backup is redundant if all its commits are on a local branch (`rev-list --not --branches`).
  `prune` deletes only redundant ones unless `--older-than`/`--all` is given (with a warning about
  lost commits) and deletes a ref only if it still points to the listed commit. Refs not in the
  `<stamp>/<branch>` form are ignored. Branch names and subjects come from the VM → `termsafe`.
