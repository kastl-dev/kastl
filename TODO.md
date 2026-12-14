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

## Outbound allowlist

- [ ] A third network mode between `internet: false` and `true`: only certain hosts
      (e.g. `api.anthropic.com`, `github.com`, `proxy.golang.org`). Limits exfiltration and
      loading of payloads by compromised code or an agent steered by prompt injection.
      Not by IP list (CDNs share IPs with arbitrary other sites, addresses rotate), but:
  - SNI proxy in the passt sandbox namespace: nftables redirects TCP 443 to it (`redirect`),
    it checks the SNI of the ClientHello against the list, resolves the name **itself** and
    connects there (never to the original destination IP, else `SNI=github.com` to a foreign
    IP). Transparent, not via `HTTPS_PROXY` (ignored or bypassed)
  - DNS proxy that only resolves allowed names (today DNS goes to the host resolver: DNS
    tunneling is already an exfiltration channel)
  - Block everything else: UDP 443 (QUIC, clients fall back to TCP), port 80 at most with a
    `Host` check, no outbound SSH (Git over HTTPS is enough, the VM never pushes)
  - Configuration: the repo config may propose a list, the override can enforce the mode and
    limits the list (intersection), so a commit can never loosen it
  - Document the limit: allowed services remain a channel themselves (push to a foreign
    GitHub repository with a smuggled token, an API with a foreign key)
  - e2e: an allowed host works, a foreign host and a forged SNI fail, DNS for foreign names
    returns nothing

## Configuration

- [ ] Move `vm.nested` from the repo config to the local override: like device passthrough,
      nested virtualization should be enabled by the host only, not by a commit
