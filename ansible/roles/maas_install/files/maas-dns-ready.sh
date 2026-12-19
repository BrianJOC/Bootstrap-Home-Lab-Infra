#!/bin/sh
# MAAS 3.4 starts named automatically. Wait for the actual Technitium
# listeners, including on Ubuntu builds without systemd's BPF framework.
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin

listeners_ready() {
    for proto in tcp udp; do
        bindings=$(docker port technitium "53/$proto") || return 1
        echo "$bindings" | grep -Fxq '0.0.0.0:53' || return 1
        case $proto in
            tcp) flags=-ltnp ;;
            udp) flags=-lunp ;;
        esac
        ss "$flags" 'sport = :53' | grep -F '0.0.0.0:53' | grep -Fq docker-proxy || return 1
        if [ -e /proc/net/if_inet6 ]; then
            echo "$bindings" | grep -Fxq '[::]:53' || return 1
            ss "$flags" 'sport = :53' | grep -F '[::]:53' | grep -Fq docker-proxy || return 1
        fi
    done
}

attempt=0
until listeners_ready; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge "${1:-30}" ]; then
        echo 'MAAS requires Technitium to own TCP and UDP port 53. Check the container and Docker port publishing.' >&2
        exit 1
    fi
    sleep 2
done
