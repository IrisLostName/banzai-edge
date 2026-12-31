# Step 1: Signed Diskless Netboot

## Objective

Front-end nodes boot an offline-signed, read-only operating system image over the network into RAM, with zero persistent local storage and locked-down UEFI NVRAM, verifying the entire boot chain before starting services.

## Components

| Component | Location | Function |
|---|---|---|
| `dnsmasq` | `gw-ctrl` | Static per-segment DHCPv4 (24 h lease > `HardMaxAge`) advertising UEFI HTTP Boot URL |
| HTTP/HTTPS boot server | `gw-ctrl` | Serves the offline-signed Unified Kernel Image (UKI) and SquashFS; also serves the controller's per-boot one-time enrollment token over HTTPS gated by `booting_ifs` |
| Image build pipeline | Developer host / CI | Builds UKI (kernel + cmdline + initramfs with embedded SquashFS SHA-256 / `dm-verity` root hash) and SquashFS (e.g., `mkosi` or Debian `live-build`) |
| Offline signing key | Developer host (never on `gw-ctrl`) | Custom UEFI Secure Boot PK/KEK/db keys (`sbctl`) signing the UKI |

> **Why UEFI Secure Boot + UEFI HTTP Boot + UKI (instead of TFTP + custom iPXE):** Eliminates unauthenticated stage-1 TFTP, avoids unsigned kernel command lines, verifies the SquashFS root hash inside the signed initramfs, and works identically in OVMF (QEMU) and modern x86 mini-PCs.

## Boot sequence

1. Controller confirms AC power-off (`plug off`), waits 5–10 s for capacitor discharge, mints a one-time boot token, opens `booting_ifs` (F5/F6) for that node's interface, and powers the node on (`plug on` → `EvPowerCycled`).
2. Firmware (UEFI Secure Boot enabled with project keys; BIOS password set; network boot first; AC power-on enabled) requests a DHCPv4 lease on the node's `/30` segment and receives its static IP (24 h lease) and UEFI HTTP Boot URL.
3. Firmware downloads the signed UKI (`boot.efi`) and verifies its Secure Boot signature before execution. If tampered or signed by an unknown key, firmware halts.
4. Kernel boots with `efi=noruntime ipv6.disable=1` (read-only cmdline baked into the signed UKI).
5. Signed initramfs downloads the SquashFS image over HTTP/HTTPS, verifies its SHA-256 / `dm-verity` root hash against the digest embedded inside the signed initramfs (halting on mismatch), and mounts it read-only with a `tmpfs` overlay in RAM.
6. Enrollment client fetches its one-time token from the controller HTTPS endpoint (identified strictly by peer segment IP/interface; endpoint deletes token on first fetch and returns 404 unless node is `Booting`), generates a key pair in RAM, and completes enrollment ([Step 5](05-backend-shim-mtls.md)).
7. Services start: `chronyd` time sync, Nginx, log shipper, health endpoint (and Tetragon in Phase 2).

## Firmware and node configuration

- **Boot order:** UEFI HTTP Boot only (no local disk boot entries).
- **Power-on after AC loss:** enabled.
- **Physical storage:** all drives physically removed (choose mini-PCs with removable M.2 and **no soldered eMMC**; QEMU VMs have zero attached disks).
- **UEFI NVRAM hardening:** `efi=noruntime` kernel parameter (and `CONFIG_EFIVAR_FS` disabled where practical) + UEFI setup password so `root` on a front node cannot modify boot order via `efibootmgr` or stash payloads in NVRAM.
- **No in-band BMC/IPMI:** eliminates local `ipmitool` persistence.

## Image contents

- Nginx, `chronyd`, log shipper, enrollment client, local health endpoint (plus Tetragon agent in Phase 2).
- Standard userspace binaries (including `/bin/sh`) are **kept** in v1 rather than stripped (stripping shells breaks systemd/tooling with no security gain against a root attacker).
- Static read-only `/etc/hosts` (DNS is disabled on `FRONT-*`).
- Zero baked-in credentials; per-boot mTLS certificates come exclusively from enrollment ([Step 5](05-backend-shim-mtls.md)).
- Lab-only test images containing the simulated-compromise trigger must be signed with a **separate lab-only key** that is never enrolled in production Secure Boot `db`.

## Interfaces

| Direction | Peer | Protocol | Notes |
|---|---|---|---|
| Node → `gw-ctrl` | DHCPv4 | UDP 67/68 | Allowed only while interface ∈ `booting_ifs`; 24 h lease needs no renewal during ≤8 h lifetime |
| Node → `gw-ctrl` | Boot HTTP/HTTPS | TCP 80/443 | UKI + SquashFS + single-fetch token endpoint; allowed only while interface ∈ `booting_ifs` |

## Assumptions

- Offline signing keys are never present on `gw-ctrl`.
- UEFI firmware enforces Secure Boot and BIOS password correctly.
- Each front-end segment contains exactly one node.

## Claims

- **C1.1** A node runs only an offline-signed UKI and a SquashFS matching the hash embedded inside that UKI.
- **C1.2** No writable state survives an AC power-cycle (zero block devices, `/sys/firmware/efi/efivars` absent/unwritable).
- **C1.3** Cold boot time (power-on to Nginx + enrollment ready) is measurable and repeatable.

## Verification

| Test | Expected result |
|---|---|
| Flip 1 byte in UKI or sign with another key | UEFI Secure Boot halts before kernel starts |
| Flip 1 byte in SquashFS while keeping signed UKI | Signed initramfs / `dm-verity` halts before mounting root |
| Write a file in `/tmp` and `/etc`, power-cycle, check for it | File absent |
| Run `lsblk` and inspect `/sys/firmware/efi/efivars` on a running node | Zero persistent block devices; `efivars` absent/unwritable |
| Manually power on a `Held` node (interface ∉ `booting_ifs`) | DHCP/HTTP boot times out |
| Measure power-on to `Healthy` (20 runs) | p50/p95 recorded |
