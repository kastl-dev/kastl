# TODO

## Network

- [ ] If a host name from `allowPrivate` resolves to an IPv6 address in a blocked range
      (e.g. NetBird with IPv6), the range around it gets no prohibit route (IPv6 exceptions
      are not routable, see below): blocked destinations in it time out instead of being
      refused at once; nftables still blocks them. Fix: find the IPv6 gateway of the namespace
      (pasta copies it from the host) and route exceptions through it
- [ ] The host's own IPv6 address is unreachable even with an exception (pasta copies it into
      the namespace); IPv6 exceptions get no route (gateway unknown), their range is blocked
      by nftables only (timeout instead of an immediate refusal)

## Egress proxy

`internal/egress`, design in docs/architecture.md.

- [ ] e2e: rootless podman containers and a rootful container bridge in proxy mode, host ports
      with `internet: false`
- [ ] More adapters for OAuth logins with token refresh like those of Claude and Codex (static
      tokens already work)
- [x] Codex login with the ChatGPT plan (unit tests; e2e with a fake OpenAI: `TestVMEgress/logins`;
      Codex 0.180.0 through the proxy against a fake; the design with a real plan in a prototype)
- [ ] Codex: test the finished `service: codex` with a real plan, also the interactive UI, long
      sessions and several VMs

## Configuration

- [ ] Move `vm.nested` from the repo config to the local override: like device passthrough,
      nested virtualization should be enabled by the host only, not by a commit
