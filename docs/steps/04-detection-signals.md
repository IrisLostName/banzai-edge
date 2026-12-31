# Step 4: Detection Signals

## Objective

Produce triggers for the controller from authoritative off-box sources first (gateway `nftables`, backend shim, external health prober), plus optional Phase 2 in-node advisory signals (Tetragon eBPF + canary files).

> **Build phasing (MVP):** Off-box authoritative signals (`nftables` denied packets, shim quota/authz failures, external health checks) are built and verified in **Phase 1**. Tetragon eBPF in-node monitoring is added in **Phase 2** as a latency accelerator—every security guarantee G1–G3 must already hold with Tetragon disabled.

## Signal sources

| Source | Phase | Location | Examples | Trust level |
|---|---|---|---|---|
| Gateway denied-packet log | Phase 1 | `gw-ctrl` | Denied egress, DNS, IPv6, secondary-IP spoofing, front-to-front attempts | Authoritative (off-box) |
| Backend shim | Phase 1 | `backend` | Per-node quota exceeded; spike in authz failures; invalid/stale cert serial | Authoritative (off-box) |
| Health prober (F12) | Phase 1 | `gw-ctrl` | HTTP health check failures (including 503 when node cert expires during controller outage) | Availability signal, not security |
| Tetragon + canary files | Phase 2 | Front-end node | `execve` by an unprivileged Nginx worker; canary path open | Advisory (untrusted kernel) |

## Signal handling & F7 hardening

- **Clear path separation:** Archival logs go to **F4** (quota-capped storage); structured security alerts go directly to the controller's **F7** endpoint.
- **Strict F7 input validation:** Fixed minimal JSON schema, `http.MaxBytesReader` capped at **4 KiB**, 1 s read/write timeouts, printable-ASCII field checks, per-interface rate limit (`1 req/s, burst 2`), and **dropped in `nftables input`** as soon as the node enters `quarantine_ifs`.
- **Self-only attribution:** The controller derives `Reporter` strictly from the TCP peer interface/IP (never trusting a self-asserted hostname). Naming a different node isolates the **reporter** instead.
- **Gateway log parser:** Reads rate-limited `nftables` logs (`10/s burst 20`) on `gw-ctrl` and maps `IN=front-a` / `IN=front-b` directly to `EvTrigger{Source: SrcGateway}`.
- **Shim signals:** Authenticated over `BACKEND` to `gw-ctrl` (`EvTrigger{Source: SrcShim}`).
- **Health prober (F12):** Polls each node's local health port (`Enrolling`, `Healthy`, `Draining`). Returns 200 only when Nginx is up **and** the node's mTLS certificate is still valid; returns 503 if expired so HAProxy stops routing F2 during a prolonged controller outage.

## Phase 2 Tetragon policy outline (advisory)

- Kill (`SIGKILL`) and report via F7 any `execve` whose parent is an unprivileged Nginx worker process.
- Report any open of decoy canary paths.

## Interfaces

| Interface | Direction | Format / Hardening |
|---|---|---|
| Alert endpoint (F7) | Node → controller | HTTP/JSON, `<= 4 KiB`, 1 s timeout, `1 req/s` per interface, blocked when quarantined |
| Gateway log parser | Local on `gw-ctrl` | `nftables` rate-limited log prefix + `IN=<iface>` |
| Shim signal | Shim → controller | Authenticated local HTTP/JSON on `BACKEND` |
| Health prober (F12) | `gw-ctrl` → node | HTTP GET `/healthz` (checks Nginx + cert expiry) |

## Claims

- **C4.1** *(Phase 2, scoped)* Without kernel/root compromise, an unprivileged Nginx worker cannot execute another binary (e.g., `/usr/bin/id` or a lab test binary present in the image); the attempt is killed and reported.
- **C4.2** Gateway- and shim-sourced triggers operate completely independently of any software on the front-end node.
- **C4.3** Through F7, a node can cause isolation only of itself, and flooding F7 (oversized payloads or burst alerts) cannot DoS `gw-ctrl` or falsely trigger fleet Lockdown.
- **C4.4** Health failures do not cause Lockdown or image tainting, while repeated short-lived health crash-loops hold only the failing node.

## Verification

Compromise is simulated with a lab-only image signed by a **separate lab key** (never enrolled in production Secure Boot `db`).

| Test | Expected result |
|---|---|
| Attempt outbound TCP/UDP/DNS/IPv6 connection from `front-a` | Gateway drop logged; `SrcGateway` trigger isolates `front-a` |
| Stop all in-node agents, then attempt outbound connection | Gateway-sourced trigger still isolates `front-a` |
| Exceed per-node quota or present stale cert at shim | `SrcShim` trigger isolates `front-a` |
| Node A sends F7 alert naming Node B | Node A isolated; Node B stays `Healthy` |
| Send 100 MB POST and 100 req/s burst to F7 from Node A | Rejected with 413/429; `gw-ctrl` unaffected; Node A isolated without false reinfection |
| Stop Nginx once (health failure) | Node rebooted; `Reinfections == 0`; Mode stays `Normal` |
| Repeat Nginx crash within 5 min × 3 | Node moved to `Held`; no Lockdown; no infinite plug cycling |
| *(Phase 2)* Execute `/usr/bin/id` (present in image) as Nginx worker | Killed with `SIGKILL`; F7 trigger received; node isolated |
| Measure simulated action → trigger receipt (20 runs per signal) | p50/p95 recorded |
