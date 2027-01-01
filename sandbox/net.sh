#!/usr/bin/env bash
set -euo pipefail

# Stage A sandbox host bridge manager for banzai-edge.
# Manages strictly the 4 isolated Linux bridges:
#   - br-uplink  (host uplink IPv4 CIDR via UPLINK_CIDR, default 10.250.0.1/24)
#   - br-front-a (strictly L2-only, zero host IPv4/IPv6)
#   - br-front-b (strictly L2-only, zero host IPv4/IPv6)
#   - br-backend (strictly L2-only, zero host IPv4/IPv6)

readonly UPLINK_BR="br-uplink"
readonly L2_BRIDGES=("br-front-a" "br-front-b" "br-backend")
readonly ALL_BRIDGES=("br-uplink" "br-front-a" "br-front-b" "br-backend")
readonly UPLINK_CIDR="${UPLINK_CIDR:-10.250.0.1/24}"

require_root() {
    if [[ "${EUID}" -ne 0 ]]; then
        echo "error: this command must be run as root" >&2
        exit 1
    fi
}

validate_uplink_cidr() {
    local cidr="$1"
    local prefix o1 o2 o3 o4 oct

    if [[ ! "${cidr}" =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})/([0-9]{1,2})$ ]]; then
        echo "error: invalid UPLINK_CIDR '${cidr}': must be IPv4 CIDR with explicit /prefix (e.g. 10.250.0.1/24)" >&2
        exit 1
    fi
    o1="${BASH_REMATCH[1]}"
    o2="${BASH_REMATCH[2]}"
    o3="${BASH_REMATCH[3]}"
    o4="${BASH_REMATCH[4]}"
    prefix="${BASH_REMATCH[5]}"

    for oct in "${o1}" "${o2}" "${o3}" "${o4}"; do
        if [[ "${oct}" =~ ^0[0-9] ]]; then
            echo "error: invalid UPLINK_CIDR '${cidr}': leading zero in IPv4 octet '${oct}'" >&2
            exit 1
        fi
        if (( 10#${oct} > 255 )); then
            echo "error: invalid UPLINK_CIDR '${cidr}': IPv4 octet '${oct}' out of range (0-255)" >&2
            exit 1
        fi
    done

    if (( 10#${o1} == 0 && 10#${o2} == 0 && 10#${o3} == 0 && 10#${o4} == 0 )); then
        echo "error: invalid UPLINK_CIDR '${cidr}': address cannot be 0.0.0.0" >&2
        exit 1
    fi

    if [[ "${prefix}" =~ ^0[0-9] ]]; then
        echo "error: invalid UPLINK_CIDR '${cidr}': leading zero in prefix '/${prefix}'" >&2
        exit 1
    fi
    if (( 10#${prefix} < 1 || 10#${prefix} > 30 )); then
        echo "error: invalid UPLINK_CIDR '${cidr}': prefix '/${prefix}' must be between /1 and /30" >&2
        exit 1
    fi
}

ensure_bridge() {
    local br="$1"
    if ! ip link show dev "${br}" >/dev/null 2>&1; then
        ip link add name "${br}" type bridge stp_state 0
    else
        ip link set dev "${br}" type bridge stp_state 0
    fi
    sysctl -qw "net.ipv6.conf.${br}.disable_ipv6=1"
    ip link set dev "${br}" up
}

cmd_up() {
    require_root
    validate_uplink_cidr "${UPLINK_CIDR}"
    local br current_ips

    for br in "${ALL_BRIDGES[@]}"; do
        ensure_bridge "${br}"
    done

    current_ips="$(ip -4 -o addr show dev "${UPLINK_BR}" | awk '{print $4}')"
    if [[ "${current_ips}" != "${UPLINK_CIDR}" ]]; then
        ip -4 addr flush dev "${UPLINK_BR}"
        ip addr replace "${UPLINK_CIDR}" dev "${UPLINK_BR}"
    fi
    ip -6 addr flush dev "${UPLINK_BR}"

    for br in "${L2_BRIDGES[@]}"; do
        ip -4 addr flush dev "${br}"
        ip -6 addr flush dev "${br}"
    done
}

cmd_down() {
    require_root
    local br port_list

    # [A3] Atomic pre-check: refuse teardown if any managed bridge has enslaved ports.
    for br in "${ALL_BRIDGES[@]}"; do
        if [[ -d "/sys/class/net/${br}/brif" ]]; then
            port_list="$(ls -A "/sys/class/net/${br}/brif" 2>/dev/null | paste -sd, - || true)"
            if [[ -n "${port_list}" ]]; then
                echo "error: refusing to delete bridge '${br}': enslaved port(s) present (${port_list}); stop attached VMs first" >&2
                exit 1
            fi
        fi
    done

    for br in "${ALL_BRIDGES[@]}"; do
        if ip link show dev "${br}" >/dev/null 2>&1; then
            ip link set dev "${br}" down || true
            ip link delete dev "${br}" type bridge
        fi
    done
}

cmd_status() {
    local br state stp ipv6 addrs
    for br in "${ALL_BRIDGES[@]}"; do
        if ! ip link show dev "${br}" >/dev/null 2>&1; then
            printf '%-12s ABSENT\n' "${br}"
            continue
        fi
        state="$(cat "/sys/class/net/${br}/operstate" 2>/dev/null || echo unknown)"
        stp="$(cat "/sys/class/net/${br}/bridge/stp_state" 2>/dev/null || echo unknown)"
        ipv6="$(sysctl -n "net.ipv6.conf.${br}.disable_ipv6" 2>/dev/null || echo unknown)"
        addrs="$(ip -o addr show dev "${br}" | awk '{print $4}' | paste -sd, -)"
        printf '%-12s state=%-7s stp=%s disable_ipv6=%s addrs=%s\n' \
            "${br}" "${state}" "${stp}" "${ipv6}" "${addrs:-none}"
    done
}

usage() {
    echo "usage: $0 {up|down|status}" >&2
    exit 2
}

main() {
    if [[ $# -ne 1 ]]; then
        usage
    fi
    case "$1" in
        up)     cmd_up ;;
        down)   cmd_down ;;
        status) cmd_status ;;
        *)      usage ;;
    esac
}

main "$@"
