# Step 3: Controller, Power Control, and Pool Management

## Objective

A controller process outside the front-end nodes decides when each node is admitted, drained, isolated, power-cycled, or held, and applies those decisions through `gw-ctrl` (`nftables` + HAProxy), the backend shim, and AC power control.

## Components

| Component | Location | Function |
|---|---|---|
| Controller (Go, pure stdlib) | `gw-ctrl` | Event loop, FSM decision core, write-ahead JSON state persistence, idempotent action executor |
| Decision core | [`controller/fsm.go`](../../controller/fsm.go) | Pure function: `Step(event) -> actions`, 0 third-party deps; 14 unit tests passing (`85.9%` coverage) |
| Power control | `MGMT` (or QEMU `virsh` HTTP adapter) | Hard AC power off/on via authenticated HTTP API (wired Ethernet relay or local-auth Shelly plug) |
| HAProxy runtime socket | `gw-ctrl` | Drain, remove, `shutdown sessions server`, add server, static HTTPS maintenance switch |
| `nftables` sets | `gw-ctrl` | `quarantine_ifs` and `booting_ifs` |

## Node states

| State | Meaning |
|---|---|
| `Off` | Never booted by the controller |
| `PowerCycling` | Hard AC power-cycle in progress; `booting_ifs` still closed; burst triggers ignored |
| `Booting` | Power-off confirmed (`EvPowerCycled`); `booting_ifs` (F5/F6) open; `BootStartedAt` recorded |
| `Enrolling` | Short-lived mTLS cert issued; `booting_ifs` closed; awaiting external health check (F12) |
| `Healthy` | Admitted: in HAProxy pool, lifted from `quarantine_ifs`, active cert serial allowed at shim |
| `Draining` | Scheduled rotation: no new connections, finishing in-flight up to `DrainTimeout` |
| `Isolated` | Contained: in `quarantine_ifs`, out of pool, cert cleared at shim; waits for boot slot / `RetryAt` |
| `Held` | Powered off; waits for an operator (`EvOperatorRelease`) |

Fleet modes: **Normal** and **Lockdown** (contains all active/in-flight nodes, powers them off into `Held`, serves maintenance page, boots nothing).

## Decision rules (implemented in `controller/fsm.go`)

- **Trigger (`EvTrigger`)**: isolates immediately regardless of capacity. Triggers while `Off`/`Isolated`/`PowerCycling`/`Held`—or buffered triggers stamped before `BootStartedAt`—are ignored (prevents single-incident bursts from false-counting reinfections).
- **Power-cycle acknowledgement**: `ActPowerCycle` runs `plug off (confirm) -> wait 5–10 s -> mint token & open booting_ifs -> plug on -> EvPowerCycled`. On plug failure (`EvPowerCycleFail`), F5/F6 stay closed, node stays `Isolated` with `RetryBackoff`, alerts, and enters `Held` after `MaxBootFailures`.
- **Health failure (`EvHealthFail`)**: isolates and reboots without counting as security trigger; repeated failures within `HealthFailWindow` (default 5 min) hit `MaxBootFailures` and move the node to `Held` + `ActPowerOff` (stops relay crash-loops).
- **Scheduled rotation**: at `MaxAge` (minus ≤10% jitter), drains one node at a time if `healthy - 1 >= MinHealthy`.
- **Hard ceiling (`HardMaxAge`)**: overrides `MinHealthy` and concurrent in-flight boots/drains; starts forced drain at `HardMaxAge - DrainTimeout` and hard-isolates any node reaching `HardMaxAge`.
- **Combined boot timeout**: `BootTimeout` spans `Booting + Enrolling` combined via `BootStartedAt` (never reset on `EvEnrolled`), always emits `ActIsolate` on timeout, and moves to `Held` after `MaxBootFailures`.
- **Reinfection**: triggers during `Booting`/`Enrolling` or within `ReinfectWindow` of `AdmittedAt` (including `Draining`) count against the image. At `ReinfectLimit`, the image is tainted; with default `AutoRollback=false` the fleet enters **Lockdown** (optional `AutoRollback=true` rolls back to an untainted `PrevImage`).
- **Mass trigger & Lockdown**: `MassTriggerCount` distinct nodes within `MassTriggerWindow` enters Lockdown, isolating and powering off **all** active and in-flight nodes (`Healthy`/`Draining`/`PowerCycling`/`Booting`/`Enrolling`) and enabling the maintenance page.
- **Image publication**: `EvPublishImage` runs through `Step()` so state is persisted write-ahead like every other event.
- **Restart (`Reconcile`)**: restarts in-flight nodes (`PowerCycling`/`Booting`/`Enrolling`/`Draining`) from `Isolated`, re-asserts `ActIsolate` + `ActPowerOff` for `Held`, immediately isolates any `Healthy` node past `HardMaxAge`, marks remaining `Healthy` nodes due for rotation, and unconditionally re-syncs `ActMaintenance`.

Full detail: [CONTROLLER_DESIGN.md](../CONTROLLER_DESIGN.md).

## Action mapping

| Action | Mechanism | Order |
|---|---|---|
| `ActIsolate` | `quarantine_ifs` add & `booting_ifs` remove → HAProxy `shutdown sessions server` + disable → shim active-serial clear | Network first |
| `ActAdmit` | Shim push active cert serial → `quarantine_ifs` remove → HAProxy enable | Allow-map before ingress |
| `ActDrain` | HAProxy `set server state drain` | |
| `ActPowerCycle` | `plug off (confirm)` → wait 5–10 s → mint token & add `booting_ifs` → `plug on` → emit `EvPowerCycled` (or `EvPowerCycleFail` on error) | Power off BEFORE minting token |
| `ActPowerOff` | `plug off` + remove `booting_ifs` | |
| `ActMaintenance` | HAProxy static HTTPS maintenance backend on/off | |
| `ActAlert` | Local alert log / operator webhook | |

State is written to disk (atomic temp-file + `fsync` + `rename`) before actions execute. Every action is idempotent.

## Default parameters

| Parameter | Value |
|---|---|
| `MinHealthy` | 1 |
| `MaxConcurrentBoots` | 1 |
| `MaxAge` / `HardMaxAge` | 4 h / 8 h |
| `BootTimeout` | 5 min (combined `Booting + Enrolling`) |
| `DrainTimeout` | 30 s |
| `RetryBackoff` | 1 min |
| `HealthFailWindow` | 5 min |
| `MaxBootFailures` | 3 |
| `ReinfectWindow` / `ReinfectLimit` | 15 min / 2 |
| `AutoRollback` | `false` |
| `MassTriggerCount` / `MassTriggerWindow` | 2 / 10 min |

## Claims

- **C3.1** Live active traffic (HAProxy + shim) to/from a triggered node is cut off in under 1 second from signal receipt.
- **C3.2** No node remains `Healthy` past `HardMaxAge`, even when another node is booting/draining.
- **C3.3** Before `HardMaxAge - DrainTimeout`, voluntary rotation never reduces healthy nodes below `MinHealthy`.
- **C3.4** Isolation on trigger happens regardless of capacity, and burst triggers from one incident do not falsely taint images.
- **C3.5** After a controller crash at any point, `Reconcile` restores fail-closed state (`Held` powered off, maintenance synced, over-age isolated).

## Verification

| Test | Expected result |
|---|---|
| `go vet ./... && go test -v -cover ./...` in `controller/` | 14/14 PASS (`85.9%` coverage, 0 external deps) |
| Inject trigger while holding active HAProxy + shim streams (20 runs) | Observed packet cutoff p95 < 1 s |
| Burst 3 triggers in 2 ms from Node A | Node A isolated once; `Reinfections == 0`; Mode remains `Normal` |
| Block smart-plug HTTP API; trigger Node A; attempt F5/F6 from Node A | F5/F6 refused; Node A stays `Isolated`; alerts raised; `Held` after 3 failed retries |
| Run with Node A stuck `Booting` while Node B hits `HardMaxAge` | Node B isolated immediately at `HardMaxAge` |
| Trigger Node A, settle to `Healthy`, trigger Node B within 10 min | Lockdown; both nodes isolated, powered off, `Held`; maintenance page active |
| Kill controller during each transition and restart | `Reconcile` converges per restart rule |
