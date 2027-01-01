#!/usr/bin/env bash
set -euo pipefail

# Stage A VM manager for banzai-edge (4 headless QEMU/KVM VMs on qemu:///system):
#   Core (disk-backed):
#     - gw-ctrl : 2 vCPU, 1024 MiB RAM, 4 virtio NICs across br-uplink/br-front-a/br-front-b/br-backend
#     - backend : 1 vCPU, 1024 MiB RAM, 1 virtio NIC strictly on br-backend
#   Front (diskless OVMF UEFI Secure Boot, zero attached disks):
#     - front-a : 1 vCPU, 1024 MiB RAM, q35+SMM, 1 virtio NIC strictly on br-front-a
#     - front-b : 1 vCPU, 1024 MiB RAM, q35+SMM, 1 virtio NIC strictly on br-front-b
#
# All VM images, overlays, seed ISOs, OVMF NVRAM files, XMLs, and lab SSH keys
# live strictly on drive C: inside WSL2 Ubuntu-24.04 (NEVER inside the repo).
#
# WSL2 keepalive requirement ([A1]):
#   WSL2 stops the distro systemd instance ~8s after the last host wsl.exe exits.
#   Hold an active WSL2 session open (e.g. `wsl -d Ubuntu-24.04 -- sleep 1800`)
#   while VMs are running, and run `sudo sandbox/vms.sh stop` before closing it
#   so qcow2 filesystems remain clean.

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly NET_SH="${SCRIPT_DIR}/net.sh"
readonly LIBVIRT_URI="qemu:///system"

readonly IMG_ROOT="/var/lib/libvirt/images/banzai"
readonly BASE_DIR="${IMG_ROOT}/base"
readonly OVERLAY_DIR="${IMG_ROOT}/overlays"
readonly SEED_DIR="${IMG_ROOT}/seeds"
readonly XML_DIR="${IMG_ROOT}/xml"
readonly NVRAM_DIR="${IMG_ROOT}/nvram"

readonly IMG_NAME="noble-server-cloudimg-amd64.img"
readonly IMG_URL="https://cloud-images.ubuntu.com/noble/current/${IMG_NAME}"
readonly SHA256_URL="https://cloud-images.ubuntu.com/noble/current/SHA256SUMS"
readonly BASE_IMG="${BASE_DIR}/${IMG_NAME}"
readonly SHA256_FILE="${BASE_DIR}/SHA256SUMS"
readonly OVERLAY_SIZE="10G"

readonly OVMF_CODE="/usr/share/OVMF/OVMF_CODE_4M.secboot.fd"
readonly OVMF_VARS_TEMPLATE="/usr/share/OVMF/OVMF_VARS_4M.fd"

readonly LAB_USER="banzai"
readonly LAB_HOME="/home/${LAB_USER}"
readonly KEY_DIR="${LAB_HOME}/.local/share/banzai-sandbox"
readonly KEY_PATH="${KEY_DIR}/id_ed25519"
readonly KEY_PUB="${KEY_PATH}.pub"

readonly GW_DOM="gw-ctrl"
readonly BE_DOM="backend"
readonly FRONT_A_DOM="front-a"
readonly FRONT_B_DOM="front-b"
readonly CORE_DOMS=("${GW_DOM}" "${BE_DOM}")
readonly FRONT_DOMS=("${FRONT_A_DOM}" "${FRONT_B_DOM}")

# Deterministic MACs and addressing
readonly DEFAULT_UPLINK_CIDR="10.250.0.1/24"
readonly GW_MAC_UPLINK="52:54:00:ba:00:02"
readonly GW_MAC_FRONT_A="52:54:00:ba:01:01"
readonly GW_MAC_FRONT_B="52:54:00:ba:02:01"
readonly GW_MAC_BACKEND="52:54:00:ba:03:01"
readonly BE_MAC_BACKEND="52:54:00:ba:03:02"
readonly FRONT_A_MAC="52:54:00:ba:01:02"
readonly FRONT_B_MAC="52:54:00:ba:02:02"

readonly GW_IP_UPLINK="10.250.0.2"
readonly GW_GW_UPLINK="10.250.0.1"
readonly BE_IP_BACKEND="10.250.3.2"
readonly GW_IP_BACKEND="10.250.3.1"

# [L2-S04] Script-level EXIT cleanup so temp files never leak on exit 1 or set -e.
TEMP_CLEANUP_PATHS=()

cleanup_temp_paths() {
    local p
    if (( ${#TEMP_CLEANUP_PATHS[@]} == 0 )); then
        return 0
    fi
    for p in "${TEMP_CLEANUP_PATHS[@]}"; do
        if [[ -n "${p}" && -e "${p}" ]]; then
            rm -rf "${p}"
        fi
    done
}

register_temp_path() {
    TEMP_CLEANUP_PATHS+=("$1")
}

unregister_temp_path() {
    local target="$1" p kept=()
    if (( ${#TEMP_CLEANUP_PATHS[@]} > 0 )); then
        for p in "${TEMP_CLEANUP_PATHS[@]}"; do
            if [[ "${p}" != "${target}" ]]; then
                kept+=("${p}")
            fi
        done
    fi
    TEMP_CLEANUP_PATHS=("${kept[@]}")
}

trap cleanup_temp_paths EXIT

require_root() {
    if [[ "${EUID}" -ne 0 ]]; then
        echo "error: this command must be run as root" >&2
        exit 1
    fi
}

# [A10] Refuse mismatched UPLINK_CIDR overrides because guest addressing is hardcoded.
validate_uplink_cidr_override() {
    local override="${UPLINK_CIDR:-}"
    if [[ -n "${override}" && "${override}" != "${DEFAULT_UPLINK_CIDR}" ]]; then
        echo "error: unsupported UPLINK_CIDR override '${override}': vms.sh requires default '${DEFAULT_UPLINK_CIDR}' (unset or matching)" >&2
        exit 1
    fi
}

require_tools() {
    local target="$1"
    local t missing=() tools=(virsh awk grep mktemp)
    if [[ "${target}" == "core" || "${target}" == "all" ]]; then
        tools+=(qemu-img cloud-localds curl sha256sum ssh-keygen ssh)
    fi
    for t in "${tools[@]}"; do
        if ! command -v "${t}" >/dev/null 2>&1; then
            missing+=("${t}")
        fi
    done
    if (( ${#missing[@]} > 0 )); then
        echo "error: missing required host tool(s): ${missing[*]}" >&2
        echo "hint: apt-get install -y --no-install-recommends cloud-image-utils" >&2
        exit 1
    fi
}

require_ovmf() {
    if [[ ! -r "${OVMF_CODE}" || ! -r "${OVMF_VARS_TEMPLATE}" ]]; then
        echo "error: missing OVMF Secure Boot firmware (${OVMF_CODE} or ${OVMF_VARS_TEMPLATE})" >&2
        exit 1
    fi
}

ensure_dirs() {
    install -d -m 0755 -o root -g root "${IMG_ROOT}" "${BASE_DIR}" "${OVERLAY_DIR}" "${SEED_DIR}" "${XML_DIR}"
    install -d -m 0755 -o libvirt-qemu -g kvm "${NVRAM_DIR}"
}

ensure_ssh_key() {
    if [[ ! -f "${KEY_PATH}" || ! -f "${KEY_PUB}" ]]; then
        install -d -m 0700 -o "${LAB_USER}" -g "${LAB_USER}" "${LAB_HOME}/.local" "${LAB_HOME}/.local/share" "${KEY_DIR}"
        rm -f "${KEY_PATH}" "${KEY_PUB}"
        ssh-keygen -q -t ed25519 -N "" -C "banzai-sandbox-lab" -f "${KEY_PATH}"
        chown "${LAB_USER}:${LAB_USER}" "${KEY_PATH}" "${KEY_PUB}"
        chmod 0600 "${KEY_PATH}"
        chmod 0644 "${KEY_PUB}"
    fi
}

# [M1] Verify SHA-256 on tmp_img BEFORE mv into cache, and re-verify on cache hit.
ensure_base_image() {
    local expected_line expected_hash actual_hash tmp_img tmp_sha
    if [[ -f "${BASE_IMG}" && -f "${SHA256_FILE}" ]]; then
        echo "base image cache hit: ${BASE_IMG}; verifying SHA-256..."
        if ! (cd "${BASE_DIR}" && sha256sum -c "${SHA256_FILE}"); then
            echo "error: cached base image SHA-256 verification failed for ${BASE_IMG}" >&2
            exit 1
        fi
        return 0
    fi

    tmp_sha="$(mktemp "${BASE_DIR}/.SHA256SUMS.XXXXXX")"
    register_temp_path "${tmp_sha}"
    tmp_img="$(mktemp "${BASE_DIR}/.${IMG_NAME}.XXXXXX")"
    register_temp_path "${tmp_img}"

    echo "downloading SHA256SUMS..."
    curl --fail --location --silent --show-error --retry 3 --max-time 30 -o "${tmp_sha}" "${SHA256_URL}"
    expected_line="$(grep -E "[[:space:]]\*?${IMG_NAME}$" "${tmp_sha}" || true)"
    if [[ -z "${expected_line}" ]]; then
        echo "error: ${IMG_NAME} not found in upstream SHA256SUMS" >&2
        exit 1
    fi
    expected_hash="$(printf '%s\n' "${expected_line}" | awk '{print $1}')"
    if [[ ! "${expected_hash}" =~ ^[0-9a-fA-F]{64}$ ]]; then
        echo "error: malformed SHA-256 digest in upstream SHA256SUMS for ${IMG_NAME}" >&2
        exit 1
    fi

    echo "downloading ${IMG_NAME}..."
    curl --fail --location --show-error --retry 3 --max-time 600 -o "${tmp_img}" "${IMG_URL}"

    echo "verifying SHA-256 checksum on temp download before caching..."
    actual_hash="$(sha256sum "${tmp_img}" | awk '{print $1}')"
    if [[ "${actual_hash,,}" != "${expected_hash,,}" ]]; then
        echo "error: SHA-256 mismatch for ${IMG_NAME}: expected ${expected_hash}, got ${actual_hash}" >&2
        exit 1
    fi
    echo "${IMG_NAME}: OK (${actual_hash})"

    printf '%s\n' "${expected_line}" > "${tmp_sha}"
    chmod 0644 "${tmp_img}" "${tmp_sha}"
    mv -f "${tmp_img}" "${BASE_IMG}"
    unregister_temp_path "${tmp_img}"
    mv -f "${tmp_sha}" "${SHA256_FILE}"
    unregister_temp_path "${tmp_sha}"
}

ensure_overlay() {
    local dom="$1"
    local overlay="${OVERLAY_DIR}/${dom}.qcow2"
    if [[ ! -f "${overlay}" ]]; then
        qemu-img create -f qcow2 -F qcow2 -b "${BASE_IMG}" "${overlay}" "${OVERLAY_SIZE}" >/dev/null
        chmod 0644 "${overlay}"
    fi
}

write_seed_gw_ctrl() {
    local seed_iso="${SEED_DIR}/${GW_DOM}-seed.iso"
    local tmpdir tmp_iso pubkey
    if [[ -f "${seed_iso}" ]]; then
        return 0
    fi
    tmpdir="$(mktemp -d)"
    register_temp_path "${tmpdir}"
    tmp_iso="$(mktemp "${SEED_DIR}/.${GW_DOM}-seed.XXXXXX.iso")"
    register_temp_path "${tmp_iso}"
    pubkey="$(cat "${KEY_PUB}")"

    cat > "${tmpdir}/meta-data" <<EOF
instance-id: banzai-${GW_DOM}-01
local-hostname: ${GW_DOM}
EOF

    cat > "${tmpdir}/user-data" <<EOF
#cloud-config
hostname: ${GW_DOM}
manage_etc_hosts: true
disable_root: true
ssh_pwauth: false
package_update: false
package_upgrade: false
users:
  - name: ${LAB_USER}
    groups: [sudo]
    shell: /bin/bash
    lock_passwd: true
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys:
      - ${pubkey}
write_files:
  - path: /etc/sysctl.d/99-banzai-disable-ipv6.conf
    permissions: '0644'
    content: |
      net.ipv6.conf.all.disable_ipv6 = 1
      net.ipv6.conf.default.disable_ipv6 = 1
      net.ipv6.conf.uplink.disable_ipv6 = 1
      net.ipv6.conf.front-a.disable_ipv6 = 1
      net.ipv6.conf.front-b.disable_ipv6 = 1
      net.ipv6.conf.backend.disable_ipv6 = 1
runcmd:
  - [sysctl, --system]
EOF

    cat > "${tmpdir}/network-config" <<EOF
version: 2
ethernets:
  uplink:
    match:
      macaddress: "${GW_MAC_UPLINK}"
    set-name: uplink
    dhcp4: false
    dhcp6: false
    accept-ra: false
    link-local: []
    addresses:
      - ${GW_IP_UPLINK}/24
    routes:
      - to: default
        via: ${GW_GW_UPLINK}
  front-a:
    match:
      macaddress: "${GW_MAC_FRONT_A}"
    set-name: front-a
    dhcp4: false
    dhcp6: false
    accept-ra: false
    link-local: []
    addresses:
      - 10.250.1.1/30
  front-b:
    match:
      macaddress: "${GW_MAC_FRONT_B}"
    set-name: front-b
    dhcp4: false
    dhcp6: false
    accept-ra: false
    link-local: []
    addresses:
      - 10.250.2.1/30
  backend:
    match:
      macaddress: "${GW_MAC_BACKEND}"
    set-name: backend
    dhcp4: false
    dhcp6: false
    accept-ra: false
    link-local: []
    addresses:
      - ${GW_IP_BACKEND}/29
EOF

    # [L3] Write seed ISO to temp file and move atomically.
    cloud-localds --network-config="${tmpdir}/network-config" "${tmp_iso}" "${tmpdir}/user-data" "${tmpdir}/meta-data"
    chmod 0644 "${tmp_iso}"
    mv -f "${tmp_iso}" "${seed_iso}"
    unregister_temp_path "${tmp_iso}"
    rm -rf "${tmpdir}"
    unregister_temp_path "${tmpdir}"
}

write_seed_backend() {
    local seed_iso="${SEED_DIR}/${BE_DOM}-seed.iso"
    local tmpdir tmp_iso pubkey
    if [[ -f "${seed_iso}" ]]; then
        return 0
    fi
    tmpdir="$(mktemp -d)"
    register_temp_path "${tmpdir}"
    tmp_iso="$(mktemp "${SEED_DIR}/.${BE_DOM}-seed.XXXXXX.iso")"
    register_temp_path "${tmp_iso}"
    pubkey="$(cat "${KEY_PUB}")"

    cat > "${tmpdir}/meta-data" <<EOF
instance-id: banzai-${BE_DOM}-01
local-hostname: ${BE_DOM}
EOF

    cat > "${tmpdir}/user-data" <<EOF
#cloud-config
hostname: ${BE_DOM}
manage_etc_hosts: true
disable_root: true
ssh_pwauth: false
package_update: false
package_upgrade: false
users:
  - name: ${LAB_USER}
    groups: [sudo]
    shell: /bin/bash
    lock_passwd: true
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys:
      - ${pubkey}
write_files:
  - path: /etc/sysctl.d/99-banzai-disable-ipv6.conf
    permissions: '0644'
    content: |
      net.ipv6.conf.all.disable_ipv6 = 1
      net.ipv6.conf.default.disable_ipv6 = 1
      net.ipv6.conf.backend.disable_ipv6 = 1
runcmd:
  - [sysctl, --system]
EOF

    cat > "${tmpdir}/network-config" <<EOF
version: 2
ethernets:
  backend:
    match:
      macaddress: "${BE_MAC_BACKEND}"
    set-name: backend
    dhcp4: false
    dhcp6: false
    accept-ra: false
    link-local: []
    addresses:
      - ${BE_IP_BACKEND}/29
    routes:
      - to: default
        via: ${GW_IP_BACKEND}
EOF

    # [L3] Write seed ISO to temp file and move atomically.
    cloud-localds --network-config="${tmpdir}/network-config" "${tmp_iso}" "${tmpdir}/user-data" "${tmpdir}/meta-data"
    chmod 0644 "${tmp_iso}"
    mv -f "${tmp_iso}" "${seed_iso}"
    unregister_temp_path "${tmp_iso}"
    rm -rf "${tmpdir}"
    unregister_temp_path "${tmpdir}"
}

ensure_domain_gw_ctrl() {
    local xml_file="${XML_DIR}/${GW_DOM}.xml"
    local overlay="${OVERLAY_DIR}/${GW_DOM}.qcow2"
    local seed_iso="${SEED_DIR}/${GW_DOM}-seed.iso"

    if virsh -c "${LIBVIRT_URI}" dominfo "${GW_DOM}" >/dev/null 2>&1; then
        return 0
    fi

    cat > "${xml_file}" <<EOF
<domain type='kvm'>
  <name>${GW_DOM}</name>
  <memory unit='MiB'>1024</memory>
  <currentMemory unit='MiB'>1024</currentMemory>
  <vcpu placement='static'>2</vcpu>
  <os>
    <type arch='x86_64' machine='q35'>hvm</type>
    <boot dev='hd'/>
  </os>
  <features>
    <acpi/>
    <apic/>
  </features>
  <cpu mode='host-passthrough'/>
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2'/>
      <source file='${overlay}'/>
      <target dev='vda' bus='virtio'/>
    </disk>
    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <source file='${seed_iso}'/>
      <target dev='sda' bus='sata'/>
      <readonly/>
    </disk>
    <interface type='bridge'>
      <mac address='${GW_MAC_UPLINK}'/>
      <source bridge='br-uplink'/>
      <model type='virtio'/>
    </interface>
    <interface type='bridge'>
      <mac address='${GW_MAC_FRONT_A}'/>
      <source bridge='br-front-a'/>
      <model type='virtio'/>
    </interface>
    <interface type='bridge'>
      <mac address='${GW_MAC_FRONT_B}'/>
      <source bridge='br-front-b'/>
      <model type='virtio'/>
    </interface>
    <interface type='bridge'>
      <mac address='${GW_MAC_BACKEND}'/>
      <source bridge='br-backend'/>
      <model type='virtio'/>
    </interface>
    <serial type='pty'>
      <target port='0'/>
    </serial>
    <console type='pty'>
      <target type='serial' port='0'/>
    </console>
    <memballoon model='none'/>
  </devices>
</domain>
EOF
    chmod 0644 "${xml_file}"
    virsh -c "${LIBVIRT_URI}" define "${xml_file}" >/dev/null
}

ensure_domain_backend() {
    local xml_file="${XML_DIR}/${BE_DOM}.xml"
    local overlay="${OVERLAY_DIR}/${BE_DOM}.qcow2"
    local seed_iso="${SEED_DIR}/${BE_DOM}-seed.iso"

    if virsh -c "${LIBVIRT_URI}" dominfo "${BE_DOM}" >/dev/null 2>&1; then
        return 0
    fi

    cat > "${xml_file}" <<EOF
<domain type='kvm'>
  <name>${BE_DOM}</name>
  <memory unit='MiB'>1024</memory>
  <currentMemory unit='MiB'>1024</currentMemory>
  <vcpu placement='static'>1</vcpu>
  <os>
    <type arch='x86_64' machine='q35'>hvm</type>
    <boot dev='hd'/>
  </os>
  <features>
    <acpi/>
    <apic/>
  </features>
  <cpu mode='host-passthrough'/>
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2'/>
      <source file='${overlay}'/>
      <target dev='vda' bus='virtio'/>
    </disk>
    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <source file='${seed_iso}'/>
      <target dev='sda' bus='sata'/>
      <readonly/>
    </disk>
    <interface type='bridge'>
      <mac address='${BE_MAC_BACKEND}'/>
      <source bridge='br-backend'/>
      <model type='virtio'/>
    </interface>
    <serial type='pty'>
      <target port='0'/>
    </serial>
    <console type='pty'>
      <target type='serial' port='0'/>
    </console>
    <memballoon model='none'/>
  </devices>
</domain>
EOF
    chmod 0644 "${xml_file}"
    virsh -c "${LIBVIRT_URI}" define "${xml_file}" >/dev/null
}

ensure_domain_front() {
    local dom="$1" bridge="$2" mac="$3"
    local xml_file="${XML_DIR}/${dom}.xml"
    local nvram_file="${NVRAM_DIR}/${dom}_VARS.fd"

    if virsh -c "${LIBVIRT_URI}" dominfo "${dom}" >/dev/null 2>&1; then
        return 0
    fi

    cat > "${xml_file}" <<EOF
<domain type='kvm'>
  <name>${dom}</name>
  <memory unit='MiB'>1024</memory>
  <currentMemory unit='MiB'>1024</currentMemory>
  <vcpu placement='static'>1</vcpu>
  <os>
    <type arch='x86_64' machine='q35'>hvm</type>
    <loader readonly='yes' secure='yes' type='pflash'>${OVMF_CODE}</loader>
    <nvram template='${OVMF_VARS_TEMPLATE}'>${nvram_file}</nvram>
  </os>
  <features>
    <acpi/>
    <apic/>
    <smm state='on'/>
  </features>
  <cpu mode='host-passthrough'/>
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <devices>
    <interface type='bridge'>
      <mac address='${mac}'/>
      <source bridge='${bridge}'/>
      <model type='virtio'/>
      <boot order='1'/>
    </interface>
    <serial type='pty'>
      <target port='0'/>
    </serial>
    <console type='pty'>
      <target type='serial' port='0'/>
    </console>
    <memballoon model='none'/>
  </devices>
</domain>
EOF
    chmod 0644 "${xml_file}"
    virsh -c "${LIBVIRT_URI}" define "${xml_file}" >/dev/null
}

expected_iflist() {
    local dom="$1"
    case "${dom}" in
        "${GW_DOM}")
            printf '%s\n' \
                "bridge br-backend virtio ${GW_MAC_BACKEND}" \
                "bridge br-front-a virtio ${GW_MAC_FRONT_A}" \
                "bridge br-front-b virtio ${GW_MAC_FRONT_B}" \
                "bridge br-uplink virtio ${GW_MAC_UPLINK}"
            ;;
        "${BE_DOM}")
            printf '%s\n' "bridge br-backend virtio ${BE_MAC_BACKEND}"
            ;;
        "${FRONT_A_DOM}")
            printf '%s\n' "bridge br-front-a virtio ${FRONT_A_MAC}"
            ;;
        "${FRONT_B_DOM}")
            printf '%s\n' "bridge br-front-b virtio ${FRONT_B_MAC}"
            ;;
        *)
            echo "error: unknown domain '${dom}'" >&2
            return 1
            ;;
    esac
}

# [L3] Assert live/defined domain NIC & disk topology matches Stage-A invariants.
# Echoes OK, DRIFT, or N/A (when undefined). Returns 0 for OK/N/A, 1 for DRIFT.
check_domain_topology() {
    local dom="$1"
    local actual_ifs expected_ifs blk_count

    if ! virsh -c "${LIBVIRT_URI}" dominfo "${dom}" >/dev/null 2>&1; then
        echo "N/A"
        return 0
    fi

    actual_ifs="$(virsh -c "${LIBVIRT_URI}" domiflist "${dom}" 2>/dev/null \
        | awk 'NR > 2 && NF >= 5 {print $2, $3, $4, tolower($5)}' \
        | LC_ALL=C sort)"
    expected_ifs="$(expected_iflist "${dom}" | LC_ALL=C sort)"

    if [[ "${actual_ifs}" != "${expected_ifs}" ]]; then
        echo "error: topology drift detected on ${dom}: domiflist mismatch" >&2
        echo "  expected: $(printf '%s' "${expected_ifs}" | paste -sd';' -)" >&2
        echo "  actual:   $(printf '%s' "${actual_ifs:-<none>}" | paste -sd';' -)" >&2
        echo "DRIFT"
        return 1
    fi

    if [[ "${dom}" == "${FRONT_A_DOM}" || "${dom}" == "${FRONT_B_DOM}" ]]; then
        blk_count="$(virsh -c "${LIBVIRT_URI}" domblklist "${dom}" 2>/dev/null \
            | awk 'NR > 2 && NF > 0 {count++} END {print count + 0}')"
        if [[ "${blk_count}" -ne 0 ]]; then
            echo "error: topology drift detected on ${dom}: expected 0 block devices, found ${blk_count}" >&2
            echo "DRIFT"
            return 1
        fi
    fi

    echo "OK"
    return 0
}

domain_state() {
    local dom="$1" out
    if out="$(virsh -c "${LIBVIRT_URI}" domstate "${dom}" 2>/dev/null)"; then
        printf '%s\n' "${out}" | tr -d '\r' | head -n1
    else
        echo "undefined"
    fi
}

start_if_stopped() {
    local dom="$1" state
    state="$(domain_state "${dom}")"
    if [[ "${state}" != "running" ]]; then
        virsh -c "${LIBVIRT_URI}" start "${dom}" >/dev/null
    fi
}

wait_gw_ssh() {
    local deadline=$((SECONDS + 90))
    echo "waiting for ${GW_DOM} SSH (${GW_IP_UPLINK})..."
    while (( SECONDS < deadline )); do
        if ssh -n -i "${KEY_PATH}" \
            -o BatchMode=yes \
            -o ConnectTimeout=3 \
            -o StrictHostKeyChecking=no \
            -o UserKnownHostsFile=/dev/null \
            -o LogLevel=ERROR \
            "${LAB_USER}@${GW_IP_UPLINK}" "true" >/dev/null 2>&1; then
            echo "${GW_DOM} SSH ready"
            return 0
        fi
        sleep 2
    done
    echo "error: timed out waiting for ${GW_DOM} SSH at ${GW_IP_UPLINK}" >&2
    return 1
}

# [A9] Bounded backend SSH readiness probe via gw-ctrl ProxyCommand.
wait_backend_ssh() {
    local deadline=$((SECONDS + 90))
    local proxy_cmd="ssh -i ${KEY_PATH} -o BatchMode=yes -o ConnectTimeout=3 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -W %h:%p ${LAB_USER}@${GW_IP_UPLINK}"
    echo "waiting for ${BE_DOM} SSH (${BE_IP_BACKEND} via ${GW_DOM})..."
    while (( SECONDS < deadline )); do
        if ssh -n -i "${KEY_PATH}" \
            -o BatchMode=yes \
            -o ConnectTimeout=3 \
            -o StrictHostKeyChecking=no \
            -o UserKnownHostsFile=/dev/null \
            -o LogLevel=ERROR \
            -o ProxyCommand="${proxy_cmd}" \
            "${LAB_USER}@${BE_IP_BACKEND}" "true" >/dev/null 2>&1; then
            echo "${BE_DOM} SSH ready"
            return 0
        fi
        sleep 2
    done
    echo "error: timed out waiting for ${BE_DOM} SSH at ${BE_IP_BACKEND} via ${GW_DOM}" >&2
    return 1
}

cmd_up() {
    local target="$1"
    local topo

    validate_uplink_cidr_override
    require_root
    require_tools "${target}"

    # [A2] Explicit bridge precondition before defining or starting domains.
    bash "${NET_SH}" up
    ensure_dirs

    if [[ "${target}" == "core" || "${target}" == "all" ]]; then
        ensure_ssh_key
        ensure_base_image

        ensure_overlay "${GW_DOM}"
        ensure_overlay "${BE_DOM}"
        write_seed_gw_ctrl
        write_seed_backend

        ensure_domain_gw_ctrl
        ensure_domain_backend

        topo="$(check_domain_topology "${GW_DOM}")" || exit 1
        topo="$(check_domain_topology "${BE_DOM}")" || exit 1

        start_if_stopped "${GW_DOM}"
        start_if_stopped "${BE_DOM}"
        wait_gw_ssh
        wait_backend_ssh
    fi

    if [[ "${target}" == "front" || "${target}" == "all" ]]; then
        require_ovmf
        ensure_domain_front "${FRONT_A_DOM}" "br-front-a" "${FRONT_A_MAC}"
        ensure_domain_front "${FRONT_B_DOM}" "br-front-b" "${FRONT_B_MAC}"

        topo="$(check_domain_topology "${FRONT_A_DOM}")" || exit 1
        topo="$(check_domain_topology "${FRONT_B_DOM}")" || exit 1

        start_if_stopped "${FRONT_A_DOM}"
        start_if_stopped "${FRONT_B_DOM}"
    fi
}

stop_core_domain() {
    local dom="$1" state deadline
    state="$(domain_state "${dom}")"
    if [[ "${state}" == "undefined" || "${state}" == "shut off" ]]; then
        return 0
    fi
    echo "stopping ${dom} (graceful shutdown)..."
    virsh -c "${LIBVIRT_URI}" shutdown "${dom}" >/dev/null 2>&1 || true
    deadline=$((SECONDS + 30))
    while (( SECONDS < deadline )); do
        state="$(domain_state "${dom}")"
        if [[ "${state}" == "shut off" ]]; then
            return 0
        fi
        sleep 1
    done
    if [[ "$(domain_state "${dom}")" != "shut off" ]]; then
        echo "forcing destroy on ${dom}..."
        virsh -c "${LIBVIRT_URI}" destroy "${dom}" >/dev/null 2>&1 || true
    fi
}

stop_front_domain() {
    local dom="$1" state
    state="$(domain_state "${dom}")"
    if [[ "${state}" == "undefined" || "${state}" == "shut off" ]]; then
        return 0
    fi
    echo "stopping ${dom} (immediate AC cut / destroy)..."
    virsh -c "${LIBVIRT_URI}" destroy "${dom}" >/dev/null 2>&1 || true
}

cmd_stop() {
    local target="$1"
    local dom

    require_root
    if [[ "${target}" == "front" || "${target}" == "all" ]]; then
        for dom in "${FRONT_DOMS[@]}"; do
            stop_front_domain "${dom}"
        done
    fi
    if [[ "${target}" == "core" || "${target}" == "all" ]]; then
        for dom in "${BE_DOM}" "${GW_DOM}"; do
            stop_core_domain "${dom}"
        done
    fi
}

cmd_destroy() {
    local target="$1"
    local dom

    require_root
    cmd_stop "${target}"

    if [[ "${target}" == "front" || "${target}" == "all" ]]; then
        for dom in "${FRONT_DOMS[@]}"; do
            if virsh -c "${LIBVIRT_URI}" dominfo "${dom}" >/dev/null 2>&1; then
                virsh -c "${LIBVIRT_URI}" undefine --nvram "${dom}" >/dev/null
            fi
            rm -f "${NVRAM_DIR}/${dom}_VARS.fd" "${XML_DIR}/${dom}.xml"
        done
        echo "destroyed ${FRONT_DOMS[*]} (XML and NVRAM removed)"
    fi

    if [[ "${target}" == "core" || "${target}" == "all" ]]; then
        for dom in "${BE_DOM}" "${GW_DOM}"; do
            if virsh -c "${LIBVIRT_URI}" dominfo "${dom}" >/dev/null 2>&1; then
                virsh -c "${LIBVIRT_URI}" undefine "${dom}" >/dev/null
            fi
            rm -f "${OVERLAY_DIR}/${dom}.qcow2" "${SEED_DIR}/${dom}-seed.iso" "${XML_DIR}/${dom}.xml"
        done
        echo "destroyed ${GW_DOM} and ${BE_DOM} (cached base image and lab SSH key preserved)"
    fi
}

cmd_status() {
    local target="$1"
    local dom state overlay seed nvram disks topo rc=0
    local base_state="ABSENT" key_state="ABSENT"

    [[ -f "${BASE_IMG}" ]] && base_state="PRESENT"
    [[ -f "${KEY_PATH}" ]] && key_state="PRESENT"
    printf 'base_image=%s (%s)\n' "${base_state}" "${BASE_IMG}"
    printf 'ssh_key=%s (%s)\n' "${key_state}" "${KEY_PATH}"

    if [[ "${target}" == "core" || "${target}" == "all" ]]; then
        for dom in "${CORE_DOMS[@]}"; do
            state="$(domain_state "${dom}")"
            overlay="ABSENT"
            seed="ABSENT"
            [[ -f "${OVERLAY_DIR}/${dom}.qcow2" ]] && overlay="PRESENT"
            [[ -f "${SEED_DIR}/${dom}-seed.iso" ]] && seed="PRESENT"
            if ! topo="$(check_domain_topology "${dom}")"; then
                rc=1
            fi
            printf '%-8s state=%-9s overlay=%-7s seed=%-7s topo=%s\n' \
                "${dom}" "${state}" "${overlay}" "${seed}" "${topo}"
        done
    fi

    if [[ "${target}" == "front" || "${target}" == "all" ]]; then
        for dom in "${FRONT_DOMS[@]}"; do
            state="$(domain_state "${dom}")"
            nvram="ABSENT"
            [[ -f "${NVRAM_DIR}/${dom}_VARS.fd" ]] && nvram="PRESENT"
            if virsh -c "${LIBVIRT_URI}" dominfo "${dom}" >/dev/null 2>&1; then
                disks="$(virsh -c "${LIBVIRT_URI}" domblklist "${dom}" 2>/dev/null \
                    | awk 'NR > 2 && NF > 0 {count++} END {print count + 0}')"
            else
                disks="N/A"
            fi
            if ! topo="$(check_domain_topology "${dom}")"; then
                rc=1
            fi
            printf '%-8s state=%-9s nvram=%-7s disks=%-4s topo=%s\n' \
                "${dom}" "${state}" "${nvram}" "${disks}" "${topo}"
        done
    fi

    echo "note: keep a WSL2 session alive while VMs run ([A1]); run 'vms.sh stop' before exiting"
    return "${rc}"
}

usage() {
    echo "usage: $0 {up|stop|destroy|status} [all|core|front]" >&2
    echo "note: hold a WSL2 keepalive open while VMs run ([A1])." >&2
    exit 2
}

main() {
    local action target="all"
    if [[ $# -lt 1 || $# -gt 2 ]]; then
        usage
    fi
    action="$1"
    if [[ $# -eq 2 ]]; then
        target="$2"
    fi
    case "${target}" in
        all|core|front) ;;
        *) usage ;;
    esac
    case "${action}" in
        up)      cmd_up "${target}" ;;
        stop)    cmd_stop "${target}" ;;
        destroy) cmd_destroy "${target}" ;;
        status)  cmd_status "${target}" ;;
        *)       usage ;;
    esac
}

main "$@"
