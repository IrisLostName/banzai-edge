# Step 6: Validation and Benchmarking

## Objective

Prove every security claim (P1–P10 / C1.1–C5.5), every audit regression scenario, and every component failure mode—first in the **4-VM local QEMU/KVM sandbox**, then optionally on physical hardware—with real packet captures and repeated p50/p95 benchmarks.

## Method

- Compromise is simulated using a lab-only image signed by a **separate lab-only Secure Boot key** (never enrolled in production `db`). No real exploits are used.
- Each timed scenario runs at least **20 times** under a documented synthetic HTTP load (e.g., 50 RPS steady client traffic through HAProxy); report p50 and p95.
- All timestamps use `gw-ctrl`'s synchronized `chronyd` clock.
- `time_to_isolate` measures **real observed packet cutoff** on active HAProxy keep-alive and shim TCP streams (`tcpdump` on `front-a` and `backend` bridges), not merely `nftables` command ack latency.
- Benchmark scripts, pass/fail thresholds, and raw results are committed to the repository.

## Metrics & pass thresholds

| Metric | Start | End | Target threshold |
|---|---|---|---|
| Detection latency | Simulated action on node | Controller receives trigger | Recorded (p50/p95) |
| **Time to isolate (live cutoff)** | Controller receives trigger | Last packet passes on active HAProxy + shim streams (`tcpdump`) | **p95 < 1.0 s** |
| Time to restore capacity | Node isolated | Node `Healthy` again (cold UEFI netboot + enroll + health) | Recorded (p50/p95) |
| Cold boot time | Power applied (`plug on`) | Nginx + enrollment ready | Recorded (p50/p95) |
| Max node age | — | Highest observed node lifetime over 24 h (or accelerated) run | **≤ `HardMaxAge`** |
| Client-visible 5xx rate (voluntary rotation) | — | Failed requests during scheduled rotation | **0%** |

## Scenario matrix

### Security claims & audit regression tests

| Scenario | Claims / Audit IDs tested |
|---|---|
| Tampered UKI or wrong signing key; tampered SquashFS with valid UKI | P1, C1.1 (C5) |
| Runtime write then power-cycle; `lsblk` == 0 devices; `efivars` absent/unwritable | P2, C1.2 (C5) |
| Egress attempts (TCP/UDP/ICMP, DNS 53, IPv6 & `fe80::`, `gw-ctrl` SSH/MGMT, `front-b`, DB) | P3, C2.1, C2.2, C2.4 (C1, H4) |
| Active HAProxy keep-alive + active shim stream cutoff on quarantine; secondary-IP hop bypass attempt | P4, C2.3 (C1) |
| 10k/s denied UDP flood + 100 MB / 100 req/s F7 flood | C2.4, C4.3 (H5) |
| Direct DB connection attempt **from `BACKEND` segment** (not just `front-a`) | P9, C5.1 (M5) |
| User login via `/auth/*` verified absent on `front-a` capture; missing/expired/cross-user JWT rejected | P8, C5.2 (H3) |
| Cross-node token fetch, reused token, wrong-segment cert, **boot-1 stale cert replay after boot-2 rebuild**, post-Pi-reboot allow-map persistence | C5.4, C5.5 (H6, H7) |
| Clock-skewed `backend` reboot with upstream internet cut (`chronyd` sync) | H4 |
| Cert renewal past `HardMaxAge`; `/healthz` returns 503 after cert expiry | P5, C5.3 (M3) |
| Off-box egress trigger with all in-node agents stopped; cross-node F7 alert | P7, C4.2, C4.3 |
| *(Phase 2)* Unprivileged Nginx worker executes `/usr/bin/id`; canary read | P6, C4.1 (M5) |

### Controller behavior (covered by unit tests + live sandbox)

| Scenario | Claims / Audit IDs tested |
|---|---|
| `controller/` pure FSM unit suite (`go test -v -race ./...`) | 14/14 pass (C2, C3, C4, H1, H2, M1, M2, M4) |
| Single trigger + burst of 3 triggers in 2 ms | C3.1, C3.4, P7 (C2) |
| Node B hits `HardMaxAge` while Node A is `Booting` | P5, C3.2 (C4) |
| Trigger Node A → settle `Healthy` → trigger Node B within 10 min | Lockdown contains `Healthy` peers + maintenance page (H1) |
| Repeated trigger within `ReinfectWindow` (default `AutoRollback=false`) | Taints image → Lockdown (no downgrade, M4) |
| Single Nginx stop vs. 3× short-lived Nginx crash-loop | C4.4: no Lockdown/taint; crash-loop holds failing node (M2) |
| Voluntary rotation over 24 h (or accelerated `MaxAge=10m / HardMaxAge=20m`) | C3.2, C3.3 |
| Kill controller during every state transition and restart | C3.5 (`Reconcile` powers off `Held`, syncs maintenance, isolates over-age, M1) |

### Component failures

| Component stopped / faulted | Observe |
|---|---|
| Controller stopped past 30-min cert TTL | Nodes serve until cert expires → shim rejects + `/healthz` returns 503 → HAProxy stops routing F2 |
| Smart plug unreachable during trigger | F5/F6 never open; node stays `Isolated`, cannot re-enroll, alerts, `Held` after 3 retries (C3) |
| Manually power on `Held` node | `booting_ifs` closed → DHCP/HTTP boot times out (H6) |
| Gateway (`gw-ctrl`) stopped | Fail-closed (no bypass path) |
| Backend shim stopped | Front nodes return 5xx; fragile backend untouched |
| Boot server stopped | Combined `BootTimeout` triggers `ActIsolate` and moves to `Held` (H2) |
| Archival log sink (F4) stopped | F7 alerts, gateway logs, and shim signals still reach controller |

## Results template

| Scenario | Environment | Runs | p50 | p95 | Client errors | Pass/fail | Notes |
|---|---|---|---|---|---|---|---|
| | QEMU / Bare metal | | | | | | |
