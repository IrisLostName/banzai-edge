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
    local br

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
