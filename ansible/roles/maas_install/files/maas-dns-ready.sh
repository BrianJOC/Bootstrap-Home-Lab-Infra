#!/bin/sh
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin

attempt=0
until /usr/local/sbin/maas-dns-guard listeners; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge "${1:-30}" ]; then
        echo 'MAAS requires Technitium to own TCP and UDP port 53. Check the container and Docker port publishing.' >&2
        exit 1
    fi
    sleep 2
done
