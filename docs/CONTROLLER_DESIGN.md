# OOB Remediation Controller: Design

The controller decides **when** a front node is contained, rotated, power-cycled, or held. It does not sit in the data path. Enforcement state lives in `gw-ctrl` (`nftables` + HAProxy), the backend shim (persisted active-cert-serial allow-map), and AC power relays/plugs.

Code: [`controller/fsm.go`](../controller/fsm.go) (pure stdlib Go decision core, 0 third-party dependencies), [`controller/fsm_test.go`](../controller/fsm_test.go) (14 scenario & audit-regression unit tests).

## Structure

```mermaid
flowchart LR
  subgraph signals["Signal adapters"]
    tet["F7 In-node alerts (advisory, Phase 2)"]
    gwlog["Gateway denied-packet log"]
    shim["Shim quota & authz failures"]
    hc["External health checks"]
    tick["Ticker"]
    plugres["Power-cycle result (EvPowerCycled / Fail)"]
  end
  signals --> fsm["Pure FSM: Step(event) returns actions"]
  fsm --> store["Persist state (write-ahead)"]
  store --> exec["Executor: idempotent actions"]
  exec --> gw["nftables (quarantine_ifs, booting_ifs) + HAProxy"]
  exec --> sh["Shim active-cert-serial allow-map & CA"]
  exec --> pw["Power relays/plugs + HTTP boot token"]
  exec --> pager["Alerts"]
```

- **FSM core is pure.** No I/O, no clock, no randomness, zero external dependencies. Every state mutation—including publishing a new image (`EvPublishImage`)—goes through `Step(ev)`.
- **Persist before act.** The new state is written ahead of executing actions. Every action is idempotent, so a crash at any point recovers cleanly via `Reconcile(at)`.
- **Executor order for isolation: network first.** Add the node's interface to `quarantine_ifs` and remove it from `booting_ifs` (blocks `input`, `forward`, and `output` in both directions), immediately run HAProxy `shutdown sessions server` + disable server, and clear the node's active cert serial at the shim. *Time-to-isolate* is measured from signal receipt to observed live packet drop on active HAProxy and shim streams.
- **Executor order for power-cycle: power off BEFORE minting boot token.** `ActPowerCycle` executes: `plug off (confirm API success) → wait 5–10 s capacitor discharge → mint one-time token & open booting_ifs (F5/F6) → plug on → emit EvPowerCycled`. If plug-off fails, the executor emits `EvPowerCycleFail` without opening F5/F6.

## Signals

| Signal | Origin | Trust | Reaction |
|---|---|---|---|
| Unexpected `execve`, canary access (Phase 2) | F7 endpoint (≤4 KiB, rate-limited) | Advisory; can be suppressed | Isolate **the reporting node only** (derived from peer interface/IP) |
| Denied egress, secondary IP, IPv6, or front-to-front attempt | Gateway `nftables` (rate-limited log) | Authoritative | Isolate |
| Per-node quota exceeded, authz failure spike | Backend shim | Authoritative | Isolate |
| Health check failure | External prober on `gw-ctrl` | Availability, not security | Isolate and reboot; repeated short-lived failures within `HealthFailWindow` hold the node (`Held`) |
| Rotation / dwell ceiling due | Controller clock (`EvTick`) | n/a | Drain (`MaxAge`), force drain (`HardMaxAge - DrainTimeout`), or hard-isolate (`HardMaxAge`) |

A node can report only on itself (source interface/IP must match the named node). Cross-node reports isolate the reporter. Triggers arriving while a node is `Off`, `Isolated`, `PowerCycling`, or `Held`—or buffered triggers with timestamp `< BootStartedAt`—are ignored so a single incident burst cannot double-count as reinfection.

## Node lifecycle

```mermaid
stateDiagram-v2
    [*] --> Off
    Off --> PowerCycling: boot slot free
    Isolated --> PowerCycling: boot slot free & RetryAt elapsed (Normal)
    PowerCycling --> Booting: EvPowerCycled
    PowerCycling --> Isolated: EvPowerCycleFail (with RetryBackoff) or timeout
    PowerCycling --> Held: max boot failures
    Booting --> Enrolling: EvEnrolled (preserves BootStartedAt)
    Booting --> Isolated: combined BootTimeout or trigger
    Booting --> Held: max boot failures
    Enrolling --> Healthy: EvHealthOK (admitted)
    Enrolling --> Isolated: admission refused, combined BootTimeout, or trigger
    Enrolling --> Held: max boot failures
    Healthy --> Draining: MaxAge (budget allows) or approaching HardMaxAge
    Draining --> Isolated: EvDrained, DrainTimeout, HardMaxAge, or trigger
    Healthy --> Isolated: trigger, HardMaxAge, or EvHealthFail
    Healthy --> Held: short-lived EvHealthFail crash-loop limit
    Isolated --> Held: Lockdown (ActPowerOff)
    Held --> Isolated: EvOperatorRelease
```

**Invariants:**
1. A node's interface is in `quarantine_ifs` unless it is `Healthy` or `Draining` (with `F12` health probes explicitly permitted from `gw-ctrl` during `Enrolling`). Only `ActAdmit` lifts `quarantine_ifs`; `ActIsolate` re-asserts it.
2. A node's interface is in `booting_ifs` (F5/F6 open) **only** after `EvPowerCycled` confirms power-off and only while in `Booting`.
3. `BootTimeout` spans `Booting + Enrolling` combined via `BootStartedAt` (never reset on `EvEnrolled`), and timeout always emits `ActIsolate`.

## Policies

### Reactive vs. scheduled

| | Reactive (`EvTrigger`) | Scheduled (rotation / dwell ceiling) |
|---|---|---|
| Path | `Healthy`/`Draining` → `Isolated` immediately | `MaxAge`: `Healthy → Draining → Isolated`; `HardMaxAge`: immediate `Isolated` |
| Gated by disruption budget | **Never** | `MaxAge`: yes; `HardMaxAge`: **never** (overrides `MinHealthy` and in-flight boots/drains) |
| Graceful drain | No; node is untrusted | Yes before `HardMaxAge` (up to `DrainTimeout`); hard-isolated at `HardMaxAge` |
| Counts toward reinfection / mass-trigger | Yes | No |

Rotation targets `MaxAge` minus up to 10% jitter. Voluntary rotation runs at most one disruption at a time (`Draining + PowerCycling + Booting + Enrolling == 0`). Publishing a new image via `EvPublishImage` marks nodes on older images due for rotation under the same budget.

### Disruption budget & crash-loop protection

- `MinHealthy` is the floor for *voluntary* rotation only.
- `HardMaxAge` overrides `MinHealthy` and concurrent in-flight boots/drains: draining begins at `HardMaxAge - DrainTimeout` (with alert if below `MinHealthy`), and any node still `Healthy` or `Draining` at `HardMaxAge` is immediately isolated.
- `MaxConcurrentBoots` caps `PowerCycling + Booting + Enrolling` to prevent boot storms. Isolated nodes queue oldest-first subject to `RetryAt`.
- Short-lived `EvHealthFail` events occurring within `HealthFailWindow` (default 5 min) of admission increment `ConsecutiveHealthFails`; hitting `MaxBootFailures` moves the node to `Held` + `ActPowerOff` to prevent infinite smart-plug relay cycling.
- Whenever zero nodes are `Healthy`, `gw-ctrl` HAProxy serves a static HTTPS maintenance page.

### Reinfection-loop detection

A trigger counts as a **reinfection** of the node's image if it fires during `Booting` / `Enrolling` (after `BootStartedAt`), or during `Healthy` / `Draining` within `ReinfectWindow` of `AdmittedAt`.

When an image reaches `ReinfectLimit` reinfections:
1. The image is marked **tainted**; no node running it will be admitted again.
2. **Default (`AutoRollback: false`)**: the fleet enters **Lockdown** immediately so an attacker cannot force a downgrade to an older image.
3. **Optional (`AutoRollback: true`)**: if an untainted `PrevImage` exists, the controller rolls back to it and marks remaining nodes on the tainted image due for rotation; otherwise it enters **Lockdown**.

### Mass trigger and Lockdown

If `MassTriggerCount` distinct nodes trigger within `MassTriggerWindow`, or an image is tainted without rollback, the fleet enters **Lockdown**:
- **All active and in-flight nodes** (`Healthy`, `Draining`, `PowerCycling`, `Booting`, `Enrolling`) are immediately isolated.
- Every `Isolated` node transitions to `Held` + `ActPowerOff` (dropping RAM-resident implants). Nothing boots.
- Any racing late `EvPowerCycled` for a `Held` node re-emits `ActIsolate` + `ActPowerOff`.
- Ingress immediately switches to the static maintenance page.
- Only `EvOperatorRelease` (with an untainted `CurrentImage`) can end Lockdown.

## Fail-open vs. fail-closed

| Component down | Behavior | Mode |
|---|---|---|
| **Controller** | Healthy nodes keep serving until their 30-min cert expires. Static `nftables` rules stay active. Front-node health endpoint checks local cert expiry and returns 503 once expired so HAProxy stops routing F2. | Fail-open for serving, **bounded by cert TTL**; fail-closed for admission & egress |
| Controller crash mid-action | Write-ahead persisted state reloaded; `Reconcile(at)` restarts in-flight nodes (`PowerCycling`/`Booting`/`Enrolling`/`Draining`) from `Isolated`, re-asserts `ActIsolate` + `ActPowerOff` for `Held` nodes, isolates any `Healthy` node past `HardMaxAge`, marks remaining `Healthy` nodes due for rotation, and unconditionally re-syncs `ActMaintenance`. | Fail-closed |
| Gateway (`gw-ctrl`) | No bypass path exists | Fail-closed |
| Backend shim | Front nodes return 5xx; fragile backend untouched | Fail-closed |
| Smart plug unreachable | Executor emits `EvPowerCycleFail`; F5/F6 never opened; node stays `Isolated` with `RetryBackoff` and moves to `Held` after `MaxBootFailures` | Fail-closed |
| Boot server | Boots time out after combined `BootTimeout`, emit `ActIsolate`, and end in `Held`; existing nodes stop when certs expire at `HardMaxAge` | Fail-closed |
| Archival log sink (F4) | Archival logs drop; F7 alerts, gateway logs, and shim signals still reach controller directly | Degraded logging only |

## Default policy (2 front nodes)

| Field | Value | Why |
|---|---|---|
| `MinHealthy` | 1 | N+1 with two nodes |
| `MaxConcurrentBoots` | 1 | Avoid boot server / power-cycle contention |
| `MaxAge` / `HardMaxAge` | 4 h / 8 h | Hard dwell ceiling 8 h |
| `BootTimeout` | 5 min | Combined `Booting + Enrolling` budget (cold boot 30–120 s) |
| `DrainTimeout` | 30 s | Short-lived HTTP requests |
| `RetryBackoff` | 1 min | Cooldown after `EvPowerCycleFail` |
| `HealthFailWindow` | 5 min | Crash-loop detection window for `EvHealthFail` |
| `MaxBootFailures` | 3 | Hold for human inspection |
| `ReinfectWindow` / `ReinfectLimit` | 15 min / 2 | Two fast re-compromises taint the image |
| `AutoRollback` | `false` | Prefer Lockdown over downgrade by default |
| `MassTriggerCount` / `MassTriggerWindow` | 2 / 10 min | Both nodes in 10 min indicates fleet-wide incident |
| Node cert TTL | 30 min | Fail-open bound during controller outage |
