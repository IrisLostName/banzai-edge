# banzai-edge (Self-Healing Diskless Front-Tier Gateway Lab)

> **Language:** [简体中文（推荐国内面试官阅读）](README.zh-CN.md) | **English**

**A high-availability gateway lab that automatically isolates, hard power-cycles, and rebuilds compromised front-end web nodes from a signed read-only image in under 1 second.**

### Problem Solved
- Protects a fragile, stateful backend that cannot be restarted or patched on demand, assuming internet-facing front-end nodes can be compromised to `root` at any time.
- Treats front-end nodes as disposable, diskless, RAM-only workers: an out-of-band control plane cuts traffic, cycles AC power, and netboots a clean image on alerts or fixed lifetime expiry.
- Survives single-node loss during isolation or scheduled rotation without ever restarting or modifying the backend.

### Architecture

```mermaid
flowchart LR
  user["Client Traffic (HTTPS)"] --> gw["Gateway & Control Node (HAProxy / nftables / Go Controller)"]
  gw -->|"Direct auth route (bypasses front tier)"| shim["Backend Proxy Shim (mTLS + Rate Limiting)"]
  gw -->|"Proxied requests"| f1["Diskless Front Node A (Read-only OS in RAM)"]
  gw -->|"Proxied requests"| f2["Diskless Front Node B (Read-only OS in RAM)"]
  f1 -->|"mTLS + narrow typed API"| shim
  f2 -->|"mTLS + narrow typed API"| shim
  shim -->|"Loopback 127.0.0.1 only"| be["Protected Backend & DB"]
  gw -.->|"Hard power-cycle / netboot"| pwr["Out-of-Band Power Control (libvirt sandbox / relays)"]
```

### Verification & Benchmark Status

| Check | Status | Measured / Target | Notes |
|---|---|---|---|
| **Go Controller FSM Core** | ✅ Passing | **14 / 14 tests PASS** (**85.9%** coverage, **0** external deps) | Covers burst-alert safety, plug-failure isolation, hard lifetime ceiling, fleet Lockdown, and crash recovery |
| **Live Traffic Cutoff Latency** | ⏳ Sandbox in progress | Target **p95 < 1.0 s** (20+ runs via `tcpdump`) | Measures real packet cutoff on active HAProxy keep-alive and backend streams |
| **Diskless Rebuild Time** | ⏳ Sandbox in progress | Target **p50 / p95** (20+ runs) | Power-on → signed HTTP netboot → short-lived cert enrollment → healthy in pool |
| **Fault-Injection Matrix** | ⏳ Sandbox in progress | **7 failure modes** planned | Controller/power/boot/shim/clock-skew fault tests in [Step 6](docs/steps/06-validation-benchmark.md) |

### Reproduce in One Command

```bash
# Verify the zero-dependency Go remediation FSM (14 scenario & audit-regression tests)
cd controller && go vet ./... && go test -v -cover ./...
```

> Full 4-VM local KVM/libvirt sandbox scripts (reproducing live cutoff, power-cycling, and diskless UEFI netboot at zero hardware cost) are being built next and will be linked here once benchmarked.

---

### Tech Stack

- **KVM/libvirt Virtualization:** Single-host 4-VM sandbox over isolated Linux bridges, using `virsh` to emulate out-of-band power control and diskless cold boots.
- **nftables Firewall:** Default-drop `input`/`forward`/`output` filtering with interface-based quarantine sets, source-IP pinning, and IPv6/DNS egress blocking.
- **HAProxy Load Balancing:** Client TLS termination, direct `/auth/*` routing to the backend proxy, active session termination on isolation, and automatic static maintenance fallback.
- **PXE/HTTP Network Boot (Diskless Provisioning):** Zero local disks; UEFI Secure Boot + HTTP Boot loads an offline-signed read-only image into RAM so power loss wipes all runtime state.
- **mTLS Certificate System:** 30-minute short-lived per-node certificates issued at boot, backed by a persisted active-serial allow-map and source-IP binding to block stale cert replay.
- **chrony Time Sync:** Local NTP server on the gateway keeping isolated internal nodes synchronized (preventing cert failures on clockless hardware like Raspberry Pi).
- **Go Automation Controller:** Zero-dependency standard-library state machine with write-ahead persistence, idempotent recovery, disruption budgeting, and reinfection circuit breaking.

---

### Detailed Documentation

Security claims, traffic flow matrices, threat modeling, and step-by-step build guides live in `docs/`:

- **Full Specification & Flow Matrix:** [docs/ARCHITECTURE_SPEC.md](docs/ARCHITECTURE_SPEC.md)
- **Threat Model & Trust Boundaries:** [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md)
- **Controller State Machine & Policies:** [docs/CONTROLLER_DESIGN.md](docs/CONTROLLER_DESIGN.md)
- **Step-by-Step Build & Verification Guides:**
  1. [01 - Signed Diskless Netboot](docs/steps/01-signed-netboot.md)
  2. [02 - Network Segmentation & Egress Control](docs/steps/02-segmentation-egress.md)
  3. [03 - Controller, Power Control & Pool Management](docs/steps/03-controller-power-pool.md)
  4. [04 - Detection Signals & Alert Hardening](docs/steps/04-detection-signals.md)
  5. [05 - Backend Shim, mTLS & Enrollment](docs/steps/05-backend-shim-mtls.md)
  6. [06 - Validation & Benchmarking](docs/steps/06-validation-benchmark.md)
- **Controller Source & Tests:** [controller/fsm.go](controller/fsm.go), [controller/fsm_test.go](controller/fsm_test.go)
