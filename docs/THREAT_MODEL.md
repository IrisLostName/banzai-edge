# Threat Model

> Numbers marked *target* are design goals for the sandbox / homelab MVP; replace them with measured values once Step 6 benchmarks complete.

## System context

A stateful backend that **cannot be restarted or patched on demand** (maintenance windows and hotpatches only) is served through a pool of small, disposable, diskless Nginx nodes that netboot an offline-signed read-only image.

The design does not try to make the front tier unbreakable. It assumes the front tier **will** be compromised and limits what that compromise buys: no path to the backend beyond a narrow typed API, no unapproved egress, no persistent state, and a hard ceiling on how long any node lives.

```mermaid
flowchart LR
  internet["Clients / Internet"] -->|"F1 HTTPS (TLS terminates here)"| gw["gw-ctrl: HAProxy + nftables"]
  gw -->|"F1b /auth/* (bypasses front tier)"| shim["Backend shim (TCB)"]
  gw -->|"F2 HTTP"| f1["Front node A (untrusted)"]
  gw -->|"F2 HTTP"| f2["Front node B (untrusted)"]
  f1 -->|"F3 mTLS, typed API only"| shim
  f2 -->|"F3 mTLS, typed API only"| shim
  shim -->|"F11 127.0.0.1"| be["Fragile backend + DB"]
  ctl["OOB controller (TCB on gw-ctrl)"] -.->|"F8 quarantine_ifs, booting_ifs, HAProxy"| gw
  ctl -.->|"F9 active cert serial allow-map"| shim
  ctl -.->|"F10 AC power off/on"| plug["Relays / Smart plugs"]
  ctl -.->|"F5 signed UKI + per-boot token"| boot["HTTP boot server"]
```

Each front node sits on its own dedicated point-to-point `/30` segment (dedicated NIC on `gw-ctrl` or per-node access VLAN). All traffic to, from, and through `gw-ctrl` is filtered across `input`, `forward`, and `output` by `nftables`. Boot and enrollment paths (`F5`/`F6`) are state-gated at L3/L4 via the controller-managed `booting_ifs` set.

## Security goals

| ID | Goal | Enforced by | Target |
|---|---|---|---|
| G1 | No exfiltration or lateral movement from a compromised front node | Gateway default-deny `input`/`forward`/`output`; IPv6 & DNS disabled; interface-based `quarantine_ifs` | Only `shim:443`, `gw-ctrl` archival log sink (F4), structured alert endpoint (F7), and `chronyd` (UDP 123) are reachable |
| G2 | No unauthorized backend operations or credential harvesting | Backend shim: typed API, `/auth/*` routed directly from HAProxy, Ed25519 user JWTs, persisted active-serial mTLS allow-map, per-node quotas | Node identity never authorizes user data; login credentials never traverse front-end nodes |
| G3 | Bounded dwell time | Unconditional rotation; `HardMaxAge` overrides budget & in-flight boots; cert renewal stops at `HardMaxAge`; reactive isolation | Node lifetime ≤ 8 h; live packet cutoff < 1 s from signal receipt |
| G4 | Availability through single-node loss | N+1 pool, voluntary disruption budget (`MinHealthy`) | Survive loss of 1 of 2 nodes during normal operation |
| G5 | Backend untouched by remediation | All remediation acts on the front tier only | Zero backend restarts caused by the system |

**G1–G3 must hold with every in-node sensor disabled.** In-node detection (Phase 2) only shortens response time; it is never the guarantee.

## Attacker model

**In scope**
- Remote attacker gains RCE and then `root` on a front node (n-day or 0-day in Nginx, a module, or the Linux kernel).
- Attacker reads all front-node memory: node mTLS key, active end-user JWTs in transit during the pre-isolation dwell window.
- Attacker attempts to add secondary IPs on the front NIC, use IPv6 link-local addresses, flood logs/alerts, or tamper with UEFI NVRAM.
- Attacker tampers with or silences anything on the front node, including Tetragon, canaries, and F7 alerts.
- Attacker uses many source IPs and automated re-exploitation.

**Out of scope**
- Hardware/firmware implants or supply-chain compromise of the offline image build host / signing key.
- Compromise of the hardened HAProxy edge process on `gw-ctrl` (acknowledged below as an internet-reachable TCB surface, mitigated by strict OS sandboxing rather than assumed unreachable).
- Abuse of the backend's *legitimate* API by an authenticated end user (application-layer business logic).
- Volumetric DDoS (delegated to an upstream CDN when deployed publicly).
- Integrity of HTTP responses served to clients by a compromised front node during its pre-isolation dwell window.

## Trust boundaries

| Component | Trust | Rationale |
|---|---|---|
| Front node: kernel, RAM, Nginx | **Untrusted** | Processes untrusted proxied requests; assumed `root` at any time. Holds **no** origin TLS keys and **no** login credentials. |
| In-node sensors (Tetragon, canaries — Phase 2) | **Advisory** | Run on an untrusted kernel and can be blinded. A node can only trigger isolation of *itself*. |
| `gw-ctrl` HAProxy | **TCB (internet-exposed edge)** | Terminates client TLS, routes `/auth/*` to shim, serves static HTTPS maintenance page. Runs in a dedicated unprivileged sandboxed systemd unit (`ProtectSystem=strict`, no access to CA or controller keys). |
| `gw-ctrl` `nftables`, controller, HTTP boot server, `chronyd`, quota-capped log sink | TCB | Segregated into separate unprivileged OS units on `gw-ctrl`; CA key readable only by the controller UID. |
| Offline image signing key | TCB (offline) | Never stored on `gw-ctrl`; signs UKI (kernel + cmdline + initramfs with embedded SquashFS SHA-256 / `dm-verity` root hash). |
| Power control (relays / smart plugs) | TCB | MGMT segment only; no in-band path from front nodes. |
| Backend shim + Ed25519 token signing keys | TCB | Only backend surface reachable from front nodes and HAProxy `/auth/*`; small, restartable, patchable. |
| Fragile backend + DB | Trusted, **not hardened** | Binds `127.0.0.1` only; reachable exclusively via the shim. |
| Hardware / UEFI firmware | TCB (accepted risk) | Bare metal exposes firmware to `root`; mitigated operationally with `efi=noruntime`, BIOS password, and disk removal. |

## Threats and mitigations

| # | Threat | Mitigation | Residual risk |
|---|---|---|---|
| T1 | RCE leads to shell/exec (unprivileged Nginx worker) | Phase 2 Tetragon kills `execve` from Nginx workers and alerts via F7; node isolated | Kernel/root bypasses Tetragon; bounded by T2 |
| T2 | In-memory implant, no exec | Default-deny `nftables` (`input`/`forward`/`output`), IPv6 & DNS disabled, unconditional rotation | Legitimate API abuse within quota until rotation (T3) |
| T3 | Scraping over legitimate API / credential theft | `/auth/*` bypasses front nodes; Ed25519 short-lived user JWTs (5–10 min); per-node quotas in shim; quota breach triggers isolation | Active user JWTs routed through compromised node during dwell |
| T4 | Stolen node mTLS key / stale cert replay | 30-min cert TTL renewed only for `Healthy` nodes up to `HardMaxAge`; shim persists active cert serial allow-map + source-IP pinning (no SNAT); `quarantine_ifs` blocks all traffic | Active cert usable only from that node's NIC until isolation or expiry |
| T5 | Alert suppression or alert-channel DoS | Authoritative signals are off-box (gateway denied packets, shim quota, external health); `nftables` log rate-limited; F7 capped at 4 KiB & 1 req/s and dropped once quarantined; F4 logs on quota-capped storage | Detection latency increases; dwell ceiling unaffected |
| T6 | Lateral movement or secondary-IP / IPv6 bypass | Dedicated `/30` per front node; `quarantine_ifs` matches `iifname`/`oifname` on `input`/`forward`/`output`; source-IP pinning; IPv6 disabled | None in topology |
| T7 | Boot poisoning or un-rebooted re-enrollment | UEFI Secure Boot + signed UKI + SquashFS root hash; `PowerCycling` enforces `plug off (confirm) -> wait -> mint token & open booting_ifs -> plug on`; token served strictly by peer interface/IP and deleted on first fetch | Offline signing key compromise (out of scope) |
| T8 | Persistence across reboot (disk or UEFI NVRAM) | Physical disks removed (no soldered eMMC); `efi=noruntime` + BIOS password; hard AC power-cycle; no in-band BMC | Hardware/SPI flash firmware implants (accepted TCB risk) |
| T9 | Self-DoS via alert bursts or cross-node spoofing | Self-only alert attribution; `PowerCycling` ignores burst triggers; mass-trigger enters Lockdown (contains all active nodes, powers off to `Held`, serves maintenance page) | Lockdown is a full outage by design |
| T10 | Reinfection loop | Triggers during boot or within `ReinfectWindow` (including `Draining`) taint the image; default `AutoRollback=false` enters Lockdown instead of downgrading | Outage until fixed image is published |
| T11 | Controller outage or crash | Static `nftables` rules and persisted shim allow-map remain enforced; certs expire after 30 min (front health check returns 503 on expired cert); `Reconcile` restores fail-closed state on restart | Remediation pauses during outage |
| T12 | Node impersonation at enrollment | One-time per-boot token delivered over HTTPS only to `booting_ifs` matching peer interface/IP, valid only in `Booting` state, deleted on first fetch | None in topology |

## Key design decisions

- **Off-box enforcement over on-box detection.** Every hard guarantee is enforced by `gw-ctrl`, the shim, or AC power control. On-box sensors are a Phase 2 accelerator.
- **TLS terminates on hardened HAProxy, not untrusted front nodes.** Front nodes never hold public TLS private keys, and HAProxy can serve HTTPS maintenance pages and perform clean L7 draining / `shutdown sessions`.
- **Isolation is never gated by availability.** A triggered node loses ingress, egress, and backend access immediately—even if zero healthy nodes remain. The disruption budget applies only to voluntary rotation.
- **Integrity over availability in Lockdown.** Entering Lockdown immediately isolates and powers off all active (`Healthy`/`Draining`/`PowerCycling`/`Booting`/`Enrolling`) nodes and switches HAProxy to the maintenance page.
- **No automatic downgrade rollback by default.** `AutoRollback` defaults to `false` so an attacker cannot force a downgrade to an older image with known vulnerabilities.
- **Bare metal vs. microVMs.** Bare metal removes the hypervisor from the attack surface but exposes firmware to `root`; Firecracker microVMs trade smaller firmware exposure for a hypervisor surface. This project validates the full diskless UEFI boot chain in QEMU/OVMF first and optionally on bare metal.

## Accepted residual risks

1. An undetected in-memory implant can use the legitimate API within its quota until rotation. Exposure ≈ per-node quota × dwell time.
2. Short-lived end-user JWTs passing through a compromised node during dwell are exposed (login passwords and refresh tokens are never exposed because `/auth/*` bypasses front nodes).
3. Hardware / SPI-flash firmware persistence on bare metal.
4. A fleet-wide 0-day causes a full outage (Lockdown) until a patched image is published.
5. `gw-ctrl` is a single point of failure for ingress and remediation in the homelab MVP.
