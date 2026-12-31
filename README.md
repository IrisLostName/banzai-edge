# Ephemeral Front Tier (`banzai-edge`)

**Status:** Architecture and decision-core stage. The pure Go remediation controller FSM ([`controller/fsm.go`](controller/fsm.go)) is implemented with **0 third-party dependencies** and passes all 14 scenario/regression unit tests (`go test -v -cover ./...`, 85.9% coverage). Next milestone: 4-VM local QEMU/KVM + OVMF sandbox validation before purchasing physical hardware.

## Purpose

A stateful backend that cannot be restarted or patched on demand is reached from the network only through a pool of disposable, diskless web front-end nodes. The design assumes front-end nodes can be fully compromised (`root`) at any time.

Stated design goals:

1. A compromised front-end node cannot send or receive data outside a fixed allowlist, and cannot reach other front-end nodes.
2. A compromised front-end node cannot perform backend operations beyond a narrow, typed API, and its node identity alone does not authorize access to end-user data.
3. Every front-end node is rebuilt from an offline-signed read-only image within a fixed maximum lifetime (`HardMaxAge`), whether or not a compromise is detected.
4. The service stays available when one front-end node is removed (voluntary rotation respects `MinHealthy`).
5. Remediation never restarts or modifies the backend.

## Scope

| In scope | Out of scope |
|---|---|
| Front-end nodes, gateway, controller, boot infrastructure, backend API boundary | Hardware / UEFI firmware implants (documented TCB risk) |
| Network segmentation, interface-based isolation, egress control | Compromise of the offline image build host or signing key |
| Off-box authoritative signals, advisory in-node signals (Phase 2), automated remediation | Application-level bugs in the backend's own API logic |
| Recovery-time & live packet-cutoff measurement | Volumetric DDoS |
| | Integrity of responses served to clients by a compromised front node before isolation |

## Deployment topologies

### Stage A — Local sandbox (zero hardware cost, validate first)

4 headless QEMU/KVM VMs on a single Linux/WSL2 host using isolated Linux bridges (`br-uplink`, `br-front-a`, `br-front-b`, `br-backend`):
- `gw-ctrl`: Linux router (`nftables`), HAProxy, `chronyd`, HTTP boot server, Go controller.
- `front-a`, `front-b`: Diskless OVMF (UEFI Secure Boot + HTTP Boot) VMs with zero attached disks. Power control is a 20-line HTTP adapter calling `virsh destroy` / `sleep 5` / `virsh start`.
- `backend`: Loopback-only mock backend + DB fronted by the Go backend shim.

### Stage B — Physical homelab MVP (only after Stage A passes Step 6)

| Device | Role |
|---|---|
| 4-port N100 router mini-PC (`gw-ctrl`) | Gateway/router (`nftables`), HAProxy (TLS termination + ingress), `chronyd`, HTTP boot server, Go controller, quota-capped log sink. Dedicated physical NIC per segment eliminates the managed switch and 802.1Q VLANs. |
| 2× diskless mini-PCs (`front-a`, `front-b`) | Disposable front-end nodes (Nginx); physical storage removed, no soldered eMMC. |
| Raspberry Pi / small Linux box (`backend`) | Backend shim (typed API + auth endpoint) and loopback-bound backend + DB. |
| 2× wired Ethernet relays (or local-auth Shelly plugs on dedicated Mgmt Wi-Fi) | Out-of-band AC power control for front-end nodes. |

## Network segments

| Segment | Subnet | Members | Purpose |
|---|---|---|---|
| UPLINK | Host/WAN | `gw-ctrl` external NIC | Client ingress & upstream NTP |
| FRONT-A | `/30` | `gw-ctrl` `front-a` NIC + Node A | Isolates Node A (no L2 peer) |
| FRONT-B | `/30` | `gw-ctrl` `front-b` NIC + Node B | Isolates Node B (no L2 peer) |
| BACKEND | `/29` | `gw-ctrl` `backend` NIC + `backend` host | Backend shim + loopback-only DB |
| MGMT | `/29` | `gw-ctrl` `mgmt` NIC + power relays/plugs | Out-of-band power control & operator access |

All inter-segment traffic is routed without SNAT (so the backend shim sees each front node's true segment IP) and filtered across `input`, `forward`, and `output` by `gw-ctrl`. IPv6 is disabled on `FRONT-*`.

## Traffic flows

| # | Source | Destination | Purpose | When allowed |
|---|---|---|---|---|
| F1 | Clients | `gw-ctrl` HAProxy (HTTPS) | Service ingress & TLS termination | Always (internet-facing TCB edge) |
| F1b | `gw-ctrl` HAProxy | Backend shim (`/auth/*`) | End-user login & short-lived JWT issuance | Always (bypasses front-end nodes) |
| F2 | `gw-ctrl` HAProxy | Front-end node (HTTP) | Proxied web requests | Node is `Healthy` (not in `quarantine_ifs`) |
| F3 | Front-end node | Backend shim (mTLS, TCP 443) | Typed API calls | Node is `Healthy` or `Draining` (not in `quarantine_ifs`) |
| F4 | Front-end node | `gw-ctrl` log sink | Archival logs only (quota-capped partition) | Non-quarantined `FRONT-*` |
| F5 | Front-end node | `gw-ctrl` boot server (DHCP + UEFI HTTP Boot) | Signed UKI + SquashFS + per-boot token fetch | Only while interface is in `booting_ifs` (`Booting` state) |
| F6 | Front-end node | `gw-ctrl` controller enrollment endpoint | Redeem one-time token for short-lived mTLS cert | Only while interface is in `booting_ifs` (`Booting` state) |
| F7 | Front-end node | `gw-ctrl` controller alert endpoint | Structured in-node alerts (≤4 KiB, rate-limited) | Non-quarantined `FRONT-*` |
| F8 | Controller | `gw-ctrl` `nftables` / HAProxy runtime API | `quarantine_ifs`, `booting_ifs`, pool drain/remove + `shutdown sessions` | Always (local) |
| F9 | Controller | Backend shim | Persisted active-cert-serial allow-map push | Always |
| F10 | Controller | Smart plugs / Ethernet relays | Hard AC power off/on | Always (MGMT) |
| F11 | Backend shim | Backend + DB (`127.0.0.1`) | Translated backend calls | Always (loopback only) |
| F12 | `gw-ctrl` health prober | Front-end node health port | Local liveness + cert-expiry probe | `Enrolling`, `Healthy`, `Draining` (explicit `output` allow from `gw-ctrl`) |
| F13 | `FRONT-*` / `BACKEND` | `gw-ctrl` `chronyd` (UDP 123) | Time synchronization (no RTC on Pi) | Non-quarantined `FRONT-*` and `BACKEND` |

**DNS (`UDP/TCP 53`) is completely blocked on `FRONT-*`**; front nodes use static IPs and a read-only `/etc/hosts`.

## Trust assumptions

| Component | Assumed |
|---|---|
| Front-end node kernel, memory, Nginx, in-node agents | Untrusted |
| `gw-ctrl` HAProxy (internet-facing TLS edge) | Hardened/sandboxed TCB surface (explicitly internet-reachable) |
| Controller, `nftables` gateway, boot server, offline image signing key, power control, backend shim, user-token signing keys | Trusted (TCB); isolated per-service OS users on `gw-ctrl` |
| Backend and database | Trusted for integrity, assumed vulnerable, not patchable on demand |
| Hardware and UEFI firmware | Trusted (accepted risk; `efi=noruntime` mitigates OS-to-NVRAM tampering) |

## Security properties (claims to verify in Step 6)

| ID | Claim | Step where built / verified |
|---|---|---|
| P1 | Front-end nodes boot only offline-signed UKI + hash-verified SquashFS images via UEFI Secure Boot | [Step 1](docs/steps/01-signed-netboot.md) |
| P2 | No writable state persists on a front-end node across a power-cycle (no disks, `efi=noruntime`) | [Step 1](docs/steps/01-signed-netboot.md) |
| P3 | Front-end nodes can reach only the destinations in the flow table (IPv4 allowlist, IPv6/DNS blocked); no front-to-front path exists | [Step 2](docs/steps/02-segmentation-egress.md) |
| P4 | Active traffic to and from a node (both HAProxy and shim streams) is cut off within 1 second of signal receipt | [Steps 2](docs/steps/02-segmentation-egress.md), [3](docs/steps/03-controller-power-pool.md) |
| P5 | No node remains `Healthy` past `HardMaxAge`, even during concurrent boots or controller outages | [Steps 3](docs/steps/03-controller-power-pool.md), [5](docs/steps/05-backend-shim-mtls.md) |
| P6 | Without kernel/root compromise, `execve` by an unprivileged Nginx worker is blocked and reported (Phase 2 advisory control) | [Step 4](docs/steps/04-detection-signals.md) |
| P7 | Through the alert channel, a single node can cause isolation only of itself and cannot trigger fleet Lockdown via alert bursts | [Steps 3](docs/steps/03-controller-power-pool.md), [4](docs/steps/04-detection-signals.md) |
| P8 | A node's mTLS certificate alone cannot access end-user data or harvest login credentials (prevents unauthenticated/offline bulk scraping) | [Step 5](docs/steps/05-backend-shim-mtls.md) |
| P9 | The backend and DB bind loopback only and are reachable exclusively through the shim | [Step 5](docs/steps/05-backend-shim-mtls.md) |
| P10 | Every claim above and all failure modes are tested with real packet captures and p50/p95 benchmarks | [Step 6](docs/steps/06-validation-benchmark.md) |

## Build steps

1. [Signed diskless netboot](docs/steps/01-signed-netboot.md)
2. [Network segmentation and egress control](docs/steps/02-segmentation-egress.md)
3. [Controller, power control, and pool management](docs/steps/03-controller-power-pool.md)
4. [Detection signals](docs/steps/04-detection-signals.md)
5. [Backend shim, mTLS, and enrollment](docs/steps/05-backend-shim-mtls.md)
6. [Validation and benchmarking](docs/steps/06-validation-benchmark.md)

## Design & implementation documents

- [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md): goals, attacker model, TCB boundaries, threat/mitigation table
- [docs/CONTROLLER_DESIGN.md](docs/CONTROLLER_DESIGN.md): controller FSM, policies, failure matrix, defaults
- [controller/fsm.go](controller/fsm.go), [controller/fsm_test.go](controller/fsm_test.go): pure stdlib Go decision core and 14 scenario/regression tests
