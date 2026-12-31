# Step 5: Backend Shim, mTLS, and Enrollment

## Objective

Front-end nodes reach the backend exclusively through a small typed API service (the shim). Nodes authenticate with short-lived mTLS certificates obtained via a power-cycle-gated enrollment flow. End-user authentication (`/auth/*`) bypasses front-end nodes completely, and end-user data access is authorized strictly by short-lived Ed25519 user JWTs.

## Components

| Component | Location | Function |
|---|---|---|
| Backend shim (Go) | `backend` host | Typed API, `/auth/*` login & Ed25519 JWT issuer, mTLS termination, persisted active-cert-serial allow-map, source-IP pinning, per-node quotas |
| Fragile backend + database | `backend` host (`127.0.0.1` only) | Existing service; never exposed on non-loopback interfaces; untouched by remediation |
| Certificate authority | Controller (`gw-ctrl`, controller UID only) | Issues and renews 30-min node mTLS certificates (never past `AdmittedAt + HardMaxAge`) |
| `chronyd` | `gw-ctrl` (server) + `backend` & `FRONT-*` (clients) | Keeps clocks synchronized without internet access (critical on Raspberry Pi without RTC) |
| Enrollment client | Front-end image | Fetches one-time token over HTTPS, generates key pair in RAM, completes CSR enrollment |

## Enrollment flow

1. Controller executes `ActPowerCycle`: confirms `plug off`, waits 5–10 s discharge, mints a one-time token bound to `(node_id, boot_id)`, opens `booting_ifs` (F5/F6) for that node's interface, powers on (`plug on`), and emits `EvPowerCycled` (`PowerCycling -> Booting`).
2. Node boots the signed UKI + hash-verified SquashFS ([Step 1](01-signed-netboot.md)) and syncs clock via `chronyd` (F13).
3. Enrollment client fetches its one-time token from `gw-ctrl`'s HTTPS endpoint. The server derives the node strictly from peer interface/IP (no URL node parameter), returns 404 unless the node is `Booting`, and **deletes the token on first fetch**.
4. Enrollment client generates a key pair in RAM and submits CSR + token to F6.
5. Controller verifies token (unused, matches node) and state (`Booting`), issues a 30-min mTLS cert identifying `node_id` with a unique serial, closes `booting_ifs` (F5/F6), and transitions the node to `Enrolling`.
6. Once F12 health check passes (`EvHealthOK`), `ActAdmit` pushes `active_serial[node_id] = serial` to the shim's **persisted** allow-map, removes the node from `quarantine_ifs`, and enables it in HAProxy.
7. Node renews before 30-min expiry. Controller renews only if `Healthy` and caps `NotAfter <= AdmittedAt + HardMaxAge`, pushing the updated serial to the shim.

## End-user authentication & shim request handling

- **Direct `/auth/*` path (F1b):** HAProxy routes `/auth/*` directly to the backend shim (bypassing `FRONT-*` completely). Plaintext user passwords never touch front-end nodes, and the shim issues short-lived (5–10 min), narrowly scoped Ed25519 JWTs with **no refresh tokens** exposed to front-end paths.
- **Typed front-to-back API (F3):** For every request from `FRONT-*`, the shim verifies:
  1. Client mTLS certificate is valid, issued by the project CA, and its serial matches the persisted `active_serial[node_id]` allow-map (immediately rejecting both revoked nodes and stale certs from prior boots of the same node!).
  2. Certificate's `node_id` matches the TCP peer source IP (requires routing without SNAT on `gw-ctrl`).
  3. End-user Ed25519 JWT signature, expiry, and `sub`/scope match the requested resource.
  4. Per-node rate/quota budget is not exceeded.
  5. Payload validates against the strict typed API schema.
  6. Translates to loopback (`127.0.0.1`) backend calls scoped to the authenticated user.

Failed checks are rejected and reported to the controller as `SrcShim` triggers.

## Interfaces

| Interface | Direction | Notes |
|---|---|---|
| Token & enrollment (F5/F6) | Node → `gw-ctrl` | HTTPS, gated by `booting_ifs`, peer-IP attributed, single-use |
| Direct auth (F1b) | HAProxy → shim | `/auth/*` login & Ed25519 JWT issuance (bypasses front nodes) |
| Shim API (F3) | Node → shim | mTLS + Ed25519 user JWT; no SNAT |
| Allow-map control (F9) | Controller → shim | Persisted on disk (`active_serial[node_id]`); updated on `ActAdmit` / cleared on `ActIsolate` |
| Backend (F11) | Shim → backend/DB | `127.0.0.1` loopback only |
| Time sync (F13) | `FRONT-*` / `BACKEND` → `gw-ctrl` | `chronyd` UDP 123 |

## Claims

- **C5.1** The backend and database bind `127.0.0.1` only and reject connections from any host on `BACKEND` (not merely blocked by `gw-ctrl`).
- **C5.2** A valid node mTLS certificate without a valid user JWT grants zero access to end-user data, and login credentials never traverse front-end nodes (prevents unauthenticated/offline bulk scraping; active user JWTs routed during dwell remain a documented residual risk).
- **C5.3** A node's certificate cannot be renewed past `AdmittedAt + HardMaxAge`.
- **C5.4** An enrollment token cannot be fetched by another node, reused twice, or redeemed without confirmed power-cycle.
- **C5.5** After isolation, rebuild, or a `backend` host reboot, the shim rejects revoked or prior-boot certificates even if gateway rules are manually removed.

## Verification

| Test | Expected result |
|---|---|
| From `BACKEND` segment (e.g., `gw-ctrl`'s backend NIC), connect directly to DB port | Connection refused (proves loopback-only binding, not just gateway drop) |
| Perform user login via HAProxy `/auth/login` while capturing packets on `front-a` | Zero login credentials seen on `front-a` |
| Call shim with valid node cert and missing/expired/cross-user JWT | Rejected |
| Request `front-a`'s boot token from `front-b`, or reuse a token twice | 404 / rejected |
| Present Node A's cert from Node B's segment | Rejected (source-IP mismatch) |
| Capture Node A's boot-1 cert/key, rebuild Node A (boot-2 admitted), replay boot-1 cert | Rejected (serial not in `active_serial` allow-map) |
| Isolate Node A, reboot `backend` host, remove gateway rule manually, call shim with Node A's cert | Still rejected (allow-map persisted on disk) |
| Reboot `backend` with skewed clock and upstream internet cut | `chronyd` syncs from `gw-ctrl` before shim accepts mTLS |
| Hold a node `Healthy` past `HardMaxAge` with rotation disabled | Renewal refused; cert expires; `/healthz` returns 503 |
