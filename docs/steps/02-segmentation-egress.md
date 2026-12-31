# Step 2: Network Segmentation and Egress Control

## Objective

Each front-end node sits on its own point-to-point `/30` segment. `gw-ctrl` filters all traffic across **`input`, `forward`, and `output`** using interface-based sets so that quarantining a node severs both forwarded backend streams and local HAProxy sessions immediately in both directions.

## Components

| Component | Location | Function |
|---|---|---|
| Per-segment NICs (or 802.1Q VLANs) | `gw-ctrl` (4-port N100 or QEMU bridges) | Dedicated `/30` per front node (`front-a`, `front-b`), `backend`, `uplink`, `mgmt` |
| `nftables` | `gw-ctrl` | Default-deny `input`, `forward`, `output`; interface sets `quarantine_ifs` and `booting_ifs`; rate-limited logging |
| HAProxy (sandboxed unit) | `gw-ctrl` | Terminates client TLS, routes `/auth/*` directly to shim, proxies F2 to front nodes, serves HTTPS maintenance page, runs `shutdown sessions server` on isolate |
| `chronyd` | `gw-ctrl` | Local NTP server (`UDP 123`) for `FRONT-*` and `BACKEND` (with `local stratum 10` fallback) |
| Quota-capped log sink (F4) | `gw-ctrl` | Archival logs only, stored on a separate size-capped partition/tmpfs |

## Filtering policy

- **All three chains default-drop:** `chain input`, `chain forward`, and `chain output` have `policy drop`.
- **Interface-based quarantine (both directions):** `set quarantine_ifs { type ifname; }` is checked **before** `ct state established,related accept` in `input`, `forward`, and `output` (matching both `iifname` and `oifname`). This immediately drops active HAProxy keep-alive sessions, active shim return traffic, and secondary-IP hops.
- **Anti-spoofing & single-IP pinning:** Each front node has a `/30` subnet; packets with `iifname "front-a" ip saddr != <node-a-ip>` are dropped and logged. No SNAT is applied between `FRONT-*` and `BACKEND`, preserving source IP for shim verification.
- **IPv6 & DNS disabled:** Front nodes boot with `ipv6.disable=1`, and `gw-ctrl` drops all `meta nfproto ipv6` on `front-*` interfaces. `UDP/TCP 53` from `front-*` is dropped and logged (front nodes use static `/etc/hosts`).
- **State-gated boot window:** `set booting_ifs { type ifname; }` permits F5 (DHCPv4 + boot HTTP/HTTPS) and F6 (enrollment HTTPS) **only** while the controller has placed that interface in `Booting` (verified via `nftables` `input` + `netdev` ingress for raw DHCP sockets).
- **Rate-limited logging:** Every `log` statement uses `limit rate 10/second burst 20 packets` before unconditional `drop` so a compromised node cannot exhaust disk or CPU on `gw-ctrl`.
- **Local service isolation on `gw-ctrl`:** Listeners bind only to their intended segment IPs (never `0.0.0.0` / `::`), and HAProxy, `dnsmasq`, log sink, and controller run under separate unprivileged systemd units (`ProtectSystem=strict`).

## Reference `nftables` structure

```text
table inet filter {
  set quarantine_ifs { type ifname; }
  set booting_ifs    { type ifname; }

  chain input {
    type filter hook input priority 0; policy drop;
    iifname "lo" accept
    iifname "front-*" meta nfproto ipv6 limit rate 10/second burst 20 packets log prefix "front-v6 " drop
    iifname "front-a" ip saddr != <node-a-ip> ip saddr != 0.0.0.0 limit rate 10/second burst 20 packets log prefix "front-spoof " drop
    iifname "front-b" ip saddr != <node-b-ip> ip saddr != 0.0.0.0 limit rate 10/second burst 20 packets log prefix "front-spoof " drop

    # Boot & enrollment (F5/F6) ONLY while in booting_ifs
    iifname @booting_ifs udp dport 67 accept
    iifname @booting_ifs ip daddr <gw-front-ip> tcp dport { 80, 443, <enroll-port> } accept

    # Quarantine overrides established connections in input
    iifname @quarantine_ifs limit rate 10/second burst 20 packets log prefix "quarantine-in " drop

    ct state established,related accept
    iifname "uplink" tcp dport 443 accept                                           # F1 HAProxy HTTPS
    iifname "front-*" ip daddr <gw-front-ip> tcp dport <log-port> accept            # F4 archival logs
    iifname "front-*" ip daddr <gw-front-ip> tcp dport <alert-port> accept          # F7 F7 alerts
    iifname { "front-*", "backend" } ip daddr <gw-seg-ip> udp dport 123 accept      # F13 chronyd NTP
    iifname "backend" ip saddr <shim-ip> ip daddr <gw-be-ip> tcp dport <shim-sig> accept
    iifname "front-*" limit rate 10/second burst 20 packets log prefix "in-deny " drop
  }

  chain forward {
    type filter hook forward priority 0; policy drop;
    iifname "front-*" meta nfproto ipv6 limit rate 10/second burst 20 packets log prefix "fwd-v6 " drop
    iifname @quarantine_ifs limit rate 10/second burst 20 packets log prefix "quarantine-fwd " drop
    oifname @quarantine_ifs drop
    ct state established,related accept
    iifname "front-*" oifname "backend" ip daddr <shim-ip> tcp dport 443 accept     # F3 typed API (no SNAT)
    iifname "front-*" limit rate 10/second burst 20 packets log prefix "fwd-deny " drop
  }

  chain output {
    type filter hook output priority 0; policy drop;
    oifname "lo" accept
    # Allow F12 health probe to Enrolling nodes even while quarantined
    oifname "front-*" ip saddr <gw-front-ip> tcp dport <health-port> accept
    # Allow boot server replies while booting_ifs
    oifname @booting_ifs udp sport 67 accept
    oifname @booting_ifs tcp sport { 80, 443, <enroll-port> } accept
    # Sever active HAProxy / local sessions to quarantined nodes immediately
    oifname @quarantine_ifs drop
    ct state established,related accept
    oifname "front-*" ip saddr <gw-front-ip> tcp dport <nginx-port> accept          # F2 HAProxy -> front
    oifname "backend" ip daddr <shim-ip> tcp dport { 443, <shim-ctl-port> } accept  # F1b /auth/* + F9 ctl
    oifname "mgmt" ip daddr <plug-ips> tcp dport <plug-port> accept                 # F10 power control
    oifname "uplink" accept                                                          # upstream NTP / updates
  }
}
```

## Interfaces

| Interface | Consumer | Function |
|---|---|---|
| `nftables` `quarantine_ifs` / `booting_ifs` | Controller | Interface-level isolation and boot-window gating |
| HAProxy runtime socket | Controller | `set server state drain/maint/ready`, `shutdown sessions server`, maintenance backend switch |
| Denied-packet log stream | Controller (via parser) | Authoritative gateway-sourced triggers |

## Claims

- **C2.1** A front-end node cannot reach any destination outside the allowlist (TCP, UDP, ICMP, DNS, IPv6, or non-allowed local ports on `gw-ctrl`).
- **C2.2** A front-end node cannot reach the other front-end node.
- **C2.3** Adding a node's interface to `quarantine_ifs` immediately drops **both** active HAProxy sessions and active shim streams (in both directions), and cannot be bypassed via secondary IPs or IPv6.
- **C2.4** Denied attempts produce rate-limited log entries without exhausting disk or controller resources.

## Verification

Run from a lab diagnostic image on `front-a`:

| Test | Expected result |
|---|---|
| Connect to internet (TCP/UDP/ICMP), DNS (`UDP/TCP 53`), `front-b`, DB port on `BACKEND`, `MGMT`, and `gw-ctrl` SSH/MGMT IPs | Dropped and logged |
| Repeat all tests over IPv6 (including `fe80::` link-local to `gw-ctrl`) | Dropped and logged |
| Hold an active HAProxy HTTP keep-alive stream AND an active TCP stream to shim, then add `front-a` to `quarantine_ifs` + run HAProxy `shutdown sessions` | Both streams stall/reset within <1 s (verified by `tcpdump` on `front-a` and `backend` bridges) |
| Add a secondary IP in `FRONT-A`'s `/30` subnet while quarantined and retry connections | Dropped (`quarantine_ifs` + `saddr` pinning) |
| Flood 10k blocked UDP packets/sec from `front-a` | Log rate capped at 10/s; `gw-ctrl` disk & CPU stay stable |
